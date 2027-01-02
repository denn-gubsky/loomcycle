package calc

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

func evalData(expr string, data map[string]Data) (Response, *Error) {
	return evalLong(Request{Expr: expr, Data: data})
}

func mustData(t *testing.T, expr string, data map[string]Data) Response {
	t.Helper()
	resp, err := evalData(expr, data)
	if err != nil {
		t.Fatalf("%s: %v", expr, err)
	}
	return resp
}

func csvData(s string) Data { return Data{Bytes: []byte(s), Format: FormatCSV} }

// Each read format becomes the value it describes; number cells stay exact.
func TestData_EachFormatLoadsAsItsTable(t *testing.T) {
	for name, tc := range map[string]struct {
		data Data
		expr string
		want string
	}{
		"csv":                {csvData("region,amount\nEU,120.10\nUS,300\n"), "sum(t.amount)", "420.1"},
		"csv with a BOM":     {csvData("\xEF\xBB\xBFsku,qty\na,2\n"), "t[1].sku", "a"},
		"tsv":                {Data{Bytes: []byte("a\tb\n1\t2\n3\t4\n"), Format: FormatTSV}, "sum(t.b)", "6"},
		"json table":         {Data{Bytes: []byte(`{"columns":["a"],"rows":[[1],[2.5]]}`), Format: FormatJSON}, "sum(t.a)", "3.5"},
		"json records":       {Data{Bytes: []byte(`[{"a":1,"b":"x"},{"a":2}]`), Format: FormatJSON}, "count(t.b)", "1"},
		"json list":          {Data{Bytes: []byte(`[0.1, 0.2]`), Format: FormatJSON}, "sum(t)", "0.3"},
		"json matrix":        {Data{Bytes: []byte(`[[1,2],[3,4]]`), Format: FormatJSON}, "det(t)", "-2"},
		"json scalar":        {Data{Bytes: []byte(`"19.99"`), Format: FormatJSON}, "t * 3", "59.97"},
		"markdown in prose":  {Data{Bytes: []byte("Intro text.\n\n| item | cost |\n|:--|--:|\n| a \\| b | 1.10 |\n| c | 2 |\n\nAfter.\n| x | y |\n|---|---|\n| 9 | 9 |\n"), Format: FormatMarkdown}, "sum(t.cost)", "3.1"},
		"markdown escape":    {Data{Bytes: []byte("| item | cost |\n| --- | --- |\n| a \\| b | 1 |\n"), Format: FormatMarkdown}, "t[1].item", "a | b"},
		"markdown short row": {Data{Bytes: []byte("| a | b |\n|---|---|\n| 1 |\n"), Format: FormatMarkdown}, "isempty(t[1].b)", "true"},
	} {
		resp := mustData(t, tc.expr, map[string]Data{"t": tc.data})
		if resp.Text != tc.want {
			t.Errorf("%s: %s = %q, want %q", name, tc.expr, resp.Text, tc.want)
		}
	}
	if resp := mustData(t, "sum(t.amount)", map[string]Data{"t": csvData("amount\n0.1\n0.2\n")}); !resp.Exact {
		t.Error("a CSV column of decimals summed inexactly")
	}
}

// Data read by reference is data: a cell that looks like an expression, a
// formula or a name stays a string and is never evaluated.
func TestData_CellsAreNeverEvaluated(t *testing.T) {
	for name, tc := range map[string]struct {
		data Data
		want string
	}{
		"csv":      {csvData("c\n1+1\n=sum(1:9)\npi\nf(x) = x\n"), `["1+1", "=sum(1:9)", "pi", "f(x) = x"]`},
		"markdown": {Data{Bytes: []byte("| c |\n|---|\n| 2^10 |\n"), Format: FormatMarkdown}, `["2^10"]`},
		"json":     {Data{Bytes: []byte(`{"columns": ["c"], "rows": [["e"], ["1/0"]]}`), Format: FormatJSON}, `["e", "1/0"]`},
	} {
		if resp := mustData(t, "t.c", map[string]Data{"t": tc.data}); resp.Text != tc.want {
			t.Errorf("%s: t.c = %s, want the cells as strings", name, resp.Text)
		}
	}
}

// Unreadable data is refused with bad_data (or the shape code), naming the
// source, never as a var.
func TestData_UnreadableDataIsRefusedNamingTheSource(t *testing.T) {
	for name, tc := range map[string]struct {
		data Data
		code errCode
	}{
		"not utf-8":          {csvData("a\n\xff\n"), codeBadData},
		"bad json":           {Data{Bytes: []byte(`{"columns":`), Format: FormatJSON}, codeBadData},
		"json object":        {Data{Bytes: []byte(`{"a":1}`), Format: FormatJSON}, codeBadData},
		"json null":          {Data{Bytes: []byte(`null`), Format: FormatJSON}, codeBadData},
		"no markdown table":  {Data{Bytes: []byte("just | prose\n"), Format: FormatMarkdown}, codeBadData},
		"extra md cell":      {Data{Bytes: []byte("| a |\n|---|\n| 1 | 2 |\n"), Format: FormatMarkdown}, codeShape},
		"duplicate column":   {csvData("a,a\n1,2\n"), codeBadData},
		"ragged csv":         {csvData("a,b\n1\n"), codeShape},
		"empty csv":          {csvData(""), codeDomain},
		"unknown format":     {Data{Bytes: []byte("x"), Format: "xlsx"}, codeBadRequest},
		"json too deep":      {Data{Bytes: []byte(strings.Repeat("[", 40) + strings.Repeat("]", 40)), Format: FormatJSON}, codeBadData},
		"json object inside": {Data{Bytes: []byte(`[[{"a":1}]]`), Format: FormatJSON}, codeBadData},
	} {
		_, err := evalData("t", map[string]Data{"t": tc.data})
		if !hasCode(err, tc.code) {
			t.Errorf("%s: %v, want %s", name, err, tc.code)
			continue
		}
		if strings.Contains(err.Detail, "var t") {
			t.Errorf("%s: %q names a var", name, err.Detail)
		}
	}
}

// A name is given once, and is a valid, unreserved name.
func TestData_NamesAreCheckedLikeVars(t *testing.T) {
	d := csvData("a\n1\n")
	if _, err := Eval(context.Background(), Request{Expr: "t", Vars: map[string]json.RawMessage{"t": json.RawMessage("1")}, Data: map[string]Data{"t": d}}); !hasCode(err, codeBadRequest) {
		t.Errorf("a name in vars and from: %v", err)
	}
	if _, err := evalData("1", map[string]Data{"pi": d}); !hasCode(err, codeReservedName) {
		t.Errorf("reserved name: %v", err)
	}
	if _, err := evalData("1", map[string]Data{"1x": d}); !hasCode(err, codeBadVar) {
		t.Errorf("invalid name: %v", err)
	}
	many := map[string]Data{}
	for i := 0; i <= MaxRefSources; i++ {
		many["t"+strings.Repeat("x", i)] = d
	}
	if _, err := evalData("1", many); !hasCode(err, codeBadRequest) {
		t.Errorf("%d sources: %v", len(many), err)
	}
}

// The byte cap is checked over every source together, before anything is
// parsed: an over-cap source of invalid JSON is too_large, not bad_data.
func TestData_ByteCapIsCheckedBeforeParsing(t *testing.T) {
	half := Data{Bytes: []byte(strings.Repeat("{", MaxRefBytes/2+1)), Format: FormatJSON}
	_, err := evalData("1", map[string]Data{"a": half, "b": half})
	if !hasCode(err, codeTooLarge) {
		t.Fatalf("two half-cap sources = %v, want too_large", err)
	}
}

// The cell cap holds over every source together: two sources that each fit
// do not fit as a pair.
func TestData_CellCapHoldsAcrossSources(t *testing.T) {
	t.Parallel()
	half := Data{Bytes: []byte("[" + strings.Repeat("0,", MaxRefCells/2) + "0]"), Format: FormatJSON}
	if _, err := evalData("1", map[string]Data{"a": half, "b": half}); !hasCode(err, codeListTooLong) {
		t.Errorf("two sources of %d values = %v, want list_too_long", MaxRefCells/2+1, err)
	}
}

// A loaded table may pass MaxTableCells; a table the expression builds from
// it is held to MaxTableCells again, and its rows are indexable.
func TestData_ALoadedTableMayPassTheInlineCap(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	b.WriteString("a,b\n")
	rows := MaxTableCells/2 + 10
	for i := 0; i < rows; i++ {
		b.WriteString("1,2\n")
	}
	data := map[string]Data{"t": csvData(b.String())}
	resp := mustData(t, "[len(t), sum(t.a), t[len(t)].b]", data)
	if resp.Text != "[50010, 50010, 2]" {
		t.Errorf("loaded table = %s", resp.Text)
	}
	if _, err := evalData("select(t, \"a\", \"b\")", data); !hasCode(err, codeListTooLong) {
		t.Errorf("a built copy past MaxTableCells = %v, want list_too_long", err)
	}
}

// A load is charged per cell on top of MaxSteps, so reading data does not
// take the expression's own budget.
func TestData_ALoadIsChargedOnTopOfTheStepBudget(t *testing.T) {
	e := newTestEvaluator()
	if err := e.loadData(map[string]Data{"t": csvData("a,b\n1,2\n3,4\n")}, nil); err != nil {
		t.Fatal(err)
	}
	if e.steps != 4 || e.loadSteps != 4 {
		t.Fatalf("steps %d, loadSteps %d, want 4 and 4", e.steps, e.loadSteps)
	}
	if err := e.charge(MaxSteps, -1); err != nil {
		t.Errorf("the expression's whole budget after a load: %v", err)
	}
	if err := e.charge(1, -1); !hasCode(err, codeStepLimit) {
		t.Errorf("one step past both: %v", err)
	}
}

// Write renders the whole result for storing, and the response carries its
// type and shape but none of its content.
func TestData_WriteRendersTheWholeResultAndReturnsNoContent(t *testing.T) {
	const expr = `t = csv("sku,price\na,19.99\nb,5"); secret = 42; t`
	for format, want := range map[string]string{
		FormatCSV:      "sku,price\na,19.99\nb,5\n",
		FormatMarkdown: "| sku | price |\n| --- | --- |\n| a | 19.99 |\n| b | 5 |\n",
		FormatJSON:     `{"columns":["sku","price"],"rows":[["a",19.99],["b",5]]}`,
	} {
		resp, err := Eval(context.Background(), Request{Expr: expr, Write: format})
		if err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		if string(resp.Written) != want {
			t.Errorf("%s wrote %q, want %q", format, resp.Written, want)
		}
		if resp.Result != nil || resp.Text != "" || resp.Assigned != nil || resp.Fraction != "" {
			t.Errorf("%s: the response carries content: %+v", format, resp)
		}
		if resp.Type != "table" || len(resp.Shape) != 2 || resp.Shape[0] != 2 || resp.Shape[1] != 2 || !resp.Exact {
			t.Errorf("%s: type %s shape %v exact %v", format, resp.Type, resp.Shape, resp.Exact)
		}
	}
	if resp, err := Eval(context.Background(), Request{Expr: "1/3", Write: FormatJSON}); err != nil || string(resp.Written) != "0.333333333333333" || resp.Fraction != "" {
		t.Errorf("1/3 as json: %q %+v %v", resp.Written, resp, err)
	}
	if _, err := Eval(context.Background(), Request{Expr: "[1, 2]", Write: FormatCSV}); !hasCode(err, codeType) {
		t.Errorf("a list as csv: %v, want type", err)
	}
	if _, err := Eval(context.Background(), Request{Expr: "1", Write: "xlsx"}); !hasCode(err, codeBadRequest) {
		t.Errorf("unknown write format: %v", err)
	}
}

// The cell budget is enforced while the data is read, not counted after it
// is all built: an input marked malformed is over the budget and then
// malformed, so a reader that checks only afterwards reaches the malformed
// part (bad_data, syntax or shape), having allocated everything before it.
func TestData_TheCellBudgetStopsTheReadBeforeTheRest(t *testing.T) {
	const budget = 100
	for name, tc := range map[string]struct {
		data Data
		over bool
	}{
		"json list at the budget":     {Data{Bytes: []byte("[" + strings.Repeat("0,", budget-1) + "0]"), Format: FormatJSON}, false},
		"json list over it":           {Data{Bytes: []byte("[" + strings.Repeat("0,", budget) + "0]"), Format: FormatJSON}, true},
		"json values, then malformed": {Data{Bytes: []byte("[" + strings.Repeat("0,", 3*budget+64) + "}"), Format: FormatJSON}, true},
		"csv header at the budget":    {csvData(numbered(budget) + "\n"), false},
		"csv header, then malformed":  {csvData(strings.Repeat("a,", budget) + "a\n\"x\"y\n"), true},
		"md header, then malformed":   {Data{Bytes: []byte(strings.Repeat("| a ", budget+1) + "|\n|---|\n"), Format: FormatMarkdown}, true},
	} {
		_, _, err := newTestEvaluator().loadOne("t", tc.data, budget)
		if tc.over && !hasCode(err, codeListTooLong) || !tc.over && err != nil {
			t.Errorf("%s: %v; want list_too_long before the rest is read: %v", name, err, tc.over)
		}
	}
}

// numbered is a header of n distinct column names.
func numbered(n int) string {
	names := make([]string, n)
	for i := range names {
		names[i] = "c" + strconv.Itoa(i)
	}
	return strings.Join(names, ",")
}

func TestSniffFormat_GuessesFromTheFirstBytes(t *testing.T) {
	for in, want := range map[string]string{
		"  [1,2]":               FormatJSON,
		"\xEF\xBB\xBF{\"a\":1}": FormatJSON,
		"| a |\n|---|":          FormatMarkdown,
		"a\tb\n1\t2":            FormatTSV,
		"a,b\tc\n":              FormatCSV,
		"sku,price\na,1\n":      FormatCSV,
		"":                      FormatCSV,
		"single column\n1\n":    FormatCSV,
	} {
		if got := SniffFormat([]byte(in)); got != want {
			t.Errorf("SniffFormat(%q) = %s, want %s", in, got, want)
		}
	}
}
