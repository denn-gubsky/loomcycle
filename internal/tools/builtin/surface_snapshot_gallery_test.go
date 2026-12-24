package builtin

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// A row gallery's tiles run past the edge by design, so a snapshot reports
// no overflow for them; a tap on one of its images enlarges it (RFC IR
// §4.3), after which the page beneath is covered until Escape.
func TestSurfaceSnapshot_ARowGallery(t *testing.T) {
	f, _, ctx := snapshotFixture(t)
	var kids []string
	for i := range 8 {
		kids = append(kids, fmt.Sprintf(`{"id":"p%d","type":"image","emoji":"x","alt":"P%d"}`, i, i))
	}
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","title":"Board","tree":{"id":"s1","type":"screen","children":[
	  {"id":"g","type":"gallery","layout":"row","children":[`+strings.Join(kids, ",")+`]},
	  {"id":"pay","type":"button","label":"Pay","on":{"press":{"event":"pay"}}}]}}`)
	snap := func(actions string) (out struct {
		Notices []map[string]any `json:"notices"`
		Actions []map[string]any `json:"actions"`
	}) {
		t.Helper()
		res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board","width":500,"height":700,"actions":[`+actions+`]}`)
		if res.IsError {
			t.Fatalf("snapshot: %s", res.Text)
		}
		if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
			t.Fatal(err)
		}
		for _, n := range out.Notices {
			if n["kind"] == "overflow_x" {
				t.Errorf("notice %v", n)
			}
		}
		return out
	}
	if out := snap(`{"tap":"p6"},{"key":"Escape"},{"tap":"pay"}`); len(out.Actions) != 3 || out.Actions[0]["ok"] != true || out.Actions[2]["ok"] != true {
		t.Errorf("enlarge, close, press: %v", out.Actions)
	}
	if out := snap(`{"tap":"p6"},{"tap":"p1"}`); len(out.Actions) != 2 || out.Actions[0]["ok"] != true || out.Actions[1]["reason"] != "covered" {
		t.Errorf("a tap under the enlarged picture: %v", out.Actions)
	}
}
