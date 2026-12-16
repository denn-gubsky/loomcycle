package snapshot

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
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
	ExposureID   string                        `json:"exposure_id"`
	Title        string                        `json:"title"`
	Kind         string                        `json:"kind"`
	Port         int                           `json:"port"`
	IdleTimeoutS *int                          `json:"idle_timeout_s,omitempty"`
	Tree         string                        `json:"tree"`
	Data         *string                       `json:"data,omitempty"`
	Design       *string                       `json:"design,omitempty"`
	Feeds        *string                       `json:"feeds,omitempty"`
	Persist      string                        `json:"persist"`
	ParkedAt     time.Time                     `json:"parked_at"`
	Shared       bool                          `json:"shared,omitempty"`
	WithFeeds    bool                          `json:"shared_with_feeds,omitempty"`
	Members      []WorkspaceSurfaceMemberEntry `json:"members"`
	Assets       []WorkspaceSurfaceAssetEntry  `json:"assets"`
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

// surfaceRestoreRun is the run id a restored surface is written under for
// the moment between its create and its park: no run has it, and the park
// clears it.
const surfaceRestoreRun = "snapshot-restore"

// captureParkedSurface is the parked persistent surface of durable row r,
// or nil when it keeps none. A row it cannot read travels without it, with
// the reason a capture warning would give.
func captureParkedSurface(ctx context.Context, s store.Store, r store.WorkspaceRow) (*WorkspaceSurfaceEntry, error) {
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
			Shared: e.Shared, WithFeeds: e.SharedWithFeeds, Members: []WorkspaceSurfaceMemberEntry{}, Assets: []WorkspaceSurfaceAssetEntry{}}
		if e.ParkedAt != nil {
			out.ParkedAt = e.ParkedAt.UTC()
		}
		ms, err := s.WorkspaceExposureMemberList(ctx, e.TenantID, e.ID)
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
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
		return out, nil
	}
	return nil, nil
}

// surfaceFiles are the files a surface's park copies: its pictures and its
// custom components' scripts.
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

// maxRestoredAssets bounds what one restored surface's copies may hold:
// the largest workspace.surface.persist.max_asset_mb allows.
const maxRestoredAssets = 256 << 20

// CheckWorkspaceSurfaceEntry refuses a surface entry no park could have
// written: an id that is not an exposure id, a tree or record that does not
// read, a member or asset of a shape the surface never holds.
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
	tree, err := fluid.ParseTree([]byte(s.Tree))
	if err != nil {
		return fmt.Errorf("surface: its tree does not read: %v", err)
	}
	rec := s.Persist
	if _, ok := store.ParsePersist(&rec); !ok {
		return errors.New("surface: its persistence record does not read")
	}
	for _, m := range s.Members {
		if (m.Kind != store.WorkspaceMemberUser && m.Kind != store.WorkspaceMemberGroup) ||
			(m.Role != store.WorkspaceRoleViewer && m.Role != store.WorkspaceRoleParticipant) || m.MemberID == "" {
			return fmt.Errorf("surface: member %s:%s as %q is not an entry a surface holds", m.Kind, m.MemberID, m.Role)
		}
	}
	named := map[string]bool{}
	for _, p := range surfaceFiles(tree) {
		named[p] = true
	}
	total := 0
	for _, a := range s.Assets {
		if !named[a.Path] {
			return fmt.Errorf("surface: asset %q is not a file its tree names", a.Path)
		}
		total += len(a.Bytes)
	}
	if total > maxRestoredAssets {
		return fmt.Errorf("surface: its assets hold %d bytes, over %d", total, maxRestoredAssets)
	}
	return nil
}

// restoreParkedSurface writes entry e's parked surface on its restored row:
// created, its tree, data, design, feeds and record set, parked, its
// members and assets put. Anything refused is a warning, and the surface
// that could not be written whole is closed, never left half restored.
func restoreParkedSurface(ctx context.Context, s store.Store, row store.WorkspaceRow, sec *WorkspaceSurfaceEntry, where string, result *RestoreResult) {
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
	tree := sec.Tree
	if ok, err := s.WorkspaceExposureSetTree(ctx, row.TenantID, e.ID, nil, &tree); err != nil || !ok {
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
	// Feeds before members: a member write marks the row shared, and feeds
	// on a shared row need its share's opt-in (RFC IH D11), carried below.
	if sec.Feeds != nil {
		if ok, err := s.WorkspaceExposureSetFeeds(ctx, row.TenantID, e.ID, nil, sec.Feeds); err != nil || !ok {
			fail("its feeds could not be written")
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
	if len(sec.Members) > 0 {
		rows := make([]store.WorkspaceExposureMember, 0, len(sec.Members))
		for _, m := range sec.Members {
			rows = append(rows, store.WorkspaceExposureMember{Kind: m.Kind, MemberID: m.MemberID, Role: m.Role,
				GrantedByKind: m.GrantedByKind, GrantedBy: m.GrantedBy, CreatedAt: m.CreatedAt, ExpiresAt: m.ExpiresAt})
		}
		if err := s.WorkspaceExposureMemberPut(ctx, row.TenantID, e.ID, rows, true, 0, sec.WithFeeds); err != nil {
			fail("its members could not be written: " + err.Error())
			return
		}
	}
	if len(sec.Assets) > 0 {
		assets := make([]store.WorkspaceExposureAsset, 0, len(sec.Assets))
		for _, a := range sec.Assets {
			assets = append(assets, store.WorkspaceExposureAsset{Path: a.Path, SHA256: a.SHA256, MediaType: a.MediaType, Bytes: a.Bytes})
		}
		if err := s.WorkspaceExposureAssetsPut(ctx, row.TenantID, e.ID, assets); err != nil {
			warn("its pictures and scripts could not be written; they draw missing")
		}
	}
}
