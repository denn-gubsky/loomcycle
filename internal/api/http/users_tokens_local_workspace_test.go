package http

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// With workspace.mode local and one principal, a mint that would make a
// second one is refused on both mint paths, naming workspace.local_shared,
// and stores nothing: the local worker runs every principal's commands as
// the runtime's own user, and the boot would refuse this posture (review
// G-N2). Before, the count was taken at boot only, so a token minted at run
// time shared the local worker until the next restart. With
// workspace.local_shared the same mint succeeds. The audit stream is open
// here, so the refusal is not the audit-posture one.
func TestMintUserToken_RefusedWhenItWouldShareTheLocalWorkspaceWorker(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy") // the legacy token is the one principal
	s.cfg().Workspace.Mode = config.WorkspaceModeLocal
	seedUser(t, st, "acme", "alice", "tenant", "active")

	code, body, row := rawMint(t, s, st, `{}`)
	msg, _ := body["message"].(string)
	if msg == "" {
		msg, _ = body["error"].(string)
	}
	if code != http.StatusConflict || !strings.Contains(msg, "workspace.local_shared") {
		t.Fatalf("route mint with a local worker = %d %v, want 409 naming workspace.local_shared", code, body)
	}
	if row.DefID != "" {
		t.Fatalf("a refused mint stored a token: %+v", row)
	}

	hasher, err := s.hasher()
	if err != nil {
		t.Fatal(err)
	}
	tool := &builtin.OperatorTokenDef{Store: st, Hasher: hasher, Audit: audit.NopSink{}, MintNeedsAuditStream: s.AuditStreamMintGuard}
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "a_admin", UserID: "ops"})
	ctx = tools.WithOperatorTokenDefPolicy(ctx, tools.OperatorTokenDefPolicyValue{Admin: true})
	res, err := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"t1","tenant_id":"acme","subject":"bob","scopes":["runs:read"]}`))
	if err != nil || !res.IsError || !strings.Contains(res.Text, "workspace.local_shared") {
		t.Fatalf("tool mint with a local worker = %+v, %v, want a refusal naming workspace.local_shared", res, err)
	}
	names, err := st.OperatorTokenDefListNames(context.Background())
	if err != nil || len(names) != 0 {
		t.Fatalf("refused mints left token names %v (%v)", names, err)
	}

	s.cfg().Workspace.LocalShared = true
	if code, body, _ := rawMint(t, s, st, `{}`); code != http.StatusCreated {
		t.Fatalf("mint with workspace.local_shared = %d %v, want 201", code, body)
	}
}

// RFC IO §4.5: with workspace.app.allow_host_engine and one principal, a
// mint that would make a second one is refused and stores nothing, as the
// boot would refuse that posture.
func TestMintUserToken_RefusedWhenItWouldShareTheAppHostEngine(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	s.cfg().Workspace.Mode = config.WorkspaceModeRemote
	s.cfg().Workspace.App = config.WorkspaceAppConfig{Enabled: true, AllowHostEngine: true}
	seedUser(t, st, "acme", "alice", "tenant", "active")

	code, body, row := rawMint(t, s, st, `{}`)
	msg, _ := body["message"].(string)
	if msg == "" {
		msg, _ = body["error"].(string)
	}
	if code != http.StatusConflict || !strings.Contains(msg, "allow_host_engine") {
		t.Fatalf("mint with allow_host_engine = %d %v, want 409 naming allow_host_engine", code, body)
	}
	if row.DefID != "" {
		t.Fatalf("a refused mint stored a token: %+v", row)
	}
	s.cfg().Workspace.App.AllowHostEngine = false
	if code, body, _ := rawMint(t, s, st, `{}`); code != http.StatusCreated {
		t.Fatalf("mint without allow_host_engine = %d %v, want 201", code, body)
	}
}
