package http

// workspace_fluid_agent.go — an agent member's act and every page's
// presence on a shared FluidUI surface (RFC IH P3, §6.8, §6.10).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
)

// SurfaceAgentAct checks and publishes an agent member's act (Surface
// op=act): raw is {node, name, value?, seen_rev?}, m the admission
// lifecycle.AdmitAgent made just now. It is the person's path (fluidEvent)
// with the agent's identity: the tree as visible to its user in its role,
// published as wsspec.AgentPublisher(m.RunID) for m.ActingFor, within
// m.ActingFor's own bounds and the members' share. A viewer's act is
// refused 403 viewer, as a viewer's post is; a parked surface queues it and
// never starts a run (D29). Every failure is an answer, never a publish.
func (s *Server) SurfaceAgentAct(ctx context.Context, m lifecycle.AgentMember, raw []byte) workspacelink.Answer {
	if s.fluidLink == nil || s.exposures == nil {
		return workspacelink.Refusal(http.StatusServiceUnavailable, "link_off", "this runtime takes no surface events (workspace.link is off)")
	}
	e := m.Exposure
	if m.RunID == "" || m.ActingFor == "" || e.FluidTree == nil || (m.Role != store.WorkspaceRoleParticipant && m.Role != store.WorkspaceRoleViewer) {
		return workspacelink.Refusal(http.StatusInternalServerError, "internal", "the agent member's admission is incomplete")
	}
	if !fluidMayPost(m.Role, fluidEventPath, raw) {
		return fluidViewerRefusal()
	}
	stored, err := fluid.ParseTree([]byte(*e.FluidTree))
	if err != nil {
		return workspacelink.Refusal(http.StatusServiceUnavailable, "unavailable", "the surface's tree is unreadable")
	}
	viewer := fluid.Viewer{Subject: m.ActingFor, Role: m.Role, Groups: m.Groups}
	row := m.Row
	if e.Parked() {
		var ok bool
		if row, ok = parkedRow(s.exposures, row); !ok {
			return workspacelink.Refusal(http.StatusServiceUnavailable, "unavailable", "the parked surface's queue cannot be reached")
		}
	}
	lim := s.exposures.x.SharingLimits()
	person := workspacelink.SurfacePerson{Subject: m.ActingFor, Role: m.Role, Agent: m.RunID,
		EventsPerMinute: lim.EventsPerMember, WakesPerMinute: lim.WakesPerMember}
	return s.fluidEvent(ctx, fluidEventIn{x: s.exposures, e: e, row: row, stored: stored, tree: fluid.VisibleTree(stored, viewer),
		viewer: viewer, person: person, claimer: agentClaimer(m.RunID), raw: raw})
}

// presenceMark is what a page's stream tells its presence hook: the page
// is here (at its start and each refresh), it went, or it was refused (the
// person's admission or credential failed at a recheck).
type presenceMark int

const (
	presenceHere presenceMark = iota
	presenceGone
	presenceRefused
)

// fluidPresenceTimeout bounds a presence record or notice, which may be
// written as the stream ends, past its request.
const fluidPresenceTimeout = 5 * time.Second

// fluidPresence is the stream's presence hook (RFC IH §6.8): it records
// that p has this page of e open (a page row of its own, by a random
// stream id), that it went, or that it was refused, and when e's presence_events
// is on, tells the owning agent that a member came (no other page of
// theirs was open) or went (none is left). Nothing for a surface with no
// members, or while sharing is off, so an owner-only surface writes
// nothing more than before. A refused page removes its own row and writes
// nothing else, no last_seen and no notice: the person may have just been
// erased, and their rows with them.
func (s *Server) fluidPresence(x *exposureHandler, row store.WorkspaceRow, p auth.Principal) func(context.Context, store.WorkspaceExposure, presenceMark) {
	var b [12]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails (Go 1.24+).
	stream := hex.EncodeToString(b[:])
	return func(ctx context.Context, e store.WorkspaceExposure, mark presenceMark) {
		if s.fluidLink == nil || !x.x.SharingLimits().Enabled || (!e.Shared && !e.IsMember()) {
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), fluidPresenceTimeout)
		defer cancel()
		if mark == presenceRefused {
			s.fluidLink.DropPresence(ctx, e.TenantID, e.ID, stream, p.Subject)
			return
		}
		leaving := mark == presenceGone
		role := e.MemberRole
		if role == "" {
			role = store.WorkspaceRoleOwner
		}
		person := workspacelink.SurfacePerson{Subject: p.Subject, Role: role}
		var told bool
		if leaving {
			told = s.fluidLink.LeavePresence(ctx, e.TenantID, e.ID, stream, person)
		} else {
			told = s.fluidLink.NotePresence(ctx, e.TenantID, e.ID, stream, person)
		}
		// Only a member's coming and going is told: the owner is the run's
		// own user.
		if !e.PresenceEvents || !e.IsMember() || !told {
			return
		}
		r := row
		if e.Parked() {
			var ok bool
			if r, ok = parkedRow(x, row); !ok {
				return
			}
		}
		if a := s.fluidLink.PublishPresence(ctx, r, e.ID, p.Subject, !leaving); a.Status != http.StatusAccepted && a.Status != http.StatusTooManyRequests {
			slog.WarnContext(ctx, "fluid surface: a member's presence could not be told", "exposure_id", e.ID, "status", a.Status)
		}
	}
}
