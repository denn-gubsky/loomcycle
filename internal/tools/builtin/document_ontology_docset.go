package builtin

// document_ontology_docset.go — which documents ARE the tenant ontology (RFC GM P1.5,
// RFC FO 3.4a).
//
// A large adopted scheme may keep its concepts in a scheme document, which the main
// ontology document names from the scheme's entry with `@document <id>`. From the
// moment it is named, the scheme document is guarded as the ontology is: an agent may
// only file proposals in it (condition 1), and delete, copy, move, peer sync, prune and
// classify treat it as the ontology (condition 8). Every "is this the ontology
// document" question a guard asks goes through ontologyDocSet, so the set is defined
// once.
//
// WHAT IS FOLLOWED. A reference on an entry of the Schemes section that is not a
// proposal or a rejection. A RETIRED scheme entry is followed: in this reader a retired
// entry stays declared and stays in the read (RFC FO 3.7 B.3), and the placements to
// its concepts' chunk ids are still kept, so its document needs the same protection as
// the rest of the ontology. A Schemes section the reader does not count (a second one,
// or a proposed one) is not followed, nor is anything under an unknown section kind.
//
// WHAT IS VALID. The document exists in the same tenant scope, is not the main
// ontology, holds no reserved name, is not a subject document, and no earlier scheme
// entry names it. Anything else is not followed (the merged read, PR2, reports it).
//
// FAILS CLOSED. An unreadable body or a failed lookup is an error, never an empty set:
// a guard that took "could not read" for "no scheme documents" would let an agent write
// one. The parse of the main document is memoized on its fingerprint, and a failed
// build is not memoized. Validity is checked on every call, so a document that appears
// later under a referenced id (move_documents keeps ids) is guarded from then on.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// schemeDocumentReferencedCode is the refusal code of an op refused on a referenced
// scheme document for every caller (delete_document, set_remote, sync).
const schemeDocumentReferencedCode = "scheme_document_referenced"

// schemeDocumentRemoteCode refuses a @document reference to a document bound to a
// peer (set_remote): a pull would rewrite the scheme's concepts past every ontology
// check (RFC GM P1.5, owner ruling Q3).
const schemeDocumentRemoteCode = "scheme_document_remote"

// ontologyDocs is the tenant ontology's documents: the main document and each valid
// scheme document. The zero value is a tenant with no ontology.
type ontologyDocs struct {
	main string
	// schemes maps a scheme document's id to the chunk id of the scheme entry in the
	// main document that references it.
	schemes map[string]string
}

// has reports whether id is one of the ontology's documents.
func (o ontologyDocs) has(id string) bool {
	return id != "" && (id == o.main || o.isScheme(id))
}

// isScheme reports whether id is a referenced scheme document (never the main one).
func (o ontologyDocs) isScheme(id string) bool {
	_, ok := o.schemes[id]
	return ok && id != ""
}

// ids is every document of the set, the main document first, the rest sorted.
func (o ontologyDocs) ids() []string {
	if o.main == "" {
		return nil
	}
	out := make([]string, 0, 1+len(o.schemes))
	for id := range o.schemes {
		out = append(out, id)
	}
	sort.Strings(out)
	return append([]string{o.main}, out...)
}

// schemeDocCandidate is one @document reference read from the main document, in
// document order, before it is checked.
type schemeDocCandidate struct {
	entry, doc string
}

// ontologyDocSet returns the tenant ontology's documents in key's scope. Outside the
// tenant scope, and in a tenant with no ontology, it is the zero value.
func (d *Document) ontologyDocSet(ctx context.Context, key sqlmem.ScopeKey) (ontologyDocs, error) {
	if key.Scope != "tenant" {
		return ontologyDocs{}, nil
	}
	main, err := d.resolveOntologyID(ctx, key)
	if err != nil || main == "" {
		return ontologyDocs{}, err
	}
	fp, err := d.ontologyFingerprint(ctx, key, main)
	if err != nil {
		return ontologyDocs{}, err
	}
	cands, err := d.memoSchemeDocCandidates(ctx, key, main, fp)
	if err != nil {
		return ontologyDocs{}, err
	}
	return d.validSchemeDocs(ctx, key, main, cands)
}

// inOntologyDocs reports whether docID is one of the tenant ontology's documents: the
// main one, or a scheme document a scheme entry references (RFC GM P1.5). The main
// document is answered without reading the set. A gate asks this, not "is it the
// main document", so a concept kept in a scheme document meets the gates an inline
// one does. Outside the tenant scope it is false; a failed lookup is an error.
func (d *Document) inOntologyDocs(ctx context.Context, key sqlmem.ScopeKey, docID string) (bool, error) {
	if key.Scope != "tenant" || docID == "" {
		return false, nil
	}
	main, err := d.resolveOntologyID(ctx, key)
	if err != nil || main == "" {
		return false, err
	}
	if main == docID {
		return true, nil
	}
	docs, err := d.ontologyDocSet(ctx, key)
	if err != nil {
		return false, err
	}
	return docs.isScheme(docID), nil
}

// memoSchemeDocCandidates is schemeDocCandidates memoized on the main document's
// fingerprint fp; a failed build is not kept.
func (d *Document) memoSchemeDocCandidates(ctx context.Context, key sqlmem.ScopeKey, main, fp string) ([]schemeDocCandidate, error) {
	v, err := d.docSQL().Memo(key, "ontology_docset", fp, func() (any, error) {
		return d.schemeDocCandidates(ctx, key, main)
	})
	if err != nil {
		return nil, err
	}
	cands, _ := v.([]schemeDocCandidate)
	return cands, nil
}

// errOntologyTooWide: a level of the ontology the set reads holds more chunks than
// one read returns, so a reference beyond the cut would go unguarded.
var errOntologyTooWide = errors.New("the ontology document has more chunks at one level than one read returns")

// schemeDocCandidates reads the main document's @document references: the root's
// children (to find the Schemes section, as the reader's section pre-pass does) and the
// entries of that section. No other body is read.
func (d *Document) schemeDocCandidates(ctx context.Context, key sqlmem.ScopeKey, main string) ([]schemeDocCandidate, error) {
	res, err := d.query(ctx, key, `SELECT root_chunk_id FROM documents WHERE documents.deleted_at IS NULL AND id = ? LIMIT 1`, main)
	if err != nil {
		return nil, err
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		return nil, nil
	}
	root := asStr(res.Rows[0][0])
	kidsOf := func(parent string) ([]ontologyChunk, error) {
		res, err := d.query(ctx, key, `SELECT id, coalesce(title, ''), coalesce(status, '') FROM chunks
			WHERE chunks.deleted_at IS NULL AND document_id = ? AND parent_id = ? ORDER BY position, id`, main, parent)
		if err != nil {
			return nil, err
		}
		if res.Truncated {
			return nil, errOntologyTooWide
		}
		out := make([]ontologyChunk, 0, len(res.Rows))
		for _, r := range res.Rows {
			if len(r) >= 3 {
				out = append(out, ontologyChunk{id: asStr(r[0]), title: asStr(r[1]), status: asStr(r[2])})
			}
		}
		return out, nil
	}
	bodyOf := func(id string) (string, error) {
		b, err := d.readBody(ctx, store.MemoryScopeTenant, key, id)
		if err != nil {
			return "", fmt.Errorf("read the body of ontology chunk %s: %w", id, err)
		}
		return b.Body, nil
	}
	if root == "" {
		return nil, nil
	}
	tops, err := kidsOf(root)
	if err != nil {
		return nil, err
	}
	// The section pre-pass of parseOntology: a proposal is never a section, an unknown
	// kind is out of force, and the first Schemes section is the one that counts.
	section := ""
	for _, c := range tops {
		if memrank.IsInertEntityStatus(c.status) {
			continue
		}
		body, err := bodyOf(c.id)
		if err != nil {
			return nil, err
		}
		if memrank.SectionIssue(body) != "" {
			continue
		}
		if memrank.SectionKind(body) == memrank.SectionSchemes {
			section = c.id
			break
		}
	}
	if section == "" {
		return nil, nil
	}
	entries, err := kidsOf(section)
	if err != nil {
		return nil, err
	}
	var out []schemeDocCandidate
	for _, c := range entries {
		if memrank.IsInertEntityStatus(c.status) {
			continue // a proposal or a rejection is never followed
		}
		body, err := bodyOf(c.id)
		if err != nil {
			return nil, err
		}
		if ref := memrank.ParseSchemeBody(memrank.TrimOntologyName(c.title), body).Document; ref != "" {
			out = append(out, schemeDocCandidate{entry: c.id, doc: ref})
		}
	}
	return out, nil
}

// validSchemeDocs keeps the candidates a reference may follow (see the file comment).
func (d *Document) validSchemeDocs(ctx context.Context, key sqlmem.ScopeKey, main string, cands []schemeDocCandidate) (ontologyDocs, error) {
	out := ontologyDocs{main: main}
	if len(cands) == 0 {
		return out, nil
	}
	first := map[string]string{} // document → the first entry naming it
	var ids []string
	for _, c := range cands {
		if c.doc == main {
			continue
		}
		if _, seen := first[c.doc]; seen {
			continue // named by an earlier scheme: that one keeps it
		}
		first[c.doc] = c.entry
		ids = append(ids, c.doc)
	}
	for _, id := range ids {
		if problem, err := d.schemeDocProblem(ctx, key, main, id); err != nil {
			return ontologyDocs{}, err
		} else if problem != "" {
			continue
		}
		if out.schemes == nil {
			out.schemes = map[string]string{}
		}
		out.schemes[id] = first[id]
	}
	return out, nil
}

// schemeDocProblem says why a @document reference to id may not be followed from the
// main ontology document main, "" when it may: the one definition the guard set and the
// merged read both judge by. An earlier entry naming the same document is the caller's
// to check, since only it knows the order. A failed lookup is an error, never "".
func (d *Document) schemeDocProblem(ctx context.Context, key sqlmem.ScopeKey, main, id string) (string, error) {
	if id == main {
		return "names the main ontology document itself", nil
	}
	res, err := d.query(ctx, key, `SELECT 1 FROM documents WHERE documents.deleted_at IS NULL AND id = ? LIMIT 1`, id)
	if err != nil {
		return "", err
	}
	if len(res.Rows) == 0 {
		return "names a document that does not exist in the tenant scope", nil
	}
	names, err := d.namesOfDocuments(ctx, key, []string{id})
	if err != nil {
		return "", err
	}
	if p := firstReservedTenantPath(names[id]); p != "" {
		return "names a document that holds the reserved name " + p, nil
	}
	if _, isSubject, err := d.subjectRootOf(ctx, key, id, true); err != nil {
		return "", err
	} else if isSubject {
		return "names a subject document", nil
	}
	// A peer-bound document (set_remote) is never followed (owner ruling Q3): a pull
	// would rewrite the scheme's concepts past every ontology check. The write-time
	// refusal (schemeDocumentRemoteRefusal) only catches a body written in force; an
	// entry written inert, its target then bound, then put in force by a status change
	// alone, is caught here, where the guard set and the read both judge.
	if source, _, err := d.readRemoteBinding(ctx, key, store.MemoryScopeTenant, id); err != nil {
		return "", err
	} else if source != "" {
		return "names a document bound to a peer (set_remote " + strconv.Quote(source) + ")", nil
	}
	return "", nil
}

// schemeDocumentReferencedRefusal is the refusal of an op that would take a referenced
// scheme document away or rewrite it from outside, for every caller.
func schemeDocumentReferencedRefusal(op, docID, verb string) tools.Result {
	return errBusiness(op+": "+schemeDocumentReferencedCode+": document "+docID+" holds the concepts of a scheme "+
		"the tenant ontology references (@document on the scheme's entry), so it is not "+verb+" while the reference stands",
		"Remove @document from the scheme's entry in the ontology first, or edit the scheme document in place.")
}

// isDocumentRoot reports whether chunkID is the root chunk of document docID. A raw
// read, so a missing table or a failed read is an error, never "not the root".
func (d *Document) isDocumentRoot(ctx context.Context, key sqlmem.ScopeKey, docID, chunkID string) (bool, error) {
	if chunkID == "" {
		return false, nil
	}
	res, err := d.sqlRead(ctx, key, `SELECT 1 FROM documents WHERE documents.deleted_at IS NULL AND id = ? AND root_chunk_id = ? LIMIT 1`, []any{docID, chunkID})
	if err != nil {
		return false, err
	}
	return len(res.Rows) > 0, nil
}

// schemeDocumentRemoteRefusal refuses writing, into the tenant ontology's main
// document docID, a body whose @document names a document bound to a peer
// (set_remote), for every caller (RFC GM P1.5, owner ruling Q3): a pull would rewrite
// the scheme's concepts past every ontology check, and set_remote is refused on a
// referenced scheme document only once the reference stands. Asked by create_chunk,
// update_chunk and import_md, the operator's ways to write an in-force entry. A
// document that does not exist is not bound (the read puts the scheme out of force).
// Fails closed.
func (d *Document) schemeDocumentRemoteRefusal(ctx context.Context, key sqlmem.ScopeKey, op, docID string, bodies ...string) *tools.Result {
	if key.Scope != "tenant" || docID == "" {
		return nil
	}
	var refs []string
	for _, b := range bodies {
		if ref := schemeDocumentOf(b); ref != "" {
			refs = append(refs, ref)
		}
	}
	if len(refs) == 0 {
		return nil
	}
	fail := func(err error) *tools.Result {
		r := errFrom(op+": could not tell whether the document @document names is bound to a peer, so nothing was written: "+err.Error(), err)
		return &r
	}
	main, err := d.resolveOntologyID(ctx, key)
	if err != nil {
		return fail(err)
	}
	if main == "" || main != docID {
		return nil
	}
	for _, ref := range refs {
		res, err := d.sqlRead(ctx, key, `SELECT 1 FROM documents WHERE documents.deleted_at IS NULL AND id = ? LIMIT 1`, []any{ref})
		if err != nil {
			return fail(err)
		}
		if len(res.Rows) == 0 {
			continue
		}
		source, _, err := d.readRemoteBinding(ctx, key, store.MemoryScopeTenant, ref)
		if err != nil {
			return fail(err)
		}
		if source != "" {
			r := errBusiness(op+": "+schemeDocumentRemoteCode+": @document "+ref+" names a document bound to a peer "+
				"(set_remote "+strconv.Quote(source)+"); a pull would rewrite the scheme's concepts past every ontology check. Nothing was written.",
				"Name a document that is not bound to a peer: import the scheme's concepts into a new tenant document and reference that.")
			return &r
		}
	}
	return nil
}

// schemeDocumentPeerRefusal refuses set_remote and sync on a referenced scheme
// document for EVERY caller, the operator included (RFC GM P1.5, owner ruling Q4): a
// peer pulled over it would rewrite the scheme's concepts past every ontology check,
// and a push would publish them to a peer as an ordinary document. The main ontology
// document keeps its own rules here (the agent guard and the reserved-name root rule).
// A document the op cannot resolve is left to the handler to report; a set that cannot
// be read refuses the call.
func (d *Document) schemeDocumentPeerRefusal(ctx context.Context, key sqlmem.ScopeKey, op string, in docInput) *tools.Result {
	if key.Scope != "tenant" || (in.ID == "" && in.DocumentID == "" && in.Path == "") {
		return nil
	}
	docID, err := d.docIDFromInput(ctx, key, in)
	if err != nil {
		return nil
	}
	docs, err := d.ontologyDocSet(ctx, key)
	if err != nil {
		r := errFrom(op+": could not tell which documents are the tenant ontology's, so nothing was done: "+err.Error(), err)
		return &r
	}
	if !docs.isScheme(docID) {
		return nil
	}
	verb := "bound to a peer"
	if op == "sync" {
		verb = "synced with a peer"
	}
	r := schemeDocumentReferencedRefusal(op, docID, verb)
	return &r
}
