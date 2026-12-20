package http

// authgate_token.go — RFC FA §7: issued tokens. A non-browser client (the CLI
// and the MCP thin client through the device gate, a bridge or an AWS workload
// through an assertion) gets a loomcycle bearer that loomcycle mints for the
// person a gate verified. It is a delegated user token like any other —
// scopes from the user's access_mode, its ACL reach the user's own (RFC EY
// "inherit": a token resolves to its user's groups and bindings) — but always
// short-lived and tagged with the gate that vouched, so strict mode can tell
// it from a hand-minted one.
//
// What it is NOT: an operator token. An owner's tenant-operator power comes
// from its owner binding on a SESSION; an issued token carries only the
// member scopes access_mode grants, as every delegated user token does, which
// also keeps it inside what retireDelegatedUserTokens retires on disable.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

var (
	// errGateTokenUser: the user is not active (unknown, pending or
	// disabled); no token is issued.
	errGateTokenUser = errors.New("auth gate: no active user to issue a token for")
	// errGateTokenGate: the named gate is not configured.
	errGateTokenGate = errors.New("auth gate: unknown gate")
)

// gateTokenTTL is the lifetime cap for tokens a gate issues: its identity
// map's new_user.token_ttl, or the deployment floor's for a gate with none.
func (s *Server) gateTokenTTL(g config.AuthGate) time.Duration {
	ttl := s.cfg().ResolvedAuth.NewUserFloor().TokenTTL
	if g.Identity != nil && g.Identity.NewUser.TokenTTL > 0 {
		ttl = g.Identity.NewUser.TokenTTL
	}
	if ttl <= 0 {
		ttl = config.DefaultNewUserTokenTTL
	}
	return ttl
}

// gateTokenName is the token's label: "u-gate-<gate>", within the 64 a name
// allows.
func gateTokenName(gate string) string {
	var b strings.Builder
	b.WriteString(userTokenNamePrefix + "gate-")
	for _, r := range gate {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	n := b.String()
	if len(n) > 64 {
		n = n[:64]
	}
	return n
}

// issueGateToken mints a per-user bearer for (tenant, subject), vouched for
// by gate. ttl is what the caller asks for (the assertion's or the STS
// credential's remaining life, say); zero or more than the gate allows gives
// the gate's cap, which LOOMCYCLE_USER_TOKEN_MAX_TTL_SECONDS bounds again. A
// token never lives forever. restrictions narrow it (validated here); a
// caller's own principal, when the context carries one, bounds them further.
// The plaintext is returned once and never logged.
func (s *Server) issueGateToken(ctx context.Context, tenant, subject, gate string, ttl time.Duration, restrictions auth.Restrictions) (string, store.OperatorTokenDefRow, error) {
	return s.issueGateTokenFor(ctx, gateTokenSpec{tenant: tenant, subject: subject, gate: gate, ttl: ttl, restrictions: restrictions})
}

// gateTokenSpec is what a gate-issued token is minted for. scopeCap and the
// oauth fields are an app sign-in's (RFC FL): the token never holds a scope
// the signing-in session did not (scopeCap nil = no cap), and it is tagged
// with the client and the refresh-token family it came from.
type gateTokenSpec struct {
	tenant, subject, gate string
	ttl                   time.Duration
	restrictions          auth.Restrictions
	scopeCap              []string
	oauthClient           string
	oauthFamily           string
}

// issueGateTokenFor is issueGateToken with an app sign-in's cap and tags.
func (s *Server) issueGateTokenFor(ctx context.Context, spec gateTokenSpec) (string, store.OperatorTokenDefRow, error) {
	tenant, subject, gate, ttl, restrictions := spec.tenant, spec.subject, spec.gate, spec.ttl, spec.restrictions
	if s.store == nil {
		return "", store.OperatorTokenDefRow{}, errSessionsUnavailable
	}
	if tenant == "" || subject == "" {
		return "", store.OperatorTokenDefRow{}, errGateTokenUser
	}
	g, ok := s.issuingGate(gate)
	if !ok {
		return "", store.OperatorTokenDefRow{}, errGateTokenGate
	}
	// RFC FA P5: the tenant's gate policy holds for issued tokens too.
	if err := s.tenantGateAllowed(ctx, tenant, gate); err != nil {
		return "", store.OperatorTokenDefRow{}, err
	}
	limit := s.gateTokenTTL(g)
	if s.userTokenMaxTTL > 0 && s.userTokenMaxTTL < limit {
		limit = s.userTokenMaxTTL
	}
	if ttl <= 0 || ttl > limit {
		ttl = limit
	}
	if err := restrictions.Validate(restrictions.Agents != nil); err != nil {
		return "", store.OperatorTokenDefRow{}, fmt.Errorf("auth gate: %w", err)
	}
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		var err error
		if restrictions, err = restrictions.Within(p.Restrictions); err != nil {
			return "", store.OperatorTokenDefRow{}, fmt.Errorf("auth gate: %w", err)
		}
	}
	rj, err := auth.MarshalRestrictions(restrictions)
	if err != nil {
		return "", store.OperatorTokenDefRow{}, err
	}
	user, err := s.store.UserGet(ctx, tenant, subject)
	if err != nil {
		if isNotFound(err) {
			return "", store.OperatorTokenDefRow{}, errGateTokenUser
		}
		return "", store.OperatorTokenDefRow{}, err
	}
	if user.Status != "active" {
		return "", store.OperatorTokenDefRow{}, errGateTokenUser
	}
	// A guest's row may still read active after its membership lapsed.
	if g, guest, err := s.guestMembership(ctx, tenant, subject); err != nil {
		return "", store.OperatorTokenDefRow{}, err
	} else if guest && !s.guestStands(g, time.Now()) {
		return "", store.OperatorTokenDefRow{}, errGateTokenUser
	}
	scopes, err := auth.GrantableUserScopes(user.AccessMode)
	if err != nil {
		return "", store.OperatorTokenDefRow{}, err
	}
	// The deployment's default (RFC EY §8, D4): under
	// LOOMCYCLE_TOKEN_AUTHORITY_INHERIT the token follows its user's
	// access_mode for its short life, else it is frozen at this grant.
	authority, err := s.storedAuthority("")
	if err != nil {
		return "", store.OperatorTokenDefRow{}, err
	}
	if spec.scopeCap != nil {
		// HasScope, not string equality: a session that holds substrate:admin
		// holds every member scope too.
		kept := scopes[:0:0]
		for _, sc := range scopes {
			if auth.HasScope(spec.scopeCap, sc) {
				kept = append(kept, sc)
			}
		}
		if len(kept) == 0 {
			return "", store.OperatorTokenDefRow{}, errGateTokenUser
		}
		// A session narrower than its user (one opened with a pasted narrow
		// token) caps the app token; an inherit token would re-derive its
		// scopes from the user's access_mode on every request and lose that
		// cap, so a capped token is always frozen.
		if len(kept) < len(scopes) {
			authority = ""
		}
		scopes = kept
	}
	hasher, err := s.hasher()
	if err != nil {
		return "", store.OperatorTokenDefRow{}, err
	}
	plaintext, suffix, err := auth.MintToken()
	if err != nil {
		return "", store.OperatorTokenDefRow{}, err
	}
	name := gateTokenName(gate)
	if spec.oauthClient != "" {
		name = appTokenName(spec.oauthClient)
	}
	now := time.Now().UTC()
	want := store.OperatorTokenDefRow{
		DefID: newTokenDefID(), Name: name, TenantID: tenant, Subject: subject,
		TokenHash: hasher.Hash(plaintext), AllowedScopes: scopes, CreatedAt: now, ExpiresAt: now.Add(ttl),
		RestrictionsJSON: rj, IssuedByGate: gate, Authority: authority,
		OAuthClient: spec.oauthClient, OAuthFamily: spec.oauthFamily,
	}
	// A token is a credential granted: it is recorded before it exists, and
	// not issued when the record cannot be written (the sign-in fails).
	ev, err := s.tokenIntent(ctx, "create", want)
	if err != nil {
		return "", store.OperatorTokenDefRow{}, err
	}
	row, err := s.store.OperatorTokenDefCreate(ctx, want)
	if err != nil {
		s.recordFailed(ctx, ev)
		return "", store.OperatorTokenDefRow{}, err
	}
	s.invalidateTokenCache(ctx)
	s.recordAuthEvent(audit.Event{Action: "auth_token_issued", AuthGate: gate, TargetTenant: tenant, TargetSubject: subject,
		TargetDefID: row.DefID, ScopesAfter: scopes, AuthClient: spec.oauthClient})
	slog.Info("auth gate: issued a user token", "gate", gate, "tenant", tenant, "subject", subject,
		"def_id", row.DefID, "suffix", suffix, "expires", row.ExpiresAt, "app", spec.oauthClient)
	return plaintext, row, nil
}

// issuingGate is the gate a token was issued through: a configured gate, or
// the token gate a token-mode login page offers without one being listed (an
// app sign-in through a pasted token, RFC FL). A token issued through the
// implicit token gate stands while the deployment still offers it, as one
// through a configured gate stands while that gate is configured.
func (s *Server) issuingGate(name string) (config.AuthGate, bool) {
	if g, ok := s.configuredGate(name); ok {
		return g, true
	}
	if g, ok := s.cfg().ResolvedAuth.TokenGate(); ok && g.Name == name {
		return g, true
	}
	return config.AuthGate{}, false
}

// appTokenName is an app access token's label: "u-app-<client>" (a client id
// is at most 48 characters, so it fits the 64 a name allows).
func appTokenName(client string) string {
	return userTokenNamePrefix + "app-" + client
}
