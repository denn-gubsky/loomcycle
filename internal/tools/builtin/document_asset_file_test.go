package builtin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// assetRig is a Media run whose files, records and documents are one store's.
type assetRig struct {
	*mediaRig
	d       *Document
	docID   string
	chunkID string
}

func newAssetRig(t *testing.T, d *Document, docCtx context.Context) *assetRig {
	t.Helper()
	r := &assetRig{mediaRig: newMediaRig(t), d: d}
	r.tool.File = &File{Provenance: d.Store, Docs: d}
	doc := tools.PolicyOf(docCtx)
	r.ctx = tools.UpdateRunPolicy(r.ctx, func(p *tools.RunPolicy) {
		p.Tools = append(p.Tools, "Document", "File")
		p.Memory, p.SqlMem = doc.Memory, doc.SqlMem
	})
	r.ctx = tools.WithDispatcher(releaseGranted(r.ctx), tools.NewDispatcher([]tools.Tool{d}))
	out := copyExec(t, d, r.ctx, `{"op":"create_document","scope":"user","title":"Pictures","path":"/pics/shop"}`)
	r.docID = asStr(out["document_id"])
	r.chunkID = r.chunk(t)
	return r
}

func (r *assetRig) chunk(t *testing.T) string {
	t.Helper()
	return asStr(copyExec(t, r.d, r.ctx, `{"op":"create_chunk","scope":"user","document_id":"`+r.docID+`","title":"Shop","body":"The shop front."}`)["id"])
}

// kept makes a picture and returns its inbox reference.
func (r *assetRig) kept(t *testing.T) string {
	t.Helper()
	a, res := r.call(t, genArgs(`,"alt":"kite"`))
	if res.IsError {
		t.Fatal(res.Text)
	}
	return a.Files[0].Ref
}

func (r *assetRig) set(t *testing.T, ctx context.Context, more string) (map[string]any, tools.Result) {
	t.Helper()
	return docExec(t, r.d, ctx, `{"op":"set_asset","scope":"user","id":"`+r.chunkID+`"`+more+`}`)
}

func (r *assetRig) asset(t *testing.T, id, more string) map[string]any {
	t.Helper()
	a, _ := copyExec(t, r.d, r.ctx, `{"op":"get_chunk","scope":"user","id":"`+id+`"`+more+`}`)["asset"].(map[string]any)
	if a == nil {
		t.Fatalf("chunk %s holds no picture", id)
	}
	return a
}

func genRecord(a map[string]any) string {
	if a["generated"] == nil {
		return ""
	}
	b, _ := json.Marshal(a["generated"])
	return string(b)
}

// A picture the Media tool made takes its record onto the chunk, a copy takes
// it along, and a picture put there by anything else leaves none behind. A
// release keeps what made it and not what the person asked for.
func TestDocument_SetAssetFromFileCarriesTheRecord(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		r := newAssetRig(t, d, base)
		out, res := r.set(t, r.ctx, `,"from_file":"`+r.kept(t)+`"`)
		if res.IsError {
			t.Fatal(res.Text)
		}
		fields, _ := out["fields"].(map[string]any)
		if fields["filename"] != "kite.png" || fields["media_type"] != "image/png" || out["type"] != "image" {
			t.Errorf("chunk = %s", res.Text)
		}
		if raw, _ := json.Marshal(fields); strings.Contains(string(raw), "SECRETWORD") {
			t.Error("the prompt is in the chunk's fields, which an export carries")
		}
		_, data, _, err := d.ReadAsset(r.ctx, "user", r.chunkID)
		if err != nil || string(data) != string(r.engine.pic) {
			t.Errorf("the stored bytes are not the file's (%v)", err)
		}
		whole := genRecord(r.asset(t, r.chunkID, ""))
		if !strings.Contains(whole, "SECRETWORD") || !strings.Contains(whole, `"profile":"photo"`) {
			t.Fatalf("get_chunk's record = %s", whole)
		}
		if got := genRecord(copyExec(t, d, r.ctx, `{"op":"get_asset","scope":"user","id":"`+r.chunkID+`"}`)); got != whole {
			t.Errorf("get_asset's record = %s", got)
		}
		if n := countIn(t, d, r.ctx, userKey(t, d, r.ctx), `SELECT count(*) FROM chunk_assets WHERE generated_by = ?`, tools.RunIdentity(r.ctx).UserID); n != 1 {
			t.Error("the row does not say whose request it was, so an erasure cannot find it")
		}

		rel := takeDocRelease(t, d, r.ctx, `{"op":"take_release","scope":"user","under_path":"/pics","name":"v1"}`)
		if n := countIn(t, d, r.ctx, userKey(t, d, r.ctx), `SELECT count(*) FROM document_release_rows WHERE row_json LIKE '%SECRETWORD%' OR row_json LIKE '%generated_by%'`); n != 0 {
			t.Error("the release keeps what the person asked for")
		}
		if got := genRecord(r.asset(t, r.chunkID, `,"release":"`+rel.ID+`"`)); !strings.Contains(got, `"profile":"photo"`) || strings.Contains(got, "SECRETWORD") {
			t.Errorf("the released record = %s", got)
		}

		copied := copyExec(t, d, r.ctx, `{"op":"copy_documents","scope":"user","to_scope":"user","document_ids":["`+r.docID+`"],"path_map":{"/pics":"/pics2"},"dry_run":false}`)
		key := userKey(t, d, r.ctx)
		if n := countIn(t, d, r.ctx, key, `SELECT count(*) FROM chunk_assets WHERE generated_input LIKE '%SECRETWORD%'`); n != 2 {
			t.Errorf("%d of 2 pictures carry the record after a copy: %v", n, copied)
		}

		other := base64.StdEncoding.EncodeToString(mediaTestPNG(t, true))
		if _, res := r.set(t, r.ctx, `,"media_type":"image/png","data":"`+other+`"`); res.IsError {
			t.Fatal(res.Text)
		}
		if got := genRecord(r.asset(t, r.chunkID, "")); got != "" {
			t.Errorf("another picture kept the old one's record: %s", got)
		}
	})
}

// from_file reads with the run's authority, types by the bytes, and refuses
// what it cannot take without touching the picture that is there.
func TestDocument_SetAssetFromFileRefuses(t *testing.T) {
	d, base, _ := documentFixture(t)
	r := newAssetRig(t, d, base)
	write := func(name string, b []byte) {
		if err := os.WriteFile(filepath.Join(r.docs, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("a.jpg", r.engine.pic) // a PNG under another name
	write("notes.png", []byte("plain text"))
	clip := "\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"
	write("clip.mp4", []byte(clip))
	write("big.png", append(append([]byte{}, r.engine.pic...), make([]byte, 5000)...))
	d.MaxAssetBytes = 4000

	out, res := r.set(t, r.ctx, `,"from_file":"volume:docs:a.jpg"`)
	if res.IsError || out["asset"].(map[string]any)["media_type"] != "image/png" {
		t.Fatalf("a volume file: %s", res.Text)
	}
	if genRecord(r.asset(t, r.chunkID, "")) != "" {
		t.Error("a file nothing here made has a record")
	}
	noRead := tools.UpdateRunPolicy(r.ctx, func(p *tools.RunPolicy) { p.Tools = []string{"Document"} })
	offRun := tools.WithRunIdentity(tools.WithCallerTier(base, tools.TierOperatorPlane), tools.RunIdentity(r.ctx))
	for _, tc := range []struct {
		name, more, want string
		ctx              context.Context
	}{
		{"not a picture", `,"from_file":"volume:docs:notes.png"`, "text/plain", r.ctx},
		{"a clip", `,"from_file":"volume:docs:clip.mp4"`, "is video/mp4", r.ctx},
		{"over the cap", `,"from_file":"volume:docs:big.png"`, "over the 4000-byte limit", r.ctx},
		{"another type", `,"media_type":"image/jpeg","from_file":"volume:docs:a.jpg"`, "not image/jpeg", r.ctx},
		{"both ways", `,"data":"eA==","from_file":"volume:docs:a.jpg"`, "also carries data", r.ctx},
		{"outside the volume", `,"from_file":"volume:docs:../x.png"`, "from_file", r.ctx},
		{"a workspace", `,"from_file":"workspace:w:x.png"`, "not a file in a volume", r.ctx},
		{"a document", `,"from_file":"document:user/` + r.chunkID + `"`, "not a file in a volume", r.ctx},
		{"no Read tool", `,"from_file":"volume:docs:a.jpg"`, "needs the Read tool", noRead},
		{"off a run", `,"from_file":"volume:inbox:generated/kite.png"`, "outside a run", offRun},
	} {
		if _, res := r.set(t, tc.ctx, tc.more); !res.IsError || !strings.Contains(res.Text, tc.want) {
			t.Errorf("%s: %s", tc.name, res.Text)
		}
	}
	if _, data, _, _ := d.ReadAsset(r.ctx, "user", r.chunkID); string(data) != string(r.engine.pic) {
		t.Error("a refused call changed the picture")
	}
	// A clip a chunk holds is no reference picture, and is not read to find out.
	r.chunkID = r.chunk(t)
	if out, res := r.set(t, r.ctx, `,"media_type":"video/mp4","data":"`+base64.StdEncoding.EncodeToString([]byte(clip))+`"`); res.IsError || out["type"] != "video" {
		t.Fatalf("a clip: %s", res.Text)
	}
	r.refused(t, genArgs(`,"references":["document:user/`+r.chunkID+`"]`), "invalid_input", "holds no picture")
	// The run's own inbox needs no Read tool, as for File.
	ref := r.kept(t)
	if _, res := r.set(t, noRead, `,"from_file":"`+ref+`"`); res.IsError {
		t.Errorf("the run's own inbox: %s", res.Text)
	}
}

// A program that may set pictures may not thereby read the run's files.
func TestDocument_SetAssetFromFileNeedsAProgramGrantThatReads(t *testing.T) {
	d, base, _ := documentFixture(t)
	r := newAssetRig(t, d, base)
	ref := r.kept(t)
	for _, tc := range []struct {
		tool, name string
		ok         bool
	}{{"Memory", "get", false}, {"File", "stat", false}, {"File", "keep", true}, {"Read", "call", true}} {
		g := appgrant.Grant{Tools: map[string][]string{"Document": {"set_asset"}, tc.tool: {tc.name}}, Scopes: []string{"user"}}
		ctx := tools.WithAppCall(r.ctx, &tools.AppCall{Tool: "Document", Grant: g})
		if _, res := r.set(t, ctx, `,"from_file":"`+ref+`"`); res.IsError == tc.ok {
			t.Errorf("with %s %s: %s", tc.tool, tc.name, res.Text)
		}
	}
}

// `to` a chunk puts the picture there with its record, and everything that
// would refuse it is asked before an engine is.
func TestMedia_ToAChunk(t *testing.T) {
	d, base, _ := documentFixture(t)
	r := newAssetRig(t, d, base)
	to := func(id string) string {
		return `,"alt":"kite","to":{"document":{"scope":"user","chunk_id":"` + id + `"}}`
	}
	a, res := r.call(t, genArgs(to(r.chunkID)))
	if res.IsError || a.Files[0].Copied != "document:user/"+r.chunkID || a.Files[0].CopyFailed != "" {
		t.Fatal(res.Text)
	}
	if got := genRecord(r.asset(t, r.chunkID, "")); !strings.Contains(got, "SECRETWORD") {
		t.Errorf("record = %s", got)
	}

	run := r.ctx
	refuse := func(name, args, want string) {
		t.Helper()
		before := len(r.engine.reqs)
		if _, res := r.call(t, args); !res.IsError || !strings.Contains(res.Text, want) {
			t.Errorf("%s: %s", name, res.Text)
		}
		if len(r.engine.reqs) != before {
			t.Errorf("%s: an engine was asked first", name)
		}
	}
	refuse("no such chunk", genArgs(to("0123456789abcdef0123456789abcdef")), "no such chunk")
	refuse("several", genArgs(`,"count":2`+to(r.chunkID)), "one picture")
	refuse("two places", genArgs(`,"to":{"volume":{"name":"docs","path":"a/"},"document":{"scope":"user","chunk_id":"`+r.chunkID+`"}}`), "one place")
	r.ctx = tools.UpdateRunPolicy(run, func(p *tools.RunPolicy) { p.Tools = []string{"Media", "File"} })
	refuse("no Document tool", genArgs(to(r.chunkID)), "needs the Document tool")
	r.ctx = tools.WithHookPreCheck(run, func(_ context.Context, name string, in json.RawMessage) (tools.Result, bool) {
		return tools.Result{IsError: true, Text: "not this one"}, name != "Document" || !strings.Contains(string(in), r.chunkID)
	})
	refuse("a hook", genArgs(to(r.chunkID)), "not this one")

	// A program needs Document set_asset in the chunk's scope, and no grant to
	// read files: the picture is the call's own.
	for _, tc := range []struct {
		names, scopes []string
		ok            bool
	}{{[]string{"set_asset"}, []string{"user"}, true}, {[]string{"set_asset"}, []string{"agent"}, false}, {[]string{"get_chunk"}, []string{"user"}, false}} {
		g := appgrant.Grant{Tools: map[string][]string{"Media": {"generate"}, "Document": tc.names}, Scopes: tc.scopes, ModelBudget: true}
		r.ctx = tools.WithAppCall(run, &tools.AppCall{Tool: "Media", Grant: g})
		if !tc.ok {
			refuse("a program", genArgs(to(r.chunkID)), "grant")
		} else if a, res := r.call(t, genArgs(to(r.chunkID))); res.IsError || a.Files[0].Copied == "" {
			t.Errorf("a program with the grant: %s", res.Text)
		}
	}
}

// A chunk that goes while the picture is made leaves the file in the inbox and
// a reason, never a failed call: it is paid for.
func TestMedia_ToAChunkThatIsGoneKeepsTheFile(t *testing.T) {
	d, base, _ := documentFixture(t)
	r := newAssetRig(t, d, base)
	n := 0
	r.ctx = tools.WithHookedExecute(r.ctx, func(_ context.Context, _ string, _ json.RawMessage) tools.Result {
		n++
		return tools.Result{IsError: true, Text: "set_asset: no such chunk"}
	})
	a, res := r.call(t, genArgs(`,"to":{"document":{"scope":"user","chunk_id":"`+r.chunkID+`"}}`))
	if res.IsError || n != 1 || a.Files[0].Copied != "" || !strings.Contains(a.Files[0].CopyFailed, "no such chunk") || a.Files[0].Ref == "" {
		t.Errorf("answer = %s", res.Text)
	}
}
