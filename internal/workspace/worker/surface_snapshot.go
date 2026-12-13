package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
)

// snapshotProxy closes every address to the browser of a surface snapshot:
// every request goes to 0.0.0.0:9, where nothing answers, and "<-loopback>"
// drops Chromium's own bypass of the loopback, so not even the session's
// own servers are reachable. The driver answers the page's requests itself
// (CDP Fetch) before any reaches the network, so a request this catches
// is one that escaped interception.
var snapshotProxy = []string{"--proxy-server=0.0.0.0:9", "--proxy-bypass-list=<-loopback>"}

// snapshotArgv is the program a snapshot runs: the session image's driver,
// the checked numbers, then the browser's switches (screenshot's, which
// close every other way out) and the proxy that reaches nothing.
func snapshotArgv(a workspace.SurfaceSnapshotArgs) []string {
	full := "0"
	if a.FullHeight {
		full = "1"
	}
	argv := []string{"python3", engine.ImageSnapshotDriver, strconv.Itoa(a.Width), strconv.Itoa(a.Height), strconv.Itoa(a.Scale), full, strconv.Itoa(a.MaxHeight), "--"}
	argv = append(argv, browserFlags...)
	return append(argv, snapshotProxy...)
}

// surfaceSnapshotOp draws a FluidUI surface's page from the bundle the core
// sent as input (RFC IE §4.2) in workspace id's browser session, and answers
// the driver's report line and the PNG. Only a container-engine worker whose
// session image carries the driver takes one; one shot at a time per
// workspace, shared with screenshot.
func (w *worker) surfaceSnapshotOp(ctx context.Context, id, real string, raw, input []byte) answer {
	if w.opt.Engine != workspace.EngineContainer {
		return refuse(workspace.ClassBrowserUnavailable, "this worker runs the host engine, which draws no snapshot; it needs a container-engine worker with the browser image")
	}
	if !slices.Contains(w.opt.Labels, workspace.LabelSurfaceSnapshot) {
		return refuse(workspace.ClassBrowserUnavailable, "this worker's session image carries no snapshot driver")
	}
	var in workspace.SurfaceSnapshotArgs
	if a := decodeArgs(raw, &in); a.class != "" {
		return a
	}
	if err := in.Check(); err != nil {
		return refuse(workspace.ClassInvalid, "%v", err)
	}
	if len(input) == 0 || len(input) > workspace.MaxSnapshotBundle || !json.Valid(input) {
		return refuse(workspace.ClassInvalid, "a snapshot takes its page as a JSON bundle of at most %d MiB", workspace.MaxSnapshotBundle>>20)
	}
	if _, busy := w.shots.LoadOrStore(id, struct{}{}); busy {
		return refuse(workspace.ClassBrowserBusy, "a screenshot or snapshot of this workspace is already being taken; try again when it ends")
	}
	defer w.shots.Delete(id)
	p, err := w.engine.Start(ctx, engine.StartRequest{Workspace: id, Root: real, Dir: real, Argv: snapshotArgv(in)})
	if err != nil {
		return refuse(workspace.ClassFailed, "starting the browser: %v", err)
	}
	defer func() { _ = p.Kill() }()
	safego.Go(context.WithoutCancel(ctx), "workspace.worker.snapshot-write", func() {
		stdin := p.Stdin()
		_, _ = stdin.Write(input)
		_ = stdin.Close()
	})
	type read struct {
		out []byte
		err error
	}
	got := make(chan read, 1)
	safego.Go(context.WithoutCancel(ctx), "workspace.worker.snapshot-read", func() {
		var b bytes.Buffer
		_, err := io.Copy(&b, io.LimitReader(p.Stdout(), workspace.MaxSnapshotHeader+workspace.MaxScreenshotBytes+1))
		got <- read{out: b.Bytes(), err: err}
	})
	timer := time.NewTimer(w.snapshotTimeout())
	defer timer.Stop()
	var r read
	select {
	case r = <-got:
	case <-timer.C:
		_ = p.Kill()
		return refuse(workspace.ClassBrowserTimedOut, "the page was not drawn within %v; the browser was killed", w.snapshotTimeout())
	case <-ctx.Done():
		_ = p.Kill()
		return refuse(workspace.ClassFailed, "%v", ctx.Err())
	}
	if r.err != nil && !errors.Is(r.err, io.EOF) {
		return refuse(workspace.ClassFailed, "reading the picture: %v", r.err)
	}
	if _, err := workspace.ParseSnapshotOutput(r.out); err != nil {
		return refuse(workspace.ClassFailed, "the browser made no picture of the surface: %v: %s", err, tailString(p.Stderr(), 512))
	}
	return answer{output: r.out}
}

// snapshotTimeout is how long one snapshot may take.
func (w *worker) snapshotTimeout() time.Duration {
	if w.shotTimeout > 0 {
		return w.shotTimeout
	}
	return workspace.SnapshotTimeout
}
