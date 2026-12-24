package http

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A walk's member reads neither interactive, wake_on_child_end nor its own
// review arming, so a retune that turns one on is refused: it used to answer
// 200 with the setting in the config, and the member ran to its end anyway.
// Everything a member does read still applies.
func TestRetune_AMemberRefusesSettingsNothingReadsThere(t *testing.T) {
	h := newReviewHarness(t)
	walkRunID, set := walkUnderReview(t, h, "draft:review")
	member, done := startWalkMember(t, h, walkRunID, set, "draft")
	run, err := h.st.GetRun(context.Background(), member)
	if err != nil || !run.IsWalkMember() {
		t.Fatalf("fixture: %s is not a walk member (%v)", member, err)
	}
	post := func(path, body string) (int, string) {
		t.Helper()
		resp, err := http.Post(h.ts.URL+"/v1/runs/"+member+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	for _, setting := range []string{"interactive", "wake_on_child_end", "review"} {
		code, body := post("/retune", `{"`+setting+`":true}`)
		if code != http.StatusBadRequest || !strings.Contains(body, setting) {
			t.Errorf("retune %s:true = %d %s, want 400 naming it", setting, code, body)
		}
	}
	// With a message, the refusal comes first: nothing is delivered.
	if code, body := post("/input", `{"text":"stop here","overrides":{"interactive":true}}`); code != http.StatusBadRequest {
		t.Errorf("input with interactive:true = %d %s, want 400", code, body)
	}
	if code, body := post("/retune", `{"max_iterations":40}`); code != http.StatusOK || strings.Contains(body, `"interactive"`) {
		t.Errorf("retune max_iterations = %d %s, want 200 with no refused setting stored", code, body)
	}

	if !heldForReview(context.Background(), h.st, member) {
		t.Fatal("a refused retune ended the member's hold")
	}
	if code, body := h.review(member, `{"decision":"approve"}`); code != http.StatusOK {
		t.Fatalf("approve = %d %s", code, body)
	}
	if res := awaitMember(t, done); res.Status != string(store.RunCompleted) || res.Output != "answer 1" {
		t.Errorf("member = %+v, want completed on its first answer", res)
	}
}
