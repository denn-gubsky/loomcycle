package loop

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"testing"
)

// TestFixtures_ProviderErrorsAreTyped: a scripted provider in this package
// makes its error events with the providers.StreamError constructors, as the
// drivers do. The recovery tests used to script bare strings no driver sends
// mid-stream ("anthropic 503: stream interrupted"), and passed while a real
// failure was neither retried nor sent to the fallback (RFC JL §2).
func TestFixtures_ProviderErrorsAreTyped(t *testing.T) {
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if lit, ok := n.(*ast.CompositeLit); ok && isErrorEventLiteral(lit) {
				t.Errorf("%s: an EventError written as a literal: use providers.NewStreamProviderError(…).Event(), "+
					"NewStreamReadError or NewStreamTruncated", fset.Position(lit.Pos()))
			}
			return true
		})
	}
}

// isErrorEventLiteral reports whether lit is {Type: providers.EventError, …}.
func isErrorEventLiteral(lit *ast.CompositeLit) bool {
	for _, el := range lit.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, _ := kv.Key.(*ast.Ident)
		val, _ := kv.Value.(*ast.SelectorExpr)
		if key != nil && key.Name == "Type" && val != nil && val.Sel.Name == "EventError" {
			return true
		}
	}
	return false
}
