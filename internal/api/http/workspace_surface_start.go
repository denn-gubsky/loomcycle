package http

// workspace_surface_start.go — a run started by a member's event on a parked
// persistent surface whose owner chose on_event start (RFC IH §6.13.4, P4b,
// D26).
//
// The start is the owner's own run, never the member's:
//   - its agent, tenant and user are the surface's (its record's agent, the
//     row's tenant and owner), read by the claim from the store; the
//     member's request names none of them;
//   - it starts on a fresh context with no principal, so nothing of the
//     member's credential reaches it; it runs as the identity the record
//     captured from the run that held the surface or from the owner
//     (lifecycle.SurfaceStart.Starter), narrowed by that owner's ACL set as
//     it stands now, within the owner's admission (refused, not queued, when
//     the owner has no slot) and the owner's budget;
//   - its prompt is fixed runtime text; what members did reaches the run as
//     fenced channel turns once it adopts the surface.
//
// The claim (one in flight per surface, max_starts_per_hour across every
// replica) is lifecycle.ClaimSurfaceStart's. A refused start leaves the
// event queued, and is audited surface_start_refused with its reason.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
)

// surfaceStarter is what starting a run for a parked surface needs of the
// workspace bookkeeping (lifecycle.Manager).
type surfaceStarter interface {
	ClaimSurfaceStart(ctx context.Context, tenantID, id, by string) (lifecycle.SurfaceStart, bool, error)
	SurfaceStartRegistered(ctx context.Context, st lifecycle.SurfaceStart, runID string)
	SurfaceStartRefused(ctx context.Context, st lifecycle.SurfaceStart, reason string)
}

// What a post's answer says of the run its event asked to start.
const (
	surfaceStartStarted     = "started"     // the run is registered
	surfaceStartStarting    = "starting"    // claimed; not registered within surfaceStartWait
	surfaceStartUnavailable = "unavailable" // refused: the event stays queued
)

// surfaceStartWait bounds how long a post waits to tell its page whether
// the run it asked for started. Admission, the budget and the slot are
// decided before the run registers, so a refusal is nearly always known
// within it.
const surfaceStartWait = 5 * time.Second

// surfaceClaimTimeout bounds the claim's store work, detached from the
// request so a client that leaves never leaves a claim half written.
const surfaceClaimTimeout = 10 * time.Second

// maxSurfaceStartTitle bounds the surface's title as the started run is
// told it, in runes.
const maxSurfaceStartTitle = 200

// mayStartSurfaceRun reports whether person's event on e may start a run
// (D26): the owner's, or a participant's. A viewer's never does (their
// post is refused before this), nor an agent member's (its acts are not
// posted here), nor anything else.
func mayStartSurfaceRun(e store.WorkspaceExposure, p auth.Principal, person workspacelink.SurfacePerson) bool {
	switch person.Role {
	case store.WorkspaceRoleParticipant:
		return e.IsMember() && p.Subject == person.Subject
	case store.WorkspaceRoleOwner, "":
		return !e.IsMember() && p.Subject == e.UserID && person.Subject == e.UserID
	}
	return false
}

// startSurfaceRun claims and starts the run person's waking event on
// parked surface e asks for, and says how it went: "" when the surface
// wants none.
func (s *Server) startSurfaceRun(ctx context.Context, x *exposureHandler, e store.WorkspaceExposure, p auth.Principal, person workspacelink.SurfacePerson) string {
	st, ok := x.x.(surfaceStarter)
	if !ok || !mayStartSurfaceRun(e, p, person) {
		return ""
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), surfaceClaimTimeout)
	defer cancel()
	// The tenant is the caller's (e was read for its principal), the
	// subject the caller's own: nothing else of the request reaches it.
	claim, ok, err := st.ClaimSurfaceStart(cctx, p.TenantID, e.ID, p.Subject)
	if err != nil {
		// A start already in flight, or its run live: the agent is on its
		// way, and this event reaches it with the rest once it adopts.
		var refusal *lifecycle.StartRefusal
		if errors.As(err, &refusal) && refusal.Reason == lifecycle.StartRefusedBusy {
			return surfaceStartStarting
		}
		return surfaceStartUnavailable
	}
	if !ok {
		return ""
	}
	// The owner's standing now, before any admission or charge: the claim
	// read only what the record says.
	starter, why := s.surfaceOwnerStanding(cctx, claim)
	if why != "" {
		st.SurfaceStartRefused(cctx, claim, why)
		return surfaceStartUnavailable
	}
	claim.Starter = starter
	in := surfaceStartInput(claim)
	runCtx := surfaceRunCtx()
	result := make(chan string, 1)
	answer := func(v string) {
		select {
		case result <- v:
		default:
		}
	}
	var mu sync.Mutex
	registered := false
	safego.Go(runCtx, "surface.start", func() {
		// A RunOnce that panicked lets the claim go as a refusal does.
		runErr := errRunGoroutinePanicked
		defer func() {
			mu.Lock()
			started := registered
			mu.Unlock()
			if started {
				// The run's own end is recorded on its row.
				return
			}
			rctx, rcancel := context.WithTimeout(context.Background(), surfaceClaimTimeout)
			defer rcancel()
			st.SurfaceStartRefused(rctx, claim, surfaceStartRefusalReason(runErr))
			answer(surfaceStartUnavailable)
		}()
		runErr = s.surfaceRun(runCtx, in, runner.RunCallbacks{
			OnRegistered: func(_, runID, _, _ string) {
				mu.Lock()
				registered = true
				mu.Unlock()
				rctx, rcancel := context.WithTimeout(context.Background(), surfaceClaimTimeout)
				defer rcancel()
				st.SurfaceStartRegistered(rctx, claim, runID)
				answer(surfaceStartStarted)
			},
		})
	})
	t := time.NewTimer(surfaceStartWait)
	defer t.Stop()
	select {
	case v := <-result:
		return v
	case <-t.C:
		return surfaceStartStarting
	}
}

// The reasons the owner's standing refuses a claimed start.
const (
	surfaceRefusedNoStarter     = "no_starter"
	surfaceRefusedTokenGone     = "owner_token_gone"
	surfaceRefusedOwnerInactive = "owner_inactive"
	surfaceRefusedNotAllowed    = "not_allowed"
	surfaceRefusedUnknownAgent  = "unknown_agent"
	surfaceRefusedUnavailable   = "unavailable"
)

// surfaceOwnerStanding is the identity claim's run starts with, re-derived
// from the owner's standing now, or why there is none (RFC IH P4b):
//   - the recorded access-control owner must be the surface's owner;
//   - a recorded token (a minted one, or a config-declared principal's
//     "cfg:" id) must still authenticate, read as a sign-in with it would
//     read it now (retired, expired, its gate or user gone, or the
//     principal no longer declared: refused),
//     and its current class, isolation and operator-key restriction are
//     taken, ORed with the recorded bits so a start never widens;
//   - the owner's user row, where one is kept, must be active, and an
//     isolated user's run is isolated;
//   - the surface's agent must still exist and hold every grant its run
//     needs to reopen the workspace and adopt the surface.
//
// Any fault refuses.
func (s *Server) surfaceOwnerStanding(ctx context.Context, claim lifecycle.SurfaceStart) (store.WorkspaceSurfaceStarter, string) {
	st := claim.Starter
	if st.ACLTenantID != claim.TenantID || st.ACLSubject != claim.UserID || st.NoUserScope || s.store == nil {
		return st, surfaceRefusedNoStarter
	}
	gate := false
	if c := s.cfg(); c != nil {
		gate = c.Env.OperatorKeyRestriction
	}
	if st.ACLTokenDefID != "" {
		p, why := s.starterTokenPrincipal(ctx, st.ACLTokenDefID)
		if why != "" {
			return st, why
		}
		if p.TenantID != claim.TenantID || p.Subject != claim.UserID {
			return st, surfaceRefusedNoStarter
		}
		st.Isolated = st.Isolated || auth.IsIsolated(p, true)
		st.OperatorKeyRestricted = st.OperatorKeyRestricted || auth.OperatorKeyRestricted(p, true, gate)
		if ref := aclres.RefOf(p); ref != nil {
			st.ACLClass = ref.Class
		}
	}
	u, err := s.store.UserGet(ctx, claim.TenantID, claim.UserID)
	switch {
	case isNotFound(err):
		// A deployment that keeps no user rows has owners all the same.
	case err != nil:
		return st, surfaceRefusedUnavailable
	case u.Status != "active":
		return st, surfaceRefusedOwnerInactive
	case u.AccessMode == "isolated":
		st.Isolated = true
	}
	def, ok := s.lookupAgent(ctx, claim.TenantID, claim.Agent)
	if !ok {
		return st, surfaceRefusedUnknownAgent
	}
	if !surfaceAgentMayAdopt(def) {
		return st, surfaceRefusedNotAllowed
	}
	return st, ""
}

// starterTokenPrincipal is the principal recorded token id authenticates as
// now, or why it does not. A minted token (OperatorTokenDef) is read from its
// row; a config-declared principal ("cfg:<name>", RFC AO) from the config as
// it stands now, through the full bearer path, so a principal taken out of
// the config, left with no secret, or shadowed by a minted token starts
// nothing (as its Web UI session ends, ui_session.go).
func (s *Server) starterTokenPrincipal(ctx context.Context, id string) (auth.Principal, string) {
	if strings.HasPrefix(id, "cfg:") {
		c := s.cfg()
		if c == nil {
			return auth.Principal{}, surfaceRefusedTokenGone
		}
		for _, d := range c.ResolvedPrincipals {
			if d.Principal.TokenDefID != id || d.Secret == "" {
				continue
			}
			if p, ok := s.resolvePrincipal(ctx, d.Secret); ok && p.TokenDefID == id {
				return p, ""
			}
			break
		}
		return auth.Principal{}, surfaceRefusedTokenGone
	}
	row, err := s.store.OperatorTokenDefGet(ctx, id)
	if isNotFound(err) {
		return auth.Principal{}, surfaceRefusedTokenGone
	}
	if err != nil {
		return auth.Principal{}, surfaceRefusedUnavailable
	}
	p, ok, _ := tokenRowPrincipal(row, time.Now())
	if ok {
		p, ok = s.liveTokenPrincipal(ctx, p)
	}
	if !ok {
		return auth.Principal{}, surfaceRefusedTokenGone
	}
	return p, ""
}

// surfaceAgentMayAdopt reports whether def's run could open the durable
// workspace and adopt its surface: a run that could not is never started,
// so a member's tap never spends the owner's budget on one.
func surfaceAgentMayAdopt(def config.AgentDef) bool {
	w := def.Workspace
	if w == nil || !w.Open || !w.Durable || !w.Link || !w.Expose || !w.Surface || !w.SurfacePersist {
		return false
	}
	return slices.Contains(def.Tools, "Workspace") && slices.Contains(def.Tools, "Surface")
}

// surfaceRun is how a surface's start runs: RunOnce, unless a test stands in.
func (s *Server) surfaceRun(ctx context.Context, in runner.RunInput, cb runner.RunCallbacks) error {
	if s.surfaceRunner != nil {
		return s.surfaceRunner(ctx, in, cb)
	}
	return s.RunOnce(ctx, in, cb)
}

// surfaceStartInput is the run a claimed start begins: the surface's agent,
// as its owner in its tenant, with the fixed prompt and the identity bits
// the record captured. Refused rather than queued when the owner has no run
// slot free.
func surfaceStartInput(st lifecycle.SurfaceStart) runner.RunInput {
	in := runner.RunInput{
		Agent:                  st.Agent,
		TenantID:               st.TenantID,
		UserID:                 st.UserID,
		Segments:               surfaceStartPrompt(st),
		Admission:              runner.AdmissionReject,
		Isolated:               st.Starter.Isolated,
		OperatorKeyRestricted:  st.Starter.OperatorKeyRestricted,
		CredentialsNoUserScope: st.Starter.NoUserScope,
	}
	if st.Starter.ACLSubject != "" {
		in.ACLOwner = &authz.SubjectRef{TenantID: st.Starter.ACLTenantID, Subject: st.Starter.ACLSubject,
			TokenDefID: st.Starter.ACLTokenDefID, Class: st.Starter.ACLClass, HeldTo: st.Starter.ACLHeldTo}
	}
	return in
}

// surfaceStartPrompt is the started run's prompt: the runtime's own words,
// naming only the workspace (a name the workspace grammar holds). The
// surface's title is the agent's text, which members' events may have
// steered, so it goes fenced as untrusted.
func surfaceStartPrompt(st lifecycle.SurfaceStart) []loop.PromptSegment {
	text := fmt.Sprintf("A member of your persistent surface acted while you were away. Open workspace %q "+
		"(Workspace op=open with lifetime durable) and adopt the surface (Surface op=adopt): what its people did "+
		"while it was parked arrives once you adopt it.", st.WorkspaceName)
	blocks := []loop.PromptContentBlock{{Type: "trusted-text", Text: text}}
	if title := truncateRunes(st.Title, maxSurfaceStartTitle); title != "" {
		blocks = append(blocks, loop.PromptContentBlock{Type: "untrusted-block", Kind: "surface_title", Text: title})
	}
	return []loop.PromptSegment{{Role: "user", Content: blocks}}
}

// truncateRunes cuts s to at most n runes.
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}

// surfaceRunCtx is the context a surface's run starts on: a fresh one, so
// no principal or value of the member's request reaches it, stamped as a
// trigger's run is. Its transport is the runtime's own, surface, whatever
// the member's event arrived on, so the owner's rules can name such runs
// and no member chooses how they read. The run has no client of its own,
// so a source_cidr condition of the owner's rules holds for neither a deny
// nor an allow.
func surfaceRunCtx() context.Context {
	ctx := lcotel.WithRunTrigger(context.Background(), lcotel.TriggerSurface)
	ctx = authz.WithTransport(ctx, authz.TransportSurface)
	ctx = authz.WithNoClient(ctx)
	// No principal: compat, as every trigger stamps its runs; the owner's
	// set, when recorded, stamps its tenant's mode over this.
	return authz.WithMode(ctx, authz.ModeCompat)
}

// surfaceStartRefusalReason names why RunOnce refused a surface's run, for
// the audit and the log.
func surfaceStartRefusalReason(err error) string {
	switch {
	case err == nil:
		return "refused"
	case errors.Is(err, runner.ErrTokenLimitExceeded):
		return "budget"
	case errors.Is(err, runner.ErrPerUserQuotaExhausted), errors.Is(err, runner.ErrTenantQuotaExhausted), errors.Is(err, runner.ErrBackpressure):
		return "admission"
	case errors.Is(err, runner.ErrRateLimited):
		return "rate"
	case errors.Is(err, runner.ErrRuntimePaused):
		return "paused"
	case errors.Is(err, runner.ErrUnknownAgent):
		return "unknown_agent"
	case errors.Is(err, runner.ErrAgentNotAllowed):
		return "not_allowed"
	case errors.Is(err, runner.ErrACLUnavailable):
		return "acl_unavailable"
	case volumeFaultCode(err) != "":
		return volumeFaultCode(err)
	case errors.Is(err, errRunGoroutinePanicked):
		return "internal"
	}
	return "refused"
}
