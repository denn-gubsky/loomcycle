package workspacelink

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// SurfaceErrorsPerMinute bounds the render errors the pages of one surface
// report each minute, on each replica (RFC IE §4.6). The page keeps to it
// too, but it runs in the person's browser and can be driven by hand.
const SurfaceErrorsPerMinute = 5

// MemberErrorsPerMinute bounds the render errors one member's page of a
// shared surface reports each minute (RFC IH), on each replica: smaller
// than the surface's, so one member cannot spend the members' share.
const MemberErrorsPerMinute = 2

// SurfaceError is the record of a surface's last render error, kept on
// wsspec.SurfaceErrorChannel. Exposure names the surface's exposure, so a
// later surface of the same workspace never reports an earlier one's.
type SurfaceError struct {
	Exposure string    `json:"exposure"`
	Rev      int       `json:"rev"`
	Message  string    `json:"message"`
	At       time.Time `json:"at"`
	// Subject and Role are the person whose page reported it, and their
	// role on a shared surface (RFC IH); Role is "" on an owner-only one.
	Subject string `json:"subject,omitempty"`
	Role    string `json:"role,omitempty"`
}

// PublishSurfaceError publishes a notice that the core's page could not
// draw a revision of the surface of exposure, body being the error message
// the intake built (in the runtime's own words), on channel (input), and
// records message, the page's own text, as the surface's last error. It is the
// runtime's report, not the person's: published as wsspec.PublisherRuntime,
// held to the channel's declaration and bounds as the person's events are,
// and to SurfaceErrorsPerMinute. Once published it is recorded as the
// surface's last error; a record that cannot be written only leaves
// Surface op=state a revision behind, so it is logged, not refused.
//
// On a shared surface (RFC IH) person is whose page reported it: held to
// their own bound before the surface's, so one person cannot spend the
// others' reports, and recorded with their subject and role, a member's on
// a record of their own (SurfaceErrorRecordChannel). The notice is still
// the runtime's, never the person's.
func (h *Handler) PublishSurfaceError(ctx context.Context, row store.WorkspaceRow, exposure, channel string, body []byte, rev int, message string, person SurfacePerson) Answer {
	if a, refused := h.AdmitSurfaceError(person, row, exposure); refused {
		return a
	}
	return h.PublishAdmittedSurfaceError(ctx, row, exposure, channel, body, rev, message, person)
}

// AdmitSurfaceError holds one render error report to person's gate and
// spends it from their buckets, before anything decides whether it is
// published: a caller that drops a report it need not publish (one already
// reported) answers it as one it published only when both spent the same.
func (h *Handler) AdmitSurfaceError(person SurfacePerson, row store.WorkspaceRow, exposure string) (Answer, bool) {
	if a, refused := h.personGate(person, row, false); refused {
		return a, true
	}
	return h.errorBuckets(person, exposure)
}

// PublishAdmittedSurfaceError is PublishSurfaceError for a report
// AdmitSurfaceError has admitted.
func (h *Handler) PublishAdmittedSurfaceError(ctx context.Context, row store.WorkspaceRow, exposure, channel string, body []byte, rev int, message string, person SurfacePerson) Answer {
	// The notice is the runtime's, but a member's page caused it: it counts
	// in the members' share of the channel's rate, so members' reports
	// never spend the owner's reserve (RFC IH §6.9).
	a := h.publishForSurface(ctx, row, channel, body, wsspec.PublisherRuntime, SurfacePerson{memberShare: person.isMember()}, nil)
	if a.Status != http.StatusAccepted {
		return a
	}
	rec, err := json.Marshal(SurfaceError{Exposure: exposure, Rev: rev, Message: message, At: h.clock().UTC(),
		Subject: person.Subject, Role: person.Role})
	if err != nil {
		return a
	}
	if _, err := h.Writer.Write(ctx, channels.WriteRequest{
		Channel:     wsspec.StoredName(row.ID, SurfaceErrorRecordChannel(exposure, person)),
		TenantID:    row.TenantID,
		Scope:       store.MemoryScopeTenant,
		Payload:     json.RawMessage(rec),
		PublishedBy: wsspec.PublisherRuntime,
		MaxMessages: 1,
	}); err != nil {
		slog.WarnContext(ctx, "fluid surface: a render error was published but not recorded", "workspace_id", row.ID, "exposure_id", exposure, "err", err)
	}
	return a
}

// errorBuckets counts one render error against the buckets of whoever's
// page reported it: the owner's (an owner-only surface's, as before) apart
// from the members', and a member's against both a bucket of their own and
// the one the members share, so no member spends the owner's reports and
// no one member spends all the others'.
func (h *Handler) errorBuckets(person SurfacePerson, exposure string) (Answer, bool) {
	if person.Role == "" || person.Role == store.WorkspaceRoleOwner {
		if ok, wait := h.Rate.Allow("surface-error/"+exposure, SurfaceErrorsPerMinute); !ok {
			return throttled(wait, "a surface's pages report at most 5 render errors a minute"), true
		}
		return Answer{}, false
	}
	if ok, wait := h.Rate.Allow("surface-error/"+exposure+"/member/"+person.Subject, MemberErrorsPerMinute); !ok {
		return throttled(wait, "a member's page reports at most 2 render errors a minute"), true
	}
	if ok, wait := h.Rate.Allow("surface-error/"+exposure+"/members", SurfaceErrorsPerMinute); !ok {
		return throttled(wait, "a surface's members' pages report at most 5 render errors a minute"), true
	}
	return Answer{}, false
}

// SurfaceErrorRecordChannel is the channel person's render errors of
// surface exposure are recorded on: the surface's own (what Surface
// op=state reports) for its owner, one of their own for a member.
func SurfaceErrorRecordChannel(exposure string, person SurfacePerson) string {
	if person.Role == "" || person.Role == store.WorkspaceRoleOwner {
		return wsspec.SurfaceErrorChannel
	}
	return wsspec.MemberSurfaceErrorChannel(exposure, person.Subject)
}

// LastSurfaceError reads the record of exposure's last render error from
// the messages of wsspec.SurfaceErrorChannel: the newest, when the runtime
// wrote it for that exposure.
func LastSurfaceError(msgs []store.ChannelMessage, exposure string) (SurfaceError, bool) {
	if len(msgs) == 0 {
		return SurfaceError{}, false
	}
	m := msgs[len(msgs)-1]
	var rec SurfaceError
	if m.PublishedByUserID != wsspec.PublisherRuntime || json.Unmarshal(m.Payload, &rec) != nil || rec.Exposure != exposure {
		return SurfaceError{}, false
	}
	return rec, true
}
