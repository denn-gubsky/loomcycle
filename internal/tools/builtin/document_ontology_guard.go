package builtin

// document_ontology_guard.go — an agent may PROPOSE an entity type, never decide one
// (RFC CA phase 2).
//
// THE HOLE THIS CLOSES. Phase 1 made a proposal inert and gave the operator accept /
// reject on a dedicated route. That narrowing was real for the UI and unenforced
// underneath: `scope=tenant` on the Document tool is write authority over the whole
// ontology document, so an agent holding it could create a live type outright, or clear
// its own proposal's status and call the result reviewed. A review gate that the thing
// being reviewed can open is ceremony.
//
// So on the TENANT ONTOLOGY DOCUMENT, and only there, an agent's tool call may:
//
//	create_chunk  — only with status `proposed` (an inert suggestion)
//	update_chunk  — refused
//	delete_chunk  — refused
//
// The operator's own surfaces are unaffected: the confirm toggle, accept/reject, adopt,
// and the Web UI's document editor all run with the operator marker stamped, which no
// run path sets and no wire field can claim.
//
// WHY NOT KEY ON THE IDENTITY the off-run path already stamps: it uses a synthetic agent
// id, and `POST /v1/runs` accepts a caller-supplied `agent_id`, so a run could claim that
// value and be read as the operator. The marker is a context value with no wire form.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// refusal wraps an error result so the guard reads as a gate rather than a failure.
func refusal(r tools.Result) *tools.Result {
	return &r
}

// proposalBodyMax bounds the evidence a single proposal can carry.
//
// The body reaches an operator's config document and the panel renders it, so an
// unbounded one is a way to make the ontology page unreadable. Generous enough for
// counts and a few example facts, which is what evidence looks like.
const proposalBodyMax = 4000

// guardOntologyWrite refuses an agent's attempt to author or resolve a live entity.
//
// Returns a non-nil result when the call must be refused. Cheap on the common path: the
// ontology document only exists at tenant scope, so a call on any other scope returns
// immediately without touching the store.
func (d *Document) guardOntologyWrite(ctx context.Context, key sqlmem.ScopeKey, op string, in docInput) *tools.Result {
	// Only the operator plane decides, and only off-run (tools.IsOperatorPlane):
	// a run id here means an agent reached the call, and a member is held to
	// what an agent may do (RFC FY Part B).
	if tools.IsOperatorPlane(ctx) || key.Scope != "tenant" {
		return nil
	}
	if !ontologyWriteOp(op) {
		return nil // a read, or an op that cannot reach a document's content
	}
	// By the RECORDED id (document_ontology_identity.go), whatever the document is named
	// now, plus every scheme document an in-force scheme entry references (RFC GM P1.5:
	// the same guard, RFC FO 3.4a condition 1). FAILS CLOSED for these write ops: not
	// knowing which documents are the ontology's must not read as "this is not one".
	docs, err := d.ontologyDocSet(ctx, key)
	if err != nil {
		return refusal(errFrom("could not determine which documents are the tenant ontology's, so this "+
			"write is refused: "+err.Error(), err))
	}
	if docs.main == "" {
		return nil // no ontology document in this tenant — nothing to protect
	}
	// Which documents does this call touch? EVERY field a guarded handler addresses a
	// document by is resolved the way that handler resolves it, and the call is judged
	// on all of them: picking one (document_id, else id) let a call carry an unrelated
	// document_id while its handler acted on the ontology chunk named by id.
	own, related := d.guardTargets(ctx, key, op, in)
	docID := "" // the ontology document the call reaches: its own target first
	for _, t := range append(own, related...) {
		if docID == "" && docs.has(t) {
			docID = t
		}
	}
	if docID == "" {
		// Disagreeing addresses outside the ontology are the handlers' business: the
		// consolidator names its home document beside a natural key that fact homing or
		// a subject merge has moved, and upsert_chunk follows the key.
		return nil
	}
	if len(own) > 1 {
		return refusal(errValidation("the call names more than one document ("+strings.Join(own, ", ")+
			") in the fields that address its target, one of them the ontology; they must agree",
			"Pass one document, by one of its addresses."))
	}

	if op == "create_chunk" || op == "upsert_chunk" {
		if !strings.EqualFold(strings.TrimSpace(in.Status), memrank.OntologyStatusProposed) {
			return refusal(errValidation("an agent may only add a PROPOSED entity to the ontology: pass "+
				"status=\""+memrank.OntologyStatusProposed+"\" (or use op=propose_entity, which "+
				"does it for you). An entity that is in force is the operator's decision, and "+
				"accepting a proposal is a separate operator action.", ""))
		}
		// Only a NEW chunk is a proposal. An upsert whose key names an existing chunk
		// rewrites it in place, so a "proposed" upsert over an accepted (or rejected)
		// entity would edit it and drop it back to proposed. Re-filing a chunk that is
		// itself still a proposal stays allowed.
		self := ""
		if op == "upsert_chunk" {
			existing, status, err := d.ontologyChunkByNaturalKey(ctx, key, docs.ids(), in.NaturalKey)
			if err != nil {
				return refusal(errFrom("could not check the natural key against the ontology, so this "+
					"write is refused: "+err.Error(), err))
			}
			if existing != "" && !strings.EqualFold(strings.TrimSpace(status), memrank.OntologyStatusProposed) {
				return refusal(errPermission("an agent may not modify the ontology document: natural_key "+
					strconv.Quote(in.NaturalKey)+" names an entity that is not a proposal, and an upsert "+
					"would rewrite it. Propose a NEW entity under its own key instead.", ""))
			}
			self = existing
		}
		// The proposal marks are propose_entity's and import_scheme's to write: a forged
		// one would be accepted as structured data an operator never saw filed, and would
		// block the real filing as already proposed.
		if mk := proposalMarkIn(in.Fields); mk != "" {
			return refusal(errPermission("an agent may not write the "+mk+" mark into an ontology chunk's fields; "+
				"file the proposal with op=propose_entity (or import_scheme), which writes it", ""))
		}
		// Accepting would put the body in force as written: a lock is the operator's to
		// write (RFC GQ P2.3).
		if r := lockedProposalRefusal(op, in.Body); r != nil {
			return r
		}
		// Held to propose_entity's rules (RFC GQ P2.1): nothing filed under a retired
		// entry, and no proposal of a retired entry's name. Fails closed, like the rest.
		r, err := d.retiredProposalRefusal(ctx, key, docID, self, in.ParentID, in.Title)
		if err != nil {
			return refusal(errFrom("could not check the proposal against the retired entries, so this "+
				"write is refused: "+err.Error(), err))
		}
		return r
	}
	what := "the ontology document"
	if docs.isScheme(docID) {
		what = "the ontology document or a scheme document it references"
	}
	return refusal(errPermission("an agent may not modify "+what+" — it may only add a "+
		"proposal (op=propose_entity). Resolving one, editing a live entity, importing "+
		"over the document, re-homing it, or removing anything is the operator's decision.", ""))
}

// ontologyChunkByNaturalKey returns the chunk of the ontology's documents (ontologyIDs:
// the main document and its scheme documents) holding key, and its status; "" when no
// ontology chunk holds it.
func (d *Document) ontologyChunkByNaturalKey(ctx context.Context, key sqlmem.ScopeKey, ontologyIDs []string, naturalKey string) (id, status string, err error) {
	nk := strings.TrimSpace(naturalKey)
	if nk == "" || len(ontologyIDs) == 0 {
		return "", "", nil
	}
	ph, args := inPlaceholders(ontologyIDs)
	res, err := d.query(ctx, key, `SELECT c.id, coalesce(c.status, '') FROM chunk_memory_meta m JOIN chunks c ON c.deleted_at IS NULL AND c.id = m.chunk_id
		  WHERE m.natural_key = ? AND c.document_id IN (`+ph+`) LIMIT 1`, append([]any{nk}, args...)...)
	if err != nil || len(res.Rows) == 0 || len(res.Rows[0]) < 2 {
		return "", "", err
	}
	return asStr(res.Rows[0][0]), asStr(res.Rows[0][1]), nil
}

// guardTargets resolves the document behind each addressing field of a guarded op, the
// way its handler does. own are the fields that name the call's target — they must
// agree (as docIDFromInput requires of id and document_id); related are the fields that
// name a neighbour the op acts beside (a parent, a sibling, the chunk superseded, the
// edition amended), which must not be the ontology either. A field that resolves to
// nothing is left to the handler to refuse.
//
// Census of the guarded handlers' fields: document_id, id (a chunk, else a document),
// path (an address everywhere but set_path, where it is the name being given),
// natural_key (upsert_chunk, judge_fact), work_key (import_md reimport), parent_id and
// after_id (create_chunk), new_parent_id (move_chunk), supersedes_id
// (supersede_chunk), amending_document_id (import_md).
func (d *Document) guardTargets(ctx context.Context, key sqlmem.ScopeKey, op string, in docInput) (own, related []string) {
	seen := map[string]bool{}
	addOwn := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			own = append(own, id)
		}
	}
	chunkDoc := func(id string) string {
		if id == "" {
			return ""
		}
		return d.documentIDForChunk(ctx, key, strings.TrimSpace(id))
	}
	addOwn(strings.TrimSpace(in.DocumentID))
	if id := strings.TrimSpace(in.ID); id != "" {
		if doc := chunkDoc(id); doc != "" {
			addOwn(doc)
		} else {
			addOwn(id)
		}
	}
	if in.Path != "" && op != "set_path" {
		if id, err := d.docIDFromInput(ctx, key, docInput{Path: in.Path}); err == nil {
			addOwn(id)
		}
	}
	// restore_document names deleted rows, which the lookups above skip: its
	// chunk's document, and the document a deleted name belonged to (RFC HW).
	if op == "restore_document" {
		if c := strings.TrimSpace(in.ChunkID); c != "" {
			if res, err := d.query(ctx, key, `SELECT document_id FROM chunks WHERE id = ? LIMIT 1`, c); err == nil && len(res.Rows) > 0 {
				addOwn(asStr(res.Rows[0][0]))
			}
		}
		if in.ID == "" && in.Path != "" {
			if id, err := d.deletedDocByPath(ctx, key, in.Path); err == nil {
				addOwn(id)
			}
		}
	}
	if nk := strings.TrimSpace(in.NaturalKey); nk != "" {
		if res, err := d.query(ctx, key, `SELECT c.document_id FROM chunk_memory_meta m JOIN chunks c ON c.deleted_at IS NULL AND c.id = m.chunk_id
			  WHERE m.natural_key = ? LIMIT 1`, nk); err == nil && len(res.Rows) > 0 && len(res.Rows[0]) > 0 {
			addOwn(asStr(res.Rows[0][0]))
		}
	}
	if wk := strings.TrimSpace(in.WorkKey); wk != "" && op == "import_md" {
		if id, _, _, err := d.documentByWorkKey(ctx, key, wk); err == nil {
			addOwn(id)
		}
	}
	for _, c := range []string{in.ParentID, in.AfterID, in.NewParentID, in.SupersedesID} {
		if doc := chunkDoc(c); doc != "" {
			related = append(related, doc)
		}
	}
	if a := strings.TrimSpace(in.AmendingDocumentID); a != "" {
		related = append(related, a)
	}
	return own, related
}

// ontologyWriteOp reports whether op can create, alter, retire or re-home an entity of
// the ontology: create_chunk/upsert_chunk only as a proposal, every other one not at all.
//
// EVERY such op — and the list is no longer kept by hand beside a dispatch that grows:
// each op dispatch serves is in exactly one of this, documentReadOp and
// ontologyGuardExemption, which TestDocumentOps_EveryOpIsClassifiedForTheOntologyGuard
// enforces. The hand-kept version missed four routes at first (import_md,
// import_canvas, supersede_chunk, delete_document / set_path) and later set_remote and
// sync, which bind the document to a peer and pull the peer's chunks over it, and the
// tag, type and asset writes.
func ontologyWriteOp(op string) bool {
	switch op {
	case "create_chunk", "upsert_chunk",
		"update_chunk", "delete_chunk", "move_chunk", "reorder_chunk",
		"supersede_chunk", "import_md", "import_canvas", "delete_document", "set_path",
		"set_remote", "sync", "unbind", "resolve_conflict", "add_tags", "remove_tags", "define_type", "set_asset", "restore_document",
		"judge_fact", "classify", "mark_source":
		return true
	}
	return false
}

// documentReadOp reports the ops that change nothing in the scope.
func documentReadOp(op string) bool {
	switch op {
	case "get_document", "documents_summary", "query_documents", "graph_snapshot",
		"get_chunk", "lineage", "graph_recall", "verbatim_answer", "verification_stats", "list_facts",
		"get_edges", "get_edge", "list_statements", "describe_ontology", ontologySignalsOp, "measure", "effective_policy", "memberships", "place", "query_chunks",
		"list_tags", "list_types", "get_asset", "export_md", "export_canvas", "history",
		"get_version", "diff", "backlinks", "search", "related", "unlinked_mentions",
		"diff_remote", "get_annotation", "annotation_inputs", "list_annotations", "list_deleted",
		"list_releases", "get_release", "release_snapshot", "release_diff", "list_bindings", "get_binding", "list_conflicts":
		return true
	}
	return false
}

// ontologyGuardExemption says why a write op is not asked by the ontology guard, ""
// for any other op. Each reason is a claim about what the op can reach.
func ontologyGuardExemption(op string) string {
	switch op {
	case "create_document":
		return "makes a new document; the reserved names are refused by reservedTargetRefusal"
	case "copy_documents", "move_documents":
		return "planCopy refuses the ontology as a member of the set and as a target name"
	case "take_release", "delete_release":
		return "writes the release tables beside the documents, never a chunk; releaseSet refuses the ontology's documents"
	case "propose_entity", "import_scheme", "propose_subject":
		return "files an inert proposal, which is what an agent may do to the ontology"
	case "remember":
		return "writes only the scope's entity document, which the runtime chooses"
	case "link_chunks", "unlink_chunks", "propose_statement", "accept_statement",
		"reject_statement", "judge_statements", "maintain_statement", "extract_citations":
		return "writes statements (edges and their evidence), never a document's chunks"
	case "accept_classification":
		return "the operator's ruling only (refused inside a run), which sets the root's type and tags"
	case "resolve_anchor":
		return "may file a placeholder for a cited work, which is a new document"
	case "lease", "release":
		return "writes the scope's lease table, not a document"
	case "set_annotation", "delete_annotation":
		return "writes the annotation table beside a document, never its chunks"
	case "find_duplicates":
		return "files its proposals through propose_statement, which passes every gate itself"
	case clusterOp:
		return "writes one new document under " + clusterDraftsPath + ", through create_document, update_chunk and create_chunk, each passing every gate itself, and the taxonomy_draft_clusters table beside it"
	case clusterEditOp:
		return "edits a draft under " + clusterDraftsPath + " through create_chunk, move_chunk, delete_chunk and update_chunk, each passing every gate itself, and the taxonomy_draft_clusters table beside it"
	case "node_stats":
		return "writes the node_stats and node_definitions tables beside the documents (mode compute), never a chunk; modes misfits and assign file their proposals through propose_statement and mode split through propose_entity, each passing every gate itself"
	}
	return ""
}

// documentIDForChunk returns the document a chunk belongs to, or "".
func (d *Document) documentIDForChunk(ctx context.Context, key sqlmem.ScopeKey, chunkID string) string {
	res, err := d.query(ctx, key, `SELECT document_id FROM chunks WHERE chunks.deleted_at IS NULL AND id = ? LIMIT 1`, chunkID)
	if err != nil || len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		return ""
	}
	return asStr(res.Rows[0][0])
}

// proposeEntity files an inert entity proposal against the tenant ontology.
//
// The ergonomic front door to what create_chunk can already do under the guard above,
// and it exists because the fiddly parts are exactly where a curator would get it wrong:
// finding the ontology document, addressing the parent, and remembering the status. It
// takes the parent by NAME — which is what the agent read in its prompt — rather than by
// chunk id, which it has no way to know.
//
// NO TENANT GRANT REQUIRED, deliberately. A proposal cannot change what any run is told,
// so it does not need the authority that live authoring needs; requiring the grant would
// mean only an agent that could already author live types could suggest one, which
// inverts the point. The tenant comes from the run's server-stamped identity, so nothing
// here crosses a tenant.
func (d *Document) proposeEntity(ctx context.Context, in docInput) (tools.Result, error) {
	if wantsChange(in) {
		return d.proposeChange(ctx, in) // RFC GQ P4.1: change or retire an entry in force
	}
	name := memrank.TrimOntologyName(in.Name)
	if name == "" {
		name = memrank.TrimOntologyName(in.Title)
	}
	if name == "" {
		return errValidation("propose_entity: name is required — it becomes the entity type's name", ""), nil
	}
	// A name is one line: a line break or another control character would reach the
	// ontology document as a heading title (fillEdit refuses the same for a rename).
	if strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return errValidation("propose_entity: name is one line with no control characters", "Pass the name alone, on one line."), nil
	}
	if len(in.Body) > proposalBodyMax {
		return errValidation(fmt.Sprintf("propose_entity: body is %d bytes, over the %d-byte limit — "+
			"keep the evidence to counts and a few examples", len(in.Body), proposalBodyMax), ""), nil
	}

	key, mscope, err := d.ontologyTenantKey(ctx)
	if err != nil {
		return errBusiness("propose_entity: "+err.Error(), "This deployment has no SQL Memory; ask an operator to enable it."), nil
	}
	// The read, the duplicate checks and the filing run under the lock change and
	// retire proposals take (proposeChange), so two identical add proposals filed at
	// once — two passes of node_stats split, say — file one. In-process only.
	unlock, err := d.editions.lock(ctx, key, "ontology_change_proposal", memrank.OntologyPath)
	if err != nil {
		return errFrom("propose_entity: "+err.Error(), err), nil
	}
	defer unlock()
	read, err := d.ontologyForKey(ctx, key, mscope, memrank.OntologyPath, nil)
	if err != nil {
		return errFrom("propose_entity: "+err.Error(), err), nil
	}
	if read.DocumentID == "" || read.RootChunkID == "" {
		return errBusiness("propose_entity: this tenant has no ontology document yet — an "+
			"operator opens the Ontology page once to create it", ""), nil
	}
	section := strings.ToLower(strings.TrimSpace(in.Section))
	if wantsWholeScheme(in) && section != memrank.SectionSchemes {
		return errValidation("propose_entity: concepts and header describe a scheme; pass section=schemes", ""), nil
	}
	if wantsStructuredAdd(in) && section != "" && section != memrank.SectionClasses && section != memrank.SectionRelations &&
		section != memrank.SectionInstances {
		return errValidation("propose_entity: meaning, directives, evidence and signal describe a new class, relation kind or instance, "+
			"or (with change=\"edit\") a change to an entry", "Omit them here, or pass change and entry."), nil
	}
	switch section {
	case "", memrank.SectionClasses:
	case memrank.SectionRelations:
		return d.proposeRelation(ctx, key, mscope, read, name, in)
	case memrank.SectionSchemes:
		if wantsWholeScheme(in) {
			return d.proposeScheme(ctx, key, mscope, read, name, in)
		}
		return d.proposeConcept(ctx, key, mscope, read, name, in)
	case memrank.SectionInstances:
		return d.proposeInstance(ctx, key, mscope, read, name, in)
	default:
		return errValidation("propose_entity: section must be classes, relations, schemes or instances, not "+strconv.Quote(in.Section),
			"Omit section for an entity type, or pass section=relations, schemes or instances."), nil
	}
	for _, t := range read.Terms {
		if strings.EqualFold(t.Name, name) && t.EntryStatus != "" {
			return *retiredNameRefusal("the class " + t.Name), nil
		}
		if strings.EqualFold(t.Name, name) {
			return errBusiness("propose_entity: "+name+" is already in force — propose a "+
				"SUBTYPE of it (parent=\""+t.Name+"\") or leave it alone", ""), nil
		}
	}
	for _, p := range read.Proposals {
		if strings.EqualFold(p.Name, name) {
			// Naming the status matters: a `rejected` twin means the operator already
			// said no, and re-filing it is the nagging the tombstone exists to prevent.
			return errBusiness("propose_entity: "+name+" is already "+p.Status+
				" — an operator has seen it", "Do not propose it again; an operator decides."), nil
		}
	}

	// The parent is resolved by NAME against what is IN FORCE. A proposal under a
	// proposal would be a suggestion contingent on another suggestion, which the
	// operator cannot evaluate on its own.
	parentChunk := read.RootChunkID
	// A sectioned document files a new top-level class inside its classes section, where
	// the operator reads classes; a root child outside it would still be a class, but in
	// the wrong place to review.
	if sec := read.SectionChunks[memrank.SectionClasses]; sec != "" {
		parentChunk = sec
	}
	if want := memrank.TrimOntologyName(in.Parent); want != "" {
		// Only a class the walk put in force: a title match anywhere in the document
		// could file the proposal under a concept, a relation or an instance, where an
		// accept would read it as one of those (a concept's @focus, @retention, @acl).
		id := read.classChunkID(want)
		if id == "" {
			names := make([]string, 0, len(read.Terms))
			for _, t := range read.Terms {
				names = append(names, t.Name)
			}
			return errValidation("propose_entity: no entity named "+want+" is in force in this "+
				"tenant's ontology (have: "+strings.Join(names, ", ")+"). A subtype must "+
				"hang off a type the operator has already accepted", "Pass one of the listed types as parent, or omit parent."), nil
		}
		for _, t := range read.Terms {
			if strings.EqualFold(t.Name, want) && t.EntryStatus != "" {
				return *retiredParentRefusal("the class " + t.Name), nil
			}
		}
		parentChunk = id
	}
	if wantsStructuredAdd(in) {
		return d.fileEntryProposal(ctx, key, mscope, read, planKindClass, parentChunk, name, in)
	}
	// Accepted in place like every other proposal, so its evidence must not carry a
	// declaration that would go live on the accept.
	return d.createOntologyProposal(ctx, key, mscope, read.DocumentID, parentChunk, name, neutraliseDirectives(in.Body))
}

// proposeRelation files an inert relation kind into the Relations section.
//
// The section must exist: the relation vocabulary is inert until an operator declares
// one, and a proposal cannot be the thing that switches it on. A kind already in force —
// the tenant's own, a seed kind or a reserved one — is refused with what to do instead:
// a seed kind is ADOPTED by an operator, never re-proposed.
func (d *Document) proposeRelation(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, read OntologyRead, name string, in docInput) (tools.Result, error) {
	section := read.SectionChunks[memrank.SectionRelations]
	if section == "" {
		return errBusiness("propose_entity: this tenant's ontology declares no Relations section, so relation "+
			"kinds are not in use here", "Describe the relation in prose instead; an operator decides whether to declare relation kinds."), nil
	}
	if memrank.IsReservedRelation(name) {
		return errBusiness("propose_entity: "+name+" is written only by the runtime", "Propose a different name."), nil
	}
	for _, r := range read.Relations {
		if r.Name == name && r.EntryStatus != "" {
			return *retiredNameRefusal("the relation kind " + name), nil
		}
		if r.Name == name {
			return errBusiness("propose_entity: relation kind "+name+" is already in force — propose a "+
				"sub-kind of it (parent=\""+name+"\") or use it as it is", ""), nil
		}
	}
	for _, r := range memrank.SeedRelations() {
		if r.Name == name {
			return errBusiness("propose_entity: "+name+" is a standard relation kind and already valid",
				"Use it as it is; an operator can adopt it to list it to agents."), nil
		}
	}
	for _, p := range read.Proposals {
		if p.Name == name && p.Section == memrank.SectionRelations {
			return errBusiness("propose_entity: relation kind "+name+" is already "+p.Status+
				" — an operator has seen it", "Do not propose it again; an operator decides."), nil
		}
	}
	parentChunk := section
	if want := strings.TrimSpace(in.Parent); want != "" {
		parentChunk = ""
		var have []string
		for _, r := range read.Relations {
			have = append(have, r.Name)
			if r.Name == want {
				if r.EntryStatus != "" {
					return *retiredParentRefusal("the relation kind " + want), nil
				}
				parentChunk = r.ChunkID
			}
		}
		if parentChunk == "" {
			return errValidation("propose_entity: no relation kind named "+want+" is declared in this tenant's "+
				"Relations section (have: "+strings.Join(have, ", ")+")",
				"Pass one of the listed kinds as parent, or omit parent."), nil
		}
	}
	if wantsStructuredAdd(in) {
		return d.fileEntryProposal(ctx, key, mscope, read, planKindRelation, parentChunk, name, in)
	}
	return d.createOntologyProposal(ctx, key, mscope, read.DocumentID, parentChunk, name, neutraliseDirectives(in.Body))
}

// neutraliseDirectives quotes every line of an agent's evidence that the ontology reader
// would parse as a directive — a bare `@name value` line or a `- `@name“ bullet — so it
// stays evidence. A relation, concept or instance proposal is ACCEPTED IN PLACE: without
// this, an `@auto_assert` or a second `@a` in the evidence would become a live
// declaration the moment an operator accepted the name it was filed under. A class
// proposal is accepted in place too.
func neutraliseDirectives(body string) string {
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		t := strings.TrimSpace(line)
		bullet := strings.HasPrefix(t, "- ") && strings.HasPrefix(firstBacktickedToken(t), "@")
		if strings.HasPrefix(t, "@") || bullet {
			lines[i] = "> " + t
		}
	}
	return strings.Join(lines, "\n")
}

// firstBacktickedToken returns the first `backticked` token of a line, or "".
func firstBacktickedToken(s string) string {
	i := strings.Index(s, "`")
	if i < 0 {
		return ""
	}
	j := strings.Index(s[i+1:], "`")
	if j < 0 {
		return ""
	}
	return strings.TrimSpace(s[i+1 : i+1+j])
}

// chunkIDForEntity finds the chunk backing an in-force entity by name.
func (d *Document) chunkIDForEntity(ctx context.Context, key sqlmem.ScopeKey, docID, name string) string {
	res, err := d.query(ctx, key,
		`SELECT id, coalesce(status, '') FROM chunks
		  WHERE chunks.deleted_at IS NULL AND document_id = ? AND lower(coalesce(title, '')) = lower(?) LIMIT 1`, docID, name)
	if err != nil || len(res.Rows) == 0 || len(res.Rows[0]) < 2 {
		return ""
	}
	if memrank.IsInertEntityStatus(asStr(res.Rows[0][1])) {
		return "" // an inert chunk is not a parent an operator can reason about
	}
	return asStr(res.Rows[0][0])
}

// ontologyTenantKey builds the tenant scope key WITHOUT the scope=tenant grant check.
//
// Same carve-out the retrieval-side ontology read uses, for the same reason: the tenant
// comes from the run's server-stamped identity, and what is reached is operator-authored
// config that already appears in the agent's own prompt. What differs is the WRITE, which
// is bounded to inert proposals by the guard above — an agent cannot use this to author a
// live type.
func (d *Document) ontologyTenantKey(ctx context.Context) (sqlmem.ScopeKey, store.MemoryScope, error) {
	if d.Store == nil || d.SqlMem == nil {
		return sqlmem.ScopeKey{}, "", fmt.Errorf("the ontology needs SQL Memory (it is off on this server; a Postgres store needs LOOMCYCLE_SQLMEM_PG_DSN)")
	}
	t := sqlScopeTenant(ctx)
	return sqlmem.ScopeKey{Tenant: t, Scope: "tenant", ScopeID: t}, store.MemoryScopeTenant, nil
}

// createOntologyProposal writes the inert chunk.
//
// Status is stamped HERE rather than taken from the caller: propose_entity's whole
// contract is that what it produces is not in force, and a status argument would be a way
// to spell that contract wrong.
func (d *Document) createOntologyProposal(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, docID, parentID, name, body string) (tools.Result, error) {
	// CALLED DIRECTLY, not through Execute, and this is the whole no-grant design.
	//
	// Execute resolves the scope from the request and grant-checks it, so routing a
	// `scope: tenant` create back through it asked for the very authority propose_entity
	// exists to avoid — a live run failed with "scope=tenant is not granted to this
	// agent" while every unit test passed, because the test fixture granted tenant scopes
	// to exercise the guard. The key here came from ontologyTenantKey, which resolves the
	// caller's own tenant without the check; the write is bounded to an inert entity by
	// stamping the status below rather than by a policy gate.
	res, err := d.createChunk(ctx, key, mscope, docInput{
		Scope: "tenant", DocumentID: docID, ParentID: parentID,
		Title: name, Status: memrank.OntologyStatusProposed, Body: body,
	})
	if err != nil {
		return errFrom("propose_entity: "+err.Error(), err), nil
	}
	if res.IsError {
		return res, nil
	}
	var out map[string]any
	_ = json.Unmarshal([]byte(res.Text), &out)
	return jsonResult(map[string]any{
		"proposed":  name,
		"chunk_id":  out["id"],
		"parent_id": parentID,
		"note": "Filed as a suggestion, not in force. An operator accepts or rejects it in " +
			"the Ontology page; nothing changes for any run until they do.",
	})
}

// gateEntityType refuses an entity assertion typed as something the ontology does not
// declare.
//
// GATED ON THE PAIR — type AND subject — which is the discriminator this check needs and
// the reason `subject` is now a field. The first version keyed on "a natural_key is
// present, therefore this is a fact", and the existing suite refused it inside one run:
// an idempotent DOCUMENT write carries a natural key and a type too, because `type` holds
// a document's own structural vocabulary (rfc, section, image) in the same column. That
// gate would have refused a documentation store for using its own words.
//
// A document write carries no subject and never will, so the pair separates the two
// populations by construction rather than by heuristic.
//
// WHY IN THE TOOL. The consolidator already refuses two statement classes as entity
// types, and that reaches exactly one writer — an agent calling upsert_chunk, an MCP
// session or a curator writes an entity node with no check at all. A rule one caller
// enforces is a convention; the tool is where it becomes a rule.
//
// NOT A DENY-LIST, and this is load-bearing: `preference` and `fact` are seed types the
// memory tier needs as chunk types, and the consolidator writes its STATEMENT node as
// type "fact". Denying them here would break the pipeline this RFC exists to protect.
// Whether a seed type is being misused as a SUBJECT's type is a distinction only the
// writer knows, so that check stays where it already works.
//
// FAILS OPEN. No SQL Memory, no ontology document, an unreadable one: the write proceeds.
// A verification feature that refuses writes when it cannot verify is an outage.
func (d *Document) gateEntityType(ctx context.Context, in docInput) *tools.Result {
	typ := strings.TrimSpace(in.Type)
	if typ == "" || strings.TrimSpace(in.Subject) == "" {
		return nil // not an entity assertion — nothing the ontology governs
	}
	declared, undeclared := d.undeclaredEntityType(ctx, typ)
	if !undeclared {
		return nil
	}
	return refusal(errValidation("upsert_chunk: "+strconv.Quote(typ)+" is not an entity type this tenant "+
		"declares, so an assertion typed with it becomes a node nobody can find. Declared: "+
		strings.Join(declared, ", ")+". Use one of those, drop the type/subject pair to store "+
		"the claim without an entity node, or propose the type with op=propose_entity and let an "+
		"operator accept it.", ""))
}

// undeclaredEntityType reports whether typ is outside the entity types in force for the
// run's tenant, with the declared names (sorted) for a refusal to list. It is false
// whenever there is nothing to enforce.
func (d *Document) undeclaredEntityType(ctx context.Context, typ string) (declared []string, undeclared bool) {
	tenantTerms, confirmed, hasOntology := d.tenantOntologyState(ctx)
	// FAILS OPEN, keyed on the DOCUMENT rather than on the term list. The seed is
	// compiled in, so an empty tenant layer still yields seven types — a gate reading
	// only that would enforce a vocabulary nobody chose, and every deployment that never
	// opened the ontology would start refusing writes it accepts today.
	if !hasOntology {
		return nil, false
	}
	effective := memrank.EffectiveOntology(tenantTerms, confirmed)
	if len(effective) == 0 {
		return nil, false
	}
	// A class's former name is the class (RFC GQ P5.1): a subject typed with it before
	// the rename, or by a writer that has not caught up, is not of an undeclared kind.
	typ = memrank.TenantClassAliases(tenantTerms, confirmed).Resolve(typ)
	declared = make([]string, 0, len(effective))
	for _, t := range effective {
		if strings.EqualFold(t.Name, typ) {
			return nil, false
		}
		declared = append(declared, t.Name)
	}
	sort.Strings(declared)
	return declared, true
}
