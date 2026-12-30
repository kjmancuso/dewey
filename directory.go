package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/go-ldap/ldap/v3"
)

const (
	directoryTimeout  = 5 * time.Second
	directoryInterval = 15 * time.Minute
)

// ErrDirectory means the directory couldn't be asked, so the password was
// neither right nor wrong.
var ErrDirectory = errors.New("the sign-in directory isn't available")

// ErrNoAccess means the password was right, but the user isn't in a group that
// may use Dewey.
var ErrNoAccess = errors.New("not in a group that may use Dewey")

// Directory checks passwords against an LDAP server, such as LLDAP.
type Directory struct {
	URL        string // ldap://host:3890 or ldaps://host:6360
	Base       string // where users are searched for
	BindDN     string // the account that searches
	Password   string
	AdminGroup string // members are admins; may be empty
	UserGroup  string // if set, only its members and admins may sign in
}

// DirectoryUser is a user as the directory describes them.
type DirectoryUser struct {
	Username  string
	IsAdmin   bool
	HasAccess bool
	dn        string
}

// Validate reports missing or malformed settings.
func (d *Directory) Validate() error {
	if d.Base == "" || d.BindDN == "" || d.Password == "" {
		return errors.New("-ldap-url also needs -ldap-base, -ldap-bind-dn and the DEWEY_LDAP_PASSWORD environment variable")
	}
	if !strings.HasPrefix(d.URL, "ldap://") && !strings.HasPrefix(d.URL, "ldaps://") {
		return fmt.Errorf("-ldap-url %q: must start with ldap:// or ldaps://", d.URL)
	}
	for _, dn := range []string{d.Base, d.BindDN} {
		if _, err := ldap.ParseDN(dn); err != nil {
			return fmt.Errorf("LDAP name %q: %w", dn, err)
		}
	}
	return nil
}

// connect opens a connection signed in as the searching account.
func (d *Directory) connect() (*ldap.Conn, error) {
	conn, err := ldap.DialURL(d.URL, ldap.DialWithDialer(&net.Dialer{Timeout: directoryTimeout}))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDirectory, err)
	}
	conn.SetTimeout(directoryTimeout)
	if err := conn.Bind(d.BindDN, d.Password); err != nil {
		conn.Close()
		return nil, fmt.Errorf("%w: signing in as %s: %v", ErrDirectory, d.BindDN, err)
	}
	return conn, nil
}

// find looks a user up by username, and returns ErrNotFound if there is none.
func (d *Directory) find(conn *ldap.Conn, username string) (DirectoryUser, error) {
	res, err := conn.Search(ldap.NewSearchRequest(d.Base, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases,
		2, int(directoryTimeout.Seconds()), false,
		"(uid="+ldap.EscapeFilter(username)+")", []string{"uid", "memberOf"}, nil))
	if ldap.IsErrorWithCode(err, ldap.LDAPResultNoSuchObject) {
		return DirectoryUser{}, ErrNotFound
	} else if err != nil {
		return DirectoryUser{}, fmt.Errorf("%w: searching: %v", ErrDirectory, err)
	}
	if len(res.Entries) == 0 {
		if err := d.checkAccess(conn); err != nil {
			return DirectoryUser{}, err
		}
		return DirectoryUser{}, ErrNotFound
	}
	entry := res.Entries[0]
	uid := entry.GetEqualFoldAttributeValue("uid")
	if len(res.Entries) > 1 || uid == "" {
		return DirectoryUser{}, fmt.Errorf("%w: no single user matches the username", ErrDirectory)
	}
	groups := entry.GetEqualFoldAttributeValues("memberOf")
	u := DirectoryUser{Username: uid, dn: entry.DN, IsAdmin: inGroup(groups, d.AdminGroup)}
	u.HasAccess = d.UserGroup == "" || u.IsAdmin || inGroup(groups, d.UserGroup)
	return u, nil
}

// checkAccess returns an error if the searching account can't see anyone else.
// LLDAP does that to accounts without the right group. It gives no error, so
// everybody would seem to be missing from the directory.
func (d *Directory) checkAccess(conn *ldap.Conn) error {
	res, err := conn.Search(ldap.NewSearchRequest(d.Base, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases,
		2, int(directoryTimeout.Seconds()), false, "(uid=*)", []string{"uid"}, nil))
	if ldap.IsErrorWithCode(err, ldap.LDAPResultSizeLimitExceeded) {
		return nil // there are more than two
	} else if err != nil {
		return fmt.Errorf("%w: searching: %v", ErrDirectory, err)
	}
	self, err := ldap.ParseDN(d.BindDN)
	if err != nil {
		return err
	}
	for _, entry := range res.Entries {
		if dn, err := ldap.ParseDN(entry.DN); err == nil && !dn.EqualFold(self) {
			return nil
		}
	}
	return fmt.Errorf("%w: %s can't see any other users in %s; it may need permission to search (in LLDAP, the lldap_strict_readonly group)",
		ErrDirectory, d.BindDN, d.Base)
}

func inGroup(groups []string, name string) bool {
	return name != "" && slices.ContainsFunc(groups, func(g string) bool {
		return strings.EqualFold(commonName(g), name)
	})
}

// commonName returns x from a name like "cn=x,ou=groups,dc=example,dc=com".
func commonName(name string) string {
	dn, err := ldap.ParseDN(name)
	if err != nil || len(dn.RDNs) == 0 {
		return ""
	}
	first := dn.RDNs[0].Attributes[0]
	if !strings.EqualFold(first.Type, "cn") {
		return ""
	}
	return first.Value
}

// Authenticate checks a password. It returns ErrBadPassword if the username or
// password is wrong, ErrNoAccess if they are right but the user isn't allowed in,
// and ErrDirectory if that couldn't be found out.
func (d *Directory) Authenticate(username, password string) (DirectoryUser, error) {
	if username == "" || password == "" { // LDAP servers may accept an empty password as anonymous
		return DirectoryUser{}, ErrBadPassword
	}
	conn, err := d.connect()
	if err != nil {
		return DirectoryUser{}, err
	}
	defer conn.Close()
	u, err := d.find(conn, username)
	if errors.Is(err, ErrNotFound) {
		return DirectoryUser{}, ErrBadPassword
	} else if err != nil {
		return DirectoryUser{}, err
	}
	if err := conn.Bind(u.dn, password); ldap.IsErrorWithCode(err, ldap.LDAPResultInvalidCredentials) {
		return DirectoryUser{}, ErrBadPassword
	} else if err != nil {
		return DirectoryUser{}, fmt.Errorf("%w: checking a password: %v", ErrDirectory, err)
	}
	if !u.HasAccess {
		return DirectoryUser{}, ErrNoAccess
	}
	return u, nil
}

// Sync applies directory changes to Dewey's users: people who were removed, from
// the directory or the user group, are signed out, and admins follow the admin group.
func (d *Directory) Sync(store *Store, log *slog.Logger) error {
	users, err := store.Users()
	if err != nil {
		return err
	}
	conn, err := d.connect() // even with nobody to check, to report bad settings
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := d.checkAccess(conn); err != nil { // before taking anyone for removed
		return err
	}
	for _, u := range users {
		if !u.Directory {
			continue
		}
		found, err := d.find(conn, u.Username)
		if errors.Is(err, ErrNotFound) || err == nil && !found.HasAccess {
			signedOut, revokeErr := store.RevokeDirectoryUser(u.ID)
			if revokeErr != nil {
				return revokeErr
			}
			if signedOut {
				log.Warn("signed out a user who no longer has access", "user", u.Username, "in_directory", err == nil)
			}
			continue
		} else if err != nil {
			return err
		}
		if found.IsAdmin != u.IsAdmin {
			if err := store.SetDirectoryAdmin(u.ID, found.IsAdmin); err != nil {
				return err
			}
			log.Info("admin rights changed in the directory", "user", u.Username, "admin", found.IsAdmin)
		}
	}
	return nil
}

// KeepSynced syncs now and then regularly, until ctx is done.
func (d *Directory) KeepSynced(ctx context.Context, store *Store, log *slog.Logger) {
	ticker := time.NewTicker(directoryInterval)
	defer ticker.Stop()
	for {
		if err := d.Sync(store, log); err != nil {
			log.Error("couldn't check the directory", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// authenticate checks a password against Dewey's own accounts and the directory.
// Like Store.Authenticate, ErrBadPassword comes with the user it was wrong for.
//
// Dewey's own admin is tried first and never depends on the directory, so there
// is a way in when it is down. Other accounts belong to the directory from the
// first time someone signs in with their directory password.
func (s *Server) authenticate(username, password string) (User, error) {
	u, localErr := s.store.Authenticate(username, password)
	if localErr != nil && !errors.Is(localErr, ErrBadPassword) {
		return User{}, localErr
	}
	if s.directory == nil || localErr == nil && u.IsAdmin {
		return u, localErr
	}
	// Until the admin account exists, nobody may take its place.
	if ready, err := s.store.HasUsers(); err != nil || !ready {
		return User{}, cmp.Or(err, localErr)
	}
	found, err := s.directory.Authenticate(username, password)
	switch {
	case err == nil:
		return s.store.SaveDirectoryUser(found.Username, found.IsAdmin)
	case errors.Is(err, ErrBadPassword), errors.Is(err, ErrNoAccess) && localErr == nil:
		return u, localErr
	case localErr == nil:
		s.log.Error("couldn't check the directory, so used Dewey's own password", "err", err)
		return u, nil
	}
	return u, err
}
