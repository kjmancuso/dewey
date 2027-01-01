package main

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"
)

type client struct {
	t    *testing.T
	base string
	http *http.Client
}

func newClient(t *testing.T, base string) *client {
	jar, _ := cookiejar.New(nil)
	return &client{t, base, &http.Client{Jar: jar}}
}

// do sends a request, checks the status, and decodes the response into out.
func (c *client) do(method, path string, body any, want int, out any) {
	c.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			c.t.Fatal(err)
		}
	}
	req, _ := http.NewRequest(method, c.base+path, &buf)
	res, err := c.http.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if res.StatusCode != want {
		c.t.Fatalf("%s %s: got %d, want %d: %s", method, path, res.StatusCode, want, data)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			c.t.Fatal(err)
		}
	}
}

func writeFiles(t *testing.T, root string, names ...string) {
	t.Helper()
	for _, n := range names {
		p := filepath.Join(root, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("0123456789"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func newTestServer(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeFiles(t, root, "Emma/01.mp3", "Emma/02.mp3")
	lib, err := NewLibrary(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.Scan(); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	srv := httptest.NewServer(NewServer(store, lib, slog.New(slog.DiscardHandler), nil, nil))
	t.Cleanup(srv.Close)
	return srv.URL
}

type save struct {
	Progress
	Client string `json:"client"`
	Claim  bool   `json:"claim"`
}

func creds(name, password string) credentials { return credentials{name, password} }

func TestAccounts(t *testing.T) {
	t.Parallel()
	url := newTestServer(t)
	admin, bob, anon := newClient(t, url), newClient(t, url), newClient(t, url)

	var first, second User
	admin.do("POST", "/api/setup", creds("kay", "short"), 400, nil)
	admin.do("POST", "/api/setup", creds("kay", "password1"), 200, &first)
	if !first.IsAdmin {
		t.Fatal("first user is not admin")
	}
	anon.do("POST", "/api/setup", creds("eve", "password1"), 409, nil)

	admin.do("POST", "/api/users", creds("bob", "password2"), 201, &second)
	if second.IsAdmin {
		t.Fatal("second user is admin")
	}
	admin.do("POST", "/api/users", creds("BOB", "password2"), 409, nil)

	bob.do("POST", "/api/login", creds("bob", "wrong-password"), 403, nil)
	bob.do("POST", "/api/login", creds("bob", "password2"), 200, nil)

	// Only the admin may manage users.
	adminPath := fmt.Sprintf("/api/users/%d", first.ID)
	bobPath := fmt.Sprintf("/api/users/%d", second.ID)
	for _, c := range []struct {
		who  *client
		want int
	}{{bob, 403}, {anon, 401}} {
		c.who.do("GET", "/api/users", nil, c.want, nil)
		c.who.do("POST", "/api/users", creds("x", "password3"), c.want, nil)
		c.who.do("DELETE", adminPath, nil, c.want, nil)
		c.who.do("PUT", adminPath+"/password", map[string]string{"password": "password3"}, c.want, nil)
		c.who.do("GET", adminPath+"/logins", nil, c.want, nil)
		c.who.do("POST", "/api/scan", nil, c.want, nil)
	}
	anon.do("GET", "/api/books", nil, 401, nil)
	anon.do("GET", "/api/version", nil, 401, nil)
	bob.do("GET", "/api/version", nil, 200, nil)

	// The admin account itself can't be deleted or reset through this route.
	admin.do("DELETE", adminPath, nil, 404, nil)
	admin.do("PUT", adminPath+"/password", map[string]string{"password": "password3"}, 404, nil)

	// A reset signs the user out and replaces the password.
	admin.do("PUT", bobPath+"/password", map[string]string{"password": "password4"}, 204, nil)
	bob.do("GET", "/api/books", nil, 401, nil)
	bob.do("POST", "/api/login", creds("bob", "password2"), 403, nil)
	bob.do("POST", "/api/login", creds("bob", "password4"), 200, nil)

	// Changing your own password needs the current one.
	bob.do("PUT", "/api/password", map[string]string{"current": "nope", "new": "password5"}, 403, nil)
	bob.do("PUT", "/api/password", map[string]string{"current": "password4", "new": "password5"}, 200, nil)
	bob.do("GET", "/api/books", nil, 200, nil)

	admin.do("DELETE", bobPath, nil, 204, nil)
	bob.do("GET", "/api/books", nil, 401, nil)
	bob.do("POST", "/api/login", creds("bob", "password5"), 403, nil)

	admin.do("POST", "/api/logout", nil, 204, nil)
	admin.do("GET", "/api/users", nil, 401, nil)
}

func TestLoginRateLimit(t *testing.T) {
	t.Parallel()
	c := newClient(t, newTestServer(t))
	c.do("POST", "/api/setup", creds("kay", "password1"), 200, nil)
	for range maxAttempts {
		c.do("POST", "/api/login", creds("kay", "wrong"), 403, nil)
	}
	c.do("POST", "/api/login", creds("kay", "password1"), 429, nil)
}

func TestCrossSiteRequestsAreRejected(t *testing.T) {
	t.Parallel()
	url := newTestServer(t)
	req, _ := http.NewRequest("POST", url+"/api/logout", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatalf("got %d, want 403", res.StatusCode)
	}
}

func TestProgressIsPerUserAndSurvivesSessions(t *testing.T) {
	t.Parallel()
	url := newTestServer(t)
	admin, bob := newClient(t, url), newClient(t, url)
	admin.do("POST", "/api/setup", creds("kay", "password1"), 200, nil)
	admin.do("POST", "/api/users", creds("bob", "password2"), 201, nil)
	bob.do("POST", "/api/login", creds("bob", "password2"), 200, nil)

	type item struct {
		ID       string
		Tracks   []Track
		Progress *Progress
	}
	list := func(c *client) item {
		t.Helper()
		var items []item
		c.do("GET", "/api/books", nil, 200, &items)
		if len(items) != 1 {
			t.Fatalf("got %d books, want 1", len(items))
		}
		return items[0]
	}

	b := list(admin)
	path := "/api/books/" + b.ID + "/progress"
	track := b.Tracks[1].ID
	admin.do("PUT", path, save{Progress{TrackID: b.Tracks[0].ID, Position: 5}, "a", false}, 200, nil)
	admin.do("PUT", path, save{Progress{TrackID: track, Position: 123.5, Duration: 600}, "a", false}, 200, nil)
	admin.do("PUT", path, save{Progress{TrackID: "nope", Position: 1}, "a", false}, 400, nil)
	admin.do("PUT", path, save{Progress{TrackID: track, Position: -1}, "a", false}, 400, nil)
	admin.do("PUT", "/api/books/nope/progress", save{Progress{TrackID: track}, "a", false}, 404, nil)

	if p := list(bob).Progress; p != nil {
		t.Fatalf("bob sees someone else's progress: %+v", p)
	}
	admin.do("POST", "/api/logout", nil, 204, nil)
	admin.do("POST", "/api/login", creds("kay", "password1"), 200, nil)
	if p := list(admin).Progress; p == nil || p.TrackID != track || p.Position != 123.5 || p.Duration != 600 {
		t.Fatalf("progress not restored: %+v", p)
	}
}

func TestAudioSupportsRanges(t *testing.T) {
	t.Parallel()
	url := newTestServer(t)
	c := newClient(t, url)
	c.do("POST", "/api/setup", creds("kay", "password1"), 200, nil)
	var books []Book
	c.do("GET", "/api/books", nil, 200, &books)
	path := url + "/api/books/" + books[0].ID + "/tracks/" + books[0].Tracks[0].ID

	req, _ := http.NewRequest("GET", path, nil)
	req.Header.Set("Range", "bytes=4-6")
	res, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 206 || string(body) != "456" || res.Header.Get("Content-Type") != "audio/mpeg" {
		t.Fatalf("got %d %q %q", res.StatusCode, body, res.Header.Get("Content-Type"))
	}
	newClient(t, url).do("GET", "/api/books/"+books[0].ID+"/tracks/"+books[0].Tracks[0].ID, nil, 401, nil)
}

func TestScanGroupsFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFiles(t, root,
		"Single.m4b",
		"Loose.mp3",
		"Austen/Emma/Chapter 10.mp3", "Austen/Emma/Chapter 2.mp3", "Austen/Emma/cover.jpg", "Austen/Emma/notes.txt",
		"Dracula/CD 1/01.mp3", "Dracula/CD 2/01.mp3",
		"King/It.m4b", "King/Misery.m4b",
		".hidden/x.mp3", "Austen/Emma/._Chapter 2.mp3",
	)
	lib, err := NewLibrary(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.Scan(); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range lib.Books() {
		got = append(got, fmt.Sprintf("%s:%d", b.Title, len(b.Tracks)))
		if b.Title == "Emma" {
			if b.Tracks[0].Title != "Chapter 2" || !b.HasCover {
				t.Errorf("Emma: %+v", b)
			}
		}
	}
	want := []string{"Dracula:2", "Emma:2", "It:1", "Loose:1", "Misery:1", "Single:1"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestNaturalCompare(t *testing.T) {
	t.Parallel()
	got := []string{"ch 10", "Ch 2", "ch 02b", "a", "ch 1", ""}
	slices.SortFunc(got, naturalCompare)
	want := []string{"", "a", "ch 1", "Ch 2", "ch 02b", "ch 10"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
}

func TestOnlyTheActiveDeviceMovesProgress(t *testing.T) {
	t.Parallel()
	c := newClient(t, newTestServer(t))
	c.do("POST", "/api/setup", creds("kay", "password1"), 200, nil)
	var books []Book
	c.do("GET", "/api/books", nil, 200, &books)
	path := "/api/books/" + books[0].ID + "/progress"
	put := func(client string, claim bool, pos float64, want int) (res struct{ UpdatedAt int64 }) {
		t.Helper()
		c.do("PUT", path, save{Progress{TrackID: books[0].Tracks[0].ID, Position: pos}, client, claim}, want, &res)
		return res
	}
	var p *Progress
	c.do("GET", path, nil, 200, &p)
	if p != nil {
		t.Fatalf("unexpected progress %+v", p)
	}

	put("", false, 1, 400)
	last := put("laptop", false, 10, 200)
	for i := range 20 { // versions must increase even within one millisecond
		next := put("laptop", false, float64(11+i), 200)
		if next.UpdatedAt <= last.UpdatedAt {
			t.Fatalf("version went from %d to %d", last.UpdatedAt, next.UpdatedAt)
		}
		last = next
	}
	put("phone", false, 5, 409) // the phone hasn't pressed play
	put("phone", true, 100, 200)
	put("laptop", false, 31, 409) // the laptop's tab is now out of date
	put("phone", false, 105, 200)
	c.do("GET", path, nil, 200, &p)
	if p == nil || p.Position != 105 {
		t.Fatalf("got %+v, want position 105", p)
	}
}

func TestUpgradesOldDatabase(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(schema, "\tclient     TEXT NOT NULL DEFAULT '',\n", "", 1)
	old = strings.Replace(old, ",\n	directory     INTEGER NOT NULL DEFAULT 0", "", 1)
	if strings.Contains(old, "client ") || strings.Contains(old, "directory") {
		t.Fatal("the old schema still has the new columns")
	}
	if _, err := db.Exec(old + `;
		INSERT INTO users (id, username, password_hash, created_at) VALUES (1, 'kay', '', 0);
		INSERT INTO progress VALUES (1, 'book', 'track', 42, 60, 0, 1000)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	for range 2 { // upgrading twice must be harmless
		s, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		p, err := s.Progress(1)
		if err != nil || p["book"] == nil || p["book"].Position != 42 {
			t.Fatalf("progress lost: %v %v", p, err)
		}
		s.Close()
	}
}

func TestReadChapters(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("testdata/chapters.m4b")
	if err != nil {
		t.Fatal(err)
	}
	want := []Chapter{{"Prologue", 0}, {"The Lösŝ of the Diamond", 20}, {"Epilogue", 45.5}}
	read := func(b []byte) []Chapter { return readChapters(bytes.NewReader(b), int64(len(b))) }
	without := func(kinds ...string) []byte { // renames boxes so they are ignored
		out := bytes.Clone(data)
		for _, k := range kinds {
			if !bytes.Contains(out, []byte(k)) {
				t.Fatalf("test file has no %s box", k)
			}
			out = bytes.ReplaceAll(out, []byte(k), []byte("free"))
		}
		return out
	}
	for name, file := range map[string][]byte{
		"both": data, "text track only": without("chpl"), "chpl only": without("tref"),
	} {
		if got := read(file); !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}
	if got := read(without("chpl", "tref")); got != nil {
		t.Errorf("no chapters: got %v", got)
	}
	// Damaged files must not panic or hang.
	for i := range data {
		read(data[:i])
		bad := bytes.Clone(data)
		bad[i] ^= 0xFF
		read(bad)
	}
}

func TestProbes(t *testing.T) {
	t.Parallel()
	lib, err := NewLibrary(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewServer(store, lib, slog.New(slog.DiscardHandler), nil, nil))
	defer srv.Close()
	c := newClient(t, srv.URL)

	c.do("GET", "/livez", nil, 200, nil)
	c.do("GET", "/healthz", nil, 503, nil) // not scanned yet
	if err := lib.Scan(); err != nil {     // finds nothing, which is fine
		t.Fatal(err)
	}
	c.do("GET", "/healthz", nil, 200, nil)

	store.Close() // stands in for broken storage: not ready, but still alive
	c.do("GET", "/healthz", nil, 503, nil)
	c.do("GET", "/livez", nil, 200, nil)
}

func TestDownload(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFiles(t, root, "Zoë.mp3", "Dracula/CD 1/01.mp3", "Dracula/CD 2/01.mp3", "Austen/Emma/1.mp3", "Austen/Emma/2.mp3")
	lib, err := NewLibrary(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.Scan(); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	srv := httptest.NewServer(NewServer(store, lib, slog.New(slog.DiscardHandler), nil, nil))
	defer srv.Close()
	c := newClient(t, srv.URL)
	c.do("POST", "/api/setup", creds("kay", "password1"), 200, nil)

	wants := map[string]struct {
		file    string
		entries []string
	}{
		"Zoë":     {"Zoë.mp3", nil},
		"Dracula": {"Dracula.zip", []string{"CD 1/01.mp3", "CD 2/01.mp3"}},
		"Emma":    {"Emma.zip", []string{"1.mp3", "2.mp3"}},
	}
	for _, b := range lib.Books() {
		want := wants[b.Title]
		url := "/api/books/" + b.ID + "/download"
		newClient(t, srv.URL).do("GET", url, nil, 401, nil)
		res, err := c.http.Get(srv.URL + url)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("%s: %d %v", b.Title, res.StatusCode, err)
		}
		_, params, err := mime.ParseMediaType(res.Header.Get("Content-Disposition"))
		if err != nil || params["filename"] != want.file {
			t.Errorf("%s: file name %q, want %q (%v)", b.Title, params["filename"], want.file, err)
		}
		if want.entries == nil {
			if string(body) != "0123456789" {
				t.Errorf("%s: got %q", b.Title, body)
			}
			continue
		}
		z, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, f := range z.File {
			names = append(names, f.Name)
			r, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			if data, err := io.ReadAll(r); err != nil || string(data) != "0123456789" {
				t.Errorf("%s: %q %v", f.Name, data, err)
			}
		}
		if !slices.Equal(names, want.entries) {
			t.Errorf("%s: got %v, want %v", b.Title, names, want.entries)
		}
	}

	// A file that has disappeared is an error, not a partial ZIP.
	if err := os.Remove(filepath.Join(root, "Dracula/CD 2/01.mp3")); err != nil {
		t.Fatal(err)
	}
	for _, b := range lib.Books() {
		if b.Title == "Dracula" {
			c.do("GET", "/api/books/"+b.ID+"/download", nil, 404, nil)
		}
	}
}

func TestSafeFileName(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"Emma": "Emma", "2001: A/B?": "2001_ A_B_", "../..": "_", "...": "audiobook", "Zoë": "Zoë",
	} {
		if got := safeFileName(in); got != want {
			t.Errorf("safeFileName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLogs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFiles(t, root, "Emma/01.mp3", "Emma/02.mp3")
	lib, err := NewLibrary(root)
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var out bytes.Buffer
	srv := httptest.NewServer(NewServer(store, lib, slog.New(slog.NewTextHandler(&out, nil)), nil, nil))
	c := newClient(t, srv.URL)

	c.do("GET", "/healthz", nil, 503, nil)
	c.do("GET", "/healthz", nil, 503, nil)
	if err := lib.Scan(); err != nil {
		t.Fatal(err)
	}
	c.do("GET", "/healthz", nil, 200, nil)
	c.do("GET", "/livez", nil, 200, nil)
	c.do("POST", "/api/setup", creds("kay", "sesame-one"), 200, nil)
	var bob User
	c.do("POST", "/api/users", creds("bob\nlevel=ERROR msg=forged", "sesame-two"), 201, &bob)
	c.do("PUT", fmt.Sprintf("/api/users/%d/password", bob.ID), map[string]string{"password": "sesame-three"}, 204, nil)
	c.do("DELETE", fmt.Sprintf("/api/users/%d", bob.ID), nil, 204, nil)
	b := lib.Books()[0]
	path := "/api/books/" + b.ID
	c.do("PUT", path+"/progress", save{Progress{TrackID: b.Tracks[0].ID, Position: 7}, "a", true}, 200, nil)
	c.do("PUT", path+"/progress", save{Progress{TrackID: b.Tracks[0].ID, Position: 8}, "a", false}, 200, nil)
	c.do("PUT", path+"/progress", save{Progress{TrackID: b.Tracks[0].ID, Position: 9}, "b", false}, 409, nil)
	c.do("GET", path+"/tracks/"+b.Tracks[0].ID, nil, 200, nil)
	c.do("GET", path+"/download", nil, 200, nil)
	c.do("POST", "/api/logout", nil, 204, nil)
	c.do("POST", "/api/login", creds("kay", "sesame-four"), 403, nil)
	c.do("POST", "/api/login", creds("sesame-five", "x"), 403, nil)
	c.do("POST", "/api/login", creds("kay", "sesame-one"), 200, nil)
	u, _ := http.NewRequest("GET", srv.URL, nil)
	cookies := c.http.Jar.Cookies(u.URL)
	srv.Close() // waits until the last request has been logged
	got := out.String()

	for _, want := range []string{
		`msg="created the first account" user=kay`, `msg="added a user" user=kay`, `msg="reset a password" user=kay`,
		`msg="deleted a user" user=kay`, `msg="started playing" user=kay book=Emma position=7`,
		`msg="downloading a book" user=kay book=Emma`, `msg="signed out" user=kay`, `msg="signed in" user=kay`,
		`level=WARN msg="wrong username or password" user=kay`, `user=(unknown)`, `status=409`,
		`reason="this book is now playing on another device"`, `level=INFO msg=ready`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the log lacks %s", want)
		}
	}
	for _, not := range []string{"sesame", "/livez", "/healthz", "/tracks/", "\nlevel=ERROR msg=forged"} {
		if strings.Contains(got, not) {
			t.Errorf("the log contains %q", not)
		}
	}
	for what, want := range map[string]int{"not ready": 1, "started playing": 1, "/progress": 1} {
		if n := strings.Count(got, what); n != want {
			t.Errorf("%q was logged %d times, want %d", what, n, want)
		}
	}
	if len(cookies) == 0 || strings.Contains(got, cookies[0].Value) {
		t.Error("no session cookie, or the log contains it")
	}
	if t.Failed() {
		t.Log(got)
	}
}

// describeBooks renders groups as "series #number title [files]".
func describeBooks(files []string, albums map[string]string) []string {
	var out []string
	for _, g := range groupFiles(files, func(f string) string { return albums[f] }) {
		s := fmt.Sprintf("[%s]", strings.Join(g.files, ", "))
		if g.series != "" {
			s = fmt.Sprintf("%s #%s %s %s", g.series, g.number, g.title, s)
		}
		out = append(out, s)
	}
	return out
}

func TestGroupFiles(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		files  []string
		albums map[string]string
		want   []string
	}{
		"single-file books": {
			files: []string{"S/01 - A.m4b", "S/1.5 - B.m4b", "S/Book 2 - C.m4b", "S/03-D.m4b", "S/4. E.m4b"},
			// The series as the album must not merge the books.
			albums: map[string]string{"S/01 - A.m4b": "S", "S/1.5 - B.m4b": "S"},
			want: []string{"S #1 A [S/01 - A.m4b]", "S #1.5 B [S/1.5 - B.m4b]", "S #2 C [S/Book 2 - C.m4b]",
				"S #3 D [S/03-D.m4b]", "S #4 E [S/4. E.m4b]"},
		},
		"multi-file books": {
			files: []string{"S/1 - A/1 - x.mp3", "S/1 - A/2 - y.mp3", "S/2. B/1 - x.m4b", "S/2. B/2 - y.m4b"},
			want:  []string{"S #1 A [S/1 - A/1 - x.mp3, S/1 - A/2 - y.mp3]", "S #2 B [S/2. B/1 - x.m4b, S/2. B/2 - y.m4b]"},
		},
		"mixed, below an author, with discs": {
			files: []string{"Au/S/1 - A.mp3", "Au/S/2 - B/CD 1/1.mp3", "Au/S/2 - B/CD 2/1.mp3"},
			want:  []string{"Au/S #1 A [Au/S/1 - A.mp3]", "Au/S #2 B [Au/S/2 - B/CD 1/1.mp3, Au/S/2 - B/CD 2/1.mp3]"},
		},
		"mp3 books with their own albums": {
			files:  []string{"S/1 - A.mp3", "S/2 - B.mp3"},
			albums: map[string]string{"S/1 - A.mp3": "A", "S/2 - B.mp3": "B"},
			want:   []string{"S #1 A [S/1 - A.mp3]", "S #2 B [S/2 - B.mp3]"},
		},
		"mp3 chapters sharing an album": {
			files:  []string{"Emma/1 - x.mp3", "Emma/2 - y.mp3"},
			albums: map[string]string{"Emma/1 - x.mp3": "Emma", "Emma/2 - y.mp3": "Emma"},
			want:   []string{"[Emma/1 - x.mp3, Emma/2 - y.mp3]"},
		},
		"mp3 chapters without tags":         {files: []string{"Emma/1 - x.mp3", "Emma/2 - y.mp3"}, want: []string{"[Emma/1 - x.mp3, Emma/2 - y.mp3]"}},
		"first mp3 book of a series":        {files: []string{"S/1 - A.mp3"}, want: []string{"S #1 A [S/1 - A.mp3]"}},
		"folder named after its only file":  {files: []string{"Emma/1 - Emma.mp3"}, want: []string{"[Emma/1 - Emma.mp3]"}},
		"a year or title is not a number":   {files: []string{"O/1984.m4b", "O/1949 - Nineteen.m4b", "K/11.22.63.m4b"}, want: []string{"[O/1984.m4b]", "[O/1949 - Nineteen.m4b]", "[K/11.22.63.m4b]"}},
		"numbers in the root are no series": {files: []string{"1 - A.m4b", "2 - B/1.mp3"}, want: []string{"[1 - A.m4b]", "[2 - B/1.mp3]"}},
	} {
		if got := describeBooks(c.files, c.albums); !slices.Equal(got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, c.want)
		}
	}
}

func TestSeriesOrderAndNames(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFiles(t, root, "Aaa.mp3", "S/10 - Ten.m4b", "S/2 - Two/1 - Start.mp3", "S/2 - Two/Chapter 2 - End.mp3",
		"S/1.5 - Half.m4b", "S/1.5 - Half.jpg", "B/1 - One.m4b")
	lib, err := NewLibrary(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.Scan(); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range lib.Books() {
		s := b.Series + "|" + b.Number + "|" + b.Title
		if len(b.Tracks) > 1 {
			for _, tr := range b.Tracks {
				s += "|" + tr.Title
			}
		}
		if b.HasCover {
			s += "|cover"
		}
		got = append(got, s)
	}
	want := []string{"B|1|One", "S|1.5|Half|cover", "S|2|Two|Start|End", "S|10|Ten", "||Aaa"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestProgressSurvivesRegrouping(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFiles(t, root, "S/1 - A.mp3", "S/2 - B.mp3") // one book with two chapters
	lib, err := NewLibrary(root)
	if err != nil {
		t.Fatal(err)
	}
	scan := func() []*Book {
		t.Helper()
		if err := lib.Scan(); err != nil {
			t.Fatal(err)
		}
		return lib.Books()
	}
	books := scan()
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	srv := httptest.NewServer(NewServer(store, lib, slog.New(slog.DiscardHandler), nil, nil))
	defer srv.Close()
	c := newClient(t, srv.URL)
	c.do("POST", "/api/setup", creds("kay", "password1"), 200, nil)
	track := books[0].Tracks[1].ID
	c.do("PUT", "/api/books/"+books[0].ID+"/progress", save{Progress{TrackID: track, Position: 42}, "a", false}, 200, nil)

	writeFiles(t, root, "S/3 - C.m4b") // reveals that these are books of a series
	if books = scan(); len(books) != 3 {
		t.Fatalf("got %d books, want 3", len(books))
	}
	progress := func(b *Book) (p *Progress) {
		t.Helper()
		c.do("GET", "/api/books/"+b.ID+"/progress", nil, 200, &p)
		return p
	}
	if p := progress(books[0]); p != nil {
		t.Errorf("book 1 has progress %+v", p)
	}
	if p := progress(books[1]); p == nil || p.Position != 42 {
		t.Fatalf("book 2 lost its progress: %+v", p)
	}
	c.do("PUT", "/api/books/"+books[1].ID+"/progress", save{Progress{TrackID: track, Position: 50}, "b", false}, 200, nil)
	if p := progress(books[1]); p == nil || p.Position != 50 {
		t.Fatalf("new progress not used: %+v", p)
	}
}

func TestDescribeBuild(t *testing.T) {
	t.Parallel()
	git := func(modified string) []debug.BuildSetting {
		return []debug.BuildSetting{
			{Key: "vcs.revision", Value: "c0f1cee1234567890"},
			{Key: "vcs.time", Value: "2026-12-29T01:46:19Z"},
			{Key: "vcs.modified", Value: modified},
		}
	}
	for _, c := range []struct {
		main     string
		settings []debug.BuildSetting
		want     string
	}{
		{"v1.2.0", git("false"), "v1.2.0 (c0f1cee, 2026-12-29)"},
		{"v0.0.0-20261229014619-c0f1cee12345", git("false"), "c0f1cee, 2026-12-29"},
		{"v1.2.1-0.20261229014619-c0f1cee12345+dirty", git("true"), "c0f1cee, 2026-12-29, with uncommitted changes"},
		{"v1.3.0-beta.1", nil, "v1.3.0-beta.1"},
		{"(devel)", nil, "unknown version"},
	} {
		if got := describeBuild(&debug.BuildInfo{Main: debug.Module{Version: c.main}, Settings: c.settings}); got != c.want {
			t.Errorf("%q: got %q, want %q", c.main, got, c.want)
		}
	}
}

func TestLoginHistory(t *testing.T) {
	t.Parallel()
	lib, err := NewLibrary(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	srv := httptest.NewServer(NewServer(store, lib, slog.New(slog.DiscardHandler), nil, nil))
	defer srv.Close()
	admin, bob := newClient(t, srv.URL), newClient(t, srv.URL)
	var kay, b User
	admin.do("POST", "/api/setup", creds("kay", "password1"), 200, &kay)
	admin.do("POST", "/api/users", creds("bob", "password2"), 201, &b)
	history := func(id int64) (logins []Login) {
		t.Helper()
		admin.do("GET", fmt.Sprintf("/api/users/%d/logins", id), nil, 200, &logins)
		return logins
	}
	if got := history(b.ID); len(got) != 0 {
		t.Fatalf("bob has never signed in, but has %v", got)
	}
	bob.do("POST", "/api/login", creds("bob", "wrong-password"), 403, nil)
	bob.do("POST", "/api/login", creds("bob", "password2"), 200, nil)
	bob.do("PUT", "/api/password", map[string]string{"current": "password2", "new": "password3"}, 200, nil) // not a sign-in
	if got := history(b.ID); len(got) != 1 || got[0].IP != "127.0.0.1" || time.Since(time.UnixMilli(got[0].At)) > time.Minute {
		t.Fatalf("bob: got %v", got)
	}
	if got := history(kay.ID); len(got) != 1 {
		t.Fatalf("kay: got %v", got)
	}

	for i := range maxLogins + 5 {
		if err := store.RecordLogin(b.ID, fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	if got := history(b.ID); len(got) != maxLogins || got[0].IP != fmt.Sprint(maxLogins+4) {
		t.Fatalf("got %d sign-ins, newest %v", len(got), got[0])
	}
	if got := history(kay.ID); len(got) != 1 {
		t.Fatalf("limiting bob's history changed kay's: %v", got)
	}

	path := fmt.Sprintf("/api/users/%d", b.ID)
	admin.do("DELETE", path, nil, 204, nil)
	admin.do("GET", path+"/logins", nil, 404, nil)
	var left int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM logins WHERE user_id = ?`, b.ID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d sign-ins left after deleting the user (%v)", left, err)
	}
}

func TestClientIP(t *testing.T) {
	t.Parallel()
	proxies, err := parseProxies("10.0.0.0/8, 192.168.1.2,fd00::/8")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		proxies   []netip.Prefix
		remote    string
		forwarded []string
		want      string
	}{
		{nil, "10.1.1.1:5", []string{"203.0.113.9"}, "10.1.1.1"},
		{proxies, "10.1.1.1:5", []string{"203.0.113.9"}, "203.0.113.9"},
		{proxies, "[::ffff:10.1.1.1]:5", []string{"203.0.113.9"}, "203.0.113.9"},
		{proxies, "192.168.1.2:5", []string{"2001:db8::1"}, "2001:db8::1"},
		{proxies, "192.168.1.3:5", []string{"203.0.113.9"}, "192.168.1.3"},         // not a proxy
		{proxies, "10.1.1.1:5", []string{"1.1.1.1, 203.0.113.9"}, "203.0.113.9"},   // first one made up
		{proxies, "10.1.1.1:5", []string{"1.1.1.1", "203.0.113.9"}, "203.0.113.9"}, // likewise, as two headers
		{proxies, "10.1.1.1:5", []string{"203.0.113.9, <script>"}, "10.1.1.1"},     // not an address
		{proxies, "10.1.1.1:5", nil, "10.1.1.1"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		for _, f := range c.forwarded {
			r.Header.Add("X-Forwarded-For", f)
		}
		if got := (&Server{proxies: c.proxies}).clientIP(r); got != c.want {
			t.Errorf("%s forwarding %q: got %s, want %s", c.remote, c.forwarded, got, c.want)
		}
	}
	if _, err := parseProxies("traefik"); err == nil {
		t.Error("accepted a host name")
	}
}

func TestHomeScreenIcon(t *testing.T) {
	t.Parallel()
	res, err := http.Get(newTestServer(t) + "/apple-touch-icon.png") // iOS fetches it without signing in
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); res.StatusCode != 200 || ct != "image/png" {
		t.Fatalf("got %d %s", res.StatusCode, ct)
	}
	img, err := png.Decode(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if size := img.Bounds().Size(); size.X != 180 || size.Y != 180 {
		t.Errorf("size is %v, want 180x180", size)
	}
	// iOS shows transparency as black.
	if o, ok := img.(interface{ Opaque() bool }); !ok || !o.Opaque() {
		t.Error("the icon has transparent parts")
	}
}

func pngData(s string) string { return "\x89PNG\x0D\x0A\x1A\x0A" + s }

// withPicture returns an ID3v2.3 tag holding only a picture.
func withPicture(s string) string {
	frame := "\x00image/png\x00\x03\x00" + pngData(s)
	return "ID3\x03\x00\x00\x00\x00\x00" + string([]byte{byte(len(frame) + 10)}) +
		"APIC\x00\x00\x00" + string([]byte{byte(len(frame))}) + "\x00\x00" + frame
}

func TestTrackCover(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFiles(t, root, "Show/S01E01-01 - Scene 1.mp3", "Show/S01E02-01 - Scene 1.mp3", "Show/cover.png")
	for name, data := range map[string]string{
		"S01E02-01 - Scene 1.mp3": withPicture("episode"),
		"cover.png":               pngData("book"),
	} {
		if err := os.WriteFile(filepath.Join(root, "Show", name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lib, err := NewLibrary(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.Scan(); err != nil {
		t.Fatal(err)
	}
	b := lib.Books()[0]
	for i, want := range []string{pngData("book"), pngData("episode")} {
		data, ctype, err := lib.TrackCover(b, b.Tracks[i])
		if err != nil || string(data) != want || ctype != "image/png" {
			t.Errorf("track %d: got %q %q %v, want %q", i, data, ctype, err, want)
		}
	}
}

func TestParseEpisode(t *testing.T) {
	t.Parallel()
	for rel, want := range map[string]string{
		"D/Season 01/S01E07 - Luck, Like Your Mom/S01E07 - Luck, Like Your Mom - 09 - Scene 7.mp3": "S01E07|Luck, Like Your Mom|Scene 7",
		"D/Season 01/S01E01 - Thank You/S01E01 - Thank You - 02 - Scene 1 - Introduction.mp3":      "S01E01|Thank You|Scene 1 - Introduction",
		"D/S01E05 - Smile. Wave!/S01E05 - Smile. Wave! - 06 - Causewells Sale.mp3":                 "S01E05|Smile. Wave!|Causewells Sale",
		"D/S01E02 - Ayu\u0301dame/S01E02 - Ay\u00fadame - 08 - Scene 7.mp3":                        "S01E02|Ayu\u0301dame|Scene 7",
		"D/S01E02 - Name/03 - Scene 2.mp3":                                                         "S01E02|Name|Scene 2",
		"D/S01E02 - Name/CD 1/03 - Scene 2.mp3":                                                    "S01E02|Name|Scene 2",
		"D/S01E02 - Name - 03 - Scene 2.mp3":                                                       "S01E02|Name|Scene 2",
		"D/S01E02-03 - Scene 2.mp3":                                                                "S01E02||Scene 2",
		"D/s01e02 - Name.mp3":                                                                      "S01E02||Name",
		"D/S01E02.mp3":                                                                             "S01E02||S01E02",
		"D/Bonus/B0 - Wondercrawl.mp3":                                                             "",
	} {
		got := ""
		if episode, name, title, ok := parseEpisode(rel); ok {
			got = episode + "|" + name + "|" + title
		}
		if got != want {
			t.Errorf("%s: got %q, want %q", rel, got, want)
		}
	}
}

func TestSeasons(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFiles(t, root,
		"Show/Bonus/B0 - X.mp3", "Show/Bonus/B1 - Y.mp3",
		"Show/Season 10/S10E01 - Z/S10E01 - Z - 01 - Scene 1.mp3",
		"Show/Season 02/S02E01 - C/S02E01 - C - 01 - Scene 1.mp3",
		"Show/Season 01/S01E02 - B/S01E02 - B - 01 - Scene 1.mp3",
		"Show/Season 01/S01E01 - A/S01E01 - A - 10 - Credits.mp3",
		"Show/Season 01/S01E01 - A/S01E01 - A - 02 - Scene 1.mp3",
		"Flat/S01E01 - A/01 - Start.mp3", "Flat/S01E02 - B/01 - End.mp3")
	lib, err := NewLibrary(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.Scan(); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range lib.Books() {
		s := b.Series + "|" + b.Title
		for _, tr := range b.Tracks {
			s += "|" + tr.Episode + " " + tr.Title
		}
		got = append(got, s)
	}
	want := []string{
		"Show|Season 1|S01E01 Scene 1|S01E01 Credits|S01E02 Scene 1",
		"Show|Season 2|S02E01 Scene 1",
		"Show|Season 10|S10E01 Scene 1",
		"Show|Bonus| B0 - X| B1 - Y",
		"|Flat|S01E01 Start|S01E02 End",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}

	// Progress saved when each episode was a book of its own.
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := NewServer(store, lib, slog.New(slog.DiscardHandler), nil, nil)
	srv := httptest.NewServer(s)
	defer srv.Close()
	c := newClient(t, srv.URL)
	c.do("POST", "/api/setup", creds("kay", "password1"), 200, nil)
	season := lib.Books()[0]
	old := &Book{ID: "old", Tracks: season.Tracks[:2]}
	lib.mu.Lock()
	lib.byID["old"], lib.byTrack[season.Tracks[1].ID] = old, old
	lib.mu.Unlock()
	c.do("PUT", "/api/books/old/progress", save{Progress{TrackID: season.Tracks[1].ID, Position: 9, Duration: 9, Finished: true}, "a", true}, 200, nil)
	if err := lib.Scan(); err != nil {
		t.Fatal(err)
	}
	var p *Progress
	c.do("GET", "/api/books/"+season.ID+"/progress", nil, 200, &p)
	if p == nil || p.Finished || p.TrackID != season.Tracks[2].ID || p.Position != 0 {
		t.Errorf("finished episode: got %+v, want the start of the next one", p)
	}
}

func TestShowCovers(t *testing.T) {
	t.Parallel()
	const s1, s2 = "Show/Season 01/S01E01 - A/", "Show/Season 02/S02E01 - B/"
	for name, c := range map[string]struct {
		art  map[string]string
		want []string // covers of season 1, season 2, bonus, and S02E01
	}{
		"later file": {
			art:  map[string]string{s1 + "01 - x.mp3": withPicture("one"), s2 + "02 - y.mp3": withPicture("two")},
			want: []string{"one", "two", "one", "two"},
		},
		"later file of the extras": {
			art:  map[string]string{s2 + "01 - x.mp3": withPicture("two"), "Show/Bonus/B1 - Y.mp3": withPicture("extra")},
			want: []string{"two", "two", "extra", "two"},
		},
		"image of the show": {
			art:  map[string]string{s1 + "01 - x.mp3": withPicture("one"), "Show/cover.png": pngData("show")},
			want: []string{"one", "show", "show", "show"},
		},
		"none": {want: []string{"", "", "", ""}},
	} {
		root := t.TempDir()
		writeFiles(t, root, s1+"01 - x.mp3", s2+"01 - x.mp3", s2+"02 - y.mp3", "Show/Bonus/B0 - X.mp3", "Show/Bonus/B1 - Y.mp3")
		for rel, data := range c.art {
			if err := os.WriteFile(filepath.Join(root, rel), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		lib, err := NewLibrary(root)
		if err != nil {
			t.Fatal(err)
		}
		if err := lib.Scan(); err != nil {
			t.Fatal(err)
		}
		books := lib.Books()
		var got []string
		add := func(data []byte, _ string, _ error) { got = append(got, strings.TrimPrefix(string(data), pngData(""))) }
		for i, b := range books {
			add(lib.Cover(b))
			if b.HasCover != (got[i] != "") {
				t.Errorf("%s: %s: HasCover is %v", name, b.Title, b.HasCover)
			}
		}
		add(lib.TrackCover(books[1], books[1].Tracks[0]))
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}
