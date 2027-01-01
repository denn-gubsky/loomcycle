package teamgraph

import (
	"strings"
	"testing"
)

func TestValidate_ThreadAsAcceptedWhereAgentsAreHandedOutput(t *testing.T) {
	for _, h := range []string{
		`{"kind":"agent","agent":"a","thread_as":"untrusted"}`,
		`{"kind":"agent","agent":"a","thread_as":"untrusted","input_template":"Check it."}`,
		`{"kind":"agent","agent":"a","thread_as":"prompt","input_template":"Check {{thread.output}}"}`,
		`{"kind":"parallel","agents":["a","b"],"consolidator":"c","thread_as":"untrusted"}`,
		`{"kind":"consolidator","agent":"c","thread_as":"untrusted"}`,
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

func TestValidate_ThreadAsRefusedWhereItWouldDoNothing(t *testing.T) {
	for h, field := range map[string]string{
		`{"kind":"agent","agent":"a","thread_as":"fenced"}`:          "thread_as",
		`{"kind":"vars","set":{"x":"1"},"thread_as":"untrusted"}`:    "thread_as",
		`{"kind":"input","thread_as":"prompt"}`:                      "thread_as",
		`{"kind":"channel","channel":"out","thread_as":"untrusted"}`: "thread_as",
		`{"kind":"starter","source":{"channel":"in"},"fanout":{"agent":"a","per":"once"},"sink":{"channel":"out"},"thread_as":"untrusted"}`: "thread_as",
		`{"kind":"decision","about":{"a":"b"},"questions":{"q":{"type":"noul","instructions":"ok?"}},"thread_as":"untrusted"}`:              "thread_as",
		// The marker would expand to nothing: the text is not in the prompt.
		`{"kind":"agent","agent":"a","thread_as":"untrusted","input_template":"See {{thread.output}}"}`: "input_template",
	} {
		found := false
		for _, is := range ValidateAll(mustParse(t, requireSignalTeam(h))) {
			if is.Path == "states[0].handler."+field && is.State == "s" && strings.Contains(is.Msg, "`thread_as`") {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: no issue at %s", h, field)
		}
	}
}

func TestSign_ThreadAsIsContentAndItsAbsenceKeepsTheRecordedHash(t *testing.T) {
	sign := func(extra string) string {
		return Sign("t", mustParse(t, requireSignalTeam(`{"kind":"consolidator","agent":"c"`+extra+`}`)))
	}
	if got := sign(""); got != recordedConsolidatorHash {
		t.Errorf("a definition without the field hashes %s, recorded %s", got, recordedConsolidatorHash)
	}
	if sign(`,"thread_as":"untrusted"`) == recordedConsolidatorHash {
		t.Error("setting thread_as did not change the hash")
	}
}
