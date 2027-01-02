package grpc

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	meminject "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// RFC HU P5: Document op=cluster reaches gRPC through the Document RPC. On a
// store that keeps no vectors (SQLite, no embedder) the answer is a success
// with vectors false and a note, nothing is written, and the transport passes
// the tool's answer through byte for byte.
func TestGrpcDocument_ClusterWithoutVectorsAnswersVectorsFalseAndWritesNothing(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	doc := &builtin.Document{Store: st, SqlMem: mgr}
	mc := &toolConnector{path: &builtin.Path{Store: st, Documents: doc}, doc: doc}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()
	call := func(rpc func(context.Context, *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error), in string) []byte {
		t.Helper()
		resp, err := rpc(context.Background(), &loomcyclepb.SubstrateRequest{InputJson: []byte(in)})
		if err != nil || resp.GetIsError() {
			t.Fatalf("%s: %v %s", in, err, resp.GetOutputJson())
		}
		return resp.GetOutputJson()
	}
	documentRPC := func(ctx context.Context, r *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
		return client.Document(ctx, r)
	}
	pathRPC := func(ctx context.Context, r *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error) {
		return client.Path(ctx, r)
	}
	field := func(raw []byte, key string) any {
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out[key]
	}

	md, _ := json.Marshal("# Tenant Ontology\n\n## Classes\n@section classes\n\n### Provision\n\n" +
		"## Lenses\n@section lenses\n\n### plain\n@kind raw\n")
	imported := call(documentRPC, `{"op":"import_md","scope":"tenant","markdown":`+string(md)+`}`)
	docID, root := field(imported, "document_id"), field(imported, "root_chunk_id")
	call(documentRPC, fmt.Sprintf(`{"op":"set_path","scope":"tenant","id":%q,"path":%q}`, docID, meminject.OntologyPath))
	rev := field(call(documentRPC, fmt.Sprintf(`{"op":"get_chunk","scope":"tenant","id":%q}`, root)), "revision")
	call(documentRPC, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":%q,"status":%q,"revision":%v}`,
		root, meminject.OntologyConfirmedStatus, rev))

	in := `{"op":"cluster","scope":"tenant","lens":"plain"}`
	out := call(documentRPC, in)
	var rep builtin.ClusterReport
	if err := json.Unmarshal(out, &rep); err != nil {
		t.Fatalf("decode: %v\n%s", err, out)
	}
	if rep.Vectors || rep.Note == "" || rep.Draft != nil || rep.Lens != "plain" {
		t.Errorf("answer = %s; want lens plain, vectors false with a note and no draft", out)
	}
	// The gRPC substrate plane stamps an open-mode caller as the operator; the
	// direct call carries the same tier so the two are the same caller.
	direct, _ := mc.Document(tools.WithCallerTier(context.Background(), tools.TierOperatorPlane), json.RawMessage(in))
	if string(out) != direct.Text {
		t.Errorf("gRPC changed the answer:\n%s\n%s", out, direct.Text)
	}
	ls := string(call(pathRPC, `{"op":"ls","scope":"tenant","path":"/","recursive":true}`))
	if !strings.Contains(ls, meminject.OntologyPath) {
		t.Fatalf("ls /: %s; want the ontology listed", ls)
	}
	if strings.Contains(ls, "/taxonomies") {
		t.Errorf("a cluster call without vectors wrote under /taxonomies: %s", ls)
	}
}

// RFC HU P6: op=cluster_edit reaches gRPC through the Document RPC, its refusal
// passed through as the tool's own: a draft that does not exist is named so.
func TestGrpcDocument_ClusterEditOfAMissingDraftIsRefusedAsTheToolRefusesIt(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	doc := &builtin.Document{Store: st, SqlMem: mgr}
	mc := &toolConnector{path: &builtin.Path{Store: st, Documents: doc}, doc: doc}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()
	in := `{"op":"cluster_edit","scope":"tenant","draft":"/taxonomies/.drafts/none","action":"rename","id":"c1","name":"x"}`
	resp, err := client.Document(context.Background(), &loomcyclepb.SubstrateRequest{InputJson: []byte(in)})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetIsError() || !strings.Contains(string(resp.GetOutputJson()), "cluster_edit: no draft") {
		t.Errorf("cluster_edit of a missing draft = %v %s; want the tool's refusal", resp.GetIsError(), resp.GetOutputJson())
	}
}
