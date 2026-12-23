package http

// workspace_fluid_event.go — one event on a FluidUI surface, checked and
// published: a person's gesture posted by their page, or an agent member's
// act (RFC IH §6.10). Both take this one path, so an agent's act is held to
// exactly what a person's is: the tree as visible to it, seen_rev, an
// exclusive or claim entry by compare-and-set, the prepared reaction, a
// parked surface's queue, and its user's bounds within the members' share.

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluideffects"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// fluidEventIn is one event to check and publish.
type fluidEventIn struct {
	x *exposureHandler
	// e is the surface as admitted (MemberRole set for a member or an agent
	// member); row its workspace, the parked declaration for a parked one.
	e   store.WorkspaceExposure
	row store.WorkspaceRow
	// stored is the whole stored tree; tree is it as viewer sees it, which
	// the event is checked against (RFC IH §6.4).
	stored, tree fluid.Tree
	viewer       fluid.Viewer
	// person is who it is published for; person.Agent marks an agent
	// member's act, published as wsspec.AgentPublisher.
	person workspacelink.SurfacePerson
	// claimer is who a claim on the event's node is recorded for: the
	// person's subject, or the agent's publisher id (never its user's).
	claimer string
	raw     []byte
	// starter is the page's person, whose event on a parked surface may
	// start its owner's run (RFC IH §6.13.4); nil for an agent member,
	// whose act never starts one (D29).
	starter *auth.Principal
}

// fluidMessageRefusal is the answer to a post the intake could not build a
// message from: a 409 stale for a page that shows an older tree (or rows
// the data has since dropped, RFC HM D38), not the person's mistake; a 422
// for anything else. refused is false for no error.
func fluidMessageRefusal(err error) (workspacelink.Answer, bool) {
	switch {
	case err == nil:
		return workspacelink.Answer{}, false
	case fluid.IsStale(err):
		return workspacelink.Refusal(http.StatusConflict, "stale", err.Error()), true
	}
	return workspacelink.Refusal(http.StatusUnprocessableEntity, "invalid_event", err.Error()), true
}

// fluidQueueFull is D27's answer: a parked surface's queue is at its bound.
// Nothing is applied or published.
func fluidQueueFull() workspacelink.Answer {
	return workspacelink.Refusal(http.StatusTooManyRequests, "queue_full",
		"the agent is away and its queue of your actions is full; try again once it is back")
}

// errAgentThemePick refuses an agent member's act on a theme switch: a theme
// is a page's look, and an agent has no page.
const errAgentThemePick = "an agent member has no page to pick a theme on"

// fluidEvent checks event in against the surface and publishes it, with its
// theme pick, its prepared reaction or its guarded commit (RFC HM Amendments
// 3, 4; RFC IH §6.7), and on a parked surface the start it may cause.
func (s *Server) fluidEvent(ctx context.Context, in fluidEventIn) workspacelink.Answer {
	reqCtx := ctx
	agent := in.person.Agent != ""
	channel, body, err := fluidEventMessage(in.tree, in.e.FluidData, in.raw)
	if a, refused := fluidMessageRefusal(err); refused {
		return a
	}
	if in.e.Parked() && channel == fluid.ChannelEvents && parkedQueueFull(ctx, in.x, in.e) {
		return fluidQueueFull()
	}
	var m fluid.Message
	if err := json.Unmarshal(body, &m); err != nil {
		return workspacelink.Refusal(http.StatusInternalServerError, "internal", "the event could not be read back")
	}
	sw, err := s.fluidThemePickOf(in.e, in.row, in.tree, body)
	if err != nil {
		return workspacelink.Refusal(http.StatusUnprocessableEntity, "invalid_event", err.Error())
	}
	if sw != nil && agent {
		return workspacelink.Refusal(http.StatusUnprocessableEntity, "invalid_event", errAgentThemePick)
	}
	var re *fluidReaction
	var commit *fluidCommit
	if sw == nil {
		// An agent has no page: a dialog it dismisses is never closed in
		// the stored tree, which would close it on its user's page (D7).
		closeDlg := !agent && fluidDialogClosesStored(in.e, in.person, in.stored, m.Node)
		re = s.fluidReactionOf(in.e, in.row, in.stored, body, closeDlg)
		// A reaction the view does not hold (its then named what it cannot
		// see) is applied, but the answer says nothing of it: that it
		// applied would tell them there was one.
		quiet := re != nil && !fluid.HasReaction(in.tree, m.Node, m.Name)
		if re != nil {
			re.quiet = quiet
		}
		if g := fluid.EventGuards(in.tree, m.Node, m.Name); g.Exclusive || g.Claim {
			if a, refused := fluidGuardPrecheck(in.stored, m, g); refused {
				return a
			}
			commit = &fluidCommit{trees: s.fluidTrees, rows: in.x.x, limits: s.fluidLimits, e: in.e, viewer: in.viewer, msg: m,
				guards: g, by: in.claimer, now: time.Now, from: *in.e.FluidTree, react: re != nil, closeDlg: closeDlg, quiet: quiet}
			re = nil
		}
	}
	var beforeWrite workspacelink.BeforeWrite
	if sw != nil && in.e.IsMember() {
		// A member's theme pick never changes the design everyone sees
		// (RFC IH D6): it is theirs, drawn on their page, kept in their own
		// state (host.theme) and sent back to them on their stream, and
		// published as their event.
		sw.designs, sw.personal = nil, true
	}
	switch {
	case sw != nil:
		beforeWrite = sw.apply
	case commit != nil:
		beforeWrite = commit.apply
	case re != nil:
		beforeWrite = re.apply
	}
	if beforeWrite != nil {
		// Past the gates the write and the event's publish go together: a
		// client that hangs up between them must not leave the tree moved
		// and the event unwritten. Bounded, so a hung store cannot hold the
		// request for ever.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), fluidReactionTimeout)
		defer cancel()
	}
	var a workspacelink.Answer
	if agent {
		a = s.fluidLink.PublishAgentAs(ctx, in.row, channel, body, in.person, beforeWrite)
	} else {
		a = s.fluidLink.PublishPersonAs(ctx, in.row, channel, body, in.person, beforeWrite)
	}
	if re != nil {
		if re.applied && a.Status != http.StatusAccepted {
			// The tree moved and the event was not written (the store
			// failed). The tree is not put back: that would reuse a
			// revision a page or the agent may have seen.
			slog.WarnContext(ctx, "fluid surface: a prepared reaction was applied but its event was not published", "exposure_id", in.e.ID, "status", a.Status)
		}
		a.Body = re.answer(a.Body)
	}
	if sw != nil {
		a.Body = sw.answer(a.Body)
	}
	if commit != nil && a.Status == http.StatusAccepted {
		a.Body = commit.answer(a.Body)
	} else if commit != nil {
		// The claim was stored and its event not published: take it back,
		// so nobody (the claimer included) is locked out by a gesture that
		// never reached the agent.
		commit.release(ctx)
	}
	if a.Status == http.StatusAccepted {
		s.fluidShareEffects(ctx, in, m)
	}
	if in.e.Parked() && channel == fluid.ChannelEvents && a.Status == http.StatusAccepted && in.starter != nil {
		// The event is queued: with on_event start it may also start the
		// owner's run (RFC IH §6.13.4). Whatever happens to the start, the
		// event stays queued for the run that adopts the surface.
		if v := s.startSurfaceRun(reqCtx, in.x, in.e, *in.starter, in.person); v != "" {
			a.Body = withAnswerField(a.Body, "start", v)
		}
	}
	return a
}

// fluidShareEffects plays an accepted event's effects on the pages of the
// surface's other people, when its entry says share. The person's own page
// has played them already; an agent member has none.
func (s *Server) fluidShareEffects(ctx context.Context, in fluidEventIn, m fluid.Message) {
	list := fluid.SharedEffects(in.stored, m.Node, m.Name)
	if len(list) == 0 {
		return
	}
	play := fluideffects.Play{Exposure: in.e.ID, Effects: list, Chained: fluid.IsLottie(in.stored, m.Node)}
	if in.person.Agent == "" {
		play.NotSubject = in.claimer
	}
	s.fluidEffects.Send(ctx, in.stored, play)
}

// agentClaimer is who an agent member's claim is recorded for: its own
// publisher id, so its claim is never its user's (RFC IH D13).
func agentClaimer(runID string) string { return wsspec.AgentPublisher(runID) }
