package builtin

// document_app_ontology.go — a workspace program changes nothing of the tenant
// ontology (RFC IO Amendment 1 §5, CheckOntologyEntry).
//
// An edit of the ontology can start rename and merge jobs: it is an operator's
// change, and a program proposes (propose_entity, propose_statement) instead.
// So every Document op that can change or remove a chunk or document
// (appgrant.DocumentOpChangesContent) is refused, for a program's call, when
// anything it touches is in the ontology's documents: the main one and each
// scheme document. One check at the single dispatch point, keyed on what the
// call touches, so an op added later is covered by default: an op this file
// cannot name a target for touches nothing it is asked about, and an op
// appgrant does not know counts as changing content.
//
// WHAT IT TOUCHES. Every document and chunk id the input names (a chunk stands
// for its document), the document a path or a natural_key names, both ends of a
// statement unlink_chunks or the like names by id, and every member of a
// move_documents or copy_documents set. link_chunks is judged on its from end
// only: a placement from a document into a concept is how a program files
// what it reads, and it changes no chunk of the ontology.
//
// A move INTO the tenant scope keeps each document's id, and a document that
// appears under an id a scheme entry references becomes a scheme document
// (document_ontology_docset.go). So a program's move into the tenant scope is
// also refused for a member whose id the ontology references.
//
// FAILS CLOSED: a lookup that fails refuses the call.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// appOntologyWriteRefusal refuses a program's call that would change the tenant
// ontology's documents; nil for every other call.
func (d *Document) appOntologyWriteRefusal(ctx context.Context, key sqlmem.ScopeKey, in docInput) *tools.Result {
	if _, app := tools.AppCallOf(ctx); !app || !appgrant.DocumentOpChangesContent(in.Op) {
		return nil
	}
	ctx = noWrites(ctx)
	fail := func(err error) *tools.Result {
		r := errFrom("document "+in.Op+": could not tell whether the call touches the tenant ontology, so nothing was changed: "+err.Error(), err)
		return &r
	}
	refuse := func(what string) *tools.Result {
		r := tools.AppRefusal(&appgrant.Error{Code: appgrant.RefuseOpForbidden,
			Detail: fmt.Sprintf("Document %s of %s, which is in the tenant ontology, is refused to a program whatever the grant says; propose the change with propose_entity", in.Op, what)})
		return &r
	}

	movesIn := in.Op == "move_documents" && key.Scope != "tenant" && strings.TrimSpace(in.ToScope) == "tenant"
	if key.Scope != "tenant" && !movesIn {
		return nil // only the tenant scope has an ontology
	}
	tenant := key
	if movesIn {
		var err error
		if tenant, _, err = d.resolveScope(ctx, "tenant"); err != nil {
			return nil // a scope the caller may not write: the op refuses it
		}
		if err := d.ensureSchema(ctx, tenant); err != nil {
			return fail(err)
		}
	}
	ont, err := d.ontologyDocSet(ctx, tenant)
	if err != nil {
		return fail(err)
	}
	if ont.main == "" {
		return nil
	}

	if movesIn {
		// The ids a scheme entry references, valid yet or not.
		fp, err := d.ontologyFingerprint(ctx, tenant, ont.main)
		if err != nil {
			return fail(err)
		}
		cands, err := d.memoSchemeDocCandidates(ctx, tenant, ont.main, fp)
		if err != nil {
			return fail(err)
		}
		referenced := map[string]bool{ont.main: true}
		for _, c := range cands {
			referenced[c.doc] = true
		}
		ids, _, refused := d.copySet(ctx, key, in.Op, in, true, copyMaxDocuments)
		if refused != nil {
			return nil // the op refuses the same set itself
		}
		for _, id := range ids {
			if referenced[id] {
				return refuse("document " + id + " (an id the ontology references)")
			}
		}
		return nil
	}

	docs, chunks, err := d.appWriteTargets(ctx, key, in)
	if err != nil {
		return fail(err)
	}
	for _, c := range chunks {
		row, ok, err := d.getChunkRow(ctx, key, c)
		if err != nil {
			return fail(err)
		}
		if ok && ont.has(row.DocumentID) {
			return refuse("chunk " + c)
		}
	}
	for _, id := range docs {
		if ont.has(id) {
			return refuse("document " + id)
		}
	}
	return nil
}

// appWriteTargets is what a content-changing call names in key's scope: the
// document ids, and the chunk ids (each standing for its document). An id the
// op may take as either is tried as both.
func (d *Document) appWriteTargets(ctx context.Context, key sqlmem.ScopeKey, in docInput) (docs, chunks []string, err error) {
	if in.Op == "link_chunks" {
		return nil, []string{in.FromID}, nil
	}
	docs = append(docs, in.ID, in.DocumentID)
	docs = append(docs, in.DocumentIDs...)
	chunks = append(chunks, in.ID, in.ParentID, in.AfterID, in.NewParentID, in.FromID, in.ToID,
		in.SupersedesID, in.ChunkID, in.SurvivorID)
	if in.Path != "" {
		id, err := d.appDocumentAtPath(ctx, key, in.Path)
		if err != nil {
			return nil, nil, err
		}
		docs = append(docs, id)
	}
	if in.NaturalKey != "" {
		id, err := d.chunkIDByNaturalKey(ctx, key, in.NaturalKey)
		if err != nil {
			return nil, nil, err
		}
		chunks = append(chunks, id)
	}
	// An id may name a statement (unlink_chunks, maintain_statement): its ends.
	for _, id := range []string{in.ID, in.SurvivorID} {
		if id == "" {
			continue
		}
		s, err := d.statementByID(ctx, key, id)
		if err != nil {
			return nil, nil, err
		}
		if s != nil {
			chunks = append(chunks, s.FromID, s.ToID)
		}
	}
	if in.Op == "move_documents" || in.Op == "copy_documents" {
		ids, _, refused := d.copySet(ctx, key, in.Op, in, true, copyMaxDocuments)
		if refused == nil {
			docs = append(docs, ids...)
		}
	}
	return appNonEmptyIDs(docs), appNonEmptyIDs(chunks), nil
}

// appDocumentAtPath is the document a path names in key's scope, "" when it
// names none (absent, a folder, not a valid path).
func (d *Document) appDocumentAtPath(ctx context.Context, key sqlmem.ScopeKey, path string) (string, error) {
	canonical, err := normalizePath(path)
	if err != nil {
		return "", nil
	}
	parent, name, isRoot := splitPath(canonical)
	if isRoot {
		return "", nil
	}
	row, err := d.Store.DirentGet(ctx, direntTenant(ctx), key.Scope, direntScopeID(key), parent, name)
	if err != nil {
		var nf *store.ErrNotFound
		if asNotFound(err, &nf) {
			return "", nil
		}
		return "", err
	}
	if row.Kind != "document" {
		return "", nil
	}
	var ref struct {
		DocumentID string `json:"document_id"`
	}
	_ = json.Unmarshal(row.ResourceRef, &ref)
	return ref.DocumentID, nil
}

func appNonEmptyIDs(ids []string) []string {
	out := ids[:0]
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	return out
}
