package store

import (
	"context"
	"time"
)

// RFC IV: an invitation for an identity gate. An operator invites a person by
// address before their first sign-in; the sign-in that proves the address
// binds the provider's own id to the invited user, and the address is never
// asked again.

// GateInvitationRow is one invitation. It holds no secret: what redeems it is
// the provider's word that a person holds the address.
type GateInvitationRow struct {
	ID       string
	TenantID string
	Gate     string
	// Issuer is the provider the gate signed people in with when the
	// invitation was made. A gate pointed at another provider since does not
	// carry its invitations over: whoever redeems compares it.
	Issuer string
	// EmailNorm is the address in its normal form (trimmed, lower-cased).
	EmailNorm string
	// Subject is the user of TenantID the person becomes.
	Subject string
	// Note is the inviting operator's free line.
	Note      string
	CreatedBy string
	// IssuedByManager marks one an auth:manage credential made. A write that
	// raises the user's authority ends it (AuthRevokeManagerIssued), as it
	// does a password link.
	IssuedByManager bool
	CreatedAt       time.Time
	ExpiresAt       time.Time
	// UsedAt and UsedSubject (the provider's id) are set by the one sign-in
	// that used it; zero while it was not.
	UsedAt      time.Time
	UsedSubject string
	// EndedAt is when it was ended unused: by an operator, by the sweep once
	// expired, or because the user used another; zero otherwise.
	EndedAt time.Time
}

// Open reports whether the invitation was neither used nor ended. An open one
// may still have expired; it holds its (gate, address) until it is ended.
func (r GateInvitationRow) Open() bool { return r.UsedAt.IsZero() && r.EndedAt.IsZero() }

// BringsBack reports whether redeeming the invitation may link an account that
// was unlinked: only a word given after the unlink is about it, and only an
// operator's undoes an operator's.
func (r GateInvitationRow) BringsBack(u UserIdentityUnlinkRow) bool {
	return u.UnlinkedAt.Before(r.CreatedAt) && (!u.ByOperator || !r.IssuedByManager)
}

// Live reports whether a sign-in at now may use the invitation.
func (r GateInvitationRow) Live(now time.Time) bool { return r.Open() && now.Before(r.ExpiresAt) }

// GateInvitationNew is what GateInvitationCreate writes.
type GateInvitationNew struct {
	Invitation GateInvitationRow
	// User, when set, is the invited user, made in the same transaction, with
	// its Groups and (unless it already has a limit) its Budget. Nil invites
	// a user that exists.
	User   *UserRow
	Groups []string
	Budget *TokenLimitRow
}

// GateInvitationStore persists gate invitations (RFC IV).
type GateInvitationStore interface {
	// GateInvitationCreate inserts an invitation, and its user when asked, in
	// one transaction. *ErrConflict{Kind:"gate_invitation"} when an open
	// invitation holds the (gate, address), in any tenant and expired ones
	// included (end them first); *ErrConflict{Kind:"user"} when the user to
	// make exists; *ErrNotFound{Kind:"user"} when the user to invite does
	// not, is disabled or erased, or has an identity at the gate;
	// *ErrNotFound{Kind:"group"} for a group that does not exist.
	GateInvitationCreate(ctx context.Context, n GateInvitationNew) error
	// GateInvitationGet returns one of the tenant's invitations, whatever its
	// state. *ErrNotFound{Kind:"gate_invitation"} otherwise.
	GateInvitationGet(ctx context.Context, tenantID, id string) (GateInvitationRow, error)
	// GateInvitationOpen returns the one open invitation for (gate, address),
	// expired or not. *ErrNotFound{Kind:"gate_invitation"} when there is none.
	GateInvitationOpen(ctx context.Context, gate, emailNorm string) (GateInvitationRow, error)
	// GateInvitationList returns the tenant's open invitations, newest first;
	// with all, the used and ended ones too.
	GateInvitationList(ctx context.Context, tenantID string, all bool) ([]GateInvitationRow, error)
	// GateInvitationCountLive counts a user's invitations a sign-in at now
	// may use.
	GateInvitationCountLive(ctx context.Context, tenantID, subject string, now time.Time) (int, error)
	// GateInvitationListExpired returns up to limit open invitations that
	// expired at or before now, in every tenant.
	GateInvitationListExpired(ctx context.Context, now time.Time, limit int) ([]GateInvitationRow, error)
	// GateInvitationEnd ends an open invitation and reports whether this call
	// did.
	GateInvitationEnd(ctx context.Context, tenantID, id string, at time.Time) (bool, error)
	// GateInvitationDeleteSpent removes the invitations used or ended before
	// before, in every tenant, and returns how many. An open one stays,
	// however long ago it expired.
	GateInvitationDeleteSpent(ctx context.Context, before time.Time) (int, error)
	// GateInvitationRedeem uses invitation id for the sign-in identity
	// describes, in one transaction: the invitation is marked used by
	// identity.ExternalSubject, the identity row is written, and the user's
	// other open invitations at the gate are ended and returned. redeemed is
	// false, with nothing written, when the invitation is no longer live at
	// identity.CreatedAt or no longer matches the identity's tenant, subject
	// and gate, its user is gone or disabled, or the identity or the user is
	// linked at the gate already. Of two sign-ins at once one redeems.
	// An account that was unlinked comes back only with an invitation made
	// after the unlink, and by an operator when an operator unlinked it; any
	// other is not redeemed.
	GateInvitationRedeem(ctx context.Context, id string, identity UserIdentityRow) (ended []GateInvitationRow, redeemed bool, err error)
}
