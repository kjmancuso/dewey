package main

import (
	"errors"
	"io"
	"log"
	"net/http"
)

// Probes for Kubernetes and other monitors. They need no sign-in, so they say
// nothing beyond pass or fail; the reason for a failure goes to the log.

// livez reports that the process is responding. It leaves storage out on
// purpose: failing it gets Dewey restarted, which would not mend a bad disk.
func livez(w http.ResponseWriter, _ *http.Request) {
	probe(w, http.StatusOK, "ok\n")
}

// healthz reports whether Dewey can do its job, which takes a working data
// folder and a library that has been scanned.
func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	err := s.store.Check(r.Context())
	if err == nil && !s.library.Scanned() {
		err = errors.New("the first library scan has not finished")
	}
	if err != nil {
		if !s.sick.Swap(true) { // once, not at every probe
			log.Printf("not ready: %v", err)
		}
		probe(w, http.StatusServiceUnavailable, "unavailable\n")
		return
	}
	if s.sick.Swap(false) {
		log.Print("ready again")
	}
	probe(w, http.StatusOK, "ok\n")
}

func probe(w http.ResponseWriter, code int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, body)
}
