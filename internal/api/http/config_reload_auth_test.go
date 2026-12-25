package http

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A reload that drops every principal must not move a running server into open
// mode: the boot refused open mode on a public address, and nothing re-checks.
func TestReloadConfig_RefusesDroppingPrincipalsIntoOpenMode(t *testing.T) {
	s := declaredOnlyServer(t)
	candidate := &config.Config{}
	candidate.Env = s.cfg().Env
	s.SetConfigReloader(func() (*config.Config, error) { return candidate, nil })
	for _, dry := range []bool{true, false} {
		_, err := s.ReloadConfig(context.Background(), dry)
		if !errors.Is(err, config.ErrReloadInvalid) || !strings.Contains(err.Error(), "open mode") {
			t.Fatalf("reload (dry=%v) dropping every principal: err = %v, want ErrReloadInvalid naming open mode", dry, err)
		}
	}
	if on, _ := s.AuthConfiguredErr(context.Background()); !on {
		t.Error("the refused reload still turned auth off")
	}
}

// A reload cannot add a principal whose secret is short enough to guess to a
// server others can reach: principals go live at once, as at boot.
func TestReloadConfig_RefusesAShortSecretOnAPublicListener(t *testing.T) {
	const short = "guess-me"
	s := declaredOnlyServer(t)
	candidate := &config.Config{
		Principals: map[string]config.PrincipalDef{"alice": {TokenEnv: "LOOMCYCLE_ALICE_TOKEN"}},
		ResolvedPrincipals: []auth.DeclaredPrincipal{{Secret: short, Principal: auth.Principal{
			TokenDefID: "cfg:alice", TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeAdmin}}}},
	}
	candidate.Env = s.cfg().Env
	candidate.Env.ListenAddr = "0.0.0.0:8787"
	s.SetConfigReloader(func() (*config.Config, error) { return candidate, nil })
	for _, dry := range []bool{true, false} {
		_, err := s.ReloadConfig(context.Background(), dry)
		if !errors.Is(err, config.ErrReloadInvalid) || !strings.Contains(err.Error(), "LOOMCYCLE_ALICE_TOKEN") {
			t.Fatalf("reload (dry=%v) adding a short secret: err = %v, want ErrReloadInvalid naming the variable", dry, err)
		}
	}
	if _, ok := s.resolvePrincipal(context.Background(), short); ok {
		t.Error("the refused reload still made the short secret live")
	}
	candidate.Env.ListenAddr = "127.0.0.1:8787"
	if _, err := s.ReloadConfig(context.Background(), true); err != nil {
		t.Errorf("the same reload on loopback: %v", err)
	}
}

// Dropping principals is fine when something else keeps auth on.
func TestReloadConfig_DroppingPrincipalsAllowedWithLegacySecret(t *testing.T) {
	s := declaredOnlyServer(t)
	candidate := &config.Config{}
	candidate.Env = s.cfg().Env
	candidate.Env.AuthToken = "legacy"
	s.SetConfigReloader(func() (*config.Config, error) { return candidate, nil })
	if _, err := s.ReloadConfig(context.Background(), false); err != nil {
		t.Fatalf("reload keeping a legacy secret: %v", err)
	}
}

// A principal a reload removes stops authenticating at once, not when its
// cached resolution expires.
func TestReloadConfig_RemovedPrincipalStopsAuthenticatingAtOnce(t *testing.T) {
	s := declaredOnlyServer(t)
	s.EnableTokenCache(time.Hour)
	if _, ok := s.resolvePrincipal(context.Background(), declaredAliceSecret); !ok {
		t.Fatal("alice should resolve before the reload")
	}
	candidate := &config.Config{Principals: map[string]config.PrincipalDef{
		"bob": {Tenant: "acme", Subject: "bob", Scopes: []string{"runs:read"}, TokenEnv: "LOOMCYCLE_BOB_TOKEN"},
	}}
	candidate.Env = s.cfg().Env
	s.SetConfigReloader(func() (*config.Config, error) { return candidate, nil })
	if _, err := s.ReloadConfig(context.Background(), false); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if _, ok := s.resolvePrincipal(context.Background(), declaredAliceSecret); ok {
		t.Error("a principal removed by a reload still authenticated from the token cache")
	}
}

// RFC FA §8 downgrade: a reload cannot lower auth.mode (strict → token); the
// refusal is audited and the running mode is kept. Staying strict, or raising
// token → strict, reloads.
func TestReloadConfig_RefusesLoweringTheAuthMode(t *testing.T) {
	s, _, sink := sessionTestServer(t, "legacy-secret")
	s.cfg().ResolvedAuth = strictPolicy()
	s.SetAuditStreamRunning(true) // a strict server boots with the audit stream
	lowered := &config.Config{}
	lowered.Env = s.cfg().Env
	s.SetConfigReloader(func() (*config.Config, error) { return lowered, nil })
	for _, dry := range []bool{true, false} {
		_, err := s.ReloadConfig(context.Background(), dry)
		if !errors.Is(err, config.ErrReloadInvalid) || !strings.Contains(err.Error(), "lowers auth.mode") {
			t.Fatalf("reload (dry=%v) strict→token: err = %v, want ErrReloadInvalid naming the downgrade", dry, err)
		}
	}
	if !s.cfg().ResolvedAuth.Strict() {
		t.Fatal("the refused reload lowered the running mode")
	}
	if ev := lastEvent(t, sink, "auth_downgrade_refused"); !strings.Contains(ev.AuthReason, "lowers auth.mode") {
		t.Errorf("audit = %+v", ev)
	}

	kept := &config.Config{ResolvedAuth: strictPolicy()}
	kept.Env = s.cfg().Env
	s.SetConfigReloader(func() (*config.Config, error) { return kept, nil })
	if _, err := s.ReloadConfig(context.Background(), false); err != nil {
		t.Fatalf("reload staying strict: %v", err)
	}

	tok, _, _ := sessionTestServer(t, "legacy-secret")
	raised := &config.Config{ResolvedAuth: strictPolicy()}
	raised.Env = tok.cfg().Env
	tok.SetAuditStreamRunning(true) // strict requires the stream
	tok.SetConfigReloader(func() (*config.Config, error) { return raised, nil })
	if _, err := tok.ReloadConfig(context.Background(), false); err != nil || !tok.cfg().ResolvedAuth.Strict() {
		t.Fatalf("reload token→strict: err=%v strict=%v", err, tok.cfg().ResolvedAuth.Strict())
	}
}

// A reload that drops strict mode's last interactive gate is refused: the
// candidate does not load.
func TestReloadConfig_StrictWithoutGateDoesNotLoad(t *testing.T) {
	s, _, _ := sessionTestServer(t, "legacy-secret")
	s.cfg().ResolvedAuth = strictPolicy()
	s.SetConfigReloader(func() (*config.Config, error) {
		return config.LoadLayers(config.Layer{Name: "auth.yaml", Data: []byte("auth:\n  mode: strict\n")})
	})
	if _, err := s.ReloadConfig(context.Background(), false); !errors.Is(err, config.ErrReloadInvalid) ||
		!strings.Contains(err.Error(), "interactive gate") {
		t.Fatalf("err = %v, want the candidate refused for having no interactive gate", err)
	}
	if !s.cfg().ResolvedAuth.Strict() || len(s.cfg().ResolvedAuth.Gates) != 1 {
		t.Error("the refused reload changed the running gates")
	}
}

// A reload that raises the audit posture (here token → strict) on a server
// that booted without the store-backed audit stream is refused: the stream
// opens only at boot, so the new posture would run unrecorded until a
// restart. With the stream running, the same reload applies.
func TestReloadConfig_RaisingTheAuditRequirementNeedsTheStream(t *testing.T) {
	s, _, _ := sessionTestServer(t, "legacy-secret")
	s.SetAuditStreamRunning(false)
	raised := &config.Config{ResolvedAuth: strictPolicy()}
	raised.Env = s.cfg().Env
	s.SetConfigReloader(func() (*config.Config, error) { return raised, nil })
	for _, dry := range []bool{true, false} {
		_, err := s.ReloadConfig(context.Background(), dry)
		if !errors.Is(err, config.ErrReloadInvalid) || !strings.Contains(err.Error(), "LOOMCYCLE_AUDIT_STORE") {
			t.Fatalf("reload (dry=%v) token→strict without the stream: err = %v, want ErrReloadInvalid naming the audit store", dry, err)
		}
	}
	if s.cfg().ResolvedAuth.Strict() {
		t.Fatal("the refused reload raised the running mode")
	}
	s.SetAuditStreamRunning(true)
	if _, err := s.ReloadConfig(context.Background(), false); err != nil || !s.cfg().ResolvedAuth.Strict() {
		t.Fatalf("reload token→strict with the stream running: err=%v strict=%v", err, s.cfg().ResolvedAuth.Strict())
	}
}

// A reload cannot add a sign-in gate to a server that authenticates nobody:
// the login page would offer the gate in front of open mode (review
// 2026-11-29, A-2). The same reload with a credential applies.
func TestReloadConfig_RefusesASignInGateWithoutACredential(t *testing.T) {
	s, _ := tokenAuthServer(t, "")
	s.SetAuditStreamRunning(true)
	gated := func(token string) *config.Config {
		c := &config.Config{ResolvedAuth: config.AuthPolicy{Gates: []config.AuthGate{
			{Name: "people", Kind: config.AuthGateKindPassword, Label: "Sign in"}}}}
		c.Env = s.cfg().Env
		c.Env.AuthToken = token
		return c
	}
	candidate := gated("")
	s.SetConfigReloader(func() (*config.Config, error) { return candidate, nil })
	for _, dry := range []bool{true, false} {
		_, err := s.ReloadConfig(context.Background(), dry)
		if !errors.Is(err, config.ErrReloadInvalid) || !strings.Contains(err.Error(), "people") || !strings.Contains(err.Error(), "open mode") {
			t.Fatalf("reload (dry=%v) adding a gate with no credential: err = %v, want ErrReloadInvalid naming the gate and open mode", dry, err)
		}
	}
	if len(s.cfg().ResolvedAuth.Gates) != 0 {
		t.Fatal("the refused reload added the gate")
	}
	candidate = gated("legacy")
	if _, err := s.ReloadConfig(context.Background(), false); err != nil {
		t.Fatalf("reload adding a gate with a credential: %v", err)
	}
}

// A gate a reload removes takes the app sign-ins made through it along:
// its families are revoked for good, so the gate coming back later does not
// revive them. A dry run revokes nothing; a gate the reload keeps keeps its
// sign-ins.
func TestReloadConfig_ARemovedGateEndsItsAppSignIns(t *testing.T) {
	s, st, _ := sessionTestServer(t, "legacy-secret")
	s.SetAuditStreamRunning(true)
	s.cfg().ResolvedAuth = config.AuthPolicy{Gates: []config.AuthGate{
		{Name: "paste", Kind: "token", Label: "Access token"}, {Name: "idp", Kind: "oidc", Label: "IdP"}}}
	ctx := context.Background()
	now := time.Now().UTC()
	for _, gate := range []string{"paste", "idp"} {
		if err := st.OAuthFamilyCreate(ctx, store.OAuthFamilyRow{FamilyID: "fam-" + gate, ClientID: "board", TenantID: "acme",
			Subject: "alice", Gate: gate, CreatedAt: now, LastUsedAt: now, IdleExpiresAt: now.Add(time.Hour),
			AbsoluteExpiresAt: now.Add(24 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	candidate := &config.Config{ResolvedAuth: config.AuthPolicy{Gates: []config.AuthGate{
		{Name: "paste", Kind: "token", Label: "Access token"}}}}
	candidate.Env = s.cfg().Env
	s.SetConfigReloader(func() (*config.Config, error) { return candidate, nil })
	if _, err := s.ReloadConfig(ctx, true); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if fam, _ := st.OAuthFamilyGet(ctx, "fam-idp"); !fam.RevokedAt.IsZero() {
		t.Fatalf("a dry run ended the removed gate's sign-in: %+v", fam)
	}
	if _, err := s.ReloadConfig(ctx, false); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if fam, _ := st.OAuthFamilyGet(ctx, "fam-idp"); fam.RevokedAt.IsZero() || fam.RevokeReason != oauthRevokeGateRemoved {
		t.Fatalf("the removed gate's sign-in survived: %+v", fam)
	}
	if fam, _ := st.OAuthFamilyGet(ctx, "fam-paste"); !fam.RevokedAt.IsZero() {
		t.Fatalf("the kept gate's sign-in was ended: %+v", fam)
	}
}
