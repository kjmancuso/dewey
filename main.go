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
	"syscall"
	"time"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "address to listen on (use :8080 to allow other devices)")
	libraryDir := flag.String("library", "./audiobooks", "folder containing your audiobooks")
	dataDir := flag.String("data", "./data", "folder for the database")
	logLevel := flag.String("log-level", "info", "debug, info, warn or error")
	proxies := flag.String("trusted-proxies", "", "comma-separated addresses or ranges of proxies whose X-Forwarded-For to believe")
	replacePod := flag.Bool("replace-stale-pod", false, "on Kubernetes, delete Dewey's own pod if the library needs mounting again")
	directory := &Directory{Password: os.Getenv("DEWEY_LDAP_PASSWORD")}
	flag.StringVar(&directory.URL, "ldap-url", "", "LDAP server that checks passwords, such as ldap://lldap:3890")
	flag.StringVar(&directory.Base, "ldap-base", "", "where LDAP users are, such as ou=people,dc=example,dc=com")
	flag.StringVar(&directory.BindDN, "ldap-bind-dn", "", "LDAP account that looks users up; its password is read from DEWEY_LDAP_PASSWORD")
	flag.StringVar(&directory.AdminGroup, "ldap-admin-group", "", "LDAP group whose members are admins")
	flag.StringVar(&directory.UserGroup, "ldap-user-group", "", "only let members of this LDAP group, and admins, sign in with LDAP")
	flag.Parse()
	if directory.URL == "" {
		directory = nil
	}

	if err := run(*addr, *libraryDir, *dataDir, *logLevel, *proxies, directory, *replacePod); err != nil {
		slog.Error("Dewey stopped", "err", err)
		os.Exit(1)
	}
}

func run(addr, libraryDir, dataDir, logLevel, proxyList string, directory *Directory, replacePod bool) error {
	var level slog.Level
	if err := level.UnmarshalText([]byte(logLevel)); err != nil {
		return fmt.Errorf("log level %q: use debug, info, warn or error", logLevel)
	}
	handler := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})
	slog.SetDefault(slog.New(handler))

	proxies, err := parseProxies(proxyList)
	if err != nil {
		return err
	}
	if directory != nil {
		if err := directory.Validate(); err != nil {
			return err
		}
	}
	var replace func(context.Context) error
	if replacePod {
		p, err := currentPod()
		if err != nil {
			return err
		}
		replace = p.Delete
	}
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
		Handler:           NewServer(store, library, slog.Default(), proxies, directory),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(handler, slog.LevelWarn),
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, 2)
	go func() { errc <- srv.ListenAndServe() }()
	slog.Info("Dewey is starting", "addr", addr, "library", libraryDir, "data", dataDir, "version", version, "log_level", level, "trusted_proxies", proxyList)
	if hasUsers, err := store.HasUsers(); err != nil {
		return err
	} else if !hasUsers {
		slog.Warn("there are no accounts yet: whoever opens Dewey first becomes the admin")
	}

	if directory != nil {
		slog.Info("checking passwords with LDAP", "url", directory.URL, "base", directory.Base, "admin_group", directory.AdminGroup, "user_group", directory.UserGroup)
		go directory.KeepSynced(ctx, store, slog.Default())
	}

	// Scanning a big library can take minutes. Doing it while already serving
	// keeps liveness probes from restarting Dewey halfway through.
	go func() {
		w := &watcher{check: library.Check, scan: library.Scan, replace: replace, grace: staleGrace}
		if err := library.Scan(); isStale(err) {
			slog.Error("couldn't scan the library, will try again", "err", err)
			w.down = true // scan once it is back
		} else if err != nil {
			errc <- err
			return
		}
		w.run(ctx, checkEvery)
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
