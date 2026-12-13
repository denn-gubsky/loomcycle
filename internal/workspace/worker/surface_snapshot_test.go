package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
)

// snapEngine is a container engine as the snapshot op sees it: the driver
// (a program started by argv) reads its input and prints out, or with hang
// runs until killed.
type snapEngine struct {
	mu    sync.Mutex
	argv  [][]string
	stdin bytes.Buffer
	out   []byte
	hang  bool
	kills int
}

func (e *snapEngine) Exec(context.Context, engine.ExecRequest) (engine.ExecResult, error) {
	return engine.ExecResult{}, nil
}

func (e *snapEngine) Start(_ context.Context, req engine.StartRequest) (engine.Process, error) {
	e.mu.Lock()
	e.argv = append(e.argv, req.Argv)
	e.mu.Unlock()
	r, w := io.Pipe()
	p := &snapProc{e: e, r: r, w: w, done: make(chan struct{}), in: make(chan struct{})}
	if !e.hang {
		go func() {
			// As the driver does: the whole bundle first, then the output.
			<-p.in
			_, _ = w.Write(e.out)
			_ = w.Close()
			p.end()
		}()
	}
	return p, nil
}

func (e *snapEngine) Dial(context.Context, engine.DialRequest) (engine.Conn, error) {
	return nil, engine.ErrUnreachable
}
func (e *snapEngine) Forget(context.Context, string) error { return nil }
func (e *snapEngine) Close() error                         { return nil }

type snapProc struct {
	e    *snapEngine
	r    *io.PipeReader
	w    *io.PipeWriter
	once sync.Once
	done chan struct{}
	in   chan struct{}
	inc  sync.Once
}

func (p *snapProc) end()                  { p.once.Do(func() { close(p.done) }) }
func (p *snapProc) Stdin() io.WriteCloser { return snapStdin{p} }
func (p *snapProc) Stdout() io.Reader     { return p.r }
func (p *snapProc) Interrupt() error      { return nil }
func (p *snapProc) Done() <-chan struct{} { return p.done }
func (p *snapProc) Stderr() string        { return "" }
func (p *snapProc) ExitCode() int         { return -1 }
func (p *snapProc) Kill() error {
	p.e.mu.Lock()
	p.e.kills++
	p.e.mu.Unlock()
	_ = p.w.CloseWithError(io.ErrClosedPipe)
	p.end()
	return nil
}

type snapStdin struct{ p *snapProc }

func (s snapStdin) Write(b []byte) (int, error) {
	s.p.e.mu.Lock()
	defer s.p.e.mu.Unlock()
	return s.p.e.stdin.Write(b)
}
func (s snapStdin) Close() error { s.p.inc.Do(func() { close(s.p.in) }); return nil }

func snapWorker(t *testing.T, e *snapEngine) *worker {
	t.Helper()
	w, _ := newTestWorker(t)
	w.engine = e
	w.opt.Engine = workspace.EngineContainer
	w.opt.Labels = []string{workspace.LabelBrowser, workspace.LabelSurfaceSnapshot}
	t.Cleanup(w.servers.Close)
	return w
}

var snapArgs = workspace.SurfaceSnapshotArgs{Width: 400, Height: 300, Scale: 1, MaxHeight: 4000}

const snapBundle = `{"entry":"/v1/workspaces/exposures/snapshot/","files":{}}`

func snapRun(t *testing.T, w *worker, a workspace.SurfaceSnapshotArgs, input string) answer {
	t.Helper()
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	return w.run(context.Background(), &workspacepb.OpStart{WorkspaceId: "ws1", Op: workspace.OpSurfaceSnapshot, Args: raw}, []byte(input))
}

func snapOutput(report string) []byte {
	return append([]byte(report+"\n"), pngBytes...)
}

// RFC IE §4.2: the worker runs the session image's driver with the checked
// numbers and switches that close every address, hands it the bundle on its
// input, and answers its report and picture.
func TestSurfaceSnapshot_RunsTheDriverOnTheBundle(t *testing.T) {
	e := &snapEngine{out: snapOutput(`{"notices":[],"errors":[],"width":400,"height":300}`)}
	w := snapWorker(t, e)
	a := snapRun(t, w, workspace.SurfaceSnapshotArgs{Width: 400, Height: 300, Scale: 2, FullHeight: true, MaxHeight: 4000}, snapBundle)
	if a.class != "" {
		t.Fatalf("answer = %q %s", a.class, a.detail)
	}
	res, err := workspace.ParseSnapshotOutput(a.output)
	if err != nil || res.Report.Width != 400 || !bytes.Equal(res.PNG, pngBytes) {
		t.Fatalf("output %v: %+v", err, res.Report)
	}
	if len(e.argv) != 1 {
		t.Fatalf("started %d programs", len(e.argv))
	}
	argv := e.argv[0]
	if argv[0] != "python3" || argv[1] != engine.ImageSnapshotDriver || strings.Join(argv[2:8], " ") != "400 300 2 1 4000 --" {
		t.Errorf("argv = %q", argv)
	}
	for _, want := range []string{"--proxy-server=0.0.0.0:9", "--proxy-bypass-list=<-loopback>", "--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1", "--disable-quic"} {
		if !slices.Contains(argv, want) {
			t.Errorf("argv lacks %s: %q", want, argv)
		}
	}
	for _, s := range argv {
		if strings.HasPrefix(s, "--proxy-bypass-list=") && strings.Contains(s, "127.0.0.1:") {
			t.Errorf("a snapshot's browser may reach a loopback port: %s", s)
		}
	}
	e.mu.Lock()
	got := e.stdin.String()
	e.mu.Unlock()
	if got != snapBundle {
		t.Errorf("the driver was given %q", got)
	}
}

// Refused before the driver starts: the host engine, a session image
// without the driver, numbers out of bounds, and an input that is no
// bundle.
func TestSurfaceSnapshot_RefusedBeforeTheDriverStarts(t *testing.T) {
	e := &snapEngine{out: snapOutput(`{}`)}
	w := snapWorker(t, e)
	for _, c := range []struct {
		name  string
		setup func()
		args  workspace.SurfaceSnapshotArgs
		input string
		want  string
	}{
		{"no driver label", func() { w.opt.Labels = []string{workspace.LabelBrowser} }, snapArgs, snapBundle, workspace.ClassBrowserUnavailable},
		{"host engine", func() { w.opt.Engine = workspace.EngineHost }, snapArgs, snapBundle, workspace.ClassBrowserUnavailable},
		{"scale 3", nil, workspace.SurfaceSnapshotArgs{Width: 400, Height: 300, Scale: 3, MaxHeight: 4000}, snapBundle, workspace.ClassInvalid},
		{"too wide", nil, workspace.SurfaceSnapshotArgs{Width: 5000, Height: 300, Scale: 1, MaxHeight: 4000}, snapBundle, workspace.ClassInvalid},
		{"max height too tall", nil, workspace.SurfaceSnapshotArgs{Width: 400, Height: 300, Scale: 1, MaxHeight: workspace.MaxSnapshotHeight + 1}, snapBundle, workspace.ClassInvalid},
		{"no bundle", nil, snapArgs, "", workspace.ClassInvalid},
		{"not JSON", nil, snapArgs, "<html>", workspace.ClassInvalid},
	} {
		w.opt.Engine = workspace.EngineContainer
		w.opt.Labels = []string{workspace.LabelBrowser, workspace.LabelSurfaceSnapshot}
		if c.setup != nil {
			c.setup()
		}
		if a := snapRun(t, w, c.args, c.input); a.class != c.want {
			t.Errorf("%s: answer = %q %s, want %s", c.name, a.class, a.detail, c.want)
		}
	}
	if len(e.argv) != 0 {
		t.Errorf("a refused snapshot started %d programs", len(e.argv))
	}
}

// A driver that prints no report and picture is a failed snapshot; one that
// does not finish in time is killed.
func TestSurfaceSnapshot_FailedOrSlowDriverRefused(t *testing.T) {
	for name, out := range map[string][]byte{"nothing": nil, "no picture": []byte("{}\nnot a png"), "no report": pngBytes} {
		w := snapWorker(t, &snapEngine{out: out})
		if a := snapRun(t, w, snapArgs, snapBundle); a.class != workspace.ClassFailed {
			t.Errorf("%s: answer = %q %s", name, a.class, a.detail)
		}
	}
	e := &snapEngine{hang: true}
	w := snapWorker(t, e)
	w.shotTimeout = 200 * time.Millisecond
	if a := snapRun(t, w, snapArgs, snapBundle); a.class != workspace.ClassBrowserTimedOut {
		t.Errorf("slow: answer = %q %s", a.class, a.detail)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.kills == 0 {
		t.Error("the slow driver was not killed")
	}
}

// One browser per workspace: a snapshot is refused while a screenshot (or
// another snapshot) of the workspace is being taken.
func TestSurfaceSnapshot_OneShotAtATimeSharedWithScreenshot(t *testing.T) {
	e := &snapEngine{out: snapOutput(`{}`)}
	w := snapWorker(t, e)
	w.shots.Store("ws1", struct{}{})
	if a := snapRun(t, w, snapArgs, snapBundle); a.class != workspace.ClassBrowserBusy {
		t.Errorf("answer = %q %s, want %s", a.class, a.detail, workspace.ClassBrowserBusy)
	}
	w.shots.Delete("ws1")
	if a := snapRun(t, w, snapArgs, snapBundle); a.class != "" {
		t.Errorf("after: answer = %q %s", a.class, a.detail)
	}
}
