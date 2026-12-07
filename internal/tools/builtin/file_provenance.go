package builtin

import (
	"context"
	"errors"
	"log/slog"
	"path"
	"path/filepath"
	"strings"
	"time"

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
}

// provenanceKey is the table's (volume, path) for the file at rel in r's
// volume: a named volume by its name, the inbox by its run tree's key. ok is
// false for anything that has no row (a workspace, a bare volume reference,
// an inbox outside a run tree).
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
	return store.FileProvenanceInboxVolume(root), p, true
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
			slog.WarnContext(ctx, "file provenance: read failed", "run_id", tools.RunID(ctx), "err", err)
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
		WrittenByRun: row.WrittenByRun, WrittenByAgent: row.WrittenByAgent}
}

// provSource names the file a write copied, whose row an upload's columns
// are carried from.
type provSource struct {
	r   dataRef
	rel string
}

// recordWritten writes the row of a file this run just wrote into a volume
// (keep, copy, render with to): digest and mediaType are the written bytes',
// the writer is the run. An upload's source, uploader and time come over from
// from's row only while from still holds the bytes that row was written for:
// the written digest is the source's current hash, since the bytes were read
// from it. Never into the inbox: its rows come from a person's put only. A
// fault is logged, not returned: the file is written, and a missing row only
// means no provenance, never a wrong one (an overwrite's earlier row is bound
// to other bytes).
func (f *File) recordWritten(ctx context.Context, to dataRef, rel, digest, mediaType string, from *provSource) {
	if f.Provenance == nil || to.volume == inbox.Name {
		return
	}
	vol, p, ok := provenanceKey(ctx, to, rel)
	if !ok {
		return
	}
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
		if src, ok := f.provenanceRow(ctx, from.r, from.rel, digest); ok && src.Source == store.FileProvenanceSourceClient {
			row.Source, row.UploadedBy, row.UploadedAt = src.Source, src.UploadedBy, src.UploadedAt
			if src.RunID != "" {
				row.RunID = src.RunID
			}
		}
	}
	if err := f.Provenance.FileProvenancePut(ctx, row); err != nil {
		slog.WarnContext(ctx, "file provenance: the file was written but its record was not", "run_id", runID, "err", err)
	}
}

// recordWrittenRef is recordWritten for a write that answered a volume
// reference (render's writes).
func (f *File) recordWrittenRef(ctx context.Context, ref, digest, mediaType string) {
	r, err := parseDataRef(ref)
	if err != nil || r.kind != refVolume {
		return
	}
	f.recordWritten(ctx, r, r.path, digest, mediaType, nil)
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
		vol, p = store.FileProvenanceInboxVolume(root), ""
	}
	if _, err := f.Provenance.FileProvenanceDelete(ctx, tools.RunIdentity(ctx).TenantID, vol, p, under); err != nil {
		slog.WarnContext(ctx, "file provenance: could not delete a removed file's record", "run_id", tools.RunID(ctx), "err", err)
	}
}
