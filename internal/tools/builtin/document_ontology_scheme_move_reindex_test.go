package builtin

// document_ontology_scheme_move_reindex_test.go — a scheme move changes the document
// and heading path of every chunk it moves, and both are in each chunk's index text
// (document_index_text.go). The move must re-index them, as move_chunk does.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// newIndexedSchemeDocEnv is newSchemeDocEnv on a Document with an embedder and a store
// that keeps vectors, so a chunk's index text can be read back.
func newIndexedSchemeDocEnv(t *testing.T) (schemeDocEnv, *vectorStore) {
	t.Helper()
	base, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = base.Close() })
	vs := newVectorStore(base)
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("sqlmem.New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "doc-agent")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a", UserID: "u1", TenantID: "tnt"})
	d := &Document{Store: vs, SqlMem: mgr, Bus: channels.NewBus(),
		Embedder: newFakeEmbedder("fake", "m1", "risk", "prices", "currencies", "move")}
	return newSchemeDocEnvOn(t, d, ctx, ""), vs
}

// tenantIndexText is the text a tenant chunk is indexed under, "" when it has none.
func tenantIndexText(vs *vectorStore, id string) string {
	e, err := vs.MemoryEmbedGet(context.Background(), "tnt", store.MemoryScopeTenant, "", chunkBodyKey(id))
	if err != nil {
		return ""
	}
	return e.EmbedText
}

// TestSchemeMove_ReindexesTheMovedChunks: after a move into a scheme document each
// moved concept is indexed under the scheme document's title and its path there, and
// after the move back under the ontology's again. Before, the index kept the header of
// the document a concept had left, so search placed it where it no longer was.
func TestSchemeMove_ReindexesTheMovedChunks(t *testing.T) {
	e, vs := newIndexedSchemeDocEnv(t)
	entry, ids, _ := e.threeLevelScheme(t)
	inline := map[string]string{}
	for _, id := range ids {
		inline[id] = tenantIndexText(vs, id)
		if !strings.HasPrefix(inline[id], "Tenant Ontology — ") {
			t.Fatalf("precondition: concept %s indexed inline as %q", id, inline[id])
		}
	}

	rep := e.moveScheme(t, entry, connector.SchemeMoveToDocument, "")
	if got, want := tenantIndexText(vs, ids[2]), "topics concepts — Risk > Market risk > FX risk\nCurrencies move."; got != want {
		t.Errorf("FX risk after the move into %s is indexed as %q, want %q", rep.ToDocument, got, want)
	}
	for _, id := range ids {
		if got := tenantIndexText(vs, id); got == inline[id] {
			t.Errorf("concept %s kept its inline index text after the move: %q", id, got)
		}
	}

	e.moveScheme(t, entry, connector.SchemeMoveToInline, "")
	for _, id := range ids {
		if got := tenantIndexText(vs, id); got != inline[id] {
			t.Errorf("concept %s after the move back is indexed as %q, want %q", id, got, inline[id])
		}
	}
}

// TestSchemeMove_ReindexesALargeSchemeInTheBackground: past reindexSyncMax chunks the
// re-index runs after the move returns, and still reaches every moved chunk.
func TestSchemeMove_ReindexesALargeSchemeInTheBackground(t *testing.T) {
	e, vs := newIndexedSchemeDocEnv(t)
	entry := e.addEntry(t, "topics", "Subjects we track.\n")
	var ids []string
	for i := 0; i < reindexSyncMax+8; i++ {
		ids = append(ids, e.addInline(t, entry, fmt.Sprintf("Risk %d", i), "Prices move."))
	}
	e.moveScheme(t, entry, connector.SchemeMoveToDocument, "")
	e.d.waitReindex()

	for i, id := range ids {
		want := fmt.Sprintf("topics concepts — Risk %d\nPrices move.", i)
		if got := tenantIndexText(vs, id); got != want {
			t.Fatalf("concept %d after the move is indexed as %q, want %q", i, got, want)
		}
	}
}
