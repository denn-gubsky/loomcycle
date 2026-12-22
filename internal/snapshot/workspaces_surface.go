package snapshot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A parked persistent surface travels with its durable workspace's row (RFC
// IH D31): the page as last drawn (tree, data, design), its record, its
// members and the pictures and scripts its park copied, so a restored
// workspace keeps its page and its people's access. It is restored parked,
// only where its workspace's row is restored: a run that opens the
// workspace adopts it, proving its grants on the target. Its queued events
// travel with the channels section, under the workspace's own prefix. Its
// feeds stay stopped, as while parked; an adoption checks each again.

// WorkspaceSurfaceEntry is a parked surface as it travels: never a
// credential (a feed names its source; an MCP feed's tool runs as the
// adopting run).
type WorkspaceSurfaceEntry struct {
	ExposureID   string    `json:"exposure_id"`
	Title        string    `json:"title"`
	Kind         string    `json:"kind"`
	Port         int       `json:"port"`
	IdleTimeoutS *int      `json:"idle_timeout_s,omitempty"`
	Tree         string    `json:"tree"`
	Data         *string   `json:"data,omitempty"`
	Design       *string   `json:"design,omitempty"`
	Feeds        *string   `json:"feeds,omitempty"`
	Persist      string    `json:"persist"`
	ParkedAt     time.Time `json:"parked_at"`
	// CreatedAt is when the page was first made: with the record's
	// persisted_at, the surface's origin, which a deletion of its owner on
	// the target is compared with (RFC IH §6.13.5).
	CreatedAt time.Time `json:"created_at"`
	Shared    bool      `json:"shared,omitempty"`
	WithFeeds bool      `json:"shared_with_feeds,omitempty"`
	// PresenceEvents is the owning agent's opt-in to presence notices
	// (RFC IH §6.8), restored with the members it is about.
	PresenceEvents bool                          `json:"presence_events,omitempty"`
	Members        []WorkspaceSurfaceMemberEntry `json:"members"`
	Assets         []WorkspaceSurfaceAssetEntry  `json:"assets"`
	// Media are the pinned pictures its tree shows (RFC IR §4.11), within
	// the capture's media bound; MediaOmitted names those over it and every
	// video, sound and caption file, which a restored surface draws missing.
	Media        []WorkspaceSurfaceMediaEntry `json:"media,omitempty"`
	MediaOmitted []string                     `json:"media_omitted,omitempty"`
}

// WorkspaceSurfaceMediaEntry is one pinned medium as it travels.
type WorkspaceSurfaceMediaEntry struct {
	SHA256    string `json:"sha256"`
	MediaType string `json:"media_type"`
	Bytes     []byte `json:"bytes"`
}

// SurfaceMediaBounds is this host's surface media store as a restored
// parked surface's pictures are held to it: workspace.surface.media's
// per-picture and per-tenant bounds.
type SurfaceMediaBounds struct {
	MaxPictureBytes, MaxTenantBytes int64
}

// WorkspaceSurfaceMemberEntry is one member entry as it travels.
type WorkspaceSurfaceMemberEntry struct {
	Kind          string     `json:"kind"`
	MemberID      string     `json:"member_id"`
	Role          string     `json:"role"`
	GrantedByKind string     `json:"granted_by_kind"`
	GrantedBy     string     `json:"granted_by"`
	CreatedAt     time.Time  `json:"created_at"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
}

// WorkspaceSurfaceAssetEntry is one copied picture or script as it travels.
type WorkspaceSurfaceAssetEntry struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	MediaType string `json:"media_type"`
	Bytes     []byte `json:"bytes"`
}

// SurfaceMemberCheck is this host's sharing, as a restored surface's
// members are held to it: workspace.surface.sharing's switch and bounds,
// and its directory, in the entry's own tenant.
type SurfaceMemberCheck struct {
	Enabled        bool
	MaxMembers     int
	MaxTTL         time.Duration
	AllowWithFeeds bool
	// ValidID is the share's own check of an entry's id (no reserved
	// subject, no wildcard, no tenant-wide entry).
	ValidID func(id string) bool
	// UserActive reports an active user of the tenant; GroupExists a
	// group of it.
	UserActive  func(ctx context.Context, tenantID, subject string) (bool, error)
	GroupExists func(ctx context.Context, tenantID, group string) (bool, error)
}

// surfaceRestoreRun is the run id a restored surface is written under for
// the moment between its create and its park: no run has it, and the park
// clears it.
const surfaceRestoreRun = "snapshot-restore"

// captureParkedSurface is the parked persistent surface of durable row r,
// or nil when it keeps none. A row it cannot read travels without it, with
// the reason a capture warning would give.
// mediaBudget is what is left of a capture's media bound, and the pictures
// it already carries by (tenant, hash): one several surfaces show travels
// and is charged once, with the first, and restore finds it held for the
// rest.
type mediaBudget struct {
	left    int64
	carried map[string]bool
}

func captureParkedSurface(ctx context.Context, s store.Store, r store.WorkspaceRow, budget *mediaBudget) (*WorkspaceSurfaceEntry, error) {
	if r.Lifetime != store.WorkspaceLifetimeDurable {
		return nil, nil
	}
	list, err := s.WorkspaceExposureListByWorkspace(ctx, r.TenantID, r.ID)
	if err != nil {
		return nil, err
	}
	for _, e := range list {
		if !e.Parked() || e.FluidTree == nil || e.Persist == nil || e.TenantID != r.TenantID || e.UserID != r.UserID {
			continue
		}
		out := &WorkspaceSurfaceEntry{ExposureID: e.ID, Title: e.Title, Kind: e.Kind, Port: e.Port, IdleTimeoutS: e.IdleTimeoutS,
			Tree: *e.FluidTree, Data: e.FluidData, Design: e.FluidDesign, Feeds: e.FluidFeeds, Persist: *e.Persist,
			Shared: e.Shared, WithFeeds: e.SharedWithFeeds, PresenceEvents: e.PresenceEvents, Members: []WorkspaceSurfaceMemberEntry{}, Assets: []WorkspaceSurfaceAssetEntry{}}
		out.CreatedAt = e.CreatedAt.UTC()
		if e.ParkedAt != nil {
			out.ParkedAt = e.ParkedAt.UTC()
		}
		ms, err := s.WorkspaceExposureMemberList(ctx, e.TenantID, e.ID)
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			if m.Kind == store.WorkspaceMemberRun {
				// A run member ends with the run that added it (D29): a
				// parked surface keeps none, and a restore restarts no run.
				continue
			}
			out.Members = append(out.Members, WorkspaceSurfaceMemberEntry{Kind: m.Kind, MemberID: m.MemberID, Role: m.Role,
				GrantedByKind: m.GrantedByKind, GrantedBy: m.GrantedBy, CreatedAt: m.CreatedAt.UTC(), ExpiresAt: m.ExpiresAt})
		}
		tree, err := fluid.ParseTree([]byte(*e.FluidTree))
		if err != nil {
			return out, nil
		}
		for _, p := range surfaceFiles(tree) {
			a, err := s.WorkspaceExposureAssetGet(ctx, e.TenantID, e.ID, p)
			var nf *store.ErrNotFound
			if errors.As(err, &nf) {
				continue
			}
			if err != nil {
				return nil, err
			}
			out.Assets = append(out.Assets, WorkspaceSurfaceAssetEntry{Path: a.Path, SHA256: a.SHA256, MediaType: a.MediaType, Bytes: a.Bytes})
		}
		// Its pinned pictures, prepared reactions' included, within what is
		// left of the capture's media bound; one the tenant no longer holds
		// draws missing here already and travels as nothing.
		for _, sha := range fluid.MediaRefs(tree) {
			key := e.TenantID + "\x00" + sha
			if budget.carried[key] {
				continue
			}
			// Asked first: video, audio and captions stay behind (RFC IR
			// ruling R5), and are not read to find that out.
			m, err := s.SurfaceMediaStat(ctx, e.TenantID, sha)
			if err == nil && strings.HasPrefix(m.MediaType, "image/") {
				m, err = s.SurfaceMediaGet(ctx, e.TenantID, sha)
			}
			var nf *store.ErrNotFound
			if errors.As(err, &nf) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if m.Data == nil || m.Size > budget.left {
				out.MediaOmitted = append(out.MediaOmitted, sha)
				continue
			}
			budget.left -= m.Size
			budget.carried[key] = true
			out.Media = append(out.Media, WorkspaceSurfaceMediaEntry{SHA256: m.SHA256, MediaType: m.MediaType, Bytes: m.Data})
		}
		return out, nil
	}
	return nil, nil
}

// surfaceFiles are the files a surface's park copies: its pictures and its
// custom components' scripts. Its video and audio, which a park copies too,
// stay out of a snapshot (RFC IR ruling R5).
func surfaceFiles(t fluid.Tree) []string {
	var out []string
	for _, p := range fluid.PictureFiles(t) {
		if fluid.PicturePath(p) {
			out = append(out, p)
		}
	}
	for _, n := range fluid.ComponentNames(t) {
		out = append(out, "components/"+n+".js")
	}
	return out
}

// The bounds a park holds its copies to (RFC IH D24), which a restored
// surface's are held to again: a snapshot file is input nobody has checked.
const (
	maxRestoredAssets    = 16 << 20
	maxRestoredComponent = 512 << 10
	componentMediaType   = "text/javascript; charset=utf-8"
)

// CheckWorkspaceSurfaceEntry refuses a surface entry no park could have
// written: an id that is not an exposure id, a kind a page does not have, a
// tree or record that does not read. Its copies and members are checked
// one by one at the restore, each dropped with a warning when refused.
func CheckWorkspaceSurfaceEntry(s *WorkspaceSurfaceEntry) error {
	if s == nil {
		return nil
	}
	if len(s.ExposureID) != 24 || strings.ToLower(s.ExposureID) != s.ExposureID {
		return fmt.Errorf("surface: exposure id %q is not one", s.ExposureID)
	}
	if _, err := hex.DecodeString(s.ExposureID); err != nil {
		return fmt.Errorf("surface: exposure id %q is not one", s.ExposureID)
	}
	if s.Kind != store.WorkspaceExposurePage && s.Kind != store.WorkspaceExposurePanel {
		return fmt.Errorf("surface: unknown kind %q", s.Kind)
	}
	if _, err := fluid.ParseTree([]byte(s.Tree)); err != nil {
		return fmt.Errorf("surface: its tree does not read: %v", err)
	}
	rec := s.Persist
	if _, ok := store.ParsePersist(&rec); !ok {
		return errors.New("surface: its persistence record does not read")
	}
	return nil
}

// ownerDeletedSince reports whether row's user was deleted on the target at
// or after surface sec's origin: the earlier of its record's persisted_at
// and its created_at, as the lifecycle's owner check reads it. With
// originKnown false (the snapshot's capture time is unknown, so the times
// the file states bound nothing) any deletion mark is a deletion since.
func ownerDeletedSince(ctx context.Context, s store.Store, row store.WorkspaceRow, sec *WorkspaceSurfaceEntry, originKnown bool) (bool, error) {
	at, marked, err := s.UserLastDeletedAt(ctx, row.TenantID, row.UserID)
	if err != nil || !marked {
		return false, err
	}
	if !originKnown {
		return true, nil
	}
	origin := sec.CreatedAt
	rec := sec.Persist
	if p, ok := store.ParsePersist(&rec); ok && !p.PersistedAt.IsZero() && (origin.IsZero() || p.PersistedAt.Before(origin)) {
		origin = p.PersistedAt
	}
	// An entry that names no origin at all is taken as the oldest: any
	// deletion is after it.
	return origin.IsZero() || !at.Before(origin), nil
}

// restoredAssets are the copies of sec a park could have written, as a
// park writes them: only files its tree names, each once, its media type
// from its path, its hash from its bytes (an entry whose stated hash
// differs is dropped), each within its own bound and all within the
// surface's. Every copy dropped is a warning.
func restoredAssets(sec *WorkspaceSurfaceEntry, warn func(string)) []store.WorkspaceExposureAsset {
	tree, err := fluid.ParseTree([]byte(sec.Tree))
	if err != nil {
		return nil
	}
	named := map[string]bool{}
	for _, p := range surfaceFiles(tree) {
		named[p] = true
	}
	seen := map[string]bool{}
	left := int64(maxRestoredAssets)
	var out []store.WorkspaceExposureAsset
	for _, a := range sec.Assets {
		media, most := componentMediaType, int64(maxRestoredComponent)
		if !strings.HasPrefix(a.Path, "components/") {
			media, most = fluid.PictureTypes[strings.ToLower(path.Ext(a.Path))], fluid.MaxPicture
		}
		sum := sha256.Sum256(a.Bytes)
		digest := hex.EncodeToString(sum[:])
		switch {
		case !named[a.Path] || media == "":
			warn(fmt.Sprintf("its copy %q is not a file its tree names; dropped", a.Path))
		case seen[a.Path]:
			warn(fmt.Sprintf("its copy %q is named twice; the second is dropped", a.Path))
		case a.SHA256 != digest:
			warn(fmt.Sprintf("its copy %q does not hash to what it says; dropped", a.Path))
		case int64(len(a.Bytes)) > most || int64(len(a.Bytes)) > left:
			warn(fmt.Sprintf("its copy %q is over its bound; dropped", a.Path))
		default:
			seen[a.Path] = true
			left -= int64(len(a.Bytes))
			out = append(out, store.WorkspaceExposureAsset{Path: a.Path, SHA256: digest, MediaType: media, Bytes: a.Bytes})
		}
	}
	return out
}

// restoredMedia puts the pinned pictures of sec this host takes and returns
// the hashes its tree names that the tenant holds afterwards. A snapshot
// file is input nobody has checked, so each is held to what a pin here
// writes: named by the tree, hashing to what it says, a picture the checker
// passes unchanged (it was stripped when it was pinned), within this host's
// per-picture bound and the tenant's quota. With media off here (bounds
// nil) none is put. Every picture that will draw missing is a note.
func restoredMedia(ctx context.Context, s store.Store, tenantID string, sec *WorkspaceSurfaceEntry, b *SurfaceMediaBounds, note func(string)) []string {
	tree, err := fluid.ParseTree([]byte(sec.Tree))
	if err != nil {
		return nil
	}
	named := fluid.MediaRefs(tree)
	if len(named) == 0 {
		return nil
	}
	want := map[string]bool{}
	for _, sha := range named {
		want[sha] = true
	}
	if len(sec.MediaOmitted) > 0 {
		note(fmt.Sprintf("%d of its pinned files did not travel: a snapshot carries pictures only, and those within its media bound; one this host does not hold draws missing", len(sec.MediaOmitted)))
	}
	if b == nil && len(sec.Media) > 0 {
		note("this host keeps no surface media (workspace.surface.media is off); its pictures draw missing")
	}
	seen := map[string]bool{}
	for _, m := range sec.Media {
		if b == nil {
			break
		}
		if seen[m.SHA256] {
			continue // a repeat of one already taken (or dropped)
		}
		seen[m.SHA256] = true
		sum := sha256.Sum256(m.Bytes)
		digest := hex.EncodeToString(sum[:])
		if !want[m.SHA256] || digest != m.SHA256 {
			// want holds only 64-hex hashes, so a forged name is never echoed.
			note("a picture it carries is not one its tree names, or does not hash to what it says; dropped")
			continue
		}
		info, clean, err := media.CheckPicture(m.Bytes, media.PictureLimits(b.MaxPictureBytes))
		if err != nil || !bytes.Equal(clean, m.Bytes) || info.MediaType != m.MediaType {
			note(fmt.Sprintf("its picture %s is not one a pin here would keep; it draws missing", m.SHA256))
			continue
		}
		row := store.SurfaceMedia{TenantID: tenantID, SHA256: digest, MediaType: info.MediaType, Size: int64(len(clean)),
			Width: info.Width, Height: info.Height, Frames: info.Frames, Data: clean}
		if _, err := s.SurfaceMediaPut(ctx, row, b.MaxTenantBytes); err != nil {
			note(fmt.Sprintf("its picture %s could not be kept (%v); it draws missing", m.SHA256, err))
		}
	}
	missing, err := s.SurfaceMediaMissing(ctx, tenantID, named)
	if err != nil {
		note("which of its pictures this host holds could not be read; none is referenced: " + err.Error())
		return nil
	}
	gone := map[string]bool{}
	for _, sha := range missing {
		gone[sha] = true
	}
	var refs []string
	for _, sha := range named {
		if !gone[sha] {
			refs = append(refs, sha)
		}
	}
	return refs
}

// restoredMembers are the entries of sec a share on this host would take
// (RFC IH §6.2): with sharing on, a well-formed id that is not the owner's,
// an active user or a group of the tenant, an expiry still ahead and
// within the TTL bound. Every entry dropped is a warning.
func restoredMembers(ctx context.Context, chk *SurfaceMemberCheck, row store.WorkspaceRow, sec *WorkspaceSurfaceEntry, warn func(string)) []store.WorkspaceExposureMember {
	if len(sec.Members) == 0 {
		return nil
	}
	if chk == nil || !chk.Enabled || chk.ValidID == nil || chk.UserActive == nil || chk.GroupExists == nil {
		warn("sharing is off here; its members are not restored")
		return nil
	}
	now := time.Now()
	var out []store.WorkspaceExposureMember
	for _, m := range sec.Members {
		who := m.Kind + ":" + m.MemberID
		exists, err := false, error(nil)
		switch {
		case m.Kind != store.WorkspaceMemberUser && m.Kind != store.WorkspaceMemberGroup,
			m.Role != store.WorkspaceRoleViewer && m.Role != store.WorkspaceRoleParticipant,
			!chk.ValidID(m.MemberID), m.Kind == store.WorkspaceMemberUser && m.MemberID == row.UserID:
			warn(fmt.Sprintf("its member %s is not an entry a share takes; dropped", who))
			continue
		case m.ExpiresAt != nil && (!m.ExpiresAt.After(now) || (chk.MaxTTL > 0 && m.ExpiresAt.After(now.Add(chk.MaxTTL)))):
			warn(fmt.Sprintf("its member %s has expired or ends past the bound; dropped", who))
			continue
		case m.Kind == store.WorkspaceMemberUser:
			exists, err = chk.UserActive(ctx, row.TenantID, m.MemberID)
		default:
			exists, err = chk.GroupExists(ctx, row.TenantID, m.MemberID)
		}
		if err != nil || !exists {
			warn(fmt.Sprintf("its member %s is no user or group of the tenant here; dropped", who))
			continue
		}
		out = append(out, store.WorkspaceExposureMember{Kind: m.Kind, MemberID: m.MemberID, Role: m.Role,
			GrantedByKind: m.GrantedByKind, GrantedBy: m.GrantedBy, CreatedAt: m.CreatedAt, ExpiresAt: m.ExpiresAt})
	}
	return out
}

// restoreParkedSurface writes entry e's parked surface on its restored row:
// created, its tree, data, design, feeds and record set, parked, its
// members and assets put. Anything refused is a warning, and the surface
// that could not be written whole is closed, never left half restored.
func restoreParkedSurface(ctx context.Context, s store.Store, row store.WorkspaceRow, sec *WorkspaceSurfaceEntry, opts RestoreOptions, where string, result *RestoreResult) {
	if sec == nil {
		return
	}
	warn := func(why string) {
		result.Warnings = append(result.Warnings, fmt.Sprintf("%s: its parked surface %s was not restored: %s", where, sec.ExposureID, why))
	}
	if err := CheckWorkspaceSurfaceEntry(sec); err != nil {
		warn(err.Error())
		return
	}
	if _, err := s.WorkspaceExposureGet(ctx, row.TenantID, sec.ExposureID); err == nil {
		warn("the target holds a page of that id")
		return
	}
	note := func(why string) {
		result.Warnings = append(result.Warnings, fmt.Sprintf("%s: its parked surface %s: %s", where, sec.ExposureID, why))
	}
	// A snapshot file is input nobody has checked: its times are held to
	// the capture time the target recorded for it, else the restore's now
	// (a parked_at ahead would hold off the idle close), and its data,
	// design and feeds pass the checks a write of them does.
	limit, known := restoreTimeLimit(opts.CapturedAt, time.Now().UTC())
	sec = sanitizedSurface(ctx, s, row.TenantID, sec, opts.SurfacePages, limit, note)
	// An owner deleted here after the surface came to be is gone (RFC IH
	// §6.13.5): a snapshot taken before the delete never brings it back.
	// With no capture time the target recorded, the file's own times bound
	// nothing, so any deletion mark of the owner refuses it.
	if gone, err := ownerDeletedSince(ctx, s, row, sec, known); err != nil {
		warn("its owner could not be checked: " + err.Error())
		return
	} else if gone && !known {
		warn("its owner has a deletion mark here and the snapshot's capture time is not one this host recorded (an inline snapshot), so when it was made cannot be told")
		return
	} else if gone {
		warn("its owner was deleted here after it was made")
		return
	}
	e, err := s.WorkspaceExposureCreate(ctx, store.WorkspaceExposure{ID: sec.ExposureID, TenantID: row.TenantID, UserID: row.UserID,
		WorkspaceID: row.ID, Port: sec.Port, Title: sec.Title, Kind: sec.Kind, WorkspaceName: row.Name, RunID: surfaceRestoreRun,
		IdleTimeoutS: sec.IdleTimeoutS}, 0)
	if err != nil {
		warn(err.Error())
		return
	}
	fail := func(why string) {
		warn(why)
		if _, err := s.WorkspaceExposureClose(ctx, row.TenantID, e.ID, store.WorkspaceExposureClosedReleased, time.Now()); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s: a half-restored surface %s could not be closed: %v", where, e.ID, err))
		}
	}
	// Its pinned pictures first, so the tree is written with refs to every
	// one this host now holds (RFC IR §4.11): one it cannot hold draws
	// missing, and the agent pins it again from its source.
	refs := restoredMedia(ctx, s, row.TenantID, sec, opts.SurfaceMedia, note)
	tree := sec.Tree
	if ok, err := s.WorkspaceExposureSetTreeMedia(ctx, row.TenantID, e.ID, nil, &tree, refs); err != nil || !ok {
		fail("its tree could not be written")
		return
	}
	if sec.Data != nil {
		if ok, err := s.WorkspaceExposureSetData(ctx, row.TenantID, e.ID, nil, sec.Data); err != nil || !ok {
			fail("its data could not be written")
			return
		}
	}
	if sec.Design != nil {
		if ok, err := s.WorkspaceExposureSetDesign(ctx, row.TenantID, e.ID, nil, sec.Design); err != nil || !ok {
			fail("its design could not be written")
			return
		}
	}
	persist := sec.Persist
	if ok, err := s.WorkspaceExposureSetPersist(ctx, row.TenantID, e.ID, nil, &persist, 0); err != nil || !ok {
		fail("its persistence record could not be written")
		return
	}
	if ok, err := s.WorkspaceExposurePark(ctx, row.TenantID, e.ID, surfaceRestoreRun, persist, sec.ParkedAt); err != nil || !ok {
		fail("it could not be parked")
		return
	}
	// Feeds only once the row is parked: before, a live row a run id holds
	// with feeds on it is one a feed runner could take up. And before
	// members: a member write marks the row shared, and feeds on a shared
	// row need its share's opt-in (RFC IH D11), carried below.
	if sec.Feeds != nil {
		if ok, err := s.WorkspaceExposureSetFeeds(ctx, row.TenantID, e.ID, nil, sec.Feeds); err != nil || !ok {
			fail("its feeds could not be written")
			return
		}
	}
	if rows := restoredMembers(ctx, opts.SurfaceMembers, row, sec, note); len(rows) > 0 {
		// The feeds opt-in stands only where this host allows it (D11).
		withFeeds := sec.WithFeeds && opts.SurfaceMembers.AllowWithFeeds
		if err := s.WorkspaceExposureMemberPut(ctx, row.TenantID, e.ID, rows, true, opts.SurfaceMembers.MaxMembers, withFeeds); err != nil {
			note("its members are not restored: " + err.Error())
		} else if sec.PresenceEvents {
			if _, err := s.WorkspaceExposureSetPresenceEvents(ctx, row.TenantID, e.ID, true); err != nil {
				note("its presence notices are not restored: " + err.Error())
			}
		}
	}
	if assets := restoredAssets(sec, note); len(assets) > 0 {
		if err := s.WorkspaceExposureAssetsPut(ctx, row.TenantID, e.ID, assets); err != nil {
			note("its pictures and scripts could not be written; they draw missing")
		}
	}
}

// sanitizedSurface is a copy of sec as a restore may write it (RFC IH D31):
// created_at, parked_at and the record's persisted_at held to now, an
// on_event other than queue taken as queue, and its data, design and feeds
// kept only when they pass the checks a write of them passes
// (fluid.ParseData within the largest data bound, the design resolved again
// from its own selection on this host, fluid.ParseStoredFeeds). What fails
// is dropped with a note: the page draws without it, and an adopting run
// writes it again.
func sanitizedSurface(ctx context.Context, s store.Store, tenantID string, sec *WorkspaceSurfaceEntry, pages *SurfacePageBounds, now time.Time, note func(string)) *WorkspaceSurfaceEntry {
	out := *sec
	if out.IdleTimeoutS != nil {
		v := *out.IdleTimeoutS
		if pages == nil || v < pages.MinIdleTimeoutS || v > pages.MaxIdleTimeoutS {
			note(fmt.Sprintf("its idle_timeout_s %d is outside this host's bound (workspace.expose.max_idle_timeout_s); restored with the operator's default", v))
			out.IdleTimeoutS = nil
		}
	}
	var feedOpts fluid.FeedOptions
	if pages != nil {
		feedOpts = pages.Feeds
	}
	// now is the latest a time of the surface may be (restoreTimeLimit).
	capAt := func(t time.Time) time.Time {
		if t.After(now) {
			return now
		}
		return t
	}
	out.CreatedAt = capAt(out.CreatedAt)
	out.ParkedAt = capAt(out.ParkedAt)
	rec := out.Persist
	if p, ok := store.ParsePersist(&rec); ok {
		p.PersistedAt = capAt(p.PersistedAt)
		if p.OnEvent != store.SurfaceOnEventQueue {
			note(fmt.Sprintf("its on_event %q is not taken here; restored as queue", p.OnEvent))
			p.OnEvent = store.SurfaceOnEventQueue
		}
		// Whom a member's event starts runs as is never taken from a
		// file: a run or the owner records it again here (RFC IH P4b).
		// Nor is a start in flight, or the hour's count, of another host.
		p.Starter, p.Starting, p.Starts = nil, nil, nil

		if b, err := json.Marshal(p); err == nil {
			out.Persist = string(b)
		}
	}
	if out.Data != nil {
		limit := fluid.MaxMaxDataBytes
		if pages != nil && pages.MaxDataBytes > 0 && pages.MaxDataBytes < limit {
			limit = pages.MaxDataBytes
		}
		if _, err := fluid.ParseData([]byte(*out.Data)); err != nil || len(*out.Data) > limit {
			note("its data does not read or is over its bound; dropped")
			out.Data = nil
		}
	}
	if out.Design != nil {
		d, why := restoredDesign(ctx, s, tenantID, *out.Design)
		if why != "" {
			note("its design " + why + "; dropped")
			out.Design = nil
		} else {
			out.Design = &d
		}
	}
	if out.Feeds != nil {
		if feeds, why := restoredFeeds(*out.Feeds, feedOpts); why != "" {
			note("its feeds " + why + "; dropped")
			out.Feeds = nil
		} else {
			out.Feeds = feeds
		}
	}
	return &out
}

// restoredFeeds is stored feeds raw rebuilt from their declarations alone,
// each checked by fluid.ParseFeeds with this host's bounds: what the core
// resolved for them (source), where they read to (cursor, started) and
// their failure count are the snapshot's word, never kept. An adopting run
// resolves each source again for itself (D30). nil with no feed left.
func restoredFeeds(raw string, opt fluid.FeedOptions) (*string, string) {
	stored, err := fluid.ParseStoredFeeds([]byte(raw))
	if err != nil {
		return nil, "do not read"
	}
	if len(stored.Feeds) == 0 {
		return nil, ""
	}
	decl := make(map[string]fluid.Feed, len(stored.Feeds))
	for name, f := range stored.Feeds {
		decl[name] = f.Feed
	}
	b, err := json.Marshal(decl)
	if err != nil {
		return nil, "do not encode"
	}
	parsed, err := fluid.ParseFeeds(b, opt)
	if err != nil {
		return nil, "are not feeds a surface here may declare: " + err.Error()
	}
	next := fluid.StoredFeeds{Rev: stored.Rev, Feeds: make(map[string]fluid.StoredFeed, len(parsed))}
	for name, f := range parsed {
		next.Feeds[name] = fluid.StoredFeed{Feed: f}
	}
	out, err := json.Marshal(next)
	if err != nil {
		return nil, "do not encode"
	}
	text := string(out)
	return &text, ""
}

// SurfacePageBounds are this host's bounds a restored parked surface's page
// settings are held to: workspace.expose's idle timeout range and
// workspace.surface's feed bounds. nil restores no page idle timeout (the
// operator's default applies) and checks feeds with fluid's defaults.
type SurfacePageBounds struct {
	MinIdleTimeoutS, MaxIdleTimeoutS int
	// MaxDataBytes is workspace.surface.max_data_bytes: a restored data
	// model past it is dropped, as a write of it here is refused. 0 holds
	// it to fluid.MaxMaxDataBytes only.
	MaxDataBytes int
	Feeds        fluid.FeedOptions
}

// restoredDesign is the stored design raw resolved again on this host from
// its own selection (system, overrides, theme, blend_host), as Surface
// op=design resolves one: a built-in, or the tenant's DesignSystemDef of
// that name, each font:<name> through the tenant's FontDefs. Its revision
// and who set its theme are kept. why is non-empty when it is refused: the
// resolved form a snapshot carries is never written as it is.
func restoredDesign(ctx context.Context, s store.Store, tenantID, raw string) (design, why string) {
	st, err := fluid.ParseDesignState([]byte(raw))
	if err != nil {
		return "", "does not read"
	}
	sel := fluid.DesignSelection{System: st.System, Overrides: st.Overrides, Theme: st.Theme, BlendHost: st.BlendHost}
	fonts := restoreFontLookup(ctx, s, tenantID)
	var d fluid.DesignState
	if fluid.IsBuiltinDesign(sel.System) {
		d, err = fluid.ResolveDesignWithFonts(sel, fonts)
	} else {
		def, gerr := s.DesignSystemDefGetActive(ctx, tenantID, sel.System)
		if gerr != nil || def.Retired || def.TenantID != tenantID {
			return "", fmt.Sprintf("names design system %q, which this tenant does not have here", sel.System)
		}
		d, err = fluid.ResolveStoredDesignWithFonts(sel, def.Definition, fonts)
	}
	if err != nil {
		return "", "does not resolve here: " + err.Error()
	}
	if st.Rev > 0 {
		d.Rev = st.Rev
	}
	if st.SetBy == fluid.SetByPerson {
		d.SetBy = fluid.SetByPerson
	}
	b, err := json.Marshal(d)
	if err != nil {
		return "", "does not encode"
	}
	return string(b), ""
}

// restoreFontLookup resolves a design's font:<name> through tenantID's
// active FontDefs on this host, as the Surface tool does.
func restoreFontLookup(ctx context.Context, s store.Store, tenantID string) fluid.FontLookup {
	return func(name string) (fluid.TenantFont, bool, error) {
		row, err := s.FontDefGetActive(ctx, tenantID, name)
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return fluid.TenantFont{}, false, nil
		}
		if err != nil {
			return fluid.TenantFont{}, false, err
		}
		if row.Retired || row.TenantID != tenantID {
			return fluid.TenantFont{}, false, nil
		}
		var body struct {
			Faces []fluid.TenantFontFace `json:"faces"`
		}
		if err := json.Unmarshal(row.Definition, &body); err != nil {
			return fluid.TenantFont{}, false, fmt.Errorf("font %q's definition does not read: %w", name, err)
		}
		return fluid.TenantFont{Name: row.Name, Version: row.Version, Faces: body.Faces}, true, nil
	}
}

// restoreTimeLimit is the latest a restored surface's times may be, and
// whether it is a capture time the target recorded: the snapshot row's
// capture time when set and not ahead of now (a surface cannot have come to
// be after the snapshot that holds it, so a forged time never lands between
// a deletion mark written after the capture and the restore), else now, and
// known false.
func restoreTimeLimit(captured, now time.Time) (time.Time, bool) {
	if captured.IsZero() || captured.After(now) {
		return now, false
	}
	return captured.UTC(), true
}
