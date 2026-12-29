package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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
	srv := httptest.NewServer(NewServer(store, lib))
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
		c.who.do("POST", "/api/scan", nil, c.want, nil)
	}
	anon.do("GET", "/api/books", nil, 401, nil)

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
	if old == schema {
		t.Fatal("schema has no client column to remove")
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
	srv := httptest.NewServer(NewServer(store, lib))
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
