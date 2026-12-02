package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// RFC GW §5.3 servers through the Workspace tool and a real host-engine
// worker.

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// startPortAttempts bounds how many fresh ports startServer tries.
const startPortAttempts = 5

// startServer starts command(port) as a server of workspace name that
// declares port, and waits until the server's own output shows ready, which
// it must print once it has bound port. It returns the port and the
// server's id.
//
// pick (freeLoopbackPort) frees the port it returns before the server binds
// it, and on a loopback other test jobs share another process can take it
// in between: the server then ends with "Address already in use", while a
// bare port check would see the other process listening. start must
// declare the port up front, so the server cannot choose its own; such a
// start is retried on a fresh port instead.
func startServer(t *testing.T, f *wsFixture, ctx context.Context, name string, command func(port int) string, ready string, pick func(*testing.T) int) (int, string) {
	t.Helper()
	var last string
	for range startPortAttempts {
		port := pick(t)
		in, err := json.Marshal(map[string]any{"op": "start", "name": name, "command": command(port), "port": port})
		if err != nil {
			t.Fatal(err)
		}
		res := f.call(t, ctx, string(in))
		var info workspace.ServerInfo
		if err := json.Unmarshal([]byte(res.Text), &info); err != nil || info.Server == "" {
			t.Fatalf("start = %s", res.Text)
		}
		running, out := info.Running, ""
		if info.Output != nil {
			out = *info.Output
		}
		logs := fmt.Sprintf(`{"op":"logs","name":%q,"server":%q}`, name, info.Server)
		eventually(t, "the server to bind its port or end", func() bool {
			if !running || strings.Contains(out, ready) {
				return true
			}
			var la workspace.ServerLogsAnswer
			if err := json.Unmarshal([]byte(f.mustOK(t, ctx, logs).Text), &la); err != nil || len(la.Servers) != 1 {
				t.Fatalf("logs of %s: %v", info.Server, err)
			}
			running, out = la.Servers[0].Running, ""
			if o := la.Servers[0].Output; o != nil {
				out = *o
			}
			return false
		})
		if strings.Contains(out, ready) {
			return port, info.Server
		}
		if !strings.Contains(out, "Address already in use") {
			t.Fatalf("the server ended before it bound port %d:\n%s", port, out)
		}
		last = out
	}
	t.Fatalf("every one of %d ports was taken before the server bound it; last:\n%s", startPortAttempts, last)
	return 0, ""
}

// boundPortFrom waits for a "ready <port>" line in output, from a process
// that bound a port the kernel picked, and returns the port.
func boundPortFrom(t *testing.T, what string, output func() string) int {
	t.Helper()
	port := 0
	eventually(t, what+" to report its port", func() bool {
		for _, line := range strings.Split(output(), "\n") {
			if p, ok := strings.CutPrefix(line, "ready "); ok {
				if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil {
					port = n
					return true
				}
			}
		}
		return false
	})
	return port
}

func portListening(port int) bool {
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A server started in a run's workspace keeps running after the call, and
// the run's release of the workspace ends it.
func TestWorkspaceServer_StartsAndEndsWithTheWorkspacesRelease(t *testing.T) {
	needProgram(t, "python3")
	f := newWSFixture(t, lifecycle.Limits{})
	ctx := f.runCtx(t, "alice", "", wsFull)
	f.mustOK(t, ctx, `{"op":"open","name":"web"}`)
	// -u: http.server's "Serving HTTP on" line, printed once it has bound,
	// is the ready marker, and a pipe would hold it in a buffer.
	port, id := startServer(t, f, ctx, "web", func(port int) string {
		return fmt.Sprintf("python3 -u -m http.server %d --bind 127.0.0.1", port)
	}, "Serving HTTP on", freeLoopbackPort)
	eventually(t, "the server to listen", func() bool { return portListening(port) })
	logs := f.mustOK(t, ctx, `{"op":"logs","name":"web"}`)
	var la workspace.ServerLogsAnswer
	if err := json.Unmarshal([]byte(logs.Text), &la); err != nil {
		t.Fatal(err)
	}
	// A start retried on a fresh port leaves its ended servers listed.
	var running []workspace.ServerInfo
	for _, s := range la.Servers {
		if s.Running {
			running = append(running, s)
		}
	}
	if len(running) != 1 || running[0].Server != id || running[0].Port != port {
		t.Errorf("logs = %s, want %s alone running on %d", logs.Text, id, port)
	}
	f.mustOK(t, ctx, `{"op":"release","name":"web"}`)
	eventually(t, "the server to stop listening after release", func() bool { return !portListening(port) })
}

// stop ends a server; a server that ends at once is reported as an error
// with its output.
func TestWorkspaceServer_StopAndAFailedStart(t *testing.T) {
	f := newWSFixture(t, lifecycle.Limits{})
	ctx := f.runCtx(t, "alice", "", wsFull)
	f.mustOK(t, ctx, `{"op":"open","name":"web"}`)
	f.mustOK(t, ctx, `{"op":"start","name":"web","command":"sleep 60"}`)
	if res := f.mustOK(t, ctx, `{"op":"stop","name":"web","server":"srv-1"}`); !strings.Contains(res.Text, `"stopped":true`) {
		t.Errorf("stop = %s", res.Text)
	}
	res := f.call(t, ctx, `{"op":"start","name":"web","command":"echo cannot bind >&2; exit 1"}`)
	if !res.IsError || !strings.Contains(res.Text, "cannot bind") {
		t.Errorf("a start that ended at once = %v %s, want an error carrying its output", res.IsError, res.Text)
	}
	if res := f.call(t, ctx, `{"op":"stop","name":"web","server":"srv-9"}`); !res.IsError || !strings.Contains(res.Text, workspace.ClassServerNotFound) {
		t.Errorf("stop of an unknown server = %s", res.Text)
	}
}

// Servers are commands: an agent without exec can neither start one nor
// read its output, and another run cannot reach the workspace at all.
func TestWorkspaceServer_NeedsTheExecGrantAndThePin(t *testing.T) {
	f := newWSFixture(t, lifecycle.Limits{})
	owner := f.runCtx(t, "alice", "", wsFull)
	f.mustOK(t, owner, `{"op":"open","name":"web"}`)
	reader := f.runCtx(t, "alice", "", tools.WorkspacePolicyValue{Read: true, Write: true, Open: true})
	f.mustOK(t, reader, `{"op":"open","name":"web"}`)
	for _, in := range []string{`{"op":"start","name":"web","command":"sleep 60"}`, `{"op":"stop","name":"web","server":"srv-1"}`, `{"op":"logs","name":"web"}`} {
		if res := f.call(t, reader, in); !res.IsError || !strings.Contains(res.Text, "not_granted") {
			t.Errorf("%s without exec = %s, want not_granted", in, res.Text)
		}
	}
	f.mustOK(t, owner, `{"op":"start","name":"web","command":"sleep 60"}`)
	other := f.runCtx(t, "bob", "", wsFull)
	for _, in := range []string{`{"op":"logs","name":"web"}`, `{"op":"stop","name":"web","server":"srv-1"}`} {
		if res := f.call(t, other, in); !res.IsError || !strings.Contains(res.Text, "not_found") {
			t.Errorf("%s from another run = %s, want not_found", in, res.Text)
		}
	}
	// A share never reaches a server (D20: never commands).
	if res := f.call(t, owner, `{"op":"logs","name":"web@a_alice"}`); !res.IsError {
		t.Errorf("logs on a shared name = %s, want refused", res.Text)
	}
	_ = context.Background()
}

// Arguments another op takes, and bad values, are refused before the
// worker.
func TestWorkspaceServer_StrictArguments(t *testing.T) {
	f := newWSFixture(t, lifecycle.Limits{})
	ctx := f.runCtx(t, "alice", "", wsFull)
	f.mustOK(t, ctx, `{"op":"open","name":"web"}`)
	for _, in := range []string{
		`{"op":"start","name":"web"}`,
		`{"op":"start","name":"web","command":"true","port":70000}`,
		`{"op":"start","name":"web","command":"true","timeout_s":5}`,
		`{"op":"stop","name":"web"}`,
		`{"op":"logs","name":"web","tail_bytes":10}`,
		`{"op":"exec","name":"web","command":"true","server":"srv-1"}`,
	} {
		if res := f.call(t, ctx, in); !res.IsError || !strings.Contains(res.Text, "invalid_argument") {
			t.Errorf("%s = %s, want invalid_argument", in, res.Text)
		}
	}
}
