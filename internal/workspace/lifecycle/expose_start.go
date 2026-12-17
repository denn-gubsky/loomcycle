package lifecycle

// A run started by a member's event on a parked persistent surface (RFC IH
// §6.13.4, P4b, D26). When the owner chose on_event start, a participant's
// or the owner's waking event on the parked surface claims ONE start here;
// the server then starts a run of the surface's own agent, as the owner,
// with a fixed prompt, within the owner's admission and budget.
//
// Everything that decides whether a start may happen is on the exposure
// row's persist record, changed only by compare-and-set on that column:
// the start in flight (single-flight) and the starts of the last hour (the
// hourly bound) are read and written together under one compare-and-set,
// so two replicas taking two events at once cannot both start, nor both
// take the hour's last start. A fault reading anything refuses the start;
// the event stays queued either way.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// startClaimTTL is how long a claimed start with no run yet holds the
// surface: a replica that died between the claim and the run's
// registration leaves a claim nobody would clear otherwise.
const startClaimTTL = 5 * time.Minute

// startWindow is the window max_starts_per_hour counts in.
const startWindow = time.Hour

// refusalAuditEvery is how often one surface's refusals for one reason
// are audited, on each replica: every tap of a busy surface is refused,
// and one row a minute says as much as thirty.
const refusalAuditEvery = time.Minute

// maxRefusalAuditKeys bounds what the refusal limiter remembers.
const maxRefusalAuditKeys = 4096

// refusalAudits remembers when each (surface, reason) refusal was last
// audited on this replica, and when it was last refused.
type refusalAudits struct {
	mu   sync.Mutex
	last map[string]refusalSeen
}

// refusalSeen is one key's last audit and last refusal.
type refusalSeen struct{ audited, refused time.Time }

// allow reports whether key's refusal is audited at now, and notes it.
func (a *refusalAudits) allow(key string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r, ok := a.last[key]; ok && now.Sub(r.audited) < refusalAuditEvery {
		r.refused = now
		a.last[key] = r
		return false
	}
	if a.last == nil || len(a.last) >= maxRefusalAuditKeys {
		// Whatever was audited before the window would be audited again
		// anyway.
		next := map[string]refusalSeen{}
		for k, r := range a.last {
			if now.Sub(r.audited) < refusalAuditEvery {
				next[k] = r
			}
		}
		// Still full: more surfaces than it remembers were refused within
		// one window. Forget the half refused least lately rather than
		// grow: a surface still being refused stays held back, and only a
		// forgotten key may be audited once more within its window.
		if len(next) >= maxRefusalAuditKeys {
			next = latestRefused(next, maxRefusalAuditKeys/2)
		}
		a.last = next
	}
	a.last[key] = refusalSeen{audited: now, refused: now}
	return true
}

// latestRefused is the n keys of last refused most lately.
func latestRefused(last map[string]refusalSeen, n int) map[string]refusalSeen {
	keys := make([]string, 0, len(last))
	for k := range last {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(x, y string) int { return last[y].refused.Compare(last[x].refused) })
	out := make(map[string]refusalSeen, n)
	for _, k := range keys[:min(n, len(keys))] {
		out[k] = last[k]
	}
	return out
}

// The reasons a start is refused (audited as surface_start_refused).
const (
	StartRefusedBusy        = "busy"         // a start is in flight, or its run is live
	StartRefusedHourly      = "hourly_bound" // max_starts_per_hour reached
	StartRefusedOwnerGone   = "owner_gone"   // the owner can no longer sign in
	StartRefusedNoStarter   = "no_starter"   // no identity to start the run as is recorded
	StartRefusedHeld        = "workspace_held"
	StartRefusedUnavailable = "unavailable" // a fault reading the surface, its owner or its workspace
	StartRefusedWorkspace   = "workspace_unavailable"
)

// StartRefusal is a start a member's event asked for and did not get: the
// event stays queued for the run that adopts the surface.
type StartRefusal struct {
	Reason string
	Err    error
}

func (r *StartRefusal) Error() string {
	if r.Err != nil {
		return "the surface's run was not started (" + r.Reason + "): " + r.Err.Error()
	}
	return "the surface's run was not started (" + r.Reason + ")"
}

func (r *StartRefusal) Unwrap() error { return r.Err }

// SurfaceStart is a start claimed on a parked surface: whom, what and for
// whom the caller starts. Everything in it comes from the exposure row and
// its record, never from the event that claimed it but TriggeredBy, the
// authenticated subject who posted it.
type SurfaceStart struct {
	TenantID, UserID        string
	ExposureID, WorkspaceID string
	WorkspaceName, Title    string
	Agent                   string
	Starter                 store.WorkspaceSurfaceStarter
	TriggeredBy             string
	// At names the claim: the later writes on its behalf match it.
	At time.Time
}

// ClaimSurfaceStart claims the one start a waking event by subject by on
// parked surface id of tenantID may cause. ok is false, with no error, when
// the surface wants none: not parked, not on_event start, closed, or
// persistence off. A start the surface wants and may not have now is a
// *StartRefusal, audited. The caller has checked the event came from the
// owner or a participant; the tenant is the caller's.
func (m *Manager) ClaimSurfaceStart(ctx context.Context, tenantID, id, by string) (SurfaceStart, bool, error) {
	if !m.persist.Enabled || by == "" {
		return SurfaceStart{}, false, nil
	}
	for range 4 {
		e, err := m.store.WorkspaceExposureGet(ctx, tenantID, id)
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return SurfaceStart{}, false, nil
		}
		if err != nil {
			return SurfaceStart{}, false, m.refuseStart(store.WorkspaceExposure{TenantID: tenantID, ID: id}, by, StartRefusedUnavailable, err)
		}
		rec, ok := store.ParsePersist(e.Persist)
		if !e.Live() || e.TenantID != tenantID || !e.Parked() || !ok || rec.OnEvent != store.SurfaceOnEventStart {
			return SurfaceStart{}, false, nil
		}
		st, why, err := m.startable(ctx, e, rec, by)
		if why != "" {
			return SurfaceStart{}, false, m.refuseStart(e, by, why, err)
		}
		next := rec
		next.Starting = &store.WorkspaceSurfaceStarting{At: st.At, By: by}
		next.Starts = append(recentStarts(rec.Starts, st.At), st.At)
		won, err := m.casPersist(ctx, e, next)
		if err != nil {
			return SurfaceStart{}, false, m.refuseStart(e, by, StartRefusedUnavailable, err)
		}
		if won {
			return st, true, nil
		}
		// Another write to the record came first (another replica's claim,
		// the owner's change): read it again and decide on what it is now.
	}
	return SurfaceStart{}, false, m.refuseStart(store.WorkspaceExposure{TenantID: tenantID, ID: id}, by, StartRefusedBusy, errors.New("the surface's record kept changing"))
}

// startable checks parked surface e, whose record rec says start, may start
// a run for by's event now, and returns the start it would claim. why is
// the refusal's reason, "" when it may; err the fault behind an
// unavailable one.
func (m *Manager) startable(ctx context.Context, e store.WorkspaceExposure, rec store.WorkspaceSurfacePersist, by string) (SurfaceStart, string, error) {
	// The owner must still be able to sign in: a run as an owner who is
	// gone is never started (the page closes at the next sweep).
	if gone, err := m.ownerGone(ctx, e); err != nil {
		return SurfaceStart{}, StartRefusedUnavailable, err
	} else if gone {
		return SurfaceStart{}, StartRefusedOwnerGone, nil
	}
	// A starter that is not the owner's own (a record written before this
	// check, or edited) is no starter.
	if ownerStarter(rec.Starter, e.TenantID, e.UserID) == nil {
		return SurfaceStart{}, StartRefusedNoStarter, nil
	}
	r, err := m.store.WorkspaceGet(ctx, e.TenantID, e.WorkspaceID)
	var nf *store.ErrNotFound
	switch {
	case errors.As(err, &nf):
		return SurfaceStart{}, StartRefusedWorkspace, nil
	case err != nil:
		return SurfaceStart{}, StartRefusedUnavailable, err
	case r.TenantID != e.TenantID || r.UserID != e.UserID || r.Lifetime != store.WorkspaceLifetimeDurable:
		return SurfaceStart{}, StartRefusedWorkspace, nil
	case r.OwnerKind != store.WorkspaceOwnerParked:
		// A run of the owner holds the workspace: it may adopt the surface
		// itself, and a started run could not open the workspace meanwhile.
		return SurfaceStart{}, StartRefusedHeld, nil
	case r.State != store.WorkspaceReady:
		return SurfaceStart{}, StartRefusedWorkspace, nil
	}
	now := m.now().UTC()
	if busy, err := m.startInFlight(ctx, rec.Starting, now); err != nil {
		return SurfaceStart{}, StartRefusedUnavailable, err
	} else if busy {
		return SurfaceStart{}, StartRefusedBusy, nil
	}
	if len(recentStarts(rec.Starts, now)) >= m.persist.MaxStartsPerHour {
		return SurfaceStart{}, StartRefusedHourly, nil
	}
	return SurfaceStart{TenantID: e.TenantID, UserID: e.UserID, ExposureID: e.ID, WorkspaceID: e.WorkspaceID,
		WorkspaceName: r.Name, Title: e.Title, Agent: rec.Agent, Starter: *rec.Starter, TriggeredBy: by, At: now}, "", nil
}

// startInFlight reports whether start s still holds the surface at now: a
// claim whose run has not registered yet, within startClaimTTL, or a run
// that has not ended. A run no longer in the store has ended.
func (m *Manager) startInFlight(ctx context.Context, s *store.WorkspaceSurfaceStarting, now time.Time) (bool, error) {
	if s == nil {
		return false, nil
	}
	if s.RunID == "" {
		return now.Sub(s.At) < startClaimTTL, nil
	}
	run, err := m.store.GetRun(ctx, s.RunID)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !store.IsTerminalRunStatus(run.Status), nil
}

// recentStarts is starts within startWindow before now.
func recentStarts(starts []time.Time, now time.Time) []time.Time {
	var out []time.Time
	for _, t := range starts {
		if now.Sub(t) < startWindow {
			out = append(out, t)
		}
	}
	return out
}

// SurfaceStartRegistered records st's run once it has one, and audits the
// start (surface_run_started, triggered_by the subject whose event caused
// it). A record that no longer holds st's claim is left alone.
func (m *Manager) SurfaceStartRegistered(ctx context.Context, st SurfaceStart, runID string) {
	m.recordStart(st, "surface_run_started", runID, "")
	err := m.updateClaim(ctx, st, func(s *store.WorkspaceSurfaceStarting) *store.WorkspaceSurfaceStarting {
		s.RunID = runID
		return s
	})
	if err != nil {
		// The claim then holds the surface for startClaimTTL, not for the
		// run's life: past it a further event may start a second run while
		// this one has not adopted.
		m.log.Warn("cannot record the run a surface's start began", "exposure_id", st.ExposureID, "run_id", runID, "err", err)
	}
}

// SurfaceStartRefused lets st's claim go after the run was refused before
// it began (the owner's budget, admission, the agent), and audits why. The
// start still counts against the hour: a refusal costs an admission's work.
func (m *Manager) SurfaceStartRefused(ctx context.Context, st SurfaceStart, reason string) {
	m.recordStart(st, "surface_start_refused", "", reason)
	if err := m.updateClaim(ctx, st, func(*store.WorkspaceSurfaceStarting) *store.WorkspaceSurfaceStarting { return nil }); err != nil {
		m.log.Warn("cannot release a refused surface start; it holds the surface until it lapses", "exposure_id", st.ExposureID, "err", err)
	}
}

// updateClaim rewrites st's claim on the record by compare-and-set, while
// the record still holds it.
func (m *Manager) updateClaim(ctx context.Context, st SurfaceStart, next func(*store.WorkspaceSurfaceStarting) *store.WorkspaceSurfaceStarting) error {
	for range 4 {
		e, err := m.store.WorkspaceExposureGet(ctx, st.TenantID, st.ExposureID)
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return nil
		}
		if err != nil {
			return err
		}
		rec, ok := store.ParsePersist(e.Persist)
		if !e.Live() || !ok || rec.Starting == nil || !rec.Starting.At.Equal(st.At) || rec.Starting.By != st.TriggeredBy {
			return nil
		}
		claim := *rec.Starting
		rec.Starting = next(&claim)
		won, err := m.casPersist(ctx, e, rec)
		if err != nil || won {
			return err
		}
	}
	return fmt.Errorf("%w: the surface's record kept changing", ErrNotReady)
}

// recordAdopter records adopting run o's identity as whom a member's event
// starts runs as, and ends a start in flight: the run that adopted is the
// one it was for, or a run that made it moot.
func (m *Manager) recordAdopter(ctx context.Context, e store.WorkspaceExposure, o Owner) (store.WorkspaceExposure, error) {
	return m.writePersist(ctx, e, func(cur store.WorkspaceSurfacePersist, had bool) (*store.WorkspaceSurfacePersist, error) {
		if !had {
			return nil, nil
		}
		cur.Starter = ownerStarter(o.Starter, e.TenantID, e.UserID)
		cur.Starting = nil
		return &cur, nil
	}, "run "+o.RunID, o.UserID)
}

// casPersist writes rec over e's record by compare-and-set.
func (m *Manager) casPersist(ctx context.Context, e store.WorkspaceExposure, rec store.WorkspaceSurfacePersist) (bool, error) {
	b, err := json.Marshal(rec)
	if err != nil {
		return false, err
	}
	text := string(b)
	return m.store.WorkspaceExposureSetPersist(ctx, e.TenantID, e.ID, e.Persist, &text, 0)
}

// ownerStarter is s as a record may keep it for the surface of user in
// tenantID: a copy when it is that user's own standing — its access-control
// set is the owner's, and the user's own credentials were not withheld (a
// run without them could not reopen the durable workspace) — else nil. A
// run an operator, the legacy token or a trigger's author started for the
// user carries the caller's set and bits, which a member's tap must never
// run under; nor does a capture that names no subject at all.
func ownerStarter(s *store.WorkspaceSurfaceStarter, tenantID, user string) *store.WorkspaceSurfaceStarter {
	if s == nil || s.NoUserScope || user == "" || s.ACLSubject != user || s.ACLTenantID != tenantID {
		return nil
	}
	c := *s
	return &c
}

// refuseStart audits a refused start and returns it.
func (m *Manager) refuseStart(e store.WorkspaceExposure, by, reason string, err error) error {
	m.recordStart(SurfaceStart{TenantID: e.TenantID, UserID: e.UserID, ExposureID: e.ID, WorkspaceID: e.WorkspaceID, TriggeredBy: by},
		"surface_start_refused", "", reason)
	if err != nil {
		m.log.Warn("a surface's start was refused on a fault", "exposure_id", e.ID, "reason", reason, "err", err)
	}
	return &StartRefusal{Reason: reason, Err: err}
}

// recordStart writes a start's audit event: the subject whose event caused
// it as the actor (triggered_by), the owner as the target, the started run
// and the refusal's reason when there are.
func (m *Manager) recordStart(st SurfaceStart, action, runID, reason string) {
	if m.audit == nil {
		return
	}
	if action == "surface_start_refused" && !m.startAudits.allow(st.ExposureID+"\x00"+reason, m.now()) {
		return
	}
	_ = m.audit.Record(audit.Event{
		Action: action, ActorTenant: st.TenantID, ActorSubject: st.TriggeredBy,
		TargetTenant: st.TenantID, TargetName: "exposure:" + st.ExposureID, TargetSubject: "user:" + st.UserID,
		WorkspaceID: st.WorkspaceID, WorkspaceOwnerRunID: runID, WorkspaceAccess: reason, WorkspaceOp: "triggered_by " + st.TriggeredBy,
	}) // best effort: an audit sink that fails does not refuse the start
}
