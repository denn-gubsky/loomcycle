package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// longWait is a wait no test lets run out: a test that something ends the
// wait early reads ended_by, which would be "time" had it not.
const longWait = 20_000

// waitCtx is the ctx of a call made inside a run.
func waitCtx() context.Context { return tools.WithRunID(context.Background(), "r1") }

func waitTool() *Context { return &Context{WaitCapMs: 60_000} }

// mustWait runs op=wait and returns its decoded answer.
func mustWait(t *testing.T, c *Context, ctx context.Context, input string) map[string]any {
	t.Helper()
	res, err := c.Execute(ctx, json.RawMessage(input))
	if err != nil || res.IsError {
		t.Fatalf("wait %s: err %v, result %s", input, err, res.Text)
	}
	return decodeResult(t, res.Text)
}

func TestContextWait_AnswersAfterTheTimeAskedFor(t *testing.T) {
	out := mustWait(t, waitTool(), waitCtx(), `{"op":"wait","ms":80,"reason":"CI on PR 12"}`)
	if out["ended_by"] != "time" || out["reason"] != "CI on PR 12" {
		t.Errorf("answer = %v, want ended_by time and the reason kept", out)
	}
	waited, _ := out["waited_ms"].(float64)
	if waited < 80 {
		t.Errorf("waited_ms = %v, want at least 80", waited)
	}
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" && waited > 2000 {
		t.Errorf("waited_ms = %v, want about 80", waited)
	}
	if _, has := out["clamped_to_ms"]; has {
		t.Errorf("clamped_to_ms is set on a wait under the cap: %v", out)
	}
	now, _ := out["now"].(string)
	if _, err := time.Parse(time.RFC3339Nano, now); err != nil {
		t.Errorf("now = %q, want the RFC3339 form op=time gives: %v", now, err)
	}
}

func TestContextWait_ClampsToTheOperatorsCap(t *testing.T) {
	out := mustWait(t, &Context{WaitCapMs: 60}, waitCtx(), fmt.Sprintf(`{"op":"wait","ms":%d}`, longWait))
	if out["ended_by"] != "time" || out["clamped_to_ms"] != float64(60) {
		t.Errorf("answer = %v, want ended_by time, clamped_to_ms 60", out)
	}
	if waited, _ := out["waited_ms"].(float64); waited >= longWait {
		t.Errorf("waited_ms = %v, want the cap", waited)
	}
}

func TestContextWait_RefusesWhatItCannotDo(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
		cap               int
	}{
		{"turned off", `{"op":"wait","ms":10}`, "wait_disabled", 0},
		{"no ms", `{"op":"wait"}`, "ms", 1000},
		{"zero ms", `{"op":"wait","ms":0}`, "ms must be more than 0", 1000},
		{"negative ms", `{"op":"wait","ms":-5}`, "ms must be more than 0", 1000},
		{"long reason", `{"op":"wait","ms":10,"reason":"` + strings.Repeat("é", 201) + `"}`, "reason", 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := (&Context{WaitCapMs: tc.cap}).Execute(waitCtx(), json.RawMessage(tc.input))
			if err != nil || !res.IsError || res.Error == nil || res.Error.Category != tools.CategoryValidation {
				t.Fatalf("res = %+v, err %v; want a validation failure", res, err)
			}
			if !strings.Contains(res.Text, tc.want) || strings.Contains(res.Text, "unknown op") {
				t.Errorf("text = %q, want it to say %q", res.Text, tc.want)
			}
		})
	}
	// 200 characters, not bytes, are allowed.
	mustWait(t, waitTool(), waitCtx(), `{"op":"wait","ms":1,"reason":"`+strings.Repeat("é", 200)+`"}`)
}

// waitPauseGate is a run's pause gate whose pause the test declares.
type waitPauseGate struct{ ch chan struct{} }

func (g *waitPauseGate) PauseRequested() bool {
	select {
	case <-g.ch:
		return true
	default:
		return false
	}
}
func (g *waitPauseGate) PauseCh() <-chan struct{}   { return g.ch }
func (g *waitPauseGate) Park(context.Context) error { return nil }

func TestContextWait_ARuntimePauseEndsIt(t *testing.T) {
	gate := &waitPauseGate{ch: make(chan struct{})}
	time.AfterFunc(50*time.Millisecond, func() { close(gate.ch) })
	ctx := tools.WithPauseGate(waitCtx(), gate)
	input := fmt.Sprintf(`{"op":"wait","ms":%d}`, longWait)
	if out := mustWait(t, waitTool(), ctx, input); out["ended_by"] != "pause" {
		t.Errorf("answer = %v, want ended_by pause", out)
	}
	// Declared before the wait began, it ends the wait at once.
	if out := mustWait(t, waitTool(), ctx, input); out["ended_by"] != "pause" {
		t.Errorf("answer under a pause = %v, want ended_by pause", out)
	}
}

func TestContextWait_InputForTheRunEndsItAndStaysQueued(t *testing.T) {
	reg := steer.NewRegistry(4)
	q, dereg := reg.Register(steer.Entry{RunID: "r1"})
	defer dereg()
	ctx := tools.WithSteerSignal(waitCtx(), reg.Signal("r1"))
	push := func(m steer.Message) {
		if ok, err := reg.Push(context.Background(), "r1", m); !ok || err != nil {
			t.Errorf("push: %v %v", ok, err)
		}
	}
	input := fmt.Sprintf(`{"op":"wait","ms":%d}`, longWait)
	time.AfterFunc(50*time.Millisecond, func() { push(steer.Message{Text: "stop waiting"}) })
	if out := mustWait(t, waitTool(), ctx, input); out["ended_by"] != "steer" {
		t.Errorf("answer = %v, want ended_by steer", out)
	}
	// Still queued for the loop's boundary, so a second wait ends at once.
	if out := mustWait(t, waitTool(), ctx, input); out["ended_by"] != "steer" {
		t.Errorf("answer with input waiting = %v, want ended_by steer", out)
	}
	if len(q) != 1 {
		t.Fatalf("the queue holds %d messages, want the one sent: the wait must not take it", len(q))
	}
	if m := <-q; m.Text != "stop waiting" {
		t.Errorf("queued message = %q", m.Text)
	}
}

// A sub-agent's ctx descends from its parent's tool call; the parent's input
// is not the child's.
func TestContextWait_ASubAgentIsNotEndedByItsParentsInput(t *testing.T) {
	reg := steer.NewRegistry(4)
	_, dereg := reg.Register(steer.Entry{RunID: "parent"})
	defer dereg()
	if ok, err := reg.Push(context.Background(), "parent", steer.Message{Text: "hi"}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	parent := tools.WithSteerSignal(waitCtx(), reg.Signal("parent"))
	child := tools.WithSteerSignal(parent, reg.Signal("child")) // no queue of its own
	if out := mustWait(t, waitTool(), child, `{"op":"wait","ms":50}`); out["ended_by"] != "time" {
		t.Errorf("answer = %v, want ended_by time", out)
	}
}

func TestContextWait_CancelEndsIt(t *testing.T) {
	ctx, cancel := context.WithCancel(waitCtx())
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, err := waitTool().Execute(ctx, json.RawMessage(fmt.Sprintf(`{"op":"wait","ms":%d}`, longWait))); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestContextWait_ParksTheCallersClock(t *testing.T) {
	ctx, clock := withClock(waitCtx())
	mustWait(t, waitTool(), ctx, fmt.Sprintf(`{"op":"wait","ms":%d}`, siteBlocks.Milliseconds()))
	requireWaited(t, clock)
}

// The MCP context tool shares this code and has no run: a wait there would
// only hold the caller's request open.
func TestContextWait_IsRefusedOutsideARun(t *testing.T) {
	res, err := waitTool().Execute(context.Background(), json.RawMessage(`{"op":"wait","ms":10}`))
	if err != nil || !res.IsError || !strings.Contains(res.Text, "inside an agent run") {
		t.Errorf("res = %+v, err %v; want a refusal", res, err)
	}
}

// Two waits sent in one turn run side by side; one message ends both.
func TestContextWait_OneMessageEndsEveryWaitOfTheRun(t *testing.T) {
	reg := steer.NewRegistry(4)
	_, dereg := reg.Register(steer.Entry{RunID: "r1"})
	defer dereg()
	ctx := tools.WithSteerSignal(waitCtx(), reg.Signal("r1"))
	input := json.RawMessage(fmt.Sprintf(`{"op":"wait","ms":%d}`, longWait))
	var wg sync.WaitGroup
	texts := make([]string, 2)
	for i := range texts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, _ := waitTool().Execute(ctx, input)
			texts[i] = res.Text
		}()
	}
	time.Sleep(50 * time.Millisecond)
	if ok, err := reg.Push(context.Background(), "r1", steer.Message{Text: "hi"}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	wg.Wait()
	for i, text := range texts {
		if !strings.Contains(text, `"ended_by":"steer"`) {
			t.Errorf("wait %d answered %q, want ended_by steer", i, text)
		}
	}
}

// A message that lands while the wait is starting is seen, whether it comes
// before or after the wait looks: a missed one would sit out the whole wait.
func TestContextWait_AMessageRacingItsStartIsNotMissed(t *testing.T) {
	for round := range 300 {
		reg := steer.NewRegistry(4)
		_, dereg := reg.Register(steer.Entry{RunID: "r1"})
		ctx := tools.WithSteerSignal(waitCtx(), reg.Signal("r1"))
		start := make(chan struct{})
		go func() {
			<-start
			_, _ = reg.Push(context.Background(), "r1", steer.Message{Text: "hi"})
		}()
		close(start)
		out := mustWait(t, waitTool(), ctx, `{"op":"wait","ms":5000}`)
		dereg()
		if out["ended_by"] != "steer" {
			t.Fatalf("round %d: answer = %v, want ended_by steer", round, out)
		}
	}
}
