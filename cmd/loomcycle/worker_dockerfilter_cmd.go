package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/denn-gubsky/loomcycle/internal/workspace/dockerfilter"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
)

// Defaults of the docker filter's own settings.
const (
	dockerFilterListen = ":2375"
	dockerFilterSocket = "/var/run/docker.sock"
	// The loomcycle-ws-worker image's user (Dockerfile.worker): a worker
	// runs its sessions as its own uid:gid, which the filter, another
	// process, cannot read off itself.
	dockerFilterSessionUser = "65532:65532"
)

// runDockerFilter is `loomcycle worker --role docker-filter` (RFC HJ): the
// only holder of the Docker daemon's socket, in front of the workspace worker
// whose --id it is given. It reads the same LOOMCYCLE_WORKSPACE_ROOT and
// LOOMCYCLE_WORKSPACE_CONTAINER_* settings that worker does, through the same
// parser, and lets through only what that worker's container engine asks.
// It listens with no TLS and no authentication: give it a network only it
// and the worker share.
func runDockerFilter(id string, stderr io.Writer) int {
	fail := func(err error) int {
		fmt.Fprintf(stderr, "loomcycle worker: %v\n", err)
		return 2
	}
	env := func(k, def string) string {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
		return def
	}
	if id == "" {
		return fail(fmt.Errorf("--role docker-filter needs --id: the workspace worker's own --id, from which its key is derived"))
	}
	rootEnv := strings.TrimSpace(os.Getenv("LOOMCYCLE_WORKSPACE_ROOT"))
	if rootEnv == "" {
		return fail(fmt.Errorf("LOOMCYCLE_WORKSPACE_ROOT is not set: the filter needs the worker's root"))
	}
	// As the worker makes it absolute (wsworker.Run), so the key matches.
	root, err := filepath.Abs(rootEnv)
	if err != nil {
		return fail(err)
	}
	opt, err := workspaceContainerOptions()
	if err != nil {
		return fail(err)
	}
	opt.User = env("LOOMCYCLE_DOCKER_FILTER_SESSION_USER", dockerFilterSessionUser)
	opt.WorkerKey = engine.WorkerKey(id, root)
	// The engine's own checks of these options; it starts nothing.
	if _, err := engine.NewContainer(opt); err != nil {
		return fail(err)
	}
	scope := opt.DockerFilterScope(root)
	socket := env("LOOMCYCLE_DOCKER_FILTER_DAEMON_SOCKET", dockerFilterSocket)
	f, err := dockerfilter.New(dockerfilter.Config{Scope: scope, DaemonSocket: socket, Logger: slog.Default()})
	if err != nil {
		return fail(err)
	}
	listen := env("LOOMCYCLE_DOCKER_FILTER_LISTEN", dockerFilterListen)
	l, err := dockerfilter.Listen(listen)
	if err != nil {
		return fail(err)
	}
	slog.Info("docker filter: listening; plain HTTP with no authentication, for an internal network only",
		"listen", listen, "daemon_socket", socket, "worker_key", scope.WorkerKey, "images", scope.Images,
		"session_user", scope.User, "runtime", scope.Runtime, "bind_roots", scope.BindRoots, "api_version", engine.DockerAPIVersion)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := dockerfilter.Serve(ctx, l, f); err != nil {
		fmt.Fprintf(stderr, "loomcycle worker: %v\n", err)
		return 1
	}
	return 0
}
