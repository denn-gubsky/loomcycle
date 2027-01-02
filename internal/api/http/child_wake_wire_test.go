package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IA: the children note that ended a park says so on the SSE stream
// (and so in the transcript, which stores the same payload); a note from an
// iteration's top does not carry the field at all.
func TestRunStream_ChildrenNoteMarksWake(t *testing.T) {
	rec := httptest.NewRecorder()
	s, _ := newSSE(rec)
	s.send(providers.Event{Type: providers.EventChildrenNote, ChildrenNote: &providers.ChildrenNoteEventInfo{
		Text: "Background child r_1 (worker) finished: completed.", ChildRunIDs: []string{"r_1"}, Wake: true}})
	s.send(providers.Event{Type: providers.EventChildrenNote, ChildrenNote: &providers.ChildrenNoteEventInfo{
		Text: "Background child r_2 (worker) finished: completed.", ChildRunIDs: []string{"r_2"}}})
	frames := strings.Split(strings.TrimSpace(rec.Body.String()), "\n\n")
	if len(frames) != 2 {
		t.Fatalf("frames = %q, want two", frames)
	}
	if !strings.HasPrefix(frames[0], "event: children_note\n") || !strings.Contains(frames[0], `"wake":true`) {
		t.Errorf("the waking note's frame = %q, want children_note with wake:true", frames[0])
	}
	if strings.Contains(frames[1], `"wake"`) {
		t.Errorf("an ordinary note's frame carries wake: %q", frames[1])
	}
}

// RFC IA: the option on POST /v1/runs and on a continuation reaches the
// run's input, as the queued-restart and draft conversions carry it.
func TestRunRequest_CarriesWakeOnChildEnd(t *testing.T) {
	in, err := requestRunInput(runRequest{Agent: "a", Interactive: true, WakeOnChildEnd: true})
	if err != nil {
		t.Fatal(err)
	}
	if !in.WakeOnChildEnd || !in.Interactive {
		t.Errorf("run input = interactive %v wake %v, want both", in.Interactive, in.WakeOnChildEnd)
	}
	in, err = messagesRunInput("s1", store.Session{Agent: "a"}, messagesRequest{Interactive: true, WakeOnChildEnd: true})
	if err != nil {
		t.Fatal(err)
	}
	if !in.WakeOnChildEnd {
		t.Error("a continuation dropped wake_on_child_end")
	}
	// A spawn request (MCP spawn_run / spawn_runs, a configured run's start)
	// decodes and maps it the same way.
	var spawn connector.SpawnRunRequest
	if err := json.Unmarshal([]byte(`{"agent":"a","wake_on_child_end":true}`), &spawn); err != nil {
		t.Fatal(err)
	}
	if !connector.SpawnRequestToRunInput(spawn).WakeOnChildEnd {
		t.Error("a spawn request dropped wake_on_child_end")
	}
}

// RFC IA: a run started with the option keeps it in its run_config record,
// which is what a resume reads back (no column); a run started without it
// leaves the record byte-identical to before.
func TestResume_KeepsWakeOnChildEnd(t *testing.T) {
	h := newReviewHarness(t)
	runID, _, frames, stop := h.start(`{"agent":"writer","interactive":true,"wake_on_child_end":true,"segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`)
	defer stop()
	h.waitFrame(frames, "awaiting_input")
	run, err := h.st.GetRun(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	rec, ok := decodeRunConfig(run.RunConfig)
	if !ok || rec.WakeOnChildEnd == nil || !*rec.WakeOnChildEnd {
		t.Fatalf("run_config wake_on_child_end = %v, want true kept for resume", rec.WakeOnChildEnd)
	}
	if !wakeArmed(rec) {
		t.Error("a resume would read the run as unarmed")
	}
	if !h.srv.wakeOnChildEndNowFn(runID, false)(context.Background()) {
		t.Error("the park's read of the record says unarmed")
	}
	if b, _ := json.Marshal(runConfigRecord{WakeOnChildEnd: reviewRecord(false)}); strings.Contains(string(b), "wake_on_child_end") {
		t.Errorf("an unarmed run's record = %s, want no wake_on_child_end", b)
	}
}

// RFC IA: a retune arms the wake on a running interactive run; the record
// holds it and the next park reads it.
func TestRetune_ArmsWakeOnChildEnd(t *testing.T) {
	h := newReviewHarness(t)
	runID, _, frames, stop := h.start(`{"agent":"writer","interactive":true,"segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`)
	defer stop()
	h.waitFrame(frames, "awaiting_input")
	if h.srv.wakeOnChildEndNowFn(runID, false)(context.Background()) {
		t.Fatal("a run started without the option reads as armed")
	}
	resp, err := h.ts.Client().Post(h.ts.URL+"/v1/runs/"+runID+"/retune", "application/json", strings.NewReader(`{"wake_on_child_end":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("retune status = %d", resp.StatusCode)
	}
	if !h.srv.wakeOnChildEndNowFn(runID, false)(context.Background()) {
		t.Error("after the retune the park still reads the run as unarmed")
	}
	w := runOverridesWire{WakeOnChildEnd: reviewRecord(true)}
	if w.isZero() {
		t.Error("a retune of wake_on_child_end alone reads as empty")
	}
	if got := strings.Join(w.setFields(), ","); got != "wake_on_child_end" {
		t.Errorf("retune fields = %q, want wake_on_child_end", got)
	}
}
