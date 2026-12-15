package fluid

import (
	"encoding/json"
	"strings"
	"testing"
)

// RFC HM Amendment 5, §A5.3: what the catalog refuses of the form inputs'
// props, before any tree is stored.
func TestParseNode_RefusesFormInputPropsOutsideTheirRules(t *testing.T) {
	opts := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = `{"value":` + string(rune('0'+i%10)) + `}`
		}
		return `[` + strings.Join(parts, ",") + `]`
	}
	cases := []struct{ name, raw, want string }{
		{"choices display unknown", `{"id":"a","type":"choices","options":[{"value":1}],"display":"wheel"}`, "list, dropdown, segmented"},
		{"choices display not a string", `{"id":"a","type":"choices","options":[{"value":1}],"display":true}`, "list, dropdown, segmented"},
		{"segmented multiple", `{"id":"a","type":"choices","options":[{"value":1}],"display":"segmented","multiple":true}`, "picks one option"},
		{"segmented over 8", `{"id":"a","type":"choices","options":` + opts(9) + `,"display":"segmented"}`, "at most 8"},
		{"toggle display unknown", `{"id":"a","type":"toggle","display":"knob"}`, "switch, checkbox"},
		{"multiline not bool", `{"id":"a","type":"text_input","multiline":"yes"}`, "multiline must be a boolean"},
		{"rows under 2", `{"id":"a","type":"text_input","multiline":true,"rows":1}`, "rows must be 2 to 20"},
		{"rows over 20", `{"id":"a","type":"text_input","multiline":true,"rows":21}`, "rows must be 2 to 20"},
		{"rows not whole", `{"id":"a","type":"text_input","multiline":true,"rows":2.5}`, "rows must be 2 to 20"},
		{"number min not a number", `{"id":"a","type":"number_input","min":"0"}`, "min must be a number"},
		{"number min not below max", `{"id":"a","type":"number_input","min":5,"max":5}`, "min < max"},
		{"number step zero", `{"id":"a","type":"number_input","step":0}`, "step must be a number above 0"},
		{"number step negative", `{"id":"a","type":"number_input","step":-1}`, "step must be a number above 0"},
		{"number required not bool", `{"id":"a","type":"number_input","required":1}`, "required must be a boolean"},
		{"number has no press", `{"id":"a","type":"number_input","on":{"press":{"event":"x"}}}`, "no gesture"},
		{"date mode unknown", `{"id":"a","type":"date_input","mode":"week"}`, "date, time, datetime"},
		{"date min of another form", `{"id":"a","type":"date_input","min":"2026-12-15T10:00"}`, "YYYY-MM-DD"},
		{"date min not a real day", `{"id":"a","type":"date_input","min":"2026-02-30"}`, "YYYY-MM-DD"},
		{"time max past midnight", `{"id":"a","type":"date_input","mode":"time","max":"24:00"}`, "HH:MM"},
		{"date min after max", `{"id":"a","type":"date_input","min":"2026-12-16","max":"2026-12-15"}`, "min <= max"},
		{"date has no submit", `{"id":"a","type":"date_input","on":{"submit":{"event":"x"}}}`, "no gesture"},
		{"date variant is not a size", `{"id":"a","type":"date_input","size":"xl"}`, "sm, md, lg"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseNode([]byte(c.raw))
			wantInvalid(t, err, c.want)
		})
	}
}

func TestParseNode_TakesFormInputsWithinTheirRules(t *testing.T) {
	for _, raw := range []string{
		`{"id":"a","type":"choices","options":[{"value":1},{"value":2}],"display":"dropdown","multiple":true}`,
		`{"id":"a","type":"choices","options":[{"value":1},{"value":2},{"value":3},{"value":4},{"value":5},{"value":6},{"value":7},{"value":8}],"display":"segmented"}`,
		`{"id":"a","type":"choices","options":[{"value":1}],"display":"list"}`,
		`{"id":"a","type":"toggle","display":"checkbox","bind":"t"}`,
		`{"id":"a","type":"text_input","multiline":true,"rows":20,"max_length":10000,"on":{"submit":{"event":"s"}}}`,
		`{"id":"a","type":"number_input","min":0,"max":10,"step":0.5,"unit":"kg","placeholder":"0","required":true,"bind":"w","size":"lg","on":{"change":{"event":"c"},"submit":{"event":"s","wake":true}}}`,
		`{"id":"a","type":"number_input"}`,
		`{"id":"a","type":"date_input","mode":"datetime","min":"2026-01-01T00:00","max":"2026-12-31T23:59","bind":"d","on":{"change":{"event":"d"}}}`,
		`{"id":"a","type":"date_input","mode":"time","min":"09:00","max":"09:00"}`,
	} {
		if _, err := ParseNode([]byte(raw)); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

// formInputs holds one of each new input, inside a form.
const formInputs = `{"id":"f","type":"form","on":{"submit":{"event":"send","wake":true}},"children":[
  {"id":"kind","type":"choices","bind":"kind","display":"dropdown","options":[{"value":"cat","label":"Cat"},{"value":"dog","label":"Dog"}],"on":{"change":{"event":"kind"}}},
  {"id":"tags","type":"choices","bind":"tags","display":"dropdown","multiple":true,"options":[{"value":"a"},{"value":"b"}],"on":{"change":{"event":"tags"}}},
  {"id":"seg","type":"choices","bind":"seg","display":"segmented","options":[{"value":"s"},{"value":"m"},{"value":"l"}],"on":{"change":{"event":"seg"}}},
  {"id":"box","type":"toggle","bind":"box","display":"checkbox","on":{"change":{"event":"box"}}},
  {"id":"essay","type":"text_input","bind":"essay","multiline":true,"rows":4,"max_length":5,"on":{"submit":{"event":"essay"}}},
  {"id":"w","type":"number_input","bind":"w","min":0.5,"max":10,"step":0.5,"on":{"change":{"event":"w"},"submit":{"event":"w_go"}}},
  {"id":"tenths","type":"number_input","bind":"tenths","step":0.1,"on":{"change":{"event":"tenths"}}},
  {"id":"need","type":"number_input","bind":"need","required":true,"on":{"change":{"event":"need"}}},
  {"id":"day","type":"date_input","bind":"day","min":"2026-01-01","max":"2026-12-31","on":{"change":{"event":"day"}}},
  {"id":"at","type":"date_input","bind":"at","mode":"time","on":{"change":{"event":"at"}}},
  {"id":"when","type":"date_input","bind":"when","mode":"datetime","on":{"change":{"event":"when"}}}
]}`

func TestCheckMessage_AppliesEachFormInputsValueRule(t *testing.T) {
	tr := rendered(t, formInputs)
	ev := func(node, name, rest string) error {
		return CheckMessage(tr, ChannelInput, []byte(`{"fluid":1,"kind":"event","rev":1,"node":"`+node+`","name":"`+name+`"`+rest+`}`))
	}
	ok := map[string]error{
		"dropdown one":           ev("kind", "kind", `,"value":"dog"`),
		"dropdown several":       ev("tags", "tags", `,"value":["b","a"]`),
		"segmented":              ev("seg", "seg", `,"value":"m"`),
		"checkbox":               ev("box", "box", `,"value":false`),
		"multiline":              ev("essay", "essay", `,"value":"a\nb\nc"`),
		"number on the grid":     ev("w", "w", `,"value":2.5`),
		"number at max":          ev("w", "w", `,"value":10`),
		"number submit":          ev("w", "w_go", `,"value":0.5`),
		"number cleared":         ev("w", "w", `,"value":null`),
		"number cleared, absent": ev("w", "w", ``),
		"tenths rounding":        ev("tenths", "tenths", `,"value":0.30000000000000004`),
		"grid from 0 no min":     ev("tenths", "tenths", `,"value":-1.7`),
		"date in range":          ev("day", "day", `,"value":"2026-02-28"`),
		"date with tz":           ev("day", "day", `,"value":"2026-12-31","tz":"America/Argentina/Buenos_Aires"`),
		"time":                   ev("at", "at", `,"value":"23:59","tz":"UTC"`),
		"datetime":               ev("when", "when", `,"value":"2024-02-29T00:00","tz":"Etc/GMT+3"`),
		"form with tz":           CheckMessage(tr, ChannelEvents, []byte(`{"fluid":1,"kind":"event","rev":1,"node":"f","name":"send","value":{"w":1,"day":"2026-06-01","need":3},"tz":"Europe/Kyiv"}`)),
	}
	for name, err := range ok {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	bad := []struct {
		name string
		err  error
		want string
	}{
		{"dropdown not an option", ev("kind", "kind", `,"value":"cow"`), "not one of its options"},
		{"multiple dropdown twice", ev("tags", "tags", `,"value":["a","a"]`), "picked twice"},
		{"segmented an array", ev("seg", "seg", `,"value":["s"]`), "not one of its options"},
		{"checkbox a string", ev("box", "box", `,"value":"on"`), "sends a boolean"},
		{"multiline over max_length", ev("essay", "essay", `,"value":"123456"`), "max_length"},
		{"number off the grid", ev("w", "w", `,"value":2.25`), "not on the step"},
		{"number below min", ev("w", "w", `,"value":0`), "outside"},
		{"number above max", ev("w", "w", `,"value":10.5`), "outside"},
		{"number as text", ev("w", "w", `,"value":"2"`), "a number or null"},
		{"tenths off the grid", ev("tenths", "tenths", `,"value":0.35`), "not on the step"},
		{"required cleared", ev("need", "need", `,"value":null`), "required"},
		{"required absent", ev("need", "need", ``), "required"},
		{"date before min", ev("day", "day", `,"value":"2025-12-31"`), "outside"},
		{"date after max", ev("day", "day", `,"value":"2027-01-01"`), "outside"},
		{"date not a real day", ev("day", "day", `,"value":"2026-02-29"`), "YYYY-MM-DD"},
		{"date with a zone", ev("day", "day", `,"value":"2026-06-01T00:00Z"`), "YYYY-MM-DD"},
		{"date a number", ev("day", "day", `,"value":20260601`), "YYYY-MM-DD"},
		{"time with seconds", ev("at", "at", `,"value":"09:30:00"`), "HH:MM"},
		{"datetime with a zone", ev("when", "when", `,"value":"2026-06-01T09:30+02:00"`), "YYYY-MM-DDTHH:MM"},
		{"tz not a zone name", ev("day", "day", `,"value":"2026-06-01","tz":"../../etc/passwd"`), "IANA zone"},
		{"tz too long", ev("day", "day", `,"value":"2026-06-01","tz":"`+strings.Repeat("A", MaxTimeZone+1)+`"`), "IANA zone"},
		{"tz on a number", ev("w", "w", `,"value":1,"tz":"UTC"`), "only a date_input's event"},
		{"form value breaks a date", CheckMessage(tr, ChannelEvents, []byte(`{"fluid":1,"kind":"event","rev":1,"node":"f","name":"send","value":{"day":"2030-01-01"}}`)), "outside"},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) { wantInvalid(t, c.err, c.want) })
	}
	// A form with no date_input in it takes no zone.
	plain := rendered(t, inputs)
	wantInvalid(t, CheckMessage(plain, ChannelEvents, []byte(`{"fluid":1,"kind":"event","rev":1,"node":"f","name":"send","value":{},"tz":"UTC"}`)), "only a date_input's event")
}

// The page's zone travels beside the value as the message's own field: it
// never becomes, nor changes, the value the agent reads.
func TestEventMessage_CarriesTheZoneBesideTheDateValue(t *testing.T) {
	tr := rendered(t, formInputs)
	_, body, err := EventMessage(tr, "day", "day", json.RawMessage(`"2026-06-01"`), "Europe/Kyiv")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	if m["value"] != "2026-06-01" || m["tz"] != "Europe/Kyiv" {
		t.Errorf("message = %s", body)
	}
	if _, body, err = EventMessage(tr, "w", "w", json.RawMessage(`3`), ""); err != nil || strings.Contains(string(body), "tz") {
		t.Errorf("a number's message = %s, %v; want no tz", body, err)
	}
	if _, _, err = EventMessage(tr, "w", "w", json.RawMessage(`3`), "UTC"); err == nil {
		t.Error("a number's event took a zone")
	}
}

// A dropdown and a segmented row name what the person picked, as a list
// does.
func TestEventLabels_NameTheDropdownsPick(t *testing.T) {
	tr := rendered(t, formInputs)
	if _, vl := EventLabels(tr, "kind", json.RawMessage(`"dog"`)); vl != "Dog" {
		t.Errorf("value_label = %q, want Dog", vl)
	}
}

// The person's bound input is checked by each input's rule: a state that
// holds a number off its grid is refused, one that holds a cleared number
// is kept.
func TestCheckMessage_StateHoldsTheFormInputsRules(t *testing.T) {
	tr := rendered(t, formInputs)
	st := func(local string) error {
		return CheckMessage(tr, ChannelState, []byte(`{"fluid":1,"rev":1,"local":`+local+`}`))
	}
	if err := st(`{"w":null,"day":"2026-03-01","kind":"cat","box":true}`); err != nil {
		t.Errorf("good state: %v", err)
	}
	wantInvalid(t, st(`{"w":1.2}`), "not on the step")
	wantInvalid(t, st(`{"when":"2026-03-01"}`), "YYYY-MM-DDTHH:MM")
}

func TestSnapshotHelpers_KnowTheDropdownAndTheDateForms(t *testing.T) {
	tr := rendered(t, formInputs)
	if !ChoicesDropdown(FindNode(tr, "kind")) || ChoicesDropdown(FindNode(tr, "seg")) || ChoicesDropdown(nil) {
		t.Error("ChoicesDropdown")
	}
	if !ValidDateValue(tr, "day", "2026-06-01") || ValidDateValue(tr, "day", "2027-06-01") || ValidDateValue(tr, "w", "2026-06-01") || !ValidDateValue(tr, "at", "07:05") {
		t.Error("ValidDateValue")
	}
}
