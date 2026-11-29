package memory

import (
	"reflect"
	"strings"
	"testing"
)

// RFC GM P8.1 — the Measures section: its parser and its checks.

// standingBody is the plan's worked example (P8.0), as an entry body.
const standingBody = "How the press presents a person on each trait, per day.\n" +
	"@taxonomy traits\n" +
	"@members Claim\n" +
	"@subject about Person\n" +
	"@period day by published\n" +
	"@factor polarity = placement.polarity\n" +
	"@factor strength = placement.strength\n" +
	"@factor confidence = member.confidence\n" +
	"@factor reliability = path published_by.reliability\n" +
	"@factor alignment = edge published_by/aligned_with.towards\n" +
	"@distinct_by story max\n" +
	"@rollup yes\n" +
	"@decay 30d\n" +
	"@scale -100 100 per 10\n" +
	"@acl analysts\n"

// measureFixture is the vocabulary the example names: Claim (inheriting its date from
// Assertion), Person, Outlet, Party and Story; subject with numeric qualifiers,
// published_by, aligned_with and story; the traits scheme.
type measureFixture struct {
	classes   []OntologyTerm
	relations []OntologyRelation
	schemes   []OntologyScheme
}

func newMeasureFixture(edit func(*measureFixture)) measureFixture {
	f := measureFixture{
		classes: []OntologyTerm{
			{Name: "Assertion", Source: "tenant", FieldSpecs: ParseOntologyFieldSpecs("- `published` date\n- `label` text")},
			{Name: "Claim", Parent: "Assertion", Source: "tenant", FieldSpecs: ParseOntologyFieldSpecs("- `confidence` number")},
			{Name: "Person", Source: "tenant", FieldSpecs: ParseOntologyFieldSpecs("- `born` date")},
			{Name: "Outlet", Source: "tenant", FieldSpecs: ParseOntologyFieldSpecs("- `reliability` number\n- `name` text")},
			{Name: "Party", Source: "tenant"},
			{Name: "Story", Source: "tenant"},
		},
		relations: []OntologyRelation{
			ParseRelationBody("subject", "@qualifiers polarity, strength(0|0.5|1)"),
			ParseRelationBody("published_by", "@domain Assertion\n@range Outlet"),
			ParseRelationBody("aligned_with", "@domain Outlet\n@range Party\n@qualifiers towards"),
			ParseRelationBody("story", "@domain Claim\n@range Story"),
			ParseRelationBody("tone", "@qualifiers tone(warm|cold)"),
		},
		schemes: []OntologyScheme{{Name: "traits"}, {Name: "topics"}},
	}
	if edit != nil {
		edit(&f)
	}
	return f
}

// check parses each body under its name and checks them all, as the reader does.
func (f measureFixture) check(entries ...[2]string) []OntologyMeasure {
	var ms []OntologyMeasure
	for _, e := range entries {
		ms = append(ms, ParseMeasureBody(e[0], e[1]))
	}
	CheckMeasureReferences(ms, EffectiveClasses(f.classes, true), EffectiveRelations(f.relations, true, true), f.schemes)
	return ms
}

func TestSectionKind_MeasuresIsASectionKind(t *testing.T) {
	if got := SectionKind("@section measures\n"); got != SectionMeasures {
		t.Fatalf("SectionKind = %q, want %q", got, SectionMeasures)
	}
	if iss := SectionIssue("@section measures\n"); iss != "" {
		t.Fatalf("SectionIssue = %q, want none", iss)
	}
}

func TestParseMeasureBody_StandingExampleIsInForce(t *testing.T) {
	m := newMeasureFixture(nil).check([2]string{"standing", standingBody})[0]
	if !m.InForce || len(m.Issues) != 0 {
		t.Fatalf("standing in force = %v, issues %v", m.InForce, m.Issues)
	}
	want := OntologyMeasure{
		Name:     "standing",
		Meaning:  "How the press presents a person on each trait, per day.",
		Taxonomy: "traits", Members: "Claim",
		Subject: &MeasureSubject{Relation: "about", Class: "Person"},
		Period:  &MeasurePeriod{Unit: "day", Field: "published"},
		Factors: []MeasureFactor{
			{Name: "polarity", Source: "placement.polarity", Kind: MeasureSourcePlacement, Qualifier: "polarity"},
			{Name: "strength", Source: "placement.strength", Kind: MeasureSourcePlacement, Qualifier: "strength"},
			{Name: "confidence", Source: "member.confidence", Kind: MeasureSourceMember, Field: "confidence"},
			{Name: "reliability", Source: "path published_by.reliability", Kind: MeasureSourcePath, Path: []string{"published_by"}, Field: "reliability"},
			{Name: "alignment", Source: "edge published_by/aligned_with.towards", Kind: MeasureSourceEdge, Path: []string{"published_by", "aligned_with"}, Qualifier: "towards"},
		},
		DistinctBy: &MeasureDistinct{Relation: "story", Combine: "max"},
		Rollup:     true, DecayDays: 30,
		Scale:   &MeasureScale{Lo: -100, Hi: 100, Per: 10},
		ACL:     "analysts",
		InForce: true,
	}
	if !reflect.DeepEqual(m, want) {
		t.Errorf("parsed\n %+v\nwant\n %+v", m, want)
	}
}

func TestParseMeasureBody_ConstantFactorAndRollupNo(t *testing.T) {
	body := strings.Replace(standingBody, "@rollup yes", "@rollup no", 1) + "@factor weight = 2.5\n"
	m := newMeasureFixture(nil).check([2]string{"standing", body})[0]
	if !m.InForce || m.Rollup {
		t.Fatalf("in force %v rollup %v, issues %v", m.InForce, m.Rollup, m.Issues)
	}
	last := m.Factors[len(m.Factors)-1]
	if last.Kind != MeasureSourceConstant || last.Value == nil || *last.Value != 2.5 {
		t.Errorf("constant factor = %+v", last)
	}
}

func TestParseMeasureBody_ReservedNamesAreRefused(t *testing.T) {
	for _, name := range []string{"count", "share", "shift", "unplaced"} {
		m := ParseMeasureBody(name, standingBody)
		if m.InForce || !anyIssue(m.Issues, "built-in series") {
			t.Errorf("%s: in force %v, issues %v", name, m.InForce, m.Issues)
		}
	}
	for _, name := range []string{"Standing", "1st", "has space", "a.b"} {
		if m := ParseMeasureBody(name, standingBody); m.InForce {
			t.Errorf("%q is in force; a measure name is lower case [a-z][a-z0-9_-]*", name)
		}
	}
}

func TestParseMeasureBody_MisspeltDirectiveIsAnIssue(t *testing.T) {
	body := strings.Replace(standingBody, "@decay 30d", "@decya 30d", 1)
	m := ParseMeasureBody("standing", body)
	if m.InForce || !anyIssue(m.Issues, "@decya is not a measure directive") {
		t.Fatalf("in force %v, issues %v", m.InForce, m.Issues)
	}
	// A directive another section takes is not a measure's either.
	m = ParseMeasureBody("standing", standingBody+"@domain Claim\n")
	if m.InForce || !anyIssue(m.Issues, "@domain is not a measure directive") {
		t.Fatalf("in force %v, issues %v", m.InForce, m.Issues)
	}
}

func TestParseMeasureBody_MissingRequiredDirectivesAreIssues(t *testing.T) {
	for _, dir := range []string{"@taxonomy", "@members", "@period", "@acl"} {
		var lines []string
		for _, l := range strings.Split(standingBody, "\n") {
			if !strings.HasPrefix(l, dir+" ") {
				lines = append(lines, l)
			}
		}
		m := ParseMeasureBody("standing", strings.Join(lines, "\n"))
		if m.InForce || !anyIssue(m.Issues, dir+" is required") {
			t.Errorf("without %s: in force %v, issues %v", dir, m.InForce, m.Issues)
		}
	}
	m := ParseMeasureBody("standing", "@taxonomy traits\n@members Claim\n@period day by published\n@acl analysts\n")
	if m.InForce || !anyIssue(m.Issues, "at least one @factor") {
		t.Errorf("no factor: in force %v, issues %v", m.InForce, m.Issues)
	}
}

func TestParseMeasureBody_ScaleBounds(t *testing.T) {
	for scale, ok := range map[string]bool{
		"-100 100 per 10": true,
		"0 1 per 0.5":     true,
		"100 -100 per 10": false, // lo above hi
		"5 5 per 1":       false, // lo equal to hi
		"-1 1 per 0":      false,
		"-1 1 per -2":     false,
		"-1 1 by 2":       false,
		"-1 1 per":        false,
		"-1 Inf per 1":    false,
		"NaN 1 per 1":     false,
		"-1 1e400 per 1":  false,
	} {
		m := ParseMeasureBody("standing", strings.Replace(standingBody, "@scale -100 100 per 10", "@scale "+scale, 1))
		if m.InForce != ok {
			t.Errorf("@scale %s: in force %v, want %v (issues %v)", scale, m.InForce, ok, m.Issues)
		}
	}
}

func TestParseMeasureBody_DecayBounds(t *testing.T) {
	for decay, ok := range map[string]bool{
		"1d": true, "3650d": true, "30d": true,
		"0d": false, "3651d": false, "30": false, "4w": false, "-3d": false, "1.5d": false,
		"99999999999999999999d": false,
	} {
		m := ParseMeasureBody("standing", strings.Replace(standingBody, "@decay 30d", "@decay "+decay, 1))
		if m.InForce != ok {
			t.Errorf("@decay %s: in force %v, want %v (issues %v)", decay, m.InForce, ok, m.Issues)
		}
	}
}

func TestParseMeasureBody_PathLongerThanFourIsRefused(t *testing.T) {
	four := ParseMeasureBody("standing", standingBody+"@factor deep = path a/b/c/d.x\n")
	if anyIssue(four.Issues, "at most 4 relations") {
		t.Fatalf("a path of four relations is refused: %v", four.Issues)
	}
	five := ParseMeasureBody("standing", standingBody+"@factor deep = path a/b/c/d/e.x\n")
	if five.InForce || !anyIssue(five.Issues, "at most 4 relations") {
		t.Fatalf("five relations: in force %v, issues %v", five.InForce, five.Issues)
	}
	edge := ParseMeasureBody("standing", standingBody+"@factor deep = edge a/b/c/d/e.x\n")
	if edge.InForce || !anyIssue(edge.Issues, "at most 4 relations") {
		t.Fatalf("an edge of five relations: in force %v, issues %v", edge.InForce, edge.Issues)
	}
}

func TestParseMeasureBody_MalformedFactorsAreIssues(t *testing.T) {
	for _, src := range []string{
		"x placement.polarity", // no =
		"X = 1",                // name case
		"x = placement.",       // no qualifier
		"x = member.a.b",       // dotted field
		"x = path .reliability",
		"x = path published_by", // no field
		"x = edge a//b.q",       // empty step
		"x = reliability",       // not a source
		"x = NaN",               // not finite
		"x = Inf",               // not finite
	} {
		m := ParseMeasureBody("standing", standingBody+"@factor "+src+"\n")
		if m.InForce {
			t.Errorf("@factor %s is in force", src)
		}
	}
	dup := ParseMeasureBody("standing", standingBody+"@factor polarity = 2\n")
	if dup.InForce || !anyIssue(dup.Issues, `two factors are named "polarity"`) {
		t.Errorf("a repeated factor name: %v", dup.Issues)
	}
	twice := ParseMeasureBody("standing", standingBody+"@taxonomy topics\n")
	if twice.InForce || !anyIssue(twice.Issues, "@taxonomy is given more than once") {
		t.Errorf("a repeated @taxonomy: %v", twice.Issues)
	}
}

// Each failure takes the failing measure out of force and leaves its neighbour, which
// declares exactly what it did before, in force.
func TestCheckMeasureReferences_EachFailureTakesOnlyThatEntryOutOfForce(t *testing.T) {
	cases := []struct {
		name string
		from string
		to   string
		edit func(*measureFixture)
		want string
	}{
		{name: "unknown scheme", from: "@taxonomy traits", to: "@taxonomy moods", want: "is not a scheme"},
		{name: "retired scheme", edit: func(f *measureFixture) { f.schemes[0].EntryStatus = "retired" }, want: "retired scheme"},
		{name: "unknown class", from: "@members Claim", to: "@members Rumour", want: "Rumour is not a declared class"},
		{name: "retired class", edit: func(f *measureFixture) { f.classes[3].EntryStatus = "retired" }, want: "Outlet is a retired class"},
		{name: "unknown subject relation", from: "@subject about Person", to: "@subject concerns Person", want: "concerns is not a declared relation"},
		{name: "subject range", from: "@subject about Person", to: "@subject story Person", want: "does not reach Person"},
		{name: "subject domain", from: "@subject about Person", to: "@subject aligned_with Party", want: "does not admit Claim"},
		{name: "period field missing", from: "@period day by published", to: "@period day by printed", want: `no field "printed"`},
		{name: "period field not a date", from: "@period day by published", to: "@period day by confidence", want: "not a date"},
		{name: "member field not a number", from: "member.confidence", to: "member.label", want: "not a number"},
		{name: "placement qualifier missing", from: "placement.strength", to: "placement.weight", want: `no qualifier "weight"`},
		{name: "placement qualifier not numeric", edit: func(f *measureFixture) {
			f.relations[0] = ParseRelationBody("subject", "@qualifiers polarity, strength(low|high)")
		}, want: "not numbers"},
		{name: "path field not a number", from: "published_by.reliability", to: "published_by.name", want: "not a number"},
		{name: "path domain", from: "path published_by.reliability", to: "path aligned_with.reliability", want: "does not admit Claim"},
		{name: "path no range", edit: func(f *measureFixture) {
			f.relations[1] = ParseRelationBody("published_by", "@domain Assertion")
		}, want: "declares no range class"},
		{name: "edge qualifier missing", from: "aligned_with.towards", to: "aligned_with.bias", want: `no qualifier "bias"`},
		{name: "retired relation", edit: func(f *measureFixture) { f.relations[3].EntryStatus = "retired" }, want: "story is a retired relation"},
		{name: "distinct_by domain", from: "@distinct_by story max", to: "@distinct_by aligned_with max", want: "does not admit Claim"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bad := standingBody
			if c.from != "" {
				if !strings.Contains(bad, c.from) {
					t.Fatalf("the example has no %q", c.from)
				}
				bad = strings.Replace(bad, c.from, c.to, 1)
			}
			ms := newMeasureFixture(c.edit).check([2]string{"bad", bad}, [2]string{"other", otherMeasureBody})
			if ms[0].InForce || !anyIssue(ms[0].Issues, c.want) {
				t.Errorf("bad: in force %v, issues %v, want one containing %q", ms[0].InForce, ms[0].Issues, c.want)
			}
			if !ms[1].InForce {
				t.Errorf("other: out of force: %v", ms[1].Issues)
			}
		})
	}
}

// otherMeasureBody names only what no case above breaks.
const otherMeasureBody = "@taxonomy topics\n@members Person\n@period month by born\n@factor one = 1\n@acl readers\n"

func TestCheckMeasureReferences_SecondMeasureOfANameIsOutOfForce(t *testing.T) {
	ms := newMeasureFixture(nil).check([2]string{"standing", standingBody}, [2]string{"standing", standingBody})
	if !ms[0].InForce {
		t.Errorf("the first standing is out of force: %v", ms[0].Issues)
	}
	if ms[1].InForce || !anyIssue(ms[1].Issues, "already named") {
		t.Errorf("the second standing: in force %v, issues %v", ms[1].InForce, ms[1].Issues)
	}
}

func TestCheckMeasureReferences_NoRelationsSectionMakesEveryRelationUnknown(t *testing.T) {
	f := newMeasureFixture(nil)
	ms := []OntologyMeasure{ParseMeasureBody("standing", standingBody)}
	CheckMeasureReferences(ms, EffectiveClasses(f.classes, true), EffectiveRelations(f.relations, false, true), f.schemes)
	if ms[0].InForce || !anyIssue(ms[0].Issues, "is not a declared relation kind") {
		t.Errorf("in force %v, issues %v", ms[0].InForce, ms[0].Issues)
	}
}

func TestParseMeasureBody_LockedIsRead(t *testing.T) {
	m := ParseMeasureBody("standing", standingBody+"@locked\n")
	if !m.Locked || anyIssue(m.Issues, "locked") {
		t.Fatalf("locked %v, issues %v", m.Locked, m.Issues)
	}
	if m := ParseMeasureBody("standing", standingBody+"@locked false\n"); m.Locked || m.InForce {
		t.Fatalf("@locked false: locked %v, in force %v", m.Locked, m.InForce)
	}
}

func anyIssue(issues []string, sub string) bool {
	for _, s := range issues {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
