package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The Recall tool's durable-memory fallback recalls the same rows Memory
// op=recall does, and hands their text to the model, so it must leave out the
// same rows: those of a document the caller's access-control set denies it
// reading.

// restrictedMarker appears only in the read-denied document's text, so finding it
// anywhere in a result is the leak, whatever field carried it.
const restrictedMarker = "zqrestrictedmarker"

type leakDocs struct {
	restricted, readable string // chunk ids
	restrictedDoc        string // the read-denied document's id
	docs                 *Document
}

// realHitStore fills each search hit as the real stores' search legs do: its
// Origin from the provenance row, and its stored Vector (store.MemorySearchEntry
// .Vector), without which dedup can compare nothing and is a no-op.
type realHitStore struct{ store.Store }

func (r *realHitStore) fill(ctx context.Context, tenant string, scope store.MemoryScope, scopeID string, rows []store.MemorySearchEntry) {
	for i := range rows {
		if prov, err := r.MemoryProvenanceGet(ctx, tenant, scope, scopeID, rows[i].Key); err == nil {
			rows[i].Origin = prov.Origin
		}
		if emb, err := r.MemoryEmbedGet(ctx, tenant, scope, scopeID, rows[i].Key); err == nil {
			rows[i].Vector = emb.Vector
		}
	}
}

func (r *realHitStore) MemoryEmbedSearch(ctx context.Context, tenant string, scope store.MemoryScope, scopeID string,
	f store.MemorySearchFilter, q []float32, topK int) ([]store.MemorySearchEntry, error) {
	rows, err := r.Store.MemoryEmbedSearch(ctx, tenant, scope, scopeID, f, q, topK)
	r.fill(ctx, tenant, scope, scopeID, rows)
	return rows, err
}

func (r *realHitStore) MemoryFullTextSearch(ctx context.Context, tenant string, scope store.MemoryScope, scopeID string,
	f store.MemorySearchFilter, query string, limit int) ([]store.MemorySearchEntry, error) {
	rows, err := r.Store.MemoryFullTextSearch(ctx, tenant, scope, scopeID, f, query, limit)
	r.fill(ctx, tenant, scope, scopeID, rows)
	return rows, err
}

// leakCorpus files, in the tenant scope, a readable /kb/open/notes and a
// /kb/restricted/plan the limited caller may not read. The query
// "savepoint nesting gamma" ranks the readable chunk first on both legs (all
// three words; the restricted chunk has two), and the two embeddings are 0.82
// cosine-similar, so a dedup at threshold 0.8 folds the restricted chunk into the
// readable one.
func leakCorpus(t *testing.T) (m *Memory, open, limited context.Context, c leakDocs) {
	t.Helper()
	d, vs, base := mermaidDocFixture(t, "savepoint", "nesting", "gamma")
	d.Store = &ftsStore{vs}
	open = tenantDocCtx(base, nil)
	var docID string
	mk := func(path, title, body string) string {
		out, res := docExec(t, d, open, `{"op":"create_document","scope":"tenant","title":"`+title+`","path":"`+path+`"}`)
		if res.IsError {
			t.Fatalf("create_document %s: %s", path, res.Text)
		}
		docID = out["document_id"].(string)
		out, res = docExec(t, d, open, `{"op":"create_chunk","scope":"tenant","document_id":"`+docID+
			`","title":"`+title+` part","body":"`+body+`"}`)
		if res.IsError {
			t.Fatalf("create_chunk %s: %s", path, res.Text)
		}
		return out["id"].(string)
	}
	c.readable = mk("/kb/open/notes", "Notes", "savepoint nesting gamma readable")
	c.restricted = mk("/kb/restricted/plan", "Plan", "savepoint nesting "+restrictedMarker)
	c.restrictedDoc, c.docs = docID, d
	// A second readable chunk, similar to neither (cosine 0.58 and 0.71), so a
	// rerank still has two candidates once the restricted one is left out.
	mk("/kb/open/extra", "Extra", "savepoint readable extra")
	limited = tenantDocCtx(base, aclSet(t, authz.Rule{Effect: authz.Deny, Actions: []string{"read"},
		Resources: []string{"document:tenant:/kb/restricted/**"}}))
	m = &Memory{Store: &realHitStore{Store: d.Store}, Embedder: d.Embedder, SqlMem: d.SqlMem, DocumentFilters: d}
	return m, open, limited, c
}

// homeFactIn makes the chunk's body row a consolidated fact, as a consolidator
// homing a fact in a document's chunk does: a doc.chunk: row with provenance,
// which a recall's default sources (facts and notes) return.
func homeFactIn(t *testing.T, m *Memory, chunkID, text string) {
	t.Helper()
	v, _ := json.Marshal(text)
	if err := m.Store.MemorySetProvenance(context.Background(), "tnt", store.MemoryScopeTenant, "", chunkBodyKey(chunkID), v, 0,
		store.MemoryProvenance{Origin: "consolidator", Class: "decision"}); err != nil {
		t.Fatal(err)
	}
}

func recallText(t *testing.T, r *Recall, ctx context.Context) string {
	t.Helper()
	res, err := r.Execute(ctx, json.RawMessage(`{"query":"savepoint nesting gamma","top_k":10}`))
	if err != nil || res.IsError {
		t.Fatalf("Recall: %v %s", err, res.Text)
	}
	return res.Text
}

// TestRecallFallback_ACLDeniedDocumentFactIsAbsent — the Recall tool's
// durable-memory leg recalls what Memory op=recall recalls, so it leaves out the
// same rows: a fact homed in a read-denied document's chunk never reaches the
// model through it.
func TestRecallFallback_ACLDeniedDocumentFactIsAbsent(t *testing.T) {
	m, open, limited, c := leakCorpus(t)
	homeFactIn(t, m, c.restricted, "savepoint nesting gamma "+restrictedMarker+" fact")
	homeFactIn(t, m, c.readable, "savepoint nesting gamma readable fact")
	r := &Recall{Memory: m}

	got := recallText(t, r, limited)
	if strings.Contains(got, restrictedMarker) {
		t.Errorf("a fact homed in a read-denied document came back through Recall: %s", got)
	}
	if !strings.Contains(got, "readable fact") {
		t.Errorf("the readable fact is missing: %s", got)
	}
	if got := recallText(t, r, open); !strings.Contains(got, restrictedMarker) {
		t.Errorf("a caller nothing denies lost the fact: %s", got)
	}
}

// TestRecallFallback_ACLCheckWithoutDocumentToolDropsDocumentHits — when which
// document a hit belongs to cannot be established, the fallback adds no
// document hit (it fails closed) and still answers without an error.
func TestRecallFallback_ACLCheckWithoutDocumentToolDropsDocumentHits(t *testing.T) {
	m, _, limited, c := leakCorpus(t)
	homeFactIn(t, m, c.restricted, "savepoint nesting gamma "+restrictedMarker+" fact")
	m.DocumentFilters = nil
	if got := recallText(t, &Recall{Memory: m}, limited); strings.Contains(got, restrictedMarker) {
		t.Errorf("a document hit came back with no way to check it: %s", got)
	}
}

// failingChunkReader is the Document side whose chunk → document lookup fails.
type failingChunkReader struct{ *Document }

func (failingChunkReader) ReadableDocumentChunks(context.Context, store.MemoryScope, string, []string) (map[string]bool, error) {
	return nil, context.DeadlineExceeded
}

// TestRecallFallback_ACLCheckFailureDropsTheScope — the fallback never fails a
// Recall, so when the access check itself fails it answers without that
// scope's hits rather than with them unchecked.
func TestRecallFallback_ACLCheckFailureDropsTheScope(t *testing.T) {
	m, _, limited, c := leakCorpus(t)
	homeFactIn(t, m, c.restricted, "savepoint nesting gamma "+restrictedMarker+" fact")
	m.DocumentFilters = failingChunkReader{m.DocumentFilters.(*Document)}
	if got := recallText(t, &Recall{Memory: m}, limited); strings.Contains(got, restrictedMarker) {
		t.Errorf("a hit came back unchecked after the access check failed: %s", got)
	}
}
