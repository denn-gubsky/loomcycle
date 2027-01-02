package http

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
)

// dialogTree holds two open dialogs: one whose dismiss carries no then,
// and one whose then marks a status line, and a tabs that sends its switch.
const dialogTree = `{"rev":5,"root":{"id":"s1","type":"screen","children":[
  {"id":"ask","type":"dialog","title":"Sure?","open":true,"on":{"dismiss":{"event":"ask_closed","wake":true}},"children":[
    {"id":"q","type":"text","text":"Delete the draft?"}]},
  {"id":"note","type":"dialog","open":true,"on":{"dismiss":{"event":"note_closed","then":[
    {"op":"update","id":"status","props":{"text":"dismissed"}}]}}},
  {"id":"views","type":"tabs","label":"Views","on":{"change":{"event":"tab"}},"children":[
    {"id":"list","type":"text","label":"List","text":"l"},
    {"id":"map","type":"text","label":"Map","text":"m"}]},
  {"id":"status","type":"text","text":"open"}
]}}`

func storedOpen(t *testing.T, tr fluid.Tree, id string) bool {
	t.Helper()
	n := fluid.FindNode(tr, id)
	if n == nil {
		t.Fatalf("no node %q", id)
	}
	var open bool
	_ = json.Unmarshal(n.Props["open"], &open)
	return open
}

// RFC HM Amendment 5, D30 (Q7): the person closed a dialog, so the core
// closes it in the stored tree before it publishes the dismiss, and the
// event carries the revision the person acted on. With no then the close
// is the core's; with a then the then applies too, in the same revision.
func TestFluidSurface_ADismissedDialogIsClosedInTheStoredTree(t *testing.T) {
	f := surfaceExposureOf(t, true, dialogTree, `{"from": "app", "wake": true}`)
	w := f.postAs(alice, intakeEvent, "application/json", `{"node":"ask","name":"ask_closed"}`)
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"reaction":"applied"`) {
		t.Fatalf("a dismiss: %d %s", w.Code, w.Body)
	}
	tr := f.storedTree(t)
	if tr.Rev != 6 || storedOpen(t, tr, "ask") || !storedOpen(t, tr, "note") {
		t.Fatalf("stored: rev %d, ask open %v, note open %v; want 6, false, true", tr.Rev, storedOpen(t, tr, "ask"), storedOpen(t, tr, "note"))
	}
	ev := f.surfaceMessages(t, "events")
	if len(ev) != 1 || canonJSON(t, ev[0].Payload) != canonJSON(t, `{"fluid":1,"kind":"event","rev":5,"node":"ask","name":"ask_closed"}`) {
		t.Fatalf("events = %+v", ev)
	}

	// The then path: the then marks the status, the core closes the
	// dialog the then left open; one revision.
	w = f.postAs(alice, intakeEvent, "application/json", `{"node":"note","name":"note_closed"}`)
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"reaction":"applied"`) {
		t.Fatalf("a dismiss with a then: %d %s", w.Code, w.Body)
	}
	tr = f.storedTree(t)
	var status string
	_ = json.Unmarshal(fluid.FindNode(tr, "status").Props["text"], &status)
	if tr.Rev != 7 || storedOpen(t, tr, "note") || status != "dismissed" {
		t.Fatalf("stored: rev %d, note open %v, status %q; want 7, false, dismissed", tr.Rev, storedOpen(t, tr, "note"), status)
	}
	in := f.surfaceMessages(t, "input")
	if len(in) != 1 || canonJSON(t, in[0].Payload) != canonJSON(t, `{"fluid":1,"kind":"event","rev":6,"node":"note","name":"note_closed"}`) {
		t.Fatalf("input = %+v", in)
	}

	// A dismiss with a value is not one the page could have sent.
	if w := f.postAs(alice, intakeEvent, "application/json", `{"node":"ask","name":"ask_closed","value":true}`); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("a dismiss with a value: %d %s, want 422", w.Code, w.Body)
	}
}

// A tab switch is published with the chosen panel's index and, from the
// tree, its label; an index past the panels is refused and nothing moves.
func TestFluidSurface_PublishesTheTabSwitchWithThePanelsLabel(t *testing.T) {
	f := surfaceExposureOf(t, true, dialogTree, `{"from": "app", "wake": true}`)
	if w := f.postAs(alice, intakeEvent, "application/json", `{"node":"views","name":"tab","value":1}`); w.Code != http.StatusAccepted {
		t.Fatalf("a tab switch: %d %s", w.Code, w.Body)
	}
	if w := f.postAs(alice, intakeEvent, "application/json", `{"node":"views","name":"tab","value":2}`); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("a tab past the panels: %d %s, want 422", w.Code, w.Body)
	}
	in := f.surfaceMessages(t, "input")
	want := `{"fluid":1,"kind":"event","rev":5,"node":"views","name":"tab","value":1,"label":"Views","value_label":"Map"}`
	if len(in) != 1 || canonJSON(t, in[0].Payload) != canonJSON(t, want) {
		t.Fatalf("input = %+v, want %s", in, want)
	}
	if tr := f.storedTree(t); tr.Rev != 5 {
		t.Errorf("a tab switch moved the stored tree to rev %d", tr.Rev)
	}
}
