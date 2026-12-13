package builtin

// document_ontology_describe.go — Document op=describe_ontology (RFC FP §13 R4).
//
// The parsed tenant ontology, as data, for a code agent that has to act on it (the
// links-building agent reads it once per pass). The alternative was a second parser in
// the agent's JavaScript, and two parsers of one document eventually disagree about it.
//
// IN FORCE, NOT AS WRITTEN. Every section is derived exactly as the gates derive it: a
// draft ontology governs nothing, so it describes the seed classes and nothing else, and
// the relation vocabulary exists only with a confirmed Relations section. An agent acting
// on a declaration the runtime does not enforce would write what the gates then refuse
// or annotate. TestDescribeOntology_MatchesTheGates holds the two to each other.

import (
	"context"
	"sort"
	"strconv"
	"strings"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// describedClass is one class in force, with its directives and fields resolved through
// inheritance — what a consumer acts on, not what the class's own chunk declares.
type describedClass struct {
	Name   string `json:"name"`
	Parent string `json:"parent,omitempty"`
	Source string `json:"source"`
	// Kind is "document" for Document and its descendants (they govern documents.type),
	// "chunk" otherwise.
	Kind string `json:"kind"`
	// Fields is the complete field set: inherited first, then the class's own.
	Fields        []memrank.FieldSpec `json:"fields,omitempty"`
	TitleIdentity bool                `json:"title_identity,omitempty"`
	// Norm is true for a norm class, declared or inherited; InheritedNorm says it came
	// from an ancestor.
	Norm          bool `json:"norm,omitempty"`
	InheritedNorm bool `json:"inherited_norm,omitempty"`
	// Directives holds each class directive's effective value: declared, else inherited.
	Directives  map[string]string `json:"directives,omitempty"`
	MemoryScope string            `json:"memory_scope,omitempty"`
	RenamedFrom string            `json:"renamed_from,omitempty"`
	// Alt is the class's own other names (@alt), as an instance's: what people call a
	// document of the class. Not inherited.
	Alt []string `json:"alt,omitempty"`
	// Meaning is the first prose line of the class's entry.
	Meaning string   `json:"meaning,omitempty"`
	Issues  []string `json:"issues,omitempty"`
	// Documents (with_counts only) is the documents whose root type is this class or,
	// in a confirmed ontology, a subclass of it — what search type: matches, which
	// widens to subtypes only when the ontology is confirmed. Every class gets one: a
	// document's type is not refused for naming a chunk class.
	Documents *int `json:"documents,omitempty"`
	// Stats (with_stats only, a document class) is its stored node statistics
	// (document_node_stats.go).
	Stats *nodeStatsView `json:"stats,omitempty"`
	// Series (with_stats only) is the class's latest count and trend from the
	// built-in series (document_measure_read.go).
	Series *nodeSeriesView `json:"series,omitempty"`
	// EntryStatus is "retired" for a retired class (RFC GQ P2.1): described, and its
	// documents still counted, but no new document or fact may use it.
	EntryStatus string `json:"entry_status,omitempty"`
}

// describedGrammar is a grammar plus the uses classes in force make of it.
type describedGrammar struct {
	memrank.OntologyGrammar
	// UsedAs is "anchor" and/or "citation": how classes in force name this grammar. A
	// grammar has no kind of its own.
	UsedAs []string `json:"used_as,omitempty"`
}

// describedInstance is one entry of a confirmed Instances section: a real thing the
// tenant declared, and — once adopted — the registry subject it stands for.
type describedInstance struct {
	Name string `json:"name"`
	// Class is the `@a` class, as the classes in force name it.
	Class string   `json:"class,omitempty"`
	Alt   []string `json:"alt,omitempty"`
	// ChunkID is the instance's own chunk in the ontology document.
	ChunkID string `json:"chunk_id"`
	// RegistryKey and SubjectChunkID name the adopted subject node. Both are absent
	// unless the adoption is one the adoption code itself would trust.
	RegistryKey    string   `json:"registry_key,omitempty"`
	SubjectChunkID string   `json:"subject_chunk_id,omitempty"`
	Issues         []string `json:"issues,omitempty"`
	// EntryStatus is "retired" for a retired instance, which keeps its subject.
	EntryStatus string `json:"entry_status,omitempty"`
	// declaredClass is Class when a class in force has that name, "" otherwise: only an
	// instance of a declared class is ever adopted.
	declaredClass string
}

// ontologyDescription is describe_ontology's answer.
type ontologyDescription struct {
	Exists     bool   `json:"exists"`
	DocumentID string `json:"document_id,omitempty"`
	// Status is the document's: "draft" or "confirmed" ("" without a document). Sections
	// have no status of their own — a draft governs nothing, whatever it declares.
	Status    string   `json:"status"`
	Confirmed bool     `json:"confirmed"`
	Version   int      `json:"version"`
	Sections  []string `json:"sections"`
	// Partial is true when part of the document could not be read: the description is
	// what could be read, and a pass should not treat an absent entry as removed.
	Partial   bool                       `json:"partial,omitempty"`
	Classes   []describedClass           `json:"classes"`
	Relations []memrank.OntologyRelation `json:"relations"`
	Grammars  []describedGrammar         `json:"grammars"`
	Schemes   []describedScheme          `json:"schemes"`
	// SchemesOutOfForce are scheme entries whose scheme document (@document, RFC GM
	// P1.5) could not be followed, each with the reason in its issues and no concepts.
	// Absent when there are none, so an answer without scheme documents is unchanged.
	SchemesOutOfForce []memrank.OntologyScheme `json:"schemes_out_of_force,omitempty"`
	Instances         []describedInstance      `json:"instances"`
	// NormClasses names every class in force that is a norm, declared or inherited,
	// sorted. Always present ([] when none) so a consumer can tell "no norms" from a
	// runtime that predates the field.
	NormClasses []string `json:"norm_classes"`
	// Policy is the file-plan policy the concepts set — reported, not enforced
	// (document_policy.go). Each concept's effective retention and groups are on its
	// schemes entry.
	Policy *describedPolicy `json:"policy,omitempty"`
	// Review is the review policy in force: the Review section's, or — without
	// one — the policy @auto_assert implies. Absent when neither is.
	Review *describedReview `json:"review,omitempty"`
	// Measures are the declared measures of a confirmed Measures section (RFC GM
	// P8.1), each with its parts, whether it is in force and why not. Absent without
	// such a section, so an answer from a document without one is unchanged.
	Measures []memrank.OntologyMeasure `json:"measures,omitempty"`
	// Lenses are the lenses of a Lenses section (RFC HU P4), each with its kind,
	// anchors, whether it is in force and why not; described as measures are. Absent
	// without such a section, so an answer from a document without one is unchanged.
	Lenses []memrank.OntologyLens `json:"lenses,omitempty"`
	// Questions are the Questions section's competency questions in document order, each
	// with its own issues, and QuestionIssues the section's own (RFC GQ P7.3). Only with
	// with_questions, which only the operator plane may ask: absent otherwise, so an
	// answer without the flag is unchanged.
	Questions      []memrank.OntologyQuestion `json:"questions,omitempty"`
	QuestionIssues []string                   `json:"question_issues,omitempty"`
	Issues         []string                   `json:"issues,omitempty"`

	// ContentVersion names what the document's entries declare (RFC GQ P3): it changes
	// when an entry is added, changed, retired, moved or removed, and not on a
	// proposal, a review rule or a reorder. Absent without a document and for a
	// partial read.
	ContentVersion string `json:"content_version,omitempty"`
}

// describedReview is the review policy as the runtime applies it. Applied is
// false when the Review section has issues: then no rule applies and every
// proposal waits for a person.
type describedReview struct {
	memrank.ReviewPolicy
	Applied bool `json:"applied"`
}

// describeOntology answers op=describe_ontology for the caller's tenant. The call's
// `scope` does not apply: the ontology is the tenant's.
func (d *Document) describeOntology(ctx context.Context, in docInput) (tools.Result, error) {
	withCounts, withStats := in.WithCounts, in.WithStats
	if in.Scheme != "" && (withCounts || withStats) {
		// Refused rather than ignored: a page carries the concepts as the read has them,
		// and a caller asking for counts on it would otherwise get none without a word.
		return errValidation("describe_ontology: with_counts and with_stats describe the whole ontology; they do not apply to a page of one scheme",
			"Drop scheme to read the counts, or drop with_counts and with_stats to page the scheme's concepts."), nil
	}
	if in.WithQuestions {
		if r := describeQuestionsRefusal(ctx, in); r != nil {
			return *r, nil
		}
	}
	key, mscope, err := d.ontologyTenantKey(ctx)
	if err != nil {
		return docFail("describe_ontology", err), nil
	}
	read, ok := d.tenantOntologyRead(ctx)
	if !ok {
		return errBusiness("describe_ontology: the tenant ontology could not be read", "Retry the call; a store fault is usually transient."), nil
	}
	acl := d.newDocACL(ctx, key)
	if read.DocumentID != "" && acl != nil {
		// The read verb on the ontology document itself, at the names it is filed under,
		// so a rule that grants exactly /memory/ontology is enough. The seed a tenant
		// without a document gets is compiled in and needs no check.
		if r, err := acl.document(ctx, "describe_ontology", "read", read.DocumentID); err != nil {
			return errFrom("describe_ontology: "+err.Error(), err), nil
		} else if r != nil {
			return *r, nil
		}
	}
	if in.Scheme != "" {
		return describeSchemePageResult(read, in)
	}
	out := describeOntologyRead(read)
	d.describeInstanceSubjects(ctx, key, mscope, acl, read, &out)
	d.describePolicy(ctx, read, &out)
	d.describeMeasureGroups(ctx, &out)
	// with_stats implies the counts: the counts are the caller's own (the documents it
	// may read), the statistics and series every reader's (unrestricted documents
	// only, RFC GM C8).
	if withCounts || withStats {
		d.describeCounts(ctx, key, acl, read, &out)
	}
	if withStats {
		p := d.describeStats(ctx, key, read, &out)
		d.describeSeries(ctx, key, read, p, &out)
	}
	describeQuestions(read, in.WithQuestions, &out)
	cutDescribedSchemes(&out)
	return jsonResult(out)
}

// describeQuestionsRefusal refuses with_questions to every caller but the operator plane
// (RFC GQ P7.3), by the predicate that withholds the question chunks from every other
// Document read (questionWithholdingFor): a run, or a person off it who is not the
// operator, would otherwise read through describe what search and by-id reads keep from
// it. nil when the call may go on.
func describeQuestionsRefusal(ctx context.Context, in docInput) *tools.Result {
	if in.Scheme != "" {
		r := errValidation("describe_ontology: with_questions describes the whole ontology; it does not apply to a page of one scheme",
			"Drop scheme to read the questions, or drop with_questions to page the scheme's concepts.")
		return &r
	}
	if tools.IsOperatorPlane(ctx) {
		return nil
	}
	r := errPermission("describe_ontology: permission: with_questions lists the competency questions, which only an operator reads; they are withheld from runs and members",
		"Drop with_questions. An operator reads the questions on the Ontology page or with describe_ontology with_questions off the run.")
	return &r
}

// describeQuestions lists the questions on the answer when asked, and otherwise takes the
// Questions section out of the listed sections, so an answer without the flag names
// neither the questions nor that the document declares any.
func describeQuestions(read OntologyRead, with bool, out *ontologyDescription) {
	if with {
		// Copies: the read is shared through the ontology cache.
		out.Questions = append([]memrank.OntologyQuestion(nil), read.Questions...)
		out.QuestionIssues = append([]string(nil), read.QuestionIssues...)
		return
	}
	kept := out.Sections[:0]
	for _, s := range out.Sections {
		if s != memrank.SectionQuestions {
			kept = append(kept, s)
		}
	}
	out.Sections = kept
}

// describeCounts adds with_counts' member counts: per concept, per scheme and per
// document class, over the documents the caller may read. Counts are tenant DATA, as
// an adopted subject is (describeInstanceSubjects): a caller without the tenant scope
// gets none, and an issue saying why. A store fault marks the answer partial rather
// than failing the description of the ontology itself.
func (d *Document) describeCounts(ctx context.Context, key sqlmem.ScopeKey, acl *docACL, read OntologyRead, out *ontologyDescription) {
	if _, _, err := d.resolveScope(ctx, "tenant"); err != nil {
		out.Issues = append(out.Issues, "with_counts: member counts need the tenant scope, which this caller is not granted; none are given")
		return
	}
	var schemes []memrank.OntologyScheme
	if read.Confirmed {
		schemes = read.Schemes // out.Schemes holds exactly these, in this order
	}
	list, err := d.readableDocList(ctx, acl)
	var counts ontologyMemberCounts
	if err == nil {
		counts, err = d.countOntologyMembers(ctx, key, schemes, list)
	}
	// A document still typed with a class's former name is counted as the class's.
	counts.foldFormerTypes(memrank.TenantClassAliases(read.Terms, read.Confirmed))
	if err != nil {
		out.Partial = true
		out.Issues = append(out.Issues, "with_counts: the member counts could not be read; read again")
		return
	}
	for i := range out.Schemes {
		n := counts.schemes[i]
		out.Schemes[i].Members = &n
		for j := range out.Schemes[i].Concepts {
			c := &out.Schemes[i].Concepts[j]
			m := counts.concepts[c.ChunkID]
			c.Members = &m
			if len(counts.conceptTypes[c.ChunkID]) > 0 {
				c.MembersByClass = counts.conceptTypes[c.ChunkID]
			}
		}
	}
	if err := d.describeUnplaced(ctx, key, list, read, counts, out); err != nil {
		out.Partial = true
		out.Issues = append(out.Issues, "with_counts: the unplaced counts could not be read; read again")
	}
	// A class's documents take in its subclasses' only where search type: widens to
	// them (expandTypeFilter): in a confirmed ontology.
	kids := map[string][]string{}
	if read.Confirmed {
		for _, c := range out.Classes {
			if c.Parent != "" {
				kids[c.Parent] = append(kids[c.Parent], c.Name)
			}
		}
	}
	for i := range out.Classes {
		c := &out.Classes[i]
		n := 0
		seen := map[string]bool{c.Name: true}
		frontier := []string{c.Name}
		for depth := 0; depth <= memrank.OntologyMaxDepth && len(frontier) > 0; depth++ {
			var next []string
			for _, name := range frontier {
				n += counts.types[name]
				for _, k := range kids[name] {
					if !seen[k] {
						seen[k] = true
						next = append(next, k)
					}
				}
			}
			frontier = next
		}
		c.Documents = &n
	}
}

// describeOntologyRead derives the in-force description from one read. Pure, and it never
// mutates the read: the read is shared through the ontology cache.
func describeOntologyRead(read OntologyRead) ontologyDescription {
	out := ontologyDescription{
		Exists:      read.DocumentID != "",
		DocumentID:  read.DocumentID,
		Confirmed:   read.Confirmed,
		Version:     read.RootRevision,
		Sections:    append([]string{}, read.Sections...),
		Partial:     read.partial,
		Issues:      append([]string(nil), read.Issues...),
		Relations:   []memrank.OntologyRelation{},
		Grammars:    []describedGrammar{},
		Schemes:     []describedScheme{},
		Instances:   []describedInstance{},
		NormClasses: []string{},
	}
	out.ContentVersion = read.ContentVersion
	if out.Exists {
		out.Status = memrank.OntologyDraftStatus
		if read.Confirmed {
			out.Status = "confirmed"
		}
	}
	usedAs := map[string]map[string]bool{}
	for _, c := range memrank.EffectiveClasses(read.Terms, read.Confirmed) {
		dc := describedClass{Name: c.Name, Parent: c.Parent, Source: c.Source, Kind: "chunk",
			TitleIdentity: c.TitleIdentity || c.InheritedTitleIdentity,
			Norm:          memrank.IsNorm(c), InheritedNorm: c.InheritedNorm,
			MemoryScope: memrank.EffectiveMemoryScope(c), RenamedFrom: c.RenamedFrom, Alt: append([]string(nil), c.Alt...), Meaning: c.Meaning,
			Issues: append([]string(nil), c.Issues...), EntryStatus: c.EntryStatus}
		if c.IsDocumentClass {
			dc.Kind = "document"
		}
		dc.Fields = append(append([]memrank.FieldSpec{}, c.InheritedSpecs...), c.FieldSpecs...)
		for _, name := range memrank.InheritableDirectives() {
			if v := memrank.EffectiveDirective(c, name); v != "" {
				if dc.Directives == nil {
					dc.Directives = map[string]string{}
				}
				dc.Directives[name] = v
			}
		}
		for use, directive := range map[string]string{"anchor": "anchor_grammar", "citation": "citation_grammar"} {
			for _, g := range memrank.GrammarNames(dc.Directives[directive]) {
				if usedAs[g] == nil {
					usedAs[g] = map[string]bool{}
				}
				usedAs[g][use] = true
			}
		}
		if dc.Norm {
			out.NormClasses = append(out.NormClasses, dc.Name)
		}
		out.Classes = append(out.Classes, dc)
	}
	sort.Strings(out.NormClasses)
	if !read.Confirmed {
		return out
	}
	if hasSection(read.Sections, memrank.SectionRelations) {
		out.Relations = memrank.EffectiveRelations(read.Relations, true, true)
		sort.Slice(out.Relations, func(i, j int) bool { return out.Relations[i].Name < out.Relations[j].Name })
	}
	for _, g := range read.Grammars {
		dg := describedGrammar{OntologyGrammar: g}
		for use := range usedAs[g.Name] {
			dg.UsedAs = append(dg.UsedAs, use)
		}
		sort.Strings(dg.UsedAs)
		out.Grammars = append(out.Grammars, dg)
	}
	for _, s := range read.Schemes {
		ds := describedScheme{OntologyScheme: s}
		for _, c := range s.Concepts {
			ds.Concepts = append(ds.Concepts, describedConcept{OntologyConcept: c})
		}
		out.Schemes = append(out.Schemes, ds)
	}
	out.SchemesOutOfForce = append([]memrank.OntologyScheme(nil), read.SchemesOutOfForce...)
	describeReview(read, &out)
	for _, m := range read.Measures {
		// A copy of its issues: the read is shared through the cache, and the group
		// check appends to the described measure.
		m.Issues = append([]string(nil), m.Issues...)
		out.Measures = append(out.Measures, m)
	}
	// Copies of each lens's slices, as for measures: the read is shared through the cache.
	for _, l := range read.Lenses {
		l.Issues, l.Anchors = append([]string(nil), l.Issues...), append([]string(nil), l.Anchors...)
		out.Lenses = append(out.Lenses, l)
	}
	if hasSection(read.Sections, memrank.SectionInstances) {
		// Matched as adoption matches them: case-insensitively, against the classes in
		// force, reported under the declared spelling.
		declared := map[string]string{}
		for _, c := range out.Classes {
			declared[strings.ToLower(c.Name)] = c.Name
		}
		for _, inst := range read.Instances {
			di := describedInstance{Name: inst.Name, Class: inst.Class, ChunkID: inst.ChunkID, EntryStatus: inst.EntryStatus,
				Alt: append([]string(nil), inst.Alt...), Issues: append([]string(nil), inst.Issues...)}
			if name, ok := declared[strings.ToLower(inst.Class)]; ok {
				di.Class, di.declaredClass = name, name
			} else if inst.Class != "" {
				di.Issues = append(di.Issues, "no declared class: @a "+inst.Class+"; it cannot be adopted")
			}
			out.Instances = append(out.Instances, di)
		}
	}
	return out
}

// describeInstanceSubjects names, for each described instance, the registry subject it
// was adopted as — only where adoption itself would trust the recorded key (instanceKey),
// the subject exists, and the caller may read it.
//
// The ontology is operator config and is described to any caller; a subject node is
// tenant DATA, so naming one takes what reading it would: the tenant grant, and read
// on the subject document under the caller's access-control rules. Without either, the
// instance is described without its subject — no id leaks, and the caller could not
// have written a statement at the node anyway.
//
// Cost: one query resolves every recorded key. A key that is not the derived one (an
// instance renamed after adoption) additionally reads that subject's fields, as adoption
// does; derived keys — the common case — read nothing more.
func (d *Document) describeInstanceSubjects(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope,
	acl *docACL, read OntologyRead, out *ontologyDescription) {
	if len(out.Instances) == 0 {
		return
	}
	if _, _, err := d.resolveScope(ctx, "tenant"); err != nil {
		return
	}
	recorded := map[string]memrank.OntologyInstance{} // instance chunk → instance
	var keys []string
	seen := map[string]bool{}
	for _, inst := range read.Instances {
		recorded[inst.ChunkID] = inst
		if inst.RegistryKey != "" && !seen[inst.RegistryKey] {
			seen[inst.RegistryKey] = true
			keys = append(keys, inst.RegistryKey)
		}
	}
	if len(keys) == 0 {
		return
	}
	unreadable := func() {
		out.Partial = true
		out.Issues = append(out.Issues, "the instances' adopted subjects could not be read; read again")
	}
	ph, args := inPlaceholders(keys)
	res, err := d.query(ctx, key,
		`SELECT m.natural_key, m.chunk_id, c.document_id FROM chunk_memory_meta m
		   JOIN chunks c ON c.deleted_at IS NULL AND c.id = m.chunk_id
		  WHERE m.natural_key IN (`+ph+`)`, args...)
	if err != nil {
		unreadable()
		return
	}
	type subject struct{ chunk, doc string }
	subjects := map[string]subject{}
	for _, row := range res.Rows {
		if len(row) >= 3 {
			subjects[asStr(row[0])] = subject{chunk: asStr(row[1]), doc: asStr(row[2])}
		}
	}
	subjectOf := func(nk string) (string, error) { return subjects[nk].chunk, nil }
	for i := range out.Instances {
		di := &out.Instances[i]
		inst, ok := recorded[di.ChunkID]
		if !ok || di.declaredClass == "" {
			continue
		}
		subjectKey, trusted := d.instanceKey(ctx, key, mscope, inst, di.declaredClass, subjectOf)
		s := subjects[subjectKey]
		if !trusted || s.chunk == "" {
			continue
		}
		if acl != nil {
			ok, err := acl.readable(ctx, s.doc)
			if err != nil {
				unreadable()
				return
			}
			if !ok {
				continue
			}
		}
		di.RegistryKey, di.SubjectChunkID = subjectKey, s.chunk
	}
}

// describeReview adds the review policy in force to a confirmed ontology's
// description, and its issues to the document's: a Review section that does not
// parse is reported here, like any other directive error, and applies nothing.
func describeReview(read OntologyRead, out *ontologyDescription) {
	var autoAssert []string
	for _, r := range out.Relations {
		if r.AutoAssert {
			autoAssert = append(autoAssert, r.Name)
		}
	}
	if read.Review == nil {
		if len(autoAssert) > 0 {
			p := memrank.ImpliedReviewPolicy(autoAssert)
			out.Review = &describedReview{ReviewPolicy: p, Applied: true}
		}
		return
	}
	p := *read.Review
	out.Review = &describedReview{ReviewPolicy: p, Applied: p.Applied()}
	for _, iss := range p.Issues {
		out.Issues = append(out.Issues, "Review: "+iss)
	}
	if !p.Applied() {
		out.Issues = append(out.Issues, "Review: the policy is not applied — every proposal waits for a person until it is fixed")
	}
	if len(autoAssert) > 0 {
		// The section is the whole policy: a kind's @auto_assert beside it
		// would be a second, hidden rule list.
		out.Issues = append(out.Issues, "Review: @auto_assert on "+strings.Join(autoAssert, ", ")+
			" is not applied — the Review section is the policy; write accept kind:<kind> method:rule:* when quotes:resolved there")
	}
}

// describeMeasureGroups checks each described measure's @acl group against the tenant's
// groups, and takes a measure naming no group of the tenant out of force.
//
// HERE, NOT IN THE READ. Groups are tenant data kept outside the ontology document: one
// created or removed moves neither the document's fingerprint nor its content version,
// so the cached read cannot hold the answer. Checked at each description instead, as
// the file plan's @acl groups are (describePolicy), so creating the missing group puts
// the measure in force without an edit. P8.2 checks the group again when it computes
// or serves a measure. When the groups cannot be read the measures are left as the
// read has them, and an issue says the group was not checked.
//
// AN OPERATOR SEES EVERY MEASURE; ANY OTHER CALLER ONLY THOSE IT MAY READ. measure
// tells a caller outside a measure's @acl group neither that it exists nor what its
// group is called (declaredReadable), so listing it here would undo that: a measure is
// listed to a non-operator only when its group is one of the tenant's and the caller
// is in it, the test declaredReadable applies (code review 2026-11-29, F-4). When the
// groups or the caller's membership cannot be read, a non-operator gets none.
func (d *Document) describeMeasureGroups(ctx context.Context, out *ontologyDescription) {
	if len(out.Measures) == 0 {
		return
	}
	operator := tools.IsOperatorPlane(ctx)
	groups := d.loadPolicyGroups(ctx)
	if groups.fault {
		const why = "the tenant's groups could not be read, so the measures' @acl groups were not checked; read again"
		out.Issues = append(out.Issues, why)
		if !operator {
			out.Measures = nil
		}
		return
	}
	var mine map[string]bool
	if !operator {
		var err error
		if mine, err = d.callerGroups(ctx, groups); err != nil {
			out.Issues = append(out.Issues, "the caller's groups could not be read, so no declared measure is listed; read again")
			out.Measures = nil
			return
		}
	}
	kept := out.Measures[:0]
	for _, m := range out.Measures {
		why := ""
		if m.ACL != "" {
			why = groups.issue(m.ACL)
		}
		if !operator && (m.ACL == "" || why != "" || !mine[m.ACL]) {
			continue
		}
		if why != "" {
			m.Issues = append(m.Issues, "@acl "+strconv.Quote(m.ACL)+" "+why)
			m.InForce = false
		}
		kept = append(kept, m)
	}
	out.Measures = kept
	if len(out.Measures) == 0 {
		out.Measures = nil
	}
}
