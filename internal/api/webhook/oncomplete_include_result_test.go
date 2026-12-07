package webhook

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// runReadingStore is the fake store with the run reader store.Store has, so
// include_result can read the run's answer.
type runReadingStore struct {
	*fakeWebhookStore
	answers map[string]string // run id -> final text
	status  store.RunStatus   // the runs' status; "" is completed
	reads   int
}

func (s *runReadingStore) GetRun(_ context.Context, runID string) (store.Run, error) {
	s.mu.Lock()
	s.reads++
	s.mu.Unlock()
	text, ok := s.answers[runID]
	if !ok {
		return store.Run{}, &store.ErrNotFound{Kind: "run", ID: runID}
	}
	result, _ := json.Marshal(map[string]string{"final_text": text})
	status := s.status
	if status == "" {
		status = store.RunCompleted
	}
	return store.Run{ID: runID, Status: status, Result: result}, nil
}

// onCompleteMessage delivers one webhook whose run answers `answer` and
// returns the hook's channel message, decoded, and how many runs were read.
func onCompleteMessage(t *testing.T, hook config.ScheduledRunHook, answer string) (map[string]any, int) {
	t.Helper()
	return onCompleteMessageOf(t, hook, answer, store.RunCompleted)
}

// onCompleteMessageOf is onCompleteMessage for a run that ended in status.
func onCompleteMessageOf(t *testing.T, hook config.ScheduledRunHook, answer string, status store.RunStatus) (map[string]any, int) {
	t.Helper()
	secret := "shhh"
	body := []byte(`{"goal":"do it"}`)
	wh := config.Webhook{
		Enabled:        true,
		Delivery:       "spawn",
		Agent:          "researcher",
		Auth:           config.WebhookAuth{Kind: "hmac", Header: "X-Hub-Signature-256", SigningSecretEnv: "WH_SECRET"},
		PayloadMapping: map[string]string{"goal": "$.goal"},
		OnComplete:     []config.ScheduledRunHook{hook},
	}
	fr := &fakeRunner{runID: "run-1", agentID: "agent-1"}
	fake := &fakeWebhookStore{existing: map[string]store.Run{}}
	rec := newTestReceiverWithStore(t, map[string]config.Webhook{"gh": wh}, fr, fake,
		map[string]string{"WH_SECRET": secret}, []string{"WH_SECRET"}, time.Unix(1_700_000_000, 0))
	st := &runReadingStore{fakeWebhookStore: fake, answers: map[string]string{"run-1": answer}, status: status}
	rec.store = st

	h := http.Header{}
	h.Set("X-Hub-Signature-256", githubSig(secret, body))
	if w := doPost(rec, "gh", body, h); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", w.Code, w.Body.String())
	}
	cp, _ := waitForHooks(t, fake, 1, 0)
	var got map[string]any
	if err := json.Unmarshal(cp[0].Payload, &got); err != nil {
		t.Fatalf("payload: %v", err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return got, st.reads
}

func TestReceiver_OnCompleteIncludeResult_CarriesAJSONAnswerAsAnObject(t *testing.T) {
	got, _ := onCompleteMessage(t, config.ScheduledRunHook{Kind: "channel.publish", Channel: "results", IncludeResult: true}, `{"departures":3}`)
	res, ok := got["result"].(map[string]any)
	if !ok || res["departures"] != float64(3) {
		t.Errorf("result = %#v, want {departures: 3}", got["result"])
	}
}

func TestReceiver_OnCompleteIncludeResult_CarriesATextAnswerAsAString(t *testing.T) {
	got, _ := onCompleteMessage(t, config.ScheduledRunHook{Kind: "channel.publish", Channel: "results", IncludeResult: true}, "three departures")
	if got["result"] != "three departures" {
		t.Errorf("result = %#v, want the text", got["result"])
	}
}

// Without include_result the message is unchanged and no run is read.
func TestReceiver_OnCompleteWithoutIncludeResult_PublishesTheSameMessage(t *testing.T) {
	got, reads := onCompleteMessage(t, config.ScheduledRunHook{Kind: "channel.publish", Channel: "results", Payload: map[string]any{"k": "v"}}, `{"departures":3}`)
	if len(got) != 4 {
		t.Errorf("message keys = %v, want exactly webhook_name, run_id, agent_id, payload", got)
	}
	if reads != 0 {
		t.Errorf("read the run %d times for a hook that did not ask for its result", reads)
	}
}

// A webhook fires on_complete for every run it launched, whatever its end. A
// run that did not complete publishes no answer: a rejected run's row keeps
// the answer its reviewer refused, a failed or cancelled one partial text.
func TestReceiver_OnCompleteIncludeResult_AnUncompletedRunPublishesNoAnswer(t *testing.T) {
	for _, st := range []store.RunStatus{store.RunRejected, store.RunFailed, store.RunCancelled} {
		got, _ := onCompleteMessageOf(t, config.ScheduledRunHook{Kind: "channel.publish", Channel: "results", IncludeResult: true}, "the refused answer", st)
		if r, ok := got["result"]; !ok || r != nil {
			t.Errorf("%s: result = %#v, want null", st, got["result"])
		}
	}
}
