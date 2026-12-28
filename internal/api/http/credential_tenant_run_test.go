package http

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// An agent holding CredentialDef writes a tenant credential for the operator
// who started its run and for nobody else: a member's and an isolated user's
// run is refused in the default mode, for a stored name and a new one, while
// the agent's own scope stays writable for a member's run.
func TestCredentialDefRun_OnlyAnOperatorsRunChangesATenantCredential(t *testing.T) {
	toolCall := func(id, input string) providers.Event {
		return providers.Event{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: id, Name: "CredentialDef", Input: json.RawMessage(input)}}
	}
	turn := func(evs ...providers.Event) []providers.Event {
		return append(evs, providers.Event{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}})
	}
	done := []providers.Event{
		{Type: providers.EventText, Text: "done"},
		{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
	}
	for _, tc := range []struct {
		name     string
		scopes   []string
		operator bool
	}{
		{"member", []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}, false},
		{"isolated", []string{auth.ScopeRunsCreate, auth.ScopeRunsRead, auth.ScopeUser}, false},
		{"operator", []string{auth.ScopeTenant}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, err := storesqlite.Open(filepath.Join(t.TempDir(), "cred-run.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			sealer, err := credential.NewSealer(base64.StdEncoding.EncodeToString(make([]byte, 32)), "")
			if err != nil {
				t.Fatal(err)
			}
			engine := credential.NewEngine(st, sealer)
			stored := credential.Identity{TenantID: "acme", Scope: "tenant", Name: "S"}
			if _, err := engine.PutInline(ctx, stored, "operator-value", nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{
				DefID: "def_worker", Name: "u-worker", TenantID: "acme", Subject: "dev",
				TokenHash: auth.HashToken(testTokenPepper, workerBearer), AllowedScopes: tc.scopes,
			}); err != nil {
				t.Fatal(err)
			}
			cfg := makeBaseConfig()
			cfg.Defaults.Provider = "scripted"
			cfg.Env.AuthToken = "legacy-admin-secret"
			cfg.Env.OperatorTokenPepper = testTokenPepper
			cfg.Agents = map[string]config.AgentDef{"keeper": {Model: "stub-model", Tools: []string{"CredentialDef"}, SystemPrompt: "keeper"}}
			script := &scriptedProvider{defaultS: done, scripts: [][]providers.Event{
				turn(toolCall("tu_1", `{"op":"create","scope":"tenant","name":"S","value":"run-value"}`)),
				turn(toolCall("tu_2", `{"op":"create","scope":"tenant","name":"NEW","value":"run-value"}`)),
				turn(toolCall("tu_3", `{"op":"create","scope":"agent","name":"OWN","value":"run-value"}`)),
			}}
			srv := New(cfg, &stubResolver{p: script}, []tools.Tool{&builtin.CredentialDef{Engine: engine}}, concurrency.New(8, 8, 5*time.Second), st)
			srv.SetACLResolver(aclres.New(st, authz.ModeCompat, 0))
			ts := httptest.NewServer(srv.Mux())
			t.Cleanup(ts.Close)

			body := `{"agent":"keeper","agent_id":"a_keeper","segments":[{"role":"user","content":[{"type":"trusted-text","text":"go"}]}]}`
			if code, out := bearerCall(t, ts, workerBearer, "POST", "/v1/runs", body); code != 200 {
				t.Fatalf("run = %d: %s", code, out)
			}
			// value is what name resolves to for a run of agent ("": the
			// tenant's own).
			value := func(agent, name string) string {
				t.Helper()
				res, _, err := engine.Resolve(ctx, "acme", agent, "", name)
				if err != nil {
					t.Fatal(err)
				}
				return res.Value
			}
			want := map[string]string{"S": "operator-value", "NEW": ""}
			if tc.operator {
				want = map[string]string{"S": "run-value", "NEW": "run-value"}
			}
			for name, v := range want {
				if got := value("", name); got != v {
					t.Errorf("tenant credential %s = %q after the run, want %q", name, got, v)
				}
			}
			if got := hasEvent(runEvents(t, st, "a_keeper"), "tool_result", "managed by a tenant operator"); got == tc.operator {
				t.Errorf("the run was told a tenant operator manages it: %v, want %v", got, !tc.operator)
			}
			if tc.name == "member" && value("keeper", "OWN") != "run-value" {
				t.Error("a member's run could not store its agent's own credential")
			}
		})
	}
}
