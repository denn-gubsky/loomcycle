package lifecycle

// expose_agents.go — agents as members of a shared surface (RFC IH P3,
// §6.10, D13, D29).
//
// A run that is not a surface's owning run reaches the surface only through
// AdmitAgent, the one gate every agent-member op passes (Surface op=state,
// op=await and op=act): never the page, its frame or its files. It is
// admitted in one of two ways, each read afresh on every call:
//
//   - its own user is a member of the surface (directly or through a
//     group), and its agent holds workspace.surface_join: it holds its user's
//     role as of now, under the same ACL ceiling a person is held to, so a
//     demoted user demotes their agent within the member cache's 30 s;
//   - the owning agent added the run itself ({kind: run}): it holds the
//     entry's role, held to the ACL ceiling of the run's user. Such an entry
//     ends with the park (D29).
//
// It always acts as the agent (wsspec.AgentPublisher), for its user, and
// never above participant. Every other case is the ErrExposureNotFound an
// unknown id is, so the gate is no oracle of which surfaces exist.

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// AgentCaller is a run asking to act as an agent member: its identity as
// the run carries it, never the input's, and whether its agent holds
// workspace.surface_join.
type AgentCaller struct {
	TenantID, UserID, RunID string
	// Join is the run's workspace.surface_join (already narrowed by its
	// parent's for a sub-agent).
	Join bool
}

// How an agent member was admitted.
const (
	// AgentViaJoin: its user is a member, and it holds surface_join.
	AgentViaJoin = "join"
	// AgentViaRun: the owning agent added the run ({kind: run}).
	AgentViaRun = "run"
)

// AgentMember is a run admitted to a surface it does not own.
type AgentMember struct {
	// Exposure is the surface as read now, MemberRole the agent's role.
	Exposure store.WorkspaceExposure
	// Row is the surface's workspace.
	Row store.WorkspaceRow
	// Role is store.WorkspaceRoleParticipant or WorkspaceRoleViewer.
	Role string
	// ActingFor is the user the agent acts for: its run's.
	ActingFor string
	// Via is AgentViaJoin or AgentViaRun.
	Via string
	// Groups are ActingFor's groups, for the tree's visible_to; none when
	// they cannot be read (a group-only node is then hidden, closed).
	Groups []string
	// RunID is the agent's run: its publisher is wsspec.AgentPublisher(RunID).
	RunID string
}

// AdmitAgent admits run c to surface id as an agent member, or answers
// ErrExposureNotFound. A store fault is returned as itself (the caller fails
// closed). Every check the route makes for the page's own user holds too:
// a closed, idle, orphaned or no-longer-served page admits no agent.
func (m *Manager) AdmitAgent(ctx context.Context, c AgentCaller, id string) (AgentMember, error) {
	if !m.sharingOn() || !c.Join || c.UserID == "" || c.RunID == "" || !m.expose.Enabled || !validExposureID(id) {
		return AgentMember{}, ErrExposureNotFound
	}
	e0, err := m.store.WorkspaceExposureGet(ctx, c.TenantID, id)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return AgentMember{}, ErrExposureNotFound
	}
	if err != nil {
		return AgentMember{}, err
	}
	// The owning run reaches its surface by its workspace, never as a member
	// of it.
	if e0.TenantID != c.TenantID || e0.FluidTree == nil || e0.RunID == c.RunID {
		return AgentMember{}, ErrExposureNotFound
	}
	// The page as the route would serve it to its own user: live, its
	// workspace still its, parked and served, its owner not gone, not idle.
	e, r, err := m.liveExposure(ctx, c.TenantID, e0.UserID, id)
	if err != nil {
		return AgentMember{}, err
	}
	if e.FluidTree == nil || e.RunID == c.RunID {
		return AgentMember{}, ErrExposureNotFound
	}
	role, via, err := m.agentRole(ctx, e, c)
	if err != nil {
		return AgentMember{}, err
	}
	if role == "" {
		return AgentMember{}, ErrExposureNotFound
	}
	e.MemberRole = role
	out := AgentMember{Exposure: e, Row: r, Role: role, ActingFor: c.UserID, Via: via, RunID: c.RunID}
	if f, err := m.memberFacts(ctx, e.TenantID, c.UserID, ""); err == nil && f.Exists {
		out.Groups = slices.Clone(f.Groups)
	}
	return out, nil
}

// agentRole is run c's role on surface e as an agent member, "" for none:
// the higher of what an entry naming the run gives (held to its user's ACL
// ceiling) and, with surface_join, what its user holds as a member. Never
// above participant: no role a person may hold is above it.
func (m *Manager) agentRole(ctx context.Context, e store.WorkspaceExposure, c AgentCaller) (string, string, error) {
	// A surface showing its owner's feeds admits an agent only where it
	// would admit a person (D11).
	if e.FluidFeeds != nil && !(m.sharing.lim.AllowWithFeeds && e.SharedWithFeeds) {
		return "", "", nil
	}
	runRole, err := m.runMemberRole(ctx, e, c)
	if err != nil {
		return "", "", err
	}
	joinRole := ""
	// The owner is no member of its own surface: its other runs come in
	// only when its agent adds them.
	if c.UserID != e.UserID {
		if joinRole, err = m.memberRole(ctx, e, c.UserID); err != nil {
			return "", "", err
		}
	}
	role := higherRole(runRole, joinRole)
	switch {
	case role == "":
		return "", "", nil
	case runRole == role:
		return role, AgentViaRun, nil
	}
	return role, AgentViaJoin, nil
}

// runMemberRole is the role an active {kind: run} entry of e gives run c,
// held to the ACL ceiling of c's user, "" for none. A parked surface admits
// no run member (D29): the run that added it is gone.
func (m *Manager) runMemberRole(ctx context.Context, e store.WorkspaceExposure, c AgentCaller) (string, error) {
	if e.Parked() {
		return "", nil
	}
	all, err := m.store.WorkspaceExposureMemberList(ctx, e.TenantID, e.ID)
	if err != nil {
		return "", err
	}
	now := m.now()
	role := ""
	for _, r := range all {
		// Only the grant of the run that holds the surface now: an entry an
		// earlier owning run wrote (a park whose removal failed, then an
		// adoption) admits no one, whether or not it was removed.
		if r.Active(now) && r.TenantID == e.TenantID && r.Kind == store.WorkspaceMemberRun && r.MemberID == c.RunID &&
			r.GrantedByKind == "run" && e.RunID != "" && r.GrantedBy == e.RunID {
			role = higherRole(role, r.Role)
		}
	}
	if role == "" {
		return "", nil
	}
	// The run that granted it must still hold the surface live: a durable
	// pin can keep a surface unparked after its owning run ended without
	// its exposures dropped, and the run that added the member is gone.
	if live, err := m.owningRunLive(ctx, e); err != nil || !live {
		return "", err
	}
	agent, err := m.surfaceAgent(ctx, e)
	if err != nil {
		return "", err
	}
	f, err := m.memberFacts(ctx, e.TenantID, c.UserID, agent)
	if err != nil {
		return "", err
	}
	view, act := m.sharing.dir.CallerCeiling(ctx, e.TenantID, c.UserID, agent)
	switch {
	case !f.Exists || !f.View || !view:
		return "", nil
	case role == store.WorkspaceRoleParticipant && (!f.Act || !act):
		return store.WorkspaceRoleViewer, nil
	}
	return role, nil
}

// checkRunEntries refuses a share's {kind: run} entries that only the
// owning agent may write, while a run holds the surface (RFC IH §6.10,
// D29): the owner person over HTTP, and anyone on a parked surface, adds no
// run.
func checkRunEntries(e store.WorkspaceExposure, by MemberGrantor, entries []MemberEntry) error {
	for _, en := range entries {
		if en.Kind != store.WorkspaceMemberRun {
			continue
		}
		switch {
		case by.Kind != "run":
			return fmt.Errorf("%w: a run is added as a member only by the agent that opened the surface (Surface op=share)", ErrShareArgument)
		case e.Parked():
			return fmt.Errorf("%w: a parked surface takes no run member: it would end at the park", ErrShareArgument)
		}
	}
	return nil
}

// surfaceRun is the run an entry's id names for surface e: a child of e's
// owning run carrying that agent_id (the handle the Agent tool gives), else
// the run whose run id it is, in e's tenant. A handle is looked up only
// among the owning run's own children, never across the tenant: another
// user's run that carries the same caller-chosen handle is not found by it.
// A handle two of those children hold live is refused as ambiguous. A run
// id is server-made and names one run; the owner names it on purpose (a
// helper of any user, RFC IH §6.10), and it is held to e's tenant. ok is
// false for none.
func (m *Manager) surfaceRun(ctx context.Context, e store.WorkspaceExposure, id string) (store.Run, bool, error) {
	if e.RunID != "" {
		kids, err := m.store.ListRunsByParentRunID(ctx, e.RunID)
		if err != nil {
			return store.Run{}, false, err
		}
		var found []store.Run
		for _, k := range kids {
			if k.AgentID == id && k.TenantID == e.TenantID && liveRun(k) {
				found = append(found, k)
			}
		}
		switch len(found) {
		case 1:
			return found[0], true, nil
		case 0:
		default:
			return store.Run{}, false, fmt.Errorf("%w: %d live runs carry the handle %q: name the run by its run id", ErrShareArgument, len(found), id)
		}
	}
	run, err := m.store.GetRun(ctx, id)
	var nf *store.ErrNotFound
	switch {
	case errors.As(err, &nf):
		return store.Run{}, false, nil
	case err != nil:
		return store.Run{}, false, err
	}
	return run, run.TenantID == e.TenantID, nil
}

func liveRun(r store.Run) bool { return r.Status == store.RunRunning || r.Status == store.RunQueued }

// owningRunLive reports whether surface e's owning run (e.RunID) is a live
// run of e's tenant. A store fault is an error, so the caller fails closed.
func (m *Manager) owningRunLive(ctx context.Context, e store.WorkspaceExposure) (bool, error) {
	if e.RunID == "" {
		return false, nil
	}
	run, err := m.store.GetRun(ctx, e.RunID)
	var nf *store.ErrNotFound
	switch {
	case errors.As(err, &nf):
		return false, nil
	case err != nil:
		return false, err
	}
	return run.TenantID == e.TenantID && liveRun(run), nil
}

// refuseRunEntry resolves an entry naming a run (by agent_id or run id,
// surfaceRun) to the run id its row keeps, and says why it is refused, ""
// for none: a live run of the surface's tenant, with a user, that is not
// the surface's own, whose user passes the ACL ceiling for the role. One
// answer, member_not_found, for no such run, another tenant's and an ended
// one, so a share is no oracle of runs. The entry is keyed by run id, never
// by the agent_id a caller may choose: a later run reusing that handle
// gains nothing.
func (m *Manager) refuseRunEntry(ctx context.Context, e store.WorkspaceExposure, agent string, en MemberEntry) (string, string, error) {
	run, ok, err := m.surfaceRun(ctx, e, en.ID)
	if err != nil {
		return "", "", err
	}
	if !ok || run.UserID == "" || !liveRun(run) {
		return "", MemberNotFound, nil
	}
	if run.ID == e.RunID {
		return "", "", fmt.Errorf("%w: the run that opened the surface is not a member of it", ErrShareArgument)
	}
	f, err := m.sharing.dir.Member(ctx, e.TenantID, run.UserID, agent)
	if err != nil {
		return "", "", err
	}
	switch {
	case !f.Exists:
		return "", MemberNotFound, nil
	case !f.View || (en.Role == store.WorkspaceRoleParticipant && !f.Act):
		return run.ID, MemberACLDenied, nil
	}
	return run.ID, "", nil
}

// runMemberKeys adds, for each {kind: run} key, the run id its id resolves
// to (surfaceRun): an unshare names a run as a share does, and the row is
// keyed by run id. A handle that resolves to none, or to several, removes
// only an entry of that exact id.
func (m *Manager) runMemberKeys(ctx context.Context, e store.WorkspaceExposure, keys []store.WorkspaceExposureMemberKey) ([]store.WorkspaceExposureMemberKey, error) {
	out := slices.Clone(keys)
	for _, k := range keys {
		if k.Kind != store.WorkspaceMemberRun {
			continue
		}
		run, ok, err := m.surfaceRun(ctx, e, k.MemberID)
		if errors.Is(err, ErrShareArgument) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if ok && run.ID != k.MemberID {
			out = append(out, store.WorkspaceExposureMemberKey{Kind: k.Kind, MemberID: run.ID})
		}
	}
	return out, nil
}

// dropRunMembers removes surface e's {kind: run} entries that no run holding
// it now granted: all of them at its park (D29, keep ""), and an earlier
// owning run's at an adoption or a share (keep, the run holding it now),
// so they stop counting toward max_members (owner ruling 2026-12-16). why
// names the change in the audit. Best effort: runMemberRole admits no
// entry that run did not grant, whatever is left.
func (m *Manager) dropRunMembers(ctx context.Context, e store.WorkspaceExposure, keep, why string) {
	all, err := m.store.WorkspaceExposureMemberList(ctx, e.TenantID, e.ID)
	if err != nil {
		m.log.Warn("cannot read a surface's run members to remove those of a run gone; none of them is admitted", "exposure_id", e.ID, "why", why, "err", err)
		return
	}
	var keys []store.WorkspaceExposureMemberKey
	for _, r := range all {
		if r.Kind == store.WorkspaceMemberRun && (keep == "" || r.GrantedByKind != "run" || r.GrantedBy != keep) {
			keys = append(keys, store.WorkspaceExposureMemberKey{Kind: r.Kind, MemberID: r.MemberID})
		}
	}
	if len(keys) == 0 {
		return
	}
	gone, err := m.store.WorkspaceExposureMemberDelete(ctx, e.TenantID, e.ID, keys)
	if err != nil {
		m.log.Warn("cannot remove the run members of a run gone; none of them is admitted", "exposure_id", e.ID, "why", why, "err", err)
		return
	}
	for _, r := range gone {
		m.recordMember(e, "surface_member_removed", MemberGrantor{Kind: why}, r.Kind, r.MemberID, r.Role)
	}
}

// SetSurfacePresenceEvents sets whether surface id, which the caller found
// to be its owner's, publishes its members' coming and going on input (RFC
// IH §6.8).
func (m *Manager) SetSurfacePresenceEvents(ctx context.Context, tenantID, id string, on bool) error {
	if !m.sharingOn() {
		return ErrSharingOff
	}
	ok, err := m.store.WorkspaceExposureSetPresenceEvents(ctx, tenantID, id, on)
	if err != nil {
		return err
	}
	if !ok {
		return ErrExposureNotFound
	}
	return nil
}

// RecordAgentAct audits one act of agent member a (RFC IH §7): the surface,
// the run that acted and the user it acted for, the node and event, and
// whether it was accepted (the answer's status otherwise).
func (m *Manager) RecordAgentAct(a AgentMember, node, event string, status int) {
	if m.audit == nil {
		return
	}
	_ = m.audit.Record(audit.Event{
		Action: "surface_agent_act", ActorTenant: a.Exposure.TenantID, ActorSubject: a.ActingFor,
		TargetTenant: a.Exposure.TenantID, TargetName: "exposure:" + a.Exposure.ID, TargetSubject: "run:" + a.RunID,
		WorkspaceID: a.Exposure.WorkspaceID, WorkspaceOwnerRunID: a.Exposure.RunID, WorkspaceAccess: a.Role,
		WorkspaceOp: fmt.Sprintf("act %s %s (%s): %d", node, event, a.Via, status),
	}) // best effort: an audit sink that fails does not refuse the act
}

// SurfacePersonRole is subject's role on surface e as of now, for the
// owning run's snapshot as that person (RFC IH D18): owner for e's own
// user, else the role their entries give under the ACL ceiling, "" for
// none.
func (m *Manager) SurfacePersonRole(ctx context.Context, e store.WorkspaceExposure, subject string) (string, error) {
	if subject == e.UserID {
		return store.WorkspaceRoleOwner, nil
	}
	return m.memberRole(ctx, e, subject)
}
