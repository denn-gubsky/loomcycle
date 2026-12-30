package http

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/credential/oauthtest"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// replacedOnDelete is a store where another writer replaces the credential
// with a secret just before each delete of it.
type replacedOnDelete struct{ store.Store }

func (s replacedOnDelete) CredentialDefDeleteIf(ctx context.Context, prev credentialdef.Row) (bool, error) {
	_, err := s.CredentialDefPut(ctx, credentialdef.Row{TenantID: prev.TenantID, Scope: prev.Scope, ScopeID: prev.ScopeID, Name: prev.Name,
		Backend: credential.BackendInline, Definition: json.RawMessage(`{"value":{}}`)})
	return false, err
}

// intentsOnlySink takes the record of a change about to be made and none of
// what became of it.
type intentsOnlySink struct{}

func (intentsOnlySink) Record(e audit.Event) error {
	if e.ChangeStatus != audit.ChangeIntent {
		return errors.New("audit store down")
	}
	return nil
}

// A delete that revoked the OAuth grant and was then refused for its audit
// record says over HTTP what it did, and not that the change was not made.
func TestCredentialDefRoute_ARefusalAfterTheRevocationSaysTheGrantIsRevoked(t *testing.T) {
	e := newKeeperEnv(t, []string{auth.ScopeTenant})
	var tool *builtin.CredentialDef
	for _, tl := range e.srv.tools {
		if c, ok := tl.(*builtin.CredentialDef); ok {
			tool = c
		}
	}
	if tool == nil {
		t.Fatal("the server has no CredentialDef tool")
	}
	sealer, err := credential.NewSealer(base64.StdEncoding.EncodeToString(make([]byte, 32)), "")
	if err != nil {
		t.Fatal(err)
	}
	as := oauthtest.New(t)
	as.Set(func(s *oauthtest.Server) { s.Interval = 1 })
	tool.Engine = credential.NewEngine(replacedOnDelete{e.st}, sealer)
	tool.Engine.SetHoldsAgent(tool.AgentDefs.HoldsAgent)
	tool.OAuth = credential.NewOAuthManager(tool.Engine, as.Client(), "replica-test", nil)
	bg, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	tool.OAuth.SetBackground(bg)
	tool.Audit = intentsOnlySink{}

	for _, body := range []string{
		`{"op":"create","usage":"oauth","scope":"tenant","name":"docs","oauth":{"resource":"` + as.Resource() + `"}}`,
		`{"op":"oauth_connect_start","scope":"tenant","name":"docs"}`,
	} {
		if code, out := bearerCall(t, e.ts, workerBearer, "POST", "/v1/_credentialdef", body); code != http.StatusOK {
			t.Fatalf("%s = %d: %s", body, code, out)
		}
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		m, err := tool.Engine.Get(context.Background(), credential.Identity{TenantID: e.tenant, Scope: "tenant", Name: "docs"})
		if err == nil && m.OAuth.Status.State == credential.OAuthConnected {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not connected: %+v (%v)", m.OAuth, err)
		}
	}

	code, out := bearerCall(t, e.ts, workerBearer, "POST", "/v1/_credentialdef", `{"op":"delete","scope":"tenant","name":"docs"}`)
	if n := as.Count("revoke"); n != 1 {
		t.Fatalf("%d revocations, want one", n)
	}
	var got struct{ Code, Error string }
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%s: %v", out, err)
	}
	if code != http.StatusServiceUnavailable || got.Code != "audit_unavailable" {
		t.Errorf("delete = %d %s, want 503 audit_unavailable", code, out)
	}
	if !strings.Contains(got.Error, "the grant was revoked") || strings.Contains(got.Error, "the change was not made") {
		t.Errorf("error = %q, want the revocation told", got.Error)
	}
}
