package main

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dockerfilter"
)

// fakeDockerSocket serves answer on a fresh Unix socket and returns its path.
func fakeDockerSocket(t *testing.T, answer http.HandlerFunc) string {
	t.Helper()
	// Short: a socket's path is limited to about 100 bytes.
	dir, err := os.MkdirTemp("/tmp", "rds")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: answer, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

// The raw-socket warning is true: a unix DOCKER_HOST whose /_ping answers
// with the docker filter's marker is the filter, so the worker stays quiet;
// a socket that answers without it (the daemon), does not answer in time,
// or is not there at all keeps the warning.
func TestWarnRawDockerSocket_WarnsOnlyWhenTheSocketIsNotTheFilter(t *testing.T) {
	filter := fakeDockerSocket(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(dockerfilter.MarkerHeader, dockerfilter.MarkerValue)
		_, _ = w.Write([]byte("OK"))
	})
	daemon := fakeDockerSocket(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Api-Version", "1.44")
		_, _ = w.Write([]byte("OK"))
	})
	stall := make(chan struct{})
	t.Cleanup(func() { close(stall) })
	silent := fakeDockerSocket(t, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-stall:
		case <-r.Context().Done():
		}
	})
	for name, c := range map[string]struct {
		eng, cli, host string
		warn           bool
	}{
		"the filter's socket":         {workspace.EngineContainer, "", "unix://" + filter, false},
		"the daemon's socket":         {workspace.EngineContainer, "", "unix://" + daemon, true},
		"a socket that is not there":  {workspace.EngineContainer, "", "unix:///nonexistent/rds/d.sock", true},
		"a socket that never answers": {workspace.EngineContainer, "", "unix://" + silent, true},
		"a tcp host":                  {workspace.EngineContainer, "", "tcp://127.0.0.1:2375", false},
		"podman":                      {workspace.EngineContainer, "/usr/bin/podman", "unix://" + daemon, false},
		"the host engine":             {workspace.EngineHost, "", "unix://" + daemon, false},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			start := time.Now()
			warnRawDockerSocket(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)), c.eng, c.cli, c.host)
			if took := time.Since(start); took > rawSocketProbeTimeout+2*time.Second {
				t.Errorf("the check took %v", took)
			}
			if got := strings.Contains(buf.String(), "Docker daemon's own socket"); got != c.warn {
				t.Errorf("warned = %v, want %v; log %q", got, c.warn, buf.String())
			}
		})
	}
}
