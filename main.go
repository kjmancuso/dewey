// Dewey is a small self-hosted audiobook server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "address to listen on (use :8080 to allow other devices)")
	libraryDir := flag.String("library", "./audiobooks", "folder containing your audiobooks")
	dataDir := flag.String("data", "./data", "folder for the database")
	logLevel := flag.String("log-level", "info", "debug, info, warn or error")
	flag.Parse()

	if err := run(*addr, *libraryDir, *dataDir, *logLevel); err != nil {
		slog.Error("Dewey stopped", "err", err)
		os.Exit(1)
	}
}

func run(addr, libraryDir, dataDir, logLevel string) error {
	var level slog.Level
	if err := level.UnmarshalText([]byte(logLevel)); err != nil {
		return fmt.Errorf("log level %q: use debug, info, warn or error", logLevel)
	}
	handler := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})
	slog.SetDefault(slog.New(handler))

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
		Handler:           NewServer(store, library, slog.Default()),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(handler, slog.LevelWarn),
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, 2)
	go func() { errc <- srv.ListenAndServe() }()
	version := "unknown"
	if info, ok := debug.ReadBuildInfo(); ok {
		version = info.Main.Version
	}
	slog.Info("Dewey is starting", "addr", addr, "library", libraryDir, "data", dataDir, "version", version, "log_level", level)
	if hasUsers, err := store.HasUsers(); err != nil {
		return err
	} else if !hasUsers {
		slog.Warn("there are no accounts yet: whoever opens Dewey first becomes the admin")
	}

	// Scanning a big library can take minutes. Doing it while already serving
	// keeps liveness probes from restarting Dewey halfway through.
	go func() {
		if err := library.Scan(); err != nil {
			errc <- err
		}
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	slog.Info("stopping, once requests in progress are done")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); errors.Is(err, context.DeadlineExceeded) {
		if err := srv.Close(); err != nil { // someone is still streaming
			return err
		}
	} else if err != nil {
		return err
	}
	slog.Info("Dewey stopped")
	return nil
}
