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
// call touches.
//
// WHAT IT TOUCHES is listed per op in appWriteCensus: the document and chunk
// ids the op's input names (a chunk stands for its document), the document a
// path or a natural_key names, both ends of a statement named by id, and every
// member of a move_documents or copy_documents set (document_ids, under_path
// and under_paths). A content-changing op with no census entry is refused to a
// program, and an op appgrant does not know counts as changing content, so an
// op added later is refused until it is listed. link_chunks is judged on its
// from end only: a placement from a document into a concept is how a program
// files what it reads, and it changes no chunk of the ontology.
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

	if _, listed := appWriteCensus[in.Op]; !listed {
		r := tools.AppRefusal(&appgrant.Error{Code: appgrant.RefuseOpForbidden,
			Detail: fmt.Sprintf("Document %s can change content and has no entry in the program write census, so a program may not call it", in.Op)})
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

	docs, chunks, _, err := d.appWriteTargets(ctx, key, in)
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

// appTarget is one way a call names what it touches.
type appTarget uint8

const (
	tgtDoc         appTarget = iota // id, as a document
	tgtChunk                        // id, as a chunk
	tgtStatement                    // id, as a statement: both its ends
	tgtDocumentID                   // document_id
	tgtDocumentIDs                  // document_ids
	tgtParent                       // parent_id
	tgtAfter                        // after_id
	tgtNewParent                    // new_parent_id
	tgtFrom                         // from_id
	tgtTo                           // to_id
	tgtSupersedes                   // supersedes_id
	tgtSourceChunk                  // source_chunk_id
	tgtAmending                     // amending_document_id
	tgtPath                         // path: the document at it
	tgtNaturalKey                   // natural_key: the chunk holding it
	tgtSet                          // the move/copy set: document_ids, under_path(s)
)

// appWriteCensus is, for every Document op a program may call that can change
// or remove content (appgrant.DocumentOpChangesContent), how its targets are
// found. FAILS CLOSED: such an op with no entry here is refused to a program, so
// a new op, or one whose targets sit elsewhere in its input, is refused until it
// is listed. TestAppWriteCensus_CoversEveryGrantableWriteOp walks the grant
// tables. An empty entry is an op that names no document or chunk (a lease is
// on a name of the caller's choosing).
var appWriteCensus = map[string][]appTarget{
	"create_document":   {tgtPath},
	"create_chunk":      {tgtDocumentID, tgtParent, tgtAfter},
	"remember":          {tgtNaturalKey, tgtSourceChunk},
	"link_chunks":       {tgtFrom}, // a placement into a concept is a program's to file
	"unlink_chunks":     {tgtFrom, tgtTo, tgtStatement},
	"add_tags":          {tgtDoc, tgtChunk, tgtDocumentID},
	"remove_tags":       {tgtDoc, tgtChunk, tgtDocumentID},
	"import_md":         {tgtDocumentID, tgtPath, tgtAmending},
	"import_canvas":     {tgtDocumentID, tgtPath},
	"lease":             {},
	"release":           {},
	"upsert_chunk":      {tgtNaturalKey, tgtDocumentID, tgtParent, tgtChunk},
	"set_annotation":    {tgtDoc, tgtChunk, tgtPath},
	"delete_annotation": {tgtDoc, tgtChunk, tgtPath},
	"define_type":       {tgtDocumentID},
	"update_chunk":      {tgtChunk},
	"supersede_chunk":   {tgtChunk, tgtSupersedes},
	"move_chunk":        {tgtChunk, tgtNewParent, tgtAfter},
	"reorder_chunk":     {tgtChunk, tgtAfter},
	"set_path":          {tgtDoc, tgtDocumentID, tgtPath},
	"set_asset":         {tgtChunk},
	"copy_documents":    {tgtSet, tgtDocumentIDs},
	"move_documents":    {tgtSet, tgtDocumentIDs},
	"delete_document":   {tgtDoc, tgtDocumentID, tgtPath},
	"delete_chunk":      {tgtChunk},
	"classify":          {tgtDoc, tgtDocumentID, tgtPath},
}

// appWriteTargets is what a content-changing call names in key's scope, by its
// census entry: the document ids, and the chunk ids (each standing for its
// document). listed is false for an op with no entry.
func (d *Document) appWriteTargets(ctx context.Context, key sqlmem.ScopeKey, in docInput) (docs, chunks []string, listed bool, err error) {
	targets, listed := appWriteCensus[in.Op]
	if !listed {
		return nil, nil, false, nil
	}
	for _, t := range targets {
		switch t {
		case tgtDoc:
			docs = append(docs, in.ID)
		case tgtChunk:
			chunks = append(chunks, in.ID)
		case tgtStatement:
			if in.ID == "" {
				continue
			}
			s, err := d.statementByID(ctx, key, in.ID)
			if err != nil {
				return nil, nil, true, err
			}
			if s != nil {
				chunks = append(chunks, s.FromID, s.ToID)
			}
		case tgtDocumentID:
			docs = append(docs, in.DocumentID)
		case tgtDocumentIDs:
			docs = append(docs, in.DocumentIDs...)
		case tgtParent:
			chunks = append(chunks, in.ParentID)
		case tgtAfter:
			chunks = append(chunks, in.AfterID)
		case tgtNewParent:
			chunks = append(chunks, in.NewParentID)
		case tgtFrom:
			chunks = append(chunks, in.FromID)
		case tgtTo:
			chunks = append(chunks, in.ToID)
		case tgtSupersedes:
			chunks = append(chunks, in.SupersedesID)
		case tgtSourceChunk:
			chunks = append(chunks, in.SourceChunkID)
		case tgtAmending:
			docs = append(docs, in.AmendingDocumentID)
		case tgtPath:
			if in.Path == "" {
				continue
			}
			id, err := d.appDocumentAtPath(ctx, key, in.Path)
			if err != nil {
				return nil, nil, true, err
			}
			docs = append(docs, id)
		case tgtNaturalKey:
			if in.NaturalKey == "" {
				continue
			}
			id, err := d.chunkIDByNaturalKey(ctx, key, in.NaturalKey)
			if err != nil {
				return nil, nil, true, err
			}
			chunks = append(chunks, id)
		case tgtSet:
			ids, _, refused := d.copySet(ctx, key, in.Op, in, true, copyMaxDocuments)
			if refused == nil {
				docs = append(docs, ids...)
			}
			// under_path and under_paths name documents at and under a path
			// even where the set leaves some out (unreadable ones).
			for _, p := range append([]string{in.UnderPath}, in.UnderPaths...) {
				if p == "" {
					continue
				}
				ids, err := d.documentsUnderPath(ctx, key, p)
				if err != nil {
					return nil, nil, true, err
				}
				docs = append(docs, ids...)
			}
		}
	}
	return appNonEmptyIDs(docs), appNonEmptyIDs(chunks), true, nil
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
