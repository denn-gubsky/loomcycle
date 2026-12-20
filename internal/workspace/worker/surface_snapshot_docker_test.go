package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
)

// snapLeakPage tries every way out a page has, then says it is done: a
// workspace server on the session's loopback, a host name and the
// internet. None may answer: the driver answers only from the bundle.
const snapLeakPage = `<!doctype html><html><head><script src="./leak.js"></script></head><body style="background:#3c6"><h1>snapshot</h1></body></html>`

const snapLeakJS = `window.addEventListener("load", async () => {
  const reached = [];
  for (const url of ["http://127.0.0.1:8765/leak", "http://localhost:8765/by-name", "https://example.com/"]) {
    try { await fetch(url); reached.push(url); } catch (_) {}
  }
  window.__fluidSnapshot = { done: true, notices: [], errors: reached };
});`

// RFC IE §4.2 in a real session of the browser image: the worker finds the
// driver at its start, the driver draws the bundle and the picture is a
// PNG, and nothing the page asks for leaves the browser, not even the
// workspace's own server on the session's loopback.
func TestContainerSurfaceSnapshot_DrawsTheBundleAndReachesNothing(t *testing.T) {
	skip := t.Skipf
	if os.Getenv("LOOMCYCLE_REQUIRE_DOCKER") == "1" {
		skip = t.Fatalf
	}
	cli, err := exec.LookPath("docker")
	if err != nil {
		skip("no docker on PATH: %v", err)
		return
	}
	if out, err := exec.Command(cli, "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		skip("the container daemon does not answer: %v: %s", err, out)
		return
	}
	image := os.Getenv(browserImageEnv)
	if image == "" {
		if os.Getenv("LOOMCYCLE_REQUIRE_DOCKER") == "1" {
			t.Fatalf("%s is not set: run scripts/release/ts-workspace-bundle.sh, build Dockerfile.workspace --target browser and name it", browserImageEnv)
		}
		t.Skipf("%s is not set", browserImageEnv)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "ws1"), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := engine.NewContainer(engine.ContainerOptions{
		CLI: cli, Image: image, User: fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), WorkerKey: engine.WorkerKey(t.Name(), root),
		MemoryMB: 1024, Pids: 256, TmpMB: 256,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if ok, err := c.ProbeSnapshot(ctx); err != nil || !ok {
		t.Fatalf("ProbeSnapshot = %v, %v; want the browser image to carry the driver", ok, err)
	}
	w := &worker{opt: Options{Root: root, Capacity: 4, Engine: workspace.EngineContainer, Labels: []string{workspace.LabelBrowser, workspace.LabelSurfaceSnapshot}}, engine: c}
	t.Cleanup(w.servers.Close)
	if err := os.WriteFile(filepath.Join(root, "ws1", "page.py"), []byte(shotServer), 0o644); err != nil {
		t.Fatal(err)
	}
	const port = 8765
	info := startedServer(t, w, workspace.ServerStartArgs{Command: fmt.Sprintf("python3 page.py %d %d", port, port+1), Port: port})
	deadline := time.Now().Add(60 * time.Second)
	for {
		res, err := c.Exec(ctx, engine.ExecRequest{Workspace: "ws1", Root: filepath.Join(root, "ws1"), Dir: filepath.Join(root, "ws1"),
			Command: fmt.Sprintf(`python3 -c "import socket; socket.create_connection(('127.0.0.1', %d), 2)"`, port), Timeout: 10 * time.Second})
		if err == nil && res.ExitCode == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	const entry = "/v1/workspaces/exposures/snapshot/"
	bundle, err := json.Marshal(workspace.SnapshotBundle{Entry: entry, Files: map[string]workspace.SnapshotFile{
		entry:             {Headers: map[string]string{"Content-Type": "text/html; charset=utf-8"}, Body: []byte(snapLeakPage)},
		entry + "leak.js": {Headers: map[string]string{"Content-Type": "text/javascript"}, Body: []byte(snapLeakJS)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	a := snapRun(t, w, workspace.SurfaceSnapshotArgs{Width: 640, Height: 480, Scale: 1, MaxHeight: 4000}, string(bundle))
	if a.class != "" {
		t.Fatalf("snapshot: %s %s", a.class, a.detail)
	}
	res, err := workspace.ParseSnapshotOutput(a.output)
	if err != nil {
		t.Fatalf("output: %v", err)
	}
	if res.Report.Width != 640 || res.Report.Height != 480 {
		t.Errorf("report = %+v", res.Report)
	}
	if len(res.Report.Errors) != 0 {
		t.Errorf("the page reached %v", res.Report.Errors)
	}
	log := string(serverOpRun(t, w, workspace.OpServerLogs, workspace.ServerLogsArgs{Server: info.Server}).output)
	if strings.Contains(log, "/leak") || strings.Contains(log, "/by-name") {
		t.Errorf("the workspace's server was reached from the snapshot: %s", log)
	}
}
