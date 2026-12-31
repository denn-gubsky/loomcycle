package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/docremote"
	"github.com/denn-gubsky/loomcycle/internal/docremote/gdocs"
	"github.com/denn-gubsky/loomcycle/internal/docremote/skybits"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// document_sync.go implements RFC CE document federation: bind a local document
// to a peer loomcycle (set_remote), then reconcile keyed chunks between them
// (sync). direction=pull (default) copies the peer document's keyed chunks into
// the local one; direction=push writes the LOCAL keyed chunks up to the peer.
//
// Reconciliation keys on natural_key and, per keyed chunk, carries its body +
// tags (content), its parent + sibling position (hierarchy — the parent is
// resolved by the parent's natural_key, so a keyed chunk lands under its keyed
// parent; a chunk whose parent is unkeyed re-homes to the root), and the manual
// cross-reference edges among keyed chunks (additive; auto [[name]] edges are
// regenerated from bodies on each side, so they are not synced). A chunk without
// a natural_key is EXCLUDED and counted (never reconcilable across instances).
// A diverged chunk is updated via update_chunk on the LOSING side, so the
// overwritten body is preserved in chunk_revisions (retire-not-delete via
// history) — the local document for pull, the peer for push.

const remoteDocumentTimeout = 30 * time.Second

// newRemoteDocumentClient builds a peer-document client from a source def,
// reusing the RFC CD Part B remote plumbing: the host floor for a def not
// authored by the operator (requireDialablePeerHost), an SSRF-guarded client
// whose private-host allowlist depends on who authored the def
// (remotePeerPrivateHosts), and the credential resolver (peerKeyResolver: a
// "$cred:" reference in the tenant the source was read in, else the
// credential-env allowlist gate).
func newRemoteDocumentClient(cfg *config.Config, creds *PeerCredentials, ds config.DocumentSource, prov lookup.Provenance) (*docremote.Client, error) {
	if err := requireDialablePeerHost(cfg, ds.Config.BaseURL, prov.Origin); err != nil {
		return nil, err
	}
	client := netguard.NewGuardedClient(remoteDocumentTimeout, remotePeerPrivateHosts(cfg, ds.Config.BaseURL, prov.Origin))
	return docremote.New(docremote.Options{
		BaseURL:          ds.Config.BaseURL,
		APIVersion:       ds.Config.APIVersion,
		DefaultAPIKeyEnv: ds.Config.APIKeyEnv,
		TenancyKind:      ds.TenancyStrategy.Kind,
		EnvPattern:       ds.TenancyStrategy.EnvPattern,
		KeyResolver:      peerKeyResolver(creds, prov.TenantID, ds.Config.BaseURL),
		HTTPClient:       client,
	})
}

// ---- set_remote: bind a local document to a peer source ----

func (d *Document) setRemote(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput) (tools.Result, error) {
	if r := d.schemeDocumentPeerRefusal(ctx, key, "set_remote", in); r != nil {
		return *r, nil
	}
	if in.Source == "" {
		return errValidation("set_remote: missing required field: source (a document_sources name)", ""), nil
	}
	// Resolve against BOTH static document_sources: yaml AND the tenant-scoped
	// DocumentSourceDef substrate (dynamic, runtime-authored).
	tenantID := tools.RunIdentity(ctx).TenantID
	ds, _, ok := lookup.DocumentSource(ctx, d.Store, d.Cfg, tenantID, in.Source)
	if !ok {
		return errNotFound(fmt.Sprintf("set_remote: unknown document source %q (declare it under document_sources: or author a DocumentSourceDef)", in.Source), ""), nil
	}
	if in.RemoteRef == "" {
		return errValidation("set_remote: missing required field: remote_ref (the remote document's path or id)", ""), nil
	}
	direction := in.Direction
	if direction == "" {
		direction = syncDirectionPull
	}
	if direction != syncDirectionPull && direction != syncDirectionPush && direction != syncDirectionBoth {
		return errValidation(fmt.Sprintf("set_remote: direction must be \"pull\" (default), \"push\" or \"both\", got %q", direction), ""), nil
	}
	rule := in.ConflictRule
	if rule == "" {
		rule = syncConflictLocal
	}
	if rule != syncConflictLocal && rule != syncConflictRemote && rule != syncConflictHold {
		return errValidation(fmt.Sprintf("set_remote: conflict_rule must be \"local\" (default), \"remote\" or \"hold\", got %q", rule), ""), nil
	}
	// images (RFC IC Amendment 1) is a git binding's: a peer, Skybits or Google
	// Docs copy is not a file a sync renders.
	images, ierr := normalizeSyncImages(in.Images)
	if ierr != nil {
		return errValidation("set_remote: "+ierr.Error(), ""), nil
	}
	if in.Images != "" && ds.Kind != config.DocumentSourceKindGit {
		return errValidation("set_remote: images is a git binding's setting; a peer, Skybits or Google Docs binding takes none",
			"Leave images out, or bind the document to a git source."), nil
	}
	// The run's sync grant (Q8), before a document or a folder is bound.
	if r := syncGrantRefusal(ctx, "set_remote", direction); r != nil {
		return *r, nil
	}
	// A folder (under_path, no document) is bound to a repository directory
	// (RFC IC Q7, document_sync_git_folder.go).
	if folder, isFolder, ferr := syncFolderTarget(in); isFolder {
		if ferr != nil {
			return errValidation("set_remote: under_path: "+ferr.Error(), ""), nil
		}
		return d.setRemoteFolder(ctx, key, folder, in, ds, direction, rule, images)
	}
	// A git binding names a file on a branch of the source's repository; the
	// reference is checked now, the remote is not reached.
	if ds.Kind == config.DocumentSourceKindGit {
		if _, gerr := parseGitSyncRef(in.RemoteRef, ds.Config.BaseURL, false); gerr != nil {
			return errValidation("set_remote: "+gerr.Error(), "Pass remote_ref as <branch>:<path>, e.g. main:docs/guide.md."), nil
		}
	}
	// A Skybits binding names an existing doc by its id or URL (RFC IC 3.6).
	if ds.Kind == config.DocumentSourceKindSkybits {
		if _, serr := skybits.DocID(in.RemoteRef); serr != nil {
			return errValidation("set_remote: "+serr.Error(), "Pass remote_ref as the Skybits doc's id or its https://<host>/documents/<id> URL."), nil
		}
	}
	// A Google Docs binding names an existing doc by its id or URL (RFC IC P5).
	if ds.Kind == config.DocumentSourceKindGoogleDocs {
		if _, gerr := gdocs.DocID(in.RemoteRef); gerr != nil {
			return errValidation("set_remote: "+gerr.Error(), "Pass remote_ref as the Google Doc's id or its https://docs.google.com/document/d/<id> URL."), nil
		}
	}
	docID, err := d.docIDFromInput(ctx, key, in)
	if err != nil {
		return errNotFound("set_remote: "+err.Error(), "Pass the local document's id or path; find it with op=query_documents."), nil
	}
	if _, err := d.documentRootChunk(ctx, key, docID); err != nil {
		return errNotFound("set_remote: "+err.Error(), "Pass the local document's id or path; find it with op=query_documents."), nil
	}
	// Binding again replaces the binding, which ends the old one: a run must
	// hold the old direction too, as unbind asks.
	old, bound, err := d.readBinding(ctx, key, mscope, docID)
	if err != nil {
		return errFrom("set_remote: "+err.Error(), err), nil
	}
	if bound && !tools.IsOffRunPlane(ctx) {
		if r := syncGrantRefusal(ctx, "set_remote", old.Direction); r != nil {
			return *r, nil
		}
	}
	kind := ds.Kind
	if kind == "" {
		kind = config.DocumentSourceKindLoomcycle
	}
	if r := heldBindingRefusal(ctx, "set_remote"); r != nil {
		return *r, nil
	}
	images = keptImages(in, images, old, bound)
	now := time.Now().UnixNano()
	b := syncBinding{DocumentID: docID, Source: in.Source, RemoteRef: in.RemoteRef, Kind: kind, Direction: direction,
		ConflictRule: rule, Auto: in.Auto != nil && *in.Auto, Images: images, State: syncStateNeverSynced, CreatedAt: now, UpdatedAt: now}
	b.TenantID, b.Subject, b.SubjectClass, b.SubjectToken, b.Agent = bindingIdentity(ctx)
	if bound && imagesSwitched(old, b) && d.documentHasImage(ctx, key, docID) {
		b.State = syncStateLocalAhead
	}
	if err := d.saveBinding(ctx, key, b); err != nil {
		return errFrom("set_remote: "+err.Error(), err), nil
	}
	// A binding made before RFC IC lives in the root's _remote field; the row
	// replaces it, so the field cannot bring an old binding back.
	if err := d.clearLegacyRemote(ctx, key, mscope, docID); err != nil {
		return errFrom("set_remote: "+err.Error(), err), nil
	}
	return okJSON(map[string]any{"document_id": docID, "source": in.Source, "remote_ref": in.RemoteRef, "bound": true})
}

// ---- sync: reconcile keyed chunks between the local document and its peer ----

func (d *Document) syncDocument(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput) (tools.Result, error) {
	direction := in.Direction
	if direction != "" && direction != syncDirectionPull && direction != syncDirectionPush && direction != syncDirectionBoth {
		return errValidation(fmt.Sprintf("sync: direction must be \"pull\" (default), \"push\" or \"both\" (git), got %q", direction), ""), nil
	}
	if r := d.schemeDocumentPeerRefusal(ctx, key, "sync", in); r != nil {
		return *r, nil
	}
	// The run's sync grant (Q8), at the op, whatever kind the binding is and
	// for a folder too: it covers the direction this sync runs in, the one
	// passed, else the binding's.
	if r := d.boundGrantRefusal(ctx, key, mscope, in, "sync", direction); r != nil {
		return *r, nil
	}
	// A git binding or a folder binding (RFC IC P2, document_sync_git_ops.go).
	if res, handled := d.syncOrDiffGit(ctx, key, mscope, "sync", in, false); handled {
		return res, nil
	}
	// A Skybits binding (RFC IC P5, document_sync_skybits.go).
	if res, handled := d.syncOrDiffSkybits(ctx, key, mscope, "sync", in, false); handled {
		return res, nil
	}
	// A Google Docs binding (RFC IC P5, document_sync_gdocs.go).
	if res, handled := d.syncOrDiffGDocs(ctx, key, mscope, "sync", in, false); handled {
		return res, nil
	}
	// Who the sync acts as is asked before the remote is reached (Q11).
	check := func(sb syncBinding) *tools.Result { return d.recheckBindingSubject(ctx, key, "sync", sb) }
	b, errRes := d.resolveRemoteBinding(ctx, key, mscope, in, "sync", check)
	if errRes != nil {
		return *errRes, nil
	}
	defer b.client.Close()
	// A sync without a direction takes the binding's: a peer binding behaves as
	// before until its direction is changed (RFC IC 4).
	if direction == "" {
		direction = b.binding.Direction
	}
	var res tools.Result
	var err error
	switch direction {
	case syncDirectionPush:
		res, err = d.syncPush(ctx, key, mscope, b)
	case syncDirectionBoth:
		// RFC IC P3 builds both directions for git: a peer reconciles keyed
		// chunks with no base, so it cannot tell which side changed a chunk.
		return errBusiness("sync: a peer loomcycle binding syncs one direction per call; both is built for git sources (RFC IC P3)",
			"Pass direction pull or push, or bind again with op=set_remote direction pull or push."), nil
	default:
		res, err = d.syncPull(ctx, key, mscope, b)
	}
	// The sync stands whether or not its record is written. The error is not
	// logged: a store error can quote the statement's bound values, and the
	// binding's row is caller-supplied text.
	if rerr := d.recordSync(ctx, key, mscope, b.binding, err == nil && !res.IsError); rerr != nil {
		slog.WarnContext(ctx, "document sync: the sync ran but its binding could not record it", "document_id", b.localDocID)
	}
	return res, err
}

// remoteBinding is the resolved connection to a bound peer document, shared by
// sync and diff_remote: an authed client, the source/ref, and the local + remote
// document ids (the remote root distinguishes structural chunks from content).
type remoteBinding struct {
	// binding is the document's binding (RFC IC 3.2): its row, or a legacy
	// _remote field read as one.
	binding     syncBinding
	client      *docremote.Client
	source, ref string
	localDocID  string
	remoteDocID string
	remoteRoot  string
	scope       string
	// trusted: the source is declared trust: asserted, so a pull keeps the
	// peer's asserted statements asserted rather than filing them for review.
	trusted bool
}

// resolveRemoteBinding runs the prologue both sync and diff_remote need: resolve
// the local document, read its _remote binding, build the peer client, and fetch
// the peer document id. On any user-facing error it returns a non-nil *Result to
// return verbatim (op names the caller so the message reads right).
//
// On success the caller must Close the binding's client.
//
// check, when set, is asked of the binding before the remote is reached; a
// non-nil answer is returned as the refusal.
func (d *Document) resolveRemoteBinding(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput, op string, check func(syncBinding) *tools.Result) (*remoteBinding, *tools.Result) {
	fail := func(kind func(msg, next string) tools.Result, msg, next string) (*remoteBinding, *tools.Result) {
		r := kind(op+": "+msg, next)
		return nil, &r
	}
	failFrom := func(msg string, err error) (*remoteBinding, *tools.Result) {
		r := errFrom(op+": "+msg, err)
		return nil, &r
	}
	localDocID, err := d.docIDFromInput(ctx, key, in)
	if err != nil {
		return fail(errNotFound, err.Error(), "Pass the local document's id or path; find it with op=query_documents.")
	}
	binding, bound, err := d.readBinding(ctx, key, mscope, localDocID)
	if err != nil {
		return fail(errNotFound, err.Error(), "Pass the local document's id or path; find it with op=query_documents.")
	}
	if !bound {
		return fail(errBusiness, "this document is not bound to a remote (call set_remote first)", "")
	}
	source, ref := binding.Source, binding.RemoteRef
	if binding.Kind != "" && binding.Kind != docremote.KindLoomcycle {
		return fail(errBusiness, fmt.Sprintf("this document is bound to a %s source, which is not built yet (RFC IC)", binding.Kind), "")
	}
	if check != nil {
		if r := check(binding); r != nil {
			return nil, r
		}
	}
	// Resolve against BOTH static document_sources: yaml AND the tenant-scoped
	// DocumentSourceDef substrate (dynamic, runtime-authored).
	tenantID := tools.RunIdentity(ctx).TenantID
	ds, prov, ok := lookup.DocumentSource(ctx, d.Store, d.Cfg, tenantID, source)
	if !ok {
		return fail(errBusiness, fmt.Sprintf("unknown document source %q (was it removed from document_sources: / retired?)", source), "Rebind the document to a declared source with op=set_remote, or ask an operator to restore the source.")
	}
	client, err := newRemoteDocumentClient(d.Cfg, d.PeerCredentials, ds, prov)
	if err != nil {
		return fail(errBusiness, err.Error(), "The document source is misconfigured; ask an operator to fix it.")
	}
	scope := in.Scope
	if scope == "" {
		scope = "user"
	}
	// The peer behind the Remote interface (RFC IC 3.1) sends the get_document
	// the bridge always sent.
	remoteDoc, err := client.Resolve(ctx, docremote.Locator{Ref: ref, Scope: scope})
	if err != nil {
		client.Close()
		return failFrom("fetch remote document: "+err.Error(), err)
	}
	if remoteDoc.DocumentID == "" {
		client.Close()
		return fail(errNotFound, "remote document not found at "+ref, "Rebind with op=set_remote, passing the peer document's path or id as remote_ref.")
	}
	return &remoteBinding{
		binding: binding,
		client:  client, source: source, ref: ref, localDocID: localDocID,
		remoteDocID: remoteDoc.DocumentID, remoteRoot: remoteDoc.RootChunkID, scope: scope,
		trusted: ds.Trust == config.DocumentSourceTrustAsserted,
	}, nil
}

// ---- side snapshots: one document's reconcilable keyed structure ----

// syncChunk is one keyed chunk's full reconcilable state on one side. `id` is
// side-local (a local UUID or a peer id); `parentNK` is the parent's natural_key
// ("" when the parent is the root or an unkeyed chunk — the reconcile re-homes
// such a chunk to the root).
type syncChunk struct {
	id       string
	nk       string
	title    string
	ctype    string
	status   string
	body     string
	parentNK string
	position int
	revision int
	tags     []string // sorted
	// validAt / invalidAt are the chunk's OWN interval (chunks.valid_at /
	// invalid_at), carried like the other metadata. The *Known flags say whether
	// the side reported the key at all: a peer at this version always names both
	// (null when unset), one that predates them names neither — and "unknown" is
	// neither compared nor written, so such a peer never clears a local date.
	validAt, invalidAt           *int64
	validAtKnown, invalidAtKnown bool
	// withheld is true when this keyed chunk is a REFUTED fact (confidence below
	// the withhold floor). It stays in the snapshot for EXISTENCE (so the
	// reconcile never spuriously "creates" a chunk that already exists and would
	// churn its revision every run), but a withheld SOURCE chunk is not
	// propagated — the reconcile skips it, mirroring list_facts' withhold floor.
	withheld bool
}

// edgeKey identifies a manual statement portably: both endpoints by
// natural_key, plus the rest of a statement's unique key — its valid_at (0 when
// undated) and its discriminating qualifier — so two dated statements of one
// triple are two keys, as they are two rows. Auto [[name]]-link edges are
// excluded — each side regenerates them from chunk bodies, so syncing them would
// duplicate.
type edgeKey struct {
	fromNK, toNK, kind string
	validAt            int64
	disc               string
}

// relation is the key of the triple alone. A rejection is a tombstone for the
// relation at any valid_at, so it is looked up by this.
func (k edgeKey) relation() edgeKey {
	return edgeKey{fromNK: k.fromNK, toNK: k.toNK, kind: k.kind}
}

// syncEdge is one live asserted statement as a sync carries it. valid_at is in
// its key; the rest of its envelope is here. Its evidence names each cited chunk
// by natural_key, the only name that means the same thing on both sides.
type syncEdge struct {
	id         string // side-local
	method     string // "" from a peer that predates statements
	status     string // the peer's, on a remote snapshot; "" from a peer that predates statements
	confidence *float64
	validAt    *int64
	invalidAt  *int64
	attributes map[string]any
	evidence   []syncEvidence
	// ruled: an operator ruled on it on this side (operator_ruled_at). Read on
	// the local side only; a peer's rulings are the peer's.
	ruled bool
}

// syncEvidence is one evidence row. chunkNK is "" for a row the other side can
// never check: an unkeyed chunk, a chat turn, another scope.
type syncEvidence struct {
	chunkNK string
	quote   string
	part    string // "" for the body, edgeEvidencePartTitle for the chunk's title
}

// hasEvidence reports whether the statement already records this citation.
func (e syncEdge) hasEvidence(ev syncEvidence) bool {
	for _, have := range e.evidence {
		if have.chunkNK != "" && have.chunkNK == ev.chunkNK && have.quote == ev.quote && have.part == ev.part {
			return true
		}
	}
	return false
}

// sideSnapshot is one document's keyed chunks + manual statements + a count of
// the unkeyed (non-root) chunks that cannot be reconciled. rejected (local side
// only) holds the relations (edgeKey.relation) an operator rejected here: a pull
// never re-creates one.
type sideSnapshot struct {
	chunks   map[string]syncChunk
	edges    map[edgeKey]syncEdge
	rejected map[edgeKey]bool
	unkeyed  int
}

// loadLocalSnapshot reads the local document's keyed structure.
func (d *Document) loadLocalSnapshot(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, docID string) (*sideSnapshot, error) {
	keyed, err := d.localKeyedChunks(ctx, key, docID)
	if err != nil {
		return nil, err
	}
	idToNK := make(map[string]string, len(keyed))
	for _, kc := range keyed {
		idToNK[kc.ID] = kc.NaturalKey
	}
	snap := &sideSnapshot{chunks: make(map[string]syncChunk, len(keyed)), edges: map[edgeKey]syncEdge{}, rejected: map[edgeKey]bool{}}
	for _, kc := range keyed {
		row, ok, rerr := d.getChunkRow(ctx, key, kc.ID)
		if rerr != nil {
			return nil, rerr
		}
		if !ok {
			continue
		}
		cb, berr := d.readBody(ctx, mscope, key, kc.ID)
		if berr != nil {
			return nil, berr
		}
		tags, terr := d.listChunkTags(ctx, key, kc.ID)
		if terr != nil {
			return nil, terr
		}
		sort.Strings(tags)
		snap.chunks[kc.NaturalKey] = syncChunk{
			id: kc.ID, nk: kc.NaturalKey, title: kc.Title, ctype: kc.Type, status: kc.Status,
			body: cb.Body, parentNK: idToNK[row.ParentID], position: row.Position, revision: row.Revision, tags: tags,
			withheld: kc.Withheld, validAt: row.ValidAt, invalidAt: row.InvalidAt,
			validAtKnown: true, invalidAtKnown: true,
		}
	}
	// Live statements are what this side carries; rejected ones (at any valid_at)
	// are read too, as the relations a pull must not bring back.
	rows, err := d.query(ctx, key, `SELECT `+statementCols+` FROM chunk_edges e
		WHERE (e.from_id IN (SELECT id FROM chunks WHERE chunks.deleted_at IS NULL AND document_id = ?) OR e.to_id IN (SELECT id FROM chunks WHERE chunks.deleted_at IS NULL AND document_id = ?))
		  AND (e.status = '`+edgeStatusRejected+`' OR (e.status = '`+edgeStatusAsserted+`' AND `+edgeLiveClause+`))`, docID, docID)
	if err != nil {
		return nil, err
	}
	live := map[edgeKey]statementRow{}
	for _, r := range rows.Rows {
		st := scanStatement(r)
		if st.Auto || isReservedEdgeKind(st.Kind) {
			continue // auto [[name]] edge or a runtime kind — re-derived, not synced
		}
		fromNK, ok1 := idToNK[st.FromID]
		toNK, ok2 := idToNK[st.ToID]
		if !ok1 || !ok2 {
			continue
		}
		ek := edgeKey{fromNK: fromNK, toNK: toNK, kind: st.Kind, validAt: instantOrZero(st.ValidAt), disc: st.Discriminator}
		if st.Status == edgeStatusRejected {
			snap.rejected[ek.relation()] = true
		} else {
			live[ek] = st
		}
	}
	if err := d.loadLocalEdges(ctx, key, idToNK, live, snap); err != nil {
		return nil, err
	}
	total, err := d.documentChunkCount(ctx, key, docID)
	if err != nil {
		return nil, err
	}
	snap.unkeyed = total - 1 - len(keyed)
	if snap.unkeyed < 0 {
		snap.unkeyed = 0
	}
	return snap, nil
}

// localEdgeBatch bounds the ids bound into one evidence or natural-key lookup,
// well under SQLite's variable limit.
const localEdgeBatch = 500

// loadLocalEdges fills snap.edges from the live statements, with the evidence
// the caller may read — a row citing a document it cannot read is withheld here
// as on every other reader, so a push never sends it to the peer.
func (d *Document) loadLocalEdges(ctx context.Context, key sqlmem.ScopeKey, idToNK map[string]string, live map[edgeKey]statementRow, snap *sideSnapshot) error {
	ids := make([]string, 0, len(live))
	for _, st := range live {
		ids = append(ids, st.ID)
	}
	ev := map[string][]edgeEvidenceRow{}
	for start := 0; start < len(ids); start += localEdgeBatch {
		batch, _, err := d.readableEvidenceFor(ctx, key, ids[start:min(start+localEdgeBatch, len(ids))], 0)
		if err != nil {
			return err
		}
		for id, rows := range batch {
			ev[id] = rows
		}
	}
	var outside []string
	for _, rows := range ev {
		for _, r := range rows {
			if _, ok := idToNK[r.ChunkID]; r.ChunkID != "" && !ok {
				outside = append(outside, r.ChunkID)
			}
		}
	}
	nkOf, err := d.naturalKeysOf(ctx, key, outside)
	if err != nil {
		return err
	}
	for id, nk := range idToNK {
		nkOf[id] = nk
	}
	for ek, st := range live {
		e := syncEdge{id: st.ID, method: st.Method, ruled: st.OperatorRuledAt != nil, confidence: st.Confidence, validAt: st.ValidAt, invalidAt: st.InvalidAt, attributes: st.Attributes}
		for _, r := range ev[st.ID] {
			e.evidence = append(e.evidence, syncEvidence{chunkNK: nkOf[r.ChunkID], quote: r.Quote, part: r.Part})
		}
		snap.edges[ek] = e
	}
	return nil
}

// naturalKeysOf maps chunk ids to their natural keys; an unkeyed chunk is absent.
func (d *Document) naturalKeysOf(ctx context.Context, key sqlmem.ScopeKey, chunkIDs []string) (map[string]string, error) {
	out := map[string]string{}
	for start := 0; start < len(chunkIDs); start += localEdgeBatch {
		batch := chunkIDs[start:min(start+localEdgeBatch, len(chunkIDs))]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		res, err := d.query(ctx, key, `SELECT chunk_id, natural_key FROM chunk_memory_meta
			WHERE chunk_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")+`) AND natural_key IS NOT NULL AND natural_key <> ''`, args...)
		if err != nil {
			return nil, err
		}
		for _, r := range res.Rows {
			out[asStr(r[0])] = asStr(r[1])
		}
	}
	return out, nil
}

// loadRemoteSnapshot reads the peer document's keyed structure over the client.
func (d *Document) loadRemoteSnapshot(ctx context.Context, client *docremote.Client, docID, rootID, scope string) (*sideSnapshot, error) {
	// include_refuted:true so the snapshot carries EVERY keyed chunk for
	// existence — a refuted remote chunk that matches a local key must be seen as
	// "exists" (else the reconcile churns it). Refuted chunks are skipped as a
	// propagation SOURCE by applyReconcile, keyed on the per-fact `withheld` flag.
	rawFacts, err := client.Do(ctx, map[string]any{"op": "list_facts", "document_id": docID, "scope": scope, "include_refuted": true, "limit": 10000})
	if err != nil {
		return nil, fmt.Errorf("list remote facts: %w", err)
	}
	facts, err := decodeRemoteFacts(rawFacts)
	if err != nil {
		return nil, fmt.Errorf("decode remote facts: %w", err)
	}
	idToNK := map[string]string{}
	for _, f := range facts {
		if f.Entity.NaturalKey != "" {
			idToNK[f.ID] = f.Entity.NaturalKey
		}
	}
	snap := &sideSnapshot{chunks: make(map[string]syncChunk, len(facts)), edges: map[edgeKey]syncEdge{}}
	for _, f := range facts {
		nk := f.Entity.NaturalKey
		if nk == "" {
			continue
		}
		rawChunk, cerr := client.Do(ctx, map[string]any{"op": "get_chunk", "id": f.ID, "scope": scope})
		if cerr != nil {
			return nil, fmt.Errorf("fetch remote chunk %s: %w", f.ID, cerr)
		}
		var rc struct {
			Body      string   `json:"body"`
			ParentID  string   `json:"parent_id"`
			Position  int      `json:"position"`
			Revision  int      `json:"revision"`
			Tags      []string `json:"tags"`
			ValidAt   *int64   `json:"valid_at"`
			InvalidAt *int64   `json:"invalid_at"`
		}
		_ = json.Unmarshal(rawChunk, &rc)
		var keys map[string]json.RawMessage
		_ = json.Unmarshal(rawChunk, &keys)
		_, validAtKnown := keys["valid_at"]
		_, invalidAtKnown := keys["invalid_at"]
		sort.Strings(rc.Tags)
		snap.chunks[nk] = syncChunk{
			id: f.ID, nk: nk, title: f.Title, ctype: f.Type, status: f.Status,
			body: rc.Body, parentNK: idToNK[rc.ParentID], position: rc.Position, revision: rc.Revision, tags: rc.Tags,
			withheld: f.Entity.Withheld, validAt: rc.ValidAt, invalidAt: rc.InvalidAt,
			validAtKnown: validAtKnown, invalidAtKnown: invalidAtKnown,
		}
	}
	// Paged (get_edges returns at most a page since statements), and asserted
	// statements only: a proposal is one store's review state, not a link.
	// Reserved kinds are the runtime's own and are re-derived on each side.
	var remoteEdges []remoteEdge
	for after := ""; ; {
		req := map[string]any{"op": "get_edges", "document_id": docID, "scope": scope,
			"include_proposed": false, "limit": edgeGetEdgesMax}
		if after != "" {
			req["after"] = after
		}
		rawEdges, err := client.Do(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("list remote edges: %w", err)
		}
		var ge struct {
			Edges      []remoteEdge `json:"edges"`
			NextCursor string       `json:"next_cursor"`
		}
		_ = json.Unmarshal(rawEdges, &ge)
		remoteEdges = append(remoteEdges, ge.Edges...)
		if ge.NextCursor == "" || ge.NextCursor == after {
			break
		}
		after = ge.NextCursor
	}
	// An evidence chunk outside this document is named by asking the peer for it,
	// once per chunk. One the peer will not show reads as unkeyed: dropping a
	// citation is the safe side of not knowing what it cites.
	outsideNK := map[string]string{}
	nkOf := func(chunkID string) string {
		if nk, ok := idToNK[chunkID]; ok {
			return nk
		}
		if nk, ok := outsideNK[chunkID]; ok {
			return nk
		}
		var gc struct {
			Entity struct {
				NaturalKey string `json:"natural_key"`
			} `json:"entity"`
		}
		if raw, err := client.Do(ctx, map[string]any{"op": "get_chunk", "id": chunkID, "scope": scope}); err == nil {
			_ = json.Unmarshal(raw, &gc)
		}
		outsideNK[chunkID] = gc.Entity.NaturalKey
		return gc.Entity.NaturalKey
	}
	for _, e := range remoteEdges {
		if e.Auto || isReservedEdgeKind(e.Kind) || (e.Status != "" && e.Status != edgeStatusAsserted) {
			continue
		}
		fromNK, ok1 := idToNK[e.FromID]
		toNK, ok2 := idToNK[e.ToID]
		if !ok1 || !ok2 {
			continue
		}
		evidence := e.Evidence
		if e.EvidenceCount > len(evidence) && e.ID != "" {
			// get_edges previews a few rows per statement; get_edge has them all.
			raw, err := client.Do(ctx, map[string]any{"op": "get_edge", "id": e.ID, "scope": scope})
			if err != nil {
				return nil, fmt.Errorf("fetch remote statement %s: %w", e.ID, err)
			}
			var one struct {
				Statement struct {
					Evidence []edgeEvidenceRow `json:"evidence"`
				} `json:"statement"`
			}
			_ = json.Unmarshal(raw, &one)
			evidence = one.Statement.Evidence
		}
		se := syncEdge{id: e.ID, method: e.Method, status: e.Status, confidence: e.Confidence, validAt: e.ValidAt, invalidAt: e.InvalidAt, attributes: e.Attributes}
		for _, r := range evidence {
			ev := syncEvidence{quote: r.Quote, part: r.Part}
			if r.ChunkID != "" {
				ev.chunkNK = nkOf(r.ChunkID)
			}
			se.evidence = append(se.evidence, ev)
		}
		// The discriminator as THIS side's vocabulary reads the attributes, so both
		// snapshots key a statement the way this side's store does.
		ek := edgeKey{fromNK: fromNK, toNK: toNK, kind: e.Kind, validAt: instantOrZero(e.ValidAt), disc: d.discriminatorFor(ctx, e.Kind, e.Attributes)}
		snap.edges[ek] = se
	}
	rawAll, err := client.Do(ctx, map[string]any{"op": "query_chunks", "document_id": docID, "scope": scope, "limit": 10000})
	if err != nil {
		return nil, fmt.Errorf("count remote chunks: %w", err)
	}
	var all struct {
		Chunks []struct {
			ID string `json:"id"`
		} `json:"chunks"`
	}
	_ = json.Unmarshal(rawAll, &all)
	for _, ch := range all.Chunks {
		if ch.ID == rootID || idToNK[ch.ID] != "" {
			continue
		}
		snap.unkeyed++
	}
	return snap, nil
}

// ---- side writers: apply a reconcile to one side (local store or peer) ----

// sideWriter mutates one side during a reconcile. Its methods are id-level; the
// direction-agnostic applyReconcile resolves natural_keys to ids.
type sideWriter interface {
	// createKeyed creates a keyed chunk through upsert_chunk, whose valid_at /
	// invalid_at name the FACT's sidecar interval — so the chunk's own interval
	// is never sent there; a created chunk that has one gets it from setValidity.
	createKeyed(ctx context.Context, sc syncChunk) (id string, err error)
	// setValidity writes a keyed chunk's own interval (update_chunk).
	setValidity(ctx context.Context, id string, sc syncChunk) error
	// updateKeyed updates a keyed chunk's content. includeBody=false omits the
	// body from the write so an update that only touches title/type/status/tags
	// does NOT record a duplicate-body entry in the chunk's revision history
	// (update_chunk snapshots history only when the body field is present).
	updateKeyed(ctx context.Context, id string, sc syncChunk, revision int, includeBody bool) error
	move(ctx context.Context, id, parentID string, position int) error
	// carryEdge writes one source statement on this side: a new statement with
	// its envelope and the evidence this side can check or, onto the statement
	// this side already holds under the same key, the evidence it lacks and —
	// where this side's ops allow — the envelope.
	carryEdge(ctx context.Context, in edgeCarryIn) (edgeCarry, error)
}

// edgeCarryIn is one statement a reconcile carries onto the writer's side.
type edgeCarryIn struct {
	fromID, toID, kind string
	src                syncEdge
	// have is the writer side's statement under the same key; nil for none.
	have *syncEdge
	// evidence is the source's chunk evidence the writer side lacks.
	evidence []syncEvidence
	// idByNK maps natural keys of the reconciled document to the writer side's ids.
	idByNK map[string]string
}

// edgeCarry is what carrying one statement did.
type edgeCarry struct {
	added, updated, kept bool
	evidenceDropped      int
}

// errSyncKeyConflict is a sideWriter's answer for a keyed chunk it would have to
// create in the bound document while the key already names a chunk of another
// document on its side: that chunk is never written or moved by a sync, and the
// reconcile reports the key as a conflict instead.
var errSyncKeyConflict = errors.New("natural key held by a chunk of another document")

// keyHeldOutside reports whether natural key nk names a chunk of a document other
// than docID in this scope.
func (d *Document) keyHeldOutside(ctx context.Context, key sqlmem.ScopeKey, nk, docID string) (bool, error) {
	existing, err := d.chunkIDByNaturalKey(ctx, key, nk)
	if err != nil || existing == "" {
		return false, err
	}
	res, err := d.query(ctx, key, `SELECT document_id FROM chunks WHERE chunks.deleted_at IS NULL AND id = ? LIMIT 1`, existing)
	if err != nil {
		return false, err
	}
	return len(res.Rows) == 0 || len(res.Rows[0]) == 0 || asStr(res.Rows[0][0]) != docID, nil
}

// localWriter applies a reconcile to the local document store.
type localWriter struct {
	d      *Document
	key    sqlmem.ScopeKey
	mscope store.MemoryScope
	docID  string
	// source names the document source a pull reads; trusted is its trust:
	// asserted. Unused by the chunk writes.
	source  string
	trusted bool
}

func (w localWriter) createKeyed(ctx context.Context, sc syncChunk) (string, error) {
	// A natural key is unique across the scope, so a key a chunk of ANOTHER document
	// holds would make upsert_chunk rewrite that chunk, not create one in the bound
	// document — a pull from a peer reaching any document in the scope (RFC FY P2,
	// RFC FZ Part C: reported as a conflict, the rest of the pull still lands).
	if outside, err := w.d.keyHeldOutside(ctx, w.key, sc.nk, w.docID); err != nil {
		return "", err
	} else if outside {
		return "", errSyncKeyConflict
	}
	res, err := w.d.upsertChunk(ctx, w.key, w.mscope, docInput{
		NaturalKey: sc.nk, DocumentID: w.docID, Title: sc.title, Type: sc.ctype, Status: sc.status, Body: sc.body, Tags: sc.tags,
	})
	if err != nil {
		return "", err
	}
	if res.IsError {
		return "", fmt.Errorf("%s", res.Text)
	}
	var out struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(res.Text), &out)
	return out.ID, nil
}

func (w localWriter) updateKeyed(ctx context.Context, id string, sc syncChunk, revision int, includeBody bool) error {
	rev := revision
	payload := map[string]any{"id": id, "revision": revision, "title": sc.title, "type": sc.ctype, "status": sc.status, "tags": nonNilTags(sc.tags)}
	in := docInput{ID: id, Revision: &rev, Title: sc.title, Type: sc.ctype, Status: sc.status, Tags: nonNilTags(sc.tags),
		ValidAt: sc.validAt, InvalidAt: sc.invalidAt}
	putKnownValidity(payload, sc)
	if includeBody {
		payload["body"] = sc.body
		in.Body = sc.body
	}
	raw, _ := json.Marshal(payload)
	res, err := w.d.updateChunk(ctx, w.key, w.mscope, in, raw)
	if err != nil {
		return err
	}
	if res.IsError {
		return fmt.Errorf("%s", res.Text)
	}
	return nil
}

func (w localWriter) setValidity(ctx context.Context, id string, sc syncChunk) error {
	rev, err := w.d.chunkRevision(ctx, w.key, id)
	if err != nil {
		return err
	}
	payload := map[string]any{"id": id, "revision": rev}
	putKnownValidity(payload, sc)
	raw, _ := json.Marshal(payload)
	res, err := w.d.updateChunk(ctx, w.key, w.mscope, docInput{ID: id, Revision: &rev, ValidAt: sc.validAt, InvalidAt: sc.invalidAt}, raw)
	if err != nil {
		return err
	}
	if res.IsError {
		return fmt.Errorf("%s", res.Text)
	}
	return nil
}

func (w localWriter) move(ctx context.Context, id, parentID string, position int) error {
	pos := position
	res, err := w.d.moveChunk(ctx, w.key, docInput{ID: id, NewParentID: parentID, Position: &pos})
	if err != nil {
		return err
	}
	if res.IsError {
		return fmt.Errorf("%s", res.Text)
	}
	return nil
}

// remoteEdge is one statement of a peer's get_edges page, as sync reads it.
type remoteEdge struct {
	ID            string            `json:"id"`
	FromID        string            `json:"from_id"`
	ToID          string            `json:"to_id"`
	Kind          string            `json:"kind"`
	Auto          bool              `json:"auto"`
	Status        string            `json:"status"`
	Method        string            `json:"method"`
	Confidence    *float64          `json:"confidence"`
	ValidAt       *int64            `json:"valid_at"`
	InvalidAt     *int64            `json:"invalid_at"`
	Attributes    map[string]any    `json:"attributes"`
	Evidence      []edgeEvidenceRow `json:"evidence"`
	EvidenceCount int               `json:"evidence_count"`
}

// carryEdge on a pull. The statement is written with method sync, whoever runs
// the pull, and its origin_method names the peer (pulledAttributes). A new one is
// filed proposed, for review here, unless the source is declared trust: asserted
// (RFC FZ Part C, D3): the peer's asserted status is its own claim, not this
// store's. Evidence is re-pointed to this side's chunk by natural key and checked
// as link_chunks checks it; a row that fails is dropped and counted, never sent
// on to refuse the whole statement.
func (w localWriter) carryEdge(ctx context.Context, in edgeCarryIn) (edgeCarry, error) {
	var out edgeCarry
	attrs := pulledAttributes(in.src, w.source)
	if in.have != nil {
		// A statement a pull wrote follows the peer, until an operator here rules
		// on it: then it is the operator's, and kept like one written here. Only
		// a trusted peer's changes reach a statement that holds here; an
		// untrusted one's difference is reported as kept.
		if w.trusted && in.have.method == edgeMethodSync && !in.have.ruled {
			updated, refuse, err := w.d.resyncStatement(ctx, w.key, in.have.id, edgeWrite{
				from: in.fromID, to: in.toID, kind: in.kind, method: edgeMethodSync,
				confidence: in.src.confidence, validAt: in.src.validAt, invalidAt: in.src.invalidAt, attributes: attrs,
			})
			if err != nil {
				return out, err
			}
			if refuse != nil {
				return out, fmt.Errorf("%s", refuse.Text)
			}
			out.updated = updated
		} else {
			out.kept = envelopeDiffers(in.src, attrs, *in.have)
		}
	}
	evidence := make([]edgeEvidenceIn, 0, len(in.evidence))
	for _, ev := range in.evidence {
		id, err := w.d.chunkIDByNaturalKey(ctx, w.key, ev.chunkNK)
		if err != nil {
			return out, err
		}
		cand := edgeEvidenceIn{ChunkID: id, Quote: ev.quote, Part: ev.part}
		if id != "" {
			_, refuse, err := w.d.checkEvidence(ctx, w.key, w.mscope, []edgeEvidenceIn{cand})
			if err != nil {
				return out, err
			}
			if refuse == nil {
				evidence = append(evidence, cand)
				continue
			}
		}
		out.evidenceDropped++
	}
	if in.have != nil && len(evidence) == 0 {
		return out, nil
	}
	if in.have != nil && !w.trusted {
		// The statement already holds here (the target snapshot carries asserted
		// ones only): an untrusted peer adds nothing to it, not even evidence,
		// and files nothing beside it. Its quotes are counted as not carried.
		out.evidenceDropped += len(evidence)
		return out, nil
	}
	status := edgeStatusProposed
	if w.trusted {
		status = edgeStatusAsserted
	}
	res, refuse, err := w.d.writeStatement(ctx, w.key, w.mscope, edgeWrite{
		from: in.fromID, to: in.toID, kind: in.kind, method: edgeMethodSync, status: status, authored: true,
		confidence: in.src.confidence, validAt: in.src.validAt, invalidAt: in.src.invalidAt,
		attributes: attrs, evidence: evidence,
	})
	if err != nil {
		return out, err
	}
	if refuse != nil {
		if strings.Contains(refuse.Text, "statement_asserted:") {
			// A proposal may not add to a relation that already holds here (one
			// outside the snapshot, e.g. retired): the statement here stands.
			out.kept = true
			return out, nil
		}
		return out, fmt.Errorf("%s", refuse.Text)
	}
	w.d.publishEdgeChange(ctx, w.key, w.mscope, "link_chunks", res.ID, in.fromID, in.toID, in.kind, res.Status)
	out.added = in.have == nil && res.Created
	return out, nil
}

// remoteWriter applies a reconcile to the peer document over the client.
// source is the local snapshot being pushed: its bodies are what the peer holds
// once pass 1 ran, so a quote is checked against them before it is sent.
type remoteWriter struct {
	client *docremote.Client
	docID  string
	scope  string
	source map[string]syncChunk
}

func (w remoteWriter) createKeyed(ctx context.Context, sc syncChunk) (string, error) {
	// Asked before the write: the peer's upsert_chunk would rewrite a chunk of
	// another peer document holding the key. A peer that cannot answer (an older
	// version, a credential refused the read, a transient fault) gets no write for
	// the key: the check after the write would only find the overwrite once it
	// happened. The key is reported as a conflict and the next push asks again.
	if holder, known := w.peerKeyHolder(ctx, sc.nk); !known || (holder != "" && holder != w.docID) {
		return "", errSyncKeyConflict
	}
	raw, err := w.client.Do(ctx, map[string]any{
		"op": "upsert_chunk", "document_id": w.docID, "scope": w.scope,
		"natural_key": sc.nk, "title": sc.title, "type": sc.ctype, "status": sc.status, "body": sc.body, "tags": nonNilTags(sc.tags),
	})
	if err != nil {
		return "", err
	}
	var out struct {
		ID      string `json:"id"`
		Created *bool  `json:"created"`
	}
	_ = json.Unmarshal(raw, &out)
	// The peer's upsert_chunk resolves the key across its whole scope (and asks
	// for write on that whole scope, so this reaches no further than the
	// credential may). A key another peer document took between the check above
	// and this write was updated there, not created here: never move it into this
	// document as well. Closing that window needs a peer op that creates only.
	if out.Created != nil && !*out.Created {
		return "", errSyncKeyConflict
	}
	return out.ID, nil
}

// peerKeyHolder asks the peer which of its documents holds natural key nk, through
// query_chunks' read-only SQL (the one peer op that reads a key across the
// scope). known is false when the peer did not answer; holder is "" when no chunk
// holds the key. The key is a local chunk's, quoted as an SQL string literal.
func (w remoteWriter) peerKeyHolder(ctx context.Context, nk string) (holder string, known bool) {
	raw, err := w.client.Do(ctx, map[string]any{"op": "query_chunks", "scope": w.scope,
		"sql": "SELECT c.document_id FROM chunk_memory_meta m JOIN chunks c ON c.id = m.chunk_id WHERE m.natural_key = '" +
			strings.ReplaceAll(nk, "'", "''") + "'"})
	if err != nil {
		return "", false
	}
	var out struct {
		Rows *[][]any `json:"rows"`
	}
	if json.Unmarshal(raw, &out) != nil || out.Rows == nil {
		return "", false
	}
	if len(*out.Rows) == 0 || len((*out.Rows)[0]) == 0 {
		return "", true
	}
	return asStr((*out.Rows)[0][0]), true
}

func (w remoteWriter) updateKeyed(ctx context.Context, id string, sc syncChunk, revision int, includeBody bool) error {
	payload := map[string]any{
		"op": "update_chunk", "id": id, "revision": revision, "scope": w.scope,
		"title": sc.title, "type": sc.ctype, "status": sc.status, "tags": nonNilTags(sc.tags),
	}
	putKnownValidity(payload, sc)
	if includeBody {
		payload["body"] = sc.body
	}
	_, err := w.client.Do(ctx, payload)
	return err
}

func (w remoteWriter) setValidity(ctx context.Context, id string, sc syncChunk) error {
	raw, err := w.client.Do(ctx, map[string]any{"op": "get_chunk", "id": id, "scope": w.scope})
	if err != nil {
		return err
	}
	var rc struct {
		Revision int `json:"revision"`
	}
	if err := json.Unmarshal(raw, &rc); err != nil {
		return fmt.Errorf("read remote revision: %w", err)
	}
	payload := map[string]any{"op": "update_chunk", "id": id, "revision": rc.Revision, "scope": w.scope}
	putKnownValidity(payload, sc)
	_, err = w.client.Do(ctx, payload)
	return err
}

func (w remoteWriter) move(ctx context.Context, id, parentID string, position int) error {
	_, err := w.client.Do(ctx, map[string]any{"op": "move_chunk", "id": id, "new_parent_id": parentID, "position": position, "scope": w.scope})
	return err
}

// carryEdge on a push, through the peer's own link_chunks — there is no other
// op for it, and none that changes an existing statement's envelope. So the peer
// stamps its own method (manual), the method here travels in
// attributes.origin_method, and an envelope that differs on an existing peer
// statement is left and counted as kept. Evidence is sent only from a keyed chunk
// of this document whose pushed text holds the quote; the peer checks it again.
func (w remoteWriter) carryEdge(ctx context.Context, in edgeCarryIn) (edgeCarry, error) {
	var out edgeCarry
	attrs := carriedAttributes(in.src)
	if in.have != nil {
		out.kept = envelopeDiffers(in.src, attrs, *in.have)
	}
	evidence := []map[string]any{}
	titleRows := 0
	for _, ev := range in.evidence {
		id, onPeer := in.idByNK[ev.chunkNK]
		sc, inDoc := w.source[ev.chunkNK]
		text := sc.body
		if ev.part == edgeEvidencePartTitle {
			text = sc.title
		}
		if !onPeer || !inDoc || sc.withheld || !strings.Contains(text, ev.quote) {
			out.evidenceDropped++
			continue
		}
		row := map[string]any{"chunk_id": id, "quote": ev.quote}
		if ev.part != "" {
			row["part"] = ev.part
		}
		if ev.part == edgeEvidencePartTitle {
			titleRows++
		}
		evidence = append(evidence, row)
	}
	if in.have != nil && len(evidence) == 0 {
		return out, nil
	}
	payload := map[string]any{"op": "link_chunks", "from_id": in.fromID, "to_id": in.toID, "kind": in.kind, "scope": w.scope}
	if in.src.confidence != nil {
		payload["confidence"] = *in.src.confidence
	}
	if in.src.validAt != nil {
		payload["valid_at"] = *in.src.validAt
	}
	if in.src.invalidAt != nil {
		payload["invalid_at"] = *in.src.invalidAt
	}
	if len(attrs) > 0 {
		payload["attributes"] = attrs
	}
	if len(evidence) > 0 {
		payload["evidence"] = evidence
	}
	_, err := w.client.Do(ctx, payload)
	if err != nil && titleRows > 0 && strings.Contains(err.Error(), "evidence_quote_not_found") {
		// Each title row was checked above against the title just pushed, so a
		// quote refused while title rows ride along is a peer that predates part
		// "title" and looks for the quote in the body. No version signal lets us
		// ask first, so send the statement once more without them.
		var kept []map[string]any
		for _, row := range evidence {
			if row["part"] != edgeEvidencePartTitle {
				kept = append(kept, row)
			}
		}
		if in.have != nil && len(kept) == 0 {
			out.evidenceDropped += titleRows // nothing left to add to the peer's statement
			return out, nil
		}
		delete(payload, "evidence")
		if len(kept) > 0 {
			payload["evidence"] = kept
		}
		if _, err = w.client.Do(ctx, payload); err == nil {
			out.evidenceDropped += titleRows
		}
	}
	if err != nil {
		return out, err
	}
	out.added = in.have == nil
	return out, nil
}

// ---- the direction-agnostic reconcile ----

type reconcileCounts struct {
	created, updated, unchanged, reparented, edgesAdded, excludedWithheld int
	// edgesSkippedRejected: source relations the writer's side rejected — left
	// rejected, never re-linked (a pull must not undo an operator's ruling).
	edgesSkippedRejected int
	// edgesUpdated: statements a pull wrote before whose envelope followed the
	// peer's. edgesEnvelopeKept: statements whose envelope differs from the
	// source's and was left — written here, ruled on by an operator here, or on
	// a peer a push cannot change.
	// evidenceDropped: source evidence the writer's side could not check.
	edgesUpdated, edgesEnvelopeKept, evidenceDropped int
	// conflicts: source keys a chunk of another document on the writer's side
	// already holds — neither written nor moved (see errSyncKeyConflict).
	conflicts []string
	// edgesSkippedConflict: source statements left out because an end is a
	// conflicting key.
	edgesSkippedConflict int
}

// applyReconcile reconciles `source` INTO the writer's side, using `target` as
// the writer side's current state. Three passes: (1) content + tags, (2)
// hierarchy (parent + position, resolving parents by natural_key), (3) manual
// edges (additive). It never deletes — a chunk/edge present only on the target
// is left in place (mirroring the content reconcile's create-or-update posture).
func applyReconcile(ctx context.Context, w sideWriter, source, target *sideSnapshot) (reconcileCounts, error) {
	var c reconcileCounts
	// idByNK maps a natural_key to its id on the writer's side; seeded from the
	// target snapshot and extended as pass 1 creates chunks.
	idByNK := make(map[string]string, len(target.chunks))
	for nk, tc := range target.chunks {
		idByNK[nk] = tc.id
	}

	// Pass 1 — content (body, title, type, status) + tags.
	for _, nk := range sortedChunkKeys(source.chunks) {
		sc := source.chunks[nk]
		if sc.withheld {
			// A refuted SOURCE fact is not propagated (it exists in the snapshot
			// only so the target's copy isn't spuriously re-created). Skipping it
			// here — rather than filtering it out of the snapshot — is what keeps
			// sync convergent when the same key is refuted on one side.
			c.excludedWithheld++
			continue
		}
		tc, exists := target.chunks[nk]
		if !exists {
			id, err := w.createKeyed(ctx, sc)
			if errors.Is(err, errSyncKeyConflict) {
				c.conflicts = append(c.conflicts, nk)
				continue
			}
			if err != nil {
				return c, fmt.Errorf("create %s: %w", nk, err)
			}
			if sc.validAt != nil || sc.invalidAt != nil {
				if err := w.setValidity(ctx, id, sc); err != nil {
					return c, fmt.Errorf("validity %s: %w", nk, err)
				}
			}
			idByNK[nk] = id
			c.created++
		} else if contentDiffers(sc, tc) {
			if err := w.updateKeyed(ctx, tc.id, sc, tc.revision, sc.body != tc.body); err != nil {
				return c, fmt.Errorf("update %s: %w", nk, err)
			}
			c.updated++
		} else {
			c.unchanged++
		}
	}

	// Pass 2 — hierarchy. Place each keyed chunk under its keyed parent at the
	// source position. A parent that isn't keyed (or isn't present on the target)
	// re-homes the child to the root — a deliberate hole, not an error. A chunk
	// created in pass 1 is ALWAYS placed here: create assigns its own position, so
	// setting the source position explicitly is what makes a sync converge in one
	// pass (and stay idempotent) rather than drift on the next run.
	for _, nk := range sortedChunkKeys(source.chunks) {
		sc := source.chunks[nk]
		if sc.withheld {
			continue // not propagated (see pass 1)
		}
		wantParentNK := ""
		if sc.parentNK != "" {
			if _, ok := idByNK[sc.parentNK]; ok {
				wantParentNK = sc.parentNK
			}
		}
		if _, placed := idByNK[nk]; !placed {
			continue // a conflict (pass 1): never moved into this document
		}
		if tc, existed := target.chunks[nk]; existed && wantParentNK == tc.parentNK && sc.position == tc.position {
			continue // an existing chunk already in its source-matching place
		}
		parentID := ""
		if wantParentNK != "" {
			parentID = idByNK[wantParentNK]
		}
		if err := w.move(ctx, idByNK[nk], parentID, sc.position); err != nil {
			return c, fmt.Errorf("move %s: %w", nk, err)
		}
		c.reparented++
	}

	conflicted := make(map[string]bool, len(c.conflicts))
	for _, nk := range c.conflicts {
		conflicted[nk] = true
	}

	// Pass 3 — manual statements, additive (both endpoints must be keyed +
	// present). A statement the target already holds is carried too: it may lack
	// evidence the source has, or hold an envelope the source changed.
	for _, ek := range sortedEdgeKeys(source.edges) {
		se := source.edges[ek]
		have, exists := target.edges[ek]
		if !exists && target.rejected[ek.relation()] {
			c.edgesSkippedRejected++
			continue
		}
		fromID, ok1 := idByNK[ek.fromNK]
		toID, ok2 := idByNK[ek.toNK]
		if !ok1 || !ok2 {
			if conflicted[ek.fromNK] || conflicted[ek.toNK] {
				c.edgesSkippedConflict++
			}
			continue
		}
		in := edgeCarryIn{fromID: fromID, toID: toID, kind: ek.kind, src: se, idByNK: idByNK}
		if exists {
			in.have = &have
		}
		for _, ev := range se.evidence {
			switch {
			case ev.chunkNK == "":
				c.evidenceDropped++ // nothing names it on the other side
			case exists && have.hasEvidence(ev):
			default:
				in.evidence = append(in.evidence, ev)
			}
		}
		r, err := w.carryEdge(ctx, in)
		if err != nil {
			return c, fmt.Errorf("edge %s->%s: %w", ek.fromNK, ek.toNK, err)
		}
		c.evidenceDropped += r.evidenceDropped
		if r.added {
			c.edgesAdded++
		}
		if r.updated {
			c.edgesUpdated++
		}
		if r.kept {
			c.edgesEnvelopeKept++
		}
	}
	return c, nil
}

// carriedAttributes is the attributes a statement arrives with on the other
// side of a push: its own, less the statement layer's bookkeeping (each side's
// gate annotates for itself), plus origin_method — the method it was made by,
// which the receiving side's server-stamped method cannot say.
func carriedAttributes(se syncEdge) map[string]any {
	out := ownAttributes(se)
	if origin := madeBy(se); originMethodForm.MatchString(origin) {
		out[edgeOriginMethodAttr] = origin
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// pulledAttributes is the attributes a statement arrives with on a pull: its own,
// less the bookkeeping, with origin_method naming the peer it came from
// (peer:<source>) and what the peer said about it kept as the peer's claims —
// peer_method, the method it was made by there, and peer_status, its status
// there (a peer that predates statements served every link as live). The peer's
// method never becomes this side's: a peer's manual is not a person's here.
func pulledAttributes(se syncEdge, source string) map[string]any {
	out := ownAttributes(se)
	out[edgeOriginMethodAttr] = edgeOriginPeerPrefix + source
	if m := madeBy(se); originMethodForm.MatchString(m) {
		out[edgePeerMethodAttr] = m
	}
	status := se.status
	if status == "" {
		status = edgeStatusAsserted
	}
	if originMethodForm.MatchString(status) {
		out[edgePeerStatusAttr] = status
	}
	return out
}

// ownAttributes is a statement's attributes less the statement layer's own.
func ownAttributes(se syncEdge) map[string]any {
	out := map[string]any{}
	for k, v := range se.attributes {
		if !statementLayerAttributes[k] {
			out[k] = v
		}
	}
	return out
}

// madeBy is the method a statement was first made by: its own, or for one its
// side itself synced in, the method recorded there — peer_method for a pull made
// by this version, origin_method for a push or an older pull.
func madeBy(se syncEdge) string {
	if se.method != edgeMethodSync {
		return se.method
	}
	if m, _ := se.attributes[edgePeerMethodAttr].(string); m != "" {
		return m
	}
	if m, _ := se.attributes[edgeOriginMethodAttr].(string); !strings.HasPrefix(m, edgeOriginPeerPrefix) {
		return m
	}
	return ""
}

// originMethodForm is what a method looks like — manual, import, rule:<name> —
// and bounds what a peer can write here under that name. A peer that reports
// anything else (or nothing, predating statements) carries no origin_method.
var originMethodForm = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}(:[a-z0-9_./-]{1,64})?$`)

// envelopeDiffers reports whether the writer side's statement holds another
// envelope than the source would carry: confidence, invalid_at or attributes.
// origin_method is provenance, not envelope — a statement written here has none
// — so it is not compared. A statement its own side annotated as outside the
// vocabulary had its confidence capped there, so the source's is compared
// capped the same way.
func envelopeDiffers(src syncEdge, attrs map[string]any, have syncEdge) bool {
	envelopeOf := func(m map[string]any) string {
		out := map[string]any{}
		for k, v := range m {
			if !statementLayerAttributes[k] && k != edgeOriginMethodAttr {
				out[k] = v
			}
		}
		b, _ := json.Marshal(out)
		return string(b)
	}
	want := src.confidence
	if v, _ := have.attributes["ontology_valid"].(bool); have.attributes["ontology_valid"] != nil && !v {
		capped := edgeProposalConfidenceCap
		if want == nil || *want > capped {
			want = &capped
		}
	}
	return !sameConfidence(want, have.confidence) || !sameInstant(src.invalidAt, have.invalidAt) || envelopeOf(attrs) != envelopeOf(have.attributes)
}

func sortedEdgeKeys(m map[edgeKey]syncEdge) []edgeKey {
	out := make([]edgeKey, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.fromNK != b.fromNK {
			return a.fromNK < b.fromNK
		}
		if a.toNK != b.toNK {
			return a.toNK < b.toNK
		}
		if a.kind != b.kind {
			return a.kind < b.kind
		}
		if a.validAt != b.validAt {
			return a.validAt < b.validAt
		}
		return a.disc < b.disc
	})
	return out
}

func instantOrZero(t *int64) int64 {
	if t == nil {
		return 0
	}
	return *t
}

// syncPull copies the peer document's keyed structure into the local document.
func (d *Document) syncPull(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, b *remoteBinding) (tools.Result, error) {
	source, err := d.loadRemoteSnapshot(ctx, b.client, b.remoteDocID, b.remoteRoot, b.scope)
	if err != nil {
		return errFrom("sync: "+err.Error(), err), nil
	}
	target, err := d.loadLocalSnapshot(ctx, key, mscope, b.localDocID)
	if err != nil {
		return errFrom("sync: "+err.Error(), err), nil
	}
	w := localWriter{d: d, key: key, mscope: mscope, docID: b.localDocID, source: b.source, trusted: b.trusted}
	c, err := applyReconcile(ctx, w, source, target)
	if err != nil {
		return errFrom("sync: "+err.Error(), err), nil
	}
	return okJSON(reconcileReport("pull", b, source.unkeyed, c))
}

// syncPush writes the local document's keyed structure up to the peer document.
func (d *Document) syncPush(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, b *remoteBinding) (tools.Result, error) {
	source, err := d.loadLocalSnapshot(ctx, key, mscope, b.localDocID)
	if err != nil {
		return errFrom("sync push: "+err.Error(), err), nil
	}
	target, err := d.loadRemoteSnapshot(ctx, b.client, b.remoteDocID, b.remoteRoot, b.scope)
	if err != nil {
		return errFrom("sync push: "+err.Error(), err), nil
	}
	w := remoteWriter{client: b.client, docID: b.remoteDocID, scope: b.scope, source: source.chunks}
	c, err := applyReconcile(ctx, w, source, target)
	if err != nil {
		return errFrom("sync push: "+err.Error(), err), nil
	}
	return okJSON(reconcileReport("push", b, source.unkeyed, c))
}

// reconcileReport is the shared sync envelope. excludedUnkeyed is the SOURCE's
// unkeyed count — the chunks the reconcile could not carry (remote's for pull,
// local's for push).
func reconcileReport(direction string, b *remoteBinding, excludedUnkeyed int, c reconcileCounts) map[string]any {
	out := map[string]any{
		"direction":              direction,
		"source":                 b.source,
		"remote_ref":             b.ref,
		"remote_document_id":     b.remoteDocID,
		"local_document_id":      b.localDocID,
		"created":                c.created,
		"updated":                c.updated,
		"unchanged":              c.unchanged,
		"reparented":             c.reparented,
		"edges_added":            c.edgesAdded,
		"edges_skipped_rejected": c.edgesSkippedRejected,
		"excluded_unkeyed":       excludedUnkeyed,
		"excluded_withheld":      c.excludedWithheld,
	}
	// Only when not zero, so a document whose statements carry nothing reports
	// exactly what it did before statements carried an envelope.
	for k, n := range map[string]int{"edges_updated": c.edgesUpdated, "edges_envelope_kept": c.edgesEnvelopeKept, "evidence_dropped": c.evidenceDropped,
		"edges_skipped_conflict": c.edgesSkippedConflict} {
		if n > 0 {
			out[k] = n
		}
	}
	if len(c.conflicts) > 0 {
		out["conflicts"] = len(c.conflicts)
		out["conflicting_keys"] = c.conflicts[:min(len(c.conflicts), syncConflictKeysMax)]
	}
	return out
}

// syncConflictKeysMax bounds the keys a sync report names; conflicts counts them all.
const syncConflictKeysMax = 100

// contentDiffers reports whether a source keyed chunk's content — body, title,
// type, status, or tags — differs from the target's. Title/type/status are
// included so a rename or a status change on the source actually propagates (and
// diff_remote reports it), not only a body/tag edit.
func contentDiffers(sc, tc syncChunk) bool {
	return sc.body != tc.body ||
		sc.title != tc.title ||
		sc.ctype != tc.ctype ||
		sc.status != tc.status ||
		!sameValidity(sc, tc) ||
		!sameTags(sc.tags, tc.tags)
}

// sameValidity compares the two sides' own intervals, end by end, only where
// BOTH sides reported the key: an end one side does not know is not a
// difference. Against a peer that predates the keys nothing is compared, so a
// pull never clears a local date and a push does not re-send one on every run.
func sameValidity(a, b syncChunk) bool {
	return (!a.validAtKnown || !b.validAtKnown || sameInstant(a.validAt, b.validAt)) &&
		(!a.invalidAtKnown || !b.invalidAtKnown || sameInstant(a.invalidAt, b.invalidAt))
}

// putKnownValidity adds to an update payload the ends of sc's interval its side
// reported — a value, or null to clear. An end it did not report is left out,
// which update_chunk reads as "keep".
func putKnownValidity(payload map[string]any, sc syncChunk) {
	if sc.validAtKnown {
		payload["valid_at"] = sc.validAt
	}
	if sc.invalidAtKnown {
		payload["invalid_at"] = sc.invalidAt
	}
}

// sameConfidence compares two optional confidences: both unset, or both set and equal.
func sameConfidence(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// sameInstant compares two optional instants: both unset, or both set and equal.
func sameInstant(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// ---- diff_remote: dry-run change set between the local document and its peer ----

// diffEntry names one keyed chunk in a diff bucket.
type diffEntry struct {
	NaturalKey string `json:"natural_key"`
	Title      string `json:"title"`
}

// diffRemote reports what a sync WOULD change, without touching either side. It
// aligns keyed chunks by natural_key into only_local (a push would create these
// on the peer), only_remote (a pull would create these locally), diverged (the
// same key with different bodies), same, retagged (present both, tags differ),
// and reparented (present both, parent/position differ). Manual edges present on
// only one side are counted. Unkeyed chunks on each side are counted (never
// reconcilable).
func (d *Document) diffRemote(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput) (tools.Result, error) {
	// diff_remote writes nothing but reads the remote: in a run it needs the
	// grant for the binding's direction (or the one passed), as sync does.
	if r := d.boundGrantRefusal(ctx, key, mscope, in, "diff_remote", in.Direction); r != nil {
		return *r, nil
	}
	// A git binding or a folder binding: the sync's plan, nothing written.
	if res, handled := d.syncOrDiffGit(ctx, key, mscope, "diff_remote", in, true); handled {
		return res, nil
	}
	if res, handled := d.syncOrDiffSkybits(ctx, key, mscope, "diff_remote", in, true); handled {
		return res, nil
	}
	if res, handled := d.syncOrDiffGDocs(ctx, key, mscope, "diff_remote", in, true); handled {
		return res, nil
	}
	b, errRes := d.resolveRemoteBinding(ctx, key, mscope, in, "diff_remote", nil)
	if errRes != nil {
		return *errRes, nil
	}
	defer b.client.Close()
	local, err := d.loadLocalSnapshot(ctx, key, mscope, b.localDocID)
	if err != nil {
		return errFrom("diff_remote: "+err.Error(), err), nil
	}
	remote, err := d.loadRemoteSnapshot(ctx, b.client, b.remoteDocID, b.remoteRoot, b.scope)
	if err != nil {
		return errFrom("diff_remote: "+err.Error(), err), nil
	}

	onlyLocal, onlyRemote, diverged, retagged, reparented := []diffEntry{}, []diffEntry{}, []diffEntry{}, []diffEntry{}, []diffEntry{}
	var conflicts []diffEntry
	same := 0
	for _, nk := range sortedChunkKeys(local.chunks) {
		lc := local.chunks[nk]
		if lc.withheld {
			continue // refuted local fact — sync won't propagate it, so it's not in the diff
		}
		rc, ok := remote.chunks[nk]
		if !ok || rc.withheld { // a refuted remote fact reads as "not present" for the diff
			onlyLocal = append(onlyLocal, diffEntry{NaturalKey: nk, Title: lc.title})
			continue
		}
		// diverged = body/title/type/status/validity differs; same = all identical.
		if lc.body == rc.body && lc.title == rc.title && lc.ctype == rc.ctype && lc.status == rc.status &&
			sameValidity(lc, rc) {
			same++
		} else {
			diverged = append(diverged, diffEntry{NaturalKey: nk, Title: lc.title})
		}
		if !sameTags(lc.tags, rc.tags) {
			retagged = append(retagged, diffEntry{NaturalKey: nk, Title: lc.title})
		}
		// Report a reparent if a sync in EITHER direction would move the chunk —
		// exactly the check applyReconcile pass 2 runs (wanted parent = the
		// source's parent if it is keyed on the target, else the root; plus
		// position). The earlier symmetric effective-parent comparison missed a
		// move when the parent was keyed on only one side.
		if wouldReparent(rc, lc, local.chunks) || wouldReparent(lc, rc, remote.chunks) {
			reparented = append(reparented, diffEntry{NaturalKey: nk, Title: lc.title})
		}
	}
	for _, nk := range sortedChunkKeys(remote.chunks) {
		rc := remote.chunks[nk]
		if rc.withheld {
			continue
		}
		if lc, ok := local.chunks[nk]; !ok || lc.withheld {
			onlyRemote = append(onlyRemote, diffEntry{NaturalKey: nk, Title: rc.title})
			if !ok {
				// What a pull would report as a conflict rather than create.
				outside, err := d.keyHeldOutside(ctx, key, nk, b.localDocID)
				if err != nil {
					return errFrom("diff_remote: "+err.Error(), err), nil
				}
				if outside {
					conflicts = append(conflicts, diffEntry{NaturalKey: nk, Title: rc.title})
				}
			}
		}
	}

	edgesOnlyLocal, edgesOnlyRemote := 0, 0
	for ek := range local.edges {
		if _, ok := remote.edges[ek]; !ok {
			edgesOnlyLocal++
		}
	}
	for ek := range remote.edges {
		if _, ok := local.edges[ek]; !ok && !local.rejected[ek.relation()] {
			edgesOnlyRemote++
		}
	}

	out := map[string]any{
		"source":                  b.source,
		"remote_ref":              b.ref,
		"remote_document_id":      b.remoteDocID,
		"local_document_id":       b.localDocID,
		"only_local":              onlyLocal,
		"only_remote":             onlyRemote,
		"diverged":                diverged,
		"retagged":                retagged,
		"reparented":              reparented,
		"same":                    same,
		"edges_only_local":        edgesOnlyLocal,
		"edges_only_remote":       edgesOnlyRemote,
		"excluded_unkeyed_local":  local.unkeyed,
		"excluded_unkeyed_remote": remote.unkeyed,
	}
	// Only when there are any, so a diff without them reads as it did before.
	if len(conflicts) > 0 {
		out["conflicts"] = conflicts
	}
	return okJSON(out)
}

// wouldReparent reports whether reconciling `src` INTO the side holding
// `tgtChunks` (where `tgt` is src's current counterpart there) would move it —
// the exact rule applyReconcile pass 2 uses: the wanted parent is src's parent
// if that parent is keyed on the target (else the root), and a position change
// also counts. Used by diff_remote to predict a move for either sync direction.
func wouldReparent(src, tgt syncChunk, tgtChunks map[string]syncChunk) bool {
	wantParentNK := ""
	if src.parentNK != "" {
		if _, ok := tgtChunks[src.parentNK]; ok {
			wantParentNK = src.parentNK
		}
	}
	return wantParentNK != tgt.parentNK || src.position != tgt.position
}

// ---- helpers ----

func sortedChunkKeys(m map[string]syncChunk) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// sameTags compares two ALREADY-SORTED tag slices as sets.
func sameTags(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// nonNilTags returns []string{} for a nil slice so a replace-set clears the tag
// set (update_chunk's present-key rule treats null and [] alike, but a concrete
// empty slice is unambiguous across the wire).
func nonNilTags(t []string) []string {
	if t == nil {
		return []string{}
	}
	return t
}

// remoteFact is one entity-tier chunk as list_facts returns it on either side.
type remoteFact struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Type   string `json:"type"`
	Status string `json:"status"`
	Entity struct {
		NaturalKey string `json:"natural_key"`
		Withheld   bool   `json:"withheld"`
	} `json:"entity"`
}

func decodeRemoteFacts(raw json.RawMessage) ([]remoteFact, error) {
	var facts struct {
		Facts []remoteFact `json:"facts"`
	}
	if err := json.Unmarshal(raw, &facts); err != nil {
		return nil, err
	}
	return facts.Facts, nil
}

// keyedChunk is one local entity-tier chunk the snapshot loader reads from.
type keyedChunk struct {
	ID, NaturalKey, Title, Type, Status string
	Withheld                            bool
}

// localKeyedChunks returns ALL of the document's entity-tier chunks (those with
// a natural_key), each flagged `Withheld` when it is a refuted fact (confidence
// below the withhold floor). It deliberately does NOT filter refuted chunks out:
// the snapshot needs every keyed chunk for EXISTENCE (chunkIDByNaturalKey sees
// refuted rows, so filtering them here made the reconcile "create" an existing
// chunk on every run and churn its revision). A refuted SOURCE chunk is instead
// skipped by the reconcile itself, so it is still not propagated.
func (d *Document) localKeyedChunks(ctx context.Context, key sqlmem.ScopeKey, docID string) ([]keyedChunk, error) {
	stmt := `SELECT c.id, coalesce(c.title,''), coalesce(c.type,''), coalesce(c.status,''), m.natural_key, m.confidence
	           FROM chunks c JOIN chunk_memory_meta m ON m.chunk_id = c.id
	          WHERE c.deleted_at IS NULL AND c.document_id = ?`
	res, err := d.query(ctx, key, stmt, docID)
	if err != nil {
		return nil, err
	}
	out := make([]keyedChunk, 0, len(res.Rows))
	for _, r := range res.Rows {
		kc := keyedChunk{ID: asStr(r[0]), Title: asStr(r[1]), Type: asStr(r[2]), Status: asStr(r[3]), NaturalKey: asStr(r[4])}
		if kc.NaturalKey == "" {
			continue
		}
		if conf := asFloat64Ptr(r[5]); conf != nil && *conf < withholdBelowConfidence {
			kc.Withheld = true
		}
		out = append(out, kc)
	}
	return out, nil
}

func (d *Document) documentChunkCount(ctx context.Context, key sqlmem.ScopeKey, docID string) (int, error) {
	res, err := d.query(ctx, key, `SELECT count(*) FROM chunks WHERE chunks.deleted_at IS NULL AND document_id = ?`, docID)
	if err != nil {
		return 0, err
	}
	if len(res.Rows) == 0 {
		return 0, nil
	}
	n, _ := asInt64(res.Rows[0][0])
	return int(n), nil
}

func (d *Document) documentRootChunk(ctx context.Context, key sqlmem.ScopeKey, docID string) (string, error) {
	res, err := d.query(ctx, key, `SELECT root_chunk_id FROM documents WHERE documents.deleted_at IS NULL AND id = ?`, docID)
	if err != nil {
		return "", err
	}
	if len(res.Rows) == 0 {
		return "", fmt.Errorf("document %q not found in this scope", docID)
	}
	return asStr(res.Rows[0][0]), nil
}

func (d *Document) chunkRevision(ctx context.Context, key sqlmem.ScopeKey, chunkID string) (int, error) {
	res, err := d.query(ctx, key, `SELECT revision FROM chunks WHERE chunks.deleted_at IS NULL AND id = ?`, chunkID)
	if err != nil {
		return 0, err
	}
	if len(res.Rows) == 0 {
		return 0, fmt.Errorf("chunk %q not found", chunkID)
	}
	rev, _ := asInt64(res.Rows[0][0])
	return int(rev), nil
}

// readRemoteBinding is a document's bound source and reference ("" when it is
// not bound): its binding row, else a legacy _remote field.
func (d *Document) readRemoteBinding(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, docID string) (source, ref string, err error) {
	b, ok, err := d.readBinding(ctx, key, mscope, docID)
	if err != nil || !ok {
		return "", "", err
	}
	return b.Source, b.RemoteRef, nil
}
