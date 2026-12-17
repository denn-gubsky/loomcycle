package memory

// ontology_lenses.go — the Lenses section of the ontology document (RFC HU P4).
//
// A lens says how a taxonomy's concepts are compared: a scheme names one with @lens,
// and a scheme without @lens compares them raw. One heading per lens, one directive
// per line.
//
//	## Lenses
//	@section lenses
//
//	### stance
//	Where a text stands between the two poles.
//	@kind subspace
//	@anchors The policy is good and should be kept.
//	@anchors The policy is harmful and should be dropped.
//	@excluding topics
//
// FAIL CLOSED PER ENTRY, as a measure is: a lens shapes every comparison the schemes
// using it make, so a misspelt directive must never quietly turn a subspace lens into
// something else. ANY issue takes that lens out of force; the rest of the section and
// of the ontology stay in force.
//
// This file only reads and checks the definitions. Computing a lens's basis is a later
// phase. Pure: no I/O.

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// SectionLenses is the section kind of the lenses.
const SectionLenses = "lenses"

// Lens kinds.
const (
	// LensKindSubspace compares concepts within the span of the lens's anchor texts.
	LensKindSubspace = "subspace"
	// LensKindRaw compares concepts as they are; it takes no anchors.
	LensKindRaw = "raw"
	// LensKindAspect compares documents by a model's one-sentence answer to the lens's
	// @question (RFC HU P7); it takes no anchors.
	LensKindAspect = "aspect"
)

const (
	// MinLensAnchors and MaxLensAnchors bound a subspace lens's anchors: one anchor
	// spans no comparison, and each anchor is one embedding the basis is built from.
	MinLensAnchors = 2
	MaxLensAnchors = 64
	// MaxLensAnchorRunes bounds one anchor's text: an anchor is a sentence, and the
	// whole text is embedded.
	MaxLensAnchorRunes = 500
	// MaxLensQuestionRunes bounds an aspect lens's question: it is put to the model
	// once per document, so it is a sentence or two, not a prompt.
	MaxLensQuestionRunes = 500
)

// lensDirectives are the directives a lens entry takes. Kept apart from knownDirectives
// for the reason measureDirectives is: the Instances section reads a directive it does
// not know as a relation kind, and `kind` or `anchors` may well be one.
var lensDirectives = map[string]bool{
	"kind": true, "anchors": true, "excluding": true, "question": true, LockedDirective: true,
}

// OntologyLens is one entry of the Lenses section.
type OntologyLens struct {
	Name string `json:"name"`
	// Meaning is the entry's first prose line.
	Meaning string `json:"meaning,omitempty"`
	// Kind is LensKindSubspace, LensKindRaw or LensKindAspect; "" when not given (an
	// issue).
	Kind string `json:"kind,omitempty"`
	// Anchors are a subspace lens's anchor texts, in the order written.
	Anchors []string `json:"anchors,omitempty"`
	// Question is an aspect lens's @question: what the model answers per document.
	Question string `json:"question,omitempty"`
	// Excluding names a scheme of the same ontology (@excluding).
	Excluding string `json:"excluding,omitempty"`
	// InForce is false when the entry has any issue. Derived from Issues, so it is
	// left out of what the content version hashes, as the issues are.
	InForce bool     `json:"in_force"`
	ChunkID string   `json:"chunk_id,omitempty"`
	Issues  []string `json:"issues,omitempty"`
	// EntryStatus is "retired" for a retired lens.
	EntryStatus string `json:"entry_status,omitempty"`
	// Locked: the entry's body carries @locked (RFC FO 3.1a).
	Locked bool `json:"locked,omitempty"`
}

func (l *OntologyLens) issue(s string) { l.Issues = append(l.Issues, s) }

// settle recomputes InForce from the issues.
func (l *OntologyLens) settle() { l.InForce = len(l.Issues) == 0 }

// ParseLensBody reads one lens entry: its name (the heading) and its body. What it can
// check without the rest of the ontology it checks here; CheckLensReferences checks the
// scheme @excluding names.
func ParseLensBody(name, body string) OntologyLens {
	l := OntologyLens{Name: name}
	if !measureNameRe.MatchString(name) {
		l.issue("a lens's name is lower case, a letter then letters, digits, _ or - (" + strconv.Quote(name) + " is not)")
	}
	seen := map[string]bool{}
	once := func(d Directive) bool {
		if seen[d.Name] {
			l.issue("@" + d.Name + " is given more than once")
			return false
		}
		seen[d.Name] = true
		return true
	}
	anchorSeen := map[string]bool{}
	for _, d := range ParseDirectives(body) {
		if !lensDirectives[d.Name] {
			l.issue("@" + d.Name + " is not a lens directive")
			continue
		}
		v := strings.TrimSpace(d.Value)
		switch d.Name {
		case LockedDirective:
			l.Locked = lockedFlag(d, &l.Issues) || l.Locked
		case "kind":
			if !once(d) {
				continue
			}
			switch k := strings.ToLower(v); k {
			case LensKindSubspace, LensKindRaw, LensKindAspect:
				l.Kind = k
			default:
				l.issue("@kind " + strconv.Quote(v) + " is not subspace, raw or aspect")
			}
		case "question":
			if !once(d) {
				continue
			}
			switch {
			case v == "":
				l.issue("@question needs the question's text")
			case utf8.RuneCountInString(v) > MaxLensQuestionRunes:
				l.issue("@question is at most " + strconv.Itoa(MaxLensQuestionRunes) + " characters")
			default:
				l.Question = v
			}
		case "anchors":
			seen["anchors"] = true // repeatable, one anchor per line: never through once
			switch {
			case v == "":
				l.issue("@anchors needs an anchor text")
			case utf8.RuneCountInString(v) > MaxLensAnchorRunes:
				l.issue("an anchor is at most " + strconv.Itoa(MaxLensAnchorRunes) + " characters")
			case anchorSeen[v]:
				l.issue("the anchor " + strconv.Quote(v) + " is given twice")
			default:
				anchorSeen[v] = true
				l.Anchors = append(l.Anchors, v)
			}
		case "excluding":
			if !once(d) {
				continue
			}
			if v == "" {
				l.issue("@excluding takes one scheme name")
				continue
			}
			l.Excluding = v
		}
	}
	switch l.Kind {
	case "":
		if !seen["kind"] {
			l.issue("@kind is required (subspace, raw or aspect)")
		}
	case LensKindRaw:
		if seen["anchors"] {
			l.issue("a raw lens takes no @anchors")
		}
		if seen["question"] {
			l.issue("a raw lens takes no @question")
		}
	case LensKindAspect:
		if !seen["question"] {
			l.issue("an aspect lens needs a @question")
		}
		if questionContinues(body) {
			l.issue("@question is one line; the line after it reads as more of the question")
		}
		if seen["anchors"] {
			l.issue("an aspect lens takes no @anchors")
		}
		// RFC HU P7 D-A7: an aspect vector is no projection of the raw one, so no
		// scheme's directions can be taken out of it yet.
		if seen["excluding"] {
			l.issue("an aspect lens takes no @excluding")
		}
	case LensKindSubspace:
		if seen["question"] {
			l.issue("a subspace lens takes no @question")
		}
		if n := len(l.Anchors); n < MinLensAnchors || n > MaxLensAnchors {
			l.issue("a subspace lens takes " + strconv.Itoa(MinLensAnchors) + " to " + strconv.Itoa(MaxLensAnchors) +
				" @anchors (it has " + strconv.Itoa(n) + ")")
		}
	}
	l.Meaning = firstProseLine(body)
	l.settle()
	return l
}

// questionContinues reports whether the line after a @question line is prose: a
// question wrapped onto a second line, whose rest the directive would silently drop.
// The model would then be asked half a question, so it is an issue, not a guess.
func questionContinues(body string) bool {
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		t := strings.TrimSpace(line)
		isQuestion := false
		if m := bareDirectiveRe.FindStringSubmatch(t); m != nil {
			isQuestion = strings.EqualFold(m[1], "question")
		} else if strings.HasPrefix(t, "- ") {
			isQuestion = strings.EqualFold(firstBackticked(t), "@question")
		}
		if !isQuestion || i+1 >= len(lines) {
			continue
		}
		next := strings.TrimSpace(lines[i+1])
		if next != "" && !strings.HasPrefix(next, "@") && !strings.HasPrefix(next, "-") &&
			!strings.HasPrefix(next, "#") && !strings.HasPrefix(next, "```") {
			return true
		}
	}
	return false
}

// CheckLensReferences checks the names the lenses and the schemes give each other, and
// edits both in place. schemes are the Schemes section's schemes.
//
// A lens: a second lens of a name already taken is out of force (the first keeps it,
// as for measures), and @excluding must name a scheme. Any issue takes it out of force.
//
// A scheme: @lens must name a lens in force, live, whose @excluding is not the scheme
// itself. A failed @lens is a scheme ISSUE, as a @projects class that does not exist is
// — a scheme has no in-force flag, and its concepts and placements do not depend on the
// lens. The name is kept as written, so whatever later computes with the lens looks it
// up again and finds it unusable; it must refuse, never fall back to raw.
func CheckLensReferences(lenses []OntologyLens, schemes []OntologyScheme) {
	taken := map[string]bool{}
	for i := range lenses {
		l := &lenses[i]
		if taken[l.Name] {
			l.issue("another lens is already named " + strconv.Quote(l.Name) + "; the first one is in force")
		}
		taken[l.Name] = true
		if l.Excluding != "" {
			if _, ok := measureScheme(schemes, l.Excluding); !ok {
				l.issue("@excluding " + l.Excluding + " is not a scheme of the Schemes section")
			}
		}
		l.settle()
	}
	for i := range schemes {
		s := &schemes[i]
		if s.Lens == "" {
			continue
		}
		l, ok := lensNamed(lenses, s.Lens)
		switch {
		case !ok:
			s.Issues = append(s.Issues, "@lens "+strconv.Quote(s.Lens)+" is not a lens of the Lenses section")
		case l.EntryStatus != "":
			s.Issues = append(s.Issues, "@lens "+strconv.Quote(s.Lens)+" names a retired lens")
		case !l.InForce:
			s.Issues = append(s.Issues, "@lens "+strconv.Quote(s.Lens)+" names a lens that is not in force")
		case l.Excluding != "" && sameScheme(*s, l.Excluding):
			s.Issues = append(s.Issues, "@lens "+strconv.Quote(s.Lens)+" excludes this scheme itself (@excluding "+l.Excluding+")")
		}
	}
}

// lensNamed is the FIRST lens of the name: a later duplicate is out of force and must
// not shadow it.
func lensNamed(lenses []OntologyLens, name string) (OntologyLens, bool) {
	for _, l := range lenses {
		if l.Name == name {
			return l, true
		}
	}
	return OntologyLens{}, false
}

// sameScheme reports whether name names s, as measureScheme matches a name.
func sameScheme(s OntologyScheme, name string) bool {
	_, ok := measureScheme([]OntologyScheme{s}, name)
	return ok
}
