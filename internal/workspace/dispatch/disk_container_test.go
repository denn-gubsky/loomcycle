package dispatch_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacetest"
)

// In a session a process put in the background outlives its command, out of
// reach of the kill that ends a command. Once the workspace is over its disk
// quota the session ends, and the process with it: when the next command is
// stopped, and when the command that left it ends with the workspace full.
func TestContainer_ABackgroundWriterEndsWithTheSessionOverTheQuota(t *testing.T) {
	cli, image := workspacetest.RequireDocker(t)
	d, target := core(t, newMemStore(), dispatch.Options{})
	root, done := realWorker(t, target, tokShared, "s1", worker.Options{IdleStreams: 2, Engine: workspace.EngineContainer,
		Container: engine.ContainerOptions{CLI: cli, Image: image, MemoryMB: 256, Pids: 128, TmpMB: 16}})
	deadline := time.Now().Add(5 * time.Minute)
	for !attached(d, sharedID("s1")) {
		select {
		case err := <-done:
			t.Fatalf("the worker stopped: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the worker did not attach")
		}
		time.Sleep(50 * time.Millisecond)
	}
	ctx := context.Background()
	run := func(id, command string) error {
		args, _ := json.Marshal(workspace.ExecArgs{Command: command, TimeoutMS: 120_000})
		_, err := d.Do(ctx, sharedID("s1"), dispatch.Request{TenantID: "acme", WorkspaceID: id, Op: workspace.OpExec, Args: args})
		return err
	}
	// It writes for about two minutes, then ends by itself.
	const writer = `(i=0; while [ $i -lt 2400 ]; do head -c 102400 /dev/zero >> big; i=$((i+1)); sleep 0.05; done) >/dev/null 2>&1 & `
	for id, c := range map[string]struct{ first, next string }{
		"ws-next": {first: writer + "true", next: "sleep 100"},
		"ws-full": {first: "head -c 3000000 /dev/zero > first; " + writer + "true"},
	} {
		if err := d.OpenWith(ctx, "acme", "", sharedID("s1"), id, workspace.OpenArgs{DiskQuotaBytes: 2 << 20}); err != nil {
			t.Fatal(err)
		}
		if err := run(id, c.first); err != nil {
			t.Fatalf("%s: the command that leaves a writer: %v", id, err)
		}
		if c.next != "" {
			if err := run(id, c.next); dispatch.ClassOf(err) != workspace.ClassOverQuota {
				t.Fatalf("%s: the next command = %v, want it stopped for the quota", id, err)
			}
		}
		size := func() int64 {
			fi, err := os.Stat(filepath.Join(root, id, "big"))
			if err != nil {
				return 0
			}
			return fi.Size()
		}
		before := size()
		time.Sleep(2 * time.Second)
		if after := size(); after != before {
			t.Errorf("%s: the background writer went on: %d bytes, then %d", id, before, after)
		}
	}
}
