package builtin

// document_sync_binding.go — RFC IC P1: a document's binding to an outside copy,
// and who a sync acts as.
//
// WHERE THE BINDING LIVES. RFC CE kept the binding in the root chunk's `_remote`
// field ({source, ref}), which a sync has to read out of the Memory key/value
// plane and which no SQL can list. RFC IC 3.2 moves it to a row per bound
// document in document_sync_bindings, a table of the scope's document plane
// beside the documents it binds (as RFC IB keeps its releases): a binding then
// goes with its scope (a snapshot's sqlmem section, DropScope, a user erasure)
// and needs no store migration, and every replica sees it on the scope's next
// provision. One row per document: a document has at most one outside copy.
//
// A document bound before this file was written still carries `_remote` and no
// row. It is READ IN PLACE as a pull binding of kind loomcycle whose subject is
// the root's author (owner ruling Q11); set_remote, sync and unbind turn it into
// a row and remove the field, so the two never disagree. Reads (diff_remote,
// get_binding) write nothing. list_bindings lists rows, so a legacy binding
// shows there once one of those writes has touched it.
//
// WHO A SYNC ACTS AS (RFC IC 3.1, Q11). The binding records the tenant, the
// subject that made it (and its token class, which is what lets the
// access-control resolver compile that subject's rules again) and the agent if
// it was made from a run. Every sync asks that subject's CURRENT rules for sync
// and write on the document (recheckBindingSubject), so a right revoked after
// binding stops the next sync. syncActor is the identity a sync outside a run
// (RFC IC P4) will act as; its credentials resolve user over tenant.

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// documentSyncBindingsDDL: one row per bound document (RFC IC 3.2).
const documentSyncBindingsDDL = `CREATE TABLE IF NOT EXISTS document_sync_bindings (
		document_id TEXT PRIMARY KEY, source TEXT NOT NULL, remote_ref TEXT NOT NULL,
		kind TEXT NOT NULL, direction TEXT NOT NULL, conflict_rule TEXT NOT NULL,
		auto INTEGER NOT NULL, tenant_id TEXT NOT NULL, subject TEXT NOT NULL,
		subject_class TEXT, subject_token TEXT, agent TEXT,
		remote_revision TEXT, local_hash TEXT, last_sync_at BIGINT, last_outcome TEXT,
		state TEXT NOT NULL, created_at BIGINT NOT NULL, updated_at BIGINT NOT NULL)`

// Binding directions, conflict rules and states (RFC IC 3.2, 3.4).
const (
	syncDirectionPull = "pull"
	syncDirectionPush = "push"
	syncDirectionBoth = "both"

	syncConflictLocal  = "local"
	syncConflictRemote = "remote"
	syncConflictHold   = "hold"

	// syncStateNeverSynced is a binding no sync has run on yet. RFC IC 3.2 lists
	// the states a sync leaves; a fresh binding is in none of them.
	syncStateNeverSynced = "never_synced"
	syncStateInSync      = "in_sync"
	syncStateError       = "error"

	syncOutcomeOK     = "ok"
	syncOutcomeFailed = "failed"

	// bindingListMax bounds list_bindings.
	bindingListDefault = 100
	bindingListMax     = 1000
)

// syncBinding is one document's binding.
type syncBinding struct {
	DocumentID   string
	Source       string
	RemoteRef    string
	Kind         string
	Direction    string
	ConflictRule string
	Auto         bool
	// Images: "" (inline) or "omit", a git binding's image render (RFC IC
	// Amendment 1).
	Images string
	// The identity a sync acts as (Q11): the tenant, the subject that bound the
	// document and its token class and token def (what the resolver compiles a
	// subject's rules from), and the agent when it was bound from a run.
	TenantID     string
	Subject      string
	SubjectClass string
	SubjectToken string
	Agent        string
	// The last sync: the remote's revision and the local content's hash then,
	// when, how it went, and the state it left.
	RemoteRevision string
	LocalHash      string
	LastSyncAt     *int64
	LastOutcome    string
	State          string
	CreatedAt      int64
	UpdatedAt      int64
	// Legacy: read from the root's `_remote` field; no row holds it yet.
	Legacy bool
}

// view is the binding as get_binding and list_bindings answer it. The token
// class and token def id stay out: they are the resolver's handles, not the
// caller's business.
func (b syncBinding) view() map[string]any {
	m := map[string]any{
		"document_id": b.DocumentID, "source": b.Source, "remote_ref": b.RemoteRef, "kind": b.Kind,
		"direction": b.Direction, "conflict_rule": b.ConflictRule, "auto": b.Auto,
		"tenant_id": b.TenantID, "subject": b.Subject, "state": b.State, "legacy": b.Legacy,
	}
	if b.Agent != "" {
		m["agent"] = b.Agent
	}
	if b.Kind == config.DocumentSourceKindGit {
		m["images"] = b.imagesView()
	}
	if b.RemoteRevision != "" {
		m["remote_revision"] = b.RemoteRevision
	}
	if b.LocalHash != "" {
		m["local_hash"] = b.LocalHash
	}
	if b.LastSyncAt != nil {
		m["last_sync_at"] = *b.LastSyncAt
	}
	if b.LastOutcome != "" {
		m["last_outcome"] = b.LastOutcome
	}
	if b.CreatedAt != 0 {
		m["created_at"] = b.CreatedAt
	}
	return m
}

const syncBindingCols = `document_id, source, remote_ref, kind, direction, conflict_rule, auto, tenant_id, subject,
	COALESCE(subject_class, ''), COALESCE(subject_token, ''), COALESCE(agent, ''), COALESCE(remote_revision, ''),
	COALESCE(local_hash, ''), last_sync_at, COALESCE(last_outcome, ''), state, created_at, updated_at`

// syncBindingColsImages is syncBindingCols with the images setting (RFC IC
// Amendment 1), for the reads that provision the scope first. The trigger's
// no-provision read keeps syncBindingCols: a scope whose table predates the
// column would otherwise read as having no binding at all.
const syncBindingColsImages = syncBindingCols + `, COALESCE(images, '')`

func scanSyncBinding(r []any) syncBinding {
	auto, _ := asInt64(r[6])
	b := syncBinding{
		DocumentID: asStr(r[0]), Source: asStr(r[1]), RemoteRef: asStr(r[2]), Kind: asStr(r[3]),
		Direction: asStr(r[4]), ConflictRule: asStr(r[5]), Auto: auto != 0, TenantID: asStr(r[7]),
		Subject: asStr(r[8]), SubjectClass: asStr(r[9]), SubjectToken: asStr(r[10]), Agent: asStr(r[11]),
		RemoteRevision: asStr(r[12]), LocalHash: asStr(r[13]), LastOutcome: asStr(r[15]), State: asStr(r[16]),
	}
	if at, ok := asInt64(r[14]); ok {
		b.LastSyncAt = &at
	}
	b.CreatedAt, _ = asInt64(r[17])
	b.UpdatedAt, _ = asInt64(r[18])
	if len(r) > 19 {
		b.Images = asStr(r[19])
	}
	return b
}

// bindingRow reads a document's binding row.
func (d *Document) bindingRow(ctx context.Context, key sqlmem.ScopeKey, docID string) (syncBinding, bool, error) {
	res, err := d.query(ctx, key, `SELECT `+syncBindingColsImages+` FROM document_sync_bindings WHERE document_id = ?`, docID)
	if err != nil {
		return syncBinding{}, false, err
	}
	if len(res.Rows) == 0 {
		return syncBinding{}, false, nil
	}
	return scanSyncBinding(res.Rows[0]), true, nil
}

// readBinding is a document's binding: its row, else a legacy `_remote` field
// read in place, else none. It writes nothing.
func (d *Document) readBinding(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, docID string) (syncBinding, bool, error) {
	if b, ok, err := d.bindingRow(ctx, key, docID); err != nil || ok {
		return b, ok, err
	}
	root, err := d.documentRootChunk(ctx, key, docID)
	if err != nil {
		return syncBinding{}, false, err
	}
	source, ref, err := d.legacyRemoteField(ctx, key, mscope, root)
	if err != nil || source == "" {
		return syncBinding{}, false, err
	}
	author, err := d.documentAuthor(ctx, key, docID, root)
	if err != nil {
		return syncBinding{}, false, err
	}
	return syncBinding{
		DocumentID: docID, Source: source, RemoteRef: ref, Kind: config.DocumentSourceKindLoomcycle,
		Direction: syncDirectionPull, ConflictRule: syncConflictLocal, TenantID: tools.RunIdentity(ctx).TenantID,
		Subject: author, State: syncStateNeverSynced, Legacy: true,
	}, true, nil
}

// legacyRemoteField reads the root's `_remote` field (RFC CE).
func (d *Document) legacyRemoteField(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, root string) (source, ref string, err error) {
	cb, err := d.readBody(ctx, mscope, key, root)
	if err != nil || len(cb.Fields) == 0 {
		return "", "", err
	}
	var f struct {
		Remote struct {
			Source string `json:"source"`
			Ref    string `json:"ref"`
		} `json:"_remote"`
	}
	_ = json.Unmarshal(cb.Fields, &f)
	return f.Remote.Source, f.Remote.Ref, nil
}

// documentAuthor is the subject a legacy binding acts as (Q11): who wrote the
// root's first recorded revision, else the document's earliest one. A root made
// by create_document records none, so the earliest writer of any of its parts
// stands in. "" when the document records no writer at all.
func (d *Document) documentAuthor(ctx context.Context, key sqlmem.ScopeKey, docID, root string) (string, error) {
	for _, q := range []struct {
		stmt string
		arg  string
	}{
		{`SELECT actor FROM chunk_revisions WHERE chunk_id = ? AND actor IS NOT NULL AND actor <> '' ORDER BY revision LIMIT 1`, root},
		{`SELECT actor FROM chunk_revisions WHERE chunk_id IN (SELECT id FROM chunks WHERE chunks.deleted_at IS NULL AND document_id = ?)
			AND actor IS NOT NULL AND actor <> '' ORDER BY created_at, chunk_id LIMIT 1`, docID},
	} {
		res, err := d.query(ctx, key, q.stmt, q.arg)
		if err != nil {
			return "", err
		}
		if len(res.Rows) > 0 {
			// An erased writer is still the writer: the binding acts as nobody on
			// record, never as whoever edited the document after them.
			if a := asStr(res.Rows[0][0]); a != releaseErasedTitle {
				return a, nil
			}
			return "", nil
		}
	}
	return "", nil
}

// clearLegacyRemote removes a root's `_remote` field once a row holds the
// binding (or the binding ends), so the field can never bring it back. A root
// without the field is not written.
func (d *Document) clearLegacyRemote(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, docID string) error {
	root, err := d.documentRootChunk(ctx, key, docID)
	if err != nil {
		return err
	}
	cb, err := d.readBody(ctx, mscope, key, root)
	if err != nil || len(cb.Fields) == 0 {
		return err
	}
	fields := map[string]json.RawMessage{}
	if json.Unmarshal(cb.Fields, &fields) != nil {
		return nil
	}
	if _, ok := fields["_remote"]; !ok {
		return nil
	}
	delete(fields, "_remote")
	fj, _ := json.Marshal(fields)
	rev, err := d.chunkRevision(ctx, key, root)
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(map[string]any{"id": root, "revision": rev, "fields": json.RawMessage(fj)})
	res, err := d.updateChunk(ctx, key, mscope, docInput{ID: root, Revision: &rev, Fields: json.RawMessage(fj)}, raw)
	if err != nil {
		return err
	}
	if res.IsError {
		return fmt.Errorf("remove the root's _remote field: %s", res.Text)
	}
	return nil
}

// saveBinding writes a document's binding row, replacing any.
func (d *Document) saveBinding(ctx context.Context, key sqlmem.ScopeKey, b syncBinding) error {
	auto := 0
	if b.Auto {
		auto = 1
	}
	var lastSync any // NULL until the first sync, as a plain int64 after
	if b.LastSyncAt != nil {
		lastSync = *b.LastSyncAt
	}
	return d.withSqlTxn(ctx, key, func(txnID string) error {
		if err := d.execTxn(ctx, txnID, `DELETE FROM document_sync_bindings WHERE document_id = ?`, b.DocumentID); err != nil {
			return err
		}
		return d.execTxn(ctx, txnID, `INSERT INTO document_sync_bindings (document_id, source, remote_ref, kind, direction,
			conflict_rule, auto, tenant_id, subject, subject_class, subject_token, agent, remote_revision, local_hash,
			last_sync_at, last_outcome, state, created_at, updated_at, images)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			b.DocumentID, b.Source, b.RemoteRef, b.Kind, b.Direction, b.ConflictRule, auto, b.TenantID, b.Subject,
			nullIfEmpty(b.SubjectClass), nullIfEmpty(b.SubjectToken), nullIfEmpty(b.Agent), nullIfEmpty(b.RemoteRevision),
			nullIfEmpty(b.LocalHash), lastSync, nullIfEmpty(b.LastOutcome), b.State, b.CreatedAt, b.UpdatedAt, nullIfEmpty(b.Images))
	})
}

// dropBindingTxn ends a document's binding inside the caller's transaction: its
// row, its base, and the base texts no other base still uses. Called when the
// document is deleted (RFC IC Q6: a deleted local document ends the binding and
// leaves the remote alone) and by unbind.
func (d *Document) dropBindingTxn(ctx context.Context, txnID, docID string) error {
	for _, stmt := range []string{
		`DELETE FROM document_sync_bindings WHERE document_id = ?`,
		`DELETE FROM document_sync_base WHERE document_id = ?`,
		// Its conflict records (RFC IC P3) are the binding's too.
		`DELETE FROM document_sync_conflicts WHERE document_id = ?`,
	} {
		if err := d.execTxn(ctx, txnID, stmt, docID); err != nil {
			return err
		}
	}
	return d.execTxn(ctx, txnID, `DELETE FROM document_sync_base_text WHERE sha NOT IN (SELECT text_sha FROM document_sync_base)`)
}

// bindingIdentity is the identity a binding made now records (Q11): the caller's
// subject as its access-control set names it, else the run's user.
func bindingIdentity(ctx context.Context) (tenant, subject, class, token, agent string) {
	id := tools.RunIdentity(ctx)
	tenant, subject = id.TenantID, id.UserID
	if eff := tools.CallerACL(ctx); eff != nil && eff.Subject.ID != "" {
		subject, class, token = eff.Subject.ID, eff.Subject.Class, eff.Subject.TokenDefID
		if eff.Subject.TenantID != "" {
			tenant = eff.Subject.TenantID
		}
	}
	return tenant, subject, class, token, tools.AgentName(ctx)
}

// heldBindingRefusal refuses a binding made by a run that acts as its user
// under a webhook author's rules too: a binding records one subject, so its
// later syncs would run without the author's rules.
func heldBindingRefusal(ctx context.Context, op string) *tools.Result {
	if len(tools.CallerACL(ctx).HeldTo()) == 0 {
		return nil
	}
	r := errPermission(op+": this run acts as its user, held to its webhook author's rules too, and a binding cannot record both",
		"Bind the document outside such a run, then sync it from here.")
	return &r
}

// syncActor is who a sync acts as outside a run (RFC IC 3.1, Q11; P4's
// triggers): the binding's tenant and subject, and no agent, so a credential
// resolves for that subject, user over tenant.
type syncActor struct {
	TenantID string
	Subject  string
}

func (b syncBinding) actor() syncActor {
	return syncActor{TenantID: b.TenantID, Subject: b.Subject}
}

// context is ctx acting as the actor: its run identity is the tenant and the
// subject, with no agent (an agent-scoped credential is not the subject's).
func (a syncActor) context(ctx context.Context) context.Context {
	return tools.WithRunIdentity(ctx, tools.RunIdentityValue{TenantID: a.TenantID, UserID: a.Subject})
}

// ResolveAs resolves a "$cred:<name>" credential for a sync's actor, to be sent
// to targetURL: the subject's own credential of that name if it holds one,
// else the tenant's (the engine's user-over-tenant precedence). As Resolve, a
// credential restricted by allowed_urls resolves only for a URL it covers.
func (p *PeerCredentials) ResolveAs(ctx context.Context, a syncActor, name, targetURL string) (string, error) {
	ref := "$cred:" + name
	if p == nil || p.engine == nil || !p.engine.CanResolve() {
		return "", fmt.Errorf("%q: this server cannot resolve stored credentials (no credential key is configured)", ref)
	}
	res, found, err := p.engine.ResolveFor(ctx, a.TenantID, "", a.Subject, name, targetURL)
	if err != nil {
		return "", fmt.Errorf("%q: %w", ref, err)
	}
	if !found {
		return "", fmt.Errorf("%q: neither subject %q nor tenant %q holds a credential of that name", ref, a.Subject, a.TenantID)
	}
	if p.register != nil {
		p.register(ctx, a.TenantID, res.Value)
	}
	return res.Value, nil
}

// recheckBindingSubject asks the binding subject's CURRENT rules for sync and
// write on the document (Q11), so a right revoked since binding stops the sync.
// With no access-control set in force (open mode, no resolver) nothing is asked,
// as on every other Document check. When the caller is the subject, its set was
// asked already by guardDocumentACL. Otherwise the subject's set is compiled
// again; a binding that cannot name its subject's class (a legacy `_remote`
// binding), or a resolver fault, refuses: it fails closed.
func (d *Document) recheckBindingSubject(ctx context.Context, key sqlmem.ScopeKey, op string, b syncBinding) *tools.Result {
	caller := tools.CallerACL(ctx)
	if caller == nil {
		return nil
	}
	if caller.Subject.ID == b.Subject && caller.Subject.TenantID == b.TenantID {
		return nil
	}
	unverifiable := func(why string) *tools.Result {
		r := errPermission(op+": binding_subject_unverifiable: this document's binding acts as "+strconv.Quote(b.Subject)+", whose rights "+why,
			"Bind the document again with op=set_remote, so the binding acts as you, or ask the binding's subject to sync it.")
		return &r
	}
	if d.SubjectACL == nil {
		return unverifiable("cannot be checked on this server")
	}
	if b.Subject == "" || b.SubjectClass == "" {
		return unverifiable("cannot be checked: the binding does not record the subject's token class")
	}
	eff, err := d.SubjectACL(ctx, authz.Subject{TenantID: b.TenantID, ID: b.Subject, TokenDefID: b.SubjectToken, Class: b.SubjectClass})
	if err != nil || eff == nil {
		return unverifiable("could not be read")
	}
	a := &docACL{d: d, eff: eff, key: key, pathSensitive: eff.HasInstanceRules("document", key.Scope)}
	for _, verb := range []string{"sync", "write"} {
		r, err := a.document(ctx, op, verb, b.DocumentID)
		if err != nil {
			fail := errFrom(op+": check the binding subject's rights: "+err.Error(), err)
			return &fail
		}
		if r != nil {
			refused := errPermission(op+": the binding's subject "+strconv.Quote(b.Subject)+" may no longer "+verb+" this document, so it is not synced",
				"Bind the document again with op=set_remote as someone who may, or remove the binding with op=unbind.")
			return &refused
		}
	}
	return nil
}

// syncGrantRefusal is the Document sync grant inside a run (RFC IC 3.8, ruling
// Q8): the agent's document_sync must cover the binding's direction ("both"
// needs pull and push), whatever the run may write. It is asked by set_remote, sync,
// diff_remote and unbind before the remote is reached and before anything is
// written. Off-run (an operator, an MCP or HTTP caller) nothing is asked here;
// the document's own sync and write checks still are.
func syncGrantRefusal(ctx context.Context, op, direction string) *tools.Result {
	if tools.IsOffRunPlane(ctx) || tools.PolicyOf(ctx).DocumentSync.AllowsDirection(direction) {
		return nil
	}
	r := errPermission(fmt.Sprintf("%s: this run's agent holds no document_sync grant for direction %q", op, direction),
		"An operator grants it with the agent's document_sync (pull, push, or both), or binds and syncs the document off-run.")
	return &r
}

// boundGrantRefusal is syncGrantRefusal for an op on an existing binding (sync,
// diff_remote), asked at the op before any kind's resolution: the direction is
// the one passed, else the binding's. Off-run it reads nothing. A document
// that is not bound, or not found, is left to the op to report.
//
// A folder binding (under_path, no document) is asked its own direction as
// well as the one passed: its sync makes a binding of the folder's direction
// for each document it meets, so a run may sync a folder only when it could
// have bound each of those documents itself.
func (d *Document) boundGrantRefusal(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput, op, direction string) *tools.Result {
	if tools.IsOffRunPlane(ctx) {
		return nil
	}
	if folder, isFolder, err := syncFolderTarget(in); isFolder {
		if err != nil {
			return nil
		}
		f, ok, err := d.folderRow(ctx, key, folder)
		if err != nil {
			r := errFrom(op+": "+err.Error(), err)
			return &r
		}
		if ok {
			if r := syncGrantRefusal(ctx, op, f.Direction); r != nil {
				return r
			}
		}
		if direction == "" {
			return nil
		}
		return syncGrantRefusal(ctx, op, direction)
	}
	if direction == "" {
		docID, err := d.docIDFromInput(ctx, key, in)
		if err != nil {
			return nil
		}
		b, ok, err := d.readBinding(ctx, key, mscope, docID)
		if err != nil {
			r := errFrom(op+": "+err.Error(), err)
			return &r
		}
		if !ok {
			return nil
		}
		direction = b.Direction
	}
	return syncGrantRefusal(ctx, op, direction)
}

// recordSync stores how a sync went on the binding, turning a legacy binding
// into a row. A failure to record is logged by the caller's answer staying as
// it was: the sync itself stands.
func (d *Document) recordSync(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, b syncBinding, ok bool) error {
	return d.recordSyncResult(ctx, key, mscope, b, syncRecord{OK: ok})
}

// syncRecord is how a sync went: whether it worked, and, from a sync that knows
// more than that (a git binding, RFC IC P2), the state it left and what both
// sides were at. An empty State is in_sync when it worked, error when not; an
// empty revision or hash keeps the one recorded.
type syncRecord struct {
	OK             bool
	State          string
	RemoteRevision string
	LocalHash      string
}

// recordSyncResult stores r on the binding, turning a legacy binding into a row.
func (d *Document) recordSyncResult(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, b syncBinding, r syncRecord) error {
	ok := r.OK
	now := time.Now().UnixNano()
	b.LastSyncAt = &now
	b.UpdatedAt = now
	if b.CreatedAt == 0 {
		b.CreatedAt = now
	}
	// A legacy binding whose document records no writer acts, from its first
	// row on, as whoever synced it: that caller's rights were just asked.
	if b.Legacy && b.Subject == "" && heldBindingRefusal(ctx, "sync") == nil {
		b.TenantID, b.Subject, b.SubjectClass, b.SubjectToken, b.Agent = bindingIdentity(ctx)
	}
	if ok {
		b.LastOutcome, b.State = syncOutcomeOK, syncStateInSync
	} else {
		b.LastOutcome, b.State = syncOutcomeFailed, syncStateError
	}
	if r.State != "" {
		b.State = r.State
	}
	if r.RemoteRevision != "" {
		b.RemoteRevision = r.RemoteRevision
	}
	if r.LocalHash != "" {
		b.LocalHash = r.LocalHash
	}
	if err := d.saveBinding(ctx, key, b); err != nil {
		return err
	}
	if b.Legacy {
		return d.clearLegacyRemote(ctx, key, mscope, b.DocumentID)
	}
	return nil
}

// ---- ops: get_binding, list_bindings, unbind ----

func (d *Document) getBinding(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput) (tools.Result, error) {
	if folder, isFolder, err := syncFolderTarget(in); isFolder {
		if err != nil {
			return errValidation("get_binding: under_path: "+err.Error(), ""), nil
		}
		return d.getFolderBinding(ctx, key, folder)
	}
	docID, err := d.docIDFromInput(ctx, key, in)
	if err != nil {
		return errNotFound("get_binding: "+err.Error(), "Pass the document's id or path; find it with op=query_documents."), nil
	}
	b, ok, err := d.readBinding(ctx, key, mscope, docID)
	if err != nil {
		return errFrom("get_binding: "+err.Error(), err), nil
	}
	if !ok {
		return okJSON(map[string]any{"document_id": docID, "bound": false})
	}
	v := b.view()
	v["bound"] = true
	return okJSON(v)
}

func (d *Document) listBindings(ctx context.Context, key sqlmem.ScopeKey, in docInput) (tools.Result, error) {
	limit := bindingListDefault
	if in.Limit > 0 {
		limit = min(in.Limit, bindingListMax)
	}
	var under string
	if in.UnderPath != "" {
		p, err := normalizePath(in.UnderPath)
		if err != nil {
			return errValidation("list_bindings: under_path: "+err.Error(), ""), nil
		}
		under = p
	}
	res, err := d.query(ctx, key, `SELECT `+syncBindingColsImages+` FROM document_sync_bindings b
		WHERE document_id IN (SELECT id FROM documents WHERE documents.deleted_at IS NULL) ORDER BY document_id`)
	if err != nil {
		return errFrom("list_bindings: "+err.Error(), err), nil
	}
	rows := make([]syncBinding, 0, len(res.Rows))
	ids := make([]string, 0, len(res.Rows))
	for _, r := range res.Rows {
		b := scanSyncBinding(r)
		rows = append(rows, b)
		ids = append(ids, b.DocumentID)
	}
	var names map[string][]string
	if under != "" && len(ids) > 0 {
		if names, err = d.namesOfDocuments(ctx, key, ids); err != nil {
			return errFrom("list_bindings: "+err.Error(), err), nil
		}
	}
	out := []any{} // grown by append: limit is the caller's, the rows the scope's
	truncated := false
	for _, b := range rows {
		if under != "" && !namedUnder(names[b.DocumentID], under) {
			continue
		}
		if len(out) == limit {
			truncated = true
			break
		}
		out = append(out, b.view())
	}
	// Folder bindings (RFC IC Q7), each at the folder it names.
	folders, foldersCut, err := d.listedFolders(ctx, key, under, limit)
	if err != nil {
		return errFrom("list_bindings: "+err.Error(), err), nil
	}
	return okJSON(map[string]any{"bindings": out, "folders": folders, "truncated": truncated || foldersCut})
}

// namedUnder reports whether any of a document's names is at or under prefix.
func namedUnder(names []string, prefix string) bool {
	if prefix == "/" {
		return len(names) > 0
	}
	for _, n := range names {
		if n == prefix || strings.HasPrefix(n, strings.TrimRight(prefix, "/")+"/") {
			return true
		}
	}
	return false
}

// unbind ends a document's binding: its row, its base, and a legacy `_remote`
// field. It never reaches the remote.
func (d *Document) unbind(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput) (tools.Result, error) {
	if folder, isFolder, err := syncFolderTarget(in); isFolder {
		if err != nil {
			return errValidation("unbind: under_path: "+err.Error(), ""), nil
		}
		return d.unbindFolder(ctx, key, folder)
	}
	docID, err := d.docIDFromInput(ctx, key, in)
	if err != nil {
		return errNotFound("unbind: "+err.Error(), "Pass the document's id or path; find it with op=query_documents."), nil
	}
	b, ok, err := d.readBinding(ctx, key, mscope, docID)
	if err != nil {
		return errFrom("unbind: "+err.Error(), err), nil
	}
	if !ok {
		return okJSON(map[string]any{"document_id": docID, "unbound": false})
	}
	// A run ends only a binding of a direction it could have made.
	if r := syncGrantRefusal(ctx, "unbind", b.Direction); r != nil {
		return *r, nil
	}
	if err := d.withSqlTxn(ctx, key, func(txnID string) error { return d.dropBindingTxn(ctx, txnID, docID) }); err != nil {
		return errFrom("unbind: "+err.Error(), err), nil
	}
	if err := d.clearLegacyRemote(ctx, key, mscope, docID); err != nil {
		return errFrom("unbind: the binding row is gone but the root's _remote field could not be removed: "+err.Error(), err), nil
	}
	return okJSON(map[string]any{"document_id": docID, "unbound": true, "source": b.Source, "remote_ref": b.RemoteRef})
}
