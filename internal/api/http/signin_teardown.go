package http

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// subjectCredentials names the kinds of sign-in a person can hold besides the
// credential itself. Every place that ends a person's access — disable,
// erasure, delete, a password reset or change — names its teardownEvent to
// endSubjectCredentials, and teardownKinds decides which kinds that event
// ends, so a new kind of sign-in is placed against every event in one place
// rather than in each caller (the drift that once left app sign-ins live after
// a reset). TestSignInTeardown_EveryCallerGoesThroughTheHelper holds every
// caller to it.
type subjectCredentials uint8

const (
	// credAppSignIns: app sign-ins (refresh-token families) and the access
	// tokens issued through them.
	credAppSignIns subjectCredentials = 1 << iota
	// credDelegatedTokens: the person's delegated member tokens — hand
	// minted, gate issued and device-login tokens alike (the member-scope
	// rows retireDelegatedUserTokens retires).
	credDelegatedTokens
	// credPersonalWorkerTokens: the personal worker token an operator
	// minted for the person's machine (RFC GW P13). A kind of its own: the
	// person cannot mint it again, so only the events that end the person's
	// account end it.
	credPersonalWorkerTokens
	// credWebSessions: every Web UI session. An approved device code that
	// has not been redeemed is bound to the approving session, so it ends
	// with it.
	credWebSessions

	credAll = credAppSignIns | credDelegatedTokens | credPersonalWorkerTokens | credWebSessions
)

// teardownEvent is why a person's sign-ins end. Each caller of
// endSubjectCredentials names one; teardownKinds is the one table of what each
// ends.
type teardownEvent string

const (
	// teardownDisable: the user is disabled — by an operator, a gate's or a
	// provisioner's removal, or the removal policy.
	teardownDisable teardownEvent = "disable"
	// teardownDelete: an operator deletes the user.
	teardownDelete teardownEvent = "delete"
	// teardownErasure: the subject is erased. Its Web UI sessions go with
	// the account's rows (UserErase), so they are not ended here.
	teardownErasure teardownEvent = "erasure"
	// teardownCredentialRemoval: an operator removes the person's sign-in
	// credentials, because they may be lost or known to someone else.
	teardownCredentialRemoval teardownEvent = "credential_removal"
	// teardownPasswordReset and teardownPasswordChange: the person sets a
	// new password, through a reset link or signed in.
	teardownPasswordReset  teardownEvent = "password_reset"
	teardownPasswordChange teardownEvent = "password_change"
	// teardownFactorRemoval: the person removes a second factor (a passkey,
	// an authenticator app). Web UI sessions are left to their binding: one
	// made with a removed passkey ends on its next request, and the browser
	// that removed the factor stays signed in.
	teardownFactorRemoval teardownEvent = "factor_removal"
	// teardownReEnable: a user leaves the disabled state. An app sign-in
	// live now raced the disable and must not be revived.
	teardownReEnable teardownEvent = "re_enable"
)

// teardownKinds is the table: the kinds of sign-in each event ends. A
// person's own credential change keeps their personal worker token (review
// 2026-11-29 A-3, ruling R7); the events that end the account, and an
// operator's credential removal, end it. An event missing here ends
// everything rather than nothing.
func teardownKinds(ev teardownEvent) subjectCredentials {
	switch ev {
	case teardownDisable, teardownDelete, teardownCredentialRemoval:
		return credAll
	case teardownErasure:
		return credAppSignIns | credDelegatedTokens | credPersonalWorkerTokens
	case teardownPasswordReset, teardownPasswordChange:
		return credAppSignIns | credDelegatedTokens | credWebSessions
	case teardownFactorRemoval:
		return credAppSignIns | credDelegatedTokens
	case teardownReEnable:
		return credAppSignIns
	}
	return credAll
}

// endSubjectCredentials ends the kinds of sign-in ev ends for (tenant,
// subject) and returns the tokens it retired (each recorded in the token
// audit trail).
func (s *Server) endSubjectCredentials(ctx context.Context, tenant, subject string, ev teardownEvent) ([]store.OperatorTokenDefRow, error) {
	return s.endSubjectCredentialsOf(ctx, tenant, subject, ev, credAll)
}

// endSubjectCredentialsOf is endSubjectCredentials held to the kinds in only:
// an erasure ends its app sign-ins and its tokens at two different steps.
//
// App sign-ins go before the other tokens: endSubjectAppSignIns says why.
// Each kind is ended whatever the one before answered, so a fault in one
// leaves no other way in working; the errors are reported together, each
// wrapped with the kind it came from.
func (s *Server) endSubjectCredentialsOf(ctx context.Context, tenant, subject string, ev teardownEvent, only subjectCredentials) ([]store.OperatorTokenDefRow, error) {
	set := teardownKinds(ev) & only
	members, personal := set&credDelegatedTokens != 0, set&credPersonalWorkerTokens != 0
	var errs []error
	if set&credAppSignIns != 0 {
		if err := s.endSubjectAppSignIns(ctx, tenant, subject); err != nil {
			errs = append(errs, fmt.Errorf("%w: %w", errEndAppSignIns, err))
		}
	}
	var retired []store.OperatorTokenDefRow
	if members || personal {
		var err error
		retired, err = s.retireDelegatedUserTokens(ctx, tenant, subject, members, personal)
		for _, row := range retired {
			s.recordTokenAudit(ctx, "retire", row)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%w: %w", errRetireTokens, err))
		}
	}
	if set&credWebSessions != 0 {
		if _, err := s.store.UISessionRevokeSubject(ctx, tenant, subject, time.Now().UTC()); err != nil {
			errs = append(errs, fmt.Errorf("%w: %w", errEndSessions, err))
		}
		// A second pass once the sessions are gone: a code exchange or a
		// device redemption that checked its approving session before the
		// revoke may have written its family or token after the first
		// pass. Anything it writes after this pass meets a dead session on
		// its own re-check (oauthCodeGrant, issueDeviceToken) and ends
		// itself; anything before, this pass ends.
		if set&credAppSignIns != 0 {
			if err := s.endSubjectAppSignIns(ctx, tenant, subject); err != nil {
				errs = append(errs, fmt.Errorf("%w: %w", errEndAppSignIns, err))
			}
		}
		if members || personal {
			again, err := s.retireDelegatedUserTokens(ctx, tenant, subject, members, personal)
			for _, row := range again {
				s.recordTokenAudit(ctx, "retire", row)
			}
			retired = append(retired, again...)
			if err != nil {
				errs = append(errs, fmt.Errorf("%w: %w", errRetireTokens, err))
			}
		}
	}
	// A person admitted to other tenants as a guest (RFC IP) loses those with
	// the account, whichever path ended it.
	if endsAccount(ev) {
		if err := s.endGuestsOf(ctx, tenant, subject); err != nil {
			errs = append(errs, fmt.Errorf("end guest memberships: %w", err))
		}
	} else if set&credAppSignIns != 0 {
		// A credential that is reset or removed also signed the person in to
		// those tenants. After the sessions, so no code made from one is
		// exchanged later.
		if err := s.endGuestAppSignIns(ctx, tenant, subject); err != nil {
			errs = append(errs, fmt.Errorf("%w: %w", errEndAppSignIns, err))
		}
	}
	return retired, errors.Join(errs...)
}

// endsAccount reports whether ev ends the person's account, not only some of
// its sign-ins.
func endsAccount(ev teardownEvent) bool {
	return ev == teardownDisable || ev == teardownDelete || ev == teardownErasure
}

var (
	// errEndAppSignIns, errRetireTokens and errEndSessions let a caller that
	// reports each kind under its own code (the operator PATCH) tell the
	// faults apart.
	errEndAppSignIns = errors.New("end app sign-ins")
	errRetireTokens  = errors.New("retire tokens")
	errEndSessions   = errors.New("end sessions")
)
