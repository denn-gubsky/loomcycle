package calc

import (
	"context"
	"encoding/json"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sync/semaphore"
)

// errorCases reaches every code in ErrorCodes() at least once.
var errorCases = map[errCode]Request{
	codeSyntax:         {Expr: "1 +"},
	codeUnknownName:    {Expr: "nosuch + 1"},
	codeUnknownFunc:    {Expr: "nosuch(1)"},
	codeArity:          {Expr: "sqrt()"},
	codeType:           {Expr: "1 + true"},
	codeDomain:         {Expr: "sqrt(-1)"},
	codeDivZero:        {Expr: "1/0"},
	codeOverflow:       {Expr: "exp(1000)"},
	codeTooLarge:       {Expr: "9^9^9"},
	codeIndex:          {Expr: "[1][0]"},
	codeShape:          {Expr: "[1] + [1, 2]"},
	codeRecursion:      {Expr: "f(x) = f(x)"},
	codeReservedName:   {Expr: "pi = 3"},
	codeBadRequest:     {Expr: "1", Digits: -1},
	codeBadVar:         {Expr: "x", Vars: map[string]json.RawMessage{"x": json.RawMessage(`{}`)}},
	codeExprTooLong:    {Expr: strings.Repeat("1", MaxExprBytes+1)},
	codeVarsTooLarge:   {Expr: "1", Vars: map[string]json.RawMessage{"x": json.RawMessage(`"` + strings.Repeat("a", MaxVarsBytes) + `"`)}},
	codeStepLimit:      {Expr: "sort(1:70000)"},
	codeListTooLong:    {Expr: "1:2000000"},
	codeTooDeep:        {Expr: strings.Repeat("(", MaxDepth+1) + "1" + strings.Repeat(")", MaxDepth+1)},
	codeEmptyStatement: {Expr: ""},
	codeBadDate:        {Expr: `date("11/12/2026")`},
	codeUnknownUnit:    {Expr: `convert(1, "furlong", "m")`},
	codeDimension:      {Expr: `convert(1, "kg", "m")`},
	codeNoConvergence:  {Expr: "integrate(x -> 1/x, 0, 1)"},
	codeColumn:         {Expr: `t = csv("a,b\n1,2"); t.c`},
	codeBadData:        {Expr: "t", Data: map[string]Data{"t": {Bytes: []byte("{"), Format: FormatJSON}}},
	// time_limit and canceled need a context; see their own tests.
}

func TestErrorCodes_EachDeclaredCodeIsReachable(t *testing.T) {
	covered := map[string]bool{string(codeTimeLimit): true, string(codeCanceled): true}
	for code, req := range errorCases {
		_, err := evalLong(req)
		if !hasCode(err, code) {
			t.Errorf("%s: got %v", code, err)
			continue
		}
		if err.Detail == "" {
			t.Errorf("%s: empty detail", code)
		}
		covered[string(code)] = true
	}
	var missing []string
	for _, c := range ErrorCodes() {
		if !covered[c] {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		t.Errorf("declared codes with no reaching case: %v", missing)
	}
	if !sort.StringsAreSorted(ErrorCodes()) || len(ErrorCodes()) != len(allCodes) {
		t.Errorf("ErrorCodes() = %v", ErrorCodes())
	}
}

// assertFast checks that expr is refused with code before the work starts. The
// guard's failure mode is doing the work, which takes seconds: the cheapest such
// case (a factorial of 10^6, or a 500 x 500 product) took 2.7 s under -race on the
// CI VM. A refusal takes microseconds, but on a loaded runner a single attempt
// can stall for tens of milliseconds (80 ms on 2026-12-03, failing a 50 ms bound
// with no work done). So the bound is 250 ms, still ten times under the work, and
// the fastest of three attempts counts: a load stall is transient, the work is not.
// An operand that is itself large takes longer to build than that under -race, so
// its bound is 2 s.
func assertFast(t *testing.T, expr string, code errCode) {
	t.Helper()
	bound := 250 * time.Millisecond
	if strings.Contains(expr, "ones(300)") || strings.Contains(expr, "ones(500)") {
		bound = 2 * time.Second
	}
	fastest := time.Duration(1<<63 - 1)
	for range 3 {
		start := time.Now()
		if _, err := evalLong(Request{Expr: expr}); !hasCode(err, code) {
			t.Fatalf("Eval(%.200q): %v, want %s", expr, err, code)
		}
		fastest = min(fastest, time.Since(start))
		if fastest <= bound || os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "1" {
			return
		}
	}
	t.Errorf("%s took %v at best of 3; it must be refused before the work", expr, fastest)
}

// A size that can be known before the work is checked before the work.
func TestLimits_HugeResultsAreRefusedBeforeWork(t *testing.T) {
	const (
		r300 = "r = ones(300); A = map(r, x -> r); "
		c300 = "r = ones(300) * 1i; A = map(r, x -> r); "
		r501 = "r = ones(501); A = map(r, x -> r); "
	)
	for code, exprs := range map[errCode][]string{
		codeListTooLong: {"1:10^12", "range(0, 1, 10^-9)"},
		codeTooLarge: {
			"9^9^9", "factorial(10^6)", "factorial(10^18)", "(10^6)!", "fib(10^9)",
			"binomial(10^9, 5*10^8)", "permutations(10^9, 10^6)", "shl(1, 10^9)",
			"1e99999999", "1" + strings.Repeat("0", 5000), "0x" + strings.Repeat("f", 5000),
			// Matrices over the element cap: a 501 × 501 one is built for a
			// handful of steps.
			r501 + "inv(A)", r501 + "det(A)", r501 + "svd(A)", r501 + "eig(A)", r501 + "A * A",
			r501 + "lstsq(A, r)", r501 + "transpose(A)", r501 + "mean(A)",
			"r = ones(501) * 1i; A = map(r, x -> r); A * A",
			"zeros(501, 500)", "ones(250001)", "identity(501)", "kron(ones(1, 600), ones(600, 1))",
			"r = ones(600); qr(map(r, x -> [1]))",
			"polyroots(ones(502))", // a 501 × 501 companion matrix
			// A matrix power is ~log2(n) products of n³ each: the 15th power
			// of a 300 × 300 matrix (six products) and its -7th (an inverse
			// and four products) are over the work cap, its square is not.
			r300 + "A^15", r300 + "A^-7", c300 + "A^15", "r = ones(500); A = map(r, x -> r); A^3",
		},
	} {
		for _, expr := range exprs {
			assertFast(t, expr, code)
		}
	}
	checkTexts(t, []textCase{{r300 + "B = A^2; B[1, 1]", "300"}})
	// Over the bit cap but within float range: a float, not an error.
	if r := mustEval(t, "1.0001^100000"); r.Exact {
		t.Errorf("1.0001^100000 reported exact")
	}
}

// Every pass over the data is charged in steps, so the step limit bounds the
// work and not only the size of the list. Each row measures what one
// expression charges after its setup, then evaluates it again with fewer steps
// than that left: cheaper and sharper than running a million steps to see the
// limit reached.
func TestLimits_WorkIsChargedByItsSize(t *testing.T) {
	t.Parallel()
	const (
		n = 1000
		// xs repeats its values, so functions that compare them do work.
		xs = "xs = map(1:1000, i -> i % 7 + 1)"
		rs = "rs = 1:1000"
		// x has 16,001 bits: 31 steps of bitStepCost each.
		big     = "x = 2^16000"
		bigCost = 16001 / bitStepCost
	)
	for _, c := range []struct {
		setup, expr string
		min         int
	}{
		{xs, "mean(xs)", n},
		{xs, "median(xs)", sortCost(n)},
		{xs, "mode(xs)", sortCost(n)},
		{xs, "rank(xs)", sortCost(n) + n},
		{xs, "quantile(xs, 0)", sortCost(n)},
		{xs, "sort(xs)", sortCost(n)},
		{xs, "spread(xs)", n},
		{xs, "geomean(xs)", n},
		{xs, "harmmean(xs)", n},
		{xs, "wmean(xs, xs)", 2 * n},
		{xs, "variance(xs)", 3 * n},
		{xs, "zscore(xs)", 4 * n},
		{xs, "cumsum(xs)", n},
		{xs, "diff(xs)", n},
		{xs, "covariance(xs, xs)", 3 * n},
		{xs, "correlation(xs, xs)", 9 * n},
		{xs, "linreg(xs, xs)", 6 * n},
		{xs, "npv(0.1, xs)", n},
		{"f = map(1:1000, i -> if(i == 1, -4000, i % 7 + 1))", "irr(f)", n},
		{rs, "polyval(rs, 1)", n},
		{rs, "interp(5, rs, rs)", n},
		{rs, "polyfit(rs, rs, 3)", 2 * n},
		{rs, "1:1000", n},
		{rs, "map(rs, v -> v * 2)", 4 * n},
		{rs + "; f(v) = v + 1", "reduce(rs, (a, b) -> f(a))", 6 * n},
		{rs, `convert(rs, "m", "km")`, n},
		{"v = (1:1000) * 1i", "v .* v", n},
		{"half = 1/2", "binomcdf(500, 1000, half)", 501}, // the exact sum, a term at a time
		// Big numbers charge by their bits, so a long list of them runs out
		// of steps before it holds gigabytes.
		{rs + "; " + big, "rs * x", n * (1 + bigCost)},
		{big, "base(x, 2)", bigCost}, // and by the digits written
		// A key writes every nested value, every digit and every quoted byte.
		{"a = 1:100; l = map(1:100, i -> a)", "unique(l)", 2 * 100 * 100},
		{big + "; l = map(1:100, i -> x + i)", "unique(l)", 100 * (1 + bigCost)},
		{"l = map(1:1000, i -> base(i, 2))", "unique(l)", 3 * n},
		// A matrix routine charges reading it, the n³ work before it runs
		// and each value it returns (here 100 eigenvalues and the vectors).
		{"A = map(1:100, i -> map(1:100, j -> (i * 7 + j * 3) % 11))", "eig(A)", 100*100 + 100*100*100/matrixWorkPerStep + 100 + 100*100},
		{"A = ones(50, 50)", "A * A", 2*50*50 + 50*50*50/exactMulDiv},
		// A method pays for its function's own work.
		// 15 evaluations an interval: the steps end inside the left and then
		// the right half of the first split.
		{rs, "integrate(x -> sum(rs) * 0 + 1 / (x^2 + 0.0001), -1, 1)", 26 * n},
		{rs, "integrate(x -> sum(rs) * 0 + 1 / (x^2 + 0.0001), -1, 1)", 41 * n},
		{rs, "root(x -> sum(rs) * 0 + x - 0.3, 0, 1)", 3 * n},
	} {
		e := newTestEvaluator()
		run := func(src string) (err *Error) {
			stmts, err := parse(src)
			for _, s := range stmts {
				if _, err = e.eval(s, e.global); err != nil {
					return err
				}
			}
			return err
		}
		if err := run(c.setup); err != nil {
			t.Errorf("setup %q: %v", c.setup, err)
			continue
		}
		before := e.steps
		if err := run(c.expr); err != nil || e.steps-before < c.min {
			t.Errorf("after %q, %s charged %d steps (%v), want at least %d", c.setup, c.expr, e.steps-before, err, c.min)
		}
		// With fewer steps left than that, the same expression is refused.
		e.steps = MaxSteps - c.min + 1
		if err := run(c.expr); !hasCode(err, codeStepLimit) {
			t.Errorf("after %q, %s with %d steps left: %v, want step_limit", c.setup, c.expr, c.min-1, err)
		}
	}
}

// Inputs that reach a limit only once they are large. They share nothing, so
// they run in parallel.
func TestLimits_LargeInputsAreRefused(t *testing.T) {
	t.Parallel()
	jsonVar := func(name, s string) map[string]json.RawMessage {
		b, _ := json.Marshal(s)
		return map[string]json.RawMessage{name: b}
	}
	rows := func(n int) map[string]json.RawMessage { return jsonVar("s", "k\n"+strings.Repeat("1\n", n)) }
	long := strings.Repeat("x", 900_000)
	longKey := rows(100)
	longKey["long"] = jsonVar("long", long)["long"]
	header := make([]string, MaxTableCells+1)
	for j := range header {
		header[j] = "c" + strconv.Itoa(j)
	}
	for _, c := range []struct {
		name string
		req  Request
		code errCode // "" when the input is at the limit and answered
	}{
		// The steps run out before the sort: 70,000 values cost 70,000 steps
		// to build and 1.1 million to sort.
		{"a sort over the step limit", Request{Expr: "sort(1:70000)"}, codeStepLimit},
		{"a table at the cell limit", Request{Expr: "len(csv(s))", Vars: rows(MaxTableCells)}, ""},
		{"a table over the cell limit", Request{Expr: "len(csv(s))", Vars: rows(MaxTableCells + 1)}, codeListTooLong},
		// A table with no rows still counts its columns.
		{"a header at the cell limit", Request{Expr: "len(csv(s))", Vars: jsonVar("s", strings.Join(header[1:], ","))}, ""},
		{"a header over the cell limit", Request{Expr: "len(csv(s))", Vars: jsonVar("s", strings.Join(header, ","))}, codeListTooLong},
		// 160,000 rows, refused from the pair count, not after building them.
		{"a self-join of 400 equal keys", Request{Expr: `t = csv(s); join(t, t, "k")`, Vars: rows(400)}, codeListTooLong},
		// Each table fits; the list passes the nested-size bound, which
		// counts cells.
		{"a list of eleven full tables", Request{Expr: "t = csv(s); [t, t, t, t, t, t, t, t, t, t, t]", Vars: rows(MaxTableCells)}, codeListTooLong},
		// A long string costs few steps per row, so the keys built from it
		// are bounded in bytes, for each function that builds keys.
		{"a join on long keys", Request{Expr: `t = addcol(csv(s), "x", long); join(t, t, "x")`, Vars: longKey}, codeTooLarge},
		{"a groupby on long keys", Request{Expr: `t = addcol(csv(s), "x", long); groupby(t, "x")`, Vars: longKey}, codeTooLarge},
		{"unique on long strings", Request{Expr: "len(unique(map(1:20, i -> l)))", Vars: jsonVar("l", long)}, codeTooLarge},
		// The written size is bounded before json.Marshal expands a shared
		// value: 18 MB here.
		{"a written result over the byte limit", Request{Expr: "map(1:20, i -> l)", Vars: jsonVar("l", long), Write: FormatJSON}, codeTooLarge},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			_, err := evalLong(c.req)
			if c.code == "" && err != nil || c.code != "" && !hasCode(err, c.code) {
				t.Errorf("err = %v, want %q", err, c.code)
			}
		})
	}
}

func TestLimits_ADeadlineOrACancelStopsTheEvaluationMidway(t *testing.T) {
	for _, code := range []errCode{codeTimeLimit, codeCanceled} {
		ctx, cancel := context.WithCancel(context.Background())
		if code == codeTimeLimit {
			ctx, cancel = context.WithTimeout(context.Background(), 5*time.Millisecond)
		} else {
			time.AfterFunc(5*time.Millisecond, cancel)
		}
		start := time.Now()
		_, err := Eval(ctx, Request{Expr: "sum(map(1:300000, x -> x/3)) + sum(1:300000)"})
		if !hasCode(err, code) {
			t.Errorf("err = %v, want %s", err, code)
		}
		if d := time.Since(start); d > 500*time.Millisecond && os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") != "1" {
			t.Errorf("%s honoured after %v", code, d)
		}
		cancel()
		// A context that has already ended stops even the smallest call.
		if _, err := Eval(ctx, Request{Expr: "1"}); !hasCode(err, code) {
			t.Errorf("ended ctx: err = %v, want %s", err, code)
		}
	}
}

func TestLimits_LongOutputIsTruncatedWithAFlag(t *testing.T) {
	t.Parallel()
	r, err := evalLong(Request{Expr: "v = 1:100000; v"})
	if err != nil {
		t.Fatal(err)
	}
	if !r.Truncated || r.Result != nil || len(r.Text) > MaxOutputBytes {
		t.Fatalf("truncated=%v result-nil=%v len=%d", r.Truncated, r.Result == nil, len(r.Text))
	}
	if r.Assigned["v"] != nil {
		t.Errorf("an assigned value past the budget must be null")
	}
	if len(r.Shape) != 1 || r.Shape[0] != 100000 {
		t.Errorf("shape = %v", r.Shape)
	}
	if r := mustEval(t, "len(1:1000)"); r.Truncated {
		t.Errorf("a short result was flagged truncated")
	}
}

func TestLimits_DeepNestingIsRefused(t *testing.T) {
	for _, expr := range []string{
		strings.Repeat("-", MaxDepth+5) + "1",
		strings.Repeat("[", MaxDepth+5) + strings.Repeat("]", MaxDepth+5),
		strings.Repeat("2^", MaxDepth+5) + "1",
		strings.Repeat("not ", MaxDepth+5) + "true",
		strings.Repeat("x -> ", MaxDepth+5) + "1",
	} {
		wantCode(t, expr, codeTooDeep)
	}
	// A chain of distinct functions deeper than MaxCallDepth.
	var b strings.Builder
	b.WriteString("f0(x) = x\n")
	for i := 1; i <= MaxCallDepth+1; i++ {
		b.WriteString("f" + strconv.Itoa(i) + "(x) = f" + strconv.Itoa(i-1) + "(x)\n")
	}
	b.WriteString("f" + strconv.Itoa(MaxCallDepth+1) + "(1)")
	wantCode(t, b.String(), codeTooDeep)
}

// doubling builds a list whose expanded size doubles at each of depth
// levels while costing O(depth) steps: every level holds two references
// to the level below.
func doubling(depth int, tail string) string {
	var b strings.Builder
	b.WriteString("l0 = [1, 1]\n")
	for i := 1; i <= depth; i++ {
		b.WriteString("l" + strconv.Itoa(i) + " = [l" + strconv.Itoa(i-1) + ", l" + strconv.Itoa(i-1) + "]\n")
	}
	b.WriteString(tail)
	return b.String()
}

// TestSharing_DoublingListsAreRefusedAtConstruction: a list's size counts
// every nested element, shared references expanded, so no later walk
// (exactness, shape, rendering, the Assigned map) can be exponential.
func TestSharing_DoublingListsAreRefusedAtConstruction(t *testing.T) {
	skipTiming := os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "1"
	for name, expr := range map[string]string{
		"literal result":     doubling(60, "l60"),
		"assigned only":      doubling(60, "0"),
		"literal shallow":    doubling(24, "l24"),
		"assigned shallow":   doubling(24, "0"),
		"reduce":             "reduce(1:60, (acc, i) -> [acc, acc], [1])",
		"map":                "reduce(1:60, (acc, i) -> map([1, 2], j -> acc), 1)",
		"zip":                "reduce(1:60, (acc, i) -> zip([acc, acc], [acc, acc]), 1)",
		"index gather":       "reduce(1:60, (acc, i) -> [acc][[1, 1]], 1)",
		"user function":      "d(v) = [v, v]; d(d(d(d(d(d(d(d(d(d(d(d(d(d(d(d(d(d(d(d(d(d(d(d(1))))))))))))))))))))))))",
		"shared then joined": "a = 1:2000; b = map(1:300, i -> a); [b, b]",
	} {
		start := time.Now()
		_, err := evalExpr(expr)
		// The wall-clock bound flakes on a loaded -race runner; pull requests
		// set LOOMCYCLE_TEST_SKIP_TIMING=1 and the nightly run checks it.
		if d := time.Since(start); d > 100*time.Millisecond && !skipTiming {
			t.Errorf("%s: took %v", name, d)
		}
		if !hasCode(err, codeListTooLong) {
			t.Errorf("%s: err = %v, want list_too_long", name, err)
		}
	}
	// Under the bound, sharing is fine.
	checkTexts(t, []textCase{{doubling(10, "len(l10)"), "2"}})
	// A list is measured once: measured again at every use, a shared one
	// would be walked up to the size limit each time.
	e, shared := newTestEvaluator(), []val{exactInt64(1)}
	e.size(shared)
	shared[0] = []val{exactInt64(1), exactInt64(2)}
	if got := e.size(shared); got != 1 {
		t.Errorf("a list measured before was walked again: size %d, want the first answer, 1", got)
	}
}

// A row whose cells are each far larger than the output cap must cost about
// the cap to render in every format: each cell is cut to the room left
// before it is escaped, quoted or joined, so the cells past the first are
// never touched.
func TestLimits_RenderingAHugeRowAllocatesAboutTheCap(t *testing.T) {
	cell := strings.Repeat(`a|"b`, 250_000) // 1 MB; escaping and quoting double it
	names := make([]string, 20)
	cols := make([][]val, 20)
	for j := range cols {
		names[j] = "c" + strconv.Itoa(j)
		cols[j] = []val{cell}
	}
	tbl := &tableVal{names: names, cols: cols} // rendering reads no index
	for _, format := range []string{FormatJSON, FormatMarkdown, FormatCSV} {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		w := &capWriter{limit: MaxOutputBytes}
		renderResult(w, tbl, DefaultDigits, format)
		runtime.ReadMemStats(&after)
		if !w.over || w.b.Len() > MaxOutputBytes {
			t.Errorf("%s: over %v, %d bytes", format, w.over, w.b.Len())
		}
		// 20 cells of 1 MB would be 20-40 MB rendered whole.
		if got := after.TotalAlloc - before.TotalAlloc; got > 2<<20 {
			t.Errorf("%s: rendering allocated %d bytes, want about the %d-byte cap", format, got, MaxOutputBytes)
		}
	}
}

// Wide tables: naming many columns, and joining two tables whose columns
// all clash, are linear in the columns. Done by scanning the names per
// column they took billions of comparisons, uncharged, for 50,000 columns.
//
// The check is a ratio, not a wall time: one evaluation over n columns against
// eight over n/8, which is the same work when it is linear and eight times as
// much when it is quadratic. A wall bound could not tell the two apart on a
// shared CI runner: linear work took 0.3 s under -race on a quiet machine but
// 2 to 6 s under load (2026-12-03), while the quadratic form took 4 to 5 s
// without -race. The two sides take about as long and run in turn, so load
// slows both alike, and the fastest run of each counts; while the ratio is too
// high more rounds follow, which drops a passing stall, not a quadratic loop.
func TestLimits_WideTablesAreLinearInTheirColumns(t *testing.T) {
	skipTiming := os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "1"
	const big, small = 49_999, 6_249 // big/small = 8
	vars := func(n int) map[string]json.RawMessage {
		header := make([]string, n)
		for j := range header {
			header[j] = "c" + strconv.Itoa(j)
		}
		text, _ := json.Marshal("k," + strings.Join(header, ",") + "\n1," + strings.Repeat("2,", n-1) + "2")
		names, _ := json.Marshal(header)
		return map[string]json.RawMessage{"s": text, "names": names}
	}
	bigVars, smallVars := vars(big), vars(small)
	took := func(times int, expr string, v map[string]json.RawMessage) time.Duration {
		start := time.Now()
		for range times {
			if _, err := evalLong(Request{Expr: expr, Vars: v}); err != nil {
				t.Fatalf("%s: %v", expr, err)
			}
		}
		return time.Since(start)
	}
	for _, expr := range []string{
		`t = csv(s); size(join(t, t, "k"))`,
		`t = csv(s); [size(select(t, names)), size(select(t, reverse(names)))]`,
	} {
		if skipTiming { // the verdict is a ratio of wall times; the nightly run takes it
			took(1, expr, smallVars)
			continue
		}
		whole, parts, ratio := time.Duration(1<<63-1), time.Duration(1<<63-1), 0.0
		for round := 1; round <= 5; round++ {
			whole, parts = min(whole, took(1, expr, bigVars)), min(parts, took(8, expr, smallVars))
			ratio = float64(whole) / float64(parts)
			if ratio <= 4 {
				break
			}
		}
		if ratio > 4 {
			t.Errorf("%s: %d columns took %v, 8 times %d took %v: %.1fx, want linear (about 1x)", expr, big, whole, small, parts, ratio)
		}
	}
}

// Heavy work (a matrix operation over the gate's threshold, a load of data)
// takes one slot of Request.Gate, waits for it under the call's own
// deadline, and gives it back. Anything else never waits.
func TestLimits_HeavyWorkWaitsForAGateSlot(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		req  Request
		want string
		free bool // does not need the gate
	}{
		{"a large matrix operation", Request{Expr: "inv(identity(101) * 2)[1, 1]"}, "0.5", false}, // 10,201 elements
		{"polyroots of degree 101", Request{Expr: "size(polyroots(ones(102)))"}, "[101]", false},
		{"a load", Request{Expr: "len(t)", Data: map[string]Data{"t": csvData("a\n1\n")}}, "1", false},
		{"a call with no data", Request{Expr: "1"}, "1", true},
		{"a small matrix operation", Request{Expr: "inv(identity(3) * 2)[1, 1]"}, "0.5", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			gate := semaphore.NewWeighted(1)
			if !gate.TryAcquire(1) {
				t.Fatal("fresh gate is full")
			}
			c.req.Gate = gate
			if c.free {
				if r, err := evalLong(c.req); err != nil || r.Text != c.want {
					t.Errorf("with the gate held: %q, %v; want %q", r.Text, err, c.want)
				}
				return
			}
			if _, err := evalWithin(context.Background(), c.req, 100*time.Millisecond); !hasCode(err, codeTimeLimit) {
				t.Errorf("with the gate held: err = %v, want time_limit", err)
			}
			gate.Release(1)
			if r, err := evalLong(c.req); err != nil || r.Text != c.want {
				t.Errorf("with the gate free: %q, %v; want %q", r.Text, err, c.want)
			}
			if !gate.TryAcquire(1) {
				t.Error("the slot was not given back")
			}
		})
	}
}

// heavy refuses work over MaxMatrixWork before charging or running it. The
// element cap keeps every operation today at or under it (r·k·c is at most
// 250,000^1.5); this pins the guard for an operation whose work formula
// could outgrow the elements.
func TestLimits_HeavyRefusesWorkOverTheCap(t *testing.T) {
	e := newTestEvaluator()
	if _, err := e.heavy(10, MaxMatrixWork+1, "the test", 0); !hasCode(err, codeTooLarge) {
		t.Fatalf("err = %v, want too_large", err)
	}
	if e.steps != 0 {
		t.Errorf("a refused operation charged %d steps", e.steps)
	}
	release, err := e.heavy(10, MaxMatrixWork, "the test", 0)
	if err != nil {
		t.Fatalf("work at the cap: %v", err)
	}
	release()
}

func TestNewGate_HasOneSlotPerProcessor(t *testing.T) {
	n := int64(runtime.GOMAXPROCS(0))
	g := NewGate()
	if !g.TryAcquire(n) {
		t.Fatalf("the gate has fewer than %d slots", n)
	}
	if g.TryAcquire(1) {
		t.Errorf("the gate has more than %d slots", n)
	}
}
