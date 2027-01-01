package http

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/redact"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// evictScriptProvider plays scripted turns and records what it is sent.
type evictScriptProvider struct {
	mu    sync.Mutex
	turns [][]providers.Event
	reqs  []providers.Request
}

func (p *evictScriptProvider) ID() string                  { return "scripted" }
func (p *evictScriptProvider) Probe(context.Context) error { return nil }
func (p *evictScriptProvider) ListModels(context.Context) ([]string, error) {
	return []string{"stub-model"}, nil
}
func (p *evictScriptProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}
func (p *evictScriptProvider) Call(_ context.Context, req providers.Request) (<-chan providers.Event, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	evs := []providers.Event{{Type: providers.EventText, Text: "done"}, {Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1}}}
	if len(p.reqs) < len(p.turns) {
		evs = p.turns[len(p.reqs)]
	}
	p.reqs = append(p.reqs, req)
	ch := make(chan providers.Event, len(evs))
	for _, ev := range evs {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func (p *evictScriptProvider) requests() []providers.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]providers.Request(nil), p.reqs...)
}

func evictCallTurn(id, name, input string) []providers.Event {
	return []providers.Event{
		{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: id, Name: name, Input: json.RawMessage(input)}},
		{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1}},
	}
}

// evictTestTool answers with run's text.
type evictTestTool struct {
	name string
	run  func(ctx context.Context) string
}

func (e evictTestTool) Name() string               { return e.name }
func (evictTestTool) Description() string          { return "" }
func (evictTestTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (e evictTestTool) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	return tools.Result{Text: e.run(ctx)}, nil
}

func evictTestConfig() *config.Config {
	cfg := makeBaseConfig()
	cfg.Defaults = config.Defaults{Provider: "scripted", Model: "stub-model"}
	cfg.Agents = map[string]config.AgentDef{"default": {Provider: "scripted", Model: "stub-model",
		Tools: []string{"Big", "Evict"}, Context: &config.Context{Evict: &config.ContextEvict{}}}}
	return cfg
}

func evictSegs(text string) []loop.PromptSegment {
	return []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: text}}}}
}

// sentBlocks is msgs reduced to what replay rebuilds: a stored tool_result does
// not carry its tool's name.
func sentBlocks(msgs []providers.Message) []providers.Message {
	out := append([]providers.Message(nil), msgs...)
	for i := range out {
		out[i].Content = append([]providers.ContentBlock(nil), out[i].Content...)
		for j := range out[i].Content {
			c := &out[i].Content[j]
			if c.Type == "tool_result" {
				c.ToolName = ""
			}
			if len(c.ToolInput) > 0 { // stored compacted, its keys sorted
				var v any
				_ = json.Unmarshal(c.ToolInput, &v)
				c.ToolInput, _ = json.Marshal(v)
			}
		}
	}
	return out
}

func toolResultFor(msgs []providers.Message, id string) string {
	for _, m := range msgs {
		for _, c := range m.Content {
			if c.Type == "tool_result" && c.ToolUseID == id {
				return c.Text
			}
		}
	}
	return ""
}

// A continuation rebuilds the history from the transcript and sends the model
// exactly what the live run's last call was sent, stub included — with the
// redactor on, which rewrites the stored copy of every tool input.
func TestContinuation_ReplaysAnEvictionByteForByte(t *testing.T) {
	prov := &evictScriptProvider{turns: [][]providers.Event{
		evictCallTurn("tu_1", "Big", `{"path": "/a?x=1&y=<2>", "op": "read", "depth": 3}`),
		evictCallTurn("tu_2", "Evict", `{}`),
	}}
	srv, _ := makeServerWithTools(t, prov, evictTestConfig(), []tools.Tool{
		evictTestTool{"Big", func(context.Context) string { return strings.Repeat("x", 5000) }},
		evictTestTool{"Evict", func(ctx context.Context) string {
			tools.ContextEvictorOf(ctx).Request([]string{loop.EvictHandle("tu_1")}, "no longer <needed>", true)
			return "ok"
		}}})
	srv.redactor = redact.New(map[string]string{"SOME_TOKEN": emitSecret}, true)
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	var sessionID string
	if err := srv.RunOnce(ctx, runner.RunInput{Agent: "default", Segments: evictSegs("go")}, runner.RunCallbacks{
		OnRegistered: func(_, _, sid, _ string) { sessionID = sid }}); err != nil {
		t.Fatal(err)
	}
	if err := srv.RunOnce(ctx, runner.RunInput{Agent: "default", SessionID: sessionID, Segments: evictSegs("more")}, runner.RunCallbacks{}); err != nil {
		t.Fatal(err)
	}
	reqs := prov.requests()
	if len(reqs) != 4 {
		t.Fatalf("%d model calls, want 4", len(reqs))
	}
	live, replayed := sentBlocks(reqs[2].Messages), sentBlocks(reqs[3].Messages)
	want := loop.EvictStub("Big", json.RawMessage(`{"path":"/a?x=1&y=<2>","op":"read","depth":3}`), "no longer <needed>")
	if got := toolResultFor(live, "tu_1"); got != want {
		t.Fatalf("premise: the live run sent %.200q, want %q", got, want)
	}
	if len(replayed) < len(live) || !reflect.DeepEqual(replayed[:len(live)], live) {
		t.Errorf("the rebuilt history differs from the live one:\n got  %+v\n want %+v", replayed, live)
	}
}

func evictEvent(info providers.ContextEvictEventInfo) store.Event {
	return mkEvent(string(providers.EventContextEvict), providers.Event{Type: providers.EventContextEvict, ContextEvict: &info})
}

// Longer than their stubs: a shorter result is not evicted.
var evictFirst, evictSecond = strings.Repeat("first ", 50), strings.Repeat("second ", 50)

func evictHistory() []store.Event {
	round := func(id, text string) []store.Event {
		return []store.Event{
			mkEvent("tool_call", providers.Event{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: id, Name: "Big", Input: json.RawMessage(`{}`)}}),
			mkEvent("tool_result", providers.Event{Type: providers.EventToolResult, ToolUse: &providers.ToolUse{ID: id, Name: "Big"}, Text: text}),
		}
	}
	evs := []store.Event{mkEvent("user_input", evictSegs("go"))}
	return append(append(evs, round("tu_1", evictFirst)...), round("tu_2", evictSecond)...)
}

func compactionEvent(keepN int) store.Event {
	return mkEvent(string(providers.EventContextCompaction), providers.Event{Type: providers.EventContextCompaction,
		ContextCompaction: &providers.ContextCompactionEventInfo{Summary: "S", KeepN: keepN}})
}

func TestReplayTranscript_CompactionAfterAnEviction(t *testing.T) {
	applied := evictEvent(providers.ContextEvictEventInfo{Phase: providers.ContextEvictApplied, ToolUseIDs: []string{"tu_1", "tu_2"}, Reason: "r"})
	stub := loop.EvictStub("Big", nil, "r")

	msgs := replayTranscript(append(evictHistory(), applied, compactionEvent(2)))
	if got := toolResultFor(msgs, "tu_2"); got != stub {
		t.Errorf("the kept tail holds %q, want the stub", got)
	}
	// The other way round, tu_1 is gone and naming it does nothing.
	msgs = replayTranscript(append(evictHistory(), compactionEvent(2), applied))
	if got := toolResultFor(msgs, "tu_2"); got != stub || toolResultFor(msgs, "tu_1") != "" {
		t.Errorf("after the compaction: tu_2 = %q, tu_1 = %q", got, toolResultFor(msgs, "tu_1"))
	}
}

func TestReplayTranscriptEvictions_ReturnsWhatIsStillPending(t *testing.T) {
	ask := func(now bool, reason string, ids ...string) store.Event {
		return evictEvent(providers.ContextEvictEventInfo{Phase: providers.ContextEvictRequested, ToolUseIDs: ids, Reason: reason, Trigger: "self", Now: now})
	}
	at := time.Unix(1700000000, 0)
	used := mkEvent("usage", providers.Event{Type: providers.EventUsage, Usage: &providers.Usage{Provider: "p", CacheReadTokens: 9}})
	used.Timestamp = at

	msgs, carry := replayTranscriptEvictions(append(evictHistory(), used, ask(true, "a", "tu_1", "tu_2"), ask(false, "", "tu_2"),
		evictEvent(providers.ContextEvictEventInfo{Phase: providers.ContextEvictApplied, ToolUseIDs: []string{"tu_1"}, Reason: "a"})))
	want := loop.EvictionCarry{Pending: loop.PendingEvictions{{ToolUseID: "tu_2", Reason: "a", Trigger: "self", Now: true}},
		LastCall: loop.LastModelCall{At: at, Provider: "p", ReadCache: true}}
	if !reflect.DeepEqual(carry, want) {
		t.Errorf("carry = %+v, want %+v", carry, want)
	}
	if got := toolResultFor(msgs, "tu_2"); got != evictSecond {
		t.Errorf("a pending eviction was applied by the replay: %q", got)
	}
	// What a compaction dropped is forgotten, even if its id comes back.
	again := evictHistory()[1:3]
	_, carry = replayTranscriptEvictions(append(append(evictHistory(), ask(false, "", "tu_1"), compactionEvent(2)), again...))
	if len(carry.Pending) != 0 {
		t.Errorf("pending after its result was compacted away = %+v", carry.Pending)
	}
}

// An eviction asked for and not yet applied when the run paused, or when its
// session's last run ended, is carried out by the loop that takes over.
func TestPendingEviction_IsCarriedOutByTheNextLoop(t *testing.T) {
	for _, path := range []string{"resume", "continuation"} {
		t.Run(path, func(t *testing.T) {
			prov := &evictScriptProvider{}
			srv, _ := makeServerWithTools(t, prov, evictTestConfig(), []tools.Tool{evictTestTool{"Big", nil}, evictTestTool{"Evict", nil}})
			ctx := authz.WithMode(context.Background(), authz.ModeCompat)
			sess, err := srv.store.CreateSession(ctx, "", "default", "alice")
			if err != nil {
				t.Fatal(err)
			}
			run, err := srv.store.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_evict", UserID: "alice", Model: "stub-model"})
			if err != nil {
				t.Fatal(err)
			}
			for _, ev := range append(evictHistory(), evictEvent(providers.ContextEvictEventInfo{
				Phase: providers.ContextEvictRequested, ToolUseIDs: []string{"tu_1"}, Reason: "r", Now: true})) {
				if err := srv.store.AppendEvent(ctx, run.ID, ev.Type, ev.Payload); err != nil {
					t.Fatal(err)
				}
			}
			if path == "resume" {
				if err := srv.store.SetRunPauseState(ctx, run.ID, store.PauseStatePaused); err != nil {
					t.Fatal(err)
				}
				if n, warnings := srv.ResumePausedRuns(ctx); n != 1 {
					t.Fatalf("resumed %d runs: %v", n, warnings)
				}
				for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
					if got, err := srv.store.GetRun(ctx, run.ID); err == nil && got.Status == store.RunCompleted {
						break
					}
					if time.Now().After(end) {
						t.Fatal("the resumed run did not complete")
					}
				}
			} else {
				if err := srv.store.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{}, ""); err != nil {
					t.Fatal(err)
				}
				if err := srv.RunOnce(ctx, runner.RunInput{Agent: "default", SessionID: sess.ID, Segments: evictSegs("more")}, runner.RunCallbacks{}); err != nil {
					t.Fatal(err)
				}
			}
			reqs := prov.requests()
			if len(reqs) == 0 {
				t.Fatal("no model call")
			}
			if got, want := toolResultFor(reqs[0].Messages, "tu_1"), loop.EvictStub("Big", nil, "r"); got != want {
				t.Errorf("result sent = %q, want %q", got, want)
			}
			evs, err := srv.store.GetTranscript(ctx, sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, carry := replayTranscriptEvictions(evs); len(carry.Pending) != 0 {
				t.Errorf("still pending in the transcript: %+v", carry.Pending)
			}
		})
	}
}

// The request is recorded while its own round still runs, so its row comes
// before that round's results; the rebuild is the same.
func TestReplayTranscriptEvictions_RequestBeforeItsRoundsResults(t *testing.T) {
	big := strings.Repeat("x", 900)
	call := func(id, name string) store.Event {
		return mkEvent("tool_call", providers.Event{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: id, Name: name, Input: json.RawMessage(`{}`)}})
	}
	result := func(id, text string) store.Event {
		return mkEvent("tool_result", providers.Event{Type: providers.EventToolResult, ToolUse: &providers.ToolUse{ID: id}, Text: text})
	}
	ask := evictEvent(providers.ContextEvictEventInfo{Phase: providers.ContextEvictRequested, ToolUseIDs: []string{"tu_1"}})
	head := []store.Event{mkEvent("user_input", evictSegs("go")), call("tu_1", "Big"), result("tu_1", big), call("tu_2", "Evict"), call("tu_3", "Slow")}
	early, c1 := replayTranscriptEvictions(append(append([]store.Event(nil), head...), ask, result("tu_2", "ok"), result("tu_3", "ok")))
	late, c2 := replayTranscriptEvictions(append(append([]store.Event(nil), head...), result("tu_2", "ok"), result("tu_3", "ok"), ask))
	if !reflect.DeepEqual(early, late) || !reflect.DeepEqual(c1, c2) || len(c1.Pending) != 1 {
		t.Errorf("row order changed the rebuild:\n %+v %+v\n %+v %+v", early, c1, late, c2)
	}
	// Used by a later run's call, the id names another result.
	_, carry := replayTranscriptEvictions(append(append([]store.Event(nil), head...), ask, result("tu_2", "ok"), result("tu_3", "ok"),
		mkEvent("user_input", evictSegs("more")), call("tu_1", "Big"), result("tu_1", big)))
	if len(carry.Pending) != 0 {
		t.Errorf("the eviction moved to the later result: %+v", carry.Pending)
	}
}

// The same for what the runtime evicts on its own: a repeated call's stub and
// a result the policy took out are rebuilt from their events alone, each with
// the wording its trigger wrote.
func TestContinuation_ReplaysAutomaticEvictionsByteForByte(t *testing.T) {
	prov := &evictScriptProvider{turns: [][]providers.Event{
		evictCallTurn("tu_1", "Big", `{"path": "/a", "op": "read"}`),
		evictCallTurn("tu_2", "Big", `{"op": "read", "path": "/a"}`),
		evictCallTurn("tu_3", "Evict", `{}`),
	}}
	cfg := evictTestConfig()
	one, zero, size := 1, 0, 1000
	def := cfg.Agents["default"]
	def.Context = &config.Context{Evict: &config.ContextEvict{ToolResults: &config.ContextEvictToolResults{
		OlderThanCalls: &one, MinChars: &size, KeepLast: &zero}}}
	cfg.Agents["default"] = def
	srv, _ := makeServerWithTools(t, prov, cfg, []tools.Tool{
		evictTestTool{"Big", func(context.Context) string { return strings.Repeat("x", 5000) }},
		evictTestTool{"Evict", func(context.Context) string { return "ok" }}})
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	var sessionID string
	if err := srv.RunOnce(ctx, runner.RunInput{Agent: "default", Segments: evictSegs("go")}, runner.RunCallbacks{
		OnRegistered: func(_, _, sid, _ string) { sessionID = sid }}); err != nil {
		t.Fatal(err)
	}
	if err := srv.RunOnce(ctx, runner.RunInput{Agent: "default", SessionID: sessionID, Segments: evictSegs("more")}, runner.RunCallbacks{}); err != nil {
		t.Fatal(err)
	}
	reqs := prov.requests()
	if len(reqs) != 5 {
		t.Fatalf("%d model calls, want 5", len(reqs))
	}
	live, replayed := sentBlocks(reqs[3].Messages), sentBlocks(reqs[4].Messages)
	if got := toolResultFor(sentBlocks(reqs[2].Messages), "tu_2"); !strings.HasPrefix(got, "[same result as an earlier call of Big ") {
		t.Fatalf("premise: the repeat reached the model as %.120q", got)
	}
	if got := toolResultFor(live, "tu_1"); !strings.Contains(got, "Reason: older than 1 model calls.") {
		t.Fatalf("premise: the policy left the first result as %.200q", got)
	}
	if len(replayed) < len(live) || !reflect.DeepEqual(replayed[:len(live)], live) {
		t.Errorf("the rebuilt history differs from the live one:\n got  %+v\n want %+v", replayed, live)
	}
}

// A run without context.evict unloads a skill, and a continuation rebuilds the
// history with the same note in its place.
func TestContinuation_ReplaysASkillUnloadByteForByte(t *testing.T) {
	prov := &evictScriptProvider{turns: [][]providers.Event{
		evictCallTurn("tu_1", "Skill", `{"name": "doc/a"}`),
		evictCallTurn("tu_2", "Unload", `{}`),
	}}
	cfg := evictTestConfig()
	def := cfg.Agents["default"]
	def.Tools, def.Context = []string{"Skill", "Unload"}, nil
	cfg.Agents["default"] = def
	var out tools.SkillUnloadOutcome
	srv, _ := makeServerWithTools(t, prov, cfg, []tools.Tool{
		evictTestTool{"Skill", func(context.Context) string { return strings.Repeat("s", 5000) }},
		evictTestTool{"Unload", func(ctx context.Context) string {
			out = tools.SkillUnloaderOf(ctx).UnloadSkill("doc/a", false)
			return "ok"
		}}})
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	var sessionID string
	if err := srv.RunOnce(ctx, runner.RunInput{Agent: "default", Segments: evictSegs("go")}, runner.RunCallbacks{
		OnRegistered: func(_, _, sid, _ string) { sessionID = sid }}); err != nil {
		t.Fatal(err)
	}
	if err := srv.RunOnce(ctx, runner.RunInput{Agent: "default", SessionID: sessionID, Segments: evictSegs("more")}, runner.RunCallbacks{}); err != nil {
		t.Fatal(err)
	}
	reqs := prov.requests()
	if len(reqs) != 4 {
		t.Fatalf("%d model calls, want 4", len(reqs))
	}
	if out.Results != 1 {
		t.Fatalf("premise: unload = %+v", out)
	}
	live, replayed := sentBlocks(reqs[2].Messages), sentBlocks(reqs[3].Messages)
	want := "[skill doc/a was loaded here and unloaded. Its instructions no longer apply. Load it again with Skill op=invoke if you need it.]"
	if got := toolResultFor(live, "tu_1"); got != want {
		t.Fatalf("the live run sent %.200q", got)
	}
	if len(replayed) < len(live) || !reflect.DeepEqual(replayed[:len(live)], live) {
		t.Errorf("the rebuilt history differs from the live one:\n got  %+v\n want %+v", replayed, live)
	}
}
