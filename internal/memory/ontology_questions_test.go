package memory

import (
	"reflect"
	"strings"
	"testing"
)

// RFC GQ P7.1 — the Questions section's parser (D14).

const questionChunkID = "0123456789abcdef0123456789abcdef"

func hasIssue(issues []string, sub string) bool {
	for _, s := range issues {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func TestParseQuestion_ThreeFormsAreRead(t *testing.T) {
	body := "Prose about the question.\n" +
		"@expect key policy:retention-schedule\n" +
		"@expect work law:xx/123#article-12/paragraph-3\n" +
		"- `@expect` path /policies/retention\n" +
		"@expect work law:a#b#c\n"
	q := ParseQuestion("  Which document sets the retention period?  ", body)
	if len(q.Issues) != 0 {
		t.Fatalf("issues = %v, want none", q.Issues)
	}
	if q.Question != "Which document sets the retention period?" {
		t.Fatalf("question = %q", q.Question)
	}
	want := []QuestionSource{
		{Form: ExpectFormKey, Value: "policy:retention-schedule"},
		{Form: ExpectFormWork, Value: "law:xx/123#article-12/paragraph-3", WorkKey: "law:xx/123", Anchor: "article-12/paragraph-3"},
		{Form: ExpectFormPath, Value: "/policies/retention"},
		// split on the LAST '#'
		{Form: ExpectFormWork, Value: "law:a#b#c", WorkKey: "law:a#b", Anchor: "c"},
	}
	if !reflect.DeepEqual(q.Sources, want) {
		t.Fatalf("sources = %+v\nwant %+v", q.Sources, want)
	}
}

func TestParseQuestion_ChunkIDIsAnIssueNotASource(t *testing.T) {
	for _, line := range []string{
		"@expect key " + questionChunkID,
		"@expect work " + questionChunkID + "#article-1",
		"@expect work law:xx/1#" + strings.ToUpper(questionChunkID),
		"@expect path " + questionChunkID,
		"@expect " + questionChunkID,
	} {
		q := ParseQuestion("Q?", line)
		if len(q.Sources) != 0 {
			t.Errorf("%q: sources = %+v, want none", line, q.Sources)
		}
		if len(q.Issues) != 1 || !hasIssue(q.Issues, "a chunk id is not an expected source") {
			t.Errorf("%q: issues = %v, want the chunk-id issue", line, q.Issues)
		}
	}
}

func TestParseQuestion_UnknownFormIsAnIssueAndIgnored(t *testing.T) {
	q := ParseQuestion("Q?", "@expect doc policy:x\n@expect\n@expect key policy:y\n")
	want := []QuestionSource{{Form: ExpectFormKey, Value: "policy:y"}}
	if !reflect.DeepEqual(q.Sources, want) {
		t.Fatalf("sources = %+v, want only the key line", q.Sources)
	}
	if len(q.Issues) != 2 || !hasIssue(q.Issues[:1], "not key, work or path") || !hasIssue(q.Issues[1:], "not key, work or path") {
		t.Fatalf("issues = %v, want two unknown-form issues", q.Issues)
	}
}

func TestParseQuestion_WorkWithoutAnchorIsAnIssue(t *testing.T) {
	for _, line := range []string{"@expect work law:xx/123", "@expect work law:xx/123#", "@expect work #article-1"} {
		q := ParseQuestion("Q?", line)
		if len(q.Sources) != 0 || len(q.Issues) != 1 || !hasIssue(q.Issues, "work needs") {
			t.Errorf("%q: sources = %+v, issues = %v; want no source and one work issue", line, q.Sources, q.Issues)
		}
	}
}

func TestParseQuestion_OtherDirectiveIsAnIssue(t *testing.T) {
	q := ParseQuestion("Q?", "@locked\n@as_of 2026-01-01\n@proposed\n@expect key policy:x\n")
	if want := []QuestionSource{{Form: ExpectFormKey, Value: "policy:x"}}; !reflect.DeepEqual(q.Sources, want) {
		t.Fatalf("sources = %+v", q.Sources)
	}
	for _, d := range []string{"@locked", "@as_of", "@proposed"} {
		if !hasIssue(q.Issues, d+" is not a question directive") {
			t.Errorf("issues = %v, want one for %s", q.Issues, d)
		}
	}
	if len(q.Issues) != 3 {
		t.Fatalf("issues = %v, want 3", q.Issues)
	}
}

func TestParseQuestion_ExpectInAFenceIsNotRead(t *testing.T) {
	body := "An example:\n" +
		"```markdown\n" +
		"@expect key policy:example\n" +
		"- `@expect` path /example\n" +
		"```\n" +
		"@expect path /policies/real\n"
	q := ParseQuestion("Q?", body)
	if want := []QuestionSource{{Form: ExpectFormPath, Value: "/policies/real"}}; !reflect.DeepEqual(q.Sources, want) {
		t.Fatalf("sources = %+v, want only the line outside the fence", q.Sources)
	}
	if len(q.Issues) != 0 {
		t.Fatalf("issues = %v", q.Issues)
	}
	// A body whose only @expect is in a fence is not a question.
	fenced := "```\n- `@expect` key policy:x\n```\n"
	if k := ClassifyQuestionChunk(fenced, false); k != QuestionChunkEmpty {
		t.Fatalf("fenced-only chunk = %v, want empty", k)
	}
}

func TestParseQuestion_EleventhExpectIsCut(t *testing.T) {
	var b strings.Builder
	for i := 0; i < MaxExpectPerQuestion+2; i++ {
		b.WriteString("@expect path /p/" + string(rune('a'+i)) + "\n")
	}
	q := ParseQuestion("Q?", b.String())
	if len(q.Sources) != MaxExpectPerQuestion {
		t.Fatalf("sources = %d, want %d", len(q.Sources), MaxExpectPerQuestion)
	}
	if q.Sources[MaxExpectPerQuestion-1].Value != "/p/j" {
		t.Fatalf("last source = %q, want the tenth line", q.Sources[MaxExpectPerQuestion-1].Value)
	}
	if len(q.Issues) != 1 || !hasIssue(q.Issues, "2 more were cut") {
		t.Fatalf("issues = %v, want one cut issue", q.Issues)
	}
}

func TestParseQuestion_EmptyTitleIsAnIssue(t *testing.T) {
	q := ParseQuestion("  ", "@expect key policy:x")
	if !hasIssue(q.Issues, "needs a title") {
		t.Fatalf("issues = %v", q.Issues)
	}
}

func TestClassifyQuestionChunk_QuestionGroupOrEmpty(t *testing.T) {
	cases := []struct {
		body     string
		children bool
		want     QuestionChunkKind
	}{
		{"@expect key policy:x", false, QuestionChunkQuestion},
		{"@expect nonsense", true, QuestionChunkQuestion}, // a malformed line still makes a question
		{"Retention questions.", true, QuestionChunkGroup},
		{"Retention questions.", false, QuestionChunkEmpty},
		{"@locked", false, QuestionChunkEmpty},
	}
	for _, c := range cases {
		if got := ClassifyQuestionChunk(c.body, c.children); got != c.want {
			t.Errorf("%q children=%v: %v, want %v", c.body, c.children, got, c.want)
		}
	}
}

// Until P7.2 lands the reader arm, `@section questions` must stay an unknown kind and
// take its subtree out of force: the reader reads a known kind with no arm as classes.
func TestSectionQuestions_IsNotYetAKnownKind(t *testing.T) {
	for _, k := range SectionKinds() {
		if k == SectionQuestions {
			t.Fatal("SectionQuestions is in SectionKinds() before its reader arm (P7.2)")
		}
	}
	body := "@section " + SectionQuestions
	if SectionKind(body) != "" || SectionIssue(body) == "" {
		t.Fatalf("SectionKind = %q, SectionIssue = %q; want the unknown-kind issue", SectionKind(body), SectionIssue(body))
	}
}
