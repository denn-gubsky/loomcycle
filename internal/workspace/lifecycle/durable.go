package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/egress"
)

// Durable workspaces (RFC GW §4.2, P12 plan §3.2). A durable workspace is
// kept under its tenant, its user and its name past the run that opened it.
// Its release parks it: the pin ends, what runs in it ends, its files stay.
// A later run of the same user opens it again by name and lifetime and is
// pinned to it; two runs never hold it at once, since the pin is a
// compare-and-set on the row. A parked row's owner key is no run id, so no
// run-keyed read reaches it until it is pinned again.

// DurableLimits is workspace.durable.
type DurableLimits struct {
	Enabled    bool
	MaxPerUser int
}

// The errors durable workspaces add.
var (
	// ErrDurableOff: workspace.durable is off.
	ErrDurableOff = errors.New("durable workspaces are off here (workspace.durable.enabled)")
	// ErrDurableNoUser: a run with no user keeps no durable workspace.
	ErrDurableNoUser = errors.New("a durable workspace is kept under its user, and this run has none")
	// ErrDurableLost: the durable workspace's worker is away.
	ErrDurableLost = errors.New("the durable workspace's worker is away; discard it with release {discard: true}, or try again when the worker is back")
	// ErrDurableGrant: the run's grant does not cover what the workspace was
	// opened with (its engine or its routes).
	ErrDurableGrant = errors.New("this agent's workspace grant does not cover the durable workspace")
	// ErrDurableOverMCP: no workspace opened over the MCP server is durable
	// (RFC GW P12 ruling Q3: it keeps D-P9-1's release rule).
	ErrDurableOverMCP = errors.New("durable workspaces are opened inside a run; over the MCP server a workspace ends by the session's release rule")
	// ErrDurableTemplate: a template is only for a new workspace.
	ErrDurableTemplate = errors.New("a template is for a new workspace; this durable workspace exists already (open it without template)")
)

// HeldError: another live run of the user holds the durable workspace.
type HeldError struct {
	Name, AgentID string
}

func (e *HeldError) Error() string {
	return fmt.Sprintf("the durable workspace %q is held by another run of your user (agent %s); it is free again when that run releases it or ends", e.Name, e.AgentID)
}

// SetDurable sets workspace.durable. Boot wiring only.
func (m *Manager) SetDurable(l DurableLimits) { m.durable = l }

// openDurable opens the user's durable workspace of req.Name: made new,
// returned when this run holds it, or pinned to this run when parked or
// held by a run that has ended.
func (m *Manager) openDurable(ctx context.Context, o Owner, req OpenRequest) (store.WorkspaceRow, error) {
	switch {
	case !m.durable.Enabled:
		return store.WorkspaceRow{}, ErrDurableOff
	case o.IsPrincipal():
		return store.WorkspaceRow{}, ErrDurableOverMCP
	case o.UserID == "":
		return store.WorkspaceRow{}, ErrDurableNoUser
	}
	// A run that outlived its user takes no durable workspace of the
	// subject, a user's made again under it included (RFC IH §6.13.5).
	if err := m.ownerAlive(ctx, o); err != nil {
		return store.WorkspaceRow{}, err
	}
	// A few rounds: each loses only to another call that moved the row.
	for range 4 {
		r, err := m.store.WorkspaceGetDurable(ctx, o.TenantID, o.UserID, req.Name)
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			// A takeover asked for a git workspace that is gone: never
			// answer it with a new general one.
			if req.GitTakeover != nil && req.Git == nil {
				return store.WorkspaceRow{}, ErrNotFound
			}
			row, err := m.openNewDurable(ctx, o, req)
			if errors.Is(err, errDurableRace) {
				continue
			}
			return row, err
		}
		if err != nil {
			return store.WorkspaceRow{}, err
		}
		// A git open is answered only with a git workspace of the same
		// repository, as a repeated ephemeral open is; an open without
		// repo reopens the user's workspace of the name, whatever it is.
		if req.Git != nil && (r.Git == nil || r.Git.URL != req.Git.URL) {
			return store.WorkspaceRow{}, fmt.Errorf("%w: your durable %q is another kind of workspace, or on another repository", ErrNameTaken, req.Name)
		}
		switch {
		case r.OwnerKind == store.WorkspaceOwnerRun && r.OwnerRunID == o.RunID:
			if r.State != store.WorkspaceReady {
				return store.WorkspaceRow{}, fmt.Errorf("%w: %q is %s", ErrNotReady, req.Name, r.State)
			}
			return r, nil
		case r.State == store.WorkspaceLost:
			return store.WorkspaceRow{}, ErrDurableLost
		case r.State != store.WorkspaceReady:
			return store.WorkspaceRow{}, fmt.Errorf("%w: %q is %s", ErrNotReady, req.Name, r.State)
		case r.OwnerKind == store.WorkspaceOwnerRun:
			ended, err := m.ownerEnded(ctx, r.OwnerRunID)
			if err != nil {
				return store.WorkspaceRow{}, err
			}
			if !ended {
				return store.WorkspaceRow{}, &HeldError{Name: req.Name, AgentID: r.OwnerAgentID}
			}
			// The sweeper has not parked it yet: park it, then take it.
			if err := m.unpin(ctx, r); err != nil {
				return store.WorkspaceRow{}, err
			}
			continue
		case r.OwnerKind == store.WorkspaceOwnerParked:
			row, err := m.pin(ctx, o, req, r)
			if errors.Is(err, errDurableRace) {
				continue
			}
			return row, err
		default:
			return store.WorkspaceRow{}, ErrNotFound
		}
	}
	return store.WorkspaceRow{}, fmt.Errorf("%w: %q kept changing while it was opened; try again", ErrNotReady, req.Name)
}

// errDurableRace: another call moved the row first; read it again.
var errDurableRace = errors.New("durable workspace moved")

// ownerEnded reports whether a pin's run is gone, or ended and not paused
// (a paused run resumes into its workspaces).
func (m *Manager) ownerEnded(ctx context.Context, runID string) (bool, error) {
	run, err := m.store.GetRun(ctx, runID)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if run.PauseState == store.PauseStatePaused || run.PauseState == store.PauseStatePausing {
		return false, nil
	}
	return store.IsTerminalRunStatus(run.Status), nil
}

// openNewDurable makes the user's durable workspace of req.Name, as an
// ephemeral one is made, within the user's durable bound.
func (m *Manager) openNewDurable(ctx context.Context, o Owner, req OpenRequest) (store.WorkspaceRow, error) {
	if _, err := m.Get(ctx, o, req.Name); err == nil {
		return store.WorkspaceRow{}, fmt.Errorf("%w: %q (an ephemeral workspace of this run)", ErrNameTaken, req.Name)
	}
	if err := m.checkDurableLimit(ctx, o); err != nil {
		return store.WorkspaceRow{}, err
	}
	row, err := m.openPlaced(ctx, o, req, store.WorkspaceLifetimeDurable)
	if err != nil {
		// Another call made the user's durable row of this name first.
		if errors.Is(err, ErrNotReady) {
			if _, gerr := m.store.WorkspaceGetDurable(ctx, o.TenantID, o.UserID, req.Name); gerr == nil {
				return store.WorkspaceRow{}, errDurableRace
			}
		}
		return store.WorkspaceRow{}, err
	}
	return row, nil
}

// checkDurableLimit refuses a user at workspace.durable.max_per_user.
func (m *Manager) checkDurableLimit(ctx context.Context, o Owner) error {
	limit := m.durable.MaxPerUser
	if limit <= 0 {
		return nil
	}
	n, err := m.store.WorkspaceCountDurableByUser(ctx, o.TenantID, o.UserID)
	if err != nil {
		return err
	}
	if n >= limit {
		return fmt.Errorf("%w: a user keeps at most %d durable workspaces (workspace.durable.max_per_user); discard one first", ErrLimit, limit)
	}
	return nil
}

// pin pins the parked row r to this run. The run's grant must cover what r
// was opened with, its worker must be attached here, a git workspace's
// forge must let the run's credential in again, and what ran in it before
// is ended first.
func (m *Manager) pin(ctx context.Context, o Owner, req OpenRequest, r store.WorkspaceRow) (store.WorkspaceRow, error) {
	// The query asks for these already; a store that ever got it wrong
	// must not hand one user's workspace to another.
	if r.TenantID != o.TenantID || r.UserID != o.UserID {
		return store.WorkspaceRow{}, ErrNotFound
	}
	if req.Template != nil {
		return store.WorkspaceRow{}, ErrDurableTemplate
	}
	if err := grantCovers(req.Engine, req.Egress, r, req.GitTakeover); err != nil {
		return store.WorkspaceRow{}, err
	}
	if !m.disp.Attached(r.WorkerID, r.TenantID, r.UserID) {
		return store.WorkspaceRow{}, dispatch.ErrWorkerLost
	}
	// RFC ID ruling Q8: before the pin, never after it, so a refusal leaves
	// the row parked and no run-keyed read of this run reaches it.
	if r.Git != nil {
		if err := m.reproveGit(ctx, r, *req.GitTakeover); err != nil {
			return store.WorkspaceRow{}, err
		}
	}
	// Nothing of the last run may still run in it (a park its worker never
	// got). A worker without the op answers unsupported_op: its session
	// then ends when it is next reaped.
	perr := m.park(ctx, r)
	if perr != nil && dispatch.ClassOf(perr) != workspace.ClassUnsupportedOp {
		return store.WorkspaceRow{}, perr
	}
	ok, err := m.store.WorkspacePin(ctx, r.TenantID, r.ID, r.OwnerRunID, store.WorkspaceOwner{RunID: o.RunID, AgentID: o.AgentID, RootRunID: o.RootRunID})
	var conflict *store.ErrConflict
	if errors.As(err, &conflict) {
		return store.WorkspaceRow{}, fmt.Errorf("%w: %q", ErrNameTaken, req.Name)
	}
	if err != nil {
		return store.WorkspaceRow{}, err
	}
	if !ok {
		return store.WorkspaceRow{}, errDurableRace
	}
	cur, err := m.store.WorkspaceGet(ctx, r.TenantID, r.ID)
	if err != nil {
		return store.WorkspaceRow{}, err
	}
	if err := m.checkLimits(ctx, o); err != nil {
		m.unpinRefused(ctx, cur, o.RunID)
		return store.WorkspaceRow{}, err
	}
	// A parked workspace takes no place on its worker. This open takes one,
	// and the worker answers at_capacity when it has none: it decides under
	// the lock its new workspaces are made under, so a reopen and an open
	// racing never both take the last place. It names no quota, so the
	// workspace keeps its own. A worker that cannot park marks nothing, and
	// has nothing to take back.
	if perr == nil {
		if err := m.disp.OpenWith(ctx, cur.TenantID, cur.UserID, cur.WorkerID, cur.ID, workspace.OpenArgs{}); err != nil {
			if dispatch.ClassOf(err) != workspace.ClassAtCapacity {
				m.reparkRefused(ctx, cur)
			}
			m.unpinRefused(ctx, cur, o.RunID)
			return store.WorkspaceRow{}, err
		}
	}
	return cur, nil
}

// reparkTimeout bounds reparkRefused.
const reparkTimeout = 10 * time.Second

// reparkRefused parks r on its worker again after an open that failed without
// the worker's refusal: it may have put the workspace back in use, which
// would go on taking a place. Before the pin ends, so it never parks what the
// next run has pinned.
func (m *Manager) reparkRefused(ctx context.Context, r store.WorkspaceRow) {
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reparkTimeout)
	defer cancel()
	if err := m.park(pctx, r); err != nil {
		m.log.Warn("cannot park a workspace whose reopen failed; its next park does", "workspace_id", r.ID, "err", err)
	}
}

// unpinRefused ends the pin runID was just given on r: the run may not hold
// it after all. The caller's ctx may be why, so the pin ends without it.
func (m *Manager) unpinRefused(ctx context.Context, r store.WorkspaceRow, runID string) {
	if _, err := m.store.WorkspaceUnpin(context.WithoutCancel(ctx), r.TenantID, r.ID, runID); err != nil {
		m.log.Warn("cannot park a durable workspace a run may not hold", "workspace_id", r.ID, "err", err)
	}
}

// grantCovers refuses a run whose grant does not cover what the durable
// workspace r was made with: its engine (a run held to a more isolating one
// takes none on a weaker engine), its routes (each one the run's grant
// names) and, for a git workspace, its repository and credential reference
// (git). Pinning it and discarding it both ask it, so a run never takes,
// nor destroys, more than its own grant would have made.
func grantCovers(engine string, egress []string, r store.WorkspaceRow, git *GitTakeover) error {
	// A git workspace (RFC GW P11) holds a repository and a credential
	// reference its ops resolve in the run's name. RFC ID ruling Q9: another
	// run of the user takes it over only with the proof the Workspace tool
	// built in that run, for the row's own repository and reference.
	if r.Git != nil || r.Kind == store.WorkspaceKindGit {
		switch {
		case r.Git == nil:
			return fmt.Errorf("%w: it is a git workspace with no repository record", ErrDurableGrant)
		case git == nil:
			return fmt.Errorf("%w: it is a git workspace, and this run has not shown it may reach its repository with the credential it was opened with", ErrDurableGrant)
		case git.URL != r.Git.URL || git.Credential != r.Git.Credential:
			return fmt.Errorf("%w: it is a git workspace of another repository or credential than this run's checks were for", ErrDurableGrant)
		}
	}
	if !engineAccepted(engine, r.Engine) {
		return fmt.Errorf("%w: it runs on the %s engine, and this agent accepts %s only", ErrDurableGrant, r.Engine, engine)
	}
	for _, route := range r.Egress {
		if !slices.Contains(egress, route) {
			return fmt.Errorf("%w: it may reach the network through the route %q, which this agent's grant does not name", ErrDurableGrant, route)
		}
	}
	return nil
}

// engineAccepted reports whether a workspace on engine meets a run's least
// isolating accepted engine (OpenRequest.Engine): "" accepts any.
func engineAccepted(required, engine string) bool {
	return required == "" || required == engine || (required == workspace.EngineHost && engine == workspace.EngineContainer)
}

// unpin parks r: its checkouts, pages and egress counts go as at a release,
// its shares end, its pin ends (a compare-and-set, so a row another call
// moved is left to it), and then what runs in it on the worker ends. The
// worker's park is best effort: a worker away, or one that fails it, is
// parked again by the next pin.
//
// A persistent surface the run holds parks instead of closing (RFC IH
// §6.13.2), before anything else, while the worker can still be read for
// the pictures it copies; it and any surface parked before keep their own
// channels through the park.
func (m *Manager) unpin(ctx context.Context, r store.WorkspaceRow) error {
	if r.OwnerKind != store.WorkspaceOwnerRun {
		return nil
	}
	kept := m.parkSurfaces(ctx, r)
	// Ruling Q4: a checkout does not survive the pin.
	m.checkouts.forget(r.ID)
	// Nor does its program's binding (RFC IO §4.4): a reopen gets a new
	// one, with the next run's authority. Ended again once the pin has
	// moved, as at a removal.
	m.appEnd(r)
	defer m.appEnd(r)
	persistReason := ""
	if !m.persist.Enabled {
		persistReason = SurfacePersistOff
	}
	m.dropExposures(ctx, r, kept, persistReason)
	m.forgetEgress(r.ID)
	ok, err := m.store.WorkspaceUnpin(ctx, r.TenantID, r.ID, r.OwnerRunID)
	if err != nil {
		return err
	}
	if !ok {
		cur, err := m.store.WorkspaceGet(ctx, r.TenantID, r.ID)
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return nil
		}
		if err != nil {
			return err
		}
		if cur.OwnerKind == store.WorkspaceOwnerParked || cur.OwnerRunID != r.OwnerRunID {
			return nil // parked already, or another run's now
		}
		return fmt.Errorf("workspace %s moved during its release", r.ID)
	}
	// Parked, the row names no run and no declaration, so no run reaches
	// its channels: they go now, and the next run declares again (RFC HL
	// P2, ruling 2). Whatever r says of its declaration: another call of
	// the run may have declared after r was read, and the park cleared that
	// one too. A parked surface's own channels stay (RFC IH §6.13.2).
	m.dropChannelsKeeping(ctx, r, kept)
	if m.disp.Attached(r.WorkerID, r.TenantID, r.UserID) {
		if err := m.park(ctx, r); err != nil {
			m.log.Warn("cannot end what runs in a parked workspace; its next pin ends it", "workspace_id", r.ID, "err", err)
		}
	}
	return nil
}

// park asks r's worker to end what runs in it and keep its files.
func (m *Manager) park(ctx context.Context, r store.WorkspaceRow) error {
	_, err := m.disp.Do(ctx, r.WorkerID, dispatch.Request{TenantID: r.TenantID, UserID: r.UserID, WorkspaceID: r.ID, Op: workspace.OpPark})
	return err
}

// ReleaseDiscard removes a workspace, durable or not, as an ephemeral one is
// released (RFC GW §5: release {discard: true}). A persistent surface on it
// closes with it (discarded, RFC IH §6.13.5).
func (m *Manager) ReleaseDiscard(ctx context.Context, r store.WorkspaceRow) error {
	return m.removeWith(ctx, r, SurfaceDiscarded)
}

// DiscardParked removes the user's durable workspace of name that no live
// run holds: a parked one, or one whose run has ended. One a live run holds
// is refused with *HeldError; none, ErrNotFound. engine and egress are the
// run's grant, which must cover what it was made with, as for a pin
// (ErrDurableGrant); git is the run's proof for a git workspace (RFC ID
// ruling Q9), nil for any other. The caller has checked the run's durable
// grant. A discard asks the forge nothing: it only removes.
func (m *Manager) DiscardParked(ctx context.Context, o Owner, name, engine string, egress []string, git *GitTakeover) error {
	if o.IsPrincipal() || o.UserID == "" || !ValidName(name) {
		return ErrNotFound
	}
	if err := m.ownerAlive(ctx, o); err != nil {
		return err
	}
	r, err := m.store.WorkspaceGetDurable(ctx, o.TenantID, o.UserID, name)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	// The query asks for these already; a store that ever got it wrong
	// must not let one user discard another's.
	if r.TenantID != o.TenantID || r.UserID != o.UserID || r.Lifetime != store.WorkspaceLifetimeDurable {
		return ErrNotFound
	}
	if r.OwnerKind == store.WorkspaceOwnerRun && r.OwnerRunID != o.RunID {
		ended, err := m.ownerEnded(ctx, r.OwnerRunID)
		if err != nil {
			return err
		}
		if !ended {
			return &HeldError{Name: name, AgentID: r.OwnerAgentID}
		}
	}
	if err := grantCovers(engine, egress, r, git); err != nil {
		return err
	}
	return m.removeWith(ctx, r, SurfaceDiscarded)
}

// GetDurable returns the user's durable workspace of name, held or parked,
// so the Workspace tool sees what a takeover of it must prove (RFC ID part
// D). None, or an owner with no run user, is ErrNotFound. It grants nothing:
// a pin or a discard asks grantCovers again.
func (m *Manager) GetDurable(ctx context.Context, o Owner, name string) (store.WorkspaceRow, error) {
	if o.IsPrincipal() || o.UserID == "" || !ValidName(name) {
		return store.WorkspaceRow{}, ErrNotFound
	}
	if err := m.ownerAlive(ctx, o); err != nil {
		return store.WorkspaceRow{}, err
	}
	r, err := m.store.WorkspaceGetDurable(ctx, o.TenantID, o.UserID, name)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return store.WorkspaceRow{}, ErrNotFound
	}
	if err != nil {
		return store.WorkspaceRow{}, err
	}
	if r.TenantID != o.TenantID || r.UserID != o.UserID || r.Lifetime != store.WorkspaceLifetimeDurable {
		return store.WorkspaceRow{}, ErrNotFound
	}
	return r, nil
}

// MaxParkedListed bounds ListParked: what one list answers, so a user with
// many durable workspaces (max_per_user 0 is unbounded) costs one answer
// of known size and at most this many run reads.
const MaxParkedListed = 100

// ParkedWorkspace is one of the user's durable workspaces the calling run
// does not hold: parked, or held by another run of the user.
type ParkedWorkspace struct {
	Row store.WorkspaceRow
	// HeldBy is the agent id of the other live run of the user that holds
	// it, as the held refusal of open names it; "" when no live run does.
	HeldBy string
	Held   bool
}

// ListParked returns the user's durable workspaces the run o does not hold,
// ordered by name, at most MaxParkedListed (truncated reports more were
// left out), so a new run sees what it may open again by name. One being
// removed (releasing) is left out. None when durable workspaces are off,
// the owner is the MCP server's principal or has no user: no open could
// reach them, and nil, not an empty list. It grants nothing: the open
// asks everything again.
func (m *Manager) ListParked(ctx context.Context, o Owner) (out []ParkedWorkspace, truncated bool, err error) {
	if !m.durable.Enabled || o.IsPrincipal() || o.UserID == "" {
		return nil, false, nil
	}
	if err := m.ownerAlive(ctx, o); err != nil {
		return nil, false, err
	}
	rows, err := m.store.WorkspaceListDurableByUser(ctx, o.TenantID, o.UserID)
	if err != nil {
		return nil, false, err
	}
	out = []ParkedWorkspace{} // none to show is an empty list, not nil
	for _, r := range rows {
		// The query asks for these already; a store that ever answered
		// wider must not show one user another's workspaces.
		if r.TenantID != o.TenantID || r.UserID != o.UserID || r.Lifetime != store.WorkspaceLifetimeDurable {
			continue
		}
		if r.State == store.WorkspaceReleasing {
			continue
		}
		if r.OwnerKind == store.WorkspaceOwnerRun && r.OwnerRunID == o.RunID {
			continue // the run's own: list's workspaces names it
		}
		if r.OwnerKind != store.WorkspaceOwnerRun && r.OwnerKind != store.WorkspaceOwnerParked {
			continue
		}
		if len(out) == MaxParkedListed {
			return out, true, nil
		}
		p := ParkedWorkspace{Row: r}
		if r.OwnerKind == store.WorkspaceOwnerRun {
			// A run that ended (the sweeper has not parked it yet) holds
			// nothing: the next open takes it, as openDurable does.
			ended, err := m.ownerEnded(ctx, r.OwnerRunID)
			if err != nil {
				return nil, false, err
			}
			if !ended {
				p.Held, p.HeldBy = true, r.OwnerAgentID
			}
		}
		out = append(out, p)
	}
	return out, false, nil
}

// EraseDurable removes every durable workspace of user in tenant, pinned or
// parked, as a discard does (RFC GW P12 ruling Q2: a user's erasure), and
// returns how many are gone, files and row. One whose worker is away is not
// counted: the worker removes the directory at its next attach. One an
// attached worker could not remove is an error. It is the erasure's: no
// grant is asked, the operator's erasure is.
func (m *Manager) EraseDurable(ctx context.Context, tenantID, userID string) (int, error) {
	if tenantID == "" && userID == "" {
		return 0, nil
	}
	// The erasure writes a deletion mark: no admission here may serve a
	// page on an owner check read before it (owner_cache.go).
	m.forgetMarks()
	rows, err := m.store.WorkspaceListDurableByUser(ctx, tenantID, userID)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, r := range rows {
		// The query asks for these already; a store that ever answered
		// wider must not let one user's erasure reach another's.
		if r.TenantID != tenantID || r.UserID != userID || r.Lifetime != store.WorkspaceLifetimeDurable {
			continue
		}
		if err := m.removeWith(ctx, r, SurfaceErased); err != nil {
			errs = append(errs, err)
			continue
		}
		// removeWith leaves the row releasing, with no error, when the
		// directory is not gone yet; only a row that went was removed.
		_, err := m.store.WorkspaceGet(ctx, r.TenantID, r.ID)
		var nf *store.ErrNotFound
		switch {
		case errors.As(err, &nf):
			n++
		case err != nil:
			errs = append(errs, err)
		case m.disp.Attached(r.WorkerID, r.TenantID, r.UserID):
			errs = append(errs, fmt.Errorf("workspace %s: its worker could not remove it; its files are still there and the removal is tried again", r.ID))
		}
	}
	return n, errors.Join(errs...)
}

// GitTakeover is a run's proof that it may take over a durable git
// workspace (RFC ID part D, ruling Q9). The Workspace tool builds it in the
// run, from the row's own repository and credential reference: the agent's
// git_remote, the operator's host list and the user's access-control rules
// let the run fetch the repository, and the reference resolved for this run
// to Username and Token.
type GitTakeover struct {
	// URL and Credential are what the run's checks ran on; a takeover is
	// refused unless both are the row's.
	URL, Credential string
	// Username and Token are what Credential resolved to for this run, for
	// the reopen's check against the forge only. A discard's proof may
	// carry neither: it asks the forge nothing, and the Workspace tool lets
	// it go ahead when the credential no longer resolves (Q9, amended).
	Username, Token string
	// Timeout bounds the reopen's check; 0 is defaultGitOpenTimeout.
	Timeout time.Duration
}

// reproveGit asks the forge again whether the credential the run resolved
// still reads r's repository (RFC ID part D, ruling Q8). The core sends the
// GET of info/refs itself, under a ticket of r's own for that one shape,
// through the git proxy a worker's request takes, so the host checks, the
// pinned dialing and the redirect and header rules are the same. Anything
// but the forge's 200 with a smart advertisement is ErrGitAccess.
func (m *Manager) reproveGit(ctx context.Context, r store.WorkspaceRow, g GitTakeover) error {
	timeout := g.Timeout
	if timeout <= 0 {
		timeout = defaultGitOpenTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tk, err := m.MintGitTicket(GitTicketSpec{Row: r, TTL: timeout, Grant: egress.GitGrant{
		WorkspaceID: r.ID, RepoURL: r.Git.URL, Username: g.Username, Token: g.Token,
		Shapes: []egress.GitShape{egress.GitAdvertiseUpload},
	}})
	if err != nil {
		return err
	}
	defer tk.End()
	resp, err := m.GitEgress(ctx, r, tk.Secret(), egress.GitRequest{Shape: egress.GitAdvertiseUpload})
	if err != nil {
		return fmt.Errorf("%w (%v)", ErrGitAccess, err)
	}
	// The status and type decide; the refs themselves are not wanted, so
	// the body is closed unread.
	_ = resp.Body.Close()
	if resp.Status != http.StatusOK || resp.Header.Get("Content-Type") != gitUploadAdvertisement || !tk.advertised.Load() {
		return ErrGitAccess
	}
	return nil
}

// gitUploadAdvertisement is the type of a smart HTTP upload advertisement:
// a 200 of any other type (a sign-in page) proves nothing.
const gitUploadAdvertisement = "application/x-git-upload-pack-advertisement"
