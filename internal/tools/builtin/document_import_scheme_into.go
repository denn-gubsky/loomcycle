package builtin

// document_import_scheme_into.go — Document op=import_scheme with into: a published
// classification imported into a scheme already in force whose concepts are kept in a
// scheme document (RFC GM P1.5 follow-up to owner ruling 10). A new edition of an adopted
// taxonomy, or an empty scheme document being filled.
//
// WHAT IS FILED. Only what the scheme does not hold yet, reconciled by tag
// (<scheme>/<path>), the key the reader and every placement use:
//   - a concept whose tag is in force is not filed: unchanged, or changed when its label
//     or notation differs (only reported; a change goes through propose_entity
//     change=edit and its plan);
//   - one whose tag is retired, or already proposed or rejected in the scheme document,
//     is not filed either, nor is anything under a retired or rejected one;
//   - each new concept is a marked concept proposal (the shape PR4 files) in the scheme
//     document: under its parent when the parent is in force or already proposed, under
//     the new parent filed before it, and a new top concept under ONE import proposal
//     filed under the document's root. Nothing is in force until an operator accepts.
//
// THE IMPORT PROPOSAL is a proposed chunk under the root carrying a scheme_import mark.
// The reader reads it as an inert chunk, so the concepts under it read at the scheme's
// top level, each listed as a proposal and acceptable on its own. Accepting the import
// proposal accepts every concept the import filed at once (document_import_scheme_accept.go).
//
// LIMITS. The result must fit the scheme document's ceiling (schemeDocMaxConcepts): an
// import past it is refused before anything is written. One call files at most
// schemeImportBatchMax concepts, parents before children, so a large import is a few
// calls with the same input: what an earlier call filed is reported already_proposed,
// which makes a repeat a continuation and never a duplicate. That keeps each call well
// inside the MCP thin client's timeout without a job to track. Nothing is ever deleted.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const (
	// schemeImportField marks the import proposal: the proposed chunk accepting which
	// accepts the whole import.
	schemeImportField = "scheme_import"
	// schemeImportBatchMax is the most concepts one import_scheme into call files. At
	// about 10 ms a concept on the postgres tier it stays near 20 s, inside the thin
	// client's 60 s.
	schemeImportBatchMax = 2000
	// schemeImportChangedList bounds the changed concepts an answer lists by name.
	schemeImportChangedList = 100
)

// schemeImportMark is the import proposal's data: the scheme entry it imports into.
type schemeImportMark struct {
	Scheme string `json:"scheme"`
}

// schemeImportsDDL records each import proposal import_scheme filed. The mark alone
// proves nothing: an agent may write any fields into a document that is not yet a
// scheme document, and an operator may later point @document at it. A chunk is an
// import proposal only when this table, which no tool input writes (the SQL facet
// refuses the Document tables), names it for the same scheme entry.
const schemeImportsDDL = `CREATE TABLE IF NOT EXISTS scheme_imports (
		chunk_id TEXT PRIMARY KEY, scheme TEXT NOT NULL, document_id TEXT NOT NULL,
		created_at BIGINT NOT NULL)`

// recordedImports are the import proposals import_scheme filed in scheme document
// docID, each with the scheme entry it imports into.
func (d *Document) recordedImports(ctx context.Context, key sqlmem.ScopeKey, docID string) (map[string]string, error) {
	res, err := d.query(ctx, key, `SELECT chunk_id, scheme FROM scheme_imports WHERE document_id = ?`, docID)
	if err != nil {
		return nil, err
	}
	if res.Truncated {
		return nil, fmt.Errorf("the import record of document %s is larger than one read returns", docID)
	}
	out := make(map[string]string, len(res.Rows))
	for _, r := range res.Rows {
		if len(r) >= 2 {
			out[asStr(r[0])] = asStr(r[1])
		}
	}
	return out, nil
}

// isRecordedImport reports whether import_scheme filed chunkID as an import proposal
// into the scheme entry scheme.
func (d *Document) isRecordedImport(ctx context.Context, key sqlmem.ScopeKey, chunkID, scheme string) (bool, error) {
	res, err := d.query(ctx, key, `SELECT scheme FROM scheme_imports WHERE chunk_id = ?`, chunkID)
	if err != nil {
		return false, err
	}
	return len(res.Rows) == 1 && len(res.Rows[0]) > 0 && asStr(res.Rows[0][0]) == scheme, nil
}

func (d *Document) schemeImportCeilingOr() int {
	if d.schemeImportCeiling > 0 {
		return d.schemeImportCeiling
	}
	return schemeDocMaxConcepts
}

func (d *Document) schemeImportBatchOr() int {
	if d.schemeImportBatch > 0 {
		return d.schemeImportBatch
	}
	return schemeImportBatchMax
}

// importItem is one new concept to file. Its parent is an existing chunk (parentID),
// a new concept filed before it (parentItem >= 0), or neither: the import proposal.
type importItem struct {
	c          memrank.ProposedConcept // without children
	parentID   string
	parentItem int
}

// importChange is a concept in force whose label or notation the source gives
// differently.
type importChange struct {
	Tag            string `json:"tag"`
	ChunkID        string `json:"chunk_id"`
	Name           string `json:"name"`
	SourceName     string `json:"source_name,omitempty"`
	Notation       string `json:"notation,omitempty"`
	SourceNotation string `json:"source_notation,omitempty"`
}

// schemeImportPlan is what an import would file and what it found already there.
type schemeImportPlan struct {
	rows      int    // the scheme document's chunk rows now, its root included
	root      string // the scheme document's root
	container string // the open import proposal of this scheme, "" when none
	items     []importItem
	changed   []importChange

	// What the import found already there, by concept of the source.
	unchanged, alreadyProposed, rejected, retired, skipped int
}

// importSchemeInto is import_scheme with into. The input checks the caller shares
// with a whole-scheme import (exactly one input, its size, the body) have passed.
func (d *Document) importSchemeInto(ctx context.Context, in docInput, outline bool) (tools.Result, error) {
	if in.Header != nil || strings.TrimSpace(in.Name) != "" || strings.TrimSpace(in.Body) != "" {
		return errValidation("import_scheme: header, name and body describe a NEW scheme; with into, the scheme "+
			"keeps its own", "Omit them. To change the scheme's @version or meaning, edit its entry in the ontology."), nil
	}
	key, mscope, err := d.ontologyTenantKey(ctx)
	if err != nil {
		return errBusiness("import_scheme: "+err.Error(), "This deployment has no SQL Memory; ask an operator to enable it."), nil
	}
	// One import or accept at a time per tenant ontology, the read included: an accept
	// running beside a filing would take a concept filed half-way through as part of
	// the import, and two filings would each add an import proposal.
	unlock, err := d.editions.lock(ctx, key, "ontology_accept", memrank.OntologyPath)
	if err != nil {
		return errFrom("import_scheme: "+err.Error(), err), nil
	}
	defer unlock()
	read, err := d.ontologyForKey(ctx, key, mscope, memrank.OntologyPath, nil)
	if err != nil {
		return errFrom("import_scheme: "+err.Error(), err), nil
	}
	if read.DocumentID == "" {
		return errBusiness("import_scheme: this tenant has no ontology document yet", ""), nil
	}
	s, refused := importTarget(read, in.Into)
	if refused != nil {
		return *refused, nil
	}
	ceiling := d.schemeImportCeilingOr()
	var p memrank.SchemeProposal
	var warnings []string
	if outline {
		p, err = memrank.ParseSchemeOutline(in.Markdown)
	} else {
		lang := strings.TrimSpace(in.Language)
		if lang == "" {
			lang = d.ontologyLanguage(ctx, key, mscope, read)
		}
		p, warnings, err = memrank.ParseSKOSWithin([]byte(in.SKOSXML), lang, strings.TrimSpace(in.Scheme), ceiling)
	}
	if err == nil {
		if p.Name != "" && memrank.MirrorSegment(p.Name) != memrank.MirrorSegment(s.Name) {
			warnings = append(warnings, "the source names its scheme "+strconv.Quote(p.Name)+"; its concepts are imported into "+s.Name)
		}
		p.Name, p.Meaning, p.Header = s.Name, "", memrank.SchemeHeader{}
		var more []string
		more, err = p.CheckWithin(ceiling)
		warnings = append(warnings, more...)
	}
	if err != nil {
		next := "Fix the input and import it again."
		if errors.Is(err, memrank.ErrSchemeTooLarge) {
			next = "A scheme document holds at most " + strconv.Itoa(ceiling) + " concepts; import part of the scheme."
		}
		return errValidation("import_scheme: "+err.Error(), next), nil
	}
	plan, err := d.planSchemeImport(ctx, key, mscope, s, p.Concepts)
	if err != nil {
		return errFrom("import_scheme: "+err.Error(), err), nil
	}
	added := len(plan.items)
	if added > 0 && plan.container == "" {
		added++
	}
	if plan.rows+added > ceiling+1 { // +1: the root is a row, not a concept
		return errBusiness(fmt.Sprintf("import_scheme: the scheme document holds %d concepts and the import would file %d "+
			"more, past the limit of %d; nothing was filed", plan.rows-1, added, ceiling),
			"Import part of the scheme, or keep the rest in another scheme."), nil
	}
	batch := plan.items
	if n := d.schemeImportBatchOr(); len(batch) > n {
		batch = batch[:n]
	}
	file := func() (tools.Result, error) {
		return d.fileSchemeImport(ctx, key, mscope, s, p.Concepts, plan, batch, warnings)
	}
	if len(batch) == 0 || tools.IsOperatorPlane(ctx) {
		// The open-proposal caps bound what a run files (owner ruling R15). An operator's
		// import is the operator's own review queue, and a scheme document is built to
		// hold more than the tenant cap.
		return file()
	}
	n := len(batch)
	if plan.container == "" {
		n++
	}
	return d.fileProposals(ctx, key, "import_scheme", n, file)
}

// importTarget is the scheme in force named by into, or the refusal saying why it
// cannot be imported into.
func importTarget(read OntologyRead, into string) (memrank.OntologyScheme, *tools.Result) {
	seg := memrank.MirrorSegment(memrank.TrimOntologyName(into))
	if seg == "" {
		return memrank.OntologyScheme{}, refusal(errValidation("import_scheme: into is empty", "Pass the scheme's name."))
	}
	for _, s := range read.Schemes {
		if memrank.MirrorSegment(s.Name) != seg {
			continue
		}
		if s.EntryStatus != "" {
			return s, refusal(errBusiness("import_scheme: the scheme "+s.Name+" is retired; nothing new is filed under it",
				"Unretire it first, or import into another scheme."))
		}
		if s.Document == "" {
			return s, refusal(errBusiness("import_scheme: the scheme "+s.Name+" keeps its concepts inline, not in a scheme "+
				"document, so it cannot be imported into",
				"Create a scheme document first: a tenant document holding the concepts, named by @document <its id> "+
					"on the scheme's entry. Or propose the new concepts one by one with propose_entity."))
		}
		return s, nil
	}
	for _, s := range read.SchemesOutOfForce {
		if memrank.MirrorSegment(s.Name) == seg {
			return s, refusal(errBusiness("import_scheme: the scheme "+s.Name+" is out of force: "+strings.Join(s.Issues, "; "),
				"Fix its @document reference first (describe_ontology lists it under schemes_out_of_force)."))
		}
	}
	for _, pr := range read.Proposals {
		if pr.Section == memrank.SectionSchemes && pr.Parent == "" && memrank.MirrorSegment(pr.Name) == seg {
			return memrank.OntologyScheme{}, refusal(errBusiness("import_scheme: "+pr.Name+" is a "+pr.Status+
				" scheme, not one in force", "An operator accepts it first."))
		}
	}
	return memrank.OntologyScheme{}, refusal(errNotFound("import_scheme: no scheme named "+strconv.Quote(into)+
		" is in force in the tenant ontology", "describe_ontology lists the schemes; without into, import_scheme proposes a new one."))
}

// planSchemeImport reconciles the source's concepts with scheme s as its scheme
// document holds it now. Reads only.
func (d *Document) planSchemeImport(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope,
	s memrank.OntologyScheme, concepts []memrank.ProposedConcept) (schemeImportPlan, error) {
	var plan schemeImportPlan
	rows, over, err := d.pagedChunkRows(ctx, key, s.Document, schemeDocPageRows, schemeDocMaxConcepts+1)
	if err != nil {
		return plan, err
	}
	if over {
		return plan, fmt.Errorf("the scheme document holds more than %d concepts", schemeDocMaxConcepts)
	}
	plan.rows = len(rows)
	byID := make(map[string]ontologyChunk, len(rows))
	kids := map[string][]ontologyChunk{}
	for _, c := range rows {
		byID[c.id] = c
		kids[c.parentID] = append(kids[c.parentID], c)
		if c.parentID == "" {
			plan.root = c.id
		}
	}
	if plan.root == "" {
		return plan, fmt.Errorf("the scheme document has no root chunk")
	}
	roots := kids[plan.root]
	sort.SliceStable(roots, func(i, j int) bool { return roots[i].position < roots[j].position })
	// An import proposal is a chunk under the root that import_scheme recorded AND that
	// carries the mark; a marked chunk with no record is an ordinary one.
	recorded, err := d.recordedImports(ctx, key, s.Document)
	if err != nil {
		return plan, err
	}
	containers := map[string]bool{}
	for _, c := range roots {
		if _, ok := recorded[c.id]; !ok || !memrank.IsInertEntityStatus(c.status) {
			continue
		}
		b, err := d.readBody(ctx, mscope, key, c.id)
		if err != nil {
			return plan, err
		}
		var m schemeImportMark
		if proposalMark(b.Fields, schemeImportField, &m) && m.Scheme == recorded[c.id] {
			containers[c.id] = true
			if plan.container == "" && m.Scheme == s.ChunkID && strings.EqualFold(c.status, memrank.OntologyStatusProposed) {
				plan.container = c.id
			}
		}
	}

	// The concepts in force (and retired) by the tag the reader gave them; every other
	// chunk by the tag its own ancestry gives it. An import proposal adds no level.
	inForce := map[string]memrank.OntologyConcept{}
	read := map[string]bool{}
	for _, c := range s.Concepts {
		inForce[c.Tag], read[c.ChunkID] = c, true
	}
	paths := map[string][]string{}
	var pathOf func(id string, depth int) []string
	pathOf = func(id string, depth int) []string {
		if p, ok := paths[id]; ok || depth > len(byID) {
			return p
		}
		c := byID[id]
		var p []string
		if c.parentID != "" && !containers[id] {
			p = pathOf(c.parentID, depth+1)
			if n := memrank.TrimOntologyName(c.title); n != "" {
				p = append(append([]string{}, p...), n)
			}
		}
		paths[id] = p
		return p
	}
	other := map[string]ontologyChunk{}
	for _, c := range rows {
		if c.id == plan.root || containers[c.id] || read[c.id] || !memrank.IsInertEntityStatus(c.status) ||
			memrank.TrimOntologyName(c.title) == "" {
			continue
		}
		if p := pathOf(c.id, 0); len(p) > 0 {
			if _, dup := other[memrank.MirrorTag(s.Name, p)]; !dup {
				other[memrank.MirrorTag(s.Name, p)] = c
			}
		}
	}

	var walk func(cs []memrank.ProposedConcept, path []string, parentID string, parentItem int)
	walk = func(cs []memrank.ProposedConcept, path []string, parentID string, parentItem int) {
		for _, c := range cs {
			full := append(append([]string{}, path...), c.Name)
			tag := memrank.MirrorTag(s.Name, full)
			if ex, ok := inForce[tag]; ok {
				if ex.EntryStatus != "" {
					plan.retired++
					plan.skipped += len(memrank.OutlineOf(c.Children))
					continue
				}
				if ex.Name != c.Name || ex.Notation != c.Notation {
					plan.changed = append(plan.changed, importChange{Tag: tag, ChunkID: ex.ChunkID, Name: ex.Name,
						SourceName: c.Name, Notation: ex.Notation, SourceNotation: c.Notation})
				} else {
					plan.unchanged++
				}
				walk(c.Children, full, ex.ChunkID, -1)
				continue
			}
			if r, ok := other[tag]; ok {
				if !strings.EqualFold(strings.TrimSpace(r.status), memrank.OntologyStatusProposed) {
					plan.rejected++
					plan.skipped += len(memrank.OutlineOf(c.Children))
					continue
				}
				plan.alreadyProposed++
				walk(c.Children, full, r.id, -1)
				continue
			}
			kids := c.Children
			c.Children = nil
			plan.items = append(plan.items, importItem{c: c, parentID: parentID, parentItem: parentItem})
			walk(kids, full, "", len(plan.items)-1)
		}
	}
	walk(concepts, nil, "", -1)
	return plan, nil
}

// fileSchemeImport files batch, the first of plan's new concepts, and answers what the
// import found. A fault part-way keeps what was filed: the same call again goes on.
func (d *Document) fileSchemeImport(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope,
	s memrank.OntologyScheme, concepts []memrank.ProposedConcept, plan schemeImportPlan, batch []importItem, warnings []string) (tools.Result, error) {
	total := len(memrank.OutlineOf(concepts))
	container := plan.container
	ids := make([]string, 0, len(batch))
	if len(batch) > 0 && container == "" {
		mark, _ := json.Marshal(map[string]any{schemeImportField: schemeImportMark{Scheme: s.ChunkID}})
		id, err := d.createProposalChunk(ctx, key, mscope, s.Document, plan.root, "Import into "+s.Name,
			fmt.Sprintf("An import of %d concepts into %s. Accepting this proposal accepts every concept it filed, at once; "+
				"each can also be accepted or rejected on its own.", total, s.Name), mark)
		if err != nil {
			return errFrom("import_scheme: "+err.Error(), err), nil
		}
		if err := d.exec(ctx, key, `INSERT INTO scheme_imports (chunk_id, scheme, document_id, created_at) VALUES (?, ?, ?, ?)`,
			id, s.ChunkID, s.Document, time.Now().UnixNano()); err != nil {
			// Unrecorded, the chunk is no import proposal: take it back rather than leave a
			// stray proposal for review.
			_, _ = d.cascadeDeleteChunks(ctx, key, mscope, []string{id})
			return errFrom("import_scheme: record the import: "+err.Error(), err), nil
		}
		container = id
	}
	for _, it := range batch {
		parent := it.parentID
		switch {
		case it.parentItem >= 0:
			parent = ids[it.parentItem]
		case parent == "":
			parent = container
		}
		mark, _ := json.Marshal(map[string]any{conceptProposalField: conceptProposalMark{
			Notation: it.c.Notation, Alt: it.c.Alt, ExactMatch: it.c.ExactMatch, Import: container}})
		id, err := d.createProposalChunk(ctx, key, mscope, s.Document, parent, it.c.Name, it.c.Meaning, mark)
		if err != nil {
			return errFrom(fmt.Sprintf("import_scheme: filed %d of %d concepts, then: %v; import again with the same "+
				"input to go on", len(ids), len(batch), err), err), nil
		}
		ids = append(ids, id)
	}
	remaining := len(plan.items) - len(batch)
	changed := append([]importChange{}, plan.changed...) // [] rather than null when none
	if len(changed) > schemeImportChangedList {
		changed = changed[:schemeImportChangedList]
	}
	out := map[string]any{
		"into": s.Name, "document_id": s.Document, "concepts": total,
		"filed": len(batch), "unchanged": plan.unchanged, "changed": changed, "changed_count": len(plan.changed),
		"already_proposed": plan.alreadyProposed, "rejected": plan.rejected, "retired": plan.retired,
		"skipped": plan.skipped, "complete": remaining == 0, "remaining": remaining,
	}
	if container != "" {
		out["import_chunk_id"] = container
	}
	switch {
	case remaining > 0:
		out["note"] = fmt.Sprintf("Filed %d concepts as proposals; %d remain. Call import_scheme again with the same input "+
			"to file the next part: what is filed already is reported already_proposed, not filed twice.", len(batch), remaining)
	case len(batch) == 0 && plan.alreadyProposed == 0:
		out["note"] = "Nothing new to file: every concept of the source is in the scheme already, or under one retired or rejected."
	default:
		out["note"] = "Filed as proposals in the scheme document, not in force. An operator accepts the whole import at once " +
			"by accepting the proposal import_chunk_id, or each concept on its own; nothing changes for any run until then. " +
			"A changed concept is only listed: propose its change with propose_entity change=edit."
	}
	if len(warnings) > 0 {
		out["warnings"] = warnings
	}
	return jsonResult(out)
}
