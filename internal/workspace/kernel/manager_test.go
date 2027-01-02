package kernel

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
)

// fakeEngine starts drivers that say they are ready and never answer a cell.
// Each start is announced on started and, when hold is set, waits for it.
type fakeEngine struct {
	engine.Engine
	started chan *fakeProcess
	hold    chan struct{}
}

func (e *fakeEngine) Start(context.Context, engine.StartRequest) (engine.Process, error) {
	p := &fakeProcess{done: make(chan struct{})}
	p.out, p.in = io.Pipe()
	e.started <- p
	if e.hold != nil {
		<-e.hold
	}
	safego.Go(context.Background(), "test.driver", func() { _, _ = io.WriteString(p.in, `{"type":"ready","protocol":1}`+"\n") })
	return p, nil
}

type fakeProcess struct {
	out  *io.PipeReader
	in   *io.PipeWriter
	once sync.Once
	done chan struct{}
}

type discard struct{ io.Writer }

func (discard) Close() error { return nil }

func (p *fakeProcess) Stdin() io.WriteCloser { return discard{io.Discard} }
func (p *fakeProcess) Stdout() io.Reader     { return p.out }
func (p *fakeProcess) Interrupt() error      { return nil }
func (p *fakeProcess) Kill() error {
	p.once.Do(func() { close(p.done); _ = p.in.Close() })
	return nil
}
func (p *fakeProcess) Done() <-chan struct{} { return p.done }
func (p *fakeProcess) Stderr() string        { return "" }
func (p *fakeProcess) ExitCode() int         { return -1 }

func fakeManager(t *testing.T, eng engine.Engine) *Manager {
	t.Helper()
	return NewManager(Options{Engine: eng, Drivers: &Drivers{Python: "driver.py"}, MarkDir: t.TempDir()})
}

// runCell runs a cell in the background and returns where its error comes.
func runCell(m *Manager, dir string) <-chan error {
	got := make(chan error, 1)
	safego.Go(context.Background(), "test.cell", func() {
		_, err := m.Run(context.Background(), "ws1", Request{Kind: Python, Code: "1", Dir: dir, Timeout: time.Minute, Grace: time.Second})
		got <- err
	})
	return got
}

// A kernel that is still starting when its workspace is dropped, or the worker
// stops, is ended too: nothing would know of it afterwards.
func TestManager_AKernelStartingWhenItIsDroppedIsEnded(t *testing.T) {
	for name, drop := range map[string]func(*Manager){
		"drop":  func(m *Manager) { m.Drop("ws1") },
		"close": (*Manager).Close,
	} {
		t.Run(name, func(t *testing.T) {
			eng := &fakeEngine{started: make(chan *fakeProcess, 1), hold: make(chan struct{})}
			m := fakeManager(t, eng)
			got := runCell(m, t.TempDir())
			p := <-eng.started
			defer func() { _ = p.Kill() }() // ends the cell when the test fails
			drop(m)
			close(eng.hold)
			select {
			case err := <-got:
				if err == nil {
					t.Error("the cell answered without an error")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the cell runs on in a kernel the manager forgot")
			}
			select {
			case <-p.done:
			default:
				t.Error("the kernel runs on")
			}
			if m.marked("ws1", Python) {
				t.Error("the dropped kernel left its marker")
			}
		})
	}
}

// Drop and Close reach a kernel while a cell puts it in its slot or takes it
// out, so the race detector must find both guarded.
func TestManager_DropAndCloseMayMeetACell(t *testing.T) {
	eng := &fakeEngine{started: make(chan *fakeProcess, 1)}
	m := fakeManager(t, eng)
	dir := t.TempDir()
	for i := range 200 {
		got := runCell(m, dir)
		p := <-eng.started
		if i == 199 {
			m.Close()
		} else {
			m.Drop("ws1")
		}
		// Without the slot's state the kernel may outlive the drop.
		_ = p.Kill()
		<-got
	}
}
