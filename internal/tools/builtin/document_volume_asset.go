package builtin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"regexp"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/fsops"
)

// A volume image reference in import_md (RFC FF): `![alt](volume:<name>:<path>)`
// or `![alt](volume:<path>)` as a chunk's whole body is the bytes-by-reference
// twin of the data-URL form. The runtime reads the file and attaches it as the
// chunk's image, so an extracted document's pictures become image chunks
// without base64 passing through the model.
//
// The file is read with the run's own authority, exactly as a Crypto `from`
// reads one: the run must hold Read, the volume must be one it is bound to, the
// path must stay inside it, and Read's pre-hooks judge the call. A reference
// that cannot be read, is not an image, or is over the asset cap is imported as
// a plain Markdown link and counted as skipped; it never fails the import.

// The alt text is one line. An embed whose alt spans lines is not followed:
// it is not the form File op=extract writes, and a check of untrusted text
// that reads it line by line would see no embed where this parser saw one.
var mdVolumeImageRe = regexp.MustCompile(`^!\[([^\]\n\r]*)\]\((volume:[^\s()<>]+)\)$`)

// classifyVolumeImage reports a body that is entirely a volume image
// reference, with its alt text and reference.
func classifyVolumeImage(body string) (alt, ref string, ok bool) {
	m := mdVolumeImageRe.FindStringSubmatch(strings.TrimSpace(body))
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// A workspace image reference, `![alt](workspace:<name>:<path>)` as a
// chunk's whole body, is attached only by an import the File tool makes from
// a workspace file (RFC GW P2 §3.4): File rewrites the file's relative image
// links into these and supplies the reader (withWorkspaceImageReader), which
// follows only the references it wrote. Without that reader the form is
// ordinary text, as it always was.
var mdWorkspaceImageRe = regexp.MustCompile(`^!\[([^\]\n\r]*)\]\((workspace:[^\s()<>]+)\)$`)

// classifyImportImage is classifyVolumeImage that also reports a workspace
// image reference.
func classifyImportImage(body string) (alt, ref string, ok bool) {
	if alt, ref, ok := classifyVolumeImage(body); ok {
		return alt, ref, true
	}
	m := mdWorkspaceImageRe.FindStringSubmatch(strings.TrimSpace(body))
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

type workspaceImageReaderKey struct{}

// withWorkspaceImageReader lets the File tool's import from a workspace
// attach the images its file links to. Unexported, like the volume reader.
func withWorkspaceImageReader(ctx context.Context, fn volumeAssetReader) context.Context {
	return context.WithValue(ctx, workspaceImageReaderKey{}, fn)
}

func workspaceImageReaderFrom(ctx context.Context) (volumeAssetReader, bool) {
	fn, ok := ctx.Value(workspaceImageReaderKey{}).(volumeAssetReader)
	return fn, ok && fn != nil
}

// markWorkspaceImages makes each chunk whose whole body is a workspace image
// reference an image chunk to attach, as the parser does for a volume one;
// only when the import has a workspace image reader.
func markWorkspaceImages(ctx context.Context, chunks []mdChunk) {
	if _, ok := workspaceImageReaderFrom(ctx); !ok {
		return
	}
	for i := range chunks {
		c := &chunks[i]
		if c.assetRef != "" || c.assetData != "" {
			continue
		}
		m := mdWorkspaceImageRe.FindStringSubmatch(strings.TrimSpace(c.body))
		if m == nil {
			continue
		}
		if c.typ == "" {
			c.typ = "image"
		}
		c.body, c.assetRef = m[1], m[2]
	}
}

// volumeAssetReader reads at most max bytes of a volume file for import_md;
// over max is an error. Errors are model-facing reasons.
type volumeAssetReader func(ctx context.Context, r dataRef, max int64) ([]byte, error)

type volumeAssetReaderKey struct{}

// withVolumeAssetReader lets a tool that already holds its own grant on a
// volume (the File tool and the run's inbox) supply the read for an import it
// makes. Unexported: only this package's tools set it.
func withVolumeAssetReader(ctx context.Context, fn volumeAssetReader) context.Context {
	return context.WithValue(ctx, volumeAssetReaderKey{}, fn)
}

// volumeImageFields returns chunk fields for an image the import read, from
// what the runtime knows of the file (where in its document an extracted
// picture was). Errors are not possible: no fields is the answer.
type volumeImageFields func(ctx context.Context, r dataRef, data []byte) map[string]any

type volumeImageFieldsKey struct{}

// withVolumeImageFields lets the tool that supplies the read also supply
// fields for the image chunks it attaches. Unexported, like the reader.
func withVolumeImageFields(ctx context.Context, fn volumeImageFields) context.Context {
	return context.WithValue(ctx, volumeImageFieldsKey{}, fn)
}

// documentVolumeRead is import_md's own read: Read's grant and hooks, then
// the volume fence.
func documentVolumeRead(ctx context.Context, r dataRef, max int64) ([]byte, error) {
	if res, ok := checkRefGrant(ctx, r, false, "Document", "Embed the image as a data: URL"); !ok {
		return nil, errors.New(res.Text)
	}
	return readVolumeBytes(ctx, r, max)
}

// readVolumeBytes reads a volume file whole, through openVolumeFile.
func readVolumeBytes(ctx context.Context, r dataRef, max int64) ([]byte, error) {
	f, err := openVolumeFile(ctx, r, max)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s failed", r.raw)
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s is over the %d-byte limit", r.raw, max)
	}
	return b, nil
}

// volumeFile is an open file of a volume and its size when it was opened.
type volumeFile struct {
	*os.File
	size int64
	vfs  *fsops.VolumeFS
}

func (f *volumeFile) Close() error {
	return errors.Join(f.File.Close(), f.vfs.Close())
}

// unchanged reports whether the file still has the size it was opened with.
func (f *volumeFile) unchanged() bool {
	now, err := f.Stat()
	return err == nil && now.Size() == f.size
}

// openVolumeFile opens a volume's regular file of at most max bytes through
// the volume's resolution and fence, as Read does. It checks no grant: its
// callers do. The caller closes it.
func openVolumeFile(ctx context.Context, r dataRef, max int64) (_ *volumeFile, err error) {
	if inboxMissing(ctx, r) {
		return nil, errors.New("nothing has been kept in this run's inbox yet")
	}
	root, fence, err := effectiveRoot(ctx, r.volume, false)
	if err != nil {
		return nil, err
	}
	resolved, err := fsops.ResolveInsideRoot(root, r.path)
	if err == nil {
		err = fsops.OutsideFence(fence, resolved)
	}
	if err != nil {
		return nil, err
	}
	vfs, err := fsops.OpenVolumeFS(root, fence)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = vfs.Close()
		}
	}()
	rel, err := vfs.Rel(resolved)
	if err != nil {
		return nil, err
	}
	f, err := vfs.Open(rel)
	if err != nil {
		return nil, fmt.Errorf("no file at %s", r.raw)
	}
	info, serr := f.Stat()
	switch {
	case serr != nil || !info.Mode().IsRegular():
		err = fmt.Errorf("%s is not a file", r.raw)
	case info.Size() > max:
		err = fmt.Errorf("%s is %d bytes, over the %d-byte limit", r.raw, info.Size(), max)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &volumeFile{File: f, size: info.Size(), vfs: vfs}, nil
}

// The bounds on the volume images one import reads. Each image is capped
// by the asset cap; these bound the import as a whole, so a document naming
// many images cannot make the runtime read without end.
const (
	maxImportVolumeRefs       = 64
	maxImportVolumeImageBytes = 64 << 20
)

// volumeImageLoader is one import's reads of volume images: how many
// references it has taken, the bytes read so far, and the images named
// again later, kept until their last use so a repeat is never read twice.
type volumeImageLoader struct {
	refs  int
	bytes int64
	uses  map[string]int // remaining uses of each file, among the references the import will take
	kept  map[string]loadedImage
}

type loadedImage struct {
	mediaType, data string // data is base64, as setAsset takes it
	err             string
	fields          map[string]any
}

func newVolumeImageLoader(chunks []mdChunk) *volumeImageLoader {
	l := &volumeImageLoader{uses: map[string]int{}, kept: map[string]loadedImage{}}
	n := 0
	for _, c := range chunks {
		if c.assetRef == "" {
			continue
		}
		if n++; n > maxImportVolumeRefs {
			break
		}
		l.uses[volumeImageKey(c.assetRef)]++
	}
	return l
}

// volumeImageKey names the file a reference reads, so two spellings of one
// path share a read.
func volumeImageKey(ref string) string {
	r, err := parseDataRef(ref)
	if err != nil || r.kind != refVolume {
		return ref
	}
	return r.volume + "\x00" + path.Clean("/"+r.path)
}

// loadVolumeImage resolves a chunk's volume image reference into the bytes
// importAsset attaches. On any failure the chunk becomes a plain link to the
// reference, and the reason is returned.
func (d *Document) loadVolumeImage(ctx context.Context, c *mdChunk, l *volumeImageLoader) (reason string, ok bool) {
	ref := c.assetRef
	c.assetRef = ""
	fail := func(why string) (string, bool) {
		if c.typ == "image" {
			c.typ = ""
		}
		c.body = "[" + c.body + "](" + ref + ")"
		return ref + ": " + why, false
	}
	if l.refs++; l.refs > maxImportVolumeRefs {
		return fail(fmt.Sprintf("an import attaches at most %d volume images", maxImportVolumeRefs))
	}
	key := volumeImageKey(ref)
	img, ok := l.kept[key]
	if !ok {
		img = d.readVolumeImage(ctx, ref, l)
	}
	if l.uses[key]--; l.uses[key] > 0 {
		l.kept[key] = img
	} else {
		delete(l.kept, key)
	}
	if img.err != "" {
		return fail(img.err)
	}
	c.assetMediaType, c.assetData = img.mediaType, img.data
	if len(img.fields) > 0 {
		c.fields = mergeChunkFields(c.fields, img.fields)
	}
	return "", true
}

// mergeChunkFields sets keys on a chunk's fields object. Fields that are not
// an object are replaced: an image chunk's fields are the runtime's.
func mergeChunkFields(fields json.RawMessage, set map[string]any) json.RawMessage {
	m := map[string]any{}
	if len(fields) > 0 {
		_ = json.Unmarshal(fields, &m)
		if m == nil {
			m = map[string]any{}
		}
	}
	maps.Copy(m, set)
	b, err := json.Marshal(m)
	if err != nil {
		return fields
	}
	return b
}

// readVolumeImage reads one volume image within the import's byte budget.
func (d *Document) readVolumeImage(ctx context.Context, ref string, l *volumeImageLoader) loadedImage {
	r, err := parseDataRef(ref)
	if err != nil {
		return loadedImage{err: "not a volume reference"}
	}
	read := documentVolumeRead
	switch r.kind {
	case refVolume:
		if fn, ok := ctx.Value(volumeAssetReaderKey{}).(volumeAssetReader); ok && fn != nil {
			read = fn
		}
	case refWorkspace:
		fn, ok := workspaceImageReaderFrom(ctx)
		if !ok {
			return loadedImage{err: "not a volume reference"}
		}
		read = fn
	default:
		return loadedImage{err: "not a volume reference"}
	}
	remaining := int64(maxImportVolumeImageBytes) - l.bytes
	if remaining <= 0 {
		return loadedImage{err: fmt.Sprintf("an import reads at most %d bytes of volume images", maxImportVolumeImageBytes)}
	}
	limit := int64(d.maxAssetBytes())
	if remaining < limit {
		limit = remaining
	}
	b, err := read(ctx, r, limit)
	l.bytes += int64(len(b))
	if err != nil {
		return loadedImage{err: err.Error()}
	}
	// The type is what the bytes are, not what the name says.
	mt := pictureType(b)
	if !storablePicture(mt) {
		return loadedImage{err: fmt.Sprintf("%s is not a PNG, JPEG, GIF, WebP or SVG image", mt)}
	}
	a := assetInput{mediaType: mt, data: b}
	if err := a.rebuildSVG(); err != nil {
		return loadedImage{err: err.Error()}
	}
	img := loadedImage{mediaType: mt, data: base64.StdEncoding.EncodeToString(a.data)}
	if fn, ok := ctx.Value(volumeImageFieldsKey{}).(volumeImageFields); ok && fn != nil {
		img.fields = fn(ctx, r, b)
	}
	return img
}
