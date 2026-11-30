package memory

// ontology_questions.go — the Questions section of the ontology document (RFC GQ P7.1,
// the D14 format the owner approved on 2026-11-30).
//
// A competency question is a question the knowledge base must keep answering: one
// chunk per question, the title is the question, the body names the documents a plain
// search for it should find.
//
//	## Questions
//	@section questions
//
//	### Which document sets the retention period for client files?
//	@expect key policy:retention-schedule
//	@expect work law:xx/123#article-12/paragraph-3
//	@expect path /policies/retention
//
// Questions are not entries: no status, no @locked, no proposals. A bad line is an
// issue on its question and is ignored; nothing here takes anything else out of force.
//
// IN FORCE SINCE P7.2. SectionQuestions is in SectionKinds() and the ontology reader
// reads the section with its own arm (internal/tools/builtin/document_ontology_questions.go),
// so a question is never read as a class.
//
// This file parses one chunk; the reader walks the section (P7.2) and the plan resolves
// the sources (P7.4). Pure: no I/O.

import (
	"strconv"
	"strings"
)

// SectionQuestions is the section kind of the competency questions.
const SectionQuestions = "questions"

// ExpectDirective is the one directive a question takes.
const ExpectDirective = "expect"

// The forms an @expect line takes.
const (
	ExpectFormKey  = "key"  // key <identity key>
	ExpectFormWork = "work" // work <work key>#<anchor>
	ExpectFormPath = "path" // path <Path>
)

// Limits of the section. Starting values, not measured (plan §8.12).
const (
	// MaxQuestionsPerSection bounds the questions one section holds; the rest are
	// cut, with an issue. Each costs an embedding and a search when the plan runs them.
	MaxQuestionsPerSection = 200
	// MaxExpectPerQuestion bounds the @expect lines one question reads.
	MaxExpectPerQuestion = 10
	// MaxQuestionDepth bounds how deep under the section a chunk is read.
	MaxQuestionDepth = 8
)

// IssueQuestionNeedsExpect is the issue of a chunk under the section with no @expect
// and no children: neither a question nor a group heading.
const IssueQuestionNeedsExpect = "a question needs at least one @expect"

// QuestionSource is one @expect line that was read.
type QuestionSource struct {
	// Form is one of the ExpectForm* values.
	Form string `json:"form"`
	// Value is the text after the form, as written.
	Value string `json:"value"`
	// WorkKey and Anchor are a work source's value split on its last '#'.
	WorkKey string `json:"work_key,omitempty"`
	Anchor  string `json:"anchor,omitempty"`
}

// OntologyQuestion is one question of the Questions section.
type OntologyQuestion struct {
	// ChunkID is the question's chunk; Groups are the titles of the group headings
	// above it, outermost first. Both are set by the reader, not by ParseQuestion.
	ChunkID  string           `json:"chunk_id,omitempty"`
	Question string           `json:"question"`
	Groups   []string         `json:"groups,omitempty"`
	Sources  []QuestionSource `json:"sources,omitempty"`
	Issues   []string         `json:"issues,omitempty"`
}

func (q *OntologyQuestion) issue(s string) { q.Issues = append(q.Issues, s) }

// QuestionChunkKind is what a chunk under the Questions section is.
type QuestionChunkKind int

const (
	// QuestionChunkQuestion has at least one @expect line.
	QuestionChunkQuestion QuestionChunkKind = iota
	// QuestionChunkGroup has none and has children: a heading that only groups.
	QuestionChunkGroup
	// QuestionChunkEmpty has neither; it is read with IssueQuestionNeedsExpect.
	QuestionChunkEmpty
)

// ClassifyQuestionChunk says what a chunk under the Questions section is. An @expect
// line counts whatever its form, so a question whose only line is malformed is still a
// question, and its issue says why.
func ClassifyQuestionChunk(body string, hasChildren bool) QuestionChunkKind {
	for _, d := range questionDirectives(body) {
		if d.Name == ExpectDirective {
			return QuestionChunkQuestion
		}
	}
	if hasChildren {
		return QuestionChunkGroup
	}
	return QuestionChunkEmpty
}

// ParseQuestion reads one question chunk: its title is the question, its body the
// @expect lines. Whether a source resolves is not checked here (P7.4).
func ParseQuestion(title, body string) OntologyQuestion {
	q := OntologyQuestion{Question: strings.TrimSpace(title)}
	if q.Question == "" {
		q.issue("a question needs a title: it is the search query")
	}
	expects, cut := 0, false
	for _, d := range questionDirectives(body) {
		if d.Name != ExpectDirective {
			q.issue("@" + d.Name + " is not a question directive; ignored")
			continue
		}
		expects++
		if expects > MaxExpectPerQuestion {
			cut = true
			continue
		}
		if s, why := parseExpect(strings.TrimSpace(d.Value)); why != "" {
			q.issue("@expect " + strings.TrimSpace(d.Value) + ": " + why)
		} else {
			q.Sources = append(q.Sources, s)
		}
	}
	if cut {
		q.issue("a question reads at most " + strconv.Itoa(MaxExpectPerQuestion) + " @expect lines; " +
			strconv.Itoa(expects-MaxExpectPerQuestion) + " more were cut")
	}
	return q
}

// parseExpect reads `<form> <value>`; a non-empty reason means the line is ignored.
func parseExpect(v string) (QuestionSource, string) {
	// Before the form: a chunk id is refused in every form, and a bare one is the
	// likeliest mistake, so it gets this issue rather than "unknown form".
	for _, w := range strings.FieldsFunc(v, func(r rune) bool { return r == ' ' || r == '\t' || r == '#' }) {
		if isChunkIDLike(w) {
			return QuestionSource{}, "a chunk id is not an expected source"
		}
	}
	form, value := v, ""
	if i := strings.IndexAny(v, " \t"); i >= 0 {
		form, value = v[:i], strings.TrimSpace(v[i+1:])
	}
	switch form {
	case ExpectFormKey, ExpectFormPath:
		if value == "" {
			return QuestionSource{}, form + " needs a value"
		}
		return QuestionSource{Form: form, Value: value}, ""
	case ExpectFormWork:
		i := strings.LastIndex(value, "#")
		if i < 0 || i == len(value)-1 {
			return QuestionSource{}, "work needs <work key>#<anchor>"
		}
		if i == 0 {
			return QuestionSource{}, "work needs a work key before the #"
		}
		return QuestionSource{Form: form, Value: value, WorkKey: value[:i], Anchor: value[i+1:]}, ""
	default:
		return QuestionSource{}, "the form is not key, work or path; ignored"
	}
}

// isChunkIDLike: 32 hex digits, the shape of a chunk or document id.
func isChunkIDLike(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F') {
			return false
		}
	}
	return true
}

// questionDirectives are the directives of a question body, with nothing inside a ```
// fence read in either spelling. ParseDirectives still reads a bullet directive inside
// a fence, for documents written before that rule; this section is new, so an example
// in a fence is never a source.
func questionDirectives(body string) []Directive {
	var kept []string
	inFence := false
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			continue
		}
		if !inFence {
			kept = append(kept, line)
		}
	}
	return ParseDirectives(strings.Join(kept, "\n"))
}
