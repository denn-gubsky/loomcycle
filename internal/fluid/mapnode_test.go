package fluid

import (
	"strings"
	"testing"
)

// RFC HR §6's map as the RFC writes it, and its edges.
func TestParseNode_TakesMap(t *testing.T) {
	for _, raw := range []string{
		`{"id":"m","type":"map","center":{"lat":50.45,"lon":30.52},"zoom":12,"from":{"markers":"/buses"},"trail":"/track"}`,
		`{"id":"m","type":"map"}`,
		`{"id":"m","type":"map","label":"Fleet","markers":[{"id":"b1","lat":50.4,"lon":30.5,"label":"Bus 1","tone":"good"},{"id":"b2","lat":-33.9,"lon":151.2}]}`,
		`{"id":"m","type":"map","from":{"center":"/here"},"trail":[{"lat":1,"lon":2},{"t":"2026-12-09T10:00:00Z","v":{"lat":1.1,"lon":2.1}}]}`,
		`{"id":"m","type":"map","center":{"lat":-85.0511,"lon":180},"zoom":0}`,
	} {
		if _, err := ParseNode([]byte(raw)); err != nil {
			t.Errorf("ParseNode(%s): %v", raw, err)
		}
	}
}

func TestParseNode_RefusesMapPropsTheShellCannotPlace(t *testing.T) {
	many := func(item string, n int) string { return strings.TrimSuffix(strings.Repeat(item+",", n), ",") }
	cases := []struct{ name, raw, want string }{
		{"center not an object", `{"id":"m","type":"map","center":[50,30]}`, "center must be {lat, lon}"},
		{"center without lon", `{"id":"m","type":"map","center":{"lat":50}}`, "center must be {lat, lon}"},
		{"center lat past mercator", `{"id":"m","type":"map","center":{"lat":89,"lon":0}}`, "lat must be from"},
		{"center lon out of range", `{"id":"m","type":"map","center":{"lat":0,"lon":181}}`, "lon from -180"},
		{"center as text", `{"id":"m","type":"map","center":{"lat":"50","lon":"30"}}`, "two numbers"},
		{"zoom too deep", `{"id":"m","type":"map","zoom":23}`, "zoom must be"},
		{"zoom fractional", `{"id":"m","type":"map","zoom":1.5}`, "zoom must be"},
		{"markers not an array", `{"id":"m","type":"map","markers":{"a":1}}`, "markers must be an array"},
		{"markers too many", `{"id":"m","type":"map","markers":[` + many(`{"id":"a","lat":0,"lon":0}`, MaxMapMarkers+1) + `]}`, "markers must be an array"},
		{"marker without id", `{"id":"m","type":"map","markers":[{"lat":0,"lon":0}]}`, "needs an id"},
		{"marker id twice", `{"id":"m","type":"map","markers":[{"id":"a","lat":0,"lon":0},{"id":"a","lat":1,"lon":1}]}`, `two markers have the id "a"`},
		{"marker without lat", `{"id":"m","type":"map","markers":[{"id":"a","lon":0}]}`, "marker 0 must be {lat, lon}"},
		{"marker key", `{"id":"m","type":"map","markers":[{"id":"a","lat":0,"lon":0,"icon":"https://x"}]}`, `not "icon"`},
		{"marker tone", `{"id":"m","type":"map","markers":[{"id":"a","lat":0,"lon":0,"tone":"red"}]}`, "tone must be one of"},
		{"marker label too long", `{"id":"m","type":"map","markers":[{"id":"a","lat":0,"lon":0,"label":"` + strings.Repeat("x", MaxDisplayText+1) + `"}]}`, "label must be text"},
		{"trail at the root", `{"id":"m","type":"map","trail":""}`, "under the root"},
		{"trail not a pointer", `{"id":"m","type":"map","trail":"track"}`, "trail:"},
		{"trail a number", `{"id":"m","type":"map","trail":5}`, "JSON Pointer, or an array"},
		{"trail too long", `{"id":"m","type":"map","trail":[` + many(`{"lat":0,"lon":0}`, MaxAppend+1) + `]}`, "JSON Pointer, or an array"},
		{"map binds zoom", `{"id":"m","type":"map","from":{"zoom":"/z"}}`, `cannot bind "zoom"`},
		{"map binds trail", `{"id":"m","type":"map","from":{"trail":"/t"}}`, `cannot bind "trail"`},
		{"map gesture", `{"id":"m","type":"map","on":{"press":{"event":"go"}}}`, "no gesture"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseNode([]byte(c.raw))
			wantInvalid(t, err, c.want)
		})
	}
}

// A map sends no events: the person's pan and zoom stay on the page.
func TestCheckMessage_RefusesAnEventOfAMap(t *testing.T) {
	tr := rendered(t, `{"id":"s","type":"stack","children":[{"id":"m","type":"map"}]}`)
	err := CheckMessage(tr, ChannelEvents, []byte(`{"fluid":1,"kind":"event","rev":1,"node":"m","name":"press","value":null}`))
	wantInvalid(t, err, "declares no event")
}
