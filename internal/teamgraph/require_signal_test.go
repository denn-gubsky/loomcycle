package teamgraph

import (
	"encoding/json"
	"strings"
	"testing"
)

func requireSignalTeam(handler string) string {
	return `{"entry":"s","states":[
	  {"state":"s","handler":` + handler + `},
	  {"state":"done","handler":{"kind":"terminal"}}],
	 "transitions":[{"from":"s","to":"done","on":"success"}]}`
}

func TestValidate_RequireSignalAcceptedWhereAConsolidatorPicksTheEdge(t *testing.T) {
	for _, h := range []string{
		`{"kind":"consolidator","agent":"c","require_signal":true}`,
		`{"kind":"parallel","agents":["a","b"],"consolidator":"c","require_signal":true}`,
		`{"kind":"agent","agent":"a","consolidator":"c","require_signal":true}`,
	} {
		raw := []byte(requireSignalTeam(h))
		d := mustParse(t, string(raw))
		if is := KeyIssues(raw, &d, nil); len(is) != 0 {
			t.Errorf("%s: key issues %v", h, is)
		}
		if err := Validate(d); err != nil {
			t.Errorf("%s: %v", h, err)
		}
	}
}

func TestValidate_RequireSignalRefusedWithoutAConsolidator(t *testing.T) {
	for _, h := range []string{
		`{"kind":"agent","agent":"a","require_signal":true}`,
		`{"kind":"vars","set":{"x":"1"},"require_signal":true}`,
		`{"kind":"input","require_signal":true}`,
		`{"kind":"channel","channel":"out","require_signal":true}`,
		`{"kind":"starter","source":{"channel":"in"},"fanout":{"agent":"a","per":"once"},"sink":{"channel":"out"},"require_signal":true}`,
		`{"kind":"decision","about":{"a":"b"},"questions":{"q":{"type":"noul","instructions":"ok?"}},"require_signal":true}`,
	} {
		d := mustParse(t, requireSignalTeam(h))
		var found bool
		for _, is := range ValidateAll(d) {
			if is.Path == "states[0].handler.require_signal" {
				found = is.State == "s" && strings.Contains(is.Msg, `state "s"`)
			}
		}
		if !found {
			t.Errorf("%s: issues %v, want one at require_signal naming state s", h, ValidateAll(d))
		}
	}
	d := mustParse(t, `{"entry":"s","states":[
	  {"state":"s","handler":{"kind":"agent","agent":"a"}},
	  {"state":"done","handler":{"kind":"terminal","require_signal":true}}],
	 "transitions":[{"from":"s","to":"done","on":"success"}]}`)
	if err := Validate(d); err == nil || !strings.Contains(err.Error(), `state "done" sets `+"`require_signal`") {
		t.Errorf("terminal state: %v, want a refusal naming it", err)
	}
}

// recordedConsolidatorHash is Sign("t", …) of the standalone team below as it
// was before require_signal existed.
const recordedConsolidatorHash = "sha256:bca2362863d438c9ac3d9df48e18fd9a1933e93ef0d3bb45cfd8e08b9f5adfd9"

func TestSign_RequireSignalIsContentAndItsAbsenceKeepsTheRecordedHash(t *testing.T) {
	sign := func(extra string) string {
		return Sign("t", mustParse(t, requireSignalTeam(`{"kind":"consolidator","agent":"c"`+extra+`}`)))
	}
	if got := sign(""); got != recordedConsolidatorHash {
		t.Errorf("a definition without the field hashes %s, recorded %s", got, recordedConsolidatorHash)
	}
	if got := sign(`,"require_signal":false`); got != recordedConsolidatorHash {
		t.Errorf("an explicit false hashes %s, recorded %s", got, recordedConsolidatorHash)
	}
	if sign(`,"require_signal":true`) == recordedConsolidatorHash {
		t.Error("setting require_signal did not change the hash")
	}
}

func TestParse_RequireSignalSurvivesARoundTrip(t *testing.T) {
	d := mustParse(t, requireSignalTeam(`{"kind":"consolidator","agent":"c","require_signal":true}`))
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if back := mustParse(t, string(raw)); !back.States[0].Handler.RequireSignal {
		t.Errorf("stored form %s lost require_signal", raw)
	}
}
