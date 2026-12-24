package fluid

import (
	"encoding/json"
	"math"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
)

// The video and audio nodes (RFC IR §4.5). A clip is what either plays. Its
// sources take the shapes an image's do (image.go), a file of the workspace
// being read live and a store source pinned. The catalog checks shapes only:
// whether the surface may show clips at all is the Surface tool's to say
// (workspace.surface.media.video), and what a pinned file is, the pin's.
const (
	TypeVideo = "video"
	TypeAudio = "audio"
)

// Bounds of a clip node's lists.
const (
	MaxClipSources  = 3
	MaxClipCaptions = 8
)

// durationKey is the pinned clip's length beside its hash, in milliseconds,
// as the core read it: an event's position is held to it with no store read.
const durationKey = "duration_ms"

// clipSlack is how far past the length the core read a player may report: it
// counts in its own clock, and rounds.
const clipSlack = time.Second

// VideoTypes and AudioTypes are the clips of the workspace a surface may
// play, by extension.
var (
	VideoTypes = map[string]string{".mp4": media.TypeMP4, ".m4v": media.TypeMP4, ".webm": media.TypeWebM}
	AudioTypes = map[string]string{
		".m4a": media.TypeMP4Audio, ".mp3": media.TypeMP3, ".ogg": media.TypeOgg, ".oga": media.TypeOgg,
		".opus": media.TypeOgg, ".wav": media.TypeWAV,
	}
	// soundTypes are those an effect may play: AudioTypes but M4A, whose AAC
	// frames cannot be counted before the page decodes them all.
	soundTypes = map[string]string{
		".mp3": media.TypeMP3, ".ogg": media.TypeOgg, ".oga": media.TypeOgg, ".opus": media.TypeOgg, ".wav": media.TypeWAV,
	}
	captionTypes = map[string]string{".vtt": media.TypeVTT}
	// clipSourceTypes are what a sources entry may say a file is, for the
	// browser to pick by.
	clipSourceTypes = []string{media.TypeMP4, media.TypeWebM, media.TypeMP4Audio, media.TypeWebMAudio, media.TypeMP3, media.TypeOgg, media.TypeWAV}
)

// ClipFileType is the media type a video, audio or caption file of the
// workspace is served as, "" when rel names none a surface may play. rel
// keeps PicturePath's rule for the path itself.
func ClipFileType(rel string) string {
	for _, types := range []map[string]string{VideoTypes, AudioTypes, captionTypes} {
		if workspaceFile(rel, types) {
			return types[strings.ToLower(path.Ext(rel))]
		}
	}
	return ""
}

func isClip(n *Node) bool { return n.Type == TypeVideo || n.Type == TypeAudio }

// checkClip is the catalog's check of a video or audio node.
func checkClip(n *Node) error {
	srcRole := roleAudio
	if n.Type == TypeVideo {
		srcRole = roleVideo
	} else {
		// They would name files the page never loads for an audio.
		for _, k := range []string{"poster", "captions"} {
			if has(n, k) {
				return invalidf("node %q: an audio has no %s", n.ID, k)
			}
		}
	}
	if has(n, "src") == has(n, "sources") {
		return invalidf("node %q: a %s needs one of src and sources", n.ID, n.Type)
	}
	if err := checkSourceProp(n, "src", srcRole); err != nil {
		return err
	}
	if err := checkSourceProp(n, "poster", rolePicture); err != nil {
		return err
	}
	if err := checkClipSources(n, srcRole); err != nil {
		return err
	}
	if err := checkCaptions(n); err != nil {
		return err
	}
	for _, k := range []string{"controls", "autoplay", "loop", "muted"} {
		var b bool
		if has(n, k) && json.Unmarshal(n.Props[k], &b) != nil {
			return invalidf("node %q: %s must be a boolean", n.ID, k)
		}
	}
	if err := checkClipSpan(n); err != nil {
		return err
	}
	// The message names the event alone, and its channel and reaction are
	// its first gesture's, so two gestures of a clip never share one.
	sentBy := map[string]string{}
	for _, g := range sortedKeys(n.On) {
		if other, ok := sentBy[n.On[g].Event]; ok {
			return invalidf("node %q: %s and %s both send %q: name an event for each", n.ID, other, g, n.On[g].Event)
		}
		sentBy[n.On[g].Event] = g
	}
	if err := enumProp(n, "fit", imageFits...); err != nil {
		return err
	}
	if err := enumProp(n, "aspect", imageAspects...); err != nil {
		return err
	}
	return textProp(n, "label")
}

func has(n *Node, key string) bool {
	raw, ok := n.Props[key]
	return ok && !isNull(raw)
}

func checkClipSources(n *Node, role sourceRole) error {
	if !has(n, "sources") {
		return nil
	}
	var list []json.RawMessage
	if json.Unmarshal(n.Props["sources"], &list) != nil || len(list) == 0 || len(list) > MaxClipSources {
		return invalidf("node %q: sources is a list of 1 to %d of {src, type}", n.ID, MaxClipSources)
	}
	for i, raw := range list {
		var s struct {
			Src  json.RawMessage `json:"src"`
			Type *string         `json:"type"`
		}
		if !strictObject(raw, &s, "src", "type") || isNull(s.Src) {
			return invalidf("node %q: source %d must be {src, type}", n.ID, i)
		}
		if err := checkMediaSource(s.Src, role); err != nil {
			return invalidf("node %q: source %d: src %s", n.ID, i, err.Error())
		}
		if s.Type != nil && !oneOf(*s.Type, clipSourceTypes...) {
			return invalidf("node %q: source %d: type must be one of %v", n.ID, i, clipSourceTypes)
		}
	}
	return nil
}

func checkCaptions(n *Node) error {
	if !has(n, "captions") {
		return nil
	}
	var list []json.RawMessage
	if json.Unmarshal(n.Props["captions"], &list) != nil || len(list) > MaxClipCaptions {
		return invalidf("node %q: captions is a list of at most %d of {src, lang, label, default}", n.ID, MaxClipCaptions)
	}
	defaults := 0
	for i, raw := range list {
		var c struct {
			Src     json.RawMessage `json:"src"`
			Lang    string          `json:"lang"`
			Label   string          `json:"label"`
			Default bool            `json:"default"`
		}
		if !strictObject(raw, &c, "src", "lang", "label", "default") || isNull(c.Src) {
			return invalidf("node %q: captions %d must be {src, lang, label, default}", n.ID, i)
		}
		if err := checkMediaSource(c.Src, roleCaptions); err != nil {
			return invalidf("node %q: captions %d: src %s", n.ID, i, err.Error())
		}
		if !ValidLocale(c.Lang) {
			return invalidf("node %q: captions %d: lang must be a language tag, such as en or pt-BR", n.ID, i)
		}
		if utf8.RuneCountInString(c.Label) > MaxDisplayText {
			return invalidf("node %q: captions %d: label must be text of at most %d characters", n.ID, i, MaxDisplayText)
		}
		if c.Default {
			defaults++
		}
	}
	if defaults > 1 {
		return invalidf("node %q: only one of its captions may be the default", n.ID)
	}
	return nil
}

// checkClipSpan holds start and end, in seconds, to a clip's possible length
// and to their order.
func checkClipSpan(n *Node) error {
	most := media.MaxClipDuration.Seconds()
	at := map[string]float64{"start": 0, "end": math.Inf(1)}
	for _, k := range []string{"start", "end"} {
		if !has(n, k) {
			continue
		}
		var f float64
		if json.Unmarshal(n.Props[k], &f) != nil || f < 0 || f > most {
			return invalidf("node %q: %s must be a number of seconds, 0 to %v", n.ID, k, most)
		}
		at[k] = f
	}
	if at["end"] <= at["start"] {
		return invalidf("node %q: end must be after start", n.ID)
	}
	return nil
}

// valueClip checks what a clip's gesture carries: the position in seconds,
// and nothing for ended.
func valueClip(n *Node, gesture string, v json.RawMessage) error {
	if gesture == "ended" {
		if !isNull(v) {
			return invalidf("node %q: ended sends no value", n.ID)
		}
		return nil
	}
	var f *float64
	if json.Unmarshal(v, &f) != nil || f == nil {
		return invalidf("node %q: %s sends the position in seconds", n.ID, gesture)
	}
	if most := clipLength(n).Seconds(); *f < 0 || *f > most {
		return invalidf("node %q: the position is outside 0..%v", n.ID, most)
	}
	return nil
}

// clipLength is the furthest position n may report: the length of its
// longest source, since the browser picks among them, or the longest a clip
// may be when the core has not read one (a live file).
func clipLength(n *Node) time.Duration {
	var most time.Duration
	for _, raw := range playedSources(n) {
		src, ok := ParseSource(raw)
		if !ok || src.DurationMS <= 0 {
			return media.MaxClipDuration
		}
		most = max(most, time.Duration(src.DurationMS)*time.Millisecond+clipSlack)
	}
	return most
}

// playedSources are the sources of what a clip node plays: its src, or its
// sources in order.
func playedSources(n *Node) []json.RawMessage {
	if has(n, "src") {
		return []json.RawMessage{n.Props["src"]}
	}
	return listedSources(n.Props["sources"])
}

// listedSources are the src of each entry of a sources or captions list;
// nil for an entry without one, so an index is the entry's.
func listedSources(list json.RawMessage) []json.RawMessage {
	var entries []json.RawMessage
	if json.Unmarshal(list, &entries) != nil {
		return nil
	}
	out := make([]json.RawMessage, len(entries))
	for i, raw := range entries {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) == nil && !isNull(fields["src"]) {
			out[i] = fields["src"]
		}
	}
	return out
}

// clipStrings lists field k (SourceFile or SourceMedia) of every clip and
// caption source the drawn tree names, each once, in tree order. Posters are
// pictures (PictureFiles, PictureMedia).
func clipStrings(t Tree, k string) []string {
	if t.Root == nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	walk(t.Root, nil, func(n, _ *Node) bool {
		if !isClip(n) {
			return true
		}
		for _, raw := range append(playedSources(n), listedSources(n.Props["captions"])...) {
			if s := sourceString(raw, k); s != "" && !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
		return true
	})
	return out
}

// ClipFiles lists the workspace files the drawn tree plays, captions
// included: the only ones the page may load as clips, its owner too.
func ClipFiles(t Tree) []string { return clipStrings(t, SourceFile) }

// ClipMedia lists the pinned hashes the drawn tree plays, captions included.
func ClipMedia(t Tree) []string { return clipStrings(t, SourceMedia) }

// ClipNodes lists the ids of the tree's video and audio nodes, those its
// prepared reactions would put included.
func ClipNodes(t Tree) []string {
	var out []string
	walkPrepared(t, func(n *Node) {
		if isClip(n) {
			out = append(out, n.ID)
		}
	}, nil)
	return out
}

// maxNestedReactions bounds how many reactions deep an update may set
// another's. Each is read out of the raw "on" of the one before, so every
// level is parsed again by each walk.
const maxNestedReactions = 4

// checkNestedReactions holds a tree being written to maxNestedReactions, or
// to the depth of the tree before where that was stored deeper. As
// checkImages, never run when a stored tree is read.
func checkNestedReactions(was, root *Node) error {
	if !nestsDeeper(root, maxNestedReactions) {
		return nil
	}
	most := maxNestedReactions
	for was != nil && nestsDeeper(was, most) {
		most++
	}
	if most > maxNestedReactions && !nestsDeeper(root, most) {
		return nil
	}
	return invalidf("an update sets another's reaction more than %d deep: replace the node instead", maxNestedReactions)
}

// nestsDeeper reports whether an update of root's reactions sets another's
// more than most deep.
func nestsDeeper(root *Node, most int) bool {
	deep := false
	var visit func(root *Node, level int)
	var reactions func(on map[string]Handler, level int)
	visit = func(root *Node, level int) {
		walk(root, nil, func(n, _ *Node) bool {
			reactions(n.On, level)
			return !deep
		})
	}
	reactions = func(on map[string]Handler, level int) {
		for _, h := range on {
			for _, op := range h.Then {
				if deep {
					return
				}
				if op.Node != nil {
					visit(op.Node, level)
				}
				if nested := nestedReactions(op); nested != nil {
					if level == most {
						deep = true
						return
					}
					reactions(nested, level+1)
				}
			}
		}
	}
	visit(root, 0)
	return deep
}

// nestedReactions are the reactions op, an update, would set; nil for none.
// They were checked when the tree was parsed, their depth included.
func nestedReactions(op PatchOp) map[string]Handler {
	raw, ok := op.Props["on"]
	if !ok || isNull(raw) {
		return nil
	}
	on, err := parseHandlers(raw, op.ID, 1)
	if err != nil {
		return nil
	}
	return on
}

// walkPrepared visits every node t holds, drawn or put by a prepared
// reaction, and every update a reaction would make, reactions an update
// would set in turn included. Those are read from the update's raw "on", so
// a caller that changes what it was given calls write after, which puts
// every change back into the tree. A nil update visits nodes only.
func walkPrepared(t Tree, node func(n *Node), update func(op PatchOp)) (write func() error) {
	var writes []func() error // the innermost first
	var visit func(root *Node)
	var reactions func(on map[string]Handler)
	visit = func(root *Node) {
		walk(root, nil, func(n, _ *Node) bool {
			node(n)
			reactions(n.On)
			return true
		})
	}
	reactions = func(on map[string]Handler) {
		for _, g := range sortedKeys(on) {
			for _, op := range on[g].Then {
				if op.Node != nil {
					visit(op.Node)
				}
				if op.Props != nil && update != nil {
					update(op)
				}
				nested := nestedReactions(op)
				if nested == nil {
					continue
				}
				reactions(nested)
				writes = append(writes, func() error {
					b, err := json.Marshal(nested)
					op.Props["on"] = b
					return err
				})
			}
		}
	}
	if t.Root != nil {
		visit(t.Root)
	}
	return func() error {
		for _, w := range writes {
			if err := w(); err != nil {
				return err
			}
		}
		return nil
	}
}

// VideosWithoutPoster lists the drawn tree's videos that name no poster.
func VideosWithoutPoster(t Tree) []string {
	if t.Root == nil {
		return nil
	}
	var out []string
	walk(t.Root, nil, func(n, _ *Node) bool {
		if n.Type == TypeVideo && !has(n, "poster") {
			out = append(out, n.ID)
		}
		return true
	})
	return out
}
