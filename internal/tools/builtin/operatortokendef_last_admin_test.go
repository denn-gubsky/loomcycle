package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A token in its rotation grace still authenticates, but not for long: it is
// no reason to let the replacement go. rotate, then retire of the new token,
// used to be allowed and left no admin token when the grace ran out.
func TestOperatorTokenDef_RetireAfterRotate_GraceTokenDoesNotCount(t *testing.T) {
	tool, ctx, st, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	first := mustOp(t, tool, ctx, `{"op":"create","name":"ops","tenant_id":"acme","subject":"ops","scopes":["substrate:admin"]}`)
	second := mustOp(t, tool, ctx, `{"op":"rotate","name":"ops"}`)

	res, err := tool.Execute(ctx, json.RawMessage(`{"op":"retire","name":"ops"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Text, "last admin-scoped token") {
		t.Fatalf("retiring the replacement while the only other admin token is in its grace window: is_error=%v text=%q, want refused", res.IsError, res.Text)
	}
	row, err := st.OperatorTokenDefGet(ctx, second["def_id"].(string))
	if err != nil || !row.RetiredAt.IsZero() {
		t.Fatalf("the refused retire changed the row: retired_at=%v err=%v", row.RetiredAt, err)
	}
	// The graced one may go early: the replacement stays.
	mustOp(t, tool, ctx, `{"op":"retire","def_id":"`+first["def_id"].(string)+`"}`)
	// And with another standing admin token the replacement may go too.
	mustOp(t, tool, ctx, `{"op":"create","name":"ops2","tenant_id":"acme","subject":"ops2","scopes":["substrate:admin"]}`)
	mustOp(t, tool, ctx, `{"op":"retire","name":"ops"}`)
}

// retireOnRotate retires the replacement a rotation has just minted, before
// the rotation gives the prior token its end: another admin's retire landing
// in between.
type retireOnRotate struct {
	store.Store
	retire func(defID string)
}

func (s retireOnRotate) OperatorTokenDefCreate(ctx context.Context, row store.OperatorTokenDefRow) (store.OperatorTokenDefRow, error) {
	out, err := s.Store.OperatorTokenDefCreate(ctx, row)
	if err == nil && row.RotatedFrom != "" {
		s.retire(out.DefID)
	}
	return out, err
}

func TestOperatorTokenDef_RotateRacingARetireKeepsAnAdminToken(t *testing.T) {
	tool, ctx, st, cleanup := operatorTokenDefFixture(t)
	defer cleanup()
	first := mustOp(t, tool, ctx, `{"op":"create","name":"ops","tenant_id":"acme","subject":"ops","scopes":["substrate:admin"]}`)
	other := *tool
	tool.Store = retireOnRotate{Store: st, retire: func(defID string) {
		mustOp(t, &other, ctx, `{"op":"retire","def_id":"`+defID+`"}`)
	}}
	res, err := tool.Execute(ctx, json.RawMessage(`{"op":"rotate","name":"ops"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Error("the rotation reported success though its replacement was already retired")
	}
	row, err := st.OperatorTokenDefGet(ctx, first["def_id"].(string))
	if err != nil || !row.RetiredAt.IsZero() {
		t.Fatalf("the only admin token left was given an end: retired_at=%v err=%v", row.RetiredAt, err)
	}
}
