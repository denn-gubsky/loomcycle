package loop

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

func skillBody(c string) string { return strings.Repeat(c, 3000) }

func evictTriggers(evs []providers.Event) string {
	var out []string
	for _, ev := range evs {
		if ev.Type == providers.EventContextEvict {
			out = append(out, ev.ContextEvict.Phase+":"+ev.ContextEvict.Trigger)
		}
	}
	return strings.Join(out, " ")
}

// An agent with the Skill tool and no context.evict block unloads a skill:
// every loaded copy reaches the next request as the note, and the agent gets
// no general evictor with it.
func TestRun_SkillUnloadReplacesEveryLoadedCopy(t *testing.T) {
	prov := &fakeProvider{responses: [][]providers.Event{
		callTurn(usage(10, 1), use("t1", "Skill", `{"name":"doc/a"}`), use("t2", "Skill", `{"op":"invoke","name":"doc/b"}`)),
		callTurn(usage(10, 1), use("t3", "Skill", `{"name": " doc/a "}`)),
		callTurn(usage(10, 1), use("t4", "Unload", `{}`)),
		answerTurn("done"),
	}}
	var out tools.SkillUnloadOutcome
	var before []tools.LoadedSkill
	var evictor tools.ContextEvictor
	ts := []tools.Tool{
		funcTool{"Skill", func(_ context.Context, in json.RawMessage) string {
			if strings.Contains(string(in), "doc/b") {
				return skillBody("b")
			}
			return skillBody("a")
		}},
		funcTool{"Unload", func(ctx context.Context, _ json.RawMessage) string {
			u := tools.SkillUnloaderOf(ctx)
			before, evictor = u.LoadedSkills(), tools.ContextEvictorOf(ctx)
			out = u.UnloadSkill("doc/a", false)
			return "ok"
		}},
	}
	var log eventLog
	if _, err := Run(context.Background(), RunOptions{Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts),
		Segments: statefulTaskSegs(), OnEvent: log.add}); err != nil {
		t.Fatal(err)
	}
	if evictor != nil {
		t.Error("a run without context.evict got the general evictor")
	}
	if want := []tools.LoadedSkill{{Name: "doc/a", Chars: 6000}, {Name: "doc/b", Chars: 3000}}; !reflect.DeepEqual(before, want) {
		t.Errorf("loaded before the unload = %+v, want %+v", before, want)
	}
	stub := skillUnloadStub("doc/a")
	if out.Results != 2 || out.Applied != "next_call" || out.Chars != 2*(3000-len(stub)) {
		t.Errorf("outcome = %+v", out)
	}
	last := prov.calls[3].Messages
	for _, id := range []string{"t1", "t3"} {
		if got, _ := resultText(last, id); got != stub {
			t.Errorf("%s in the next request = %.80q", id, got)
		}
	}
	if got, _ := resultText(last, "t2"); got != skillBody("b") {
		t.Errorf("another skill was touched: %.80q", got)
	}
	if got := evictTriggers(log.all()); got != "requested:unload applied:unload" {
		t.Errorf("eviction events = %q", got)
	}
}

// What counts as loaded: a full result of an invoke. Not a refused invoke, a
// listing, an unloaded skill, or one evicted with Context op=evict.
func TestContextEvictor_LoadedSkillsAreFullInvokeResults(t *testing.T) {
	var msgs []providers.Message
	msgs = append(msgs, toolRound("t1", "Skill", `{"name":"a"}`, skillBody("a"))...)
	msgs = append(msgs, toolRound("t2", "Skill", `{"op":"list"}`, skillBody("l"))...)
	msgs = append(msgs, toolRound("t3", "Skill", `{"name":"gone"}`, skillUnloadStub("gone"))...)
	msgs = append(msgs, toolRound("t4", "Skill", `{"name":"out"}`, EvictStub("Skill", json.RawMessage(`{"name":"out"}`), ""))...)
	msgs = append(msgs, toolRound("t5", "Skill", `{"name":"no"}`, skillBody("e"))...)
	msgs[len(msgs)-1].Content[0].IsError = true
	msgs = append(msgs, toolRound("t6", "Other", `{"name":"a"}`, skillBody("o"))...)
	msgs = append(msgs, toolRound("t7", "Skill", `{"name":"tiny"}`, "short")...)

	e := newContextEvictor(msgs, nil)
	want := []tools.LoadedSkill{{Name: "a", Chars: 3000}, {Name: "tiny", Chars: 5}}
	if got := e.LoadedSkills(); !reflect.DeepEqual(got, want) {
		t.Errorf("loaded = %+v, want %+v", got, want)
	}
	if o := e.UnloadSkill("gone", false); o != (tools.SkillUnloadOutcome{}) {
		t.Errorf("unloading an unloaded skill = %+v", o)
	}
	if o := e.UnloadSkill("tiny", false); o.TooSmall != 1 || o.Results != 0 {
		t.Errorf("a skill shorter than its note = %+v", o)
	}
	if o := e.UnloadSkill("a", false); o.Results != 1 {
		t.Fatalf("unload = %+v", o)
	}
	if o := e.UnloadSkill("a", false); o.Pending != 1 || o.Results != 0 {
		t.Errorf("a second unload = %+v", o)
	}
	if got := e.LoadedSkills(); len(got) != 2 || !got[0].UnloadPending || got[1].UnloadPending {
		t.Errorf("loaded while the unload waits = %+v", got)
	}
}

// On a provider whose cache the run reads, an unload waits like any eviction,
// and the answer says so.
func TestRun_SkillUnloadFollowsTheTimingRule(t *testing.T) {
	cached := &providers.Usage{InputTokens: 10, OutputTokens: 1, CacheReadTokens: 5000}
	prov := evictProvider{id: "hosted", fakeProvider: &fakeProvider{responses: [][]providers.Event{
		callTurn(cached, use("t1", "Skill", `{"name":"a"}`)),
		callTurn(cached, use("t2", "Tail", `{}`)),
		callTurn(cached, use("t3", "Unload", `{}`)),
		answerTurn("done"),
	}}}
	var out tools.SkillUnloadOutcome
	ts := []tools.Tool{
		funcTool{"Skill", func(context.Context, json.RawMessage) string { return strings.Repeat("a", 400) }},
		funcTool{"Tail", func(context.Context, json.RawMessage) string { return strings.Repeat("y", 40000) }},
		funcTool{"Unload", func(ctx context.Context, _ json.RawMessage) string {
			out = tools.SkillUnloaderOf(ctx).UnloadSkill("a", false)
			return "ok"
		}},
	}
	now := time.Unix(1000, 0)
	if _, err := Run(context.Background(), RunOptions{Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts),
		Segments: statefulTaskSegs(), Now: func() time.Time { return now }}); err != nil {
		t.Fatal(err)
	}
	if out.Results != 1 || out.Applied != "deferred" {
		t.Errorf("outcome = %+v, want one copy, deferred", out)
	}
	if got, _ := resultText(prov.calls[3].Messages, "t1"); got != strings.Repeat("a", 400) {
		t.Errorf("unloaded while the cache was warm: %.60q", got)
	}
}

// when:"now" takes the skill out before the next call on such a provider too,
// and also one an earlier unload left waiting.
func TestRun_SkillUnloadNowDoesNotWait(t *testing.T) {
	cached := &providers.Usage{InputTokens: 10, OutputTokens: 1, CacheReadTokens: 5000}
	prov := evictProvider{id: "hosted", fakeProvider: &fakeProvider{responses: [][]providers.Event{
		callTurn(cached, use("t1", "Skill", `{"name":"a"}`)),
		callTurn(cached, use("t2", "Tail", `{}`)),
		callTurn(cached, use("t3", "Unload", `{}`)),
		callTurn(cached, use("t4", "UnloadNow", `{}`)),
		answerTurn("done"),
	}}}
	var first, second tools.SkillUnloadOutcome
	ts := []tools.Tool{
		funcTool{"Skill", func(context.Context, json.RawMessage) string { return strings.Repeat("a", 400) }},
		funcTool{"Tail", func(context.Context, json.RawMessage) string { return strings.Repeat("y", 40000) }},
		funcTool{"Unload", func(ctx context.Context, _ json.RawMessage) string {
			first = tools.SkillUnloaderOf(ctx).UnloadSkill("a", false)
			return "ok"
		}},
		funcTool{"UnloadNow", func(ctx context.Context, _ json.RawMessage) string {
			second = tools.SkillUnloaderOf(ctx).UnloadSkill("a", true)
			return "ok"
		}},
	}
	now := time.Unix(1000, 0)
	if _, err := Run(context.Background(), RunOptions{Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts),
		Segments: statefulTaskSegs(), Now: func() time.Time { return now }}); err != nil {
		t.Fatal(err)
	}
	if first.Applied != "deferred" || second.Results != 1 || second.Applied != "next_call" {
		t.Fatalf("outcomes = %+v, %+v", first, second)
	}
	if got, _ := resultText(prov.calls[3].Messages, "t1"); got != strings.Repeat("a", 400) {
		t.Errorf("premise: the first unload did not wait: %.60q", got)
	}
	if got, _ := resultText(prov.calls[4].Messages, "t1"); got != skillUnloadStub("a") {
		t.Errorf("after when:now the next request holds %.60q", got)
	}
}

// Who gets an unloader: a run that holds the Skill tool and sends its results
// to a model. Never a child through its parent's ctx.
func TestRun_SkillUnloaderOnlyWithTheSkillTool(t *testing.T) {
	probe := func(t *testing.T, prov providers.Provider, withSkill bool) tools.SkillUnloader {
		t.Helper()
		var got tools.SkillUnloader
		ts := []tools.Tool{funcTool{"Probe", func(ctx context.Context, _ json.RawMessage) string {
			got = tools.SkillUnloaderOf(ctx)
			return "ok"
		}}}
		if withSkill {
			ts = append(ts, funcTool{"Skill", func(context.Context, json.RawMessage) string { return "" }})
		}
		// As a sub-agent's ctx does, this one holds the parent's unloader.
		ctx := tools.WithSkillUnloader(context.Background(), newContextEvictor(nil, nil))
		if _, err := Run(ctx, RunOptions{Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts),
			Segments: statefulTaskSegs()}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	script := func() *fakeProvider {
		return &fakeProvider{responses: [][]providers.Event{callTurn(usage(1, 1), use("t1", "Probe", `{}`)), answerTurn("done")}}
	}
	if got := probe(t, script(), false); got != nil {
		t.Errorf("no Skill tool: unloader = %v", got)
	}
	if got := probe(t, script(), true); got == nil {
		t.Error("with the Skill tool: no unloader")
	}
	if got := probe(t, evictProvider{id: codeJSProviderID, fakeProvider: script()}, true); got != nil {
		t.Errorf("code-js: unloader = %v", got)
	}
}

func TestSkillsNote_NamesWhatTheSpanHeldAndTheTailDoesNot(t *testing.T) {
	var msgs []providers.Message
	msgs = append(msgs, userMsg("task"))
	msgs = append(msgs, toolRound("t1", "Skill", `{"name":"a"}`, skillBody("a"))...)
	msgs = append(msgs, toolRound("t2", "Skill", `{"name":"b"}`, skillBody("b"))...)
	msgs = append(msgs, toolRound("t3", "Skill", `{"name":"unloaded"}`, skillUnloadStub("unloaded"))...)
	msgs = append(msgs, toolRound("t4", "Skill", `{"name":"a"}`, skillBody("a"))...)
	cut := len(msgs)
	msgs = append(msgs, toolRound("t5", "Skill", `{"name":"b"}`, skillBody("b"))...)
	msgs = append(msgs, toolRound("t6", "Skill", `{"name":"c"}`, skillBody("c"))...)

	want := "Skills loaded before this point whose text is no longer in context: a. Load one again with Skill op=invoke before relying on it."
	if got := SkillsNote(msgs, cut); got != want {
		t.Errorf("note = %q\nwant   %q", got, want)
	}
	if got := SkillsNote(msgs, 1); got != "" {
		t.Errorf("a span with no skill got the note %q", got)
	}
	if got := WithSkillsNote("S", msgs, cut); got != "S\n\n"+want {
		t.Errorf("summary = %q", got)
	}
	if got := WithSkillsNote("S", msgs, 1); got != "S" {
		t.Errorf("summary with no note = %q", got)
	}
}

// An automatic compaction that removes a loaded skill says so in the summary
// it stores, so a rebuilt history says it too.
func TestMaybeAutoCompact_SummaryNamesTheSkillsItRemoved(t *testing.T) {
	msgs := []providers.Message{userMsg("task")}
	msgs = append(msgs, toolRound("t1", "Skill", `{"name":"doc/a"}`, skillBody("a"))...)
	msgs = append(msgs, providers.Message{Role: "assistant", Content: []providers.ContentBlock{{Type: "text", Text: "ok"}}}, userMsg("next"))
	opts := RunOptions{Provider: &steerProvider{}, Model: "x",
		Compaction: &config.Compaction{KeepLastN: cptr(1), KeepFirst: cptr(true), TargetPercentage: cptr(10)}}
	var stored string
	out, did := maybeAutoCompact(context.Background(), opts, msgs, 0, 0, func(ev providers.Event) {
		if ev.Type == providers.EventContextCompaction {
			stored = ev.ContextCompaction.Summary
		}
	}, "auto")
	if !did {
		t.Fatal("premise: the compaction did not happen")
	}
	note := "Skills loaded before this point whose text is no longer in context: doc/a."
	if !strings.Contains(stored, note) {
		t.Errorf("stored summary = %q, want the note", stored)
	}
	sent := ""
	for _, m := range out {
		sent += messageText(m)
	}
	if !strings.Contains(sent, note) {
		t.Errorf("the compacted history does not carry the note: %q", sent)
	}
}
