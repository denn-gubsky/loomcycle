package workspacelink

// surface_presence.go — who is looking at a shared surface now (RFC IH
// §6.8, D12, D20).
//
// Each open stream of a surface's page is a person on it. The core keeps
// one store row per open page, refreshed at most every PresenceEvery and
// removed when the page goes, and one row per person holding when a page
// of theirs last went (last_seen), so presence holds across replicas and
// last_seen holds for a day however many people come and go. A person is
// present while a page row of theirs is at most PresentWithin old. Only the
// owning agent reads it (Surface op=state with_members); with the surface's
// presence_events on, it is also told on input when a member comes or
// goes, with no wake. Nothing of it reaches any page.

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

const (
	// PresenceEvery bounds how often one open page records its person
	// (D20).
	PresenceEvery = 15 * time.Second
	// PresentWithin is how recent a page row makes its person present
	// (§6.8). A page row older than that is a page whose replica died with
	// it open; the next note removes it.
	PresentWithin = 45 * time.Second
	// PresenceDay is how long last_seen is reported.
	PresenceDay = 24 * time.Hour
)

// Presence is one person on a surface: who, the role of their latest row,
// when they were last seen (At), and when a page of theirs was last
// refreshed (Live, zero for none open).
type Presence struct {
	Subject string
	Role    string
	At      time.Time
	Live    time.Time
}

// Present reports whether a page of the person's is open at now.
func (p Presence) Present(now time.Time) bool {
	return !p.Live.IsZero() && now.Sub(p.Live) <= PresentWithin
}

// PresenceLister reads a surface's presence rows.
type PresenceLister interface {
	WorkspaceExposurePresenceList(ctx context.Context, tenantID, id string, since time.Time) ([]store.WorkspaceExposurePresence, error)
}

// PresenceStore keeps a surface's presence rows.
type PresenceStore interface {
	WorkspaceExposurePresenceNote(ctx context.Context, tenantID, id, subject, stream, role string, at, staleBefore, forgetBefore time.Time) error
	WorkspaceExposurePresenceLeave(ctx context.Context, tenantID, id, subject, stream, role string, at time.Time) error
	WorkspaceExposurePresenceDrop(ctx context.Context, tenantID, id, subject, stream string) error
	PresenceLister
}

// ReadPresence is everyone seen on surface exposure in the last day at now,
// by subject.
func ReadPresence(ctx context.Context, st PresenceLister, tenantID, exposure string, now time.Time) (map[string]Presence, error) {
	rows, err := st.WorkspaceExposurePresenceList(ctx, tenantID, exposure, now.Add(-PresenceDay))
	if err != nil {
		return nil, err
	}
	return foldPresence(rows, ""), nil
}

// foldPresence folds rows into one Presence a subject, leaving out page
// row skip (the page asking).
func foldPresence(rows []store.WorkspaceExposurePresence, skip string) map[string]Presence {
	out := map[string]Presence{}
	for _, r := range rows {
		if r.Stream != "" && r.Stream == skip {
			continue
		}
		p := out[r.Subject]
		p.Subject = r.Subject
		if r.SeenAt.After(p.At) {
			p.At, p.Role = r.SeenAt, r.Role
		}
		if r.Stream != "" && r.SeenAt.After(p.Live) {
			p.Live = r.SeenAt
		}
		out[r.Subject] = p
	}
	return out
}

// presentElsewhere reports whether subject has a page other than stream
// open at now. A fault reads as present: a missed "came" or "went" is a
// hint lost, a wrong one is a false notice.
func presentElsewhere(ctx context.Context, st PresenceStore, tenantID, exposure, subject, stream string, now time.Time) bool {
	rows, err := st.WorkspaceExposurePresenceList(ctx, tenantID, exposure, now.Add(-PresentWithin))
	if err != nil {
		slog.WarnContext(ctx, "fluid surface: presence is unreadable", "exposure_id", exposure, "err", err)
		return true
	}
	return foldPresence(rows, stream)[subject].Present(now)
}

// presenceStore is the handler's store as a PresenceStore, nil if it is
// not one.
func (h *Handler) presenceStore() PresenceStore {
	st, _ := h.Store.(PresenceStore)
	return st
}

// NotePresence records that person p has page stream of surface exposure
// open now, and reports whether they came: no page of theirs was open,
// this one included (its own refresh is no coming). A row that cannot be
// read or written is logged and not counted as a coming: presence is a
// hint, never a gate.
func (h *Handler) NotePresence(ctx context.Context, tenantID, exposure, stream string, p SurfacePerson) bool {
	st := h.presenceStore()
	if st == nil {
		return false
	}
	now := h.clock().UTC()
	// "" leaves out no page: the page's own live row, read before the
	// upsert, makes its 15 s refresh no new coming.
	came := !presentElsewhere(ctx, st, tenantID, exposure, p.Subject, "", now)
	if err := st.WorkspaceExposurePresenceNote(ctx, tenantID, exposure, p.Subject, stream, p.Role, now, now.Add(-PresentWithin), now.Add(-PresenceDay)); err != nil {
		slog.WarnContext(ctx, "fluid surface: presence could not be recorded", "exposure_id", exposure, "err", err)
		return false
	}
	return came
}

// LeavePresence records that page stream of person p went now, and reports
// whether they went: no other page of theirs is open (several tabs, or
// pages on several replicas, keep them present).
func (h *Handler) LeavePresence(ctx context.Context, tenantID, exposure, stream string, p SurfacePerson) bool {
	st := h.presenceStore()
	if st == nil {
		return false
	}
	now := h.clock().UTC()
	if err := st.WorkspaceExposurePresenceLeave(ctx, tenantID, exposure, p.Subject, stream, p.Role, now); err != nil {
		slog.WarnContext(ctx, "fluid surface: a page's leaving could not be recorded", "exposure_id", exposure, "err", err)
		return false
	}
	return !presentElsewhere(ctx, st, tenantID, exposure, p.Subject, stream, now)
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
// never the member's. At most one coming and one going per member a minute
// on this replica, each on its own count, so a quick come-and-go still
// tells the going; over that it is dropped, and Surface op=state still
// says.
func (h *Handler) PublishPresence(ctx context.Context, row store.WorkspaceRow, exposure, member string, present bool) Answer {
	dir := "went"
	if present {
		dir = "came"
	}
	if ok, wait := h.Rate.Allow("presence/"+row.ID+"/"+exposure+"/"+member+"/"+dir, 1); !ok {
		return throttled(wait, "a member's coming or going is told at most once a minute")
	}
	body, err := json.Marshal(presenceMessage{Fluid: fluid.Version, Kind: fluid.KindPresence, Member: member, Present: present})
	if err != nil {
		return refusal(http.StatusInternalServerError, "internal", "the presence notice could not be encoded")
	}
	return h.publishForSurface(ctx, row, fluid.ChannelInput, body, wsspec.PublisherRuntime, SurfacePerson{}, nil)
}

// DropPresence removes page stream of subject and records nothing else: no
// last_seen and no notice. The stream's end when the person was refused
// (unshared, disabled, deleted or erased), so an erasure that removed
// their rows is not undone by their open page's leaving.
func (h *Handler) DropPresence(ctx context.Context, tenantID, exposure, stream, subject string) {
	st := h.presenceStore()
	if st == nil {
		return
	}
	if err := st.WorkspaceExposurePresenceDrop(ctx, tenantID, exposure, subject, stream); err != nil {
		slog.WarnContext(ctx, "fluid surface: a refused page's presence could not be removed", "exposure_id", exposure, "err", err)
	}
}
