package builtin

// document_release.go — RFC IB P1a: document releases. A release is a named,
// immutable record of a set of documents of one scope, taken on request: every row
// the set owns, its bodies and image bytes, its Path names and the statements
// touching it, so a consumer can come back to "the project as approved".
//
// WHY A COPY, AND WHY OF ROWS. As for the ontology's releases
// (document_ontology_release.go), bodies and fields live in the Memory key/value
// plane and an edit overwrites them, and chunk_revisions keeps bodies only, for some
// writers only. Unlike the ontology's releases, which name their columns, a document
// release records the copy census of document_copy.go — what delete_document clears
// — each row kept as the JSON of its SELECT * row, so a column a later migration adds
// is carried without this file knowing its name (RFC IB §3.2, review point 1).
//
//	document_releases        one header per release; readers see complete ones only
//	document_release_rows    one row per recorded table row (and Path name)
//	document_release_bodies  each (body, fields) once per hash, shared by the scope
//	document_release_assets  each image's bytes once per hash (built per tier)
//	document_release_edges   each statement touching the set, with its evidence
//
// NOT RECORDED (RFC IB §3.2, Q6): chunk_revisions, chunk_annotations,
// document_renders, chunk_projection*, chunk_memory_meta's derived units and the
// embeddings. A release is never searched.
//
// A release is never pruned on its own: it is the consumer's record. The operator's
// limits (storage.document_releases) refuse a take instead. Deleting a document does
// not touch the releases that hold it; a subject erasure and an operator's purge with
// purge_releases redact it from them (document_release_erasure.go).
//
// SNAPSHOT RISK (RFC IB Q8, review point 10). The release tables are document-plane
// tables of their scope, so a runtime snapshot carries them in its sqlmem section with
// the rest of the scope, image bytes included. Their bytes count toward the per-scope
// cap storage.sqlmem_snapshot_max_scope_bytes, and a scope whose dump passes the cap
// is left out of the snapshot WHOLE, its live documents included: releases can push a
// scope that fitted before over the cap. storage.document_releases.max_bytes and
// max_per_root bound how far.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const (
	// documentReleaseBatch is how many rows one write transaction carries.
	documentReleaseBatch = 500
	// documentReleaseRetries is how many times a copy the set moved under is taken
	// again before the take is refused.
	documentReleaseRetries = 2
	// documentReleaseNameMax / documentReleaseNoteMax bound the caller's text.
	documentReleaseNameMax = 200
	documentReleaseNoteMax = 4000
	// documentReleaseListMax bounds list_releases.
	documentReleaseListDefault = 100
	documentReleaseListMax     = 1000
	// releaseDirentTable is the row kind a release records a Path name under.
	releaseDirentTable = "dirents"
)

// documentReleasesDDL: one header per release. complete is 0 while the rows are
// written and 1 once they all are; the next take under the same root removes an
// incomplete one, under the root's lease. redacted is set by a subject erasure (P1b).
const documentReleasesDDL = `CREATE TABLE IF NOT EXISTS document_releases (
		id TEXT PRIMARY KEY, name TEXT NOT NULL, root_path TEXT NOT NULL, selection TEXT NOT NULL,
		content_version TEXT NOT NULL, fingerprint TEXT NOT NULL, note TEXT, actor TEXT,
		created_at BIGINT NOT NULL, documents INTEGER NOT NULL, chunks INTEGER NOT NULL,
		statements INTEGER NOT NULL, assets INTEGER NOT NULL, bytes BIGINT NOT NULL,
		complete INTEGER NOT NULL, redacted INTEGER NOT NULL DEFAULT 0)`

// documentReleasesNameDDL: a name is unique per root path (RFC IB Q3). Incomplete
// headers count too, which is safe: the take removes its root's incomplete headers
// under the root's lease before it writes its own.
const documentReleasesNameDDL = `CREATE UNIQUE INDEX IF NOT EXISTS document_releases_name
		ON document_releases(root_path, name)`

// documentReleaseRowsDDL: one row per recorded table row. row_key is the row's key
// within its table (a chunk id, or the key columns joined); row_json is the SELECT *
// row; body_sha names a chunk's (body, fields), asset_sha an image's bytes.
const documentReleaseRowsDDL = `CREATE TABLE IF NOT EXISTS document_release_rows (
		release_id TEXT NOT NULL, document_id TEXT NOT NULL, table_name TEXT NOT NULL,
		row_key TEXT NOT NULL, row_json TEXT NOT NULL, body_sha TEXT, asset_sha TEXT,
		PRIMARY KEY (release_id, table_name, row_key))`

// The two indexes serve delete_release's "which bodies and assets does any row still use".
const documentReleaseRowsBodyDDL = `CREATE INDEX IF NOT EXISTS document_release_rows_body
		ON document_release_rows(body_sha)`

const documentReleaseRowsAssetDDL = `CREATE INDEX IF NOT EXISTS document_release_rows_asset
		ON document_release_rows(asset_sha)`

// documentReleaseBodiesDDL: each (body, fields) once, by releaseBodySHA, shared by
// every release of the scope.
const documentReleaseBodiesDDL = `CREATE TABLE IF NOT EXISTS document_release_bodies (
		sha TEXT PRIMARY KEY, body TEXT NOT NULL, fields TEXT NOT NULL)`

// documentReleaseEdgesDDL: each statement touching the set, its row and its evidence
// rows as JSON. external is 1 when one end is outside the set (RFC IB Q5), with that
// end ("from" or "to"), its id and its title as they were.
const documentReleaseEdgesDDL = `CREATE TABLE IF NOT EXISTS document_release_edges (
		release_id TEXT NOT NULL, edge_id TEXT NOT NULL, row_json TEXT NOT NULL,
		evidence_json TEXT NOT NULL, external INTEGER NOT NULL, external_end TEXT,
		external_id TEXT, external_title TEXT, PRIMARY KEY (release_id, edge_id))`

// documentReleaseAssetsDDL: each image's bytes once per hash. The binary column type
// differs per tier, so provisionTables builds it, as it builds chunk_assets.
func documentReleaseAssetsDDL(binType string) string {
	return `CREATE TABLE IF NOT EXISTS document_release_assets (
		sha TEXT PRIMARY KEY, media_type TEXT NOT NULL, bytes ` + binType + ` NOT NULL, size BIGINT NOT NULL)`
}

// DocumentRelease is one complete release's header.
type DocumentRelease struct {
	ID             string           `json:"id"`
	Name           string           `json:"name"`
	RootPath       string           `json:"root_path"`
	Selection      releaseSelection `json:"selection"`
	ContentVersion string           `json:"content_version"`
	Fingerprint    string           `json:"fingerprint"`
	Note           string           `json:"note,omitempty"`
	Actor          string           `json:"actor,omitempty"`
	CreatedAt      int64            `json:"created_at"`
	Documents      int              `json:"documents"`
	Chunks         int              `json:"chunks"`
	Statements     int              `json:"statements"`
	Assets         int              `json:"assets"`
	Bytes          int64            `json:"bytes"`
	Redacted       bool             `json:"redacted,omitempty"`
}

// releaseSelection is what the caller asked for, as stored on the header.
type releaseSelection struct {
	UnderPath   string   `json:"under_path,omitempty"`
	DocumentIDs []string `json:"document_ids,omitempty"`
}

// ErrDocumentsMovedDuringRelease: every attempt at the copy saw the set change.
var (
	ErrDocumentsMovedDuringRelease = errors.New("the documents kept changing while the release was copied")
	errDocumentReleaseBusy         = errors.New("another replica is taking or deleting a release here; nothing was written")
	errDocumentReleaseLeaseLost    = errors.New("the release lease expired while the release was written; it was not completed")
)

// documentReleaseLease names the lease serialising takes under one (scope, root
// path). A root path can be longer than a lease name and hold other characters, so
// it is hashed; principalLeasePrefix keeps the lease op from holding it (RFC IB
// review point 6).
func documentReleaseLease(key sqlmem.ScopeKey, root string) string {
	sum := sha256.Sum256([]byte(key.Scope + "\x00" + root))
	return principalLeasePrefix + "release:" + hex.EncodeToString(sum[:])[:32]
}

// documentReleaseStoreLease serialises every write to the scope's shared release
// tables (a take's write, a delete and the removal of unused bodies and assets).
// Takes under different roots hold different root leases, and without this a delete
// could remove a body a concurrent take had found present and not inserted again.
const documentReleaseStoreLease = principalLeasePrefix + "release-store"

// releaseLimits is the operator's storage.document_releases, or the defaults.
func (d *Document) releaseLimits() config.DocumentReleaseLimits {
	if d.Cfg != nil {
		return d.Cfg.Storage.DocumentReleases
	}
	return config.DocumentReleaseLimits{}
}

// releaseWriteRefusal is the authority check for take_release and delete_release
// inside a run: the agent's release_scopes must hold the scope (RFC IB Q7). The
// scope's write grant is not enough.
func releaseWriteRefusal(ctx context.Context, key sqlmem.ScopeKey, op string) *tools.Result {
	if tools.IsOffRunPlane(ctx) || tools.PolicyOf(ctx).Release.Allows(key.Scope) {
		return nil
	}
	r := errPermission(fmt.Sprintf("%s: this run's agent holds no release grant for the %s scope", op, key.Scope),
		"An operator grants it with the agent's release_scopes, or takes the release off-run.")
	return &r
}

// releaseRoot is the root path a call names: under_path, canonical, or "/" for a
// selection of document_ids alone.
func releaseRoot(underPath string) (string, error) {
	if strings.TrimSpace(underPath) == "" {
		return "/", nil
	}
	return normalizePath(underPath)
}

// takeRelease is op=take_release.
func (d *Document) takeRelease(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput) (tools.Result, error) {
	const op = "take_release"
	if r := releaseWriteRefusal(ctx, key, op); r != nil {
		return *r, nil
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > documentReleaseNameMax || strings.ContainsAny(name, "\r\n") {
		return errValidation(fmt.Sprintf("%s: name is required, one line of at most %d characters", op, documentReleaseNameMax),
			"Pass `name`, e.g. \"approved\" or \"stage-2\"."), nil
	}
	if len(in.Note) > documentReleaseNoteMax {
		return errValidation(fmt.Sprintf("%s: note is longer than %d characters", op, documentReleaseNoteMax), "Shorten the note."), nil
	}
	root, err := releaseRoot(in.UnderPath)
	if err != nil {
		return errValidation(op+": under_path: "+err.Error(), docPathFix), nil
	}
	limits := d.releaseLimits()
	ids, refused, err := d.releaseSet(ctx, key, op, in, limits.Documents())
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	if refused != nil {
		return *refused, nil
	}
	// Filing a record under the root is a write there, as naming a document is.
	if acl := d.newDocACL(ctx, key); acl != nil {
		if r := acl.path(ctx, op, "write", root); r != nil {
			return *r, nil
		}
	}

	held, err := d.holdReleaseLock(ctx, key, "document_release", root, documentReleaseLease(key, root),
		errDocumentReleaseBusy, errDocumentReleaseLeaseLost)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	defer held.unlock()
	if res, err := d.query(ctx, key, `SELECT 1 FROM document_releases WHERE complete = 1 AND root_path = ? AND name = ? LIMIT 1`, root, name); err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	} else if len(res.Rows) > 0 {
		return errBusiness(fmt.Sprintf("%s: a release named %q already exists under %s", op, name, root),
			"A release name is never reused under one root path: choose another name, or delete the old release first."), nil
	}
	if res, err := d.query(ctx, key, `SELECT count(*) FROM document_releases WHERE complete = 1 AND root_path = ?`, root); err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	} else if n := asInt(res.Rows[0][0]); n >= limits.PerRoot() {
		return errBusiness(fmt.Sprintf("%s: %s holds %d releases, the operator's limit (storage.document_releases.max_per_root)", op, root, n),
			"Releases are never pruned on their own: delete one you no longer need with op=delete_release, or ask an operator to raise the limit."), nil
	}

	overBytes := func(n int64) tools.Result {
		return errBusiness(fmt.Sprintf("%s: the release would record over %d bytes, past the operator's limit of %d (storage.document_releases.max_bytes)", op, n, limits.Bytes()),
			"Take a release of a narrower set, or ask an operator to raise the limit.")
	}
	var cp *docReleaseCopy
	for attempt := 0; ; attempt++ {
		c, moved, err := d.copyForDocumentRelease(ctx, key, mscope, ids, limits.Bytes())
		var big *errReleaseTooLarge
		if errors.As(err, &big) {
			return overBytes(big.bytes), nil
		}
		if err != nil {
			return errFrom(op+": "+err.Error(), err), nil
		}
		if !moved {
			cp = c
			break
		}
		if attempt == documentReleaseRetries {
			return errTransient(op+": "+ErrDocumentsMovedDuringRelease.Error()+"; no release was taken",
				"Pause what is writing to these documents and take the release again."), nil
		}
	}
	if cp.bytes > limits.Bytes() {
		return overBytes(cp.bytes), nil
	}
	sel := releaseSelection{UnderPath: "", DocumentIDs: in.DocumentIDs}
	if strings.TrimSpace(in.UnderPath) != "" {
		sel.UnderPath = root
	}
	rel := DocumentRelease{ID: newDocID(), Name: name, RootPath: root, Selection: sel,
		ContentVersion: cp.contentVersion, Fingerprint: cp.fingerprint, Note: in.Note,
		Actor: tools.RunIdentity(ctx).UserID, CreatedAt: time.Now().UnixNano(), Documents: len(ids),
		Chunks: cp.chunks, Statements: len(cp.edges), Assets: cp.assetRows, Bytes: cp.bytes}
	if err := d.writeDocumentRelease(ctx, key, held, rel, cp); err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	out := map[string]any{"release": rel}
	if why := d.publishReleased(ctx, key, mscope, rel); why != "" {
		out["not_announced"] = why
	}
	return jsonResult(out)
}

// publishReleased tells the scope's documents/released channel that a release was
// taken and is complete (RFC IB §3.3), so a consumer can react to a mark rather than
// poll list_releases. Only after writeDocumentRelease marked it complete: a refused
// take, or one cut off part-way, never announces a release a reader cannot see.
//
// As publishIngested: everyone on the channel reads the event, which names the root
// path and the release, so it goes only when the caller's rules hide no part of the
// scope from reading. Returns why nothing was published, or "".
func (d *Document) publishReleased(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, rel DocumentRelease) string {
	if d.Bus == nil {
		return ""
	}
	if limited, err := d.newDocACL(ctx, key).limitsReading(ctx); err != nil || limited {
		return "documents/released was not published: the caller's access-control rules hide part of this scope from reading, so the event could name this release to subscribers who may not read it"
	}
	payload, _ := json.Marshal(map[string]any{"release_id": rel.ID, "name": rel.Name, "root_path": rel.RootPath,
		"scope": string(mscope), "actor": rel.Actor})
	w := d.Writer
	if w == nil {
		w = &channels.StorePublisher{Store: d.Store, Bus: d.Bus}
	}
	if _, err := w.Write(ctx, channels.WriteRequest{
		Channel:     "documents/released",
		TenantID:    tools.RunIdentity(ctx).TenantID,
		Scope:       mscope,
		ScopeID:     docMemScopeID(mscope, key),
		Payload:     payload,
		PublishedBy: tools.RunIdentity(ctx).UserID,
		MaxMessages: 256,
	}); err != nil {
		// The release is taken either way; a lost event is logged, not an error.
		slog.WarnContext(ctx, "take_release: publish documents/released", "release_id", rel.ID, "err", err)
	}
	return ""
}

// releaseSet resolves take_release's selection: document_ids and under_path, their
// union, each once. It refuses the whole take (RFC IB Q4) when any document of it does
// not exist here or is one the caller may not read, and names none of them: a release
// that left documents out would claim a state it does not hold, and naming one would
// say it is there.
func (d *Document) releaseSet(ctx context.Context, key sqlmem.ScopeKey, op string, in docInput, limit int) ([]string, *tools.Result, error) {
	var ids []string
	seen := map[string]bool{}
	add := func(id string) {
		if id = strings.TrimSpace(id); id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, id := range in.DocumentIDs {
		add(id)
	}
	if strings.TrimSpace(in.UnderPath) != "" {
		got, err := d.documentsUnderPath(ctx, key, in.UnderPath)
		if err != nil {
			r := docFail(op+": under_path: ", err)
			return nil, &r, nil
		}
		sort.Strings(got)
		for _, id := range got {
			add(id)
		}
	}
	if len(ids) == 0 {
		r := errValidation(op+": no documents named: pass under_path or document_ids (a path with no documents under it names none)",
			"List the scope's documents with op=query_documents or the Path tool's ls.")
		return nil, &r, nil
	}
	if len(ids) > limit {
		r := errBusiness(fmt.Sprintf("%s: the selection holds %d documents, over the operator's limit of %d (storage.document_releases.max_documents)", op, len(ids), limit),
			"Take a release of a narrower set, or ask an operator to raise the limit.")
		return nil, &r, nil
	}
	hidden := func() *tools.Result {
		r := errPermission(op+": the selection holds a document that does not exist here or that the caller may not read, so no release was taken",
			"A release records the whole selection or nothing. Narrow it to documents the caller may read.")
		return &r
	}
	acl := d.newDocACL(ctx, key)
	for _, id := range ids {
		if ok, err := acl.permits(ctx, "read", id); err != nil {
			return nil, nil, err
		} else if !ok {
			return nil, hidden(), nil
		}
	}
	live := map[string]bool{}
	for _, batch := range batchesOf(ids, copyBatch) {
		res, err := d.query(ctx, key, `SELECT id FROM documents WHERE documents.deleted_at IS NULL AND id IN (`+placeholders(len(batch))+`)`, anySlice(batch)...)
		if err != nil {
			return nil, nil, err
		}
		for _, r := range res.Rows {
			live[asStr(r[0])] = true
		}
	}
	for _, id := range ids {
		if !live[id] {
			return nil, hidden(), nil
		}
	}
	// FAILS CLOSED, as planCopy does: a take that cannot tell which documents are the
	// ontology's must not record them. They have releases of their own.
	ontology, err := d.ontologyDocSet(ctx, key)
	if err != nil {
		return nil, nil, fmt.Errorf("could not determine which documents are the tenant ontology's: %w", err)
	}
	for _, id := range ids {
		if id == ontology.main || ontology.isScheme(id) {
			r := errBusiness(fmt.Sprintf("%s: document %s is the tenant ontology's, which keeps releases of its own", op, id),
				"Leave the ontology and its scheme documents out of the selection.")
			return nil, &r, nil
		}
	}
	for _, batch := range batchesOf(ids, copyBatch) {
		res, err := d.query(ctx, key, `SELECT document_id FROM document_moves WHERE document_id IN (`+placeholders(len(batch))+`)`, anySlice(batch)...)
		if err != nil {
			return nil, nil, err
		}
		if len(res.Rows) > 0 {
			r := errBusiness(fmt.Sprintf("%s: document %s has a move into this scope that has not finished", op, asStr(res.Rows[0][0])),
				"Finish the move (run the same move_documents call again), then take the release.")
			return nil, &r, nil
		}
	}
	return ids, nil, nil
}

// docReleaseRow is one recorded row.
type docReleaseRow struct {
	docID, table, key, json, bodySHA, assetSHA string
}

// docReleaseEdge is one recorded statement.
type docReleaseEdge struct {
	id, row, evidence    string
	external             bool
	end, extID, extTitle string
}

type releaseBody struct{ body, fields string }

type releaseAsset struct {
	mediaType string
	bytes     []byte
}

// docReleaseCopy is everything one take writes, read while the set stood still.
type docReleaseCopy struct {
	rows                        []docReleaseRow
	edges                       []docReleaseEdge
	bodies                      map[string]releaseBody
	assets                      map[string]releaseAsset
	fingerprint, contentVersion string
	chunks, assetRows           int
	bytes                       int64
}

// errReleaseTooLarge: the copy passed the operator's byte limit and stopped reading;
// bytes is what it had counted when it stopped.
type errReleaseTooLarge struct{ bytes int64 }

func (e *errReleaseTooLarge) Error() string {
	return fmt.Sprintf("the release would record over %d bytes", e.bytes)
}

// releaseSQLState is the set's SQL side read once: every recorded row but the image
// bytes, and the fingerprint of all of it.
type releaseSQLState struct {
	rows        []docReleaseRow
	edges       []docReleaseEdge
	chunkIDs    []string
	fingerprint string
}

// copyForDocumentRelease reads the set whole. moved is true when its fingerprint
// differs before and after the bodies and bytes are read, so the copy may mix two
// states and must be taken again.
//
// THE FINGERPRINT. Bodies and fields live in the Memory plane and are not read twice;
// every writer of a body bumps the chunk's revision, so the chunk rows (revision
// included) stand for them. Image bytes are not read twice either: set_asset bumps the
// revision too, and the asset's size, created_at and described_at stand for the row.
// Every other recorded table is hashed whole, because its writes do NOT bump the
// chunk's revision (checked for RFC IB review point 5): add_tags / remove_tags and a
// tag set on create write chunk_tags and document_tags without one, import_canvas and
// the layout writes put chunk_layout rows without one, and an image's description
// (setAssetDescription) changes chunk_assets without one. Statements and their
// evidence (maintain_statement's verify, stale and relocate) and the Path names change
// no chunk either, so they are hashed whole as well.
//
// THE BYTE LIMIT is enforced while reading, never after the whole set is in memory:
// the rows already read and the images' stored sizes (one SQL sum, no bytes read) are
// counted first, and each body as it is read; past maxBytes the read stops with
// errReleaseTooLarge. Bodies live in the Memory plane and have no stored size, so
// they are counted as they come.
func (d *Document) copyForDocumentRelease(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, ids []string, maxBytes int64) (*docReleaseCopy, bool, error) {
	before, err := d.readReleaseSQLState(ctx, key, ids)
	if err != nil {
		return nil, false, err
	}
	var total int64
	for _, r := range before.rows {
		total += int64(len(r.json))
	}
	for _, e := range before.edges {
		total += int64(len(e.row) + len(e.evidence) + len(e.extTitle))
	}
	for _, batch := range batchesOf(before.chunkIDs, copyBatch) {
		res, err := d.query(ctx, key, `SELECT coalesce(sum(size), 0) FROM chunk_assets WHERE chunk_id IN (`+placeholders(len(batch))+`)`, anySlice(batch)...)
		if err != nil {
			return nil, false, fmt.Errorf("chunk_assets: %w", err)
		}
		if len(res.Rows) == 1 {
			total += asInt64Val(res.Rows[0][0])
		}
	}
	if total > maxBytes {
		return nil, false, &errReleaseTooLarge{bytes: total}
	}
	cp := &docReleaseCopy{rows: before.rows, edges: before.edges, bodies: map[string]releaseBody{},
		assets: map[string]releaseAsset{}, fingerprint: before.fingerprint, chunks: len(before.chunkIDs)}
	// Bodies only after every row is materialised: a SQLite scope has one connection.
	bodySHA := map[string]string{}
	for _, id := range before.chunkIDs {
		b, err := d.readBody(ctx, mscope, key, id)
		if err != nil {
			return nil, false, fmt.Errorf("read the body of %s: %w", id, err)
		}
		if d.afterReleaseBodyRead != nil {
			d.afterReleaseBodyRead()
		}
		if total += int64(len(b.Body) + len(b.Fields)); total > maxBytes {
			return nil, false, &errReleaseTooLarge{bytes: total}
		}
		sha := releaseBodySHA(b.Body, string(b.Fields))
		bodySHA[id] = sha
		cp.bodies[sha] = releaseBody{body: b.Body, fields: string(b.Fields)}
	}
	for i := range cp.rows {
		if cp.rows[i].table == "chunks" {
			cp.rows[i].bodySHA = bodySHA[cp.rows[i].key]
		}
	}
	assetRows, err := d.readReleaseAssets(ctx, key, ids, cp.assets)
	if err != nil {
		return nil, false, err
	}
	cp.rows = append(cp.rows, assetRows...)
	cp.assetRows = len(assetRows)

	if d.duringReleaseCopy != nil {
		d.duringReleaseCopy()
	}
	after, err := d.readReleaseSQLState(ctx, key, ids)
	if err != nil {
		return nil, false, err
	}
	if after.fingerprint != before.fingerprint {
		return nil, true, nil
	}
	cp.contentVersion, cp.bytes = releaseContentVersion(cp)
	return cp, false, nil
}

// releaseCensus is the copy census of document_copy.go (copyDocumentRows) a release
// records: each table read with SELECT *, live rows only, keyed as row_key. Not
// recorded, on purpose: chunk_revisions, chunk_annotations and document_renders (RFC
// IB §3.2, Q6). chunk_assets is read apart, for its bytes.
var releaseCensus = []struct {
	table, where string
	key          []string
}{
	{"documents", `documents.deleted_at IS NULL AND id = ?`, []string{"id"}},
	{"chunks", `chunks.deleted_at IS NULL AND document_id = ?`, []string{"id"}},
	{"chunk_types", `document_id = ?`, []string{"document_id", "name"}},
	{"document_tags", `document_id = ?`, []string{"document_id", "tag"}},
	{"chunk_tags", `chunk_id IN (SELECT id FROM chunks WHERE chunks.deleted_at IS NULL AND document_id = ?)`, []string{"chunk_id", "tag"}},
	{"chunk_layout", `chunk_id IN (SELECT id FROM chunks WHERE chunks.deleted_at IS NULL AND document_id = ?)`, []string{"chunk_id"}},
}

// readReleaseSQLState reads the set's rows, its Path names and the statements touching
// it, and fingerprints them with the assets' row state.
func (d *Document) readReleaseSQLState(ctx context.Context, key sqlmem.ScopeKey, ids []string) (releaseSQLState, error) {
	var st releaseSQLState
	h := sha256.New()
	member := map[string]bool{} // chunk id → in the set
	for _, docID := range ids {
		for _, t := range releaseCensus {
			err := d.copyRows(ctx, key, `SELECT * FROM `+t.table+` WHERE `+t.where, strings.Join(t.key, ", "), []any{docID},
				func(cols []string, r []any) error {
					m := releaseRowMap(cols, r)
					parts := make([]string, len(t.key))
					for i, k := range t.key {
						parts[i] = asStr(m[k])
					}
					raw, err := json.Marshal(m)
					if err != nil {
						return err
					}
					row := docReleaseRow{docID: docID, table: t.table, key: strings.Join(parts, "\x1f"), json: string(raw)}
					if t.table == "chunks" {
						st.chunkIDs = append(st.chunkIDs, row.key)
						member[row.key] = true
					}
					st.rows = append(st.rows, row)
					return nil
				})
			if err != nil {
				return releaseSQLState{}, fmt.Errorf("%s: %w", t.table, err)
			}
		}
	}
	names, err := d.namesOfDocuments(ctx, key, ids)
	if err != nil {
		return releaseSQLState{}, fmt.Errorf("names: %w", err)
	}
	for _, docID := range ids {
		ns := append([]string(nil), names[docID]...)
		sort.Strings(ns)
		for _, p := range ns {
			raw, _ := json.Marshal(map[string]string{"document_id": docID, "path": p})
			st.rows = append(st.rows, docReleaseRow{docID: docID, table: releaseDirentTable, key: p, json: string(raw)})
		}
	}
	edges, err := d.readReleaseEdges(ctx, key, st.chunkIDs, member)
	if err != nil {
		return releaseSQLState{}, err
	}
	st.edges = edges
	for _, r := range st.rows {
		fmt.Fprintf(h, "r\x00%s\x00%s\x00%s\n", r.table, r.key, r.json)
	}
	for _, e := range st.edges {
		fmt.Fprintf(h, "e\x00%s\x00%s\x00%s\x00%v\x00%s\x00%s\x00%s\n", e.id, e.row, e.evidence, e.external, e.end, e.extID, e.extTitle)
	}
	// The assets' row state, without the bytes (see copyForDocumentRelease).
	for _, batch := range batchesOf(st.chunkIDs, copyBatch) {
		err := d.copyRows(ctx, key, `SELECT chunk_id, media_type, size, created_at, described_at FROM chunk_assets WHERE chunk_id IN (`+placeholders(len(batch))+`)`,
			"chunk_id", anySlice(batch), func(_ []string, r []any) error {
				fmt.Fprintf(h, "a\x00%v\x00%v\x00%v\x00%v\x00%v\n", asStr(r[0]), asStr(r[1]), asInt64Val(r[2]), asInt64Val(r[3]), asInt64Val(r[4]))
				return nil
			})
		if err != nil {
			return releaseSQLState{}, fmt.Errorf("chunk_assets: %w", err)
		}
	}
	st.fingerprint = hex.EncodeToString(h.Sum(nil))
	return st, nil
}

// releaseRowMap is a row as the release keeps it: column → value, text columns as
// strings (a driver may hand text back as bytes).
func releaseRowMap(cols []string, r []any) map[string]any {
	m := make(map[string]any, len(cols))
	for i, c := range cols {
		v := r[i]
		if b, ok := v.([]byte); ok {
			v = string(b)
		}
		m[c] = v
	}
	return m
}

// readReleaseEdges reads every statement touching the set's chunks, with its evidence
// rows, in a stable order. A statement with an end outside the set is marked external
// with that end's id and title (RFC IB Q5); the title only when the caller may read
// the outside end's document and the end is not withheld from it, so a release never
// holds a title its taker could not see.
func (d *Document) readReleaseEdges(ctx context.Context, key sqlmem.ScopeKey, chunks []string, member map[string]bool) ([]docReleaseEdge, error) {
	rows := map[string]map[string]any{}
	for _, batch := range batchesOf(chunks, copyBatch) {
		ph := placeholders(len(batch))
		args := append(anySlice(batch), anySlice(batch)...)
		if err := d.copyRows(ctx, key, `SELECT * FROM chunk_edges WHERE from_id IN (`+ph+`) OR to_id IN (`+ph+`)`, "id", args, func(cols []string, r []any) error {
			m := releaseRowMap(cols, r)
			rows[asStr(m["id"])] = m
			return nil
		}); err != nil {
			return nil, fmt.Errorf("chunk_edges: %w", err)
		}
	}
	ids := make([]string, 0, len(rows))
	for id := range rows {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	evidence := map[string][]map[string]any{}
	for _, batch := range batchesOf(ids, copyBatch) {
		if err := d.copyRows(ctx, key, `SELECT * FROM chunk_edge_evidence WHERE edge_id IN (`+placeholders(len(batch))+`)`, "id", anySlice(batch), func(cols []string, r []any) error {
			m := releaseRowMap(cols, r)
			evidence[asStr(m["edge_id"])] = append(evidence[asStr(m["edge_id"])], m)
			return nil
		}); err != nil {
			return nil, fmt.Errorf("chunk_edge_evidence: %w", err)
		}
	}
	var far []string
	for _, id := range ids {
		from, to := asStr(rows[id]["from_id"]), asStr(rows[id]["to_id"])
		if !member[from] {
			far = append(far, from)
		} else if !member[to] {
			far = append(far, to)
		}
	}
	titles, err := d.releaseFarTitles(ctx, key, far)
	if err != nil {
		return nil, err
	}
	out := make([]docReleaseEdge, 0, len(ids))
	for _, id := range ids {
		row, _ := json.Marshal(rows[id])
		ev := evidence[id]
		if ev == nil {
			ev = []map[string]any{}
		}
		evRaw, _ := json.Marshal(ev)
		e := docReleaseEdge{id: id, row: string(row), evidence: string(evRaw)}
		from, to := asStr(rows[id]["from_id"]), asStr(rows[id]["to_id"])
		switch {
		case !member[from]:
			e.external, e.end, e.extID = true, "from", from
		case !member[to]:
			e.external, e.end, e.extID = true, "to", to
		}
		if e.external {
			e.extTitle = titles[e.extID]
		}
		out = append(out, e)
	}
	return out, nil
}

// releaseFarTitles is the title of each outside end the caller may see: a live chunk,
// not withheld, in a document the caller may read.
func (d *Document) releaseFarTitles(ctx context.Context, key sqlmem.ScopeKey, chunks []string) (map[string]string, error) {
	out := map[string]string{}
	acl := d.newDocACL(ctx, key)
	w := questionWithholdingOf(ctx)
	readable := map[string]bool{}
	for _, batch := range batchesOf(chunks, copyBatch) {
		res, err := d.query(ctx, key, `SELECT id, document_id, title FROM chunks WHERE chunks.deleted_at IS NULL AND id IN (`+placeholders(len(batch))+`)`, anySlice(batch)...)
		if err != nil {
			return nil, err
		}
		for _, r := range res.Rows {
			id, doc := asStr(r[0]), asStr(r[1])
			if w.withholds(id) {
				continue
			}
			ok, seen := readable[doc]
			if !seen {
				if ok, err = acl.permits(ctx, "read", doc); err != nil {
					return nil, err
				}
				readable[doc] = ok
			}
			if ok {
				out[id] = asStr(r[2])
			}
		}
	}
	return out, nil
}

// readReleaseAssets reads the set's image rows with their bytes, hashes the bytes into
// assets, and returns the rows to record (the row without its bytes, and the hash).
func (d *Document) readReleaseAssets(ctx context.Context, key sqlmem.ScopeKey, ids []string, assets map[string]releaseAsset) ([]docReleaseRow, error) {
	var out []docReleaseRow
	for _, docID := range ids {
		err := d.copyRows(ctx, key, `SELECT * FROM chunk_assets WHERE chunk_id IN (SELECT id FROM chunks WHERE chunks.deleted_at IS NULL AND document_id = ?)`,
			"chunk_id", []any{docID}, func(cols []string, r []any) error {
				var data []byte
				m := make(map[string]any, len(cols))
				for i, c := range cols {
					switch c {
					case "bytes":
						data = asBytes(r[i])
						continue
					case "generated_input", "generated_by":
						// What a person asked for stays out of a release, whose
						// rows an erasure could not find by that person.
						continue
					}
					v := r[i]
					if b, ok := v.([]byte); ok {
						v = string(b)
					}
					m[c] = v
				}
				media := asStr(m["media_type"])
				sum := sha256.Sum256(append([]byte(media+"\x00"), data...))
				sha := hex.EncodeToString(sum[:])
				assets[sha] = releaseAsset{mediaType: media, bytes: data}
				raw, err := json.Marshal(m)
				if err != nil {
					return err
				}
				out = append(out, docReleaseRow{docID: docID, table: "chunk_assets", key: asStr(m["chunk_id"]), json: string(raw), assetSHA: sha})
				return nil
			})
		if err != nil {
			return nil, fmt.Errorf("chunk_assets: %w", err)
		}
	}
	return out, nil
}

// releaseContentVersion hashes what a release records — every row with its body and
// asset hashes, and every statement — in a stable order, so an unchanged set gives the
// same version. Also the bytes it records, before bodies and assets are shared.
func releaseContentVersion(cp *docReleaseCopy) (string, int64) {
	rows := append([]docReleaseRow(nil), cp.rows...)
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].table != rows[j].table {
			return rows[i].table < rows[j].table
		}
		return rows[i].key < rows[j].key
	})
	h := sha256.New()
	var n int64
	for _, r := range rows {
		fmt.Fprintf(h, "r\x00%s\x00%s\x00%s\x00%s\x00%s\n", r.table, r.key, r.json, r.bodySHA, r.assetSHA)
		n += int64(len(r.json))
		if b, ok := cp.bodies[r.bodySHA]; ok && r.bodySHA != "" {
			n += int64(len(b.body) + len(b.fields))
		}
		if a, ok := cp.assets[r.assetSHA]; ok && r.assetSHA != "" {
			n += int64(len(a.bytes))
		}
	}
	for _, e := range cp.edges {
		fmt.Fprintf(h, "e\x00%s\x00%s\x00%s\x00%v\x00%s\x00%s\x00%s\n", e.id, e.row, e.evidence, e.external, e.end, e.extID, e.extTitle)
		n += int64(len(e.row) + len(e.evidence) + len(e.extTitle))
	}
	return hex.EncodeToString(h.Sum(nil)), n
}

// writeDocumentRelease stores a copy: the header incomplete, the rows with their
// bodies and assets and then the statements in batches, the header complete. Each
// step is its own statement or a batch's own transaction; the root's lease is renewed
// before the write and after each batch, and the store lease is held throughout.
func (d *Document) writeDocumentRelease(ctx context.Context, key sqlmem.ScopeKey, held *releaseLock, rel DocumentRelease, cp *docReleaseCopy) error {
	// The copy may have taken a while; the lease must still be this take's before it
	// removes an incomplete header (another replica's copy in progress, had the lease
	// been lost).
	if err := held.renew(ctx); err != nil {
		return err
	}
	storeLock, err := d.holdReleaseLock(ctx, key, "document_release_store", "", documentReleaseStoreLease,
		errDocumentReleaseBusy, errDocumentReleaseLeaseLost)
	if err != nil {
		return err
	}
	defer storeLock.unlock()
	// A take of this root cut off before it completed is not listed; it goes now,
	// and so do the bodies and assets only it used.
	if err := d.withSqlTxn(ctx, key, func(txnID string) error {
		for _, q := range []string{
			`DELETE FROM document_release_rows WHERE release_id IN (SELECT id FROM document_releases WHERE complete = 0 AND root_path = ?)`,
			`DELETE FROM document_release_edges WHERE release_id IN (SELECT id FROM document_releases WHERE complete = 0 AND root_path = ?)`,
			`DELETE FROM document_releases WHERE complete = 0 AND root_path = ?`,
		} {
			if err := d.execTxn(ctx, txnID, q, rel.RootPath); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if err := d.removeUnusedReleaseContent(ctx, key); err != nil {
		return err
	}
	sel, _ := json.Marshal(rel.Selection)
	if err := d.exec(ctx, key, `INSERT INTO document_releases (id, name, root_path, selection, content_version, fingerprint,
		note, actor, created_at, documents, chunks, statements, assets, bytes, complete, redacted)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0)`,
		rel.ID, rel.Name, rel.RootPath, string(sel), rel.ContentVersion, rel.Fingerprint, nullIfEmpty(rel.Note),
		nullIfEmpty(rel.Actor), rel.CreatedAt, rel.Documents, rel.Chunks, rel.Statements, rel.Assets, rel.Bytes); err != nil {
		return err
	}
	renew := func() error {
		if d.afterReleaseBatch != nil {
			if err := d.afterReleaseBatch(); err != nil {
				return err
			}
		}
		if err := held.renew(ctx); err != nil {
			return err
		}
		return storeLock.renew(ctx)
	}
	for start := 0; start < len(cp.rows); start += documentReleaseBatch {
		batch := cp.rows[start:min(start+documentReleaseBatch, len(cp.rows))]
		err := d.withSqlTxn(ctx, key, func(txnID string) error {
			for _, r := range batch {
				if r.bodySHA != "" {
					b := cp.bodies[r.bodySHA]
					if err := d.execTxn(ctx, txnID, `INSERT INTO document_release_bodies (sha, body, fields)
						VALUES (?, ?, ?) ON CONFLICT (sha) DO NOTHING`, r.bodySHA, b.body, b.fields); err != nil {
						return err
					}
				}
				if r.assetSHA != "" {
					a := cp.assets[r.assetSHA]
					if err := d.execTxn(ctx, txnID, `INSERT INTO document_release_assets (sha, media_type, bytes, size)
						VALUES (?, ?, ?, ?) ON CONFLICT (sha) DO NOTHING`, r.assetSHA, a.mediaType, a.bytes, len(a.bytes)); err != nil {
						return err
					}
				}
				if err := d.execTxn(ctx, txnID, `INSERT INTO document_release_rows
					(release_id, document_id, table_name, row_key, row_json, body_sha, asset_sha) VALUES (?, ?, ?, ?, ?, ?, ?)`,
					rel.ID, r.docID, r.table, r.key, r.json, nullIfEmpty(r.bodySHA), nullIfEmpty(r.assetSHA)); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("write release %s's rows: %w", rel.ID, err)
		}
		if err := renew(); err != nil {
			return err
		}
	}
	for start := 0; start < len(cp.edges); start += documentReleaseBatch {
		batch := cp.edges[start:min(start+documentReleaseBatch, len(cp.edges))]
		err := d.withSqlTxn(ctx, key, func(txnID string) error {
			for _, e := range batch {
				ext := 0
				if e.external {
					ext = 1
				}
				if err := d.execTxn(ctx, txnID, `INSERT INTO document_release_edges
					(release_id, edge_id, row_json, evidence_json, external, external_end, external_id, external_title)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
					rel.ID, e.id, e.row, e.evidence, ext, nullIfEmpty(e.end), nullIfEmpty(e.extID), nullIfEmpty(e.extTitle)); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("write release %s's statements: %w", rel.ID, err)
		}
		if err := renew(); err != nil {
			return err
		}
	}
	return d.exec(ctx, key, `UPDATE document_releases SET complete = 1 WHERE id = ?`, rel.ID)
}

// removeUnusedReleaseContent removes every body and asset no recorded row uses. The
// caller holds the store lease, so no take is writing rows that would use one.
func (d *Document) removeUnusedReleaseContent(ctx context.Context, key sqlmem.ScopeKey) error {
	if err := d.exec(ctx, key, `DELETE FROM document_release_bodies WHERE sha NOT IN (
		SELECT body_sha FROM document_release_rows WHERE body_sha IS NOT NULL)`); err != nil {
		return err
	}
	return d.exec(ctx, key, `DELETE FROM document_release_assets WHERE sha NOT IN (
		SELECT asset_sha FROM document_release_rows WHERE asset_sha IS NOT NULL)`)
}

const releaseHeaderCols = `id, name, root_path, selection, content_version, fingerprint, coalesce(note, ''),
	coalesce(actor, ''), created_at, documents, chunks, statements, assets, bytes, redacted`

func scanDocumentRelease(r []any) DocumentRelease {
	rel := DocumentRelease{ID: asStr(r[0]), Name: asStr(r[1]), RootPath: asStr(r[2]), ContentVersion: asStr(r[4]),
		Fingerprint: asStr(r[5]), Note: asStr(r[6]), Actor: asStr(r[7]), CreatedAt: asInt64Val(r[8]),
		Documents: asInt(r[9]), Chunks: asInt(r[10]), Statements: asInt(r[11]), Assets: asInt(r[12]),
		Bytes: asInt64Val(r[13]), Redacted: asInt(r[14]) == 1}
	_ = json.Unmarshal([]byte(asStr(r[3])), &rel.Selection)
	return rel
}

// releaseReadable asks of a release what a read of each document it holds asks of the
// live document, at each Path name the release recorded (RFC IB §3.4): read allowed at
// every name, and on the bare scope for a document it recorded with none. A release
// is readable only when every document it holds is.
func (d *Document) releaseReadable(ctx context.Context, key sqlmem.ScopeKey, acl *docACL, id string) (bool, error) {
	if acl == nil {
		return true, nil
	}
	names := map[string][]string{}
	if err := d.copyRows(ctx, key, `SELECT document_id, table_name, row_key FROM document_release_rows
		WHERE release_id = ? AND table_name IN ('documents', '`+releaseDirentTable+`')`, "table_name, row_key", []any{id},
		func(_ []string, r []any) error {
			doc := asStr(r[0])
			if _, ok := names[doc]; !ok {
				names[doc] = nil
			}
			if asStr(r[1]) == releaseDirentTable {
				names[doc] = append(names[doc], asStr(r[2]))
			}
			return nil
		}); err != nil {
		return false, err
	}
	for _, ns := range names {
		if len(ns) == 0 {
			ns = []string{""}
		}
		for _, p := range ns {
			if !tools.ACLFilterAllows(ctx, acl.eff, "read", acl.resource(p)) {
				return false, nil
			}
		}
	}
	return true, nil
}

// listReleases is op=list_releases: the complete releases at or under under_path
// (every one without it), newest first, leaving out each the caller may not read.
func (d *Document) listReleases(ctx context.Context, key sqlmem.ScopeKey, in docInput) (tools.Result, error) {
	const op = "list_releases"
	q := `SELECT ` + releaseHeaderCols + ` FROM document_releases WHERE complete = 1`
	var args []any
	if strings.TrimSpace(in.UnderPath) != "" {
		root, err := normalizePath(in.UnderPath)
		if err != nil {
			return errValidation(op+": under_path: "+err.Error(), docPathFix), nil
		}
		if root != "/" {
			q += ` AND (root_path = ? OR substr(root_path, 1, ?) = ?)`
			args = append(args, root, len(root)+1, root+"/")
		}
	}
	limit := documentReleaseListDefault
	if in.Limit > 0 {
		limit = min(in.Limit, documentReleaseListMax)
	}
	acl := d.newDocACL(ctx, key)
	var headers []DocumentRelease
	if err := d.copyRows(ctx, key, q, "created_at DESC, id", args, func(_ []string, r []any) error {
		headers = append(headers, scanDocumentRelease(r))
		return nil
	}); err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	out := []DocumentRelease{} // never nil: an empty list is [], not null
	truncated := false
	for _, rel := range headers {
		ok, err := d.releaseReadable(ctx, key, acl, rel.ID)
		if err != nil {
			return errFrom(op+": access control: "+err.Error(), err), nil
		}
		if !ok {
			continue
		}
		if len(out) == limit {
			truncated = true
			break
		}
		out = append(out, rel)
	}
	return jsonResult(map[string]any{"releases": out, "truncated": truncated})
}

// releaseByInput finds the complete release a call names, by id or by name and root
// path; ok is false when there is none the caller may read (one it may not read is
// answered as missing, so the answer does not say it is there).
func (d *Document) releaseByInput(ctx context.Context, key sqlmem.ScopeKey, op string, in docInput) (DocumentRelease, *tools.Result, error) {
	var res *sqlmem.QueryResult
	var err error
	switch {
	case in.ID != "":
		res, err = d.query(ctx, key, `SELECT `+releaseHeaderCols+` FROM document_releases WHERE complete = 1 AND id = ? LIMIT 1`, in.ID)
	case strings.TrimSpace(in.Name) != "":
		root, perr := releaseRoot(in.UnderPath)
		if perr != nil {
			r := errValidation(op+": under_path: "+perr.Error(), docPathFix)
			return DocumentRelease{}, &r, nil
		}
		res, err = d.query(ctx, key, `SELECT `+releaseHeaderCols+` FROM document_releases WHERE complete = 1 AND root_path = ? AND name = ? LIMIT 1`,
			root, strings.TrimSpace(in.Name))
	default:
		r := errValidation(op+": missing required field: id (or name with under_path)", "List the releases with op=list_releases.")
		return DocumentRelease{}, &r, nil
	}
	if err != nil {
		return DocumentRelease{}, nil, err
	}
	missing := errNotFound(op+": no such release", "List the releases with op=list_releases.")
	if len(res.Rows) == 0 {
		return DocumentRelease{}, &missing, nil
	}
	rel := scanDocumentRelease(res.Rows[0])
	ok, err := d.releaseReadable(ctx, key, d.newDocACL(ctx, key), rel.ID)
	if err != nil {
		return DocumentRelease{}, nil, err
	}
	if !ok {
		return DocumentRelease{}, &missing, nil
	}
	return rel, nil, nil
}

// getRelease is op=get_release: one release's header.
func (d *Document) getRelease(ctx context.Context, key sqlmem.ScopeKey, in docInput) (tools.Result, error) {
	rel, refused, err := d.releaseByInput(ctx, key, "get_release", in)
	if err != nil {
		return errFrom("get_release: "+err.Error(), err), nil
	}
	if refused != nil {
		return *refused, nil
	}
	return jsonResult(map[string]any{"release": rel})
}

// deleteRelease is op=delete_release: the header, its rows and statements, then the
// bodies and assets no other release uses. Off-run, the scope's owner or an operator;
// in a run, an agent holding the scope in release_scopes.
func (d *Document) deleteRelease(ctx context.Context, key sqlmem.ScopeKey, in docInput) (tools.Result, error) {
	const op = "delete_release"
	if tools.IsOffRunPlane(ctx) && !callerDecidesIn(ctx, key) {
		return errPermission(op+": off-run, only the scope's owner, the tenant's operator or the admin deletes a release",
			"Ask the owner of this scope, or an operator, to delete it."), nil
	}
	if r := releaseWriteRefusal(ctx, key, op); r != nil {
		return *r, nil
	}
	if in.ID == "" {
		return errValidation(op+": missing required field: id", "Pass the release's id, from op=list_releases."), nil
	}
	rel, refused, err := d.releaseByInput(ctx, key, op, docInput{ID: in.ID})
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	if refused != nil {
		return *refused, nil
	}
	// Removing a record filed under the root asks what filing it asked (write) and what
	// removing a document there asks (delete), off-run and in a run alike: reading a
	// release is not leave to remove it.
	if acl := d.newDocACL(ctx, key); acl != nil {
		for _, verb := range []string{"write", "delete"} {
			if r := acl.path(ctx, op, verb, rel.RootPath); r != nil {
				return *r, nil
			}
		}
	}
	held, err := d.holdReleaseLock(ctx, key, "document_release_store", "", documentReleaseStoreLease,
		errDocumentReleaseBusy, errDocumentReleaseLeaseLost)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	defer held.unlock()
	// One transaction, so a reader never sees a header without its rows.
	if err := d.withSqlTxn(ctx, key, func(txnID string) error {
		for _, q := range []string{
			`DELETE FROM document_releases WHERE id = ?`,
			`DELETE FROM document_release_rows WHERE release_id = ?`,
			`DELETE FROM document_release_edges WHERE release_id = ?`,
		} {
			if err := d.execTxn(ctx, txnID, q, rel.ID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	if err := d.removeUnusedReleaseContent(ctx, key); err != nil {
		// The release is gone; what it alone used goes with the next delete or take.
		return errFrom(op+": the release is deleted, but its unused bodies were not: "+err.Error(), err), nil
	}
	return jsonResult(map[string]any{"deleted": true, "id": rel.ID, "name": rel.Name, "root_path": rel.RootPath})
}
