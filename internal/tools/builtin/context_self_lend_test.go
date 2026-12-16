package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IK: op=self tells a child which credential names its parent lent it,
// and by which agent; never a value. A run lent nothing reports nothing.
func TestContextSelf_ReportsTheCredentialsLentToTheRun(t *testing.T) {
	self := func(ident tools.RunIdentityValue) (map[string]any, string) {
		t.Helper()
		ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), ident)
		res, _ := (&Context{Cfg: &config.Config{}}).Execute(ctx, json.RawMessage(`{"op":"self"}`))
		if res.IsError {
			t.Fatalf("self: %s", res.Text)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
			t.Fatalf("self JSON: %v", err)
		}
		return out, res.Text
	}
	out, _ := self(tools.RunIdentityValue{TenantID: "t", CredentialsNoUserScope: true,
		CredentialLend: &runident.CredentialLend{Parent: "x/orchestrator", Child: "x/reviewer", Names: []string{"forge"}}})
	lent, ok := out["credentials_lent"].(map[string]any)
	if !ok || lent["by_agent"] != "x/orchestrator" || len(lent["names"].([]any)) != 1 || lent["names"].([]any)[0] != "forge" {
		t.Errorf("credentials_lent = %v, want forge by x/orchestrator", out["credentials_lent"])
	}
	if out, text := self(tools.RunIdentityValue{TenantID: "t"}); out["credentials_lent"] != nil || strings.Contains(text, "credentials_lent") {
		t.Errorf("a run lent nothing reports %v", out["credentials_lent"])
	}
}
