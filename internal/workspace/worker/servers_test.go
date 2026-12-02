package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
)

func serverOpRun(t *testing.T, w *worker, op string, args any) answer {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return w.run(context.Background(), &workspacepb.OpStart{WorkspaceId: "ws1", Op: op, Args: raw}, nil)
}

func startedServer(t *testing.T, w *worker, args workspace.ServerStartArgs) workspace.ServerInfo {
	t.Helper()
	a := serverOpRun(t, w, workspace.OpServerStart, args)
	if a.class != "" {
		t.Fatalf("start refused: %s: %s", a.class, a.detail)
	}
	var info workspace.ServerInfo
	if err := json.Unmarshal(a.output, &info); err != nil {
		t.Fatalf("answer %q: %v", a.output, err)
	}
	return info
}

func serverLogs(t *testing.T, w *worker, args workspace.ServerLogsArgs) []workspace.ServerInfo {
	t.Helper()
	a := serverOpRun(t, w, workspace.OpServerLogs, args)
	if a.class != "" {
		t.Fatalf("logs refused: %s: %s", a.class, a.detail)
	}
	var ans workspace.ServerLogsAnswer
	if err := json.Unmarshal(a.output, &ans); err != nil {
		t.Fatalf("answer %q: %v", a.output, err)
	}
	return ans.Servers
}

// freePort is a TCP port free on the loopback now.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// startPortAttempts bounds how many fresh ports startedServerOnFreePort
// tries.
const startPortAttempts = 5

// startedServerOnFreePort starts command(port), declaring port, on a port
// freePort picked, and waits until the server's output shows ready, which
// it must print once it has bound port.
//
// freePort frees the port before the server binds it, and on a loopback
// other test jobs share another process can take it in between: the server
// then ends with "Address already in use", while a bare port check would
// see the other process listening. start must declare the port up front,
// so the server cannot choose its own; such a start is retried on a fresh
// port instead.
func startedServerOnFreePort(t *testing.T, w *worker, command func(port int) string, ready string) workspace.ServerInfo {
	t.Helper()
	var last string
	for range startPortAttempts {
		port := freePort(t)
		info := startedServer(t, w, workspace.ServerStartArgs{Command: command(port), Port: port})
		var cur workspace.ServerInfo
		waitFor(t, "the server to bind its port or end", func() bool {
			got := serverLogs(t, w, workspace.ServerLogsArgs{Server: info.Server})
			if len(got) != 1 {
				t.Fatalf("logs of %s = %+v", info.Server, got)
			}
			cur = got[0]
			return !cur.Running || (cur.Output != nil && strings.Contains(*cur.Output, ready))
		})
		out := ""
		if cur.Output != nil {
			out = *cur.Output
		}
		if strings.Contains(out, ready) {
			return info
		}
		if !strings.Contains(out, "Address already in use") {
			t.Fatalf("the server ended before it bound port %d:\n%s", port, out)
		}
		last = out
	}
	t.Fatalf("every one of %d ports was taken before the server bound it; last:\n%s", startPortAttempts, last)
	return workspace.ServerInfo{}
}

func requirePython(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not on PATH")
	}
}

// waitFor polls cond until it holds or the time is up.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// listening reports whether anything accepts a connection on port: the
// check that a server is gone, which a 404 from a server still running
// would not be.
func listening(port int) bool {
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func answers(port int) bool {
	c := http.Client{Timeout: time.Second}
	resp, err := c.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/hello.txt")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode == 200 && string(b) == "hi from the workspace"
}

// A server outlives the op that started it: it answers on its port after
// start returned, logs shows what it wrote, and stop ends it (RFC GW §5.3).
func TestServers_StartedServerOutlivesTheOpAndStopEndsIt(t *testing.T) {
	requirePython(t)
	w, root := newTestWorker(t)
	if err := os.WriteFile(filepath.Join(root, "ws1", "hello.txt"), []byte("hi from the workspace"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.servers.Close() })
	// -u: http.server's "Serving HTTP on" line, printed once it has bound,
	// is the ready marker, and a pipe would hold it in a buffer.
	info := startedServerOnFreePort(t, w, func(port int) string {
		return fmt.Sprintf("echo booting; python3 -u -m http.server %d --bind 127.0.0.1", port)
	}, "Serving HTTP on")
	port := info.Port
	if !info.Running || port == 0 {
		t.Fatalf("start = %+v, want it running on its port", info)
	}
	waitFor(t, "the server to answer", func() bool { return answers(port) })
	waitFor(t, "the log to show the boot line", func() bool {
		got := serverLogs(t, w, workspace.ServerLogsArgs{Server: info.Server})
		return len(got) == 1 && got[0].Output != nil && strings.Contains(*got[0].Output, "booting")
	})
	// A start retried on a fresh port leaves its ended servers listed.
	var running []workspace.ServerInfo
	for _, s := range serverLogs(t, w, workspace.ServerLogsArgs{}) {
		if s.Output != nil {
			t.Errorf("logs without server carries output: %+v", s)
		}
		if s.Running {
			running = append(running, s)
		}
	}
	if len(running) != 1 || running[0].Server != info.Server {
		t.Errorf("logs without server = %+v, want %s alone running", running, info.Server)
	}
	a := serverOpRun(t, w, workspace.OpServerStop, workspace.ServerStopArgs{Server: info.Server})
	if a.class != "" || !strings.Contains(string(a.output), `"stopped":true`) {
		t.Fatalf("stop = %s %s %s", a.class, a.detail, a.output)
	}
	waitFor(t, "the server to stop listening", func() bool { return !listening(port) })
	if got := serverLogs(t, w, workspace.ServerLogsArgs{Server: info.Server}); len(got) != 1 || got[0].Running || got[0].EndedAt.IsZero() {
		t.Errorf("after stop logs = %+v, want it ended", got)
	}
	// A second stop finds it ended.
	if a := serverOpRun(t, w, workspace.OpServerStop, workspace.ServerStopArgs{Server: info.Server}); !strings.Contains(string(a.output), `"stopped":false`) {
		t.Errorf("second stop = %s", a.output)
	}
}

// processGone reports whether pid has exited (a zombie counts as gone:
// kill(pid, 0) still succeeds on one).
func processGone(pid int) bool {
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	st := strings.TrimSpace(string(out))
	return err != nil || st == "" || strings.HasPrefix(st, "Z")
}

// startChildServer starts, in ws1, a server that is a child of the shell
// the command line runs (so ending only the shell would leave it), and
// returns its port and the child's pid. The server binds a port the kernel
// picks and its log names it: a port picked here and bound there could be
// taken in between, and then listening would see the other process.
func startChildServer(t *testing.T, w *worker, root string) (port, pid int) {
	t.Helper()
	info := startedServer(t, w, workspace.ServerStartArgs{Command: "python3 -u -m http.server 0 --bind 127.0.0.1 & echo $! > child.pid; wait"})
	served := regexp.MustCompile(`Serving HTTP on \S+ port (\d+)`)
	waitFor(t, "the server to report its port", func() bool {
		got := serverLogs(t, w, workspace.ServerLogsArgs{Server: info.Server})
		if len(got) != 1 || got[0].Output == nil {
			return false
		}
		m := served.FindStringSubmatch(*got[0].Output)
		if m == nil {
			return false
		}
		port, _ = strconv.Atoi(m[1])
		return true
	})
	waitFor(t, "the server to listen", func() bool { return listening(port) })
	b, err := os.ReadFile(filepath.Join(root, "ws1", "child.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Never leave a server behind a failed test.
		if !processGone(pid) {
			_ = exec.Command("kill", "-9", strconv.Itoa(pid)).Run()
		}
	})
	return port, pid
}

// A server and what it started end when its workspace is removed (the op a
// release and the run-end release send): nothing keeps serving, or runs,
// for a workspace that is gone.
func TestServers_RemovingTheWorkspaceEndsItsServersAndTheirChildren(t *testing.T) {
	requirePython(t)
	w, root := newTestWorker(t)
	port, pid := startChildServer(t, w, root)
	if a := w.run(context.Background(), &workspacepb.OpStart{WorkspaceId: "ws1", Op: workspace.OpRemove}, nil); a.class != "" {
		t.Fatalf("remove refused: %s: %s", a.class, a.detail)
	}
	waitFor(t, "the server to stop listening", func() bool { return !listening(port) })
	waitFor(t, "the server's process to end", func() bool { return processGone(pid) })
	if got := w.servers.list("ws1"); len(got) != 0 {
		t.Errorf("servers after removal = %d, want none", len(got))
	}
}

// The workspaces a worker removes at attach (released or lost while it was
// away, then reconciled) take their servers with them.
func TestServers_ReconciledRemovalEndsItsServers(t *testing.T) {
	requirePython(t)
	w, root := newTestWorker(t)
	port, pid := startChildServer(t, w, root)
	if gone := w.removeAll([]string{"ws1"}, slog.Default()); len(gone) != 1 {
		t.Fatalf("removeAll = %v", gone)
	}
	waitFor(t, "the server to stop listening", func() bool { return !listening(port) })
	waitFor(t, "the server's process to end", func() bool { return processGone(pid) })
}

// The worker's stop ends every server.
func TestServers_CloseEndsEveryServer(t *testing.T) {
	requirePython(t)
	w, root := newTestWorker(t)
	if err := os.WriteFile(filepath.Join(root, "ws1", "hello.txt"), []byte("hi from the workspace"), 0o600); err != nil {
		t.Fatal(err)
	}
	port, pid := startChildServer(t, w, root)
	w.servers.Close()
	waitFor(t, "the server to stop listening", func() bool { return !listening(port) })
	waitFor(t, "the server's process to end", func() bool { return processGone(pid) })
}

// A workspace runs at most MaxServers at once; an ended one does not count.
func TestServers_AFifthRunningServerIsRefused(t *testing.T) {
	w, _ := newTestWorker(t)
	t.Cleanup(func() { w.servers.Close() })
	for i := range workspace.MaxServers {
		if info := startedServer(t, w, workspace.ServerStartArgs{Command: "sleep 60"}); info.Server != "srv-"+strconv.Itoa(i+1) {
			t.Fatalf("server %d = %+v", i, info)
		}
	}
	a := serverOpRun(t, w, workspace.OpServerStart, workspace.ServerStartArgs{Command: "sleep 60"})
	if a.class != workspace.ClassServerLimit {
		t.Fatalf("fifth start = %q %s, want %s", a.class, a.detail, workspace.ClassServerLimit)
	}
	if a := serverOpRun(t, w, workspace.OpServerStop, workspace.ServerStopArgs{Server: "srv-2"}); a.class != "" {
		t.Fatalf("stop: %s %s", a.class, a.detail)
	}
	if info := startedServer(t, w, workspace.ServerStartArgs{Command: "sleep 60"}); info.Server != "srv-5" {
		t.Errorf("start after a stop = %+v, want srv-5", info)
	}
}

// A server that ends at once says why in start's own answer.
func TestServers_AServerThatEndsAtOnceReportsItsOutput(t *testing.T) {
	w, _ := newTestWorker(t)
	info := startedServer(t, w, workspace.ServerStartArgs{Command: "echo no such thing >&2; exit 3"})
	if info.Running || info.Output == nil || !strings.Contains(*info.Output, "no such thing") {
		t.Errorf("start = %+v, want it ended with its output", info)
	}
}

// The operator's command list holds for a server as for exec.
func TestServers_StartIsHeldToTheCommandList(t *testing.T) {
	w, _ := newTestWorker(t, "python3")
	a := serverOpRun(t, w, workspace.OpServerStart, workspace.ServerStartArgs{Command: "sh -c 'sleep 60'"})
	if a.class != workspace.ClassRefused {
		t.Errorf("start of an unlisted command = %q %s, want %s", a.class, a.detail, workspace.ClassRefused)
	}
	if got := w.servers.list("ws1"); len(got) != 0 {
		t.Errorf("a refused start left %d servers", len(got))
	}
}

// Unknown server ids, bad ports and a cwd out of the workspace are refused.
func TestServers_RefusesBadArguments(t *testing.T) {
	w, _ := newTestWorker(t)
	for name, c := range map[string]struct {
		op   string
		args any
		want string
	}{
		"stop unknown":   {workspace.OpServerStop, workspace.ServerStopArgs{Server: "srv-9"}, workspace.ClassServerNotFound},
		"logs unknown":   {workspace.OpServerLogs, workspace.ServerLogsArgs{Server: "srv-9"}, workspace.ClassServerNotFound},
		"port too big":   {workspace.OpServerStart, workspace.ServerStartArgs{Command: "true", Port: 70000}, workspace.ClassInvalid},
		"cwd out":        {workspace.OpServerStart, workspace.ServerStartArgs{Command: "true", Cwd: ".."}, workspace.ClassInvalid},
		"empty":          {workspace.OpServerStart, workspace.ServerStartArgs{Command: "  "}, workspace.ClassInvalid},
		"tail too large": {workspace.OpServerLogs, workspace.ServerLogsArgs{TailBytes: workspace.ServerLogBytes + 1}, workspace.ClassInvalid},
	} {
		if a := serverOpRun(t, w, c.op, c.args); a.class != c.want {
			t.Errorf("%s: class %q (%s), want %q", name, a.class, a.detail, c.want)
		}
	}
}

// The ring keeps the latest bytes and says when earlier ones were dropped.
func TestRing_KeepsTheLatestBytes(t *testing.T) {
	r := &ring{max: 8}
	_, _ = r.Write([]byte("abcdef"))
	if b, dropped := r.tail(100); string(b) != "abcdef" || dropped {
		t.Errorf("tail = %q %v", b, dropped)
	}
	_, _ = r.Write([]byte("ghij"))
	if b, dropped := r.tail(100); string(b) != "cdefghij" || !dropped {
		t.Errorf("tail = %q %v, want the last 8 and dropped", b, dropped)
	}
	if b, dropped := r.tail(3); string(b) != "hij" || !dropped {
		t.Errorf("tail(3) = %q %v", b, dropped)
	}
}

// A restore replaces the workspace's folder, so nothing may keep running in
// the old one: a server (RFC GW P9) ends with the interpreters and the
// session (RFC GW P6), and nothing keeps serving files the restore removed.
func TestServers_RestoreEndsTheWorkspacesServers(t *testing.T) {
	requirePython(t)
	w, root := newTestWorker(t)
	writeFile(t, filepath.Join(root, "ws1", "keep.txt"), 3)
	ck := checkpoint(t, w, "ws1", workspace.CheckpointArgs{})
	port, pid := startChildServer(t, w, root)
	mustOK(t, fop(t, w, "ws1", workspace.OpRestore, workspace.CheckpointRef{Checkpoint: ck.ID}), "restore")
	waitFor(t, "the server to stop listening", func() bool { return !listening(port) })
	waitFor(t, "the server's process to end", func() bool { return processGone(pid) })
	if got := w.servers.list("ws1"); len(got) != 0 {
		t.Errorf("servers after the restore = %d, want none", len(got))
	}
}

// The runtime's own ports, as the worker knows them (a loopback dispatcher
// it attaches to), are never a tunnel's on the host engine, whatever a
// server declares.
func TestRuntimePort_NamesLoopbackDispatcherPortsOnly(t *testing.T) {
	w := &worker{opt: Options{Target: "127.0.0.1:7443, dns:///localhost:7444,[::1]:7445,core.internal:7446,0.0.0.0:7447"}}
	for port, want := range map[int]bool{7443: true, 7444: true, 7445: true, 7446: false, 7447: true, 8080: false} {
		if got := w.runtimePort(port); got != want {
			t.Errorf("runtimePort(%d) = %v, want %v", port, got, want)
		}
	}
}
