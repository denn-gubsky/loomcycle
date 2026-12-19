package store

import (
	"context"
	"errors"
	"strings"
	"time"
)

// RFC IP: guest membership — a user of one tenant (the home user) admitted to
// work in another. The guest is an ordinary users row in the admitting tenant;
// the membership says whose it is and how long it stands.

// GuestSubjectPrefix starts every guest's subject.
const GuestSubjectPrefix = "guest:"

// GuestSubject is the subject a home user has as a guest of any tenant. A
// tenant id holds no colon, so it parses one way.
func GuestSubject(homeTenant, homeSubject string) string {
	return GuestSubjectPrefix + homeTenant + ":" + homeSubject
}

// IsGuestSubject reports whether subject is shaped like a guest's. Only a
// membership row says it is one.
func IsGuestSubject(subject string) bool { return strings.HasPrefix(subject, GuestSubjectPrefix) }

// GuestRow is one membership with what its two users rows say now.
type GuestRow struct {
	// TenantID and Subject are the guest's user in the admitting tenant.
	TenantID string
	Subject  string
	// HomeTenant and HomeSubject are who the guest is.
	HomeTenant  string
	HomeSubject string
	// ExpiresAt is when the membership ends by itself; zero = never.
	ExpiresAt time.Time
	// Note is the admitting operator's free line.
	Note      string
	CreatedAt time.Time
	CreatedBy string
	// EndedAt is when the membership was ended; zero while it was not.
	EndedAt   time.Time
	EndReason string

	// Read from the guest's users row ("" when it is gone).
	DisplayName string
	AccessMode  string
	Status      string
	// HomeActive: the home user is active, and the same account as when the
	// guest was admitted.
	HomeActive bool
}

// Live reports whether the membership stands at now: not ended, not expired,
// and both the guest's own user and the home user still active.
func (g GuestRow) Live(now time.Time) bool {
	return g.EndedAt.IsZero() && !g.Expired(now) && g.Status == "active" && g.HomeActive
}

// Expired reports whether the membership's expiry has passed at now.
func (g GuestRow) Expired(now time.Time) bool {
	return !g.ExpiresAt.IsZero() && !now.Before(g.ExpiresAt)
}

// GuestAdmission is what GuestAdmit writes.
type GuestAdmission struct {
	TenantID    string
	HomeTenant  string
	HomeSubject string
	AccessMode  string
	ExpiresAt   time.Time
	Note        string
	At          time.Time
	By          string
	// AddGroups and RemoveGroups change the guest's direct groups. A person
	// admitted again may still be in the groups of the earlier membership.
	AddGroups    []string
	RemoveGroups []string
	// Budget, when set, is the guest's token limit unless it has one.
	Budget *TokenLimitRow
}

// GuestPatch changes a membership; a nil field is left as it is.
type GuestPatch struct {
	// ExpiresAt points at the zero time to remove the expiry.
	ExpiresAt    *time.Time
	Note         *string
	AddGroups    []string
	RemoveGroups []string
	At           time.Time
	By           string
}

// ErrGuestHome: the home user cannot be a guest's home — no such user, not
// active, erased, or itself a guest.
var ErrGuestHome = errors.New("store: no active home user to admit as a guest")

// GuestStore persists guest memberships (RFC IP).
type GuestStore interface {
	// GuestAdmit makes the home user a guest of a.TenantID, in one
	// transaction: the membership, the guest's users row (made, or an ended
	// guest's made active again with its display name refreshed from home)
	// and its groups. ErrGuestHome when the home user cannot be one;
	// *ErrConflict{Kind:"guest"} when the person has a membership there that
	// was not ended (expired ones included: end them first);
	// *ErrConflict{Kind:"user"} when a user that is no guest, or an erased
	// one, holds the subject; *ErrNotFound{Kind:"group"} for a group that
	// does not exist.
	GuestAdmit(ctx context.Context, a GuestAdmission) (GuestRow, error)
	// GuestUpdate changes a membership that was not ended, and returns it.
	// *ErrNotFound{Kind:"guest"} otherwise.
	GuestUpdate(ctx context.Context, tenantID, subject string, p GuestPatch) (GuestRow, error)
	// GuestEnd ends the membership and disables the guest's users row in one
	// transaction, and reports whether it was this call that ended it. The
	// users row is disabled even when the membership had ended before.
	GuestEnd(ctx context.Context, tenantID, subject, reason string, at time.Time) (bool, error)
	// GuestGet returns one membership, ended or not.
	// *ErrNotFound{Kind:"guest"} when the subject is no guest.
	GuestGet(ctx context.Context, tenantID, subject string) (GuestRow, error)
	// GuestList returns the tenant's memberships that were not ended, by
	// subject.
	GuestList(ctx context.Context, tenantID string) ([]GuestRow, error)
	// GuestListByHome returns the memberships of one home user that were not
	// ended, in every tenant.
	GuestListByHome(ctx context.Context, homeTenant, homeSubject string) ([]GuestRow, error)
	// GuestListDue returns up to limit memberships that were not ended but do
	// not stand at now: expired, or with the guest's or the home user no
	// longer active.
	GuestListDue(ctx context.Context, now time.Time, limit int) ([]GuestRow, error)
}
