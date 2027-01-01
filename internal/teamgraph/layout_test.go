package teamgraph

import (
	"encoding/json"
	"strings"
	"testing"
)

func layoutTeam(layout string) string {
	return `{"entry":"a","states":[{"state":"a","handler":{"kind":"agent","agent":"x"}},` +
		`{"state":"done","handler":{"kind":"terminal"}}],"transitions":[{"from":"a","to":"done","on":"success"}]` + layout + `}`
}

func TestValidate_LayoutPatternIsAnyNameAndComesBackAsWritten(t *testing.T) {
	for _, l := range []string{
		`{"pattern":"topDown"}`,
		`{"pattern":"someone-elses_pattern2"}`,
		`{"nodes":{"a":{"x":1,"y":2}},"pattern":"polygon","options":{"big":9007199254740993,"flip":false,"label":"ü","sides":5,"zoom":1.50}}`,
	} {
		raw := []byte(layoutTeam(`,"layout":` + l))
		d := mustParse(t, string(raw))
		if is := KeyIssues(raw, &d, nil); len(is) != 0 {
			t.Errorf("%s: key issues %v", l, is)
		}
		if err := Validate(d); err != nil {
			t.Errorf("%s: %v", l, err)
		}
		if back, err := json.Marshal(d.Layout); err != nil || string(back) != l {
			t.Errorf("came back as %s (%v), want %s", back, err, l)
		}
	}
}

func TestValidate_LayoutPatternAndOptionsAreBounded(t *testing.T) {
	for l, path := range map[string]string{
		`{"pattern":"two words"}`:                       "layout.pattern",
		`{"pattern":"` + strings.Repeat("p", 65) + `"}`: "layout.pattern",
		`{"options":{"sides":5}}`:                       "layout.options",
		`{"pattern":"p","options":{"a":1,"b":1,"c":1,"d":1,"e":1,"f":1,"g":1,"h":1,"i":1}}`: "layout.options",
		`{"pattern":"p","options":{"n":{"deep":1}}}`:                                        "layout.options.n",
		`{"pattern":"p","options":{"n":[1]}}`:                                               "layout.options.n",
		`{"pattern":"p","options":{"n":null}}`:                                              "layout.options.n",
		`{"pattern":"p","options":{"n":"` + strings.Repeat("v", 65) + `"}}`:                 "layout.options.n",
	} {
		found := false
		for _, is := range ValidateAll(mustParse(t, layoutTeam(`,"layout":`+l))) {
			found = found || is.Path == path
		}
		if !found {
			t.Errorf("%s: issues %v, want one at %s", l, ValidateAll(mustParse(t, layoutTeam(`,"layout":`+l))), path)
		}
	}
}

func TestSign_LayoutPatternIsNotContent(t *testing.T) {
	plain := Sign("t", mustParse(t, layoutTeam("")))
	if got := Sign("t", mustParse(t, layoutTeam(`,"layout":{"pattern":"polygon","options":{"sides":5}}`))); got != plain {
		t.Errorf("an arrangement changed the hash: %s, want %s", got, plain)
	}
}
