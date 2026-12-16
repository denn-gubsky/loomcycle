package http

// workspace_fluid_members.go — a shared FluidUI surface's people at the
// core's intake (RFC IH P1, §6.3 to §6.6, §6.9).
//
// The exposure route admitted the caller as the surface's owner or as a
// member, with the member's role on the row (store.WorkspaceExposure.
// MemberRole). Every post to the surface passes fluidPostGate first, the one
// place a viewer's post is refused (403 viewer) before anything is read,
// published or written; a participant's goes on as the owner's does, under
// their own id, their own state channel and their own bounds.

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// fluidStatePost is a state post as the page sends it, {local?, host?}: the
// one shape both the viewer's gate and fluidStateMessage decode, with the
// same decoder, so the gate reads what the intake will act on (keys are
// matched without case by encoding/json: "LOCAL" is local).
type fluidStatePost struct {
	Local map[string]json.RawMessage `json:"local,omitempty"`
	Host  *fluid.Host                `json:"host,omitempty"`
}

// fluidPostGate is the one gate every post to a surface passes, before
// anything is published or written: a viewer may post only its own host
// context (a state post that decodes with no bound input), and everything
// else of theirs, a render error included (the runtime's notice is no
// viewer's to raise), is refused 403 viewer. It answers the refusal itself
// and reports whether the post may go on. The owner and a participant pass.
func fluidPostGate(w http.ResponseWriter, e store.WorkspaceExposure, rest string, raw []byte) bool {
	if fluidMayPost(e.MemberRole, rest, raw) {
		return true
	}
	fluidPublishAnswer(w, fluidViewerRefusal())
	return false
}

// fluidMayPost is the gate's rule, for a page's post and an agent member's
// act alike (RFC IH §6.10): a viewer posts only its own host context.
func fluidMayPost(role, rest string, raw []byte) bool {
	if role != store.WorkspaceRoleViewer {
		return true
	}
	if rest == fluidStatePath {
		var in fluidStatePost
		if decodeFluidStrict(raw, &in) == nil && in.Local == nil {
			return true
		}
	}
	return false
}

func fluidViewerRefusal() workspacelink.Answer {
	return workspacelink.Refusal(http.StatusForbidden, "viewer", "you view this surface: its owner shared it with you to see, not to act on")
}

// fluidPersonOf is who a post to surface e is made for: the caller, with
// their role and own bounds when the surface is shared (RFC IH §6.6, §6.9).
// An owner-only surface's posts carry no role and no person's bound, as
// before sharing.
func fluidPersonOf(ctx context.Context, x surfaceSharing, e store.WorkspaceExposure, p auth.Principal) (workspacelink.SurfacePerson, error) {
	person := workspacelink.SurfacePerson{Subject: p.Subject}
	switch {
	case e.IsMember():
		person.Role = e.MemberRole
	default:
		shared, err := x.SurfaceShared(ctx, e)
		if err != nil {
			return person, err
		}
		if shared {
			person.Role = store.WorkspaceRoleOwner
		}
	}
	if person.Role != "" {
		lim := x.SharingLimits()
		person.EventsPerMinute, person.WakesPerMinute = lim.EventsPerMember, lim.WakesPerMember
	}
	return person, nil
}

// fluidMemberStoredState is member subject's own stored state message of
// surface exposure (RFC IH §6.5), nil for none: what their next post merges
// into, never the owner's or another member's.
func (s *Server) fluidMemberStoredState(ctx context.Context, row store.WorkspaceRow, exposure, subject string) []byte {
	p, ok := s.fluidLink.Store.(statePeeker)
	if !ok {
		return nil
	}
	msgs, err := p.ChannelPeek(ctx, row.TenantID, wsspec.StoredName(row.ID, wsspec.MemberStateChannel(exposure, subject)), store.MemoryScopeTenant, "", "", 1)
	if err != nil {
		slog.WarnContext(ctx, "fluid surface: a member's stored state is unreadable; the post stands alone", "workspace_id", row.ID, "err", err)
		return nil
	}
	if len(msgs) == 0 || msgs[len(msgs)-1].PublishedByUserID != wsspec.PersonPublisher(subject) {
		return nil
	}
	return msgs[len(msgs)-1].Payload
}

// fluidMemberMayShow reports whether a member of surface e may load picture
// rel (RFC IH D15): only a picture its tree names. The owner loads any
// picture of their own workspace, as before.
func fluidMemberMayShow(e store.WorkspaceExposure, rel string) bool {
	if !e.IsMember() {
		return true
	}
	if e.FluidTree == nil {
		return false
	}
	t, err := fluid.ParseTree([]byte(*e.FluidTree))
	if err != nil {
		return false
	}
	return slices.Contains(fluid.PictureFiles(t), rel)
}
