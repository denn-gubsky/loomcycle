package memory

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// RFC HU P4 — the Lenses section and a scheme's @lens: the parser and the checks.

const stanceBody = "Where a text stands between the two poles.\n" +
	"@kind subspace\n" +
	"@anchors The policy is good and should be kept.\n" +
	"@anchors The policy is harmful and should be dropped.\n" +
	"@excluding topics\n"

// checkLenses parses each lens body under its name and checks them against schemes, as
// the reader does.
func checkLenses(schemes []OntologyScheme, entries ...[2]string) []OntologyLens {
	var ls []OntologyLens
	for _, e := range entries {
		ls = append(ls, ParseLensBody(e[0], e[1]))
	}
	CheckLensReferences(ls, schemes)
	return ls
}

func anchorLines(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString("@anchors anchor number " + strconv.Itoa(i) + "\n")
	}
	return b.String()
}

func TestSectionKind_LensesIsASectionKind(t *testing.T) {
	if got := SectionKind("@section lenses\n"); got != SectionLenses {
		t.Fatalf("SectionKind = %q, want %q", got, SectionLenses)
	}
	if iss := SectionIssue("@section lenses\n"); iss != "" {
		t.Fatalf("SectionIssue = %q, want none", iss)
	}
}

func TestParseLensBody_SubspaceLensReadsInForce(t *testing.T) {
	ls := checkLenses([]OntologyScheme{{Name: "topics"}}, [2]string{"stance", stanceBody})
	l := ls[0]
	if !l.InForce || len(l.Issues) != 0 {
		t.Fatalf("lens out of force: %v", l.Issues)
	}
	want := OntologyLens{
		Name: "stance", Meaning: "Where a text stands between the two poles.", Kind: LensKindSubspace,
		Anchors:   []string{"The policy is good and should be kept.", "The policy is harmful and should be dropped."},
		Excluding: "topics", InForce: true,
	}
	if !reflect.DeepEqual(l, want) {
		t.Fatalf("lens = %+v\nwant %+v", l, want)
	}
}

func TestParseLensBody_RawLensWithNoAnchorsIsInForce(t *testing.T) {
	l := ParseLensBody("plain", "@kind raw\n@locked\n")
	if !l.InForce || l.Kind != LensKindRaw || !l.Locked {
		t.Fatalf("raw lens = %+v", l)
	}
}

func TestParseLensBody_EachMalformedEntryIsOutOfForce(t *testing.T) {
	long := "@anchors " + strings.Repeat("x", MaxLensAnchorRunes+1) + "\n@anchors b\n"
	for _, tc := range []struct {
		name, lens, body, issue string
	}{
		{"missing kind", "a", "@anchors x\n@anchors y\n", "@kind is required"},
		{"unknown kind", "a", "@kind cosine\n", "is not subspace, raw or aspect"},
		{"raw with anchors", "a", "@kind raw\n@anchors x\n", "a raw lens takes no @anchors"},
		{"one anchor", "a", "@kind subspace\n@anchors x\n", "it has 1"},
		{"too many anchors", "a", "@kind subspace\n" + anchorLines(MaxLensAnchors+1), "it has 65"},
		{"empty anchor", "a", "@kind subspace\n@anchors x\n@anchors y\n- `@anchors`\n", "needs an anchor text"},
		{"long anchor", "a", "@kind subspace\n@anchors a\n" + long, "at most"},
		{"duplicate anchor", "a", "@kind subspace\n@anchors x\n@anchors x\n@anchors y\n", "given twice"},
		{"unknown directive", "a", "@kind raw\n@taxonomy traits\n", "@taxonomy is not a lens directive"},
		{"kind twice", "a", "@kind raw\n@kind raw\n", "more than once"},
		{"bad name", "Stance", "@kind raw\n", "lower case"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := ParseLensBody(tc.lens, tc.body)
			if l.InForce {
				t.Fatalf("lens in force; want out of force with %q", tc.issue)
			}
			if !hasIssue(l.Issues, tc.issue) {
				t.Fatalf("issues = %v, want one containing %q", l.Issues, tc.issue)
			}
		})
	}
}

const purposeQuestion = "Which need of its reader does this document serve? Do not name its subject."

func TestParseLensBody_AspectLensReadsInForceWithItsQuestion(t *testing.T) {
	body := "What a document is for.\n@kind aspect\n@question " + purposeQuestion + "\n"
	l := ParseLensBody("purpose", body)
	want := OntologyLens{
		Name: "purpose", Meaning: "What a document is for.", Kind: LensKindAspect,
		Question: purposeQuestion, InForce: true,
	}
	if !reflect.DeepEqual(l, want) {
		t.Fatalf("lens = %+v\nwant %+v", l, want)
	}
	// The bullet spelling reads the same question.
	if b := ParseLensBody("purpose", "@kind aspect\n- `@question` "+purposeQuestion+"\n"); !b.InForce || b.Question != purposeQuestion {
		t.Fatalf("bullet lens = %+v", b)
	}
}

func TestParseLensBody_EachMalformedAspectEntryIsOutOfForce(t *testing.T) {
	q := "@question " + purposeQuestion + "\n"
	for _, tc := range []struct {
		name, body, issue string
	}{
		{"missing question", "@kind aspect\n", "an aspect lens needs a @question"},
		{"empty question", "@kind aspect\n- `@question`\n", "@question needs the question's text"},
		{"two questions", "@kind aspect\n" + q + "@question Another one?\n", "@question is given more than once"},
		{"multi-line question", "@kind aspect\n@question Which need of its reader\ndoes this document serve?\n", "@question is one line"},
		{"long question", "@kind aspect\n@question " + strings.Repeat("x", MaxLensQuestionRunes+1) + "\n", "@question is at most 500 characters"},
		{"anchors on aspect", "@kind aspect\n" + q + "@anchors x\n@anchors y\n", "an aspect lens takes no @anchors"},
		{"excluding on aspect", "@kind aspect\n" + q + "@excluding topics\n", "an aspect lens takes no @excluding"},
		{"question on subspace", "@kind subspace\n@anchors x\n@anchors y\n" + q, "a subspace lens takes no @question"},
		{"question on raw", "@kind raw\n" + q, "a raw lens takes no @question"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := ParseLensBody("purpose", tc.body)
			if l.InForce {
				t.Fatalf("lens in force; want out of force with %q", tc.issue)
			}
			if !hasIssue(l.Issues, tc.issue) {
				t.Fatalf("issues = %v, want one containing %q", l.Issues, tc.issue)
			}
		})
	}
}

func TestParseLensBody_QuestionOfFiveHundredRunesIsAccepted(t *testing.T) {
	if l := ParseLensBody("wide", "@kind aspect\n@question "+strings.Repeat("я", MaxLensQuestionRunes)+"\n"); !l.InForce {
		t.Fatalf("500-rune question out of force: %v", l.Issues)
	}
}

func TestParseLensBody_SixtyFourAnchorsAreAccepted(t *testing.T) {
	if l := ParseLensBody("wide", "@kind subspace\n"+anchorLines(MaxLensAnchors)); !l.InForce {
		t.Fatalf("64 anchors out of force: %v", l.Issues)
	}
}

func TestCheckLensReferences_ExcludingUnknownSchemeTakesLensOutOfForce(t *testing.T) {
	ls := checkLenses([]OntologyScheme{{Name: "traits"}}, [2]string{"stance", stanceBody})
	if ls[0].InForce || !hasIssue(ls[0].Issues, "@excluding topics is not a scheme") {
		t.Fatalf("lens = %+v", ls[0])
	}
}

func TestCheckLensReferences_SecondLensOfANameIsOutOfForce(t *testing.T) {
	ls := checkLenses(nil, [2]string{"plain", "@kind raw\n"}, [2]string{"plain", "@kind raw\n"})
	if !ls[0].InForce || ls[1].InForce {
		t.Fatalf("first in force %v, second in force %v; want true, false", ls[0].InForce, ls[1].InForce)
	}
}

func TestParseSchemeBody_LensIsRead(t *testing.T) {
	s := ParseSchemeBody("traits", "@lens stance\n")
	if s.Lens != "stance" || len(s.Issues) != 0 {
		t.Fatalf("scheme = %+v", s)
	}
	if s := ParseSchemeBody("traits", "@lens two words\n"); s.Lens != "" || !hasIssue(s.Issues, "one lens name") {
		t.Fatalf("two-word @lens: %+v", s)
	}
}

func TestCheckLensReferences_SchemeLensResolution(t *testing.T) {
	for _, tc := range []struct {
		name, scheme, issue string
		lenses              [][2]string
		retire              bool
	}{
		{name: "resolves", scheme: "traits", lenses: [][2]string{{"stance", stanceBody}}},
		{name: "unknown lens", scheme: "traits", issue: "is not a lens of the Lenses section"},
		{name: "out of force", scheme: "traits", lenses: [][2]string{{"stance", "@kind subspace\n@anchors x\n"}},
			issue: "not in force"},
		{name: "retired", scheme: "traits", lenses: [][2]string{{"stance", stanceBody}}, retire: true,
			issue: "retired lens"},
		{name: "excludes itself", scheme: "topics", lenses: [][2]string{{"stance", stanceBody}},
			issue: "excludes this scheme itself"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schemes := []OntologyScheme{ParseSchemeBody("traits", "@lens stance\n"), ParseSchemeBody("topics", "@lens stance\n")}
			var ls []OntologyLens
			for _, e := range tc.lenses {
				ls = append(ls, ParseLensBody(e[0], e[1]))
			}
			if tc.retire {
				ls[0].EntryStatus = "retired"
			}
			CheckLensReferences(ls, schemes)
			s := schemes[0]
			if tc.scheme == "topics" {
				s = schemes[1]
			}
			if tc.issue == "" {
				if len(s.Issues) != 0 {
					t.Fatalf("scheme issues = %v, want none", s.Issues)
				}
				return
			}
			if !hasIssue(s.Issues, tc.issue) {
				t.Fatalf("scheme issues = %v, want one containing %q", s.Issues, tc.issue)
			}
			if s.Lens != "stance" {
				t.Fatalf("scheme Lens = %q; the name must be kept as written", s.Lens)
			}
		})
	}
}
