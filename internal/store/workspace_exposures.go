package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// WorkspaceExposure is one exposed port of a workspace (RFC GW §5.3, P9 plan
// §3.3): what /v1/workspaces/exposures/{id}/… serves. The row names its
// workspace; who may open it is decided by the workspace's row (its tenant
// and user), read on every request, so an exposure never reaches further
// than its workspace's pin.
type WorkspaceExposure struct {
	// ID is random (24 hex) and names the route. The caller mints it.
	ID          string
	TenantID    string
	UserID      string
	WorkspaceID string
	Port        int
	Title       string
	// Kind is page or panel (RFC GW D24).
	Kind       string
	CreatedAt  time.Time
	LastUsedAt time.Time
	// WorkspaceName and RunID are the workspace's name and its owning run
	// when the page was exposed (RFC HI §4). Kept on the row because a
	// closed row outlives its workspace's (a release deletes that), and a
	// durable workspace changes owner. Empty on a row from before RFC HI.
	WorkspaceName string
	RunID         string
	// IdleTimeoutS is the page's own idle timeout, as its agent asked (RFC
	// HI §3); nil is the operator's workspace.expose.idle_timeout_s.
	IdleTimeoutS *int
	// LeaseExpiresAt is the end of the client's lease (RFC HI §2); nil is
	// no lease.
	LeaseExpiresAt *time.Time
	// ClosedAt is when the page closed, and ClosedReason why (one of the
	// WorkspaceExposureClosed* reasons); nil and "" while it is live. A
	// closed row is kept for a day so a client can learn why its page went
	// (RFC HI D6), and every reader that serves a page treats it as absent.
	ClosedAt     *time.Time
	ClosedReason string
	// FluidTree is the tree of the FluidUI surface the page shows (RFC HM
	// D7): a JSON object {rev, root}, the UI its agent last sent, which the
	// core checks the surface's events against. nil when the page is not a
	// surface. The fluid package reads and writes it; the store keeps it
	// as text.
	FluidTree *string
	// FluidData is the surface's data model (RFC HR §1, D5): a JSON object
	// {rev, values} its nodes bind to by JSON Pointer, with a revision of
	// its own, so a data write never moves the tree. nil is no data. The
	// fluid package reads and writes it; the store keeps it as text and
	// drops it when the page closes (RFC HR, Privacy).
	FluidData *string
	// FluidFeeds is the surface's declared feeds (RFC HR P2): JSON text
	// the core's feed runner reads, each channel feed with its cursor. nil
	// is no feeds. The fluid package reads and writes it; the store keeps
	// it as text and drops it when the page closes.
	FluidFeeds *string
	// FeedLeaseHolder and FeedLeaseExpiresAt are the lease under which one
	// replica runs the surface's feeds (RFC HR P2): "" is no holder, nil no
	// expiry. A lease past its expiry is free for another replica to take.
	FeedLeaseHolder    string
	FeedLeaseExpiresAt *time.Time
	// FluidDesign is the surface's design system and theme (RFC HM
	// Amendment 4): a JSON object {rev, system, overrides, theme, set_by,
	// blend_host, resolved} with a revision of its own, so a design or theme
	// change moves neither the tree nor the data. nil is no design: the page
	// draws its own look. The fluid package reads and writes it; the store
	// keeps it as text.
	FluidDesign *string
	// ViewerLeaseExpiresAt is the end of the latest lease a viewer of a
	// shared surface took (RFC IH D14): it keeps the page from going idle,
	// as LeaseExpiresAt does, but holds no parked run. nil is none.
	ViewerLeaseExpiresAt *time.Time
	// Shared is set by the first member write and cleared when a delete
	// leaves no entry (RFC IH); SharedWithFeeds records that a share opted
	// in to showing the surface's feeds to its members (D11). While Shared
	// and not SharedWithFeeds, WorkspaceExposureSetFeeds stores no feeds
	// (*ErrFeedsShared): each side of the rule is checked on this row.
	Shared, SharedWithFeeds bool
	// Persist is the persistence record of a surface that outlives its run
	// (RFC IH §6.13): JSON text of a WorkspaceSurfacePersist; nil is a
	// surface that closes with its run, as before.
	Persist *string
	// OwnerState is WorkspaceExposureOwnerRun while a run holds the page
	// (every row before P4a), WorkspaceExposureOwnerParked once a
	// persistent surface's run ended and the page was kept; ParkedAt is
	// when it parked, nil while a run holds it.
	OwnerState string
	ParkedAt   *time.Time
	// PresenceEvents is the owning agent's opt-in to be told on the
	// surface's input channel when a member comes or goes (RFC IH §6.8).
	// false, as for every row before, keeps presence to Surface op=state.
	PresenceEvents bool

	// MemberRole is not stored. It is how the caller a read opened the page
	// for reaches it (RFC IH §6.3): "" for the page's own user, else the
	// member's role (WorkspaceRoleViewer or WorkspaceRoleParticipant). Set
	// only by the lifecycle's admission, never by the store.
	MemberRole string
}

// Live reports whether the page has not closed.
func (e WorkspaceExposure) Live() bool { return e.ClosedAt == nil }

// IsMember reports whether the read that returned e opened it for a member
// of the surface rather than its own user.
func (e WorkspaceExposure) IsMember() bool { return e.MemberRole != "" }

// IsPersistent reports whether the page is a surface that outlives its run.
func (e WorkspaceExposure) IsPersistent() bool { return e.Persist != nil }

// Parked reports whether the page is a persistent surface no run holds:
// served as last drawn, written by no agent.
func (e WorkspaceExposure) Parked() bool { return e.OwnerState == WorkspaceExposureOwnerParked }

// The owner states of an exposure (RFC IH §6.13.2).
const (
	WorkspaceExposureOwnerRun    = "run"
	WorkspaceExposureOwnerParked = "parked"
)

// The on_event modes of a persistent surface (RFC IH §6.13.4).
const (
	SurfaceOnEventQueue = "queue"
	SurfaceOnEventStart = "start"
)

// WorkspaceSurfacePersist is a persistent surface's record (RFC IH
// §6.13.1), as WorkspaceExposure.Persist holds it.
type WorkspaceSurfacePersist struct {
	// Agent is the name of the agent whose run made it persistent: only a
	// later run of that agent and the same user adopts it (D25).
	Agent string `json:"agent"`
	// OnEvent is SurfaceOnEventQueue or SurfaceOnEventStart.
	OnEvent     string    `json:"on_event"`
	PersistedAt time.Time `json:"persisted_at"`
	// PersistedBy is who made it persistent: "run <run id>".
	PersistedBy string `json:"persisted_by"`
	// Cursors are where the run that held it had read each listened
	// channel of the surface to, recorded at its park, by the channel's
	// name: an adopting run goes on from there, so it receives what was
	// queued while parked and nothing its predecessor already took.
	Cursors map[string]string `json:"cursors,omitempty"`
	// Starter is whom a run a member's event starts runs as (RFC IH
	// §6.13.4, P4b): captured from the run that made the surface
	// persistent or adopted it, or from its owner's own credential when
	// they chose start over HTTP. Never from a member, and never from a
	// snapshot (a restore drops it). nil: no run starts until one is
	// captured.
	Starter *WorkspaceSurfaceStarter `json:"starter,omitempty"`
	// Starting is the start in flight: claimed by a member's event, the
	// run not yet ended. A second event meanwhile starts nothing.
	Starting *WorkspaceSurfaceStarting `json:"starting,omitempty"`
	// Starts are when each start of the last hour was claimed: at most
	// workspace.surface.persist.max_starts_per_hour of them, counted under
	// the same compare-and-set as Starting, so every replica shares them.
	Starts []time.Time `json:"starts,omitempty"`
}

// WorkspaceSurfaceStarter is the identity a run started by a member's
// event on a parked surface runs with: the owner's, as the run that held
// the surface (or the owner themselves) had it. The bits only confine; the
// ACL owner names whose access-control set narrows the run, compiled again
// at each start.
type WorkspaceSurfaceStarter struct {
	Isolated              bool `json:"isolated,omitempty"`
	OperatorKeyRestricted bool `json:"operator_key_restricted,omitempty"`
	// NoUserScope withholds the user's own credentials from the run, as
	// it was withheld from the run it was captured from.
	NoUserScope bool `json:"no_user_scope,omitempty"`
	// The access-control set's owner (authz.SubjectRef's fields). Empty
	// Subject: none binds.
	ACLTenantID   string `json:"acl_tenant_id,omitempty"`
	ACLSubject    string `json:"acl_subject,omitempty"`
	ACLTokenDefID string `json:"acl_token_def_id,omitempty"`
	ACLClass      string `json:"acl_class,omitempty"`
	// ACLHeldTo is authz.SubjectRef.HeldTo.
	ACLHeldTo []authz.SubjectRef `json:"acl_held_to,omitempty"`
}

// WorkspaceSurfaceStarting is a start in flight on a parked surface.
type WorkspaceSurfaceStarting struct {
	// At is when the start was claimed; it names the claim.
	At time.Time `json:"at"`
	// By is the subject whose event caused it (triggered_by).
	By string `json:"by"`
	// RunID is the started run, once it has one.
	RunID string `json:"run_id,omitempty"`
}

// ParsePersist reads a persistence record; ok is false for nil or text
// that is not one.
func ParsePersist(raw *string) (WorkspaceSurfacePersist, bool) {
	if raw == nil {
		return WorkspaceSurfacePersist{}, false
	}
	var p WorkspaceSurfacePersist
	if err := json.Unmarshal([]byte(*raw), &p); err != nil || p.Agent == "" {
		return WorkspaceSurfacePersist{}, false
	}
	return p, true
}

// WorkspaceExposureAsset is one picture or component script of a
// persistent surface, copied into the store at its park (RFC IH D24).
type WorkspaceExposureAsset struct {
	TenantID, ExposureID string
	// Path is the file's path in the workspace, as the tree names it.
	Path      string
	SHA256    string
	MediaType string
	Size      int64
	Bytes     []byte
}

// ErrPersistLimit is a surface made persistent while its user holds the
// most persistent surfaces they may (RFC IH D21, D32).
type ErrPersistLimit struct {
	Max int
}

func (e *ErrPersistLimit) Error() string {
	return fmt.Sprintf("the user keeps %d persistent surfaces already, the most they may", e.Max)
}

// LatestLease is the later of the page's lease and its viewers' lease (RFC
// IH D14): what keeps the page from going idle, and a frame valid past its
// own ten minutes. nil when neither is set.
func (e WorkspaceExposure) LatestLease() *time.Time {
	switch {
	case e.ViewerLeaseExpiresAt == nil:
		return e.LeaseExpiresAt
	case e.LeaseExpiresAt == nil || e.ViewerLeaseExpiresAt.After(*e.LeaseExpiresAt):
		return e.ViewerLeaseExpiresAt
	}
	return e.LeaseExpiresAt
}

// The kinds of an exposure (RFC GW D24).
const (
	WorkspaceExposurePage  = "page"
	WorkspaceExposurePanel = "panel"
)

// Why a page closed (RFC HI §4): what WorkspaceExposureClose records.
const (
	WorkspaceExposureClosedUnexposed = "unexposed"
	WorkspaceExposureClosedReleased  = "released"
	WorkspaceExposureClosedIdle      = "idle"
	WorkspaceExposureClosedLost      = "lost"
	// The reasons a persistent surface closes (RFC IH §6.13.5).
	WorkspaceExposureClosedClosed     = "closed"
	WorkspaceExposureClosedDiscarded  = "discarded"
	WorkspaceExposureClosedErased     = "erased"
	WorkspaceExposureClosedOwnerGone  = "owner_gone"
	WorkspaceExposureClosedExpired    = "expired"
	WorkspaceExposureClosedPersistOff = "persist_off"
)

// WorkspaceExposureStore persists exposures. Every read takes the tenant and
// treats another tenant's row as absent, but the sweep's. A closed row is
// kept (RFC HI D6): Get returns it, with ClosedAt set; every list returns
// live rows only.
type WorkspaceExposureStore interface {
	// WorkspaceExposureCreate writes a new live exposure, stamping both
	// times, unless its workspace already has max live exposures
	// (*ErrExposureLimit) or a live one on the same port (*ErrConflict).
	WorkspaceExposureCreate(ctx context.Context, row WorkspaceExposure, max int) (WorkspaceExposure, error)
	// WorkspaceExposureGet returns the tenant's exposure of this id, live
	// or closed; *ErrNotFound when there is none, or it is another tenant's.
	WorkspaceExposureGet(ctx context.Context, tenantID, id string) (WorkspaceExposure, error)
	// WorkspaceExposureListByWorkspace returns the workspace's live
	// exposures, oldest first. Empty, not an error, when it has none.
	WorkspaceExposureListByWorkspace(ctx context.Context, tenantID, workspaceID string) ([]WorkspaceExposure, error)
	// WorkspaceExposureListByUser returns the user's live exposures in the
	// tenant, oldest first.
	WorkspaceExposureListByUser(ctx context.Context, tenantID, userID string) ([]WorkspaceExposure, error)
	// WorkspaceExposureClose marks the tenant's live exposure closed at at,
	// for reason, and reports whether it was live. A closed row is never
	// reopened. Its data model is dropped in the same write (RFC HR,
	// Privacy): it may hold a person's private values, and no reader serves
	// a closed page; the tree is kept, as before. Its feeds and feed lease
	// go in the same write too: a closed page's feeds stop.
	WorkspaceExposureClose(ctx context.Context, tenantID, id, reason string, at time.Time) (bool, error)
	// WorkspaceExposureExtendLease sets the live exposure's lease to end at
	// until, unless it already ends later: the lease is the latest expiry
	// any client asked for (RFC HI §2), so two clients renewing need no
	// coordination. It returns the lease's end; *ErrNotFound when the
	// tenant has no live exposure of this id.
	WorkspaceExposureExtendLease(ctx context.Context, tenantID, id string, until time.Time) (time.Time, error)
	// WorkspaceExposureClearLease ends the live exposure's lease, every
	// client's, and reports whether there was a live row.
	WorkspaceExposureClearLease(ctx context.Context, tenantID, id string) (bool, error)
	// WorkspaceExposureTouch sets the live exposure's last_used_at to at.
	WorkspaceExposureTouch(ctx context.Context, tenantID, id string, at time.Time) error
	// WorkspaceExposureListIdle returns every tenant's live exposures last
	// used before the given time, oldest first: the idle sweep's candidates
	// (each is idle by its own timeout, which the caller compares).
	WorkspaceExposureListIdle(ctx context.Context, before time.Time) ([]WorkspaceExposure, error)
	// WorkspaceExposurePurgeClosed deletes every tenant's exposures closed
	// before the given time, and returns how many.
	WorkspaceExposurePurgeClosed(ctx context.Context, before time.Time) (int64, error)
	// WorkspaceExposureSetTree replaces the live exposure's FluidUI tree
	// with to, only if it still holds from (nil is none): the surface's
	// revisions move one command at a time, and a command written against
	// a tree that has moved on must not overwrite the newer one. It reports
	// whether it wrote; false when the tree is no longer from, or the
	// tenant has no live exposure of this id. to nil clears the tree.
	WorkspaceExposureSetTree(ctx context.Context, tenantID, id string, from, to *string) (bool, error)
	// WorkspaceExposureSetData replaces the live exposure's FluidUI data
	// model with to, only if it still holds from (nil is none), as
	// WorkspaceExposureSetTree does for the tree: the agent, the feeds and
	// a workspace program write it, and a losing writer re-reads and
	// applies its ops again rather than overwriting the winner (RFC HR,
	// Storage). It never touches the tree, nor SetTree the data. It
	// reports whether it wrote; false when the data is no longer from, or
	// the tenant has no live exposure of this id. to nil clears the data.
	WorkspaceExposureSetData(ctx context.Context, tenantID, id string, from, to *string) (bool, error)
	// WorkspaceExposureSetFeeds replaces the live exposure's FluidUI feeds
	// with to, only if they still hold from (nil is none), as
	// WorkspaceExposureSetData does for the data model (RFC HR P2): the
	// agent declares feeds and the feed runner advances their cursors, and
	// a losing writer re-reads rather than overwriting the winner. It
	// writes no other column. It reports whether it wrote; false when the
	// feeds are no longer from, or the tenant has no live exposure of this
	// id. to nil clears the feeds. A non-nil to on a Shared row whose share
	// did not opt in to feeds is refused with *ErrFeedsShared (RFC IH D11).
	WorkspaceExposureSetFeeds(ctx context.Context, tenantID, id string, from, to *string) (bool, error)
	// WorkspaceExposureSetDesign replaces the live exposure's FluidUI design
	// (RFC HM Amendment 4) by compare-and-set, as WorkspaceExposureSetData
	// does for the data model: it writes to only while the stored text is
	// still from (nil: none stored), and reports whether it wrote. A closed
	// or unknown exposure writes nothing.
	WorkspaceExposureSetDesign(ctx context.Context, tenantID, id string, from, to *string) (bool, error)
	// WorkspaceExposureSetFeedWrite is a feed's own write (RFC HR Storage:
	// a feed's own write and its status are one update): the values it
	// picked and its status into the data model, and its advanced cursor
	// into the feeds, as one update on the live exposure. It matches only
	// while the data model still holds dataFrom and the feeds feedsFrom
	// (nil is none, for either), so a write against either column that has
	// moved on writes neither. It reports whether it wrote.
	WorkspaceExposureSetFeedWrite(ctx context.Context, tenantID, id string, dataFrom, dataTo, feedsFrom, feedsTo *string) (bool, error)
	// WorkspaceExposureClaimFeeds takes or renews the lease under which
	// holder runs the exposure's feeds, until until (RFC HR P2): one
	// replica at a time runs a surface's feeds, and another takes them
	// over once the lease lapses, as the singleton sweepers do. It writes
	// when the exposure is live, has feeds, and its lease is free (no
	// holder, no expiry, or an expiry at or before now) or already this
	// holder's; it reports whether holder holds the lease after the call.
	// An empty holder never holds it.
	WorkspaceExposureClaimFeeds(ctx context.Context, tenantID, id, holder string, now, until time.Time) (bool, error)
	// WorkspaceExposureReleaseFeeds ends the exposure's feed lease if
	// holder holds it, so another replica may take the feeds at once;
	// another holder's lease is left alone. No error when there was none.
	WorkspaceExposureReleaseFeeds(ctx context.Context, tenantID, id, holder string) error
	// WorkspaceExposureListFed returns every tenant's live exposures that
	// have feeds, by id: the feed runner's discovery (RFC HR P2). Like
	// WorkspaceExposureListIdle it reads across tenants, for the core's
	// own background pass only; each row carries its tenant.
	WorkspaceExposureListFed(ctx context.Context) ([]WorkspaceExposure, error)

	// RFC IH P4a: a surface that outlives its run.

	// WorkspaceExposureSetPersist replaces the live surface's persistence
	// record with to, only while it still holds from (nil is none). A
	// non-nil to on a row that had none is refused with *ErrPersistLimit
	// when the row's user already holds maxPerUser live persistent rows in
	// the tenant (0 is no bound): the count and the write are one
	// transaction. A nil to never touches owner_state: a parked surface
	// whose record is taken back is closed by its caller.
	WorkspaceExposureSetPersist(ctx context.Context, tenantID, id string, from, to *string, maxPerUser int) (bool, error)
	// WorkspaceExposurePark parks the live persistent surface runID holds:
	// owner_state parked, no run, parked_at and last_used_at at, its
	// record replaced by persist, its feed lease ended. It matches only a
	// live row with a record, held by runID; it reports whether it wrote.
	WorkspaceExposurePark(ctx context.Context, tenantID, id, runID, persist string, at time.Time) (bool, error)
	// WorkspaceExposureAdopt gives the live parked surface to runID:
	// owner_state run, run_id runID, no parked_at, last_used_at at, and no
	// feeds (RFC IH D30: the adopter stores back only those it may run, so
	// none runs unchecked whatever happens after). It matches only a live
	// parked row whose feeds are still feedsFrom (nil is none), so the
	// caller holds the definitions it cleared; it reports whether it wrote.
	WorkspaceExposureAdopt(ctx context.Context, tenantID, id, runID string, feedsFrom *string, at time.Time) (bool, error)
	// WorkspaceExposureListParked returns every tenant's live parked
	// surfaces, oldest first: the sweep's (each row carries its tenant).
	WorkspaceExposureListParked(ctx context.Context) ([]WorkspaceExposure, error)
	// WorkspaceExposureListLiveBrief returns every tenant's live
	// exposures without their tree, data, feeds or design (each nil): the
	// owner sweep's, which reads only who owns each page and when it came
	// to be, and reads a row whole only to close it.
	WorkspaceExposureListLiveBrief(ctx context.Context) ([]WorkspaceExposure, error)
	// WorkspaceExposureAssetsPut replaces the live exposure's copied
	// assets with assets, in one transaction; *ErrNotFound when the
	// tenant has no live exposure of this id.
	WorkspaceExposureAssetsPut(ctx context.Context, tenantID, id string, assets []WorkspaceExposureAsset) error
	// WorkspaceExposureAssetGet returns one copied asset of the tenant's
	// live exposure by its path; *ErrNotFound when there is none.
	WorkspaceExposureAssetGet(ctx context.Context, tenantID, id, path string) (WorkspaceExposureAsset, error)

	// RFC IH P3: presence on a shared surface.

	// WorkspaceExposureSetPresenceEvents sets whether the tenant's live
	// exposure publishes its members' coming and going; it reports
	// whether a live row was written.
	WorkspaceExposureSetPresenceEvents(ctx context.Context, tenantID, id string, on bool) (bool, error)
	// WorkspaceExposurePresenceNote records that subject has page stream of
	// the tenant's live exposure open at at (an upsert), and removes the
	// exposure's page rows last refreshed before staleBefore and its
	// last_seen rows (stream "") from before forgetBefore. A closed or
	// unknown exposure writes nothing.
	WorkspaceExposurePresenceNote(ctx context.Context, tenantID, id, subject, stream, role string, at, staleBefore, forgetBefore time.Time) error
	// WorkspaceExposurePresenceLeave removes page stream of subject and
	// records at as the person's last_seen (their row with stream "").
	WorkspaceExposurePresenceLeave(ctx context.Context, tenantID, id, subject, stream, role string, at time.Time) error
	// WorkspaceExposurePresenceDrop removes page stream of subject and
	// records no last_seen: the page of a person who was refused.
	WorkspaceExposurePresenceDrop(ctx context.Context, tenantID, id, subject, stream string) error
	// WorkspaceExposurePresenceList returns the exposure's rows seen at or
	// after since, ordered by subject then stream.
	WorkspaceExposurePresenceList(ctx context.Context, tenantID, id string, since time.Time) ([]WorkspaceExposurePresence, error)
	// WorkspaceExposurePresenceCountSubject and ...DeleteSubject count and
	// remove subject's presence rows on every surface of the tenant (an
	// erasure's).
	WorkspaceExposurePresenceCountSubject(ctx context.Context, tenantID, subject string) (int, error)
	WorkspaceExposurePresenceDeleteSubject(ctx context.Context, tenantID, subject string) (int, error)
}

// ErrExposureLimit is an exposure refused because its workspace holds the
// most it may.
type ErrExposureLimit struct {
	Max int
}

func (e *ErrExposureLimit) Error() string {
	return fmt.Sprintf("the workspace exposes %d ports already, the most it may", e.Max)
}

// WorkspaceExposurePresence is one presence row of a shared surface (RFC
// IH §6.8): Stream names one open page, refreshed while it is open; ""
// is the person's last_seen, written when a page of theirs went.
type WorkspaceExposurePresence struct {
	Subject string
	Stream  string
	Role    string
	SeenAt  time.Time
}
