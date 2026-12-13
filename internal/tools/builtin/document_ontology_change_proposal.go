package builtin

// document_ontology_change_proposal.go — a proposal to CHANGE or RETIRE an entry that is
// in force (RFC GQ P4.1, D1, D12). propose_entity with change "edit" or "retire".
//
// THE SHAPE extends the whole-scheme proposal's (#2729, RFC GQ 9b C5): one proposed chunk,
// its body the filer's reason with every directive line quoted (neutraliseDirectives),
// and what the change would do as STRUCTURED, INERT data in the chunk's fields under a
// third mark beside scheme_proposal and concept_proposal:
//
//	{"change_proposal": memrank.ProposedChange{op, target, target_name, section, kind,
//	                                           name?, parent?, parent_name?, meaning?,
//	                                           sets_directives?, directives?, add_fields?,
//	                                           merge_into?, merge_into_name?, signal?,
//	                                           evidence?, filed_by?}}
//
// RFC GQ P7.9 added the last six: add_fields on a class edit (fields appended on
// accept), merge_into on a class retire (accepted by the merge job, P7.10), and the
// signal, evidence and filer an entry proposal already carries. All are omitempty, so a
// change filed without them is stored as before; a change filed in a run records its
// filer and counts toward the run's cap with the entry proposals (runProposalFiler).
//
// The chunk is filed under the target's SECTION, never under the target: the reader walks
// a proposal's children against the nearest in-force ancestor, so a proposal under its
// target would read as a proposed child of it. Its title is "<op>: <target name>", so it
// collides with no name an add proposal checks for duplicates.
//
// Inert three ways, as the scheme proposal is: the chunk is proposed, so every reader
// skips it; nothing it would change is in a body; and the target is not touched. Only an
// operator accepts, through AcceptChangeProposal (P4.2), which re-runs every check here
// against the ontology as it then stands and applies the change to the target in place.
// The operator's proposals route sends every marked chunk there (ChangeProposalMarked),
// so the generic accept — which clears the proposal's own status — can never put
// "retire: X" in force as a class named that. Rejecting is the route's ordinary reject.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const (
	changeProposalField = "change_proposal"
	// changeMaxDirectives / changeMaxDirectiveValue bound an edit's directive set.
	changeMaxDirectives      = 32
	changeMaxDirectiveValues = 64
	changeMaxDirectiveValue  = 1000
	// lockedDirective is RFC FO 3.1a's @locked (RFC GQ D5). A proposal may neither set
	// nor clear it, so it is refused here by name.
	lockedDirective = memrank.LockedDirective
)

// changeDirectives are the directives an edit may set, per kind of entry: the names each
// section's parser acts on (ParseClassBody, ParseRelationBody, ParseSchemeBody,
// ParseConceptBody, ParseInstanceBody). @section and @version on a class are absent on
// purpose: on a root child they would turn a class into a section.
var changeDirectives = map[string]map[string]bool{
	planKindClass: directiveSet("memory_scope", "identity", "norm", "identifier_pattern", "title_pattern", "definitions",
		"boilerplate", "anchor_grammar", "citation_grammar", "exclude", "renamed_from", "annotate", "alt"),
	planKindRelation: directiveSet("inverse", "domain", "range", "symmetric", "asymmetric", "irreflexive", "transitive",
		"transitive_within", "functional", "qualifiers", "discriminator", "dated", "walk", "auto_assert", "renamed_from"),
	planKindScheme:   directiveSet("ordered", "render", "domain", "projects", "origin", "source", "version", "period"),
	planKindConcept:  directiveSet("notation", "alt", "exact_match", "focus", "retention", "acl"),
	planKindInstance: directiveSet("a", "identity", "alt", "nesting"),
}

// directiveNameRe is the shape of a directive name the reader parses (bareDirectiveRe).
var directiveNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// instanceRelationDirective reports a name an instance body declares a statement with
// (@<kind> target): ParseInstanceBody reads it as a relation, with no issue. A known
// directive of another section, and @locked, are not.
func instanceRelationDirective(name string) bool {
	if !directiveNameRe.MatchString(name) || strings.EqualFold(name, lockedDirective) {
		return false
	}
	in := memrank.ParseInstanceBody("x", "@a x\n@"+name+" target")
	return len(in.Issues) == 0 && len(in.Relations) == 1 && in.Relations[0].Kind == name
}

func directiveSet(names ...string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, n := range names {
		out[n] = true
	}
	return out
}

// wantsChange reports a propose_entity call naming a change: change or entry, or
// add_fields or merge_into, which only a change carries (so without change they are
// refused, never ignored). Meaning and directives without either are an add proposal's
// structured data (RFC GQ P6.3).
func wantsChange(in docInput) bool {
	return strings.TrimSpace(in.Change) != "" || strings.TrimSpace(in.Entry) != "" ||
		len(in.AddFields) > 0 || strings.TrimSpace(in.MergeInto) != ""
}

// changeSignals are the maintain signals of RFC GQ P7 a change proposal can answer, each
// with the op it answers it by.
var changeSignals = map[string]string{
	"undeclared_field": memrank.ChangeOpEdit,
	"near_duplicate":   memrank.ChangeOpRetire,
	"unused":           memrank.ChangeOpRetire,
}

const (
	// changeMaxAddFields bounds one edit's add_fields. A starting value, not measured.
	changeMaxAddFields = 20
	changeMaxFieldName = 64
)

// addFieldTypes are the types add_fields may give a field (RFC GQ P7.9): the ones a
// value's shape can be inferred as, never a concept, ref, enum or anchor, which name
// another entry.
var addFieldTypes = directiveSet(memrank.FieldText, memrank.FieldNumber, memrank.FieldDate)

// directivesGiven reports whether the call carries a directive set: a literal null is
// none, never "clear them" ({} is that).
func directivesGiven(in docInput) bool {
	raw := bytes.TrimSpace(in.Directives)
	return len(raw) > 0 && !bytes.Equal(raw, []byte("null"))
}

// changeTarget is a change proposal's target resolved against the ontology as read.
type changeTarget struct {
	read    OntologyRead
	entries map[string]planEntry
	rows    planRows
	retired map[string]string
	entry   planEntry
}

// proposeChange files a change or retire proposal (propose_entity with change set).
func (d *Document) proposeChange(ctx context.Context, in docInput) (tools.Result, error) {
	op := strings.ToLower(strings.TrimSpace(in.Change))
	if r := checkChangeShape(op, in); r != nil {
		return *r, nil
	}
	key, mscope, err := d.ontologyTenantKey(ctx)
	if err != nil {
		return errBusiness("propose_entity: "+err.Error(), "This deployment has no SQL Memory; ask an operator to enable it."), nil
	}
	// The read, the duplicate check and the filing run under one lock per tenant
	// ontology, so two identical proposals filed at once file one. The lock is
	// in-process only: on another replica a duplicate can still land, so P4.2's accept
	// must refuse a second proposal for a target an accepted one already changed.
	unlock, err := d.editions.lock(ctx, key, "ontology_change_proposal", memrank.OntologyPath)
	if err != nil {
		return errFrom("propose_entity: "+err.Error(), err), nil
	}
	defer unlock()
	tg, mark, refusal, err := d.checkChange(ctx, key, mscope, op, in)
	if err != nil {
		return errFrom("propose_entity: "+err.Error(), err), nil
	}
	if refusal != nil {
		return refusal.res, nil
	}
	e := tg.entry
	for _, p := range tg.read.Proposals {
		if p.Change != nil && p.Status == memrank.OntologyStatusProposed && p.Change.Target == e.ChunkID && p.Change.Op == op {
			return errBusiness("propose_entity: already_proposed: an open "+op+" proposal for "+strconv.Quote(e.Name)+
				" exists ("+p.ChunkID+")", "Do not propose it again; an operator decides."), nil
		}
	}
	// Filing's own: the evidence is shown to the reviewer and the filer counts toward the
	// run's cap; neither changes what an accept writes, so an accept takes them as stored.
	ev, r, err := d.proposalEvidence(ctx, key, mscope, in.Evidence)
	if err != nil {
		return errFrom("propose_entity: "+err.Error(), err), nil
	}
	if r != nil {
		return *r, nil
	}
	mark.Evidence = ev
	if mark.FiledBy, r = runProposalFiler(ctx, tg.read); r != nil {
		return *r, nil
	}
	return d.fileChangeProposal(ctx, key, mscope, tg, mark, in.Body)
}

// changeRefusal is why a change cannot be filed, or accepted: res is the refusal as
// propose_entity answers it; locked and unavailable tell an accept which answer it is.
type changeRefusal struct {
	res         tools.Result
	locked      bool // entry_locked: the entry, or one under it, carries @locked
	unavailable bool // the ontology could not be read whole
}

// checkChange runs every check a change or retire proposal must pass against the
// ontology as it reads now: the target is an entry in force and not retired (for a
// retire, not already retired); an edit's name, parent, meaning and directives are
// valid for its section; no lock stands in the way. It returns the target and the
// change as filing records it. Filing calls it with the agent's input; accepting calls
// it with the input rebuilt from the stored mark (document_ontology_change_accept.go),
// so both run the same checks. The duplicate check is filing's own.
func (d *Document) checkChange(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, op string, in docInput) (changeTarget, memrank.ProposedChange, *changeRefusal, error) {
	var mark memrank.ProposedChange
	refuse := func(r *tools.Result) (changeTarget, memrank.ProposedChange, *changeRefusal, error) {
		return changeTarget{}, mark, &changeRefusal{res: *r}, nil
	}
	if r := checkChangeShape(op, in); r != nil {
		return refuse(r)
	}
	tg, r, err := d.resolveChangeTarget(ctx, key, mscope, in)
	if err != nil {
		return tg, mark, nil, err
	}
	if r != nil {
		return refuse(r)
	}
	e := tg.entry
	if e.Kind == planKindMeasure {
		// A measure's directives are a formula and its reading group (RFC GM 6A.9): the
		// change proposals and their accept path know none of them, and nothing would
		// check an edit's directives before an operator accepted it. An operator edits a
		// measure directly.
		res := errBusiness("propose_entity: "+strconv.Quote(e.Name)+" is a measure; a measure is changed by an operator's own edit, not by a proposal",
			"Ask an operator to edit or retire the measure in the ontology document.")
		return refuse(&res)
	}
	if e.Kind == planKindLens {
		// A lens's anchors shape every comparison its schemes make (RFC HU P4), and the
		// proposal paths know none of its directives, as for a measure.
		res := errBusiness("propose_entity: "+strconv.Quote(e.Name)+" is a lens; a lens is changed by an operator's own edit, not by a proposal",
			"Ask an operator to edit or retire the lens in the ontology document.")
		return refuse(&res)
	}
	if why := tg.retired[e.ChunkID]; why != "" {
		if op == memrank.ChangeOpRetire {
			res := errBusiness("propose_entity: already_retired: "+why+" is already retired",
				"Nothing to propose; an operator brings it back by clearing its status.")
			return refuse(&res)
		}
		return refuse(retiredNameRefusal(why))
	}
	mark = memrank.ProposedChange{Op: op, Target: e.ChunkID, TargetName: e.Name, Section: e.Section, Kind: e.Kind,
		Signal: strings.TrimSpace(in.Signal)}
	if op == memrank.ChangeOpEdit {
		if r := tg.fillEdit(&mark, in); r != nil {
			return refuse(r)
		}
	}
	if strings.TrimSpace(in.MergeInto) != "" {
		if r := tg.fillMerge(&mark, in.MergeInto); r != nil {
			return refuse(r)
		}
	}
	// A lock refuses retiring, renaming or moving the entry and any ancestor of a locked
	// one (RFC FO 3.1a), and an edit of a locked entry could clear it. A merge's survivor
	// is written to by the merge (its former name), so its lock refuses the merge too.
	ids := []string{e.ChunkID}
	if op == memrank.ChangeOpRetire || mark.Name != "" || mark.Parent != "" {
		ids = tg.rows.subtree(e.ChunkID)
	}
	if mark.MergeInto != "" {
		ids = append(ids, mark.MergeInto)
	}
	if tg.read.partial {
		return tg, mark, &changeRefusal{res: *lockReadPartial("propose_entity"), unavailable: true}, nil
	}
	if locked := lockedAmong(ids, tg.entries); locked != "" {
		res := errBusiness("propose_entity: entry_locked: "+locked+" carries @locked, so no proposal may "+op+
			" it (or an entry above it); only an operator's own edit removes the lock",
			"Ask an operator; a proposal cannot set or clear @locked.")
		return tg, mark, &changeRefusal{res: res, locked: true}, nil
	}
	return tg, mark, nil, nil
}

// checkChangeShape refuses what is malformed before anything is read.
func checkChangeShape(op string, in docInput) *tools.Result {
	refuse := func(msg, fix string) *tools.Result { r := errValidation("propose_entity: "+msg, fix); return &r }
	switch op {
	case memrank.ChangeOpEdit, memrank.ChangeOpRetire:
	case "":
		return refuse("entry, meaning and directives belong to a change proposal: pass change=\"edit\" or \"retire\"",
			"Omit them to propose a new entry.")
	default:
		return refuse("change must be \"edit\" or \"retire\", not "+strconv.Quote(in.Change), "")
	}
	if strings.TrimSpace(in.Entry) == "" {
		return refuse("entry is required: the in-force entry to "+op+", by chunk id (or name)", "")
	}
	if wantsWholeScheme(in) {
		return refuse("concepts and header describe a NEW scheme, not a change", "")
	}
	if op == memrank.ChangeOpRetire && (strings.TrimSpace(in.Name) != "" || strings.TrimSpace(in.Parent) != "" ||
		in.Meaning != nil || directivesGiven(in) || len(in.AddFields) > 0) {
		return refuse("a retire proposal names only its entry (and, for a class, merge_into); name, parent, meaning, "+
			"directives and add_fields belong to change=\"edit\"", "")
	}
	if op == memrank.ChangeOpEdit && strings.TrimSpace(in.MergeInto) != "" {
		return refuse("merge_into belongs to change=\"retire\": the merged class is retired into the survivor", "")
	}
	if sig := strings.TrimSpace(in.Signal); sig != "" {
		want, ok := changeSignals[sig]
		if !ok {
			return refuse("signal "+strconv.Quote(sig)+" is not a signal a change answers (undeclared_field for an edit; "+
				"near_duplicate or unused for a retire)", "Omit it, or pass one of those.")
		}
		if want != op {
			return refuse("signal "+sig+" is answered by change=\""+want+"\", not \""+op+"\"", "")
		}
	}
	if len(in.Body) > proposalBodyMax || (in.Meaning != nil && len(*in.Meaning) > proposalBodyMax) {
		return refuse(fmt.Sprintf("body and meaning are each at most %d bytes", proposalBodyMax), "")
	}
	return nil
}

// resolveChangeTarget reads the ontology and finds the entry the proposal names: by chunk
// id, else by name (or concept tag) within section when given. Only an entry is a
// target: the root, a section header and a proposal are refused.
func (d *Document) resolveChangeTarget(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput) (changeTarget, *tools.Result, error) {
	var tg changeTarget
	read, err := d.ontologyForKey(ctx, key, mscope, memrank.OntologyPath, nil)
	if err != nil {
		return tg, nil, err
	}
	if read.DocumentID == "" || read.RootChunkID == "" {
		r := errBusiness("propose_entity: this tenant has no ontology document yet", "")
		return tg, &r, nil
	}
	if tg.rows, err = d.planChunkRows(ctx, key, read); err != nil {
		return tg, nil, err
	}
	tg.read, tg.entries, tg.retired = read, planEntries(read), retiredEntryChunks(read)
	want := strings.TrimSpace(in.Entry)
	refuse := func(msg string) (changeTarget, *tools.Result, error) {
		r := errValidation("propose_entity: "+msg, "Pass an entry's chunk id from describe_ontology.")
		return tg, &r, nil
	}
	if want == read.RootChunkID {
		return refuse("the ontology's root is not an entry; it cannot be changed or retired by a proposal")
	}
	for kind, id := range read.SectionChunks {
		if want == id {
			return refuse("the " + kind + " section header is not an entry; it cannot be changed or retired by a proposal")
		}
	}
	if e, ok := tg.entries[want]; ok {
		tg.entry = e
		return tg, nil, nil
	}
	section := strings.ToLower(strings.TrimSpace(in.Section))
	var found []planEntry
	for _, e := range tg.entries {
		if (section == "" || e.Section == section) && (strings.EqualFold(e.Name, want) || (e.tag != "" && e.tag == want)) {
			found = append(found, e)
		}
	}
	switch len(found) {
	case 1:
		tg.entry = found[0]
		return tg, nil, nil
	case 0:
		return refuse(strconv.Quote(want) + " is not an entry in force in this tenant's ontology (a class, relation, scheme, " +
			"concept or instance; a section, the root and a proposal are not entries)")
	}
	ids := make([]string, 0, len(found))
	for _, e := range found {
		ids = append(ids, e.Kind+" "+e.ChunkID)
	}
	sort.Strings(ids)
	return refuse(strconv.Quote(want) + " names more than one entry (" + strings.Join(ids, ", ") + "); pass its chunk id")
}

// fillEdit sets an edit's changes on mark, refusing one that changes nothing or that
// would make something new use a retired or taken name or parent.
func (tg changeTarget) fillEdit(mark *memrank.ProposedChange, in docInput) *tools.Result {
	e := tg.entry
	refuse := func(msg string) *tools.Result { r := errValidation("propose_entity: "+msg, ""); return &r }
	parentID := tg.rows.parent[e.ChunkID]
	if want := strings.TrimSpace(in.Parent); want != "" {
		id, name, r := tg.resolveChangeParent(want)
		if r != nil {
			return r
		}
		if id == parentID {
			return refuse(strconv.Quote(e.Name) + " is already under that parent")
		}
		mark.Parent, mark.ParentName, parentID = id, name, id
	}
	if strings.TrimSpace(in.Name) != "" {
		// Normalised as the reader names an entry (TrimOntologyName), so the stored name is
		// the one accepting would write.
		name := memrank.TrimOntologyName(in.Name)
		if name == "" {
			return refuse("name is empty once trimmed; pass the entry's new name")
		}
		if strings.ContainsAny(name, "\r\n") || utf8.RuneCountInString(name) > ontologyPlanMaxName {
			return refuse("name is one line of at most " + strconv.Itoa(ontologyPlanMaxName) + " characters")
		}
		if name != e.Name {
			mark.Name = name
		}
	}
	// A move keeps the name, which must be free under the new parent too (a concept's
	// tag is its parent's plus its own).
	if mark.Name != "" || mark.Parent != "" {
		effective := e.Name
		if mark.Name != "" {
			effective = mark.Name
		}
		if r := tg.nameRefusal(effective, parentID, mark.Name != ""); r != nil {
			return r
		}
	}
	if in.Meaning != nil {
		m := strings.TrimSpace(*in.Meaning)
		if m == "" {
			return refuse("meaning is empty; omit it to keep the entry's meaning")
		}
		mark.Meaning = neutraliseDirectives(m)
	}
	if directivesGiven(in) {
		dirs, r := checkChangeDirectives(e.Kind, e.Name, in.Directives)
		if r != nil {
			return r
		}
		if r := tg.retiredReference(dirs); r != nil {
			return r
		}
		mark.SetsDirectives, mark.Directives = true, dirs
	}
	if len(in.AddFields) > 0 {
		fields, r := tg.checkAddFields(in.AddFields)
		if r != nil {
			return r
		}
		mark.AddFields = fields
	}
	if mark.Name == "" && mark.Parent == "" && in.Meaning == nil && !mark.SetsDirectives && len(mark.AddFields) == 0 {
		return refuse("an edit proposal changes nothing: pass a new name, parent, meaning, directives or (a class) add_fields")
	}
	return nil
}

// checkAddFields checks a class edit's add_fields and returns them as the mark stores
// them: each a field name the reader reads as one, of type text, number or date, that
// the class does not have already (its own or inherited) and the runtime does not keep
// (memrank.ReservedRootFields), each named once.
func (tg changeTarget) checkAddFields(in []memrank.ProposedField) ([]memrank.ProposedField, *tools.Result) {
	e := tg.entry
	refuse := func(msg string) ([]memrank.ProposedField, *tools.Result) {
		r := errValidation("propose_entity: add_fields: "+msg, "Pass [{name, type}] with type text, number or date.")
		return nil, &r
	}
	if e.Kind != planKindClass {
		return refuse(strconv.Quote(e.Name) + " is a " + e.Kind + "; only a class declares fields")
	}
	if len(in) > changeMaxAddFields {
		return refuse(fmt.Sprintf("at most %d fields in one proposal", changeMaxAddFields))
	}
	// The class's own fields and every ancestor's, walked up by parent name over the
	// classes as layered (seed included). The read's terms carry no resolved Inherited.
	byName := map[string]memrank.OntologyTerm{}
	for _, t := range memrank.EffectiveClasses(tg.read.Terms, true) {
		byName[strings.ToLower(t.Name)] = t
	}
	have := map[string]bool{}
	name := e.Name
	for depth := 0; name != "" && depth < 64; depth++ {
		t, ok := byName[strings.ToLower(name)]
		if !ok {
			break
		}
		for _, f := range t.Fields {
			have[strings.ToLower(f)] = true
		}
		name = t.Parent
	}
	out := make([]memrank.ProposedField, 0, len(in))
	seen := map[string]bool{}
	for _, f := range in {
		name, typ := strings.TrimSpace(f.Name), strings.ToLower(strings.TrimSpace(f.Type))
		// A name the reader reads back as this field: the first backticked token of a
		// bullet, never a directive (@), one word.
		if !directiveNameRe.MatchString(name) || utf8.RuneCountInString(name) > changeMaxFieldName {
			return refuse(strconv.Quote(f.Name) + " is not a field name (letters, digits and _, starting with a letter or _, " +
				"at most " + strconv.Itoa(changeMaxFieldName) + " characters)")
		}
		if !addFieldTypes[typ] {
			return refuse("field " + name + ": type " + strconv.Quote(f.Type) + " is not text, number or date")
		}
		if memrank.ReservedRootFields[name] || memrank.ReservedRootFields[strings.ToLower(name)] {
			return refuse("field " + name + " is kept by the runtime itself; no class declares it")
		}
		if have[strings.ToLower(name)] {
			return refuse("field_exists: " + strconv.Quote(e.Name) + " already has a field " + name + " (its own or inherited)")
		}
		if seen[strings.ToLower(name)] {
			return refuse("field " + name + " is named twice")
		}
		seen[strings.ToLower(name)] = true
		out = append(out, memrank.ProposedField{Name: name, Type: typ})
	}
	return out, nil
}

// fillMerge sets a class retire's merge_into (RFC GQ P7.9): the survivor, by chunk id or
// name, must be a class in force and not retired, other than the target, and neither it
// nor the target may have a subclass — a merge moves rows from one leaf to another
// (RFC GQ P7 4.3). Filing and accepting both run it, through checkChange.
func (tg changeTarget) fillMerge(mark *memrank.ProposedChange, want string) *tools.Result {
	e := tg.entry
	want = strings.TrimSpace(want)
	refuse := func(msg string) *tools.Result {
		r := errValidation("propose_entity: merge_into: "+msg, "Pass a leaf class in force, by chunk id or name.")
		return &r
	}
	if e.Kind != planKindClass {
		return refuse(strconv.Quote(e.Name) + " is a " + e.Kind + "; only a class is merged")
	}
	id := ""
	if s, ok := tg.entries[want]; ok && s.Kind == planKindClass {
		id = want
	} else {
		var hits []string
		for _, s := range tg.entries {
			if s.Kind == planKindClass && strings.EqualFold(s.Name, want) {
				hits = append(hits, s.ChunkID)
			}
		}
		switch len(hits) {
		case 0:
			return refuse(strconv.Quote(want) + " is not a class in force in this tenant's ontology")
		case 1:
			id = hits[0]
		default:
			return refuse(strconv.Quote(want) + " names more than one class; pass its chunk id")
		}
	}
	survivor := tg.entries[id]
	if id == e.ChunkID {
		return refuse("a class is not merged into itself")
	}
	if why := tg.retired[id]; why != "" {
		r := errEntryRetired("propose_entity", why+" (named in merge_into)")
		return &r
	}
	for _, c := range []planEntry{e, survivor} {
		if sub := tg.subclassOf(c.Name); sub != "" {
			return refuse(strconv.Quote(c.Name) + " has the subclass " + strconv.Quote(sub) + "; only a class with none is merged")
		}
	}
	mark.MergeInto, mark.MergeIntoName = id, survivor.Name
	return nil
}

// subclassOf names one class declared under class, retired or not, "" for none.
func (tg changeTarget) subclassOf(class string) string {
	for _, t := range tg.read.Terms {
		if strings.EqualFold(t.Parent, class) {
			return t.Name
		}
	}
	return ""
}

// resolveChangeParent finds an edit's new parent: the target's section header, or an
// in-force entry of its section (by chunk id, else by name or concept tag) that can hold
// it, never the target or anything under it, and never a retired entry.
func (tg changeTarget) resolveChangeParent(want string) (id, name string, refusal *tools.Result) {
	e := tg.entry
	section := tg.read.SectionChunks[e.Section]
	if section == "" && e.Section == memrank.SectionClasses {
		section = tg.read.RootChunkID
	}
	refuse := func(msg string) (string, string, *tools.Result) {
		r := errValidation("propose_entity: parent "+strconv.Quote(want)+" "+msg, "")
		return "", "", &r
	}
	id = want
	// A scheme document's root stands for its scheme (RFC GM P1.5).
	if entry, ok := tg.rows.roots[want]; ok {
		id = entry
	} else if _, ok := tg.entries[want]; !ok && want != section {
		var hits []string
		for _, p := range tg.entries {
			if p.Section == e.Section && (strings.EqualFold(p.Name, want) || (p.tag != "" && p.tag == want)) {
				hits = append(hits, p.ChunkID)
			}
		}
		if len(hits) != 1 {
			return refuse("names no single entry of the " + e.Section + " section; pass its chunk id")
		}
		id = hits[0]
	}
	inSubtree := map[string]bool{}
	for _, c := range tg.rows.subtree(e.ChunkID) {
		inSubtree[c] = true
	}
	if err := planMoveParent("propose_entity", e, id, tg.read, tg.entries, inSubtree); err != nil {
		r := errValidation(err.Error(), "")
		return "", "", &r
	}
	if why := tg.retired[id]; why != "" {
		return "", "", retiredParentRefusal(why)
	}
	// The chunk the entry is moved under: a scheme whose concepts are in a scheme
	// document takes them under that document's root. A chunk is moved only within its
	// own document, so a parent in another one is refused here, at filing.
	place := tg.rows.placeUnder(id)
	if tg.rows.doc[place] != tg.rows.doc[e.ChunkID] {
		return refuse("is in another document than the entry; an entry moves only within its own document")
	}
	return place, tg.entries[id].Name, nil
}

// nameRefusal refuses a rename to a name an entry of the same kind already has (beside
// it, for a concept, whose tag is its parent's plus its own), pointing at un-retiring
// when that entry is retired (RFC FO 3.1a).
func (tg changeTarget) nameRefusal(name, parentID string, renamed bool) *tools.Result {
	e := tg.entry
	if e.Kind == planKindRelation && renamed {
		if iss := memrank.RelationNameIssue(name); iss != "" || memrank.IsReservedRelation(name) {
			r := errValidation("propose_entity: "+strconv.Quote(name)+" is not a name a relation kind can take "+iss, "")
			return &r
		}
		for _, s := range memrank.SeedRelations() {
			if s.Name == name {
				r := errBusiness("propose_entity: "+name+" is a standard relation kind and already valid",
					"Use it as it is; an operator can adopt it to list it to agents.")
				return &r
			}
		}
	}
	same := func(a, b string) bool { return strings.EqualFold(a, b) }
	if e.Kind == planKindConcept || e.Kind == planKindScheme {
		same = func(a, b string) bool { return memrank.MirrorSegment(a) == memrank.MirrorSegment(b) }
	}
	for _, o := range tg.entries {
		if o.ChunkID == e.ChunkID || o.Kind != e.Kind || !same(o.Name, name) {
			continue
		}
		if e.Kind == planKindConcept && tg.rows.parent[o.ChunkID] != parentID {
			continue
		}
		if why := tg.retired[o.ChunkID]; why != "" {
			return retiredNameRefusal(why)
		}
		r := errBusiness("propose_entity: the "+e.Kind+" "+strconv.Quote(o.Name)+" is already in force under that name",
			"Pick another name.")
		return &r
	}
	return nil
}

// retiredReference refuses a directive set that names a retired entry: a relation's
// domain, range or inverse, a scheme's @projects, an instance's @a. Each is read with the
// section's own parser, so what is checked is what the reader would take.
func (tg changeTarget) retiredReference(dirs []memrank.ProposedDirective) *tools.Result {
	body, read := directiveLines(dirs), tg.read
	var classes []string
	switch tg.entry.Kind {
	case planKindRelation:
		rel := memrank.ParseRelationBody(tg.entry.Name, body)
		classes = append(append(classes, rel.Domain...), rel.Range...)
		for _, r := range read.Relations {
			if rel.Inverse != "" && r.Name == rel.Inverse && r.EntryStatus != "" {
				res := errEntryRetired("propose_entity", "the relation kind "+strconv.Quote(r.Name)+" (named in @inverse)")
				return &res
			}
		}
	case planKindScheme:
		return retiredProjectsRefusal(read, memrank.ParseSchemeBody(tg.entry.Name, body).Projects)
	case planKindInstance:
		classes = append(classes, memrank.ParseInstanceBody(tg.entry.Name, body).Class)
	}
	for _, c := range classes {
		if t, ok := retiredClassNamed(read, c); ok {
			res := errEntryRetired("propose_entity", "the class "+strconv.Quote(t.Name)+" (named in a directive)")
			return &res
		}
	}
	return nil
}

// checkChangeDirectives decodes an edit's directive set — {name: value | true | [values]}
// — and checks it with the parser of the entry's section: only that section's directives,
// one line each, and no value the parser reports as unusable. Returned in name order.
func checkChangeDirectives(kind, entryName string, raw json.RawMessage) ([]memrank.ProposedDirective, *tools.Result) {
	refuse := func(msg string) ([]memrank.ProposedDirective, *tools.Result) {
		r := errValidation("propose_entity: directives: "+msg,
			"Pass an object of directive name to value: a string, true for a flag, or a list for a repeated directive.")
		return nil, &r
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return refuse("not an object")
	}
	if len(m) > changeMaxDirectives {
		return refuse(fmt.Sprintf("at most %d directives", changeMaxDirectives))
	}
	allowed := changeDirectives[kind]
	var out []memrank.ProposedDirective
	for rawName, v := range m {
		name := strings.TrimPrefix(strings.TrimSpace(rawName), "@")
		if strings.EqualFold(name, lockedDirective) {
			return refuse("@locked cannot be set or cleared by a proposal (RFC FO 3.1a); only an operator's own edit does that")
		}
		if !allowed[name] && !(kind == planKindInstance && instanceRelationDirective(name)) {
			return refuse("@" + name + " is not a directive a " + kind + " takes (" + strings.Join(directiveNames(allowed), ", ") + ")")
		}
		values, err := directiveValues(v)
		if err != nil {
			return refuse("@" + name + ": " + err.Error())
		}
		if len(out)+len(values) > changeMaxDirectiveValues {
			return refuse(fmt.Sprintf("at most %d values in all", changeMaxDirectiveValues))
		}
		for _, val := range values {
			out = append(out, memrank.ProposedDirective{Name: name, Value: val})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if enc, _ := json.Marshal(out); len(enc) > proposalBodyMax {
		return refuse(fmt.Sprintf("the set is %d bytes encoded, over the %d-byte limit", len(enc), proposalBodyMax))
	}
	if issues := changeDirectiveIssues(kind, entryName, directiveLines(out)); len(issues) > 0 {
		return refuse(strings.Join(issues, "; "))
	}
	return out, nil
}

// directiveValues decodes one directive's value: a string, true (a flag; false sets
// nothing), or a list of strings for a directive that repeats. Each is one line.
func directiveValues(v json.RawMessage) ([]string, error) {
	var flag bool
	if json.Unmarshal(v, &flag) == nil {
		if flag {
			return []string{""}, nil
		}
		return nil, nil
	}
	var one string
	var many []string
	switch {
	case json.Unmarshal(v, &one) == nil:
		many = []string{one}
	case json.Unmarshal(v, &many) == nil:
	default:
		return nil, errors.New("a value is a string, true, or a list of strings")
	}
	for i, s := range many {
		s = strings.TrimSpace(s)
		if strings.ContainsAny(s, "\r\n") || utf8.RuneCountInString(s) > changeMaxDirectiveValue {
			return nil, fmt.Errorf("each value is one line of at most %d characters", changeMaxDirectiveValue)
		}
		many[i] = s
	}
	return many, nil
}

// directiveLines renders directives as the bare lines an entry's body declares them in.
func directiveLines(ds []memrank.ProposedDirective) string {
	lines := make([]string, 0, len(ds))
	for _, dir := range ds {
		lines = append(lines, strings.TrimSpace("@"+dir.Name+" "+dir.Value))
	}
	return strings.Join(lines, "\n")
}

// changeDirectiveIssues is what the section's own parser reports of body.
func changeDirectiveIssues(kind, name, body string) []string {
	switch kind {
	case planKindClass:
		decl := memrank.ParseClassBody(body)
		if decl.MemoryScopeIssue != "" {
			return append(decl.Issues, decl.MemoryScopeIssue)
		}
		return decl.Issues
	case planKindRelation:
		return memrank.ParseRelationBody(name, body).Issues
	case planKindScheme:
		return memrank.ParseSchemeBody(name, body).Issues
	case planKindConcept:
		return memrank.ParseConceptBody(name, name, []string{name}, body).Issues
	case planKindInstance:
		return memrank.ParseInstanceBody(name, body).Issues
	}
	return []string{"no directives are known for a " + kind}
}

func directiveNames(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// lockedAmong is the quoted name of the first entry of ids that carries @locked, "" for
// none. A proposal or rejection under the entry is not an entry: its text locks nothing.
func lockedAmong(ids []string, entries map[string]planEntry) string {
	if locked := lockedIn(ids, entries); len(locked) > 0 {
		return strconv.Quote(locked[0].Name)
	}
	return ""
}

// fileChangeProposal writes the proposal chunk under the target's section header, or
// under the root of the scheme document the target is kept in (changeProposalHome).
func (d *Document) fileChangeProposal(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope,
	tg changeTarget, mark memrank.ProposedChange, reason string) (tools.Result, error) {
	docID, parent := tg.changeProposalHome(mark)
	if docID == "" {
		return errBusiness("propose_entity: the scheme document holding "+strconv.Quote(mark.TargetName)+
			" could not be found; read the ontology again", ""), nil
	}
	fields, _ := json.Marshal(map[string]any{changeProposalField: mark})
	title := mark.Op + ": " + mark.TargetName
	id, err := d.createProposalChunk(ctx, key, mscope, docID, parent, title, reason, fields)
	if err != nil {
		return errFrom("propose_entity: "+err.Error(), err), nil
	}
	return jsonResult(map[string]any{
		"proposed":  title,
		"chunk_id":  id,
		"parent_id": parent,
		"change":    mark,
		"note": "Filed as a suggestion, not in force: nothing changes for " + strconv.Quote(mark.TargetName) +
			" or any run until an operator accepts it.",
	})
}

// withChangeMarks sets Change on each proposal carrying a change_proposal mark, read from
// its chunk's fields.
func withChangeMarks(ps []memrank.OntologyProposal, chunkOf func(string) chunkBody) []memrank.OntologyProposal {
	for i := range ps {
		var ch memrank.ProposedChange
		if proposalMark(chunkOf(ps[i].ChunkID).Fields, changeProposalField, &ch) {
			ps[i].Change = &ch
		}
	}
	return ps
}

// proposalMarkIn names the first proposal mark key present in fields, "" for none.
// Fields that are not an object carry none.
func proposalMarkIn(fields json.RawMessage) string {
	var m map[string]json.RawMessage
	if len(fields) == 0 || json.Unmarshal(fields, &m) != nil {
		return ""
	}
	for _, k := range []string{changeProposalField, schemeProposalField, conceptProposalField, entryProposalField, schemeImportField} {
		if _, ok := m[k]; ok {
			return k
		}
	}
	return ""
}

// ChangeProposalMarked reports whether chunkID's fields carry a change_proposal mark at
// all — readable or not, so a mark edited into garbage still counts. For the operator's
// proposals route, which must not accept one by clearing its status (see the file
// comment).
func (d *Document) ChangeProposalMarked(ctx context.Context, scope, chunkID string) (bool, error) {
	key, mscope, err := d.resolveScope(ctx, scope)
	if err != nil {
		return false, err
	}
	b, err := d.readBody(ctx, mscope, key, chunkID)
	if err != nil {
		return false, err
	}
	var m map[string]json.RawMessage
	if len(b.Fields) == 0 || json.Unmarshal(b.Fields, &m) != nil {
		return false, nil
	}
	_, ok := m[changeProposalField]
	return ok, nil
}
