package builtin

// document_ontology_scheme_doc_proposals.go — where a proposal about a concept kept in
// a scheme document is filed (RFC GM P1.5, RFC FO 3.4a condition 6).
//
// IN THE SCHEME DOCUMENT. A scheme whose entry names a scheme document (@document)
// keeps its concepts there, so a proposal about one of them is filed there too:
//   - a new concept under a concept of the scheme goes under that concept, and one
//     under the scheme itself under the scheme document's root, which stands for the
//     scheme (the reader walks the root's children as the scheme's top concepts);
//   - a change or retire proposal of such a concept goes under the scheme document's
//     root, as one of an inline entry goes under its section header.
//
// In the main document it would be unread or unreachable: create_chunk refuses a parent
// in another document, and the reader does not read chunks under an entry that names a
// scheme document. Accepting reads the proposal where filing put it, so the two ask
// the same helpers.

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// conceptProposalHome is the document a concept proposed under parentChunk (the entry
// of scheme s, or one of its concepts) is filed in, and the chunk it is filed under.
func (d *Document) conceptProposalHome(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead,
	s memrank.OntologyScheme, parentChunk string) (docID, parentID string, err error) {
	if s.Document == "" {
		return read.DocumentID, parentChunk, nil
	}
	if parentChunk != s.ChunkID {
		// A concept of a document scheme: the read took it from the scheme document.
		return s.Document, parentChunk, nil
	}
	root, err := d.documentRootChunk(ctx, key, s.Document)
	if err != nil {
		return "", "", err
	}
	return s.Document, root, nil
}

// schemeDocRetiredProposalRefusal is retiredProposalRefusal for a proposal in scheme
// document docID, which scheme entry entry (in the main document) names. The document
// has no sections: its root stands for the scheme, so every chunk under the root is a
// concept and the scheme entry is the ancestor above the root. A proposal filed under a
// retired concept, the root of a retired scheme included, or named as a retired concept
// beside it (as a concept's tag is), is refused. Read paged, as the reader reads it.
func (d *Document) schemeDocRetiredProposalRefusal(ctx context.Context, key sqlmem.ScopeKey, docID, entry, selfID, parentID, title string) (*tools.Result, error) {
	rows, over, err := d.pagedChunkRows(ctx, key, docID, schemeDocPageRows, schemeDocMaxConcepts+1)
	if err != nil {
		return nil, err
	}
	if over {
		return nil, fmt.Errorf("scheme document %s holds more than %d concepts", docID, schemeDocMaxConcepts)
	}
	byID := make(map[string]ontologyChunk, len(rows))
	for _, c := range rows {
		byID[c.id] = c
	}
	// Up from the parent to the root, then the scheme entry the root stands for.
	for id, seen := parentID, 0; seen <= len(byID); seen++ {
		c, ok := byID[id]
		if !ok {
			return nil, nil // not under this document's root: no concept of the scheme
		}
		if c.parentID == "" {
			break // the root: its own status is not an entry's
		}
		if memrank.IsRetiredEntityStatus(c.status) {
			return retiredParentRefusal(strconv.Quote(memrank.TrimOntologyName(c.title))), nil
		}
		id = c.parentID
	}
	scheme, ok, err := d.getChunkRow(ctx, key, entry)
	if err != nil {
		return nil, err
	}
	if ok && memrank.IsRetiredEntityStatus(scheme.Status) {
		return retiredParentRefusal(strconv.Quote(memrank.TrimOntologyName(scheme.Title))), nil
	}
	name := memrank.TrimOntologyName(title)
	if name == "" {
		return nil, nil
	}
	for _, c := range rows {
		if c.id == selfID || c.parentID != parentID || !memrank.IsRetiredEntityStatus(c.status) {
			continue
		}
		if n := memrank.TrimOntologyName(c.title); memrank.MirrorSegment(n) == memrank.MirrorSegment(name) {
			return retiredNameRefusal(strconv.Quote(n)), nil
		}
	}
	return nil, nil
}

// schemeAcceptTree is the chunk tree AcceptSchemeProposal checks a proposal against:
// the rows of the document chunkID is in, when that is the main ontology document or
// one of its scheme documents; empty for any other chunk, which the caller then does
// not handle.
type schemeAcceptTree struct {
	kids             map[string][]proposalNode
	byID             map[string]proposalNode
	titles, statuses map[string]string
	// inSchemeDoc: the chunk is in a scheme document. Its root is in byID with the
	// scheme entry as its parent, and entryOfRoot maps the root to that entry.
	inSchemeDoc bool
	entryOfRoot map[string]string
}

func (d *Document) schemeAcceptTree(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, chunkID string) (schemeAcceptTree, error) {
	t := schemeAcceptTree{kids: map[string][]proposalNode{}, byID: map[string]proposalNode{},
		titles: map[string]string{}, statuses: map[string]string{}, entryOfRoot: map[string]string{}}
	add := func(id, parent, title, status string, revision int) {
		n := proposalNode{id: id, parent: parent, revision: revision}
		t.titles[id], t.statuses[id] = memrank.TrimOntologyName(title), strings.ToLower(status)
		t.kids[parent] = append(t.kids[parent], n)
		t.byID[id] = n
	}
	docID, err := d.chunkDocumentIDOrErr(ctx, key, chunkID)
	if err != nil || docID == "" {
		return t, err
	}
	if docID == read.DocumentID {
		rows, err := d.query(ctx, key, `SELECT id, coalesce(parent_id, ''), coalesce(title, ''), position,
			coalesce(status, ''), revision FROM chunks WHERE chunks.deleted_at IS NULL AND document_id = ? ORDER BY position`, read.DocumentID)
		if err != nil {
			return t, err
		}
		for _, r := range rows.Rows {
			if len(r) >= 6 {
				add(asStr(r[0]), asStr(r[1]), asStr(r[2]), asStr(r[4]), asInt(r[5]))
			}
		}
		return t, nil
	}
	docs, err := d.ontologyDocSet(ctx, key)
	if err != nil || !docs.isScheme(docID) {
		return t, err
	}
	// Paged, as the reader reads a scheme document: one read is cut at the row cap.
	rows, over, err := d.pagedChunkRows(ctx, key, docID, schemeDocPageRows, schemeDocMaxConcepts+1)
	if err != nil {
		return t, err
	}
	if over {
		return t, fmt.Errorf("scheme document %s holds more than %d concepts", docID, schemeDocMaxConcepts)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].position < rows[j].position })
	self, ok, err := d.getChunkRow(ctx, key, chunkID)
	if err != nil || !ok {
		return t, err
	}
	entry := docs.schemes[docID]
	t.inSchemeDoc = true
	for _, c := range rows {
		parent, revision := c.parentID, 0
		if parent == "" {
			parent, t.entryOfRoot[c.id] = entry, entry
		}
		if c.id == chunkID {
			// The only chunk a lone concept's accept writes, at the revision read here.
			revision = self.Revision
		}
		add(c.id, parent, c.title, c.status, revision)
	}
	return t, nil
}

// placeUnder is the chunk a child of chunk id is written under: the root of the scheme
// document grafted under id when id is a scheme entry that names one, else id itself.
func (r planRows) placeUnder(id string) string {
	for root, entry := range r.roots {
		if entry == id {
			return root
		}
	}
	return id
}

// rootOf is the root of scheme document docID as the rows graft it, "" when none is.
func (r planRows) rootOf(docID string) string {
	for root := range r.roots {
		if r.doc[root] == docID {
			return root
		}
	}
	return ""
}

// changeProposalHome is the document a change or retire proposal of mark's target is
// filed in, and the chunk it is filed under: the target's section header (the root,
// for a class of a document without sections), or the root of the scheme document
// the target is kept in. "" when the target's scheme document is not grafted.
func (tg changeTarget) changeProposalHome(mark memrank.ProposedChange) (docID, parentID string) {
	if doc := tg.rows.doc[mark.Target]; doc != "" && doc != tg.read.DocumentID {
		root := tg.rows.rootOf(doc)
		if root == "" {
			return "", ""
		}
		return doc, root
	}
	parent := tg.read.SectionChunks[mark.Section]
	if parent == "" {
		parent = tg.read.RootChunkID // a class of a document without sections
	}
	return tg.read.DocumentID, parent
}
