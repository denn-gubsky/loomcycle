package builtin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// keptSnapshotter stands in for the browser: it keeps the bundle it was
// handed and returns a fixed picture.
type keptSnapshotter struct {
	t       *testing.T
	mu      sync.Mutex
	bundles []workspace.SnapshotBundle
}

func (k *keptSnapshotter) SurfaceSnapshot(_ context.Context, _ lifecycle.Owner, _ string, a workspace.SurfaceSnapshotArgs, bundle []byte) (workspace.SurfaceSnapshotResult, error) {
	var b workspace.SnapshotBundle
	if err := json.Unmarshal(bundle, &b); err != nil {
		k.t.Fatalf("the bundle: %v", err)
	}
	k.mu.Lock()
	k.bundles = append(k.bundles, b)
	k.mu.Unlock()
	return workspace.SurfaceSnapshotResult{PNG: tinyPNG(k.t), Report: workspace.SnapshotReport{Width: a.Width, Height: a.Height}}, nil
}

func (k *keptSnapshotter) GetFileRow(context.Context, store.WorkspaceRow, workspace.GetArgs, io.Writer, int64) (int64, error) {
	return 0, io.EOF
}

// page is the page of the last bundle drawn.
func (k *keptSnapshotter) page(t *testing.T) string {
	t.Helper()
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.bundles) == 0 {
		t.Fatal("nothing was drawn")
	}
	b := k.bundles[len(k.bundles)-1]
	return string(b.Files[b.Entry].Body)
}

// givenFixture is a workspace with no surface, whose snapshots the
// stand-in draws.
func givenFixture(t *testing.T) (*fluidFixture, *keptSnapshotter, context.Context) {
	t.Helper()
	f := newFluidFixture(t)
	k := &keptSnapshotter{t: t}
	f.surface.Snapshotter = k
	f.surface.Config.Snapshot = config.WorkspaceSurfaceSnapshot{Enabled: true, MaxHeightPx: 4000, MaxPerMinute: 100}
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"board"}`)
	return f, k, ctx
}

// RFC IE §4.10: a tree the call gives is drawn with its own data and
// design, on a workspace that shows no surface; nothing of it is stored,
// so the result names no revision.
func TestSurfaceSnapshot_GivenTreeDrawsWithoutASurface(t *testing.T) {
	f, k, ctx := givenFixture(t)
	out := f.surfaceOK(t, ctx, `{"op":"snapshot","workspace":"board",
	  "tree":{"id":"s1","type":"screen","children":[{"id":"h","type":"heading","text":"A given heading"},{"id":"n","type":"text","from":{"text":"/count"}}]},
	  "data":{"count":"forty-two"},
	  "design":{"system":"loom","theme":"dark"}}`)
	if out["rev"] != float64(0) {
		t.Errorf("rev = %v, want 0", out["rev"])
	}
	for _, k := range []string{"data_rev", "design_rev"} {
		if _, ok := out[k]; ok {
			t.Errorf("a given tree's snapshot names %s = %v", k, out[k])
		}
	}
	if out["theme"] != "dark" {
		t.Errorf("theme = %v", out["theme"])
	}
	page := k.page(t)
	for _, want := range []string{"A given heading", "forty-two", `"design"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	live, err := f.st.WorkspaceExposureListByWorkspace(context.Background(), "acme", f.row(t, ctx, "board").ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 0 {
		t.Errorf("a given tree's snapshot left %d exposures", len(live))
	}
}

// A given tree is drawn instead of the surface as stored, which it leaves
// as it was.
func TestSurfaceSnapshot_GivenTreeLeavesTheSurfaceAlone(t *testing.T) {
	f, k, ctx := givenFixture(t)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":{"id":"s1","type":"screen","children":[{"id":"h","type":"heading","text":"Stored heading"}]}}`)
	_, before := f.storedTree(t, ctx, "board")
	f.surfaceOK(t, ctx, `{"op":"snapshot","workspace":"board","tree":{"id":"s1","type":"screen","children":[{"id":"h","type":"heading","text":"Trial heading"}]}}`)
	if page := k.page(t); !strings.Contains(page, "Trial heading") || strings.Contains(page, "Stored heading") {
		t.Error("the snapshot did not draw the given tree alone")
	}
	if _, after := f.storedTree(t, ctx, "board"); *after.FluidTree != *before.FluidTree {
		t.Error("a given tree's snapshot moved the stored tree")
	}
}

// The given tree, data and design are refused as render, data and design
// refuse them, before anything is drawn.
func TestSurfaceSnapshot_GivenTreeRefusedAsRenderRefuses(t *testing.T) {
	f, k, ctx := givenFixture(t)
	for _, c := range []struct{ in, class string }{
		{`"tree":{"id":"s1","type":"no-such-type"}`, "invalid_tree"},
		{`"tree":{"id":"s1","type":"screen"},"data":"not an object"`, ""},
		{`"tree":{"id":"s1","type":"screen"},"design":{"system":"no-such-design"}`, ""},
		{`"data":{"count":1}`, "invalid_argument"},
		{`"design":{"system":"loom"}`, "invalid_argument"},
	} {
		res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board",`+c.in+`}`)
		if !res.IsError {
			t.Errorf("%s: drawn", c.in)
			continue
		}
		if c.class != "" && refusalClass(res) != c.class {
			t.Errorf("%s: %s", c.in, res.Text)
		}
	}
	if len(k.bundles) != 0 {
		t.Errorf("a refused tree was drawn %d times", len(k.bundles))
	}
}

// stubDocument stands in for the Document tool: it keeps the calls it is
// given and answers set_asset as the tool does, with the chunk.
type stubDocument struct {
	mu     sync.Mutex
	calls  []map[string]any
	refuse bool
}

func (d *stubDocument) Name() string                 { return "Document" }
func (d *stubDocument) Description() string          { return "stand-in" }
func (d *stubDocument) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (d *stubDocument) Execute(_ context.Context, in json.RawMessage) (tools.Result, error) {
	var m map[string]any
	_ = json.Unmarshal(in, &m)
	d.mu.Lock()
	d.calls = append(d.calls, m)
	d.mu.Unlock()
	if d.refuse {
		return errNotFound("set_asset: no such chunk: "+m["id"].(string), ""), nil
	}
	return tools.Result{Text: `{"id":"` + m["id"].(string) + `","revision":4,"type":"image"}`}, nil
}

// RFC IE §4.5: store writes the full picture as the chunk's asset through
// the run's Document tool, and the picture still comes back.
func TestSurfaceSnapshot_StoreWritesTheChunksAsset(t *testing.T) {
	f, _, ctx := givenFixture(t)
	doc := &stubDocument{}
	ctx = tools.WithDispatcher(ctx, tools.NewDispatcher([]tools.Tool{doc}))
	res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board","tree":{"id":"s1","type":"screen"},"store":{"document":{"scope":"tenant","chunk_id":"c1"}}}`)
	if res.IsError {
		t.Fatal(res.Text)
	}
	var out map[string]any
	_ = json.Unmarshal([]byte(res.Text), &out)
	st, _ := out["stored"].(map[string]any)
	if st == nil || st["scope"] != "tenant" || st["chunk_id"] != "c1" || st["revision"] != float64(4) {
		t.Errorf("stored = %v (%s)", out["stored"], res.Text)
	}
	if len(doc.calls) != 1 {
		t.Fatalf("the Document tool was called %d times", len(doc.calls))
	}
	c := doc.calls[0]
	raw, _ := base64.StdEncoding.DecodeString(c["data"].(string))
	if c["op"] != "set_asset" || c["id"] != "c1" || c["scope"] != "tenant" || c["media_type"] != "image/png" || string(raw) != string(tinyPNG(t)) {
		t.Errorf("the call = op %v id %v scope %v type %v", c["op"], c["id"], c["scope"], c["media_type"])
	}
	if len(res.Images) != 1 {
		t.Errorf("images = %d", len(res.Images))
	}
}

// A refused store fails the store, not the picture; a run without the
// Document tool cannot store at all.
func TestSurfaceSnapshot_StoreRefusedKeepsThePicture(t *testing.T) {
	f, _, ctx := givenFixture(t)
	call := `{"op":"snapshot","workspace":"board","tree":{"id":"s1","type":"screen"},"store":{"document":{"chunk_id":"gone"}}}`
	for name, c := range map[string]context.Context{
		"refused":     tools.WithDispatcher(ctx, tools.NewDispatcher([]tools.Tool{&stubDocument{refuse: true}})),
		"no Document": tools.WithDispatcher(ctx, tools.NewDispatcher(nil)),
		"no tools":    ctx,
	} {
		res := f.surfaceCall(t, c, call)
		if res.IsError {
			t.Errorf("%s: the picture was refused: %s", name, res.Text)
			continue
		}
		var out map[string]any
		_ = json.Unmarshal([]byte(res.Text), &out)
		if se, _ := out["store_error"].(map[string]any); se == nil || se["code"] == "" || se["message"] == "" {
			t.Errorf("%s: store_error = %v", name, out["store_error"])
		}
		if _, ok := out["stored"]; ok {
			t.Errorf("%s: stored = %v", name, out["stored"])
		}
		if len(res.Images) != 1 {
			t.Errorf("%s: images = %d", name, len(res.Images))
		}
	}
	for _, bad := range []string{`{"document":{}}`, `{"document":{"chunk_id":"c1","scope":"world"}}`, `{"file":"x"}`, `"c1"`} {
		if res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"board","tree":{"id":"s1","type":"screen"},"store":`+bad+`}`); refusalClass(res) != "invalid_argument" {
			t.Errorf("store %s: %s", bad, res.Text)
		}
	}
}
