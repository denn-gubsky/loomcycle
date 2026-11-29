package memory

import (
	"strings"
	"testing"
)

// TestOntologyScheme_PathValueIsNotAReference: @document takes a recorded document id
// (RFC FO 3.4a condition 2). A Path is reported and not followed: a name can be moved
// onto another document, and the reference must keep naming the one chosen.
func TestOntologyScheme_PathValueIsNotAReference(t *testing.T) {
	s := ParseSchemeBody("file-plan", "@origin adopted\n@document /kb/schemes/file-plan\n")
	if s.Document != "" {
		t.Errorf("a Path was taken as the reference: Document = %q", s.Document)
	}
	if !schemeIssueHas(s.Issues, "a Path is not accepted; give the document id") {
		t.Errorf("no issue for a Path value: %v", s.Issues)
	}

	s = ParseSchemeBody("file-plan", "@document 0123456789abcdef0123456789abcdef\n")
	if s.Document != "0123456789abcdef0123456789abcdef" {
		t.Errorf("a document id was not read: Document = %q (issues %v)", s.Document, s.Issues)
	}
	if len(s.Issues) != 0 {
		t.Errorf("a valid reference raised issues: %v", s.Issues)
	}

	for _, bad := range []string{"@document two words", "@document", "@document a/b"} {
		if s := ParseSchemeBody("x", bad+"\n"); s.Document != "" || len(s.Issues) == 0 {
			t.Errorf("%q: Document = %q, issues %v; want no reference and an issue", bad, s.Document, s.Issues)
		}
	}
}

func schemeIssueHas(issues []string, sub string) bool {
	for _, i := range issues {
		if strings.Contains(i, sub) {
			return true
		}
	}
	return false
}
