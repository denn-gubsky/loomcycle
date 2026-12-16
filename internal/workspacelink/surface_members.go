package workspacelink

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// SurfacePerson is who a post to a surface is made for (RFC IH §6.6, §6.9):
// their subject and, on a shared surface, the role they hold and their own
// bounds. The zero Role is an owner-only surface: no role is recorded and no
// bound of a person's is kept, exactly as before sharing.
type SurfacePerson struct {
	Subject string
	// Role is store.WorkspaceRoleOwner, WorkspaceRoleParticipant or
	// WorkspaceRoleViewer on a shared surface, "" on an owner-only one.
	Role string
	// EventsPerMinute and WakesPerMinute are the person's own bounds
	// (workspace.surface.sharing); below 1 refuses, as every bound here.
	EventsPerMinute, WakesPerMinute int
	// Agent is the run of an agent member acting for Subject (RFC IH
	// §6.10), "" for a person. Its messages are published as
	// wsspec.AgentPublisher(Agent), recording Subject as the user it acts
	// for, and are held to Subject's own bounds: an agent spends its
	// user's share, never more.
	Agent string
	// memberShare counts a runtime notice a member's page caused in the
	// members' share of a channel's rate (and of the run's wakes), with no
	// person of its own: no person gate, no origin. Without it such a
	// notice spent the owner's reserve.
	memberShare bool
}

func (p SurfacePerson) origin() string {
	if p.Agent != "" {
		return wsspec.SurfaceAgentOrigin(p.Subject)
	}
	if p.Role == "" {
		return ""
	}
	return wsspec.SurfaceRoleOrigin(p.Role)
}

// isMember is whether p is a member of a shared surface, not its owner.
func (p SurfacePerson) isMember() bool {
	return p.memberShare || (p.Role != "" && p.Role != store.WorkspaceRoleOwner)
}

// membersShare is how much of a bound a minute a shared surface's members
// may use together: of a channel's max_per_minute, or of the run's
// channel_listen.max_wakes_per_minute. All but a quarter (rounded up) is
// theirs, the rest kept for the owner, and at least one, so a bound of 1
// still lets a member through.
func membersShare(limit int) int {
	return max(limit-(limit+3)/4, 1)
}

// personGate holds a person of a shared surface to their own event bound
// and, for a waking message, their own wake bound; it refuses nothing for
// an owner-only surface. Counted per replica, as the channel's rate is.
func (h *Handler) personGate(p SurfacePerson, row store.WorkspaceRow, wake bool) (Answer, bool) {
	if p.Role == "" {
		return Answer{}, false
	}
	key := row.ID + "/" + p.Subject
	if ok, wait := h.Rate.Allow("person/"+key, p.EventsPerMinute); !ok {
		return throttled(wait, fmt.Sprintf("you may post %d times a minute on a shared surface (workspace.surface.sharing.max_events_per_member_per_minute)", p.EventsPerMinute)), true
	}
	if wake {
		if ok, wait := h.Wakes.Allow("person/"+key, p.WakesPerMinute); !ok {
			return throttled(wait, fmt.Sprintf("you may wake the agent %d times a minute on a shared surface (workspace.surface.sharing.max_wakes_per_member_per_minute)", p.WakesPerMinute)), true
		}
	}
	return Answer{}, false
}

// PublishPersonAs is PublishPersonAfter for a person of a possibly shared
// surface: held to their own bounds first, and published with their role
// recorded (RFC IH §6.6). With p.Role "" it is PublishPersonAfter.
func (h *Handler) PublishPersonAs(ctx context.Context, row store.WorkspaceRow, channel string, body []byte, p SurfacePerson, beforeWrite BeforeWrite) Answer {
	return h.publishForSurface(ctx, row, channel, body, wsspec.PersonPublisher(p.Subject), p, beforeWrite)
}

// PublishAgentAs publishes an agent member's act (RFC IH §6.10): checked by
// the intake as a person's gesture is, held to its user's bounds and the
// members' share of the channel's and the run's, and published as
// wsspec.AgentPublisher(p.Agent), never as a person. A p with no agent, or
// with no member's role, is refused: an agent never acts as the owner.
func (h *Handler) PublishAgentAs(ctx context.Context, row store.WorkspaceRow, channel string, body []byte, p SurfacePerson, beforeWrite BeforeWrite) Answer {
	if p.Agent == "" || p.Subject == "" || p.Role == "" || !p.isMember() {
		return refusal(http.StatusInternalServerError, "internal", "an agent member's act needs its run, its user and a member's role")
	}
	return h.publishForSurface(ctx, row, channel, body, wsspec.AgentPublisher(p.Agent), p, beforeWrite)
}

// PublishComponentAs is PublishComponent on the page of person p, held to
// their bounds on a shared surface: a component's events are the agent's
// code's, never the person's, but they cost the person's page its share.
func (h *Handler) PublishComponentAs(ctx context.Context, row store.WorkspaceRow, channel string, body []byte, p SurfacePerson) Answer {
	return h.publishForSurface(ctx, row, channel, body, wsspec.ComponentPublisher(p.Subject), p, nil)
}

// PublishMemberState keeps a member's own bound input and host context of
// surface exposure (RFC IH §6.5): on wsspec.MemberStateChannel, one message,
// published as the member, never on the surface's declared state channel,
// so no member's post replaces the owner's or another member's. It is
// checked by the intake as the owner's state is, and held to the member's
// bound and the state channel's declared rate.
func (h *Handler) PublishMemberState(ctx context.Context, row store.WorkspaceRow, exposure string, body []byte, p SurfacePerson) Answer {
	if p.Role == "" || p.Role == store.WorkspaceRoleOwner {
		return refusal(http.StatusInternalServerError, "internal", "a member's state needs a member")
	}
	if row.Channels == nil {
		return refusal(http.StatusForbidden, "not_linked", "the workspace declares no channels")
	}
	ch, refused := declared(*row.Channels, "state", store.WorkspaceChannelFromApp)
	if refused != nil {
		return *refused
	}
	if err := ValidateMessage(ch, body); err != nil {
		return refusal(http.StatusUnprocessableEntity, "invalid_message", err.Error())
	}
	// A viewer keeps no bound input (RFC IH §6.3), however the key is
	// spelled: decoded as encoding/json matches it, without case. The
	// intake refuses it first; this holds even for a path that did not.
	if p.Role == store.WorkspaceRoleViewer {
		var st struct {
			Local map[string]json.RawMessage `json:"local"`
		}
		if json.Unmarshal(body, &st) != nil || len(st.Local) > 0 {
			return refusal(http.StatusForbidden, "viewer", "a viewer's page keeps only its host context")
		}
	}
	if a, refused := h.personGate(p, row, false); refused {
		return a
	}
	// The state channel's declared rate, counted per member, so a member's
	// posts never spend the owner's allowance or another member's (D20).
	if ok, wait := h.Rate.Allow("member-state/"+row.ID+"/"+exposure+"/"+p.Subject, ch.MaxPerMinute); !ok {
		return throttled(wait, fmt.Sprintf("channel %q takes %d publishes a minute from each person", "state", ch.MaxPerMinute))
	}
	res, err := h.Writer.Write(ctx, channels.WriteRequest{
		Channel:     wsspec.StoredName(row.ID, wsspec.MemberStateChannel(exposure, p.Subject)),
		TenantID:    row.TenantID,
		Scope:       store.MemoryScopeTenant,
		Payload:     json.RawMessage(body),
		ExpiresAt:   expiry(h.clock(), ch.TTLSeconds),
		PublishedBy: wsspec.PersonPublisher(p.Subject),
		MaxMessages: 1,
		Origin:      p.origin(),
	})
	if err != nil {
		return refusal(http.StatusServiceUnavailable, "unavailable", "the runtime could not keep the state; try again")
	}
	return jsonAnswer(http.StatusAccepted, map[string]any{"id": res.Message.ID})
}
