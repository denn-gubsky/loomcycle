package builtin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"log/slog"
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
	"github.com/denn-gubsky/loomcycle/internal/fsops"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/svg"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

// The files of a Media call: the pictures it sends along, the one it keeps,
// and the copy it puts in a volume.

// mediaRefTypes are the pictures every engine takes as a reference.
var mediaRefTypes = map[string]bool{media.TypePNG: true, media.TypeJPEG: true, media.TypeWebP: true}

// readReference reads a picture with the run's own authority, checks it by its
// bytes and strips its Exif and XMP before it leaves for a provider.
func (m *Media) readReference(ctx context.Context, raw string) (providers.ImageReference, string, tools.Result, bool) {
	fail := func(what, fix string) (providers.ImageReference, string, tools.Result, bool) {
		return providers.ImageReference{}, "", errValidation(mediaText(mediaInvalidInput, "references: "+what), fix), false
	}
	src, res, ok := m.readSource(ctx, "references", raw)
	if !ok {
		return providers.ImageReference{}, "", res, false
	}
	info, clean, err := media.CheckPicture(src.data, media.PictureLimits(mediaMaxReferenceSize))
	if err != nil {
		return fail(src.ref.raw+": "+err.Error(), "Send a PNG, JPEG or WebP picture.")
	}
	if !mediaRefTypes[info.MediaType] {
		return fail(src.ref.raw+" is "+info.MediaType, "Send a PNG, JPEG or WebP picture.")
	}
	sum := sha256.Sum256(clean)
	return providers.ImageReference{MediaType: info.MediaType, Data: clean}, hex.EncodeToString(sum[:]), tools.Result{}, true
}

// mediaSource is a picture or drawing a call names.
type mediaSource struct {
	ref  dataRef
	data []byte
}

// readSource reads the file arg names with the run's own authority. Its bytes
// are not checked.
func (m *Media) readSource(ctx context.Context, arg, raw string) (mediaSource, tools.Result, bool) {
	fail := func(what, fix string) (mediaSource, tools.Result, bool) {
		return mediaSource{}, errValidation(mediaText(mediaInvalidInput, arg+": "+what), fix), false
	}
	r, err := parseDataRef(strings.TrimSpace(raw))
	if err != nil || (r.kind != refVolume && r.kind != refDocument) {
		return fail(fmt.Sprintf("%q is not a picture's reference", raw), "Use volume:<name>:<path>, volume:inbox:<path> or document:<scope>/<chunk_id>.")
	}
	if res, refused := appFileReadRefusal(ctx, r); refused {
		return mediaSource{}, res, false
	}
	// The run's own inbox needs no grant of the agent, as for the File tool.
	if r.kind == refDocument || r.volume != inbox.Name {
		if res, ok := checkRefGrant(ctx, r, false, MediaToolName, "Describe the picture in the prompt"); !ok {
			return mediaSource{}, res, false
		}
	}
	if r.kind == refVolume {
		data, err := readVolumeBytes(ctx, r, mediaMaxReferenceSize)
		if err != nil {
			return fail(err.Error(), "")
		}
		return mediaSource{ref: r, data: data}, tools.Result{}, true
	}
	if m.File == nil || m.File.Docs == nil {
		return fail("documents are not available here", "Use a volume reference.")
	}
	// The chunk as get_chunk reads it first, so its document's rules
	// refuse here as they would refuse the Document tool.
	if _, _, res, ok := (refStores{Docs: m.File.Docs}).readChunk(ctx, r); !ok {
		return mediaSource{}, res, false
	}
	_, data, found, err := m.File.Docs.ReadImageAsset(ctx, r.scope, r.chunkID)
	if err != nil {
		slog.WarnContext(ctx, "media: a document's picture could not be read as a reference")
		return fail(r.raw+" could not be read", "")
	}
	if !found {
		return fail(r.raw+" holds no picture you may read", "")
	}
	return mediaSource{ref: r, data: data}, tools.Result{}, true
}

// mediaChecked is an engine's file as it is kept.
type mediaChecked struct {
	mediaType     string
	data          []byte
	width, height int
	alpha         *bool
	leftOut       []string
	// seconds is a sound's length as kept, billed as the engine made it.
	seconds, billed float64
	finished        *bool
	loop            *store.GeneratedLoop
	// note is said of the file, after its reference.
	note string
}

// check is checkGenerated, checkSound or checkMusic, by what the call makes.
func (p mediaPlan) check(b []byte) (mediaChecked, error) {
	if p.music() {
		return checkMusic(b)
	}
	if p.audio() {
		return checkSound(b, p.in.Finish == nil || *p.in.Finish, mediaLongest(p.in.Seconds))
	}
	info, clean, alpha, leftOut, err := checkGenerated(b, p.vector())
	return mediaChecked{mediaType: info.MediaType, data: clean, width: info.Width, height: info.Height, alpha: alpha, leftOut: leftOut}, err
}

// checkGenerated types an engine's picture by its bytes and bounds it, and
// removes what an engine writes beside the pixels: Exif, XMP, and a PNG's text
// chunks, where self-hosted engines put the prompt. A drawing is rebuilt, and
// leftOut names what that dropped. alpha is nil for one.
func checkGenerated(b []byte, vector bool) (info media.Info, clean []byte, alpha *bool, leftOut []string, err error) {
	if vector {
		d, err := svg.Rebuild(b)
		return media.Info{MediaType: media.TypeSVG, Width: d.Width, Height: d.Height, Frames: 1}, d.SVG, nil, d.Dropped, err
	}
	info, clean, err = media.CheckPicture(b, media.PictureLimits(providers.MaxImageResponseBytes))
	if err != nil {
		return info, nil, nil, nil, err
	}
	switch info.MediaType {
	case media.TypePNG:
		clean = dropPNGText(clean)
	case media.TypeJPEG, media.TypeWebP:
	default:
		return info, nil, nil, nil, fmt.Errorf("%s is not PNG, JPEG or WebP", info.MediaType)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(clean))
	if err != nil {
		return info, nil, nil, nil, err
	}
	has := hasAlpha(cfg.ColorModel)
	return info, clean, &has, nil, nil
}

func hasAlpha(m color.Model) bool {
	if p, ok := m.(color.Palette); ok {
		for _, c := range p {
			if _, _, _, a := c.RGBA(); a != 0xffff {
				return true
			}
		}
		return false
	}
	return m == color.NRGBAModel || m == color.NRGBA64Model || m == color.NYCbCrAModel
}

// dropPNGText removes the text chunks of a PNG CheckPicture has walked, so
// every length is known to fit.
func dropPNGText(b []byte) []byte {
	out := append(make([]byte, 0, len(b)), b[:8]...)
	for p := 8; p+12 <= len(b); {
		end := p + 12 + int(binary.BigEndian.Uint32(b[p:]))
		if end > len(b) {
			break
		}
		switch string(b[p+4 : p+8]) {
		case "tEXt", "zTXt", "iTXt":
		default:
			out = append(out, b[p:end]...)
		}
		p = end
	}
	return out
}

// mediaExt makes a media type's second half a file name's ending.
var mediaExt = strings.NewReplacer("jpeg", "jpg", "svg+xml", "svg", "mpeg", "mp3")

// keepGenerated puts a file in the inbox with the record of what made it: a
// profile, or an op. It is named after alt, else after by.
func (m *Media) keepGenerated(ctx context.Context, by, alt, mediaType string, data []byte, gen *store.GeneratedRecord) (inbox.Record, *mediaStop) {
	_, kind, _ := strings.Cut(mediaType, "/")
	name := mediaSlug(alt, by) + "." + mediaExt.Replace(kind)
	kept := inbox.Capture(ctx, inbox.Item{Name: name, MediaType: mediaType, Origin: "media:" + by, Dir: "generated"}, data)
	if !kept.Kept {
		return inbox.Record{}, &mediaStop{code: mediaNotKept, what: "the file was made but could not be kept: " + kept.Stub,
			next: "Free inbox space with File op=rm before asking again."}
	}
	rec := kept.Record
	if m.File != nil && m.File.Provenance != nil {
		ident := tools.RunIdentity(ctx)
		root := ident.RootRunID
		if root == "" {
			root = tools.RunID(ctx)
		}
		err := m.File.Provenance.FileProvenancePut(ctx, store.FileProvenanceRow{
			TenantID: ident.TenantID, Volume: inbox.ProvenanceVolume(ctx, root), Path: rec.Path, SHA256: rec.SHA256,
			Source: store.FileProvenanceSourceGenerated, MediaType: rec.MediaType, RunID: gen.RunID,
			WrittenBy: ident.UserID, WrittenByRun: gen.RunID, WrittenByAgent: gen.Agent, Generated: gen,
		})
		if err != nil {
			slog.WarnContext(ctx, "media: the file was kept but the record of what made it was not", "err", err)
		}
	}
	return rec, nil
}

// checkTarget checks, before anything is spent, that the copy `to` asks for
// can be written: the volume, the folder, the run's Write grant and its hooks.
// File op=keep checks it all again when it writes.
func (m *Media) checkTarget(ctx context.Context, to *mediaTo, count int) (tools.Result, bool) {
	if to == nil {
		return tools.Result{}, true
	}
	bad := func(what, fix string) (tools.Result, bool) {
		return errValidation(mediaText(mediaInvalidInput, "to: "+what), fix), false
	}
	if (to.Volume == nil) == (to.Document == nil) {
		return bad("name one place, a volume or a document", `Pass {"volume": {"name": "docs", "path": "pictures/"}} or {"document": {"scope": "tenant", "chunk_id": "…"}}.`)
	}
	if to.Document != nil {
		return m.checkDocumentTarget(ctx, to.Document, count)
	}
	if to.Volume.Name == "" || to.Volume.Path == "" {
		return bad("a volume needs a name and a path", `Pass {"volume": {"name": "docs", "path": "pictures/"}}.`)
	}
	if to.Volume.Name == inbox.Name {
		return bad("the inbox already gets every file", "Leave to out, or name one of your read-write volumes.")
	}
	folder := strings.HasSuffix(to.Volume.Path, "/")
	if count > 1 && !folder {
		return bad("several files need a folder", "End the path with /.")
	}
	r, err := parseDataRef(to.ref())
	if err != nil {
		return bad(err.Error(), "")
	}
	if folder {
		r.path += "file"
	}
	if m.File == nil {
		return bad("files cannot be copied here", "Leave to out.")
	}
	root, fence, err := effectiveRoot(ctx, r.volume, true)
	if err != nil {
		return errPermission(mediaText(mediaInvalidInput, "to: "+err.Error()), "Name a read-write volume you are bound to."), false
	}
	target, err := fsops.ResolveParentInsideRoot(root, r.path)
	if err == nil {
		err = fsops.OutsideFence(fence, target)
	}
	if err != nil {
		return errPermission(mediaText(mediaInvalidInput, "to: "+err.Error()), "Create the folder first, or name one that exists."), false
	}
	return checkRefGrant(ctx, r, true, MediaToolName, "Leave to out and use the file in the inbox")
}

func (t *mediaTo) ref() string { return "volume:" + t.Volume.Name + ":" + t.Volume.Path }

// checkDocumentTarget is checkTarget for a document's chunk: what set_asset
// needs, asked of it without writing. The write itself asks it all again.
func (m *Media) checkDocumentTarget(ctx context.Context, to *mediaToDocument, count int) (tools.Result, bool) {
	bad := func(what, fix string) (tools.Result, bool) {
		return errValidation(mediaText(mediaInvalidInput, "to: "+what), fix), false
	}
	if to.Scope == "" || to.ChunkID == "" {
		return bad("a document needs a scope and a chunk_id", `Pass {"document": {"scope": "tenant", "chunk_id": "…"}}.`)
	}
	if count > 1 {
		return bad("a chunk holds one picture", "Leave count out, or make several and put the one you choose there with Document op=set_asset from_file.")
	}
	name := (&Document{}).Name()
	if m.File == nil || m.File.Docs == nil || tools.DispatcherFromCtx(ctx) == nil || !slices.Contains(tools.PolicyOf(ctx).Tools, name) {
		return errPermission(mediaText(mediaInvalidInput, "to: a chunk needs the Document tool, which this run does not have"),
			"Leave to out and use the file in the inbox."), false
	}
	input := to.setAsset("")
	if res, refused := tools.AppNestedRefusal(ctx, name, input); refused {
		return res, false
	}
	if res, ok := tools.HookPreCheck(ctx, name, input); !ok {
		return classified("to: refused by a Document hook: "+res.Text, tools.CategoryPermission, false, "Leave to out and use the file in the inbox."), false
	}
	res, err := m.File.Docs.checkSetAsset(ctx, input)
	if err != nil {
		return errFrom(mediaText(mediaInvalidInput, "to: "+err.Error()), err), false
	}
	return res, !res.IsError
}

// setAsset is the Document call that puts the file at from on the chunk.
func (t *mediaToDocument) setAsset(from string) json.RawMessage {
	in := map[string]string{"op": "set_asset", "scope": t.Scope, "id": t.ChunkID}
	if from != "" {
		in["from_file"] = from
	}
	b, _ := json.Marshal(in)
	return b
}

// copyOut puts a kept file where the call asked. A failure leaves the file in
// the inbox and says why.
func (m *Media) copyOut(ctx context.Context, from string, to *mediaTo) (copied, failed string) {
	if to.Document == nil {
		return m.copyToVolume(ctx, from, to.Volume)
	}
	// Through the dispatcher and its hooks, as the model's own call would go.
	res := tools.ExecuteHooked(withOwnFile(ctx, from), tools.DispatcherFromCtx(ctx), (&Document{}).Name(), to.Document.setAsset(from))
	if res.IsError {
		return "", res.Text
	}
	return "document:" + to.Document.Scope + "/" + to.Document.ChunkID, ""
}

// copyToVolume copies a kept file into a volume as File op=keep does, which
// carries its record.
func (m *Media) copyToVolume(ctx context.Context, from string, v *mediaToVolume) (copied, failed string) {
	res, err := m.File.keep(ctx, fileInput{From: from, To: (&mediaTo{Volume: v}).ref()})
	if err != nil {
		return "", err.Error()
	}
	if res.IsError {
		return "", res.Text
	}
	var out struct {
		Ref string `json:"ref"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		return "", "the copy's answer was not readable"
	}
	return out.Ref, ""
}

// showable is the picture as the calling model may be sent it. One that cannot
// be sent is a note and never an error: the picture is made and paid for, and
// the dispatcher would fail the whole call over it.
func (m *Media) showable(ctx context.Context, b []byte) (tools.Image, string) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return tools.Image{}, "it could not be read"
	}
	if max(cfg.Width, cfg.Height) > tools.MaxImageEdge || len(b) > tools.MaxImageBytes {
		if m.Shrink == nil {
			return tools.Image{}, "it is too large to send and nothing here can scale it"
		}
		if b, _, err = m.Shrink.ReencodeImage(ctx, b); err != nil || len(b) > tools.MaxImageBytes {
			return tools.Image{}, "it could not be scaled to a size that can be sent"
		}
	}
	return tools.Image{Data: b}, ""
}
