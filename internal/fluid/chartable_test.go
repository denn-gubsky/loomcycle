package fluid

import (
	"strings"
	"testing"
)

// RFC HR §5's chart and table as the RFC writes them, and their edges.
func TestParseNode_TakesChartAndTable(t *testing.T) {
	for _, raw := range []string{
		`{"id":"temps","type":"chart","kind":"line","x":{"key":"t","type":"time"},"y":{"key":"v","unit":"°C"},"series":[{"label":"Kyiv","points":"/series/kyiv","tone":"accent"},{"label":"Lviv","points":"/series/lviv"}],"window":96}`,
		`{"id":"c","type":"chart","series":[{"points":"/s"}]}`,
		`{"id":"c","type":"chart","kind":"bar","x":{"key":"team","type":"category"},"y":{"key":"goals","min":0,"max":10,"decimals":0},"series":[{"points":[{"team":"A","goals":2},{"team":"B","goals":1}]}]}`,
		`{"id":"c","type":"chart","kind":"sparkline","series":[{"points":[]}]}`,
		`{"id":"c","type":"chart","kind":"area","label":"Load","x":{"type":"number"},"series":[{"points":"/a~1b"}]}`,
		`{"id":"dep","type":"table","columns":[{"key":"flight","label":"Flight"},{"key":"at","label":"Time","format":{"style":"time"}},{"key":"gate","align":"end"}],"from":{"rows":"/departures"},"row_key":"flight","sort":{"key":"at"},"max_rows":20}`,
		`{"id":"t","type":"table","columns":[{"key":"n","format":{"decimals":1,"unit":"km"}}],"rows":[{"n":1.5},{"n":2}],"sort":{"key":"n","dir":"desc"}}`,
	} {
		if _, err := ParseNode([]byte(raw)); err != nil {
			t.Errorf("ParseNode(%s): %v", raw, err)
		}
	}
}

func TestParseNode_RefusesChartAndTablePropsTheShellCannotRead(t *testing.T) {
	many := func(item string, n int) string { return strings.TrimSuffix(strings.Repeat(item+",", n), ",") }
	cases := []struct{ name, raw, want string }{
		{"chart without series", `{"id":"c","type":"chart"}`, "needs series"},
		{"chart empty series", `{"id":"c","type":"chart","series":[]}`, "1 to 8"},
		{"chart too many series", `{"id":"c","type":"chart","series":[` + many(`{"points":"/s"}`, MaxChartSeries+1) + `]}`, "1 to 8"},
		{"chart kind", `{"id":"c","type":"chart","kind":"pie","series":[{"points":"/s"}]}`, "kind must be one of"},
		{"series without points", `{"id":"c","type":"chart","series":[{"label":"x"}]}`, "needs points"},
		{"series points at the root", `{"id":"c","type":"chart","series":[{"points":""}]}`, "under the root"},
		{"series points not a pointer", `{"id":"c","type":"chart","series":[{"points":"series"}]}`, "series 0's points"},
		{"series points a number", `{"id":"c","type":"chart","series":[{"points":5}]}`, "JSON Pointer, or an array"},
		{"series too many points", `{"id":"c","type":"chart","series":[{"points":[` + many(`1`, MaxAppend+1) + `]}]}`, "JSON Pointer, or an array"},
		{"series tone", `{"id":"c","type":"chart","series":[{"points":"/s","tone":"red"}]}`, "tone must be one of"},
		{"series key", `{"id":"c","type":"chart","series":[{"points":"/s","color":"red"}]}`, `not "color"`},
		{"series label too long", `{"id":"c","type":"chart","series":[{"points":"/s","label":"` + strings.Repeat("x", MaxDisplayText+1) + `"}]}`, "label must be text"},
		{"x key", `{"id":"c","type":"chart","x":{"key":"a b"},"series":[{"points":"/s"}]}`, "x.key"},
		{"x type", `{"id":"c","type":"chart","x":{"type":"log"},"series":[{"points":"/s"}]}`, "x.type"},
		{"x unknown key", `{"id":"c","type":"chart","x":{"unit":"s"},"series":[{"points":"/s"}]}`, `not "unit"`},
		{"y min above max", `{"id":"c","type":"chart","y":{"min":5,"max":1},"series":[{"points":"/s"}]}`, "y.min must be below"},
		{"y decimals", `{"id":"c","type":"chart","y":{"decimals":12},"series":[{"points":"/s"}]}`, "y.decimals"},
		{"window too small", `{"id":"c","type":"chart","window":1,"series":[{"points":"/s"}]}`, "window"},
		{"window too large", `{"id":"c","type":"chart","window":1001,"series":[{"points":"/s"}]}`, "window"},
		{"chart from", `{"id":"c","type":"chart","from":{"series":"/s"},"series":[{"points":"/s"}]}`, "binds through its series"},
		{"chart gesture", `{"id":"c","type":"chart","series":[{"points":"/s"}],"on":{"press":{"event":"go"}}}`, "no gesture"},
		{"table without columns", `{"id":"t","type":"table"}`, "needs columns"},
		{"table too many columns", `{"id":"t","type":"table","columns":[` + many(`{"key":"a"}`, MaxTableCols+1) + `]}`, "1 to 24"},
		{"column without key", `{"id":"t","type":"table","columns":[{"label":"A"}]}`, "needs a key"},
		{"column key twice", `{"id":"t","type":"table","columns":[{"key":"a"},{"key":"a"}]}`, `two columns show "a"`},
		{"column align", `{"id":"t","type":"table","columns":[{"key":"a","align":"left"}]}`, "align must be"},
		{"column unknown key", `{"id":"t","type":"table","columns":[{"key":"a","width":3}]}`, `not "width"`},
		{"column format style", `{"id":"t","type":"table","columns":[{"key":"a","format":{"style":"currency"}}]}`, "format.style"},
		{"rows not an array", `{"id":"t","type":"table","columns":[{"key":"a"}],"rows":{"a":1}}`, "rows must be"},
		{"rows too many", `{"id":"t","type":"table","columns":[{"key":"a"}],"rows":[` + many(`{}`, MaxTableRows+1) + `]}`, "rows must be"},
		{"row_key", `{"id":"t","type":"table","columns":[{"key":"a"}],"row_key":"a/b"}`, "row_key"},
		{"sort by no column", `{"id":"t","type":"table","columns":[{"key":"a"}],"sort":{"key":"b"}}`, "sort.key"},
		{"sort dir", `{"id":"t","type":"table","columns":[{"key":"a"}],"sort":{"key":"a","dir":"up"}}`, "sort.dir"},
		{"max_rows", `{"id":"t","type":"table","columns":[{"key":"a"}],"max_rows":0}`, "max_rows"},
		{"table binds columns", `{"id":"t","type":"table","columns":[{"key":"a"}],"from":{"columns":"/c"}}`, `cannot bind "columns"`},
		{"table gesture", `{"id":"t","type":"table","columns":[{"key":"a"}],"on":{"press":{"event":"go"}}}`, "no gesture"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseNode([]byte(c.raw))
			wantInvalid(t, err, c.want)
		})
	}
}

// A chart and a table send no events: the person's hover and sort stay on
// the page, so the intake refuses any event a page claims one sent.
func TestCheckMessage_RefusesAnEventOfAChartOrTable(t *testing.T) {
	tr := rendered(t, `{"id":"s","type":"stack","children":[{"id":"c","type":"chart","series":[{"points":"/s"}]},{"id":"t","type":"table","columns":[{"key":"a"}]}]}`)
	for _, node := range []string{"c", "t"} {
		err := CheckMessage(tr, ChannelEvents, []byte(`{"fluid":1,"kind":"event","rev":1,"node":"`+node+`","name":"press","value":null}`))
		wantInvalid(t, err, "declares no event")
	}
}
