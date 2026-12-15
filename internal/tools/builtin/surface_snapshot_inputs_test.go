package builtin

import (
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// inputsActionTree holds the form inputs of RFC HM Amendment 5 a snapshot's
// steps act on.
const inputsActionTree = `{"id":"s1","type":"screen","children":[
  {"id":"kind","type":"choices","label":"Kind","display":"dropdown","bind":"kind","options":[{"value":"cat","label":"Cat"},{"value":"dog","label":"Dog"}],"on":{"change":{"event":"kind"}}},
  {"id":"tags","type":"choices","label":"Tags","display":"dropdown","multiple":true,"options":[{"value":"a"},{"value":"b"},{"value":"c"}],"on":{"change":{"event":"tags"}}},
  {"id":"essay","type":"text_input","label":"Essay","multiline":true,"bind":"essay","on":{"change":{"event":"essay"}}},
  {"id":"w","type":"number_input","label":"Weight","min":0,"max":10,"step":0.5,"bind":"w","on":{"submit":{"event":"w"}}},
  {"id":"day","type":"date_input","label":"Day","min":"2026-01-01","bind":"day","on":{"change":{"event":"day"}}},
  {"id":"at","type":"date_input","label":"At","mode":"time","bind":"at","on":{"change":{"event":"at"}}}
]}`

// RFC IE §4.9 over §A5.3: select picks a dropdown's option (opening its
// picker, or with the toggle key in a list box), and type fills a number, a
// date part by part, and a multi-line field. Each event comes back checked
// as the intake would check it, a date's with the page's zone. A date is
// sent when the person leaves it (Tab) or once it holds still (the wait).
func TestSurfaceSnapshot_ActsOnTheFormInputs(t *testing.T) {
	f, _, ctx := snapshotFixture(t)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","title":"Board","tree":`+inputsActionTree+`}`)
	res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board","width":500,"height":900,"actions":[
	  {"select":{"node":"kind","value":"dog"}},
	  {"select":{"node":"tags","value":"a"}},
	  {"select":{"node":"tags","value":"c"}},
	  {"type":{"node":"essay","text":"one\ntwo"}},{"key":"Tab"},
	  {"type":{"node":"w","text":"2.5"}},{"key":"Enter"},
	  {"type":{"node":"day","text":"2026-12-15"}},{"key":"Tab"},
	  {"type":{"node":"at","text":"21:30"}},{"wait_ms":1200}]}`)
	if res.IsError {
		t.Fatalf("snapshot: %s", res.Text)
	}
	var out struct {
		Actions []map[string]any `json:"actions"`
		Events  []map[string]any `json:"events"`
		State   map[string]any   `json:"state"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatal(err)
	}
	t.Logf("result: %s", res.Text)
	if len(out.Actions) != 11 {
		t.Fatalf("actions = %v", out.Actions)
	}
	for _, a := range out.Actions {
		if a["ok"] != true {
			t.Errorf("a step failed: %v", a)
		}
	}
	type ev struct {
		node, check string
		value       string
		tz          bool
	}
	var got []ev
	for _, e := range out.Events {
		v, _ := json.Marshal(e["value"])
		_, tz := e["tz"]
		check, _ := e["check"].(string)
		got = append(got, ev{e["node"].(string), check, string(v), tz})
	}
	want := []ev{
		{"kind", "ok", `"dog"`, false},
		{"tags", "ok", `["a"]`, false},
		{"tags", "ok", `["a","c"]`, false},
		{"essay", "ok", `"one\ntwo"`, false},
		{"w", "ok", `2.5`, false},
		{"day", "ok", `"2026-12-15"`, true},
		{"at", "ok", `"21:30"`, true},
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

// What a type or select step on the new inputs refuses before any browser
// starts: a date in another form, or out of its range.
func TestSurfaceSnapshot_FormInputActionsRefused(t *testing.T) {
	f := newFluidFixture(t)
	d := &driverSnapshotter{t: t}
	f.surface.Snapshotter = d
	f.surface.Config.Snapshot = config.WorkspaceSurfaceSnapshot{Enabled: true, MaxHeightPx: 4000, MaxPerMinute: 100}
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"board"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":`+inputsActionTree+`}`)
	for _, a := range []string{
		`{"type":{"node":"day","text":"15.12.2026"}}`,
		`{"type":{"node":"day","text":"2025-12-15"}}`,
		`{"type":{"node":"day","text":"2026-02-30"}}`,
		`{"type":{"node":"at","text":"9:30"}}`,
		`{"select":{"node":"kind","value":"cow"}}`,
	} {
		if res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board","actions":[`+a+`]}`); refusalClass(res) != "invalid_argument" {
			t.Errorf("%s: %s", a, res.Text)
		}
	}
	if d.calls != 0 {
		t.Errorf("a refused action list reached the browser %d times", d.calls)
	}
}
