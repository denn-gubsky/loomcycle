//go:build !race

// Not under the race detector: each is one goroutine reading the source of the
// whole repository. CI runs them plain (scripts/ci/race-excluded-tests.sh).

package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Go offers the post-quantum key exchange (X25519MLKEM768) by default, on
// every TLS connection loomcycle makes or serves. Two things would switch it
// off without a sign: a tls.Config that lists its own CurvePreferences, and a
// GODEBUG setting. Neither may appear (RFC JD §2): traffic recorded today
// without it can be opened once a quantum computer exists.
func TestTLS_NothingTurnsOffThePostQuantumKeyExchange(t *testing.T) {
	root := moduleRoot(t)
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && (d.Name() == "testdata" || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if weakensKeyExchange(src) {
				rel, _ := filepath.Rel(root, path)
				t.Errorf("%s sets CurvePreferences or a tlsmlkem GODEBUG: leave the key exchange to Go's default", rel)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"go.mod", "Dockerfile"} {
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "mlkem=0") {
			t.Errorf("%s turns ML-KEM off", f)
		}
	}
}

func TestWeakensKeyExchange_SeesBothWays(t *testing.T) {
	for src, want := range map[string]bool{
		"package p\nvar c = tls.Config{MinVersion: 1}":                      false,
		"package p\n// CurvePreferences is left alone\nvar c = 1":           false,
		"package p\nvar c = tls.Config{CurvePreferences: []tls.CurveID{1}}": true,
		"package p\nfunc f() { c.CurvePreferences = nil }":                  true,
		"//go:debug tlsmlkem=0\npackage p":                                  true,
	} {
		if got := weakensKeyExchange([]byte(src)); got != want {
			t.Errorf("%q: %v, want %v", src, got, want)
		}
	}
}

func weakensKeyExchange(src []byte) bool {
	s := string(src)
	if strings.Contains(s, "mlkem=0") {
		return true
	}
	if !strings.Contains(s, "CurvePreferences") {
		return false
	}
	f, err := parser.ParseFile(token.NewFileSet(), "x.go", src, 0)
	if err != nil {
		return true
	}
	found := false
	ast.Inspect(f, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == "CurvePreferences" {
			found = true
		}
		return !found
	})
	return found
}
