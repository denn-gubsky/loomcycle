package http

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A run's model call that ends before its done event reports no usage. It is
// counted against the caller's budget by estimate, as an unreported gateway
// call is, and kept across a restart; it is not written to the usage ledger,
// which holds only what a provider measured (H-2, ruling R13).

// cutOffCall streams 600 bytes of text and then fails: about 200 estimated
// output tokens, twice the hard budget of strictLimitsServer.
func cutOffCall() []providers.Event {
	return []providers.Event{
		{Type: providers.EventText, Text: strings.Repeat("x", 600)},
		{Type: providers.EventError, Error: "scripted 400: invalid_request_error"},
	}
}

func ledgerTokens(t *testing.T, srv *Server) int64 {
	t.Helper()
	rows, err := srv.store.UsageReport(context.Background(), store.UsageQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	for _, r := range rows {
		n += r.InputTokens + r.OutputTokens + r.CacheCreationTokens + r.CacheReadTokens
	}
	return n
}

// assertBudgetSpent: the next run is refused at admission, and still is after
// the counters are rebuilt from the store (a restart).
func assertBudgetSpent(t *testing.T, srv *Server) {
	t.Helper()
	if code, body := postStrictRun(t, srv, parentRunBody); code != http.StatusTooManyRequests {
		t.Errorf("the next run: status %d, want 429 — the cut-off call cost the budget nothing: %s", code, body)
	}
	if err := srv.SeedLimits(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code, body := postStrictRun(t, srv, parentRunBody); code != http.StatusTooManyRequests {
		t.Errorf("after a restart: status %d, want 429 — the estimate did not survive it: %s", code, body)
	}
}

func TestRunCutOffCall_CountsAgainstTheBudgetNotTheLedger(t *testing.T) {
	prov := &scriptedProvider{scripts: [][]providers.Event{cutOffCall()}, defaultS: finalAnswer}
	srv := strictLimitsServer(t, prov, false)
	postStrictRun(t, srv, parentRunBody)
	if run := runOfAgent(t, srv, "a_parent"); run.Status != store.RunFailed {
		t.Fatalf("run status = %q, want failed on the mid-stream error", run.Status)
	}
	if n := ledgerTokens(t, srv); n != 0 {
		t.Errorf("ledger holds %d tokens, want 0: an estimate is not a measured row", n)
	}
	assertBudgetSpent(t, srv)
}

// A sub-agent builds its own loop options; its cut-off call is counted too.
func TestRunCutOffCall_ASubAgentsCutOffCallCountsAgainstTheBudget(t *testing.T) {
	prov := &scriptedProvider{
		scripts: [][]providers.Event{
			{spawnCall("tu_1", "child"), spend("tool_use", 10)},
			cutOffCall(), // the child's only call
		},
		defaultS: finalAnswer,
	}
	srv := strictLimitsServer(t, prov, false)
	postStrictRun(t, srv, parentRunBody)
	if n := ledgerTokens(t, srv); n != 11 {
		t.Errorf("ledger holds %d tokens, want 11 (the parent's two measured calls)", n)
	}
	assertBudgetSpent(t, srv)
}

// TestRunOptionsCensus_EveryRunChargesCutOffCalls: each loop.RunOptions this
// package builds (a run, a sub-agent, a resumed run) sets ChargeEstimate, so
// no run path lets a cut-off call go uncounted. The resume path has no cheap
// end-to-end test of its own; this is what holds it.
func TestRunOptionsCensus_EveryRunChargesCutOffCalls(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, pkg := range pkgs {
		for _, f := range pkg.Files {
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				sel, ok := lit.Type.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "RunOptions" {
					return true
				}
				if x, ok := sel.X.(*ast.Ident); !ok || x.Name != "loop" {
					return true
				}
				found++
				for _, el := range lit.Elts {
					if kv, ok := el.(*ast.KeyValueExpr); ok {
						if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "ChargeEstimate" {
							return true
						}
					}
				}
				t.Errorf("%s: loop.RunOptions without ChargeEstimate: a call this run cuts off is counted nowhere", fset.Position(lit.Pos()))
				return true
			})
		}
	}
	if found == 0 {
		t.Fatal("found no loop.RunOptions literal; the census is looking in the wrong place")
	}
}
