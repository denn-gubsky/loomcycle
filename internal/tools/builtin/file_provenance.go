package builtin

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

// File provenance (RFC HE F4, RFC HS S1): who a file came from and which run
// wrote it, bound to its sha256. The rows are written here, from the run's
// own identity, and nowhere from a call's arguments: no op takes a provenance
// field, so a model cannot claim an upload or a writer. stat reports a row
// only while the file still hashes to it; a file changed by any other path
// (Write, Edit, a workspace sync, an operator) has, in effect, none.

// FileProvenanceStore is what File reads and writes of the provenance table.
type FileProvenanceStore interface {
	FileProvenancePut(ctx context.Context, row store.FileProvenanceRow) error
	FileProvenanceGet(ctx context.Context, tenantID, volume, path string) (store.FileProvenanceRow, error)
	FileProvenanceDelete(ctx context.Context, tenantID, volume, path string, under bool) (int, error)
}

// fileProvenance is what stat answers of a row.
type fileProvenance struct {
	Source         string     `json:"source"`
	UploadedBy     string     `json:"uploaded_by,omitempty"`
	UploadedAt     *time.Time `json:"uploaded_at,omitempty"`
	SHA256         string     `json:"sha256"`
	MediaType      string     `json:"media_type,omitempty"`
	WrittenBy      string     `json:"written_by,omitempty"`
	WrittenByRun   string     `json:"written_by_run,omitempty"`
	WrittenByAgent string     `json:"written_by_agent,omitempty"`
	// Generated is what made a generated file, its prompt included: it is how
	// the file is made again (RFC IT).
	Generated *store.GeneratedRecord `json:"generated,omitempty"`
}

// provenanceKey is the table's (volume, path) for the file at rel in r's
// volume: a named volume by its name, the inbox by inbox.ProvenanceVolume (a
// chat's by its session, else its run tree's). ok is false for anything that
// has no row (a workspace, a bare volume reference, an inbox outside a run
// tree).
func provenanceKey(ctx context.Context, r dataRef, rel string) (volume, p string, ok bool) {
	if r.kind != refVolume || r.volume == "" {
		return "", "", false
	}
	p = path.Clean(filepath.ToSlash(rel))
	if p == "." || p == "/" || strings.HasPrefix(p, "../") || p == ".." {
		return "", "", false
	}
	p = strings.TrimPrefix(p, "/")
	if r.volume != inbox.Name {
		// A run tree's ephemeral volume (VolumeDef ephemeral) is named per
		// tree, and two trees of a tenant may use one name: keyed by name it
		// would read one run's writer for another's file. It is scratch,
		// never served (RFC HS S1 records only volumes S2 can serve), so it
		// has no rows. Every caller has resolved the volume first, which
		// takes a recorded ephemeral volume into the set.
		if tools.EphemeralVolumes(ctx).Has(r.volume) {
			return "", "", false
		}
		return r.volume, p, true
	}
	root := tools.RunIdentity(ctx).RootRunID
	if root == "" {
		return "", "", false
	}
	return inbox.ProvenanceVolume(ctx, root), p, true
}

// provenanceRow returns the live row of the file at rel: one whose sha256 is
// digest, the file's current hash. Anything else (no store, no row, a stale
// row, a read fault) is no row.
func (f *File) provenanceRow(ctx context.Context, r dataRef, rel, digest string) (store.FileProvenanceRow, bool) {
	if f.Provenance == nil || digest == "" {
		return store.FileProvenanceRow{}, false
	}
	vol, p, ok := provenanceKey(ctx, r, rel)
	if !ok {
		return store.FileProvenanceRow{}, false
	}
	row, err := f.Provenance.FileProvenanceGet(ctx, tools.RunIdentity(ctx).TenantID, vol, p)
	if err != nil {
		var nf *store.ErrNotFound
		if !errors.As(err, &nf) {
			slog.WarnContext(ctx, "file provenance: read failed")
		}
		return store.FileProvenanceRow{}, false
	}
	if row.SHA256 != digest {
		return store.FileProvenanceRow{}, false
	}
	return row, true
}

// provenanceOf is stat's view of the file's live row.
func (f *File) provenanceOf(ctx context.Context, r dataRef, rel, digest string) *fileProvenance {
	row, ok := f.provenanceRow(ctx, r, rel, digest)
	if !ok {
		return nil
	}
	return &fileProvenance{Source: row.Source, UploadedBy: row.UploadedBy, UploadedAt: row.UploadedAt,
		SHA256: row.SHA256, MediaType: row.MediaType, WrittenBy: row.WrittenBy,
		WrittenByRun: row.WrittenByRun, WrittenByAgent: row.WrittenByAgent, Generated: row.Generated}
}

// provSource names the file a write copied, whose row an upload's columns
// are carried from.
type provSource struct {
	r   dataRef
	rel string
}

// storedFile is one file a File op wrote into a volume: the written bytes'
// digest, media type and size, the op (keep, copy, render) and the reference
// the bytes were read from (empty for a render, which made them).
type storedFile struct {
	op, digest, mediaType, fromRef string
	size                           int64
}

// recordWritten is told of each file this run just wrote into a volume
// (keep, copy, render with to), after the write succeeded: it records the
// file's provenance row and puts a file_stored event on the run's stream
// (RFC HS S1, S3). Both cover the same files, the ones provenanceKey names:
// a named, non-ephemeral volume, never the inbox (whose rows come from a
// person's put or a Media call only, and whose files file_captured reports).
func (f *File) recordWritten(ctx context.Context, to dataRef, rel string, w storedFile, from *provSource) {
	if to.volume == inbox.Name {
		return
	}
	vol, p, ok := provenanceKey(ctx, to, rel)
	if !ok {
		return
	}
	f.putProvenance(ctx, vol, p, w, from)
	f.emitFileStored(ctx, vol, p, w)
}

// recordWrittenQuiet is recordWritten without the event, for a folder copy's
// files past fileStoredPerCopy: it reports whether the file is one a
// file_stored event would have named, so the copy's summary counts it.
func (f *File) recordWrittenQuiet(ctx context.Context, to dataRef, rel string, w storedFile, from *provSource) bool {
	if to.volume == inbox.Name {
		return false
	}
	vol, p, ok := provenanceKey(ctx, to, rel)
	if !ok {
		return false
	}
	f.putProvenance(ctx, vol, p, w, from)
	return true
}

// putProvenance writes the row of a written file: the digest and media type
// are the written bytes', the writer is the run. An upload's source, uploader
// and time, and a generated file's record, come over from from's row only
// while from still holds the bytes that row was written for: the written digest is the source's current hash,
// since the bytes were read from it. A fault is logged, not returned: the
// file is written, and a missing row only means no provenance, never a wrong
// one (an overwrite's earlier row is bound to other bytes).
func (f *File) putProvenance(ctx context.Context, vol, p string, w storedFile, from *provSource) {
	if f.Provenance == nil {
		return
	}
	digest, mediaType := w.digest, w.mediaType
	ident := tools.RunIdentity(ctx)
	agent := tools.AgentName(ctx)
	if agent == "" {
		agent = ident.AgentID
	}
	runID := tools.RunID(ctx)
	row := store.FileProvenanceRow{TenantID: ident.TenantID, Volume: vol, Path: p, SHA256: digest,
		Source: store.FileProvenanceSourceRun, MediaType: mediaType, RunID: runID,
		WrittenBy: ident.UserID, WrittenByRun: runID, WrittenByAgent: agent}
	if from != nil {
		if src, ok := f.provenanceRow(ctx, from.r, from.rel, digest); ok && (src.Source == store.FileProvenanceSourceClient || src.Source == store.FileProvenanceSourceGenerated) {
			row.Source, row.UploadedBy, row.UploadedAt, row.Generated = src.Source, src.UploadedBy, src.UploadedAt, src.Generated
			if src.RunID != "" {
				row.RunID = src.RunID
			}
		}
	}
	if err := f.Provenance.FileProvenancePut(ctx, row); err != nil {
		slog.WarnContext(ctx, "file provenance: the file was written but its record was not")
	}
}

// emitFileStored tells the run where the lasting copy went (RFC HS S3): its
// reference, size and digest and the route a client downloads it from. Never
// the bytes. The route decides who may read the file, so the event grants
// nothing. A static volume the route does not serve gets no download_path:
// the event still says where the file is, with no link that answers 404.
func (f *File) emitFileStored(ctx context.Context, vol, p string, w storedFile) {
	info := &providers.FileCapturedInfo{
		Ref: "volume:" + vol + ":" + p, MediaType: w.mediaType, Size: w.size, SHA256: w.digest,
		RunID: tools.RunID(ctx), Volume: vol, Path: p, From: w.fromRef, Op: w.op,
	}
	if f.DownloadsClosed == nil || !f.DownloadsClosed(vol) {
		info.DownloadPath = volumeDownloadPath(vol, p)
	}
	tools.EventEmitter(ctx)(providers.Event{Type: providers.EventFileStored, File: info})
}

// volumeDownloadPath is the volume file route for p in vol (RFC HS S2), each
// segment escaped so a name holding a space, '#' or '?' stays one segment.
func volumeDownloadPath(vol, p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return "/v1/volumes/" + url.PathEscape(vol) + "/files/" + strings.Join(segs, "/")
}

// recordWrittenRef is recordWritten for a render's write that answered a
// volume reference.
func (f *File) recordWrittenRef(ctx context.Context, ref, digest, mediaType string, size int64) {
	r, err := parseDataRef(ref)
	if err != nil || r.kind != refVolume {
		return
	}
	f.recordWritten(ctx, r, r.path, storedFile{op: "render", digest: digest, mediaType: mediaType, size: size}, nil)
}

// forgetProvenance deletes the rows of a file (or with under, a folder) the
// run removed.
func (f *File) forgetProvenance(ctx context.Context, r dataRef, rel string, under bool) {
	if f.Provenance == nil {
		return
	}
	vol, p, ok := provenanceKey(ctx, r, rel)
	if !ok {
		if !under || r.volume != inbox.Name {
			return
		}
		// The whole inbox: the key with no path.
		root := tools.RunIdentity(ctx).RootRunID
		if root == "" {
			return
		}
		vol, p = inbox.ProvenanceVolume(ctx, root), ""
	}
	if _, err := f.Provenance.FileProvenanceDelete(ctx, tools.RunIdentity(ctx).TenantID, vol, p, under); err != nil {
		slog.WarnContext(ctx, "file provenance: could not delete a removed file's record")
	}
}
