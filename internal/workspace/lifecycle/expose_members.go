package lifecycle

// expose_members.go — several people in one surface (RFC IH P1).
//
// A FluidUI surface has one owner, its exposure's user, and up to
// max_members entries: users and groups of the surface's own tenant, each a
// viewer or a participant. The owner's path through the exposure route is
// unchanged; a caller who is not the owner is admitted only to a live
// surface while sharing is on, with the role its entries give it (the
// highest among its direct entry and its groups'), held under the ACL
// ceiling on surface:<agent> (D5), and every other case is the same
// ErrExposureNotFound an unknown id is, so a page cannot be probed.
//
// Entries are read from the store on every admission, so removing one
// stops the member's next request. A member's groups and the ACL's answer
// are cached for at most memberRecheck (D4), so a group membership or an
// access rule taken away stops them within it.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// SharingLimits is workspace.surface.sharing, resolved (RFC IH §8).
type SharingLimits struct {
	Enabled      bool
	MaxMembers   int
	MaxMemberTTL time.Duration
	// EventsPerMember and WakesPerMember are each person's bounds on a
	// shared surface a minute (D20); the intake holds them.
	EventsPerMember, WakesPerMember int
	AllowWithFeeds                  bool
}

// MemberFacts is what the directory says of a user as a surface's member.
type MemberFacts struct {
	// Exists: an enabled user of the tenant.
	Exists bool
	// Groups are the user's groups in the tenant, closed over nesting.
	Groups []string
	// View and Act are the ACL's answer for view and act on
	// surface:<agent> (D5): the member baselines allow both for a
	// tenant-mode user and neither for an isolated one.
	View, Act bool
}

// MemberDirectory reads who a member is. The tenant is always the
// surface's, which is always the caller's: nothing here crosses tenants.
type MemberDirectory interface {
	Member(ctx context.Context, tenantID, subject, agent string) (MemberFacts, error)
	// GroupExists reports whether group is one of the tenant's.
	GroupExists(ctx context.Context, tenantID, group string) (bool, error)
	// FloorGroup reports whether every new user joins group (D4): such a
	// share is allowed and audited apart.
	FloorGroup(group string) bool
	// CallerCeiling narrows Member's view and act by the credential the
	// request carries in ctx, when it is subject's: an access rule bound
	// to that token (not to the user) may deny what the user's own rules
	// allow. It only narrows, is asked on every admission and never
	// cached (the cache is per subject, the credential per request), and
	// answers true, true when ctx carries no credential of subject's.
	CallerCeiling(ctx context.Context, tenantID, subject, agent string) (view, act bool)
}

// memberRecheck bounds how long a member's groups and ACL answer are
// reused (RFC IH §6.1: as the frame capability's credential, at most 30 s).
const memberRecheck = 30 * time.Second

// memberCacheMax bounds the entries one replica keeps.
const memberCacheMax = 4096

type surfaceSharing struct {
	lim SharingLimits
	dir MemberDirectory

	mu sync.Mutex
	// facts caches MemberFacts by tenant, subject and agent.
	facts map[string]cachedFacts
	// agents caches each surface's opening agent's name, by exposure id:
	// it never changes for an exposure.
	agents map[string]string
}

type cachedFacts struct {
	f  MemberFacts
	at time.Time
}

// SetSurfaceSharing sets workspace.surface.sharing and the directory its
// members are read in. Boot wiring only; without it no surface is shared.
func (m *Manager) SetSurfaceSharing(l SharingLimits, d MemberDirectory) {
	m.sharing = surfaceSharing{lim: l, dir: d, facts: map[string]cachedFacts{}, agents: map[string]string{}}
}

// SharingLimits is workspace.surface.sharing as set; Enabled false while no
// directory is wired.
func (m *Manager) SharingLimits() SharingLimits {
	l := m.sharing.lim
	l.Enabled = l.Enabled && m.sharing.dir != nil
	return l
}

func (m *Manager) sharingOn() bool { return m.sharing.lim.Enabled && m.sharing.dir != nil }

// The refusals of a member write, beside ErrExposureNotFound.
var (
	// ErrSharingOff is a share while workspace.surface.sharing is off.
	ErrSharingOff = errors.New("this runtime does not let surfaces be shared (workspace.surface.sharing.enabled is off)")
	// ErrShareArgument is a member list whose shape is refused.
	ErrShareArgument = errors.New("invalid member entry")
	// ErrFeedsShared is a share of a surface with feeds that did not ask
	// for it, or that the operator does not allow (D11).
	ErrFeedsShared = errors.New("the surface has feeds, which run with the owner's credentials")
	// ErrMemberLimit is a share past max_members.
	ErrMemberLimit = errors.New("the surface would have more members than workspace.surface.sharing.max_members allows")
)

// MemberEntry is one entry a share asks for.
type MemberEntry struct {
	Kind, ID, Role string
	ExpiresAt      *time.Time
}

// MemberGrantor is who writes a member list: the owning run (Kind "run"),
// the owner person ("person") or a tenant operator removing ("operator").
// Subject is the person behind it, recorded in the audit.
type MemberGrantor struct {
	Kind, ID, Subject string
}

// MemberOutcome is what a share did with one entry.
type MemberOutcome struct {
	Kind, ID, Role string
	// Refused is "" for an entry written, else why it was not:
	// member_not_found or acl_denied.
	Refused string
	// RunID is the run id a {kind: run} entry was resolved to and kept
	// by; "" for any other kind, and for a run not found.
	RunID string
}

// The reasons an entry is refused one by one.
const (
	MemberNotFound  = "member_not_found"
	MemberACLDenied = "acl_denied"
)

// maxMemberID bounds a member entry's id.
const maxMemberID = 256

// checkEntries refuses a list whose shape is wrong, whole: kinds, roles,
// ids (no reserved subject, no wildcard, not the owner), duplicates and
// expiries.
func (m *Manager) checkEntries(owner string, entries []MemberEntry, now time.Time) error {
	seen := map[string]bool{}
	for i, e := range entries {
		where := fmt.Sprintf("members[%d]", i)
		if e.Kind != store.WorkspaceMemberUser && e.Kind != store.WorkspaceMemberGroup && e.Kind != store.WorkspaceMemberRun {
			return fmt.Errorf("%w: %s.kind %q: want user, group or run", ErrShareArgument, where, e.Kind)
		}
		if e.Role != store.WorkspaceRoleViewer && e.Role != store.WorkspaceRoleParticipant {
			return fmt.Errorf("%w: %s.role %q: want viewer or participant", ErrShareArgument, where, e.Role)
		}
		if !validMemberID(e.ID) {
			return fmt.Errorf("%w: %s.id: a user's subject or a group's name, 1 to %d characters of one line, no wildcard and no reserved name", ErrShareArgument, where, maxMemberID)
		}
		if e.Kind == store.WorkspaceMemberUser && e.ID == owner {
			return fmt.Errorf("%w: %s: the surface's owner is not a member of it", ErrShareArgument, where)
		}
		key := e.Kind + "\x00" + e.ID
		if seen[key] {
			return fmt.Errorf("%w: %s: %s %q is listed twice", ErrShareArgument, where, e.Kind, e.ID)
		}
		seen[key] = true
		if e.ExpiresAt != nil {
			if !e.ExpiresAt.After(now) {
				return fmt.Errorf("%w: %s.expires_at is not in the future", ErrShareArgument, where)
			}
			if most := m.sharing.lim.MaxMemberTTL; most > 0 && e.ExpiresAt.Sub(now) > most {
				return fmt.Errorf("%w: %s.expires_at is more than %d seconds ahead (workspace.surface.sharing.max_member_ttl_s)", ErrShareArgument, where, int(most/time.Second))
			}
		}
	}
	return nil
}

// ValidMemberID is validMemberID, for a snapshot restore to hold a
// restored member entry to the share's own check.
func ValidMemberID(id string) bool { return validMemberID(id) }

// validMemberID: a plain name, never a reserved subject (a person's,
// component's or the application's marker), a tenant-wide entry or a
// wildcard.
func validMemberID(id string) bool {
	if id == "" || len(id) > maxMemberID || !utf8.ValidString(id) || strings.TrimSpace(id) != id {
		return false
	}
	if strings.ContainsFunc(id, func(r rune) bool { return r < 0x20 || r == 0x7f }) || strings.ContainsAny(id, "*?") {
		return false
	}
	return !wsspec.IsReservedSubject(id) && !strings.HasPrefix(id, "_")
}

// liveSurfaceRow reads the tenant's live surface id (an exposure with a
// tree), else ErrExposureNotFound.
func (m *Manager) liveSurfaceRow(ctx context.Context, tenantID, id string) (store.WorkspaceExposure, error) {
	if !m.expose.Enabled || !validExposureID(id) {
		return store.WorkspaceExposure{}, ErrExposureNotFound
	}
	e, err := m.store.WorkspaceExposureGet(ctx, tenantID, id)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return store.WorkspaceExposure{}, ErrExposureNotFound
	}
	if err != nil {
		return store.WorkspaceExposure{}, err
	}
	if !e.Live() || e.TenantID != tenantID || e.FluidTree == nil {
		return store.WorkspaceExposure{}, ErrExposureNotFound
	}
	return e, nil
}

// ShareSurface writes entries on surface id of tenantID, for by, who the
// caller has already found to be its owner (the owning run, or the owner
// person). With replace the list replaces every entry; otherwise it adds
// to them. withFeeds is the share's own say that a surface with feeds may
// be shared (D11). Each entry naming no enabled user or group of the
// tenant is refused as member_not_found, and a user the ACL ceiling keeps
// from the role as acl_denied; the others are written. The tenant is the
// caller's, never the input's: an entry names an id only.
func (m *Manager) ShareSurface(ctx context.Context, tenantID, id string, by MemberGrantor, entries []MemberEntry, replace, withFeeds bool) ([]MemberOutcome, error) {
	if !m.sharingOn() {
		return nil, ErrSharingOff
	}
	e, err := m.liveSurfaceRow(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if replace && len(entries) == 0 {
		// A replace that leaves no members shares nothing: it is the
		// removal of every entry, so the feeds check (D11) does not refuse
		// it, and the owner can always take everyone away.
		if _, err := m.UnshareSurface(ctx, tenantID, id, by, nil); err != nil {
			return nil, err
		}
		return []MemberOutcome{}, nil
	}
	// The share's opt-in counts only where the operator allows it (D11).
	// The store checks it again in the write, against feeds declared since.
	withFeeds = withFeeds && m.sharing.lim.AllowWithFeeds
	if e.FluidFeeds != nil && !withFeeds {
		return nil, ErrFeedsShared
	}
	now := m.now().UTC()
	if err := m.checkEntries(e.UserID, entries, now); err != nil {
		return nil, err
	}
	if err := checkRunEntries(e, by, entries); err != nil {
		return nil, err
	}
	if n := m.sharing.lim.MaxMembers; n > 0 && len(entries) > n {
		return nil, ErrMemberLimit
	}
	agent, err := m.surfaceAgent(ctx, e)
	if err != nil {
		return nil, err
	}
	out := make([]MemberOutcome, 0, len(entries))
	rows := make([]store.WorkspaceExposureMember, 0, len(entries))
	for _, en := range entries {
		o := MemberOutcome{Kind: en.Kind, ID: en.ID, Role: en.Role}
		var refused string
		if en.Kind == store.WorkspaceMemberRun {
			// Kept by run id, whatever handle the share named it by.
			en.ID, refused, err = m.refuseRunEntry(ctx, e, agent, en)
			o.RunID = en.ID
		} else {
			refused, err = m.refuseEntry(ctx, tenantID, agent, en)
		}
		if err != nil {
			return nil, err
		}
		o.Refused = refused
		out = append(out, o)
		if refused == "" {
			rows = append(rows, store.WorkspaceExposureMember{Kind: en.Kind, MemberID: en.ID, Role: en.Role,
				GrantedByKind: by.Kind, GrantedBy: by.ID, ExpiresAt: en.ExpiresAt})
		}
	}
	if len(rows) == 0 && !replace {
		return out, nil
	}
	// An earlier owning run's run entries (a handover whose removal failed)
	// never count toward max_members here.
	keep := e.RunID
	if e.Parked() {
		keep = ""
	}
	m.dropRunMembers(ctx, e, keep, "handover")
	err = m.store.WorkspaceExposureMemberPut(ctx, tenantID, id, rows, replace, m.sharing.lim.MaxMembers, withFeeds)
	var nf *store.ErrNotFound
	var lim *store.ErrExposureMemberLimit
	var fs *store.ErrFeedsShared
	switch {
	case errors.As(err, &nf):
		return nil, ErrExposureNotFound
	case errors.As(err, &lim):
		return nil, ErrMemberLimit
	case errors.As(err, &fs):
		return nil, ErrFeedsShared
	case err != nil:
		return nil, err
	}
	for _, r := range rows {
		m.recordMember(e, "surface_member_added", by, r.Kind, r.MemberID, r.Role)
		if r.Kind == store.WorkspaceMemberGroup && m.sharing.dir.FloorGroup(r.MemberID) {
			m.recordMember(e, "surface_shared_with_floor_group", by, r.Kind, r.MemberID, r.Role)
		}
	}
	return out, nil
}

// refuseEntry is why en is refused one by one, "" for none. A store fault
// is returned as an error and refuses the whole share (fail closed).
func (m *Manager) refuseEntry(ctx context.Context, tenantID, agent string, en MemberEntry) (string, error) {
	if en.Kind == store.WorkspaceMemberGroup {
		ok, err := m.sharing.dir.GroupExists(ctx, tenantID, en.ID)
		if err != nil {
			return "", err
		}
		if !ok {
			return MemberNotFound, nil
		}
		// A group's people are held to the ceiling one by one, at each
		// admission (memberRole).
		return "", nil
	}
	f, err := m.sharing.dir.Member(ctx, tenantID, en.ID, agent)
	if err != nil {
		return "", err
	}
	switch {
	case !f.Exists:
		return MemberNotFound, nil
	case !f.View || (en.Role == store.WorkspaceRoleParticipant && !f.Act):
		return MemberACLDenied, nil
	}
	return "", nil
}

// UnshareSurface removes the entries keys names of surface id (every entry
// when keys is nil) for by, whom the caller found to be its owner or a
// tenant operator, and returns the entries it removed.
func (m *Manager) UnshareSurface(ctx context.Context, tenantID, id string, by MemberGrantor, keys []store.WorkspaceExposureMemberKey) ([]store.WorkspaceExposureMember, error) {
	e, err := m.liveSurfaceRow(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if keys, err = m.runMemberKeys(ctx, e, keys); err != nil {
		return nil, err
	}
	gone, err := m.store.WorkspaceExposureMemberDelete(ctx, tenantID, id, keys)
	if err != nil {
		return nil, err
	}
	for _, r := range gone {
		m.recordMember(e, "surface_member_removed", by, r.Kind, r.MemberID, r.Role)
	}
	return gone, nil
}

// LeaveSurface removes subject's own direct entry on surface id: the one
// change a member makes. A member through a group only has no entry of its
// own to remove, and is told ErrExposureNotFound, as a non-member is.
func (m *Manager) LeaveSurface(ctx context.Context, tenantID, subject, id string) error {
	e, err := m.liveSurfaceRow(ctx, tenantID, id)
	if err != nil {
		return err
	}
	gone, err := m.store.WorkspaceExposureMemberDelete(ctx, tenantID, id, []store.WorkspaceExposureMemberKey{{Kind: store.WorkspaceMemberUser, MemberID: subject}})
	if err != nil {
		return err
	}
	if len(gone) == 0 {
		return ErrExposureNotFound
	}
	m.recordMember(e, "surface_member_left", MemberGrantor{Kind: "person", ID: subject, Subject: subject}, store.WorkspaceMemberUser, subject, gone[0].Role)
	return nil
}

// SurfaceMembers lists surface id's entries, expired ones left out.
func (m *Manager) SurfaceMembers(ctx context.Context, tenantID, id string) ([]store.WorkspaceExposureMember, error) {
	if _, err := m.liveSurfaceRow(ctx, tenantID, id); err != nil {
		return nil, err
	}
	all, err := m.store.WorkspaceExposureMemberList(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	now := m.now()
	out := make([]store.WorkspaceExposureMember, 0, len(all))
	for _, r := range all {
		if r.Active(now) {
			out = append(out, r)
		}
	}
	return out, nil
}

// OwnedSurface is surface id when userID is its owner: what the owner's
// member routes act on. Every other case is ErrExposureNotFound.
func (m *Manager) OwnedSurface(ctx context.Context, tenantID, userID, id string) (store.WorkspaceExposure, error) {
	e, _, err := m.liveExposure(ctx, tenantID, userID, id)
	if err != nil {
		return store.WorkspaceExposure{}, err
	}
	if e.IsMember() || e.FluidTree == nil {
		return store.WorkspaceExposure{}, ErrExposureNotFound
	}
	return e, nil
}

// TenantSurface is the tenant's live surface id, for a tenant operator's
// list and removal (D3); ErrExposureNotFound otherwise.
func (m *Manager) TenantSurface(ctx context.Context, tenantID, id string) (store.WorkspaceExposure, error) {
	return m.liveSurfaceRow(ctx, tenantID, id)
}

// SurfacePersonGroups is subject's groups in surface e's tenant, closed
// over nesting, read through the directory's cache (at most memberRecheck
// old, D4): what a node's visible_to group:<id> is matched against (RFC IH
// §6.4). The owner's are read the same way. None while sharing is off, or
// for a subject the directory does not know; a fault is returned, and the
// caller then matches no group.
func (m *Manager) SurfacePersonGroups(ctx context.Context, e store.WorkspaceExposure, subject string) ([]string, error) {
	if !m.sharingOn() || subject == "" {
		return nil, nil
	}
	// No agent: the directory reads the groups only.
	f, err := m.memberFacts(ctx, e.TenantID, subject, "")
	if err != nil || !f.Exists {
		return nil, err
	}
	return slices.Clone(f.Groups), nil
}

// SurfaceShared reports whether surface e has an active entry now: whether
// its people's posts carry their role and their own bounds.
func (m *Manager) SurfaceShared(ctx context.Context, e store.WorkspaceExposure) (bool, error) {
	if !m.sharingOn() || e.FluidTree == nil {
		return false, nil
	}
	all, err := m.store.WorkspaceExposureMemberList(ctx, e.TenantID, e.ID)
	if err != nil {
		return false, err
	}
	now := m.now()
	return slices.ContainsFunc(all, func(r store.WorkspaceExposureMember) bool { return r.Active(now) }), nil
}

// memberRole is subject's role on live surface e, which it does not own:
// the highest its active entries give, held under the ACL ceiling, or ""
// for none. A fault reading any of it is returned (the route then fails
// closed).
func (m *Manager) memberRole(ctx context.Context, e store.WorkspaceExposure, subject string) (string, error) {
	if !m.sharingOn() || e.FluidTree == nil || subject == "" {
		return "", nil
	}
	// A surface showing its owner's feeds admits a member only where the
	// operator allows it and the share opted in (D11). The writes keep the
	// two apart already; this holds even against a row they missed, and
	// against an operator who turned allow_with_feeds off since.
	if e.FluidFeeds != nil && !(m.sharing.lim.AllowWithFeeds && e.SharedWithFeeds) {
		return "", nil
	}
	all, err := m.store.WorkspaceExposureMemberList(ctx, e.TenantID, e.ID)
	if err != nil {
		return "", err
	}
	now := m.now()
	var direct []store.WorkspaceExposureMember
	var groups []store.WorkspaceExposureMember
	for _, r := range all {
		if !r.Active(now) || r.TenantID != e.TenantID {
			continue
		}
		switch {
		case r.Kind == store.WorkspaceMemberUser && r.MemberID == subject:
			direct = append(direct, r)
		case r.Kind == store.WorkspaceMemberGroup:
			groups = append(groups, r)
		}
	}
	if len(direct) == 0 && len(groups) == 0 {
		return "", nil
	}
	agent, err := m.surfaceAgent(ctx, e)
	if err != nil {
		return "", err
	}
	f, err := m.memberFacts(ctx, e.TenantID, subject, agent)
	if err != nil {
		return "", err
	}
	if !f.Exists {
		return "", nil
	}
	// The request's own credential, asked on every admission and never
	// cached: f is a copy of the cached answer, narrowed here only.
	view, act := m.sharing.dir.CallerCeiling(ctx, e.TenantID, subject, agent)
	f.View, f.Act = f.View && view, f.Act && act
	role := ""
	for _, r := range direct {
		role = higherRole(role, r.Role)
	}
	for _, r := range groups {
		if slices.Contains(f.Groups, r.MemberID) {
			role = higherRole(role, r.Role)
		}
	}
	// The ceiling only narrows (D5): no view, no page; a participant the
	// ACL keeps from acting sees it as a viewer.
	switch {
	case role == "" || !f.View:
		return "", nil
	case role == store.WorkspaceRoleParticipant && !f.Act:
		return store.WorkspaceRoleViewer, nil
	}
	return role, nil
}

func higherRole(a, b string) string {
	if a == store.WorkspaceRoleParticipant || b == store.WorkspaceRoleParticipant {
		return store.WorkspaceRoleParticipant
	}
	if a == store.WorkspaceRoleViewer || b == store.WorkspaceRoleViewer {
		return store.WorkspaceRoleViewer
	}
	return ""
}

// memberFacts is the directory's answer for subject, reused for at most
// memberRecheck.
func (m *Manager) memberFacts(ctx context.Context, tenantID, subject, agent string) (MemberFacts, error) {
	key := tenantID + "\x00" + subject + "\x00" + agent
	now := m.now()
	s := &m.sharing
	s.mu.Lock()
	c, ok := s.facts[key]
	s.mu.Unlock()
	if ok && now.Sub(c.at) < memberRecheck && !now.Before(c.at) {
		return c.f, nil
	}
	f, err := s.dir.Member(ctx, tenantID, subject, agent)
	if err != nil {
		return MemberFacts{}, err
	}
	s.mu.Lock()
	if len(s.facts) >= memberCacheMax {
		s.facts = map[string]cachedFacts{}
	}
	s.facts[key] = cachedFacts{f: f, at: now}
	s.mu.Unlock()
	return f, nil
}

// surfaceAgent is the name of the agent whose run opened surface e: the
// ACL ceiling's selector (D5).
func (m *Manager) surfaceAgent(ctx context.Context, e store.WorkspaceExposure) (string, error) {
	s := &m.sharing
	s.mu.Lock()
	name, ok := s.agents[e.ID]
	s.mu.Unlock()
	if ok {
		return name, nil
	}
	// A persistent surface names its agent on its record: a parked one has
	// no run, and an adopting run is of the same agent (RFC IH D25).
	if rec, ok := store.ParsePersist(e.Persist); ok {
		return rec.Agent, nil
	}
	if e.RunID == "" {
		return "", fmt.Errorf("surface %s names no run", e.ID)
	}
	run, err := m.store.GetRun(ctx, e.RunID)
	if err != nil {
		return "", err
	}
	if run.TenantID != e.TenantID || run.Agent == "" {
		return "", fmt.Errorf("surface %s: its run's agent cannot be read", e.ID)
	}
	s.mu.Lock()
	if len(s.agents) >= memberCacheMax {
		s.agents = map[string]string{}
	}
	s.agents[e.ID] = run.Agent
	s.mu.Unlock()
	return run.Agent, nil
}

// SharedSurface is a live surface shared with the caller, as the listing
// answers it: the exposure (with MemberRole) and its opening agent.
type SharedSurface struct {
	Exposure store.WorkspaceExposure
	Agent    string
}

// SharedExposures lists the live surfaces shared with subject in tenantID,
// each as the route would open it for them, with their role; the ones the
// route would refuse are left out.
func (m *Manager) SharedExposures(ctx context.Context, tenantID, subject string) ([]SharedSurface, error) {
	if !m.sharingOn() || !m.expose.Enabled || subject == "" {
		return []SharedSurface{}, nil
	}
	// The groups are read to find the entries; whether each admits is
	// decided by liveExposure below, under any agent's ceiling. The
	// directory's answer for the empty agent carries the groups only.
	f, err := m.memberFacts(ctx, tenantID, subject, "")
	if err != nil {
		return nil, err
	}
	if !f.Exists {
		return []SharedSurface{}, nil
	}
	ms, err := m.store.WorkspaceExposureMembershipsOf(ctx, tenantID, subject, f.Groups)
	if err != nil {
		return nil, err
	}
	out := []SharedSurface{}
	seen := map[string]bool{}
	for _, r := range ms {
		if seen[r.ExposureID] || r.TenantID != tenantID {
			continue
		}
		seen[r.ExposureID] = true
		e, _, err := m.liveExposure(ctx, tenantID, subject, r.ExposureID)
		if errors.Is(err, ErrExposureNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !e.IsMember() {
			continue
		}
		agent, err := m.surfaceAgent(ctx, e)
		if err != nil {
			return nil, err
		}
		out = append(out, SharedSurface{Exposure: m.withOwner(ctx, e), Agent: agent})
	}
	return out, nil
}

// sweepExpiredMembers removes the entries past their expiry, every
// tenant's, auditing each (RFC IH §6.2).
func (m *Manager) sweepExpiredMembers(ctx context.Context) {
	if !m.sharingOn() {
		return
	}
	gone, err := m.store.WorkspaceExposureMemberPurgeExpired(ctx, m.now())
	if err != nil {
		m.log.Warn("cannot purge expired surface members", "err", err)
		return
	}
	for _, r := range gone {
		m.recordMember(store.WorkspaceExposure{ID: r.ExposureID, TenantID: r.TenantID}, "surface_member_removed",
			MemberGrantor{Kind: "expiry"}, r.Kind, r.MemberID, r.Role)
	}
}

// recordMember writes the audit event of one member change: the surface in
// TargetName (exposure:<id>), the entry in TargetSubject (<kind>:<id>), its
// role in WorkspaceAccess and who changed it in WorkspaceOp (run, person,
// operator or expiry) and the Actor fields.
func (m *Manager) recordMember(e store.WorkspaceExposure, action string, by MemberGrantor, kind, id, role string) {
	if m.audit == nil {
		return
	}
	op := by.Kind
	if by.ID != "" {
		op += " " + by.ID
	}
	_ = m.audit.Record(audit.Event{
		Action: action, ActorTenant: e.TenantID, ActorSubject: by.Subject,
		TargetTenant: e.TenantID, TargetName: "exposure:" + e.ID, TargetSubject: kind + ":" + id,
		WorkspaceID: e.WorkspaceID, WorkspaceOwnerRunID: e.RunID, WorkspaceAccess: role, WorkspaceOp: op,
	}) // best effort: an audit sink that fails does not refuse the change
}

// forgetMemberFacts drops subject's cached member facts in tenantID, for
// every agent, so their next admission reads them again.
func (m *Manager) forgetMemberFacts(tenantID, subject string) {
	prefix := tenantID + "\x00" + subject + "\x00"
	s := &m.sharing
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.facts {
		if strings.HasPrefix(k, prefix) {
			delete(s.facts, k)
		}
	}
}
