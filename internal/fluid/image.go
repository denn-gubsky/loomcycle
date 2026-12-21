package fluid

import (
	"encoding/json"
	"path"
	"regexp"
	"strings"
	"unicode"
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
)

// IsMediaSHA256 reports whether s may name a pinned media file: 64
// lower-case hex digits.
func IsMediaSHA256(s string) bool { return sha256Hex.MatchString(s) }

// checkImages holds every image node of a tree being written to the rules
// below, those its prepared reactions would put in included. It runs on
// the write path (Validate), never when a stored tree is read: an image
// took any prop before these rules, so a stored tree carrying, say,
// "width": 320 must still read (design_props.go keeps the same promise).
// An update op's props are checked when the reaction is applied, as every
// patch is.
func checkImages(root *Node) error {
	var err error
	walk(root, nil, func(n, _ *Node) bool {
		if n.Type == "image" {
			if err = checkImage(n); err != nil {
				return false
			}
		}
		for _, h := range n.On {
			for _, op := range h.Then {
				if op.Node == nil {
					continue
				}
				if err = checkImages(op.Node); err != nil {
					return false
				}
			}
		}
		return true
	})
	return err
}

func checkImage(n *Node) error {
	// src stands alone. svg, emoji and file together stay as they were
	// (the page picks svg, then file, then emoji), so a stored tree that
	// carried two still reads.
	if raw, ok := n.Props["src"]; ok && !isNull(raw) {
		for _, k := range []string{"svg", "emoji", "file"} {
			if raw, ok := n.Props[k]; ok && !isNull(raw) {
				return invalidf("node %q: an image with src shows no %s", n.ID, k)
			}
		}
	}
	for _, k := range []string{"src", "poster"} {
		if err := checkSourceProp(n, k); err != nil {
			return err
		}
	}
	if err := enumProp(n, "fit", imageFits...); err != nil {
		return err
	}
	if err := enumProp(n, "aspect", imageAspects...); err != nil {
		return err
	}
	if err := enumProp(n, "width", imageWidths...); err != nil {
		return err
	}
	if err := enumProp(n, "shape", imageShapes...); err != nil {
		return err
	}
	return textProp(n, "caption")
}

func checkSourceProp(n *Node, key string) error {
	raw, ok := n.Props[key]
	if !ok || isNull(raw) {
		return nil
	}
	if err := checkMediaSource(raw); err != nil {
		return invalidf("node %q: %s %s", n.ID, key, err.Error())
	}
	return nil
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
func checkMediaSource(raw json.RawMessage) error {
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
		case SourceFile, SourceDocument, SourceVolume, SourceInbox:
		default:
			return sourceError("names " + quoteKey(k) + "; a source is one of file, document, volume, inbox or media")
		}
		if named != "" {
			return sourceError("names both " + named + " and " + k + "; a source names one")
		}
		named = k
		if err := checkSourceValue(k, v); err != nil {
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

func checkSourceValue(k string, v json.RawMessage) error {
	switch k {
	case SourceFile:
		var p string
		if json.Unmarshal(v, &p) != nil || !PicturePath(p) {
			return sourceError("file must be a picture of the workspace: a relative path with a picture's extension and no dot-file")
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

// volumeName is a volume's name as a source names it. The pin looks the
// volume up by this exact name and never joins it into a path; a dot name
// or one with surrounding space is refused all the same.
func volumeName(s string) bool {
	return s != "" && !strings.HasPrefix(s, ".") && strings.TrimSpace(s) == s && len(s) <= maxSourceRef && !strings.ContainsAny(s, "/\\") && !strings.ContainsFunc(s, unicode.IsControl)
}

func quoteKey(k string) string {
	b, _ := json.Marshal(k)
	return string(b)
}

// imageSources are the sources an image node shows: its src and poster.
func imageSources(n *Node) []json.RawMessage {
	if n.Type != "image" {
		return nil
	}
	var out []json.RawMessage
	for _, k := range []string{"src", "poster"} {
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

// PictureMedia lists the pinned media the tree's image nodes show (a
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
		for _, raw := range imageSources(n) {
			if sha := sourceString(raw, SourceMedia); IsMediaSHA256(sha) && !seen[sha] {
				seen[sha] = true
				out = append(out, sha)
			}
		}
		return true
	})
	return out
}
