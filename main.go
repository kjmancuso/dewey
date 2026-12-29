// Dewey is a small self-hosted audiobook server.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "address to listen on (use :8080 to allow other devices)")
	libraryDir := flag.String("library", "./audiobooks", "folder containing your audiobooks")
	dataDir := flag.String("data", "./data", "folder for the database")
	flag.Parse()

	if err := run(*addr, *libraryDir, *dataDir); err != nil {
		log.Fatal(err)
	}
}

func run(addr, libraryDir, dataDir string) error {
	library, err := NewLibrary(libraryDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	store, err := OpenStore(filepath.Join(dataDir, "dewey.db"))
	if err != nil {
		return err
	}
	defer store.Close()

	// No WriteTimeout: a single audio response may legitimately last for hours.
	srv := &http.Server{
		Addr:              addr,
		Handler:           NewServer(store, library),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, 2)
	go func() { errc <- srv.ListenAndServe() }()
	log.Printf("listening on http://%s", addr)

	// Scanning a big library can take minutes. Doing it while already serving
	// keeps liveness probes from restarting Dewey halfway through.
	go func() {
		if err := library.Scan(); err != nil {
			errc <- err
			return
		}
		log.Printf("found %d books in %s", len(library.Books()), libraryDir)
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Print("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); errors.Is(err, context.DeadlineExceeded) {
		return srv.Close() // someone is still streaming
	} else if err != nil {
		return err
	}
	return nil
}
