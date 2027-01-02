package grpc

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// The GRPC plane runs the same ScheduleDef tool as HTTP, on its own ctx: a
// member is held to the names it holds there too, and an operator is not.
func TestScheduleDef_AMemberCannotReplaceOrRetireAnOperatorsOverGRPC(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tool := &builtin.ScheduleDef{Store: st, Cfg: &config.Config{}}
	call := func(subject, scope, input string) (string, bool) {
		t.Helper()
		ctx := substrateGRPCCtx(auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
			auth.Principal{TenantID: "acme", Subject: subject, Scopes: []string{scope}}))
		res, err := tool.Execute(ctx, json.RawMessage(input))
		if err != nil {
			t.Fatal(err)
		}
		return res.Text, !res.IsError
	}
	const create = `{"op":"create","name":"nightly","overlay":{"agent":"a","schedule":"0 6 * * *"}}`
	text, ok := call("ops", auth.ScopeTenant, create)
	if !ok {
		t.Fatalf("the operator's create: %s", text)
	}
	var row struct {
		DefID string `json:"def_id"`
	}
	if err := json.Unmarshal([]byte(text), &row); err != nil {
		t.Fatal(err)
	}
	retire := `{"op":"retire","def_id":"` + row.DefID + `","retired":true}`
	for _, input := range []string{create, retire} {
		if text, ok := call("dev", auth.ScopeRunsCreate, input); ok || !strings.Contains(text, "held by an operator") {
			t.Errorf("a member's %s: ok=%v %s", input, ok, text)
		}
	}
	for _, input := range []string{retire, create} {
		if text, ok := call("ops2", auth.ScopeTenant, input); !ok {
			t.Errorf("another operator's %s was refused: %s", input, text)
		}
	}
}
