package store

import (
	"context"
	"fmt"
	"time"
)

// WorkspaceExposureMember is one member entry of a FluidUI surface (RFC IH
// §6.1, D1): a user or a group of the surface's own tenant, and the role it
// holds there. The surface's owner (its exposure's user) is never an entry.
// Who may open the page is decided on every request from the exposure, its
// workspace and these entries, read in the caller's tenant.
type WorkspaceExposureMember struct {
	TenantID   string
	ExposureID string
	// Kind is WorkspaceMemberUser, WorkspaceMemberGroup or
	// WorkspaceMemberRun; MemberID the user's subject, the group's name or
	// the run's id.
	Kind     string
	MemberID string
	// Role is WorkspaceRoleViewer or WorkspaceRoleParticipant.
	Role string
	// GrantedByKind is who wrote the entry: "run" (the owning agent's run,
	// GrantedBy its run id) or "person" (the owner over HTTP, GrantedBy
	// their subject).
	GrantedByKind string
	GrantedBy     string
	CreatedAt     time.Time
	// ExpiresAt ends the entry; nil keeps it while the surface lives. An
	// entry past it grants nothing, whether or not the sweep has removed it.
	ExpiresAt *time.Time
}

// Active reports whether the entry grants its role at now.
func (m WorkspaceExposureMember) Active(now time.Time) bool {
	return m.ExpiresAt == nil || now.Before(*m.ExpiresAt)
}

// The kinds of a member entry, and the roles a surface's people hold (RFC
// IH §6.1). The owner's role is never stored: it is the exposure's user.
const (
	WorkspaceMemberUser  = "user"
	WorkspaceMemberGroup = "group"
	// WorkspaceMemberRun is a live run the owning agent added as an agent
	// member (RFC IH §6.10), MemberID its run id: it acts through the
	// Surface tool, never opens the page, and ends at the park (D29).
	WorkspaceMemberRun       = "run"
	WorkspaceRoleOwner       = "owner"
	WorkspaceRoleParticipant = "participant"
	WorkspaceRoleViewer      = "viewer"
)

// WorkspaceExposureMemberKey names one entry of a surface.
type WorkspaceExposureMemberKey struct {
	Kind     string
	MemberID string
}

// WorkspaceExposureMemberStore persists a surface's member entries. Every
// call takes the tenant and matches it in the query: another tenant's
// surface has no entries, and none can be written to it.
type WorkspaceExposureMemberStore interface {
	// WorkspaceExposureMemberList returns the tenant's live exposure's
	// entries, expired ones included (the caller decides by Active), by
	// kind and id. Empty for a closed or unknown exposure.
	WorkspaceExposureMemberList(ctx context.Context, tenantID, exposureID string) ([]WorkspaceExposureMember, error)
	// WorkspaceExposureMemberPut writes rows on the tenant's live exposure
	// in one transaction: an entry of the same kind and id is replaced
	// (role, grant and expiry), its created_at kept. With replace, every
	// other entry goes first. It refuses the whole write when the exposure
	// is not live (*ErrNotFound), the entries would number more than max
	// (*ErrExposureMemberLimit), or the surface has feeds and withFeeds is
	// false (*ErrFeedsShared). Its first write marks the exposure's row
	// Shared (and SharedWithFeeds when withFeeds), so a feeds write racing
	// it waits on the row and then sees the mark.
	WorkspaceExposureMemberPut(ctx context.Context, tenantID, exposureID string, rows []WorkspaceExposureMember, replace bool, max int, withFeeds bool) error
	// WorkspaceExposureMemberDelete removes the named entries of the
	// tenant's exposure, every entry when keys is nil, and returns the
	// rows it removed.
	WorkspaceExposureMemberDelete(ctx context.Context, tenantID, exposureID string, keys []WorkspaceExposureMemberKey) ([]WorkspaceExposureMember, error)
	// WorkspaceExposureMembershipsOf returns the tenant's entries that name
	// the user subject or one of groups, on live exposures, for the
	// "shared with me" listing (RFC IH §6.3).
	WorkspaceExposureMembershipsOf(ctx context.Context, tenantID, subject string, groups []string) ([]WorkspaceExposureMember, error)
	// WorkspaceExposureMemberPurgeExpired removes every tenant's entries
	// whose expiry is at or before at, and returns them: the sweep's, so
	// each expiry is audited once.
	WorkspaceExposureMemberPurgeExpired(ctx context.Context, at time.Time) ([]WorkspaceExposureMember, error)
	// WorkspaceExposureExtendViewerLease sets the live exposure's viewers'
	// lease to end at until, unless it already ends later, and returns its
	// end (RFC IH D14): a viewer's page lease keeps the page from going
	// idle but holds no parked run, so it is kept apart from the lease
	// WorkspaceExposureExtendLease writes. *ErrNotFound when the tenant has
	// no live exposure of this id.
	WorkspaceExposureExtendViewerLease(ctx context.Context, tenantID, id string, until time.Time) (time.Time, error)
}

// ErrFeedsShared is a write refused because it would put feeds and members
// on one surface without the share's opt-in (RFC IH D11): members on a
// surface with feeds by a share that did not pass with_feeds, or feeds on a
// shared surface whose share did not. Each side is checked in the other's
// write, on the exposure's own row, so no race slips between them.
type ErrFeedsShared struct{ ID string }

func (e *ErrFeedsShared) Error() string {
	return "surface " + e.ID + " would show its owner's feeds to members who were not shared it with feeds"
}

// ErrExposureMemberLimit is a member write refused because the surface
// would hold more entries than it may.
type ErrExposureMemberLimit struct {
	Max int
}

func (e *ErrExposureMemberLimit) Error() string {
	return fmt.Sprintf("the surface would have more than %d member entries, the most it may", e.Max)
}
