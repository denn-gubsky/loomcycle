package builtin

import (
	"context"
	"strings"
	"testing"
)

// A subject starting with "_" is one of the runtime's own names (_system,
// _admin, _operator, the workspace application). A token minted with one
// would be recorded and named as the runtime itself, so create refuses it
// and stores nothing. An ordinary subject, "_" inside it included, is
// minted as before.
func TestOperatorTokenDef_CreateRefusesASubjectStartingWithUnderscore(t *testing.T) {
	tool, ctx, st, cleanup := operatorTokenDefFixture(t) // an admin, who may name any subject
	defer cleanup()
	for i, subject := range []string{"_system", "_admin", "_operator", "_team", "_x"} {
		name := "r" + string(rune('a'+i))
		res := execRaw(t, tool, ctx, `{"op":"create","name":"`+name+`","tenant_id":"acme","scopes":["runs:create"],"subject":"`+subject+`"}`)
		if !res.IsError || !strings.Contains(res.Text, "reserved") {
			t.Errorf("create with subject %q: %s, want it refused as reserved", subject, res.Text)
		}
		if _, err := st.OperatorTokenDefGetCurrentByName(context.Background(), name); err == nil {
			t.Errorf("subject %q: a token was stored although the create was refused", subject)
		}
	}
	for _, subject := range []string{"alice", "a_b", "ops-1"} {
		out := mustOp(t, tool, ctx, `{"op":"create","name":"ok-`+subject+`","tenant_id":"acme","scopes":["runs:create"],"subject":"`+subject+`"}`)
		if got := storedRow(t, st, out).Subject; got != subject {
			t.Errorf("ordinary subject %q stored as %q", subject, got)
		}
	}
}
