package builtin

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// query_chunks with a document_id and no sql is one document's chunk list (the
// explorer's outline): a reader denied part of the scope is asked about that
// document, as get_document asks. Every other shape of the op reads the whole
// scope and is still refused to that reader.

// queryChunksMarker is in every title, body, tag and brief of the denied document.
const queryChunksMarker = "zq-withheld-marker"

type queryChunksDocs struct {
	restricted, restrictedChunk, public, publicChunk string
}

// seedQueryChunksDocs files /kb/restricted/plan and /kb/public/notes in the tenant
// scope, each with one typed, tagged, draft chunk, and an annotation on the
// restricted document's root, written by an operator with no set.
func seedQueryChunksDocs(t *testing.T, d *Document, base context.Context) queryChunksDocs {
	t.Helper()
	op := annOperator(base)
	mk := func(path, title string) (string, string) {
		out, r := docExec(t, d, op, `{"op":"create_document","scope":"tenant","title":"`+title+`","path":"`+path+`"}`)
		if r.IsError {
			t.Fatalf("create_document %s: %s", path, r.Text)
		}
		doc := out["document_id"].(string)
		out, r = docExec(t, d, op, `{"op":"create_chunk","scope":"tenant","document_id":"`+doc+`","title":"`+title+` part","type":"note","status":"draft","body":"`+title+` body"}`)
		if r.IsError {
			t.Fatalf("create_chunk %s: %s", path, r.Text)
		}
		chunk := out["id"].(string)
		if _, r := docExec(t, d, op, `{"op":"add_tags","scope":"tenant","id":"`+chunk+`","tags":["area/shared"]}`); r.IsError {
			t.Fatalf("add_tags %s: %s", path, r.Text)
		}
		return doc, chunk
	}
	var s queryChunksDocs
	s.restricted, s.restrictedChunk = mk("/kb/restricted/plan", "Plan "+queryChunksMarker)
	s.public, s.publicChunk = mk("/kb/public/notes", "Notes")
	annWrite(t, d, op, `"document_id":"`+s.restricted+`"`, "Brief "+queryChunksMarker)
	return s
}

// partialReadDeny is a member who may use the tenant scope (enforce allows
// nothing without an allow) except reading /kb/restricted.
func partialReadDeny(t *testing.T) *authz.Effective {
	return aclSet(t,
		authz.Rule{Effect: authz.Allow, Actions: []string{"read", "write", "link", "propose"}, Resources: []string{"document:tenant"}},
		authz.Rule{Effect: authz.Deny, Actions: []string{"read"}, Resources: []string{"document:tenant:/kb/restricted/**"}})
}

var aclModes = []authz.Mode{authz.ModeCompat, authz.ModeShadow, authz.ModeEnforce}

func TestDocumentACL_QueryChunksByDocumentIDAsksAboutThatDocumentOnly(t *testing.T) {
	d, base, _ := documentFixture(t)
	s := seedQueryChunksDocs(t, d, base)
	eff := partialReadDeny(t)
	for _, mode := range aclModes {
		call := authz.WithMode(tenantDocCtx(base, eff), mode)
		enforced := mode != authz.ModeShadow
		expect := func(what string, refused bool, body string) {
			t.Helper()
			_, r := docExec(t, d, call, body)
			if refused {
				refusedByACL(t, string(mode)+": "+what, r)
			} else {
				allowed(t, string(mode)+": "+what, r)
			}
		}

		// The outline of a readable document opens.
		expect("query_chunks of /kb/public/notes", false,
			`{"op":"query_chunks","scope":"tenant","document_id":"`+s.public+`","limit":1000,"with_summary":true}`)

		// A denied document: the answer get_document gives, a refusal.
		expect("get_document /kb/restricted/plan", enforced,
			`{"op":"get_document","scope":"tenant","id":"`+s.restricted+`"}`)
		expect("query_chunks of /kb/restricted/plan", enforced,
			`{"op":"query_chunks","scope":"tenant","document_id":"`+s.restricted+`"}`)

		// Raw sql ignores document_id, and no document_id names no document: both
		// still read the whole scope.
		expect("query_chunks sql with a readable document_id", enforced,
			`{"op":"query_chunks","scope":"tenant","document_id":"`+s.public+`","sql":"SELECT id, title FROM chunks"}`)
		expect("query_chunks sql alone", enforced,
			`{"op":"query_chunks","scope":"tenant","sql":"SELECT id, title FROM chunks"}`)
		expect("query_chunks with no document_id", enforced,
			`{"op":"query_chunks","scope":"tenant"}`)
		expect("query_chunks under_path only", enforced,
			`{"op":"query_chunks","scope":"tenant","under_path":"/kb/public"}`)
		expect("query_chunks tag only", enforced,
			`{"op":"query_chunks","scope":"tenant","tag":"area/shared"}`)
	}
}

// Whatever filter rides along with a readable document_id, the answer holds only
// that document's rows and nothing of the denied one.
func TestDocumentACL_QueryChunksByDocumentIDNeverCarriesAnotherDocumentsText(t *testing.T) {
	d, base, _ := documentFixture(t)
	s := seedQueryChunksDocs(t, d, base)
	eff := partialReadDeny(t)
	extras := []string{
		``,
		`,"with_summary":true`,
		`,"tag":"area/shared"`,
		`,"tag_prefix":"area"`,
		`,"status":"draft"`,
		`,"type":"note"`,
		`,"under_path":"/kb/restricted"`,
		`,"under_path":"/kb"`,
		`,"parent_id":"` + s.restrictedChunk + `"`,
		`,"as_of":4102444800000000000`,
		`,"tag":"area/shared","status":"draft","type":"note","under_path":"/kb","with_summary":true,"limit":1000`,
	}
	for _, mode := range []authz.Mode{authz.ModeCompat, authz.ModeEnforce} {
		call := authz.WithMode(tenantDocCtx(base, eff), mode)
		for _, extra := range extras {
			body := `{"op":"query_chunks","scope":"tenant","document_id":"` + s.public + `"` + extra + `}`
			out, r := docExec(t, d, call, body)
			if r.IsError {
				t.Errorf("%s %s: refused: %s", mode, body, r.Text)
				continue
			}
			if strings.Contains(r.Text, queryChunksMarker) || strings.Contains(r.Text, s.restricted) || strings.Contains(r.Text, s.restrictedChunk) {
				t.Errorf("%s %s: the answer carries the denied document: %s", mode, body, r.Text)
			}
			for _, row := range out["chunks"].([]any) {
				if got := row.(map[string]any)["document_id"]; got != s.public {
					t.Errorf("%s %s: a row of document %v", mode, body, got)
				}
			}
		}
	}
}

// An id that names no document — unknown, or a path where an id belongs — gets
// the same answer under the partial deny as with no set at all, so the deny is no
// oracle of what exists.
func TestDocumentACL_QueryChunksUnknownDocumentAnswersAsWithNoSet(t *testing.T) {
	d, base, _ := documentFixture(t)
	seedQueryChunksDocs(t, d, base)
	open := tenantDocCtx(base, nil)
	for _, mode := range []authz.Mode{authz.ModeCompat, authz.ModeEnforce} {
		call := authz.WithMode(tenantDocCtx(base, partialReadDeny(t)), mode)
		for _, id := range []string{"00000000-0000-4000-8000-000000000000", "/kb/restricted/plan", "/kb/public/notes"} {
			body := fmt.Sprintf(`{"op":"query_chunks","scope":"tenant","document_id":%q}`, id)
			_, want := docExec(t, d, open, body)
			_, got := docExec(t, d, call, body)
			if got.IsError != want.IsError || got.Text != want.Text {
				t.Errorf("%s %s:\nno set  %v %s\ndenied  %v %s", mode, id, want.IsError, want.Text, got.IsError, got.Text)
			}
		}
	}
}

// A reader with no deny keeps every shape of the op, scope-wide ones included.
func TestDocumentACL_QueryChunksForAReaderWithNoDenyIsUnchanged(t *testing.T) {
	d, base, _ := documentFixture(t)
	s := seedQueryChunksDocs(t, d, base)
	open := tenantDocCtx(base, nil)
	allowAll := aclSet(t, authz.Rule{Effect: authz.Allow, Actions: []string{"read", "write", "link", "propose"}, Resources: []string{"document:tenant"}})
	for _, mode := range aclModes {
		call := authz.WithMode(tenantDocCtx(base, allowAll), mode)
		for _, body := range []string{
			`{"op":"query_chunks","scope":"tenant","document_id":"` + s.restricted + `"}`,
			`{"op":"query_chunks","scope":"tenant","document_id":"` + s.public + `","with_summary":true}`,
			`{"op":"query_chunks","scope":"tenant"}`,
			`{"op":"query_chunks","scope":"tenant","sql":"SELECT id, title FROM chunks ORDER BY id"}`,
		} {
			_, want := docExec(t, d, open, body)
			_, got := docExec(t, d, call, body)
			if got.IsError || got.Text != want.Text {
				t.Errorf("%s %s:\nno set    %s\nallow-all %v %s", mode, body, want.Text, got.IsError, got.Text)
			}
		}
	}
}
