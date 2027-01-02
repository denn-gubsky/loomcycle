package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// cappedOntologyFixture is ontologyAgentFixture over SQL Memory whose queries return at
// most maxRows rows, with the given ontology markdown.
func cappedOntologyFixture(t *testing.T, maxRows int, md string) (*Document, context.Context) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir(), MaxRows: maxRows})
	if err != nil {
		t.Fatalf("sqlmem.New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	d := &Document{Store: s, SqlMem: mgr, Bus: channels.NewBus()}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "doc-agent")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a", UserID: "u1", TenantID: "tnt"})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"tenant"}} })
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{"tenant"}} })
	opCtx := tools.WithCallerTier(ctx, tools.TierOperatorPlane)
	mj, _ := json.Marshal(md)
	out, r := docExec(t, d, opCtx, `{"op":"import_md","scope":"tenant","markdown":`+string(mj)+`}`)
	if r.IsError {
		t.Fatalf("import_md: %s", r.Text)
	}
	pj, _ := json.Marshal(memrank.OntologyPath)
	if _, r = docExec(t, d, opCtx, `{"op":"set_path","scope":"tenant","id":"`+out["document_id"].(string)+`","path":`+string(pj)+`}`); r.IsError {
		t.Fatalf("set_path: %s", r.Text)
	}
	return d, opCtx
}

// TestOntologyRead_MainDocumentPastRowCapIsPartial: an ontology document with more
// chunks than one query returns is read as partial, never as a smaller ontology (RFC GM
// P1.5 finding F2): a cut read must not be cached or versioned.
func TestOntologyRead_MainDocumentPastRowCapIsPartial(t *testing.T) {
	var b strings.Builder
	b.WriteString("# Tenant Ontology\n\n")
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&b, "## class%02d\n", i)
	}
	d, opCtx := cappedOntologyFixture(t, 20, b.String())
	read, err := d.OntologyTermsFromTree(opCtx, "tenant", memrank.OntologyPath)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !read.partial || read.ContentVersion != "" {
		t.Fatalf("a read cut at the row cap (%d classes read of 30) is partial=%v with version %q; want partial, no version",
			len(read.Terms), read.partial, read.ContentVersion)
	}
	if !strings.Contains(strings.Join(read.Issues, "; "), "more chunks") {
		t.Errorf("no issue says the read was cut: %v", read.Issues)
	}
}
