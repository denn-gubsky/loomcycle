package codejs

import (
	"reflect"

	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/file"
)

// stopFolding makes goja's compiler leave every operator for run time.
//
// The compiler works out an operator whose operands are constant, on a runtime
// of its own that has no limit and cannot be interrupted. One short expression,
// such as a power of BigInt literals, can take all memory there, even in code
// that never runs; and a chain of ??, || or && over constants takes twice as
// long with every link. goja has no switch for it. But it calls an operator
// constant only when its operands are, down to the literals. So each literal
// that is an operand is put in a sequence of one, which has the same value and
// is not constant to the compiler.
//
// It walks the whole AST without recursion, so depth costs no stack.
func stopFolding(prog *ast.Program) {
	seen := map[uintptr]bool{} // a declaration hangs in the AST twice
	todo := []reflect.Value{reflect.ValueOf(prog)}
	for len(todo) > 0 {
		v := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		switch v.Kind() {
		case reflect.Interface:
			if !v.IsNil() {
				todo = append(todo, v.Elem())
			}
		case reflect.Pointer:
			if v.IsNil() || seen[v.Pointer()] {
				continue
			}
			seen[v.Pointer()] = true
			switch n := v.Interface().(type) {
			case *file.File:
				continue
			case *ast.UnaryExpression:
				n.Operand = notConstant(n.Operand)
			case *ast.BinaryExpression:
				n.Left, n.Right = notConstant(n.Left), notConstant(n.Right)
			}
			todo = append(todo, v.Elem())
		case reflect.Slice:
			for i := range v.Len() {
				todo = append(todo, v.Index(i))
			}
		case reflect.Struct:
			for i := range v.NumField() {
				if v.Type().Field(i).IsExported() {
					todo = append(todo, v.Field(i))
				}
			}
		}
	}
}

func notConstant(e ast.Expression) ast.Expression {
	switch e.(type) {
	case *ast.NumberLiteral, *ast.StringLiteral, *ast.BooleanLiteral, *ast.NullLiteral:
		return &ast.SequenceExpression{Sequence: []ast.Expression{e}}
	}
	return e
}
