package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/contextplugin"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// evictProvider is fakeProvider with settable capabilities and id.
type evictProvider struct {
	*fakeProvider
	id   string
	caps providers.Capabilities
}

func (p evictProvider) ID() string                           { return p.id }
func (p evictProvider) Capabilities() providers.Capabilities { return p.caps }

// funcTool runs a function as a tool.
type funcTool struct {
	name string
	run  func(ctx context.Context, input json.RawMessage) string
}

func (f funcTool) Name() string               { return f.name }
func (funcTool) Description() string          { return "" }
func (funcTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (f funcTool) Execute(ctx context.Context, in json.RawMessage) (tools.Result, error) {
	return tools.Result{Text: f.run(ctx, in)}, nil
}

func callTurn(u *providers.Usage, uses ...providers.ToolUse) []providers.Event {
	var evs []providers.Event
	for _, tu := range uses {
		evs = append(evs, providers.Event{Type: providers.EventToolCall, ToolUse: &tu})
	}
	return append(evs, providers.Event{Type: providers.EventDone, StopReason: "tool_use", Usage: u})
}

func answerTurn(text string) []providers.Event {
	return []providers.Event{{Type: providers.EventText, Text: text}, {Type: providers.EventDone, StopReason: "end_turn", Usage: usage(10, 1)}}
}

func use(id, name, input string) providers.ToolUse {
	return providers.ToolUse{ID: id, Name: name, Input: json.RawMessage(input)}
}

func evictGrant(apply string) *config.Context {
	c := &config.Context{Evict: &config.ContextEvict{}}
	if apply != "" {
		c.Evict.Apply = &apply
	}
	return c
}

// resultText is the text of the last tool_result for id in msgs, and whether
// there is one.
func resultText(msgs []providers.Message, id string) (string, bool) {
	for i := len(msgs) - 1; i >= 0; i-- {
		for _, c := range msgs[i].Content {
			if c.Type == "tool_result" && c.ToolUseID == id {
				return c.Text, true
			}
		}
	}
	return "", false
}

func evictPhases(evs []providers.Event) string {
	var out []string
	for _, ev := range evs {
		if ev.Type == providers.EventContextEvict {
			out = append(out, ev.ContextEvict.Phase+":"+strings.Join(ev.ContextEvict.ToolUseIDs, "+"))
		}
	}
	return strings.Join(out, " ")
}

func toolRound(id, name, input, result string) []providers.Message {
	return []providers.Message{
		{Role: "assistant", Content: []providers.ContentBlock{{Type: "tool_use", ToolUseID: id, ToolName: name, ToolInput: json.RawMessage(input)}}},
		{Role: "user", Content: []providers.ContentBlock{{Type: "tool_result", ToolUseID: id, ToolName: name, Text: result}}},
	}
}

func TestEvictHandle_IsShortAndStable(t *testing.T) {
	h := EvictHandle("toolu_1")
	if h != EvictHandle("toolu_1") || len(h) != 9 || h[0] != 'r' || h == EvictHandle("toolu_2") {
		t.Errorf("handles %q, %q", h, EvictHandle("toolu_2"))
	}
}

// Two ids whose short handles collide both get longer ones, whichever comes
// first, and the short one names neither.
func TestEvictHandles_CollisionLengthensBoth(t *testing.T) {
	seen := map[string]string{}
	var a, b string
	for i := 0; b == ""; i++ {
		id := fmt.Sprintf("id-%d", i)
		if first, ok := seen[EvictHandle(id)]; ok {
			a, b = first, id
		}
		seen[EvictHandle(id)] = id
	}
	ab := evictHandles([]toolResultRef{{id: a}, {id: b}, {id: "other"}})
	ba := evictHandles([]toolResultRef{{id: b}, {id: a}})
	if ab[0] == ab[1] || len(ab[0]) <= 9 || len(ab[1]) <= 9 || ab[2] != EvictHandle("other") {
		t.Errorf("handles = %v", ab)
	}
	if ab[0] != ba[1] || ab[1] != ba[0] {
		t.Errorf("handles depend on order: %v vs %v", ab, ba)
	}
}

func TestEvictStub_NamesTheCallAndTheReason(t *testing.T) {
	in := json.RawMessage(`{"filter": "a<b", "op": "query_documents"}`)
	want := `[tool result evicted from context: Document {"op":"query_documents","filter":"a<b"}. Reason: already used. Call the tool again if you need this content.]`
	if got := EvictStub("Document", in, " already\tused. "); got != want {
		t.Errorf("stub = %q\nwant   %q", got, want)
	}
	if got, want := EvictStub("Read", nil, ""), "[tool result evicted from context: Read. Call the tool again if you need this content.]"; got != want {
		t.Errorf("stub with nothing to add = %q, want %q", got, want)
	}
	// The stored copy of a call has its keys sorted and <, >, & escaped.
	stored, _ := json.Marshal(map[string]any{"filter": "a<b", "op": "query_documents"})
	if EvictStub("Document", in, "r") != EvictStub("Document", stored, "r") {
		t.Error("the stub built from the stored copy of the call differs from the live one")
	}
}

// A summary is bounded, stays valid text, and never ends in part of a word: a
// secret cut in half matches no redaction rule.
func TestEvictStub_CutsBeforeAPartialWord(t *testing.T) {
	const secret = "sk-0123456789abcdefghijklmnopqrstuvwxyz"
	in, _ := json.Marshal(map[string]string{"a": strings.Repeat("щ", 90), "token": secret})
	sum := evictInputSummary(in)
	if n := utf8.RuneCountInString(sum); n > evictInputMaxChars || !utf8.ValidString(sum) {
		t.Errorf("summary has %d characters, valid=%v", n, utf8.ValidString(sum))
	}
	if strings.Contains(sum, secret[:4]) {
		t.Errorf("summary holds part of the secret: %q", sum)
	}
	reason := evictReason(strings.Repeat("word ", 37) + secret)
	if utf8.RuneCountInString(reason) > evictReasonMaxChars || strings.Contains(reason, secret[:4]) {
		t.Errorf("reason = %q", reason)
	}
	if evictReason(reason) != reason {
		t.Error("bounding a bounded reason changed it, so a replay would write another stub")
	}
}

func TestEvictionsDue_EachBranch(t *testing.T) {
	// A hosted provider with a warm cache and an eviction that does not pay.
	warm := evictTiming{cached: true, called: true, idle: time.Minute, lifetime: promptCacheLifetime, saved: 100, tail: 10000}
	with := func(f func(*evictTiming)) evictTiming { x := warm; f(&x); return x }
	for _, tc := range []struct {
		name string
		in   evictTiming
		want bool
	}{
		{"warm cache, too small", warm, false},
		{"when now", with(func(x *evictTiming) { x.now = true }), true},
		{"apply now", with(func(x *evictTiming) { x.apply = config.ContextEvictApplyNow }), true},
		{"local provider", with(func(x *evictTiming) { x.local = true }), true},
		{"no cache", with(func(x *evictTiming) { x.cached = false }), true},
		{"local, deferred asked for", with(func(x *evictTiming) { x.local = true; x.apply = config.ContextEvictApplyDeferred }), false},
		{"no cache, deferred asked for", with(func(x *evictTiming) { x.cached = false; x.apply = config.ContextEvictApplyDeferred }), false},
		{"window full", with(func(x *evictTiming) { x.pressure = true }), true},
		{"window full, deferred asked for", with(func(x *evictTiming) { x.pressure = true; x.apply = config.ContextEvictApplyDeferred }), true},
		{"history rewritten", with(func(x *evictTiming) { x.rewritten = true }), true},
		{"cache expired", with(func(x *evictTiming) { x.idle = promptCacheLifetime + time.Second }), true},
		{"cache just alive", with(func(x *evictTiming) { x.idle = promptCacheLifetime }), false},
		{"provider never called", with(func(x *evictTiming) { x.called = false }), true},
		{"pays for itself", with(func(x *evictTiming) { x.saved, x.tail = 1160, 2000 }), true}, // 2320 > 2300
		{"just does not pay", with(func(x *evictTiming) { x.saved, x.tail = 1140, 2000 }), false},
	} {
		if got := evictionsDue(tc.in); got != tc.want {
			t.Errorf("%s: due = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestContextEvictor_ItemsLargestFirstWithCallsAgo(t *testing.T) {
	msgs := []providers.Message{userMsg("task")}
	msgs = append(msgs, toolRound("t1", "Read", `{"path":"/a"}`, strings.Repeat("a", 50))...)
	msgs = append(msgs, toolRound("t2", "Grep", `{}`, strings.Repeat("b", 500))...)
	msgs = append(msgs, toolRound("t3", "Read", `{"path":"/c"}`, strings.Repeat("c", 200))...)
	msgs, _, _ = ApplyEviction(msgs, []string{"t3"}, "")
	e := newContextEvictor(msgs, PendingEvictions{{ToolUseID: "t1"}, {ToolUseID: "gone"}})

	stub := utf8.RuneCountInString(EvictStub("Read", json.RawMessage(`{"path":"/c"}`), ""))
	want := []tools.ContextItem{
		{Handle: EvictHandle("t2"), Tool: "Grep", Chars: 500, CallsAgo: 1},
		{Handle: EvictHandle("t3"), Tool: "Read", Input: `{"path":"/c"}`, Chars: stub, CallsAgo: 0, Evicted: true},
		{Handle: EvictHandle("t1"), Tool: "Read", Input: `{"path":"/a"}`, Chars: 50, CallsAgo: 2, Pending: true},
	}
	if got := e.Items(0); !reflect.DeepEqual(got, want) {
		t.Errorf("Items =\n%+v\nwant\n%+v", got, want)
	}
	if got := e.Items(1); len(got) != 1 || got[0].Tool != "Grep" {
		t.Errorf("Items(1) = %+v", got)
	}
	if got, want := e.Stats(), (tools.EvictStats{EvictedResults: 1, PendingResults: 1, EvictableChars: 550}); got != want {
		t.Errorf("Stats = %+v, want %+v", got, want)
	}

	var many []providers.Message
	for i := range 130 {
		many = append(many, toolRound(fmt.Sprint(i), "Read", `{}`, "x")...)
	}
	e = newContextEvictor(many, nil)
	if d, m := len(e.Items(0)), len(e.Items(1000)); d != 20 || m != 100 {
		t.Errorf("default and largest page = %d, %d; want 20, 100", d, m)
	}
}

func TestContextEvictor_RequestSortsHandlesByOutcome(t *testing.T) {
	msgs := append(toolRound("t1", "Read", `{}`, strings.Repeat("a", 300)), toolRound("t2", "Read", `{}`, strings.Repeat("b", 300))...)
	msgs, _, _ = ApplyEviction(msgs, []string{"t2"}, "")
	e := newContextEvictor(msgs, nil)
	var said []providers.ContextEvictEventInfo
	e.emit = func(ev providers.Event) { said = append(said, *ev.ContextEvict) }
	h1, h2 := EvictHandle("t1"), EvictHandle("t2")
	got := e.Request([]string{h1, h1, h2, "nope"}, "line one\nline two", false)
	want := tools.EvictOutcome{Accepted: []string{h1}, Applied: "next_call", AlreadyEvicted: []string{h2}, Unknown: []string{"nope"},
		Chars: 300 - utf8.RuneCountInString(EvictStub("Read", nil, "line one"))}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("outcome = %+v, want %+v", got, want)
	}
	if txt, _ := resultText(msgs, "t1"); txt != strings.Repeat("a", 300) {
		t.Error("Request changed the history itself")
	}
	if len(said) != 1 || said[0].Reason != "line one" || !reflect.DeepEqual(said[0].ToolUseIDs, []string{"t1"}) {
		t.Errorf("recorded requests = %+v", said)
	}
	if none := e.Request([]string{"nope"}, "", false); none.Applied != "" || none.Accepted == nil || len(said) != 1 {
		t.Errorf("a request that names nothing = %+v; want nothing accepted, promised or recorded", none)
	}
}

// ApplyEviction copies what it changes, keeps the pairing and drops the
// pictures and the untrusted mark.
func TestApplyEviction_CopiesAndKeepsThePairing(t *testing.T) {
	msgs := toolRound("t1", "WebFetch", `{"url":"u"}`, "page")
	msgs[1].Content[0].Images = []providers.ImagePart{{Data: "x"}}
	msgs[1].Content[0].Untrusted = "WebFetch"
	msgs[1].Content[0].NotCaptured = true
	msgs[1].Content[0].IsError = true
	before := msgs[1].Content[0]
	out, ids, _ := ApplyEviction(msgs, []string{"t1", "gone"}, "done")
	if !reflect.DeepEqual(msgs[1].Content[0], before) {
		t.Error("the history passed in was changed")
	}
	want := providers.ContentBlock{Type: "tool_result", ToolUseID: "t1", ToolName: "WebFetch", IsError: true, NotCaptured: true,
		Text: EvictStub("WebFetch", json.RawMessage(`{"url":"u"}`), "done")}
	if !reflect.DeepEqual(out[1].Content[0], want) || !reflect.DeepEqual(ids, []string{"t1"}) {
		t.Errorf("block = %+v, ids %v", out[1].Content[0], ids)
	}
	if again, ids, _ := ApplyEviction(out, []string{"t1"}, "other"); len(ids) != 0 || !reflect.DeepEqual(again, out) {
		t.Error("evicting a stub again changed it")
	}
}

// A result evicted by the agent reaches the next request as a stub, with its
// tool_use still answered, and the run says so twice.
func TestRun_EvictedResultReachesTheNextRequestAsAStub(t *testing.T) {
	big := strings.Repeat("x", 4000)
	prov := &fakeProvider{responses: [][]providers.Event{
		callTurn(usage(10, 1), use("t1", "Big", `{"path":"/a"}`)),
		callTurn(usage(10, 1), use("t2", "Evict", `{}`), use("t3", "Look", `{}`)),
		answerTurn("done"),
	}}
	var log eventLog
	var out tools.EvictOutcome
	big1 := funcTool{"Big", func(context.Context, json.RawMessage) string { return big }}
	evict := funcTool{"Evict", func(ctx context.Context, _ json.RawMessage) string {
		out = tools.ContextEvictorOf(ctx).Request([]string{EvictHandle("t1")}, "read it", false)
		return "ok"
	}}
	// Runs beside Evict: what a tool reads must be safe under -race.
	look := funcTool{"Look", func(ctx context.Context, _ json.RawMessage) string {
		ev := tools.ContextEvictorOf(ctx)
		return fmt.Sprint(len(ev.Items(0)), ev.Stats().EvictableChars)
	}}
	ts := []tools.Tool{big1, evict, look}
	res, err := Run(context.Background(), RunOptions{Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts),
		Segments: statefulTaskSegs(), Context: evictGrant(""), OnEvent: log.add})
	if err != nil || res.FinalText != "done" {
		t.Fatalf("Run: %v, %q", err, res.FinalText)
	}
	if net := 4000 - utf8.RuneCountInString(EvictStub("Big", json.RawMessage(`{"path":"/a"}`), "read it")); out.Applied != "next_call" || out.Chars != net {
		t.Errorf("outcome = %+v", out)
	}
	if got, _ := resultText(prov.calls[1].Messages, "t1"); got != big {
		t.Error("the result was gone before the agent asked")
	}
	last := prov.calls[2].Messages
	if got, _ := resultText(last, "t1"); got != EvictStub("Big", json.RawMessage(`{"path":"/a"}`), "read it") {
		t.Errorf("result in the next request = %.80q", got)
	}
	if n := len(unansweredToolUses(last[1], &last[2])); n != 0 {
		t.Errorf("%d tool calls lost their answer", n)
	}
	if got, _ := resultText(last, "t3"); got != "1 4000" {
		t.Errorf("a parallel tool saw %q", got)
	}
	if got := evictPhases(log.all()); got != "requested:t1 applied:t1" {
		t.Errorf("eviction events = %q", got)
	}
}

// On a hosted provider whose cache the run has read, an eviction that does not
// pay for itself waits, and is carried out once the cache has expired.
func TestRun_DeferredEvictionWaitsForTheCacheToExpire(t *testing.T) {
	var mu sync.Mutex
	clock := time.Unix(1000, 0)
	cached := &providers.Usage{InputTokens: 10, OutputTokens: 1, CacheReadTokens: 5000}
	prov := evictProvider{id: "hosted", fakeProvider: &fakeProvider{responses: [][]providers.Event{
		callTurn(cached, use("t1", "Big", `{}`)),
		callTurn(cached, use("t2", "Tail", `{}`)),
		callTurn(cached, use("t3", "Evict", `{}`)),
		callTurn(cached, use("t4", "Sleep", `{}`)),
		answerTurn("done"),
	}}}
	var out tools.EvictOutcome
	ts := []tools.Tool{
		funcTool{"Big", func(context.Context, json.RawMessage) string { return strings.Repeat("x", 400) }},
		funcTool{"Tail", func(context.Context, json.RawMessage) string { return strings.Repeat("y", 40000) }},
		funcTool{"Evict", func(ctx context.Context, _ json.RawMessage) string {
			out = tools.ContextEvictorOf(ctx).Request([]string{EvictHandle("t1")}, "", false)
			return "ok"
		}},
		funcTool{"Sleep", func(context.Context, json.RawMessage) string {
			mu.Lock()
			defer mu.Unlock()
			clock = clock.Add(promptCacheLifetime + time.Minute)
			return "ok"
		}},
	}
	var log eventLog
	if _, err := Run(context.Background(), RunOptions{Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts),
		Segments: statefulTaskSegs(), Context: evictGrant(""), OnEvent: log.add,
		Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }}); err != nil {
		t.Fatal(err)
	}
	if out.Applied != "deferred" {
		t.Errorf("Applied = %q, want deferred", out.Applied)
	}
	if got, _ := resultText(prov.calls[3].Messages, "t1"); got != strings.Repeat("x", 400) {
		t.Errorf("evicted while the cache was warm: %.60q", got)
	}
	if got, _ := resultText(prov.calls[4].Messages, "t1"); got != EvictStub("Big", nil, "") {
		t.Errorf("not evicted after the cache expired: %.60q", got)
	}
	if got := evictPhases(log.all()); got != "requested:t1 applied:t1" {
		t.Errorf("eviction events = %q", got)
	}
}

// A compaction rewrites the prompt anyway, so what waited goes with it; and a
// result the compaction removed is forgotten.
func TestRun_CompactionTakesPendingEvictionsAlong(t *testing.T) {
	cached := &providers.Usage{InputTokens: 10, OutputTokens: 1, CacheReadTokens: 5000}
	for _, tc := range []struct {
		keep int
		want string
	}{{7, "applied:t1"}, {1, ""}} {
		q := make(chan steer.Message, 1)
		prov := evictProvider{id: "hosted", fakeProvider: &fakeProvider{responses: [][]providers.Event{
			callTurn(cached, use("t9", "Compact", `{}`)), answerTurn("done"),
		}}}
		ts := []tools.Tool{funcTool{"Compact", func(context.Context, json.RawMessage) string {
			q <- steer.Message{Kind: steer.KindCompact, Text: "SUMMARY", KeepN: tc.keep}
			return "ok"
		}}}
		prior := append(toolRound("t1", "Big", `{}`, strings.Repeat("x", 400)), userMsg(strings.Repeat("y", 40000)))
		prior = append([]providers.Message{userMsg("old")}, prior...)
		prior = append(prior, providers.Message{Role: "assistant", Content: []providers.ContentBlock{{Type: "text", Text: "ok"}}}, userMsg("go on"))
		var log eventLog
		if _, err := Run(context.Background(), RunOptions{Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts),
			PriorMessages: prior, SteerQueue: q, Context: evictGrant(""), OnEvent: log.add,
			Evictions: EvictionCarry{Pending: PendingEvictions{{ToolUseID: "t1"}},
				LastCall: LastModelCall{At: time.Now(), Provider: "hosted", ReadCache: true}}}); err != nil {
			t.Fatal(err)
		}
		if got, _ := resultText(prov.calls[0].Messages, "t1"); got != strings.Repeat("x", 400) {
			t.Errorf("keep %d: the carried eviction did not wait: %.60q", tc.keep, got)
		}
		if got := evictPhases(log.all()); got != tc.want {
			t.Errorf("keep %d: eviction events = %q, want %q", tc.keep, got, tc.want)
		}
		if got, ok := resultText(prov.calls[1].Messages, "t1"); ok != (tc.want != "") || (ok && got != EvictStub("Big", nil, "")) {
			t.Errorf("keep %d: result after the compaction = %.60q, %v", tc.keep, got, ok)
		}
	}
}

func TestEvictTiming_FollowsTheServingProvider(t *testing.T) {
	off := &config.PromptCache{Conversation: config.PromptCacheConversationOff}
	long := &config.PromptCache{TTL: config.PromptCacheTTL1h}
	native := providers.Capabilities{NativePromptCache: true}
	last := LastModelCall{At: time.Unix(1000, 0), Provider: "a", Model: "m-2026-05-01", ReadCache: true}
	for _, tc := range []struct {
		name     string
		prov     evictProvider
		pc       *config.PromptCache
		cached   bool
		called   bool
		local    bool
		lifetime time.Duration
	}{
		{"native cache", evictProvider{id: "a", caps: native}, nil, true, true, false, promptCacheLifetime},
		{"native cache, 1h", evictProvider{id: "a", caps: native}, long, true, true, false, promptCacheLifetimeLong},
		{"native cache, conversation off", evictProvider{id: "a", caps: native}, off, false, true, false, promptCacheLifetime},
		{"automatic cache seen", evictProvider{id: "a"}, long, true, true, false, promptCacheLifetime},
		{"after a fallback", evictProvider{id: "b"}, nil, false, false, false, promptCacheLifetime},
		{"local", evictProvider{id: "b", caps: providers.Capabilities{Local: true}}, nil, false, false, true, promptCacheLifetime},
	} {
		s := &runState{lastCall: last, opts: &RunOptions{Provider: tc.prov, Model: "m", PromptCache: tc.pc, Context: evictGrant(""),
			Now: func() time.Time { return time.Unix(1060, 0) }}}
		got := s.evictTiming()
		if got.cached != tc.cached || got.called != tc.called || got.local != tc.local || got.lifetime != tc.lifetime || got.idle != time.Minute {
			t.Errorf("%s: %+v", tc.name, got)
		}
		// Another model of the same provider has a cache of its own.
		s.opts.Model = "other"
		if got := s.evictTiming(); got.called {
			t.Errorf("%s: a changed model still counts as called", tc.name)
		}
	}
	if l := last.Then(time.Unix(1001, 0), "a", "other", 0); l.ReadCache {
		t.Error("the cache read on one model is taken for the other's")
	}
}

// The thresholds are the distillation gate's own, asked also of a run that may
// not compact.
func TestWindowPressed_FollowsTheDistillationThresholds(t *testing.T) {
	no, pct, recapPct := false, 60, 55
	recap := config.ContextModeRecap
	for _, tc := range []struct {
		name string
		used int
		c    *config.Compaction
		cx   *config.Context
		want bool
	}{
		{"default, below", 79, nil, nil, false},
		{"default, at 80", 80, nil, nil, true},
		{"compaction off keeps the default", 80, &config.Compaction{Enabled: &no}, nil, true},
		{"compaction off, own threshold", 60, &config.Compaction{Enabled: &no, AutoCompactAtPct: &pct}, nil, true},
		{"recap threshold", 55, nil, &config.Context{Mode: &recap, AutoRecapAtPct: &recapPct}, true},
		{"recap threshold, below", 54, nil, &config.Context{Mode: &recap, AutoRecapAtPct: &recapPct}, false},
	} {
		s := &runState{opts: &RunOptions{Compaction: tc.c, Context: tc.cx}, recapMode: contextRecapMode(tc.cx),
			lastCtxTokens: tc.used - 5, pendingTokens: 5, lastWindow: 100}
		if got := s.windowPressed(); got != tc.want {
			t.Errorf("%s: pressed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// What is not due yet rides the rewrite the gate makes at the same boundary.
func TestRun_DeferredEvictionRidesTheGatesCompaction(t *testing.T) {
	cached := &providers.Usage{InputTokens: 10, OutputTokens: 1, CacheReadTokens: 5000}
	prov := evictProvider{id: "hosted", fakeProvider: &fakeProvider{responses: [][]providers.Event{
		callTurn(cached, use("t9", "Compact", `{}`)), answerTurn("SUMMARY"), answerTurn("done"),
	}}}
	ts := []tools.Tool{funcTool{"Compact", func(ctx context.Context, _ json.RawMessage) string {
		tools.CompactRequest(ctx).Store(true)
		return "ok"
	}}}
	var prior []providers.Message
	for i := range 6 {
		prior = append(prior, userMsg(fmt.Sprint("q", i)), providers.Message{Role: "assistant", Content: []providers.ContentBlock{{Type: "text", Text: strings.Repeat("a", 4000)}}})
	}
	prior = append(prior, userMsg("read"))
	prior = append(prior, toolRound("t1", "Big", `{}`, strings.Repeat("x", 400))...)
	prior = append(prior, providers.Message{Role: "assistant", Content: []providers.ContentBlock{{Type: "text", Text: strings.Repeat("y", 40000)}}}, userMsg("go on"))
	prior = append(prior, providers.Message{Role: "assistant", Content: []providers.ContentBlock{{Type: "text", Text: "ok"}}}, userMsg("more"))
	keep := 10
	var log eventLog
	if _, err := Run(context.Background(), RunOptions{Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts),
		PriorMessages: prior, Context: evictGrant(""), OnEvent: log.add, Compaction: &config.Compaction{KeepLastN: &keep},
		Evictions: EvictionCarry{Pending: PendingEvictions{{ToolUseID: "t1"}},
			LastCall: LastModelCall{At: time.Now(), Provider: "hosted", ReadCache: true}}}); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, ev := range log.all() {
		if ev.Type == providers.EventContextCompaction || ev.Type == providers.EventContextEvict {
			order = append(order, string(ev.Type))
		}
	}
	if got := strings.Join(order, " "); got != "context_compaction context_evict" {
		t.Errorf("events = %q, want the compaction, then the eviction", got)
	}
	if got, _ := resultText(prov.calls[len(prov.calls)-1].Messages, "t1"); got != EvictStub("Big", nil, "") {
		t.Errorf("result after the compaction = %.60q", got)
	}
}

// A stored result may be shorter than the live one was (a secret masked), so a
// replay takes the event's word for what was evicted.
func TestReplayEviction_DoesNotWeighAgain(t *testing.T) {
	msgs := toolRound("t1", "Read", `{}`, "[REDACTED]")
	got, _ := resultText(ReplayEviction(msgs, providers.ContextEvictEventInfo{ToolUseIDs: []string{"t1"}, Reason: "r"}), "t1")
	if got != EvictStub("Read", nil, "r") {
		t.Errorf("replayed result = %q", got)
	}
}

// Without the grant, in a stateful run and on code-js there is no evictor.
func TestRun_NoEvictorWithoutTheGrant(t *testing.T) {
	probe := func(t *testing.T, prov providers.Provider, cx *config.Context) tools.ContextEvictor {
		t.Helper()
		var got tools.ContextEvictor
		ran := false
		ts := []tools.Tool{funcTool{"Probe", func(ctx context.Context, _ json.RawMessage) string {
			got, ran = tools.ContextEvictorOf(ctx), true
			return "ok"
		}}}
		// As a sub-agent's ctx does, this one holds the parent's evictor.
		ctx := tools.WithContextEvictor(context.Background(), newContextEvictor(nil, nil))
		if _, err := Run(ctx, RunOptions{Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts),
			Segments: statefulTaskSegs(), Context: cx}); err != nil {
			t.Fatal(err)
		}
		if !ran {
			t.Fatal("premise: the tool did not run")
		}
		return got
	}
	script := func() *fakeProvider {
		return &fakeProvider{responses: [][]providers.Event{callTurn(usage(1, 1), use("t1", "Probe", `{}`)), answerTurn("done")}}
	}
	if got := probe(t, script(), nil); got != nil {
		t.Errorf("no context block: evictor = %v", got)
	}
	if got := probe(t, script(), &config.Context{}); got != nil {
		t.Errorf("no evict block: evictor = %v", got)
	}
	if got := probe(t, evictProvider{id: codeJSProviderID, fakeProvider: script()}, evictGrant("")); got != nil {
		t.Errorf("code-js: evictor = %v", got)
	}
	st := statefulCtx(nil)
	st.Evict = &config.ContextEvict{}
	stateful := &statefulScriptProvider{scripts: []string{
		`{"patch":{"count":1},"action":{"tool":"Probe","input":{}}}`, `{"patch":{"count":2},"done":true,"final":"ok"}`}}
	if got := probe(t, stateful, st); got != nil {
		t.Errorf("stateful: evictor = %v", got)
	}
}

// A child run's ctx comes from its parent's tool call. Without the grant it
// must see no evictor; with it, its own — whose handles name its own results.
func TestRun_ChildNeverSeesItsParentsEvictor(t *testing.T) {
	for _, granted := range []bool{false, true} {
		var parent, child tools.ContextEvictor
		var childErr error
		probe := []tools.Tool{funcTool{"Probe", func(ctx context.Context, _ json.RawMessage) string {
			child = tools.ContextEvictorOf(ctx)
			return "ok"
		}}}
		spawn := []tools.Tool{funcTool{"Spawn", func(ctx context.Context, _ json.RawMessage) string {
			parent = tools.ContextEvictorOf(ctx)
			opts := RunOptions{Model: "m", Tools: probe, Dispatcher: tools.NewDispatcher(probe), Segments: statefulTaskSegs(),
				Provider: &fakeProvider{responses: [][]providers.Event{callTurn(usage(1, 1), use("c1", "Probe", `{}`)), answerTurn("done")}}}
			if granted {
				opts.Context = evictGrant("")
			}
			_, childErr = Run(ctx, opts)
			return "ok"
		}}}
		prov := &fakeProvider{responses: [][]providers.Event{callTurn(usage(1, 1), use("p1", "Spawn", `{}`)), answerTurn("done")}}
		if _, err := Run(context.Background(), RunOptions{Provider: prov, Model: "m", Tools: spawn, Dispatcher: tools.NewDispatcher(spawn),
			Segments: statefulTaskSegs(), Context: evictGrant("")}); errors.Join(err, childErr) != nil {
			t.Fatal(err, childErr)
		}
		if parent == nil {
			t.Fatal("premise: the parent holds the grant")
		}
		if (child != nil) != granted || child == parent {
			t.Errorf("granted=%v: child evictor %p, parent %p", granted, child, parent)
		}
	}
}

// A provider that issues no ids gets the loop's, which start over in every
// run of a session. An eviction must not name an earlier run's result.
func TestRun_SynthesizedIDsDoNotRepeatAnEarlierRuns(t *testing.T) {
	prov := &fakeProvider{responses: [][]providers.Event{
		callTurn(usage(1, 1), use("", "Big", `{}`)),
		callTurn(usage(1, 1), use("", "Evict", `{}`)),
		answerTurn("done"),
	}}
	ts := []tools.Tool{
		funcTool{"Big", func(context.Context, json.RawMessage) string { return strings.Repeat("new", 500) }},
		funcTool{"Evict", func(ctx context.Context, _ json.RawMessage) string {
			ev := tools.ContextEvictorOf(ctx)
			ev.Request([]string{ev.Items(1)[0].Handle}, "", false)
			return "ok"
		}},
	}
	old := strings.Repeat("old", 100)
	if _, err := Run(context.Background(), RunOptions{Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts),
		PriorMessages: append([]providers.Message{userMsg("q")}, toolRound("lc-0-0", "Big", `{}`, old)...),
		Segments:      statefulTaskSegs(), Context: evictGrant("")}); err != nil {
		t.Fatal(err)
	}
	last := prov.calls[2].Messages
	if got, _ := resultText(last, "lc-0-0"); got != old {
		t.Errorf("the earlier run's result was evicted instead: %.60q", got)
	}
	if got, _ := resultText(last, "lc-0-0-2"); got != EvictStub("Big", nil, "") {
		t.Errorf("this run's result = %.60q", got)
	}
}

// The stub goes through the redact plugin like any tool result: a secret in
// the reason or in the quoted input is masked in what the model is sent, while
// the loop's own history keeps it.
func TestTransformOutbound_RedactsASecretInAStub(t *testing.T) {
	const secret = "plainoperatorsecretvalue"
	chain, err := contextplugin.Build([]config.ContextPluginSpec{{Name: "redact"}}, map[string]string{"SOME_TOKEN": secret})
	if err != nil {
		t.Fatal(err)
	}
	msgs, ids, _ := ApplyEviction(toolRound("t1", "HTTP", `{"token":"`+secret+`"}`, strings.Repeat("page ", 100)), []string{"t1"}, "saw "+secret)
	if len(ids) != 1 || strings.Count(msgs[1].Content[0].Text, secret) != 2 {
		t.Fatalf("premise: stub = %q", msgs[1].Content[0].Text)
	}
	_, out, err := transformOutbound(context.Background(), &RunOptions{Provider: &fakeProvider{}, ContextPlugins: chain}, nil, msgs, func(providers.Event) {})
	if err != nil {
		t.Fatal(err)
	}
	if got := out[1].Content[0].Text; strings.Contains(got, secret) || !strings.HasPrefix(got, evictStubOpen+"HTTP") {
		t.Errorf("stub sent to the model = %q", got)
	}
	if strings.Count(msgs[1].Content[0].Text, secret) != 2 {
		t.Error("the loop's own history was changed")
	}
}

// A request is recorded with the round that made it: the run may be paused or
// stopped before its next boundary, and only what is recorded outlives that.
func TestRun_EvictionRequestIsRecordedBeforeTheNextBoundary(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	prov := &fakeProvider{responses: [][]providers.Event{callTurn(usage(1, 1), use("t2", "Evict", `{}`))}}
	ts := []tools.Tool{funcTool{"Evict", func(ctx context.Context, _ json.RawMessage) string {
		tools.ContextEvictorOf(ctx).Request([]string{EvictHandle("t1")}, "", true)
		stop()
		return "ok"
	}}}
	var log eventLog
	_, err := Run(ctx, RunOptions{Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts),
		PriorMessages: append([]providers.Message{userMsg("q")}, toolRound("t1", "Big", `{}`, strings.Repeat("x", 300))...),
		Segments:      statefulTaskSegs(), Context: evictGrant(""), OnEvent: log.add})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("premise: Run = %v, want a cancelled run", err)
	}
	if got := evictPhases(log.all()); got != "requested:t1" {
		t.Errorf("eviction events = %q, want the request alone", got)
	}
}

// A CredentialDef or Crypto input is stored masked, so neither the stub nor
// the context_items listing may summarise the live one.
func TestEvictStub_LeavesOutTheInputOfASecretBearingTool(t *testing.T) {
	in := json.RawMessage(`{"op":"create","name":"k","value":"s3cr3t-value"}`)
	for _, tool := range []string{"CredentialDef", "credentialdef", "Crypto"} {
		if got := EvictStub(tool, in, ""); strings.Contains(got, "s3cr3t") || strings.Contains(got, "create") {
			t.Errorf("%s: stub shows the input: %q", tool, got)
		}
	}
	msgs := []providers.Message{
		{Role: "assistant", Content: []providers.ContentBlock{{Type: "tool_use", ToolUseID: "t1", ToolName: "CredentialDef", ToolInput: in}}},
		{Role: "user", Content: []providers.ContentBlock{{Type: "tool_result", ToolUseID: "t1", Text: "created"}}},
	}
	items := newContextEvictor(msgs, nil).Items(0)
	if len(items) != 1 || items[0].Input != "" {
		t.Fatalf("items = %+v, want one item with no input summary", items)
	}
}

func TestEvictStub_KeepsOnlyTheFirstLineOfTheReason(t *testing.T) {
	got := EvictStub("Read", nil, "done with it\n-----BEGIN KEY-----\nabc\ndef")
	if !strings.Contains(got, "Reason: done with it.") || strings.Contains(got, "BEGIN") {
		t.Errorf("stub = %q", got)
	}
}

// eventLog collects a run's events; a tool may emit one from its own goroutine.
type eventLog struct {
	mu  sync.Mutex
	evs []providers.Event
}

func (l *eventLog) add(ev providers.Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.evs = append(l.evs, ev)
}

func (l *eventLog) all() []providers.Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]providers.Event(nil), l.evs...)
}

func textTool(name string, n int) funcTool {
	return funcTool{name, func(context.Context, json.RawMessage) string { return strings.Repeat("x", n) }}
}

// evictTool asks for the results of ids to be evicted.
func evictTool(now bool, out *tools.EvictOutcome, ids ...string) funcTool {
	return funcTool{"Evict", func(ctx context.Context, _ json.RawMessage) string {
		var hs []string
		for _, id := range ids {
			hs = append(hs, EvictHandle(id))
		}
		*out = tools.ContextEvictorOf(ctx).Request(hs, "", now)
		return "ok"
	}}
}

// An eviction that is due frees the window before the gate asks whether to
// compact it: the summary call would send the very result the agent let go.
func TestRun_DueEvictionSparesTheCompaction(t *testing.T) {
	var log eventLog
	var out tools.EvictOutcome
	prov := evictProvider{id: "hosted", caps: providers.Capabilities{MaxContextTokens: 12000}, fakeProvider: &fakeProvider{responses: [][]providers.Event{
		callTurn(usage(100, 1), use("t1", "Big", `{}`)),
		callTurn(usage(11500, 1), use("t2", "Evict", `{}`)),
		answerTurn("done"),
	}}}
	ts := []tools.Tool{textTool("Big", 36000), evictTool(true, &out, "t1")}
	var prior []providers.Message // enough of a conversation to compact
	for i := range 6 {
		prior = append(prior, userMsg(fmt.Sprint("q", i)), providers.Message{Role: "assistant", Content: []providers.ContentBlock{{Type: "text", Text: "a"}}})
	}
	if _, err := Run(context.Background(), RunOptions{Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts),
		PriorMessages: prior, Segments: statefulTaskSegs(), Context: evictGrant(""), OnEvent: log.add}); err != nil {
		t.Fatal(err)
	}
	if got, _ := resultText(prov.calls[2].Messages, "t1"); got != EvictStub("Big", nil, "") {
		t.Errorf("result in the call after the request = %.60q", got)
	}
	for _, ev := range log.all() {
		if ev.Type == providers.EventContextCompaction {
			t.Error("the run compacted a window the eviction had freed")
		}
	}
	if got := evictPhases(log.all()); got != "requested:t1 applied:t1" {
		t.Errorf("eviction events = %q", got)
	}
}

// A full window outweighs the prompt cache: a deferred eviction that does not
// pay for itself is still carried out where the run would compact, also when
// it may not compact.
func TestRun_WindowPressureEndsTheWait(t *testing.T) {
	no := false
	for _, tc := range []struct {
		used int
		want bool
	}{{11500, true}, {5000, false}} {
		var out tools.EvictOutcome
		u := &providers.Usage{InputTokens: 100, OutputTokens: 1, CacheReadTokens: tc.used - 100}
		prov := evictProvider{id: "hosted", caps: providers.Capabilities{MaxContextTokens: 12000}, fakeProvider: &fakeProvider{responses: [][]providers.Event{
			callTurn(u, use("t1", "Big", `{}`)),
			callTurn(u, use("t2", "Tail", `{}`)),
			callTurn(u, use("t3", "Evict", `{}`)),
			answerTurn("done"),
		}}}
		ts := []tools.Tool{textTool("Big", 4000), textTool("Tail", 16000), evictTool(false, &out, "t1")}
		if _, err := Run(context.Background(), RunOptions{Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts),
			Segments: statefulTaskSegs(), Context: evictGrant(""), Compaction: &config.Compaction{Enabled: &no}}); err != nil {
			t.Fatal(err)
		}
		if got, _ := resultText(prov.calls[3].Messages, "t1"); (got == EvictStub("Big", nil, "")) != tc.want {
			t.Errorf("%d of 12000 used: evicted = %v, want %v", tc.used, !tc.want, tc.want)
		}
	}
}

// A picture is most of what a screenshot result weighs, and its text says
// almost nothing of it.
func TestContextEvictor_CountsPictures(t *testing.T) {
	msgs := append([]providers.Message{userMsg("task")}, toolRound("shot", "Screenshot", `{}`, "1 picture")...)
	msgs[2].Content[0].Images = []providers.ImagePart{{Data: "x"}}
	msgs = append(msgs, toolRound("t2", "Read", `{}`, strings.Repeat("b", 500))...)
	msgs = append(msgs, providers.Message{Role: "assistant"})
	e := newContextEvictor(msgs, nil)
	items := e.Items(0)
	if items[0].Handle != EvictHandle("shot") || items[0].Images != 1 || items[0].Chars != 9 || items[1].Images != 0 {
		t.Errorf("Items = %+v, want the screenshot first", items)
	}
	if out := e.Request([]string{EvictHandle("shot")}, "", false); len(out.Accepted) != 1 || out.Chars != 0 {
		t.Errorf("outcome = %+v, want it accepted, freeing no text", out)
	}
	if got := (evictTiming{}).weigh(msgs, PendingEvictions{{ToolUseID: "shot"}}); got.saved < 1000 {
		t.Errorf("saved = %d tokens, want the picture counted", got.saved)
	}
}

// A stub longer than the result would make the context larger.
func TestContextEvictor_RefusesWhatAStubWouldNotShrink(t *testing.T) {
	stub := utf8.RuneCountInString(EvictStub("Read", nil, ""))
	msgs := append(toolRound("same", "Read", `{}`, strings.Repeat("a", stub)), toolRound("more", "Read", `{}`, strings.Repeat("b", stub+1))...)
	hs := []string{EvictHandle("same"), EvictHandle("more")}
	got := newContextEvictor(msgs, nil).Request(hs, "", false)
	want := tools.EvictOutcome{Accepted: hs[1:], TooSmall: hs[:1], Applied: "next_call", Chars: 1}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("outcome = %+v, want %+v", got, want)
	}
	out, ids, freed := ApplyEviction(msgs, []string{"same", "more"}, "")
	if text, _ := resultText(out, "same"); !reflect.DeepEqual(ids, []string{"more"}) || freed != 1 || text != strings.Repeat("a", stub) {
		t.Errorf("ApplyEviction took %v, freed %d", ids, freed)
	}
	if n := len(newContextEvictor(msgs, nil).Items(0)); n != 2 {
		t.Errorf("%d items listed, want both", n)
	}
}

// The request is recorded while the tools beside it still run: a process that
// stops there has already told the agent "accepted".
func TestRun_EvictionRequestIsRecordedWhileASiblingRuns(t *testing.T) {
	said := make(chan struct{})
	prov := &fakeProvider{responses: [][]providers.Event{callTurn(usage(1, 1), use("t2", "Evict", `{}`), use("t3", "Slow", `{}`)), answerTurn("done")}}
	inTime := false
	var out tools.EvictOutcome
	ts := []tools.Tool{evictTool(true, &out, "t1"), funcTool{"Slow", func(context.Context, json.RawMessage) string {
		select {
		case <-said:
			inTime = true
		case <-time.After(3 * time.Second):
		}
		return "ok"
	}}}
	if _, err := Run(context.Background(), RunOptions{Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts), ToolParallelism: 2,
		PriorMessages: append([]providers.Message{userMsg("q")}, toolRound("t1", "Big", `{}`, strings.Repeat("x", 400))...),
		Segments:      statefulTaskSegs(), Context: evictGrant(""), OnEvent: func(ev providers.Event) {
			if ev.Type == providers.EventContextEvict && ev.ContextEvict.Phase == providers.ContextEvictRequested {
				close(said)
			}
		}}); err != nil {
		t.Fatal(err)
	}
	if !inTime {
		t.Error("the request was not recorded before its round ended")
	}
}

// An eviction names the result that was there when it was asked for: a later
// call that takes the same id takes the eviction's object away, it does not
// become it.
func TestRun_EvictionIsDroppedWhenItsIDIsUsedAgain(t *testing.T) {
	cached := &providers.Usage{InputTokens: 10, OutputTokens: 1, CacheReadTokens: 5000}
	prov := evictProvider{id: "hosted", fakeProvider: &fakeProvider{responses: [][]providers.Event{
		callTurn(cached, use("t1", "Big", `{}`)), answerTurn("done"),
	}}}
	prior := append([]providers.Message{userMsg("old")}, toolRound("t1", "Big", `{}`, strings.Repeat("o", 400))...)
	prior = append(prior, toolRound("t2", "Tail", `{}`, strings.Repeat("y", 40000))...)
	prior = append(prior, providers.Message{Role: "assistant", Content: []providers.ContentBlock{{Type: "text", Text: "ok"}}})
	var log eventLog
	now := time.Now()
	var mu sync.Mutex
	ts := []tools.Tool{funcTool{"Big", func(context.Context, json.RawMessage) string {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(time.Hour) // the cache expires, so what is pending is due
		return strings.Repeat("n", 4000)
	}}}
	if _, err := Run(context.Background(), RunOptions{Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts),
		PriorMessages: prior, Segments: statefulTaskSegs(), Context: evictGrant(""), OnEvent: log.add,
		Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now },
		Evictions: EvictionCarry{Pending: PendingEvictions{{ToolUseID: "t1"}},
			LastCall: LastModelCall{At: now, Provider: "hosted", ReadCache: true}}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := resultText(prov.calls[1].Messages, "t1"); got != strings.Repeat("n", 4000) {
		t.Errorf("the new result was evicted: %.60q", got)
	}
	if got := evictPhases(log.all()); got != "" {
		t.Errorf("eviction events = %q", got)
	}
}

// What the prompt cache does not hold costs nothing to change: the newest tool
// round, and results that leave in the same batch.
func TestEvictTiming_WeighsOnlyWhatIsWrittenAgain(t *testing.T) {
	msgs := append([]providers.Message{userMsg("q")}, toolRound("t1", "Read", `{}`, strings.Repeat("a", 4000))...)
	msgs = append(msgs, toolRound("t2", "Read", `{}`, strings.Repeat("b", 4000))...)
	msgs = append(msgs, toolRound("t3", "Read", `{}`, strings.Repeat("c", 40000))...)
	if got := (evictTiming{}).weigh(msgs, PendingEvictions{{ToolUseID: "t1"}, {ToolUseID: "t2"}}); got.tail > 200 {
		t.Errorf("tail = %d tokens, want the two stubs", got.tail)
	}
	if got := (evictTiming{}).weigh(msgs, PendingEvictions{{ToolUseID: "t3"}}); got.tail != 0 {
		t.Errorf("tail = %d tokens for the newest round, want 0", got.tail)
	}
}
