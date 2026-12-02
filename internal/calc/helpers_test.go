package calc

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// testWall is the wall-time bound for the helpers below, which check what an
// expression returns, not how fast. MaxWall (2 s) is a production bound sized for
// an idle core; a -race build on a saturated CI machine ran "v = 1:100000; v" past
// it (2.03 s) and failed a correctness test with time_limit. The tests of the time
// bound itself call evalWithin or pass their own deadline, so they keep it.
const testWall = 30 * time.Second

func evalText(t *testing.T, expr string) (string, *Error) {
	t.Helper()
	r, err := evalWithin(context.Background(), Request{Expr: expr}, testWall)
	return r.Text, err
}

func mustEval(t *testing.T, expr string) Response {
	t.Helper()
	r, err := evalWithin(context.Background(), Request{Expr: expr}, testWall)
	if err != nil {
		t.Fatalf("Eval(%q): %v", expr, err)
	}
	return r
}

func mustFail(t *testing.T, expr string, code errCode) *Error {
	t.Helper()
	r, err := evalWithin(context.Background(), Request{Expr: expr}, testWall)
	if err == nil {
		t.Fatalf("Eval(%q) = %q, want error %s", expr, r.Text, code)
	}
	if err.Code != string(code) {
		t.Fatalf("Eval(%q) code = %s (%v), want %s", expr, err.Code, err, code)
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

type textCase struct {
	expr string
	want string
}

func checkTexts(t *testing.T, cases []textCase) {
	t.Helper()
	for _, c := range cases {
		got, err := evalText(t, c.expr)
		if err != nil {
			t.Errorf("Eval(%q): %v", c.expr, err)
			continue
		}
		if got != c.want {
			t.Errorf("Eval(%q) = %q, want %q", c.expr, got, c.want)
		}
	}
}
