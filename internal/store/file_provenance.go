package store

import (
	"context"
	"encoding/json"
	"fmt"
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
	// FileProvenanceDeleteSessionInbox removes every row of a chat's inbox
	// (the key FileProvenanceSessionInboxVolume gives), in whatever tenant
	// holds it: the sweeper that removes a gone session's inbox can no longer
	// read the session's tenant. Safe across tenants because a session id is
	// server-minted and never reused, so the key names one chat.
	FileProvenanceDeleteSessionInbox(ctx context.Context, sessionID string) (int, error)
	// FileProvenanceCountSubject counts the tenant's rows naming subject as
	// uploaded_by, written_by or the one who asked for a generated file: what
	// a subject erasure would clear.
	FileProvenanceCountSubject(ctx context.Context, tenantID, subject string) (int, error)
	// FileProvenanceClearSubject clears subject from uploaded_by and
	// written_by in the tenant's rows, and from the record of a file generated
	// for subject its name, prompt and the hashes of the pictures sent along,
	// and returns how many rows changed. The rows stay: they then name no
	// person, and a file with no writer is an operator's only (RFC HS D6).
	FileProvenanceClearSubject(ctx context.Context, tenantID, subject string) (int, error)
}

// FileProvenanceRow is one file's provenance. Path is relative to the
// volume's root, slash-separated. Volume is the volume's name, or for a run
// tree's inbox the key FileProvenanceInboxVolume gives (a chat's inbox:
// FileProvenanceSessionInboxVolume).
type FileProvenanceRow struct {
	TenantID string `json:"tenant_id,omitempty"`
	Volume   string `json:"volume"`
	Path     string `json:"path"`
	SHA256   string `json:"sha256"`
	// Source is where the bytes came from: "client" for a person's upload
	// (RFC HE F1) and "generated" for a file a Media call made (RFC IT), both
	// carried by keep/copy while the bytes are unchanged; "run" for a file a
	// run wrote with neither behind it.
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
	WrittenBy      string `json:"written_by,omitempty"`
	WrittenByRun   string `json:"written_by_run,omitempty"`
	WrittenByAgent string `json:"written_by_agent,omitempty"`
	// Generated is what made the file, nil unless Source is "generated".
	Generated *GeneratedRecord `json:"generated,omitempty"`
	CreatedAt time.Time        `json:"created_at"`
}

// FileProvenanceSourceClient is the source of a person's upload.
const FileProvenanceSourceClient = "client"

// FileProvenanceSourceRun is the source of a file a run wrote with no upload
// recorded behind it.
const FileProvenanceSourceRun = "run"

// FileProvenanceSourceGenerated is the source of a file a Media call made.
const FileProvenanceSourceGenerated = "generated"

// GeneratedRecord is what generated a file (RFC IT): written by the runtime
// from the call it made, never from a model's words. Prompt may hold a
// person's words, so it is for a reader of the file's record alone: it goes
// into no event, header or surface.
type GeneratedRecord struct {
	// Profile is the operator's name for what made it; Model its model.
	// Both are empty for a file built without a model.
	Profile string `json:"profile,omitempty"`
	Model   string `json:"model,omitempty"`
	// Seed is the random seed used, nil when the engine takes none.
	Seed *int64 `json:"seed,omitempty"`
	// Finished says whether the runtime trimmed and levelled a sound, nil for
	// what is no sound.
	Finished *bool `json:"finished,omitempty"`
	// Loop is the stretch of a piece of music that repeats, when one was found.
	Loop *GeneratedLoop `json:"loop,omitempty"`
	// License and Terms are the operator's words about the model at the time.
	License string `json:"license,omitempty"`
	Terms   string `json:"terms,omitempty"`
	// Cost is what this file cost in Currency; Currency is empty when the
	// model has no price.
	Cost     float64   `json:"cost,omitempty"`
	Currency string    `json:"currency,omitempty"`
	RunID    string    `json:"run_id,omitempty"`
	Agent    string    `json:"agent,omitempty"`
	At       time.Time `json:"at"`

	// By is the subject whose run asked for it, kept apart from the row's
	// WrittenBy because a copy another person's run makes carries the record.
	By string `json:"-"`
	// Prompt is what was asked, and ReferencesSHA256 the hashes of the
	// pictures sent along. Drawing is what an animation was built from. Erasing
	// By clears all four.
	Prompt           string            `json:"prompt,omitempty"`
	ReferencesSHA256 []string          `json:"references_sha256,omitempty"`
	Drawing          *GeneratedDrawing `json:"drawing,omitempty"`
}

// GeneratedLoop is a stretch in seconds, and how alike the music after its two
// ends is, of 1.
type GeneratedLoop struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Match float64 `json:"match"`
}

// GeneratedDrawing names the drawing an animation was built from, by the
// reference the call gave (empty for one written into the call), and the
// profile and model that made it, when it was generated.
type GeneratedDrawing struct {
	Ref     string `json:"ref,omitempty"`
	SHA256  string `json:"sha256"`
	Profile string `json:"profile,omitempty"`
	Model   string `json:"model,omitempty"`
}

// generatedInput is the part of a record an erasure clears.
type generatedInput struct {
	Prompt           string            `json:"prompt,omitempty"`
	ReferencesSHA256 []string          `json:"references_sha256,omitempty"`
	Drawing          *GeneratedDrawing `json:"drawing,omitempty"`
}

// Split encodes the record as the two texts a store keeps: the facts, and what
// the person asked for. Both are empty for a nil record, the second when there
// is nothing to clear.
func (g *GeneratedRecord) Split() (facts, input string, err error) {
	if g == nil {
		return "", "", nil
	}
	in := generatedInput{Prompt: g.Prompt, ReferencesSHA256: g.ReferencesSHA256, Drawing: g.Drawing}
	if in.Prompt != "" || len(in.ReferencesSHA256) > 0 || in.Drawing != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return "", "", err
		}
		input = string(b)
	}
	rest := *g
	rest.Prompt, rest.ReferencesSHA256, rest.Drawing = "", nil, nil
	b, err := json.Marshal(rest)
	return string(b), input, err
}

// JoinGeneratedRecord is Split's inverse, given the subject the store keeps in
// its own column: nil for empty facts.
func JoinGeneratedRecord(facts, input, by string) (*GeneratedRecord, error) {
	if facts == "" {
		return nil, nil
	}
	var g GeneratedRecord
	if err := json.Unmarshal([]byte(facts), &g); err != nil {
		return nil, fmt.Errorf("generated record: %w", err)
	}
	if input != "" {
		var in generatedInput
		if err := json.Unmarshal([]byte(input), &in); err != nil {
			return nil, fmt.Errorf("generated record input: %w", err)
		}
		g.Prompt, g.ReferencesSHA256, g.Drawing = in.Prompt, in.ReferencesSHA256, in.Drawing
	}
	g.By = by
	return &g, nil
}

// FileProvenanceInboxVolume is the volume key of a run tree's inbox. Every
// tree's inbox is the volume "inbox", so the key names the tree: two trees'
// "documents/a.pdf" are two files.
func FileProvenanceInboxVolume(rootRunID string) string { return "inbox:" + rootRunID }

// FileProvenanceSessionInboxVolume is the volume key of a chat's inbox (RFC
// HE F2): a top-level interactive run keeps its files in its session's inbox,
// which outlives the run, so its rows are keyed by the session and a run that
// continues the chat finds the records an earlier run wrote. No root run id
// contains ':', so the key never meets a run tree's.
func FileProvenanceSessionInboxVolume(sessionID string) string { return "inbox:session:" + sessionID }
