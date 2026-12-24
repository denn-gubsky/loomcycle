package builtin

// surface_agents.go — an agent as a member of a surface another run opened
// (RFC IH P3, §6.10, D13, D29).
//
// A run whose agent holds workspace.surface_join names the surface by its
// exposure id and uses three ops, each through one gate
// (lifecycle.Manager.AdmitAgent, read afresh on every call):
//
//   - op=state {surface}: the tree as its user sees it, in the agent's role,
//     fenced as untrusted (another agent wrote it), and with with_data the
//     data model;
//   - op=act {surface, node, name, value?, seen_rev?}: a gesture, checked
//     and published by the core's own intake as a person's is, as the agent
//     (_agent:<run>) for its user, within its user's bounds;
//   - op=await {surface, after_view?, timeout_s?}: wait until the surface
//     as it sees it changes, re-admitted as it waits, at most
//     surfaceAwaitPerRun at once for one run.
//
// It never gets the page, the frame, the workspace's files or channels, the
// members or who is present, and it never renders: only the owning agent
// does (D13).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fence"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
)

// SurfaceAgentActor checks and publishes an agent member's act through the
// core's intake: the HTTP server's SurfaceAgentAct.
type SurfaceAgentActor interface {
	SurfaceAgentAct(ctx context.Context, m lifecycle.AgentMember, raw []byte) workspacelink.Answer
}

// The bounds of op=await.
const (
	surfaceAwaitDefault = 60 * time.Second
	surfaceAwaitMax     = 600 * time.Second
	// surfaceAwaitPoll is how often a wait reads the surface, as a page's
	// stream does.
	surfaceAwaitPoll = 500 * time.Millisecond
	// surfaceAwaitRecheck is how often a wait is admitted again, as a
	// member's stream is: a revoke or a demotion ends it within this.
	surfaceAwaitRecheck = 5 * time.Second
	// surfaceAwaitPerRun bounds one run's concurrent waits on this replica:
	// each holds a poll loop and its reads.
	surfaceAwaitPerRun = 4
)

// agentMemberOp reports whether in is an agent member's op: act and await
// always, state when it names a surface.
func agentMemberOp(in surfaceInput) bool {
	return in.Op == "act" || in.Op == "await" || (in.Op == "state" && in.Surface != "")
}

// checkSurfaceTarget holds an op to what it addresses: an agent member's op
// a surface by its exposure id and never a workspace, every other op but
// designs a workspace of the run's own.
func checkSurfaceTarget(in surfaceInput) error {
	ws, sf := strings.TrimSpace(in.Workspace) != "", strings.TrimSpace(in.Surface) != ""
	switch {
	case agentMemberOp(in) && ws:
		return fmt.Errorf("%s with surface takes no workspace: the surface is another run's, named by its exposure id", in.Op)
	case agentMemberOp(in) && !sf:
		return fmt.Errorf("%s needs surface, the exposure id of the surface you join", in.Op)
	case !agentMemberOp(in) && !ws && in.Op != "designs":
		return fmt.Errorf("%s needs workspace", in.Op)
	}
	return nil
}

// agentOp is every agent member's op: the grant, the switches, the run, and
// the one gate, then the op.
func (s *Surface) agentOp(ctx context.Context, pol tools.WorkspacePolicyValue, in surfaceInput) tools.Result {
	if in.WithMembers {
		// The members and who is present are the owning agent's alone (D12).
		return workspaceRefusal("invalid_argument", "with_members is the owning agent's: an agent member never reads the members or who is present")
	}
	if !pol.SurfaceJoin {
		return workspaceRefusal("not_granted", "this agent's workspace grant does not allow acting on surfaces other runs opened (workspace.surface_join)")
	}
	if !s.Config.Enabled {
		return workspaceRefusal("surface_off", "this runtime does not let agents use surfaces (workspace.surface.enabled is off)")
	}
	if s.Workspace == nil || s.Workspace.Manager == nil {
		return workspaceRefusal("workspaces_off", "this runtime serves no workspaces (workspace.mode is off)")
	}
	if !s.Workspace.Manager.SharingLimits().Enabled {
		return workspaceRefusal("sharing_off", lifecycle.ErrSharingOff.Error())
	}
	if tools.RunID(ctx) == "" {
		return workspaceRefusal("no_run", "an agent member is a run, and this call has none")
	}
	m, refusal, ok := s.admitAgent(ctx, pol, in.Surface)
	if !ok {
		return refusal
	}
	switch in.Op {
	case "act":
		return s.agentAct(ctx, m, in)
	case "await":
		return s.agentAwait(ctx, pol, m, in)
	}
	return s.agentState(m, in.WithData, false)
}

// admitAgent is the one gate (lifecycle.AdmitAgent) for the run in ctx,
// with its answer as the tool's: one not_found for every surface it may not
// act on, whatever the reason, and a store fault as itself (fail closed).
func (s *Surface) admitAgent(ctx context.Context, pol tools.WorkspacePolicyValue, id string) (lifecycle.AgentMember, tools.Result, bool) {
	ident := tools.RunIdentity(ctx)
	m, err := s.Workspace.Manager.AdmitAgent(ctx, lifecycle.AgentCaller{TenantID: ident.TenantID, UserID: ident.UserID,
		RunID: tools.RunID(ctx), Join: pol.SurfaceJoin}, id)
	switch {
	case errors.Is(err, lifecycle.ErrExposureNotFound):
		return m, workspaceRefusal("not_found", "no surface you may act on has this id: it is closed, or neither your user nor your run is a member of it"), false
	case err != nil:
		return m, workspaceRefusal("unavailable", "the surface could not be read: try again"), false
	}
	return m, tools.Result{}, true
}

// agentView is surface e's tree as agent member m sees it.
func agentView(m lifecycle.AgentMember, e store.WorkspaceExposure) (fluid.Tree, error) {
	t, err := fluid.ParseTree([]byte(*e.FluidTree))
	if err != nil {
		return fluid.Tree{}, err
	}
	if err := fluid.HideSources(t); err != nil {
		return fluid.Tree{}, err
	}
	return fluid.VisibleTree(t, fluid.Viewer{Subject: m.ActingFor, Role: m.Role, Groups: m.Groups}), nil
}

// agentState is op=state for an agent member: the surface as its user sees
// it in the agent's role. The tree is another agent's text, so it comes
// fenced as untrusted, as the data model does with withData.
func (s *Surface) agentState(m lifecycle.AgentMember, withData, changed bool) tools.Result {
	e := m.Exposure
	view, err := agentView(m, e)
	if err != nil {
		return workspaceRefusal("internal", "the surface's stored tree is unreadable")
	}
	out := map[string]any{"surface": e.ID, "rev": view.Rev, "role": m.Role, "acting_for": m.ActingFor, "via": m.Via,
		"tree": fencedJSON(view.Root), "away": e.Parked(), "view": agentViewToken(view, e)}
	if changed {
		out["changed"] = true
	}
	if withData {
		d, refusal, ok := readData(e)
		if !ok {
			return refusal
		}
		out["data_rev"] = d.Rev
		out["data"] = fencedData(d)
	}
	return workspaceOK(out)
}

// agentAct is op=act: the gesture handed to the core's intake, which checks
// and publishes it as a person's gesture is, and audited.
func (s *Surface) agentAct(ctx context.Context, m lifecycle.AgentMember, in surfaceInput) tools.Result {
	if s.Actor == nil {
		return workspaceRefusal("link_off", "this runtime takes no agent member's acts (workspace.link is off)")
	}
	if in.Node == "" || in.Name == "" {
		return workspaceRefusal("invalid_argument", "act needs node and name, as op=state with surface shows them")
	}
	body := map[string]any{"node": in.Node, "name": in.Name}
	if len(in.Value) > 0 {
		body["value"] = in.Value
	}
	if in.SeenRev != nil {
		body["seen_rev"] = *in.SeenRev
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return workspaceRefusal("invalid_argument", err.Error())
	}
	if len(raw) > fluid.MaxCommandBytes {
		return workspaceRefusal("invalid_argument", fmt.Sprintf("the act is over %d bytes", fluid.MaxCommandBytes))
	}
	a := s.Actor.SurfaceAgentAct(ctx, m, raw)
	s.Workspace.Manager.RecordAgentAct(m, in.Node, in.Name, a.Status)
	var ans map[string]any
	if json.Unmarshal(a.Body, &ans) != nil {
		ans = map[string]any{}
	}
	if a.Status != http.StatusAccepted {
		class, _ := ans["error"].(string)
		detail, _ := ans["detail"].(string)
		if class == "" {
			class = "refused"
		}
		if a.RetryAfter > 0 {
			detail = fmt.Sprintf("%s (retry after %d s)", detail, a.RetryAfter)
		}
		return workspaceRefusal(class, detail)
	}
	out := map[string]any{"surface": m.Exposure.ID, "accepted": true, "acting_for": m.ActingFor}
	for _, k := range []string{"id", "reaction", "claim"} {
		if v, ok := ans[k]; ok {
			out[k] = v
		}
	}
	if m.Exposure.Parked() {
		out["queued"] = true
	}
	return workspaceOK(out)
}

// agentAwait is op=await: wait until the surface as the agent sees it
// differs from after_view (a view op=state or op=await with surface
// answered; default: what it sees now), it closes, or timeout_s passes.
// It reads the surface as a member's stream does and is admitted again as
// often, so a revoke or a demotion ends the wait (not_found) or narrows
// what it sees. A change only to what the agent cannot see never ends it:
// the view is of what it sees, never the stored revision, which counts
// hidden changes too.
func (s *Surface) agentAwait(ctx context.Context, pol tools.WorkspacePolicyValue, m lifecycle.AgentMember, in surfaceInput) tools.Result {
	timeout := surfaceAwaitDefault
	if in.TimeoutS != nil {
		timeout = time.Duration(*in.TimeoutS) * time.Second
		if *in.TimeoutS < 0 || timeout > surfaceAwaitMax {
			return workspaceRefusal("invalid_argument", fmt.Sprintf("timeout_s is 0 to %d seconds", int(surfaceAwaitMax/time.Second)))
		}
	}
	run := tools.RunID(ctx)
	if !s.awaits.take(run, surfaceAwaitPerRun) {
		return workspaceRefusal("too_many_waits", fmt.Sprintf("this run already waits on surfaces %d times at once: let one end first", surfaceAwaitPerRun))
	}
	defer s.awaits.give(run)
	view, err := agentView(m, m.Exposure)
	if err != nil {
		return workspaceRefusal("internal", "the surface's stored tree is unreadable")
	}
	key := agentViewToken(view, m.Exposure)
	// The stored root last read, and its revision: as a person's stream
	// (hiddenOnlyChange), a revision that changed no node at all is
	// everyone's, while one that changed only what is hidden is absorbed.
	lastWhole, lastRev := storedRootJSON(m.Exposure), view.Rev
	if in.AfterView != "" && in.AfterView != key {
		// What the agent sees now is not what it last read.
		return s.agentState(m, in.WithData, true)
	}
	poll, recheck := s.awaitPoll, s.awaitRecheck
	if poll <= 0 {
		poll = surfaceAwaitPoll
	}
	if recheck <= 0 {
		recheck = surfaceAwaitRecheck
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(poll)
	defer tick.Stop()
	admitted := time.Now()
	closed := workspaceOK(map[string]any{"surface": m.Exposure.ID, "closed": true})
	for {
		select {
		case <-ctx.Done():
			return workspaceRefusal("cancelled", "the wait ended with the run's call")
		case <-deadline.C:
			return workspaceOK(map[string]any{"surface": m.Exposure.ID, "rev": view.Rev, "view": key, "timed_out": true})
		case <-tick.C:
		}
		cur, err := s.Workspace.Manager.ExposureState(ctx, m.Exposure.TenantID, m.Exposure.UserID, m.Exposure.ID)
		if err != nil && !errors.Is(err, lifecycle.ErrExposureNotFound) {
			return workspaceRefusal("unavailable", "the surface could not be read: try again")
		}
		// A surface that closed is answered closed, whatever the recheck
		// below would say of it.
		if err != nil || !cur.Live() || cur.FluidTree == nil {
			return closed
		}
		if time.Since(admitted) >= recheck {
			next, refusal, ok := s.admitAgent(ctx, pol, m.Exposure.ID)
			if !ok {
				// It may have closed since cur was read, which the gate
				// answers as a surface that never was.
				e, err := s.Workspace.Manager.ExposureState(ctx, m.Exposure.TenantID, m.Exposure.UserID, m.Exposure.ID)
				if errors.Is(err, lifecycle.ErrExposureNotFound) || err == nil && !e.Live() {
					return closed
				}
				return refusal
			}
			m, admitted = next, time.Now()
		} else {
			cur.MemberRole = m.Role
			m.Exposure = cur
		}
		if view, err = agentView(m, m.Exposure); err != nil {
			return workspaceRefusal("internal", "the surface's stored tree is unreadable")
		}
		if agentViewToken(view, m.Exposure) != key {
			return s.agentState(m, in.WithData, true)
		}
		whole := storedRootJSON(m.Exposure)
		if whole == lastWhole && view.Rev != lastRev {
			// The same tree sent again: a revision of everyone's.
			return s.agentState(m, in.WithData, true)
		}
		lastWhole, lastRev = whole, view.Rev
	}
}

// agentViewToken names what an agent member sees of the surface, without
// the revision: a hash of its view of the tree and whether it is parked. A
// change hidden from it keeps the token, so the token tells it nothing of
// what it cannot see.
func agentViewToken(view fluid.Tree, e store.WorkspaceExposure) string {
	b, _ := json.Marshal(view.Root)
	sum := sha256.Sum256(fmt.Appendf(nil, "%t\x00%s", e.Parked(), b))
	return hex.EncodeToString(sum[:12])
}

// storedRootJSON is the JSON of e's stored root, the whole tree with no
// view applied and no revision; "" when it does not read.
func storedRootJSON(e store.WorkspaceExposure) string {
	if e.FluidTree == nil {
		return ""
	}
	t, err := fluid.ParseTree([]byte(*e.FluidTree))
	if err != nil {
		return ""
	}
	b, _ := json.Marshal(t.Root)
	return string(b)
}

// awaitSlots bounds each run's concurrent op=await on this replica.
type awaitSlots struct {
	mu   sync.Mutex
	runs map[string]int
}

// take holds one of run's waits, false when it holds max already.
func (a *awaitSlots) take(run string, max int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.runs == nil {
		a.runs = map[string]int{}
	}
	if a.runs[run] >= max {
		return false
	}
	a.runs[run]++
	return true
}

// give returns one of run's waits.
func (a *awaitSlots) give(run string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.runs[run] <= 1 {
		delete(a.runs, run)
		return
	}
	a.runs[run]--
}

// fencedJSON is v as one block fenced as untrusted (fencedData's shape).
func fencedJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		b = []byte("null")
	}
	body := fence.EscapeUntrusted(string(b))
	return fmt.Sprintf("<%s>\n%s\n</%s>", surfaceDataKind, body, surfaceDataKind)
}
