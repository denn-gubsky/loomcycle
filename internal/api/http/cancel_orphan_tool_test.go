package http

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// blockingCallTool blocks until its call's ctx ends, as a blocking sub-agent spawn
// does while the client that started the run goes away.
type blockingCallTool struct {
	started chan string
}

func (h *blockingCallTool) Name() string        { return "BlockingCall" }
func (h *blockingCallTool) Description() string { return "" }
func (h *blockingCallTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object"}`)
}
func (h *blockingCallTool) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	h.started <- "started"
	<-ctx.Done()
	return tools.Result{}, ctx.Err()
}

// toolTurnThenRecordProvider answers its first call with parallel tool_use
// blocks and every later call with an end_turn, recording what it was sent.
type toolTurnThenRecordProvider struct {
	ids  []string
	mu   sync.Mutex
	reqs []providers.Request
}

func (p *toolTurnThenRecordProvider) ID() string                    { return "scripted" }
func (p *toolTurnThenRecordProvider) Probe(_ context.Context) error { return nil }
func (p *toolTurnThenRecordProvider) ListModels(_ context.Context) ([]string, error) {
	return []string{"stub-model"}, nil
}
func (p *toolTurnThenRecordProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}
func (p *toolTurnThenRecordProvider) Call(_ context.Context, req providers.Request) (<-chan providers.Event, error) {
	p.mu.Lock()
	first := len(p.reqs) == 0
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()
	var evs []providers.Event
	if first {
		for _, id := range p.ids {
			evs = append(evs, providers.Event{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: id, Name: "BlockingCall", Input: json.RawMessage(`{}`)}})
		}
		evs = append(evs, providers.Event{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}})
	} else {
		evs = []providers.Event{
			{Type: providers.EventText, Text: "recovered"},
			{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
		}
	}
	ch := make(chan providers.Event, len(evs))
	for _, ev := range evs {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func (p *toolTurnThenRecordProvider) lastRequest() providers.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reqs[len(p.reqs)-1]
}

// assertEveryToolUseAnswered fails unless each assistant tool_use in msgs is
// answered by a tool_result in the message directly after it — the rule
// Anthropic (tool_use / tool_result) and the OpenAI-compatible drivers
// (tool_calls / tool_call_id) both enforce.
func assertEveryToolUseAnswered(t *testing.T, msgs []providers.Message) {
	t.Helper()
	for i, m := range msgs {
		if m.Role != "assistant" {
			continue
		}
		var want []string
		for _, c := range m.Content {
			if c.Type == "tool_use" {
				want = append(want, c.ToolUseID)
			}
		}
		if len(want) == 0 {
			continue
		}
		got := map[string]bool{}
		if i+1 < len(msgs) && msgs[i+1].Role == "user" {
			for _, c := range msgs[i+1].Content {
				if c.Type == "tool_result" {
					got[c.ToolUseID] = true
				}
			}
		}
		for _, id := range want {
			if !got[id] {
				t.Errorf("messages[%d]: tool_use %s has no tool_result directly after it", i, id)
			}
		}
	}
}

// TestContinuation_AfterCancelMidTool_AnswersEveryCancelledToolCall: a run
// whose client went away while its tool calls were executing leaves those
// calls unanswered in its transcript. The session's next turn must still send
// the provider a valid history — every cancelled call answered, directly after
// the assistant turn that made it — and complete. It used to fail at once
// with the provider's "tool_use ids were found without tool_result blocks",
// on every later turn of the session.
func TestContinuation_AfterCancelMidTool_AnswersEveryCancelledToolCall(t *testing.T) {
	for _, ids := range [][]string{{"tu_one"}, {"tu_a", "tu_b", "tu_c"}} {
		t.Run(fmt.Sprintf("%d_calls", len(ids)), func(t *testing.T) {
			cfg := makeBaseConfig()
			cfg.Defaults.Provider = "scripted"
			cfg.Agents = map[string]config.AgentDef{"default": {Model: "stub-model", Tools: []string{"BlockingCall"}}}
			prov := &toolTurnThenRecordProvider{ids: ids}
			st, err := storesqlite.Open(filepath.Join(t.TempDir(), "orphan.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			hang := &blockingCallTool{started: make(chan string, len(ids))}
			srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{hang}, concurrency.New(8, 8, 5*time.Second), st)

			base := authz.WithMode(context.Background(), authz.ModeCompat)
			seg := func(text string) []loop.PromptSegment {
				return []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: text}}}}
			}

			// The first turn: cancelled, as a client disconnect cancels it,
			// once every tool call is executing.
			reqCtx, disconnect := context.WithCancel(base)
			var sessionID string
			done := make(chan error, 1)
			go func() {
				done <- srv.RunOnce(reqCtx, runner.RunInput{Agent: "default", Segments: seg("go")}, runner.RunCallbacks{
					OnRegistered: func(_, _, sid, _ string) { sessionID = sid },
				})
			}()
			for range ids {
				select {
				case <-hang.started:
				case <-time.After(10 * time.Second):
					t.Fatal("the tool calls never started")
				}
			}
			disconnect()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the cancelled run never ended")
			}
			if sessionID == "" {
				t.Fatal("premise: no session id was reported")
			}

			// The next turn of the same session.
			var finalText string
			err = srv.RunOnce(base, runner.RunInput{Agent: "default", SessionID: sessionID, Segments: seg("continue")}, runner.RunCallbacks{
				OnEvent: func(ev providers.Event) {
					if ev.Type == providers.EventText {
						finalText += ev.Text
					}
				},
			})
			if err != nil {
				t.Fatalf("continuation: %v", err)
			}
			msgs := prov.lastRequest().Messages
			assertEveryToolUseAnswered(t, msgs)
			for _, m := range msgs {
				for _, c := range m.Content {
					if c.Type == "tool_result" && !c.IsError {
						t.Errorf("tool_result for %s is not an error; a cancelled call must not read as a success", c.ToolUseID)
					}
				}
			}
			if finalText != "recovered" {
				t.Errorf("the continuation's answer = %q, want %q", finalText, "recovered")
			}
		})
	}
}

// TestContinuation_StoredOrphanToolCall_ReplaysIntoValidHistory: sessions
// stored today already hold tool calls with no tool_result, and every turn
// that failed on the provider's refusal left its input behind too. The next
// turn of such a session must heal it: the provider gets every call answered.
func TestContinuation_StoredOrphanToolCall_ReplaysIntoValidHistory(t *testing.T) {
	cfg := makeBaseConfig()
	cfg.Defaults.Provider = "scripted"
	prov := &toolTurnThenRecordProvider{}
	prov.reqs = []providers.Request{{}} // past the tool turn: answer end_turn
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "stored.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(cfg, &stubResolver{p: prov}, nil, concurrency.New(8, 8, 5*time.Second), st)

	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	sess, err := st.CreateSession(ctx, "", "default", "alice")
	if err != nil {
		t.Fatal(err)
	}
	appendEv := func(runID, typ string, v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.AppendEvent(ctx, runID, typ, b); err != nil {
			t.Fatal(err)
		}
	}
	userInput := func(text string) []loop.PromptSegment {
		return []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: text}}}}
	}
	cut, err := st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a1", UserID: "alice", Model: "stub-model"})
	if err != nil {
		t.Fatal(err)
	}
	appendEv(cut.ID, "user_input", userInput("go"))
	for _, id := range []string{"tu_x", "tu_y"} {
		appendEv(cut.ID, "tool_call", providers.Event{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: id, Name: "Agent", Input: json.RawMessage(`{}`)}})
	}
	if err := st.FinishRun(ctx, cut.ID, store.RunCancelled, "client disconnected", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	refused, err := st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a2", UserID: "alice", Model: "stub-model"})
	if err != nil {
		t.Fatal(err)
	}
	appendEv(refused.ID, "user_input", userInput("are you there?"))
	if err := st.FinishRun(ctx, refused.ID, store.RunFailed, "", store.Usage{}, "provider refused"); err != nil {
		t.Fatal(err)
	}

	if err := srv.RunOnce(ctx, runner.RunInput{Agent: "default", UserID: "alice", SessionID: sess.ID, Segments: userInput("hello?")}, runner.RunCallbacks{}); err != nil {
		t.Fatalf("continuation: %v", err)
	}
	msgs := prov.lastRequest().Messages
	assertEveryToolUseAnswered(t, msgs)
	if n := len(msgs); n == 0 || msgs[n-1].Role != "user" {
		t.Errorf("the history must still end on the new user turn, got %+v", msgs)
	}
}
