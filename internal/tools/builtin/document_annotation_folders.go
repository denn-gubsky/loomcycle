package builtin

// document_annotation_folders.go — the annotation of a Path folder.
//
// A folder has no row of its own (directories are implicit), so its annotation
// lives on a real document named <folder>/_annotation, of the operational type
// Annotation: its title is the folder's name, its root fields say which folder
// and which documents it covers and carry the brief, and its root chunk holds
// the (root, path) record. The document's body stays empty on purpose: the
// abstract lives in the record, so the document is never ranked by an ordinary
// search as if it were knowledge. A folder that is itself a document (a document
// with names below it) gets no _annotation document; its path record sits on that
// document's own root, and the document's content is not touched.
//
// A folder's annotation is written from its direct children — each document's
// annotation and each sub-folder's — its classification (how many documents of
// each class, and the topics they are about) and the kinds of relation among the
// documents it covers. A change deep below reaches it only through the
// sub-folder's annotation, as a section's does through its parts.
//
// What a folder's annotation says is drawn from every document it covers, so it
// is withheld from a caller who may not read every one of them: the record, and
// the _annotation document itself, which answers as not found.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/memory/nodestats"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const (
	// annotationDocName is the reserved last segment of a folder's annotation
	// document.
	annotationDocName = "_annotation"
	// annotationDocType is its root type, one of the operational document types.
	annotationDocType = "Annotation"
	// maxFolderChildren is how many direct children a folder request names one by
	// one; past it the rest are grouped by class with counts.
	maxFolderChildren = 60
	// folderGroupTitles is how many titles a grouped class names.
	folderGroupTitles = 5
	maxFolderConcepts = 10
	// folderContextPromptVersion is the first folder prompt version whose request
	// also carries the folder's typical documents, its sibling folders and its
	// documents' stored statuses (RFC GM P6). An earlier version's inputs, and so
	// its hash, are exactly what they were.
	folderContextPromptVersion = 3
	// maxFolderSiblings bounds how many sibling folders one request names, and
	// maxFolderSiblingChecks how many it looks at to find them (some may be left
	// out for access, or moved).
	maxFolderSiblings      = 10
	maxFolderSiblingChecks = 3 * maxFolderSiblings
)

// migrateAnnotationFolders adds the folder a path record is of and the documents
// it covers, to a scope whose chunk_annotations predates them.
func (d *Document) migrateAnnotationFolders(ctx context.Context, key sqlmem.ScopeKey) error {
	if d.tableHasColumn(ctx, key, "chunk_annotations", "folder") && d.tableHasColumn(ctx, key, "chunk_annotations", "covers") {
		return nil
	}
	if !d.tableHasColumn(ctx, key, "chunk_annotations", "folder") {
		if err := d.exec(ctx, key, `ALTER TABLE chunk_annotations ADD COLUMN folder TEXT`); err != nil {
			return err
		}
	}
	if !d.tableHasColumn(ctx, key, "chunk_annotations", "covers") {
		if err := d.exec(ctx, key, `ALTER TABLE chunk_annotations ADD COLUMN covers TEXT`); err != nil {
			return err
		}
	}
	return nil
}

// annotationExcludedTrees are the Path trees no annotation covers: subject
// documents (entities) and the memory layer's documents.
var annotationExcludedTrees = []string{subjectDocPathPrefix, "/memory/"}

func annotationExcludedTree(full string) bool {
	for _, p := range annotationExcludedTrees {
		if strings.HasPrefix(full+"/", p) {
			return true
		}
	}
	return false
}

// isAnnotationDocName reports a Path name whose last segment is the reserved
// annotation name.
func isAnnotationDocName(canonical string) bool {
	_, name, isRoot := splitPath(canonical)
	return !isRoot && name == annotationDocName
}

// annotationNameErr refuses creating or renaming a tenant name to or from the
// reserved last segment, unless the caller writes annotations.
func annotationNameErr(ctx context.Context, scope string, canonical ...string) error {
	if scope != "tenant" || annotationWriteAllowed(ctx) {
		return nil
	}
	if _, ok := ctx.Value(annotationProvisionKey{}).(bool); ok {
		return nil
	}
	for _, c := range canonical {
		if isAnnotationDocName(c) {
			return &reservedNameError{name: c, why: "the name " + annotationDocName +
				" is reserved for a folder's annotation, which only the annotation pass and the operator write"}
		}
	}
	return nil
}

// annotationProvisionKey marks the runtime's own write of an _annotation
// document. Unexported, so nothing outside this package can set it.
type annotationProvisionKey struct{}

// folderChild is one direct child of a folder as the model sees it.
type folderChild struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"` // document | folder
	DocumentID string `json:"document_id,omitempty"`
	Title      string `json:"title,omitempty"`
	Class      string `json:"class,omitempty"`
	Brief      string `json:"brief,omitempty"`
	Stale      bool   `json:"stale,omitempty"`
}

type folderGroup struct {
	Class  string   `json:"class"`
	Count  int      `json:"count"`
	Titles []string `json:"titles"`
}

type folderCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// folderInputs is everything a folder's annotation is written from.
type folderInputs struct {
	Level      string        `json:"level"`
	Path       string        `json:"path"`
	Title      string        `json:"title"`
	Parent     string        `json:"parent,omitempty"`
	ChunkID    string        `json:"chunk_id,omitempty"`
	DocumentID string        `json:"document_id,omitempty"`
	Classes    []folderCount `json:"classes"`
	Concepts   []folderCount `json:"concepts,omitempty"`
	// ConceptName / ConceptMeaning are the concept of the tenant's schemes the
	// folder is named for, when one is.
	ConceptName    string            `json:"concept,omitempty"`
	ConceptMeaning string            `json:"concept_meaning,omitempty"`
	Children       []folderChild     `json:"children"`
	ChildrenMore   []folderGroup     `json:"children_more,omitempty"`
	Relations      []folderCount     `json:"relations,omitempty"`
	Covers         []string          `json:"covers"`
	Above          *annotationAbove  `json:"above,omitempty"`
	Language       string            `json:"language"`
	PromptVersion  int               `json:"prompt_version"`
	InputsSHA256   string            `json:"inputs_sha256"`
	Record         *annotationRecord `json:"record,omitempty"`
	Stale          bool              `json:"stale"`
	FolderDocument bool              `json:"folder_document,omitempty"`

	// From folderContextPromptVersion on (RFC GM P6). MemberStatuses counts the
	// covered documents' stored statuses, so a folder of shipped work is not called
	// a set of proposals (#2716); it is not hashed, as a node's is not: a status
	// change reaches the folder through its document's own annotation. Exemplars are
	// typical covered documents with their brief and abstract. Siblings are the
	// folders beside this one, each with its brief, so the brief can say what sets
	// this folder apart, at most maxFolderSiblings.
	MemberStatuses []folderCount     `json:"member_statuses,omitempty"`
	Exemplars      []nodeMemberBrief `json:"exemplars,omitempty"`
	Siblings       []folderSibling   `json:"siblings,omitempty"`
	// drawsOn is the documents the siblings' briefs were written from. The stored
	// record is withheld from a reader who may not read every one of them, as from
	// one who may not read a covered document (setFolderAnnotation).
	drawsOn []string
	// shownSiblings digests the siblings shown (record, brief, documents); it ends
	// the inputs hash after folderSiblingsSep.
	shownSiblings string
}

// folderSibling is a folder beside the one annotated, as its request names it.
type folderSibling struct {
	Name  string `json:"name"`
	Brief string `json:"brief"`
}

// folderTarget is where a folder's path record lives.
type folderTarget struct {
	canonical string
	// folderDoc is the document named at the folder's own path, when the folder is
	// a document with names below it; its root carries the record.
	folderDoc string
	// annDoc is the folder's _annotation document, when it has one.
	annDoc string
	// root is the chunk that carries (or will carry) the record: folderDoc's
	// root, else annDoc's, else "".
	root string
}

func (d *Document) direntDocument(ctx context.Context, key sqlmem.ScopeKey, parent, name string) (string, error) {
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

func (d *Document) rootChunkOf(ctx context.Context, key sqlmem.ScopeKey, docID string) (string, error) {
	res, err := d.query(ctx, key, `SELECT root_chunk_id FROM documents WHERE documents.deleted_at IS NULL AND id = ?`, docID)
	if err != nil || len(res.Rows) == 0 {
		return "", err
	}
	return asStr(res.Rows[0][0]), nil
}

// folderTargetOf resolves where the folder canonical's record lives.
func (d *Document) folderTargetOf(ctx context.Context, key sqlmem.ScopeKey, canonical string) (folderTarget, error) {
	t := folderTarget{canonical: canonical}
	if parent, name, isRoot := splitPath(canonical); !isRoot {
		id, err := d.direntDocument(ctx, key, parent, name)
		if err != nil {
			return t, err
		}
		t.folderDoc = id
	}
	id, err := d.direntDocument(ctx, key, dirPrefix(canonical), annotationDocName)
	if err != nil {
		return t, err
	}
	t.annDoc = id
	switch {
	case t.folderDoc != "":
		t.root, err = d.rootChunkOf(ctx, key, t.folderDoc)
	case t.annDoc != "":
		t.root, err = d.rootChunkOf(ctx, key, t.annDoc)
	}
	return t, err
}

// folderRecord is the path record of a folder, if it has one.
func (d *Document) folderRecord(ctx context.Context, key sqlmem.ScopeKey, t folderTarget) (*annotationRecord, error) {
	if t.root == "" {
		return nil, nil
	}
	recs, err := d.annotationRecordsFor(ctx, key, []string{t.root}, annotationLevelPath)
	if err != nil {
		return nil, err
	}
	if rec, ok := recs[t.root][annotationLevelPath]; ok {
		return &rec, nil
	}
	return nil, nil
}

// folderInputsFor computes what the folder canonical's annotation is written
// from, and its hash. acl filters only what is shown (sub-folder briefs whose
// covers the caller may not read); the hash covers everything.
func (s *annotationScope) folderInputsFor(ctx context.Context, canonical string, promptVersion int, acl *docACL) (folderInputs, error) {
	d, key := s.d, s.key
	parent, name, isRoot := splitPath(canonical)
	in := folderInputs{Level: annotationLevelPath, Path: canonical, Title: name, PromptVersion: promptVersion,
		Classes: []folderCount{}, Children: []folderChild{}, Covers: []string{}}
	if isRoot {
		in.Title = "/"
	} else {
		in.Parent = strings.TrimSuffix(parent, "/")
		if in.Parent == "" {
			in.Parent = "/"
		}
	}
	t, err := d.folderTargetOf(ctx, key, canonical)
	if err != nil {
		return in, err
	}
	in.ChunkID, in.FolderDocument = t.root, t.folderDoc != ""
	if t.folderDoc != "" {
		in.DocumentID = t.folderDoc
	} else {
		in.DocumentID = t.annDoc
	}
	prefix := dirPrefix(canonical)
	rows, err := d.Store.DirentListUnder(ctx, direntTenant(ctx), key.Scope, direntScopeID(key), prefix)
	if err != nil {
		return in, err
	}
	// Every document below, and the direct children: documents and sub-folders.
	type docRef struct{ name, id string }
	var direct []docRef
	subFolders := map[string]bool{}
	coverSet := map[string]bool{}
	// docName is each covered document's first name below the folder, in sort
	// order: what orders and groups its typical documents.
	docName := map[string]string{}
	for _, r := range rows {
		// The subject and memory trees hold entities and the memory layer's own
		// documents, never annotated, so a folder above them does not cover them.
		if annotationExcludedTree(r.ParentPath + r.Name) {
			continue
		}
		if r.Kind == "document" && r.Name != annotationDocName {
			var ref struct {
				DocumentID string `json:"document_id"`
			}
			_ = json.Unmarshal(r.ResourceRef, &ref)
			if ref.DocumentID != "" {
				coverSet[ref.DocumentID] = true
				if n, ok := docName[ref.DocumentID]; !ok || r.ParentPath+r.Name < n {
					docName[ref.DocumentID] = r.ParentPath + r.Name
				}
				if r.ParentPath == prefix {
					direct = append(direct, docRef{name: r.Name, id: ref.DocumentID})
				}
			}
		}
		if r.ParentPath == prefix && r.Kind == "directory" {
			subFolders[r.Name] = true
		} else if r.ParentPath != prefix {
			rest := strings.TrimPrefix(r.ParentPath, prefix)
			if i := strings.IndexByte(rest, '/'); i > 0 {
				subFolders[rest[:i]] = true
			}
		}
	}
	if t.folderDoc != "" {
		delete(coverSet, t.folderDoc)
	}
	// Annotation documents are never covered: they say nothing of their own.
	ids := make([]string, 0, len(coverSet))
	for id := range coverSet {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	types := map[string]string{}
	titles := map[string]string{}
	roots := map[string]string{}
	statuses := map[string]string{}
	for start := 0; start < len(ids); start += 500 {
		end := min(start+500, len(ids))
		ph, args := inPlaceholders(ids[start:end])
		res, err := d.query(ctx, key, `SELECT id, title, type, root_chunk_id, coalesce(status, '') FROM documents WHERE documents.deleted_at IS NULL AND id IN (`+ph+`)`, args...)
		if err != nil {
			return in, err
		}
		for _, r := range res.Rows {
			id := asStr(r[0])
			titles[id], types[id], roots[id], statuses[id] = asStr(r[1]), asStr(r[2]), asStr(r[3]), asStr(r[4])
		}
	}
	classCount := map[string]int{}
	for _, id := range ids {
		if _, ok := titles[id]; !ok || memrank.IsOperationalDocumentType(types[id]) {
			continue
		}
		in.Covers = append(in.Covers, id)
		cls := types[id]
		if cls == "" {
			cls = "(untyped)"
		}
		classCount[cls]++
	}
	in.Classes = sortedCounts(classCount, 0)

	// The direct children's own annotations.
	var rootIDs []string
	for _, c := range direct {
		if r := roots[c.id]; r != "" {
			rootIDs = append(rootIDs, r)
		}
	}
	docRecs, err := d.annotationRecordsFor(ctx, key, rootIDs, annotationLevelDocument)
	if err != nil {
		return in, err
	}
	sort.Slice(direct, func(i, j int) bool { return direct[i].name < direct[j].name })
	var terms []string
	langs := map[string]int{}
	var children []folderChild
	for _, c := range direct {
		if _, ok := titles[c.id]; !ok || memrank.IsOperationalDocumentType(types[c.id]) {
			continue
		}
		ch := folderChild{Name: c.name, Kind: "document", DocumentID: c.id, Title: titles[c.id], Class: types[c.id]}
		term := "d:" + c.name + ":" + titles[c.id] + ":none"
		if rec, ok := docRecs[roots[c.id]][annotationLevelDocument]; ok {
			ch.Brief = rec.Brief
			term = "d:" + c.name + ":" + sha256Hex(titles[c.id]+"\x00"+rec.Brief+"\x00"+rec.Abstract)
			langs[rec.Language]++
		}
		terms = append(terms, term)
		children = append(children, ch)
	}
	var folderNames []string
	for n := range subFolders {
		if n != "" {
			folderNames = append(folderNames, n)
		}
	}
	sort.Strings(folderNames)
	for _, n := range folderNames {
		sub := prefix + n
		st, err := d.folderTargetOf(ctx, key, sub)
		if err != nil {
			return in, err
		}
		rec, err := d.folderRecord(ctx, key, st)
		if err != nil {
			return in, err
		}
		ch := folderChild{Name: n, Kind: "folder"}
		term := "f:" + n + ":none"
		if rec != nil {
			term = "f:" + n + ":" + sha256Hex(rec.Brief+"\x00"+rec.Abstract)
			if ok, err := coversReadable(ctx, acl, rec.covers); err != nil {
				return in, err
			} else if ok {
				ch.Brief = rec.Brief
			}
		}
		terms = append(terms, term)
		children = append(children, ch)
	}
	if len(children) > maxFolderChildren {
		in.Children = children[:maxFolderChildren]
		groups := map[string]*folderGroup{}
		var order []string
		for _, ch := range children[maxFolderChildren:] {
			cls := ch.Class
			if ch.Kind == "folder" {
				cls = "folder"
			} else if cls == "" {
				cls = "(untyped)"
			}
			g := groups[cls]
			if g == nil {
				g = &folderGroup{Class: cls, Titles: []string{}}
				groups[cls] = g
				order = append(order, cls)
			}
			g.Count++
			if len(g.Titles) < folderGroupTitles {
				t := ch.Title
				if t == "" {
					t = ch.Name
				}
				g.Titles = append(g.Titles, t)
			}
		}
		for _, cls := range order {
			in.ChildrenMore = append(in.ChildrenMore, *groups[cls])
		}
	} else if children != nil {
		in.Children = children
	}

	// The topics the covered documents are about, and how they relate.
	if len(in.Covers) > 0 {
		if in.Concepts, err = s.coveredCounts(ctx, `SELECT ct.title FROM chunk_edges e
			JOIN chunks cf ON cf.deleted_at IS NULL AND cf.id = e.from_id JOIN chunks ct ON ct.deleted_at IS NULL AND ct.id = e.to_id
			WHERE e.kind = 'subject' AND e.status = 'asserted' AND e.expired_at IS NULL AND cf.document_id IN (%s)`,
			in.Covers, maxFolderConcepts); err != nil {
			return in, err
		}
		if in.Relations, err = s.coveredCounts(ctx, `SELECT e.kind FROM chunk_edges e
			JOIN chunks cf ON cf.deleted_at IS NULL AND cf.id = e.from_id JOIN chunks ct ON ct.deleted_at IS NULL AND ct.id = e.to_id
			WHERE e.status = 'asserted' AND e.expired_at IS NULL AND e.kind <> 'subject'
			  AND cf.document_id <> ct.document_id AND cf.document_id IN (%s) AND ct.document_id IN (%[1]s)`,
			in.Covers, 0); err != nil {
			return in, err
		}
	}

	// The language: the tenant's, when it enforces one; else the one most of its
	// documents' annotations are written in.
	in.Language = annotationFallbackLanguage
	best := 0
	for l, n := range langs {
		if n > best || (n == best && l < in.Language) {
			in.Language, best = l, n
		}
	}
	if l := s.enforcedLanguage(ctx); l != "" {
		in.Language = l
	}
	in.ConceptName, in.ConceptMeaning = s.folderConcept(ctx, in.Title)
	if !isRoot {
		pt, err := d.folderTargetOf(ctx, key, in.Parent)
		if err == nil {
			if rec, err := d.folderRecord(ctx, key, pt); err == nil && rec != nil {
				if ok, _ := coversReadable(ctx, acl, rec.covers); ok {
					in.Above = &annotationAbove{Level: annotationLevelPath, Abstract: rec.Abstract}
				}
			}
		}
	}
	var exemplarTerms, siblingTerms []string
	if promptVersion >= folderContextPromptVersion {
		if exemplarTerms, siblingTerms, err = s.folderContext(ctx, &in, canonical, docName, types, statuses, roots); err != nil {
			return in, err
		}
	}
	canon := struct {
		V             int      `json:"v"`
		Level         string   `json:"level"`
		Path          string   `json:"path"`
		Language      string   `json:"language"`
		PromptVersion int      `json:"prompt_version"`
		Children      []string `json:"children"`
		Classes       []string `json:"classes"`
		Concepts      []string `json:"concepts"`
		Relations     []string `json:"relations"`
		Concept       string   `json:"concept,omitempty"`
		// Empty below folderContextPromptVersion, so an earlier version's hash is
		// unchanged.
		Exemplars       []string `json:"exemplars,omitempty"`
		SiblingsLeftOut []string `json:"siblings_left_out,omitempty"`
	}{V: annotationCanonVersion, Level: annotationLevelPath, Path: canonical, Language: in.Language,
		PromptVersion: promptVersion, Children: terms, Exemplars: exemplarTerms, SiblingsLeftOut: siblingTerms}
	if in.ConceptName != "" {
		canon.Concept = in.ConceptName + "\x00" + in.ConceptMeaning
	}
	for _, c := range in.Classes {
		canon.Classes = append(canon.Classes, c.Name+"="+strconv.Itoa(c.Count))
	}
	for _, c := range in.Concepts {
		canon.Concepts = append(canon.Concepts, c.Name+"="+strconv.Itoa(c.Count))
	}
	for _, c := range in.Relations {
		canon.Relations = append(canon.Relations, c.Name+"="+strconv.Itoa(c.Count))
	}
	raw, _ := json.Marshal(canon)
	in.InputsSHA256 = sha256Hex(string(raw))
	if in.shownSiblings != "" {
		in.InputsSHA256 += folderSiblingsSep + in.shownSiblings
	}
	return in, nil
}

// folderSiblingsSep ends a folder hash's staleness part and starts the digest of
// the siblings its request showed (folderContext). set_annotation compares the
// whole hash, so a write is refused when a shown sibling changed since the inputs
// were read: the record is then withheld on the documents its text came from.
// Staleness compares only the part before it (folderHashBase), so a sibling's
// rewrite never makes the folders beside it stale.
const folderSiblingsSep = "/s:"

// folderHashBase is the staleness part of a folder's inputs hash.
func folderHashBase(h string) string {
	base, _, _ := strings.Cut(h, folderSiblingsSep)
	return base
}

// folderContext fills what a folder's request carries from
// folderContextPromptVersion on (RFC GM P6) and returns the hash terms of its
// typical documents and its siblings.
//
// Neither reads a vector. RFC GM §4.5 takes them from the node statistics with the
// folder as the node, but vectors are kept only on Postgres with pgvector, and a
// folder's inputs are computed again on every stale check (a listing with
// summaries checks up to maxSummaryStaleChecks folders), where a scan of the
// scope's annotation vectors per folder has no bound. So the typical documents
// are the covered documents of the folder's commonest classes that carry a
// document annotation, one from each sub-folder (and one from the folder's own
// documents) before a second from any; the siblings are the folders beside this
// one that have a record, by name.
//
// The siblings are a hint at what to set this folder apart from, not what it
// holds, so the hash leaves them out: hashing their briefs would make siblings
// stale each other in turn on every pass, so a prompt version bump would never
// settle, and hashing their names would make a first pass over new sibling
// folders write each twice (an earlier one goes stale when a later one gets its
// first record). What the hash does carry is the record ids of the siblings LEFT
// OUT for access (sibTerms; ids, not names, since the hash is returned to the
// caller): a sibling restricted since the write makes the folder stale, so it is
// written again without that sibling's brief. The shown siblings are digested
// after folderSiblingsSep, which only a write compares.
//
// Access (RFC GM C8, D8). A typical document is a covered one, so the record's
// existing rule — shown only to a reader who may read every covered document —
// covers it. A sibling's documents are not covered: a sibling is named only when
// every member of the tenant may read every document its record draws on, and
// those documents are added to what the stored record is withheld on (drawsOn),
// so a sibling document restricted after the write withholds the record until it
// is written again without it.
func (s *annotationScope) folderContext(ctx context.Context, in *folderInputs, canonical string, docName, types, statuses, roots map[string]string) (exTerms, sibTerms []string, err error) {
	d, key := s.d, s.key
	st := map[string]int{}
	for _, id := range in.Covers {
		v := strings.TrimSpace(statuses[id])
		switch {
		case v == "":
			v = "none"
		case !isStatusWord(v):
			v = "other"
		}
		st[v]++
	}
	if len(st) > 0 {
		in.MemberStatuses = sortedCounts(st, 0)
	}

	if len(in.Covers) > 0 {
		tierCol := d.tableHasColumn(ctx, key, "chunk_annotations", "tier")
		// Which covered documents carry a usable document annotation: ids and tier
		// only, so a folder over every document of the scope reads no annotation text.
		annotated, err := s.annotatedRoots(ctx, in.Covers, roots, tierCol)
		if err != nil {
			return nil, nil, err
		}
		classCount := map[string]int{}
		for _, c := range in.Classes {
			classCount[c.Name] = c.Count
		}
		classOf := func(id string) string {
			if types[id] == "" {
				return "(untyped)"
			}
			return types[id]
		}
		// A metadata-only annotation was written without the document's content: it
		// is never a typical document (C9).
		var cands []string
		for _, id := range in.Covers {
			if annotated[id] {
				cands = append(cands, id)
			}
		}
		sort.Slice(cands, func(i, j int) bool {
			ci, cj := classCount[classOf(cands[i])], classCount[classOf(cands[j])]
			if ci != cj {
				return ci > cj
			}
			return docName[cands[i]] < docName[cands[j]]
		})
		prefix := dirPrefix(canonical)
		group := func(id string) string {
			rest := strings.TrimPrefix(docName[id], prefix)
			if i := strings.IndexByte(rest, '/'); i > 0 {
				return rest[:i]
			}
			return ""
		}
		var picked []string
		taken, groups := map[string]bool{}, map[string]bool{}
		for _, id := range cands {
			if len(picked) < nodestats.KExemplars && !groups[group(id)] {
				groups[group(id)], taken[id] = true, true
				picked = append(picked, id)
			}
		}
		for _, id := range cands {
			if len(picked) < nodestats.KExemplars && !taken[id] {
				taken[id] = true
				picked = append(picked, id)
			}
		}
		docs := map[string]*statDoc{}
		s.exemplarTextLoads += len(picked)
		if err := d.loadStatDocs(ctx, key, picked, docs, tierCol); err != nil {
			return nil, nil, err
		}
		for _, id := range picked {
			sd := docs[id]
			if sd == nil {
				continue
			}
			m := nodeMemberBrief{DocumentID: id, Title: sd.title, Class: types[id], Brief: sd.brief, Abstract: sd.abstract}
			in.Exemplars = append(in.Exemplars, m)
			exTerms = append(exTerms, id+":"+sha256Hex(m.Title+"\x00"+m.Class+"\x00"+m.Brief+"\x00"+m.Abstract))
		}
	}

	if canonical == "/" {
		return exTerms, nil, nil
	}
	parentPrefix := dirPrefix(in.Parent)
	// Only the folders directly beside this one: the parent's prefix, and no '/'
	// after it. A record whose folder is under no parent here is never read.
	like := escapeLike(parentPrefix, '!')
	res, err := d.query(ctx, key, `SELECT `+annotationSelectCols+annotationFrom+` WHERE a.level = ? AND a.folder LIKE ? ESCAPE '!' AND a.folder NOT LIKE ? ESCAPE '!' AND a.folder <> ?`,
		annotationLevelPath, like+"%", like+"%/%", canonical)
	if err != nil {
		return nil, nil, err
	}
	var sibs []annotationRecord
	for _, r := range res.Rows {
		s.siblingRows++
		rec := scanAnnotationRecord(r)
		name, ok := strings.CutPrefix(rec.Folder, parentPrefix)
		if !ok || name == "" || strings.Contains(name, "/") || rec.Folder == canonical ||
			annotationExcludedTree(rec.Folder) || len(rec.covers) == 0 {
			continue
		}
		sibs = append(sibs, rec)
	}
	sort.Slice(sibs, func(i, j int) bool { return sibs[i].Folder < sibs[j].Folder })
	var draws, shown []string
	for i, rec := range sibs {
		// Stop once the request is full, or after a bounded number of checks: each
		// is two name lookups and an access check over the sibling's documents.
		if len(in.Siblings) == maxFolderSiblings || i == maxFolderSiblingChecks {
			break
		}
		// The record's folder is where it was written; a folder moved since carries
		// its record elsewhere, so only one still at its name counts.
		s.siblingChecks++
		t, err := d.folderTargetOf(ctx, key, rec.Folder)
		if err != nil {
			return nil, nil, err
		}
		if t.root != rec.ChunkID {
			continue
		}
		_, name, _ := splitPath(rec.Folder)
		ok, err := s.everyMemberReads(ctx, rec.covers)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			// By its record's id, never its name: the hash is returned to the caller,
			// and a folder name is short enough to guess.
			sibTerms = append(sibTerms, rec.ChunkID)
			continue
		}
		in.Siblings = append(in.Siblings, folderSibling{Name: name, Brief: rec.Brief})
		draws = append(draws, rec.covers...)
		covers := append([]string(nil), rec.covers...)
		sort.Strings(covers)
		shown = append(shown, rec.ChunkID+":"+sha256Hex(rec.Brief)+":"+sha256Hex(strings.Join(covers, ",")))
	}
	in.drawsOn = draws
	if len(shown) > 0 {
		in.shownSiblings = sha256Hex(strings.Join(shown, "\n"))
	}
	return exTerms, sibTerms, nil
}

// annotatedRoots reports which of ids carry a document annotation that may be a
// typical document: one written from the document's content, not metadata-only
// (C9). It reads ids and tier only, never annotation text.
func (s *annotationScope) annotatedRoots(ctx context.Context, ids []string, roots map[string]string, tierCol bool) (map[string]bool, error) {
	docOfRoot := map[string]string{}
	var rootIDs []string
	for _, id := range ids {
		if r := roots[id]; r != "" {
			docOfRoot[r] = id
			rootIDs = append(rootIDs, r)
		}
	}
	tier := `''`
	if tierCol {
		tier = `coalesce(tier, '')`
	}
	out := map[string]bool{}
	for start := 0; start < len(rootIDs); start += nodeStatsDocBatch {
		ph, args := inPlaceholders(rootIDs[start:min(start+nodeStatsDocBatch, len(rootIDs))])
		res, err := s.d.query(ctx, s.key, `SELECT chunk_id, `+tier+` FROM chunk_annotations
			WHERE level = '`+annotationLevelDocument+`' AND chunk_id IN (`+ph+`)`, args...)
		if err != nil {
			return nil, err
		}
		if res.Truncated {
			return nil, fmt.Errorf("folder annotation: an annotation batch was cut short")
		}
		for _, r := range res.Rows {
			if asStr(r[1]) != "metadata" {
				out[docOfRoot[asStr(r[0])]] = true
			}
		}
	}
	return out, nil
}

// everyMemberReads reports whether every member of the tenant may read every one
// of ids (RFC GM C8). Only the tenant scope is shared by members; another scope's
// documents are its owner's, and every one counts.
func (s *annotationScope) everyMemberReads(ctx context.Context, ids []string) (bool, error) {
	if s.key.Scope != "tenant" {
		return true, nil
	}
	if !s.unrestrictedRead {
		list, err := s.d.unrestrictedDocList(ctx, s.key)
		if err != nil {
			return false, err
		}
		s.unrestricted, s.unrestrictedRead = list, true
	}
	for _, id := range ids {
		if !s.unrestricted.readable(id) {
			return false, nil
		}
	}
	return true, nil
}

// coveredCounts runs a one-column query over the covered documents (the %s is
// their id list) and counts its values, largest first.
func (s *annotationScope) coveredCounts(ctx context.Context, stmt string, covers []string, limit int) ([]folderCount, error) {
	ph, args := inPlaceholders(covers)
	q := fmt.Sprintf(stmt, ph)
	if strings.Count(q, ph) == 2 {
		args = append(args, args...)
	}
	res, err := s.d.query(ctx, s.key, q, args...)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, r := range res.Rows {
		if v := strings.TrimSpace(asStr(r[0])); v != "" {
			counts[v]++
		}
	}
	out := sortedCounts(counts, limit)
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func sortedCounts(m map[string]int, limit int) []folderCount {
	out := make([]folderCount, 0, len(m))
	for k, v := range m {
		out = append(out, folderCount{Name: k, Count: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Name < out[j].Name
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// coversReadable reports whether the caller may read every covered document. A
// caller whose set limits nothing may.
func coversReadable(ctx context.Context, acl *docACL, covers []string) (bool, error) {
	if acl == nil {
		return true, nil
	}
	limited, err := acl.limitsReading(ctx)
	if err != nil || !limited {
		return !limited, err
	}
	for _, id := range covers {
		ok, err := acl.readable(ctx, id)
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

// folderPathOf normalises a folder path: "/" stays "/", anything else loses its
// trailing slash.
func folderPathOf(raw string) (string, error) {
	if strings.TrimSpace(raw) == "/" {
		return "/", nil
	}
	return normalizePath(raw)
}

// --- the ops at level path ---

func (d *Document) folderAnnotationInputs(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput) (tools.Result, error) {
	const op = "annotation_inputs"
	canonical, err := folderPathOf(in.Path)
	if err != nil {
		return errValidation(op+": "+err.Error(), "Pass the folder's path, e.g. /kb/policies."), nil
	}
	s := d.newAnnotationScope(key, mscope)
	acl := d.newDocACL(ctx, key)
	got, err := s.folderInputsFor(ctx, canonical, in.PromptVersion, acl)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	// A folder's inputs name and describe every document below it, and show the
	// briefs of the siblings they name: they are read only by a caller who may read
	// all of those documents, as the annotation itself is. (A read deny on any
	// document already refuses this op at the scope gate; this holds without it.)
	if refused := folderCoversRefusal(ctx, op, acl, withheldOn(got.Covers, got.drawsOn)); refused != nil {
		return *refused, nil
	}
	got.Stale = true
	t, err := d.folderTargetOf(ctx, key, canonical)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	rec, err := d.folderRecord(ctx, key, t)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	// The stored record may have been written from documents today's inputs no
	// longer reach (a sibling since gone, a document moved out): it is the caller's
	// only if it may read everything the record is withheld on.
	if rec != nil {
		if ok, err := coversReadable(ctx, acl, rec.covers); err != nil {
			return errFrom(op+": "+err.Error(), err), nil
		} else if !ok {
			rec = nil
		}
	}
	if rec != nil {
		stale := folderHashBase(rec.InputsSHA256) != folderHashBase(got.InputsSHA256)
		rec.Stale = &stale
		got.Record, got.Stale = rec, stale
	}
	return jsonResult(got)
}

func (d *Document) setFolderAnnotation(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput, brief, abstract string) (tools.Result, error) {
	const op = "set_annotation"
	canonical, err := folderPathOf(in.Path)
	if err != nil {
		return errValidation(op+": "+err.Error(), "Pass the folder's path, e.g. /kb/policies."), nil
	}
	s := d.newAnnotationScope(key, mscope)
	cur, err := s.folderInputsFor(ctx, canonical, in.PromptVersion, nil)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	if len(cur.Covers) == 0 {
		return errValidation(op+": "+canonical+" holds no document to annotate", "Annotate a folder that holds documents."), nil
	}
	if refused := folderCoversRefusal(ctx, op, d.newDocACL(ctx, key), withheldOn(cur.Covers, cur.drawsOn)); refused != nil {
		return *refused, nil
	}
	if in.InputsSHA256 != "" && in.InputsSHA256 != cur.InputsSHA256 {
		return errBusiness(op+": annotation_inputs_changed: the folder's inputs changed since they were read",
			"Read them again with annotation_inputs and write an annotation of the current folder."), nil
	}
	t, err := d.folderTargetOf(ctx, key, canonical)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	prev, err := d.folderRecord(ctx, key, t)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	if prev != nil && prev.Manual && !in.Manual {
		return errBusiness(op+": manual_record: an operator wrote this annotation; it is not overwritten",
			"Leave it, or ask an operator to delete it first."), nil
	}
	var repairs []annotationRepair
	if !in.Manual {
		if repaired, r := repairFolderBrief(canonical, brief, abstract); r != nil {
			brief, repairs = repaired, []annotationRepair{*r}
		}
	}
	language := in.Language
	if language == "" {
		language = cur.Language
	}
	// The stored covers are what the record is withheld on: the covered documents,
	// and the documents its siblings' briefs were written from (folderContext).
	coversJSON, _ := json.Marshal(withheldOn(cur.Covers, cur.drawsOn))
	// The record's home: the folder's own document, else its _annotation
	// document, made now if it is not there yet.
	if t.root == "" {
		if t.root, err = d.createAnnotationDocument(ctx, key, mscope, canonical); err != nil {
			return errFrom(op+": "+err.Error(), err), nil
		}
		t.annDoc = "made"
	}
	if t.folderDoc == "" {
		fields, _ := json.Marshal(map[string]any{"level": annotationLevelPath, "path": canonical, "covers": cur.Covers, "brief": brief})
		if err := d.setAnnotationRootFields(ctx, key, mscope, t.root, fields); err != nil {
			return errFrom(op+": "+err.Error(), err), nil
		}
	}
	manual := 0
	if in.Manual {
		manual = 1
	}
	var model any
	if in.Model != "" {
		model = in.Model
	}
	if err := d.exec(ctx, key, `INSERT INTO chunk_annotations (chunk_id, level, brief, abstract, language, class,
		ontology_version, ontology_content, inputs_sha256, prompt_version, model, manual, written_at, written_by, folder, covers)
		VALUES (?, ?, ?, ?, ?, NULL, NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (chunk_id, level) DO UPDATE SET brief = excluded.brief, abstract = excluded.abstract,
		language = excluded.language, ontology_content = excluded.ontology_content,
		inputs_sha256 = excluded.inputs_sha256, prompt_version = excluded.prompt_version,
		model = excluded.model, manual = excluded.manual, written_at = excluded.written_at, written_by = excluded.written_by,
		folder = excluded.folder, covers = excluded.covers`,
		t.root, annotationLevelPath, brief, abstract, language, d.ontologyContentArg(ctx), cur.InputsSHA256, in.PromptVersion, model, manual,
		time.Now().UnixNano(), annotationWriter(ctx), canonical, string(coversJSON)); err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	rec, err := d.folderRecord(ctx, key, folderTarget{root: t.root})
	if err != nil || rec == nil {
		return errFrom(op+": the record was not read back", err), nil
	}
	d.indexAnnotation(ctx, key, mscope, *rec)
	notStale := false
	rec.Stale = &notStale
	return annotationWriteResult(ctx, *rec, repairs)
}

// withheldOn is covers with the documents of draws not already in it, sorted;
// covers itself when draws adds none, so a record without siblings stores the
// list it always did.
func withheldOn(covers, draws []string) []string {
	seen := make(map[string]bool, len(covers))
	for _, id := range covers {
		seen[id] = true
	}
	out := covers
	for _, id := range draws {
		if !seen[id] {
			if len(out) == len(covers) {
				out = append([]string(nil), covers...)
			}
			seen[id] = true
			out = append(out, id)
		}
	}
	if len(out) != len(covers) {
		sort.Strings(out)
	}
	return out
}

// createAnnotationDocument makes the folder's _annotation document and returns
// its root chunk.
func (d *Document) createAnnotationDocument(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, canonical string) (string, error) {
	_, name, isRoot := splitPath(canonical)
	if isRoot {
		name = "/"
	}
	pctx := context.WithValue(ctx, annotationProvisionKey{}, true)
	res, err := d.createDocument(pctx, key, mscope, docInput{Op: "create_document", Title: name, Type: annotationDocType,
		Path: dirPrefix(canonical) + annotationDocName})
	if err != nil {
		return "", err
	}
	if res.IsError {
		return "", fmt.Errorf("%s", res.Text)
	}
	var out struct {
		Root string `json:"root_chunk_id"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil || out.Root == "" {
		return "", fmt.Errorf("the annotation document was made without a root")
	}
	return out.Root, nil
}

// setAnnotationRootFields writes an _annotation document's root fields, through
// update_chunk as any write of them would go.
func (d *Document) setAnnotationRootFields(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, root string, fields json.RawMessage) error {
	row, ok, err := d.getChunkRow(ctx, key, root)
	if err != nil || !ok {
		return fmt.Errorf("the annotation document's root is gone")
	}
	raw, _ := json.Marshal(map[string]any{"op": "update_chunk", "id": root, "revision": row.Revision, "fields": fields})
	var in docInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return err
	}
	res, err := d.dispatch(context.WithValue(ctx, annotationProvisionKey{}, true), key, mscope, in, raw)
	if err != nil {
		return err
	}
	if res.IsError {
		return fmt.Errorf("%s", res.Text)
	}
	return nil
}

// annotationDocumentWithheld reports whether docID is a folder's annotation
// document whose covered documents the caller may not all read.
func (a *docACL) annotationDocumentWithheld(ctx context.Context, docID string) (bool, error) {
	if a == nil || !a.pathSensitive || docID == "" {
		return false, nil
	}
	res, err := a.d.query(ctx, a.key, `SELECT a.covers FROM documents d
		JOIN chunk_annotations a ON a.chunk_id = d.root_chunk_id AND a.level = ?
		WHERE d.deleted_at IS NULL AND d.id = ? AND d.type = ?`, annotationLevelPath, docID, annotationDocType)
	if err != nil || len(res.Rows) == 0 {
		return false, err
	}
	ok, err := coversReadable(ctx, a, parseCovers(asStr(res.Rows[0][0])))
	return !ok, err
}

func parseCovers(raw string) []string {
	var out []string
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

// PathEntrySummaries implements PathAnnotations: ls with_summary. A document
// gets its own annotation's brief; a folder (and a document with names below
// it, as folder_summary) its path record's brief and abstract, within
// summaryChars; an _annotation entry the brief of the record it carries. A
// folder's record is withheld when the caller may not read everything it covers.
func (d *Document) PathEntrySummaries(ctx context.Context, scope string, entries []PathSummaryEntry, summaryChars int) map[string]PathEntrySummary {
	out := map[string]PathEntrySummary{}
	if d == nil || d.Store == nil || d.SqlMem == nil || scope != "tenant" || len(entries) == 0 {
		return out
	}
	ctx = readsCreateNothing(ctx)
	key, mscope, err := d.resolveScope(ctx, scope)
	if err != nil || d.ensureSchema(ctx, key) != nil {
		return out
	}
	budget := summaryChars
	if budget <= 0 {
		budget = defaultSummaryChars
	}
	budget = min(budget, maxSummaryChars)
	acl := d.newDocACL(ctx, key)
	s := d.newAnnotationScope(key, mscope)
	checks := 0
	mark := func(sm map[string]any, rec annotationRecord) {
		if checks >= maxSummaryStaleChecks {
			return
		}
		checks++
		if stale, err := s.stale(ctx, rec); err == nil && stale {
			sm["stale"] = true
		}
	}
	// Documents: one batch of roots and records.
	var docIDs []string
	for _, e := range entries {
		if e.DocumentID != "" {
			docIDs = append(docIDs, e.DocumentID)
		}
	}
	roots := map[string]string{}
	if len(docIDs) > 0 {
		ph, args := inPlaceholders(docIDs)
		if res, err := d.query(ctx, key, `SELECT id, root_chunk_id FROM documents WHERE documents.deleted_at IS NULL AND id IN (`+ph+`)`, args...); err == nil {
			for _, r := range res.Rows {
				roots[asStr(r[0])] = asStr(r[1])
			}
		}
	}
	var rootIDs []string
	for _, r := range roots {
		rootIDs = append(rootIDs, r)
	}
	recs, _ := d.annotationRecordsFor(ctx, key, rootIDs, annotationLevelDocument, annotationLevelPath)
	folder := func(full string) map[string]any {
		t, err := d.folderTargetOf(ctx, key, full)
		if err != nil {
			return nil
		}
		rec, err := d.folderRecord(ctx, key, t)
		if err != nil || rec == nil {
			return nil
		}
		if ok, err := coversReadable(ctx, acl, rec.covers); err != nil || !ok {
			return nil
		}
		sm := map[string]any{"level": annotationLevelPath, "brief": rec.Brief}
		if n := utf8.RuneCountInString(rec.Abstract); n <= budget {
			sm["abstract"] = rec.Abstract
			budget -= n
		}
		mark(sm, *rec)
		return sm
	}
	for _, e := range entries {
		var got PathEntrySummary
		root := roots[e.DocumentID]
		_, name, _ := splitPath(e.FullPath)
		switch {
		case e.Kind == "directory":
			got.Summary = folder(e.FullPath)
		case root != "" && name == annotationDocName:
			if rec, ok := recs[root][annotationLevelPath]; ok {
				if ok, err := coversReadable(ctx, acl, rec.covers); err == nil && ok {
					got.Summary = map[string]any{"level": annotationLevelPath, "brief": rec.Brief}
				}
			}
		case root != "":
			if rec, ok := recs[root][annotationLevelDocument]; ok {
				got.Summary = map[string]any{"level": annotationLevelDocument, "brief": rec.Brief}
				mark(got.Summary, rec)
			}
			if e.HasChildren {
				got.FolderSummary = folder(e.FullPath)
			}
		}
		if got.Summary != nil || got.FolderSummary != nil {
			out[e.FullPath] = got
		}
	}
	return out
}

// folderCoversRefusal refuses a folder's inputs or write to a caller who may not
// read every document the folder covers.
func folderCoversRefusal(ctx context.Context, op string, acl *docACL, covers []string) *tools.Result {
	ok, err := coversReadable(ctx, acl, covers)
	if err != nil {
		r := errFrom(op+": "+err.Error(), err)
		return &r
	}
	if ok {
		return nil
	}
	r := errPermission(op+": the folder holds documents you may not read, so you may not read or write its annotation", "")
	return &r
}

// folderConcept is the concept of the tenant's schemes a folder is named for: one
// whose name, notation or alternative label is the folder's name, read with
// '-' and '_' as spaces and case ignored. The first in scheme order wins.
func (s *annotationScope) folderConcept(ctx context.Context, folderName string) (name, meaning string) {
	onto := s.ontology(ctx)
	if onto == nil || folderName == "" || folderName == "/" {
		return "", ""
	}
	norm := func(v string) string {
		return strings.ToLower(strings.Join(strings.Fields(strings.NewReplacer("-", " ", "_", " ").Replace(v)), " "))
	}
	want := norm(folderName)
	for _, sch := range onto.Schemes {
		for _, c := range sch.Concepts {
			labels := append([]string{c.Name, c.Notation}, c.Alt...)
			for _, l := range labels {
				if l != "" && norm(l) == want {
					return c.Name, c.Meaning
				}
			}
		}
	}
	return "", ""
}

// folderOfChunk is the folder whose annotation chunkID carries: its path
// record's folder, else — an _annotation document's root with no record yet —
// the folder its <folder>/_annotation name sits in. The name, not the root's
// path field: the field is the document's content, and anyone who may write it
// could point it elsewhere.
func (d *Document) folderOfChunk(ctx context.Context, key sqlmem.ScopeKey, chunkID string) (string, error) {
	recs, err := d.annotationRecordsFor(ctx, key, []string{chunkID}, annotationLevelPath)
	if err != nil {
		return "", err
	}
	if rec, ok := recs[chunkID][annotationLevelPath]; ok && rec.Folder != "" {
		return rec.Folder, nil
	}
	res, err := d.query(ctx, key, `SELECT id FROM documents WHERE documents.deleted_at IS NULL AND root_chunk_id = ? AND type = ?`, chunkID, annotationDocType)
	if err != nil || len(res.Rows) == 0 {
		return "", err
	}
	rows, err := d.Store.DirentListByDocuments(ctx, direntTenant(ctx), key.Scope, direntScopeID(key), []string{asStr(res.Rows[0][0])})
	if err != nil {
		return "", err
	}
	for _, r := range rows {
		if r.Name == annotationDocName {
			if folder := strings.TrimSuffix(r.ParentPath, "/"); folder != "" {
				return folder, nil
			}
			return "/", nil
		}
	}
	return "", nil
}
