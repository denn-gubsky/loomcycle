package codejs

import (
	"fmt"
	"math/big"
	"reflect"

	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/file"
	"github.com/dop251/goja/token"
)

// maxFoldedKey is the number of literals a computed key may have to be left to
// the compiler.
const maxFoldedKey = 100

// prepare makes a parsed source safe to hand to goja's compiler, which has no
// limits of its own and cannot be interrupted. It refuses a source with too long
// a chain (see maxLinks) or with regular expressions too large to compile (see
// regexpSize), and makes the compiler leave every operator for run time.
//
// The compiler works out an operator whose operands are constant on a runtime
// of its own. One short expression, such as a power of BigInt literals, can take
// all memory there, even in code that never runs; and a chain of ??, || or &&
// over constants takes twice as long with every link. goja has no switch for it.
// But it calls an operator constant only when its operands are, down to the
// literals. So each literal that is an operand is put in a sequence of one,
// which has the same value and is not constant to the compiler.
//
// The one place where the difference shows is a computed key: a class field
// takes a function's name, and an object the key "__proto__", from a constant
// key otherwise than from one worked out at run time. Such a key is left alone
// when working it out is cheap.
//
// The walk does not recurse, so depth costs no stack.
func prepare(prog *ast.Program) error {
	type node struct {
		v     reflect.Value
		links int
	}
	seen := map[uintptr]bool{} // a declaration hangs in the AST twice
	key := func(e ast.Expression, computed bool) {
		if computed && cheapConstant(e) {
			seen[reflect.ValueOf(e).Pointer()] = true
		}
	}
	regexps := 0
	todo := []node{{reflect.ValueOf(prog), 0}}
	for len(todo) > 0 {
		v, links := todo[len(todo)-1].v, todo[len(todo)-1].links
		todo = todo[:len(todo)-1]
		switch v.Kind() {
		case reflect.Interface:
			if !v.IsNil() {
				todo = append(todo, node{v.Elem(), links})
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
			case *ast.PropertyKeyed:
				key(n.Key, n.Computed)
			case *ast.FieldDefinition:
				key(n.Key, n.Computed)
			case *ast.MethodDefinition:
				key(n.Key, n.Computed)
			case *ast.RegExpLiteral:
				if regexps += regexpSize(n.Pattern, n.Flags); regexps > maxRegexpSize {
					return fmt.Errorf("the regular expressions are too large once their counted repeats, such as (...){100}, are written out; the limit for all of them together is %d characters", maxRegexpSize)
				}
			}
			if links++; links > maxLinks {
				return fmt.Errorf("the code has a chain of operators, calls or members, or nesting, more than %d long; split it", maxLinks)
			}
			todo = append(todo, node{v.Elem(), links})
		case reflect.Slice:
			for i := range v.Len() {
				todo = append(todo, node{v.Index(i), links})
			}
		case reflect.Struct:
			for i := range v.NumField() {
				if v.Type().Field(i).IsExported() {
					todo = append(todo, node{v.Field(i), links})
				}
			}
		}
	}
	return nil
}

func notConstant(e ast.Expression) ast.Expression {
	switch e.(type) {
	case *ast.NumberLiteral, *ast.StringLiteral, *ast.BooleanLiteral, *ast.NullLiteral:
		return &ast.SequenceExpression{Sequence: []ast.Expression{e}}
	}
	return e
}

// cheapConstant reports whether e is a short operator expression over literals
// that the compiler works out in no time: no BigInt, whose size can explode, and
// no logical operator, which it works out twice per link.
func cheapConstant(e ast.Expression) bool {
	switch e.(type) {
	case *ast.UnaryExpression, *ast.BinaryExpression:
	default:
		return false
	}
	literals := 0
	todo := []ast.Expression{e}
	for len(todo) > 0 {
		e := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		switch n := e.(type) {
		case *ast.UnaryExpression:
			todo = append(todo, n.Operand)
		case *ast.BinaryExpression:
			switch n.Operator {
			case token.LOGICAL_AND, token.LOGICAL_OR, token.COALESCE:
				return false
			}
			todo = append(todo, n.Left, n.Right)
		case *ast.NumberLiteral:
			if _, ok := n.Value.(*big.Int); ok {
				return false
			}
			literals++
		case *ast.StringLiteral, *ast.BooleanLiteral, *ast.NullLiteral:
			literals++
		default:
			return false
		}
		if literals+len(todo) > maxFoldedKey {
			return false
		}
	}
	return true
}
