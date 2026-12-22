package builtin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// Pinning at render (RFC IR §4.2, §10). When a tree the agent sends names a
// file of the store (a document's asset, a volume file, an inbox file), the
// Surface tool reads it here, in the run's own call, through the check the
// matching tool would make: the Document grant and its hooks for an asset,
// the Read grant, the volume's binding and fence for a volume or inbox
// file. The bytes are checked by signature, stripped of Exif and XMP, kept
// once per tenant by their SHA-256, and the hash is written beside the
// source as "media". The page then loads only the hash.

// SurfaceMediaStore is what pinning writes in the store.
type SurfaceMediaStore interface {
	SurfaceMediaPut(ctx context.Context, m store.SurfaceMedia, maxTenantBytes int64) (store.SurfaceMedia, error)
	SurfaceMediaMissing(ctx context.Context, tenantID string, shas []string) ([]string, error)
	WorkspaceExposureSetTreeMedia(ctx context.Context, tenantID, id string, from, to *string, shas []string) (bool, error)
}

// maxPinsPerCommand bounds the store sources one command reads; a source
// named twice is read once.
const maxPinsPerCommand = 32

// pictureExtTypes are the picture types a store path's extension may name,
// for the agreement between the name and the bytes (§4.6). SVG is no store
// source's: it stays a live workspace file's.
var pictureExtTypes = map[string]string{
	".png": media.TypePNG, ".jpg": media.TypeJPEG, ".jpeg": media.TypeJPEG,
	".gif": media.TypeGIF, ".webp": media.TypeWebP, ".avif": media.TypeAVIF,
}

// mediaBounds are workspace.surface.media's bounds in bytes, their
// defaults for a field left unset.
func (s *Surface) mediaBounds() (perPicture, perTenant int64) {
	m := s.Config.Media
	pic, ten := m.MaxPictureMB, m.MaxTenantMB
	if pic <= 0 {
		pic = config.DefaultWorkspaceSurfaceMediaMaxPictureMB
	}
	if ten <= 0 {
		ten = config.DefaultWorkspaceSurfaceMediaMaxTenantMB
	}
	return int64(pic) << 20, int64(ten) << 20
}

// pinMedia pins the store sources of next, the tree a command makes from
// cur, in place. A source cur already holds with the same hash keeps it:
// the surface keeps what it pinned (Q3), and nothing is read again. Any
// other store source is read and pinned afresh, so a hash the agent wrote
// beside a source is never trusted. A bare hash must be one the tenant
// holds. The tree is checked again after, since each hash adds bytes.
func (s *Surface) pinMedia(ctx context.Context, tenantID string, cur, next fluid.Tree) (tools.Result, bool) {
	if refusal, ok := s.admitClips(cur, next); !ok {
		return refusal, false
	}
	sites, write := fluid.EditSources(next)
	if len(sites) == 0 {
		return tools.Result{}, true
	}
	kept := map[string]bool{}
	shown := map[string]bool{} // every hash cur already names
	for _, site := range fluid.SourceSites(cur) {
		if src, ok := fluid.ParseSource(site.Raw()); ok && src.Media != "" {
			shown[src.Media] = true
			if src.IsStore() {
				kept[src.Key()+"\x00"+src.Media] = true
			}
		}
	}
	// Every hash the tree would keep must be one the tenant still holds: a
	// bare one, and one kept from the current tree (a restored surface's
	// may never have come with it, and a lapsed one may be collected).
	var held []string
	for _, site := range sites {
		if src, ok := fluid.ParseSource(site.Raw()); ok && src.Media != "" &&
			(src.Kind == fluid.SourceMedia || kept[src.Key()+"\x00"+src.Media]) {
			held = append(held, src.Media)
		}
	}
	gone := map[string]bool{}
	if len(held) > 0 {
		if s.Media == nil {
			return workspaceRefusal("media_off", "this runtime keeps no surface media"), false
		}
		missing, err := s.Media.SurfaceMediaMissing(ctx, tenantID, held)
		if err != nil {
			slog.WarnContext(ctx, "surface: cannot read the media store", "tenant", tenantID, "err", err)
			return workspaceRefusal("internal", "the surface media store could not be read"), false
		}
		for _, sha := range missing {
			gone[sha] = true
		}
	}
	pinned := map[string]string{} // source key -> hash, read once per command
	for _, site := range sites {
		raw := site.Raw()
		src, ok := fluid.ParseSource(raw)
		if !ok {
			continue
		}
		if src.Kind == fluid.SourceMedia {
			// A bare hash the surface already shows stays though the
			// tenant lacks it (a restored surface whose picture did not come
			// with it): it draws missing, as it already does, and is left out
			// of the refs. Only a new one must be held.
			if gone[src.Media] && !shown[src.Media] {
				// Under R1 any run of the tenant may show a hash it
				// holds, so saying which one it lacks tells nothing more.
				return workspaceRefusal("media_unknown", fmt.Sprintf("this tenant holds no pinned media %s; name a store source (document, volume or inbox) to pin it", src.Media)), false
			}
			continue
		}
		// A kept source whose file is gone is read again, as a new one is.
		// A clip's is one cur holds (admitClips): it is no picture to pin.
		if !src.IsStore() || clipSite(site) || (kept[src.Key()+"\x00"+src.Media] && !gone[src.Media]) {
			continue
		}
		if !s.Config.Media.Enabled || s.Media == nil {
			return workspaceRefusal("media_off", fmt.Sprintf("node %q: a surface shows a file of the store only when workspace.surface.media.enabled is on; show a workspace file with src.file instead", site.Node)), false
		}
		sha, done := pinned[src.Key()]
		if !done {
			if len(pinned) == maxPinsPerCommand {
				return workspaceRefusal("media_too_many", fmt.Sprintf("one command pins at most %d store files; send the rest in a later patch", maxPinsPerCommand)), false
			}
			var refusal tools.Result
			sha, refusal, ok = s.pinOne(ctx, tenantID, src)
			if !ok {
				return refusal, false
			}
			pinned[src.Key()] = sha
		}
		withHash, err := fluid.WithMedia(raw, sha)
		if err != nil {
			return workspaceRefusal("invalid_tree", err.Error()), false
		}
		if err := site.Set(withHash); err != nil {
			return workspaceRefusal("invalid_tree", err.Error()), false
		}
	}
	if len(pinned) > 0 {
		if err := write(); err != nil {
			return workspaceRefusal("invalid_tree", err.Error()), false
		}
		if err := fluid.Validate(next.Root, s.limits()); err != nil {
			return workspaceRefusal("invalid_tree", err.Error()), false
		}
	}
	return tools.Result{}, true
}

// admitClips refuses a video or audio node the operator has not let surfaces
// show. A clip's own files and captions are the workspace's: a source from
// the store is not pinned yet (RFC IR §12, PR 4), nor may a tree name a
// length, which only that pin may write. What cur already holds stays, so a
// switch turned off, or a restored surface's pinned clip, does not stop
// every later patch.
func (s *Surface) admitClips(cur, next fluid.Tree) (tools.Result, bool) {
	if !s.Config.Media.Enabled || !s.Config.Media.Video {
		had := fluid.ClipNodes(cur)
		for _, id := range fluid.ClipNodes(next) {
			if !slices.Contains(had, id) {
				return workspaceRefusal("media_video_off", fmt.Sprintf("node %q: a surface shows video and audio only when workspace.surface.media.enabled and .video are on", id)), false
			}
		}
	}
	type held struct {
		role fluid.SiteRole
		src  fluid.Source
	}
	had := map[held]bool{}
	for _, site := range fluid.SourceSites(cur) {
		if src, ok := fluid.ParseSource(site.Raw()); ok {
			had[held{site.Role, src}] = true
		}
	}
	for _, site := range fluid.SourceSites(next) {
		src, ok := fluid.ParseSource(site.Raw())
		if !ok || had[held{site.Role, src}] {
			continue
		}
		if clipSite(site) && src.Kind != fluid.SourceFile {
			return workspaceRefusal("media_type_refused", fmt.Sprintf("node %q: video, audio and captions are shown from a workspace file only: name it with {file: path}", site.Node)), false
		}
		if src.DurationMS != 0 {
			return workspaceRefusal("invalid_tree", fmt.Sprintf("node %q: duration_ms is the core's to write; leave it out", site.Node)), false
		}
	}
	return tools.Result{}, true
}

func clipSite(s fluid.SourceSite) bool {
	return s.Role == fluid.SiteClip || s.Role == fluid.SiteCaptions
}

// pinOne reads src with the run's authority, checks it as a picture and
// keeps it in the tenant's media store, answering its hash.
func (s *Surface) pinOne(ctx context.Context, tenantID string, src fluid.Source) (string, tools.Result, bool) {
	perPicture, perTenant := s.mediaBounds()
	var (
		b        []byte
		declared string // the type the source's name or record says
		name     string // the source as the refusal names it
	)
	switch src.Kind {
	case fluid.SourceDocument:
		name = fmt.Sprintf("document %s/%s", src.Scope, src.ChunkID)
		ref := dataRef{raw: "document:" + src.Scope + "/" + src.ChunkID, kind: refDocument, scope: src.Scope, chunkID: src.ChunkID}
		if res, ok := checkRefGrant(ctx, ref, false, "Surface", "Show a workspace file with src.file"); !ok {
			return "", res, false
		}
		if s.Docs == nil {
			return "", workspaceRefusal("media_unavailable", "documents are not available on this runtime"), false
		}
		// The chunk as get_chunk reads it first: its document's rules, a
		// deleted document and a withheld chunk all refuse here, as they
		// would refuse the Document tool. ReadAsset alone is the HTTP
		// route's read and checks less.
		if _, _, res, ok := (refStores{Docs: s.Docs}).readChunk(ctx, ref); !ok {
			return "", res, false
		}
		mt, data, found, err := s.Docs.ReadAsset(ctx, src.Scope, src.ChunkID)
		if err != nil {
			// The log carries no request-derived value: a store error can
			// quote what it failed on, and run data reaching a log is what
			// CodeQL flags (as in file_ocr.go).
			slog.WarnContext(ctx, "surface: a document's asset could not be read for a pin")
			return "", workspaceRefusal("media_unavailable", name+" could not be read"), false
		}
		if !found {
			return "", workspaceRefusal("media_not_found", name+" has no image asset you may read"), false
		}
		b, declared = data, mt
	case fluid.SourceVolume, fluid.SourceInbox:
		vol := src.Volume
		if src.Kind == fluid.SourceInbox {
			vol = "inbox"
		}
		name = "volume:" + vol + ":" + src.Path
		ref := dataRef{raw: name, kind: refVolume, volume: vol, path: src.Path}
		if res, ok := checkRefGrant(ctx, ref, false, "Surface", "Show a workspace file with src.file"); !ok {
			return "", res, false
		}
		data, err := readVolumeBytes(ctx, ref, perPicture)
		if err != nil {
			return "", workspaceRefusal("media_unavailable", err.Error()), false
		}
		b = data
		declared = pictureExtTypes[strings.ToLower(path.Ext(src.Path))]
		if declared == "" {
			return "", workspaceRefusal("media_type_refused", name+": a pinned picture's name ends .png, .jpg, .jpeg, .gif, .webp or .avif"), false
		}
	default:
		return "", workspaceRefusal("invalid_tree", "not a store source"), false
	}
	info, clean, err := media.CheckPicture(b, media.PictureLimits(perPicture))
	if err != nil {
		return "", workspaceRefusal(media.Code(err), fmt.Sprintf("%s: %v", name, err)), false
	}
	if info.MediaType != declared {
		return "", workspaceRefusal("media_type_refused", fmt.Sprintf("%s is named %s but its bytes are %s", name, declared, info.MediaType)), false
	}
	sum := sha256.Sum256(clean)
	m := store.SurfaceMedia{TenantID: tenantID, SHA256: hex.EncodeToString(sum[:]), MediaType: info.MediaType,
		Size: int64(len(clean)), Width: info.Width, Height: info.Height, Frames: info.Frames, Data: clean}
	if _, err := s.Media.SurfaceMediaPut(ctx, m, perTenant); err != nil {
		var quota *store.ErrSurfaceMediaQuota
		if errors.As(err, &quota) {
			return "", workspaceRefusal("media_quota", fmt.Sprintf("%s would take the tenant's surface media past %d MiB", name, perTenant>>20)), false
		}
		slog.WarnContext(ctx, "surface: cannot keep pinned media", "tenant", tenantID, "err", err)
		return "", workspaceRefusal("internal", "the pinned file could not be kept"), false
	}
	return m.SHA256, tools.Result{}, true
}

// setTree stores t, the tree a command made from cur, by compare-and-set
// and, in the same transaction, the media it refers to (RFC IR §10), its
// prepared reactions' included, so nothing it may show is collected.
// Without a media store it is the plain write. A hash the tenant lacks that cur already showed (pinMedia lets it stay:
// a restored surface whose picture did not come) draws missing and is no
// ref. Any other hash the tenant lacks stays among the refs, so the write is
// refused: a picture pinned for this write and released before it (an
// erasure) is never dropped silently.
func (s *Surface) setTree(ctx context.Context, tenantID, id string, from *string, cur, t fluid.Tree, text string) (bool, error) {
	if s.Media == nil {
		return s.Store.WorkspaceExposureSetTree(ctx, tenantID, id, from, &text)
	}
	refs := fluid.MediaRefs(t)
	if shown := fluid.MediaRefs(cur); len(refs) > 0 && len(shown) > 0 {
		missing, err := s.Media.SurfaceMediaMissing(ctx, tenantID, refs)
		if err != nil {
			return false, err
		}
		refs = slices.DeleteFunc(refs, func(sha string) bool { return slices.Contains(missing, sha) && slices.Contains(shown, sha) })
	}
	return s.Media.WorkspaceExposureSetTreeMedia(ctx, tenantID, id, from, &text, refs)
}
