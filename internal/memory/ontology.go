package memory

// ontology.go — the layered entity-tier ontology (RFC BL P4c PR 3).
//
// The effective ontology is `base seed ⊕ tenant layer`, and the tenant layer only
// counts once the operator has CONFIRMED it. Until then a tenant runs on the seed
// alone, which means provisioning the document changes nothing on its own — the
// operator's flip is what activates it.
//
// That document-level gate replaced a per-term propose/approve queue during
// design, and the reason is worth keeping: a queue accumulates `pending` terms and
// the effective ontology silently stops growing, so the failure mode is invisible.
// A single draft→confirmed flip cannot rot that way — before it, nothing changed;
// after it, everything the operator wrote applies.

import (
	_ "embed"
	"encoding/json"
	"regexp"
	"sort"
	"strings"
)

//go:embed templates/ontology.md
var ontologyTemplate string

// OntologyTemplate returns the import_md-shaped Markdown used to seed a tenant's
// ontology document. Compile-time constant, so provisioning is deterministic.
//
// It ships with THREE worked examples rather than a blank page: an operator
// editing `project`, `incident` and `constraint` into their own vocabulary starts
// from something that already reads correctly, and the difference between a
// feature people fill in and one they leave empty is usually whether the first
// screen shows them the shape.
func OntologyTemplate() string { return ontologyTemplate }

// OntologyPath is the canonical Path-tree location, in the TENANT scope, of the
// operator-editable ontology document.
const OntologyPath = "/memory/ontology"

// EntitiesPath is where a scope's entity graph and remembered facts are filed.
const EntitiesPath = "/memory/entities"

// IsReservedTenantPath reports whether canonical (a normalized Path-tree path) is a
// name the runtime finds a tenant-wide document by: the ontology, the shared entity
// document, and the deployment context composed into every run's prompt. In the
// TENANT scope only the operator may create, rename or remove these names; an agent
// that could would decide what every run in the tenant reads (RFC FY Part C).
//
// Kept here, beside the constants, so a new authority path cannot be added without
// passing the place that decides who may move it.
func IsReservedTenantPath(canonical string) bool {
	switch canonical {
	case OntologyPath, EntitiesPath, TenantRootPath:
		return true
	}
	return false
}

// ReservedTenantPaths lists IsReservedTenantPath's names, for a check over a subtree.
func ReservedTenantPaths() []string {
	return []string{OntologyPath, EntitiesPath, TenantRootPath}
}

// OntologyTitle MUST match the template's first heading — import_md makes the
// first heading the root chunk and the document title.
const OntologyTitle = "Tenant Ontology"

// OntologyConfirmedStatus is the root-chunk status that ACTIVATES the tenant
// layer. Any other value (including the provisioned default, `draft`) leaves the
// tenant running on the base seed alone.
const OntologyConfirmedStatus = "confirmed"

// OntologyDraftStatus is what a freshly provisioned document carries.
const OntologyDraftStatus = "draft"

// OntologyTerm is one type in the ontology: a name plus the fields an instance of
// it carries.
type OntologyTerm struct {
	Name   string   `json:"name"`
	Fields []string `json:"fields"`
	// Source is "base" for a seed term and "tenant" for one the operator added or
	// overrode. Reported so a reader can tell which half of the layering they are
	// looking at without diffing against the seed.
	Source string `json:"source"`
	// Inherited holds the field names this type gets from its ancestors, nearest
	// ancestor last, with anything the type redeclares removed (most specific wins,
	// the same rule as the tenant-over-seed layer).
	//
	// SEPARATE from Fields rather than merged into it, because two readers want
	// different things: the prompt wants the complete set, and the operator panel has
	// to show which fields a subclass actually declared. Merging would make the
	// panel's "this deployment defines" column claim fields nobody wrote there.
	Inherited []string `json:"inherited,omitempty"`
	// NameIssue is an operator-facing advisory about the name itself — spaces, capitals,
	// odd characters. Advisory only: the type is fully in force. Per-TERM rather than a
	// document-level note so the panel can point at the offender instead of asking the
	// operator to find it.
	NameIssue string `json:"name_issue,omitempty"`
	// Parent is the NAME of the entity this one subclasses, or "" for a root
	// (RFC BZ). A name rather than a chunk id because the ontology is consumed by
	// name everywhere downstream — the prompt, the stored fact's type, the retrieval
	// filter — and an id would have to be resolved back to a name at each of them.
	//
	// Seed terms are always roots: the seed lives in Go and has no chunks to nest
	// beneath, so subclassing a standard type means overriding it as a root chunk and
	// nesting under your own copy (RFC BZ §10.1).
	Parent string `json:"parent,omitempty"`
	// MemoryScope is the memory partition that facts ABOUT this kind of thing belong
	// in — "user" or "tenant" — as declared on this type, or "" when it declares
	// nothing.
	//
	// WHY IT LIVES HERE. Organisation knowledge ("releases need two approvals") has
	// nowhere good to live: written to one user's scope it is invisible to everyone
	// else, and copied to each of them it has N places to be corrected. Deciding
	// per-FACT means a model judgement in front of every write, thousands of chances
	// to put a personal fact in front of the whole tenant. Deciding per-TYPE makes it
	// operator config instead: a handful of declarations, authored once, versioned in
	// the ontology document, and reviewable on one screen.
	//
	// EMPTY IS THE DEFAULT AND MEANS "DO NOT ROUTE". A type that declares nothing
	// leaves its facts exactly where they are written today. Nothing is promoted
	// because a type was left alone, so an ontology nobody edits behaves as it always
	// did — and the same is true of the seed terms, which deliberately declare none.
	MemoryScope string `json:"memory_scope,omitempty"`
	// MemoryScopeInherited is the scope resolved from the nearest ancestor that
	// declares one, or "" when no ancestor does.
	//
	// SEPARATE from MemoryScope for the same reason Inherited is separate from Fields:
	// the operator panel has to be able to say which type actually declared it. A
	// subclass showing an inherited scope as its own would make the panel claim a
	// declaration nobody wrote. Consumers want EffectiveMemoryScope.
	MemoryScopeInherited string `json:"memory_scope_inherited,omitempty"`
	// MemoryScopeIssue is an operator-facing advisory when the declared value is not
	// one this can route to.
	//
	// The type stays fully in force and its scope stays UNSET — an unusable value must
	// never be guessed into a real one, because the wrong guess is "tenant" and its
	// blast radius is every user. Advisory rather than fatal, matching the rest of this
	// parser: an ontology that dropped a type over a typo'd directive would be worse
	// than one that ignores the directive and says so.
	MemoryScopeIssue string `json:"memory_scope_issue,omitempty"`

	// --- RFC FO P1a: typed classes. Every field below is omitempty. FieldSpecs is filled
	// for any class with fields (an untyped field is `text`), and the directives in
	// either spelling are honoured in any document; IsDocumentClass needs a classes
	// section. None of it reaches the extraction prompt except through the unchanged
	// Fields/Inherited.

	// FieldSpecs is Fields with types and flags (ParseOntologyFieldSpecs). Fields stays
	// the name list the prompt renders from; the two are parsed from the same bullets.
	FieldSpecs []FieldSpec `json:"field_specs,omitempty"`
	// InheritedSpecs mirrors Inherited for typed fields, and is separate from FieldSpecs
	// for the same reason: the panel shows what a subclass declared.
	InheritedSpecs []FieldSpec `json:"inherited_specs,omitempty"`
	// TitleIdentity is the bare @identity directive on a class: its title is its
	// identity (sugar for `title text @identity`). InheritedTitleIdentity is the same,
	// resolved from an ancestor.
	TitleIdentity          bool `json:"title_identity,omitempty"`
	InheritedTitleIdentity bool `json:"inherited_title_identity,omitempty"`
	// Norm is the bare @norm directive on a document class: its documents are the
	// tenant's norms — the rules other documents are measured against — so the links
	// agent compares a document's statements with them by default. InheritedNorm is the
	// same, from an ancestor: a subclass of a norm is a norm. Consumers read IsNorm.
	Norm          bool `json:"norm,omitempty"`
	InheritedNorm bool `json:"inherited_norm,omitempty"`
	// IsDocumentClass marks `Document` and its descendants: they govern documents.type
	// and are never rendered into the extraction prompt. Set only for terms read from a
	// `@section classes` section (and the seed), so a flat ontology's entity type that
	// happens to be called "document" keeps behaving as the entity type it always was.
	IsDocumentClass bool `json:"document_class,omitempty"`
	// Class directives, as declared on THIS class. Inheritance of the same is resolved
	// into InheritedDirectives; consumers read EffectiveDirective.
	//
	// Definitions is a pattern over chunk titles: in a document of this class, a chunk
	// whose title matches it, and every chunk under that one, is a definitions passage —
	// where the document says what its terms mean, as against where it uses them.
	//
	// Boilerplate is a pattern over paragraphs: in a document of this class, a paragraph
	// it matches is text no relation should be drawn from — an amendment instruction, an
	// effective-date clause, a review or ownership line. Several @boilerplate lines are
	// joined as alternatives.
	IdentifierPattern string   `json:"identifier_pattern,omitempty"`
	TitlePattern      string   `json:"title_pattern,omitempty"`
	AnchorGrammar     string   `json:"anchor_grammar,omitempty"`
	CitationGrammar   string   `json:"citation_grammar,omitempty"`
	Definitions       string   `json:"definitions,omitempty"`
	Boilerplate       string   `json:"boilerplate,omitempty"`
	Exclude           []string `json:"exclude,omitempty"`
	// Meaning is the first prose line of the class's entry: what a thing of this
	// class is. Shown to the model that annotates one.
	Meaning string `json:"meaning,omitempty"`
	// Annotate is the slots an annotation of a document of this class fills, as
	// one "a; b; c" list: what such a document is expected to state.
	Annotate    string `json:"annotate,omitempty"`
	RenamedFrom string `json:"renamed_from,omitempty"`
	// Alt is the class's own other names (@alt), as a concept's: never inherited, since
	// a subclass's documents are not called by its parent's names.
	Alt []string `json:"alt,omitempty"`
	// InheritedDirectives holds the class directives this class gets from its nearest
	// declaring ancestor, keyed by directive name (Exclude joined with ", ").
	InheritedDirectives map[string]string `json:"inherited_directives,omitempty"`
	// Issues are operator-facing advisories about this class's declarations — an
	// unknown directive, a pattern that does not compile. Advisory only: the class is in
	// force.
	Issues []string `json:"issues,omitempty"`
	// EntryStatus is "retired" for a retired class (OntologyStatusRetired), "" for a
	// live one. Named apart from `retired`, which already names a superseded fact in
	// read results.
	EntryStatus string `json:"entry_status,omitempty"`
	// Locked: the class's body carries @locked (RFC FO 3.1a).
	Locked bool `json:"locked,omitempty"`
	// ChunkID is the class's own chunk in the tenant ontology ("" for a seed class).
	// Not serialised: the wire names a class's chunk through class_chunks, by name;
	// this tells apart two in-force classes that share a name.
	ChunkID string `json:"-"`
}

// inheritableDirectives are the class directives a subclass takes from its ancestors
// when it declares none of its own (nearest ancestor wins, as for memory_scope).
var inheritableDirectives = []string{"identifier_pattern", "title_pattern", "anchor_grammar", "citation_grammar", "definitions", "boilerplate", "exclude", "annotate"}

// InheritableDirectives lists the class directives EffectiveDirective resolves, in a
// stable order. A copy: callers may not reorder the package's list.
func InheritableDirectives() []string {
	return append([]string(nil), inheritableDirectives...)
}

// declaredDirective returns the value a class declares itself for an inheritable
// directive, or "".
func declaredDirective(t OntologyTerm, name string) string {
	switch name {
	case "identifier_pattern":
		return t.IdentifierPattern
	case "title_pattern":
		return t.TitlePattern
	case "anchor_grammar":
		return t.AnchorGrammar
	case "citation_grammar":
		return t.CitationGrammar
	case "definitions":
		return t.Definitions
	case "boilerplate":
		return t.Boilerplate
	case "exclude":
		return strings.Join(t.Exclude, ", ")
	case "annotate":
		return t.Annotate
	}
	return ""
}

// EffectiveDirective is a class directive as a consumer should see it: declared, else
// inherited, else "".
func EffectiveDirective(t OntologyTerm, name string) string {
	if v := declaredDirective(t, name); v != "" {
		return v
	}
	return t.InheritedDirectives[name]
}

// BaseSeedOntology is the ontology every tenant starts with: POLE+O — person,
// object, location, event, organization — plus the two the memory tier itself
// needs, `preference` and `fact`.
//
// POLE+O is borrowed rather than invented. It is the schema intelligence analysts
// have used for decades because those five cover most of what one says about the
// world, and a tenant that never edits this file still gets something usable.
//
// Returned as a fresh slice each call: a shared package-level slice would let one
// caller's append or sort reorder every other caller's ontology.
func BaseSeedOntology() []OntologyTerm {
	return []OntologyTerm{
		{Name: "person", Fields: []string{"name", "role", "aliases"}, Source: "base"},
		{Name: "object", Fields: []string{"name", "kind", "identifier"}, Source: "base"},
		{Name: "location", Fields: []string{"name", "kind", "region"}, Source: "base"},
		{Name: "event", Fields: []string{"name", "occurred_at", "participants"}, Source: "base"},
		{Name: "organization", Fields: []string{"name", "kind", "domain"}, Source: "base"},
		// The memory tier's own two. `preference` carries a confidence because a
		// preference is inferred more often than stated; `fact` is the subject /
		// predicate / object triple the natural key for a fact is built from.
		{Name: "preference", Fields: []string{"category", "statement", "context", "confidence"}, Source: "base"},
		{Name: "fact", Fields: []string{"subject", "predicate", "object"}, Source: "base"},
	}
}

// EffectiveOntology layers a tenant's terms over the base seed.
//
// tenantConfirmed is the gate: when false the tenant's terms are DISCARDED and the
// result is the seed alone. That is the whole point of the draft state — a
// half-written ontology must not steer extraction just because it exists on disk.
//
// A tenant term with a seed term's name OVERRIDES it (same name, tenant fields),
// rather than merging field lists. Merging would produce a type the operator never
// wrote and could not remove a field from; overriding means what the document says
// is what applies.
//
// The result is sorted by name so materialization and prompt rendering are stable
// — an ontology that reordered between runs would churn the system prompt and cost
// a provider prompt-cache hit on every call.
func EffectiveOntology(tenantTerms []OntologyTerm, tenantConfirmed bool) []OntologyTerm {
	byName := make(map[string]OntologyTerm, len(tenantTerms)+8)
	for _, t := range BaseSeedOntology() {
		byName[t.Name] = t
	}
	if tenantConfirmed {
		for _, t := range tenantTerms {
			if t.Name == "" {
				continue
			}
			t.Source = "tenant"
			byName[t.Name] = t
		}
	}
	out := make([]OntologyTerm, 0, len(byName))
	for _, t := range byName {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	// Pinned roots are re-rooted BEFORE inheritance, so a wrongly-nested tier type does
	// not also inherit a domain type's fields on its way through.
	out, _ = EnforcePinnedRoots(out)
	// AFTER layering, so a subclass inherits what its parent effectively HAS — if the
	// parent overrode a standard type, the child gets the override, not the seed.
	return ResolveInheritance(out)
}

// FieldsJSON renders a term's fields for the chunk_types row. define_type stores
// fields as an opaque JSON string, so the shape here is what a later reader gets.
func (t OntologyTerm) FieldsJSON() string {
	if len(t.Fields) == 0 {
		return "[]"
	}
	b, err := json.Marshal(t.Fields)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// RenderOntology composes the {{memory:ontology}} body: the effective terms as a
// compact list an extractor can apply.
//
// UNFRAMED at the injection site (see trustedVariants) because this is a schema
// the model is meant to USE, not accumulated content it should distrust — the same
// reasoning as the consolidation bands. What makes that safe is that every term
// name and field reaching here has passed through the ontology document, which is
// tenant-operator-authored and confirmed by hand.
//
// HOUSE RULE: model-visible text — no internal RFC citations.
func RenderOntology(terms []OntologyTerm, tenantConfirmed bool) string {
	// Document classes govern documents.type; they are not things memory records facts
	// about, and keeping them out is what keeps the seed-only and flat renders
	// byte-identical now that a `Document` seed exists (RFC FO decision 10b.2).
	// A retired class is closed to new writes, so the extractor is not told about it.
	// With nothing retired the slice is passed through untouched and the render is
	// byte-identical.
	terms = withoutRetiredTerms(entityTermsOnly(terms))
	if len(terms) == 0 {
		return ""
	}
	b := "# Entity types\n\n" +
		"When you record an entity or a fact, use one of these types and fill the fields it lists.\n\n"
	// A HIERARCHY CHANGES THE PROMPT; a flat ontology does not. Rendered flat, the
	// output below is byte-identical to what it was before subclasses existed, so a
	// deployment that never nests sees no prompt drift, no cache invalidation, and no
	// need to re-baseline its extraction results.
	if !hasHierarchy(terms) {
		for _, t := range terms {
			b += "- **" + t.Name + "**"
			if len(t.Fields) > 0 {
				b += " — " + joinComma(t.Fields)
			}
			b += "\n"
		}
	} else {
		b += renderOntologyTree(terms)
		// Without this sentence the subclasses go unused. Handed a ladder, a model
		// tends to sit at the top of it and answer `event` where `incident` was
		// available — a capability with no caller, which is the failure this
		// subsystem has already shipped twice.
		b += "\nA type indented under another is a more specific kind of it and lists " +
			"every field it inherits. Use the MOST SPECIFIC type that fits what you are " +
			"recording; fall back to the general one only when no subtype applies.\n"
	}
	if !tenantConfirmed {
		// Said plainly because the difference is invisible otherwise: an operator
		// who edited the document and did not confirm it would see their terms
		// missing here with no explanation.
		b += "\nThese are the standard types. This deployment has not confirmed any " +
			"additions of its own, so use these as they are.\n"
	}
	return b
}

// EntityTermsOnly is the entity half of a class list — what an agent is told about —
// with document classes dropped.
func EntityTermsOnly(terms []OntologyTerm) []OntologyTerm { return entityTermsOnly(terms) }

// entityTermsOnly drops document classes, returning the input slice untouched when
// there are none (the common case allocates nothing).
func entityTermsOnly(terms []OntologyTerm) []OntologyTerm {
	n := 0
	for _, t := range terms {
		if t.IsDocumentClass {
			n++
		}
	}
	if n == 0 {
		return terms
	}
	out := make([]OntologyTerm, 0, len(terms)-n)
	for _, t := range terms {
		if !t.IsDocumentClass {
			out = append(out, t)
		}
	}
	return out
}

// withoutRetiredTerms drops retired classes, returning the input slice untouched when
// there are none.
func withoutRetiredTerms(terms []OntologyTerm) []OntologyTerm {
	n := 0
	for _, t := range terms {
		if t.EntryStatus != "" {
			n++
		}
	}
	if n == 0 {
		return terms
	}
	out := make([]OntologyTerm, 0, len(terms)-n)
	for _, t := range terms {
		if t.EntryStatus == "" {
			out = append(out, t)
		}
	}
	return out
}

func joinComma(ss []string) string {
	out := ""
	for i, s := range ss {
		if i > 0 {
			out += ", "
		}
		out += s
	}
	return out
}

// PinnedOntologyRoots are the memory tier's own structural types, which a tenant may
// not re-parent (RFC BZ §10.3, decided here rather than left to discovery).
//
// They may still be SUBCLASSED — `dietary-preference` under `preference` is a good idea
// and stays legal. What is refused is giving them a parent, because that inverts the
// tier: make `preference` a subclass of some domain type and, with subtype-expanded
// retrieval, a query for that domain type starts sweeping in every preference the user
// ever expressed. The tier stops meaning what every other surface assumes it means.
//
// Enforced by clearing the parent rather than by rejecting the document, so an operator
// who nests one by accident loses the nesting and keeps their ontology. The panel says
// what happened; silence would leave them believing it took.
func PinnedOntologyRoots() []string { return []string{"preference", "fact"} }

// EnforcePinnedRoots clears the parent of any pinned root and reports which were
// re-rooted, so the caller can tell the operator rather than let them discover it.
func EnforcePinnedRoots(terms []OntologyTerm) ([]OntologyTerm, []string) {
	pinned := map[string]bool{}
	for _, n := range PinnedOntologyRoots() {
		pinned[n] = true
	}
	var rerooted []string
	out := make([]OntologyTerm, 0, len(terms))
	for _, t := range terms {
		if t.Parent != "" && pinned[strings.ToLower(t.Name)] {
			rerooted = append(rerooted, t.Name)
			t.Parent = ""
		}
		out = append(out, t)
	}
	return out, rerooted
}

// ontologyNameRe is the identifier shape an entity name should take.
//
// Capitals are allowed (RFC FO decision 10b.4): class names like NormativeAct are the
// convention the RFC's own examples and the standards it borrows from use, and names
// are matched case-insensitively, so a capital costs nothing a lowercase name would not.
var ontologyNameRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_-]*[A-Za-z0-9])?$`)

// OntologyNameIssue returns an operator-facing warning when a name is awkward as a type,
// or "" when it is fine (RFC BZ §10.2).
//
// WARN, NEVER NORMALISE, and never reject. Any free-text heading is a legal type name
// today, so rewriting or refusing one would silently change — or break — an ontology that
// already works, and a name is a fact's natural key: normalising `Notes on naming` into
// `notes-on-naming` after facts were stored under the old spelling splits the type in
// half. The cost of a bad name is friction in a prompt, not corruption, so the right
// response is to point at it.
//
// Deliberately not applied to the seed: its names are already in this shape, and a
// warning on a name the operator cannot edit is noise.
func OntologyNameIssue(name string) string {
	n := strings.TrimSpace(name)
	if n == "" || ontologyNameRe.MatchString(n) {
		return ""
	}
	switch {
	case strings.ContainsAny(n, " \t"):
		return "contains spaces — a type name is used inside a prompt and as part of a " +
			"fact's key, where a phrase reads as prose rather than as a type. Prefer " +
			"lowercase words joined by - or _."
	default:
		return "has characters outside a-z, 0-9, - and _, which are awkward in a prompt " +
			"and in a fact's key."
	}
}

// ResolveInheritance fills each term's Inherited from its ancestors.
//
// A subclass inherits its parent's fields and adds its own: `incident` under `event`
// carries `occurred_at` without restating it. An inherited field cannot be REMOVED,
// and that is correct rather than a limitation — a subclass lacking its parent's field
// is not a subclass, and an operator who wants a type without those fields wants a
// sibling. (Removal is available on the other axis: a tenant term REPLACES a same-named
// seed term wholesale.)
//
// Bounded against a cycle even though the chunk tree cannot produce one. This runs on
// every prompt render, so an unbounded walk over caller-supplied terms would turn a
// malformed input into a hung request rather than a wrong answer.
func ResolveInheritance(terms []OntologyTerm) []OntologyTerm {
	byName := make(map[string]OntologyTerm, len(terms))
	for _, t := range terms {
		byName[t.Name] = t
	}
	memo := make(map[string][]string, len(terms))
	var resolve func(name string, seen map[string]bool) []string
	resolve = func(name string, seen map[string]bool) []string {
		if got, ok := memo[name]; ok {
			return got
		}
		t, ok := byName[name]
		// A dangling parent yields nothing rather than an error: the name came from a
		// chunk title, and a typo should cost the operator their inheritance, not the
		// whole ontology.
		if !ok || t.Parent == "" || seen[name] {
			return nil
		}
		seen[name] = true
		parent, ok := byName[t.Parent]
		if !ok {
			return nil
		}
		// Ancestor-first: the general fields (a name, a timestamp) read ahead of the
		// specific ones, which is also the order a model fills them in.
		chain := append(append([]string{}, resolve(t.Parent, seen)...), parent.Fields...)
		declared := make(map[string]bool, len(t.Fields))
		for _, f := range t.Fields {
			declared[f] = true
		}
		out := make([]string, 0, len(chain))
		emitted := make(map[string]bool, len(chain))
		for _, f := range chain {
			if declared[f] || emitted[f] {
				continue
			}
			emitted[f] = true
			out = append(out, f)
		}
		memo[name] = out
		return out
	}
	// Scope inherits by the same rule as fields — declared beats inherited, nearest
	// ancestor wins — so an operator declares `organization → tenant` once and every
	// kind of organization follows. Resolved into its own field rather than folded into
	// MemoryScope so the panel can still name the type that declared it.
	//
	// An INVALID declaration does not block inheritance: the type's own scope is unset
	// (with an advisory), so it falls through to its ancestor's, which is the same thing
	// that happens when it declares nothing. Honouring a broken directive by routing
	// nowhere would be a silent third behaviour.
	scopeMemo := make(map[string]string, len(terms))
	var resolveScope func(name string, seen map[string]bool) string
	resolveScope = func(name string, seen map[string]bool) string {
		if got, ok := scopeMemo[name]; ok {
			return got
		}
		t, ok := byName[name]
		if !ok || t.Parent == "" || seen[name] {
			return ""
		}
		seen[name] = true
		parent, ok := byName[t.Parent]
		if !ok {
			return ""
		}
		got := parent.MemoryScope
		if got == "" {
			got = resolveScope(t.Parent, seen)
		}
		scopeMemo[name] = got
		return got
	}
	res := make([]OntologyTerm, 0, len(terms))
	for _, t := range terms {
		t.Inherited = resolve(t.Name, map[string]bool{})
		t.MemoryScopeInherited = resolveScope(t.Name, map[string]bool{})
		t.InheritedSpecs, t.InheritedTitleIdentity, t.InheritedDirectives = resolveClassInheritance(t, byName)
		t.InheritedNorm = !t.Norm && ancestorDeclaresNorm(t, byName)
		res = append(res, t)
	}
	return res
}

// resolveClassInheritance resolves the typed-class half of inheritance (RFC FO): the
// ancestors' field specs (most specific wins, ancestor-first, as for field names), the
// bare @identity directive, and the inheritable class directives (nearest declaring
// ancestor wins). Bounded by the depth cap and a visited set — it runs on every render.
func resolveClassInheritance(t OntologyTerm, byName map[string]OntologyTerm) ([]FieldSpec, bool, map[string]string) {
	var chain []OntologyTerm // nearest ancestor first
	seen := map[string]bool{t.Name: true}
	cur := t
	for i := 0; i < OntologyMaxDepth*2 && cur.Parent != ""; i++ {
		p, ok := byName[cur.Parent]
		if !ok || seen[p.Name] {
			break
		}
		seen[p.Name] = true
		chain = append(chain, p)
		cur = p
	}
	if len(chain) == 0 {
		return nil, false, nil
	}
	declared := make(map[string]bool, len(t.FieldSpecs))
	for _, fs := range t.FieldSpecs {
		declared[fs.Name] = true
	}
	var specs []FieldSpec
	emitted := map[string]bool{}
	for i := len(chain) - 1; i >= 0; i-- { // ancestor-first
		for _, fs := range chain[i].FieldSpecs {
			if declared[fs.Name] {
				continue
			}
			if emitted[fs.Name] {
				// A nearer ancestor redeclared it: the nearer declaration wins.
				for k := range specs {
					if specs[k].Name == fs.Name {
						specs[k] = fs
					}
				}
				continue
			}
			emitted[fs.Name] = true
			specs = append(specs, fs)
		}
	}
	titleID := false
	for _, a := range chain {
		if a.TitleIdentity {
			titleID = true
			break
		}
	}
	var dirs map[string]string
	for _, name := range inheritableDirectives {
		if declaredDirective(t, name) != "" {
			continue
		}
		for _, a := range chain {
			if v := declaredDirective(a, name); v != "" {
				if dirs == nil {
					dirs = map[string]string{}
				}
				dirs[name] = v
				break
			}
		}
	}
	return specs, titleID, dirs
}

// ancestorDeclaresNorm reports whether any ancestor of t declares @norm. Bounded like
// resolveClassInheritance: the depth cap and a visited set, so a cyclic parent chain
// ends.
func ancestorDeclaresNorm(t OntologyTerm, byName map[string]OntologyTerm) bool {
	seen := map[string]bool{t.Name: true}
	cur := t
	for i := 0; i < OntologyMaxDepth*2 && cur.Parent != ""; i++ {
		p, ok := byName[cur.Parent]
		if !ok || seen[p.Name] {
			return false
		}
		if p.Norm {
			return true
		}
		seen[p.Name] = true
		cur = p
	}
	return false
}

// IsNorm reports whether a class is a norm as a consumer should see it: declared or
// inherited.
func IsNorm(t OntologyTerm) bool { return t.Norm || t.InheritedNorm }

// AllFields is a term's complete field set as a consumer should see it: inherited
// first, then declared.
func AllFields(t OntologyTerm) []string {
	if len(t.Inherited) == 0 {
		return t.Fields
	}
	return append(append([]string{}, t.Inherited...), t.Fields...)
}

// hasHierarchy reports whether any term names a parent that is actually present.
//
// A DANGLING parent does not count. Otherwise a single typo'd chunk title would switch
// every deployment to the tree rendering and add the specificity instruction with no
// hierarchy to apply it to.
func hasHierarchy(terms []OntologyTerm) bool {
	present := make(map[string]bool, len(terms))
	for _, t := range terms {
		present[t.Name] = true
	}
	for _, t := range terms {
		if t.Parent != "" && present[t.Parent] {
			return true
		}
	}
	return false
}

// renderOntologyTree emits the terms as an indented tree, each line carrying the
// type's COMPLETE field set.
//
// Complete rather than declared-only, and the duplication is deliberate: a model that
// has to infer "incident also has occurred_at" from indentation gets it wrong often
// enough to matter, and the extra tokens are bounded by the depth cap. The indentation
// carries specificity; the field list carries what to fill in.
//
// Orphans — a term whose named parent is absent — are rendered at the root rather than
// dropped. A type missing from the prompt is a type the model cannot use, which is the
// silent-loss failure this whole RFC exists to end.
func renderOntologyTree(terms []OntologyTerm) string {
	present := make(map[string]bool, len(terms))
	for _, t := range terms {
		present[t.Name] = true
	}
	kids := make(map[string][]OntologyTerm, len(terms))
	for _, t := range terms {
		parent := t.Parent
		if parent != "" && !present[parent] {
			parent = ""
		}
		kids[parent] = append(kids[parent], t)
	}
	for k := range kids {
		sort.Slice(kids[k], func(i, j int) bool { return kids[k][i].Name < kids[k][j].Name })
	}
	var b strings.Builder
	// Bounded by the same cap the reader enforces, so a cycle reaching this far cannot
	// spin: the renderer is on the prompt path and a hang here is an outage.
	var walk func(parent string, depth int)
	walk = func(parent string, depth int) {
		if depth > OntologyMaxDepth {
			return
		}
		for _, t := range kids[parent] {
			b.WriteString(strings.Repeat("  ", depth))
			b.WriteString("- **" + t.Name + "**")
			if all := AllFields(t); len(all) > 0 {
				b.WriteString(" — " + joinComma(all))
			}
			b.WriteString("\n")
			walk(t.Name, depth+1)
		}
	}
	walk("", 0)
	return b.String()
}

// OntologyMaxDepth bounds how deep a subclass chain may go — ONE definition, shared by
// the chunk reader that builds the tree and the renderer that emits it. Two constants
// with the same value in two packages is how a cap starts disagreeing with itself.
//
// The rendered tree goes into every extraction prompt, so depth costs tokens on every
// call, and a taxonomy deeper than this is usually modelling confusion rather than
// precision. Nothing deeper is DISCARDED: the reader flattens it to the cap.
const OntologyMaxDepth = 4

// Inert entity statuses (RFC CA §2.1). A chunk carrying one of these is NOT an
// entity: not returned, not rendered into the prompt, not expanded in retrieval.
//
// `rejected` is KEPT rather than deleted (§8.1) so a curator can read it as a
// tombstone and stop re-proposing a type the operator already turned down. Nagging is
// how a review surface stops being read.
const (
	OntologyStatusProposed = "proposed"
	OntologyStatusRejected = "rejected"
	// OntologyStatusRetired (RFC GQ D4, RFC FO 3.1a) is NOT inert: a retired entry stays
	// in the read — filters, policy and memberships keep working on what already uses
	// it — and is closed to new writes. It is the third reserved status word (RFC FO
	// 3.7 B1); before it, a tenant could use the word for its own purposes and it read
	// as in force.
	OntologyStatusRetired = "retired"
)

// IsRetiredEntityStatus reports whether a chunk status retires the entry. Compared like
// IsInertEntityStatus (trimmed, any case), so "Retired" is the same word.
func IsRetiredEntityStatus(status string) bool {
	return strings.ToLower(strings.TrimSpace(status)) == OntologyStatusRetired
}

// EntryStatusOf is the EntryStatus an entry read from a chunk with this status carries:
// OntologyStatusRetired, or "" for a live one.
func EntryStatusOf(status string) string {
	if IsRetiredEntityStatus(status) {
		return OntologyStatusRetired
	}
	return ""
}

// IsInertEntityStatus reports whether a chunk status takes the entity out of force.
//
// FAIL OPEN, and this is the load-bearing rule of RFC CA. ONLY the two reserved words
// are inert; every other status — including one this build has never heard of — leaves
// the entity in force.
//
// The tempting inverse ("anything other than blank or confirmed is inert") is a shorter
// rule that would silently drop types from any document where an operator had used the
// status field for their own purposes. That is exactly the failure the chunk-tree reader
// was written to remove: a document that reads correctly and an ontology that does not
// match it. A new gate must not be able to turn existing types off.
func IsInertEntityStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case OntologyStatusProposed, OntologyStatusRejected:
		return true
	default:
		return false
	}
}

// OntologyProposal is an entity that exists in the document but is not in force — a
// curator's suggestion, or one the operator rejected.
//
// Carries its CHUNK ID, unlike OntologyTerm: accepting a proposal acts on the chunk, and
// resolving a name back to a chunk at that point would be a second lookup that can
// disagree with the one that produced the list.
type OntologyProposal struct {
	ChunkID string `json:"chunk_id"`
	Name    string `json:"name"`
	// Parent is the name of the nearest IN-FORCE ancestor — where this entity would
	// attach if accepted, which is not always its literal parent chunk (an inert
	// chunk between them is skipped).
	Parent string   `json:"parent,omitempty"`
	Fields []string `json:"fields,omitempty"`
	Status string   `json:"status"`
	// Body is the proposal's own text, which for a curator's proposal is its evidence.
	// Surfaced so the operator judges a case rather than a bare suggestion.
	Body string `json:"body,omitempty"`
	// Section is the section the proposal sits in when it is not a class (RFC FO P1b:
	// "relations"); "" for a class, as every proposal was before sections.
	Section string `json:"section,omitempty"`
	// Scheme is set on a proposal of a WHOLE scheme (RFC GM P3.1): the header and the
	// concept tree accepting it would put in force. nil on every other proposal.
	Scheme *ProposedSchemeView `json:"scheme,omitempty"`
	// Change is set on a proposal to change or retire an entry in force (RFC GQ P4.1):
	// what accepting it would do to that entry. nil on every other proposal.
	Change *ProposedChange `json:"change,omitempty"`
	// Entry is set on a class or relation add proposal filed with structured data
	// (RFC GQ P6.3): the signal it answers, its meaning and directives, its evidence,
	// the plan as filed and who filed it. nil on every other proposal.
	Entry *ProposedEntry `json:"entry,omitempty"`
}

// ProposedEntry is the structured data of a class or relation add proposal (RFC GQ
// P6.3, D12). It is stored, as is, in the proposal chunk's fields under the
// entry_proposal mark; nothing in it is in force. Accepting writes the entry's body
// from Directives and Meaning only (never from the proposal's evidence text), after
// checking them again.
type ProposedEntry struct {
	// Kind is class, relation or instance, as filed; Signal the signal it answers
	// (undeclared_type, undeclared_kind, invalid_ends for a class or relation;
	// recurring_subject for an instance), "" when none was given.
	Kind   string `json:"kind"`
	Signal string `json:"signal,omitempty"`
	// Meaning is the entry's meaning with its directive lines quoted; Directives its
	// directive set, each checked by the section's parser.
	Meaning    string              `json:"meaning,omitempty"`
	Directives []ProposedDirective `json:"directives,omitempty"`
	// Evidence is up to five quotes, each checked to occur in its chunk when filed.
	Evidence []ProposedEvidence `json:"evidence,omitempty"`
	// Plan is the plan computed when it was filed; the console plans it again live.
	Plan *ProposedEntryPlan `json:"plan,omitempty"`
	// FiledBy names the run that filed it; absent for an off-run caller.
	FiledBy *ProposalFiler `json:"filed_by,omitempty"`
}

// ProposedEvidence is one quote an entry proposal rests on: a chunk of the tenant scope
// and the verbatim text in it (its body, or its title when Part is "title").
type ProposedEvidence struct {
	ChunkID string `json:"chunk_id"`
	Part    string `json:"part,omitempty"`
	Quote   string `json:"quote"`
}

// ProposedEntryPlan is what an entry proposal's plan said when it was filed: the
// fingerprint of the ontology then, the risk (an addition is always none) and how many
// stored rows of the tenant scope already use the name and would become declared
// (typed_documents and typed_chunks for a class, statements_of_kind for a relation).
// User and agent scopes are not counted at filing; a live plan counts them.
type ProposedEntryPlan struct {
	Fingerprint  string         `json:"fingerprint"`
	Risk         string         `json:"risk"`
	WouldDeclare map[string]int `json:"would_declare,omitempty"`
}

// ProposalFiler is the run that filed a proposal: its agent and run id.
type ProposalFiler struct {
	Agent string `json:"agent,omitempty"`
	RunID string `json:"run_id"`
}

// The operations of a change proposal (RFC GQ 4.4).
const (
	ChangeOpEdit   = "edit"
	ChangeOpRetire = "retire"
)

// ProposedChange is a proposal to change or retire one entry in force (RFC GQ P4.1).
// It is stored, as is, in the proposal chunk's fields under the change_proposal mark
// and shown to the reviewer; nothing in it is in force until an operator accepts it.
//
// An edit carries only what it changes. Name and Parent (a chunk id) are absent when
// kept; Meaning is the new meaning, its directive lines quoted, absent when kept.
// Directives, when SetsDirectives is true, is the entry's COMPLETE new directive set,
// each validated by its section's parser when filed and again when accepted (D12); an
// empty set with SetsDirectives clears them. AddFields (a class edit only) are fields
// appended to the class's own. A retire carries its target and, for a class, MergeInto:
// the class the retired one's rows are to be merged into (RFC GQ P7.9).
//
// Signal, Evidence and FiledBy say why and by whom it was filed (RFC GQ P7.9); they
// change nothing an accept writes. Every field P7.9 added is omitempty, so a change filed
// without them is stored byte for byte as before.
type ProposedChange struct {
	Op string `json:"op"`
	// Target is the entry's chunk id, kept by accepting (D1). TargetName, Section and
	// Kind (class, relation, scheme, concept, instance) are as filed.
	Target         string              `json:"target"`
	TargetName     string              `json:"target_name"`
	Section        string              `json:"section"`
	Kind           string              `json:"kind"`
	Name           string              `json:"name,omitempty"`
	Parent         string              `json:"parent,omitempty"`
	ParentName     string              `json:"parent_name,omitempty"`
	Meaning        string              `json:"meaning,omitempty"`
	SetsDirectives bool                `json:"sets_directives,omitempty"`
	Directives     []ProposedDirective `json:"directives,omitempty"`
	AddFields      []ProposedField     `json:"add_fields,omitempty"`
	// MergeInto is the surviving class's chunk id; MergeIntoName its name as filed.
	MergeInto     string             `json:"merge_into,omitempty"`
	MergeIntoName string             `json:"merge_into_name,omitempty"`
	Signal        string             `json:"signal,omitempty"`
	Evidence      []ProposedEvidence `json:"evidence,omitempty"`
	FiledBy       *ProposalFiler     `json:"filed_by,omitempty"`
}

// ProposedField is one field a class edit adds: its name and its type (text, number or
// date).
type ProposedField struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// ProposedDirective is one directive of a change proposal: @Name Value, Value "" for a
// flag such as @symmetric. A directive that may repeat (@alt) is several of these.
type ProposedDirective struct {
	Name  string `json:"name"`
	Value string `json:"value,omitempty"`
}

// TrimOntologyName normalises a heading line or a chunk title into an entity name.
//
// ONE definition, shared by the chunk-tree reader (where the name comes from a title)
// and the markdown parser (where it comes from a heading), so the same entity cannot end
// up with two spellings depending on which path read it — the name is a fact's natural
// key and a retrieval filter, so a stray "#" would split a type in half.
func TrimOntologyName(s string) string {
	return strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(s), "#"))
}

// FirstHeadingName returns the name from the first Markdown heading in a body, or "".
//
// The fallback for a chunk with no title: an operator who typed "## incident" into a body
// through update_chunk named their entity, and dropping it for want of a title column
// would be the same silent loss RFC BZ exists to remove. Any heading level is accepted
// because the level a chunk renders at depends on its depth, not on the author.
func FirstHeadingName(body string) string {
	for _, line := range strings.Split(body, "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "#") {
			continue
		}
		// Require the space: "#tag" is not a heading.
		if i := strings.IndexByte(t, ' '); i > 0 && strings.Trim(t[:i], "#") == "" {
			if n := TrimOntologyName(t); n != "" {
				return n
			}
		}
	}
	return ""
}

// ParseOntologyFields extracts the field names from ONE entity's body.
//
// Exported because RFC BZ reads the chunk tree while the legacy markdown path still
// exists as a narrow fallback (§2.3), and both must agree on what a field is. Two
// readers deciding that independently is how they drift — the same failure the
// embedding predicate had when the writer and the sweep disagreed.
//
// A field is the FIRST backticked token on a `- ` bullet. Prose after it is the
// operator's description and is deliberately ignored, so a field can be documented
// inline without the documentation becoming part of the name.
func ParseOntologyFields(body string) []string {
	var out []string
	for _, line := range strings.Split(body, "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "- ") {
			continue
		}
		// A reserved `@directive` is not a field. Without this skip, a type that
		// declared its scope would grow a phantom field named "@memory_scope" — one
		// the prompt would then instruct a model to fill in.
		if f := firstBackticked(t); f != "" && !strings.HasPrefix(f, "@") {
			out = append(out, f)
		}
	}
	return out
}

// OntologyScopeDirective is the reserved bullet that declares a type's memory scope:
//
//	## service
//	- `@memory_scope` tenant — everybody in the org depends on these
//	- `name` — what people call it
//
// A BULLET rather than a prose line, so it lives inside the grammar the parser and the
// operator already share, and one code path handles both the whole-document Markdown and
// a single type's chunk body. The `@` sigil is what keeps it out of the field list: a
// field is the first backticked token on a bullet, and `@`-prefixed tokens are reserved
// for directives and skipped (see ParseOntologyFields). Without the sigil this
// declaration would silently become a field named "memory_scope" on every type that used
// it.
const OntologyScopeDirective = "@memory_scope"

// OntologyScopeValues are the scopes a type may declare.
//
// `user` and `tenant` only. `agent` is one agent's private keyspace, so it cannot express
// "facts about this kind of thing belong to X"; `run` is dropped when the run ends. Both
// would be silently useless here, and a narrow vocabulary is what lets an unrecognised
// value be reported instead of half-honoured.
func OntologyScopeValues() []string { return []string{"user", "tenant"} }

// ParseOntologyScope reads the scope directive out of one type's body.
//
// Returns the declared scope and an advisory. They are mutually exclusive: a value this
// cannot route to yields ("", advisory), never a guess. The LAST directive wins, matching
// how a repeated field would behave, and a body with no directive yields ("", "").
//
// Both spellings are read (RFC FO decision 10b.1): the bullet above and the bare line
// `@memory_scope tenant`. One reader for both, so a class cannot declare a scope in a
// spelling the router does not see.
func ParseOntologyScope(body string) (scope, issue string) {
	inFence := false
	for _, line := range strings.Split(body, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") {
			inFence = !inFence
			continue
		}
		var raw string
		switch {
		case strings.HasPrefix(t, "- "):
			if firstBackticked(t) != OntologyScopeDirective {
				continue
			}
			raw = directiveValue(t)
		case !inFence && !strings.HasPrefix(line, "    ") && !strings.HasPrefix(line, "\t") &&
			strings.HasPrefix(t, OntologyScopeDirective) &&
			(len(t) == len(OntologyScopeDirective) || t[len(OntologyScopeDirective)] == ' ' || t[len(OntologyScopeDirective)] == '\t'):
			raw = bareScopeValue(strings.TrimSpace(t[len(OntologyScopeDirective):]))
		default:
			continue
		}
		if raw == "" {
			scope, issue = "", OntologyScopeDirective+" names no scope — give it one of: "+
				joinComma(OntologyScopeValues())
			continue
		}
		valid := false
		for _, v := range OntologyScopeValues() {
			if raw == v {
				valid = true
				break
			}
		}
		if !valid {
			scope, issue = "", OntologyScopeDirective+" says \""+raw+"\", which is not a "+
				"scope facts can be placed in (want "+joinComma(OntologyScopeValues())+
				"); this type is in force but places nothing"
			continue
		}
		scope, issue = raw, ""
	}
	return scope, issue
}

// bareScopeValue normalises the value of a bare `@memory_scope tenant — note` line the
// way directiveValue normalises the bullet form: first word, lowercased, separators off.
func bareScopeValue(tail string) string {
	tail = strings.TrimLeft(tail, ":=—- \t")
	if k := strings.IndexAny(tail, " \t—"); k > 0 {
		tail = tail[:k]
	}
	return strings.ToLower(strings.Trim(tail, "`.,;:—- \t"))
}

// directiveValue returns the first word after a directive's closing backtick.
//
// Prose after the value is the operator's own note and is ignored, exactly as it is on a
// field bullet — "- `@memory_scope` tenant — everyone sees these" declares `tenant`.
func directiveValue(line string) string {
	i := strings.Index(line, "`")
	if i < 0 {
		return ""
	}
	rest := line[i+1:]
	j := strings.Index(rest, "`")
	if j < 0 {
		return ""
	}
	tail := strings.TrimSpace(rest[j+1:])
	// An operator reasonably writes any of `@memory_scope tenant`,
	// `@memory_scope: tenant` or `@memory_scope = tenant`. Punctuation between the
	// directive and its value is separator, not value — reading ": tenant" as the scope
	// would reject a spelling nobody would think to doubt.
	tail = strings.TrimLeft(tail, ":=—- \t")
	// A trailing note may follow, with or without a space before its dash.
	if k := strings.IndexAny(tail, " \t—"); k > 0 {
		tail = tail[:k]
	}
	return strings.ToLower(strings.Trim(tail, "`.,;:—- \t"))
}

// EffectiveMemoryScope is a term's scope as a consumer should see it: what it declared,
// else what it inherits, else "" for "do not route".
func EffectiveMemoryScope(t OntologyTerm) string {
	if t.MemoryScope != "" {
		return t.MemoryScope
	}
	return t.MemoryScopeInherited
}

// ParseOntologyMarkdown extracts terms from the ontology document's Markdown.
//
// It reads the format the TEMPLATE writes and an operator edits: a `## name`
// heading per term, and field names as the first backticked token on each bullet
// beneath it.
//
//	## incident
//	- `summary` — one sentence on what happened
//	- `cause` — what turned out to be responsible
//
// Parsing the Markdown rather than a structured `fields` map is deliberate: this is
// hand-edited operator content, and the template's own form is prose with
// backticks. Requiring JSON would mean the document an operator is invited to edit
// and the document the runtime can read are different documents.
//
// Deliberately lenient. A heading with no bullets is a term with no fields, a
// bullet with no backticks is skipped, and unparseable prose is ignored rather than
// failing the read — an ontology that dropped a term over punctuation would be
// worse than one that occasionally misses a field list. The `#` title heading and
// any `---` trailer are skipped.
func ParseOntologyMarkdown(md string) []OntologyTerm {
	var out []OntologyTerm
	var cur *OntologyTerm
	flush := func() {
		if cur != nil && cur.Name != "" {
			out = append(out, *cur)
		}
		cur = nil
	}
	for _, line := range strings.Split(md, "\n") {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "## "):
			flush()
			name := TrimOntologyName(strings.TrimPrefix(t, "## "))
			cur = &OntologyTerm{Name: name, Source: "tenant"}
		case strings.HasPrefix(t, "# "):
			// The document title, not a term.
			flush()
		case cur != nil && strings.HasPrefix(t, "- "):
			f := firstBackticked(t)
			switch {
			case f == OntologyScopeDirective:
				// Parsed off the single line rather than by re-scanning the body,
				// because this walker never assembles one.
				if sc, iss := ParseOntologyScope(t); iss != "" {
					cur.MemoryScopeIssue = iss
					cur.MemoryScope = ""
				} else if sc != "" {
					cur.MemoryScope, cur.MemoryScopeIssue = sc, ""
				}
			case f != "" && !strings.HasPrefix(f, "@"):
				cur.Fields = append(cur.Fields, f)
			}
		}
	}
	flush()
	return out
}

// firstBackticked returns the first `backticked` token in s, or "".
func firstBackticked(s string) string {
	i := strings.Index(s, "`")
	if i < 0 {
		return ""
	}
	rest := s[i+1:]
	j := strings.Index(rest, "`")
	if j <= 0 {
		return ""
	}
	return strings.TrimSpace(rest[:j])
}
