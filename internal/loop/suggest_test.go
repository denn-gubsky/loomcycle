package loop

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

func TestFilterSuggestion_KeepsOnlyAPlausibleNextMessage(t *testing.T) {
	for _, tc := range []struct {
		name, raw, lastUser, lastUnused, want string
	}{
		{name: "plain", raw: "Run the tests now", want: "Run the tests now"},
		{name: "trailing period kept", raw: "Run the tests now.", want: "Run the tests now."},
		{name: "quotes and space trimmed", raw: "  \"Run the tests now\"\n", want: "Run the tests now"},
		{name: "curly quotes trimmed", raw: "“Open a ticket for it”", want: "Open a ticket for it"},
		{name: "markup trimmed", raw: "**Open a ticket for it**", want: "Open a ticket for it"},
		{name: "quote marker trimmed", raw: "> Open a ticket for it", want: "Open a ticket for it"},
		{name: "empty", raw: "   ", want: ""},
		{name: "only quotes", raw: `""`, want: ""},
		{name: "too many words", raw: "one two three four five six seven eight nine ten eleven twelve thirteen", want: ""},
		{name: "exactly max words", raw: "one two three four five six seven eight nine ten eleven twelve", want: "one two three four five six seven eight nine ten eleven twelve"},
		{name: "too many chars", raw: strings.Repeat("x", 201), want: ""},
		{name: "two sentences", raw: "Run the tests. Then deploy.", want: ""},
		{name: "two lines", raw: "Run the tests\nThen deploy", want: ""},
		{name: "a version number is one sentence", raw: "Bump it to v1.2 please", want: "Bump it to v1.2 please"},
		{name: "a user's question is kept", raw: "What's the actual upgrade command once testing looks good?", want: "What's the actual upgrade command once testing looks good?"},
		{name: "a user's yes-no question is kept", raw: "Can you add a rollback step?", want: "Can you add a rollback step?"},
		{name: "question to the user should I", raw: "Should I run the tests?", want: ""},
		{name: "question to the user would you like", raw: "Would you like me to run the tests?", want: ""},
		{name: "question to the user do you want", raw: "do you want a rollback plan?", want: ""},
		{name: "question to the user shall I", raw: "Shall I open the ticket?", want: ""},
		{name: "question to the user can I help", raw: "Can I help with anything else?", want: ""},
		{name: "question to the user is there anything", raw: "Is there anything else?", want: ""},
		{name: "question to the user anything else", raw: "Anything else?", want: ""},
		{name: "question to the user want me to", raw: "Want me to draft it?", want: ""},
		{name: "question to the user would it help", raw: "Would it help to see the logs?", want: ""},
		{name: "question to the user curly quote", raw: "“Would you like a summary?”", want: ""},
		{name: "a word that only starts like one is kept", raw: "Anything elsewhere to check?", want: "Anything elsewhere to check?"},
		{name: "a question then more text", raw: "What broke? Show me the log", want: ""},
		{name: "assistant voice let me", raw: "Let me run the tests", want: ""},
		{name: "assistant voice I'll", raw: "I'll run the tests", want: ""},
		{name: "assistant voice curly I’ll", raw: "I’ll run the tests", want: ""},
		{name: "assistant voice I will", raw: "I will run the tests", want: ""},
		{name: "assistant voice sure", raw: "Sure, running them", want: ""},
		{name: "surely is not sure", raw: "Surely that can wait", want: "Surely that can wait"},
		{name: "placeholder none", raw: "None", want: ""},
		{name: "placeholder n/a", raw: "N/A", want: ""},
		{name: "placeholder parenthesised", raw: "(no suggestion)", want: ""},
		{name: "placeholder tag", raw: "<no_suggestion>", want: ""},
		{name: "the user's last message", raw: "run the tests!", lastUser: "Run the tests", want: ""},
		{name: "the last unused suggestion", raw: "Open a ticket, for it", lastUnused: "open a ticket for it.", want: ""},
		{name: "a different unused suggestion", raw: "Open a ticket for it", lastUnused: "Run the tests", want: "Open a ticket for it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := filterSuggestion(tc.raw, 12, tc.lastUser, tc.lastUnused); got != tc.want {
				t.Errorf("filterSuggestion(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

// After 20 unused suggestions in a row the run asks only at every other
// park; a taken suggestion puts it back to every park.
func TestSuggestState_ThrottlesAfterTwentyUnusedAndResetsOnUse(t *testing.T) {
	st := &suggestState{}
	for i := 0; i < suggestionThrottleAfter; i++ {
		if st.throttled() {
			t.Fatalf("park %d throttled before %d unused suggestions", i, suggestionThrottleAfter)
		}
		st.onOperatorTurn(steer.Message{Text: "something else"}, "shown")
	}
	var asked []bool
	for i := 0; i < 4; i++ {
		asked = append(asked, !st.throttled())
	}
	if want := []bool{false, true, false, true}; !reflect.DeepEqual(asked, want) {
		t.Errorf("asked at the throttled parks = %v, want every other one %v", asked, want)
	}
	st.onOperatorTurn(steer.Message{Text: "shown", SuggestionUsed: true}, "shown")
	if st.throttled() || st.unused != 0 || st.lastUnused != "" {
		t.Errorf("after a used suggestion: unused = %d, lastUnused = %q; want the count reset", st.unused, st.lastUnused)
	}
}

// A park that showed nothing does not count toward the throttle, and the
// operator's skip_suggestion is kept for the next park only.
func TestSuggestState_CountsOnlyShownSuggestions(t *testing.T) {
	st := &suggestState{}
	st.onOperatorTurn(steer.Message{Text: "x", SkipSuggestion: true}, "")
	if st.unused != 0 || !st.skipNext {
		t.Errorf("unused = %d, skipNext = %v; want 0, true", st.unused, st.skipNext)
	}
	st.onOperatorTurn(steer.Message{Text: "y"}, "")
	if st.skipNext {
		t.Error("skip_suggestion outlived the turn after the one that set it")
	}
}

// suggestProvider answers every turn "ok" and every suggestion request with
// suggestion, or, when block is set, holds the suggestion call until its ctx
// ends. It records each request with the purpose on its ctx.
type suggestProvider struct {
	suggestion string
	block      bool

	mu       sync.Mutex
	reqs     []providers.Request
	purposes []string
	// suggestCtxEnded is closed when a held suggestion call's ctx ends.
	suggestStarted  chan struct{}
	suggestCtxEnded chan struct{}
}

func newSuggestProvider(suggestion string, block bool) *suggestProvider {
	return &suggestProvider{suggestion: suggestion, block: block,
		suggestStarted: make(chan struct{}, 8), suggestCtxEnded: make(chan struct{}, 8)}
}

func (p *suggestProvider) ID() string                                   { return "suggest-test" }
func (p *suggestProvider) Probe(context.Context) error                  { return nil }
func (p *suggestProvider) ListModels(context.Context) ([]string, error) { return nil, nil }
func (p *suggestProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}

func isSuggestionRequest(req providers.Request) bool {
	n := len(req.Messages)
	return n > 0 && len(req.Messages[n-1].Content) > 0 && strings.HasPrefix(req.Messages[n-1].Content[0].Text, "[Suggestion request")
}

func (p *suggestProvider) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	p.purposes = append(p.purposes, providers.CallPurpose(ctx))
	p.mu.Unlock()
	ch := make(chan providers.Event, 3)
	if !isSuggestionRequest(req) {
		ch <- providers.Event{Type: providers.EventText, Text: "ok"}
		ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{}}
		close(ch)
		return ch, nil
	}
	p.suggestStarted <- struct{}{}
	if p.block {
		go func() {
			defer close(ch)
			<-ctx.Done()
			p.suggestCtxEnded <- struct{}{}
			ch <- providers.NewStreamReadError(ctx, "stub", ctx.Err()).Event()
		}()
		return ch, nil
	}
	ch <- providers.Event{Type: providers.EventText, Text: p.suggestion}
	ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 7}}
	close(ch)
	return ch, nil
}

func (p *suggestProvider) requests() ([]providers.Request, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]providers.Request(nil), p.reqs...), append([]string(nil), p.purposes...)
}

// suggestRun is an interactive run whose events are recorded in order.
type suggestRun struct {
	prov   *suggestProvider
	q      chan steer.Message
	cancel context.CancelFunc
	done   chan struct{}

	mu     sync.Mutex
	events []providers.Event
	parked chan struct{}
	shown  chan string
}

func startSuggestRun(t *testing.T, prov *suggestProvider, extra func(*RunOptions)) *suggestRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &suggestRun{prov: prov, q: make(chan steer.Message, 4), cancel: cancel, done: make(chan struct{}),
		parked: make(chan struct{}, 8), shown: make(chan string, 8)}
	opts := RunOptions{
		Provider:    prov,
		Model:       "m",
		Tools:       []tools.Tool{noopTool{}},
		Dispatcher:  tools.NewDispatcher([]tools.Tool{noopTool{}}),
		Segments:    steerSegs(),
		SteerQueue:  r.q,
		Interactive: true,
		Suggestions: &config.Suggestions{Enabled: boolPtr(true)},
		OnEvent: func(ev providers.Event) {
			r.mu.Lock()
			r.events = append(r.events, ev)
			r.mu.Unlock()
			switch ev.Type {
			case providers.EventAwaitingInput:
				r.parked <- struct{}{}
			case providers.EventPromptSuggestion:
				r.shown <- ev.PromptSuggestion.Text
			}
		},
	}
	if extra != nil {
		extra(&opts)
	}
	go func() {
		defer close(r.done)
		_, _ = Run(ctx, opts)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.done:
		case <-time.After(3 * time.Second):
			t.Error("the run did not end after its cancel")
		}
	})
	return r
}

func (r *suggestRun) waitPark(t *testing.T) {
	t.Helper()
	select {
	case <-r.parked:
	case <-time.After(3 * time.Second):
		t.Fatal("the run did not park")
	}
}

func (r *suggestRun) eventTypes() []providers.EventType {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]providers.EventType, 0, len(r.events))
	for _, ev := range r.events {
		out = append(out, ev.Type)
	}
	return out
}

func boolPtr(b bool) *bool { return &b }

// The suggestion follows awaiting_input, comes from the next turn's request
// with one user message appended, a 256-token cap, the uncached-tail cache
// hint and the suggest purpose, and is never part of the conversation the
// next turn sends.
func TestRun_Suggestion_FollowsAwaitingInputFromTheNextTurnsRequest(t *testing.T) {
	prov := newSuggestProvider("Run the tests now", false)
	r := startSuggestRun(t, prov, nil)
	r.waitPark(t)
	select {
	case got := <-r.shown:
		if got != "Run the tests now" {
			t.Errorf("suggestion = %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no prompt_suggestion after the park")
	}
	types := r.eventTypes()
	if types[len(types)-1] != providers.EventPromptSuggestion || types[len(types)-2] != providers.EventAwaitingInput {
		t.Errorf("last events = %v, want awaiting_input then prompt_suggestion", types[max(0, len(types)-4):])
	}
	r.mu.Lock()
	ps := r.events[len(r.events)-1].PromptSuggestion
	r.mu.Unlock()
	if ps.SinceTurn != 0 {
		t.Errorf("since_turn = %d, want the park's turn 0", ps.SinceTurn)
	}

	r.q <- steer.Message{Text: "go on", SuggestionUsed: true}
	r.waitPark(t)

	reqs, purposes := prov.requests()
	if len(reqs) < 3 {
		t.Fatalf("requests = %d, want turn, suggestion, turn", len(reqs))
	}
	sug, next := reqs[1], reqs[2]
	if !isSuggestionRequest(sug) || isSuggestionRequest(next) {
		t.Fatalf("request order: want turn, suggestion, turn")
	}
	if purposes[1] != PurposeSuggest || purposes[0] != "" || purposes[2] != "" {
		t.Errorf("purposes = %q, want only the suggestion call tagged %q", purposes, PurposeSuggest)
	}
	if sug.MaxTokens != suggestionMaxTokens {
		t.Errorf("suggestion MaxTokens = %d, want %d", sug.MaxTokens, suggestionMaxTokens)
	}
	if !sug.PromptCache.UncachedTail || next.PromptCache.UncachedTail {
		t.Errorf("UncachedTail: suggestion %v, next turn %v; want only the suggestion", sug.PromptCache.UncachedTail, next.PromptCache.UncachedTail)
	}
	if !sug.NoThinking || next.NoThinking {
		t.Errorf("NoThinking: suggestion %v, next turn %v; want only the suggestion", sug.NoThinking, next.NoThinking)
	}
	if len(sug.Messages) != len(next.Messages) {
		t.Fatalf("suggestion has %d messages, next turn %d; want the same count (one appended each)", len(sug.Messages), len(next.Messages))
	}
	n := len(sug.Messages) - 1
	if !reflect.DeepEqual(sug.Messages[:n], next.Messages[:n]) || !reflect.DeepEqual(sug.System, next.System) ||
		!reflect.DeepEqual(sug.Tools, next.Tools) || sug.Model != next.Model || sug.ToolChoice != next.ToolChoice {
		t.Error("the suggestion request's prefix differs from the next turn's")
	}
	if !strings.Contains(sug.Messages[n].Content[0].Text, "2 to 12 words") {
		t.Errorf("instruction = %q, want max_words substituted", sug.Messages[n].Content[0].Text)
	}
	for _, m := range next.Messages {
		for _, c := range m.Content {
			if strings.Contains(c.Text, "[Suggestion request") || strings.Contains(c.Text, "Run the tests now") {
				t.Errorf("the next turn carries the suggestion exchange: %q", c.Text)
			}
		}
	}
}

// No suggestion call is made when the agent has none, the run is not
// interactive, the operator asked to skip it, or the owner is over a soft
// budget.
func TestRun_Suggestion_NotMadeWhenOffOrSkipped(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra func(*RunOptions)
		skip  bool // the operator's turn asks to skip the next park's
	}{
		{name: "no block", extra: func(o *RunOptions) { o.Suggestions = nil }},
		{name: "disabled", extra: func(o *RunOptions) { o.Suggestions = &config.Suggestions{Enabled: boolPtr(false)} }},
		{name: "held by a soft budget", extra: func(o *RunOptions) { o.SuggestionsHeld = func() bool { return true } }},
		{name: "budgets enforced with no hold check", extra: func(o *RunOptions) {
			o.BudgetGate = func() error { return nil }
			o.SuggestionsHeld = nil
		}},
		{name: "structured output", extra: func(o *RunOptions) {
			o.OutputFormat = &config.OutputFormat{Schema: map[string]any{"type": "object"}}
		}},
		{name: "skip_suggestion", skip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prov := newSuggestProvider("Run the tests now", false)
			r := startSuggestRun(t, prov, tc.extra)
			r.waitPark(t)
			if tc.skip {
				<-prov.suggestStarted // the first park's, before the operator asked to skip
				r.q <- steer.Message{Text: "go on", SkipSuggestion: true}
				r.waitPark(t)
			}
			// The turn after the park proves the park is over: a call it
			// started has reached the provider by then (stop waits for it).
			r.q <- steer.Message{Text: "and again"}
			r.waitPark(t)
			want := 0
			if tc.skip {
				// The first park's and the one after "and again"; never the
				// skipped one in between.
				want = 2
				select {
				case <-prov.suggestStarted:
				case <-time.After(3 * time.Second):
					t.Fatal("no suggestion call at the park after the skipped one")
				}
			}
			reqs, _ := prov.requests()
			calls := 0
			for _, rq := range reqs {
				if isSuggestionRequest(rq) {
					calls++
				}
			}
			if calls != want {
				t.Errorf("suggestion calls = %d, want %d", calls, want)
			}
		})
	}
}

// A non-interactive run never parks, so it never suggests.
func TestRun_Suggestion_NotMadeForANonInteractiveRun(t *testing.T) {
	prov := newSuggestProvider("Run the tests now", false)
	_, err := Run(context.Background(), RunOptions{
		Provider:    prov,
		Model:       "m",
		Segments:    steerSegs(),
		Suggestions: &config.Suggestions{Enabled: boolPtr(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	reqs, _ := prov.requests()
	for _, rq := range reqs {
		if isSuggestionRequest(rq) {
			t.Error("a non-interactive run made a suggestion call")
		}
	}
}

// The operator's turn arriving while the suggestion call is out cancels the
// call, and no suggestion event follows: the run goes on to its turn.
func TestRun_Suggestion_InputMidCallCancelsItAndNothingFollows(t *testing.T) {
	prov := newSuggestProvider("", true)
	r := startSuggestRun(t, prov, nil)
	r.waitPark(t)
	select {
	case <-prov.suggestStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("the suggestion call never started")
	}
	r.q <- steer.Message{Text: "go on"}
	select {
	case <-prov.suggestCtxEnded:
	case <-time.After(3 * time.Second):
		t.Fatal("the operator's turn did not cancel the suggestion call")
	}
	r.waitPark(t) // the turn ran; the next park starts another call
	for _, ty := range r.eventTypes() {
		if ty == providers.EventPromptSuggestion {
			t.Error("a prompt_suggestion was emitted for a cancelled call")
		}
	}
}

// A compaction while the call is out stops it, and the park does not start
// another: the conversation it predicted from is gone.
func TestRun_Suggestion_CompactionStopsTheCallForGood(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prov := newSuggestProvider("", true)
		r := startSuggestRun(t, prov, nil)
		r.waitPark(t)
		<-prov.suggestStarted
		r.q <- steer.Message{Kind: steer.KindCompact, Text: "summary"}
		select {
		case <-prov.suggestCtxEnded:
		case <-time.After(3 * time.Second):
			t.Fatal("the compaction did not stop the suggestion call")
		}
		select {
		case <-prov.suggestStarted:
			t.Error("the park started another suggestion call after the compaction")
		case <-time.After(200 * time.Millisecond):
		}
	})
}

// The call's timeout ends it: the park waits on with nothing shown.
func TestRun_Suggestion_TimeoutEndsTheCallSilently(t *testing.T) {
	prov := newSuggestProvider("", true)
	r := startSuggestRun(t, prov, func(o *RunOptions) { o.SuggestionTimeout = 20 * time.Millisecond })
	r.waitPark(t)
	select {
	case <-prov.suggestCtxEnded:
	case <-time.After(3 * time.Second):
		t.Fatal("the suggestion call outlived its timeout")
	}
	r.q <- steer.Message{Text: "go on"}
	r.waitPark(t)
	for _, ty := range r.eventTypes() {
		if ty == providers.EventPromptSuggestion {
			t.Error("a timed-out call showed a suggestion")
		}
	}
}

// A run at its hard token limit parks after its turn and makes no suggestion
// call: the gate a turn's call asks refuses the side call too. The gate lets
// the first turn through (it is asked at the top of the iteration) and
// refuses from then on, as a turn that crossed the limit would leave it.
func TestRun_Suggestion_NotMadeAtTheHardBudget(t *testing.T) {
	prov := newSuggestProvider("Run the tests now", false)
	var asked atomic.Int32
	r := startSuggestRun(t, prov, func(o *RunOptions) {
		o.SuggestionsHeld = func() bool { return false } // the soft hold alone would allow it
		o.BudgetGate = func() error {
			if asked.Add(1) > 1 {
				return errors.New("token limit reached")
			}
			return nil
		}
	})
	r.waitPark(t)
	// Ending the run ends the park, which waits for a call it started: any
	// call has reached the provider once the run is done.
	r.cancel()
	select {
	case <-r.done:
	case <-time.After(3 * time.Second):
		t.Fatal("the run did not end after its cancel")
	}
	reqs, purposes := prov.requests()
	for i, rq := range reqs {
		if isSuggestionRequest(rq) || purposes[i] == PurposeSuggest {
			t.Error("a run at its hard budget made a suggestion call")
		}
	}
	if asked.Load() < 2 {
		t.Errorf("the budget gate was asked %d times; want it asked at the park too", asked.Load())
	}
}
