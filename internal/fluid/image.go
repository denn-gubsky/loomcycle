package fluid

import (
	"encoding/json"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
)

// An image node's sources (RFC IR §4.1, §4.3). src and poster each take
// exactly one source:
//
//   - {"file": "<path>"}: a picture of the surface's workspace, read live
//     at each load, as the node's older "file" prop is;
//   - {"document": {"scope", "chunk_id"}}, {"volume": {"name", "path"}} or
//     {"inbox": "<path>"}: a file of the store, pinned when the tree
//     arrives (the Surface tool writes the pinned hash beside it as
//     "media");
//   - {"media": "<sha256>"}: a file already pinned for the tenant.
//
// The catalog checks only the shape. Whether the run may read a store
// source, and what its bytes are, is the pin's to decide.

// Source keys of a src or poster.
const (
	SourceFile     = "file"
	SourceDocument = "document"
	SourceVolume   = "volume"
	SourceInbox    = "inbox"
	SourceMedia    = "media"
)

// Bounds of a source's names.
const (
	maxSourceRef  = 128
	maxSourcePath = 1024
)

var (
	imageFits    = []string{"contain", "cover"}
	imageAspects = []string{"1:1", "4:3", "3:2", "16:9", "21:9", "3:4", "9:16"}
	imageWidths  = []string{"xs", "sm", "md", "lg", "xl", "full"}
	imageShapes  = []string{"rounded", "circle"}
	sourceScopes = []string{"agent", "user", "tenant"}
	sourceRef    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	// volumeNamePattern is a volume reference's name (builtin's
	// refVolumeNameRe).
	volumeNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// IsMediaSHA256 reports whether s may name a pinned media file: 64
// lower-case hex digits.
func IsMediaSHA256(s string) bool { return sha256Hex.MatchString(s) }

// checkImages holds every image node of a tree being written to the rules
// below, those its prepared reactions would put in included. It runs on
// the write path (checkWritten), never when a stored tree is read: an image
// took any prop before these rules, so a stored tree carrying, say,
// "width": 320 must still read (design_props.go keeps the same promise),
// and a prop the write leaves as it was is let be. An update op's props
// are checked when the reaction is applied, as every patch is.
func checkImages(root *Node, old stored) (err error) {
	walkPrepared(Tree{Root: root}, func(n *Node) {
		if err == nil && n.Type == "image" {
			err = checkImage(n, old)
		}
	}, nil)
	return err
}

// checkImage judges each prop alone: a write that changes the picture of a
// stored image must not be refused for the width it leaves.
func checkImage(n *Node, old stored) error {
	// src stands alone. svg, emoji and file together stay as they were
	// (the page picks svg, then file, then emoji), so a stored tree that
	// carried two still reads.
	if src, ok := n.Props["src"]; ok && !isNull(src) {
		stood := old.unchanged(n, "src")
		none := checkMediaSource(src, rolePicture) != nil // it names no picture
		for _, k := range []string{"svg", "emoji", "file"} {
			if raw, ok := n.Props[k]; ok && !isNull(raw) && !(stood && (none || old.unchanged(n, k))) {
				return invalidf("node %q: an image with src shows no %s", n.ID, k)
			}
		}
	}
	for _, c := range imageChecks {
		if err := c.check(n, c.prop); err != nil && !old.unchanged(n, c.prop) {
			return err
		}
	}
	return nil
}

var imageChecks = []struct {
	prop  string
	check func(n *Node, prop string) error
}{
	{"src", pictureSource},
	{"poster", pictureSource},
	{"fit", imageEnum(imageFits)},
	{"aspect", imageEnum(imageAspects)},
	{"width", imageEnum(imageWidths)},
	{"shape", imageEnum(imageShapes)},
	{"caption", textProp},
}

func pictureSource(n *Node, prop string) error { return checkSourceProp(n, prop, rolePicture) }

func imageEnum(allowed []string) func(n *Node, prop string) error {
	return func(n *Node, prop string) error { return enumProp(n, prop, allowed...) }
}

func checkSourceProp(n *Node, key string, role sourceRole) error {
	raw, ok := n.Props[key]
	if !ok || isNull(raw) {
		return nil
	}
	if err := checkMediaSource(raw, role); err != nil {
		return invalidf("node %q: %s %s", n.ID, key, err.Error())
	}
	return nil
}

// sourceRole is what a source is for, which says what workspace file it may
// name and whether it may carry a clip's length.
type sourceRole int

const (
	rolePicture sourceRole = iota
	roleVideo
	roleAudio
	roleCaptions
	roleSound
	roleLottie
	// roleAny takes what any other role does: a reaction's update, whose
	// node's type is not known until it applies.
	roleAny
)

// takesFile reports whether a source of this role may name workspace file p,
// and what it takes, for the refusal.
func (r sourceRole) takesFile(p string) (ok bool, takes string) {
	switch r {
	case roleVideo:
		return workspaceFile(p, VideoTypes), "a video of the workspace: a relative path ending .mp4, .m4v or .webm and no dot-file"
	case roleAudio:
		// An audio may play the sound of a video container.
		return workspaceFile(p, AudioTypes) || workspaceFile(p, VideoTypes), "a sound of the workspace: a relative path ending .m4a, .mp3, .ogg, .oga, .opus, .wav, .mp4 or .webm and no dot-file"
	case roleSound:
		return workspaceFile(p, soundTypes), "a sound of the workspace: a relative path ending .mp3, .ogg, .oga, .opus or .wav and no dot-file"
	case roleLottie:
		return LottieFile(p), "a Lottie animation of the workspace: a relative path ending .json or .lottie and no dot-file"
	case roleCaptions:
		return workspaceFile(p, captionTypes), "a WebVTT file of the workspace: a relative path ending .vtt and no dot-file"
	case roleAny:
		return PicturePath(p) || ClipFileType(p) != "" || LottieFile(p), "a picture, video, sound, WebVTT or Lottie file of the workspace"
	}
	return PicturePath(p), "a picture of the workspace: a relative path with a picture's extension and no dot-file"
}

// sourceError is a source's refusal, worded to follow "<prop> ".
type sourceError string

func (e sourceError) Error() string { return string(e) }

// A store source may carry a media hash beside it, as the pin writes it.
// The pin (the Surface tool) never trusts one it finds there: it reads the
// source with the run's authority and writes the hash of what it read, so
// a hash the agent wrote beside a source it may not read is replaced. A
// bare {"media": sha} is open to any run of the tenant (RFC IR R1).
//
// checkMediaSource checks one source's shape: one of file, document, volume or
// inbox, the store sources optionally with the media hash pinned for them,
// or media alone.
func checkMediaSource(raw json.RawMessage, role sourceRole) error {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return sourceError("must be an object naming one of file, document, volume, inbox or media")
	}
	named := ""
	for k, v := range fields {
		switch k {
		case SourceMedia:
			var sha string
			if json.Unmarshal(v, &sha) != nil || !IsMediaSHA256(sha) {
				return sourceError("media must be a sha256, 64 lower-case hex digits")
			}
			continue
		case durationKey:
			var ms int64
			if role == rolePicture || role == roleCaptions || role == roleLottie || json.Unmarshal(v, &ms) != nil || ms <= 0 || ms > media.MaxClipDuration.Milliseconds() {
				return sourceError(durationKey + " is the length the core read from a pinned video or audio; leave it out")
			}
			if _, ok := fields[SourceMedia]; !ok {
				return sourceError(durationKey + " goes only beside media; leave it out")
			}
			continue
		case SourceFile, SourceDocument, SourceVolume, SourceInbox:
		default:
			return sourceError("names " + quoteKey(k) + "; a source is one of file, document, volume, inbox or media")
		}
		if named != "" {
			return sourceError("names both " + named + " and " + k + "; a source names one")
		}
		named = k
		if err := checkSourceValue(k, v, role); err != nil {
			return err
		}
	}
	if named == "" {
		if _, ok := fields[SourceMedia]; ok {
			return nil
		}
		return sourceError("must name one of file, document, volume, inbox or media")
	}
	if _, ok := fields[SourceMedia]; ok && named == SourceFile {
		// A file is read live; it is never pinned, so it carries no hash.
		return sourceError("names a file and media; a file is never pinned")
	}
	return nil
}

func checkSourceValue(k string, v json.RawMessage, role sourceRole) error {
	switch k {
	case SourceFile:
		var p string
		_ = json.Unmarshal(v, &p)
		if ok, takes := role.takesFile(p); !ok {
			return sourceError("file must be " + takes)
		}
	case SourceInbox:
		var p string
		if json.Unmarshal(v, &p) != nil || !sourcePath(p) {
			return sourceError("inbox must be a path inside the run's inbox, relative, at most 1024 bytes")
		}
	case SourceDocument:
		var d struct {
			Scope   string `json:"scope"`
			ChunkID string `json:"chunk_id"`
		}
		if !strictObject(v, &d, "scope", "chunk_id") || !oneOf(d.Scope, sourceScopes...) || !sourceRef.MatchString(d.ChunkID) {
			return sourceError("document must be {scope: agent, user or tenant, chunk_id}")
		}
	case SourceVolume:
		var vol struct {
			Name string `json:"name"`
			Path string `json:"path"`
		}
		if !strictObject(v, &vol, "name", "path") || !volumeName(vol.Name) || !sourcePath(vol.Path) {
			return sourceError("volume must be {name, path}: a volume's name and a relative path in it")
		}
	}
	return nil
}

// strictObject decodes v into dst when v is an object with no key but
// keys.
func strictObject(v json.RawMessage, dst any, keys ...string) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(v, &fields) != nil || fields == nil {
		return false
	}
	for k := range fields {
		if !oneOf(k, keys...) {
			return false
		}
	}
	return json.Unmarshal(v, dst) == nil
}

// sourcePath is a store path as a source names it: relative, already
// clean, no empty segment, no control character.
func sourcePath(p string) bool {
	if p == "" || len(p) > maxSourcePath || strings.ContainsAny(p, "\\\x00") || path.Clean("/"+p) != "/"+p {
		return false
	}
	return !strings.ContainsFunc(p, unicode.IsControl)
}

// volumeName is a volume's name as a source names it: the rule a volume
// reference's name keeps (volume:<name>:<path>), so the pin can name the
// volume by reference and nothing else.
func volumeName(s string) bool { return volumeNamePattern.MatchString(s) }

func quoteKey(k string) string {
	b, _ := json.Marshal(k)
	return string(b)
}

// pictureSources are the sources a node shows as pictures: an image's src
// and poster, and a video's poster.
func pictureSources(n *Node) []json.RawMessage {
	var keys []string
	switch n.Type {
	case "image":
		keys = []string{"src", "poster"}
	case TypeVideo:
		keys = []string{"poster"}
	}
	var out []json.RawMessage
	for _, k := range keys {
		if raw, ok := n.Props[k]; ok && !isNull(raw) {
			out = append(out, raw)
		}
	}
	return out
}

// sourceString is a source's string field k ("" when it has none).
func sourceString(raw json.RawMessage, k string) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return ""
	}
	var s string
	_ = json.Unmarshal(fields[k], &s)
	return s
}

// PictureMedia lists the pinned media the tree's nodes show as pictures (a
// source's "media"), each once, in tree order: the hashes the page may
// load from ./_fluid/media/. Only the tree as drawn counts, not a prepared
// reaction's nodes, which show nothing until they are applied.
func PictureMedia(t Tree) []string {
	if t.Root == nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	walk(t.Root, nil, func(n, _ *Node) bool {
		for _, raw := range pictureSources(n) {
			if sha := sourceString(raw, SourceMedia); IsMediaSHA256(sha) && !seen[sha] {
				seen[sha] = true
				out = append(out, sha)
			}
		}
		return true
	})
	return out
}

// Source is one source as the pin reads it: Kind is the store source it
// names (SourceDocument, SourceVolume or SourceInbox), SourceFile, or
// SourceMedia for a bare hash; Media is the hash it carries, if any.
type Source struct {
	Kind    string
	Scope   string // document
	ChunkID string // document
	Volume  string // volume
	Path    string // volume, inbox, file
	Media   string
	// DurationMS is the length written beside a pinned clip's hash, 0 when
	// there is none.
	DurationMS int64
	sansHash   string
}

// Key names what a source reads, without the hash pinned for it: two
// sources with one Key read the same bytes.
func (s Source) Key() string { return s.sansHash }

// IsStore reports whether the source names a file of the store, read when
// the tree arrives.
func (s Source) IsStore() bool {
	return s.Kind == SourceDocument || s.Kind == SourceVolume || s.Kind == SourceInbox
}

// ParseSource reads a source that checkMediaSource takes; ok is false for
// any other shape (a stored tree's prop from before these rules).
func ParseSource(raw json.RawMessage) (Source, bool) {
	if checkMediaSource(raw, roleAny) != nil {
		return Source{}, false
	}
	var f struct {
		File     string `json:"file"`
		Inbox    string `json:"inbox"`
		Media    string `json:"media"`
		Duration int64  `json:"duration_ms"`
		Document *struct {
			Scope   string `json:"scope"`
			ChunkID string `json:"chunk_id"`
		} `json:"document"`
		Volume *struct {
			Name string `json:"name"`
			Path string `json:"path"`
		} `json:"volume"`
	}
	if json.Unmarshal(raw, &f) != nil {
		return Source{}, false
	}
	s := Source{Media: f.Media, DurationMS: f.Duration}
	switch {
	case f.Document != nil:
		s.Kind, s.Scope, s.ChunkID = SourceDocument, f.Document.Scope, f.Document.ChunkID
	case f.Volume != nil:
		s.Kind, s.Volume, s.Path = SourceVolume, f.Volume.Name, f.Volume.Path
	case f.Inbox != "":
		s.Kind, s.Path = SourceInbox, f.Inbox
	case f.File != "":
		s.Kind, s.Path = SourceFile, f.File
	default:
		s.Kind = SourceMedia
	}
	s.sansHash = strings.Join([]string{s.Kind, s.Scope, s.ChunkID, s.Volume, s.Path}, "\x00")
	return s, true
}

// WithMedia is the source raw with its hash set to sha and its length to
// durationMS, none for 0: one it carried was another file's or the agent's
// own. Every other field is kept.
func WithMedia(raw json.RawMessage, sha string, durationMS int64) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	b, _ := json.Marshal(sha)
	fields[SourceMedia] = b
	delete(fields, durationKey)
	if durationMS > 0 {
		fields[durationKey] = json.RawMessage(strconv.FormatInt(durationMS, 10))
	}
	return json.Marshal(fields)
}

// SiteRole is what a source site's file is used as.
type SiteRole int

const (
	// SitePicture: an image's src or poster, a video's poster.
	SitePicture SiteRole = iota
	// SiteClip: what a video or audio plays.
	SiteClip
	// SiteCaptions: a video's captions.
	SiteCaptions
	// SiteSound: what a sound node holds.
	SiteSound
	// SiteLottie: what a lottie node draws.
	SiteLottie
	// SiteUpdate: the src a reaction's update would set on a node the tree
	// does not hold.
	SiteUpdate
)

// SourceSite is where a tree holds one media source: the prop key, or the
// src of one entry of the list there, on a drawn node, on a node a prepared
// reaction would put, or in a reaction's update props.
type SourceSite struct {
	Role SiteRole
	// Node is the id of the node that shows the source.
	Node string
	// Clip is that node's type, TypeVideo or TypeAudio, "" when it is
	// neither or not in the tree. One a reaction may change between the two
	// is a video.
	Clip  string
	props map[string]json.RawMessage
	key   string
	// index is the entry of the list at key, -1 when key is the source.
	index int
}

// Raw is the source as the tree holds it now.
func (s SourceSite) Raw() json.RawMessage {
	if s.index < 0 {
		return s.props[s.key]
	}
	if list := listedSources(s.props[s.key]); s.index < len(list) {
		return list[s.index]
	}
	return nil
}

// Set replaces the source, every other field of its list entry kept. The
// tree has it once EditSources' write is called.
func (s SourceSite) Set(raw json.RawMessage) error {
	if s.index < 0 {
		s.props[s.key] = raw
		return nil
	}
	var list []map[string]json.RawMessage
	if err := json.Unmarshal(s.props[s.key], &list); err != nil {
		return err
	}
	list[s.index]["src"] = raw
	b, err := json.Marshal(list)
	if err != nil {
		return err
	}
	s.props[s.key] = b
	return nil
}

// SourceSites lists every media source the tree holds, its prepared
// reactions' included, in a stable order: the sources the pin reads, and
// whose hashes a surface's media references count. An update's src is what
// its target shows it as: a clip's where any node of that id is one, since a
// reaction may put a clip in another node's place.
func SourceSites(t Tree) []SourceSite {
	sites, _ := EditSources(t)
	return sites
}

// soleRoles are the types that hold one file, their src, and its role.
var soleRoles = map[string]SiteRole{TypeSound: SiteSound, TypeLottie: SiteLottie}

// EditSources is SourceSites for a caller that sets some: write puts what it
// set into the tree.
func EditSources(t Tree) (out []SourceSite, write func() error) {
	known, clips, only, kinds := map[string]bool{}, map[string]string{}, map[string]SiteRole{}, idKinds(t)
	walkPrepared(t, func(n *Node) {
		known[n.ID] = true
		if role, ok := soleRoles[n.Type]; ok {
			only[n.ID] = role
		}
		if isClip(n) && clips[n.ID] != TypeVideo {
			clips[n.ID] = n.Type
		}
	}, nil)
	add := func(props map[string]json.RawMessage, id string, src SiteRole, lists bool) {
		at := SourceSite{Node: id, Clip: clips[id], props: props, index: -1}
		for _, k := range []struct {
			key  string
			role SiteRole
		}{{"src", src}, {"poster", SitePicture}} {
			if raw, ok := props[k.key]; ok && !isNull(raw) {
				at.key, at.Role = k.key, k.role
				out = append(out, at)
			}
		}
		if !lists {
			return
		}
		for _, l := range []struct {
			key  string
			role SiteRole
			most int
		}{{"sources", SiteClip, MaxClipSources}, {"captions", SiteCaptions, MaxClipCaptions}} {
			for i, raw := range listedSources(props[l.key]) {
				if i == l.most {
					break // an update's, which no clip takes when it applies
				}
				if raw != nil {
					at.key, at.Role, at.index = l.key, l.role, i
					out = append(out, at)
				}
			}
		}
	}
	write = walkPrepared(t, func(n *Node) {
		switch {
		case n.Type == "image":
			add(n.Props, n.ID, SitePicture, false)
		case isClip(n):
			add(n.Props, n.ID, SiteClip, true)
		case soleRoles[n.Type] != 0:
			add(n.Props, n.ID, soleRoles[n.Type], false)
		}
	}, func(op PatchOp) {
		if updatesText(kinds, op) {
			return // its src is a text's (EditTexts)
		}
		role := SitePicture
		switch {
		case clips[op.ID] != "":
			role = SiteClip
		case only[op.ID] != 0:
			role = only[op.ID]
		case !known[op.ID]:
			role = SiteUpdate
		}
		add(op.Props, op.ID, role, role == SiteClip || role == SiteUpdate)
	})
	return out, write
}

// MediaRefs is every pinned hash the tree holds, its prepared reactions'
// included, each once: what the surface refers to in the media store, so
// none is collected while the tree may still show it.
func MediaRefs(t Tree) []string {
	var out []string
	seen := map[string]bool{}
	for _, site := range SourceSites(t) {
		if src, ok := ParseSource(site.Raw()); ok && src.Media != "" && !seen[src.Media] {
			seen[src.Media] = true
			out = append(out, src.Media)
		}
	}
	return out
}
