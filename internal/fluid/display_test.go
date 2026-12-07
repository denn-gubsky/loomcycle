package fluid

import (
	"strings"
	"testing"
)

// The RFC HR §5 display types as the RFC writes them, and their edges.
func TestParseNode_TakesTheDisplayTypes(t *testing.T) {
	for _, raw := range []string{
		`{"id":"kyiv","type":"stat","label":"Kyiv","from":{"value":"/weather/kyiv/temp","delta":"/weather/kyiv/change"},"format":{"unit":"°C","decimals":0}}`,
		`{"id":"s","type":"stat","value":"—","delta":-1.5,"good":"down","spark":[1,2.5,-3],"format":{"style":"percent"}}`,
		`{"id":"s","type":"stat"}`,
		`{"id":"g","type":"gauge","value":42,"min":0,"max":120,"kind":"radial","bands":[{"to":60,"tone":"good"},{"to":90,"tone":"warn"},{"to":120,"tone":"bad"}],"format":{"style":"compact"}}`,
		`{"id":"g","type":"gauge","kind":"linear","from":{"value":"/load"}}`,
		`{"id":"c","type":"clock"}`,
		`{"id":"c","type":"clock","mode":"countdown","at":"2026-12-07T19:45:00+02:00","tz":"Europe/Kyiv","label":"Kick-off"}`,
		`{"id":"c","type":"clock","mode":"elapsed","from":{"at":"/match/started"}}`,
		`{"id":"c","type":"clock","mode":"time","tz":"UTC"}`,
	} {
		if _, err := ParseNode([]byte(raw)); err != nil {
			t.Errorf("ParseNode(%s): %v", raw, err)
		}
	}
}

func TestParseNode_RefusesDisplayPropsTheShellCannotRead(t *testing.T) {
	cases := []struct{ name, raw, want string }{
		{"stat value an object", `{"id":"s","type":"stat","value":{"n":1}}`, "number or text"},
		{"stat label a number", `{"id":"s","type":"stat","label":5}`, "label must be text"},
		{"stat label too long", `{"id":"s","type":"stat","label":"` + strings.Repeat("x", MaxDisplayText+1) + `"}`, "label must be text"},
		{"stat good", `{"id":"s","type":"stat","good":"left"}`, "good must be one of"},
		{"stat spark of text", `{"id":"s","type":"stat","spark":["a"]}`, "spark"},
		{"stat spark too long", `{"id":"s","type":"stat","spark":[` + strings.Repeat("1,", MaxAppend) + `1]}`, "spark"},
		{"stat gesture", `{"id":"s","type":"stat","on":{"press":{"event":"go"}}}`, "no gesture"},
		{"stat bind", `{"id":"s","type":"stat","bind":"v"}`, "cannot bind"},
		{"stat children", `{"id":"s","type":"stat","children":[{"id":"t","type":"text"}]}`, "has no children"},
		{"stat binds its label", `{"id":"s","type":"stat","from":{"label":"/l"}}`, `cannot bind "label"`},
		{"format decimals", `{"id":"s","type":"stat","format":{"decimals":11}}`, "decimals"},
		{"format unit", `{"id":"s","type":"stat","format":{"unit":"` + strings.Repeat("u", MaxUnitLength+1) + `"}}`, "unit"},
		{"format style", `{"id":"s","type":"stat","format":{"style":"currency"}}`, "style"},
		{"format unknown key", `{"id":"s","type":"stat","format":{"locale":"uk"}}`, `not "locale"`},
		{"format not an object", `{"id":"s","type":"gauge","format":"0.0"}`, "format must be an object"},
		{"gauge min not below max", `{"id":"g","type":"gauge","min":10,"max":10}`, "min < max"},
		{"gauge kind", `{"id":"g","type":"gauge","kind":"pie"}`, "kind must be one of"},
		{"gauge band falls", `{"id":"g","type":"gauge","bands":[{"to":50},{"to":40}]}`, "band 1"},
		{"gauge band past max", `{"id":"g","type":"gauge","bands":[{"to":150}]}`, "band 0"},
		{"gauge band without to", `{"id":"g","type":"gauge","bands":[{"tone":"good"}]}`, "needs a number to"},
		{"gauge band tone", `{"id":"g","type":"gauge","bands":[{"to":50,"tone":"red"}]}`, "tone must be one of"},
		{"gauge band key", `{"id":"g","type":"gauge","bands":[{"to":50,"color":"red"}]}`, `not "color"`},
		{"gauge too many bands", `{"id":"g","type":"gauge","max":100,"bands":[` + strings.TrimSuffix(strings.Repeat(`{"to":1},`, MaxBands+1), ",") + `]}`, "bands must be"},
		{"gauge binds max", `{"id":"g","type":"gauge","from":{"max":"/m"}}`, `cannot bind "max"`},
		{"clock mode", `{"id":"c","type":"clock","mode":"alarm"}`, "mode must be one of"},
		{"clock at not RFC 3339", `{"id":"c","type":"clock","at":"tomorrow"}`, "RFC 3339"},
		{"clock at a number", `{"id":"c","type":"clock","at":1733600000}`, "RFC 3339"},
		{"countdown without at", `{"id":"c","type":"clock","mode":"countdown"}`, "needs at"},
		{"clock tz", `{"id":"c","type":"clock","tz":"Europe Kyiv"}`, "tz must be"},
		{"clock binds tz", `{"id":"c","type":"clock","from":{"tz":"/tz"}}`, `cannot bind "tz"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseNode([]byte(c.raw))
			wantInvalid(t, err, c.want)
		})
	}
}

// A display type sends no events, so the intake refuses any a page claims
// one sent.
func TestCheckMessage_RefusesAnEventOfADisplayType(t *testing.T) {
	tr := rendered(t, `{"id":"s","type":"stack","children":[{"id":"st","type":"stat","value":1}]}`)
	err := CheckMessage(tr, ChannelEvents, []byte(`{"fluid":1,"kind":"event","rev":1,"node":"st","name":"press","value":null}`))
	wantInvalid(t, err, "declares no event")
}
