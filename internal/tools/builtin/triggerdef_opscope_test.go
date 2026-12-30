package builtin

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// opsOf reads a tool's op list off its input schema, so a new op shows up in
// the test below.
func opsOf(t *testing.T, inputSchema string) []string {
	t.Helper()
	var schema struct {
		Properties struct {
			Op struct {
				Enum []string `json:"enum"`
			} `json:"op"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(inputSchema), &schema); err != nil || len(schema.Properties.Op.Enum) == 0 {
		t.Fatalf("the tool's op list: %v", err)
	}
	return schema.Properties.Op.Enum
}

func TestTriggerDefMissingScope_HoldsEveryOpThatCanStartARun(t *testing.T) {
	principal := func(scopes ...string) context.Context {
		return auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "bob", Scopes: scopes})
	}
	free := map[string]bool{"get": true, "list": true, "retire": true} // retire: judged on retired, below
	for tool, schema := range map[string]string{"ScheduleDef": scheduleDefInputSchema, "WebhookDef": webhookDefInputSchema} {
		for _, op := range opsOf(t, schema) {
			in, _ := json.Marshal(map[string]string{"op": op})
			wantOp, wantScope := op, auth.ScopeRunsCreate
			if free[op] {
				wantOp, wantScope = "", ""
			}
			if gotOp, scope := TriggerDefMissingScope(principal(auth.ScopeRunsRead), in); gotOp != wantOp || scope != wantScope {
				t.Errorf("%s op=%s: op=%q scope=%q, want %q / %q", tool, op, gotOp, scope, wantOp, wantScope)
			}
			for name, ctx := range map[string]context.Context{
				"no principal":     context.Background(),
				"runs:create":      principal(auth.ScopeRunsCreate),
				"substrate:tenant": principal(auth.ScopeTenant),
				"substrate:admin":  principal(auth.ScopeAdmin),
			} {
				if _, scope := TriggerDefMissingScope(ctx, in); scope != "" {
					t.Errorf("%s op=%s held %s to %q", tool, op, name, scope)
				}
			}
		}
	}
	for input, held := range map[string]bool{
		`{"op":"retire","retired":false}`:                true,
		`{"op":"retire","retired":true}`:                 false,
		`{"op":"retire","retired":true,"retired":false}`: true,
		`{"OP":"create"}`:                                true,
		`{"op":"get","op":"create"}`:                     true,
		`{"op":7}`:                                       false, // Execute's to report
	} {
		if _, scope := TriggerDefMissingScope(principal(auth.ScopeRunsRead), json.RawMessage(input)); (scope != "") != held {
			t.Errorf("%s: scope=%q, want held=%v", input, scope, held)
		}
	}
}

// Inside a run the agent's schedule_def_scopes decide, not the scopes of the
// token the run's ctx happens to carry: Execute never asks this check.
func TestScheduleDef_AnAgentsGrantIsNotHeldToThePrincipalsScopes(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()
	ctx = auth.WithPrincipal(ctx, auth.Principal{Subject: "bob", Scopes: []string{auth.ScopeRunsRead}})
	res, err := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"by-agent","overlay":{"agent":"job-search-batch","schedule":"0 9 * * 1","user_id":"bob"}}`))
	if err != nil || res.IsError {
		t.Fatalf("create under the agent's grant: %v %s", err, res.Text)
	}
}
