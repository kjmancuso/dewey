package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	checkEvery = 15 * time.Second
	// How long the library may be stale before the pod is replaced. A file
	// server that is still starting can report this for a moment.
	staleGrace = time.Minute
)

// isStale reports whether an error means that a network mount outlived what it
// pointed to, as happens when an NFS server restarts. Unlike other outages this
// may never mend by itself: the folder has to be mounted again.
func isStale(err error) bool { return errors.Is(err, syscall.ESTALE) }

// Check reports whether the library folder can be read. If the file server is
// down this can block until it is back.
func (l *Library) Check() error {
	d, err := os.Open(l.root)
	if err != nil {
		return err
	}
	defer d.Close()
	if _, err := d.Readdirnames(1); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// watcher notices when the library becomes unreachable and when it returns.
type watcher struct {
	check   func() error
	scan    func() error
	replace func(context.Context) error // gets a fresh mount; nil if not set up
	grace   time.Duration

	down       bool
	staleSince time.Time // zero unless the last check found a stale mount
}

func (w *watcher) run(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			w.step(ctx, time.Now())
		}
	}
}

func (w *watcher) step(ctx context.Context, now time.Time) {
	err := w.check()
	if err == nil {
		w.staleSince = time.Time{}
		if !w.down {
			return
		}
		slog.Info("the library is reachable again")
		if err := w.scan(); err != nil {
			slog.Warn("couldn't scan the library, will try again", "err", err)
			return
		}
		w.down = false
		return
	}
	if !w.down { // once, not at every check
		w.down = true
		slog.Error("the library is unreachable", "err", err)
	}
	if !isStale(err) {
		w.staleSince = time.Time{}
		return
	}
	if w.staleSince.IsZero() {
		w.staleSince = now
		if w.replace == nil {
			slog.Error("the library may have to be mounted again: on Kubernetes, delete this pod, or see -replace-stale-pod")
		}
	}
	if w.replace == nil || now.Sub(w.staleSince) < w.grace {
		return
	}
	w.staleSince = now // wait before asking again
	slog.Warn("replacing this pod to mount the library again")
	if err := w.replace(ctx); err != nil {
		slog.Error("couldn't replace this pod", "err", err)
	}
}

// pod is the Kubernetes pod Dewey runs in.
type pod struct {
	api     string // address of the Kubernetes API
	name    string
	account string // folder with the service account's token, CA and namespace
}

func currentPod() (*pod, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("-replace-stale-pod only works inside Kubernetes")
	}
	name, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	p := &pod{"https://" + net.JoinHostPort(host, port), name, "/var/run/secrets/kubernetes.io/serviceaccount"}
	if _, err := os.Stat(filepath.Join(p.account, "token")); err != nil {
		return nil, fmt.Errorf("-replace-stale-pod needs a service account token: %w", err)
	}
	return p, nil
}

// Delete asks Kubernetes to delete the pod. Its Deployment then starts another,
// with its volumes mounted afresh. Restarting only the container would not do:
// volumes stay mounted for as long as the pod exists.
func (p *pod) Delete(ctx context.Context) error {
	// Read each time, because Kubernetes renews the token.
	token, err := os.ReadFile(filepath.Join(p.account, "token"))
	if err != nil {
		return err
	}
	namespace, err := os.ReadFile(filepath.Join(p.account, "namespace"))
	if err != nil {
		return err
	}
	ca, err := os.ReadFile(filepath.Join(p.account, "ca.crt"))
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return errors.New("no usable certificate in the service account's ca.crt")
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	target := fmt.Sprintf("%s/api/v1/namespaces/%s/pods/%s", p.api,
		url.PathEscape(strings.TrimSpace(string(namespace))), url.PathEscape(p.name))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}
	defer transport.CloseIdleConnections()
	res, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
		return fmt.Errorf("the Kubernetes API answered %s: %s", res.Status, bytes.TrimSpace(body))
	}
	return nil
}
