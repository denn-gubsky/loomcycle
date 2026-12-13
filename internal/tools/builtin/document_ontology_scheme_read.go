package builtin

// document_ontology_scheme_read.go — the merged read of a scheme whose concepts are in
// a scheme document (RFC GM P1.5, RFC FO 3.4a conditions 3, 4 and 5).
//
// THE GRAFT. The reader walks the main ontology document as before. At a scheme entry
// that carries `@document <id>`, the walker reads that document and walks its root's
// children as the scheme's top concepts, exactly as it walks the children of an inline
// entry. A concept's tag is MirrorTag(scheme, path) either way, so which document holds
// a concept changes no tag and no path.
//
// THE SCHEME DOCUMENT HOLDS CONCEPTS ONLY. Its root is not an entry: a directive written
// on it is ignored. A `@section`, `@document` or scheme-header directive on a concept is
// reported by the concept parser, as anywhere else. Chunks under the entry itself are
// not read, and are reported: the concepts are in one place.
//
// OUT OF FORCE OR PARTIAL. A reference the guard set would not follow (the document does
// not exist, is the main document, holds a reserved name, is a subject document, or an
// earlier scheme names it) and a document past the concept ceiling put the scheme out of
// force with an issue; the read stays complete and cacheable, since the next read would
// say the same (owner ruling 2). A fault reading the document drops the scheme too, and
// marks the read partial, so it is not cached and carries no content version.
//
// THE CACHE KEY. An edit inside a scheme document is an edit of the ontology, so the
// cached read's fingerprint holds each referenced document's own fingerprint and whether
// the reference may be followed (ontologyReadFingerprint). The confirm gate and the
// ontology_version stay on the main document (condition 3).

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
)

const (
	// schemeDocPageRows is how many chunk rows one page of a scheme document's read
	// asks for: under the default SQL row cap (10,000), so a page is never cut by it.
	schemeDocPageRows = 5000
	// schemeDocMaxConcepts is the most concepts a scheme document may hold (owner ruling
	// 9). Past it the scheme is out of force rather than read in part.
	schemeDocMaxConcepts = 50000
)

// schemeDocRead is one scheme document as the reader grafts it under its entry.
type schemeDocRead struct {
	rootID string
	rows   []ontologyChunk
	// problem is why the reference is not followed ("" when it is): the scheme is out
	// of force and the read stays complete, since a later read gives the same answer.
	problem string
}

// readSchemeDoc reads scheme document docID, named from the main ontology document
// main. A reference that may not be followed, or a document past the ceiling, is a
// problem; a failed query is an error.
func (d *Document) readSchemeDoc(ctx context.Context, key sqlmem.ScopeKey, main, docID string) (schemeDocRead, error) {
	problem, err := d.schemeDocProblem(ctx, key, main, docID)
	if err != nil || problem != "" {
		return schemeDocRead{problem: problem}, err
	}
	res, err := d.query(ctx, key, `SELECT root_chunk_id FROM documents WHERE documents.deleted_at IS NULL AND id = ? LIMIT 1`, docID)
	if err != nil {
		return schemeDocRead{}, err
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		// Gone between the two reads: as if it had not existed.
		return schemeDocRead{problem: "names a document that does not exist in the tenant scope"}, nil
	}
	rows, over, err := d.pagedChunkRows(ctx, key, docID, schemeDocPageRows, schemeDocMaxConcepts+1) // +1: the root
	if err != nil {
		return schemeDocRead{}, err
	}
	if over {
		return schemeDocRead{problem: "names a document holding more than " + strconv.Itoa(schemeDocMaxConcepts) +
			" concepts, the most a scheme document may hold"}, nil
	}
	return schemeDocRead{rootID: asStr(res.Rows[0][0]), rows: rows}, nil
}

// pagedChunkRows reads every chunk row of document docID, page rows at a time in id
// order, so no read is cut by the SQL row cap: a page the cap cut short is simply
// followed by the next one. over is set, and no rows returned, past max rows.
func (d *Document) pagedChunkRows(ctx context.Context, key sqlmem.ScopeKey, docID string, page, max int) (rows []ontologyChunk, over bool, err error) {
	after := ""
	for {
		res, err := d.query(ctx, key, `SELECT id, coalesce(parent_id, ''), coalesce(title, ''), position, coalesce(status, '')
			FROM chunks WHERE chunks.deleted_at IS NULL AND document_id = ? AND id > ? ORDER BY id LIMIT ?`, docID, after, page)
		if err != nil {
			return nil, false, err
		}
		if len(res.Rows) == 0 {
			if res.Truncated {
				// Not even one row fits a read: going on would skip it.
				return nil, false, fmt.Errorf("a chunk row of document %s is larger than one read returns", docID)
			}
			return rows, false, nil
		}
		for _, r := range res.Rows {
			if len(r) >= 5 {
				rows = append(rows, ontologyChunk{id: asStr(r[0]), parentID: asStr(r[1]), title: asStr(r[2]),
					position: asInt(r[3]), status: asStr(r[4])})
			}
		}
		if len(rows) > max {
			return nil, true, nil
		}
		if !res.Truncated && len(res.Rows) < page {
			return rows, false, nil
		}
		last := res.Rows[len(res.Rows)-1]
		if len(last) == 0 {
			return nil, false, fmt.Errorf("document %s: a chunk row without an id", docID)
		}
		after = asStr(last[0])
	}
}

// graft reads the scheme document an in-force entry names and walks its concepts into
// s. It reports whether the scheme stays in force; one that does not is recorded out of
// force with the reason.
func (w *schemeWalker) graft(s *memrank.OntologyScheme, entry ontologyChunk) bool {
	if n := len(w.kids[entry.id]); n > 0 {
		s.Issues = append(s.Issues, strconv.Itoa(n)+" chunk(s) under the entry are not read: the scheme's concepts "+
			"are in its scheme document (@document)")
	}
	if s.Render {
		// A scheme kept in its own document is the large kind; listing it in every
		// extraction prompt is what it was moved out to avoid (owner ruling 6).
		s.Render = false
		s.Issues = append(s.Issues, "@render is ignored on a scheme whose concepts are in a scheme document; it is not listed in the prompt")
	}
	var doc schemeDocRead
	switch {
	case w.schemeDoc == nil:
		doc.problem = "cannot be followed by this read"
	case w.followed[s.Document]:
		doc.problem = "names a document an earlier scheme already names"
	default:
		if w.followed == nil {
			w.followed = map[string]bool{}
		}
		w.followed[s.Document] = true // the first entry naming it keeps it, as in ontologyDocSet
		var err error
		if doc, err = w.schemeDoc(s.Document); err != nil {
			*w.partial = true
			doc.problem = "names a document that could not be read; read again"
		}
	}
	if doc.problem != "" {
		s.Issues = append(s.Issues, "@document "+s.Document+" "+doc.problem+"; the scheme is out of force")
		*w.issues = append(*w.issues, "scheme "+strconv.Quote(s.Name)+" is out of force: @document "+s.Document+" "+doc.problem)
		w.outOfForce = append(w.outOfForce, *s)
		return false
	}
	kids := map[string][]ontologyChunk{}
	for _, c := range doc.rows {
		if !w.ov.rewrite(&c) {
			continue
		}
		w.grafted = append(w.grafted, c)
		kids[c.parentID] = append(kids[c.parentID], c)
	}
	for k := range kids {
		sort.SliceStable(kids[k], func(i, j int) bool { return kids[k][i].position < kids[k][j].position })
	}
	main := w.kids
	w.kids = kids
	w.concepts(kids[doc.rootID], s, nil, 1)
	w.kids = main
	return true
}

// treeParentOf maps each read chunk to its parent chunk: the main document's tree and
// the rows of every grafted scheme document.
func treeParentOf(kids map[string][]ontologyChunk, grafted []ontologyChunk) map[string]string {
	out := make(map[string]string, len(kids)+len(grafted))
	for parent, cs := range kids {
		for _, c := range cs {
			out[c.id] = parent
		}
	}
	for _, c := range grafted {
		out[c.id] = c.parentID
	}
	return out
}

// ontologyReadFingerprint is the cached read's key: the main document's fingerprint
// and, for each @document reference it holds, whether the reference may be followed
// and the referenced document's own fingerprint. An edit inside a scheme document, a
// document that appears under a referenced id (move_documents keeps ids) or one that
// stops being followable all change it.
//
// cacheable is false when part of the key could not be read: the caller reads without
// the cache rather than fail. err is the main fingerprint's fault only, as before.
func (d *Document) ontologyReadFingerprint(ctx context.Context, key sqlmem.ScopeKey, main string) (fp string, cacheable bool, err error) {
	fp, err = d.ontologyFingerprint(ctx, key, main)
	if err != nil {
		return "", false, err
	}
	cands, err := d.memoSchemeDocCandidates(ctx, key, main, fp)
	if err != nil {
		return fp, false, nil
	}
	var b strings.Builder
	b.WriteString(fp)
	for _, c := range cands {
		problem, err := d.schemeDocProblem(ctx, key, main, c.doc)
		if err != nil {
			return fp, false, nil
		}
		sub := "-"
		if problem == "" {
			if sub, err = d.ontologyFingerprint(ctx, key, c.doc); err != nil {
				return fp, false, nil
			}
		}
		fmt.Fprintf(&b, "|%s>%s:%t:%s", c.entry, c.doc, problem == "", sub)
	}
	return b.String(), true, nil
}
