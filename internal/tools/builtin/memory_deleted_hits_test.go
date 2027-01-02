package builtin

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HW Q13: a deleted chunk keeps its body row in the Memory keyspace until the
// sweep. Memory search and recall must never return it, for any caller. The delete
// drops the chunk's embedding (which on Postgres also carries the full-text index),
// but that drop is best-effort, after commit: when it fails, the embedding stays and
// both the vector and the keyword legs still find the body. These tests make the
// drop fail, so only the read-time check can hide the chunk.

// embedDropFails is a store whose embedding delete fails, as a store fault after
// the delete's commit would.
type embedDropFails struct{ store.Store }

func (embedDropFails) MemoryEmbedDelete(context.Context, string, store.MemoryScope, string, string) error {
	return errors.New("embedding delete failed")
}

// memoryDeletedCalls are the Memory reads that can return a document's chunk:
// search (documents by default), recall asking for documents, and both with
// documents_scope reaching the tenant's documents.
var memoryDeletedCalls = []string{
	`{"op":"search","scope":"user","query":"quorum board","top_k":50}`,
	`{"op":"search","scope":"user","sources":["documents"],"query":"quorum board","top_k":50}`,
	`{"op":"recall","scope":"user","sources":["facts","notes","documents"],"query":"quorum board","top_k":50}`,
	`{"op":"search","scope":"user","documents_scope":"tenant","query":"quorum board","top_k":50}`,
	`{"op":"recall","scope":"user","documents_scope":"tenant","query":"quorum board","top_k":50}`,
	`{"op":"search","scope":"tenant","sources":["documents"],"query":"quorum board","top_k":50}`,
}

func assertNoDeletedHits(t *testing.T, m *Memory, ctx context.Context, deleted map[string]string, live string) {
	t.Helper()
	sawLive := false
	for _, call := range memoryDeletedCalls {
		r := memRun(t, m, ctx, call)
		if r.IsError {
			t.Fatalf("%s: %s", call, r.Text)
		}
		hits, _ := dsHits(t, r)
		for id, name := range deleted {
			if _, ok := hits[chunkBodyKey(id)]; ok {
				t.Errorf("%s returned the deleted %s chunk %s", call, name, id)
			}
		}
		if _, ok := hits[chunkBodyKey(live)]; ok {
			sawLive = true
		}
	}
	if !sawLive {
		t.Errorf("no call returned the live chunk %s: the check hides too much, or the fixture finds nothing", live)
	}
}

// TestMemorySearch_DeletedChunksAreNeverReturned (SQLite, vector leg only).
func TestMemorySearch_DeletedChunksAreNeverReturned(t *testing.T) {
	f := newDSFixture(t)
	f.d.Store = embedDropFails{f.d.Store}
	for _, del := range []struct{ scope, id string }{{"user", f.userReport}, {"tenant", f.tenantNorm}} {
		if _, r := docExec(t, f.d, f.ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":%q,"id":%q}`, del.scope, del.id)); r.IsError {
			t.Fatalf("delete_chunk %s: %s", del.id, r.Text)
		}
	}
	assertNoDeletedHits(t, f.m, f.ctx, map[string]string{f.userReport: "user", f.tenantNorm: "tenant"}, f.userNorm)
}

// TestMemorySearch_DeletedChunksAreNeverReturnedOnPostgres: pgvector and the
// full-text leg, for a caller whose rules deny nothing.
func TestMemorySearch_DeletedChunksAreNeverReturnedOnPostgres(t *testing.T) {
	st, _ := pgVectorStoreOrSkip(t)
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	emb := &countingEmbedder{Embedder: newFakeEmbedder("fake", "m1", "quorum", "board", "norm", "report")}
	d := &Document{Store: embedDropFails{st}, SqlMem: mgr, Bus: channels.NewBus(), Embedder: emb}
	m := &Memory{Store: st, Embedder: emb, SqlMem: mgr, DocumentFilters: d}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "doc-agent")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a", UserID: "u1", TenantID: "tnt-hw-q13"})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"user", "tenant"}}
		rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{"user", "tenant"}}
	})
	chunk := func(scope, path, body string) string {
		doc := docRun(t, d, ctx, map[string]any{"op": "create_document", "scope": scope, "title": "Doc", "path": path})
		return docRun(t, d, ctx, map[string]any{"op": "create_chunk", "scope": scope,
			"document_id": doc["document_id"], "title": "Part", "body": body})["id"].(string)
	}
	live := chunk("user", "/norms/mine", "quorum norm")
	userGone := chunk("user", "/reports/mine", "quorum board report")
	tenantGone := chunk("tenant", "/norms/board", "quorum board norm")
	for _, del := range []struct{ scope, id string }{{"user", userGone}, {"tenant", tenantGone}} {
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":%q,"id":%q}`, del.scope, del.id)); r.IsError {
			t.Fatalf("delete_chunk %s: %s", del.id, r.Text)
		}
	}
	assertNoDeletedHits(t, m, ctx, map[string]string{userGone: "user", tenantGone: "tenant"}, live)
}
