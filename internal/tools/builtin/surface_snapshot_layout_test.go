package builtin

import (
	"encoding/json"
	"testing"
)

// layoutActionTree holds two open dialogs over a tabs and a section.
const layoutActionTree = `{"id":"s1","type":"screen","children":[
  {"id":"views","type":"tabs","label":"Views","on":{"change":{"event":"tab"}},"children":[
    {"id":"list","type":"text","label":"List","text":"the list"},
    {"id":"map","type":"text","label":"Map","text":"the map"}]},
  {"id":"more","type":"section","title":"More","children":[{"id":"inner","type":"button","label":"Inner","on":{"press":{"event":"inner"}}}]},
  {"id":"d2","type":"dialog","title":"Under","open":true,"on":{"dismiss":{"event":"d2_closed"}}},
  {"id":"d","type":"dialog","title":"Top","open":true,"on":{"dismiss":{"event":"d_closed"}}}
]}`

// RFC IE §4.9 over §A5.4: a tap reaches a layout node where a person taps
// it (a dialog's close button, a tabs' panel by its tab, a section by its
// title row) and Escape closes the dialog on top. Each dismiss comes back
// checked, with the core's close of the dialog as its reaction; a tap
// under an open dialog is covered.
func TestSurfaceSnapshot_ActsOnTheLayoutNodes(t *testing.T) {
	f, _, ctx := snapshotFixture(t)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","title":"Board","tree":`+layoutActionTree+`}`)
	res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board","width":500,"height":700,"actions":[
	  {"tap":"list"},
	  {"tap":"d"},
	  {"key":"Escape"},
	  {"tap":"map"},
	  {"tap":"more"},
	  {"tap":"inner"}]}`)
	if res.IsError {
		t.Fatalf("snapshot: %s", res.Text)
	}
	var out struct {
		Actions []map[string]any `json:"actions"`
		Events  []map[string]any `json:"events"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatal(err)
	}
	t.Logf("result: %s", res.Text)
	// The first tap is under both dialogs: covered, and the steps stop.
	if len(out.Actions) != 1 || out.Actions[0]["ok"] != false || out.Actions[0]["reason"] != "covered" {
		t.Fatalf("a tap under an open dialog: actions = %v", out.Actions)
	}

	res = f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board","width":500,"height":700,"actions":[
	  {"tap":"d"},
	  {"key":"Escape"},
	  {"tap":"map"},
	  {"tap":"more"},
	  {"tap":"inner"}]}`)
	if res.IsError {
		t.Fatalf("snapshot: %s", res.Text)
	}
	out.Actions, out.Events = nil, nil
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatal(err)
	}
	t.Logf("result: %s", res.Text)
	if len(out.Actions) != 5 {
		t.Fatalf("actions = %v", out.Actions)
	}
	for _, a := range out.Actions {
		if a["ok"] != true {
			t.Errorf("a step failed: %v", a)
		}
	}
	type ev struct{ node, name, value, check, then, valueLabel string }
	var got []ev
	for _, e := range out.Events {
		v, _ := json.Marshal(e["value"])
		s := func(k string) string { x, _ := e[k].(string); return x }
		got = append(got, ev{s("node"), s("name"), string(v), s("check"), s("then"), s("value_label")})
	}
	want := []ev{
		{"d", "d_closed", "null", "ok", "applied_locally", ""},
		{"d2", "d2_closed", "null", "ok", "applied_locally", ""},
		{"views", "tab", "1", "ok", "none", "Map"},
		{"inner", "inner", "null", "ok", "none", ""},
	}
	if len(got) != len(want) {
		t.Fatalf("events = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}
