package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// Every stored, replaced and deleted secret leaves one record that says who
// changed which credential, and from which run, and never what it holds or
// where it may be sent. A read, a delete of nothing and a refusal leave none.
func TestCredentialDefAudit_EveryChangeOfASecretIsRecordedWithoutItsValue(t *testing.T) {
	c, base := agentCredFixture(t)
	rec := &placedAudit{}
	c.Audit = rec
	const value = "sk-audit-secret-value"
	member := credRun(base, credCaller(t, "alice", "member"), "alices")
	operator := credRun(base, credCaller(t, "ops", "tenant"), "bobs")
	// alice's own call, outside a run.
	own := auth.WithPrincipal(tools.WithCallerTier(base, tools.TierMember),
		auth.Principal{TenantID: "tnt", Subject: "alice", Scopes: []string{auth.ScopeRunsCreate}, TokenSuffix: "abcd"})

	create := func(scope string) string {
		return `{"op":"create","scope":"` + scope + `","name":"K","value":"` + value + `","allowed_urls":["https://private.example/path"]}`
	}
	remove := func(scope string) string { return `{"op":"delete","scope":"` + scope + `","name":"K"}` }
	for _, tc := range []struct {
		name string
		ctx  context.Context
		body string
		want *audit.Event
	}{
		{"a member's run stores for its agent", member, create("agent"), &audit.Event{Action: "credential_set", ActorSubject: "alice",
			CredentialScope: "agent", CredentialAgent: "alices", CredentialRunID: "r_run", CredentialReason: "created"}},
		{"it replaces it", member, create("agent"), &audit.Event{Action: "credential_set", ActorSubject: "alice",
			CredentialScope: "agent", CredentialAgent: "alices", CredentialRunID: "r_run", CredentialReason: "replaced"}},
		{"it deletes it", member, remove("agent"), &audit.Event{Action: "credential_deleted", ActorSubject: "alice",
			CredentialScope: "agent", CredentialAgent: "alices", CredentialRunID: "r_run", CredentialReason: "deleted"}},
		{"a delete of nothing", member, remove("agent"), nil},
		{"a refused write", member, create("tenant"), nil},
		{"a read", member, `{"op":"list","scope":"agent"}`, nil},
		{"an operator's run stores for the tenant", operator, create("tenant"), &audit.Event{Action: "credential_set", ActorSubject: "ops",
			CredentialScope: "tenant", CredentialAgent: "bobs", CredentialRunID: "r_run", CredentialReason: "created"}},
		{"it deletes that", operator, remove("tenant"), &audit.Event{Action: "credential_deleted", ActorSubject: "ops",
			CredentialScope: "tenant", CredentialAgent: "bobs", CredentialRunID: "r_run", CredentialReason: "deleted"}},
		{"alice stores her own outside a run", own, create("user"), &audit.Event{Action: "credential_set", ActorSubject: "alice", ActorTokenSuffix: "abcd",
			TargetSubject: "alice", CredentialScope: "user", CredentialReason: "created"}},
		{"she deletes it", own, remove("user"), &audit.Event{Action: "credential_deleted", ActorSubject: "alice", ActorTokenSuffix: "abcd",
			TargetSubject: "alice", CredentialScope: "user", CredentialReason: "deleted"}},
	} {
		before := len(rec.actions())
		_, res := credExec(t, c, tc.ctx, tc.body)
		got := rec.actions()[before:]
		if tc.want == nil {
			if len(got) != 0 {
				t.Errorf("%s: recorded %+v, want nothing", tc.name, got)
			}
			continue
		}
		if res.IsError || len(got) != 1 {
			t.Errorf("%s: %s, %d records, want one", tc.name, res.Text, len(got))
			continue
		}
		tc.want.ActorTenant, tc.want.TargetTenant, tc.want.TargetName = "tnt", "tnt", "K"
		gotJSON, err := json.Marshal(got[0])
		must(t, err)
		wantJSON, err := json.Marshal(*tc.want)
		must(t, err)
		if !bytes.Equal(gotJSON, wantJSON) {
			t.Errorf("%s: recorded %s\nwant %s", tc.name, gotJSON, wantJSON)
		}
		if s := string(gotJSON); strings.Contains(s, value) || strings.Contains(s, "private.example") {
			t.Errorf("%s: the record carries the value or its destination: %s", tc.name, s)
		}
	}
}

// Deleting a key or an OAuth credential is recorded under its own family.
func TestCredentialDefAudit_AKeyAndAnOAuthDeleteAreRecorded(t *testing.T) {
	c, ctx, f := oauthToolFixture(t)
	rec := &placedAudit{}
	c.Audit = rec
	for _, step := range []struct {
		body, action, outcome string
	}{
		{`{"op":"generate","scope":"tenant","name":"K","key_type":"hmac-sha256"}`, "", ""},
		{`{"op":"delete","scope":"tenant","name":"K"}`, "crypto_key_delete", "refused"}, // still in use
		{`{"op":"set_min_version","scope":"tenant","name":"K","min_version":2}`, "", ""},
		{`{"op":"delete","scope":"tenant","name":"K"}`, "crypto_key_delete", "ok"},
		{oauthCreateBody(f, "tenant", "docs"), "", ""},
		{`{"op":"delete","scope":"tenant","name":"docs"}`, "oauth_delete", "ok"},
	} {
		_, res := credExec(t, c, ctx, step.body)
		if step.action == "" {
			if res.IsError {
				t.Fatalf("%s: %s", step.body, res.Text)
			}
			continue
		}
		e := rec.last(t)
		if e.Action != step.action || e.CryptoOutcome+e.OAuthOutcome != step.outcome || res.IsError != (step.outcome == "refused") {
			t.Errorf("%s = %s, recorded %+v, want %s %s", step.body, res.Text, e, step.action, step.outcome)
		}
	}
}

type failingAudit struct{}

func (failingAudit) Record(audit.Event) error { return errors.New("audit store down") }

// The record follows the change, so an audit store that is down leaves the
// credential stored, and the miss in the log.
func TestCredentialDefAudit_AFailedRecordIsLoggedAndTheChangeStands(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	c, ctx := credFixture(t, "u1", testKEK())
	c.Audit = failingAudit{}
	if _, res := credExec(t, c, ctx, `{"op":"create","scope":"tenant","name":"K","value":"sk-logged-value"}`); res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	if got, _, err := c.Engine.Resolve(authz.WithMode(context.Background(), authz.ModeCompat), "tnt", "", "", "K"); err != nil || got.Value != "sk-logged-value" {
		t.Errorf("stored value = %q err=%v", got.Value, err)
	}
	if out := logs.String(); !strings.Contains(out, "not in the audit trail") || !strings.Contains(out, "credential_set") || strings.Contains(out, "sk-logged-value") {
		t.Errorf("log = %q, want the miss named and no value", out)
	}
}

// The user a trigger's run runs as may be named by the delivery: a change is
// recorded as made by whoever the run is held to, and by nobody when the run
// records no one, for a secret and for a key alike.
func TestCredentialDefAudit_ADeliverysUserIsNeverTheActor(t *testing.T) {
	c, base := agentCredFixture(t)
	c.AuthConfigured = noAuthConfigured
	base = tools.WithRunIdentity(base, tools.RunIdentityValue{AgentID: "a", UserID: "delivered", TenantID: "tnt"})
	for name, tc := range map[string]struct {
		ctx  context.Context
		want string
	}{
		"held to its author": {credRun(base, credCaller(t, "alice", "member"), "alices"), "alice"},
		"records nobody":     {credRun(base, nil, "bobs"), ""},
	} {
		rec := &placedAudit{}
		c.Audit = rec
		for _, body := range []string{
			`{"op":"create","scope":"agent","name":"S","value":"v"}`,
			`{"op":"delete","scope":"agent","name":"S"}`,
			`{"op":"generate","scope":"agent","name":"K","key_type":"hmac-sha256"}`,
			`{"op":"set_min_version","scope":"agent","name":"K","min_version":2}`,
			`{"op":"delete","scope":"agent","name":"K"}`,
		} {
			if _, res := credExec(t, c, tc.ctx, body); res.IsError {
				t.Fatalf("%s, %s: %s", name, body, res.Text)
			}
		}
		evs := rec.actions()
		if len(evs) != 5 || evs[4].Action != "crypto_key_delete" {
			t.Fatalf("%s: recorded %+v, want five, the last a key delete", name, evs)
		}
		for _, e := range evs {
			if e.ActorSubject != tc.want || e.ActorTenant != "tnt" {
				t.Errorf("%s: %s is recorded as made by %q, want %q", name, e.Action, e.ActorSubject, tc.want)
			}
		}
	}
}
