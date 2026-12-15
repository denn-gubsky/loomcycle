package builtin

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC EZ §1.5 seam 5 — the Document tool's per-call INSTANCE check. The run
// was admitted to the tool by type when it started; which document a call
// touches is only known from the call, so each op asks the caller's set
// (tools.CallerACL: the run's originating principal, or the principal of an
// off-run HTTP / gRPC / MCP call) about `document:<scope>:<path>`, where path
// is the Path-tree name the document is filed under.
//
// A document named at several paths must be allowed at EVERY one of them: a
// deny on one name is not escaped by addressing the document through another.
// A document filed nowhere is governed by the rules on its whole scope.
//
// Ops that reach a scope's documents without naming them first (a fact walk,
// a raw query, a search over facts) ask about every document of the scope at
// once, so a deny on any part of the scope refuses them; the three listing
// ops that return documents by id (query_documents, documents_summary,
// search) instead leave out what the caller may not read (RFC EZ §1.6).

// docACLTarget says how an op names the document(s) it acts on.
type docACLTarget int

const (
	// docACLNew: the op makes a new document; createDocument asks about the
	// path it is about to file it under.
	docACLNew             docACLTarget = iota
	docACLDocument                     // id | document_id | path
	docACLDocumentField                // document_id; absent = the whole scope
	docACLChunk                        // id is a chunk
	docACLChunkOrDocument              // id is a chunk, else document_id, else the whole scope
	docACLCreateChunk                  // document_id, parent_id and after_id
	docACLMoveChunk                    // id and new_parent_id
	docACLLink                         // from_id and to_id
	docACLSetPath                      // the document (id | document_id) and the new path
	docACLImport                       // document_id when given, else a new document
	docACLSupersede                    // supersedes_id and id
	docACLJudge                        // id, else the chunk holding natural_key
	docACLScope                        // every document of the scope
	docACLTenantScope                  // every document of the TENANT scope (ontology proposals file there)
	docACLListing                      // no single target; the answer is filtered
	docACLStatement                    // id is a statement: both endpoint documents
	docACLMaintain                     // id and survivor_id are statements, chunk_id a chunk
	// docACLChunkList: query_chunks. With document_id and no sql it is that
	// document's chunk list — every other filter is ANDed onto document_id, and
	// with_summary adds only each row's own annotation — so it asks about that
	// document, as get_document does. Raw sql ignores document_id and anything
	// else lists the scope, so those ask about the whole scope.
	docACLChunkList
)

// docACLFilter names where a listing's answer carries document ids.
type docACLFilter struct {
	key    string   // the result array
	fields []string // the id fields of one entry; every one present must be readable
	// required: an entry with no document id is dropped (a search hit whose
	// chunk is gone cannot be placed, so it cannot be shown to be readable).
	required bool
}

type docACLRule struct {
	verb   string
	target docACLTarget
	filter *docACLFilter
	// also is a second verb asked of the same document after verb (docACLDocument
	// targets only): the sync verb (RFC IC 3.8) is asked beside write, never
	// instead of it.
	also string
}

var (
	docListDocuments   = &docACLFilter{key: "documents", fields: []string{"document_id"}}
	docListChunks      = &docACLFilter{key: "chunks", fields: []string{"document_id"}, required: true}
	docListEdges       = &docACLFilter{key: "edges", fields: []string{"from_document_id", "to_document_id"}}
	docListStatements  = &docACLFilter{key: "statements", fields: []string{"from_document_id", "to_document_id"}}
	docListAnnotations = &docACLFilter{key: "annotations", fields: []string{"document_id"}, required: true}
	docListBindings    = &docACLFilter{key: "bindings", fields: []string{"document_id"}, required: true}
	docListConflicts   = &docACLFilter{key: "conflicts", fields: []string{"document_id"}, required: true}
)

// docSyncVerbOps are the ops the sync verb is asked on (RFC IC 3.8). An op here
// that the tool has is mapped to {sync, also write} on its document, which
// TestDocumentACL_SyncVerbOpsAskSyncAndWrite holds.
var docSyncVerbOps = []string{"set_remote", "sync", "unbind", "resolve_conflict"}

// docACLOps is every op's question. TestDocumentACL_EveryOpIsMapped holds it
// to the input schema's op enum; an op missing here is asked every verb on
// the whole scope (the strongest question), so a forgotten entry fails closed.
var docACLOps = map[string]docACLRule{
	"create_document":    {verb: "write", target: docACLNew},
	"get_document":       {verb: "read", target: docACLDocument},
	"documents_summary":  {verb: "read", target: docACLListing, filter: docListDocuments},
	"query_documents":    {verb: "read", target: docACLListing, filter: docListDocuments},
	"graph_snapshot":     {verb: "read", target: docACLListing}, // columnar: leaves out the unreadable itself, before it cuts the page
	"delete_document":    {verb: "delete", target: docACLDocument},
	"restore_document":   {verb: "delete", target: docACLScope}, // asked of the whole scope: a deleted document is no target the resolver reads, so a rule narrower than the scope refuses (fail closed)
	"list_deleted":       {verb: "read", target: docACLScope},   // asked of the whole scope, as restore_document is
	"set_path":           {verb: "write", target: docACLSetPath},
	"copy_documents":     {verb: "read", target: docACLListing}, // asks per document as it plans: read on each source (an unreadable one is left out), write on each target name
	"move_documents":     {verb: "read", target: docACLListing}, // as copy_documents, plus write and delete on each source, and link on both ends of a relation it drops
	"find_duplicates":    {verb: "read", target: docACLListing}, // leaves out each document the caller may not read; each proposal it files asks what propose_statement asks
	"mark_source":        {verb: "write", target: docACLDocument},
	"judge_fact":         {verb: "write", target: docACLJudge},
	"propose_entity":     {verb: "write", target: docACLTenantScope},
	"import_scheme":      {verb: "write", target: docACLTenantScope}, // files an inert proposal, as propose_entity does
	"propose_subject":    {verb: "write", target: docACLTenantScope},
	"create_chunk":       {verb: "write", target: docACLCreateChunk},
	"get_chunk":          {verb: "read", target: docACLChunk},
	"lineage":            {verb: "read", target: docACLChunk}, // the folders above its names are filtered as Path ls and get_annotation filter them (document_lineage.go)
	"update_chunk":       {verb: "write", target: docACLChunk},
	"delete_chunk":       {verb: "delete", target: docACLChunk},
	"move_chunk":         {verb: "write", target: docACLMoveChunk},
	"reorder_chunk":      {verb: "write", target: docACLChunk},
	"upsert_chunk":       {verb: "write", target: docACLScope},
	"supersede_chunk":    {verb: "write", target: docACLSupersede},
	"graph_recall":       {verb: "read", target: docACLScope},
	"remember":           {verb: "write", target: docACLScope},
	"verbatim_answer":    {verb: "read", target: docACLScope},
	"verification_stats": {verb: "read", target: docACLScope},
	"list_facts":         {verb: "read", target: docACLScope},
	"link_chunks":        {verb: "link", target: docACLLink},
	"unlink_chunks":      {verb: "link", target: docACLLink},
	"get_edges":          {verb: "read", target: docACLDocumentField, filter: docListEdges},
	"get_edge":           {verb: "read", target: docACLStatement},
	"propose_statement":  {verb: "propose", target: docACLStatement},
	"accept_statement":   {verb: "link", target: docACLStatement},
	"reject_statement":   {verb: "link", target: docACLStatement},
	"list_statements":    {verb: "read", target: docACLListing, filter: docListStatements},
	// judge_statements names many statements: it asks read of each one's ends
	// itself, and to rule, what an operator's ruling asks (write and link).
	"judge_statements": {verb: "read", target: docACLListing},
	// maintain_statement: the statement's ends, a merge survivor's, and the
	// chunk an evidence row is relocated to.
	"maintain_statement": {verb: "propose", target: docACLMaintain},
	// resolve_anchor names its document by work key, which only the op can
	// resolve: it asks read on the document it finds (and write on the path of a
	// placeholder it files) itself.
	"resolve_anchor": {verb: "read", target: docACLListing},
	// describe_ontology reads the tenant's ontology document whatever the call's
	// scope: it asks read on that document itself.
	"describe_ontology": {verb: "read", target: docACLListing},
	// ontology_signals names no document and returns counts and ids over every scope
	// of the tenant, so no rule on a document answers it: it is answered before this
	// guard and refuses every caller but the operator itself (document_ontology_signals.go).
	"ontology_signals": {verb: "read", target: docACLListing},
	// node_stats reads every document of the tenant scope whatever the call's scope:
	// it refuses a caller whose rules hide any of them itself, and writes only the
	// node_stats table, never a document (document_node_stats.go). Each proposal
	// modes misfits and assign file asks what propose_statement asks (document_node_misfits.go,
	// document_node_assign.go),
	// and each mode split files what propose_entity asks (document_node_split.go).
	"node_stats": {verb: "read", target: docACLListing},
	// cluster reads every document of the tenant scope as node_stats does, and refuses
	// a caller whose rules hide any of them itself. The draft it writes goes through
	// create_document and create_chunk, each asking what it asks of a caller's own
	// write (document_cluster_draft.go).
	clusterOp: {verb: "read", target: docACLListing},
	// cluster_edit is gated as cluster; each chunk write it makes goes through
	// create_chunk, move_chunk, delete_chunk or update_chunk, each asking what it asks
	// of a caller's own write (document_cluster_edit.go).
	clusterEditOp: {verb: "read", target: docACLListing},
	// measure reads the series stored beside the documents; it asks read on the
	// ontology document itself. The series are computed from the documents every
	// member may read (RFC GM C8), so every such reader gets the same rows.
	"measure": {verb: "read", target: docACLListing},
	// effective_policy reports the policy the ontology's concepts set on the document
	// it names: asked read on that document, as get_document is. It asks read on the
	// ontology document itself before it shows any concept.
	"effective_policy": {verb: "read", target: docACLDocument},
	// memberships reports where the document it names is placed: asked read on that
	// document, as get_document is. It asks read on the ontology document itself
	// before it shows a class above the document's type or any taxonomy.
	"memberships": {verb: "read", target: docACLDocument},
	// place names many documents, or a query: it asks read on each document itself
	// and answers one the caller may not read as one that does not exist; a query's
	// hits come from search, which ranks only what the caller may read
	// (document_place.go).
	"place": {verb: "read", target: docACLListing},
	// extract_citations reads the document or chunk it names; resolving a citation
	// asks read on the cited work through resolve_anchor.
	"extract_citations": {verb: "read", target: docACLChunkOrDocument},
	// classify reads the document; with write:propose it asks write on it, and
	// propose / link on each statement's ends, itself.
	"classify": {verb: "read", target: docACLDocument},
	// accept_classification changes the document's type and accepts statements:
	// write on the document here; each statement's ruling asks its own ends.
	"accept_classification": {verb: "write", target: docACLDocument},
	// A lease guards a pass over the whole scope and changes no content: it asks
	// propose, the verb a statement-maintaining driver already needs there.
	"lease":   {verb: "propose", target: docACLScope},
	"release": {verb: "propose", target: docACLScope},
	// Annotations: writing one changes no content but what readers are shown
	// about a document, so it asks write on that document.
	"set_annotation":    {verb: "write", target: docACLChunkOrDocument},
	"delete_annotation": {verb: "write", target: docACLChunkOrDocument},
	// get_annotation answers what the caller may read and leaves the rest out: a
	// folder's annotation is asked about through its _annotation document,
	// which is readable only with every document it covers.
	"get_annotation":    {verb: "read", target: docACLListing, filter: docListAnnotations},
	"annotation_inputs": {verb: "read", target: docACLChunkOrDocument},
	"list_annotations":  {verb: "read", target: docACLListing, filter: docListAnnotations},
	"query_chunks":      {verb: "read", target: docACLChunkList},
	"add_tags":          {verb: "write", target: docACLChunkOrDocument},
	"remove_tags":       {verb: "write", target: docACLChunkOrDocument},
	"list_tags":         {verb: "read", target: docACLChunkOrDocument},
	"define_type":       {verb: "write", target: docACLDocumentField},
	"list_types":        {verb: "read", target: docACLDocumentField},
	"set_asset":         {verb: "write", target: docACLChunk},
	"get_asset":         {verb: "read", target: docACLChunk},
	"export_md":         {verb: "read", target: docACLDocument},
	"import_md":         {verb: "write", target: docACLImport},
	"export_canvas":     {verb: "read", target: docACLDocument},
	"import_canvas":     {verb: "write", target: docACLNew},
	"history":           {verb: "read", target: docACLChunk},
	"get_version":       {verb: "read", target: docACLChunk},
	"diff":              {verb: "read", target: docACLChunk},
	"backlinks":         {verb: "read", target: docACLScope},
	"search":            {verb: "read", target: docACLListing, filter: docListChunks},
	"related":           {verb: "read", target: docACLScope},
	"unlinked_mentions": {verb: "read", target: docACLScope},
	// Binding a document to an outside copy and syncing it ask the sync verb
	// (RFC IC 3.8) and write beside it, as they asked write alone before; a
	// binding is read with read. docSyncVerbOps lists every op the verb is asked
	// on. resolve_conflict (RFC IC P3) writes both sides as a sync does; a
	// conflict record is read with read, and list_conflicts leaves out the
	// records of documents the caller may not read.
	"set_remote":       {verb: "sync", also: "write", target: docACLDocument},
	"sync":             {verb: "sync", also: "write", target: docACLDocument},
	"unbind":           {verb: "sync", also: "write", target: docACLDocument},
	"diff_remote":      {verb: "read", target: docACLDocument},
	"get_binding":      {verb: "read", target: docACLDocument},
	"list_bindings":    {verb: "read", target: docACLListing, filter: docListBindings},
	"resolve_conflict": {verb: "sync", also: "write", target: docACLDocument},
	"list_conflicts":   {verb: "read", target: docACLListing, filter: docListConflicts},
	// Releases (RFC IB) ask per document themselves: take_release refuses whole when
	// any document of its set is unreadable (Q4) and asks write on the root path;
	// get/list/delete ask read of each recorded document at its recorded Path names,
	// leaving out (or answering as missing) a release the caller may not read.
	"take_release":   {verb: "read", target: docACLListing},
	"list_releases":  {verb: "read", target: docACLListing},
	"get_release":    {verb: "read", target: docACLListing},
	"delete_release": {verb: "read", target: docACLListing},
	// release_snapshot and release_diff read a release as get_release does, whole or
	// not at all; release_diff asks a read of each live document it compares.
	"release_snapshot": {verb: "read", target: docACLListing},
	"release_diff":     {verb: "read", target: docACLListing},
}

// docACL is the caller's set for one Document call.
type docACL struct {
	d   *Document
	eff *authz.Effective
	key sqlmem.ScopeKey
	// pathSensitive: some rule names part of this scope, so a document's
	// answer depends on its path. Without one, the bare scope answers for
	// every document and no name is looked up.
	pathSensitive bool
	paths         map[string][]string // document id → its Path-tree names, loaded once
	// indexed: names come from the reverse lookup (DirentListByDocuments), per
	// document or primed in batches, instead of one listing of the whole tree.
	// A caller that asks about a page of a large scope (graph_snapshot) turns it
	// on; one that asks about most of the scope keeps the single listing.
	indexed bool
	byDoc   map[string][]string // indexed mode: document id → names (nil = none), as asked
	// ontDocs is the tenant ontology's documents, read once per set the first time a
	// name is asked for in the tenant scope (nil = not read yet).
	ontDocs *ontologyDocs
}

// newDocACL returns the caller's set for this scope, or nil when there is none.
func (d *Document) newDocACL(ctx context.Context, key sqlmem.ScopeKey) *docACL {
	eff := tools.CallerACL(ctx)
	if eff == nil {
		return nil
	}
	return &docACL{d: d, eff: eff, key: key, pathSensitive: eff.HasInstanceRules("document", key.Scope)}
}

func (a *docACL) resource(path string) authz.Resource {
	name := a.key.Scope
	if path != "" && path != "/" {
		name += ":" + path
	}
	r := authz.Resource{Type: "document", Name: name}
	if a.key.Scope == "user" {
		r.Owner = a.key.ScopeID
	}
	return r
}

// docDenied is the refusal: the op, the verb and the name that was refused.
func docDenied(op, verb string, res authz.Resource) *tools.Result {
	r := errPermission(fmt.Sprintf("Document %s: the caller's access-control rules do not allow %s on %s:%s", op, verb, res.Type, res.Name),
		"This document is outside what the caller may "+verb+"; do not retry it. Work with a document the caller may reach.")
	return &r
}

// path asks verb about one Path-tree name.
func (a *docACL) path(ctx context.Context, op, verb, path string) *tools.Result {
	res := a.resource(path)
	if !tools.ACLAllowsInstance(ctx, a.eff, verb, res) {
		return docDenied(op, verb, res)
	}
	return nil
}

// scope asks verb about every document of scope (the caller's own when "").
func (a *docACL) scope(ctx context.Context, op, verb, scope string) *tools.Result {
	res := a.resource("")
	if scope != "" {
		res = authz.Resource{Type: "document", Name: scope}
	}
	if !tools.ACLAllowsScope(ctx, a.eff, verb, res) {
		return docDenied(op, verb, res)
	}
	return nil
}

// useIndex switches name lookups to the reverse index. Nil-safe.
func (a *docACL) useIndex() {
	if a != nil {
		a.indexed = true
	}
}

// primeNames fetches, in one indexed lookup per batch, the names of the given
// documents not asked about yet, so a page's readability checks cost one query
// rather than one per document. A no-op unless indexed and path-sensitive (only
// then is a name ever asked for).
func (a *docACL) primeNames(ctx context.Context, docIDs []string) error {
	if a == nil || !a.indexed || !a.pathSensitive {
		return nil
	}
	var missing []string
	for _, id := range docIDs {
		if _, known := a.byDoc[id]; !known && id != "" {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	names, err := a.d.namesOfDocuments(ctx, a.key, missing)
	if err != nil {
		return err
	}
	if a.byDoc == nil {
		a.byDoc = map[string][]string{}
	}
	for _, id := range missing {
		a.byDoc[id] = names[id]
	}
	return nil
}

// namesOf returns the Path-tree names of a document in this scope. A scheme document
// the tenant ontology references answers with the ontology's names (RFC GM P1.5, owner
// ruling Q1): it holds the ontology's concepts, so a reader the ontology is hidden from
// must not reach them through the scheme document's own name, and a rule on that name
// does not decide it.
func (a *docACL) namesOf(ctx context.Context, docID string) ([]string, error) {
	docs, err := a.ontologyDocs(ctx)
	if err != nil {
		return nil, err
	}
	if docs.isScheme(docID) {
		docID = docs.main
	}
	if a.indexed {
		if err := a.primeNames(ctx, []string{docID}); err != nil {
			return nil, err
		}
		return a.byDoc[docID], nil
	}
	if a.paths == nil {
		paths, err := a.d.documentNames(ctx, a.key)
		if err != nil {
			return nil, err
		}
		a.paths = paths
	}
	return a.paths[docID], nil
}

// ontologyDocs is the tenant ontology's documents for this set's scope, read once. It
// FAILS CLOSED: a set that cannot be read is an error, never "no scheme documents",
// which would read a scheme document under its own names. Outside the tenant scope,
// and for a set with no Document tool behind it, it is empty.
func (a *docACL) ontologyDocs(ctx context.Context) (ontologyDocs, error) {
	if a.key.Scope != "tenant" || a.d == nil {
		return ontologyDocs{}, nil
	}
	if a.ontDocs == nil {
		docs, err := a.d.ontologyDocSet(ctx, a.key)
		if err != nil {
			return ontologyDocs{}, fmt.Errorf("which documents are the tenant ontology's: %w", err)
		}
		a.ontDocs = &docs
	}
	return *a.ontDocs, nil
}

// namesOfDocuments maps each of the given documents to its Path-tree names
// through the reverse index; a document with no name is absent.
func (d *Document) namesOfDocuments(ctx context.Context, key sqlmem.ScopeKey, docIDs []string) (map[string][]string, error) {
	rows, err := d.Store.DirentListByDocuments(ctx, direntTenant(ctx), key.Scope, direntScopeID(key), docIDs)
	if err != nil {
		return nil, err
	}
	return namesByDocument(rows), nil
}

// namesByDocument groups document dirents by the document they name.
func namesByDocument(rows []store.DirentRow) map[string][]string {
	paths := map[string][]string{}
	for _, r := range rows {
		if r.Kind != "document" {
			continue
		}
		var ref struct {
			DocumentID string `json:"document_id"`
		}
		_ = json.Unmarshal(r.ResourceRef, &ref)
		if ref.DocumentID != "" {
			paths[ref.DocumentID] = append(paths[ref.DocumentID], r.ParentPath+r.Name)
		}
	}
	return paths
}

// documentNames maps each document of the scope to its Path-tree names.
func (d *Document) documentNames(ctx context.Context, key sqlmem.ScopeKey) (map[string][]string, error) {
	rows, err := d.Store.DirentListUnder(ctx, direntTenant(ctx), key.Scope, direntScopeID(key), "/")
	if err != nil {
		return nil, err
	}
	return namesByDocument(rows), nil
}

// permits is readable's question for any verb: whether the set allows verb on
// the document at every name it is filed under (its whole scope when it is
// filed nowhere, or docID is ""), without a log line per document. A nil set
// permits everything, as everywhere on this tool.
func (a *docACL) permits(ctx context.Context, verb, docID string) (bool, error) {
	if a == nil {
		return true, nil
	}
	return a.everyName(ctx, docID, func(res authz.Resource) bool { return tools.ACLFilterAllows(ctx, a.eff, verb, res) })
}

// grants is permits for a verb held only by grant (review): a rule must ALLOW
// it at every name, whatever the rollout mode, and a nil set grants nothing.
func (a *docACL) grants(ctx context.Context, verb, docID string) (bool, error) {
	if a == nil {
		return false, nil
	}
	return a.everyName(ctx, docID, func(res authz.Resource) bool { return authz.Grants(ctx, a.eff, verb, res) })
}

// everyName asks allows about the document at each of its names.
func (a *docACL) everyName(ctx context.Context, docID string, allows func(authz.Resource) bool) (bool, error) {
	names := []string{""}
	if a.pathSensitive && docID != "" {
		n, err := a.namesOf(ctx, docID)
		if err != nil {
			return false, err
		}
		if len(n) > 0 {
			names = n
		}
	}
	for _, p := range names {
		if !allows(a.resource(p)) {
			return false, nil
		}
	}
	return true, nil
}

// document asks verb about a document at every name it is filed under.
func (a *docACL) document(ctx context.Context, op, verb, docID string) (*tools.Result, error) {
	if withheld, err := a.annotationDocumentWithheld(ctx, docID); err != nil {
		return nil, err
	} else if withheld {
		r := errNotFound(op+": no such document: "+docID, "")
		return &r, nil
	}
	if !a.pathSensitive {
		return a.path(ctx, op, verb, ""), nil
	}
	names, err := a.namesOf(ctx, docID)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return a.path(ctx, op, verb, ""), nil
	}
	for _, p := range names {
		if r := a.path(ctx, op, verb, p); r != nil {
			return r, nil
		}
	}
	return nil, nil
}

// readable is document's read question for a listing: no log line per row.
func (a *docACL) readable(ctx context.Context, docID string) (bool, error) {
	// A folder's annotation document speaks for every document it covers.
	if withheld, err := a.annotationDocumentWithheld(ctx, docID); err != nil || withheld {
		return false, err
	}
	return a.readableByName(ctx, docID)
}

// readableByName is readable without the annotation-document question: whether
// the set allows reading the document at every name it is filed under. A caller
// that never shows a folder's annotation document (Path ls counts, RFC HA) asks
// this alone and spares the one query per document that question costs.
func (a *docACL) readableByName(ctx context.Context, docID string) (bool, error) {
	if !a.pathSensitive {
		return tools.ACLFilterAllows(ctx, a.eff, "read", a.resource("")), nil
	}
	names, err := a.namesOf(ctx, docID)
	if err != nil {
		return false, err
	}
	if len(names) == 0 {
		names = []string{""}
	}
	for _, p := range names {
		if !tools.ACLFilterAllows(ctx, a.eff, "read", a.resource(p)) {
			return false, nil
		}
	}
	return true, nil
}

// limitsReading reports whether the set can deny reading some document of this
// scope: a rule naming part of it, or a deny on the whole scope. Nil (no set)
// limits nothing.
func (a *docACL) limitsReading(ctx context.Context) (bool, error) {
	if a == nil {
		return false, nil
	}
	if a.pathSensitive {
		return true, nil
	}
	ok, err := a.readable(ctx, "")
	return !ok, err
}

// chunk asks verb about the document holding a chunk. A chunk that does not
// exist asks nothing: the op reports it missing, as it would to anyone.
func (a *docACL) chunk(ctx context.Context, op, verb, chunkID string) (*tools.Result, error) {
	if chunkID == "" {
		return nil, nil
	}
	row, ok, err := a.d.getChunkRow(ctx, a.key, chunkID)
	if err != nil || !ok {
		return nil, err
	}
	return a.document(ctx, op, verb, row.DocumentID)
}

// guardDocumentACL asks the op's question before it runs. It returns the
// caller's set (nil: none) so the op's answer can be filtered, or a refusal.
func (d *Document) guardDocumentACL(ctx context.Context, key sqlmem.ScopeKey, in docInput) (*docACL, *tools.Result, error) {
	a := d.newDocACL(ctx, key)
	if a == nil {
		return nil, nil, nil
	}
	rule, ok := docACLOps[in.Op]
	if !ok {
		spec, _ := authz.TypeSpecOf("document")
		for _, verb := range spec.Verbs {
			if r := a.scope(ctx, in.Op, verb, ""); r != nil {
				return a, r, nil
			}
		}
		return a, nil, nil
	}
	// A read of a release asks about the documents at the names the release recorded
	// (releaseReadable, RFC IB §3.4), not about the live document of that id, which
	// may since have moved, been renamed or been deleted.
	if in.Release != "" && releaseReadOps[in.Op] {
		rule = docACLRule{verb: "read", target: docACLListing}
	}
	op, verb := in.Op, rule.verb
	// across_scopes reads the subject in the caller's other scopes too.
	if in.Across {
		for _, sc := range []string{"agent", "user", "tenant"} {
			if sc == key.Scope {
				continue
			}
			if r := a.scope(ctx, op, "read", sc); r != nil {
				return a, r, nil
			}
		}
	}
	var refusal *tools.Result
	var err error
	check := func(f func() (*tools.Result, error)) {
		if refusal == nil && err == nil {
			refusal, err = f()
		}
	}
	doc := func(id string) func() (*tools.Result, error) {
		return func() (*tools.Result, error) {
			if id == "" {
				return nil, nil
			}
			return a.document(ctx, op, verb, id)
		}
	}
	chunk := func(id string) func() (*tools.Result, error) {
		return func() (*tools.Result, error) { return a.chunk(ctx, op, verb, id) }
	}
	wholeScope := func() (*tools.Result, error) { return a.scope(ctx, op, verb, ""), nil }
	// statementEnds asks about both endpoint documents of a statement (RFC FN). An
	// id that is not a statement asks nothing, like a missing chunk.
	statementEnds := func(id string) func() (*tools.Result, error) {
		return func() (*tools.Result, error) {
			if id == "" {
				return nil, nil
			}
			s, err := d.statementByID(ctx, key, id)
			if err != nil || s == nil {
				return nil, err
			}
			if r, err := a.chunk(ctx, op, verb, s.FromID); r != nil || err != nil {
				return r, err
			}
			return a.chunk(ctx, op, verb, s.ToID)
		}
	}

	switch rule.target {
	case docACLNew, docACLListing:
		// createDocument asks about the new name; a listing is filtered.
	case docACLDocument:
		// Every id the call names: an op that prefers document_id over id must
		// not be steered past the check by naming a different one in each.
		ids := []string{in.ID, in.DocumentID}
		if in.ID == "" && in.DocumentID == "" && in.Path != "" {
			if id, perr := d.docIDFromInput(ctx, key, in); perr == nil {
				ids = append(ids, id)
			}
		}
		for _, id := range ids {
			check(doc(id))
		}
		if rule.also != "" {
			for _, id := range ids {
				if id != "" {
					check(func() (*tools.Result, error) { return a.document(ctx, op, rule.also, id) })
				}
			}
		}
	case docACLDocumentField:
		if in.DocumentID == "" {
			check(wholeScope)
		} else {
			check(doc(in.DocumentID))
		}
	case docACLChunk:
		check(chunk(in.ID))
	case docACLChunkOrDocument:
		switch {
		case in.ID != "":
			check(chunk(in.ID))
		case in.DocumentID != "":
			check(doc(in.DocumentID))
		default:
			check(wholeScope)
		}
	case docACLCreateChunk:
		check(doc(in.DocumentID))
		check(chunk(in.ParentID))
		check(chunk(in.AfterID))
	case docACLMoveChunk:
		check(chunk(in.ID))
		check(chunk(in.NewParentID))
	case docACLLink:
		check(chunk(in.FromID))
		check(chunk(in.ToID))
		// unlink_chunks by statement id names no endpoint itself.
		if in.ID != "" {
			check(statementEnds(in.ID))
		}
	case docACLStatement:
		check(statementEnds(in.ID))
		check(chunk(in.FromID))
		check(chunk(in.ToID))
	case docACLMaintain:
		check(statementEnds(in.ID))
		check(statementEnds(in.SurvivorID))
		check(chunk(in.ChunkID))
	case docACLSetPath:
		// Read as well as write: a name is what the rules judge a document by,
		// so naming one is not for a caller who may not read it (see aclSubtree).
		for _, id := range []string{in.ID, in.DocumentID} {
			if id != "" {
				check(func() (*tools.Result, error) { return a.document(ctx, op, "read", id) })
			}
		}
		check(doc(in.ID))
		check(doc(in.DocumentID))
		if canonical, perr := normalizePath(in.Path); perr == nil {
			check(func() (*tools.Result, error) { return a.path(ctx, op, verb, canonical), nil })
		}
	case docACLImport:
		check(doc(in.DocumentID))
	case docACLSupersede:
		check(chunk(in.SupersedesID))
		check(chunk(in.ID))
	case docACLJudge:
		if in.ID != "" {
			check(chunk(in.ID))
			check(statementEnds(in.ID))
		} else if in.NaturalKey != "" {
			check(func() (*tools.Result, error) {
				id, kerr := d.chunkIDByNaturalKey(ctx, key, in.NaturalKey)
				if kerr != nil {
					return nil, kerr
				}
				return a.chunk(ctx, op, verb, id)
			})
		}
	case docACLScope:
		check(wholeScope)
	case docACLChunkList:
		// queryChunks takes its raw-sql path on exactly in.SQL != "", so the check
		// and the op cannot disagree about which one runs.
		if in.SQL == "" && in.DocumentID != "" {
			check(doc(in.DocumentID))
		} else {
			check(wholeScope)
		}
	case docACLTenantScope:
		check(func() (*tools.Result, error) { return a.scope(ctx, op, verb, "tenant"), nil })
	}
	return a, refusal, err
}

// filterListing drops from a listing's answer every entry whose document the
// caller may not read. The listing is a search: what is not readable is
// absent, never refused (RFC EZ §1.6).
func (a *docACL) filterListing(ctx context.Context, op string, res tools.Result) tools.Result {
	rule := docACLOps[op]
	if a == nil || rule.filter == nil || res.IsError {
		return res
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(res.Text), &body); err != nil {
		return errFrom("Document "+op+": filter by access control: "+err.Error(), err)
	}
	entries, _ := body[rule.filter.key].([]any)
	kept := make([]any, 0, len(entries))
	for _, e := range entries {
		m, _ := e.(map[string]any)
		keep := true
		for _, f := range rule.filter.fields {
			id, _ := m[f].(string)
			if id == "" {
				keep = keep && !rule.filter.required
				continue
			}
			ok, err := a.readable(ctx, id)
			if err != nil {
				return errFrom("Document "+op+": filter by access control: "+err.Error(), err)
			}
			if !ok {
				keep = false
				break
			}
		}
		if keep {
			kept = append(kept, e)
		}
	}
	if len(kept) == len(entries) {
		return res
	}
	body[rule.filter.key] = kept
	out, err := json.Marshal(body)
	if err != nil {
		return errFrom("Document "+op+": filter by access control: "+err.Error(), err)
	}
	res.Text = string(out)
	return res
}

// aclRefuseNewName is createDocument's question: may the caller file a new
// document at canonical.
func (d *Document) aclRefuseNewName(ctx context.Context, key sqlmem.ScopeKey, op, canonical string) *tools.Result {
	a := d.newDocACL(ctx, key)
	if a == nil {
		return nil
	}
	return a.path(ctx, op, "write", canonical)
}
