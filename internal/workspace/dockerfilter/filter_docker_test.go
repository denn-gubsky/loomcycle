package dockerfilter_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/workspace/dockerfilter"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacetest"
)

// The test below runs the real container engine through the filter against
// a real daemon (workspacetest.RequireDocker), then sends what a compromised
// worker would through the same filter with the docker CLI.

// daemonSocket is the Unix socket the docker CLI reaches the daemon on here.
func daemonSocket(t *testing.T, cli string) string {
	t.Helper()
	if h, ok := strings.CutPrefix(os.Getenv("DOCKER_HOST"), "unix://"); ok {
		return h
	}
	if os.Getenv("DOCKER_HOST") == "" {
		out, err := exec.Command(cli, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output()
		if h, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "unix://"); err == nil && ok {
			return h
		}
	}
	t.Skip("the daemon is not on a Unix socket here")
	return ""
}

// direct runs the CLI against the daemon itself, around the filter.
func direct(t *testing.T, cli, socket string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(cli, append([]string{"-H", "unix://" + socket}, args...)...)
	cmd.Env = append(os.Environ(), "DOCKER_HOST=")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// viaFilter runs the CLI through the filter, at the pinned API version.
func viaFilter(t *testing.T, cli, addr string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(cli, args...)
	cmd.Env = append(os.Environ(), "DOCKER_HOST=tcp://"+addr, "DOCKER_API_VERSION="+engine.DockerAPIVersion)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

type syncBuf struct {
	b  bytes.Buffer
	ch chan struct{}
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.ch <- struct{}{}
	defer func() { <-s.ch }()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.ch <- struct{}{}
	defer func() { <-s.ch }()
	return s.b.String()
}

// RFC HJ P2: the engine's every path (probes, a session with its bind,
// exec, a timed-out command's kill, a started program, Reconcile, and with
// LOOMCYCLE_TEST_EGRESS_IMAGE a gateway on an internal network) works
// through the filter, and what a compromised worker would ask is refused.
func TestFilterE2E_TheEngineWorksThroughTheFilterAndTheRestIsRefused(t *testing.T) {
	cli, image := workspacetest.RequireDocker(t)
	socket := daemonSocket(t, cli)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	user := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	key := engine.WorkerKey(t.Name(), root)
	opt := engine.ContainerOptions{CLI: cli, Image: image, User: user, WorkerKey: key, MemoryMB: 256, Pids: 128, TmpMB: 16}
	if eg := os.Getenv("LOOMCYCLE_TEST_EGRESS_IMAGE"); eg != "" {
		// Short: a socket's path is limited to about 100 bytes.
		dir, err := os.MkdirTemp("/tmp", "hjeg")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		opt.Image = eg
		opt.Egress = &engine.ContainerEgress{Dir: real}
	}
	logs := &syncBuf{ch: make(chan struct{}, 1)}
	f, err := dockerfilter.New(dockerfilter.Config{Scope: opt.DockerFilterScope(root), DaemonSocket: socket,
		Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn}))})
	if err != nil {
		t.Fatal(err)
	}
	l, err := dockerfilter.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() { _ = dockerfilter.Serve(ctx, l, f); close(served) }()
	t.Cleanup(func() { cancel(); <-served })
	addr := l.Addr().String()
	// The engine (and every docker it runs) now reaches the daemon only
	// through the filter.
	t.Setenv("DOCKER_HOST", "tcp://"+addr)

	c, err := engine.NewContainer(opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	bg := context.Background()
	if _, err := c.Probe(bg, []engine.Toolchain{{Name: "shell", Binaries: []string{"sh"}}}); err != nil {
		t.Fatalf("probe through the filter: %v\n%s", err, logs)
	}
	if _, err := c.ProbeBrowser(bg); err != nil {
		t.Fatalf("browser probe through the filter: %v\n%s", err, logs)
	}
	if _, err := c.ProbeLink(bg); err != nil {
		t.Fatalf("link probe through the filter: %v\n%s", err, logs)
	}
	if err := c.Reconcile(bg); err != nil {
		t.Fatalf("reconcile through the filter: %v\n%s", err, logs)
	}
	ws := filepath.Join(root, "ws1")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	res, err := c.Exec(bg, engine.ExecRequest{Workspace: "ws1", Root: ws, Dir: ws, Command: "echo through > f && cat f", Timeout: time.Minute})
	if err != nil || strings.TrimSpace(string(res.Output)) != "through" {
		t.Fatalf("exec through the filter: %v %q\n%s", err, res.Output, logs)
	}
	if b, err := os.ReadFile(filepath.Join(ws, "f")); err != nil || strings.TrimSpace(string(b)) != "through" {
		t.Fatalf("the bind: %q %v", b, err)
	}
	res, err = c.Exec(bg, engine.ExecRequest{Workspace: "ws1", Root: ws, Dir: ws, Command: "sleep 60", Timeout: 2 * time.Second})
	if err != nil || !res.TimedOut {
		t.Fatalf("a timed-out command through the filter: %v %+v\n%s", err, res, logs)
	}
	p, err := c.Start(bg, engine.StartRequest{Workspace: "ws1", Root: ws, Dir: ws, Argv: []string{"cat"}})
	if err != nil {
		t.Fatalf("start through the filter: %v\n%s", err, logs)
	}
	if _, err := p.Stdin().Write([]byte("round trip\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, _ := p.Stdout().Read(buf)
	if strings.TrimSpace(string(buf[:n])) != "round trip" {
		t.Errorf("a started program's stream through the filter: %q", buf[:n])
	}
	if err := p.Kill(); err != nil {
		t.Errorf("kill through the filter: %v", err)
	}
	if err := c.Forget(bg, "ws1"); err != nil {
		t.Fatalf("forget through the filter: %v\n%s", err, logs)
	}
	if err := c.Reconcile(bg); err != nil {
		t.Fatalf("reconcile through the filter: %v\n%s", err, logs)
	}
	if out, _ := direct(t, cli, socket, "ps", "-aq", "--filter", "label="+engine.LabelWorker+"="+key); strings.TrimSpace(out) != "" {
		t.Errorf("containers left after Reconcile: %q", out)
	}
	if strings.Contains(logs.String(), "refused") {
		t.Errorf("the engine's own requests were refused:\n%s", logs)
	}

	// What a compromised worker would ask.
	var rb [6]byte
	_, _ = rand.Read(rb[:])
	outsider := "hj-outsider-" + hex.EncodeToString(rb[:])
	if out, err := direct(t, cli, socket, "run", "-d", "--name", outsider, "--label", engine.LabelWorker+"=someone-else", workspacetest.DefaultTestImage, "sleep", "300"); err != nil {
		t.Fatalf("starting the outsider: %v %s", err, out)
	}
	t.Cleanup(func() { _, _ = direct(t, cli, socket, "rm", "-f", outsider) })
	link := filepath.Join(root, "evil")
	if err := os.Symlink("/", link); err != nil {
		t.Fatal(err)
	}
	// A run that passes every check but the one each case breaks.
	run := func(name string, extra ...string) []string {
		a := []string{"run", "--rm", "--name", engine.NamePrefix(key) + name, "--label", engine.LabelWorker + "=" + key,
			"--init", "--network", "none", "--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
			"--user", user, "--pids-limit", "64", "--memory", "64m", "--memory-swap", "64m", "--cpus", "1"}
		return append(append(a, extra...), opt.Image, "true")
	}
	if out, err := viaFilter(t, cli, addr, run("ok")...); err != nil {
		t.Fatalf("the baseline run is refused, so the cases below prove nothing: %v %s", err, out)
	}
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"--privileged", run("p", "--privileged"), "privileged"},
		{"-v /:/host", run("v", "-v", "/:/host"), "bind /"},
		{"a symlinked bind", run("l", "-v", link+":/workspace"), "a link"},
		{"--user 0:0", append(run("u")[:len(run("u"))-2], "--user", "0:0", opt.Image, "true"), "user 0:0"},
		{"the host network", run("n", "--network", "host"), "network"},
		{"exec into a non-worker container", []string{"exec", outsider, "id"}, "not a worker container"},
		{"inspect of a non-worker container", []string{"inspect", outsider}, ""},
		{"logs of a non-worker container", []string{"logs", outsider}, "not a worker container"},
		{"a volume", []string{"volume", "create", "x"}, "docker-filter"},
		{"a build", []string{"build", "-"}, ""},
	} {
		out, err := viaFilter(t, cli, addr, c.args...)
		t.Logf("%s: %s", c.name, strings.TrimSpace(out))
		if err == nil || (c.want != "" && !strings.Contains(out, c.want)) {
			t.Errorf("%s through the filter: err=%v, want refused naming %q:\n%s", c.name, err, c.want, out)
		}
	}
	if !strings.Contains(logs.String(), "docker filter: refused") {
		t.Errorf("no refusal was logged:\n%s", logs)
	}
}
