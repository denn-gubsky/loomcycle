package workspacelink

// surface_presence.go — who is looking at a shared surface now (RFC IH
// §6.8, D12, D20).
//
// Each open stream of a surface's page is a person on it. The core records
// them on the surface's presence channel (wsspec.PresenceChannel), written
// only by the core, at most every PresenceEvery for each stream, so presence
// lives in the store and holds across replicas. A person is present while
// their latest record is at most PresentWithin old. Only the owning agent
// reads it (Surface op=state with_members); with the surface's
// presence_events on, it is also told on input when a member comes or goes,
// with no wake. Nothing of it reaches any page.

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

const (
	// PresenceEvery bounds how often one open page records its person
	// (D20).
	PresenceEvery = 15 * time.Second
	// PresentWithin is how recent a record makes its person present (§6.8).
	PresentWithin = 45 * time.Second
	// presenceKeep is how many records the presence channel keeps: with a
	// page's connections bounded per workspace and replica, enough to hold
	// every open page's last record well past PresentWithin.
	presenceKeep = 256
	// presenceTTL bounds a record's life: last_seen is reported for a day.
	presenceTTL = 24 * time.Hour
)

// Presence is one person's latest record on a surface: who, the role they
// held when it was written, and when.
type Presence struct {
	Subject string    `json:"subject"`
	Role    string    `json:"role,omitempty"`
	At      time.Time `json:"at"`
}

// Present reports whether the record makes its person present at now.
func (p Presence) Present(now time.Time) bool {
	return !p.At.IsZero() && now.Sub(p.At) <= PresentWithin
}

// PresencePeeker reads a surface's presence records.
type PresencePeeker interface {
	ChannelPeek(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID, fromCursor string, limit int) ([]store.ChannelMessage, error)
}

// ReadPresence is every person's latest record on surface exposure of
// workspace workspaceID, by subject. A record the core did not write for
// the subject it names (its publisher is not that person's) is skipped.
func ReadPresence(ctx context.Context, st PresencePeeker, tenantID, workspaceID, exposure string) (map[string]Presence, error) {
	msgs, err := st.ChannelPeek(ctx, tenantID, wsspec.StoredName(workspaceID, wsspec.PresenceChannel(exposure)), store.MemoryScopeTenant, "", "", presenceKeep)
	if err != nil {
		return nil, err
	}
	out := map[string]Presence{}
	for _, m := range msgs {
		var p Presence
		if json.Unmarshal(m.Payload, &p) != nil || p.Subject == "" || m.PublishedByUserID != wsspec.PersonPublisher(p.Subject) {
			continue
		}
		if cur, ok := out[p.Subject]; !ok || p.At.After(cur.At) {
			out[p.Subject] = p
		}
	}
	return out, nil
}

// NotePresence records that person p has surface exposure open now, and
// reports whether they came: no record of theirs made them present before
// this one. A record that cannot be read or written is logged and not
// counted as a coming: presence is a hint, never a gate.
func (h *Handler) NotePresence(ctx context.Context, row store.WorkspaceRow, exposure string, p SurfacePerson) bool {
	now := h.clock().UTC()
	came := false
	if st, ok := h.Store.(PresencePeeker); ok {
		seen, err := ReadPresence(ctx, st, row.TenantID, row.ID, exposure)
		if err != nil {
			slog.WarnContext(ctx, "fluid surface: presence is unreadable", "exposure_id", exposure, "err", err)
		} else {
			came = !seen[p.Subject].Present(now)
		}
	}
	body, err := json.Marshal(Presence{Subject: p.Subject, Role: p.Role, At: now})
	if err != nil {
		return false
	}
	if _, err := h.Writer.Write(ctx, channels.WriteRequest{
		Channel:     wsspec.StoredName(row.ID, wsspec.PresenceChannel(exposure)),
		TenantID:    row.TenantID,
		Scope:       store.MemoryScopeTenant,
		Payload:     json.RawMessage(body),
		ExpiresAt:   now.Add(presenceTTL),
		PublishedBy: wsspec.PersonPublisher(p.Subject),
		MaxMessages: presenceKeep,
	}); err != nil {
		slog.WarnContext(ctx, "fluid surface: presence could not be recorded", "exposure_id", exposure, "err", err)
		return false
	}
	return came
}

// presenceMessage is the runtime's notice of a member's coming or going.
type presenceMessage struct {
	Fluid   int    `json:"fluid"`
	Kind    string `json:"kind"`
	Member  string `json:"member"`
	Present bool   `json:"present"`
}

// PublishPresence tells the owning agent, on the surface's input channel
// (no wake), that member came (present) or went: the runtime's notice,
// never the member's. At most one per member a minute on this replica;
// over that it is dropped, and Surface op=state still says.
func (h *Handler) PublishPresence(ctx context.Context, row store.WorkspaceRow, exposure, member string, present bool) Answer {
	if ok, wait := h.Rate.Allow("presence/"+row.ID+"/"+exposure+"/"+member, 1); !ok {
		return throttled(wait, "a member's presence is told at most once a minute")
	}
	body, err := json.Marshal(presenceMessage{Fluid: fluid.Version, Kind: fluid.KindPresence, Member: member, Present: present})
	if err != nil {
		return refusal(http.StatusInternalServerError, "internal", "the presence notice could not be encoded")
	}
	return h.publishForSurface(ctx, row, fluid.ChannelInput, body, wsspec.PublisherRuntime, SurfacePerson{}, nil)
}
