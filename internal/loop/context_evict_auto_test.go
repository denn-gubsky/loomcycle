package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

func intp(v int) *int    { return &v }
func boolp(v bool) *bool { return &v }

// rounds builds a history of tool rounds: each is one model call and its
// result, oldest first. A final assistant-less state is what a boundary sees.
func rounds(rs ...[]providers.Message) []providers.Message {
	msgs := []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "task"}}}}
	for _, r := range rs {
		msgs = append(msgs, r...)
	}
	return msgs
}

func evictIDs(p PendingEvictions) string {
	var out []string
	for _, e := range p {
		out = append(out, e.ToolUseID+"/"+e.Trigger)
	}
	return strings.Join(out, " ")
}

func policyBlock(older, minChars, keep int, exclude ...string) *config.ContextEvict {
	return &config.ContextEvict{Duplicates: boolp(false), ToolResults: &config.ContextEvictToolResults{
		OlderThanCalls: intp(older), MinChars: intp(minChars), KeepLast: intp(keep), ExcludeTools: exclude}}
}

// A result is picked once enough model calls have followed it and it is large
// enough; the newest results and excluded tools are left alone.
func TestPolicyEvictions_PicksByAgeSizeAndExclusions(t *testing.T) {
	big, small := strings.Repeat("x", 3000), strings.Repeat("y", 300)
	msgs := rounds(
		toolRound("a", "Doc", `{"op":"list"}`, big),   // answered by 4 calls
		toolRound("b", "Doc", `{"op":"get"}`, big),    // 3
		toolRound("c", "Path", `{"op":"ls"}`, big),    // 2
		toolRound("d", "Doc", `{"op":"get2"}`, small), // 1
		toolRound("e", "Doc", `{"op":"get3"}`, big),   // 0: not yet answered
	)
	for _, tc := range []struct {
		name  string
		block *config.ContextEvict
		want  string
	}{
		{"age 2", policyBlock(2, 2000, 0), "a/policy b/policy c/policy"},
		{"age 3", policyBlock(3, 2000, 0), "a/policy b/policy"},
		{"small ones too", policyBlock(1, 100, 0), "a/policy b/policy c/policy d/policy"},
		{"keep the last three", policyBlock(1, 100, 3), "a/policy b/policy"},
		{"a tool excluded", policyBlock(2, 2000, 0, "Path"), "a/policy b/policy"},
		{"one op excluded", policyBlock(2, 2000, 0, "Doc.list"), "b/policy c/policy"},
		{"off without the block", &config.ContextEvict{}, ""},
	} {
		if got := evictIDs(policyEvictions(msgs, tc.block, nil, nil)); got != tc.want {
			t.Errorf("%s: picked %q, want %q", tc.name, got, tc.want)
		}
	}
	// The defaults an empty block gets are the ones the RFC records.
	p, on := (&config.ContextEvict{ToolResults: &config.ContextEvictToolResults{}}).AutoPolicy()
	if !on || p.OlderThanCalls != 10 || p.MinChars != 2000 || p.KeepLast != 3 {
		t.Errorf("defaults = %+v, on=%v", p, on)
	}
}

// What the agent has asked to evict is not picked a second time, and the
// reason names the age the block set.
func TestPolicyEvictions_SkipsWhatIsAlreadyAskedFor(t *testing.T) {
	big := strings.Repeat("x", 3000)
	msgs := rounds(toolRound("a", "Doc", `{}`, big), toolRound("b", "Doc", `{"n":1}`, big),
		toolRound("c", "Doc", `{"n":2}`, "z"), toolRound("d", "Doc", `{"n":3}`, "z"))
	got := policyEvictions(msgs, policyBlock(2, 2000, 0), nil, PendingEvictions{{ToolUseID: "a"}})
	if evictIDs(got) != "b/policy" || got[0].Reason != "older than 2 model calls" {
		t.Errorf("picked %+v", got)
	}
}

// A call the agent has just made again is in use: its first result keeps the
// age of the latest one, also when that one became a "same result" stub.
func TestPolicyEvictions_ARepeatedCallIsYoung(t *testing.T) {
	big := strings.Repeat("x", 3000)
	msgs := rounds(
		toolRound("a", "Doc", `{"op":"get","id":"1"}`, big),
		toolRound("b", "Doc", `{"op":"get","id":"2"}`, big),
		toolRound("f1", "Fill", `{"n":1}`, "z"), toolRound("f2", "Fill", `{"n":2}`, "z"),
		toolRound("a2", "Doc", `{"id":"1","op":"get"}`, evictSameStub("Doc", json.RawMessage(`{"id":"1","op":"get"}`))),
		toolRound("f3", "Fill", `{"n":3}`, "z"),
	)
	if got := evictIDs(policyEvictions(msgs, policyBlock(3, 2000, 0), nil, nil)); got != "b/policy" {
		t.Errorf("picked %q, want only the call not repeated", got)
	}
}

// Only a result of the round just answered that repeats the nearest earlier
// result of the same call is replaced.
func TestSameResultEvictions_OnlyAWordForWordRepeatOfTheRoundJustAnswered(t *testing.T) {
	text, other := strings.Repeat("plan ", 200), strings.Repeat("other ", 200)
	last := func(id, tool, input, result string) []providers.Message { return toolRound(id, tool, input, result) }
	for _, tc := range []struct {
		name  string
		msgs  []providers.Message
		asked PendingEvictions
		want  string
	}{
		{"repeat", rounds(toolRound("a", "Get", `{"x":1}`, text), last("b", "Get", `{"x":1}`, text)), nil, "b/duplicate"},
		{"key order does not matter", rounds(toolRound("a", "Get", `{"x":1,"y":2}`, text), last("b", "Get", `{"y":2, "x":1}`, text)), nil, "b/duplicate"},
		{"other input", rounds(toolRound("a", "Get", `{"x":1}`, text), last("b", "Get", `{"x":2}`, text)), nil, ""},
		{"other tool", rounds(toolRound("a", "Get", `{"x":1}`, text), last("b", "Got", `{"x":1}`, text)), nil, ""},
		{"changed text", rounds(toolRound("a", "Get", `{"x":1}`, text), last("b", "Get", `{"x":1}`, other)), nil, ""},
		{"back to an older text", rounds(toolRound("a", "Get", `{"x":1}`, text), toolRound("b", "Get", `{"x":1}`, other), last("c", "Get", `{"x":1}`, text)), nil, ""},
		{"through an earlier repeat", rounds(toolRound("a", "Get", `{"x":1}`, text), toolRound("b", "Get", `{"x":1}`, evictSameStub("Get", json.RawMessage(`{"x":1}`))), last("c", "Get", `{"x":1}`, text)), nil, "c/duplicate"},
		{"earlier copy evicted", rounds(toolRound("a", "Get", `{"x":1}`, EvictStub("Get", json.RawMessage(`{"x":1}`), "r")), last("b", "Get", `{"x":1}`, text)), nil, ""},
		{"earlier copy about to go", rounds(toolRound("a", "Get", `{"x":1}`, text), last("b", "Get", `{"x":1}`, text)), PendingEvictions{{ToolUseID: "a"}}, ""},
		{"too short to shrink", rounds(toolRound("a", "Get", `{"x":1}`, "ok"), last("b", "Get", `{"x":1}`, "ok")), nil, ""},
	} {
		if got := evictIDs(sameResultEvictions(tc.msgs, tc.asked)); got != tc.want {
			t.Errorf("%s: picked %q, want %q", tc.name, got, tc.want)
		}
	}
	// A repeat already answered by the model is in the cache: left alone.
	old := rounds(toolRound("a", "Get", `{"x":1}`, text), toolRound("b", "Get", `{"x":1}`, text))
	old = append(old, providers.Message{Role: "assistant", Content: []providers.ContentBlock{{Type: "text", Text: "ok"}}})
	if got := sameResultEvictions(old, nil); len(got) != 0 {
		t.Errorf("an answered repeat was picked: %+v", got)
	}
}

// Two identical results in one round leave one copy.
func TestSameResultEvictions_TwoInOneRoundKeepTheFirst(t *testing.T) {
	text := strings.Repeat("plan ", 200)
	msgs := rounds([]providers.Message{
		{Role: "assistant", Content: []providers.ContentBlock{
			{Type: "tool_use", ToolUseID: "a", ToolName: "Get", ToolInput: json.RawMessage(`{}`)},
			{Type: "tool_use", ToolUseID: "b", ToolName: "Get", ToolInput: json.RawMessage(`{}`)},
			{Type: "tool_use", ToolUseID: "c", ToolName: "Get", ToolInput: json.RawMessage(`{}`)}}},
		{Role: "user", Content: []providers.ContentBlock{
			{Type: "tool_result", ToolUseID: "a", Text: text}, {Type: "tool_result", ToolUseID: "b", Text: text},
			{Type: "tool_result", ToolUseID: "c", Text: text}}},
	})
	if got := evictIDs(sameResultEvictions(msgs, nil)); got != "b/duplicate c/duplicate" {
		t.Errorf("picked %q", got)
	}
}

// A newer result of a read replaces the earlier one; of a call that may act,
// never.
func TestPolicyEvictions_AChangedReadSupersedesTheEarlierResult(t *testing.T) {
	v1, v2, v3 := strings.Repeat("one ", 200), strings.Repeat("two ", 200), strings.Repeat("three ", 200)
	msgs := rounds(toolRound("a", "Plan", `{}`, v1), toolRound("x", "Agent", `{"p":"go"}`, v1),
		toolRound("b", "Plan", `{}`, v2), toolRound("y", "Agent", `{"p":"go"}`, v2), toolRound("c", "Plan", `{}`, v3))
	block := &config.ContextEvict{DuplicatesChanged: boolp(true)}
	reads := func(tool string, _ json.RawMessage) bool { return tool == "Plan" }
	got := policyEvictions(msgs, block, reads, nil)
	if evictIDs(got) != "a/superseded b/superseded" || got[0].Reason != evictReasonSuperseded {
		t.Errorf("picked %+v", got)
	}
	if got := policyEvictions(msgs, &config.ContextEvict{}, reads, nil); len(got) != 0 {
		t.Errorf("picked %+v with duplicates_changed unset", got)
	}
	// The newest answer is "same as before": which earlier one is current is
	// not worked out, so nothing is superseded.
	msgs = append(msgs, toolRound("d", "Plan", `{}`, evictSameStub("Plan", json.RawMessage(`{}`)))...)
	if got := policyEvictions(msgs, block, reads, nil); len(got) != 0 {
		t.Errorf("picked %+v behind a same-result stub", got)
	}
}

type readOnlyTool struct {
	funcTool
	reads bool
}

func (r readOnlyTool) CallReadsOnly(json.RawMessage) bool { return r.reads }

// The agent's list decides before the tool's own word, by tool or by op.
func TestCallReadsOnly_TheAgentsListComesFirst(t *testing.T) {
	ts := []tools.Tool{readOnlyTool{funcTool{name: "Reader"}, true}, readOnlyTool{funcTool{name: "Writer"}, false}, funcTool{name: "Silent"}}
	s := &runState{opts: &RunOptions{Tools: ts, Context: &config.Context{Evict: &config.ContextEvict{
		DuplicatesTools: []string{"Silent.get", "-Reader.poll", "mcp__x__plan"}}}}}
	for _, tc := range []struct {
		tool, input string
		want        bool
	}{
		{"Reader", `{"op":"get"}`, true}, {"Reader", `{"op":"poll"}`, false},
		{"Writer", `{}`, false},
		{"Silent", `{"op":"get"}`, true}, {"Silent", `{"op":"set"}`, false},
		{"mcp__x__plan", `{}`, true}, {"Unknown", `{}`, false},
	} {
		if got := s.callReadsOnly(tc.tool, json.RawMessage(tc.input)); got != tc.want {
			t.Errorf("%s %s reads only = %v, want %v", tc.tool, tc.input, got, tc.want)
		}
	}
}

// A stored "applied" event of a repeat rebuilds the stub the live run wrote,
// and the rebuilt result reads as a stub again.
func TestReplayEviction_RebuildsTheSameResultStub(t *testing.T) {
	text := strings.Repeat("plan ", 200)
	msgs := rounds(toolRound("a", "Get", `{"x":1}`, text), toolRound("b", "Get", `{"x":1}`, text))
	live, infos := sameResultEvictions(msgs, nil).apply(msgs)
	if len(infos) != 1 || infos[0].Trigger != evictTriggerDuplicate || infos[0].FreedChars <= 0 {
		t.Fatalf("applied = %+v", infos)
	}
	replayed := ReplayEviction(msgs, infos[0])
	want := evictSameStub("Get", json.RawMessage(`{"x":1}`))
	for name, h := range map[string][]providers.Message{"live": live, "replayed": replayed} {
		if got, _ := resultText(h, "b"); got != want {
			t.Errorf("%s result = %.90q", name, got)
		}
		if got, _ := resultText(h, "a"); got != text {
			t.Errorf("%s: the first copy changed", name)
		}
	}
	refs := evictableResults(replayed)
	if !refs[1].evicted || !refs[1].same || refs[0].evicted {
		t.Errorf("refs after replay = %+v", refs)
	}
	if strings.Contains(want, "Call the tool again if you need this content") {
		t.Error("a repeat's stub sends the agent to call the tool again")
	}
}

// End to end on a provider that evicts at once: the policy takes an old large
// result out before the next call, with no request from the agent, and the
// event says the policy did it.
func TestRun_PolicyEvictsAnOldLargeResult(t *testing.T) {
	big := strings.Repeat("x", 4000)
	prov := evictProvider{&fakeProvider{responses: [][]providers.Event{
		callTurn(usage(10, 1), use("t1", "Big", `{"path":"/a"}`)),
		callTurn(usage(10, 1), use("t2", "Small", `{}`)),
		callTurn(usage(10, 1), use("t3", "Small", `{"n":2}`)),
		answerTurn("done"),
	}}, "local", providers.Capabilities{Local: true}}
	var log eventLog
	ts := []tools.Tool{funcTool{"Big", func(context.Context, json.RawMessage) string { return big }},
		funcTool{"Small", func(_ context.Context, in json.RawMessage) string { return "ok " + string(in) }}}
	cx := &config.Context{Evict: &config.ContextEvict{ToolResults: &config.ContextEvictToolResults{
		OlderThanCalls: intp(2), MinChars: intp(1000), KeepLast: intp(0)}}}
	res, err := Run(context.Background(), RunOptions{Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts),
		Segments: statefulTaskSegs(), Context: cx, OnEvent: log.add})
	if err != nil || res.FinalText != "done" {
		t.Fatalf("Run: %v, %q", err, res.FinalText)
	}
	calls := prov.fakeProvider.calls
	if got, _ := resultText(calls[2].Messages, "t1"); got != big {
		t.Error("the result left after one call, before its age")
	}
	want := EvictStub("Big", json.RawMessage(`{"path":"/a"}`), "older than 2 model calls")
	if got, _ := resultText(calls[3].Messages, "t1"); got != want {
		t.Errorf("result in the last request = %.90q", got)
	}
	var applied []string
	for _, ev := range log.all() {
		if ev.Type == providers.EventContextEvict {
			applied = append(applied, fmt.Sprintf("%s:%s:%s", ev.ContextEvict.Phase, ev.ContextEvict.Trigger, strings.Join(ev.ContextEvict.ToolUseIDs, "+")))
		}
	}
	if got := strings.Join(applied, " "); got != "applied:policy:t1" {
		t.Errorf("eviction events = %q", got)
	}
}

// End to end on a hosted provider with a warm cache, where an agent's own
// eviction would wait: a repeated call's identical result is a stub in the
// very next request, the first copy stays, and nothing else is touched.
func TestRun_RepeatedCallKeepsOneCopyWithoutWaiting(t *testing.T) {
	plan := strings.Repeat("step ", 400)
	warm := &providers.Usage{InputTokens: 10, OutputTokens: 1, CacheReadTokens: 5000}
	var log eventLog
	ts := []tools.Tool{funcTool{"Plan", func(context.Context, json.RawMessage) string { return plan }}}
	run := func(cx *config.Context) []providers.Message {
		t.Helper()
		prov := evictProvider{&fakeProvider{responses: [][]providers.Event{
			callTurn(warm, use("t1", "Plan", `{"id":"p"}`)),
			callTurn(warm, use("t2", "Plan", `{"id":"p"}`)),
			answerTurn("done"),
		}}, "anthropic", providers.Capabilities{NativePromptCache: true}}
		res, err := Run(context.Background(), RunOptions{Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts),
			Segments: statefulTaskSegs(), Context: cx, OnEvent: log.add})
		if err != nil || res.FinalText != "done" {
			t.Fatalf("Run: %v, %q", err, res.FinalText)
		}
		return prov.fakeProvider.calls[2].Messages
	}
	last := run(evictGrant(""))
	if got, _ := resultText(last, "t1"); got != plan {
		t.Error("the first copy did not stay")
	}
	if got, _ := resultText(last, "t2"); got != evictSameStub("Plan", json.RawMessage(`{"id":"p"}`)) {
		t.Errorf("the repeat in the next request = %.90q", got)
	}
	if got := evictPhases(log.all()); got != "applied:t2" {
		t.Errorf("eviction events = %q", got)
	}
	// duplicates: false keeps both.
	last = run(&config.Context{Evict: &config.ContextEvict{Duplicates: boolp(false)}})
	if got, _ := resultText(last, "t2"); got != plan {
		t.Error("duplicates:false still replaced the repeat")
	}
	// And a run without the block is untouched.
	last = run(nil)
	if got, _ := resultText(last, "t2"); got != plan {
		t.Error("a run without context.evict lost a repeat")
	}
}
