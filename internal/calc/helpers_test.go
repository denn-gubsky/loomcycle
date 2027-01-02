package calc

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// rule is one rule of the calculator: what it answers and what it refuses.
// Most tests are a list of rules, each run as a subtest under its name; an
// expression inside a rule is named in the failure message.
type rule struct {
	name string
	// exact are answers that must also be reported exact, float answers that
	// must be reported not exact, text answers whose exactness is not the
	// point (a boolean, a string, a complex number).
	exact, float, text []textCase
	refuses            map[errCode][]string
	// hints and details are refusals whose hint or detail must name
	// something.
	hints, details []failCase
}

type textCase struct {
	expr string
	want string
}

type failCase struct {
	expr string
	code errCode
	says string
}

func checkRules(t *testing.T, rules []rule) {
	t.Helper()
	for _, r := range rules {
		t.Run(r.name, func(t *testing.T) {
			checkExact(t, true, r.exact)
			checkExact(t, false, r.float)
			checkTexts(t, r.text)
			for code, exprs := range r.refuses {
				for _, expr := range exprs {
					wantCode(t, expr, code)
				}
			}
			for _, c := range r.hints {
				if err := wantCode(t, c.expr, c.code); err != nil && !strings.Contains(err.Hint, c.says) {
					t.Errorf("Eval(%q): hint %q does not contain %q", c.expr, err.Hint, c.says)
				}
			}
			for _, c := range r.details {
				if err := wantCode(t, c.expr, c.code); err != nil && !strings.Contains(err.Detail, c.says) {
					t.Errorf("Eval(%q): detail %q does not contain %q", c.expr, err.Detail, c.says)
				}
			}
		})
	}
}

func evalExpr(expr string) (Response, *Error) {
	return Eval(context.Background(), Request{Expr: expr})
}

// evalLong is evalExpr under a minute of wall instead of 2 s. Work near the
// step or size limits takes seconds under -race on a loaded machine; with
// the short wall the call would end in time_limit, not in what is tested.
func evalLong(req Request) (Response, *Error) {
	return evalWithin(context.Background(), req, time.Minute)
}

func hasCode(err *Error, code errCode) bool { return err != nil && err.Code == string(code) }

// checkTexts compares the text of each answer.
func checkTexts(t *testing.T, cases []textCase) {
	t.Helper()
	for _, c := range cases {
		if r, err := evalExpr(c.expr); err != nil || r.Text != c.want {
			t.Errorf("Eval(%q) = %q, %v; want %q", c.expr, r.Text, err, c.want)
		}
	}
}

// checkExact compares the text and the reported exactness of each answer.
func checkExact(t *testing.T, want bool, cases []textCase) {
	t.Helper()
	for _, c := range cases {
		if r, err := evalExpr(c.expr); err != nil || r.Text != c.want || r.Exact != want {
			t.Errorf("Eval(%q) = %q, exact %v, %v; want %q, exact %v", c.expr, r.Text, r.Exact, err, c.want, want)
		}
	}
}

// wantCode checks that expr is refused with code, and returns the refusal
// only when it is.
func wantCode(t *testing.T, expr string, code errCode) *Error {
	t.Helper()
	r, err := evalExpr(expr)
	if !hasCode(err, code) {
		t.Errorf("Eval(%.200q) = %.200q, %v; want %s", expr, r.Text, err, code)
		return nil
	}
	return err
}

func mustEval(t *testing.T, expr string) Response {
	t.Helper()
	r, err := evalExpr(expr)
	if err != nil {
		t.Fatalf("Eval(%q): %v", expr, err)
	}
	return r
}

func mustFail(t *testing.T, expr string, code errCode) *Error {
	t.Helper()
	err := wantCode(t, expr, code)
	if err == nil {
		t.FailNow()
	}
	return err
}

func rawVars(t *testing.T, m map[string]any) map[string]json.RawMessage {
	t.Helper()
	out := map[string]json.RawMessage{}
	for k, v := range m {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		out[k] = b
	}
	return out
}

// newTestEvaluator is the evaluator of one call, for a test that looks at
// what a call charges.
func newTestEvaluator() *evaluator {
	return &evaluator{ctx: context.Background(), funcs: builtinIndex, global: &scope{vars: map[string]val{}}, sizes: map[listKey]int{}}
}
