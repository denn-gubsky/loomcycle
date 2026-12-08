package scheduler

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// finishedRun stores a completed run whose answer is finalText, as the run
// path's FinishRun leaves it (runs.result, RFC DI).
func finishedRun(t *testing.T, st store.Store, finalText string) string {
	t.Helper()
	ctx := context.Background()
	sess, err := st.CreateSession(ctx, "", "researcher", "alice")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	run, err := st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_" + sess.ID, UserID: "alice"})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	result, _ := json.Marshal(map[string]string{"final_text": finalText})
	if err := st.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{Result: result}, ""); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	return run.ID
}

// publishedHookMessage fires one channel.publish hook on a global channel and
// returns the message it wrote, decoded. answer is the run's final text
// ("" for a JSON answer).
func publishedHookMessage(t *testing.T, h scheduleHook, answer string) map[string]any {
	t.Helper()
	sched, _, _, _, st := schedulerFixture(t, channelHookDef(h.Channel), time.Now().Add(time.Hour))
	sched.SetChannelScope(func(context.Context, string, string) (DeclaredChannel, bool) {
		return DeclaredChannel{Scope: "global"}, true
	})
	if answer == "" {
		answer = `{"departures":["LH1","LH2"]}`
	}
	runID := finishedRun(t, st, answer)
	if err := sched.dispatchOneHook(context.Background(), "sched", "alice", "researcher", "", h, runID, "a_1"); err != nil {
		t.Fatalf("hook: %v", err)
	}
	msgs, err := st.ChannelPeek(context.Background(), "", h.Channel, store.MemoryScopeGlobal, "", "", 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("peek: %d messages, err %v; want 1", len(msgs), err)
	}
	var got map[string]any
	if err := json.Unmarshal(msgs[0].Payload, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return got
}

// Without include_result the message is what it always was: no run read, no
// result keys — the four keys it has carried since RFC E.
func TestDispatchChannelPublish_WithoutIncludeResultPublishesTheSameMessage(t *testing.T) {
	got := publishedHookMessage(t, scheduleHook{Kind: "channel.publish", Channel: "done", Payload: map[string]any{"top": 3}}, "")
	if len(got) != 4 {
		t.Errorf("message keys = %v, want exactly schedule_name, run_id, agent_id, payload", got)
	}
	for _, k := range []string{"schedule_name", "run_id", "agent_id", "payload"} {
		if _, ok := got[k]; !ok {
			t.Errorf("message lacks %q", k)
		}
	}
}

func TestDispatchChannelPublish_IncludeResultCarriesAJSONAnswerAsAnObject(t *testing.T) {
	got := publishedHookMessage(t, scheduleHook{Kind: "channel.publish", Channel: "done", IncludeResult: true}, "")
	res, ok := got["result"].(map[string]any)
	if !ok {
		t.Fatalf("result = %#v, want an object", got["result"])
	}
	if deps, _ := res["departures"].([]any); len(deps) != 2 {
		t.Errorf("result.departures = %v", res["departures"])
	}
	if _, cut := got["result_truncated"]; cut {
		t.Errorf("result_truncated on a short answer")
	}
}

func TestDispatchChannelPublish_IncludeResultCarriesATextAnswerAsAString(t *testing.T) {
	got := publishedHookMessage(t, scheduleHook{Kind: "channel.publish", Channel: "done", IncludeResult: true}, "Three departures today.")
	if got["result"] != "Three departures today." {
		t.Errorf("result = %#v, want the text", got["result"])
	}
}

// The consolidation fan-out reports no single run, so its hooks never carry a
// result even when the hook asks for one.
func TestDispatchHooks_WithoutAResultRunDropsIncludeResult(t *testing.T) {
	def := channelHookDef("fanout")
	def.OnComplete[0].IncludeResult = true
	sched, _, _, _, st := schedulerFixture(t, def, time.Now().Add(time.Hour))
	sched.SetChannelScope(func(context.Context, string, string) (DeclaredChannel, bool) {
		return DeclaredChannel{Scope: "global"}, true
	})
	runID := finishedRun(t, st, "one pass's answer")
	sched.dispatchHooks(context.Background(), "sched", def, runID, "", false)
	msgs, err := st.ChannelPeek(context.Background(), "", "fanout", store.MemoryScopeGlobal, "", "", 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("peek: %d messages, err %v; want 1", len(msgs), err)
	}
	var got map[string]any
	_ = json.Unmarshal(msgs[0].Payload, &got)
	if _, ok := got["result"]; ok {
		t.Errorf("a fan-out hook published a result: %v", got["result"])
	}
}
