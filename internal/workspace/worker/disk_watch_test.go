package worker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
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
