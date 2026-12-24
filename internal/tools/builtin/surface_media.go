package builtin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"slices"
	"strings"
	"time"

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
// file. The bytes are checked by signature, stripped of their metadata, kept
// once per tenant by their SHA-256, and the hash is written beside the
// source as "media", with a clip's length as "duration_ms". The page then
// loads only the hash.

// SurfaceMediaStore is what pinning writes in the store.
type SurfaceMediaStore = store.SurfaceMediaStore

// maxPinsPerCommand bounds the store sources one command reads; a source
// named twice is read once.
const maxPinsPerCommand = 32

// pictureExtTypes are the picture types a store path's extension may name,
// for the agreement between the name and the bytes (§4.6). An SVG is
// pinned as the core's rebuild of it (RFC IT §4.5).
var pictureExtTypes = map[string]string{
	".png": media.TypePNG, ".jpg": media.TypeJPEG, ".jpeg": media.TypeJPEG,
	".gif": media.TypeGIF, ".webp": media.TypeWebP, ".avif": media.TypeAVIF,
	".svg": media.TypeSVG,
}

// mediaBounds are workspace.surface.media's bounds in bytes, their
// defaults for a field left unset.
func (s *Surface) mediaBounds() (perPicture, perTenant int64, clip media.ClipLimits) {
	m := s.Config.Media
	mb := func(set, def int) int64 {
		if set <= 0 {
			set = def
		}
		return int64(set) << 20
	}
	return mb(m.MaxPictureMB, config.DefaultWorkspaceSurfaceMediaMaxPictureMB),
		mb(m.MaxTenantMB, config.DefaultWorkspaceSurfaceMediaMaxTenantMB),
		media.ClipLimits{
			MaxVideoBytes: mb(m.MaxVideoMB, config.DefaultWorkspaceSurfaceMediaMaxVideoMB),
			MaxAudioBytes: mb(m.MaxAudioMB, config.DefaultWorkspaceSurfaceMediaMaxAudioMB),
		}
}

// shownMedia is a hash a tree names: what it is used as (clip is the site's
// Clip) and what it was read from. The same hash used as something else is
// another one.
type shownMedia struct {
	role       fluid.SiteRole
	clip       string
	key, media string
}

// pinMedia pins the store sources of next, the tree a command makes from
// cur, in place. A source cur already holds with the same hash keeps it:
// the surface keeps what it pinned (Q3), and nothing is read again. Any
// other store source is read and pinned afresh, so a hash the agent wrote
// beside a source is never trusted, nor is a length: that is always the one
// the core read. A bare hash must be one the tenant holds, of the kind its
// node shows. The tree is checked again after, since each hash adds bytes.
func (s *Surface) pinMedia(ctx context.Context, tenantID string, cur, next fluid.Tree) (tools.Result, bool) {
	if refusal, ok := s.admitClips(cur, next); !ok {
		return refusal, false
	}
	if !s.Config.Media.SoundsOn() {
		had := fluid.SoundNodes(cur)
		for _, id := range fluid.SoundNodes(next) {
			if !slices.Contains(had, id) {
				return soundsOff(fmt.Sprintf("node %q", id)), false
			}
		}
	}
	sites, write := fluid.EditSources(next)
	if len(sites) == 0 {
		return tools.Result{}, true
	}
	shown := map[shownMedia]int64{} // every hash cur names, with its length
	for _, site := range fluid.SourceSites(cur) {
		if src, ok := fluid.ParseSource(site.Raw()); ok && src.Media != "" {
			shown[shownMedia{site.Role, site.Clip, src.Key(), src.Media}] = src.DurationMS
			if site.Clip == fluid.TypeVideo { // which a sound's node takes too
				shown[shownMedia{site.Role, fluid.TypeAudio, src.Key(), src.Media}] = src.DurationMS
			}
		}
	}
	// Every hash the tree would keep must be one the tenant still holds: a
	// restored surface's may never have come with it, and a lapsed one may
	// be collected.
	var held []string
	for _, site := range sites {
		if src, ok := fluid.ParseSource(site.Raw()); ok && src.Media != "" {
			if _, ok := shown[shownMedia{site.Role, site.Clip, src.Key(), src.Media}]; ok || src.Kind == fluid.SourceMedia {
				held = append(held, src.Media)
			}
		}
	}
	gone := map[string]bool{}
	if len(held) > 0 {
		if s.Media == nil {
			return workspaceRefusal("media_off", "this runtime keeps no surface media"), false
		}
		missing, err := s.Media.SurfaceMediaMissing(ctx, tenantID, held)
		if err != nil {
			return mediaStoreRefusal(ctx, tenantID, err), false
		}
		for _, sha := range missing {
			gone[sha] = true
		}
	}
	// What this command read, once each, by what it was read as.
	type read struct {
		key string
		as  fluid.SiteRole
	}
	pinned := map[read]store.SurfaceMedia{}
	unread := map[read]bool{} // tried and refused, for a source already shown
	changed := false
	for _, site := range sites {
		raw := site.Raw()
		src, ok := fluid.ParseSource(raw)
		if !ok || src.Kind == fluid.SourceFile {
			continue
		}
		var m store.SurfaceMedia
		length, kept := shown[shownMedia{site.Role, site.Clip, src.Key(), src.Media}]
		switch {
		case kept && (!gone[src.Media] || src.Kind == fluid.SourceMedia):
			// A bare hash the surface already shows stays though the
			// tenant lacks it (a restored surface whose picture did not come
			// with it): it draws missing, as it already does, and is left out
			// of the refs. A store source whose file is gone is read again.
			m = store.SurfaceMedia{SHA256: src.Media, DurationMS: length}
		case src.Kind == fluid.SourceMedia:
			var refusal tools.Result
			if m, refusal, ok = s.heldMedia(ctx, tenantID, site, src.Media, gone[src.Media]); !ok {
				return refusal, false
			}
		default:
			at := read{src.Key(), pinnedAs(site.Role, src)}
			var done bool
			if m, done = pinned[at]; !done {
				var refusal tools.Result
				ok = false
				if !kept || !unread[at] {
					m, refusal, ok = s.pinSource(ctx, tenantID, site.Node, src, at.as, len(pinned)+len(unread))
				}
				if !ok {
					if !kept {
						return refusal, false
					}
					unread[at] = true
					// The surface already shows it (a restored one, whose clips
					// never travel): it draws missing, as it did, and does not
					// stop a patch that may be about something else.
					m = store.SurfaceMedia{SHA256: src.Media, DurationMS: length}
					break
				}
				pinned[at] = m
			}
			if refusal, ok := s.fitsNode(site, m); !ok {
				return refusal, false
			}
		}
		if src.Media == m.SHA256 && src.DurationMS == m.DurationMS {
			continue
		}
		withHash, err := fluid.WithMedia(raw, m.SHA256, m.DurationMS)
		if err == nil {
			err = site.Set(withHash)
		}
		if err != nil {
			return workspaceRefusal("invalid_tree", err.Error()), false
		}
		changed = true
	}
	if changed {
		if err := write(); err != nil {
			return workspaceRefusal("invalid_tree", err.Error()), false
		}
		if err := fluid.CheckTree(next.Root, s.limits()); err != nil {
			return workspaceRefusal("invalid_tree", err.Error()), false
		}
	}
	return tools.Result{}, true
}

func mediaStoreRefusal(ctx context.Context, tenantID string, err error) tools.Result {
	slog.WarnContext(ctx, "surface: cannot read the media store", "tenant", tenantID, "err", err)
	return workspaceRefusal("internal", "the surface media store could not be read")
}

// pinSource reads a store source as what it is shown as and keeps it; had is
// how many this command read already.
func (s *Surface) pinSource(ctx context.Context, tenantID, node string, src fluid.Source, as fluid.SiteRole, had int) (m store.SurfaceMedia, refusal tools.Result, ok bool) {
	switch {
	case !s.Config.Media.Enabled || s.Media == nil:
		return m, workspaceRefusal("media_off", fmt.Sprintf("node %q: a surface shows a file of the store only when workspace.surface.media.enabled is on; show a workspace file with src.file instead", node)), false
	case !s.Config.Media.Video && (as == fluid.SiteClip || as == fluid.SiteCaptions):
		return m, videoOff(node), false
	case had >= maxPinsPerCommand:
		return m, workspaceRefusal("media_too_many", fmt.Sprintf("one command pins at most %d store files; send the rest in a later patch", maxPinsPerCommand)), false
	case as == fluid.SiteSound && !s.Config.Media.SoundsOn():
		return m, soundsOff(fmt.Sprintf("node %q", node)), false
	}
	f := storeFile{size: -1}
	if src.Kind == fluid.SourceDocument {
		if f, refusal, ok = s.readAsset(ctx, src); !ok {
			return m, refusal, false
		}
		if as == fluid.SiteUpdate {
			as = typeRole(f.declared)
		}
	} else {
		if f.ref, refusal, ok = volumeRef(ctx, src); !ok {
			return m, refusal, false
		}
		f.name, f.declared = f.ref.raw, clipExtType(src.Path)
		switch {
		case fluid.LottieFile(path.Base(src.Path)):
			f.declared = media.TypeLottie
		case as == fluid.SitePicture:
			f.declared = pictureExtTypes[strings.ToLower(path.Ext(src.Path))]
		}
	}
	if as == fluid.SitePicture {
		return s.pinPicture(ctx, tenantID, f)
	}
	if as == fluid.SiteSound {
		return s.pinSound(ctx, tenantID, f)
	}
	if as == fluid.SiteLottie {
		return s.pinLottie(ctx, tenantID, f)
	}
	return s.pinClip(ctx, tenantID, node, f, as)
}

// storeFile is a store source the run may read.
type storeFile struct {
	name     string  // as a refusal names it
	declared string  // the type its name or its record says, "" for none known
	ref      dataRef // a volume's or the inbox's file, not read yet
	data     []byte  // a document's asset, read whole
	size     int64   // of data; -1 for a file
}

func (f storeFile) read(ctx context.Context, most int64) ([]byte, error) {
	if f.size < 0 {
		return readVolumeBytes(ctx, f.ref, most)
	}
	if f.size > most {
		return nil, fmt.Errorf("%s is %d bytes, over the %d-byte limit", f.name, f.size, most)
	}
	return f.data, nil
}

// readAsset reads the asset of the chunk src names with the run's authority.
func (s *Surface) readAsset(ctx context.Context, src fluid.Source) (f storeFile, refusal tools.Result, ok bool) {
	f.name = fmt.Sprintf("document %s/%s", src.Scope, src.ChunkID)
	ref := dataRef{raw: "document:" + src.Scope + "/" + src.ChunkID, kind: refDocument, scope: src.Scope, chunkID: src.ChunkID}
	if res, ok := checkRefGrant(ctx, ref, false, "Surface", "Show a workspace file with src.file"); !ok {
		return f, res, false
	}
	if s.Docs == nil {
		return f, workspaceRefusal("media_unavailable", "documents are not available on this runtime"), false
	}
	// The chunk as get_chunk reads it first: its document's rules, a
	// deleted document and a withheld chunk all refuse here, as they
	// would refuse the Document tool. ReadAsset alone is the HTTP
	// route's read and checks less.
	if _, _, res, ok := (refStores{Docs: s.Docs}).readChunk(ctx, ref); !ok {
		return f, res, false
	}
	mt, data, found, err := s.Docs.ReadAsset(ctx, src.Scope, src.ChunkID)
	if err != nil {
		// The log carries no request-derived value: a store error can
		// quote what it failed on, and run data reaching a log is what
		// CodeQL flags (as in file_ocr.go).
		slog.WarnContext(ctx, "surface: a document's asset could not be read for a pin")
		return f, workspaceRefusal("media_unavailable", f.name+" could not be read"), false
	}
	if !found {
		return f, workspaceRefusal("media_not_found", f.name+" has no asset you may read"), false
	}
	f.declared, f.data, f.size = mt, data, int64(len(data))
	return f, tools.Result{}, true
}

// heldMedia is the media a bare hash the surface does not show yet names:
// one the tenant holds, of the kind the site shows.
func (s *Surface) heldMedia(ctx context.Context, tenantID string, site fluid.SourceSite, sha string, gone bool) (store.SurfaceMedia, tools.Result, bool) {
	var m store.SurfaceMedia
	if !gone {
		var err error
		m, err = s.Media.SurfaceMediaStat(ctx, tenantID, sha)
		var nf *store.ErrNotFound
		if gone = errors.As(err, &nf); err != nil && !gone {
			return m, mediaStoreRefusal(ctx, tenantID, err), false
		}
	}
	if gone {
		// Under R1 any run of the tenant may show a hash it
		// holds, so saying which one it lacks tells nothing more.
		return m, workspaceRefusal("media_unknown", fmt.Sprintf("this tenant holds no pinned media %s; name a store source (document, volume or inbox) to pin it", sha)), false
	}
	refusal, ok := s.fitsNode(site, m)
	return m, refusal, ok
}

// pinnedAs is what a store source is checked as: what its site shows, or,
// for the src of a reaction's update whose node is not known, what the
// file's name says (SiteUpdate for a document's, not read yet).
func pinnedAs(role fluid.SiteRole, src fluid.Source) fluid.SiteRole {
	if role != fluid.SiteUpdate {
		return role
	}
	if src.Kind == fluid.SourceDocument {
		return role // its record says, once read (pinSource)
	}
	if fluid.LottieFile(path.Base(src.Path)) {
		return fluid.SiteLottie
	}
	return typeRole(clipExtType(src.Path))
}

// typeRole is what media of type mt is shown as; a picture for one that is
// no clip's.
func typeRole(mt string) fluid.SiteRole {
	switch {
	case mt == media.TypeVTT:
		return fluid.SiteCaptions
	case mt == media.TypeLottie:
		return fluid.SiteLottie
	case strings.HasPrefix(mt, "video/"), strings.HasPrefix(mt, "audio/"):
		return fluid.SiteClip
	}
	return fluid.SitePicture
}

// clipExtType is the clip or caption type a store path's extension names,
// "" for none.
func clipExtType(p string) string {
	ext := strings.ToLower(path.Ext(p))
	if ext == ".vtt" {
		return media.TypeVTT
	}
	if t := fluid.VideoTypes[ext]; t != "" {
		return t
	}
	return fluid.AudioTypes[ext]
}

// fitsNode refuses media of a kind the site's node does not show, and for a
// sound one kept as something longer or larger.
func (s *Surface) fitsNode(site fluid.SourceSite, m store.SurfaceMedia) (tools.Result, bool) {
	mediaType := m.MediaType
	kind, _, _ := strings.Cut(mediaType, "/")
	takes := ""
	switch {
	case site.Role == fluid.SitePicture && kind != "image":
		takes = "a picture"
	case site.Role == fluid.SiteSound && !fluid.IsSoundType(mediaType):
		takes = "a sound: MP3, Ogg Opus or WAV"
	case site.Role == fluid.SiteSound:
		if most, longest := s.soundBounds(); m.Size > most || m.DurationMS > longest.Milliseconds() {
			return workspaceRefusal("media_too_large", fmt.Sprintf("node %q: a sound is at most %d KiB and %s", site.Node, most>>10, longest)), false
		}
		return tools.Result{}, true
	case site.Role == fluid.SiteLottie && mediaType != media.TypeLottie:
		takes = "a Lottie animation"
	case site.Role == fluid.SiteCaptions && mediaType != media.TypeVTT:
		takes = "WebVTT captions"
	case site.Role == fluid.SiteClip && site.Clip == fluid.TypeVideo && kind != "video":
		takes = "a video"
	case site.Role == fluid.SiteClip && kind != "video" && kind != "audio":
		takes = "a video or a sound"
	default:
		return tools.Result{}, true
	}
	return workspaceRefusal("media_type_refused", fmt.Sprintf("node %q: the file is %s, and its place takes %s", site.Node, mediaType, takes)), false
}

// admitClips refuses a video or audio node the operator has not let surfaces
// show. One cur already holds stays, so turning the switch off does not stop
// every later patch.
func (s *Surface) admitClips(cur, next fluid.Tree) (tools.Result, bool) {
	if s.Config.Media.Enabled && s.Config.Media.Video {
		return tools.Result{}, true
	}
	had := fluid.ClipNodes(cur)
	for _, id := range fluid.ClipNodes(next) {
		if !slices.Contains(had, id) {
			return videoOff(id), false
		}
	}
	return tools.Result{}, true
}

func videoOff(node string) tools.Result {
	return workspaceRefusal("media_video_off", fmt.Sprintf("node %q: a surface shows video and audio only when workspace.surface.media.enabled and .video are on", node))
}

// volumeRef is the file a volume or inbox source names, once the run's grant
// to read it was checked.
func volumeRef(ctx context.Context, src fluid.Source) (dataRef, tools.Result, bool) {
	vol := src.Volume
	if src.Kind == fluid.SourceInbox {
		vol = "inbox"
	}
	ref := dataRef{raw: "volume:" + vol + ":" + src.Path, kind: refVolume, volume: vol, path: src.Path}
	refusal, ok := checkRefGrant(ctx, ref, false, "Surface", "Show a workspace file with src.file")
	return ref, refusal, ok
}

// pinClip reads a video, a sound or captions with the run's authority,
// checks it and keeps it in the tenant's media store. A clip is copied there
// a part at a time and checked as copied, so it is never held whole and the
// file changing meanwhile changes nothing.
func (s *Surface) pinClip(ctx context.Context, tenantID, node string, f storeFile, as fluid.SiteRole) (m store.SurfaceMedia, refusal tools.Result, ok bool) {
	if !s.Config.Media.Video {
		return m, videoOff(node), false
	}
	if typeRole(f.declared) != as {
		if f.size >= 0 {
			return m, workspaceRefusal("media_type_refused", fmt.Sprintf("node %q: %s holds %s, which is not shown here", node, f.name, f.declared)), false
		}
		takes := ".mp4, .m4v, .webm, .m4a, .mp3, .ogg, .oga, .opus or .wav"
		if as == fluid.SiteCaptions {
			takes = ".vtt"
		}
		return m, workspaceRefusal("media_type_refused", fmt.Sprintf("%s: the name of a file shown here ends %s", f.name, takes)), false
	}
	_, perTenant, lim := s.mediaBounds()
	if as == fluid.SiteCaptions {
		b, err := f.read(ctx, media.MaxCaptions)
		if err != nil {
			return m, workspaceRefusal("media_unavailable", err.Error()), false
		}
		if err := media.CheckCaptions(b); err != nil {
			return m, workspaceRefusal(media.Code(err), fmt.Sprintf("%s: %v", f.name, err)), false
		}
		return s.keepMedia(ctx, f.name, store.SurfaceMedia{TenantID: tenantID, MediaType: media.TypeVTT, Data: b}, perTenant)
	}
	most := lim.MaxAudioBytes
	if strings.HasPrefix(f.declared, "video/") { // which may hold a sound only
		most = max(most, lim.MaxVideoBytes)
	}
	var (
		from io.Reader = bytes.NewReader(f.data)
		size           = f.size
		file *volumeFile
	)
	if size < 0 {
		var err error
		if file, err = openVolumeFile(ctx, f.ref, most); err != nil {
			return m, workspaceRefusal("media_unavailable", err.Error()), false
		}
		defer file.Close()
		from, size = file, file.size
	} else if size > most {
		return m, workspaceRefusal("media_unavailable", fmt.Sprintf("%s is %d bytes, over the %d-byte limit", f.name, size, most)), false
	}
	if size == 0 {
		return m, workspaceRefusal("media_type_refused", f.name+" is empty"), false
	}
	st, err := store.NewSurfaceMediaStage(ctx, s.Media, tenantID, size, perTenant)
	var quota *store.ErrSurfaceMediaQuota
	if errors.As(err, &quota) {
		return m, workspaceRefusal("media_quota", fmt.Sprintf("%s needs %d bytes of room to be checked, and the tenant's surface media may hold %d MiB; a file it already holds needs that room too while it is compared",
			f.name, size, perTenant>>20)), false
	}
	kept := func(step string, err error) (store.SurfaceMedia, tools.Result, bool) {
		slog.WarnContext(ctx, "surface: cannot keep a pinned clip", "tenant", tenantID, "step", step, "err", err)
		return store.SurfaceMedia{}, workspaceRefusal("internal", "the pinned file could not be kept"), false
	}
	if err != nil {
		return kept("open", err)
	}
	defer func() {
		// Its bytes count against the tenant until it goes; one this cannot
		// drop is collected later.
		if err := st.Drop(); err != nil {
			slog.WarnContext(ctx, "surface: cannot drop a clip's stage", "tenant", tenantID, "err", err)
		}
	}()
	if err := st.Fill(from); err != nil {
		if file != nil && !file.unchanged() {
			return m, workspaceRefusal("media_unavailable", f.name+" changed while it was read; send the tree again once it is written"), false
		}
		return kept("fill", err)
	}
	info, err := media.CheckClip(st, st.Size(), lim)
	if err != nil {
		code := media.Code(err)
		if code == "" {
			return kept("check", err)
		}
		return m, workspaceRefusal(code, fmt.Sprintf("%s: %v", f.name, err)), false
	}
	if !namedAs(f.declared, info.MediaType) {
		return m, workspaceRefusal("media_type_refused", fmt.Sprintf("%s is named %s but its bytes are %s", f.name, f.declared, info.MediaType)), false
	}
	if m, err = st.Commit(store.SurfaceMedia{MediaType: info.MediaType, Width: info.Width, Height: info.Height, DurationMS: info.DurationMS}); err != nil {
		return kept("commit", err)
	}
	return m, tools.Result{}, true
}

// namedAs reports whether a clip named declared by its extension may be
// got: the same type, or a container named for video that holds sound only.
func namedAs(declared, got string) bool {
	return got == declared || strings.HasPrefix(declared, "video/") && got == "audio/"+strings.TrimPrefix(declared, "video/")
}

// pinPicture reads f, checks it as a picture and keeps it in the tenant's
// media store.
func (s *Surface) pinPicture(ctx context.Context, tenantID string, f storeFile) (m store.SurfaceMedia, refusal tools.Result, ok bool) {
	perPicture, perTenant, _ := s.mediaBounds()
	b, err := f.read(ctx, perPicture)
	if err != nil {
		return m, workspaceRefusal("media_unavailable", err.Error()), false
	}
	if f.declared == "" {
		return m, workspaceRefusal("media_type_refused", f.name+": a pinned picture's name ends .png, .jpg, .jpeg, .gif, .webp, .avif or .svg"), false
	}
	info, clean, err := media.CheckPicture(b, media.PictureLimits(perPicture))
	if err != nil {
		return m, workspaceRefusal(media.Code(err), fmt.Sprintf("%s: %v", f.name, err)), false
	}
	if info.MediaType != f.declared {
		return m, workspaceRefusal("media_type_refused", fmt.Sprintf("%s is named %s but its bytes are %s", f.name, f.declared, info.MediaType)), false
	}
	return s.keepMedia(ctx, f.name, store.SurfaceMedia{TenantID: tenantID, MediaType: info.MediaType,
		Width: info.Width, Height: info.Height, Frames: info.Frames, Data: clean}, perTenant)
}

// pinLottie reads f and keeps in the tenant's media store the animation
// media.CheckLottie builds of it.
func (s *Surface) pinLottie(ctx context.Context, tenantID string, f storeFile) (m store.SurfaceMedia, refusal tools.Result, ok bool) {
	if f.declared != media.TypeLottie {
		return m, workspaceRefusal("media_type_refused", f.name+": a lottie shows a Lottie animation, and a file's name ends .json or .lottie"), false
	}
	b, err := f.read(ctx, media.MaxLottieBytes)
	if err != nil {
		return m, workspaceRefusal("media_unavailable", err.Error()), false
	}
	info, clean, err := media.CheckLottie(b)
	if err != nil {
		return m, workspaceRefusal(media.Code(err), fmt.Sprintf("%s: %v", f.name, err)), false
	}
	_, perTenant, _ := s.mediaBounds()
	return s.keepMedia(ctx, f.name, store.SurfaceMedia{TenantID: tenantID, MediaType: media.TypeLottie,
		Width: info.Width, Height: info.Height, Data: clean}, perTenant)
}

// soundBounds are the most bytes and the longest a sound may be.
func (s *Surface) soundBounds() (int64, time.Duration) {
	kb, sec := s.Config.Media.MaxSoundKB, s.Config.Media.MaxSoundS
	if kb <= 0 {
		kb = config.DefaultWorkspaceSurfaceMediaMaxSoundKB
	}
	if sec <= 0 {
		sec = config.DefaultWorkspaceSurfaceMediaMaxSoundS
	}
	return int64(kb) << 10, time.Duration(sec) * time.Second
}

func soundsOff(what string) tools.Result {
	return workspaceRefusal("sounds_off", what+": a surface plays sounds only when workspace.surface.media.enabled is on and .sounds is not off")
}

// pinSound reads f, checks it as a sound an effect plays and keeps it in the
// tenant's media store.
func (s *Surface) pinSound(ctx context.Context, tenantID string, f storeFile) (m store.SurfaceMedia, refusal tools.Result, ok bool) {
	most, longest := s.soundBounds()
	if !fluid.IsSoundType(f.declared) {
		return m, workspaceRefusal("media_type_refused", f.name+": a sound is an MP3, Ogg Opus or WAV file, and its name ends so"), false
	}
	held, err := f.read(ctx, most)
	if err != nil {
		return m, workspaceRefusal("media_unavailable", err.Error()), false
	}
	b := bytes.Clone(held) // the check edits it
	info, err := media.CheckEffectSound(b, longest)
	if err != nil {
		return m, workspaceRefusal(media.Code(err), fmt.Sprintf("%s: %v", f.name, err)), false
	}
	if info.MediaType != f.declared {
		return m, workspaceRefusal("media_type_refused", fmt.Sprintf("%s is named %s but its bytes are %s", f.name, f.declared, info.MediaType)), false
	}
	_, perTenant, _ := s.mediaBounds()
	return s.keepMedia(ctx, f.name, store.SurfaceMedia{TenantID: tenantID, MediaType: info.MediaType, DurationMS: info.DurationMS, Data: b}, perTenant)
}

// keepMedia keeps m, checked and small enough to hold whole, under the hash
// of its bytes.
func (s *Surface) keepMedia(ctx context.Context, name string, m store.SurfaceMedia, perTenant int64) (store.SurfaceMedia, tools.Result, bool) {
	sum := sha256.Sum256(m.Data)
	m.SHA256, m.Size = hex.EncodeToString(sum[:]), int64(len(m.Data))
	kept, err := s.Media.SurfaceMediaPut(ctx, m, perTenant)
	if err != nil {
		var quota *store.ErrSurfaceMediaQuota
		if errors.As(err, &quota) {
			return m, workspaceRefusal("media_quota", fmt.Sprintf("%s would take the tenant's surface media past %d MiB", name, perTenant>>20)), false
		}
		slog.WarnContext(ctx, "surface: cannot keep pinned media", "tenant", m.TenantID, "err", err)
		return m, workspaceRefusal("internal", "the pinned file could not be kept"), false
	}
	return kept, tools.Result{}, true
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
