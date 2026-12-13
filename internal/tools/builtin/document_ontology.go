package builtin

// document_ontology.go — reading the ontology document as a TREE (RFC BZ phase 1).
//
// ONE CHUNK IS ONE ENTITY. Its title names the entity, backticked bullets in its body
// declare fields, everything else in the body is documentation, and its CHILD CHUNKS
// are its subclasses. The document's root chunk is not an entity; its children are the
// root entities.
//
// WHY THIS REPLACES READING THE EXPORTED MARKDOWN, which is not a preference but a
// requirement. export_md renders chunk depth as `strings.Repeat("#", level)`, so after
// flattening these two lines are the same bytes:
//
//	### incident      ← was a child chunk's title (a subclass)
//	### incident      ← was a line inside a body (a comment)
//
// The distinction the rule rests on is destroyed by the export. Reading chunks makes it
// free: parent_id IS the hierarchy.
//
// It also fixes a silent data-loss bug. The markdown parser matched only "## ", so a
// nested "### incident" was recognised as neither a term nor a title and was dropped —
// no error, no warning, nothing in the Settings panel. An operator who organised their
// ontology into a tree, which is the natural move in a document UI, had a document that
// read correctly and an ontology that did not match it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// ontologyChunk is one row of the tree walk.
type ontologyChunk struct {
	id       string
	parentID string
	title    string
	position int
	status   string
}

// OntologyTermsFromTree reads the ontology document at the given path and returns its
// entities with parentage resolved.
//
// Returns (nil, nil) when the document does not exist — provisioning is the caller's
// concern, and an absent document is "no tenant layer", not an error.
//
// DEPTH-FIRST IN POSITION ORDER, so the returned slice reads like the document: a
// parent immediately followed by its subclasses. EffectiveOntology sorts by name for
// rendering, but a caller showing the tree (the Settings panel) wants document order.
func (d *Document) OntologyTermsFromTree(ctx context.Context, scope, path string) (OntologyRead, error) {
	if d.Store == nil || d.SqlMem == nil {
		return OntologyRead{}, fmt.Errorf("ontology: requires SQL Memory (it is off on this server; a Postgres store needs LOOMCYCLE_SQLMEM_PG_DSN)")
	}
	key, mscope, err := d.resolveScope(ctx, scope)
	if err != nil {
		return OntologyRead{}, err
	}
	return d.ontologyForKey(ctx, key, mscope, path, nil)
}

// OntologyRead is one read of the ontology document.
//
// A struct rather than a growing return list: the read already reports terms and the
// confirm gate, and DepthCapped is the third thing a caller has to know. Each addition
// as a positional return is one more call site that can silently pass the wrong slot.
type OntologyRead struct {
	Terms     []memrank.OntologyTerm
	Confirmed bool
	// Proposals are the entities present but NOT in force — a curator's suggestions and
	// the operator's rejections. Returned alongside the terms rather than through a
	// second read, so the panel cannot show a proposal list that disagrees with the
	// type list it sits next to.
	Proposals []memrank.OntologyProposal
	// DocumentID and RootChunkID let a caller act on what it just read (accept a
	// proposal, adopt a type as a new root) without resolving the path again.
	DocumentID  string
	RootChunkID string
	// Sections lists the section kinds the document declares, in document order (RFC FO).
	// Empty for a section-less document, which reads exactly as it did before sections.
	Sections []string
	// Grammars are the `grammar:<name>` chunks of the classes section — data the anchor
	// resolver and the linking agent read. Only recognised in a sectioned document, so a
	// flat document's chunk titled like one keeps its old reading as a class.
	Grammars []memrank.OntologyGrammar
	// Relations are the entries of the Relations section, in document order, each with
	// its parent kind resolved (RFC FO P1b). Empty without such a section. The section
	// being present at all is recorded in Sections.
	Relations []memrank.OntologyRelation
	// Schemes are the Schemes section's concept schemes (RFC FO P1c), each with its
	// concepts in document order.
	Schemes []memrank.OntologyScheme
	// SchemesOutOfForce are the scheme entries whose concepts are in a scheme document
	// (@document, RFC GM P1.5) the read could not follow: the document does not exist,
	// may not be followed, is too large, or could not be read. Each carries the reason
	// in its Issues and has no concepts. Not in Schemes, so nothing is placed under it.
	SchemesOutOfForce []memrank.OntologyScheme
	// Instances are the Instances section's entries in document order (RFC FO P1c-2).
	Instances []memrank.OntologyInstance
	// Measures are the Measures section's entries in document order (RFC GM P8.1), each
	// checked against the classes, relations and schemes the document would put in
	// force; one with any issue is out of force (InForce false) on its own.
	Measures []memrank.OntologyMeasure
	// Lenses are the Lenses section's entries in document order (RFC HU P4), each
	// checked against the schemes; one with any issue is out of force on its own.
	Lenses []memrank.OntologyLens
	// Questions are the Questions section's competency questions in document order (RFC
	// GQ P7.2). Not entries: no prompt render, content version or plan reads them, and
	// each one's issues stay on it.
	Questions []memrank.OntologyQuestion
	// QuestionIssues are the Questions section's own advisories (a proposal under it, a
	// chunk too deep, the cap). Never in Issues, which agents are shown.
	QuestionIssues []string
	// questionChunks is every chunk at or under the Questions section header: what a
	// Document read off the operator plane leaves out (owner ruling Q1).
	questionChunks map[string]bool
	// SectionChunks maps each declared section kind to its chunk, so a proposal can be
	// filed into the right section.
	SectionChunks map[string]string
	// partial is set when any chunk body could not be read during the walk. Such a read
	// is still usable — it is what the walk always returned on a fault — but it must
	// never be CACHED, or one transient fault would strip classes and relations of their
	// declarations until the next edit.
	partial bool
	// Issues are document-level advisories: a duplicate section, an unknown section kind.
	// Per-class advisories live on each term's Issues.
	Issues []string
	// Review is the Review section's policy (RFC FS P2), nil without such a section.
	// Issues in it leave the whole policy unapplied.
	Review *memrank.ReviewPolicy
	// RootRevision is the ontology root chunk's revision — the ontology_version stamped
	// on facts and statements written under this vocabulary (RFC FO §3.6).
	RootRevision int
	// ContentVersion names what the ontology in force declares (RFC GQ P3,
	// document_ontology_content.go): it changes with an in-force entry and with nothing
	// else. Computed here, once per read, so the cached read carries it and no write
	// pays for it. "" without a document, and for a partial read, whose missing bodies
	// would give a value no complete read has.
	ContentVersion string
	// DepthCapped is true when the document nests deeper than OntologyMaxDepth, so
	// some types were flattened onto the cap rather than kept at their written depth.
	//
	// REPORTED because the flattening was otherwise invisible: an operator whose
	// level-5 type quietly became a level-4 sibling had no way to know their document
	// and their ontology disagreed — the exact failure this file was written to end.
	DepthCapped bool
	// classChunks maps each in-force class (lower-cased name) to the chunk the class walk
	// read it from — the first one in document order. A lookup by title alone can land on
	// a concept, a relation or an instance of the same name.
	classChunks map[string]string
}

// sectionOutOfForce marks a root child whose first directive is `@section` with a kind
// this build does not know. Its heading and every entry under it are out of force: a
// section a later build adds (questions, measures) must not be read as classes by an
// older replica, a restore into an older build or a syncing peer. Not a valid kind, so
// it can never collide with a declared one.
const sectionOutOfForce = "\x00out-of-force"

// ontologyForKey is the reader proper: terms plus the document's confirmed status.
//
// Split out from OntologyTermsFromTree so the retrieval-side expansion can reuse it
// with a tenant key it built itself. One reader, two callers — the alternative was a
// second tree walk, and two walks of the same tree eventually disagree about it.
//
// ov, when not nil, changes the chunks in memory before they are parsed (a plan's
// changes, document_ontology_plan.go); nil reads the document as stored.
func (d *Document) ontologyForKey(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, path string, ov *ontologyOverlay) (OntologyRead, error) {
	read, _, err := d.ontologyTreeForKey(ctx, key, mscope, path, ov)
	return read, err
}

// ontologyTreeForKey is ontologyForKey that also returns each read chunk's parent chunk
// (nil without a document), which a release diff needs to place an entry.
func (d *Document) ontologyTreeForKey(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, path string, ov *ontologyOverlay) (OntologyRead, map[string]string, error) {
	// DELIBERATELY NO ensureSchema. Reading must not provision.
	//
	// This is called from a query path, so ensuring here would mean an agent running
	// `query_chunks type=x` CREATES its tenant's SQL-Memory schema — and on the
	// Postgres tier a per-scope LOGIN role — for a tenant that has no tenant documents
	// at all. A read that builds infrastructure can also FAIL to build it (the role
	// needs CREATEROLE), turning a working query into an error over a taxonomy the
	// tenant never had.
	//
	// Callers that legitimately provision (the server's ontology endpoints) do it
	// themselves before they get here. With no schema the lookup below simply errors
	// and the caller reads it as "no tenant layer", which is the truth.
	var docID string
	var err error
	if key.Scope == "tenant" && path == memrank.OntologyPath {
		// The tenant ontology is the RECORDED document, wherever it is named now
		// (document_ontology_identity.go); a document that merely sits at the name is
		// not it.
		if docID, err = d.resolveOntologyID(ctx, key); err == nil && docID == "" {
			err = errNoOntology
		}
	} else {
		docID, err = d.docIDFromInput(ctx, key, docInput{Path: path})
	}
	if err != nil {
		return OntologyRead{}, nil, nil // no such document — no tenant layer
	}
	var rootID, status string
	if res, qerr := d.query(ctx, key,
		`SELECT root_chunk_id, coalesce(status, '') FROM documents WHERE documents.deleted_at IS NULL AND id = ? LIMIT 1`, docID); qerr != nil {
		return OntologyRead{}, nil, qerr
	} else if len(res.Rows) == 0 || len(res.Rows[0]) < 2 {
		return OntologyRead{}, nil, nil
	} else {
		rootID, status = asStr(res.Rows[0][0]), asStr(res.Rows[0][1])
	}
	confirmed := strings.EqualFold(strings.TrimSpace(status), memrank.OntologyConfirmedStatus)

	res, err := d.query(ctx, key,
		`SELECT id, coalesce(parent_id, ''), coalesce(title, ''), position, coalesce(status, ''), revision
		   FROM chunks WHERE chunks.deleted_at IS NULL AND document_id = ? ORDER BY position`, docID)
	if err != nil {
		return OntologyRead{Confirmed: confirmed}, nil, err
	}
	src := ontologySource{docID: docID, rootID: rootID, confirmed: confirmed,
		body: func(id string) (chunkBody, error) { return d.readBody(ctx, mscope, key, id) }}
	if key.Scope == "tenant" && path == memrank.OntologyPath {
		// Only the tenant ontology follows a scheme document: only its documents are
		// guarded as the ontology (ontologyDocSet), and a read must not show concepts
		// from a document anyone may rewrite.
		src.schemeDoc = func(id string) (schemeDocRead, error) { return d.readSchemeDoc(ctx, key, docID, id) }
	}
	for _, row := range res.Rows {
		if len(row) < 6 {
			continue
		}
		c := ontologyChunk{
			id: asStr(row[0]), parentID: asStr(row[1]),
			title: asStr(row[2]), position: asInt(row[3]), status: asStr(row[4]),
		}
		if c.id == rootID {
			src.rootRevision = asInt(row[5])
		}
		src.rows = append(src.rows, c)
	}
	read, treeParent := parseOntology(src, ov)
	if res.Truncated {
		// The rows stop at the SQL row cap. Parsed as they are they would read as a
		// smaller ontology, cached and versioned as if complete; marked partial they
		// are what could be read, kept out of the cache and given no version.
		read.partial, read.ContentVersion = true, ""
		read.Issues = append(read.Issues, "the ontology document holds more chunks than one read returns; "+
			"only part of it was read, and entries past the cut are missing from this read")
	}
	return read, treeParent, nil
}

// ontologySource is the ontology document's chunks as the reader parses them: the
// stored document (ontologyForKey) or a release's copy of it (RFC GQ P3.4,
// document_ontology_release_diff.go). One parser for both, so a release reads exactly
// as the document it copied did.
type ontologySource struct {
	docID, rootID string
	confirmed     bool
	rootRevision  int
	rows          []ontologyChunk
	// body reads one chunk's body and fields; an error marks the read partial.
	body func(id string) (chunkBody, error)
	// schemeDoc reads a scheme document a scheme entry names with @document (RFC GM
	// P1.5). nil when this source cannot follow one (a release, until releases copy
	// scheme documents: RFC GM P1.5 PR5 fills it from the release's entries): such a
	// scheme is out of force.
	schemeDoc func(docID string) (schemeDocRead, error)
}

// parseOntology is the reader proper over a source's chunks, with ov applied in memory.
// It also returns each read chunk's parent chunk, as the content version counts it.
func parseOntology(src ontologySource, ov *ontologyOverlay) (OntologyRead, map[string]string) {
	docID, rootID, confirmed, rootRevision := src.docID, src.rootID, src.confirmed, src.rootRevision
	kids := map[string][]ontologyChunk{}
	for _, c := range src.rows {
		if !ov.rewrite(&c) {
			continue // a planned delete or retire: read as if gone
		}
		kids[c.parentID] = append(kids[c.parentID], c)
	}
	for k := range kids {
		sort.SliceStable(kids[k], func(i, j int) bool {
			return kids[k][i].position < kids[k][j].position
		})
	}

	// Bodies are read once and shared: the section pre-pass and the class walk both need
	// a root child's body, and each read is a Memory round-trip.
	bodies := map[string]chunkBody{}
	partial := false
	chunkOf := func(id string) chunkBody {
		if b, ok := bodies[id]; ok {
			return b
		}
		if b, ok := ov.body(id); ok {
			bodies[id] = b
			return b
		}
		got, err := src.body(id)
		if err != nil {
			partial = true
		}
		bodies[id] = got
		return got
	}
	bodyOf := func(id string) string { return chunkOf(id).Body }
	// entityName resolves an entry's name: the chunk's title, or — when the title is
	// empty — the first heading in its body. The title is authoritative because import_md
	// lifts a heading into it; the body fallback covers a chunk written through
	// update_chunk with a heading and no title, which would otherwise be nameless and
	// dropped. Read through bodyOf, so an untitled chunk's failed read marks the read
	// partial too.
	entityName := func(c ontologyChunk) string {
		if n := memrank.TrimOntologyName(c.title); n != "" {
			return n
		}
		return memrank.FirstHeadingName(bodyOf(c.id))
	}

	// SECTION PRE-PASS (RFC FO §3.1). A root child whose first directive is
	// `@section <kind>` is a section; anything else is a class, as before sections
	// existed. A kind this build does not know (one a later build adds) is reported and
	// its whole subtree is out of force, never read as classes. At most one section of
	// each kind: a second is reported and read as a class, as before sections.
	sectionOf := map[string]string{}     // chunk id → kind, for the sections that count
	sectionChunks := map[string]string{} // kind → chunk id
	var sections, issues []string
	seenKind := map[string]bool{}
	for _, c := range kids[rootID] {
		// A proposal or a rejection is never a section, whatever its body declares.
		// A proposal is the one write the ontology guard lets a non-operator make
		// here, so read as a section it would let that caller author the review
		// policy (or any section) just by filing one (RFC FY Part B).
		if memrank.IsInertEntityStatus(c.status) {
			continue
		}
		body := bodyOf(c.id)
		if iss := memrank.SectionIssue(body); iss != "" {
			issues = append(issues, strconv.Quote(memrank.TrimOntologyName(c.title))+": "+iss)
			sectionOf[c.id] = sectionOutOfForce
		}
		kind := memrank.SectionKind(body)
		if kind == "" {
			continue
		}
		if seenKind[kind] {
			issues = append(issues, "a second @section "+kind+" ("+strconv.Quote(memrank.TrimOntologyName(c.title))+
				") is ignored — the first one wins — and read as a class")
			continue
		}
		seenKind[kind] = true
		sectionOf[c.id] = kind
		sectionChunks[kind] = c.id
		sections = append(sections, kind)
	}
	sectioned := len(sections) > 0

	var out []memrank.OntologyTerm
	var proposals []memrank.OntologyProposal
	var grammars []memrank.OntologyGrammar
	classChunks := map[string]string{}
	depthCapped := false
	// The walk starts at the ROOT CHUNK'S CHILDREN: the root is the document's title
	// ("Tenant Ontology"), not an entity. Including it would invent a type nobody
	// declared and make every real entity its subclass.
	//
	// docClass is true inside the classes section beneath a class named Document: those
	// are document classes, which govern documents.type and never reach the prompt.
	var walk func(chunks []ontologyChunk, parentChunkID, parentName string, depth int, docClass bool)
	walk = func(chunks []ontologyChunk, parentChunkID, parentName string, depth int, docClass bool) {
		for _, c := range chunks {
			// A grammar is data under a class, not a subclass of it.
			if sectioned {
				if gname := memrank.GrammarName(c.title); gname != "" {
					g := memrank.ParseGrammarBody(gname, parentName, bodyOf(c.id))
					g.ChunkID = c.id
					grammars = append(grammars, g)
					continue
				}
			}
			name := entityName(c)
			// INERT: a proposal (or a rejected one) is in the document and not in force.
			// Recorded so the operator can act on it, then skipped.
			if memrank.IsInertEntityStatus(c.status) {
				if name != "" {
					body := bodyOf(c.id)
					proposals = append(proposals, memrank.OntologyProposal{
						ChunkID: c.id, Name: name, Parent: parentName,
						Fields: memrank.ParseOntologyFields(body),
						Status: strings.ToLower(strings.TrimSpace(c.status)),
						Body:   body,
					})
				}
				// Its children keep walking against the nearest IN-FORCE ancestor, so
				// rejecting a parent never silently switches off a live type beneath it.
				// Turning types off is what this reader exists to prevent.
				walk(kids[c.id], c.id, parentName, depth, docClass)
				continue
			}
			if name == "" {
				// No title and no leading heading: nothing names this entity. Its
				// children are still walked, attached to the nearest NAMED ancestor, so
				// an unnamed organisational chunk does not orphan a real subclass.
				walk(kids[c.id], c.id, parentName, depth, docClass)
				continue
			}
			// The scope directive is read on THIS path too, not only from the
			// whole-document Markdown. This is the reader the live ontology actually
			// goes through — one chunk per type — so a declaration parsed in only one
			// of the two places would work in the template and do nothing in
			// production.
			decl := memrank.ParseClassBody(bodyOf(c.id))
			isDoc := docClass || (parentName == "" && sectionOf[parentChunkID] == memrank.SectionClasses &&
				strings.EqualFold(name, memrank.DocumentClassRoot))
			if decl.Norm && !isDoc {
				// A norm is a kind of document; on an entity type the mark would select
				// nothing, so it is reported and dropped rather than carried.
				decl.Norm = false
				decl.Issues = append(decl.Issues, "@norm marks a document class; ignored on an entity type")
			}
			out = append(out, memrank.OntologyTerm{
				Name:              name,
				Fields:            decl.Fields,
				Source:            "tenant",
				Parent:            parentName,
				MemoryScope:       decl.MemoryScope,
				MemoryScopeIssue:  decl.MemoryScopeIssue,
				FieldSpecs:        decl.FieldSpecs,
				TitleIdentity:     decl.TitleIdentity,
				Norm:              decl.Norm,
				IsDocumentClass:   isDoc,
				IdentifierPattern: decl.IdentifierPattern,
				TitlePattern:      decl.TitlePattern,
				AnchorGrammar:     decl.AnchorGrammar,
				CitationGrammar:   decl.CitationGrammar,
				Definitions:       decl.Definitions,
				Boilerplate:       decl.Boilerplate,
				Exclude:           decl.Exclude,
				Annotate:          decl.Annotate,
				Meaning:           decl.Meaning,
				RenamedFrom:       decl.RenamedFrom,
				Alt:               decl.Alt,
				Issues:            decl.Issues,
				EntryStatus:       memrank.EntryStatusOf(c.status), Locked: decl.Locked, ChunkID: c.id,
			})
			if _, dup := classChunks[strings.ToLower(name)]; !dup {
				classChunks[strings.ToLower(name)] = c.id
			}
			// AT the cap, this node's children are reported with this node's OWN
			// parent — so a would-be level-5 type lands at level 4 as a sibling, and
			// every deeper descendant collapses into that same flat set. The chain is
			// bounded at ontologyMaxDepth levels and nothing is discarded.
			childParent := name
			if depth >= memrank.OntologyMaxDepth {
				childParent = parentName
				if len(kids[c.id]) > 0 {
					depthCapped = true
				}
			}
			walk(kids[c.id], c.id, childParent, depth+1, isDoc)
		}
	}
	// walkRelations reads the Relations section: one chunk is one relation kind, a
	// child chunk a sub-kind. The same fail-open rules as classes — an inert entry is a
	// proposal and its children attach to the nearest in-force kind, an unnamed chunk
	// is skipped with its children kept, and the depth cap flattens rather than drops.
	var schemes []memrank.OntologyScheme // the Schemes section, read by schemeWalker
	sw := schemeWalker{kids: kids, bodyOf: bodyOf, fieldsOf: func(id string) json.RawMessage { return chunkOf(id).Fields }, entityName: entityName, proposals: &proposals,
		schemeDoc: src.schemeDoc, ov: ov, partial: &partial, issues: &issues}
	walkSchemes := func(chunks []ontologyChunk) { schemes = append(schemes, sw.schemes(chunks)...) }

	// walkInstances reads the Instances section: each entry a real thing, a child entry
	// another instance related to its parent by the parent's @nesting kind. The key an
	// instance was adopted under is read back from its chunk's fields, so a rename keeps
	// it (RFC FO §3.5).
	var instances []memrank.OntologyInstance
	var walkInstances func(chunks []ontologyChunk, parent, parentKind string, depth int)
	walkInstances = func(chunks []ontologyChunk, parent, parentKind string, depth int) {
		for _, c := range chunks {
			name := entityName(c)
			if memrank.IsInertEntityStatus(c.status) {
				if name != "" {
					proposals = append(proposals, memrank.OntologyProposal{
						ChunkID: c.id, Name: name, Parent: parent,
						Status: strings.ToLower(strings.TrimSpace(c.status)),
						Body:   bodyOf(c.id), Section: memrank.SectionInstances,
					})
				}
				walkInstances(kids[c.id], parent, parentKind, depth)
				continue
			}
			if name == "" {
				walkInstances(kids[c.id], parent, parentKind, depth)
				continue
			}
			cb := chunkOf(c.id)
			inst := memrank.ParseInstanceBody(name, cb.Body)
			inst.Parent, inst.ParentKind, inst.ChunkID = parent, parentKind, c.id
			inst.EntryStatus = memrank.EntryStatusOf(c.status)
			if len(cb.Fields) > 0 {
				var f struct {
					RegistryKey string `json:"registry_key"`
				}
				if json.Unmarshal(cb.Fields, &f) == nil {
					inst.RegistryKey = f.RegistryKey
				}
			}
			instances = append(instances, inst)
			childParent, childKind := name, inst.Nesting
			if depth >= memrank.OntologyMaxDepth {
				childParent, childKind = parent, parentKind
				if len(kids[c.id]) > 0 {
					depthCapped = true
				}
			}
			walkInstances(kids[c.id], childParent, childKind, depth+1)
		}
	}

	var relations []memrank.OntologyRelation
	var walkRelations func(chunks []ontologyChunk, parentName string, depth int)
	walkRelations = func(chunks []ontologyChunk, parentName string, depth int) {
		for _, c := range chunks {
			name := entityName(c)
			if memrank.IsInertEntityStatus(c.status) {
				if name != "" {
					body := bodyOf(c.id)
					proposals = append(proposals, memrank.OntologyProposal{
						ChunkID: c.id, Name: name, Parent: parentName,
						Status: strings.ToLower(strings.TrimSpace(c.status)),
						Body:   body, Section: memrank.SectionRelations,
					})
				}
				walkRelations(kids[c.id], parentName, depth)
				continue
			}
			if name == "" {
				walkRelations(kids[c.id], parentName, depth)
				continue
			}
			rel := memrank.ParseRelationBody(name, bodyOf(c.id))
			rel.Parent, rel.ChunkID, rel.EntryStatus = parentName, c.id, memrank.EntryStatusOf(c.status)
			relations = append(relations, rel)
			childParent := name
			if depth >= memrank.OntologyMaxDepth {
				childParent = parentName
				if len(kids[c.id]) > 0 {
					depthCapped = true
				}
			}
			walkRelations(kids[c.id], childParent, depth+1)
		}
	}
	var review *memrank.ReviewPolicy
	for _, c := range kids[rootID] {
		switch sectionOf[c.id] {
		case memrank.SectionClasses:
			// Depth counts from the SECTION (RFC FO §3.1): its children are root classes.
			walk(kids[c.id], c.id, "", 1, false)
		case memrank.SectionRelations:
			// Depth counts from the section, as for classes; a child entry is a sub-kind.
			walkRelations(kids[c.id], "", 1)
		case memrank.SectionSchemes:
			walkSchemes(kids[c.id])
		case memrank.SectionInstances:
			walkInstances(kids[c.id], "", "", 1)
		case memrank.SectionReview:
			// The rules are the section's own list; a child chunk is not read, and
			// is reported so a rule written there is not mistaken for one in force.
			p := memrank.ParseReviewSection(bodyOf(c.id))
			for _, k := range kids[c.id] {
				if !memrank.IsInertEntityStatus(k.status) {
					p.Issues = append(p.Issues, "the Review section's rules are its own list items; the chunk "+
						strconv.Quote(memrank.TrimOntologyName(k.title))+" under it is not read")
				}
			}
			review = &p
		case memrank.SectionMeasures, memrank.SectionLenses, memrank.SectionQuestions, sectionOutOfForce:
			// Measures and lenses are read after the walk (readMeasures, readLenses), as
			// are questions (readQuestions); an unknown section kind not at all. Their own
			// arm, so the catch-all never reads them as classes.
		default: // no directive: a class as before sections, unless a whole proposed scheme
			if !sw.rootProposal(c) {
				walk([]ontologyChunk{c}, rootID, "", 1, false)
			}
		}
	}
	issues = append(append(issues, retiredIssues(kids, rootID, sectionOf, entityName, out, relations, instances, review)...), lockedHeaderIssues(kids, rootID, sectionOf, bodyOf)...)
	// Against the classes the document WOULD put in force, seed included, as the
	// scheme references are checked: a draft is told before it is confirmed.
	issues = append(issues, memrank.FormerClassNameIssues(memrank.EffectiveClasses(out, true))...)
	read := OntologyRead{
		Terms: out, Confirmed: confirmed, DepthCapped: depthCapped,
		Proposals: withEntryMarks(withChangeMarks(proposals, chunkOf), chunkOf), DocumentID: docID, RootChunkID: rootID,
		Sections: sections, Grammars: grammars, Issues: issues, RootRevision: rootRevision,
		Relations: relations, SectionChunks: sectionChunks, partial: partial, Lenses: readLenses(kids, sectionChunks, entityName, bodyOf, schemes),
		Schemes: checkedSchemes(schemes, out, instances), Instances: instances, Review: review, SchemesOutOfForce: sw.outOfForce,
		classChunks: classChunks, Measures: readMeasures(kids, sectionChunks, entityName, bodyOf, out, relations, schemes),
	}
	qs := readQuestions(kids, sectionChunks[memrank.SectionQuestions], bodyOf)
	read.Questions, read.QuestionIssues, read.questionChunks = qs.questions, qs.issues, qs.subtree
	read.partial = partial // readQuestions reads bodies too
	treeParent := treeParentOf(kids, sw.grafted)
	if !read.partial {
		read.ContentVersion = ontologyContentVersion(read, treeParent)
	}
	return read, treeParent
}

// checkedSchemes adds the scheme advisories only the whole document can give (RFC GM):
// a scheme's @projects and a concept's @focus name classes and instances of other
// sections. Checked against the classes the document WOULD put in force, so a draft is
// checked as it reads.
func checkedSchemes(schemes []memrank.OntologyScheme, terms []memrank.OntologyTerm, instances []memrank.OntologyInstance) []memrank.OntologyScheme {
	memrank.CheckSchemeReferences(schemes, memrank.EffectiveClasses(terms, true), instances)
	return schemes
}

// readMeasures reads the Measures section (RFC GM P8.1) and checks each measure against
// the classes, relations and schemes the document WOULD put in force, as the scheme
// references are checked. Each child of the section is one measure. Measures do not
// nest: a chunk under one is not read, and takes the measure out of force, since a
// factor written there would otherwise be silently left out of the formula. A proposed
// or rejected chunk is skipped: no proposal path files a measure yet (propose_entity
// takes classes, relations, schemes and instances), and accepting one would need a
// path that knows the kind. An unnamed chunk is skipped too; nothing names it.
func readMeasures(kids map[string][]ontologyChunk, sectionChunks map[string]string, entityName func(ontologyChunk) string,
	bodyOf func(string) string, terms []memrank.OntologyTerm, relations []memrank.OntologyRelation,
	schemes []memrank.OntologyScheme) []memrank.OntologyMeasure {
	section := sectionChunks[memrank.SectionMeasures]
	if section == "" {
		return nil // kids[""] is the root's own row: no section must read as no measures
	}
	var out []memrank.OntologyMeasure
	for _, c := range kids[section] {
		if memrank.IsInertEntityStatus(c.status) {
			continue
		}
		name := entityName(c)
		if name == "" {
			continue
		}
		m := memrank.ParseMeasureBody(name, bodyOf(c.id))
		m.ChunkID, m.EntryStatus = c.id, memrank.EntryStatusOf(c.status)
		for _, k := range kids[c.id] {
			if !memrank.IsInertEntityStatus(k.status) {
				m.Issues = append(m.Issues, "measures do not nest: the chunk "+strconv.Quote(memrank.TrimOntologyName(k.title))+
					" under it is not read")
			}
		}
		out = append(out, m)
	}
	memrank.CheckMeasureReferences(out, memrank.EffectiveClasses(terms, true),
		memrank.EffectiveRelations(relations, sectionChunks[memrank.SectionRelations] != "", true), schemes)
	return out
}

// readLenses reads the Lenses section (RFC HU P4) as readMeasures reads measures: each
// child is one lens, a chunk under one takes it out of force (anchors written there
// would otherwise be silently left out of the basis), proposed, rejected and unnamed
// chunks are skipped. It then checks each lens's @excluding against schemes AND each
// scheme's @lens against the lenses, adding the scheme's issues to schemes in place —
// run even with no Lenses section, so a scheme naming a lens that does not exist is
// told so.
func readLenses(kids map[string][]ontologyChunk, sectionChunks map[string]string, entityName func(ontologyChunk) string,
	bodyOf func(string) string, schemes []memrank.OntologyScheme) []memrank.OntologyLens {
	var out []memrank.OntologyLens
	if section := sectionChunks[memrank.SectionLenses]; section != "" { // kids[""] is the root's own row
		for _, c := range kids[section] {
			if memrank.IsInertEntityStatus(c.status) {
				continue
			}
			name := entityName(c)
			if name == "" {
				continue
			}
			l := memrank.ParseLensBody(name, bodyOf(c.id))
			l.ChunkID, l.EntryStatus = c.id, memrank.EntryStatusOf(c.status)
			for _, k := range kids[c.id] {
				if !memrank.IsInertEntityStatus(k.status) {
					l.Issues = append(l.Issues, "lenses do not nest: the chunk "+strconv.Quote(memrank.TrimOntologyName(k.title))+
						" under it is not read")
				}
			}
			out = append(out, l)
		}
	}
	memrank.CheckLensReferences(out, schemes)
	return out
}

// expandTypeFilter turns a type filter into the type plus every type that is a
// SUBCLASS of it in the tenant's confirmed ontology.
//
// THIS IS THE POINT OF THE HIERARCHY. Without it a taxonomy is decorative: an
// operator gains a tidy document and no new answers, because a search for `event`
// still misses every `incident` they carefully classified. Storage keeps the CONCRETE
// type only and expansion happens here, at query time — materialising ancestors into
// each stored row would mean re-parenting a type silently invalidates history, since
// facts recorded before the move would still claim the old ancestor and need a
// backfill nobody will run. Expanding at query time makes a correction take effect
// immediately and retroactively, which is what an operator fixing their taxonomy
// expects.
//
// Returns nil for an empty filter, and a single-element slice when there is nothing to
// expand — the caller then emits the same `type = ?` SQL it always did.
//
// ONLY WHEN CONFIRMED. A draft ontology is inert everywhere else, and retrieval must
// not be the one surface where an unconfirmed edit quietly changes answers.
//
// A FORMER NAME IS THE CLASS (RFC GQ P5.1). Rows written before a class was renamed
// keep its old name until the rename job rewrites them, so the filter matches both
// spellings: asking for a former name asks for its class, and every class in the
// expansion brings the name it declares with @renamed_from. With no such directive
// the expansion is exactly what it was.
func (d *Document) expandTypeFilter(ctx context.Context, typ string) []string {
	typ = strings.TrimSpace(typ)
	if typ == "" || d.Store == nil || d.SqlMem == nil {
		return nil
	}
	terms, confirmed := d.tenantOntologyForRun(ctx)
	if !confirmed || len(terms) == 0 {
		return []string{typ}
	}
	kids := make(map[string][]string, len(terms))
	for _, t := range terms {
		if t.Parent != "" {
			kids[t.Parent] = append(kids[t.Parent], t.Name)
		}
	}
	out := []string{typ}
	seen := map[string]bool{typ: true}
	// Breadth-first with a visited set, bounded by the depth cap. The chunk tree
	// cannot cycle, but this runs inside a query path and a cycle here would hang the
	// request rather than return a wrong row.
	frontier := []string{typ}
	aliases := memrank.TenantClassAliases(terms, true)
	if class := aliases.Resolve(typ); class != typ {
		// A former name: its class's rows and subclasses are what was asked for. The
		// directive's own spelling is added too, for a filter typed in another case.
		seen[class] = true
		out = append(out, class)
		frontier = []string{class}
	}
	if former := aliases.Former(frontier[0]); former != "" && !seen[former] {
		seen[former] = true
		out = append(out, former)
	}
	for depth := 0; depth < memrank.OntologyMaxDepth && len(frontier) > 0; depth++ {
		var next []string
		for _, name := range frontier {
			for _, kid := range kids[name] {
				if seen[kid] {
					continue
				}
				seen[kid] = true
				out = append(out, kid)
				next = append(next, kid)
				if former := aliases.Former(kid); former != "" && !seen[former] {
					seen[former] = true
					out = append(out, former)
				}
			}
		}
		frontier = next
	}
	sort.Strings(out[1:]) // stable output; the requested type stays first
	return out
}

// tenantOntologyForRun reads the run's tenant ontology for retrieval purposes.
//
// The tenant key is built HERE rather than through resolveScope, deliberately
// skipping the `scope=tenant` grant check, and that is not a hole:
//
//   - The tenant comes from the run's server-stamped identity. Nothing the model says
//     reaches it.
//   - The ontology is operator-authored CONFIG, not tenant data. It already reaches
//     the agent — the server renders it into the system prompt with grants it stamps
//     itself, for exactly this reason.
//   - Nothing from the tenant scope is returned. The only effect is which of the
//     agent's OWN rows, in the scope it already queried, match its filter.
//
// Requiring the grant instead would mean subtype expansion worked only for agents
// holding tenant-write authority — so the operators most careful about scoping would
// be the ones whose taxonomy silently did nothing.
//
// Not cached: an operator who fixes their taxonomy expects the next query to reflect
// it, and the read is two point lookups on a filter that is not on any hot path.
func (d *Document) tenantOntologyForRun(ctx context.Context) ([]memrank.OntologyTerm, bool) {
	terms, confirmed, _ := d.tenantOntologyState(ctx)
	return terms, confirmed
}

// tenantOntologyState additionally reports whether the tenant HAS an ontology document.
//
// That third value matters to the write gate and not to retrieval. The seed is compiled
// in, so the effective set is never empty and "no terms" cannot distinguish a tenant that
// never opened the ontology from one whose layer is empty. A gate reading only the terms
// would enforce a vocabulary nobody chose to curate, changing behaviour for every
// deployment that has not opted in.
func (d *Document) tenantOntologyState(ctx context.Context) (terms []memrank.OntologyTerm, confirmed, exists bool) {
	read, ok := d.tenantOntologyRead(ctx)
	if !ok {
		// Best-effort, exactly as the prompt-side render is: a store fault must not
		// turn a retrieval into an error. The unexpanded filter still answers the
		// question that was asked, just narrowly.
		return nil, false, false
	}
	return memrank.ResolveInheritance(read.Terms), read.Confirmed, read.DocumentID != ""
}

// tenantOntologyRead is the whole read of the run's tenant ontology — terms plus the
// section-level results (grammars, root revision) the class-aware write paths need.
// ok is false on a store fault; an absent document is ok with an empty read.
//
// CACHED, and never stale (RFC FO decision 10d.4). The read walks every chunk of the
// ontology and reads each body, and since P1b it runs on every edge write through the
// relation gate — an import of a thousand edges would otherwise re-read the ontology a
// thousand times. The parse is kept on the shared sqlmem.Manager and reused only while
// ontologyReadFingerprint is unchanged: any edit to any ontology chunk, on any replica,
// changes it, a chunk of a referenced scheme document included (RFC GM P1.5). The
// returned read is shared — callers must not mutate its slices.
func (d *Document) tenantOntologyRead(ctx context.Context) (OntologyRead, bool) {
	key := sqlmem.ScopeKey{
		Tenant:  sqlScopeTenant(ctx),
		Scope:   "tenant",
		ScopeID: sqlScopeTenant(ctx),
	}
	docID, err := d.resolveOntologyID(ctx, key)
	if err != nil {
		return OntologyRead{}, false
	}
	if docID == "" {
		return OntologyRead{}, true // no such document — no tenant layer, as ontologyForKey reports it
	}
	fp, cacheable, err := d.ontologyReadFingerprint(ctx, key, docID)
	if err != nil {
		return OntologyRead{}, false
	}
	if !cacheable {
		// What the cache key rests on could not all be read: read past the cache, and
		// keep nothing, rather than serve or store a read the key cannot vouch for.
		read, rerr := d.ontologyForKey(ctx, key, store.MemoryScopeTenant, memrank.OntologyPath, nil)
		return read, rerr == nil
	}
	var uncached OntologyRead
	v, err := d.docSQL().Memo(key, "ontology", fp, func() (any, error) {
		read, rerr := d.ontologyForKey(ctx, key, store.MemoryScopeTenant, memrank.OntologyPath, nil)
		if rerr != nil {
			return nil, rerr
		}
		if read.partial {
			// Hand it to this caller, store nothing: Memo does not keep a failed build.
			uncached = read
			return nil, errPartialOntologyRead
		}
		return read, nil
	})
	if errors.Is(err, errPartialOntologyRead) {
		return uncached, true
	}
	if err != nil {
		return OntologyRead{}, false
	}
	read, _ := v.(OntologyRead)
	return read, true
}

// errPartialOntologyRead marks a build that must not be cached (a chunk body could not
// be read).
var errPartialOntologyRead = errors.New("ontology read incomplete")

// errNoOntology: the tenant has no ontology document.
var errNoOntology = errors.New("no ontology document")

// ontologyFingerprint changes whenever anything the ontology read depends on changes:
// which document is the ontology (its recorded id), its status (the confirm gate), and its
// chunks — a count catches an add or delete, sum(revision) every body, title, type or
// status edit, since update_chunk bumps the revision on each, and the structure hash
// (ontologyStructureHash) a move, which bumps no revision. max(updated_at) stays as a
// second witness of a move; alone it misses one written in the same clock tick or under
// a clock that went back. The cached read and a plan's fingerprint both key on this.
func (d *Document) ontologyFingerprint(ctx context.Context, key sqlmem.ScopeKey, docID string) (string, error) {
	res, err := d.query(ctx, key,
		`SELECT coalesce(doc.status, ''), count(c.id), coalesce(max(c.updated_at), 0), coalesce(sum(c.revision), 0)
		   FROM documents doc LEFT JOIN chunks c ON c.deleted_at IS NULL AND c.document_id = doc.id
		  WHERE doc.deleted_at IS NULL AND doc.id = ? GROUP BY doc.status`, docID)
	if err != nil {
		return "", err
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) < 4 {
		return docID + "|absent", nil
	}
	r := res.Rows[0]
	structure, err := d.ontologyStructureHash(ctx, key, docID)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s|%s|%d|%d|%d|%s", docID, asStr(r[0]), asInt(r[1]), asInt64Val(r[2]), asInt64Val(r[3]), structure), nil
}

// asInt64Val reads a numeric cell as int64 (0 for NULL or non-numeric).
func asInt64Val(v any) int64 {
	n, _ := asInt64(v)
	return n
}

// typeFilterSQL renders an expanded type filter as a WHERE fragment plus its args.
//
// Emits `= ?` for a single type so the common, hierarchy-free case produces byte-identical
// SQL to what it did before subclasses existed — no new query plan for a deployment that
// never nests anything.
func typeFilterSQL(column string, types []string) (string, []any) {
	if len(types) == 0 {
		return "", nil
	}
	if len(types) == 1 {
		return column + " = ?", []any{types[0]}
	}
	ph, args := inPlaceholders(types)
	return column + " IN (" + ph + ")", args
}

// schemeWalker reads an ontology's Schemes section: each entry is a concept scheme, its
// children concepts, a child narrower than its parent. The same fail-open rules as the
// other sections: an inert entry is a proposal, an unnamed chunk is skipped with its
// children kept. A concept's depth counts from its scheme.
type schemeWalker struct {
	kids       map[string][]ontologyChunk
	bodyOf     func(id string) string
	fieldsOf   func(id string) json.RawMessage
	entityName func(c ontologyChunk) string
	proposals  *[]memrank.OntologyProposal
	capped     bool // set by concepts, read and reset per scheme

	// The scheme-document graft (RFC GM P1.5, document_ontology_scheme_read.go).
	schemeDoc  func(docID string) (schemeDocRead, error) // nil: no scheme document is followed
	ov         *ontologyOverlay                          // applied to a scheme document's rows too
	partial    *bool                                     // set when a scheme document cannot be read
	issues     *[]string                                 // the read's document-level issues
	followed   map[string]bool                           // scheme documents already named
	outOfForce []memrank.OntologyScheme
	grafted    []ontologyChunk // the scheme documents' rows as read
}

func (w *schemeWalker) schemes(chunks []ontologyChunk) []memrank.OntologyScheme {
	var out []memrank.OntologyScheme
	for _, c := range chunks {
		name := w.entityName(c)
		if memrank.IsInertEntityStatus(c.status) {
			if name != "" {
				*w.proposals = append(*w.proposals, memrank.OntologyProposal{
					ChunkID: c.id, Name: name, Status: strings.ToLower(strings.TrimSpace(c.status)),
					Body: w.bodyOf(c.id), Section: memrank.SectionSchemes, Scheme: w.proposedView(c),
				})
			}
			continue
		}
		if name == "" {
			continue // concepts need a named scheme to belong to
		}
		s := memrank.ParseSchemeBody(name, w.bodyOf(c.id))
		s.ChunkID, s.EntryStatus = c.id, memrank.EntryStatusOf(c.status)
		w.capped = false
		if s.Document == "" {
			w.concepts(w.kids[c.id], &s, nil, 1)
		} else if !w.graft(&s, c) {
			continue // out of force: recorded by graft
		}
		if w.capped {
			s.Issues = append(s.Issues, memrank.SchemeDepthIssue())
		}
		if s.Ordered {
			for i := range s.Concepts {
				s.Concepts[i].Rank = i + 1
			}
		}
		out = append(out, s)
	}
	return out
}

func (w *schemeWalker) concepts(chunks []ontologyChunk, s *memrank.OntologyScheme, path []string, depth int) {
	for _, c := range chunks {
		name := w.entityName(c)
		parent := s.Name
		if len(path) > 0 {
			parent = path[len(path)-1]
		}
		if memrank.IsInertEntityStatus(c.status) {
			if name != "" {
				*w.proposals = append(*w.proposals, memrank.OntologyProposal{
					ChunkID: c.id, Name: name, Parent: parent,
					Status: strings.ToLower(strings.TrimSpace(c.status)),
					Body:   w.bodyOf(c.id), Section: memrank.SectionSchemes,
				})
			}
			w.concepts(w.kids[c.id], s, path, depth)
			continue
		}
		if name == "" {
			w.concepts(w.kids[c.id], s, path, depth)
			continue
		}
		full := append(append([]string{}, path...), name)
		concept := memrank.ParseConceptBody(s.Name, name, full, w.bodyOf(c.id))
		concept.ChunkID, concept.Origin, concept.EntryStatus = c.id, s.Origin, memrank.EntryStatusOf(c.status)
		s.Concepts = append(s.Concepts, concept)
		// Schemes have their own, deeper cap (RFC GM): a concept tree is a
		// vocabulary, not a class hierarchy whose fields go into every prompt. Past
		// it the flattening is reported on the scheme, not as DepthCapped, whose
		// note speaks about class types.
		childPath := full
		if depth >= memrank.SchemeMaxDepth {
			childPath = path
			if len(w.kids[c.id]) > 0 {
				w.capped = true
			}
		}
		w.concepts(w.kids[c.id], s, childPath, depth+1)
	}
}
