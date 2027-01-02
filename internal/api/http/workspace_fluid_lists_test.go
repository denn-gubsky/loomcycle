package http

import (
	"net/http"
	"strings"
	"testing"
)

// boundListTree holds a list and a selectable table whose rows the data
// model gives; the tree holds only placeholders.
const boundListTree = `{"rev":3,"root":{"id":"s1","type":"screen","children":[
  {"id":"inbox","type":"list","label":"Inbox","from":{"items":"/inbox"},"on":{"action":{"event":"act"}},
   "items":[{"key":"loading","title":"Loading","actions":[{"name":"open","label":"Open"}]}]},
  {"id":"orders","type":"table","columns":[{"key":"id"}],"row_key":"id","selectable":"multi",
   "from":{"rows":"/orders"},"on":{"select":{"event":"picked"}},"rows":[]}
]}}`

// RFC HM Amendment 5, D31 (Q8): an event of a bound list or table names a
// row the data model holds when the event comes, as the page drew it; a
// key only the tree's placeholder holds, or one no longer in the model, is
// answered 409 stale (D38: the page drew rows the data has since dropped,
// so it drops the event quietly), a malformed key or an undeclared action
// 422 invalid_event, and nothing is published.
func TestFluidSurface_ABoundListsEventIsCheckedAgainstTheDataModel(t *testing.T) {
	f := surfaceExposureOf(t, true, boundListTree, `{"from": "app", "wake": true}`)
	data := `{"rev":4,"values":{"inbox":[{"key":"m7","title":"Invoice 7","actions":[{"name":"archive","label":"Archive"}]}],
	  "orders":[{"id":"o1"},{"id":"o2"}]}}`
	f.setData(t, nil, &data)

	if w := f.postAs(alice, intakeEvent, "application/json", `{"node":"inbox","name":"act","value":{"key":"m7","action":"archive"}}`); w.Code != http.StatusAccepted {
		t.Fatalf("a bound item's action: %d %s", w.Code, w.Body)
	}
	if w := f.postAs(alice, intakeEvent, "application/json", `{"node":"orders","name":"picked","value":["o2","o1"]}`); w.Code != http.StatusAccepted {
		t.Fatalf("a bound table's select: %d %s", w.Code, w.Body)
	}
	for _, body := range []string{
		`{"node":"inbox","name":"act","value":{"key":"loading","action":"open"}}`,
		`{"node":"inbox","name":"act","value":{"key":"m8","action":"archive"}}`,
		`{"node":"orders","name":"picked","value":["o3"]}`,
	} {
		if w := f.postAs(alice, intakeEvent, "application/json", body); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"stale"`) {
			t.Errorf("%s: %d %s, want 409 stale", body, w.Code, w.Body)
		}
	}
	for _, body := range []string{
		`{"node":"inbox","name":"act","value":{"key":"m7","action":"delete"}}`,
		`{"node":"inbox","name":"act","value":{"key":"bad key","action":"archive"}}`,
		`{"node":"orders","name":"picked","value":[true]}`,
		`{"node":"orders","name":"picked","value":["o1","o1"]}`,
	} {
		if w := f.postAs(alice, intakeEvent, "application/json", body); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), `"invalid_event"`) {
			t.Errorf("%s: %d %s, want 422 invalid_event", body, w.Code, w.Body)
		}
	}
	in := f.surfaceMessages(t, "input")
	want := []string{
		`{"fluid":1,"kind":"event","rev":3,"node":"inbox","name":"act","value":{"key":"m7","action":"archive"},"label":"Inbox","value_label":"Archive: Invoice 7"}`,
		`{"fluid":1,"kind":"event","rev":3,"node":"orders","name":"picked","value":["o2","o1"]}`,
	}
	if len(in) != len(want) {
		t.Fatalf("input = %+v, want %d messages", in, len(want))
	}
	for i := range want {
		if canonJSON(t, in[i].Payload) != canonJSON(t, want[i]) {
			t.Errorf("input[%d] = %s, want %s", i, in[i].Payload, want[i])
		}
	}

	// The model moves on between the draw and the click: a row it no
	// longer holds is stale, not the person's mistake (D38).
	next := `{"rev":5,"values":{"inbox":[],"orders":[{"id":"o1"}]}}`
	f.setData(t, &data, &next)
	for _, body := range []string{
		`{"node":"orders","name":"picked","value":["o2"]}`,
		`{"node":"orders","name":"picked","value":["o1","o2"]}`,
		`{"node":"inbox","name":"act","value":{"key":"m7","action":"archive"}}`,
	} {
		if w := f.postAs(alice, intakeEvent, "application/json", body); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"stale"`) {
			t.Errorf("a row the model dropped, %s: %d %s, want 409 stale", body, w.Code, w.Body)
		}
	}
	if in := f.surfaceMessages(t, "input"); len(in) != len(want) {
		t.Errorf("a stale event was published: input = %+v", in)
	}
}
