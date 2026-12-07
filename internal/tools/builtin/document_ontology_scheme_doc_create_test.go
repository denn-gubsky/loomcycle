package builtin

// document_ontology_scheme_doc_create_test.go — the operator's helper that gives an
// empty scheme a scheme document (RFC GM P1.5, plan question 3).

import (
	"context"
	"errors"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// tenantDocCount is how many documents the tenant scope holds.
func (e schemeDocEnv) tenantDocCount(t *testing.T) int {
	t.Helper()
	res, err := e.d.query(e.opCtx, mustTenantKey(t, e.d, e.opCtx), `SELECT count(*) FROM documents`)
	if err != nil {
		t.Fatalf("count documents: %v", err)
	}
	return countValue(res)
}

// wantSchemeDocRefusal asserts err is a SchemeDocumentError with code.
func wantSchemeDocRefusal(t *testing.T, what string, err error, code string) *SchemeDocumentError {
	t.Helper()
	var sde *SchemeDocumentError
	if !errors.As(err, &sde) || sde.Code != code {
		t.Fatalf("%s: err = %v; want refusal %s", what, err, code)
	}
	return sde
}

// TestCreateSchemeDocument_EmptySchemeReadsFromTheNewDocument: the scheme then keeps its
// concepts in a new, empty tenant document at the default path; describe_ontology shows
// it in force with no concepts, and a concept proposed into it and accepted is in force
// in that document.
func TestCreateSchemeDocument_EmptySchemeReadsFromTheNewDocument(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	e.addEntry(t, "topics", "What the corpus is about.\n@origin declared")

	res, err := e.d.CreateSchemeDocument(e.opCtx, SchemeDocumentRequest{Scheme: "topics"})
	if err != nil {
		t.Fatalf("CreateSchemeDocument: %v", err)
	}
	if res.DocumentID == "" || res.Path != memrank.OntologyPath+"-schemes/topics" || res.ContentVersion == "" {
		t.Fatalf("result = %+v", res)
	}
	got := e.mustDo(t, e.opCtx, `{"op":"get_document","scope":"tenant","id":"`+res.DocumentID+`"}`)
	if got["title"] != "topics concepts" {
		t.Errorf("title = %v; want the default", got["title"])
	}
	s := schemeOf(e.tenantRead(t), "topics")
	if s == nil || s.Document != res.DocumentID || len(s.Concepts) != 0 || s.Origin != "declared" {
		t.Fatalf("the scheme reads as %+v", s)
	}

	e.confirm(t)
	if d, ok := e.describeSchemes(t)["topics"]; !ok || len(d.Concepts) != 0 {
		t.Fatalf("describe_ontology: topics = %+v (in force %v)", d, ok)
	}
	id := e.mustPropose(t, map[string]any{"section": "schemes", "name": "Risk", "parent": "topics"})
	if err := e.acceptAsRoute(t, id, true); err != nil {
		t.Fatalf("accept: %v", err)
	}
	c := conceptNamed(schemeOf(e.tenantRead(t), "topics"), "Risk")
	if c == nil || c.ChunkID != id || c.Tag != "topics/risk" || e.row(t, id).DocumentID != res.DocumentID {
		t.Fatalf("the accepted concept reads as %+v", c)
	}
}

// TestCreateSchemeDocument_RefusalsWriteNothing: a scheme that already has @document,
// one with inline concepts or a pending proposal under it, an unknown one, a retired
// one, and a call from inside a run are each refused, and no document is created.
func TestCreateSchemeDocument_RefusalsWriteNothing(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	inline := e.addEntry(t, "inline", "")
	one := e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+inline+`","title":"One","body":""}`)["id"].(string)
	e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+one+`","title":"Under one","body":""}`)
	e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+inline+`","title":"Two","body":""}`)
	e.addEntry(t, "pending", "")
	e.mustPropose(t, map[string]any{"section": "schemes", "name": "Later", "parent": "pending"})
	old := e.addEntry(t, "old", "")
	e.update(t, old, map[string]any{"status": memrank.OntologyStatusRetired})
	e.addEntry(t, "fresh", "")
	before := e.tenantDocCount(t)

	for _, c := range []struct {
		name, scheme, code, says string
		ctx                      context.Context
	}{
		{"already has @document", "file-plan", SchemeDocCodeHasDocument, "already keeps its concepts", e.opCtx},
		// The count is of every concept, nested ones included.
		{"inline concepts", "inline", SchemeDocCodeNotEmpty, "has 3 inline concepts", e.opCtx},
		{"a pending proposal under the entry", "pending", SchemeDocCodeNotEmpty, "1 chunks under its entry", e.opCtx},
		{"unknown", "nope", SchemeDocCodeNotFound, "no scheme", e.opCtx},
		{"retired", "old", SchemeDocCodeRetired, "is retired", e.opCtx},
		{"inside a run", "fresh", SchemeDocCodeForbidden, "never a run's", tools.WithRunID(e.opCtx, "r_1")},
		{"an agent", "fresh", SchemeDocCodeForbidden, "never a run's", e.agentCtx},
	} {
		_, err := e.d.CreateSchemeDocument(c.ctx, SchemeDocumentRequest{Scheme: c.scheme})
		if sde := wantSchemeDocRefusal(t, c.name, err, c.code); !strings.Contains(sde.Message, c.says) {
			t.Errorf("%s: message %q does not say %q", c.name, sde.Message, c.says)
		}
	}
	if n := e.tenantDocCount(t); n != before {
		t.Errorf("refused calls left %d documents; want %d", n, before)
	}
	if s := schemeOf(e.tenantRead(t), "inline"); s == nil || len(s.Concepts) != 3 {
		t.Errorf("the refused call changed the inline scheme: %+v", s)
	}
}

// TestCreateSchemeDocument_FailedEntryWriteLeavesNoDocument: when the entry write is
// refused after the document was created — a locked entry, a missing or stale plan
// fingerprint — the new document is deleted and the scheme stays inline.
func TestCreateSchemeDocument_FailedEntryWriteLeavesNoDocument(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	e.addEntry(t, "locked", "Kept as published.\n@locked")
	inUse := e.addEntry(t, "in-use", "")
	e.placeOn(t, inUse)
	before := e.tenantDocCount(t)

	_, err := e.d.CreateSchemeDocument(e.opCtx, SchemeDocumentRequest{Scheme: "locked"})
	wantSchemeDocRefusal(t, "a locked entry", err, SchemeDocCodeEntryLocked)
	_, err = e.d.CreateSchemeDocument(e.opCtx, SchemeDocumentRequest{Scheme: "in-use"})
	required := wantSchemeDocRefusal(t, "no fingerprint", err, SchemeDocCodePlanRequired)
	if required.Fingerprint == "" {
		t.Error("plan_required carries no fingerprint")
	}
	_, err = e.d.CreateSchemeDocument(e.opCtx, SchemeDocumentRequest{Scheme: "in-use", PlanFingerprint: "0000"})
	wantSchemeDocRefusal(t, "a stale fingerprint", err, SchemeDocCodePlanStale)
	if n := e.tenantDocCount(t); n != before {
		t.Fatalf("failed entry writes left %d documents; want %d (an orphan)", n, before)
	}
	for _, name := range []string{"locked", "in-use"} {
		if s := schemeOf(e.tenantRead(t), name); s == nil || s.Document != "" {
			t.Errorf("scheme %s after a refused write: %+v", name, s)
		}
	}

	// The fingerprint the refusal carried lets the same call through.
	res, err := e.d.CreateSchemeDocument(e.opCtx, SchemeDocumentRequest{Scheme: "in-use", PlanFingerprint: required.Fingerprint,
		Title: "In use", Path: "/kb/schemes/in-use"})
	if err != nil || res.Path != "/kb/schemes/in-use" {
		t.Fatalf("with the plan's fingerprint: %+v %v", res, err)
	}
	if s := schemeOf(e.tenantRead(t), "in-use"); s == nil || s.Document != res.DocumentID {
		t.Errorf("scheme in-use reads as %+v", s)
	}
}
