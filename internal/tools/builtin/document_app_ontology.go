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
// WHAT IT TOUCHES is found by walking the input, not by a list per op: every
// field named like an id, a path or a natural key, nested ones included
// (appInputRefs). An id counts as a document, as a chunk (its document) and as
// a statement (its ends' documents); a path names its document, an under_path
// every document beneath it. So an op, or a field, added later is judged by
// default. appWriteOps lists the content-changing ops a program may call, with
// the fields each deliberately leaves unjudged (only link_chunks' to end and
// evidence: a placement into a concept is how a program files what it reads);
// an op not listed is refused, and an op appgrant does not know counts as
// changing content.
//
// A move INTO the tenant scope keeps each document's id, and a document that
// appears under an id a scheme entry references becomes a scheme document
// (document_ontology_docset.go). So a program's move into the tenant scope is
// also refused for a member whose id the ontology references.
//
// A copy (copy_documents) from another scope into the tenant scope is not
// judged by that rule: a copy mints new ids for its documents and chunks, so it cannot fill an id a
// scheme entry references, and a target name it cannot take (the ontology's,
// a reserved one, one taken) refuses the document (planTargetNames).
// path_map is not judged either: its prefixes only rename the documents the
// call names, which are judged by their ids and paths; a mapped target name
// makes a new name, and a taken one is refused, so no prefix in it reaches a
// document the call does not otherwise name.
//
// FAILS CLOSED: a lookup that fails refuses the call.

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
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

	skip, listed := appWriteOps[in.Op]
	if !listed {
		r := tools.AppRefusal(&appgrant.Error{Code: appgrant.RefuseOpForbidden,
			Detail: fmt.Sprintf("Document %s can change content and has no entry in appWriteOps, so a program may not call it", in.Op)})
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
		ids, err := d.appTouchedDocs(ctx, key, d.appCallRefs(ctx, in, skip))
		if err != nil {
			return fail(err)
		}
		for _, id := range ids {
			if referenced[id] {
				return refuse("document " + id + " (an id the ontology references)")
			}
		}
		return nil
	}

	docs, err := d.appTouchedDocs(ctx, key, d.appCallRefs(ctx, in, skip))
	if err != nil {
		return fail(err)
	}
	for _, id := range docs {
		if ont.has(id) {
			return refuse("document " + id + " (or a chunk or statement in it)")
		}
	}
	return nil
}

// appWriteOps is every Document op a program may call that can change or
// remove content (appgrant.DocumentOpChangesContent), each with the input fields
// (json names, top level) the guard deliberately does not judge. Every other
// reference field of the input is judged, for every op (appInputRefs), so what
// an op touches cannot be missed by a hand list. FAILS CLOSED: a
// content-changing op with no entry is refused to a program.
// TestAppWriteOps_CoverEveryGrantableWriteOp walks the grant tables.
var appWriteOps = map[string][]string{
	// A placement from a document into a concept, and the evidence it cites,
	// change no chunk of the ontology: a program files what it reads this way.
	"link_chunks":     {"to_id", "evidence", "evidence_id", "evidence_document_id"},
	"create_document": nil, "create_chunk": nil, "remember": nil, "unlink_chunks": nil,
	"add_tags": nil, "remove_tags": nil, "import_md": nil, "import_canvas": nil,
	"lease": nil, "release": nil, "upsert_chunk": nil, "set_annotation": nil,
	"delete_annotation": nil, "define_type": nil, "update_chunk": nil,
	"supersede_chunk": nil, "move_chunk": nil, "reorder_chunk": nil, "set_path": nil,
	"set_asset": nil, "copy_documents": nil, "move_documents": nil,
	"delete_document": nil, "delete_chunk": nil, "classify": nil,
}

// appRefKind is what a reference field of docInput holds.
type appRefKind uint8

const (
	appRefNone    appRefKind = iota
	appRefID                 // a document, chunk or statement id
	appRefPath               // the path of one document
	appRefSubtree            // a path prefix: every document at and under it
	appRefKey                // a natural key: the chunk holding it
	appRefWorkKey            // a work key: the document whose root holds it
)

// appRefKindOf classifies a docInput field by its json name. By name, not by a
// list, so a field added later is judged by default: anything named like an
// id, a path or a natural key.
func appRefKindOf(name string) appRefKind {
	switch {
	case name == "id" || name == "about" || strings.HasSuffix(name, "_id") || strings.HasSuffix(name, "_ids"):
		return appRefID
	case strings.Contains(name, "under_path") || strings.Contains(name, "path_prefix"):
		return appRefSubtree
	case name == "path" || name == "paths" || strings.HasSuffix(name, "_path") || strings.HasSuffix(name, "_paths"):
		return appRefPath
	case name == "natural_key" || strings.HasSuffix(name, "_natural_key"):
		return appRefKey
	case name == "work_key" || strings.HasSuffix(name, "_work_key"):
		return appRefWorkKey
	}
	return appRefNone
}

// appCallRefs is appInputRefs plus the natural key upsert_chunk derives from
// its class's identity when it is given none (applyClassRules does the same
// derivation later): the upsert reaches the chunk holding that key wherever
// it is, so it is judged as a key passed would be.
func (d *Document) appCallRefs(ctx context.Context, in docInput, skip []string) appRefs {
	refs := appInputRefs(in, skip)
	if in.Op == "upsert_chunk" && strings.TrimSpace(in.NaturalKey) == "" {
		if class, ok := d.classView(ctx).class(in.Type); ok {
			if k, has := memrank.IdentityKey(class, decodeFields(in.Fields), in.Title); has {
				refs[appRefKey] = append(refs[appRefKey], k)
			}
		}
	}
	return refs
}

// appRefs is every reference a call's input carries, by kind.
type appRefs map[appRefKind][]string

// appInputRefs walks docInput by reflection, nested structs and slices of them
// included, and gathers the string values of every reference field, leaving out
// the top-level fields named in skip.
func appInputRefs(in docInput, skip []string) appRefs {
	refs := appRefs{}
	var walk func(v reflect.Value, top bool)
	walk = func(v reflect.Value, top bool) {
		for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
			if v.IsNil() {
				return
			}
			v = v.Elem()
		}
		if v.Kind() != reflect.Struct {
			return
		}
		t := v.Type()
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "" || name == "-" || (top && slices.Contains(skip, name)) {
				continue
			}
			fv := v.Field(i)
			kind := appRefKindOf(name)
			appRefValues(fv, func(s string) {
				if kind != appRefNone {
					refs[kind] = append(refs[kind], s)
				}
			}, func(sv reflect.Value) { walk(sv, false) })
		}
	}
	walk(reflect.ValueOf(in), true)
	return refs
}

// appRefValues calls str for each string in v (a string, a pointer to one, or a
// slice of them) and nested for each struct in it.
func appRefValues(v reflect.Value, str func(string), nested func(reflect.Value)) {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.String:
		if s := strings.TrimSpace(v.String()); s != "" {
			str(s)
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			appRefValues(v.Index(i), str, nested)
		}
	case reflect.Struct:
		nested(v)
	}
}

// appTouchedDocs is every document a call's references name in key's scope: an
// id as a document, as a chunk (its document) and as a statement (both ends'
// documents), a path's document, every document under a subtree, a natural
// key's chunk's document, and the document a work key names. A reference that names nothing adds nothing.
func (d *Document) appTouchedDocs(ctx context.Context, key sqlmem.ScopeKey, refs appRefs) ([]string, error) {
	docs := append([]string(nil), refs[appRefID]...)
	for _, p := range refs[appRefPath] {
		id, err := d.appDocumentAtPath(ctx, key, p)
		if err != nil {
			return nil, err
		}
		docs = append(docs, id)
	}
	for _, p := range refs[appRefSubtree] {
		if _, err := normalizePath(p); err != nil {
			continue
		}
		ids, err := d.documentsUnderPath(ctx, key, p)
		if err != nil {
			return nil, err
		}
		docs = append(docs, ids...)
	}
	for _, wk := range refs[appRefWorkKey] {
		id, _, _, err := d.documentByWorkKey(ctx, key, wk)
		if err != nil {
			return nil, err
		}
		docs = append(docs, id)
	}
	chunks := append([]string(nil), refs[appRefID]...)
	for _, k := range refs[appRefKey] {
		id, err := d.chunkIDByNaturalKey(ctx, key, k)
		if err != nil {
			return nil, err
		}
		chunks = append(chunks, id)
	}
	chunks = appNonEmptyIDs(chunks)
	if len(chunks) > 0 {
		ph := strings.TrimSuffix(strings.Repeat("?,", len(chunks)), ",")
		args := make([]any, len(chunks))
		for i, c := range chunks {
			args[i] = c
		}
		// A deleted chunk counts too: stricter, and a restore is not a program's.
		res, err := d.query(ctx, key, `SELECT DISTINCT document_id FROM chunks WHERE id IN (`+ph+`)
			UNION SELECT DISTINCT c.document_id FROM chunk_edges e JOIN chunks c ON c.id = e.from_id OR c.id = e.to_id
			WHERE e.id IN (`+ph+`)`, append(args, args...)...)
		if err != nil {
			return nil, err
		}
		for _, row := range res.Rows {
			if len(row) > 0 {
				docs = append(docs, asStr(row[0]))
			}
		}
	}
	return appNonEmptyIDs(docs), nil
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
