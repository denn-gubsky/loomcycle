package calc

import (
	"context"
	"encoding/json"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A row whose cells are each far larger than the output cap must cost about
// the cap to render in every format: each cell is cut to the room left
// before it is escaped, quoted or joined, so the cells past the first are
// never touched.
func TestTables_RenderingAHugeRowAllocatesAboutTheCap(t *testing.T) {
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

// A table with no rows still counts its columns against the cell limit.
func TestTables_ATableWithNoRowsCountsItsColumns(t *testing.T) {
	header := make([]string, MaxTableCells+1)
	for j := range header {
		header[j] = "c" + strconv.Itoa(j)
	}
	b, _ := json.Marshal(strings.Join(header, ","))
	_, err := evalWithin(context.Background(), Request{Expr: "csv(s)", Vars: map[string]json.RawMessage{"s": b}}, time.Minute)
	if err == nil || err.Code != string(codeListTooLong) {
		t.Fatalf("a header of %d columns and no rows: %v, want list_too_long", MaxTableCells+1, err)
	}
	b, _ = json.Marshal(strings.Join(header[:MaxTableCells], ","))
	if _, err := evalWithin(context.Background(), Request{Expr: "len(csv(s))", Vars: map[string]json.RawMessage{"s": b}}, time.Minute); err != nil {
		t.Fatalf("a header of %d columns: %v", MaxTableCells, err)
	}
}

// Wide tables: naming many columns, and joining two tables whose columns
// all clash, are linear in the columns. Done by scanning the names per
// column they took billions of comparisons, uncharged, for 50,000 columns.
//
// The check is a ratio, not a wall time: the same expression on 4 times the
// columns must take well under 16 times as long (linear is about 4x; the
// quadratic form is 16x). A wall bound could not tell the two apart on a
// shared CI runner: linear work took 0.3 s under -race on a quiet machine but
// 2 to 6 s under load (2026-12-03), while the quadratic form took 4 to 5 s
// without -race. Load slows both sizes alike, and the fastest of three runs
// of each size drops a passing stall.
func TestTables_WideTablesAreLinearInTheirColumns(t *testing.T) {
	const big, small = 49_999, 12_499 // big/small = 4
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
	fastest := func(expr string, v map[string]json.RawMessage) time.Duration {
		best := time.Duration(1<<63 - 1)
		for range 3 {
			start := time.Now()
			if _, err := evalWithin(context.Background(), Request{Expr: expr, Vars: v}, time.Minute); err != nil {
				t.Fatalf("%s: %v", expr, err)
			}
			best = min(best, time.Since(start))
		}
		return best
	}
	for _, expr := range []string{
		`t = csv(s); size(join(t, t, "k"))`,
		`t = csv(s); [size(select(t, names)), size(select(t, reverse(names)))]`,
	} {
		b, sm := fastest(expr, bigVars), fastest(expr, smallVars)
		t.Logf("%s: %d columns %v, %d columns %v (%.1fx)", expr, big, b, small, sm, float64(b)/float64(sm))
		// 8 sits halfway (on a log scale) between linear's 4 and quadratic's 16.
		if ratio := float64(b) / float64(sm); ratio > 8 {
			t.Errorf("%s: %d columns took %v, %d took %v: %.1fx for 4x the columns, want linear (about 4x)", expr, big, b, small, sm, ratio)
		}
	}
}
