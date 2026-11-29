package memory

// ontology_measures.go — the Measures section of the ontology document (RFC GM P8.1,
// the syntax the owner confirmed on 2026-11-29 as plan P8.0).
//
// A declared measure is a series the tenant defines over a taxonomy: one heading per
// measure, one directive per line.
//
//	## Measures
//	@section measures
//
//	### standing
//	How the press presents a person on each trait, per day.
//	@taxonomy traits
//	@members Claim
//	@subject about Person
//	@period day by published
//	@factor polarity = placement.polarity
//	@factor reliability = path published_by.reliability
//	@factor alignment = edge published_by/aligned_with.towards
//	@distinct_by story max
//	@decay 30d
//	@scale -100 100 per 10
//	@acl analysts
//
// FAIL CLOSED PER ENTRY. A measure is a formula an operator reads numbers from, so a
// misspelt weight must never be dropped quietly: ANY issue — an unknown directive, a
// missing required one, a name that does not resolve — takes that measure out of force.
// The rest of the section and of the ontology stay in force, as an unknown @section kind
// does (#2739). Unlike the review policy, one bad entry does not change what another
// entry means, so nothing wider is switched off.
//
// This file only reads and checks the definitions. Computing them is P8.2. Pure: no I/O.

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

// SectionMeasures is the section kind of the declared measures.
const SectionMeasures = "measures"

// Measure factor sources.
const (
	MeasureSourcePlacement = "placement" // a qualifier on the member's subject statement to the node
	MeasureSourceMember    = "member"    // a field of the member
	MeasureSourcePath      = "path"      // a field of what a relation path reaches
	MeasureSourceEdge      = "edge"      // a qualifier of the last relation of a path
	MeasureSourceConstant  = "constant"  // a number
)

const (
	// MaxMeasurePathRelations bounds a path or edge factor: each relation is one hop
	// of lookups for every member, so the bound is a bound on P8.2's work.
	MaxMeasurePathRelations = 4
	// MaxMeasureDecayDays bounds @decay: ten years.
	MaxMeasureDecayDays = 3650
)

// reservedMeasureNames are the built-in series (Document op=measure). A declared measure
// of one of these names would make `measure` ambiguous.
var reservedMeasureNames = map[string]bool{"count": true, "share": true, "shift": true, "unplaced": true}

// IsReservedMeasureName reports whether name is a built-in series.
func IsReservedMeasureName(name string) bool { return reservedMeasureNames[name] }

// measureDirectives are the directives a measure entry takes. Kept apart from
// knownDirectives on purpose: the Instances section reads a directive it does not know
// as a relation kind, so adding `subject` or `members` there would turn an instance's
// `@subject …` statement into an "is not an instance directive" advisory.
var measureDirectives = map[string]bool{
	"taxonomy": true, "members": true, "subject": true, "period": true, "factor": true,
	"distinct_by": true, "rollup": true, "decay": true, "scale": true, "acl": true,
	LockedDirective: true,
}

var (
	measureNameRe       = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	measureFactorNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	measureDecayRe      = regexp.MustCompile(`^([0-9]+)d$`)
)

// MeasureSubject is @subject: the measure is taken per subject, reached from the member
// by Relation and of Class.
type MeasureSubject struct {
	Relation string `json:"relation"`
	Class    string `json:"class"`
}

// MeasurePeriod is @period: the bucket (day, week, month) and the member's date field.
type MeasurePeriod struct {
	Unit  string `json:"unit"`
	Field string `json:"field"`
}

// MeasureDistinct is @distinct_by: members related to one grouping thing by Relation
// are combined (max, mean or first) before they are summed.
type MeasureDistinct struct {
	Relation string `json:"relation"`
	Combine  string `json:"combine"`
}

// MeasureScale is @scale: clamp(sum/Per, -1, 1) mapped linearly onto [Lo, Hi].
type MeasureScale struct {
	Lo  float64 `json:"lo"`
	Hi  float64 `json:"hi"`
	Per float64 `json:"per"`
}

// MeasureFactor is one @factor: a number the member's value is multiplied by.
type MeasureFactor struct {
	Name string `json:"name"`
	// Source is the source as written.
	Source string `json:"source"`
	// Kind is one of the MeasureSource* values.
	Kind string `json:"kind"`
	// Path is the relations a path or edge factor follows, in order.
	Path []string `json:"path,omitempty"`
	// Field is the field a member or path factor reads.
	Field string `json:"field,omitempty"`
	// Qualifier is the qualifier a placement or edge factor reads.
	Qualifier string `json:"qualifier,omitempty"`
	// Value is a constant factor's number. Only ever finite: the declaration is
	// hashed as JSON, which cannot carry NaN or an infinity.
	Value *float64 `json:"value,omitempty"`
}

// OntologyMeasure is one entry of the Measures section.
type OntologyMeasure struct {
	Name string `json:"name"`
	// Meaning is the entry's first prose line: what the measure reads, in plain words.
	Meaning  string          `json:"meaning,omitempty"`
	Taxonomy string          `json:"taxonomy,omitempty"`
	Members  string          `json:"members,omitempty"`
	Subject  *MeasureSubject `json:"subject,omitempty"`
	Period   *MeasurePeriod  `json:"period,omitempty"`
	// Factors are multiplied in the order written.
	Factors    []MeasureFactor  `json:"factors,omitempty"`
	DistinctBy *MeasureDistinct `json:"distinct_by,omitempty"`
	// Rollup: a broader node includes its narrower nodes' members. Default true.
	Rollup bool `json:"rollup"`
	// DecayDays is @decay's half-life in days; 0 for none.
	DecayDays int           `json:"decay_days,omitempty"`
	Scale     *MeasureScale `json:"scale,omitempty"`
	// ACL is the only group that may read the measure (RFC GM 6A.9).
	ACL string `json:"acl,omitempty"`
	// InForce is false when the entry has any issue. Derived from Issues, so it is
	// left out of what the content version hashes, as the issues are.
	InForce bool     `json:"in_force"`
	ChunkID string   `json:"chunk_id,omitempty"`
	Issues  []string `json:"issues,omitempty"`
	// EntryStatus is "retired" for a retired measure: its stored points stay readable,
	// and no new point is computed (P8.2).
	EntryStatus string `json:"entry_status,omitempty"`
	// Locked: the entry's body carries @locked (RFC FO 3.1a).
	Locked bool `json:"locked,omitempty"`
}

func (m *OntologyMeasure) issue(s string) { m.Issues = append(m.Issues, s) }

// settle recomputes InForce from the issues.
func (m *OntologyMeasure) settle() { m.InForce = len(m.Issues) == 0 }

// ParseMeasureBody reads one measure entry: its name (the heading) and its body. What
// it can check without the rest of the ontology it checks here — the name, each
// directive's shape and bounds, the required directives; CheckMeasureReferences checks
// the names they give against the classes, relations and schemes.
func ParseMeasureBody(name, body string) OntologyMeasure {
	m := OntologyMeasure{Name: name, Rollup: true}
	switch {
	case IsReservedMeasureName(name):
		m.issue(strconv.Quote(name) + " is a built-in series (count, share, shift, unplaced); a measure needs another name")
	case !measureNameRe.MatchString(name):
		m.issue("a measure's name is lower case, a letter then letters, digits, _ or - (" + strconv.Quote(name) + " is not)")
	}
	seen := map[string]bool{}
	once := func(d Directive) bool {
		if seen[d.Name] {
			m.issue("@" + d.Name + " is given more than once")
			return false
		}
		seen[d.Name] = true
		return true
	}
	factorNames := map[string]bool{}
	for _, d := range ParseDirectives(body) {
		if !measureDirectives[d.Name] {
			m.issue("@" + d.Name + " is not a measure directive")
			continue
		}
		v := strings.TrimSpace(d.Value)
		words := strings.Fields(v)
		switch d.Name {
		case LockedDirective:
			m.Locked = lockedFlag(d, &m.Issues) || m.Locked
		case "factor":
			seen["factor"] = true // repeatable: never through once
			f, why := parseMeasureFactor(v)
			if why != "" {
				m.issue("@factor " + v + ": " + why)
				continue
			}
			if factorNames[f.Name] {
				m.issue("two factors are named " + strconv.Quote(f.Name))
				continue
			}
			factorNames[f.Name] = true
			m.Factors = append(m.Factors, f)
		case "taxonomy":
			if !once(d) {
				continue
			}
			if len(words) != 1 {
				m.issue("@taxonomy takes one scheme name")
				continue
			}
			m.Taxonomy = words[0]
		case "members":
			if !once(d) {
				continue
			}
			if len(words) != 1 {
				m.issue("@members takes one class name")
				continue
			}
			m.Members = words[0]
		case "subject":
			if !once(d) {
				continue
			}
			if len(words) != 2 {
				m.issue("@subject takes a relation and a class: @subject <relation> <Class>")
				continue
			}
			m.Subject = &MeasureSubject{Relation: words[0], Class: words[1]}
		case "period":
			if !once(d) {
				continue
			}
			if len(words) != 3 || words[1] != "by" {
				m.issue("@period takes a unit and a date field: @period day|week|month by <field>")
				continue
			}
			unit := strings.ToLower(words[0])
			if unit != "day" && unit != "week" && unit != "month" {
				m.issue("@period unit " + strconv.Quote(words[0]) + " is not day, week or month")
				continue
			}
			m.Period = &MeasurePeriod{Unit: unit, Field: words[2]}
		case "distinct_by":
			if !once(d) {
				continue
			}
			if len(words) != 2 {
				m.issue("@distinct_by takes a relation and a combiner: @distinct_by <relation> max|mean|first")
				continue
			}
			c := strings.ToLower(words[1])
			if c != "max" && c != "mean" && c != "first" {
				m.issue("@distinct_by combiner " + strconv.Quote(words[1]) + " is not max, mean or first")
				continue
			}
			m.DistinctBy = &MeasureDistinct{Relation: words[0], Combine: c}
		case "rollup":
			if !once(d) {
				continue
			}
			switch strings.ToLower(v) {
			case "yes":
				m.Rollup = true
			case "no":
				m.Rollup = false
			default:
				m.issue("@rollup takes yes or no")
			}
		case "decay":
			if !once(d) {
				continue
			}
			mm := measureDecayRe.FindStringSubmatch(v)
			n := 0
			if mm != nil {
				n, _ = strconv.Atoi(mm[1]) // an overflow reads as 0 and is refused below
			}
			if n < 1 || n > MaxMeasureDecayDays {
				m.issue("@decay takes a half-life in whole days, 1d to " + strconv.Itoa(MaxMeasureDecayDays) + "d (" + strconv.Quote(v) + " is not)")
				continue
			}
			m.DecayDays = n
		case "scale":
			if !once(d) {
				continue
			}
			s, why := parseMeasureScale(words)
			if why != "" {
				m.issue("@scale " + why)
				continue
			}
			m.Scale = s
		case "acl":
			if !once(d) {
				continue
			}
			if len(words) != 1 {
				m.issue("@acl takes one group name")
				continue
			}
			m.ACL = words[0]
		}
	}
	for _, req := range []struct {
		name string
		set  bool
	}{
		{"taxonomy", seen["taxonomy"]}, {"members", seen["members"]},
		{"period", seen["period"]}, {"acl", seen["acl"]},
	} {
		if !req.set {
			m.issue("@" + req.name + " is required")
		}
	}
	if !seen["factor"] {
		m.issue("at least one @factor is required")
	}
	m.Meaning = firstProseLine(body)
	m.settle()
	return m
}

// parseMeasureScale reads `<lo> <hi> per <s>`.
func parseMeasureScale(words []string) (*MeasureScale, string) {
	if len(words) != 4 || words[2] != "per" {
		return nil, "takes <lo> <hi> per <s>"
	}
	lo, ok1 := finiteNumber(words[0])
	hi, ok2 := finiteNumber(words[1])
	per, ok3 := finiteNumber(words[3])
	switch {
	case !ok1 || !ok2 || !ok3:
		return nil, "takes finite numbers"
	case lo >= hi:
		return nil, "needs lo below hi"
	case per <= 0:
		return nil, "needs a per above 0"
	}
	return &MeasureScale{Lo: lo, Hi: hi, Per: per}, ""
}

// finiteNumber parses a decimal number, refusing NaN, the infinities and an overflow.
func finiteNumber(s string) (float64, bool) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// parseMeasureFactor reads `<name> = <source>`.
func parseMeasureFactor(v string) (MeasureFactor, string) {
	eq := strings.Index(v, "=")
	if eq < 0 {
		return MeasureFactor{}, "takes <name> = <source>"
	}
	name, src := strings.TrimSpace(v[:eq]), strings.TrimSpace(v[eq+1:])
	if !measureFactorNameRe.MatchString(name) {
		return MeasureFactor{}, "a factor's name is lower case, a letter then letters, digits or _"
	}
	f := MeasureFactor{Name: name, Source: src}
	switch {
	case strings.HasPrefix(src, "placement."):
		f.Kind, f.Qualifier = MeasureSourcePlacement, strings.TrimPrefix(src, "placement.")
		if !isMeasureWord(f.Qualifier) {
			return MeasureFactor{}, "placement.<qualifier> names one qualifier"
		}
	case strings.HasPrefix(src, "member."):
		f.Kind, f.Field = MeasureSourceMember, strings.TrimPrefix(src, "member.")
		if !isMeasureWord(f.Field) {
			return MeasureFactor{}, "member.<field> names one field"
		}
	case strings.HasPrefix(src, "path ") || strings.HasPrefix(src, "edge "):
		kind := MeasureSourcePath
		if strings.HasPrefix(src, "edge ") {
			kind = MeasureSourceEdge
		}
		rest := strings.TrimSpace(src[len("path "):])
		dot := strings.LastIndex(rest, ".")
		if dot < 0 {
			return MeasureFactor{}, kind + " <rel>[/<rel>…].<name> needs a . before the last name"
		}
		last := rest[dot+1:]
		rels := strings.Split(rest[:dot], "/")
		for _, r := range rels {
			if !isMeasureWord(r) {
				return MeasureFactor{}, kind + " " + strconv.Quote(rest[:dot]) + " is not a relation path (<rel>/<rel>…)"
			}
		}
		if !isMeasureWord(last) {
			return MeasureFactor{}, kind + " ends in one name after the ."
		}
		if len(rels) > MaxMeasurePathRelations {
			return MeasureFactor{}, "a path has at most " + strconv.Itoa(MaxMeasurePathRelations) + " relations (" + strconv.Itoa(len(rels)) + " given)"
		}
		f.Kind, f.Path = kind, rels
		if kind == MeasureSourcePath {
			f.Field = last
		} else {
			f.Qualifier = last
		}
	default:
		n, ok := finiteNumber(src)
		if !ok {
			return MeasureFactor{}, "the source is not placement.<qualifier>, member.<field>, path …, edge … or a finite number"
		}
		f.Kind, f.Value = MeasureSourceConstant, &n
	}
	return f, ""
}

// isMeasureWord is one name with no spaces, dots or slashes.
func isMeasureWord(s string) bool {
	return s != "" && !strings.ContainsAny(s, " \t./=")
}

// CheckMeasureReferences checks every measure against the rest of the ontology, adds
// what fails to its issues and recomputes InForce. classes are the classes in force with
// their inheritance resolved (EffectiveClasses); relations the relation vocabulary in
// force (EffectiveRelations — nil when the document declares no Relations section, so
// any relation a measure names is then unknown); schemes the Schemes section.
//
// A second measure of a name already taken is out of force; the first one keeps it,
// as the first of two @section headers of one kind does: adding an entry never takes a
// working one out of force.
func CheckMeasureReferences(measures []OntologyMeasure, classes []OntologyTerm, relations []OntologyRelation, schemes []OntologyScheme) {
	cv := newMeasureClassView(classes)
	rels := make(map[string]OntologyRelation, len(relations))
	for _, r := range relations {
		rels[r.Name] = r
	}
	taken := map[string]bool{}
	for i := range measures {
		m := &measures[i]
		if taken[m.Name] {
			m.issue("another measure is already named " + strconv.Quote(m.Name) + "; the first one is in force")
		}
		taken[m.Name] = true
		checkMeasure(m, cv, rels, schemes)
		m.settle()
	}
}

func checkMeasure(m *OntologyMeasure, cv measureClassView, rels map[string]OntologyRelation, schemes []OntologyScheme) {
	if m.Taxonomy != "" {
		if s, ok := measureScheme(schemes, m.Taxonomy); !ok {
			m.issue("@taxonomy " + m.Taxonomy + " is not a scheme of the Schemes section")
		} else if s.EntryStatus != "" {
			m.issue("@taxonomy " + m.Taxonomy + " is a retired scheme")
		}
	}
	member, memberOK := "", false
	if m.Members != "" {
		member, memberOK = cv.resolve(m, "@members", m.Members)
	}
	relation := func(what, name string) (OntologyRelation, bool) {
		r, ok := rels[name]
		if !ok {
			m.issue(what + " " + name + " is not a declared relation kind")
			return r, false
		}
		if r.EntryStatus != "" {
			m.issue(what + " " + name + " is a retired relation kind")
			return r, false
		}
		return r, true
	}
	if s := m.Subject; s != nil {
		r, rok := relation("@subject", s.Relation)
		class, cok := cv.resolve(m, "@subject", s.Class)
		if rok && memberOK && !cv.admits(r.Domain, member) {
			m.issue("@subject " + s.Relation + " does not admit " + member + " at its from end (domain " + strings.Join(r.Domain, "|") + ")")
		}
		if rok && cok && !cv.admits(r.Range, class) {
			m.issue("@subject " + s.Relation + " does not reach " + class + " (range " + strings.Join(r.Range, "|") + ")")
		}
	}
	if p := m.Period; p != nil && memberOK {
		if fs, ok := cv.field(member, p.Field); !ok {
			m.issue("@period: " + member + " has no field " + strconv.Quote(p.Field))
		} else if fs.Type != FieldDate {
			m.issue("@period: " + member + "." + p.Field + " is a " + fs.Type + " field, not a date")
		}
	}
	if db := m.DistinctBy; db != nil {
		if r, ok := relation("@distinct_by", db.Relation); ok && memberOK && !cv.admits(r.Domain, member) {
			m.issue("@distinct_by " + db.Relation + " does not admit " + member + " at its from end (domain " + strings.Join(r.Domain, "|") + ")")
		}
	}
	for _, f := range m.Factors {
		at := "@factor " + f.Name
		switch f.Kind {
		case MeasureSourcePlacement:
			if r, ok := relation(at+": placement reads the relation", "subject"); ok {
				checkNumericQualifier(m, at, r, f.Qualifier)
			}
		case MeasureSourceMember:
			if memberOK {
				checkNumberField(m, at, cv, []string{member}, f.Field)
			}
		case MeasureSourcePath, MeasureSourceEdge:
			if !memberOK {
				continue
			}
			at := cv.chain(m, at, relation, member, f)
			if at == nil {
				continue
			}
			if f.Kind == MeasureSourcePath {
				checkNumberField(m, "@factor "+f.Name, cv, at, f.Field)
			} else {
				checkNumericQualifier(m, "@factor "+f.Name, rels[f.Path[len(f.Path)-1]], f.Qualifier)
			}
		}
	}
}

// checkNumericQualifier: the relation declares the qualifier, and its values (when it
// lists any) are numbers. A qualifier with no value list takes any value, which may be
// a number; P8.2 counts a value that is not one as an issue of the point, never a zero.
func checkNumericQualifier(m *OntologyMeasure, at string, r OntologyRelation, name string) {
	q, ok := r.QualifierNamed(name)
	if !ok {
		m.issue(at + ": the relation " + r.Name + " declares no qualifier " + strconv.Quote(name))
		return
	}
	for _, v := range q.Values {
		if _, num := finiteNumber(v); !num {
			m.issue(at + ": the qualifier " + r.Name + "." + name + " takes values that are not numbers (" + strings.Join(q.Values, "|") + ")")
			return
		}
	}
}

func checkNumberField(m *OntologyMeasure, at string, cv measureClassView, classes []string, field string) {
	for _, c := range classes {
		fs, ok := cv.field(c, field)
		if !ok {
			m.issue(at + ": " + c + " has no field " + strconv.Quote(field))
			return
		}
		if fs.Type != FieldNumber {
			m.issue(at + ": " + c + "." + field + " is a " + fs.Type + " field, not a number")
			return
		}
	}
}

func measureScheme(schemes []OntologyScheme, name string) (OntologyScheme, bool) {
	for _, s := range schemes {
		if strings.EqualFold(s.Name, name) || MirrorTag(s.Name, nil) == name {
			return s, true
		}
	}
	return OntologyScheme{}, false
}

// measureClassView is the classes in force, by lower-cased name, for the checks.
type measureClassView struct {
	byName map[string]OntologyTerm
}

func newMeasureClassView(classes []OntologyTerm) measureClassView {
	cv := measureClassView{byName: make(map[string]OntologyTerm, len(classes))}
	for _, c := range classes {
		k := strings.ToLower(c.Name)
		if _, dup := cv.byName[k]; !dup {
			cv.byName[k] = c
		}
	}
	return cv
}

// resolve names a class in force, as declared; ok false (with an issue) when there is
// none or it is retired.
func (cv measureClassView) resolve(m *OntologyMeasure, what, name string) (string, bool) {
	c, ok := cv.byName[strings.ToLower(name)]
	if !ok {
		m.issue(what + " " + name + " is not a declared class")
		return "", false
	}
	if c.EntryStatus != "" {
		m.issue(what + " " + name + " is a retired class")
		return "", false
	}
	return c.Name, true
}

// admits reports whether a relation end constrained to allowed takes class: no
// constraint, `entity`, the class itself or one of its ancestors.
func (cv measureClassView) admits(allowed []string, class string) bool {
	if len(allowed) == 0 {
		return true
	}
	want := map[string]bool{}
	for _, a := range allowed {
		if strings.EqualFold(a, "entity") {
			return true
		}
		want[strings.ToLower(a)] = true
	}
	cur := strings.ToLower(class)
	for i := 0; cur != "" && i <= OntologyMaxDepth*2; i++ {
		if want[cur] {
			return true
		}
		c, ok := cv.byName[cur]
		if !ok {
			return false
		}
		cur = strings.ToLower(c.Parent)
	}
	return false
}

// field is a class's typed field, inherited ones included.
func (cv measureClassView) field(class, name string) (FieldSpec, bool) {
	c, ok := cv.byName[strings.ToLower(class)]
	if !ok {
		return FieldSpec{}, false
	}
	var out FieldSpec
	found := false
	for _, fs := range AllFieldSpecs(c) {
		if fs.Name == name {
			out, found = fs, true // the class's own declaration, read last, wins
		}
	}
	return out, found
}

// chain follows a path or edge factor's relations from the member class: each relation
// must be declared, live, and admit every class the path stands at; the classes after a
// step are its range. It returns the classes at the end of a path factor (a path reads a
// field there), or the classes before the last relation of an edge factor (whose
// qualifier it reads, so the last range need not be a class). nil after an issue.
func (cv measureClassView) chain(m *OntologyMeasure, at string, relation func(string, string) (OntologyRelation, bool),
	member string, f MeasureFactor) []string {
	cur := []string{member}
	for i, name := range f.Path {
		r, ok := relation(at+": the path's relation", name)
		if !ok {
			return nil
		}
		for _, c := range cur {
			if !cv.admits(r.Domain, c) {
				m.issue(at + ": " + name + " does not admit " + c + " at its from end (domain " + strings.Join(r.Domain, "|") + ")")
				return nil
			}
		}
		if f.Kind == MeasureSourceEdge && i == len(f.Path)-1 {
			return cur
		}
		var next []string
		for _, rc := range r.Range {
			if strings.EqualFold(rc, "entity") || strings.EqualFold(rc, "concept") {
				continue
			}
			c, ok := cv.resolve(m, at+": "+name+"'s range", rc)
			if !ok {
				return nil
			}
			next = append(next, c)
		}
		if len(next) == 0 {
			m.issue(at + ": " + name + " declares no range class, so what it reaches cannot be checked")
			return nil
		}
		cur = next
	}
	return cur
}
