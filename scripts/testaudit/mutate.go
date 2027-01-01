package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// mutant is one small change to one product file.
type mutant struct {
	file      string // base name
	line, col int
	op        string // what kind of change, for the report
	source    string // the original line, trimmed
	// The bytes [start, end) of the file become text.
	start, end int
	text       string
	// The lines of the function declaration around the change; 0, 0 for a
	// package-level variable.
	funcStart, funcEnd int
}

func (m mutant) String() string {
	return fmt.Sprintf("%s:%d:%d %s: %s", m.file, m.line, m.col, m.op, m.source)
}

func (m mutant) apply(src []byte) []byte {
	return slices.Concat(src[:m.start], []byte(m.text), src[m.end:])
}

// swaps are the comparisons replaced by a neighbour: one that moves the
// boundary, or the opposite equality.
var swaps = map[token.Token]token.Token{
	token.LSS: token.LEQ, token.LEQ: token.LSS,
	token.GTR: token.GEQ, token.GEQ: token.GTR,
	token.EQL: token.NEQ, token.NEQ: token.EQL,
}

// mutantsOf returns the mutants of the named files of dir, in source order.
// Generated files have none.
func mutantsOf(dir string, files []string) ([]mutant, error) {
	var out []mutant
	for _, name := range files {
		src, err := os.ReadFile(filepath.Join(dir, name)) // #nosec G304 -- a file go list names
		if err != nil {
			return nil, err
		}
		ms, err := fileMutants(name, src)
		if err != nil {
			return nil, err
		}
		out = append(out, ms...)
	}
	return out, nil
}

func fileMutants(name string, src []byte) ([]mutant, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	if ast.IsGenerated(f) {
		return nil, nil
	}
	lines := strings.Split(string(src), "\n")
	var out []mutant
	for _, decl := range f.Decls {
		funcStart, funcEnd := 0, 0
		if fn, ok := decl.(*ast.FuncDecl); ok {
			funcStart, funcEnd = position(fset, fn.Pos()).Line, position(fset, fn.End()).Line
		}
		add := func(from, to token.Pos, op, text string) {
			p := position(fset, from)
			out = append(out, mutant{
				file: name, line: p.Line, col: p.Column, op: op,
				source: strings.TrimSpace(lines[p.Line-1]),
				start:  p.Offset, end: offset(fset, to), text: text,
				funcStart: funcStart, funcEnd: funcEnd,
			})
		}
		textOf := func(n ast.Node) string { return string(src[offset(fset, n.Pos()):offset(fset, n.End())]) }
		// A statement is switched off, not removed, so that the variables
		// and imports it uses stay used and the mutant compiles.
		drop := func(list []ast.Stmt) {
			for _, s := range list {
				if op := droppable(s, textOf); op != "" {
					add(s.Pos(), s.End(), op, "if false { "+textOf(s)+" }")
				}
			}
		}
		// A condition is fixed, not negated: any test of the ordinary path
		// notices a negated guard, but only the guard's own test notices that
		// it never fires. It is still evaluated, for the same reason as above.
		fixed := map[ast.Expr]bool{}
		fix := func(cond ast.Expr) {
			fixed[cond] = true
			add(cond.Pos(), cond.End(), "always true", "(("+textOf(cond)+") || true)")
			add(cond.Pos(), cond.End(), "always false", "(("+textOf(cond)+") && false)")
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.GenDecl:
				return n.Tok == token.VAR
			case *ast.BlockStmt:
				drop(n.List)
			case *ast.CaseClause:
				drop(n.Body)
			case *ast.CommClause:
				drop(n.Body)
			case *ast.IfStmt:
				fix(n.Cond)
			case *ast.SwitchStmt:
				if n.Tag == nil {
					for _, clause := range n.Body.List {
						for _, cond := range clause.(*ast.CaseClause).List {
							fix(cond)
						}
					}
				}
			case *ast.BinaryExpr:
				if n.Op == token.LAND || n.Op == token.LOR {
					neutral := " || true)"
					if n.Op == token.LOR {
						neutral = " && false)"
					}
					for _, side := range []ast.Expr{n.X, n.Y} {
						text := textOf(side)
						firstLine, _, _ := strings.Cut(text, "\n")
						add(side.Pos(), side.End(), "without "+firstLine, "(("+text+")"+neutral)
					}
				}
				to, ok := swaps[n.Op]
				if n.Op == token.ADD && isInt(n.Y) {
					to, ok = token.SUB, true
				}
				// Fixing `a == b` both ways already asks more than swapping it.
				if (n.Op == token.EQL || n.Op == token.NEQ) && fixed[n] {
					ok = false
				}
				if ok {
					end := n.OpPos + token.Pos(len(n.Op.String()))
					add(n.OpPos, end, n.Op.String()+" to "+to.String(), to.String())
				}
			case *ast.Ident:
				switch n.Name {
				case "true":
					add(n.Pos(), n.End(), "true to false", "false")
				case "false":
					add(n.Pos(), n.End(), "false to true", "true")
				}
			}
			return true
		})
	}
	return out, nil
}

// droppable names the mutation that switches s off, or "" for a statement left
// alone: a log line no test should have to check, a panic, whose absence mostly
// breaks the build, and the kinds that are not a call, assignment or continue.
func droppable(s ast.Stmt, textOf func(ast.Node) string) string {
	switch s := s.(type) {
	case *ast.ExprStmt:
		call, ok := s.X.(*ast.CallExpr)
		if !ok || textOf(call.Fun) == "panic" || isLogCall(call, textOf) {
			return ""
		}
		return "drop call"
	case *ast.AssignStmt:
		if s.Tok != token.DEFINE {
			return "drop assignment"
		}
	case *ast.BranchStmt:
		if s.Tok == token.CONTINUE {
			return "drop continue"
		}
	}
	return ""
}

func isLogCall(call *ast.CallExpr, textOf func(ast.Node) string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || !strings.Contains(strings.ToLower(textOf(sel.X)), "log") {
		return false
	}
	switch strings.TrimSuffix(sel.Sel.Name, "Context") {
	case "Debug", "Info", "Warn", "Error", "Log", "LogAttrs":
		return true
	}
	return false
}

func isInt(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	return ok && lit.Kind == token.INT
}

// position ignores //line comments: coverage blocks and overlays speak of the
// file as it is on disk.
func position(fset *token.FileSet, p token.Pos) token.Position { return fset.PositionFor(p, false) }

func offset(fset *token.FileSet, p token.Pos) int { return position(fset, p).Offset }
