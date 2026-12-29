package main

import (
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// recorder notes what a handler did, for the access log.
type recorder struct {
	http.ResponseWriter
	status int
	bytes  int64
	user   string // username, once signed in
	reason string // why the request was refused or failed
}

func (w *recorder) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *recorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// ReadFrom lets the system copy audio files straight to the network, which
// hiding the original ResponseWriter would otherwise prevent.
func (w *recorder) ReadFrom(r io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := io.Copy(w.ResponseWriter, r)
	w.bytes += n
	return n, err
}

func (w *recorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// quiet lists requests that would bury the rest: probes and players call every
// few seconds, and browsers fetch audio in many pieces. All but the probes are
// still logged when they fail.
var quiet = map[string]bool{
	"GET /":                                true, // the page itself
	"GET /api/books/{book}/cover":          true,
	"GET /api/books/{book}/tracks/{track}": true,
	"GET /api/books/{book}/progress":       true,
	"PUT /api/books/{book}/progress":       true,
}

// logRequests writes one line per request.
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &recorder{ResponseWriter: w}
		finished := false
		defer func() {
			args := []any{"method", r.Method, "path", r.URL.Path, "status", rec.status, "bytes", rec.bytes,
				"ms", time.Since(start).Milliseconds(), "ip", clientIP(r)}
			if f := r.Header.Get("X-Forwarded-For"); f != "" { // set by a proxy, or made up by the client
				args = append(args, "forwarded_for", f[:min(len(f), 200)])
			}
			if rec.user != "" {
				args = append(args, "user", rec.user)
			}
			if rec.reason != "" {
				args = append(args, "reason", rec.reason)
			}
			switch {
			case !finished && r.Context().Err() != nil:
				s.log.Info("request cancelled by the client", args...)
			case !finished:
				s.log.Error("request aborted", args...)
			case r.Pattern == "GET /livez", r.Pattern == "GET /healthz": // healthz logs its own failures
				s.log.Debug("request", args...)
			case rec.status >= 500:
				s.log.Error("request", args...)
			case quiet[r.Pattern] && rec.status < 400:
				s.log.Debug("request", args...)
			default:
				s.log.Info("request", args...)
			}
		}()
		next.ServeHTTP(rec, r)
		finished = true
	})
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// noteUser and noteReason add details to the request's line in the access log.
func noteUser(w http.ResponseWriter, u User) {
	if rec, ok := w.(*recorder); ok {
		rec.user = u.Username
	}
}

func noteReason(w http.ResponseWriter, reason string) {
	if rec, ok := w.(*recorder); ok {
		rec.reason = strings.TrimSpace(reason)
	}
}

// event logs something a user did that others may want to trace.
func (s *Server) event(u User, msg string, args ...any) {
	s.log.Info(msg, append([]any{"user", u.Username}, args...)...)
}
