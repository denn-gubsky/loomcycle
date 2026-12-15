package fluid

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// items is a list's items: n of them, each with one action "open".
func items(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf(`{"key":"k%d","title":"Item %d","actions":[{"name":"open","label":"Open"}]}`, i, i)
	}
	return `[` + strings.Join(parts, ",") + `]`
}

// RFC HM Amendment 5, §A5.5 and §A5.6: what the catalog refuses of a list,
// a table's sort and select, a rating and a stepper.
func TestParseNode_RefusesDataAndFeedbackPropsOutsideTheirRules(t *testing.T) {
	long := strings.Repeat("x", MaxLabel+1)
	cases := []struct{ name, raw, want string }{
		{"list items not an array", `{"id":"l","type":"list","items":{}}`, "items must be an array"},
		{"list over 500 items", `{"id":"l","type":"list","items":` + items(501) + `}`, "at most 500"},
		{"item without a key", `{"id":"l","type":"list","items":[{"title":"a"}]}`, "needs a key"},
		{"item key with a space", `{"id":"l","type":"list","items":[{"key":"a b","title":"a"}]}`, "needs a key"},
		{"item key too long", `{"id":"l","type":"list","items":[{"key":"` + strings.Repeat("k", 65) + `","title":"a"}]}`, "needs a key"},
		{"two items of a key", `{"id":"l","type":"list","items":[{"key":"a","title":"a"},{"key":"a","title":"b"}]}`, `two items have the key "a"`},
		{"item without a title", `{"id":"l","type":"list","items":[{"key":"a"}]}`, "needs a title"},
		{"item title too long", `{"id":"l","type":"list","items":[{"key":"a","title":"` + long + `"}]}`, "needs a title"},
		{"item subtitle a number", `{"id":"l","type":"list","items":[{"key":"a","title":"a","subtitle":3}]}`, "subtitle"},
		{"item unknown field", `{"id":"l","type":"list","items":[{"key":"a","title":"a","href":"x"}]}`, "not href"},
		{"item over 4 actions", `{"id":"l","type":"list","items":[{"key":"a","title":"a","actions":[{"name":"a","label":"a"},{"name":"b","label":"b"},{"name":"c","label":"c"},{"name":"d","label":"d"},{"name":"e","label":"e"}]}]}`, "at most 4"},
		{"action name upper case", `{"id":"l","type":"list","items":[{"key":"a","title":"a","actions":[{"name":"Open","label":"Open"}]}]}`, "name is not a-z"},
		{"action without a label", `{"id":"l","type":"list","items":[{"key":"a","title":"a","actions":[{"name":"open"}]}]}`, "label is not text"},
		{"action named twice", `{"id":"l","type":"list","items":[{"key":"a","title":"a","actions":[{"name":"open","label":"A"},{"name":"open","label":"B"}]}]}`, "twice"},
		{"action variant unknown", `{"id":"l","type":"list","items":[{"key":"a","title":"a","actions":[{"name":"open","label":"A","variant":"huge"}]}]}`, "variant"},
		{"action unknown field", `{"id":"l","type":"list","items":[{"key":"a","title":"a","actions":[{"name":"open","label":"A","then":[]}]}]}`, "takes name, label and variant"},
		{"list has no press", `{"id":"l","type":"list","on":{"press":{"event":"x"}}}`, "no gesture"},
		{"list cannot bind", `{"id":"l","type":"list","bind":"x"}`, "cannot bind"},
		{"list binds only items", `{"id":"l","type":"list","from":{"label":"/l"}}`, "cannot bind"},
		{"table sortable not bool", `{"id":"t","type":"table","columns":[{"key":"a"}],"sortable":"yes"}`, "sortable must be a boolean"},
		{"table selectable unknown", `{"id":"t","type":"table","columns":[{"key":"a"}],"row_key":"a","selectable":"all"}`, "single, multi"},
		{"table selectable without row_key", `{"id":"t","type":"table","columns":[{"key":"a"}],"selectable":"single"}`, "needs row_key"},
		{"table select without selectable", `{"id":"t","type":"table","columns":[{"key":"a"}],"row_key":"a","on":{"select":{"event":"x"}}}`, "only a selectable table"},
		{"table cannot bind", `{"id":"t","type":"table","columns":[{"key":"a"}],"bind":"x"}`, "cannot bind"},
		{"rating max under 3", `{"id":"r","type":"rating","max":2}`, "from 3 to 10"},
		{"rating max over 10", `{"id":"r","type":"rating","max":11}`, "from 3 to 10"},
		{"rating max not whole", `{"id":"r","type":"rating","max":4.5}`, "from 3 to 10"},
		{"rating value over max", `{"id":"r","type":"rating","value":6}`, "from 0 to its max"},
		{"rating half without allow_half", `{"id":"r","type":"rating","value":2.5}`, "steps of 1"},
		{"rating value a string", `{"id":"r","type":"rating","value":"3"}`, "from 0 to its max"},
		{"rating allow_half not bool", `{"id":"r","type":"rating","allow_half":1}`, "allow_half must be a boolean"},
		{"rating has no press", `{"id":"r","type":"rating","on":{"press":{"event":"x"}}}`, "no gesture"},
		{"stepper without steps", `{"id":"p","type":"stepper"}`, "2 to 12 labels"},
		{"stepper one step", `{"id":"p","type":"stepper","steps":["a"]}`, "2 to 12 labels"},
		{"stepper over 12 steps", `{"id":"p","type":"stepper","steps":["1","2","3","4","5","6","7","8","9","10","11","12","13"]}`, "2 to 12 labels"},
		{"stepper empty step", `{"id":"p","type":"stepper","steps":["a",""]}`, "step 1's label"},
		{"stepper current past its steps", `{"id":"p","type":"stepper","steps":["a","b"],"current":2}`, "index of one of its 2 steps"},
		{"stepper current not whole", `{"id":"p","type":"stepper","steps":["a","b"],"current":0.5}`, "index of one"},
		{"stepper has no gesture", `{"id":"p","type":"stepper","steps":["a","b"],"on":{"change":{"event":"x"}}}`, "no gesture"},
		{"stepper cannot bind", `{"id":"p","type":"stepper","steps":["a","b"],"bind":"x"}`, "cannot bind"},
	}
	for _, c := range cases {
		_, err := ParseNode([]byte(c.raw))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to say %q", c.name, err, c.want)
		}
	}
	for _, raw := range []string{
		`{"id":"l","type":"list"}`,
		`{"id":"l","type":"list","label":"Inbox","items":` + items(500) + `,"on":{"action":{"event":"act"}}}`,
		`{"id":"l","type":"list","items":[{"key":"a:1.b-c_d","title":"a","subtitle":"s","badge":"new","actions":[{"name":"open","label":"Open","variant":"danger"}]}]}`,
		`{"id":"l","type":"list","from":{"items":"/inbox"}}`,
		`{"id":"t","type":"table","columns":[{"key":"a"}],"sortable":false}`,
		`{"id":"t","type":"table","columns":[{"key":"a"}],"row_key":"a","selectable":"multi","on":{"select":{"event":"pick"}}}`,
		`{"id":"r","type":"rating"}`,
		`{"id":"r","type":"rating","max":10,"value":7.5,"allow_half":true,"bind":"stars","size":"lg","on":{"change":{"event":"rate"}}}`,
		`{"id":"r","type":"rating","value":0}`,
		`{"id":"p","type":"stepper","steps":["Cart","Pay","Done"],"current":2}`,
		`{"id":"p","type":"stepper","steps":["Cart","Pay"],"from":{"current":"/step"}}`,
	} {
		if _, err := ParseNode([]byte(raw)); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

// dataTree is a screen with a list, a bound list, single- and multi-select
// tables (one bound), and a rating.
const dataTree = `{"id":"s1","type":"screen","children":[
  {"id":"inbox","type":"list","label":"Inbox","on":{"action":{"event":"act","wake":true}},"items":[
    {"key":"m1","title":"Invoice 12","actions":[{"name":"open","label":"Open"},{"name":"archive","label":"Archive"}]},
    {"key":"m2","title":"Lunch?"}]},
  {"id":"feed","type":"list","on":{"action":{"event":"feed_act"}},"from":{"items":"/feed"},
   "items":[{"key":"placeholder","title":"Loading","actions":[{"name":"open","label":"Open"}]}]},
  {"id":"one","type":"table","columns":[{"key":"id"},{"key":"name"}],"row_key":"id","selectable":"single",
   "on":{"select":{"event":"pick"}},"rows":[{"id":"a","name":"A"},{"id":7,"name":"Seven"},{"name":"no key"},{"id":true,"name":"bool key"}]},
  {"id":"many","type":"table","columns":[{"key":"id"}],"row_key":"id","selectable":"multi",
   "on":{"select":{"event":"picks"}},"rows":[{"id":"a"},{"id":"b"},{"id":"c"}]},
  {"id":"live","type":"table","columns":[{"key":"id"}],"row_key":"id","selectable":"single",
   "on":{"select":{"event":"live_pick"}},"from":{"rows":"/rows"},"rows":[{"id":"stored"}]},
  {"id":"stars","type":"rating","max":4,"allow_half":true,"on":{"change":{"event":"rate"}}},
  {"id":"whole","type":"rating","on":{"change":{"event":"rate_whole"}}}
]}`

// wantNoRow asserts err is D38's stale row: a well-formed key the core no
// longer holds, which the intake answers 409 stale, never ErrInvalid's 422.
func wantNoRow(t *testing.T, err error, substr string) {
	t.Helper()
	if !errors.Is(err, ErrNoRow) || !IsStale(err) {
		t.Fatalf("error %v is not ErrNoRow", err)
	}
	if errors.Is(err, ErrInvalid) {
		t.Fatalf("error %v also wraps ErrInvalid", err)
	}
	if !strings.Contains(err.Error(), substr) {
		t.Fatalf("error %q does not contain %q", err, substr)
	}
}

func event(tr Tree, node, name, value string) error {
	channel := ChannelInput
	if node == "inbox" {
		channel = ChannelEvents
	}
	rest := ""
	if value != "" {
		rest = `,"value":` + value
	}
	return CheckMessage(tr, channel, []byte(`{"fluid":1,"kind":"event","rev":1,"node":"`+node+`","name":"`+name+`"`+rest+`}`))
}

// §A5.5: a list's action names an item the list holds and an action
// declared on that item; its value_label is "<action>: <title>".
func TestCheckMessage_ListActionNamesAHeldItemsDeclaredAction(t *testing.T) {
	tr := rendered(t, dataTree)
	if err := event(tr, "inbox", "act", `{"key":"m1","action":"archive"}`); err != nil {
		t.Errorf("refused a held item's action: %v", err)
	}
	wantNoRow(t, event(tr, "inbox", "act", `{"key":"m9","action":"open"}`), "no item of that key")
	wantInvalid(t, event(tr, "inbox", "act", `{"key":"m2","action":"open"}`), "has no action of that name")
	wantInvalid(t, event(tr, "inbox", "act", `{"key":"m1","action":"delete"}`), "has no action of that name")
	wantInvalid(t, event(tr, "inbox", "act", `{"key":"bad key","action":"open"}`), "an item's key is")
	wantInvalid(t, event(tr, "inbox", "act", `{"key":"m1","action":"open","extra":1}`), "sends {key, action}")
	wantInvalid(t, event(tr, "inbox", "act", `"m1"`), "sends {key, action}")
	wantInvalid(t, event(tr, "inbox", "act", ``), "sends {key, action}")
	if l, vl := EventLabels(tr, "inbox", json.RawMessage(`{"key":"m1","action":"archive"}`)); l != "Inbox" || vl != "Archive: Invoice 12" {
		t.Errorf("labels = %q, %q; want Inbox, Archive: Invoice 12", l, vl)
	}
}

// §A5.5: a table's select is one row's key, or distinct rows' keys for a
// multi-select; a key is text or a number, compared by meaning.
func TestCheckMessage_TableSelectNamesHeldRowsKeys(t *testing.T) {
	tr := rendered(t, dataTree)
	for _, ok := range []error{
		event(tr, "one", "pick", `"a"`),
		event(tr, "one", "pick", `7`),
		event(tr, "one", "pick", `7.0`),
		event(tr, "many", "picks", `["c","a"]`),
		event(tr, "many", "picks", `[]`),
	} {
		if ok != nil {
			t.Errorf("refused: %v", ok)
		}
	}
	wantNoRow(t, event(tr, "one", "pick", `"7"`), "not the key of one of the table's rows")
	wantInvalid(t, event(tr, "one", "pick", `true`), "not a row's key")
	wantInvalid(t, event(tr, "one", "pick", `["a"]`), "not a row's key")
	wantInvalid(t, event(tr, "one", "pick", `null`), "not a row's key")
	wantInvalid(t, event(tr, "many", "picks", `"a"`), "an array of its rows' keys")
	wantInvalid(t, event(tr, "many", "picks", `null`), "an array of its rows' keys")
	wantInvalid(t, event(tr, "many", "picks", `["a","a"]`), "selected twice")
	wantInvalid(t, event(tr, "many", "picks", `["a",true]`), "value 1 is not a row's key")
	wantInvalid(t, event(tr, "many", "picks", `["a","b","c","a"]`), "selected twice")
	wantNoRow(t, event(tr, "many", "picks", `["a","z"]`), "value 1 is not the key")
	// D38: a well-formed selection of rows the table no longer holds all
	// of is stale, however many it names.
	wantNoRow(t, event(tr, "many", "picks", `["a","b","c","d"]`), "value 3 is not the key")
}

// D31 (Q8): a bound list's or table's event names a row the data model
// holds at the moment of the event, not the tree's placeholder rows; where
// the model holds no array there, the tree's own rows are the held ones.
func TestHeldRows_ChecksABoundListAndTableAgainstTheDataModel(t *testing.T) {
	tr := rendered(t, dataTree)
	d, err := NewData(json.RawMessage(`{"feed":[{"key":"f1","title":"From the feed","actions":[{"name":"open","label":"Open"}],"extra":"kept out"},
	  {"key":"bad key","title":"skipped","actions":[{"name":"open","label":"Open"}]}],
	  "rows":[{"id":"r1"},"not a row",{"id":"r2"}]}`), DataOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Against the stored tree only the placeholder is held.
	if err := event(tr, "feed", "feed_act", `{"key":"f1","action":"open"}`); err == nil {
		t.Error("the stored tree's check took a key only the data model holds")
	}
	held := HeldRows(tr, d, "feed")
	if err := event(held, "feed", "feed_act", `{"key":"f1","action":"open"}`); err != nil {
		t.Errorf("a bound list's item from the data model was refused: %v", err)
	}
	wantNoRow(t, event(held, "feed", "feed_act", `{"key":"placeholder","action":"open"}`), "no item of that key")
	wantInvalid(t, event(held, "feed", "feed_act", `{"key":"bad key","action":"open"}`), "an item's key is")
	if _, vl := EventLabels(held, "feed", json.RawMessage(`{"key":"f1","action":"open"}`)); vl != "Open: From the feed" {
		t.Errorf("a bound item's value_label = %q", vl)
	}
	heldTable := HeldRows(tr, d, "live")
	if err := event(heldTable, "live", "live_pick", `"r2"`); err != nil {
		t.Errorf("a bound table's row was refused: %v", err)
	}
	wantNoRow(t, event(heldTable, "live", "live_pick", `"stored"`), "not the key")
	// The tree passed in is left as it was.
	if FindNode(tr, "feed").Props["items"] == nil || strings.Contains(string(FindNode(tr, "feed").Props["items"]), "f1") {
		t.Error("HeldRows changed the tree it was given")
	}
	// No array at the pointer: the tree's own rows.
	empty, _ := NewData(json.RawMessage(`{"feed":"not an array"}`), DataOptions{})
	if err := event(HeldRows(tr, empty, "feed"), "feed", "feed_act", `{"key":"placeholder","action":"open"}`); err != nil {
		t.Errorf("with no array bound, the stored item was refused: %v", err)
	}
	// A node that binds nothing is untouched.
	if got := HeldRows(tr, d, "inbox"); got.Root != tr.Root {
		t.Error("HeldRows copied a tree whose node binds no rows")
	}
}

// §A5.6: a rating sends a number from 0 to its max, in steps of 1 or, with
// allow_half, of 0.5.
func TestCheckMessage_RatingSendsAValueOnItsGrid(t *testing.T) {
	tr := rendered(t, dataTree)
	for _, ok := range []error{event(tr, "stars", "rate", `0`), event(tr, "stars", "rate", `2.5`), event(tr, "stars", "rate", `4`),
		event(tr, "whole", "rate_whole", `5`), event(tr, "whole", "rate_whole", `3.0`)} {
		if ok != nil {
			t.Errorf("refused: %v", ok)
		}
	}
	wantInvalid(t, event(tr, "stars", "rate", `4.5`), "from 0 to 4")
	wantInvalid(t, event(tr, "stars", "rate", `2.25`), "steps of 0.5")
	wantInvalid(t, event(tr, "stars", "rate", `-0.5`), "from 0 to 4")
	wantInvalid(t, event(tr, "whole", "rate_whole", `2.5`), "steps of 1")
	wantInvalid(t, event(tr, "whole", "rate_whole", `"3"`), "from 0 to 5")
	wantInvalid(t, event(tr, "whole", "rate_whole", `1e400`), "from 0 to 5")
}

// RFC IE §4.9 over §A5.5 and §A5.6: the snapshot taps the part a value
// names, by the key the shell writes on it.
func TestSnapshotRowPart_NamesThePartByItsKey(t *testing.T) {
	tr := rendered(t, dataTree)
	cases := []struct{ node, value, part, match string }{
		{"one", `7.0`, "row", `7.0`},
		{"one", `"a"`, "row", `"a"`},
		{"many", `"b"`, "row", `"b"`},
		{"inbox", `{"action":"archive","key":"m1"}`, "action", `["m1","archive"]`},
		{"stars", `2.5`, "star", `2.5`},
	}
	for _, c := range cases {
		part, match, err := SnapshotRowPart(tr, c.node, json.RawMessage(c.value))
		if err != nil || part != c.part || match != c.match {
			t.Errorf("%s %s: part %q match %q err %v; want %q %q", c.node, c.value, part, match, err, c.part, c.match)
		}
	}
	for _, bad := range []struct{ node, value, want string }{
		{"one", `"zz"`, "no row of key"},
		{"inbox", `{"key":"m2","action":"open"}`, "no item's action"},
		{"stars", `0`, "takes a value from 0.5"},
		{"stars", `5`, "takes a value"},
		{"s1", `1`, "this step takes"},
		{"nope", `1`, "no node"},
	} {
		if _, _, err := SnapshotRowPart(tr, bad.node, json.RawMessage(bad.value)); err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%s %s: err = %v, want %q", bad.node, bad.value, err, bad.want)
		}
	}
}

// rowKey is the canonical form keys compare by: 7, 7.0 and 70e-1 are one
// key, 7 and "7" two; a number not read exactly, or beyond float64, and any
// value but text or a number is no key.
func TestRowKey_ComparesByMeaningAndRefusesInexactNumbers(t *testing.T) {
	same := [][]string{{`7`, `7.0`, `70e-1`, `7.000`}, {`"7"`}, {`-0.5`, `-5e-1`}, {`0`, `-0`, `0.0`}}
	keys := map[string]int{}
	for i, group := range same {
		for _, raw := range group {
			k, ok := rowKey(json.RawMessage(raw))
			if !ok {
				t.Fatalf("%s is no key", raw)
			}
			if j, seen := keys[k]; seen && j != i {
				t.Errorf("%s shares key %q with group %d", raw, k, j)
			}
			keys[k] = i
		}
	}
	if len(keys) != len(same) {
		t.Errorf("keys = %v, want one per group", keys)
	}
	for _, raw := range []string{`1e500`, `1` + strings.Repeat("0", 120), `true`, `null`, `[1]`, `{"a":1}`, ``} {
		if k, ok := rowKey(json.RawMessage(raw)); ok {
			t.Errorf("%q read as key %q", raw, k)
		}
	}
}

// A multi-select of MaxTableRows keys is checked in time linear in them:
// each key is read once and looked up, never compared pairwise with the
// others or with each held row. The outcome is asserted always; the time
// bound only when LOOMCYCLE_TEST_SKIP_TIMING is unset.
func TestCheckMessage_LargeMultiSelectIsCheckedLinearly(t *testing.T) {
	rows := make([]string, MaxTableRows)
	picked := make([]string, MaxTableRows)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"id":%d}`, i)
		picked[i] = fmt.Sprintf(`%d.0`, MaxTableRows-1-i)
	}
	tr := rendered(t, `{"id":"s1","type":"screen","children":[{"id":"many","type":"table","columns":[{"key":"id"}],"row_key":"id","selectable":"multi",
	  "on":{"select":{"event":"picks"}},"rows":[`+strings.Join(rows, ",")+`]}]}`)
	list := func(last string) string {
		return `[` + strings.Join(append(append([]string{}, picked[:MaxTableRows-1]...), last), ",") + `]`
	}
	start := time.Now()
	if err := event(tr, "many", "picks", `[`+strings.Join(picked, ",")+`]`); err != nil {
		t.Fatalf("every held row, picked once: %v", err)
	}
	took := time.Since(start)
	wantInvalid(t, event(tr, "many", "picks", list(`5`)), fmt.Sprintf("value %d is selected twice", MaxTableRows-1))
	wantNoRow(t, event(tr, "many", "picks", list(`"x"`)), fmt.Sprintf("value %d is not the key", MaxTableRows-1))
	wantInvalid(t, event(tr, "many", "picks", list(`1e500`)), fmt.Sprintf("value %d is not a row's key", MaxTableRows-1))
	wantInvalid(t, event(tr, "many", "picks", `[`+strings.Join(append(append([]string{}, picked...), `"x"`), ",")+`]`), "more rows than a table holds")
	// Pairwise, 1000 keys is ~500k JSON decodes and comparisons, seconds
	// under -race; linear is a few milliseconds.
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" && took > time.Second {
		t.Errorf("checking %d picked keys took %v", MaxTableRows, took)
	}
}
