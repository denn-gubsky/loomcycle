package main

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// shingle is five consecutive tokens of a test body. Two tests are compared by
// the share of shingles they have in common, which sees a changed literal as
// no change and an added statement as a small one.
type shingle [5]string

type testBody struct {
	name     string
	pos      token.Position
	shingles map[shingle]bool
	// copyReason is what the doc comment says after copyMark.
	copyReason string
}

// clones prints, per package directory, the groups of tests that are near
// copies: candidates for the rows of one table.
func clones(w io.Writer, min float64, dirs []string) error {
	if min <= 0 || min > 1 {
		return fmt.Errorf("-min %v is not above 0 and at most 1", min)
	}
	for _, dir := range dirs {
		tests, err := testBodies(dir)
		if err != nil {
			return err
		}
		groups := groupClones(tests, min)
		n := 0
		for _, g := range groups {
			n += len(g)
		}
		fmt.Fprintf(w, "%s: %d tests, %d groups of near copies holding %d tests\n", dir, len(tests), len(groups), n)
		for _, g := range groups {
			fmt.Fprintf(w, "\n  %d near copies\n", len(g))
			for _, t := range g {
				fmt.Fprintf(w, "    %s:%d %s\n", t.pos.Filename, t.pos.Line, t.name)
			}
		}
	}
	return nil
}

func testBodies(dir string) ([]testBody, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s holds no test files", dir)
	}
	var tests []testBody
	for _, file := range files {
		src, err := os.ReadFile(file) // #nosec G304 -- the operator names the directory
		if err != nil {
			return nil, err
		}
		in, err := fileTests(file, src)
		if err != nil {
			return nil, err
		}
		tests = append(tests, in...)
	}
	return tests, nil
}

func fileTests(file string, src []byte) ([]testBody, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, src, parser.SkipObjectResolution|parser.ParseComments)
	if err != nil {
		return nil, err
	}
	var tests []testBody
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Body == nil || !strings.HasPrefix(fn.Name.Name, "Test") || fn.Name.Name == "TestMain" {
			continue
		}
		start, end := offset(fset, fn.Body.Lbrace)+1, offset(fset, fn.Body.Rbrace)
		tests = append(tests, testBody{fn.Name.Name, fset.PositionFor(fn.Pos(), false), shingles(src[start:end]), copyReason(fn.Doc)})
	}
	return tests, nil
}

// shingles reads a body's tokens with every string and number made equal and
// comments left out, since those are what a copied test changes.
func shingles(body []byte) map[shingle]bool {
	var s scanner.Scanner
	fset := token.NewFileSet()
	s.Init(fset.AddFile("", -1, len(body)), body, nil, 0)
	set := map[shingle]bool{}
	var last shingle
	for n := 1; ; n++ {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			return set
		}
		text := tok.String()
		if tok == token.IDENT {
			text = lit
		}
		copy(last[:], last[1:])
		last[len(last)-1] = text
		if n >= len(last) {
			set[last] = true
		}
	}
}

// groupClones joins every two tests at least min alike, and returns the groups
// of two or more, largest first. Joining is transitive, so the ends of a long
// group may be less alike than min.
func groupClones(tests []testBody, min float64) [][]testBody {
	group := make([]int, len(tests))
	for i := range tests {
		group[i] = i
		for j := range i {
			if group[j] != group[i] && similarity(tests[i].shingles, tests[j].shingles) >= min {
				from, to := group[i], group[j]
				for k := range i + 1 {
					if group[k] == from {
						group[k] = to
					}
				}
			}
		}
	}
	byGroup := make([][]testBody, len(tests))
	for i, t := range tests {
		byGroup[group[i]] = append(byGroup[group[i]], t)
	}
	out := slices.DeleteFunc(byGroup, func(g []testBody) bool { return len(g) < 2 })
	slices.SortStableFunc(out, func(a, b []testBody) int { return cmp.Compare(len(b), len(a)) })
	return out
}

// similarity is the size of the intersection over the size of the union.
func similarity(a, b map[shingle]bool) float64 {
	common := 0
	for s := range a {
		if b[s] {
			common++
		}
	}
	all := len(a) + len(b) - common
	if all == 0 {
		return 0
	}
	return float64(common) / float64(all)
}
