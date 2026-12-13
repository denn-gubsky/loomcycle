package builtin

// document_ontology_scheme_tree.go — one level of a taxonomy as a document tree (RFC HU
// P1): a scheme's top concepts, or one concept's narrower concepts with their member
// counts and its own member documents, or the scheme's unplaced documents. GET
// /v1/_ontology/schemes/tree and the MCP ontology op=tree both call SchemeTree, so the
// two cannot list a level differently.
//
// MEMBERSHIP IS THE COUNTS'. Who is under a concept is conceptMembership, the rule
// describe_ontology with_counts and search's concept filter share: a live `subject`
// statement (or a declared sub-kind) from a chunk of the document to the concept or to
// a narrower one. So a node's members is what with_counts says it is, and a document
// listed under a node is one `search concept:<tag>` returns.
//
// DIRECT MEMBERS ARE LISTED, THE SUBTREE IS COUNTED. A node's documents are those placed
// on it, not only on a narrower concept: a document under Benefits is listed there and
// counted at Money and tax, never listed twice on the way down.
//
// ONLY WHAT THE CALLER MAY READ. Every count and every row is over the documents the
// caller's access-control rules let it read (readableDocList), as every listing is; the
// concepts themselves are the ontology's text, behind the read verb on the ontology
// document, as describe_ontology is.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
)

// SchemeTreeUnplaced names a scheme's unplaced node: the documents of the classes it
// arranges that no concept of it holds. Parentheses cannot start a concept's tag
// segment, so it never names a concept.
const SchemeTreeUnplaced = "(unplaced)"

// Bounds of one level's document page.
const (
	schemeTreeDefaultLimit = 100
	schemeTreeMaxLimit     = 500
	// schemeTreeUnplacedBatch is how many document rows one unplaced read takes before
	// filtering out the placed and the hidden ones.
	schemeTreeUnplacedBatch = 1000
)

// SchemeTree's refusals beyond the scheme page's (ErrSchemeNotInForce,
// ErrSchemeReadPartial). Callers map them to their own error shapes.
var (
	ErrSchemeTreeLimit        = fmt.Errorf("limit must be 1 to %d", schemeTreeMaxLimit)
	ErrSchemeTreeNodeNotFound = errors.New("node names no concept of that scheme")
	// ErrSchemeTreeForbidden wraps why the caller may not read the tree: the ontology
	// document is not readable to it, or it holds no tenant scope.
	ErrSchemeTreeForbidden = errors.New("permission")
)

// SchemeTreeRequest asks for one level of scheme Scheme.
type SchemeTreeRequest struct {
	Scheme string
	// Node is a concept's chunk id or tag, SchemeTreeUnplaced, or "" for the top.
	Node string
	// After is the next_cursor of the previous page of the node's documents.
	After string
	// From starts the page at the first document whose id is not before it, where
	// After starts past it. The Path mount resolves a document's name by the id prefix
	// the name ends in. Set at most one of the two.
	From string
	// Limit is the most documents a page lists: 1 to 500, 0 for the default 100.
	Limit int
	// IncludeProposed also lists documents placed on the node by a proposal, marked by
	// their placement's status. Counts never include them.
	IncludeProposed bool
}

// The tree's answer is the connector's wire shape, so every transport serves the same
// fields.
type (
	SchemeTree          = connector.OntologySchemeTree
	SchemeTreeScheme    = connector.OntologySchemeTreeScheme
	SchemeTreeNode      = connector.OntologySchemeTreeNode
	SchemeTreeDocument  = connector.OntologySchemeTreeDocument
	SchemeTreePlacement = connector.OntologySchemeTreePlacement
)

// SchemeTree answers one level of a scheme of the tenant's confirmed ontology for the
// caller in ctx.
func (d *Document) SchemeTree(ctx context.Context, req SchemeTreeRequest) (SchemeTree, error) {
	limit := req.Limit
	if limit == 0 {
		limit = schemeTreeDefaultLimit
	}
	if limit < 1 || limit > schemeTreeMaxLimit {
		return SchemeTree{}, ErrSchemeTreeLimit
	}
	key, read, acl, err := d.schemeTreeAccess(ctx)
	if err != nil {
		return SchemeTree{}, err
	}

	var scheme *memrank.OntologyScheme
	if read.Confirmed {
		for i := range read.Schemes {
			if read.Schemes[i].Name == req.Scheme {
				scheme = &read.Schemes[i]
				break
			}
		}
	}
	if scheme == nil {
		if read.partial {
			return SchemeTree{}, ErrSchemeReadPartial
		}
		return SchemeTree{}, ErrSchemeNotInForce
	}

	// The node: the top, the unplaced node, or a concept by chunk id or tag.
	var node *memrank.OntologyConcept
	unplaced := req.Node == SchemeTreeUnplaced
	if req.Node != "" && !unplaced {
		for i := range scheme.Concepts {
			c := &scheme.Concepts[i]
			if c.ChunkID == req.Node || c.Tag == req.Node {
				node = c
				break
			}
		}
		if node == nil {
			return SchemeTree{}, ErrSchemeTreeNodeNotFound
		}
	}

	list, err := d.readableDocList(ctx, acl)
	if err != nil {
		return SchemeTree{}, err
	}
	m, err := d.conceptMembership(ctx, key, []memrank.OntologyScheme{*scheme}, list)
	if err != nil {
		return SchemeTree{}, err
	}
	directCount := map[string]int{}
	for _, concepts := range m.direct {
		for id := range concepts {
			directCount[id]++
		}
	}

	out := SchemeTree{
		Scheme: SchemeTreeScheme{Name: scheme.Name, ChunkID: scheme.ChunkID, Domain: scheme.Domain, Origin: scheme.Origin,
			Retired: scheme.EntryStatus == memrank.OntologyStatusRetired, Members: len(m.docSchemes)},
		Children:  []SchemeTreeNode{},
		Documents: []SchemeTreeDocument{},
	}
	projected, aliases := d.schemeProjectedTypes(read, scheme)
	if out.Scheme.Unplaced, err = d.schemeUnplacedCount(ctx, key, list, read, projected, aliases, m); err != nil {
		return SchemeTree{}, err
	}

	switch {
	case unplaced:
		out.Node = &SchemeTreeNode{Tag: SchemeTreeUnplaced, Name: SchemeTreeUnplaced,
			Members: out.Scheme.Unplaced, DirectMembers: out.Scheme.Unplaced}
		ids, next, err := d.schemeUnplacedPage(ctx, key, list, read, projected, aliases, m, req.After, req.From, limit)
		if err != nil {
			return SchemeTree{}, err
		}
		if out.Documents, err = d.schemeTreeRows(ctx, key, ids, nil, nil); err != nil {
			return SchemeTree{}, err
		}
		out.NextCursor = next
		return out, nil
	case node != nil:
		out.Node = &SchemeTreeNode{ChunkID: node.ChunkID, Tag: node.Tag, Name: node.Name,
			Members: len(m.members[node.ChunkID]), DirectMembers: directCount[node.ChunkID],
			HasChildren: hasNarrower(scheme.Concepts, node), Retired: node.EntryStatus == memrank.OntologyStatusRetired}
	}

	depth := 0
	if node != nil {
		depth = len(node.Path)
	}
	for i := range scheme.Concepts {
		c := &scheme.Concepts[i]
		if len(c.Path) != depth+1 || (node != nil && !pathUnder(c.Path, node.Path)) {
			continue
		}
		out.Children = append(out.Children, SchemeTreeNode{ChunkID: c.ChunkID, Tag: c.Tag, Name: c.Name,
			Members: len(m.members[c.ChunkID]), DirectMembers: directCount[c.ChunkID],
			HasChildren: hasNarrower(scheme.Concepts, c), Retired: c.EntryStatus == memrank.OntologyStatusRetired})
	}
	if node == nil {
		return out, nil
	}

	ids, placements, err := d.schemeNodePlacements(ctx, key, list, node.ChunkID, req.IncludeProposed)
	if err != nil {
		return SchemeTree{}, err
	}
	page, next := pageAfter(ids, req.After, req.From, limit)
	tagOf := map[string]string{}
	for _, c := range scheme.Concepts {
		tagOf[c.ChunkID] = c.Tag
	}
	if out.Documents, err = d.schemeTreeRows(ctx, key, page, placements, func(docID string) []string {
		var also []string
		for id := range m.direct[docID] {
			if id != node.ChunkID && tagOf[id] != "" {
				also = append(also, tagOf[id])
			}
		}
		sort.Strings(also)
		return also
	}); err != nil {
		return SchemeTree{}, err
	}
	out.NextCursor = next
	return out, nil
}

// schemeTreeAccess reads the tenant ontology for a tree read and holds the caller to
// what such a read needs: the read verb on the ontology document, as describe_ontology
// asks, and the tenant scope, since the members are tenant data as with_counts' are.
func (d *Document) schemeTreeAccess(ctx context.Context) (sqlmem.ScopeKey, OntologyRead, *docACL, error) {
	key, _, err := d.ontologyTenantKey(ctx)
	if err != nil {
		return sqlmem.ScopeKey{}, OntologyRead{}, nil, err
	}
	read, ok := d.tenantOntologyRead(ctx)
	if !ok {
		return sqlmem.ScopeKey{}, OntologyRead{}, nil, ErrSchemeReadPartial
	}
	acl := d.newDocACL(ctx, key)
	if read.DocumentID != "" && acl != nil {
		if r, err := acl.document(ctx, "scheme_tree", "read", read.DocumentID); err != nil {
			return sqlmem.ScopeKey{}, OntologyRead{}, nil, err
		} else if r != nil {
			return sqlmem.ScopeKey{}, OntologyRead{}, nil, fmt.Errorf("%w: %s", ErrSchemeTreeForbidden, r.Text)
		}
	}
	if _, _, err := d.resolveScope(ctx, "tenant"); err != nil {
		return sqlmem.ScopeKey{}, OntologyRead{}, nil, fmt.Errorf("%w: the tree lists the tenant's documents, and this caller is not granted the tenant scope", ErrSchemeTreeForbidden)
	}
	return key, read, acl, nil
}

// pathUnder reports whether path lies under (or at) prefix, name by name.
func pathUnder(path, prefix []string) bool {
	if len(path) < len(prefix) {
		return false
	}
	for i := range prefix {
		if path[i] != prefix[i] {
			return false
		}
	}
	return true
}

// hasNarrower reports whether any concept of concepts is narrower than c.
func hasNarrower(concepts []memrank.OntologyConcept, c *memrank.OntologyConcept) bool {
	for i := range concepts {
		if len(concepts[i].Path) == len(c.Path)+1 && pathUnder(concepts[i].Path, c.Path) {
			return true
		}
	}
	return false
}

// pageAfter cuts the sorted ids after cursor after, or from id from on, into a page of
// limit, with the cursor of the next page ("" on the last).
func pageAfter(ids []string, after, from string, limit int) ([]string, string) {
	start := sort.SearchStrings(ids, after)
	if after != "" && start < len(ids) && ids[start] == after {
		start++
	}
	if from != "" {
		start = sort.SearchStrings(ids, from)
	}
	end := min(start+limit, len(ids))
	if end < len(ids) {
		return ids[start:end], ids[end-1]
	}
	return ids[start:end], ""
}

// schemeProjectedTypes is the document types a scheme arranges: its projected classes
// (projectedClasses) and each one's former name, the aliases resolving a former name
// to its class.
func (d *Document) schemeProjectedTypes(read OntologyRead, scheme *memrank.OntologyScheme) (map[string]bool, memrank.ClassAliases) {
	aliases := memrank.TenantClassAliases(read.Terms, read.Confirmed)
	classes := projectedClasses(scheme.Projects, describeOntologyRead(read).Classes)
	for name := range classes {
		if former := aliases.Former(name); former != "" {
			classes[former] = true
		}
	}
	return classes, aliases
}

// schemeUnplacedCount is the readable documents of the projected types under no
// concept of the scheme, the ontology document itself left out, as describeUnplaced
// counts them.
func (d *Document) schemeUnplacedCount(ctx context.Context, key sqlmem.ScopeKey, list *docReadList, read OntologyRead,
	projected map[string]bool, aliases memrank.ClassAliases, m conceptMembership) (int, error) {
	types := map[string]int{}
	if err := d.countDocumentTypes(ctx, key, list, types); err != nil {
		return 0, err
	}
	n := 0
	for typ, count := range types {
		if projected[typ] || projected[aliases.Resolve(typ)] {
			n += count
		}
	}
	for docID := range m.docSchemes {
		if typ := m.docType[docID]; projected[typ] || projected[aliases.Resolve(typ)] {
			n--
		}
	}
	if read.DocumentID != "" && list.readable(read.DocumentID) && len(m.docSchemes[read.DocumentID]) == 0 {
		res, err := d.query(ctx, key, `SELECT type FROM documents WHERE documents.deleted_at IS NULL AND id = ? LIMIT 1`, read.DocumentID)
		if err != nil {
			return 0, err
		}
		if len(res.Rows) > 0 {
			if typ := asStr(res.Rows[0][0]); projected[typ] || projected[aliases.Resolve(typ)] {
				n--
			}
		}
	}
	return max(n, 0), nil
}

// schemeUnplacedPage lists, by document id after after (or from from on), up to limit
// readable documents of the projected types under no concept of the scheme, and the
// next page's cursor.
func (d *Document) schemeUnplacedPage(ctx context.Context, key sqlmem.ScopeKey, list *docReadList, read OntologyRead,
	projected map[string]bool, aliases memrank.ClassAliases, m conceptMembership, after, from string, limit int) ([]string, string, error) {
	names := make([]string, 0, len(projected))
	for name := range projected {
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil, "", nil
	}
	sort.Strings(names)
	ph, targs := inPlaceholders(names)
	var ids []string
	cursor, cmp := after, ">"
	if from != "" {
		cursor, cmp = from, ">="
	}
	for len(ids) <= limit {
		args := append(append([]any{}, targs...), cursor, schemeTreeUnplacedBatch)
		res, err := d.query(ctx, key, `SELECT id, type FROM documents WHERE documents.deleted_at IS NULL AND type IN (`+ph+`) AND id `+cmp+` ? ORDER BY id LIMIT ?`, args...)
		if err != nil {
			return nil, "", err
		}
		for _, r := range res.Rows {
			id := asStr(r[0])
			cursor, cmp = id, ">"
			if id == read.DocumentID || !list.readable(id) || len(m.docSchemes[id]) > 0 {
				continue
			}
			if typ := asStr(r[1]); !projected[typ] && !projected[aliases.Resolve(typ)] {
				continue
			}
			ids = append(ids, id)
			if len(ids) > limit {
				break
			}
		}
		if len(res.Rows) < schemeTreeUnplacedBatch {
			break
		}
	}
	if len(ids) > limit {
		return ids[:limit], ids[limit-1], nil
	}
	return ids, "", nil
}

// schemeNodePlacements lists the readable documents placed on concept itself, sorted
// by id, with the statement placing each: a live one, or with includeProposed a
// proposal too, asserted before proposed and then the most confident. Keyset-paged on
// (document, statement), so the operator's row cap never cuts the set silently.
func (d *Document) schemeNodePlacements(ctx context.Context, key sqlmem.ScopeKey, list *docReadList, concept string,
	includeProposed bool) ([]string, map[string]*SchemeTreePlacement, error) {
	kinds, _ := d.expandKindFilter(ctx, []string{"subject"})
	kph, kargs := inPlaceholders(kinds)
	vis, vargs := statementVisibility{includeProposed: includeProposed}.clause()
	stmt := `SELECT c.document_id, e.id, e.status, e.method, e.confidence FROM chunk_edges e
	           JOIN chunks c ON c.deleted_at IS NULL AND c.id = e.from_id
	          WHERE e.kind IN (` + kph + `) AND e.to_id = ? AND ` + vis + `
	            AND (c.document_id > ? OR (c.document_id = ? AND e.id > ?))
	          ORDER BY c.document_id, e.id LIMIT ?`
	placements := map[string]*SchemeTreePlacement{}
	afterDoc, afterEdge := "", ""
	for {
		args := append(append(append(append([]any{}, kargs...), concept), vargs...), afterDoc, afterDoc, afterEdge, searchFilterPage)
		res, err := d.query(ctx, key, stmt, args...)
		if err != nil {
			return nil, nil, err
		}
		for _, r := range res.Rows {
			if len(r) < 5 {
				return nil, nil, fmt.Errorf("scheme tree: a placement row of %d columns", len(r))
			}
			docID := asStr(r[0])
			afterDoc, afterEdge = docID, asStr(r[1])
			if !list.readable(docID) {
				continue
			}
			p := &SchemeTreePlacement{Status: asStr(r[2]), Method: asStr(r[3]), Confidence: asFloat64Ptr(r[4])}
			if cur := placements[docID]; cur == nil || betterPlacement(p, cur) {
				placements[docID] = p
			}
		}
		if len(res.Rows) == 0 || (!res.Truncated && len(res.Rows) < searchFilterPage) {
			break
		}
	}
	ids := make([]string, 0, len(placements))
	for id := range placements {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, placements, nil
}

// betterPlacement: an asserted statement before a proposal, then the more confident.
func betterPlacement(p, cur *SchemeTreePlacement) bool {
	if (p.Status == edgeStatusProposed) != (cur.Status == edgeStatusProposed) {
		return cur.Status == edgeStatusProposed
	}
	conf := func(x *SchemeTreePlacement) float64 {
		if x.Confidence == nil {
			return -1
		}
		return *x.Confidence
	}
	return conf(p) > conf(cur)
}

// schemeTreeRows reads the page's documents in its order: title, type, first Path name
// and document brief, with the placement on the node and the other concepts it is on
// when given. A document gone since the membership read is left out.
func (d *Document) schemeTreeRows(ctx context.Context, key sqlmem.ScopeKey, ids []string,
	placements map[string]*SchemeTreePlacement, also func(string) []string) ([]SchemeTreeDocument, error) {
	rows := []SchemeTreeDocument{}
	if len(ids) == 0 {
		return rows, nil
	}
	type docRow struct{ title, typ, root string }
	byID := map[string]docRow{}
	capped, err := d.eachFacetBatch(ctx, key, ids, `SELECT id, title, type, root_chunk_id FROM documents WHERE documents.deleted_at IS NULL AND id IN (%s)`, nil, nil, func(r []any) {
		byID[asStr(r[0])] = docRow{title: asStr(r[1]), typ: asStr(r[2]), root: asStr(r[3])}
	})
	if err == nil && capped {
		err = fmt.Errorf("scheme tree: a document batch was cut short")
	}
	if err != nil {
		return nil, err
	}

	paths := map[string]string{}
	if dirents, err := d.Store.DirentListByDocuments(ctx, direntTenant(ctx), key.Scope, direntScopeID(key), ids); err == nil {
		sort.Slice(dirents, func(i, j int) bool {
			return dirents[i].ParentPath+dirents[i].Name < dirents[j].ParentPath+dirents[j].Name
		})
		for _, r := range dirents {
			if docID := direntDocumentID(r); docID != "" && paths[docID] == "" {
				paths[docID] = r.ParentPath + r.Name
			}
		}
	}
	roots := make([]string, 0, len(byID))
	for _, r := range byID {
		if r.root != "" {
			roots = append(roots, r.root)
		}
	}
	// A brief is a nicety: a fault reading annotations leaves the rows without one.
	briefs, _ := d.annotationRecordsFor(ctx, key, roots, annotationLevelDocument)

	for _, id := range ids {
		r, ok := byID[id]
		if !ok {
			continue
		}
		row := SchemeTreeDocument{DocumentID: id, Title: r.title, Type: r.typ, Path: strings.TrimSpace(paths[id])}
		if rec, ok := briefs[r.root][annotationLevelDocument]; ok {
			row.Brief = rec.Brief
		}
		if placements != nil {
			row.Placement = placements[id]
		}
		if also != nil {
			row.Also = also(id)
		}
		rows = append(rows, row)
	}
	return rows, nil
}
