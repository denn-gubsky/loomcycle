package loop

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IA: a parked interactive run started with wake_on_child_end takes a
// turn by itself when a background child it started with notify ends.

// childWakeRun is one interactive run with the Spawn tool, driven by a test.
type childWakeRun struct {
	q      chan steer.Message
	prov   *fakeProvider
	tool   *spawnTool
	sink   *childEvents
	cancel context.CancelFunc
	done   chan struct{}
	res    RunResult
	err    error

	mu    sync.Mutex
	asked [][]string // the children each ChildWakeAllowed call named
}

// startChildWakeRun starts an interactive run armed for child wakes, with a
// gate that allows every wake, then applies mutate.
func startChildWakeRun(t *testing.T, responses [][]providers.Event, mutate func(*RunOptions, *childWakeRun)) *childWakeRun {
	t.Helper()
	return startChildWakeRunCtx(t, context.Background(), responses, mutate)
}

func startChildWakeRunCtx(t *testing.T, ctx context.Context, responses [][]providers.Event, mutate func(*RunOptions, *childWakeRun)) *childWakeRun {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	r := &childWakeRun{
		q:      make(chan steer.Message, 8),
		prov:   &fakeProvider{responses: responses},
		tool:   &spawnTool{},
		sink:   &childEvents{},
		cancel: cancel,
		done:   make(chan struct{}),
	}
	fr := &fakeTool{}
	ts := []tools.Tool{r.tool, fr}
	opts := RunOptions{
		Provider:       r.prov,
		Model:          "fake-model",
		Tools:          ts,
		Dispatcher:     tools.NewDispatcher(ts),
		Segments:       []PromptSegment{{Role: "user", Content: []PromptContentBlock{{Type: "trusted-text", Text: "go"}}}},
		OnEvent:        r.sink.add,
		Interactive:    true,
		SteerQueue:     r.q,
		WakeOnChildEnd: true,
	}
	opts.ChildWakeAllowed = func(_ context.Context, ids []string) error {
		r.mu.Lock()
		r.asked = append(r.asked, append([]string(nil), ids...))
		r.mu.Unlock()
		return nil
	}
	if mutate != nil {
		mutate(&opts, r)
	}
	go func() {
		defer close(r.done)
		r.res, r.err = Run(ctx, opts)
	}()
	t.Cleanup(func() {
		cancel()
		<-r.done
	})
	return r
}

func (r *childWakeRun) calls() int {
	r.prov.mu.Lock()
	defer r.prov.mu.Unlock()
	return len(r.prov.calls)
}

func (r *childWakeRun) call(i int) providers.Request {
	r.prov.mu.Lock()
	defer r.prov.mu.Unlock()
	return r.prov.calls[i]
}

func (r *childWakeRun) bg() *tools.Background {
	r.tool.mu.Lock()
	defer r.tool.mu.Unlock()
	return r.tool.bg
}

func (r *childWakeRun) parks() int { return len(r.sink.of(providers.EventAwaitingInput)) }

func (r *childWakeRun) gateCalls() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]string(nil), r.asked...)
}

// waitParks waits until the run has parked n times.
func (r *childWakeRun) waitParks(t *testing.T, n int) {
	t.Helper()
	waitFor(t, func() bool { return r.parks() >= n })
}

// stillParked asserts the run makes no model call for a while: it is parked.
func (r *childWakeRun) stillParked(t *testing.T, calls int) {
	t.Helper()
	time.Sleep(250 * time.Millisecond)
	if n := r.calls(); n != calls {
		t.Fatalf("model calls = %d, want %d: the run did not stay parked", n, calls)
	}
}

// wakeNotes is the children_note events marked as a wake.
func (r *childWakeRun) wakeNotes() []*providers.ChildrenNoteEventInfo {
	var out []*providers.ChildrenNoteEventInfo
	for _, ev := range r.sink.of(providers.EventChildrenNote) {
		if ev.ChildrenNote != nil && ev.ChildrenNote.Wake {
			out = append(out, ev.ChildrenNote)
		}
	}
	return out
}

func TestInteractivePark_WakesOnNotifyChildEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startChildWakeRun(t, [][]providers.Event{
			toolTurn(spawnCall("s1", `{"ids":["r_1"],"notify":true}`)),
			endTurn("I will go on when the helper is done"),
			endTurn("the helper is done"),
		}, nil)
		r.waitParks(t, 1)
		r.stillParked(t, 2)
		r.tool.finish("r_1")
		r.waitParks(t, 2)
		if n := r.calls(); n != 3 {
			t.Fatalf("model calls = %d, want 3: one turn for the wake", n)
		}
		want := "Background child r_1 (worker) finished: completed. Use Agent poll to read its result."
		if got := lastUserText(r.call(2)); got != want {
			t.Errorf("the woken turn ends with %q, want the note %q", got, want)
		}
		notes := r.wakeNotes()
		if len(notes) != 1 || strings.Join(notes[0].ChildRunIDs, ",") != "r_1" {
			t.Fatalf("wake notes = %+v, want one naming r_1", notes)
		}
		if g := r.gateCalls(); len(g) != 1 || strings.Join(g[0], ",") != "r_1" {
			t.Errorf("gate asked %v, want once with r_1", g)
		}
		// The note is the woken turn's first event: between the park it ended
		// and it there is only the child's own end record.
		r.sink.mu.Lock()
		evs := append([]providers.Event(nil), r.sink.evs...)
		r.sink.mu.Unlock()
		for i, ev := range evs {
			if ev.Type != providers.EventChildrenNote {
				continue
			}
			k := i - 1
			for k >= 0 && evs[k].Type == providers.EventSpawnChildResult {
				k--
			}
			if k < 0 || evs[k].Type != providers.EventAwaitingInput {
				t.Errorf("the wake note follows %v, want the park it ended", evs[max(k, 0)].Type)
			}
			break
		}
	})
}

func TestInteractivePark_NoWakeWithoutOption(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startChildWakeRun(t, [][]providers.Event{
			toolTurn(spawnCall("s1", `{"ids":["r_1"],"notify":true}`)),
			endTurn("started"),
			endTurn("answered"),
		}, func(o *RunOptions, _ *childWakeRun) { o.WakeOnChildEnd = false })
		r.waitParks(t, 1)
		r.tool.finish("r_1")
		r.stillParked(t, 2)
		// The note comes with the operator's turn, as before.
		r.q <- steer.Message{Text: "and?", EnqueuedAt: time.Now()}
		r.waitParks(t, 2)
		if n := countNotes([]providers.Request{r.call(2)}, "Background child r_1"); n != 1 {
			t.Errorf("the operator's turn carries %d notes on r_1, want 1", n)
		}
		if len(r.wakeNotes()) != 0 {
			t.Error("a note was marked as a wake on a run without the option")
		}
	})
}

func TestInteractivePark_NoWakeWithoutGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startChildWakeRun(t, [][]providers.Event{
			toolTurn(spawnCall("s1", `{"ids":["r_1"],"notify":true}`)),
			endTurn("started"),
		}, func(o *RunOptions, _ *childWakeRun) { o.ChildWakeAllowed = nil })
		r.waitParks(t, 1)
		r.tool.finish("r_1")
		r.stillParked(t, 2)
	})
}

func TestInteractivePark_NoWakeForChildWithoutNotify(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startChildWakeRun(t, [][]providers.Event{
			toolTurn(spawnCall("s1", `{"ids":["r_1"]}`)),
			endTurn("started"),
		}, nil)
		r.waitParks(t, 1)
		r.tool.finish("r_1")
		r.stillParked(t, 2)
		if g := r.gateCalls(); len(g) != 0 {
			t.Errorf("gate asked %v for a child without notify", g)
		}
	})
}

// A notify child started with on_parent_end: cancel is cancelled by the
// turn end that parks the run, and ends a moment later. That end is the
// run's own doing and must not wake it: every such turn would otherwise
// wake the run at once.
func TestInteractivePark_TurnEndCancelledChildDoesNotWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startChildWakeRun(t, [][]providers.Event{
			toolTurn(spawnCall("s1", `{"ids":["r_1"],"notify":true,"cancel_on_end":true}`)),
			endTurn("started"),
			endTurn("answered"),
		}, nil)
		waitFor(t, func() bool { return r.tool.childCtx("r_1") != nil })
		cctx := r.tool.childCtx("r_1")
		go func() {
			<-cctx.Done()
			r.bg().Finish("r_1", tools.ChildCancelled, tools.ChildResult{Error: "cancelled"})
		}()
		r.waitParks(t, 1)
		waitFor(t, func() bool {
			v, ok := r.bg().Lookup("r_1")
			return ok && v.Ended()
		})
		r.stillParked(t, 2)
		if g := r.gateCalls(); len(g) != 0 {
			t.Errorf("gate asked %v for a child the turn end cancelled", g)
		}
		// The note is still delivered with the operator's next turn.
		r.q <- steer.Message{Text: "and?", EnqueuedAt: time.Now()}
		r.waitParks(t, 2)
		if n := countNotes([]providers.Request{r.call(2)}, "r_1 (worker) finished: cancelled"); n != 1 {
			t.Errorf("the operator's turn carries %d notes on the cancelled child, want 1", n)
		}
	})
}

// A child that ended after the last iteration's note but before the park
// began wakes the run as soon as it parks.
func TestInteractivePark_ChildEndedBeforeParkWakesAtOnce(t *testing.T) {
	r := startChildWakeRun(t, [][]providers.Event{
		toolTurn(spawnCall("s1", `{"ids":["r_1"],"notify":true}`)),
		endTurn("started"),
		endTurn("done"),
	}, func(o *RunOptions, r *childWakeRun) {
		o.OnTurnEnd = func(string) {
			if r.tool.childCtx("r_1") != nil {
				if v, _ := r.bg().Lookup("r_1"); !v.Ended() {
					r.tool.finish("r_1")
				}
			}
		}
	})
	r.waitParks(t, 2)
	if n := r.calls(); n != 3 {
		t.Fatalf("model calls = %d, want 3", n)
	}
	if len(r.wakeNotes()) != 1 {
		t.Errorf("wake notes = %d, want 1", len(r.wakeNotes()))
	}
}

// Children that end before the run is woken are named in one note and cost
// one turn.
func TestInteractivePark_SeveralChildrenOneTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startChildWakeRun(t, [][]providers.Event{
			toolTurn(spawnCall("s1", `{"ids":["r_1","r_2"],"notify":true}`)),
			endTurn("started"),
			endTurn("done"),
			endTurn("extra"),
		}, func(o *RunOptions, r *childWakeRun) {
			o.OnTurnEnd = func(string) {
				if r.tool.childCtx("r_1") != nil {
					if v, _ := r.bg().Lookup("r_1"); !v.Ended() {
						r.tool.finish("r_1")
						r.tool.finish("r_2")
					}
				}
			}
		})
		r.waitParks(t, 2)
		r.stillParked(t, 3)
		notes := r.wakeNotes()
		if len(notes) != 1 || strings.Join(notes[0].ChildRunIDs, ",") != "r_1,r_2" {
			t.Fatalf("wake notes = %+v, want one naming r_1 and r_2", notes)
		}
	})
}

// A refusing gate keeps the run parked and the child un-noted; the park
// stops asking until the operator's next turn, which carries the note.
func TestInteractivePark_RefusedWakeLeavesNoteForOperatorTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startChildWakeRun(t, [][]providers.Event{
			toolTurn(spawnCall("s1", `{"ids":["r_1","r_2"],"notify":true}`)),
			endTurn("started"),
			endTurn("answered"),
		}, func(o *RunOptions, r *childWakeRun) {
			o.ChildWakeAllowed = func(_ context.Context, ids []string) error {
				r.mu.Lock()
				r.asked = append(r.asked, ids)
				r.mu.Unlock()
				return errors.New("the wake ceiling is reached")
			}
		})
		r.waitParks(t, 1)
		r.tool.finish("r_1")
		r.stillParked(t, 2)
		r.tool.finish("r_2")
		r.stillParked(t, 2)
		if g := r.gateCalls(); len(g) != 1 {
			t.Errorf("gate asked %d times, want once: a refused park stops asking", len(g))
		}
		r.q <- steer.Message{Text: "and?", EnqueuedAt: time.Now()}
		r.waitParks(t, 2)
		if n := countNotes([]providers.Request{r.call(2)}, "r_1 (worker): completed; r_2 (worker): completed"); n != 1 {
			t.Errorf("the operator's turn carries %d notes on both children, want 1", n)
		}
		if len(r.wakeNotes()) != 0 {
			t.Error("a refused wake was marked as a wake")
		}
	})
}

// A child-end wake is not the operator's turn: the idle window keeps
// counting from the first park after the operator's last turn.
func TestInteractivePark_ChildEndDoesNotExtendIdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const idle = 600 * time.Millisecond
		var mu sync.Mutex
		var sinces []time.Time
		r := startChildWakeRun(t, [][]providers.Event{
			toolTurn(spawnCall("s1", `{"ids":["r_1"],"notify":true}`)),
			endTurn("started"),
			endTurn("done"),
		}, func(o *RunOptions, r *childWakeRun) {
			o.IdleTimeout = idle
			o.CloseSteerIfEmpty = func() bool { return len(r.q) == 0 }
			// Asked at the passed deadline with the instant the window counts
			// from: it must be the first park's, from before the wake.
			o.IdleExtend = func(_ context.Context, since time.Time) time.Time {
				mu.Lock()
				sinces = append(sinces, since)
				mu.Unlock()
				return time.Time{}
			}
		})
		r.waitParks(t, 1)
		time.Sleep(idle / 2)
		woke := time.Now()
		r.tool.finish("r_1")
		r.waitParks(t, 2)
		select {
		case <-r.done:
		case <-time.After(10 * time.Second):
			t.Fatal("the run never idled out")
		}
		if r.res.StopReason != StopReasonIdleTimeout {
			t.Fatalf("stop reason = %q, want %q", r.res.StopReason, StopReasonIdleTimeout)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(sinces) == 0 {
			t.Fatal("the idle deadline was never asked about")
		}
		for _, since := range sinces {
			if !since.Before(woke) {
				t.Errorf("the idle window counts from %v, after the wake at %v: the wake restarted it", since, woke)
			}
		}
	})
}

// While the runtime is paused the park does not act on a child's end; the
// run wakes when the pause lifts.
func TestInteractivePark_ChildEndWhilePausedWakesAfterLift(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newIdleGate()
		r := startChildWakeRun(t, [][]providers.Event{
			toolTurn(spawnCall("s1", `{"ids":["r_1"],"notify":true}`)),
			endTurn("started"),
			endTurn("done"),
		}, func(o *RunOptions, _ *childWakeRun) { o.PauseGate = gate })
		r.waitParks(t, 1)
		gate.declare()
		waitCount(t, "paused records", gate.paused.Load, 1)
		r.tool.finish("r_1")
		r.stillParked(t, 2)
		if g := r.gateCalls(); len(g) != 0 {
			t.Errorf("gate asked %v while paused", g)
		}
		gate.lift()
		r.waitParks(t, 2)
		if len(r.wakeNotes()) != 1 {
			t.Errorf("wake notes = %d after the lift, want 1", len(r.wakeNotes()))
		}
	})
}

// A child whose result the run already read is never noted, so its end
// does not wake the run.
func TestInteractivePark_ResultAlreadyReadDoesNotWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startChildWakeRun(t, [][]providers.Event{
			toolTurn(spawnCall("s1", `{"ids":["r_1"],"notify":true}`)),
			endTurn("started"),
		}, func(o *RunOptions, r *childWakeRun) {
			o.OnTurnEnd = func(string) {
				if r.tool.childCtx("r_1") != nil {
					r.tool.finish("r_1")
					r.bg().MarkRead([]string{"r_1"})
				}
			}
		})
		r.waitParks(t, 1)
		r.stillParked(t, 2)
		if g := r.gateCalls(); len(g) != 0 {
			t.Errorf("gate asked %v for a child already read", g)
		}
	})
}

// A resident child's turns are read by its parent, never noted: a change of
// the table it is in does not wake the run.
func TestInteractivePark_ResidentChildDoesNotWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startChildWakeRun(t, [][]providers.Event{
			toolTurn(spawnCall("s1", `{"ids":["r_2"]}`)),
			endTurn("opened"),
		}, nil)
		r.waitParks(t, 1)
		r.bg().AddResident("r_res", "chat")
		r.tool.finish("r_2") // a change of the table, from a child without notify
		r.stillParked(t, 2)
		if g := r.gateCalls(); len(g) != 0 {
			t.Errorf("gate asked %v with only a resident and a notify-off child", g)
		}
	})
}

// The option is read at each park: armed while parked, it takes effect at
// the next park.
func TestInteractivePark_RetuneArmsWakeAtNextPark(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var armed atomic.Bool
		r := startChildWakeRun(t, [][]providers.Event{
			toolTurn(spawnCall("s1", `{"ids":["r_1","r_2"],"notify":true}`)),
			endTurn("started"),
			endTurn("answered"),
			endTurn("woken"),
		}, func(o *RunOptions, _ *childWakeRun) {
			o.WakeOnChildEnd = false
			o.WakeOnChildEndNow = func(context.Context) bool { return armed.Load() }
		})
		r.waitParks(t, 1)
		r.tool.finish("r_1")
		r.stillParked(t, 2)
		armed.Store(true)
		r.q <- steer.Message{Text: "and?", EnqueuedAt: time.Now()}
		r.waitParks(t, 2)
		r.tool.finish("r_2")
		r.waitParks(t, 3)
		notes := r.wakeNotes()
		if len(notes) != 1 || strings.Join(notes[0].ChildRunIDs, ",") != "r_2" {
			t.Fatalf("wake notes = %+v, want one naming r_2", notes)
		}
	})
}
