package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
)

// listsActionTree holds a bound list, a selectable table and a rating a
// snapshot's steps act on.
const listsActionTree = `{"id":"s1","type":"screen","children":[
  {"id":"inbox","type":"list","label":"Inbox","from":{"items":"/inbox"},"on":{"action":{"event":"act"}},
   "items":[{"key":"loading","title":"Loading","actions":[{"name":"open","label":"Open"}]}]},
  {"id":"orders","type":"table","columns":[{"key":"id","label":"Order"}],"row_key":"id","selectable":"multi",
   "sort":{"key":"id","dir":"desc"},"on":{"select":{"event":"picked"}},"rows":[{"id":"o1"},{"id":"o2"},{"id":"o3"}]},
  {"id":"stars","type":"rating","label":"Rate","allow_half":true,"on":{"change":{"event":"rate"}}}
]}`

const listsActionData = `[{"key":"m7","title":"Invoice 7","actions":[{"name":"archive","label":"Archive"}]}]`

// RFC IE §4.9 over §A5.5 and §A5.6: select picks a table's row by its key
// wherever the page's sort put it, and tap reaches a list item's action by
// {key, action} (a bound list's item, from the data model) and a rating's
// star by its value. Each event comes back checked as the intake checks it.
func TestSurfaceSnapshot_ActsOnListsTablesAndRatings(t *testing.T) {
	f, _, ctx := snapshotFixture(t)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","title":"Board","tree":`+listsActionTree+`}`)
	f.surfaceOK(t, ctx, `{"op":"data","workspace":"board","ops":[{"op":"set","path":"/inbox","value":`+listsActionData+`}]}`)
	// Two short snapshots: each runs within the driver's time on a slow
	// runner.
	listsSnapshot(t, f, ctx, `{"select":{"node":"orders","value":"o1"}},{"select":{"node":"orders","value":"o3"}}`, []listsEvent{
		{"orders", `["o1"]`, "ok", ""},
		{"orders", `["o1","o3"]`, "ok", ""},
	})
	listsSnapshot(t, f, ctx, `{"tap":{"node":"inbox","key":"m7","action":"archive"}},{"tap":{"node":"stars","value":3.5}}`, []listsEvent{
		{"inbox", `{"action":"archive","key":"m7"}`, "ok", "Archive: Invoice 7"},
		{"stars", `3.5`, "ok", ""},
	})
}

type listsEvent struct{ node, value, check, valueLabel string }

// listsSnapshot takes one snapshot with actions, each of which must succeed
// and send one event, and compares the events with want.
func listsSnapshot(t *testing.T, f *fluidFixture, ctx context.Context, actions string, want []listsEvent) {
	t.Helper()
	res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board","width":500,"height":900,"actions":[`+actions+`]}`)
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
	if len(out.Actions) != len(want) {
		t.Fatalf("actions = %v", out.Actions)
	}
	for _, a := range out.Actions {
		if a["ok"] != true {
			t.Errorf("a step failed: %v", a)
		}
	}
	var got []listsEvent
	for _, e := range out.Events {
		v, _ := json.Marshal(e["value"])
		s := func(k string) string { x, _ := e[k].(string); return x }
		got = append(got, listsEvent{s("node"), string(v), s("check"), s("value_label")})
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

// What a select or tap on the new controls refuses before any browser
// starts: a row, an item or an action the core does not hold (the tree's
// placeholder of a bound list included), a value off a rating's grid, and
// a tap object of the wrong shape.
func TestSurfaceSnapshot_ListActionsRefused(t *testing.T) {
	f := newFluidFixture(t)
	d := &driverSnapshotter{t: t}
	f.surface.Snapshotter = d
	f.surface.Config.Snapshot = config.WorkspaceSurfaceSnapshot{Enabled: true, MaxHeightPx: 4000, MaxPerMinute: 100}
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"board"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":`+listsActionTree+`}`)
	f.surfaceOK(t, ctx, `{"op":"data","workspace":"board","ops":[{"op":"set","path":"/inbox","value":`+listsActionData+`}]}`)
	for _, a := range []string{
		`{"select":{"node":"orders","value":"o9"}}`,
		`{"select":{"node":"orders","value":["o1"]}}`,
		`{"tap":{"node":"inbox","key":"loading","action":"open"}}`,
		`{"tap":{"node":"inbox","key":"m7","action":"open"}}`,
		`{"tap":{"node":"inbox","key":"m7"}}`,
		`{"tap":{"node":"inbox","key":"m7","action":"archive","value":1}}`,
		`{"tap":{"node":"stars","value":5.5}}`,
		`{"tap":{"node":"stars","value":0}}`,
		`{"tap":{"node":"orders","value":"o1"}}`,
		`{"tap":{"value":1}}`,
	} {
		if res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board","actions":[`+a+`]}`); refusalClass(res) != "invalid_argument" {
			t.Errorf("%s: %s", a, res.Text)
		}
	}
	if d.calls != 0 {
		t.Errorf("a refused action list reached the browser %d times", d.calls)
	}
}

// RFC HM D38: the snapshot's check of an event reports what the intake
// answers. A select or action naming a well-formed key of a row the data
// model no longer holds is stale, as a node gone from the tree is; a
// malformed value stays a refusal of its form.
func TestSnapshotEvents_ARowTheDataDroppedChecksStale(t *testing.T) {
	tr, err := fluid.ParseTree([]byte(`{"rev":2,"root":` + listsActionTree + `}`))
	if err != nil {
		t.Fatal(err)
	}
	d, err := fluid.NewData(json.RawMessage(`{"inbox":`+listsActionData+`}`), fluid.DataOptions{})
	if err != nil {
		t.Fatal(err)
	}
	post := func(step int, body string) workspace.SnapshotPost {
		return workspace.SnapshotPost{Step: step, Path: "/s/_fluid/event", Body: body}
	}
	events, _ := snapshotEvents(tr, d, []workspace.SnapshotPost{
		post(0, `{"node":"inbox","name":"act","value":{"key":"loading","action":"open"}}`),
		post(1, `{"node":"orders","name":"picked","value":["o1","o9"]}`),
		post(2, `{"node":"gone","name":"act"}`),
		post(3, `{"node":"orders","name":"picked","value":["o1","o1"]}`),
		post(4, `{"node":"inbox","name":"act","value":{"key":"m7","action":"archive"}}`),
	})
	want := []string{"stale: ", "stale: ", "stale: ", "fluid: invalid", "ok"}
	if len(events) != len(want) {
		t.Fatalf("events = %v", events)
	}
	for i, prefix := range want {
		check, _ := events[i]["check"].(string)
		if !strings.HasPrefix(check, prefix) {
			t.Errorf("event %d check = %q, want prefix %q", i, check, prefix)
		}
	}
}
