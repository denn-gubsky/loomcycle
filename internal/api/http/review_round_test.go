package http

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func (h *reviewHarness) heldReview(runID string) (*connector.HeldReview, json.RawMessage) {
	h.t.Helper()
	resp, err := h.ts.Client().Get(h.ts.URL + "/v1/runs/" + runID)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		HeldReview *connector.HeldReview `json:"held_review"`
		Result     json.RawMessage       `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		h.t.Fatal(err)
	}
	return out.HeldReview, out.Result
}

// Two people open round 1. The first sends it back, and the run is held again
// on a revision; the second approves what they read. That approval must not
// complete the run on an answer they never saw, which it did.
func TestReview_AVerdictNamesTheRoundItRulesOn(t *testing.T) {
	h := newReviewHarness(t)
	runID, _, frames, stop := h.start(reviewRunBody)
	defer stop()
	h.waitFrame(frames, "awaiting_review")
	h.waitHeld(runID, 1)

	held, result := h.heldReview(runID)
	if held == nil || held.Round != 1 || held.Answer != "answer 1" || len(result) != 0 {
		t.Fatalf("held_review = %+v, result %s; want round 1 on answer 1 and no result yet", held, result)
	}
	if code, body := h.review(runID, `{"decision":"reject","feedback":"cover the rollback","round":1}`); code != http.StatusOK {
		t.Fatalf("reject = %d %s", code, body)
	}
	h.waitHeld(runID, 2)

	code, body := h.review(runID, `{"decision":"approve","round":1}`)
	if code != http.StatusConflict || !strings.Contains(body, `"code":"round_mismatch"`) || !strings.Contains(body, `"round":2`) {
		t.Errorf("approve of round 1 at round 2 = %d %s, want 409 round_mismatch naming round 2", code, body)
	}
	if code, _ := h.review(runID, `{"decision":"approve","round":-1}`); code != http.StatusBadRequest {
		t.Errorf("a negative round = %d, want 400", code)
	}

	// A compaction made while the run is held rewrites what the model is sent,
	// not the answer.
	payload, _ := json.Marshal(providers.Event{Type: providers.EventContextCompaction,
		ContextCompaction: &providers.ContextCompactionEventInfo{Summary: "a plan was written"}})
	if err := h.st.AppendEvent(context.Background(), runID, string(providers.EventContextCompaction), payload); err != nil {
		t.Fatal(err)
	}
	if held, _ = h.heldReview(runID); held == nil || held.Round != 2 || held.Answer != "answer 2" {
		t.Fatalf("held_review = %+v, want round 2 on answer 2", held)
	}
	if code, body := h.review(runID, `{"decision":"approve","round":2}`); code != http.StatusOK {
		t.Fatalf("approve = %d %s", code, body)
	}
	h.waitStatus(runID, store.RunCompleted)
	// The hold's own frame may outlive the status by a moment; the read must not.
	if held, result = h.heldReview(runID); held != nil || !strings.Contains(string(result), "answer 2") {
		t.Errorf("after the approval: held_review %+v, result %s; want none and answer 2", held, result)
	}
}
