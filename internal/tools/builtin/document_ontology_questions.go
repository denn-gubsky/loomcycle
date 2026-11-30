package builtin

// document_ontology_questions.go — the ontology reader's Questions arm (RFC GQ P7.2,
// the D14 format). What a reader off the operator plane is not shown of the section is
// document_ontology_questions_withhold.go.
//
// QUESTIONS ARE NOT ENTRIES. They live in their own list (OntologyRead.Questions), so
// the prompt renders, the content version, the plan's entries and the agent-facing
// read.Issues — all built from the typed lists — never see them unless code names them.
// A question's issues stay on the question; the section's own (a proposal under it, a
// chunk too deep, the cap) go to QuestionIssues, never to read.Issues.

import (
	"strconv"
	"strings"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
)

// questionsRead is the Questions section as the reader read it.
type questionsRead struct {
	questions []memrank.OntologyQuestion
	issues    []string
	// subtree is every chunk at or under the section header, read or not: what a
	// reader off the operator plane is not shown.
	subtree map[string]bool
}

// readQuestions walks the Questions section. Groups only nest: a chunk with no @expect
// and with children is a heading, and its title is part of each question's group path
// beneath it. A proposed or rejected chunk is not read (questions take no proposals),
// nor is a chunk deeper than MaxQuestionDepth; past MaxQuestionsPerSection the rest are
// cut. Each of these is an issue of the section, not of the document.
func readQuestions(kids map[string][]ontologyChunk, section string, bodyOf func(string) string) questionsRead {
	var out questionsRead
	if section == "" {
		return out // kids[""] is the root's own row: no section must read as no questions
	}
	out.subtree = map[string]bool{}
	var mark func(id string)
	mark = func(id string) {
		if out.subtree[id] {
			return // the tree cannot cycle; this bounds the walk all the same
		}
		out.subtree[id] = true
		for _, k := range kids[id] {
			mark(k.id)
		}
	}
	mark(section)

	titleOf := func(c ontologyChunk) string {
		if t := strings.TrimSpace(c.title); t != "" {
			return t
		}
		return memrank.FirstHeadingName(bodyOf(c.id))
	}
	cut := 0
	var walk func(chunks []ontologyChunk, groups []string, depth int)
	walk = func(chunks []ontologyChunk, groups []string, depth int) {
		for _, c := range chunks {
			if memrank.IsInertEntityStatus(c.status) {
				out.issues = append(out.issues, strconv.Quote(strings.TrimSpace(c.title))+
					": questions take no proposals; the chunk and what is under it are not read")
				continue
			}
			if depth > memrank.MaxQuestionDepth {
				out.issues = append(out.issues, strconv.Quote(strings.TrimSpace(c.title))+" is more than "+
					strconv.Itoa(memrank.MaxQuestionDepth)+" levels under the Questions section; it is not read")
				continue
			}
			body := bodyOf(c.id)
			kind := memrank.ClassifyQuestionChunk(body, len(kids[c.id]) > 0)
			if kind == memrank.QuestionChunkGroup {
				walk(kids[c.id], append(append([]string(nil), groups...), titleOf(c)), depth+1)
				continue
			}
			if len(out.questions) >= memrank.MaxQuestionsPerSection {
				cut++
				continue
			}
			q := memrank.ParseQuestion(titleOf(c), body)
			if kind == memrank.QuestionChunkEmpty {
				q.Issues = append([]string{memrank.IssueQuestionNeedsExpect}, q.Issues...)
			}
			if n := len(kids[c.id]); n > 0 {
				q.Issues = append(q.Issues, "questions do not nest: the "+strconv.Itoa(n)+
					" chunk(s) under this question are not read")
			}
			q.ChunkID = c.id
			if len(groups) > 0 {
				q.Groups = append([]string(nil), groups...)
			}
			out.questions = append(out.questions, q)
		}
	}
	walk(kids[section], nil, 1)
	if cut > 0 {
		out.issues = append(out.issues, "the Questions section reads at most "+
			strconv.Itoa(memrank.MaxQuestionsPerSection)+" questions; "+strconv.Itoa(cut)+" more were cut")
	}
	return out
}
