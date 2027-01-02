package http

// authgate_identity.go — RFC FA §3.3 / §3.7: what loomcycle does with a
// verified external identity, for every gate kind that has an identity map
// (OIDC now; header, AWS IAM, OAuth, device and external gates next). Not
// pluggable on purpose: a gate decides WHO, and this file alone decides the
// tenant, the subject, whether a user is created, which groups follow, and
// whether the person may come in at all.
//
// The order of checks is the security argument:
//  1. the identity map's tenant is resolved FIRST, every login, so a tenant
//     an operator removed from allowed_tenants locks its people out even
//     when their identity is already linked;
//  2. a linked identity (a user_identities row) keeps the subject it names —
//     the only way one person's identity reaches another subject is an
//     explicit link (D14), never an e-mail match; an account that was
//     unlinked is neither linked again nor given a new user by itself;
//  3. a disabled user is refused whatever the gate says;
//  4. only a trusted gate may assert an access_mode or sync groups (D12),
//     and sync touches only the gate's own "<gate>:" groups (D6).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authgate"
	"github.com/denn-gubsky/loomcycle/internal/authgate/identity"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// resolveAction says what a login through an identity gate will do.
type resolveAction int

const (
	// actionLogin: the identity is linked already.
	actionLogin resolveAction = iota + 1
	// actionLink: the user exists (an operator registered it); the identity
	// is linked at this first login.
	actionLink
	// actionLinkLegacy: actionLink to the user a bridge made before it was
	// a gate (identity_map.legacy_subject_prefix).
	actionLinkLegacy
	// actionLinkSameSubject: actionLink to the user the gate's
	// identity_map.same_subject_as gate made from the same identifier
	// (RFC HD).
	actionLinkSameSubject
	// actionAdopt: actionLink to the user the account is linked to at an older
	// gate (identity_map.adopt_links, RFC JK).
	actionAdopt
	// actionCreate: neither exists and the gate provisions (auto).
	actionCreate
)

var (
	// errIdentityRefused: the identity may not come in through this gate.
	// The reason is logged and audited, never returned to the browser.
	errIdentityRefused = errors.New("auth gate: identity refused")
	// errUserDisabled: the identity maps to a disabled user.
	errUserDisabled = errors.New("auth gate: user disabled")
	// errUnknownUser is the refusal an invitation may lift (RFC IV).
	errUnknownUser = refused("unknown user (provision: known)")
	// errAccountUnlinked: the account was unlinked from its user, and nobody
	// linked it again. An invitation made since may lift it
	// (store.GateInvitationRedeem has the rule).
	errAccountUnlinked = refused("the account was unlinked")
	// errNoTenant: a gate with several tenants knows no claim rule, link or
	// invitation for the account, and its last rule refuses.
	errNoTenant = refused("no rule, link or invitation gives the account a tenant")
)

func refused(reason string) error { return fmt.Errorf("%w: %s", errIdentityRefused, reason) }

// identityLogin is the outcome of provisionOrRefuse.
type identityLogin struct {
	TenantID string
	Subject  string
	// Pending: the user awaits approval; its session answers no to every
	// access question.
	Pending bool
	// Created: the user was provisioned by this login.
	Created bool
	// LandedBy: see landing.by.
	LandedBy string
}

// identityGate returns the configured gate of that name when it maps
// external identities (it has an identity map).
func (s *Server) identityGate(name string) (config.AuthGate, bool) {
	g, ok := s.configuredGate(name)
	if !ok || g.Identity == nil {
		return config.AuthGate{}, false
	}
	return g, true
}

// landing is what a sign-in comes to: the user, and what it takes to sign in
// as them. Beside a refusal it holds as much of the target as was decided, for
// the audit record alone.
type landing struct {
	identity.Target
	action resolveAction
	// m is the gate's identity map as it applies to this account: on a gate
	// with several tenants, one tenant and the deciding rule's provisioning.
	m *config.AuthIdentityMap
	// by is the step that chose the tenant on a gate with several (RFC JK),
	// "" on any other gate. linkedBy is what a new link records.
	by       string
	linkedBy string
	// adoptedFrom is the older gate of an actionAdopt.
	adoptedFrom string
}

// The steps of RFC JK, as auth_landed_by names them. A claim rule's is
// "claim:<its position in the list, from 1>".
const (
	landedByLink       = "link"
	landedByInvitation = "invitation"
	landedByOtherwise  = "otherwise"
)

// resolveAssertion maps an assertion to the (tenant, subject) it signs in as
// and what that takes. It writes nothing. Beside errAccountUnlinked the target
// is the user the account was unlinked from.
func (s *Server) resolveAssertion(ctx context.Context, g config.AuthGate, a authgate.Assertion) (landing, error) {
	if g.Identity == nil {
		return landing{}, refused("the gate has no identity map")
	}
	ext, err := identity.ExternalSubject(a)
	if err != nil {
		return landing{}, refused("no usable subject")
	}
	if g.Identity.SeveralTenants() {
		return s.resolveAmongTenants(ctx, g, a, ext)
	}
	return s.resolveInTenant(ctx, g, a, ext)
}

// resolveAmongTenants chooses the tenant on a gate with several (RFC JK): the
// claim rule that owns the account, else the account's link, else the gate's
// last rule. resolveOrRedeem asks for an invitation before that last one.
//
// The rule comes first because it is the organisation's own word, signed by the
// provider: no other tenant's operator can hold one of its accounts by having
// invited it earlier.
func (s *Server) resolveAmongTenants(ctx context.Context, g config.AuthGate, a authgate.Assertion, ext string) (landing, error) {
	m := g.Identity
	if rule, n, ok := identity.MatchRule(m, a); ok {
		g.Identity = m.ForRule(rule)
		l, err := s.resolveInTenant(ctx, g, a, ext)
		if err != nil && l.TenantID == "" {
			l.TenantID = rule.Tenant
		}
		l.by, l.linkedBy = fmt.Sprintf("claim:%d", n), store.IdentityLandedByClaim
		return l, err
	}
	// The address of an address subject must be verified for a linked account
	// too, as on every gate.
	subject, err := identity.Subject(g.Name, m, a)
	if err != nil {
		return landing{}, refusedSubject(err)
	}
	row, err := s.store.UserIdentityGet(ctx, g.Name, a.Issuer, ext)
	switch {
	case err == nil:
		l := landing{Target: identity.Target{TenantID: row.TenantID, Subject: row.Subject}, action: actionLogin,
			m: m.ForLinked(row.TenantID), by: landedByLink}
		if !m.LandsIn(row.TenantID) {
			return l, refused("the linked user's tenant is not one of the gate's")
		}
		return l, holdsWithoutClaim(m, row)
	case !isNotFound(err):
		return landing{}, err
	}
	// In any tenant: an account taken away in one is not a new person here.
	gone, err := s.store.UserIdentityUnlinkListAccount(ctx, g.Name, a.Issuer, ext)
	if err != nil {
		return landing{}, err
	}
	if len(gone) > 0 {
		return landing{Target: identity.Target{TenantID: gone[0].TenantID, Subject: gone[0].Subject}}, errAccountUnlinked
	}
	if l, done, err := s.resolveFromOlderGates(ctx, g, a, ext); done || err != nil {
		l.by = landedByLink
		return l, err
	}
	one, ok := m.ForOtherwise()
	if !ok {
		return landing{}, errNoTenant
	}
	g.Identity = one
	l, err := s.resolveNewAccount(ctx, g, identity.Target{TenantID: one.Tenant, Subject: subject})
	l.by, l.linkedBy = landedByOtherwise, store.IdentityLandedByOtherwise
	return l, err
}

// holdsWithoutClaim says whether a link holds for an account no claim rule
// owns, on a gate with several tenants.
func holdsWithoutClaim(m *config.AuthIdentityMap, row store.UserIdentityRow) error {
	if row.LandedBy == store.IdentityLandedByClaim {
		return refused("no claim rule names the linked user's tenant any more")
	}
	// A row from before the record existed may be one a claim made, of an
	// account that has left since and never signed in again.
	if row.LandedBy == "" && m.RuleNames(row.TenantID) {
		return refused("a claim rule names the linked user's tenant, and the link does not say how it was made")
	}
	// Linked by the person before the rule was there; now they could not.
	if row.LandedBy == store.IdentityLandedByPerson && m.RuleNames(row.TenantID) {
		return refused("a claim rule names the linked user's tenant, and the user linked the account without it")
	}
	return nil
}

// resolveFromOlderGates answers for an account neither linked nor unlinked at
// g from what the gates of adopt_links hold about it, in their order. done is
// false when they say nothing, and the account is then new to g.
//
// A link counts only while its own gate would sign the account in as that user
// now: a gate that admits one organisation keeps out somebody who left it, and
// so must the gate that takes its place. An unlink counts for g too, or whoever
// was removed at the older gate would come back in through this one.
func (s *Server) resolveFromOlderGates(ctx context.Context, g config.AuthGate, a authgate.Assertion, ext string) (l landing, done bool, err error) {
	m := g.Identity
	// With a rule's own map (ForRule) the claim owns the account.
	owned := !m.SeveralTenants()
	for _, name := range m.AdoptLinks {
		old, ok := s.identityGate(name)
		if !ok || old.OIDC == nil || !old.OIDC.AdmitsDomain(claimText(a, "hd")) {
			continue
		}
		// What the older gate asks of a claim at every sign-in, this one asks
		// only through a rule. Without one the copy would outlive the claim.
		_, _, ruled := identity.MatchRule(old.Identity, a)
		if !owned && (!old.OIDC.AnyAccount || old.Identity.TenantClaim != "" || ruled) {
			continue
		}
		alone := *old.Identity
		alone.AdoptLinks = nil
		old.Identity = &alone
		at, err := s.resolveAssertion(ctx, old, a)
		if err != nil && !errors.Is(err, errIdentityRefused) {
			return landing{}, false, err
		}
		if err != nil || at.action != actionLogin || !m.LandsIn(at.TenantID) {
			continue
		}
		row, err := s.store.UserIdentityGet(ctx, name, a.Issuer, ext)
		if isNotFound(err) {
			continue // unlinked since
		}
		if err != nil {
			return landing{}, false, err
		}
		if !owned && holdsWithoutClaim(m, row) != nil {
			continue
		}
		one := m
		if !owned {
			one = m.ForLinked(row.TenantID)
		}
		return landing{Target: identity.Target{TenantID: row.TenantID, Subject: row.Subject}, action: actionAdopt, m: one,
			linkedBy: row.LandedBy, adoptedFrom: name}, true, nil
	}
	gone, err := s.unlinkedAtOlderGates(ctx, m, a.Issuer, ext)
	if err != nil {
		return landing{}, false, err
	}
	for _, u := range gone {
		if !owned || m.LandsIn(u.TenantID) {
			return landing{Target: identity.Target{TenantID: u.TenantID, Subject: u.Subject}}, true, errAccountUnlinked
		}
	}
	return landing{}, false, nil
}

// unlinkedAtOlderGates is the account's unlinks, in every tenant, at the gates
// of adopt_links.
func (s *Server) unlinkedAtOlderGates(ctx context.Context, m *config.AuthIdentityMap, issuer, ext string) ([]store.UserIdentityUnlinkRow, error) {
	var out []store.UserIdentityUnlinkRow
	for _, name := range m.AdoptLinks {
		gone, err := s.store.UserIdentityUnlinkListAccount(ctx, name, issuer, ext)
		if err != nil {
			return nil, err
		}
		out = append(out, gone...)
	}
	return out, nil
}

func claimText(a authgate.Assertion, name string) string {
	v, _ := a.Claims[name].(string)
	return v
}

// landedBy is what a link made by how records. An account a claim rule owns is
// the organisation's however it was linked: it stays only while the claim does.
func landedBy(m *config.AuthIdentityMap, a authgate.Assertion, how string) string {
	if _, _, ok := identity.MatchRule(m, a); ok || (m != nil && m.TenantClaim != "") {
		return store.IdentityLandedByClaim
	}
	return how
}

func refusedSubject(err error) error {
	if errors.Is(err, identity.ErrSubjectUnverified) {
		return refused("subject_unverified")
	}
	return refused("no usable subject")
}

// resolveInTenant resolves on a gate whose identity map gives the account one
// tenant.
func (s *Server) resolveInTenant(ctx context.Context, g config.AuthGate, a authgate.Assertion, ext string) (landing, error) {
	m := g.Identity
	fresh, err := identity.Resolve(g.Name, m, a)
	if errors.Is(err, identity.ErrTenantRefused) {
		return landing{}, refused("tenant not allowed")
	}
	if err != nil {
		// Refused before the identity lookup below, so an unverified
		// address neither links a user nor signs in through a link.
		return landing{}, refusedSubject(err)
	}
	row, err := s.store.UserIdentityGet(ctx, g.Name, a.Issuer, ext)
	switch {
	case err == nil:
		if row.TenantID != fresh.TenantID {
			// Linked into a tenant the map no longer gives this identity.
			return landing{}, refused("linked identity is outside the gate's tenants")
		}
		return landing{Target: identity.Target{TenantID: row.TenantID, Subject: row.Subject}, action: actionLogin, m: m}, nil
	case !isNotFound(err):
		return landing{}, err
	}
	// Asked before anything below could link the account or make a user for
	// it. Read after the identity: an unlink writes both in one transaction,
	// so whoever finds the identity gone finds this.
	if gone, out, err := s.store.UserIdentityUnlinked(ctx, fresh.TenantID, g.Name, a.Issuer, ext); err != nil {
		return landing{}, err
	} else if out {
		return landing{Target: identity.Target{TenantID: gone.TenantID, Subject: gone.Subject}}, errAccountUnlinked
	}
	if l, done, err := s.resolveFromOlderGates(ctx, g, a, ext); done || err != nil {
		return l, err
	}
	l, err := s.resolveNewAccount(ctx, g, fresh)
	if m.TenantClaim != "" {
		l.linkedBy = store.IdentityLandedByClaim
	}
	return l, err
}

// resolveNewAccount says what an account that is neither linked nor unlinked
// becomes in fresh's tenant.
func (s *Server) resolveNewAccount(ctx context.Context, g config.AuthGate, fresh identity.Target) (landing, error) {
	m := g.Identity
	if m.Provision == config.ProvisionNever {
		return landing{}, refused("unknown identity (provision: never)")
	}
	if same, ok, err := s.sameSubjectUser(ctx, g, fresh); err != nil {
		return landing{}, err
	} else if ok {
		return landing{Target: same, action: actionLinkSameSubject, m: m}, nil
	}
	_, err := s.store.UserGet(ctx, fresh.TenantID, fresh.Subject)
	switch {
	case err == nil:
		return landing{Target: fresh, action: actionLink, m: m}, nil
	case !isNotFound(err):
		return landing{}, err
	}
	if legacy, ok, err := s.legacyUser(ctx, g, fresh); err != nil {
		return landing{}, err
	} else if ok {
		return landing{Target: legacy, action: actionLinkLegacy, m: m}, nil
	}
	if m.Provision != config.ProvisionAuto {
		return landing{}, errUnknownUser
	}
	return landing{Target: fresh, action: actionCreate, m: m}, nil
}

// sameSubjectUser finds the user the gate's same_subject_as gate made from
// the same identifier (RFC HD). It qualifies only when it signed in through
// that gate (it holds an identity there): a user an operator created under
// that name, never signed in, says nothing about who the value belongs to. A
// disabled user is returned, so the login is refused rather than falling
// through to a user of this gate's own; an erased one is nobody's to link.
func (s *Server) sameSubjectUser(ctx context.Context, g config.AuthGate, fresh identity.Target) (identity.Target, bool, error) {
	subject, ok := identity.SameSubject(g.Name, g.Identity, fresh.Subject)
	if !ok {
		return identity.Target{}, false, nil
	}
	u, err := s.store.UserGet(ctx, fresh.TenantID, subject)
	switch {
	case isNotFound(err):
		return identity.Target{}, false, nil
	case err != nil:
		return identity.Target{}, false, err
	case !u.ErasedAt.IsZero():
		return identity.Target{}, false, nil
	}
	ids, err := s.store.UserIdentityListSubject(ctx, fresh.TenantID, subject)
	if err != nil {
		return identity.Target{}, false, err
	}
	for _, id := range ids {
		if id.Gate == g.Identity.SameSubjectAs {
			return identity.Target{TenantID: fresh.TenantID, Subject: subject}, true, nil
		}
	}
	return identity.Target{}, false, nil
}

// legacyUser finds the user a bridge made for this identity before it was a
// gate. Only a user nothing else signs in as qualifies: one that holds any
// sign-in of its own (signInKinds) is a person's account, and the prefix is
// the operator's word about the bridge's subjects, not about theirs.
func (s *Server) legacyUser(ctx context.Context, g config.AuthGate, fresh identity.Target) (identity.Target, bool, error) {
	subject, ok := identity.LegacySubject(g.Name, g.Identity, fresh.Subject)
	if !ok {
		return identity.Target{}, false, nil
	}
	// An erasure's tombstone has no sign-in left, but it is nobody's to link.
	if u, err := s.store.UserGet(ctx, fresh.TenantID, subject); err != nil {
		if isNotFound(err) {
			return identity.Target{}, false, nil
		}
		return identity.Target{}, false, err
	} else if !u.ErasedAt.IsZero() {
		return identity.Target{}, false, nil
	}
	for _, k := range signInKinds() {
		held, err := k.holds(ctx, s.store, fresh.TenantID, subject)
		if err != nil {
			return identity.Target{}, false, err
		}
		if held {
			return identity.Target{}, false, nil
		}
	}
	return identity.Target{TenantID: fresh.TenantID, Subject: subject}, true, nil
}

// signInKind is one stored way a person signs in as a subject on their own.
type signInKind struct {
	// family is the store's method family that keeps it (User<family>…),
	// which TestSignInKinds_CoverEveryPerUserStoreFamily matches against
	// the store's methods.
	family string
	holds  func(ctx context.Context, st store.Store, tenant, subject string) (bool, error)
}

// signInKinds is every stored way a person signs in as a subject: an
// identity at any gate, a password, a passkey. Not sign-ins, by decision:
// TOTP and recovery codes (second factors, never a way in alone) and bearer
// tokens (a bridge minted its own users' tokens, so holding one says nothing
// about a person). A new per-user store family fails the census test until it
// is listed here or recorded there as not a sign-in.
func signInKinds() []signInKind {
	return []signInKind{
		{family: "Identity", holds: func(ctx context.Context, st store.Store, tenant, subject string) (bool, error) {
			ids, err := st.UserIdentityListSubject(ctx, tenant, subject)
			return len(ids) > 0, err
		}},
		{family: "Credential", holds: func(ctx context.Context, st store.Store, tenant, subject string) (bool, error) {
			// user_credentials holds the password kind only.
			_, err := st.UserCredentialGet(ctx, tenant, subject, store.CredentialKindPassword)
			if isNotFound(err) {
				return false, nil
			}
			return err == nil, err
		}},
		{family: "Passkey", holds: func(ctx context.Context, st store.Store, tenant, subject string) (bool, error) {
			// A flagged passkey still counts: it is the person's, and an
			// operator removes it.
			pks, err := st.UserPasskeyList(ctx, tenant, subject)
			return len(pks) > 0, err
		}},
	}
}

// provisionOrRefuse resolves an assertion and makes it a user: it creates the
// user (auto) at the lifecycle defaults, links the identity, refuses a
// disabled user, applies a trusted gate's access_mode and syncs its groups.
// Every refusal is audited as auth_login_failed with its reason.
func (s *Server) provisionOrRefuse(ctx context.Context, g config.AuthGate, a authgate.Assertion, source string) (identityLogin, error) {
	out, err := s.provision(ctx, g, a, source)
	if err != nil && (errors.Is(err, errIdentityRefused) || errors.Is(err, errUserDisabled)) {
		s.recordAuthEvent(audit.Event{Action: "auth_login_failed", AuthGate: g.Name, AuthReason: err.Error(),
			AuthLandedBy: out.LandedBy, TargetTenant: out.TenantID, TargetSubject: out.Subject, SourceAddr: source})
	}
	return out, err
}

// resolveOrRedeem is resolveAssertion for a sign-in, which may also use an
// invitation (RFC IV): one is looked for only where the gate would otherwise
// make a new user, refuse an unknown one or an unlinked account, or on a gate
// with several tenants fall back to its last rule. A redeemed one links the
// identity, so the sign-in goes on as for a linked identity.
func (s *Server) resolveOrRedeem(ctx context.Context, g config.AuthGate, a authgate.Assertion, source string) (landing, error) {
	l, err := s.resolveAssertion(ctx, g, a)
	invitable := l.action == actionCreate || l.by == landedByOtherwise ||
		errors.Is(err, errUnknownUser) || errors.Is(err, errAccountUnlinked) || errors.Is(err, errNoTenant)
	if g.Identity == nil || !g.Identity.Invitations || !invitable {
		return l, err
	}
	invited, ok, rerr := s.redeemInvitation(ctx, g, a, source)
	if rerr != nil {
		return landing{}, rerr
	}
	if ok {
		l := landing{Target: invited, action: actionLogin, m: g.Identity}
		if g.Identity.SeveralTenants() {
			l.m, l.by = g.Identity.ForLinked(invited.TenantID), landedByInvitation
		}
		return l, nil
	}
	// Resolved again: the same person's other sign-in may have used the
	// invitation meanwhile, and this one is then linked.
	return s.resolveAssertion(ctx, g, a)
}

func (s *Server) provision(ctx context.Context, g config.AuthGate, a authgate.Assertion, source string) (identityLogin, error) {
	if s.store == nil {
		return identityLogin{}, errSessionsUnavailable
	}
	l, err := s.resolveOrRedeem(ctx, g, a, source)
	tgt, action, m := l.Target, l.action, l.m
	out := identityLogin{TenantID: tgt.TenantID, Subject: tgt.Subject, LandedBy: l.by}
	if err != nil {
		return out, err
	}
	ext, _ := identity.ExternalSubject(a)
	now := time.Now().UTC()
	if action == actionCreate {
		mode := m.NewUser.AccessMode
		if m.Trusted && store.ValidUserAccessMode(a.AccessMode) {
			mode = a.AccessMode
		}
		// The budget goes in before the user, so a user the gate made never
		// runs uncapped: if this write fails nothing is created and the
		// assertion is retried, while a failure after it leaves only a row
		// for a subject not made yet, which the retry keeps.
		if err := s.writeNewUserBudget(ctx, "gate:"+g.Name, tgt.TenantID, tgt.Subject, m.NewUser.Budget, now); err != nil {
			return out, err
		}
		row := store.UserRow{TenantID: tgt.TenantID, Subject: tgt.Subject, DisplayName: identity.DisplayName(a),
			AccessMode: mode, Status: m.NewUser.Status, CreatedAt: now, CreatedBy: "gate:" + g.Name}
		err := s.store.UserCreate(ctx, row)
		var conflict *store.ErrConflict
		switch {
		case err == nil:
			out.Created = true
		case errors.As(err, &conflict):
			// A concurrent first login made it: link to it like a known user.
		default:
			return out, err
		}
	}
	user, err := s.store.UserGet(ctx, tgt.TenantID, tgt.Subject)
	if err != nil {
		if isNotFound(err) {
			return out, refused("the user is gone")
		}
		return out, err
	}
	if user.Status == "disabled" {
		return out, fmt.Errorf("%w: %s", errUserDisabled, "the user is disabled")
	}
	if action != actionLogin {
		err := s.store.UserIdentityCreate(ctx, store.UserIdentityRow{TenantID: tgt.TenantID, Subject: tgt.Subject,
			Gate: g.Name, Issuer: a.Issuer, ExternalSubject: ext, Email: a.Email, EmailVerified: a.EmailVerified, CreatedAt: now, LandedBy: l.linkedBy})
		var conflict *store.ErrConflict
		if errors.As(err, &conflict) {
			// Either a concurrent first login linked the same identity, or the
			// subject already has a DIFFERENT identity at this gate. Only the
			// first may continue.
			row, gerr := s.store.UserIdentityGet(ctx, g.Name, a.Issuer, ext)
			if gerr != nil || row.TenantID != tgt.TenantID || row.Subject != tgt.Subject {
				return out, refused("the user is linked to another identity at this gate")
			}
		} else if errors.Is(err, store.ErrIdentityUnlinked) {
			// Unlinked since resolveAssertion looked.
			return out, errAccountUnlinked
		} else if err != nil {
			return out, err
		}
	}
	switch action {
	case actionLinkLegacy:
		s.recordAuthEvent(audit.Event{Action: "auth_identity_linked", AuthGate: g.Name, TargetTenant: tgt.TenantID,
			TargetSubject: tgt.Subject, AuthReason: "legacy subject"})
	case actionLinkSameSubject:
		s.recordAuthEvent(audit.Event{Action: "auth_identity_linked", AuthGate: g.Name, TargetTenant: tgt.TenantID,
			TargetSubject: tgt.Subject, AuthReason: "same subject"})
	case actionAdopt:
		s.recordAuthEvent(audit.Event{Action: "auth_identity_linked", AuthGate: g.Name, TargetTenant: tgt.TenantID,
			TargetSubject: tgt.Subject, AuthReason: fmt.Sprintf("the user's link at gate %q", l.adoptedFrom)})
	}
	if out.Created {
		s.joinFloorGroups(ctx, g, tgt, m.NewUser.Groups)
		s.ProvisionTenantDoc(ctx, tgt.TenantID)
		s.recordAuthEvent(audit.Event{Action: "auth_provisioned", AuthGate: g.Name, TargetTenant: tgt.TenantID,
			TargetSubject: tgt.Subject, AuthTargetAccessMode: user.AccessMode, AuthReason: "status " + user.Status, AuthLandedBy: l.by})
	} else if m.Trusted && store.ValidUserAccessMode(a.AccessMode) && a.AccessMode != user.AccessMode {
		if err := s.syncAccessMode(ctx, g, user, a.AccessMode); err != nil {
			return out, err
		}
	}
	if m.SyncGroups {
		if _, _, err := s.syncGroups(ctx, g, tgt.TenantID, tgt.Subject, identity.AssertedGroups(m, a)); err != nil {
			// The login does not go ahead on a half-known membership: a
			// failed removal could leave access the provider took away.
			return out, err
		}
	}
	// The address is replaced with what the gate asserts at this login, so
	// one the provider dropped or no longer verifies stops being asserted
	// (the OIDC email claim, a commit's author). A failure stops the login:
	// going on would keep asserting the old address.
	// A link a claim rule owns is recorded as its own now, whatever made it: a
	// rule may be newer than the link.
	if err := s.store.UserIdentityRecordLogin(ctx, g.Name, a.Issuer, ext, a.Email, a.EmailVerified, landedBy(g.Identity, a, ""), now); err != nil {
		return out, fmt.Errorf("recording the login: %w", err)
	}
	out.Pending = user.Status == store.UserStatusPending
	return out, nil
}

// syncAccessMode writes the access mode a trusted gate asserts for the user.
func (s *Server) syncAccessMode(ctx context.Context, g config.AuthGate, u store.UserRow, mode string) error {
	if err := s.store.UserUpdate(ctx, u.TenantID, u.Subject, store.UserPatch{AccessMode: &mode}); err != nil {
		return err
	}
	s.recordAuthEvent(audit.Event{Action: "auth_access_mode_synced", AuthGate: g.Name, TargetTenant: u.TenantID,
		TargetSubject: u.Subject, AuthTargetAccessMode: mode})
	return nil
}

// joinFloorGroups adds a provisioned user to those of its new_user groups
// that exist in the tenant (as the password gate does). A group that does
// not exist is not created: a floor group is the operator's, with the
// bindings they chose.
func (s *Server) joinFloorGroups(ctx context.Context, g config.AuthGate, tgt identity.Target, groups []string) {
	added := false
	for _, n := range groups {
		err := s.store.GroupMemberAdd(ctx, store.GroupMemberRow{TenantID: tgt.TenantID, GroupName: n,
			MemberKind: store.GroupMemberUser, MemberID: tgt.Subject, AddedBy: "gate:" + g.Name})
		var conflict *store.ErrConflict
		switch {
		case err == nil:
			added = true
		case isNotFound(err), errors.As(err, &conflict):
		default:
			slog.Warn("auth gate: adding a provisioned user to a floor group failed", "group", n, "err", err)
		}
	}
	if added {
		s.aclChanged(ctx, tgt.TenantID, "group_member_added", "gate:"+g.Name)
	}
}

// syncGroups reconciles the user's memberships in the gate's own groups with
// what the gate asserts (§3.7b, D6): adds AND removes, never touching a local
// group or another gate's. Audited as auth_groups_synced, and the tenant's
// cached ACL sets are refreshed when anything changed.
func (s *Server) syncGroups(ctx context.Context, g config.AuthGate, tenant, subject string, asserted []string) (added, removed []string, err error) {
	m := g.Identity
	if m == nil || !m.SyncGroups || !m.Trusted {
		return nil, nil, nil
	}
	all, err := s.store.GroupList(ctx, tenant)
	if err != nil {
		return nil, nil, err
	}
	added, removed, _, err = s.syncGroupsWith(ctx, g, tenant, subject, asserted, all, "")
	return added, removed, err
}

// syncGroupsWith is syncGroups over a group listing the caller read (one
// listing for many subjects); created reports that it made a group, so the
// caller's listing is stale. held says why the gate may give the user nothing
// (their account was unlinked from it), or is "" when it may: the removals are
// then made as for any user, and the joins are held and audited.
func (s *Server) syncGroupsWith(ctx context.Context, g config.AuthGate, tenant, subject string, asserted []string,
	all []store.GroupRow, held string) (added, removed []string, created bool, err error) {
	m := g.Identity
	if m == nil || !m.SyncGroups || !m.Trusted {
		return nil, nil, false, nil
	}
	current, err := s.store.GroupsOfSubject(ctx, tenant, subject)
	if err != nil {
		return nil, nil, false, err
	}
	plan := identity.SyncPlan(g.Name, tenant, m, asserted, identityGroups(all), current)
	if held != "" {
		// Every join, one of a group whose lists only deny included: the
		// lists do not say all that a group's name opens (an exemption, a
		// declared measure, a part of a shared surface, an app that reads
		// the groups claim), and the last two cannot be looked up.
		if len(plan.Add) > 0 {
			s.recordAuthEvent(audit.Event{Action: "auth_gate_sync_refused", AuthGate: g.Name, TargetTenant: tenant, TargetSubject: subject,
				AuthReason: held + "; not added to " + someNames(plan.Add)})
		}
		plan.Create, plan.Add = nil, nil
	}
	// A name refused here or below must be refused by scimMayJoin too.
	plan, err = s.aclDropExemptGroupClaims(ctx, g.Name, tenant, subject, plan)
	if err != nil {
		return nil, nil, false, err
	}
	changed := false
	defer func() {
		if changed {
			s.aclChanged(ctx, tenant, "auth_groups_synced", subject)
			s.recordAuthEvent(audit.Event{Action: "auth_groups_synced", AuthGate: g.Name, TargetTenant: tenant,
				TargetSubject: subject, AuthGroupsAdded: added, AuthGroupsRemoved: removed})
		}
	}()
	made := map[string]bool{}
	managed := s.managerGroupsOf(nil)
	for _, c := range plan.Create {
		if managed[c.Name] {
			// RFC HT D5: a group the provider made would carry an
			// external_id, which a manager group may not; its members are
			// then not added below either (groupStillGates). scimMayJoin
			// refuses the same names.
			slog.WarnContext(ctx, "auth: a group sync did not create a group named like a manager group", "gate", g.Name, "tenant", tenant, "group", c.Name)
			continue
		}
		row := store.GroupRow{TenantID: c.TenantID, Name: c.Name, ExternalID: c.ExternalID, Description: c.Description, CreatedBy: c.CreatedBy}
		ok, err := s.store.GroupCreate(ctx, row)
		if err != nil {
			return added, removed, len(made) > 0, err
		}
		if ok {
			changed = true
			made[row.Name] = true
		}
	}
	// Removals first: a failure part-way leaves the user with less than the
	// provider says, never more. No operator stands behind a removal and the
	// user may sway the provider, so a membership whose group carries only
	// deny lists, one of them locked, is kept as the removal policy keeps it
	// (unattendedLocks).
	var locks *unattendedLocks
	if len(plan.Remove) > 0 {
		if locks, err = s.unattendedLocks(ctx, tenant, subject); err != nil {
			return added, removed, len(made) > 0, fmt.Errorf("access control: %w", err)
		}
	}
	for _, name := range plan.Remove {
		lists, err := s.aclGroupLists(ctx, tenant, name)
		if err != nil {
			return added, removed, len(made) > 0, err
		}
		if list, ok := locks.keeps(ctx, lists); ok {
			s.recordLockKept(ctx, tenant, subject, "gate:"+g.Name, "membership of group "+name, list)
			continue
		}
		ok, err := s.store.GroupMemberRemove(ctx, tenant, name, store.GroupMemberUser, subject)
		if err != nil {
			return added, removed, len(made) > 0, err
		}
		if ok {
			changed = true
			removed = append(removed, name)
		}
	}
	for _, name := range plan.Add {
		if !made[name] && !s.groupStillGates(ctx, g.Name, tenant, name) {
			continue
		}
		// RFC HT D3: joining a group an exemption names lifts that list.
		// No operator stands behind the sync, so a locked list keeps the
		// user out, as the same lock keeps a membership in on removal.
		lists, err := s.aclGroupExemptionLists(ctx, tenant, name)
		if err != nil {
			return added, removed, len(made) > 0, err
		}
		if len(lists) > 0 {
			if locks == nil {
				if locks, err = s.unattendedLocks(ctx, tenant, subject); err != nil {
					return added, removed, len(made) > 0, fmt.Errorf("access control: %w", err)
				}
			}
			if list, ok := locks.keepsOut(ctx, lists); ok {
				s.recordJoinKeptOut(ctx, tenant, subject, "gate:"+g.Name, name, list)
				continue
			}
		}
		err = s.store.GroupMemberAdd(ctx, store.GroupMemberRow{TenantID: tenant, GroupName: name,
			MemberKind: store.GroupMemberUser, MemberID: subject, AddedBy: "gate:" + g.Name})
		var conflict *store.ErrConflict
		switch {
		case err == nil:
			changed = true
			added = append(added, name)
		case errors.As(err, &conflict):
		default:
			return added, removed, len(made) > 0, err
		}
	}
	return added, removed, len(made) > 0, nil
}

// identityGroups is the tenant's groups as a sync plan reads them.
func identityGroups(all []store.GroupRow) []identity.Group {
	groups := make([]identity.Group, len(all))
	for i, r := range all {
		groups[i] = identity.Group{TenantID: r.TenantID, Name: r.Name, ExternalID: r.ExternalID, Description: r.Description, CreatedBy: r.CreatedBy}
	}
	return groups
}

// groupStillGates re-reads a group the plan adds to: the plan was made from a
// listing, and a group whose external_id changed meanwhile is no longer this
// gate's to fill.
func (s *Server) groupStillGates(ctx context.Context, gate, tenant, name string) bool {
	row, err := s.store.GroupGet(ctx, tenant, name)
	if err != nil {
		return false
	}
	return len(row.ExternalID) > len(gate) && row.ExternalID[:len(gate)+1] == gate+":"
}

// credKindIdentity binds a session to the user_identities row it signed in
// through and to the user row that identity names (RFC FA §3.3 step 4). The
// binding MAC covers the identity's issuer, external subject and creation
// time, and the user row's creation time, so unlinking the identity (or
// linking a different provider account in its place), deleting the user
// (or deleting and re-creating one of the same subject) ends the session on
// its next request. Status is read live: disabled ends it, pending makes it
// answer no to everything.
const credKindIdentity = "identity"

// identityBindingHash is what an identity session's MAC covers.
func identityBindingHash(id store.UserIdentityRow, u store.UserRow) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("identity\x00%s\x00%s\x00%s\x00%d\x00%d",
		id.Gate, id.Issuer, id.ExternalSubject, id.CreatedAt.UnixNano(), u.CreatedAt.UnixNano())))
	return hex.EncodeToString(sum[:])
}

// sessionIdentityRow is the subject's identity at the gate, as stored.
func (s *Server) sessionIdentityRow(ctx context.Context, tenant, subject, gate string) (store.UserIdentityRow, error) {
	ids, err := s.store.UserIdentityListSubject(ctx, tenant, subject)
	if err != nil {
		return store.UserIdentityRow{}, err
	}
	for _, id := range ids {
		if id.Gate == gate {
			return id, nil
		}
	}
	return store.UserIdentityRow{}, &store.ErrNotFound{Kind: "user_identity", ID: subject}
}

// identitySessionBinding is an identity-gate session's binding.
func (s *Server) identitySessionBinding(ctx context.Context, ident sessionIdentity) (kind, ref, credHash string, err error) {
	id, err := s.sessionIdentityRow(ctx, ident.TenantID, ident.Subject, ident.Gate)
	if err != nil {
		return "", "", "", err
	}
	u, err := s.store.UserGet(ctx, ident.TenantID, ident.Subject)
	if err != nil {
		return "", "", "", err
	}
	if u.Status == "disabled" {
		return "", "", "", errUserDisabled
	}
	return credKindIdentity, "", identityBindingHash(id, u), nil
}

// identitySessionPrincipal re-resolves an identity-gate session: the gate is
// still configured with an identity map, the identity and the user are the
// ones the session was made from, and the user is not disabled. A pending
// user's principal holds no scope and an empty ACL set, so every access
// question is NoMatch; the middleware then admits it to GET /v1/_me alone.
func (s *Server) identitySessionPrincipal(ctx context.Context, row store.UISessionRow, bound func(string) bool, pending *bool) (auth.Principal, bool, bool) {
	if _, ok := s.identityGate(row.Gate); !ok {
		return auth.Principal{}, false, true
	}
	id, err := s.sessionIdentityRow(ctx, row.TenantID, row.Subject, row.Gate)
	if err != nil {
		return auth.Principal{}, false, isNotFound(err)
	}
	u, err := s.store.UserGet(ctx, row.TenantID, row.Subject)
	if err != nil {
		return auth.Principal{}, false, isNotFound(err)
	}
	if !bound(identityBindingHash(id, u)) {
		return auth.Principal{}, false, true
	}
	switch u.Status {
	case "active":
		return s.userSessionPrincipal(ctx, u)
	case store.UserStatusPending:
		return pendingSessionPrincipal(u, pending)
	}
	return auth.Principal{}, false, true
}

// pendingSessionPrincipal is the session principal of a user awaiting
// approval, for every gate that signs one in (identity and password): no
// scope and an empty ACL set, so every access question is NoMatch, and
// *pending set so the middleware admits it to GET /v1/_me alone.
func pendingSessionPrincipal(u store.UserRow, pending *bool) (auth.Principal, bool, bool) {
	eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: u.TenantID, ID: u.Subject}, Now: time.Now()})
	if err != nil {
		return auth.Principal{}, false, false
	}
	*pending = true
	return auth.Principal{TenantID: u.TenantID, Subject: u.Subject, Scopes: []string{}, Effective: eff}, true, true
}

// writeNewUserBudget writes a new_user budget (an identity map's, or the
// deployment floor's auth.lifecycle.new_user.budget for a user the password
// gate or an operator makes) as the user's token limit (RFC AW, scope user),
// recorded as written by `by`, unless a limit is already there: an
// operator may set one for a subject before its first sign-in, and that word
// stands. The insert-if-absent is the store primitive snapshot restore uses
// for the same reason. The row reaches this replica's limits cache at once;
// other replicas pick it up on their next limits reload (within a
// minute), as with PUT /v1/_limits.
func (s *Server) writeNewUserBudget(ctx context.Context, by, tenant, subject string, b *config.AuthBudgetConfig, now time.Time) error {
	if b == nil {
		return nil
	}
	row := store.TokenLimitRow{TenantID: tenant, Scope: "user", ScopeID: subject, SoftLimit: b.SoftLimit, HardLimit: b.HardLimit,
		UpdatedAt: now, UpdatedBy: by}
	inserted, err := s.store.SnapshotRestoreTokenLimit(ctx, row)
	if err != nil {
		return fmt.Errorf("writing the new user's budget: %w", err)
	}
	if inserted {
		s.limits.PutLimit(row)
	}
	return nil
}

// loadUserLimit puts the budget stored for (tenant, subject) into this
// replica's limits cache, so a new user's limit is enforced here at once;
// the others pick it up on their next limits reload. It reads
// the row back rather than caching what was asked for: an insert-if-absent
// that met a limit already there kept that one. A read fault is logged; the
// next reload fills the cache.
func (s *Server) loadUserLimit(ctx context.Context, tenant, subject string) {
	row, err := s.store.TokenLimitGet(ctx, tenant, "user", subject)
	if err != nil {
		if !isNotFound(err) {
			slog.Error("limits: reading a new user's budget failed", "tenant", tenant, "subject", subject, "err", err)
		}
		return
	}
	s.limits.PutLimit(row)
}

// floorNewUserBudget is the deployment floor's new_user budget
// (auth.lifecycle.new_user.budget), nil when none is set.
func (s *Server) floorNewUserBudget() *config.AuthBudgetConfig {
	return s.cfg().ResolvedAuth.NewUserFloor().Budget
}
