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

// SurfaceError is the record of a surface's last render error, kept on
// wsspec.SurfaceErrorChannel. Exposure names the surface's exposure, so a
// later surface of the same workspace never reports an earlier one's.
type SurfaceError struct {
	Exposure string    `json:"exposure"`
	Rev      int       `json:"rev"`
	Message  string    `json:"message"`
	At       time.Time `json:"at"`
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
func (h *Handler) PublishSurfaceError(ctx context.Context, row store.WorkspaceRow, exposure, channel string, body []byte, rev int, message string) Answer {
	if ok, wait := h.Rate.Allow("surface-error/"+exposure, SurfaceErrorsPerMinute); !ok {
		return throttled(wait, "a surface's pages report at most 5 render errors a minute")
	}
	a := h.publishForSurface(ctx, row, channel, body, wsspec.PublisherRuntime, SurfacePerson{}, nil)
	if a.Status != http.StatusAccepted {
		return a
	}
	rec, err := json.Marshal(SurfaceError{Exposure: exposure, Rev: rev, Message: message, At: h.clock().UTC()})
	if err != nil {
		return a
	}
	if _, err := h.Writer.Write(ctx, channels.WriteRequest{
		Channel:     wsspec.StoredName(row.ID, wsspec.SurfaceErrorChannel),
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
