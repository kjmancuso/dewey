package main

import (
	"cmp"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

//go:embed web
var webFiles embed.FS

const sessionCookie = "dewey_session"

type Server struct {
	log     *slog.Logger
	store   *Store
	library *Library
	logins  loginLimiter
	proxies []netip.Prefix // whose X-Forwarded-For to believe
	sick    atomic.Bool    // the last health check failed

	directory *Directory // nil unless LDAP is set up
}

type userHandler func(w http.ResponseWriter, r *http.Request, u User)

func NewServer(store *Store, library *Library, logger *slog.Logger, proxies []netip.Prefix, directory *Directory) http.Handler {
	s := &Server{log: logger, proxies: proxies, store: store, library: library, directory: directory}
	mux := http.NewServeMux()

	static, err := fs.Sub(webFiles, "web")
	if err != nil {
		panic(err)
	}
	mux.Handle("GET /", http.FileServerFS(static))

	mux.HandleFunc("GET /livez", livez)
	mux.HandleFunc("GET /healthz", s.healthz)

	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("POST /api/setup", s.setup)
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.logout)

	// Only for signed-in users: outsiders needn't know which build this is.
	mux.HandleFunc("GET /api/version", s.user(func(w http.ResponseWriter, _ *http.Request, _ User) {
		writeJSON(w, http.StatusOK, map[string]string{"version": version})
	}))
	mux.HandleFunc("PUT /api/password", s.user(s.changeOwnPassword))
	mux.HandleFunc("GET /api/books", s.user(s.listBooks))
	mux.HandleFunc("GET /api/books/{book}/cover", s.user(s.cover))
	mux.HandleFunc("GET /api/books/{book}/tracks/{track}", s.user(s.audio))
	mux.HandleFunc("GET /api/books/{book}/tracks/{track}/cover", s.user(s.trackCover))
	mux.HandleFunc("GET /api/books/{book}/download", s.user(s.download))
	mux.HandleFunc("GET /api/books/{book}/chapters", s.user(s.chapters))
	mux.HandleFunc("GET /api/books/{book}/progress", s.user(s.getProgress))
	mux.HandleFunc("PUT /api/books/{book}/progress", s.user(s.saveProgress))

	mux.HandleFunc("POST /api/scan", s.admin(s.scan))
	mux.HandleFunc("GET /api/users", s.admin(s.listUsers))
	mux.HandleFunc("POST /api/users", s.admin(s.createUser))
	mux.HandleFunc("DELETE /api/users/{id}", s.admin(s.deleteUser))
	mux.HandleFunc("GET /api/users/{id}/logins", s.admin(s.listLogins))
	mux.HandleFunc("PUT /api/users/{id}/password", s.admin(s.resetPassword))

	// Rejects cross-site state-changing requests (CSRF).
	protected := http.NewCrossOriginProtection().Handler(mux)
	return s.logRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
			r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		} else {
			h.Set("Cache-Control", "no-cache")
		}
		protected.ServeHTTP(w, r)
	}))
}

// --- helpers ---

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // fails only if the client has gone
}

func writeError(w http.ResponseWriter, status int, msg string) {
	noteReason(w, msg)
	writeJSON(w, status, map[string]string{"error": msg})
}

// fail maps an error from the store to a response.
func fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, ErrNameTaken), errors.Is(err, ErrSetupDone), errors.Is(err, ErrOtherDevice):
		writeError(w, http.StatusConflict, err.Error())
	case isStale(err):
		writeError(w, http.StatusServiceUnavailable, "the library is unavailable right now, try again in a few minutes")
		noteReason(w, err.Error()) // for the log only
	default:
		writeError(w, http.StatusInternalServerError, "something went wrong")
		noteReason(w, err.Error()) // for the log only
	}
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return false
	}
	return true
}

type credentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (c *credentials) validate() string {
	c.Username = strings.TrimSpace(c.Username)
	if n := utf8.RuneCountInString(c.Username); n < 1 || n > 64 {
		return "username must be 1 to 64 characters"
	}
	return validatePassword(c.Password)
}

func validatePassword(p string) string {
	if utf8.RuneCountInString(p) < 8 {
		return "password must be at least 8 characters"
	}
	if len(p) > 72 { // bcrypt's limit
		return "password must be at most 72 bytes"
	}
	return ""
}

func (s *Server) currentUser(r *http.Request) (User, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return User{}, ErrNotFound
	}
	return s.store.SessionUser(c.Value)
}

func (s *Server) user(next userHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, err := s.currentUser(r)
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusUnauthorized, "please sign in")
			return
		} else if err != nil {
			fail(w, err)
			return
		}
		noteUser(w, u)
		next(w, r, u)
	}
}

func (s *Server) admin(next userHandler) http.HandlerFunc {
	return s.user(func(w http.ResponseWriter, r *http.Request, u User) {
		if !u.IsAdmin {
			writeError(w, http.StatusForbidden, "only the admin can do that")
			return
		}
		next(w, r, u)
	})
}

// signIn records the sign-in in the user's history and starts a session.
func (s *Server) signIn(w http.ResponseWriter, r *http.Request, u User) {
	if err := s.store.RecordLogin(u.ID, s.clientIP(r)); err != nil {
		fail(w, err)
		return
	}
	s.startSession(w, r, u)
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u User) {
	noteUser(w, u)
	token, err := s.store.CreateSession(u.ID)
	if err != nil {
		fail(w, err)
		return
	}
	setSessionCookie(w, r, token, int(sessionLifetime.Seconds()))
	writeJSON(w, http.StatusOK, u)
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
		SameSite: http.SameSiteLaxMode,
	})
}

// --- accounts ---

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	hasUsers, err := s.store.HasUsers()
	if err != nil {
		fail(w, err)
		return
	}
	resp := struct {
		NeedsSetup bool  `json:"needsSetup"`
		User       *User `json:"user"`
	}{NeedsSetup: !hasUsers}
	if u, err := s.currentUser(r); err == nil {
		resp.User = &u
	} else if !errors.Is(err, ErrNotFound) {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) setup(w http.ResponseWriter, r *http.Request) {
	var c credentials
	if !readJSON(w, r, &c) {
		return
	}
	// Checked again atomically on insert; this just avoids needless hashing.
	if done, err := s.store.HasUsers(); err != nil {
		fail(w, err)
		return
	} else if done {
		fail(w, ErrSetupDone)
		return
	}
	if msg := c.validate(); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	u, err := s.store.CreateFirstUser(c.Username, c.Password)
	if err != nil {
		fail(w, err)
		return
	}
	s.event(u, "created the first account", "ip", s.clientIP(r))
	s.signIn(w, r, u)
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var c credentials
	if !readJSON(w, r, &c) {
		return
	}
	u, ok := s.checkPassword(w, r, strings.TrimSpace(c.Username), c.Password, s.authenticate)
	if ok {
		s.event(u, "signed in", "ip", s.clientIP(r))
		s.signIn(w, r, u)
	}
}

// checkPassword verifies a password subject to rate limiting, and writes the
// error response itself when it fails.
func (s *Server) checkPassword(w http.ResponseWriter, r *http.Request, username, password string,
	authenticate func(username, password string) (User, error)) (User, bool) {
	ip := s.clientIP(r)
	key := ip + "|" + strings.ToLower(username)
	if !s.logins.attempt(key) {
		s.log.Warn("password check blocked after too many attempts", "ip", ip)
		writeError(w, http.StatusTooManyRequests, "too many attempts, try again in a few minutes")
		return User{}, false
	}
	u, err := authenticate(username, password)
	if errors.Is(err, ErrBadPassword) {
		// An unknown name isn't logged: it may be a password in the wrong field.
		s.log.Warn("wrong username or password", "user", cmp.Or(u.Username, "(unknown)"), "ip", ip)
		writeError(w, http.StatusForbidden, "incorrect username or password")
		return User{}, false
	} else if errors.Is(err, ErrNoAccess) {
		s.log.Warn("signed in to the directory, but isn't in a group that may use Dewey", "user", username, "ip", ip)
		writeError(w, http.StatusForbidden, "your account doesn't have access to Dewey, ask your admin")
		return User{}, false
	} else if errors.Is(err, ErrDirectory) {
		s.log.Error("couldn't check a password", "err", err, "ip", ip)
		writeError(w, http.StatusServiceUnavailable, "can't check passwords right now, try again in a few minutes")
		return User{}, false
	} else if err != nil {
		fail(w, err)
		return User{}, false
	}
	s.logins.reset(key)
	return u, true
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		if u, err := s.store.SessionUser(c.Value); err == nil {
			noteUser(w, u)
			s.event(u, "signed out")
		}
		if err := s.store.DeleteSession(c.Value); err != nil {
			fail(w, err)
			return
		}
	}
	setSessionCookie(w, r, "", -1)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) changeOwnPassword(w http.ResponseWriter, r *http.Request, u User) {
	if u.Directory {
		writeError(w, http.StatusConflict, "your password can't be changed in Dewey")
		return
	}
	var req struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if msg := validatePassword(req.New); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if _, ok := s.checkPassword(w, r, u.Username, req.Current, s.store.Authenticate); !ok {
		return
	}
	if err := s.store.ChangeOwnPassword(u.ID, req.New); err != nil {
		fail(w, err)
		return
	}
	s.event(u, "changed their password")
	s.startSession(w, r, u) // all sessions were revoked, including this one
}

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request, _ User) {
	users, err := s.store.Users()
	if err != nil {
		fail(w, err)
		return
	}
	type item struct {
		User
		CanReset bool `json:"canReset"` // whether the admin can set their password
	}
	items := []item{}
	for _, u := range users {
		canReset := !u.IsAdmin
		if u.Directory {
			canReset = s.directory == nil
		}
		items = append(items, item{u, canReset})
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) listLogins(w http.ResponseWriter, r *http.Request, _ User) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		fail(w, ErrNotFound)
		return
	}
	logins, err := s.store.Logins(id)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, logins)
}

func (s *Server) createUser(w http.ResponseWriter, r *http.Request, admin User) {
	var c credentials
	if !readJSON(w, r, &c) {
		return
	}
	if msg := c.validate(); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	u, err := s.store.CreateUser(c.Username, c.Password)
	if err != nil {
		fail(w, err)
		return
	}
	s.event(admin, "added a user", "target", u.Username)
	writeJSON(w, http.StatusCreated, u)
}

func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request, admin User) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		fail(w, ErrNotFound)
		return
	}
	name, err := s.store.DeleteUser(id)
	if err != nil {
		fail(w, err)
		return
	}
	s.event(admin, "deleted a user", "target", name)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) resetPassword(w http.ResponseWriter, r *http.Request, admin User) {
	var req struct {
		Password string `json:"password"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if msg := validatePassword(req.Password); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		fail(w, ErrNotFound)
		return
	}
	if s.directory != nil {
		if managed, err := s.store.IsDirectoryUser(id); err != nil {
			fail(w, err)
			return
		} else if managed {
			writeError(w, http.StatusConflict, "this user's password can't be changed in Dewey")
			return
		}
	}
	name, err := s.store.ResetPassword(id, req.Password)
	if err != nil {
		fail(w, err)
		return
	}
	s.event(admin, "reset a password", "target", name)
	w.WriteHeader(http.StatusNoContent)
}

// --- books ---

func (s *Server) listBooks(w http.ResponseWriter, r *http.Request, u User) {
	progress, err := s.progress(u)
	if err != nil {
		fail(w, err)
		return
	}
	type item struct {
		*Book
		Progress *Progress `json:"progress"`
	}
	items := []item{}
	for _, b := range s.library.Books() {
		items = append(items, item{b, progress[b.ID]})
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) scan(w http.ResponseWriter, r *http.Request, _ User) {
	if err := s.library.Scan(); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) book(w http.ResponseWriter, r *http.Request) (*Book, bool) {
	b, ok := s.library.Book(r.PathValue("book"))
	if !ok {
		fail(w, ErrNotFound)
	}
	return b, ok
}

func (s *Server) cover(w http.ResponseWriter, r *http.Request, _ User) {
	b, ok := s.book(w, r)
	if !ok {
		return
	}
	data, ctype, err := s.library.Cover(b)
	writeCover(w, data, ctype, err)
}

func (s *Server) trackCover(w http.ResponseWriter, r *http.Request, _ User) {
	b, ok := s.book(w, r)
	if !ok {
		return
	}
	t, ok := b.Track(r.PathValue("track"))
	if !ok {
		fail(w, ErrNotFound)
		return
	}
	data, ctype, err := s.library.TrackCover(b, t)
	writeCover(w, data, ctype, err)
}

func writeCover(w http.ResponseWriter, data []byte, ctype string, err error) {
	if err != nil {
		fail(w, ErrNotFound)
		return
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Write(data)
}

func (s *Server) audio(w http.ResponseWriter, r *http.Request, _ User) {
	b, ok := s.book(w, r)
	if !ok {
		return
	}
	// The path comes from the scan, never from the request.
	t, ok := b.Track(r.PathValue("track"))
	if !ok {
		fail(w, ErrNotFound)
		return
	}
	s.serveTrack(w, r, t)
}

func (s *Server) serveTrack(w http.ResponseWriter, r *http.Request, t Track) {
	f, err := os.Open(s.library.abs(t.rel))
	if errors.Is(err, fs.ErrNotExist) {
		fail(w, ErrNotFound)
		return
	} else if err != nil {
		fail(w, err)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", audioTypes[strings.ToLower(path.Ext(t.rel))])
	w.Header().Set("Cache-Control", "private, no-cache")
	http.ServeContent(w, r, "", info.ModTime(), f) // handles Range, for seeking
}

// progress returns the user's progress keyed by book ID, for books that exist.
//
// A book's ID changes when its files are grouped differently, for example when
// one book turns out to be several. Files keep their IDs, so progress saved
// under an old book ID moves to the book its file is in now.
func (s *Server) progress(u User) (map[string]*Progress, error) {
	saved, err := s.store.Progress(u.ID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*Progress, len(saved))
	moved := map[string]*Progress{}
	for id, p := range saved {
		b, ok := s.library.BookOf(p.TrackID)
		switch {
		case !ok: // the file is gone
		case b.ID == id:
			out[id] = p
		case moved[b.ID] == nil || p.UpdatedAt > moved[b.ID].UpdatedAt:
			moved[b.ID] = p
		}
	}
	for id, p := range moved {
		if out[id] == nil {
			// Finishing what used to be a book of its own, like one episode, does
			// not finish the book it is now part of: continue with what follows.
			if b, ok := s.library.Book(id); ok && p.Finished {
				i := slices.IndexFunc(b.Tracks, func(t Track) bool { return t.ID == p.TrackID })
				if i >= 0 && i+1 < len(b.Tracks) {
					next := *p
					next.TrackID, next.Position, next.Duration, next.Finished = b.Tracks[i+1].ID, 0, 0, false
					p = &next
				}
			}
			out[id] = p
		}
	}
	return out, nil
}

// chapters returns the chapters inside each of the book's files, by track ID.
// Files without chapters are left out.
func (s *Server) chapters(w http.ResponseWriter, r *http.Request, _ User) {
	b, ok := s.book(w, r)
	if !ok {
		return
	}
	out := map[string][]Chapter{}
	for _, t := range b.Tracks {
		if chapters := s.library.Chapters(t); len(chapters) > 0 {
			out[t.ID] = chapters
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// getProgress returns the user's position in a book, or null.
func (s *Server) getProgress(w http.ResponseWriter, r *http.Request, u User) {
	b, ok := s.book(w, r)
	if !ok {
		return
	}
	progress, err := s.progress(u)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, progress[b.ID])
}

func (s *Server) saveProgress(w http.ResponseWriter, r *http.Request, u User) {
	b, ok := s.book(w, r)
	if !ok {
		return
	}
	var req struct {
		Progress
		Client string `json:"client"` // identifies the open player
		Claim  bool   `json:"claim"`  // take over from another device
	}
	if !readJSON(w, r, &req) {
		return
	}
	p := req.Progress
	if req.Client == "" || len(req.Client) > 64 {
		writeError(w, http.StatusBadRequest, "invalid progress")
		return
	}
	if _, ok := b.Track(p.TrackID); !ok || !validSeconds(p.Position) || !validSeconds(p.Duration) {
		writeError(w, http.StatusBadRequest, "invalid progress")
		return
	}
	updatedAt, err := s.store.SaveProgress(u.ID, b.ID, req.Client, req.Claim, p)
	if err != nil {
		fail(w, err)
		return
	}
	if req.Claim { // sent when the user presses play
		s.event(u, "started playing", "book", b.Title, "position", int(p.Position))
	}
	writeJSON(w, http.StatusOK, map[string]int64{"updatedAt": updatedAt})
}

func validSeconds(v float64) bool { return v >= 0 && !math.IsInf(v, 0) }

// --- login rate limiting ---

const (
	maxAttempts   = 10
	attemptWindow = 5 * time.Minute
)

// loginLimiter allows maxAttempts password checks per key in each window.
type loginLimiter struct {
	mu   sync.Mutex
	seen map[string]attempts
}

type attempts struct {
	count int
	since time.Time
}

func (l *loginLimiter) attempt(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.seen == nil {
		l.seen = map[string]attempts{}
	}
	if len(l.seen) > 1000 {
		for k, a := range l.seen {
			if now.Sub(a.since) > attemptWindow {
				delete(l.seen, k)
			}
		}
	}
	a := l.seen[key]
	if now.Sub(a.since) > attemptWindow {
		a = attempts{since: now}
	}
	a.count++
	l.seen[key] = a
	return a.count <= maxAttempts
}

func (l *loginLimiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.seen, key)
}
