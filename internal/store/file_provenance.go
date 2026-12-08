package store

import (
	"context"
	"time"
)

// FileProvenanceStore keeps who a file came from and which run wrote it (RFC
// HE F4, RFC HS S1), one row per (tenant_id, volume, path). A row is bound to
// the bytes it was written for: a reader uses it only while the file's current
// sha256 equals the row's SHA256, so a file changed by any other path has, in
// effect, no row. Only the runtime writes rows; no client, model or tool
// parameter reaches any column.
type FileProvenanceStore interface {
	// FileProvenancePut writes the row, replacing the one at its key (an
	// overwrite replaces the file's provenance). CreatedAt is stamped by the
	// store.
	FileProvenancePut(ctx context.Context, row FileProvenanceRow) error
	// FileProvenanceGet returns *ErrNotFound on a miss.
	FileProvenanceGet(ctx context.Context, tenantID, volume, path string) (FileProvenanceRow, error)
	// FileProvenanceDelete removes the row at path, and with under every row
	// whose path lies below it ("" with under: the whole volume). Returns how
	// many rows went.
	FileProvenanceDelete(ctx context.Context, tenantID, volume, path string, under bool) (int, error)
	// FileProvenanceCountSubject counts the tenant's rows naming subject as
	// uploaded_by or written_by: what a subject erasure would clear.
	FileProvenanceCountSubject(ctx context.Context, tenantID, subject string) (int, error)
	// FileProvenanceClearSubject clears subject from uploaded_by and
	// written_by in the tenant's rows and returns how many rows changed. The
	// rows stay: they then name no person, and a file with no writer is an
	// operator's only (RFC HS D6).
	FileProvenanceClearSubject(ctx context.Context, tenantID, subject string) (int, error)
}

// FileProvenanceRow is one file's provenance. Path is relative to the
// volume's root, slash-separated. Volume is the volume's name, or for a run
// tree's inbox the key FileProvenanceInboxVolume gives.
type FileProvenanceRow struct {
	TenantID string `json:"tenant_id,omitempty"`
	Volume   string `json:"volume"`
	Path     string `json:"path"`
	SHA256   string `json:"sha256"`
	// Source is where the bytes came from: "client" for a person's upload
	// (RFC HE F1), carried by keep/copy while the bytes are unchanged; "run"
	// for a file a run wrote with no recorded upload behind it.
	Source string `json:"source"`
	// UploadedBy is the subject that uploaded the file and UploadedAt when;
	// both empty unless Source is "client".
	UploadedBy string     `json:"uploaded_by,omitempty"`
	UploadedAt *time.Time `json:"uploaded_at,omitempty"`
	MediaType  string     `json:"media_type,omitempty"`
	// RunID is the run the file first arrived in: the run an upload was put
	// into, else the writing run.
	RunID string `json:"run_id,omitempty"`
	// WrittenBy is the writing run's user_id (empty for a run with no user),
	// WrittenByRun its run id and WrittenByAgent its agent name (RFC HS S1).
	WrittenBy      string    `json:"written_by,omitempty"`
	WrittenByRun   string    `json:"written_by_run,omitempty"`
	WrittenByAgent string    `json:"written_by_agent,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// FileProvenanceSourceClient is the source of a person's upload.
const FileProvenanceSourceClient = "client"

// FileProvenanceSourceRun is the source of a file a run wrote with no upload
// recorded behind it.
const FileProvenanceSourceRun = "run"

// FileProvenanceInboxVolume is the volume key of a run tree's inbox. Every
// tree's inbox is the volume "inbox", so the key names the tree: two trees'
// "documents/a.pdf" are two files.
func FileProvenanceInboxVolume(rootRunID string) string { return "inbox:" + rootRunID }
