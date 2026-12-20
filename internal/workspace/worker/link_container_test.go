package worker

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
	"github.com/denn-gubsky/loomcycle/internal/workspace/link"
)

// loomlink's path in the session image is the one the engine's probe looks
// for, and the host engine's copy carries the same name.
func TestLinkRelay_TheImagePathIsLoomlinks(t *testing.T) {
	if want := link.ImageBinDir + "/" + link.Command; engine.ImageLoomlink != want {
		t.Fatalf("engine.ImageLoomlink = %q, want %q", engine.ImageLoomlink, want)
	}
}

// requireRelayImage is the docker check update_relay_test.go makes inline:
// the CLI and the session image named by relayImageEnv.
func requireRelayImage(t *testing.T) (string, string) {
	t.Helper()
	skip := t.Skipf
	if os.Getenv("LOOMCYCLE_REQUIRE_DOCKER") == "1" {
		skip = t.Fatalf
	}
	cli, err := exec.LookPath("docker")
	if err != nil {
		skip("no docker on PATH: %v", err)
		return "", ""
	}
	if out, err := exec.Command(cli, "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		skip("the container daemon does not answer: %v: %s", err, out)
		return "", ""
	}
	image := os.Getenv(relayImageEnv)
	if image == "" {
		skip("%s is not set: run scripts/release/ts-workspace-bundle.sh, build Dockerfile.workspace and name it", relayImageEnv)
		return "", ""
	}
	return cli, image
}

// In a container session a linked process finds loomlink on the image's
// PATH and reaches its workspace's channels through the session's relay;
// the image's probe reports it, and the address from the worker's host
// reaches nothing.
func TestLinkRelay_AContainerSessionReachesItsLinkWithLoomlink(t *testing.T) {
	cli, image := requireRelayImage(t)
	g := newLinkRig(t)
	c, err := engine.NewContainer(engine.ContainerOptions{
		CLI: cli, Image: image, User: fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), WorkerKey: engine.WorkerKey(t.Name(), g.w.opt.Root),
		MemoryMB: 256, Pids: 128, TmpMB: 16,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()
	if ok, err := c.ProbeLink(ctx); err != nil || !ok {
		t.Fatalf("ProbeLink = %v, %v; want the session image to carry loomlink", ok, err)
	}
	g.w.engine, g.w.opt.Engine = c, workspace.EngineContainer
	got := g.execOutput(t, "ws_a", true, `command -v loomlink && loomlink publish done '{"from":"session"}' && loomlink channels`)
	if !strings.HasPrefix(got, engine.ImageLoomlink) || !strings.Contains(got, `"control"`) {
		t.Fatalf("a linked exec in the session: %q", got)
	}
	if held := g.channelHolds(t, "ws_a", "done"); len(held) != 1 || held[0] != `{"from":"session"}` {
		t.Fatalf("_ws/ws_a/done holds %q", held)
	}
	raw, err := g.w.linkURL(ctx, "ws_a", filepath.Join(g.w.opt.Root, "ws_a"))
	if err != nil {
		t.Fatal(err)
	}
	cl := &http.Client{Timeout: 3 * time.Second}
	if resp, err := cl.Get(raw + "/channels"); err == nil {
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Errorf("the worker's host reached the session's link address (%d)", resp.StatusCode)
		}
	}
}
