package builtin

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/svg"
)

// RFC IT §4.5: a document and a surface keep an SVG only as the core's
// rebuild of it.

const (
	hostileSVG = `<svg viewBox="0 0 24 12" onload="alert(1)"><script>alert(1)</script><path d="M0 0h9" fill="red"/></svg>`
	rebuiltSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 12"><path d="M0 0h9" fill="red"></path></svg>`
)

func writeDoc(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDocument_SetAssetKeepsARebuiltSVG(t *testing.T) {
	d, base, _ := documentFixture(t)
	r := newAssetRig(t, d, base)
	writeDoc(t, r.docs, "icon.svg", hostileSVG)
	writeDoc(t, r.docs, "clean.svg", rebuiltSVG)
	writeDoc(t, r.docs, "page.svg", `<html><body>an <svg><path/></svg></body></html>`)
	writeDoc(t, r.docs, "hidden.svg", `<svg><script>alert(1)</script></svg>`)
	b64 := base64.StdEncoding.EncodeToString([]byte(hostileSVG))
	for name, more := range map[string]string{
		"a file":                 `,"from_file":"volume:docs:icon.svg"`,
		"a file, its type named": `,"from_file":"volume:docs:icon.svg","media_type":"image/svg+xml"`,
		"data":                   `,"media_type":"image/svg+xml","data":"` + b64 + `"`,
	} {
		out, res := r.set(t, r.ctx, more)
		if res.IsError || out["type"] != "image" || !strings.Contains(res.Text, `"left_out":["\u003cscript\u003e","onload"]`) {
			t.Errorf("%s: %s", name, res.Text)
		}
		mt, data, _, err := d.ReadAsset(r.ctx, "user", r.chunkID)
		if err != nil || mt != "image/svg+xml" || string(data) != rebuiltSVG {
			t.Errorf("%s: kept %s %s, %v", name, mt, data, err)
		}
	}
	if out, res := r.set(t, r.ctx, `,"from_file":"volume:docs:clean.svg"`); res.IsError || out["left_out"] != nil {
		t.Errorf("a clean drawing: %s", res.Text)
	}
	for more, want := range map[string]string{
		`,"from_file":"volume:docs:page.svg"`:                          "not an SVG drawing",
		`,"from_file":"volume:docs:hidden.svg"`:                        "nothing visible",
		`,"media_type":"image/svg+xml","data":"eA=="`:                  "not an SVG drawing",
		`,"media_type":"image/png","from_file":"volume:docs:icon.svg"`: "not image/png",
	} {
		if _, res := r.set(t, r.ctx, more); !res.IsError || !strings.Contains(res.Text, want) {
			t.Errorf("%s: %s", more, res.Text)
		}
	}
	if _, data, _, _ := d.ReadAsset(r.ctx, "user", r.chunkID); string(data) != rebuiltSVG {
		t.Error("a refused call changed the drawing")
	}
	// No vision provider takes an SVG, as a picture to describe or to draw from.
	if list, err := d.ListUndescribedAssets(r.ctx, "user", 10); err != nil || len(list) != 0 {
		t.Errorf("the describe pass is offered %v, %v", list, err)
	}
	r.refused(t, genArgs(`,"references":["document:user/`+r.chunkID+`"]`), "invalid_input", "image/svg+xml")
	r.refused(t, genArgs(`,"references":["volume:docs:icon.svg"]`), "invalid_input", "image/svg+xml")
}

func TestDocument_SVGSurvivesMarkdown(t *testing.T) {
	d, base, _ := documentFixture(t)
	r := newAssetRig(t, d, base)
	if _, res := r.set(t, r.ctx, `,"media_type":"image/svg+xml","data":"`+base64.StdEncoding.EncodeToString([]byte(hostileSVG))+`"`); res.IsError {
		t.Fatal(res.Text)
	}
	md := asStr(copyExec(t, d, r.ctx, `{"op":"export_md","scope":"user","id":"`+r.docID+`"}`)["markdown"])
	kept := base64.StdEncoding.EncodeToString([]byte(rebuiltSVG))
	if !strings.Contains(md, "data:image/svg+xml;base64,"+kept) {
		t.Fatalf("export: %s", md)
	}
	// Markdown from anywhere: the bytes in it are as untrusted as any.
	md = strings.Replace(md, kept, base64.StdEncoding.EncodeToString([]byte(hostileSVG)), 1)
	in := jsonString(md)
	copyExec(t, d, r.ctx, `{"op":"import_md","scope":"user","markdown":`+in+`}`)
	key := userKey(t, d, r.ctx)
	res, err := d.query(r.ctx, key, `SELECT bytes FROM chunk_assets`)
	if err != nil || len(res.Rows) != 2 {
		t.Fatalf("%d drawings after the import, %v", len(res.Rows), err)
	}
	for _, row := range res.Rows {
		if string(asBytes(row[0])) != rebuiltSVG {
			t.Errorf("kept %s", asBytes(row[0]))
		}
	}
}

func TestSurfacePin_SVGIsPinnedRebuilt(t *testing.T) {
	f := newPinFixture(t)
	writeDoc(t, f.docs, "icon.svg", hostileSVG)
	writeDoc(t, f.docs, "icon.png", hostileSVG)
	writeDoc(t, f.docs, "big.svg", "<svg><path/>"+strings.Repeat(" ", svg.MaxBytes)+"</svg>")
	writeDoc(t, f.docs, "broken.svg", "<svg><path></svg>")
	node := func(name string) fluid.Tree {
		return pinTree(t, `{"id":"a","type":"image","src":{"volume":{"name":"docs","path":"`+name+`"}}}`)
	}
	next := node("icon.svg")
	f.mustPin(t, fluid.Tree{}, next)
	m, err := f.st.SurfaceMediaGet(context.Background(), "tnt", srcOf(t, next, "a", "src").Media)
	if err != nil || m.MediaType != "image/svg+xml" || m.Width != 24 || m.Height != 12 || string(m.Data) != rebuiltSVG {
		t.Errorf("kept %s %dx%d %s, %v", m.MediaType, m.Width, m.Height, m.Data, err)
	}
	for name, code := range map[string]string{"icon.png": "media_type_refused", "big.svg": "media_too_large", "broken.svg": "media_malformed"} {
		if res := f.pin(t, fluid.Tree{}, node(name)); !res.IsError || !strings.Contains(res.Text, code) {
			t.Errorf("%s: %s", name, res.Text)
		}
	}
}
