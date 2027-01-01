package http

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// rowReader answers TranscriptRows from a list.
type rowReader struct{ rows []store.Event }

func (r *rowReader) TranscriptRows(_ context.Context, _ string, q store.TranscriptQuery) ([]store.Event, error) {
	var out []store.Event
	for _, row := range r.rows {
		if row.Seq > q.After && (q.Before == 0 || row.Seq < q.Before) && (len(q.Types) == 0 || slices.Contains(q.Types, row.Type)) {
			out = append(out, row)
		}
	}
	if q.Limit > 0 && len(out) > q.Limit {
		if q.Newest {
			out = out[len(out)-q.Limit:]
		} else {
			out = out[:q.Limit]
		}
	}
	return slices.Clone(out), nil
}

// randomTranscript is a session of a few runs with every row kind the rebuild
// reads, in orders a live run writes and some it does not.
func randomTranscript(rng *rand.Rand) []store.Event {
	var rows []store.Event
	run, calls := "r_0", 0
	add := func(typ string, payload any) {
		ev := mkEvent(typ, payload)
		ev.Seq, ev.RunID = int64(len(rows)*2+1), run
		rows = append(rows, ev)
	}
	event := func(ev providers.Event) { add(string(ev.Type), ev) }
	chance := func(pct int) bool { return rng.Intn(100) < pct }
	ids := func() []string {
		if calls == 0 {
			return nil
		}
		return []string{fmt.Sprintf("tu_%d", 1+rng.Intn(calls))}
	}
	for turn := range 3 + rng.Intn(14) {
		if chance(40) {
			run = fmt.Sprintf("r_%d", turn)
			add("system_prompt", map[string]string{"system_prompt": "p"})
		}
		switch {
		case chance(8):
			add(rowChannelInput, channelInputRow{Channel: "c", Messages: []channelInputRowEntry{{ID: "m", Payload: fmt.Sprintf("delivery %d", turn)}}})
		case chance(6):
			add("user_input", []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "image", MediaType: "image/png", Data: "AA"}}}})
		default:
			blocks := []loop.PromptContentBlock{{Type: "trusted-text", Text: fmt.Sprintf("question %d", turn)}}
			if chance(20) {
				blocks = append(blocks, loop.PromptContentBlock{Type: "untrusted-block", Kind: "web", Text: "fetched"})
			}
			add("user_input", []loop.PromptSegment{{Role: "system", Content: blocks}, {Role: "user", Content: blocks}})
		}
		if chance(15) {
			event(providers.Event{Type: providers.EventHookDecision, HookDecision: &providers.HookDecisionInfo{Phase: string(hooks.PhaseAgentStart), Decision: "context", AdditionalContext: "hook context"}})
		}
		for step := range rng.Intn(4) {
			if chance(15) {
				event(providers.Event{Type: providers.EventText, Text: "voided"})
				event(providers.Event{Type: providers.EventRetry, Retry: &providers.RetryInfo{DiscardsAttempt: true}})
			}
			if !chance(15) {
				for range 1 + rng.Intn(3) {
					event(providers.Event{Type: providers.EventText, Text: fmt.Sprintf("answer %d.%d ", turn, step)})
				}
			}
			var called []string
			for range rng.Intn(3) {
				calls++
				id := fmt.Sprintf("tu_%d", calls)
				if chance(10) {
					id = ids()[0]
				}
				called = append(called, id)
				event(providers.Event{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: id, Name: "Big", Input: json.RawMessage(`{}`)}})
			}
			event(providers.Event{Type: providers.EventUsage, Usage: &providers.Usage{InputTokens: 1, Provider: "p", Model: "m"}})
			if chance(5) {
				event(providers.Event{Type: providers.EventError, Error: "broke"})
				break
			}
			if !chance(5) {
				done := providers.Event{Type: providers.EventDone, StopReason: "end_turn"}
				if chance(50) {
					done.Reasoning, done.ReasoningSignature = fmt.Sprintf("because %d.%d", turn, step), "sig"
				}
				event(done)
			}
			for _, id := range called {
				event(providers.Event{Type: providers.EventToolResult, ToolUse: &providers.ToolUse{ID: id, Name: "Big"}, Text: strings.Repeat(id+" ", 60)})
			}
			switch {
			case calls > 0 && chance(15):
				phase := providers.ContextEvictApplied
				if chance(40) {
					phase = providers.ContextEvictRequested
				}
				event(providers.Event{Type: providers.EventContextEvict, ContextEvict: &providers.ContextEvictEventInfo{Phase: phase, ToolUseIDs: ids(), Reason: "r"}})
			case chance(8):
				event(providers.Event{Type: providers.EventChildrenNote, ChildrenNote: &providers.ChildrenNoteEventInfo{Text: "a child ended"}})
			case chance(5):
				event(providers.Event{Type: providers.EventHookDecision, HookDecision: &providers.HookDecisionInfo{Phase: string(hooks.PhaseAgentStop), Decision: "block", Reason: "go on"}})
			case chance(1):
				event(providers.Event{Type: providers.EventContextState, ContextState: &providers.ContextStateEventInfo{}})
			}
			if chance(12) {
				keepN, keepFirst := rng.Intn(8), chance(60)
				if chance(60) {
					event(providers.Event{Type: providers.EventContextCompaction, ContextCompaction: &providers.ContextCompactionEventInfo{Summary: fmt.Sprintf("summary %d", turn), KeepN: keepN, KeepFirst: keepFirst}})
				} else {
					event(providers.Event{Type: providers.EventContextRecap, ContextRecap: &providers.ContextRecapEventInfo{Recap: fmt.Sprintf("recap %d", turn), KeepN: keepN, KeepFirst: keepFirst}})
				}
			}
		}
	}
	return rows
}

// The rows picked for a compacted session rebuild exactly the conversation the
// whole transcript does, whatever it holds.
func TestTranscriptFromMarker_RebuildsWhatTheWholeTranscriptDoes(t *testing.T) {
	var marked, picked, shorter int
	for seed := range int64(6000) {
		rng := rand.New(rand.NewSource(seed))
		all := randomTranscript(rng)
		if slices.ContainsFunc(all, func(row store.Event) bool {
			return row.Type == string(providers.EventContextCompaction) || row.Type == string(providers.EventContextRecap)
		}) {
			marked++
		}
		rows := transcriptFromMarker(context.Background(), &rowReader{rows: all}, "s", 1+rng.Intn(40))
		if rows == nil {
			continue // the caller reads the whole transcript
		}
		picked++
		if len(rows) < len(all) {
			shorter++
		}
		want, wantEvict := replayTranscriptEvictions(all)
		got, gotEvict := replayTranscriptEvictions(rows)
		if !reflect.DeepEqual(got, want) {
			g, _ := json.Marshal(got)
			w, _ := json.Marshal(want)
			t.Fatalf("seed %d: rebuilt from %d of %d rows\n got %s\nwant %s", seed, len(rows), len(all), g, w)
		}
		if !reflect.DeepEqual(gotEvict.Pending, wantEvict.Pending) {
			t.Fatalf("seed %d: pending evictions %+v, want %+v", seed, gotEvict.Pending, wantEvict.Pending)
		}
	}
	t.Logf("%d of %d compacted transcripts read from their marker, %d of them in part", picked, marked, shorter)
	// The comparison proves nothing when every transcript is read whole.
	if picked < marked/4 || shorter < marked/8 {
		t.Errorf("%d of %d compacted transcripts read from their marker, %d in part: too few to compare", picked, marked, shorter)
	}
}

// What is not read from a marker, and why: each of these would rebuild another
// conversation, or lose what the run carries on.
func TestTranscriptFromMarker_LeavesTheRestToAWholeRead(t *testing.T) {
	number := func(rows ...store.Event) []store.Event {
		for i := range rows {
			rows[i].Seq = int64(i + 1)
		}
		return rows
	}
	turn := func(text string) []store.Event {
		return []store.Event{mkEvent("user_input", evictSegs(text)),
			mkEvent("text", providers.Event{Type: providers.EventText, Text: "re " + text}),
			mkEvent("done", providers.Event{Type: providers.EventDone})}
	}
	chat := slices.Concat(turn("one"), turn("two"), turn("three"))
	for name, rows := range map[string][]store.Event{
		"never compacted":          chat,
		"kept more than there was": append(slices.Clone(chat), compactionEvent(40)),
		"a malformed marker":       append(slices.Clone(chat), store.Event{Type: string(providers.EventContextCompaction), Payload: []byte(`{}`)}),
		"a stateful step":          append(slices.Clone(chat), mkEvent(string(providers.EventContextState), providers.Event{Type: providers.EventContextState}), compactionEvent(2)),
	} {
		if got := transcriptFromMarker(context.Background(), &rowReader{rows: number(rows...)}, "s", 10); got != nil {
			t.Errorf("%s: rebuilt from %d rows, want the whole transcript", name, len(got))
		}
	}
	if got := transcriptFromMarker(context.Background(), &rowReader{rows: number(append(slices.Clone(chat), compactionEvent(2))...)}, "s", 5); len(got) != 4 {
		t.Errorf("a compacted chat was rebuilt from %d rows, want the kept turn's 3 and the marker", len(got))
	}
}

// transcriptReads counts what a continuation reads of a session.
type transcriptReads struct {
	store.Store
	whole int
	rows  map[int64]bool
}

func (r *transcriptReads) GetTranscript(ctx context.Context, sessionID string) ([]store.Event, error) {
	r.whole++
	return r.Store.GetTranscript(ctx, sessionID)
}

func (r *transcriptReads) TranscriptRows(ctx context.Context, sessionID string, q store.TranscriptQuery) ([]store.Event, error) {
	rows, err := r.Store.TranscriptRows(ctx, sessionID, q)
	for _, row := range rows {
		r.rows[row.Seq] = true
	}
	return rows, err
}

// A message to a compacted chat reads the kept turns and what came after the
// marker, not the turns the summary replaced, and the model is sent the
// conversation a whole read gives.
func TestContinuation_ReadsACompactedChatFromItsMarker(t *testing.T) {
	prov := &evictScriptProvider{}
	srv, _ := makeServerWithTools(t, prov, evictTestConfig(), []tools.Tool{evictTestTool{"Big", nil}, evictTestTool{"Evict", nil}})
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	sess, err := srv.store.CreateSession(ctx, "", "default", "alice")
	if err != nil {
		t.Fatal(err)
	}
	run, err := srv.store.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_window", UserID: "alice", Model: "stub-model"})
	if err != nil {
		t.Fatal(err)
	}
	const turns = 700 // three rows each: more than the first page
	for i := range turns {
		appendResumeEvent(t, srv, run.ID, "user_input", evictSegs(fmt.Sprintf("question %d", i)))
		appendResumeEvent(t, srv, run.ID, "text", providers.Event{Type: providers.EventText, Text: fmt.Sprintf("answer %d", i)})
		appendResumeEvent(t, srv, run.ID, "done", providers.Event{Type: providers.EventDone, StopReason: "end_turn"})
	}
	appendResumeEvent(t, srv, run.ID, string(providers.EventContextCompaction), providers.Event{Type: providers.EventContextCompaction,
		ContextCompaction: &providers.ContextCompactionEventInfo{Summary: "S", KeepN: 4, KeepFirst: true}})
	if err := srv.store.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	all, err := srv.store.GetTranscript(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := replayTranscript(all)
	if len(want) != 6 {
		t.Fatalf("the whole transcript rebuilds to %d messages, want the summary pair and 4 kept", len(want))
	}

	reads := &transcriptReads{Store: srv.store, rows: map[int64]bool{}}
	srv.store = reads
	if err := srv.RunOnce(ctx, runner.RunInput{Agent: "default", SessionID: sess.ID, Segments: evictSegs("more")}, runner.RunCallbacks{}); err != nil {
		t.Fatal(err)
	}
	if reads.whole != 0 {
		t.Errorf("the whole transcript was read %d time(s)", reads.whole)
	}
	if max := 2*transcriptPage + 10; len(reads.rows) == 0 || len(reads.rows) > max {
		t.Errorf("read %d of %d rows, want at most %d", len(reads.rows), len(all), max)
	}
	reqs := prov.requests()
	if len(reqs) == 0 {
		t.Fatal("no model call")
	}
	if got := reqs[0].Messages; len(got) < len(want) || !reflect.DeepEqual(sentBlocks(got[:len(want)]), sentBlocks(want)) {
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(want)
		t.Errorf("sent %s\nwant it to start with %s", g, w)
	}
}
