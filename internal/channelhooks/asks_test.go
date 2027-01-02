package channelhooks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/codehook"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// fakeRuns opens real run rows (an ask is filed under one) and records what
// happens to them.
type fakeRuns struct {
	st       store.Store
	mu       sync.Mutex
	opened   []string
	agents   []string
	finished map[string]string
	events   map[string][]providers.Event
}

func (r *fakeRuns) Open(ctx context.Context, tenant, agent, runID string) (context.Context, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if runID == "" {
		sess, err := r.st.CreateSession(ctx, tenant, agent, "_system")
		if err != nil {
			return nil, "", err
		}
		run, err := r.st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: agent, UserID: "_system", TenantID: tenant})
		if err != nil {
			return nil, "", err
		}
		runID = run.ID
		r.opened = append(r.opened, runID)
		r.agents = append(r.agents, agent)
	}
	id := runID
	rctx := tools.WithRunIdentity(tools.WithRunID(ctx, id), tools.RunIdentityValue{TenantID: tenant, UserID: "_system", AgentID: agent})
	rctx = tools.WithEventEmitter(rctx, func(ev providers.Event) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.events[id] = append(r.events[id], ev)
	})
	return rctx, runID, nil
}

func (r *fakeRuns) Finish(runID string, _ store.RunStatus, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finished[runID] = reason
}

func (r *fakeRuns) snapshot() (opened []string, finished map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f := map[string]string{}
	for k, v := range r.finished {
		f[k] = v
	}
	return append([]string(nil), r.opened...), f
}

// askFixture is a fixture whose worker can ask a person: the real
// Interruption tool, over the same store and bus.
func askFixture(t *testing.T, timeout time.Duration) (*fixture, *fakeRuns, *channels.Bus) {
	f := newFixture(t)
	bus := f.writer.Bus
	runs := &fakeRuns{st: f.st, finished: map[string]string{}, events: map[string][]providers.Event{}}
	it := &builtin.Interruption{Store: f.st, Bus: bus, DefaultTimeout: timeout, ResolvePollInterval: 10 * time.Millisecond}
	f.w.cfg.Interruption = it
	f.w.cfg.Runs = runs
	// A code body asks through the same tool, as the server wires it.
	disp := hooks.NewDispatcher(nil, nil)
	disp.SetCodeRunner(codehook.New(it, nil))
	f.w.cfg.Dispatcher = disp
	return f, runs, bus
}

// pendingAsk waits for the one pending ask of a run to appear.
func pendingAsk(t *testing.T, st store.Store, runs *fakeRuns) store.InterruptRow {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		opened, _ := runs.snapshot()
		for _, id := range opened {
			if rows, _ := st.InterruptListByRun(context.Background(), id, store.InterruptStatusPending); len(rows) > 0 {
				return rows[0]
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no ask became pending")
	return store.InterruptRow{}
}

func resolveAsk(t *testing.T, st store.Store, bus *channels.Bus, row store.InterruptRow, a string) {
	t.Helper()
	if err := st.InterruptResolve(context.Background(), row.InterruptID, a, store.InterruptResolvedByAPI, nil); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	bus.Notify("intr:" + row.InterruptID)
}

// runAsync runs one claim round in the background and returns a wait func.
func runAsync(f *fixture) func() {
	done := make(chan struct{})
	go func() { f.w.claim(context.Background()); f.w.wg.Wait(); close(done) }()
	return func() {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			f.t.Fatal("the worker did not finish")
		}
	}
}

// A hold is put to a person, as a pending ask under a `hook:<name>` run the
// hook's first ask opens — no run exists for a message nobody had to be asked
// about. The answer decides, and the run ends when the message is decided.
func TestWorker_AHoldAsksAPersonUnderAHookRun(t *testing.T) {
	for _, tc := range []struct {
		answer    string
		delivered int
	}{{"release", 1}, {"drop", 0}} {
		t.Run(tc.answer, func(t *testing.T) {
			f, runs, bus := askFixture(t, 5*time.Second)
			hold, _ := answer(t, `{"decision":"hold","reason":"needs a look"}`)
			f.setDef("", "inbox", Def{Hooks: chain(webhookEntry("gate", hold.URL))})
			f.publish("inbox", "", store.MemoryScopeGlobal, `{"n":1}`, nil)
			wait := runAsync(f)
			row := pendingAsk(t, f.st, runs)
			if row.UserID != "_system" || !strings.Contains(row.Question, "gate") || !strings.Contains(row.ContextData, `"n":1`) {
				t.Fatalf("the ask = %+v", row)
			}
			resolveAsk(t, f.st, bus, row, tc.answer)
			wait()
			if got := len(f.peek("inbox", "", store.MemoryScopeGlobal)); got != tc.delivered {
				t.Fatalf("delivered %d, want %d", got, tc.delivered)
			}
			opened, finished := runs.snapshot()
			if len(opened) != 1 || runs.agents[0] != "hook:gate" || finished[opened[0]] == "" {
				t.Fatalf("runs opened %v (%v), finished %v", opened, runs.agents, finished)
			}
		})
	}
}

// A message nobody had to be asked about opens no run.
func TestWorker_NoRunUnlessAHookAsks(t *testing.T) {
	f, runs, _ := askFixture(t, time.Second)
	rel, _ := answer(t, ``)
	f.setDef("", "inbox", Def{Hooks: chain(webhookEntry("screen", rel.URL))})
	f.publish("inbox", "", store.MemoryScopeGlobal, `{}`, nil)
	f.drain()
	if opened, _ := runs.snapshot(); len(opened) != 0 {
		t.Fatalf("opened %v for a message no hook asked about", opened)
	}
}

// A hold nobody answers in time drops the message: a hold means a person must
// approve.
func TestWorker_AnUnansweredHoldDrops(t *testing.T) {
	f, _, _ := askFixture(t, 50*time.Millisecond)
	hold, _ := answer(t, `{"decision":"hold"}`)
	f.setDef("", "inbox", Def{Hooks: chain(webhookEntry("gate", hold.URL))})
	f.publish("inbox", "", store.MemoryScopeGlobal, `{}`, nil)
	runAsync(f)()
	if got := len(f.peek("inbox", "", store.MemoryScopeGlobal)); got != 0 {
		t.Fatalf("delivered %d past an unanswered hold", got)
	}
	if f.w.Stats().Decisions["drop"] != 1 {
		t.Fatalf("stats = %+v", f.w.Stats())
	}
}

// An ask left pending by a worker that died is cancelled when the message is
// claimed again, and the person is asked afresh; the new answer decides.
func TestWorker_RestartMidAskCancelsAndReasks(t *testing.T) {
	f, runs, bus := askFixture(t, 5*time.Second)
	hold, _ := answer(t, `{"decision":"hold"}`)
	f.setDef("", "inbox", Def{Hooks: chain(webhookEntry("gate", hold.URL))})
	res := f.publish("inbox", "", store.MemoryScopeGlobal, `{}`, nil)

	// What a dead worker leaves: its lease (now expired), the message's run,
	// and a pending ask nobody will wait for.
	ctx := context.Background()
	_, deadRun, err := runs.Open(ctx, "", "hook:gate", "")
	if err != nil {
		t.Fatal(err)
	}
	stale := store.InterruptRow{InterruptID: store.MintInterruptID(time.Now()), RunID: deadRun, Kind: store.InterruptKindQuestion,
		Status: store.InterruptStatusPending, Question: "old", CreatedAt: time.Now(), UserID: "_system"}
	if _, err := f.st.InterruptCreate(ctx, stale); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	items, _ := f.st.ChannelHookClaim(ctx, "dead", now, now.Add(time.Millisecond), 1, store.ChannelHookShare{})
	if len(items) != 1 {
		t.Fatal("setup claim")
	}
	key := keyOf(res.Message)
	key.TenantID = items[0].Message.TenantID
	if ok, err := f.st.ChannelHookSaveProgress(ctx, key, items[0].Lease, store.ChannelHookProgress{RunID: deadRun}, now.Add(time.Millisecond)); err != nil || !ok {
		t.Fatalf("setup progress: %v %v", ok, err)
	}
	time.Sleep(5 * time.Millisecond)

	wait := runAsync(f)
	var fresh store.InterruptRow
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rows, _ := f.st.InterruptListByRun(ctx, deadRun, store.InterruptStatusPending)
		if len(rows) == 1 && rows[0].InterruptID != stale.InterruptID {
			fresh = rows[0]
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if fresh.InterruptID == "" {
		t.Fatal("no fresh ask under the message's run")
	}
	if old, _ := f.st.InterruptGet(ctx, stale.InterruptID); old.Status != store.InterruptStatusCancelled || old.ResolvedBy != store.InterruptResolvedByHookRestart {
		t.Fatalf("the stale ask is %s by %s", old.Status, old.ResolvedBy)
	}
	resolveAsk(t, f.st, bus, fresh, "release")
	wait()
	if got := len(f.peek("inbox", "", store.MemoryScopeGlobal)); got != 1 {
		t.Fatalf("delivered %d", got)
	}
	if opened, _ := runs.snapshot(); len(opened) != 1 {
		t.Fatalf("a new run was opened (%v) instead of the message's own", opened)
	}
}

// The hook run's transcript records the decisions made on the message.
func TestWorker_TheHookRunRecordsTheDecisions(t *testing.T) {
	f, runs, bus := askFixture(t, 5*time.Second)
	hold, _ := answer(t, `{"decision":"hold"}`)
	f.setDef("", "inbox", Def{Hooks: chain(webhookEntry("gate", hold.URL))})
	f.publish("inbox", "", store.MemoryScopeGlobal, `{}`, nil)
	wait := runAsync(f)
	resolveAsk(t, f.st, bus, pendingAsk(t, f.st, runs), "release")
	wait()
	opened, _ := runs.snapshot()
	runs.mu.Lock()
	evs := runs.events[opened[0]]
	runs.mu.Unlock()
	var released bool
	for _, ev := range evs {
		if ev.Type == providers.EventHookDecision && ev.HookDecision.Decision == "release" && ev.HookDecision.MessageID != "" {
			released = true
		}
	}
	if !released {
		t.Fatalf("the hook run's transcript has no release decision: %+v", evs)
	}
}

// A person's time does not starve the worker: a message waiting on an answer
// gives up its slot, and the next message is decided meanwhile.
func TestWorker_BlockedAskDoesNotStarveTheSemaphore(t *testing.T) {
	f, runs, bus := askFixture(t, 5*time.Second)
	f.w = New(Config{Store: f.st, Dispatcher: f.w.cfg.Dispatcher, Writer: f.writer, Bus: f.writer.Bus, Owner: "w1",
		Lookup: f.w.cfg.Lookup, Defs: f.w.cfg.Defs, Interruption: f.w.cfg.Interruption, Runs: runs, Concurrency: 1, PerChannel: 1})
	hold, _ := answer(t, `{"decision":"hold"}`)
	rel, _ := answer(t, ``)
	f.setDef("", "held", Def{Hooks: chain(webhookEntry("gate", hold.URL))})
	f.setDef("", "open", Def{Hooks: chain(webhookEntry("screen", rel.URL))})
	f.publish("held", "", store.MemoryScopeGlobal, `{}`, nil)
	wait := runAsync(f)
	row := pendingAsk(t, f.st, runs)
	f.publish("open", "", store.MemoryScopeGlobal, `{}`, nil)
	f.w.claim(context.Background())
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(f.peek("open", "", store.MemoryScopeGlobal)) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if len(f.peek("open", "", store.MemoryScopeGlobal)) != 1 {
		t.Fatal("the second message waited behind the first one's person")
	}
	resolveAsk(t, f.st, bus, row, "release")
	wait()
}

// A code body's own ask goes through the message's session: filed under the
// hook run, answered, and the body decides on the answer.
func TestWorker_ACodeHooksAskIsFiledUnderTheHookRun(t *testing.T) {
	f, runs, bus := askFixture(t, 5*time.Second)
	f.hdefs["|review"] = hooks.Def{Event: hooks.PhaseChannelPublish, Body: hooks.DefBody{Kind: hooks.BodyKindCode,
		Code: `function hook(ev){ var a = Interruption.ask({question: "ship " + ev.message_id + "?", options: ["yes","no"]}); return a === "yes" ? {} : {decision: "drop"}; }`}}
	f.setDef("", "inbox", Def{Hooks: chain(hooks.Entry{Ref: "review"})})
	f.publish("inbox", "", store.MemoryScopeGlobal, `{}`, nil)
	wait := runAsync(f)
	row := pendingAsk(t, f.st, runs)
	resolveAsk(t, f.st, bus, row, "yes")
	wait()
	if got := len(f.peek("inbox", "", store.MemoryScopeGlobal)); got != 1 {
		t.Fatalf("delivered %d", got)
	}
	if opened, _ := runs.snapshot(); len(opened) != 1 || runs.agents[0] != "hook:review" {
		t.Fatalf("runs %v (%v)", opened, runs.agents)
	}
}

// countingTool answers every ask with the same answer and counts the asks.
type countingTool struct {
	answer string
	calls  int
	input  json.RawMessage // the last ask
}

func (c *countingTool) Name() string                 { return "Interruption" }
func (c *countingTool) Description() string          { return "" }
func (c *countingTool) InputSchema() json.RawMessage { return json.RawMessage(`{}`) }
func (c *countingTool) Execute(_ context.Context, input json.RawMessage) (tools.Result, error) {
	c.calls++
	c.input = input
	return tools.Result{Text: `{"interrupt_id":"int_x","answer":"` + c.answer + `"}`}, nil
}

// A hold's answer is kept before it is acted on, and a worker that picks the
// message up again replays it rather than asking the person twice — even for
// a message with a TTL, whose ask carries a timeout that is different by the
// time the second worker gets there, and on a store that returns the journal
// and the body as other text for the same JSON (Postgres keeps both as JSONB).
func TestWorker_AnAnsweredHoldIsNotAskedAgain(t *testing.T) {
	long := strings.Repeat("x", maxHoldContextBody)
	for _, c := range []struct {
		name      string
		rewritten string // the body an earlier hook left, "" for the message's own
		readBack  string // that body as JSONB returns it
		asksAgain bool
	}{
		{name: "the message's own body"},
		{name: "a rewritten body comes back in another key order", rewritten: `{"bb":1,"a":2}`, readBack: `{"a": 2, "bb": 1}`},
		{name: "a rewritten body's numbers come back written out", rewritten: `{"n":[1.5e3,1.50e1,2E-3,-0,1.50]}`, readBack: `{"n": [1500, 15.0, 0.002, 0, 1.50]}`},
		{name: "a body too long to show comes back a different length", rewritten: `{"bb":1,"a":"` + long + `"}`, readBack: `{"a": "` + long + `", "bb": 1}`},
		{name: "a repeated key is shown, and does not come back", rewritten: `{"a":1,"a":2}`, readBack: `{"a": 2}`},
		{name: "large integers that differ are different bodies", rewritten: `{"n":9007199254740993}`, readBack: `{"n": 9007199254740992}`, asksAgain: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, runs, _ := askFixture(t, time.Second)
			f.w.cfg.Runs = runs
			f.setDef("", "inbox", Def{Hooks: chain(webhookEntry("gate", "https://unused.example"))})
			f.publish("inbox", "", store.MemoryScopeGlobal, `{"n":1}`, func(r *channels.WriteRequest) { r.ExpiresAt = time.Now().Add(time.Hour) })
			// hold claims the message as another worker would and asks about it.
			hold := func(owner string, now time.Time, rewritten, answer string) (string, int) {
				t.Helper()
				items, err := f.st.ChannelHookClaim(context.Background(), owner, now, now.Add(time.Minute), 1, store.ChannelHookShare{})
				if err != nil || len(items) != 1 {
					t.Fatalf("claim: %d items, %v", len(items), err)
				}
				person := &countingTool{answer: answer}
				f.w.cfg.Interruption = person
				j := &job{w: f.w, msg: items[0].Message, key: keyOf(items[0].Message), lease: items[0].Lease, progress: items[0].Progress, slot: f.w.slots.begin(items[0].Message)}
				j.loadJournal()
				body, saved := j.body(), j.progress.Body // as this store returned it
				if rewritten != "" {
					body, saved = json.RawMessage(rewritten), json.RawMessage(rewritten)
				}
				got, err := j.askHold(context.Background(), 0, "gate", "channel:inbox/gate", "why", body, saved)
				if err != nil {
					t.Fatalf("%s: %v", owner, err)
				}
				if person.calls > 0 && len(body) <= maxHoldContextBody {
					// The person decides about the body that will be delivered.
					var shown holdAsk
					var c struct{ Body json.RawMessage }
					var want bytes.Buffer
					if json.Unmarshal(person.input, &shown) != nil || json.Unmarshal([]byte(shown.Context), &c) != nil || json.Compact(&want, body) != nil || string(c.Body) != want.String() {
						t.Fatalf("%s was shown %s, want the body %s", owner, person.input, body)
					}
				}
				return got, person.calls
			}
			if got, calls := hold("w1", time.Now(), c.rewritten, "release"); got != "release" || calls != 1 {
				t.Fatalf("first ask: %q (%d calls)", got, calls)
			}
			time.Sleep(10 * time.Millisecond) // the second ask's time left differs
			want, wantCalls := "release", 0
			if c.asksAgain {
				want, wantCalls = "drop", 1
			}
			if got, calls := hold("w2", time.Now().Add(2*time.Minute), c.readBack, "drop"); got != want || calls != wantCalls {
				t.Fatalf("second worker: %q (%d calls), want %q (%d)", got, calls, want, wantCalls)
			}
			// A third worker, with the body as this store itself returns it.
			if got, calls := hold("w3", time.Now().Add(4*time.Minute), "", "drop"); got != want || calls != 0 {
				t.Fatalf("third worker: %q (%d calls), want %q (0)", got, calls, want)
			}
		})
	}
}

// An answer journaled before the question carried its body in one form is
// still replayed after an upgrade: the recorded question holds the body as the
// older build wrote it.
func TestAskedHold_MatchesAnswersJournaledByAnOlderBuild(t *testing.T) {
	long := `{"bb": 1, "a": "` + strings.Repeat("x", maxHoldContextBody) + `"}`
	older := func(context string) json.RawMessage {
		b, _ := json.Marshal(holdAsk{Op: "ask", Question: "Hook g is holding a message on channel inbox. Deliver it?", Options: []string{holdRelease, holdDrop}, Context: context})
		return b
	}
	j := &job{msg: store.ChannelMessage{Channel: "inbox", ID: "m1"}}
	for _, c := range []struct {
		name, context, body string
		want                bool
	}{
		{"a body in its own key order", `{"body":{"bb":1,"a":2},"channel":"inbox","hook":"g","message_id":"m1"}`, `{"a": 2, "bb": 1}`, true},
		{"the stored length of a long body", fmt.Sprintf(`{"body_bytes":%d,"channel":"inbox","hook":"g","message_id":"m1"}`, len(long)), long, true},
		{"another body", `{"body":{"bb":1,"a":3},"channel":"inbox","hook":"g","message_id":"m1"}`, `{"a": 2, "bb": 1}`, false},
		{"another message", `{"body":{"bb":1,"a":2},"channel":"inbox","hook":"g","message_id":"m2"}`, `{"a": 2, "bb": 1}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := j.askedHold(older(c.context), "g", "", json.RawMessage(c.body)); got != c.want {
				t.Fatalf("matches = %v, want %v", got, c.want)
			}
		})
	}
}

// A worker whose lease passed to another while a person was answering must
// not act on the answer: the new owner decides the message. Before, the lost
// lease surfaced as a failed hook, fail-open let the chain go on, and the
// message was delivered past the person's "no".
func TestWorker_ALostLeaseSettlesNothing(t *testing.T) {
	f, runs, bus := askFixture(t, 5*time.Second)
	f.hdefs["|review"] = hooks.Def{Event: hooks.PhaseChannelPublish, Body: hooks.DefBody{Kind: hooks.BodyKindCode,
		Code: `function hook(ev){ var a = Interruption.ask({question: "ship?", options: ["yes","no"]}); return a === "yes" ? {} : {decision: "drop"}; }`}}
	f.setDef("", "inbox", Def{Hooks: chain(hooks.Entry{Ref: "review"})})
	f.publish("inbox", "", store.MemoryScopeGlobal, `{}`, nil)
	wait := runAsync(f)
	row := pendingAsk(t, f.st, runs)
	// Another worker takes the message over (as after a lease that lapsed).
	later := time.Now().Add(time.Hour)
	if w, _ := f.st.ChannelHookClaim(context.Background(), "w2", later, later.Add(time.Hour), 1, store.ChannelHookShare{}); len(w) != 1 {
		t.Fatal("w2 did not take the lease")
	}
	resolveAsk(t, f.st, bus, row, "no")
	wait()
	if got := len(f.peek("inbox", "", store.MemoryScopeGlobal)); got != 0 {
		t.Fatalf("delivered %d past the person's no", got)
	}
	items, _ := f.st.ChannelHookClaim(context.Background(), "w3", later.Add(2*time.Hour), later.Add(3*time.Hour), 1, store.ChannelHookShare{})
	if len(items) != 1 {
		t.Fatal("the message is no longer waiting for its new owner")
	}
	if _, finished := runs.snapshot(); len(finished) != 0 {
		t.Fatalf("the old worker ended the hook run the new owner uses: %v", finished)
	}
}

// A worker that lost its lease stops deciding: a hook whose answer could not
// be kept fails, and even a fail-open one must not let the chain run on — the
// hooks after it are the new owner's to call, not the old worker's too.
func TestWorker_ALostLeaseRunsNoFurtherHook(t *testing.T) {
	f, runs, bus := askFixture(t, 5*time.Second)
	f.hdefs["|review"] = hooks.Def{Event: hooks.PhaseChannelPublish, FailMode: hooks.FailOpen, Body: hooks.DefBody{Kind: hooks.BodyKindCode,
		Code: `function hook(ev){ Interruption.ask({question: "ship?", options: ["yes","no"]}); return {}; }`}}
	after, calls := answer(t, ``)
	f.setDef("", "inbox", Def{Hooks: chain(hooks.Entry{Ref: "review"}, webhookEntry("after", after.URL))})
	f.publish("inbox", "", store.MemoryScopeGlobal, `{}`, nil)
	wait := runAsync(f)
	row := pendingAsk(t, f.st, runs)
	later := time.Now().Add(time.Hour)
	if w, _ := f.st.ChannelHookClaim(context.Background(), "w2", later, later.Add(time.Hour), 1, store.ChannelHookShare{}); len(w) != 1 {
		t.Fatal("w2 did not take the lease")
	}
	resolveAsk(t, f.st, bus, row, "yes")
	wait()
	if n := calls.Load(); n != 0 {
		t.Fatalf("the old worker called the next hook %d time(s) after losing the lease", n)
	}
}

// A body that puts the time or a random number in its question replays that
// question after a restart: the seed comes from the hook, not from the ids a
// fresh resolution mints, and the clock from the message's journal. Before,
// the second worker's body asked a different question, the replay reported a
// divergence, and the person's earlier answer was lost with the hook failing.
func TestWorker_AReplayAfterARestartIsDeterministic(t *testing.T) {
	f, runs, bus := askFixture(t, 5*time.Second)
	f.hdefs["|review"] = hooks.Def{Event: hooks.PhaseChannelPublish, FailMode: hooks.FailClosed, Body: hooks.DefBody{Kind: hooks.BodyKindCode,
		Code: `function hook(ev){
		  var a = Interruption.ask({question: "first " + Date.now() + " " + Math.random(), options: ["yes","no"]});
		  var b = Interruption.ask({question: "second", options: ["yes","no"]});
		  return a === "yes" && b === "yes" ? {} : {decision: "drop"};
		}`}}
	f.setDef("", "inbox", Def{Hooks: chain(hooks.Entry{Ref: "review"})})
	f.publish("inbox", "", store.MemoryScopeGlobal, `{}`, nil)

	// The first worker gets the first answer, then stops while the second
	// question is pending.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.w.claim(ctx); f.w.wg.Wait(); close(done) }()
	first := pendingAsk(t, f.st, runs)
	resolveAsk(t, f.st, bus, first, "yes")
	deadline := time.Now().Add(5 * time.Second)
	var stale string // the first worker's second question, left pending
	for time.Now().Before(deadline) {
		if rows, _ := f.st.InterruptListByRun(context.Background(), first.RunID, store.InterruptStatusPending); len(rows) == 1 && rows[0].InterruptID != first.InterruptID {
			stale = rows[0].InterruptID
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done

	// A fresh worker takes the message over once the lease has run out.
	w2 := New(f.w.cfg)
	w2.cfg.Owner = "w2"
	w2.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	wait := make(chan struct{})
	go func() { w2.claim(context.Background()); w2.wg.Wait(); close(wait) }()
	var second store.InterruptRow
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && second.InterruptID == "" {
		rows, _ := f.st.InterruptListByRun(context.Background(), first.RunID, store.InterruptStatusPending)
		for _, r := range rows {
			// The fresh worker asks the second question anew. The first
			// worker's row is cancelled when that worker stops, but the
			// write can land after this read; answering it then fails
			// with "already resolved, timed out, or cancelled".
			if r.Question == "second" && r.InterruptID != stale {
				second = r
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if second.InterruptID == "" {
		t.Fatal("the fresh worker did not get to the second question — the first did not replay")
	}
	resolveAsk(t, f.st, bus, second, "yes")
	<-wait
	if got := len(f.peek("inbox", "", store.MemoryScopeGlobal)); got != 1 {
		t.Fatalf("delivered %d", got)
	}
}
