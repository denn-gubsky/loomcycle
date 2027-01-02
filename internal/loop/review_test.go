package loop

import (
	"context"
	"errors"
	"fmt"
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

// reviewProvider answers every call with "answer N" and records what it was
// sent, so a test can tell which answer a run completed on and whether
// feedback reached the model. A set answer is given on every call instead.
type reviewProvider struct {
	mu       sync.Mutex
	requests [][]providers.Message
	answer   string
}

func (p *reviewProvider) ID() string                                   { return "answer-test" }
func (p *reviewProvider) Probe(context.Context) error                  { return nil }
func (p *reviewProvider) ListModels(context.Context) ([]string, error) { return nil, nil }
func (p *reviewProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}

func (p *reviewProvider) Call(_ context.Context, req providers.Request) (<-chan providers.Event, error) {
	p.mu.Lock()
	p.requests = append(p.requests, append([]providers.Message(nil), req.Messages...))
	n := len(p.requests)
	text := p.answer
	p.mu.Unlock()
	if text == "" {
		text = fmt.Sprintf("answer %d", n)
	}
	ch := make(chan providers.Event, 2)
	ch <- providers.Event{Type: providers.EventText, Text: text}
	ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{}}
	close(ch)
	return ch, nil
}

func (p *reviewProvider) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

func (p *reviewProvider) lastUserText() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	msgs := p.requests[len(p.requests)-1]
	last := msgs[len(msgs)-1]
	if last.Role != "user" || len(last.Content) == 0 {
		return ""
	}
	return last.Content[0].Text
}

// reviewRun starts a run in the background and reports each event type it
// emits, so a test can wait for a hold.
type reviewRun struct {
	q      chan steer.Message
	events chan providers.Event
	done   chan runOutcome
	prov   *reviewProvider
	steers atomic.Int32
}

func startReviewRun(t *testing.T, ctx context.Context, mutate func(*RunOptions)) *reviewRun {
	t.Helper()
	r := &reviewRun{
		q:      make(chan steer.Message, 8),
		events: make(chan providers.Event, 64),
		done:   make(chan runOutcome, 1),
		prov:   &reviewProvider{},
	}
	opts := RunOptions{
		Provider:   r.prov,
		Model:      "x",
		Segments:   steerSegs(),
		SteerQueue: r.q,
		Review:     true,
		OnSteer:    func(steer.Message) { r.steers.Add(1) },
		OnEvent: func(ev providers.Event) {
			select {
			case r.events <- ev:
			default:
			}
		},
	}
	if mutate != nil {
		mutate(&opts)
	}
	ctx, cancel := context.WithCancel(ctx)
	ended := make(chan struct{})
	// The run must not outlive its test: one left on its way into a park reads
	// parkHeartbeatInterval while a later test sets it.
	t.Cleanup(func() {
		cancel()
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Error("the run did not end when its test did")
		}
	})
	go func() {
		defer close(ended)
		res, err := Run(ctx, opts)
		r.done <- runOutcome{res, err}
	}()
	return r
}

// waitFor returns the next event of type want, failing after 2s.
func (r *reviewRun) waitFor(t *testing.T, want providers.EventType) providers.Event {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-r.events:
			if ev.Type == want {
				return ev
			}
		case <-deadline:
			t.Fatalf("no %s event", want)
		}
	}
}

type runOutcome struct {
	res RunResult
	err error
}

// finish waits for the run to end and returns how.
func (r *reviewRun) finish(t *testing.T) runOutcome {
	t.Helper()
	select {
	case o := <-r.done:
		return o
	case <-time.After(2 * time.Second):
		t.Fatal("run did not finish")
	}
	return runOutcome{}
}

// result waits for a run that must end without an error.
func (r *reviewRun) result(t *testing.T) RunResult {
	t.Helper()
	o := r.finish(t)
	if o.err != nil {
		t.Errorf("Run: %v", o.err)
	}
	return o.res
}

// verdict is a verdict sent now, as the server would enqueue it.
func verdict(kind, text string) steer.Message {
	return steer.Message{Kind: kind, Text: text, EnqueuedAt: time.Now()}
}

// A held run does not complete until approved, and completes on the answer it
// was held on.
func TestRun_Review_ApproveCompletesWithTheHeldAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startReviewRun(t, context.Background(), nil)
		ev := r.waitFor(t, providers.EventAwaitingReview)
		if ev.AwaitingReview == nil || ev.AwaitingReview.Round != 1 {
			t.Errorf("hold = %+v, want round 1", ev.AwaitingReview)
		}
		select {
		case <-r.done:
			t.Fatal("a held run completed without a verdict")
		case <-time.After(50 * time.Millisecond):
		}
		r.q <- verdict(steer.KindApprove, "")
		res := r.result(t)
		if res.StopReason != "end_turn" || res.FinalText != "answer 1" || r.prov.calls() != 1 {
			t.Errorf("result = %q %q after %d calls, want end_turn on answer 1", res.StopReason, res.FinalText, r.prov.calls())
		}
	})
}

// Reject with feedback: the feedback is the model's next user turn, persisted
// like a steer, and the revision is held again as round 2.
func TestRun_Review_RejectWithFeedbackRevisesAndHoldsAgain(t *testing.T) {
	r := startReviewRun(t, context.Background(), nil)
	r.waitFor(t, providers.EventAwaitingReview)
	r.q <- verdict(steer.KindReject, "redo section 3")
	ev := r.waitFor(t, providers.EventAwaitingReview)
	if ev.AwaitingReview.Round != 2 {
		t.Errorf("second hold round = %d, want 2", ev.AwaitingReview.Round)
	}
	if got := r.prov.lastUserText(); got != "redo section 3" {
		t.Errorf("revision was sent %q as its last user turn, want the feedback", got)
	}
	if r.steers.Load() != 1 {
		t.Errorf("OnSteer fired %d times, want 1 — feedback not persisted as a user turn", r.steers.Load())
	}
	r.q <- verdict(steer.KindApprove, "")
	if res := r.result(t); res.FinalText != "answer 2" {
		t.Errorf("final text = %q, want the revised answer", res.FinalText)
	}
}

// Reject with no feedback ends the run rejected, on no further model call.
func TestRun_Review_RejectWithoutFeedbackEndsRejected(t *testing.T) {
	r := startReviewRun(t, context.Background(), nil)
	r.waitFor(t, providers.EventAwaitingReview)
	r.q <- verdict(steer.KindReject, "  ")
	res := r.result(t)
	if res.StopReason != StopReasonRejected || r.prov.calls() != 1 {
		t.Errorf("result = %q after %d calls, want %q after 1", res.StopReason, r.prov.calls(), StopReasonRejected)
	}
	done := r.waitFor(t, providers.EventDone)
	if done.StopReason != StopReasonRejected {
		t.Errorf("done event stop reason = %q", done.StopReason)
	}
}

// A rejected answer is still parsed against the run's output_format: what
// reads a rejected run — a team's sink message, the run row — gets its
// structured form, whether a reviewer turned it down or nobody ruled in time.
func TestRun_Review_ARejectedAnswerKeepsItsStructuredResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			name string
			ttl  time.Duration
			want string
		}{
			{"rejected", 0, StopReasonRejected},
			{"review expired", 60 * time.Millisecond, StopReasonReviewExpired},
		} {
			r := startReviewRun(t, context.Background(), func(o *RunOptions) {
				o.OutputFormat, o.ReviewTTL = answerFormat, tc.ttl
				o.Provider.(*reviewProvider).answer = `{"ok":false}`
			})
			r.waitFor(t, providers.EventAwaitingReview)
			if tc.ttl == 0 {
				r.q <- verdict(steer.KindReject, "  ")
			}
			res := r.result(t)
			if res.StopReason != tc.want || res.Structured["ok"] != false {
				t.Errorf("%s: result = %q with structured %v, want %q with ok=false", tc.name, res.StopReason, res.Structured, tc.want)
			}
		}
	})
}

// A rejected answer that does not parse is reported the way a completed one
// is, and leaves Structured empty; the run stays rejected.
func TestRun_Review_AnUnparseableRejectedAnswerStaysRejected(t *testing.T) {
	r := startReviewRun(t, context.Background(), func(o *RunOptions) { o.OutputFormat = answerFormat })
	r.waitFor(t, providers.EventAwaitingReview)
	r.q <- verdict(steer.KindReject, "  ")
	res := r.result(t)
	if res.StopReason != StopReasonRejected || res.Structured != nil || res.FinalText != "answer 1" {
		t.Errorf("result = %q %q with structured %v, want rejected on the answer with none", res.StopReason, res.FinalText, res.Structured)
	}
	reported := false
	for len(r.events) > 0 {
		ev := <-r.events
		if ev.Type == providers.EventCapabilityInert && strings.Contains(ev.Text, "not a JSON object") {
			reported = true
		}
	}
	if !reported {
		t.Error("the unparseable rejected answer was not reported")
	}
}

// OnReviewHold brackets every hold — told when it begins and when it ends,
// once each, across a revise round — which is what lets a team walk stop a
// state's timeout clock while a person is deciding.
func TestRun_Review_OnReviewHoldBracketsEachHold(t *testing.T) {
	var mu sync.Mutex
	var calls []bool
	snapshot := func() []bool {
		mu.Lock()
		defer mu.Unlock()
		return append([]bool(nil), calls...)
	}
	r := startReviewRun(t, context.Background(), func(o *RunOptions) {
		o.OnReviewHold = func(held bool) {
			mu.Lock()
			calls = append(calls, held)
			mu.Unlock()
		}
	})
	r.waitFor(t, providers.EventAwaitingReview)
	if got := snapshot(); len(got) != 1 || !got[0] {
		t.Errorf("while held: OnReviewHold calls = %v, want [true]", got)
	}
	r.q <- verdict(steer.KindReject, "redo it")
	r.waitFor(t, providers.EventAwaitingReview)
	r.q <- verdict(steer.KindApprove, "")
	r.result(t)
	if got := snapshot(); len(got) != 4 || !got[0] || got[1] || !got[2] || got[3] {
		t.Errorf("OnReviewHold calls = %v, want [true false true false]", got)
	}
}

// A verdict queued before the hold began is a duplicate of one already acted
// on; acting on it would approve a revision nobody has read.
func TestRun_Review_VerdictFromBeforeTheHoldIsDiscarded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startReviewRun(t, context.Background(), nil)
		r.waitFor(t, providers.EventAwaitingReview)
		stale := verdict(steer.KindApprove, "")
		stale.EnqueuedAt = time.Now().Add(-time.Minute)
		r.q <- stale
		select {
		case <-r.done:
			t.Fatal("a stale approval released the hold")
		case <-time.After(50 * time.Millisecond):
		}
		r.q <- verdict(steer.KindApprove, "")
		if res := r.result(t); res.StopReason != "end_turn" {
			t.Errorf("stop reason = %q", res.StopReason)
		}
	})
}

// A verdict that names a round rules on that round's answer only: one that
// reaches the queue after the answer was revised is discarded, however late it
// was sent.
func TestRun_Review_VerdictForAnotherRoundIsDiscarded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startReviewRun(t, context.Background(), nil)
		r.waitFor(t, providers.EventAwaitingReview)
		forRound := func(kind, text string, round int) steer.Message {
			m := verdict(kind, text)
			m.Round = round
			return m
		}
		r.q <- forRound(steer.KindReject, "cover SSRF", 1)
		r.waitFor(t, providers.EventAwaitingReview)
		r.q <- forRound(steer.KindApprove, "", 1)
		select {
		case <-r.done:
			t.Fatal("a verdict for round 1 released round 2")
		case <-time.After(50 * time.Millisecond):
		}
		r.q <- forRound(steer.KindApprove, "", 2)
		if res := r.result(t); res.StopReason != "end_turn" {
			t.Errorf("stop reason = %q", res.StopReason)
		}
	})
}

// An operator message sent while held is feedback, like a reject with text.
func TestRun_Review_OperatorMessageWhileHeldIsFeedback(t *testing.T) {
	r := startReviewRun(t, context.Background(), nil)
	r.waitFor(t, providers.EventAwaitingReview)
	r.q <- steer.Message{Text: "also cover SSRF", EnqueuedAt: time.Now()}
	r.waitFor(t, providers.EventAwaitingReview)
	if got := r.prov.lastUserText(); got != "also cover SSRF" {
		t.Errorf("last user turn = %q", got)
	}
	r.q <- verdict(steer.KindApprove, "")
	r.result(t)
}

// Disarming review on a held run releases it as approved.
func TestRun_Review_DisarmWhileHeldApproves(t *testing.T) {
	orig := parkHeartbeatInterval
	parkHeartbeatInterval = 5 * time.Millisecond
	defer func() { parkHeartbeatInterval = orig }()

	var armed atomic.Bool
	armed.Store(true)
	r := startReviewRun(t, context.Background(), func(o *RunOptions) {
		o.ReviewNow = func(context.Context) bool { return armed.Load() }
	})
	r.waitFor(t, providers.EventAwaitingReview)
	armed.Store(false)
	if res := r.result(t); res.StopReason != "end_turn" || res.FinalText != "answer 1" {
		t.Errorf("result = %q %q, want approved on answer 1", res.StopReason, res.FinalText)
	}
}

// Cancelling a held run ends it as cancelled, never as a clean finish: the
// answer it was held on was not approved.
func TestRun_Review_CancelWhileHeldIsNotACompletion(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := startReviewRun(t, ctx, nil)
	r.waitFor(t, providers.EventAwaitingReview)
	cancel()
	o := r.finish(t)
	if !errors.Is(o.err, context.Canceled) || o.res.StopReason == "end_turn" {
		t.Errorf("cancelled hold returned (%q, %v), want a cancellation error", o.res.StopReason, o.err)
	}
}

// An approved answer on an interactive run is accepted, and the run then waits
// for its next message as any interactive run does.
func TestRun_Review_ApprovedInteractiveRunParksForInput(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := startReviewRun(t, ctx, func(o *RunOptions) { o.Interactive = true })
	r.waitFor(t, providers.EventAwaitingReview)
	r.q <- verdict(steer.KindApprove, "")
	r.waitFor(t, providers.EventAwaitingInput)
	cancel()
	r.finish(t)
}

// A compaction while held is applied, and the hold is announced again so the
// run's latest event still says it is held.
func TestRun_Review_CompactionWhileHeldReannouncesTheHold(t *testing.T) {
	r := startReviewRun(t, context.Background(), nil)
	r.waitFor(t, providers.EventAwaitingReview)
	r.q <- steer.Message{Kind: steer.KindCompact, Text: "summary", KeepN: 1, EnqueuedAt: time.Now()}
	r.waitFor(t, providers.EventContextCompaction)
	if ev := r.waitFor(t, providers.EventAwaitingReview); ev.AwaitingReview.Round != 1 {
		t.Errorf("re-announced round = %d, want still 1", ev.AwaitingReview.Round)
	}
	r.q <- verdict(steer.KindApprove, "")
	r.result(t)
}

// Nothing but a held run acts on a verdict: an interactive run waiting for
// work drops one, and one drained mid-run never becomes a user turn.
func TestRun_Review_VerdictIsNeverAnOperatorTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := startReviewRun(t, ctx, func(o *RunOptions) {
			o.Review = false
			o.Interactive = true
		})
		// Drained at the top of the first iteration.
		r.q <- verdict(steer.KindReject, "drained verdict")
		r.waitFor(t, providers.EventAwaitingInput)
		if got := r.prov.lastUserText(); got == "drained verdict" {
			t.Error("a drained verdict became a user turn")
		}
		// Delivered while parked for input.
		r.q <- verdict(steer.KindReject, "parked verdict")
		time.Sleep(50 * time.Millisecond)
		if r.prov.calls() != 1 {
			t.Errorf("calls = %d, want 1: a verdict resumed a run waiting for work", r.prov.calls())
		}
		if r.steers.Load() != 0 {
			t.Errorf("OnSteer fired %d times for verdicts", r.steers.Load())
		}
		cancel()
		r.finish(t)
	})
}

// A stateful run has no finished answer to hold, so it says review does not
// apply to it and ends without holding.
func TestRun_Review_StatefulRunReportsItIsNotApplied(t *testing.T) {
	prov := &statefulScriptProvider{scripts: []string{`{"patch":{"n":1},"done":true,"final":"ok"}`}}
	echo := &echoTool{reply: "observed"}
	var reported, held bool
	_, err := Run(context.Background(), RunOptions{
		Provider:   prov,
		Model:      "x",
		Tools:      []tools.Tool{echo},
		Dispatcher: tools.NewDispatcher([]tools.Tool{echo}),
		Segments:   statefulTaskSegs(),
		Context:    statefulCtx(nil),
		SteerQueue: make(chan steer.Message, 1),
		Review:     true,
		OnEvent: func(ev providers.Event) {
			switch ev.Type {
			case providers.EventCapabilityInert:
				reported = reported || ev.CapabilityInert.Gate == "review"
			case providers.EventAwaitingReview:
				held = true
			}
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !reported || held {
		t.Errorf("reported = %v, held = %v; want reported and not held", reported, held)
	}
}

// A conversation that ends on the answer under review, as a resumed held run
// is handed it.
func heldConversation() []providers.Message {
	return []providers.Message{
		{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "write the plan"}}},
		{Role: "assistant", Content: []providers.ContentBlock{{Type: "text", Text: "the held plan"}}},
	}
}

func startResumedHold(t *testing.T, ctx context.Context, mutate func(*RunOptions)) *reviewRun {
	return startReviewRun(t, ctx, func(o *RunOptions) {
		o.Segments = nil
		o.PriorMessages = heldConversation()
		o.ResumeHeld = &HeldReview{SinceTurn: 3, Round: 2}
		if mutate != nil {
			mutate(o)
		}
	})
}

// A resumed held run is held again before any model call, at the round it was
// in, and an approval ends it on the answer it was holding.
func TestRun_ResumeHeld_IsHeldAgainAndApprovesTheHeldAnswer(t *testing.T) {
	r := startResumedHold(t, context.Background(), nil)
	ev := r.waitFor(t, providers.EventAwaitingReview)
	if ev.AwaitingReview.Round != 2 || ev.AwaitingReview.SinceTurn != 3 {
		t.Errorf("restored hold = %+v, want round 2 since turn 3", ev.AwaitingReview)
	}
	r.q <- verdict(steer.KindApprove, "")
	res := r.result(t)
	if res.StopReason != "end_turn" || res.FinalText != "the held plan" || r.prov.calls() != 0 {
		t.Errorf("result = %q %q after %d calls, want end_turn on the held plan with no model call",
			res.StopReason, res.FinalText, r.prov.calls())
	}
}

// Feedback on a restored hold continues the run, and the revision is held as
// the next round.
func TestRun_ResumeHeld_FeedbackRevisesAsTheNextRound(t *testing.T) {
	r := startResumedHold(t, context.Background(), nil)
	r.waitFor(t, providers.EventAwaitingReview)
	r.q <- verdict(steer.KindReject, "cover the rollback")
	ev := r.waitFor(t, providers.EventAwaitingReview)
	if ev.AwaitingReview.Round != 3 {
		t.Errorf("revision round = %d, want 3", ev.AwaitingReview.Round)
	}
	if got := r.prov.lastUserText(); got != "cover the rollback" {
		t.Errorf("revision was sent %q", got)
	}
	r.q <- verdict(steer.KindReject, "")
	if res := r.result(t); res.StopReason != StopReasonRejected {
		t.Errorf("stop reason = %q", res.StopReason)
	}
}

// The restored hold's queue is new to the process, so a verdict already in it
// — sent in the moment between the resume and the hold — is the operator's
// real decision, not a stale duplicate.
func TestRun_ResumeHeld_AcceptsAVerdictQueuedBeforeTheHold(t *testing.T) {
	q := make(chan steer.Message, 1)
	q <- steer.Message{Kind: steer.KindApprove, EnqueuedAt: time.Now().Add(-time.Second)}
	r := startResumedHold(t, context.Background(), func(o *RunOptions) { o.SteerQueue = q })
	if res := r.result(t); res.StopReason != "end_turn" || res.FinalText != "the held plan" {
		t.Errorf("result = %q %q, want the queued approval acted on", res.StopReason, res.FinalText)
	}
}

// A run whose review was disarmed while it was paused comes back approved,
// not held.
func TestRun_ResumeHeld_DisarmedMeansApproved(t *testing.T) {
	r := startResumedHold(t, context.Background(), func(o *RunOptions) {
		o.ReviewNow = func(context.Context) bool { return false }
	})
	if res := r.result(t); res.StopReason != "end_turn" || res.FinalText != "the held plan" {
		t.Errorf("result = %q %q, want approved on the held plan", res.StopReason, res.FinalText)
	}
}

// An approved interactive run then waits for its next message, as it would
// have before the restart.
func TestRun_ResumeHeld_ApprovedInteractiveRunParksForInput(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := startResumedHold(t, ctx, func(o *RunOptions) { o.Interactive = true })
	r.waitFor(t, providers.EventAwaitingReview)
	r.q <- verdict(steer.KindApprove, "")
	r.waitFor(t, providers.EventAwaitingInput)
	cancel()
	r.finish(t)
}

// A hold nobody rules on within the review deadline ends rejected — never
// approved — and says when it will expire while it waits.
func TestRun_Review_AnUnreviewedHoldExpiresRejected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startReviewRun(t, context.Background(), func(o *RunOptions) { o.ReviewTTL = 60 * time.Millisecond })
		ev := r.waitFor(t, providers.EventAwaitingReview)
		if _, err := time.Parse(time.RFC3339, ev.AwaitingReview.ExpiresAt); err != nil {
			t.Errorf("expires_at = %q, want an RFC 3339 time", ev.AwaitingReview.ExpiresAt)
		}
		res := r.result(t)
		if res.StopReason != StopReasonReviewExpired || r.prov.calls() != 1 {
			t.Errorf("result = %q after %d calls, want %q after 1", res.StopReason, r.prov.calls(), StopReasonReviewExpired)
		}
	})
}

// Without a deadline a hold says nothing about expiry and waits.
func TestRun_Review_NoDeadlineNoExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startReviewRun(t, context.Background(), nil)
		if ev := r.waitFor(t, providers.EventAwaitingReview); ev.AwaitingReview.ExpiresAt != "" {
			t.Errorf("expires_at = %q with no deadline", ev.AwaitingReview.ExpiresAt)
		}
		select {
		case <-r.done:
			t.Fatal("a hold with no deadline ended on its own")
		case <-time.After(100 * time.Millisecond):
		}
		r.q <- verdict(steer.KindApprove, "")
		r.result(t)
	})
}

// Each hold gets the whole window: a revision is not held on what was left of
// the first round's.
func TestRun_Review_EachHoldGetsTheFullWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startReviewRun(t, context.Background(), func(o *RunOptions) { o.ReviewTTL = 300 * time.Millisecond })
		r.waitFor(t, providers.EventAwaitingReview)
		time.Sleep(200 * time.Millisecond) // most of round 1's window
		r.q <- verdict(steer.KindReject, "again")
		r.waitFor(t, providers.EventAwaitingReview)
		time.Sleep(200 * time.Millisecond) // past round 1's deadline, inside round 2's
		select {
		case <-r.done:
			t.Fatal("the revision expired on the first round's deadline")
		default:
		}
		r.q <- verdict(steer.KindApprove, "")
		if res := r.result(t); res.StopReason != "end_turn" {
			t.Errorf("stop reason = %q", res.StopReason)
		}
	})
}

// A deadline changed while the run is going applies from its next hold: the
// revision is held on the new deadline, not the one the run started with.
func TestRun_Review_AChangedDeadlineAppliesFromTheNextHold(t *testing.T) {
	var ttl atomic.Int64 // none at the start
	r := startReviewRun(t, context.Background(), func(o *RunOptions) {
		o.ReviewTTLNow = func() time.Duration { return time.Duration(ttl.Load()) }
	})
	if ev := r.waitFor(t, providers.EventAwaitingReview); ev.AwaitingReview.ExpiresAt != "" {
		t.Fatalf("round 1 expires_at = %q, want none", ev.AwaitingReview.ExpiresAt)
	}
	ttl.Store(int64(time.Hour))
	r.q <- verdict(steer.KindReject, "again")
	ev := r.waitFor(t, providers.EventAwaitingReview)
	due, err := time.Parse(time.RFC3339, ev.AwaitingReview.ExpiresAt)
	if err != nil {
		t.Fatalf("round 2 expires_at = %q, want the new deadline", ev.AwaitingReview.ExpiresAt)
	}
	if left := time.Until(due); left < 59*time.Minute || left > time.Hour+time.Second {
		t.Errorf("round 2 expires in %v, want about an hour", left)
	}
	r.q <- verdict(steer.KindApprove, "")
	r.result(t)
}

// A hold in progress keeps the deadline it announced, however the deadline is
// changed while it waits: a person may be working to it.
func TestRun_Review_AHoldInProgressKeepsItsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ttl atomic.Int64
		ttl.Store(int64(150 * time.Millisecond))
		r := startReviewRun(t, context.Background(), func(o *RunOptions) {
			o.ReviewTTLNow = func() time.Duration { return time.Duration(ttl.Load()) }
		})
		r.waitFor(t, providers.EventAwaitingReview)
		ttl.Store(int64(time.Hour)) // extended while held
		select {
		case out := <-r.done:
			if out.res.StopReason != StopReasonReviewExpired {
				t.Errorf("stop reason = %q, want %q on the deadline the hold began with", out.res.StopReason, StopReasonReviewExpired)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("the hold did not expire on the deadline it announced")
		}
	})
}

// A restored hold's deadline runs from when the hold began, so a restart does
// not hand an unreviewed answer a fresh window.
func TestRun_ResumeHeld_DeadlineRunsFromWhenTheHoldBegan(t *testing.T) {
	r := startResumedHold(t, context.Background(), func(o *RunOptions) {
		o.ReviewTTL = time.Minute
		o.ResumeHeld.HeldAt = time.Now().Add(-time.Hour)
	})
	if res := r.result(t); res.StopReason != StopReasonReviewExpired || r.prov.calls() != 0 {
		t.Errorf("result = %q after %d calls, want expired at once with no model call", res.StopReason, r.prov.calls())
	}
}

// A deadline that passes while the runtime is paused waits for the pause to
// lift: a paused runtime does not end runs.
func TestRun_Review_ExpiryWaitsForAPauseToLift(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newIdleGate()
		r := startReviewRun(t, context.Background(), func(o *RunOptions) {
			o.ReviewTTL = 80 * time.Millisecond
			o.PauseGate = gate
		})
		r.waitFor(t, providers.EventAwaitingReview)
		gate.declare()
		waitCount(t, "paused records", gate.paused.Load, 1)
		time.Sleep(200 * time.Millisecond) // past the deadline, still paused
		select {
		case <-r.done:
			t.Fatal("the hold expired while the runtime was paused")
		default:
		}
		gate.lift()
		if res := r.result(t); res.StopReason != StopReasonReviewExpired {
			t.Errorf("stop reason after the lift = %q, want %q", res.StopReason, StopReasonReviewExpired)
		}
	})
}

// Feedback on the run's last allowed iteration has no turn left to be answered
// in. The run ends rejected: leaving the loop would end it end_turn on the
// answer the reviewer sent back.
func TestRun_Review_FeedbackWithNoIterationLeftEndsRejected(t *testing.T) {
	r := startReviewRun(t, context.Background(), func(o *RunOptions) { o.MaxIterations = 1 })
	r.waitFor(t, providers.EventAwaitingReview)
	r.q <- verdict(steer.KindReject, "wrong, redo")
	res := r.result(t)
	if res.StopReason != StopReasonRejected || r.prov.calls() != 1 {
		t.Errorf("result = %q %q after %d calls, want %q after 1", res.StopReason, res.FinalText, r.prov.calls(), StopReasonRejected)
	}
}

// A verdict given while the runtime is paused waits for the pause to lift, as
// an expiry does: a paused runtime does not end runs.
func TestRun_Review_VerdictWhilePausedWaitsForTheLift(t *testing.T) {
	for _, tc := range []struct {
		name string
		v    steer.Message
		want string
	}{
		{"approve", verdict(steer.KindApprove, ""), "end_turn"},
		{"reject", verdict(steer.KindReject, ""), StopReasonRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := newIdleGate()
				r := startReviewRun(t, context.Background(), func(o *RunOptions) { o.PauseGate = gate })
				r.waitFor(t, providers.EventAwaitingReview)
				gate.declare()
				waitCount(t, "paused records", gate.paused.Load, 1)
				tc.v.EnqueuedAt = time.Now()
				r.q <- tc.v
				select {
				case <-r.done:
					t.Fatal("a verdict ended the run while the runtime was paused")
				case <-time.After(150 * time.Millisecond):
				}
				gate.lift()
				if res := r.result(t); res.StopReason != tc.want || r.prov.calls() != 1 {
					t.Errorf("after the lift: %q after %d calls, want %q after 1", res.StopReason, r.prov.calls(), tc.want)
				}
			})
		})
	}
}

// Feedback given while paused starts no turn until the pause lifts.
func TestRun_Review_FeedbackWhilePausedStartsNoTurnUntilTheLift(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newIdleGate()
		r := startReviewRun(t, context.Background(), func(o *RunOptions) { o.PauseGate = gate })
		r.waitFor(t, providers.EventAwaitingReview)
		gate.declare()
		waitCount(t, "paused records", gate.paused.Load, 1)
		r.q <- verdict(steer.KindReject, "redo it")
		time.Sleep(150 * time.Millisecond)
		if n := r.prov.calls(); n != 1 {
			t.Fatalf("the model was called %d times while paused, want 1", n)
		}
		gate.lift()
		ev := r.waitFor(t, providers.EventAwaitingReview)
		if ev.AwaitingReview.Round != 2 || r.prov.lastUserText() != "redo it" {
			t.Errorf("after the lift: round %d, last user turn %q", ev.AwaitingReview.Round, r.prov.lastUserText())
		}
		r.q <- verdict(steer.KindApprove, "")
		r.result(t)
	})
}

// A verdict that waited out a pause wins over a deadline that passed in it.
func TestRun_Review_VerdictWhilePausedWinsOverAnExpiryInThePause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newIdleGate()
		r := startReviewRun(t, context.Background(), func(o *RunOptions) {
			o.ReviewTTL = 80 * time.Millisecond
			o.PauseGate = gate
		})
		r.waitFor(t, providers.EventAwaitingReview)
		gate.declare()
		waitCount(t, "paused records", gate.paused.Load, 1)
		r.q <- verdict(steer.KindApprove, "")
		time.Sleep(200 * time.Millisecond) // past the deadline, still paused
		gate.lift()
		if res := r.result(t); res.StopReason != "end_turn" {
			t.Errorf("stop reason = %q, want the approval to stand", res.StopReason)
		}
	})
}

// A blocked answer is replaced by its retry, as a reviewed one is by its
// revision: only the answer that stands is the answer.
func TestAnswerText_ABlockedAnswerIsReplacedByItsRetry(t *testing.T) {
	var a AnswerText
	for _, ev := range []providers.Event{
		{Type: providers.EventText, Text: "draft"},
		{Type: providers.EventHookDecision, HookDecision: &providers.HookDecisionInfo{Phase: "agent_stop", Decision: "block", Reason: "cite"}},
		{Type: providers.EventText, Text: "cited draft"},
	} {
		a.Observe(ev)
	}
	if a.String() != "cited draft" {
		t.Errorf("answer = %q", a.String())
	}
}

// An operator turn that arrives on an interactive run's last allowed
// iteration is never answered; the run reports the cap, not an end_turn on
// the previous answer.
func TestRun_AnOperatorTurnWithNoIterationLeftReportsTheCap(t *testing.T) {
	r := startReviewRun(t, context.Background(), func(o *RunOptions) {
		o.Review = false
		o.Interactive = true
		o.MaxIterations = 1
	})
	r.waitFor(t, providers.EventAwaitingInput)
	r.q <- steer.Message{Text: "and one more thing", EnqueuedAt: time.Now()}
	o := r.finish(t)
	if o.res.StopReason != "max_iterations" {
		t.Fatalf("stop = %q, err = %v", o.res.StopReason, o.err)
	}
	if r.prov.calls() != 1 {
		t.Errorf("model calls = %d", r.prov.calls())
	}
}
