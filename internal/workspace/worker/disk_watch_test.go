package worker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
	"github.com/denn-gubsky/loomcycle/internal/workspace/kernel"
)

// What runs in a workspace is stopped soon after its files pass the quota,
// not measured only once it ends.

// slowWriter appends 100 KiB every 50 ms for about 15 s: some 30 MB when
// nothing stops it. It ends by itself, so a failed test leaves no writer.
const slowWriter = `i=0; while [ $i -lt 300 ]; do head -c 102400 /dev/zero >> big; i=$((i+1)); sleep 0.05; done`

const slowWriterTotal = 300 * 102400

func quotaWorker(t *testing.T, quota int64) (*worker, string) {
	t.Helper()
	w, root := newTestWorker(t)
	if err := w.setLimit("ws1", quota); err != nil {
		t.Fatal(err)
	}
	return w, filepath.Join(root, "ws1", "big")
}

func wantStoppedShort(t *testing.T, big string) {
	t.Helper()
	fi, err := os.Stat(big)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() >= slowWriterTotal {
		t.Errorf("the writer wrote all its %d bytes", fi.Size())
	}
}

func TestDiskWatch_ACommandPastTheQuotaIsStopped(t *testing.T) {
	w, big := quotaWorker(t, 500<<10)
	a := runOp(t, w, workspace.OpExec, workspace.ExecArgs{Command: slowWriter, TimeoutMS: 60000})
	if a.class != workspace.ClassOverQuota || !strings.Contains(a.detail, "stopped while it ran") {
		t.Fatalf("the writer = %q %q, want it stopped for the quota", a.class, a.detail)
	}
	wantStoppedShort(t, big)
	if a := runOp(t, w, workspace.OpExec, workspace.ExecArgs{Command: "true", TimeoutMS: 5000}); a.class != workspace.ClassOverQuota {
		t.Errorf("the next command = %q, want %s", a.class, workspace.ClassOverQuota)
	}
	w.disk.mu.Lock()
	defer w.disk.mu.Unlock()
	if len(w.disk.by) != 0 {
		t.Errorf("%d workspaces are still measured with nothing running", len(w.disk.by))
	}
}

func TestDiskWatch_ACommandWithinTheQuotaRunsToItsEnd(t *testing.T) {
	w, _ := quotaWorker(t, 1<<20)
	a := runOp(t, w, workspace.OpExec, workspace.ExecArgs{Command: "head -c 1000 /dev/zero > small; sleep 2.5; echo done", TimeoutMS: 60000})
	if a.class != "" || !strings.Contains(string(a.output), "done") {
		t.Errorf("a command within the quota = %q %q %s", a.class, a.detail, a.output)
	}
}

func TestDiskWatch_AServerPastTheQuotaIsStopped(t *testing.T) {
	w, big := quotaWorker(t, 500<<10)
	t.Cleanup(w.servers.Close)
	info := startedServer(t, w, workspace.ServerStartArgs{Command: slowWriter})
	srv := w.servers.get("ws1", info.Server)
	<-srv.ended
	wantStoppedShort(t, big)
	got := serverLogs(t, w, workspace.ServerLogsArgs{Server: info.Server})
	if len(got) != 1 || got[0].Output == nil || !strings.Contains(*got[0].Output, "passed its disk quota") {
		t.Errorf("the server's output does not say why it ended: %+v", got)
	}
	waitFor(t, "the workspace to be marked full", func() bool { return w.usageOf("ws1").full.Load() })
}

func TestDiskWatch_ACellPastTheQuotaIsStopped(t *testing.T) {
	requirePython(t)
	w, big := quotaWorker(t, 500<<10)
	root := w.opt.Root
	w.kernels = kernel.NewManager(kernel.Options{Engine: w.engine, DriverDir: filepath.Join(root, driversDir), MarkDir: root})
	t.Cleanup(w.kernels.Close)
	real, err := filepath.EvalSymlinks(filepath.Join(root, "ws1"))
	if err != nil {
		t.Fatal(err)
	}
	code := "import time\nfor i in range(300):\n  with open('big', 'ab') as f: f.write(bytes(102400))\n  time.sleep(0.05)"
	raw, _ := json.Marshal(workspace.RunCellArgs{Code: code, Kernel: "python", TimeoutMS: 60000, GraceMS: 2000})
	a := w.kernelOp(context.Background(), "ws1", real, workspace.OpRunCell, raw)
	if a.class != workspace.ClassOverQuota {
		t.Fatalf("the cell = %q %q, want it stopped for the quota", a.class, a.detail)
	}
	// The cell is interrupted after the answer; a reset waits for its end.
	if _, err := w.kernels.Reset(context.Background(), "ws1", kernel.Python); err != nil {
		t.Fatal(err)
	}
	wantStoppedShort(t, big)
}

// The refusal of a stopped command ends with the last lines it printed, within
// the 1024 bytes the core keeps of a detail.
func TestDiskWatch_AStoppedCommandsOutputEndIsReturned(t *testing.T) {
	w, _ := quotaWorker(t, 500<<10)
	a := runOp(t, w, workspace.OpExec, workspace.ExecArgs{Command: "head -c 5000 /dev/zero | tr '\\0' x; echo; echo step-two; " + slowWriter, TimeoutMS: 60000})
	if a.class != workspace.ClassOverQuota || !strings.HasSuffix(a.detail, "its output ended:\nstep-two\n") {
		t.Errorf("the writer = %q %q, want its output's end", a.class, a.detail)
	}
	if len(a.detail) > 1024 {
		t.Errorf("the detail is %d bytes, over what the core keeps", len(a.detail))
	}
}

// forgets counts the sessions ended, on a worker of engine name.
func forgets(w *worker, name string) *int {
	n := 0
	w.opt.Engine = name
	w.engine = &countForget{Engine: w.engine, n: &n}
	return &n
}

type countForget struct {
	engine.Engine
	n *int
}

func (e *countForget) Forget(context.Context, string) error { *e.n++; return nil }

// A command that ends over the quota may have left a process writing, and
// the next command is refused before it is watched: on the container engine
// the session ends before the command answers. The host engine has none.
func TestDiskWatch_TheSessionEndsWithAFullWorkspace(t *testing.T) {
	for _, c := range []struct {
		name, engine, command string
		want                  int
	}{
		{"over the quota", workspace.EngineContainer, "head -c 600000 /dev/zero > big", 1},
		{"within it", workspace.EngineContainer, "head -c 6000 /dev/zero > big", 0},
		{"over it on the host engine", workspace.EngineHost, "head -c 600000 /dev/zero > big", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, _ := quotaWorker(t, 500<<10)
			n := forgets(w, c.engine)
			if a := runOp(t, w, workspace.OpExec, workspace.ExecArgs{Command: c.command, TimeoutMS: 20000}); a.class != "" {
				t.Fatalf("the command = %q %q", a.class, a.detail)
			}
			if *n != c.want {
				t.Errorf("sessions ended = %d, want %d", *n, c.want)
			}
		})
	}
}

// A file renamed during the walk can be counted at both its names, so one count
// over the quota after a command neither ends the session nor marks the
// workspace full: the count is made again first.
func TestDiskWatch_OneFalseCountAfterACommandEndsNoSession(t *testing.T) {
	w, big := quotaWorker(t, 500<<10)
	n := forgets(w, workspace.EngineContainer)
	counts := 0
	w.measured = func() {
		// The first count is the one before the command; the second finds
		// the workspace over its quota, and what it counted is gone after it.
		if counts++; counts == 2 {
			if !w.usageOf("ws1").full.Load() {
				t.Error("the count after the command was not over the quota")
			}
			if err := os.Remove(big); err != nil {
				t.Error(err)
			}
		}
	}
	if a := runOp(t, w, workspace.OpExec, workspace.ExecArgs{Command: "head -c 600000 /dev/zero > big", TimeoutMS: 20000}); a.class != "" {
		t.Fatalf("the command = %q %q", a.class, a.detail)
	}
	if *n != 0 {
		t.Errorf("sessions ended = %d, want 0", *n)
	}
	if w.usageOf("ws1").full.Load() {
		t.Error("the workspace is marked full")
	}
}

// The core masks a secret it finds whole or by its start, so the output a
// refusal carries never starts inside a line when a later line starts in it.
func TestStoppedForQuota_TheOutputStartsAtALine(t *testing.T) {
	line := strings.Repeat("s", maxStoppedOutput)
	for _, c := range []struct{ name, out, want string }{
		{"short output is whole", "one\ntwo\n", "one\ntwo\n"},
		{"the cut line is left out", "TOKEN=" + line[:100] + "\n" + line[:600] + "\n", line[:600] + "\n"},
		{"a tail that starts a line is whole", "first\n" + line, line},
		{"one long line that ended", "TOKEN=" + line + "\n", ""},
		{"no line break", "TOKEN=" + line, line},
		{"no line break, cut inside a character", "é" + line[1:], line[1:]},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, got, _ := strings.Cut(stoppedForQuota(workspace.Usage{}, []byte(c.out)).detail, "; its output ended:\n")
			if got != c.want {
				t.Errorf("output = %q, want %q", got, c.want)
			}
		})
	}
}

// A panic in what runs must not leave the workspace measured for ever.
func TestDiskWatch_APanicLeavesNoWatch(t *testing.T) {
	w, big := quotaWorker(t, 500<<10)
	func() {
		defer func() { _ = recover() }()
		w.commandInQuota(context.Background(), "ws1", filepath.Dir(big), func(context.Context) answer { panic("boom") })
	}()
	w.disk.mu.Lock()
	defer w.disk.mu.Unlock()
	if len(w.disk.by) != 0 {
		t.Error("the workspace is still measured")
	}
}

func TestDiskWatch_TheRestBetweenWalksIsBounded(t *testing.T) {
	for took, want := range map[time.Duration]time.Duration{
		0:                      time.Second,
		500 * time.Millisecond: 4500 * time.Millisecond,
		10 * time.Second:       10 * time.Second,
	} {
		if got := diskRest(took); got != want {
			t.Errorf("after a walk of %v the next waits %v, want %v", took, got, want)
		}
	}
}
