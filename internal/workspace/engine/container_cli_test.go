package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/safego"
)

// fakeCLI is a stand-in for the docker CLI: it records each call as
// "<DOCKER_API_VERSION>|<args>" in a log, answers `inspect` with "true" (a
// session that runs; $FAKE_RUNNING when set), and holds `exec -i` (a started
// program) until killed.
// It returns the CLI's path and a reader of its log.
func fakeCLI(t *testing.T) (string, func() []string) {
	t.Helper()
	dir := t.TempDir()
	logf := filepath.Join(dir, "calls.log")
	script := "#!/bin/sh\n" +
		"printf '%s|%s\\n' \"$DOCKER_API_VERSION\" \"$(echo \"$*\" | tr '\\n' ' ')\" >> " + logf + "\n" +
		"case \"$1 $2\" in\n" +
		"  'inspect '*) echo ${FAKE_RUNNING:-true} ;;\n" +
		"  'exec -i') exec sleep 5 ;;\n" +
		"esac\n" +
		"exit 0\n"
	cli := filepath.Join(dir, "docker")
	if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return cli, func() []string {
		b, err := os.ReadFile(logf)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
}

// RFC HJ §4: every call the engine makes to the CLI speaks the one pinned API
// version, whichever path makes it (a CLI call of its own, a command, a
// started program and its kill), so a filter in front of the daemon accepts
// exactly one body schema.
func TestContainer_EveryCLICallPinsTheAPIVersion(t *testing.T) {
	t.Setenv("DOCKER_API_VERSION", "1.99") // the operator's own value never wins
	cli, calls := fakeCLI(t)
	c := testContainer(t, func(o *ContainerOptions) { o.CLI = cli })
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(root, "ws1")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Probe(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, ExecRequest{Workspace: "ws1", Root: ws, Dir: ws, Command: "true", Timeout: 10 * time.Second}); err != nil {
		t.Fatal(err)
	}
	p, err := c.Start(ctx, StartRequest{Workspace: "ws1", Root: ws, Dir: ws, Argv: []string{"sleep", "9"}})
	if err != nil {
		t.Fatal(err)
	}
	// Kill only once the started client has logged its call: killed
	// sooner, it would end before it wrote its line.
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(strings.Join(calls(), "\n"), "|exec -i"); {
		if time.Now().After(deadline) {
			t.Fatalf("the started program's call never ran: %q", calls())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	if err := c.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	got := calls()
	for _, want := range []string{"|run --rm", "|exec -w", "|exec -i", "|exec loomws-k1-ws1 /bin/sh -c " + stopScript, "|ps -aq"} {
		found := false
		for _, l := range got {
			if strings.Contains(l, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("no call %q in %q", want, got)
		}
	}
	for _, l := range got {
		if v, _, _ := strings.Cut(l, "|"); v != DockerAPIVersion {
			t.Errorf("a call spoke API %q, want %q: %s", v, DockerAPIVersion, l)
		}
	}
}

// RFC HJ §4: a probe carries the worker's label and a name of the worker's,
// so one killed before it started (a Created container) is found and removed
// by Reconcile, which lists by that label.
func TestContainer_AProbeIsLabelledAsTheWorkers(t *testing.T) {
	cli, calls := fakeCLI(t)
	c := testContainer(t, func(o *ContainerOptions) { o.CLI = cli })
	ctx := context.Background()
	if _, err := c.Probe(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ProbeBrowser(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ProbeLink(ctx); err != nil {
		t.Fatal(err)
	}
	runs := 0
	for _, l := range calls() {
		_, args, _ := strings.Cut(l, "|")
		if !strings.HasPrefix(args, "run --rm") {
			continue
		}
		runs++
		a := strings.Fields(args)
		if !hasPair(a, "--label", labelWorker+"=k1") || !hasPair(a, "--label", labelRole+"=probe") {
			t.Errorf("a probe without the worker's labels: %s", args)
		}
		name := ""
		for i := 0; i+1 < len(a); i++ {
			if a[i] == "--name" {
				name = a[i+1]
			}
		}
		if !strings.HasPrefix(name, "loomws-k1-probe-") {
			t.Errorf("a probe named %q, want loomws-k1-probe-…", name)
		}
	}
	if runs != 3 {
		t.Fatalf("%d probe runs, want 3: %q", runs, calls())
	}
}

// RFC HJ D3: a bind source with a link in it below the workspace root is
// refused right before the run, so a session never mounts what a link
// planted in the worker's own directory points at.
func TestContainer_ASymlinkedBindSourceIsRefusedBeforeTheRun(t *testing.T) {
	t.Setenv("FAKE_RUNNING", "false") // no session yet: one is started
	cli, calls := fakeCLI(t)
	c := testContainer(t, func(o *ContainerOptions) { o.CLI = cli })
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	link := filepath.Join(root, "ws1")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	_, err = c.Exec(context.Background(), ExecRequest{Workspace: "ws1", Root: link, Dir: link, Command: "true", Timeout: 10 * time.Second})
	if err == nil || !strings.Contains(err.Error(), "link") {
		t.Fatalf("err = %v, want a refusal naming the link", err)
	}
	for _, l := range calls() {
		if strings.Contains(l, "|run ") {
			t.Fatalf("the session was started over a link: %s", l)
		}
	}
}

// RFC HJ D3: the same holds for the egress files a gateway mounts: a link
// planted in the worker's egress directory is refused before the gateway
// runs. (The worker's own write of the file follows no link it cannot write
// through: the target here is read-only, as a planted one would be.)
func TestContainer_ASymlinkedEgressFileIsRefusedBeforeTheGatewayRuns(t *testing.T) {
	t.Setenv("FAKE_RUNNING", "false") // nothing runs yet: the gateway and the session are started
	cli, calls := fakeCLI(t)
	// Short: a socket's path is limited to about 100 bytes.
	tmp, err := os.MkdirTemp("/tmp", "hjeg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	egressDir, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatal(err)
	}
	c := testContainer(t, func(o *ContainerOptions) { o.CLI = cli; o.Egress = &ContainerEgress{Dir: egressDir} })
	if err := os.MkdirAll(c.egress.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, []byte("x"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(c.egress.dir, gatewayFile)); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(root, "ws1")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err = c.Exec(context.Background(), ExecRequest{Workspace: "ws1", Root: ws, Dir: ws, Command: "true", Timeout: 10 * time.Second})
	if err == nil || !strings.Contains(err.Error(), "link") {
		t.Fatalf("err = %v, want a refusal naming the link", err)
	}
	for _, l := range calls() {
		if strings.Contains(l, "|run ") {
			t.Fatalf("a container was started over a link: %s", l)
		}
	}
}

// noLinkBelow takes only a path below its base, every component there
// present and none of them a link.
func TestNoLinkBelow_TakesOnlyALinkFreePathBelowTheBase(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "a", "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "a"), filepath.Join(base, "l")); err != nil {
		t.Fatal(err)
	}
	if err := noLinkBelow(base, filepath.Join(base, "a", "b")); err != nil {
		t.Errorf("a plain path: %v", err)
	}
	for name, p := range map[string]string{
		"the base itself":   base,
		"above the base":    filepath.Dir(base),
		"a sibling":         base + "-x/a",
		"through ..":        filepath.Join(base, "a", "..", "..", "etc"),
		"a link":            filepath.Join(base, "l"),
		"through a link":    filepath.Join(base, "l", "b"),
		"a missing element": filepath.Join(base, "a", "nope"),
	} {
		if err := noLinkBelow(base, p); err == nil {
			t.Errorf("%s (%s): accepted", name, p)
		}
	}
}

// RFC HJ D4: a docker CLI with no DOCKER_HOST, or a unix:// one, talks to a
// raw daemon socket; a tcp:// one (the docker filter) does not.
func TestRawDockerSocket_IsAnUnsetOrUnixHost(t *testing.T) {
	for host, want := range map[string]bool{
		"": true, "unix:///var/run/docker.sock": true, " unix:///x ": true,
		"tcp://docker-filter:2375": false, "ssh://host": false, "npipe:////./pipe/docker_engine": false,
	} {
		if got := RawDockerSocket(host); got != want {
			t.Errorf("RawDockerSocket(%q) = %v, want %v", host, got, want)
		}
	}
}

// ExecRequest.Env is passed to the session's command with --env, before the
// session's name; a value that is not NAME=value is refused before any call.
// (A LOOMCYCLE_ variable is named only: AnAddressValueIsNeverInTheArguments.)
func TestContainer_ExecPassesTheRequestsEnvironment(t *testing.T) {
	cli, calls := fakeCLI(t)
	c := testContainer(t, func(o *ContainerOptions) { o.CLI = cli })
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(root, "ws1")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	req := ExecRequest{Workspace: "ws1", Root: ws, Dir: ws, Command: "true", Timeout: 10 * time.Second, Env: []string{"MPLBACKEND=Agg"}}
	if _, err := c.Exec(ctx, req); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, l := range calls() {
		if strings.Contains(l, "|exec -w /workspace --env MPLBACKEND=Agg loomws-") {
			found = true
		}
	}
	if !found {
		t.Errorf("no exec call carries the variable: %q", calls())
	}
	before := len(calls())
	req.Env = []string{"NOT A NAME=x"}
	if _, err := c.Exec(ctx, req); err == nil || !strings.Contains(err.Error(), "NAME=value") {
		t.Errorf("a malformed variable: %v", err)
	}
	if len(calls()) != before {
		t.Errorf("a refused exec called the CLI: %q", calls()[before:])
	}
}

// A LOOMCYCLE_ variable a command or a started program gets (a link or
// update address, whose path is a secret) is named in the CLI's arguments
// only, its value given in the CLI's environment: never in the process
// list. Any other variable is still passed as NAME=value.
func TestContainer_AnAddressValueIsNeverInTheArguments(t *testing.T) {
	dir := t.TempDir()
	logf := filepath.Join(dir, "calls.log")
	script := "#!/bin/sh\n" +
		"printf 'args=%s env=%s\\n' \"$*\" \"$LOOMCYCLE_LINK_URL\" >> " + logf + "\n" +
		"case \"$1 $2\" in\n" +
		"  'inspect '*) echo true ;;\n" +
		"  'exec -i') exec sleep 5 ;;\n" +
		"esac\n" +
		"exit 0\n"
	cli := filepath.Join(dir, "docker")
	if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	c := testContainer(t, func(o *ContainerOptions) { o.CLI = cli })
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(root, "ws1")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	const secretURL = "http://127.0.0.1:1/0123456789abcdef-secret"
	env := []string{"LOOMCYCLE_LINK_URL=" + secretURL, "MPLBACKEND=Agg"}
	if _, err := c.Exec(ctx, ExecRequest{Workspace: "ws1", Root: ws, Dir: ws, Command: "true", Timeout: 10 * time.Second, Env: env}); err != nil {
		t.Fatal(err)
	}
	p, err := c.Start(ctx, StartRequest{Workspace: "ws1", Root: ws, Dir: ws, Argv: []string{"sleep", "9"}, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for deadline := time.Now().Add(10 * time.Second); ; {
		b, _ := os.ReadFile(logf)
		lines = strings.Split(strings.TrimSpace(string(b)), "\n")
		if strings.Contains(string(b), "args=exec -i") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the started program's call never ran: %q", lines)
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = p.Kill()
	<-p.Done()
	execs := 0
	for _, l := range lines {
		if !strings.HasPrefix(l, "args=exec -w") && !strings.HasPrefix(l, "args=exec -i") {
			continue
		}
		execs++
		args, envv, _ := strings.Cut(strings.TrimPrefix(l, "args="), " env=")
		if strings.Contains(args, "secret") || !strings.Contains(args, "--env LOOMCYCLE_LINK_URL ") || !strings.Contains(args, "--env MPLBACKEND=Agg") {
			t.Errorf("the arguments %q: want the address named, never its value, and MPLBACKEND inline", args)
		}
		if envv != secretURL {
			t.Errorf("the CLI's LOOMCYCLE_LINK_URL = %q, want the address", envv)
		}
	}
	if execs != 2 {
		t.Fatalf("%d exec calls, want 2: %q", execs, lines)
	}
}

// Ending a session while others wait to start it again (a workspace over its
// quota, between two commands) must leave them one lock: with two, two calls
// run `docker run` under one container name at once.
func TestContainer_ForgetLeavesWaitersOneLock(t *testing.T) {
	// A call that finds another running for the same workspace says so.
	dir := t.TempDir()
	cli, overlaps := filepath.Join(dir, "docker"), filepath.Join(dir, "overlaps")
	script := "#!/bin/sh\n" +
		"mkdir " + dir + "/busy 2>/dev/null || { echo \"$1\" >> " + overlaps + "; exit 0; }\n" +
		"sleep 0.01\n" +
		"rmdir " + dir + "/busy\n"
	if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	c := testContainer(t, func(o *ContainerOptions) { o.CLI = cli })
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(root, "ws1")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		safego.Go(ctx, "test.session", func() {
			defer wg.Done()
			for range 5 {
				var err error
				if i%2 == 0 {
					err = c.Forget(ctx, "ws1")
				} else {
					err = c.ensure(ctx, "ws1", ws)
				}
				if err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if b, err := os.ReadFile(overlaps); err == nil {
		t.Errorf("calls for one workspace ran at once: %q", b)
	}
	if len(c.locks) != 0 {
		t.Errorf("%d locks are kept with no user", len(c.locks))
	}
}
