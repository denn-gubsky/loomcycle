package builtin

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/svg"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

// set_asset with from_file (RFC IT §4.4): a volume or inbox file becomes the
// chunk's image without its bytes passing through the model. The argument is
// not the RFC's `from`, which measure already takes as a number.
//
// A picture the Media tool made brings the record of what made it along. The
// record is kept beside the bytes and not in the chunk's fields, so it goes
// when the picture is replaced and no caller can write one.

// assetInput is a set_asset file, checked and ready to store. kind is the type
// it makes of its chunk (assetKind).
type assetInput struct {
	kind, mediaType, filename string
	data                      []byte
	// leftOut names the parts of an SVG its rebuild dropped.
	leftOut   []string
	generated *store.GeneratedRecord
}

// readAssetInput returns what a set_asset call names: a picture, a clip or
// captions as base64 data, or a picture as a file.
func (d *Document) readAssetInput(ctx context.Context, in docInput) (assetInput, tools.Result, bool) {
	if in.FromFile != "" {
		return d.readAssetFile(ctx, in)
	}
	bad := func(text, fix string) (assetInput, tools.Result, bool) {
		return assetInput{}, errValidation("set_asset: "+text, fix), false
	}
	if in.MediaType == "" {
		return bad("missing required field: media_type", "Pass media_type: image/png, image/jpeg, image/gif, image/webp or image/svg+xml, a video, audio or text/vtt type, or application/json for a Lottie animation.")
	}
	kind, maxB := d.assetKind(in.MediaType)
	if kind == "" {
		return bad(fmt.Sprintf("unsupported media_type %q (allowed: image/png, image/jpeg, image/gif, image/webp, image/svg+xml, %s)", in.MediaType,
			strings.Join([]string{media.TypeMP4, media.TypeWebM, media.TypeMP4Audio, media.TypeWebMAudio, media.TypeMP3, media.TypeOgg, media.TypeWAV, media.TypeVTT, media.TypeLottie}, ", ")), "Convert the file to one of the allowed types and resend.")
	}
	smaller := "Send a smaller image (resize or recompress it)."
	if kind != "image" {
		smaller = "Keep a larger file in a volume or the inbox and show it from there."
	}
	if in.Data == "" {
		return bad("missing required field: data (the file's bytes in base64)", "Pass `data`, the file's bytes as standard base64, or for a picture `from_file`, a file's reference.")
	}
	// Bound the ENCODED length before decoding. base64 expands 3 bytes into 4, so
	// len(data)*3/4 is an exact upper bound on what the decode will allocate —
	// checking after the fact means materialising an oversize image in order to
	// reject it.
	if least := len(in.Data)/4*3 - 2; least > maxB { // less the padding
		return bad(fmt.Sprintf("%s is at least %d bytes, exceeds the %d-byte cap", kind, least, maxB), smaller)
	}
	raw, err := base64.StdEncoding.DecodeString(in.Data)
	if err != nil {
		return bad("data must be valid standard base64 (no data: prefix): "+err.Error(), "")
	}
	if len(raw) == 0 {
		return bad("empty data", "Pass the file's bytes, base64-encoded, in `data`.")
	}
	if len(raw) > maxB {
		return bad(fmt.Sprintf("%s is %d bytes, exceeds the %d-byte cap", kind, len(raw), maxB), smaller)
	}
	if in.MediaType != media.TypeSVG && media.SniffPicture(raw) == media.TypeSVG {
		return bad("data is image/svg+xml, not "+in.MediaType, "Pass the media_type the file has.")
	}
	if in.MediaType == media.TypeLottie {
		// Any JSON would pass by its type; the file is kept as sent.
		if _, _, err := media.CheckLottie(raw); err != nil {
			return bad("not a Lottie animation a surface shows: "+err.Error(), "Send a Lottie JSON or .lottie file.")
		}
	}
	a := assetInput{kind: kind, mediaType: in.MediaType, filename: in.Filename, data: raw}
	if err := a.rebuildSVG(); err != nil {
		return bad(err.Error(), svgFix)
	}
	return a, tools.Result{}, true
}

func (d *Document) readAssetFile(ctx context.Context, in docInput) (assetInput, tools.Result, bool) {
	bad := func(text, fix string) (assetInput, tools.Result, bool) {
		return assetInput{}, errValidation("set_asset: from_file: "+text, fix), false
	}
	if in.Data != "" {
		return bad("the call also carries data", "Pass one of the two.")
	}
	r, err := parseDataRef(strings.TrimSpace(in.FromFile))
	if err != nil || r.kind != refVolume {
		return bad(fmt.Sprintf("%q is not a file in a volume", in.FromFile),
			"Pass volume:inbox:<path> or volume:<name>:<path>. Copy a workspace file into the inbox first with File op=copy.")
	}
	if res, refused := appFileReadRefusal(ctx, r); refused {
		return assetInput{}, res, false
	}
	// The run's own inbox needs no grant of the agent, as for the File tool.
	// Off a run there is none, and the check says so.
	if r.volume != inbox.Name || tools.IsOffRunPlane(ctx) {
		if res, ok := checkRefGrant(ctx, r, false, "Document", "Pass the image as data"); !ok {
			return assetInput{}, res, false
		}
	}
	b, err := readVolumeBytes(ctx, r, int64(d.maxAssetBytes()))
	if err != nil {
		return bad(err.Error(), "")
	}
	// The type is what the bytes are, not what the name or the call says.
	mt := pictureType(b)
	if !storablePicture(mt) {
		return bad(fmt.Sprintf("%s is %s, not a PNG, JPEG, GIF, WebP or SVG image", r.raw, mt), "Convert the image to one of the allowed types.")
	}
	if in.MediaType != "" && in.MediaType != mt {
		return bad(fmt.Sprintf("%s is %s, not %s", r.raw, mt, in.MediaType), "Leave media_type out: the file's own type is used.")
	}
	a := assetInput{kind: "image", mediaType: mt, filename: in.Filename, data: b}
	if a.filename == "" {
		a.filename = path.Base(r.path)
	}
	sum := sha256.Sum256(b)
	if row, ok := (&File{Provenance: d.Store}).provenanceRow(ctx, r, r.path, hex.EncodeToString(sum[:])); ok {
		a.generated = row.Generated
	}
	if err := a.rebuildSVG(); err != nil {
		return bad(r.raw+": "+err.Error(), svgFix)
	}
	return a, tools.Result{}, true
}

const svgFix = "Send a complete SVG file of shapes, paths, text and gradients."

// rebuildSVG replaces an SVG's bytes with the core's rebuild of it (RFC IT
// §4.5), the only form of one a document keeps. Other files stay as they are.
func (a *assetInput) rebuildSVG() error {
	if a.mediaType != media.TypeSVG {
		return nil
	}
	d, err := svg.Rebuild(a.data)
	if err != nil {
		return err
	}
	a.data, a.leftOut = d.SVG, d.Dropped
	return nil
}

// withLeftOut adds the parts of an SVG that were not kept to a set_asset answer.
func withLeftOut(res tools.Result, names []string) tools.Result {
	var out map[string]json.RawMessage
	if len(names) == 0 || res.IsError || json.Unmarshal([]byte(res.Text), &out) != nil {
		return res
	}
	b, err := json.Marshal(names)
	if err != nil {
		return res
	}
	out["left_out"] = b
	if b, err = json.Marshal(out); err == nil {
		res.Text = string(b)
	}
	return res
}

// pictureType is the type b's own bytes show, never the name's.
func pictureType(b []byte) string {
	if media.SniffPicture(b) == media.TypeSVG {
		return media.TypeSVG
	}
	return http.DetectContentType(b)
}

type ownFileKey struct{}

// withOwnFile marks a file the runtime itself just made for this call, which a
// program's grant to read files is then not asked for.
func withOwnFile(ctx context.Context, ref string) context.Context {
	return context.WithValue(ctx, ownFileKey{}, ref)
}

// appFileReadRefusal refuses a program's call that takes a volume file's
// contents somewhere else (to a provider, into a document) unless its grant
// reads what files hold.
func appFileReadRefusal(ctx context.Context, r dataRef) (tools.Result, bool) {
	c, app := tools.AppCallOf(ctx)
	if !app || r.kind != refVolume || c.Grant.ReadsFiles(r.volume == inbox.Name) || ctx.Value(ownFileKey{}) == r.raw {
		return tools.Result{}, false
	}
	return tools.AppRefusal(&appgrant.Error{Code: appgrant.RefuseToolNotGranted,
		Detail: r.raw + ": this takes the file's contents, which needs Read or a File op that reads them in the program's grant"}), true
}

type setAssetCheckKey struct{}

// checkSetAsset asks whether set_asset may write the chunk, through every gate
// of the Document tool, and writes nothing. It is not an argument of the op:
// only the Media tool asks, before it spends.
func (d *Document) checkSetAsset(ctx context.Context, input []byte) (tools.Result, error) {
	return d.Execute(context.WithValue(ctx, setAssetCheckKey{}, true), input)
}

func onlyChecksSetAsset(ctx context.Context) bool { return ctx.Value(setAssetCheckKey{}) != nil }

// migrateAssetGenerated adds the record's three columns: the facts, what the
// person asked for, and whose request it was. An erasure clears the last two.
func (d *Document) migrateAssetGenerated(ctx context.Context, key sqlmem.ScopeKey) error {
	if _, err := d.query(ctx, key, `SELECT generated, generated_input, generated_by FROM chunk_assets WHERE 1=0`); err == nil {
		return nil
	}
	for _, col := range []string{"generated", "generated_input", "generated_by"} {
		if d.tableHasColumn(ctx, key, "chunk_assets", col) {
			continue
		}
		if err := d.exec(ctx, key, `ALTER TABLE chunk_assets ADD COLUMN `+col+` TEXT`); err != nil {
			return err
		}
	}
	return nil
}

// assetGeneratedColumns is a record as the three columns hold it, NULL for none.
func assetGeneratedColumns(g *store.GeneratedRecord) (facts, input, by any, err error) {
	f, i, err := g.Split()
	if err != nil || f == "" {
		return nil, nil, nil, err
	}
	facts = f
	if i != "" {
		input = i
	}
	if g.By != "" {
		by = g.By
	}
	return facts, input, by, nil
}

// assetGenerated is the record of what made the chunk's picture, nil for one
// nothing here made. A record that cannot be read is logged and left out: the
// chunk is still readable without it.
func (d *Document) assetGenerated(ctx context.Context, key sqlmem.ScopeKey, chunkID string) *store.GeneratedRecord {
	res, err := d.query(ctx, key, `SELECT generated, generated_input FROM chunk_assets WHERE chunk_id = ? LIMIT 1`, chunkID)
	if err != nil {
		// Without the error's text: a database error can name the operator's host.
		slog.WarnContext(ctx, "document: the record of a generated picture could not be read", "chunk_id", chunkID)
		return nil
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) < 2 {
		return nil
	}
	g, err := store.JoinGeneratedRecord(asStr(res.Rows[0][0]), asStr(res.Rows[0][1]), "")
	if err != nil {
		slog.WarnContext(ctx, "document: the record of a generated picture is not readable", "err", err)
		return nil
	}
	return g
}

// releasedAssetGenerated is assetGenerated for a release's recorded row, which
// holds the facts alone.
func releasedAssetGenerated(row map[string]any) *store.GeneratedRecord {
	g, err := store.JoinGeneratedRecord(asStr(row["generated"]), "", "")
	if err != nil {
		return nil
	}
	return g
}
