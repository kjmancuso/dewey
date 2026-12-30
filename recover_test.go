package main

import (
	"context"
	"encoding/pem"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestWatcher(t *testing.T) {
	t.Parallel()
	stale := &fs.PathError{Op: "open", Path: "/audiobooks", Err: syscall.ESTALE}
	var checkErr, scanErr error
	scans, replaced := 0, 0
	w := &watcher{
		check:   func() error { return checkErr },
		scan:    func() error { scans++; return scanErr },
		replace: func(context.Context) error { replaced++; return errors.New("forbidden") },
		grace:   time.Minute,
	}
	now := time.Now()
	step := func(after time.Duration, err error, wantScans, wantReplaced int) {
		t.Helper()
		now, checkErr = now.Add(after), err
		w.step(t.Context(), now)
		if scans != wantScans || replaced != wantReplaced {
			t.Fatalf("%d scans and %d replacements, want %d and %d", scans, replaced, wantScans, wantReplaced)
		}
	}
	step(0, nil, 0, 0)
	step(time.Hour, stale, 0, 0)
	step(30*time.Second, stale, 0, 0)
	step(time.Second, nil, 1, 0) // came back by itself
	step(time.Second, nil, 1, 0)
	step(time.Hour, syscall.EIO, 1, 0) // other outages don't need a new mount
	step(time.Hour, syscall.EIO, 1, 0)
	step(time.Second, stale, 1, 0)
	step(time.Minute, stale, 1, 1)
	step(time.Second, stale, 1, 1) // not at every check
	step(time.Minute, stale, 1, 2) // but again if it didn't work
	scanErr = stale
	step(time.Second, nil, 2, 2)
	scanErr = nil
	step(time.Second, nil, 3, 2) // a failed scan is repeated
	step(time.Second, nil, 3, 2)

	w.replace = nil
	step(time.Second, stale, 3, 2)
	step(time.Hour, stale, 3, 2)
}

func TestLibraryCheck(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "books")
	writeFiles(t, root, "Emma/01.mp3")
	lib, err := NewLibrary(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(lib.Check(), lib.Scan()); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if lib.Check() == nil || lib.Scan() == nil {
		t.Error("a missing library passed")
	}
	if len(lib.Books()) != 1 {
		t.Error("a failed scan emptied the library")
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := lib.Check(); err != nil {
		t.Errorf("an empty library is fine, but got %v", err)
	}
}

func TestStaleLibraryIsUnavailable(t *testing.T) {
	t.Parallel()
	w := httptest.NewRecorder()
	fail(w, &fs.PathError{Op: "open", Path: "x", Err: syscall.ESTALE})
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("got %d", w.Code)
	}
}

func TestDeletePod(t *testing.T) {
	t.Parallel()
	status := http.StatusOK
	var got string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Method + " " + r.URL.Path + " " + r.Header.Get("Authorization")
		w.WriteHeader(status)
	}))
	defer srv.Close()
	dir := t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	for name, data := range map[string][]byte{"token": []byte("secret\n"), "namespace": []byte("books"), "ca.crt": ca} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p := &pod{srv.URL, "dewey-abc", dir}
	if err := p.Delete(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := "DELETE /api/v1/namespaces/books/pods/dewey-abc Bearer secret"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	status = http.StatusForbidden
	if p.Delete(t.Context()) == nil {
		t.Error("a refusal was not reported")
	}
}
