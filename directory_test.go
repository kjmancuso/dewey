package main

import (
	"bytes"
	"fmt"
	"log/slog"
	"net"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	ber "github.com/go-asn1-ber/asn1-ber"
	"github.com/go-ldap/ldap/v3"
)

const (
	testBase   = "ou=people,dc=example,dc=com"
	testBindDN = "uid=dewey," + testBase
)

type fakeUser struct {
	password string
	groups   []string
}

// fakeLDAP answers the two requests Dewey makes, the way LLDAP does.
type fakeLDAP struct {
	mu      sync.Mutex
	users   map[string]fakeUser
	limited bool // accounts only see themselves
}

func (f *fakeLDAP) set(name string, u *fakeUser) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u == nil {
		delete(f.users, name)
	} else {
		f.users[name] = *u
	}
}

// start returns the server's URL and a function that stops it.
func (f *fakeLDAP) start(t *testing.T) (string, func()) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	return "ldap://" + l.Addr().String(), func() { l.Close() }
}

func (f *fakeLDAP) serve(conn net.Conn) {
	defer conn.Close()
	bound := ""
	for {
		req, err := ber.ReadPacket(conn)
		if err != nil || len(req.Children) < 2 {
			return
		}
		reply := func(op *ber.Packet) {
			p := ber.NewSequence("")
			p.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, req.Children[0].Value, ""))
			p.AppendChild(op)
			conn.Write(p.Bytes())
		}
		result := func(tag ber.Tag, code int) {
			op := ber.Encode(ber.ClassApplication, ber.TypeConstructed, tag, nil, "")
			op.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagEnumerated, code, ""))
			op.AppendChild(octets(""))
			op.AppendChild(octets(""))
			reply(op)
		}
		op := req.Children[1]
		f.mu.Lock()
		switch op.Tag {
		case ldap.ApplicationBindRequest:
			dn, password := op.Children[1].Value.(string), op.Children[2].Data.String()
			name := strings.TrimSuffix(strings.TrimPrefix(dn, "uid="), ","+testBase)
			if u, ok := f.users[name]; password == "" || ok && u.password == password {
				bound = name
				result(ldap.ApplicationBindResponse, ldap.LDAPResultSuccess)
			} else {
				result(ldap.ApplicationBindResponse, ldap.LDAPResultInvalidCredentials)
			}
		case ldap.ApplicationSearchRequest:
			filter, _ := ldap.DecompileFilter(op.Children[6])
			for name, u := range f.users {
				if bound != "dewey" || !strings.EqualFold(filter, "(uid="+ldap.EscapeFilter(name)+")") && filter != "(uid=*)" {
					continue
				}
				if f.limited && name != bound {
					continue
				}
				entry := ber.Encode(ber.ClassApplication, ber.TypeConstructed, ldap.ApplicationSearchResultEntry, nil, "")
				entry.AppendChild(octets("uid=" + name + "," + testBase))
				attrs := ber.NewSequence("")
				attrs.AppendChild(attribute("uid", name))
				var groups []string
				for _, g := range u.groups {
					groups = append(groups, "cn="+g+",ou=groups,dc=example,dc=com")
				}
				attrs.AppendChild(attribute("memberOf", groups...))
				entry.AppendChild(attrs)
				reply(entry)
			}
			result(ldap.ApplicationSearchResultDone, ldap.LDAPResultSuccess)
		}
		f.mu.Unlock()
	}
}

func octets(s string) *ber.Packet {
	return ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, s, "")
}

func attribute(name string, values ...string) *ber.Packet {
	a := ber.NewSequence("")
	a.AppendChild(octets(name))
	set := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSet, nil, "")
	for _, v := range values {
		set.AppendChild(octets(v))
	}
	a.AppendChild(set)
	return a
}

type directoryTest struct {
	url   string // Dewey's
	store *Store
	fake  *fakeLDAP
	dir   *Directory
	stop  func() // stops the LDAP server
	log   *bytes.Buffer
}

func newDirectoryTest(t *testing.T) *directoryTest {
	t.Helper()
	fake := &fakeLDAP{users: map[string]fakeUser{
		"dewey": {password: "service-password"},
		"kay":   {password: "ldap-kay"},
		"bob":   {password: "ldap-bob", groups: []string{"readers"}},
		"eve":   {password: "ldap-eve", groups: []string{"readers", "Dewey_Admins"}},
	}}
	ldapURL, stop := fake.start(t)
	dir := &Directory{URL: ldapURL, Base: testBase, BindDN: testBindDN, Password: "service-password", AdminGroup: "dewey_admins"}
	if err := dir.Validate(); err != nil {
		t.Fatal(err)
	}
	lib, err := NewLibrary(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	log := &bytes.Buffer{}
	srv := httptest.NewServer(NewServer(store, lib, slog.New(slog.DiscardHandler), nil, dir))
	t.Cleanup(srv.Close)
	return &directoryTest{srv.URL, store, fake, dir, stop, log}
}

func (d *directoryTest) sync(t *testing.T) {
	t.Helper()
	if err := d.dir.Sync(d.store, slog.New(slog.NewTextHandler(d.log, nil))); err != nil {
		t.Fatal(err)
	}
}

func TestDirectorySignIn(t *testing.T) {
	t.Parallel()
	d := newDirectoryTest(t)
	admin, bob, eve := newClient(t, d.url), newClient(t, d.url), newClient(t, d.url)

	// Nobody can sign in, and so prevent setup, before there is an admin.
	eve.do("POST", "/api/login", creds("eve", "ldap-eve"), 403, nil)
	admin.do("POST", "/api/setup", creds("kay", "dewey-kay"), 200, nil)

	// An existing user keeps their ID, and so their progress.
	var before, after, e User
	admin.do("POST", "/api/users", creds("Bob", "dewey-bob"), 201, &before)
	bob.do("POST", "/api/login", creds("bob", "dewey-bob"), 200, nil)
	bob.do("POST", "/api/login", creds("bob", "ldap-bob"), 200, &after)
	if after != (User{ID: before.ID, Username: "Bob", Directory: true}) {
		t.Fatalf("bob was %+v, is now %+v", before, after)
	}
	bob.do("POST", "/api/login", creds("bob", "dewey-bob"), 403, nil) // the old password is gone
	bob.do("PUT", "/api/password", map[string]string{"current": "ldap-bob", "new": "password3"}, 409, nil)
	admin.do("PUT", fmt.Sprintf("/api/users/%d/password", before.ID), map[string]string{"password": "password3"}, 409, nil)

	// A new user is created, with admin rights from their group.
	eve.do("POST", "/api/login", creds("EVE", "ldap-eve"), 200, &e)
	if e.Username != "eve" || !e.IsAdmin || !e.Directory {
		t.Fatalf("eve: %+v", e)
	}
	eve.do("GET", "/api/users", nil, 200, nil)
	bob.do("GET", "/api/users", nil, 403, nil)

	for _, c := range []credentials{
		{"eve", ""}, {"eve", "wrong"}, {"nobody", "ldap-eve"}, {"*", "ldap-eve"}, {"e*", "ldap-eve"}, {"eve)(uid=*", "ldap-eve"},
	} {
		newClient(t, d.url).do("POST", "/api/login", c, 403, nil)
	}
}

func TestDirectoryLeavesTheAdminAlone(t *testing.T) {
	t.Parallel()
	d := newDirectoryTest(t)
	admin := newClient(t, d.url)
	admin.do("POST", "/api/setup", creds("kay", "dewey-kay"), 200, nil)
	var bob User
	admin.do("POST", "/api/users", creds("bob", "dewey-bob"), 201, &bob)

	want := User{ID: 1, Username: "kay", IsAdmin: true}
	for _, password := range []string{"ldap-kay", "dewey-kay"} { // both work, in any order
		var u User
		admin.do("POST", "/api/login", creds("kay", password), 200, &u)
		if u != want {
			t.Fatalf("%s: got %+v", password, u)
		}
	}
	d.fake.set("kay", nil)
	d.sync(t)
	admin.do("GET", "/api/users", nil, 200, nil)
	admin.do("PUT", "/api/password", map[string]string{"current": "dewey-kay", "new": "dewey-kay2"}, 200, nil)

	// With LDAP down, accounts that are still Dewey's own work and others don't.
	eve := newClient(t, d.url)
	eve.do("POST", "/api/login", creds("eve", "ldap-eve"), 200, nil)
	d.stop()
	admin.do("POST", "/api/login", creds("kay", "dewey-kay2"), 200, nil)
	newClient(t, d.url).do("POST", "/api/login", creds("bob", "dewey-bob"), 200, nil)
	newClient(t, d.url).do("POST", "/api/login", creds("eve", "ldap-eve"), 503, nil)
	if err := d.dir.Sync(d.store, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("no error while LDAP is down")
	}
	eve.do("GET", "/api/users", nil, 200, nil) // still signed in, still an admin
}

func TestDirectorySync(t *testing.T) {
	t.Parallel()
	d := newDirectoryTest(t)
	admin, bob, eve := newClient(t, d.url), newClient(t, d.url), newClient(t, d.url)
	admin.do("POST", "/api/setup", creds("kay", "dewey-kay"), 200, nil)
	var b, e User
	bob.do("POST", "/api/login", creds("bob", "ldap-bob"), 200, &b)
	eve.do("POST", "/api/login", creds("eve", "ldap-eve"), 200, &e)
	d.sync(t)
	if d.log.Len() != 0 {
		t.Fatalf("nothing changed, but: %s", d.log)
	}

	d.fake.set("bob", &fakeUser{password: "ldap-bob", groups: []string{"dewey_admins"}})
	d.fake.set("eve", nil)
	d.sync(t)
	bob.do("GET", "/api/users", nil, 200, nil)
	eve.do("GET", "/api/books", nil, 401, nil)
	admin.do("DELETE", fmt.Sprintf("/api/users/%d", e.ID), nil, 204, nil) // not an admin any more

	d.fake.set("bob", &fakeUser{password: "ldap-bob"})
	d.sync(t)
	bob.do("GET", "/api/users", nil, 403, nil)

	// A wrong service password must not look like everybody having left.
	broken := *d.dir
	broken.Password = "wrong"
	if err := broken.Sync(d.store, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("no error with a wrong service password")
	}
	if _, err := broken.Authenticate("bob", "ldap-bob"); err == nil || err == ErrBadPassword {
		t.Fatalf("got %v", err)
	}
	bob.do("GET", "/api/books", nil, 200, nil)
}

func TestDirectoryUserGroup(t *testing.T) {
	t.Parallel()
	d := newDirectoryTest(t)
	d.dir.UserGroup = "readers"
	d.fake.set("ann", &fakeUser{password: "ldap-ann", groups: []string{"dewey_admins"}})
	d.fake.set("joe", &fakeUser{password: "ldap-joe", groups: []string{"jellyfin_users"}})
	admin, bob, ann, joe := newClient(t, d.url), newClient(t, d.url), newClient(t, d.url), newClient(t, d.url)
	admin.do("POST", "/api/setup", creds("kay", "dewey-kay"), 200, nil)
	bob.do("POST", "/api/login", creds("bob", "ldap-bob"), 200, nil) // a member
	ann.do("POST", "/api/login", creds("ann", "ldap-ann"), 200, nil) // an admin

	// Only someone who knows the password learns that the account has no access.
	var wrong, denied struct{ Error string }
	joe.do("POST", "/api/login", creds("joe", "wrong"), 403, &wrong)
	joe.do("POST", "/api/login", creds("joe", "ldap-joe"), 403, &denied)
	if !strings.Contains(denied.Error, "access") || strings.Contains(wrong.Error, "access") {
		t.Fatalf("got %q and %q", wrong.Error, denied.Error)
	}
	var users []User
	admin.do("GET", "/api/users", nil, 200, &users)
	if len(users) != 3 {
		t.Fatalf("joe has an account: %+v", users)
	}
	// Dewey's own accounts don't need the group.
	admin.do("POST", "/api/users", creds("joe", "dewey-joe"), 201, nil)
	joe.do("POST", "/api/login", creds("joe", "dewey-joe"), 200, nil)

	d.sync(t)
	bob.do("GET", "/api/books", nil, 200, nil)
	d.fake.set("bob", &fakeUser{password: "ldap-bob"})
	d.sync(t)
	bob.do("GET", "/api/books", nil, 401, nil)
	ann.do("GET", "/api/users", nil, 200, nil)
	joe.do("GET", "/api/books", nil, 200, nil)
}

// LLDAP shows accounts without the right group only themselves, without an error.
func TestDirectoryAccountWithoutAccess(t *testing.T) {
	t.Parallel()
	d := newDirectoryTest(t)
	admin, bob := newClient(t, d.url), newClient(t, d.url)
	admin.do("POST", "/api/setup", creds("kay", "dewey-kay"), 200, nil)
	bob.do("POST", "/api/login", creds("bob", "ldap-bob"), 200, nil)

	d.fake.mu.Lock()
	d.fake.limited = true
	d.fake.mu.Unlock()
	err := d.dir.Sync(d.store, slog.New(slog.DiscardHandler))
	if err == nil || !strings.Contains(err.Error(), "lldap_strict_readonly") {
		t.Fatalf("got %v", err)
	}
	bob.do("GET", "/api/books", nil, 200, nil) // not taken for removed
	newClient(t, d.url).do("POST", "/api/login", creds("bob", "ldap-bob"), 503, nil)
	admin.do("POST", "/api/login", creds("kay", "dewey-kay"), 200, nil)
}

func TestLeavingTheDirectory(t *testing.T) {
	t.Parallel()
	d := newDirectoryTest(t)
	newClient(t, d.url).do("POST", "/api/setup", creds("kay", "dewey-kay"), 200, nil)
	var e User
	newClient(t, d.url).do("POST", "/api/login", creds("eve", "ldap-eve"), 200, &e)

	lib, _ := NewLibrary(t.TempDir())
	srv := httptest.NewServer(NewServer(d.store, lib, slog.New(slog.DiscardHandler), nil, nil))
	defer srv.Close()
	admin, eve := newClient(t, srv.URL), newClient(t, srv.URL)
	eve.do("POST", "/api/login", creds("eve", "ldap-eve"), 403, nil)
	admin.do("POST", "/api/login", creds("kay", "dewey-kay"), 200, nil)
	admin.do("PUT", fmt.Sprintf("/api/users/%d/password", e.ID), map[string]string{"password": "dewey-eve"}, 204, nil)
	var got User
	eve.do("POST", "/api/login", creds("eve", "dewey-eve"), 200, &got)
	if got != (User{ID: e.ID, Username: "eve"}) {
		t.Fatalf("got %+v", got)
	}
}

func TestDirectorySettings(t *testing.T) {
	t.Parallel()
	good := Directory{URL: "ldap://lldap:3890", Base: testBase, BindDN: testBindDN, Password: "x"}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Directory){
		"no password": func(d *Directory) { d.Password = "" },
		"no base":     func(d *Directory) { d.Base = "" },
		"web address": func(d *Directory) { d.URL = "https://lldap" },
		"not a DN":    func(d *Directory) { d.BindDN = "dewey" },
	} {
		bad := good
		change(&bad)
		if bad.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
