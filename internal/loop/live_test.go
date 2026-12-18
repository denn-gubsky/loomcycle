package loop

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/recall"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// panickingProvider panics in its call, the way a broken driver would.
type panickingProvider struct{ fakeProvider }

func (p *panickingProvider) Call(context.Context, providers.Request) (<-chan providers.Event, error) {
	panic("driver broke")
}

// The loop lends itself once and withdraws on every way out: a run that
// answers, a stateful run, a run whose call fails, and a run that panics.
// A registry that kept a finished run would let a program act as a run that
// no longer exists (RFC IO §4.4).
func TestRunLoop_LendsTheRunAndWithdrawsItOnEveryExit(t *testing.T) {
	answer := func() providers.Provider {
		return &fakeProvider{responses: [][]providers.Event{{
			{Type: providers.EventText, Text: "done"},
			{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
		}}}
	}
	echo := &echoTool{reply: "observed"}
	cases := []struct {
		name  string
		opts  RunOptions
		panic bool
	}{
		{name: "append", opts: RunOptions{Provider: answer(), Model: "m", Segments: statefulTaskSegs()}},
		{name: "stateful", opts: RunOptions{Provider: &statefulScriptProvider{scripts: []string{`{"patch":{"count":1},"done":true,"final":"ok"}`}},
			Model: "x", Tools: []tools.Tool{echo}, Dispatcher: tools.NewDispatcher([]tools.Tool{echo}),
			Segments: statefulTaskSegs(), Context: statefulCtx(nil)}},
		{name: "call fails", opts: RunOptions{Provider: &fakeProvider{}, Model: "m", Segments: statefulTaskSegs()}},
		{name: "panic", opts: RunOptions{Provider: &panickingProvider{}, Model: "m", Segments: statefulTaskSegs()}, panic: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var lent, withdrawn atomic.Int32
			var gotRun string
			tc.opts.AgentName = "a"
			tc.opts.OnLive = func(l LiveRun) func() {
				lent.Add(1)
				gotRun = tools.RunIdentity(l.Ctx).AgentID
				if l.AgentName != "a" || l.Emit == nil {
					t.Errorf("lent run: agent %q emit set %v", l.AgentName, l.Emit != nil)
				}
				return func() { withdrawn.Add(1) }
			}
			ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "run_live"})
			func() {
				defer func() {
					if r := recover(); r != nil && !tc.panic {
						t.Fatalf("unexpected panic: %v", r)
					}
				}()
				_, _ = Run(ctx, tc.opts)
			}()
			if lent.Load() != 1 || withdrawn.Load() != 1 {
				t.Errorf("lent %d times, withdrawn %d times; want once each", lent.Load(), withdrawn.Load())
			}
			if gotRun != "run_live" {
				t.Errorf("lent ctx names run %q, want run_live", gotRun)
			}
		})
	}
}

// A call made through the lent run goes through the run's pre-hooks: a hook
// that denies it is the answer, and the call never runs.
func TestLiveRun_CallGoesThroughTheRunsHooks(t *testing.T) {
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(hooks.PreHookResult{Deny: &hooks.ToolResult{Text: "no programs here", IsError: true}})
	}))
	defer hookSrv.Close()
	reg := hooks.NewSet()
	if _, err := reg.Register(&hooks.Hook{OperatorConfig: true, Owner: "t", Name: "gate", Phase: hooks.PhasePre,
		CallbackURL: hookSrv.URL, Tools: []string{"Document"}}); err != nil {
		t.Fatalf("register: %v", err)
	}
	l := LiveRun{Ctx: context.Background(), AgentName: "a", Dispatcher: tools.NewDispatcher(nil), hooks: hooks.NewDispatcher(reg, nil)}
	var ran atomic.Int32
	run := func(context.Context, json.RawMessage) tools.Result { ran.Add(1); return tools.Result{Text: "ran"} }

	r := l.Call(l.Ctx, "app:1", "Document", json.RawMessage(`{"op":"get_document"}`), run)
	if !r.IsError || r.Text != "no programs here" || ran.Load() != 0 {
		t.Errorf("a denied call: %+v (ran %d), want the hook's refusal and no run", r, ran.Load())
	}
	if r := l.Call(l.Ctx, "app:2", "Path", json.RawMessage(`{"op":"ls"}`), run); r.IsError || ran.Load() != 1 {
		t.Errorf("a call no hook matches should run: %+v (ran %d)", r, ran.Load())
	}
}

// The lent ctx is the run's as its tools see it: it carries the run's meta,
// its untrusted input, its recall index and its model-call observer, so a
// program's call is attributed and fenced as the run's own calls are. The
// loop lends the run only after it has stamped all four.
func TestRunLoop_LentCtxCarriesTheRunsStamps(t *testing.T) {
	var observed atomic.Int32
	ix := recall.NewIndex(nil, 1)
	var lentCtx context.Context
	opts := RunOptions{
		Provider: &fakeProvider{responses: [][]providers.Event{{
			{Type: providers.EventText, Text: "done"},
			{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
		}}},
		Model: "m", AgentName: "a", Segments: statefulTaskSegs(),
		Untrusted:   []tools.UntrustedInput{{Text: "mail body", Kind: "email"}},
		RecallIndex: ix,
		ObserveCall: func(context.Context, *providers.Usage) { observed.Add(1) },
		OnLive: func(l LiveRun) func() {
			lentCtx = l.Ctx
			return nil
		},
	}
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "run_live"})
	if _, err := Run(ctx, opts); err != nil {
		t.Fatal(err)
	}
	if lentCtx == nil {
		t.Fatal("the run was never lent")
	}
	if m, ok := providers.RunMetaFromContext(lentCtx); !ok || m.AgentName != "a" {
		t.Errorf("lent ctx run meta = %+v, %v", m, ok)
	}
	if u := tools.RunUntrusted(lentCtx); len(u) != 1 || u[0].Text != "mail body" {
		t.Errorf("lent ctx untrusted = %+v", u)
	}
	if recall.FromContext(lentCtx) != ix {
		t.Error("lent ctx lacks the run's recall index")
	}
	before := observed.Load()
	providers.ObserveCall(lentCtx, &providers.Usage{InputTokens: 1})
	if observed.Load() != before+1 {
		t.Error("lent ctx lacks the run's call observer")
	}
}
