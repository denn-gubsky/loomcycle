package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/credential/credentialtest"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// bindingWith stores credentials in tenant "t" (name → expires_at; nil for
// none, value "<name>-value") and returns the binding as main wires it, plus
// the values it registered for masking.
func bindingWith(t *testing.T, creds map[string]*time.Time) (credentialBinding, *[]string) {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sealer, err := credential.NewSealer(base64.StdEncoding.EncodeToString(make([]byte, 32)), "")
	if err != nil {
		t.Fatal(err)
	}
	engine := credential.NewEngine(st, sealer)
	for name, exp := range creds {
		id := credential.Identity{TenantID: "t", Scope: "tenant", Name: name}
		if _, err := engine.PutInline(context.Background(), id, name+"-value", nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if exp != nil {
			credentialtest.Expire(t, st, id, *exp)
		}
	}
	var registered []string
	return credentialBinding{engine: engine, register: func(_ context.Context, tenantID, v string) { registered = append(registered, tenantID+":"+v) }}, &registered
}

func runCtx() context.Context {
	return tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "t", UserID: "u"})
}

// The provider-key override as a driver consumes it: an expired tenant key
// fails the call with an error naming it, and the operator's key is not
// used, whether or not the run may use operator keys. A missing override
// still gets the operator key; a live one is used and masked.
func TestCredentialBinding_ExpiredProviderKeyFailsInsteadOfTheOperatorKey(t *testing.T) {
	past, future := time.Now().Add(-time.Minute), time.Now().Add(time.Hour)
	b, registered := bindingWith(t, map[string]*time.Time{"ANTHROPIC_API_KEY": &past, "OPENAI_API_KEY": &future})

	for _, allowed := range []bool{true, false} {
		ctx := providers.WithOperatorKeyAllowed(providers.WithCredentialResolver(runCtx(), b.providerKey), allowed)
		key, source, _, err := providers.ResolveKeyOrOperator(ctx, "ANTHROPIC_API_KEY", "sk-operator")
		if !errors.Is(err, providers.ErrCredentialUnusable) || !errors.Is(err, credential.ErrExpired) {
			t.Fatalf("operator key allowed=%v: err = %v, want ErrCredentialUnusable wrapping ErrExpired", allowed, err)
		}
		if key != "" || source != "" {
			t.Errorf("operator key allowed=%v: key=%q source=%q; want no key at all", allowed, key, source)
		}
		if !strings.Contains(err.Error(), `"ANTHROPIC_API_KEY"`) || !strings.Contains(err.Error(), "expired") {
			t.Errorf("error %q should name the credential and say it expired", err)
		}
		if strings.Contains(err.Error(), "ANTHROPIC_API_KEY-value") {
			t.Error("the error carries the credential's value")
		}
	}

	ctx := providers.WithCredentialResolver(runCtx(), b.providerKey)
	if key, source, _, err := providers.ResolveKeyOrOperator(ctx, "GEMINI_API_KEY", "sk-operator"); err != nil || key != "sk-operator" || source != "operator" {
		t.Errorf("no override: key=%q source=%q err=%v; want the operator key, unchanged", key, source, err)
	}
	if key, source, _, err := providers.ResolveKeyOrOperator(ctx, "OPENAI_API_KEY", "sk-operator"); err != nil || key != "OPENAI_API_KEY-value" || source != "tenant" {
		t.Errorf("a live override: key=%q source=%q err=%v; want the tenant's key", key, source, err)
	}
	if len(*registered) != 1 || (*registered)[0] != "t:OPENAI_API_KEY-value" {
		t.Errorf("registered %d value(s); want only the live override masked, charged to the run's tenant", len(*registered))
	}
}

// RFC AX Layer 1: a provider whose tenant key expired is not keyable, so a
// restricted run is not routed to it (it may not use the operator key there).
func TestCredentialBinding_AnExpiredKeyIsNotKeyable(t *testing.T) {
	past := time.Now().Add(-time.Minute)
	b, _ := bindingWith(t, map[string]*time.Time{"ANTHROPIC_API_KEY": &past, "OPENAI_API_KEY": nil})
	if b.keyable(context.Background(), "t", "", "u", "ANTHROPIC_API_KEY") {
		t.Error("an expired tenant key was reported keyable")
	}
	if !b.keyable(context.Background(), "t", "", "u", "OPENAI_API_KEY") {
		t.Error("a live tenant key was reported not keyable")
	}
}

// Who holds the agent of a member's stored key cannot be read: the run has a
// key, so the operator's does not go out in its place and a restricted run is
// not routed on it. Unlike a normal "not keyable", the fault is logged.
func TestCredentialBinding_AKeyWhoseHolderCannotBeReadIsNeverReplacedAndLogged(t *testing.T) {
	b, _ := bindingWith(t, nil)
	down := errors.New("store down")
	b.engine.SetHoldsAgent(func(context.Context, string, string, credential.Writer) (bool, error) { return false, down })
	id := credential.Identity{TenantID: "t", Scope: "agent", ScopeID: "helper", Name: "ANTHROPIC_API_KEY"}
	if _, err := b.engine.PutInlineUnplaced(context.Background(), id, "member-value", nil, nil, nil, nil, &credential.Writer{TenantID: "t", Subject: "alice"}); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	ctx := providers.WithCredentialResolver(tools.WithAgentName(runCtx(), "helper"), b.providerKey)
	if key, _, _, err := providers.ResolveKeyOrOperator(ctx, "ANTHROPIC_API_KEY", "sk-operator"); key != "" || !errors.Is(err, credential.ErrHolderUnknown) || !errors.Is(err, down) {
		t.Errorf("key=%q err=%v, want no key and the fault", key, err)
	}
	if b.keyable(ctx, "t", "helper", "u", "ANTHROPIC_API_KEY") {
		t.Error("reported keyable")
	}
	if out := logs.String(); !strings.Contains(out, "keyable check failed") || !strings.Contains(out, "store down") {
		t.Errorf("log = %q, want the fault", out)
	}
}

// A key the run holds but has restricted by allowed_urls is held, not
// missing: the provider call fails instead of taking the operator's key, and
// a restricted run is not routed on it.
func TestCredentialBinding_ARestrictedKeyIsNeverReplaced(t *testing.T) {
	b, registered := bindingWith(t, nil)
	scoped := &[]string{"https://api.example.com"}
	for _, name := range []string{"ANTHROPIC_API_KEY", "GITHUB_TOKEN"} {
		if _, err := b.engine.PutInline(context.Background(), credential.Identity{TenantID: "t", Scope: "tenant", Name: name}, name+"-value", nil, scoped, nil); err != nil {
			t.Fatal(err)
		}
	}

	for _, allowed := range []bool{true, false} {
		ctx := providers.WithOperatorKeyAllowed(providers.WithCredentialResolver(runCtx(), b.providerKey), allowed)
		key, source, _, err := providers.ResolveKeyOrOperator(ctx, "ANTHROPIC_API_KEY", "sk-operator")
		if !errors.Is(err, providers.ErrCredentialUnusable) || !errors.Is(err, credential.ErrRestricted) {
			t.Errorf("operator key allowed=%v: err = %v, want ErrCredentialUnusable wrapping ErrRestricted", allowed, err)
		}
		if key != "" || source != "" {
			t.Errorf("operator key allowed=%v: key=%q source=%q; want no key at all", allowed, key, source)
		}
	}

	if b.keyable(context.Background(), "t", "", "u", "ANTHROPIC_API_KEY") {
		t.Error("a restricted tenant key was reported keyable")
	}
	if len(*registered) != 0 {
		t.Errorf("registered %d value(s) for a key that was not used", len(*registered))
	}
}

// A run a trigger started without the right to act as its user does not
// take that user's own provider key: the tenant's is used,
// or none. Any other run takes the user's, as before.
func TestCredentialBinding_ATriggerRunNeverTakesTheUsersOwnKey(t *testing.T) {
	b, _ := bindingWith(t, nil)
	for scope, id := range map[string]string{"tenant": "", "user": "bob"} {
		if _, err := b.engine.PutInline(context.Background(), credential.Identity{TenantID: "t", Scope: scope, ScopeID: id, Name: "ANTHROPIC_API_KEY"}, scope+"-key", nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.engine.PutInline(context.Background(), credential.Identity{TenantID: "t", Scope: "user", ScopeID: "bob", Name: "GITHUB_TOKEN"}, "bobs-token", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	for noUser, want := range map[bool]string{false: "user-key", true: "tenant-key"} {
		ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "t", UserID: "bob", CredentialsNoUserScope: noUser})
		res, found, err := b.providerKey(ctx, "ANTHROPIC_API_KEY")
		if err != nil || !found || res.Value != want {
			t.Errorf("CredentialsNoUserScope=%t: provider key %q found=%t err=%v, want %q", noUser, res.Value, found, err, want)
		}
		if keyable := b.keyable(ctx, "t", "", "bob", "GITHUB_TOKEN"); keyable == noUser {
			t.Errorf("CredentialsNoUserScope=%t: keyable on bob's own key = %t", noUser, keyable)
		}
	}
}

// TestSecretHolder_PinsToTheWalkAMemberRunsIn: a value a walk's member (or a
// member's sub-agent) resolves is held by the walk's run id too, so it stays
// masked until the walk, which writes its result last, is over.
func TestSecretHolder_PinsToTheWalkAMemberRunsIn(t *testing.T) {
	base := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "t", AgentID: "agent-m", RootRunID: "root-1"})
	member := store.WithWalkTask(base, store.WalkTask{WalkID: "walk-1", State: "s"})
	descendant := store.WithWalkLineage(base, store.WalkTask{WalkID: "walk-2", State: "s"})
	for name, tc := range map[string]struct {
		ctx  context.Context
		want string
	}{"member": {member, "walk-1"}, "member's sub-agent": {descendant, "walk-2"}} {
		h := secretHolder(tc.ctx, "t")
		if !slices.Contains(h.Runs, tc.want) || !slices.Contains(h.Runs, "agent-m") || !slices.Contains(h.Runs, "root-1") {
			t.Errorf("%s: holder runs %v, want the walk %s beside the run's own ids", name, h.Runs, tc.want)
		}
	}
}

// holder names the key resolve sends: the same scope precedence, a held but
// unusable key still its holder's, and a miss the operator's.
func TestCredentialBinding_HolderNamesTheKeyTheRunSends(t *testing.T) {
	past := time.Now().Add(-time.Minute)
	b, _ := bindingWith(t, map[string]*time.Time{"K": nil, "OLD": &past})
	ctx := context.Background()
	if _, err := b.engine.PutInline(ctx, credential.Identity{TenantID: "t", Scope: "user", ScopeID: "u", Name: "K"}, "user-value", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ user, name string }{{"u", "K"}, {"someone", "K"}, {"u", "NONE"}} {
		ctx := tools.WithRunIdentity(ctx, tools.RunIdentityValue{TenantID: "t", UserID: tc.user})
		sent, sentOK, err := b.providerKey(ctx, tc.name)
		if err != nil {
			t.Fatal(err)
		}
		scope, scopeID, ok := b.holder(ctx, "t", "", tc.user, tc.name)
		if ok != sentOK || scope != sent.Scope || scopeID != sent.ScopeID {
			t.Errorf("%+v: holder = %q %q %v, the key sent is %q %q %v", tc, scope, scopeID, ok, sent.Scope, sent.ScopeID, sentOK)
		}
	}
	if _, _, ok := b.holder(ctx, "t", "", "", "OLD"); !ok {
		t.Error("an expired key was attributed to the operator")
	}
}
