package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HM Amendment 5 §A5.2: a design names a tenant font as font:<name>; the
// core resolves it in the run's tenant when the design is applied and pins
// the version it found.

const (
	fontFaceV1 = "1111111111111111111111111111111111111111111111111111111111111111"
	fontFaceV2 = "2222222222222222222222222222222222222222222222222222222222222222"
)

// storeTenantFont stores and promotes a one-face FontDef for tenant, as the
// FontDef tool does, naming its face file by sha.
func storeTenantFont(t *testing.T, st store.Store, tenant, name, id, sha string) {
	t.Helper()
	body, _ := json.Marshal(fontDefBody{Family: "Brand Sans", License: "OFL-1.1", Faces: []fontFaceID{{Weight: 400, Style: "normal", SHA256: sha, Size: 4}}})
	ctx := context.Background()
	file := store.FontFile{SHA256: sha, Size: 4, Data: []byte("wOF2")}
	if _, err := st.FontDefCreate(ctx, store.FontDefRow{DefID: id, TenantID: tenant, Name: name, Definition: body, ContentSHA256: "c-" + id}, []string{sha}, []store.FontFile{file}, fluid.MaxTenantFontBytes); err != nil {
		t.Fatal(err)
	}
	if err := st.FontDefSetActive(ctx, tenant, name, id, ""); err != nil {
		t.Fatal(err)
	}
}

func TestSurface_DesignPinsTheRunTenantsActiveFont(t *testing.T) {
	f := newFluidFixture(t)
	storeTenantFont(t, f.st, "acme", "brand", "fd_v1", fontFaceV1)
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"game"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"game","tree":`+statTree+`,"design":{"system":"paper","overrides":{"type":{"heading":"font:brand"}}}}`)
	d := f.storedDesign(t, ctx, "game")
	if d == nil || !strings.HasPrefix(d.Resolved.Tokens["font-heading"], `"fl-t-brand-v1", `) || !d.Resolved.NamesFontFile(fontFaceV1) {
		t.Fatalf("stored design = %+v", d)
	}

	// Pinned at use: a new version reaches the surface only when the agent
	// applies the design again.
	storeTenantFont(t, f.st, "acme", "brand", "fd_v2", fontFaceV2)
	if d := f.storedDesign(t, ctx, "game"); !d.Resolved.NamesFontFile(fontFaceV1) || d.Resolved.NamesFontFile(fontFaceV2) {
		t.Fatalf("a new font version reached the open surface: %+v", d.Resolved.Fonts)
	}
	f.surfaceOK(t, ctx, `{"op":"design","workspace":"game","design":{"system":"paper","overrides":{"type":{"heading":"font:brand"}}}}`)
	if d := f.storedDesign(t, ctx, "game"); !d.Resolved.NamesFontFile(fontFaceV2) || d.Resolved.NamesFontFile(fontFaceV1) {
		t.Fatalf("op=design did not take the new version: %+v", d.Resolved.Fonts)
	}
	// A theme switch keeps the pin.
	f.surfaceOK(t, ctx, `{"op":"theme","workspace":"game","theme":"dark"}`)
	if d := f.storedDesign(t, ctx, "game"); !d.Resolved.NamesFontFile(fontFaceV2) {
		t.Fatalf("a theme switch lost the pinned font: %+v", d.Resolved.Fonts)
	}
}

// Another tenant's font never resolves: the lookup's tenant is the run's,
// and the design has no way to name one.
func TestSurface_DesignNeverResolvesAnotherTenantsFont(t *testing.T) {
	f := newFluidFixture(t)
	storeTenantFont(t, f.st, "other", "rival", "fd_other", fontFaceV1)
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"game"}`)
	res := f.surfaceCall(t, ctx, `{"op":"open","workspace":"game","tree":`+statTree+`,"design":{"system":"loom","overrides":{"type":{"body":"font:rival"}}}}`)
	if refusalClass(res) != fluid.DesignCodeUnknownFont {
		t.Fatalf("another tenant's font resolved: %s", res.Text)
	}
	if strings.Contains(res.Text, fontFaceV1) {
		t.Errorf("the refusal names the other tenant's face: %s", res.Text)
	}
}

// A retired font stops new designs naming it; a surface that pinned it keeps
// it (§A5.1).
func TestSurface_RetiredFontIsRefusedButStaysPinned(t *testing.T) {
	f := newFluidFixture(t)
	storeTenantFont(t, f.st, "acme", "brand", "fd_v1", fontFaceV1)
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"game"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"game","tree":`+statTree+`,"design":{"system":"loom","overrides":{"type":{"body":"font:brand"}}}}`)
	if err := f.st.FontDefSetRetired(context.Background(), "acme", "fd_v1", true); err != nil {
		t.Fatal(err)
	}
	if d := f.storedDesign(t, ctx, "game"); !d.Resolved.NamesFontFile(fontFaceV1) {
		t.Fatalf("retiring the font changed the open surface: %+v", d.Resolved.Fonts)
	}
	res := f.surfaceCall(t, ctx, `{"op":"design","workspace":"game","design":{"system":"loom","overrides":{"type":{"body":"font:brand"}}}}`)
	if refusalClass(res) != fluid.DesignCodeUnknownFont {
		t.Fatalf("a retired font resolved: %s", res.Text)
	}
}

// A snapshot's bundle (RFC IE) carries the faces the design pins, read in the
// workspace's own tenant, at the path the page loads them from; a pinned
// hash the tenant does not hold (another tenant's) is left out.
func TestSurfaceSnapshot_BundleCarriesThePinnedTenantFaces(t *testing.T) {
	f := newFluidFixture(t)
	storeTenantFont(t, f.st, "acme", "brand", "fd_1", fontFaceV1)
	storeTenantFont(t, f.st, "other", "rival", "fd_2", fontFaceV2)
	d, err := fluid.ResolveDesign(fluid.DesignSelection{System: "loom"})
	if err != nil {
		t.Fatal(err)
	}
	for _, sha := range []string{fontFaceV1, fontFaceV2} {
		d.Resolved.Fonts = append(d.Resolved.Fonts, fluid.ResolvedFontFace{Family: "fl-t-brand-v1", Weight: 400, Style: "normal", SHA256: sha})
	}
	tree, err := fluid.ParseTree([]byte(`{"rev":1,"root":` + statTree + `}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := f.surface.snapshotBundle(context.Background(), store.WorkspaceRow{TenantID: "acme", ID: "ws_1"}, tree, fluid.Data{}, &d, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	var b struct {
		Files map[string]struct {
			Headers map[string]string `json:"headers"`
			Body    []byte            `json:"body"`
		} `json:"files"`
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatal(err)
	}
	mine, ok := b.Files[snapshotEntry+"_fluid/fonts/t/"+fontFaceV1+".woff2"]
	if !ok || string(mine.Body) != "wOF2" || mine.Headers["Content-Type"] != "font/woff2" {
		t.Errorf("the pinned face: %v %+v", ok, mine)
	}
	if _, ok := b.Files[snapshotEntry+"_fluid/fonts/t/"+fontFaceV2+".woff2"]; ok {
		t.Error("another tenant's face went into the bundle")
	}
}

// A stored design may name a tenant font; it resolves when a surface takes
// it, in that surface's tenant.
func TestSurface_StoredDesignNamingAFontResolvesItAtUse(t *testing.T) {
	f := newFluidFixture(t)
	raw, _ := fluid.BuiltinDesign("paper")
	var d map[string]any
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	d["name"] = "brand"
	d["type"].(map[string]any)["body"] = "font:brand-sans"
	body, _ := json.Marshal(d)
	canonical, _, err := fluid.CheckStoredDesign("brand", body)
	if err != nil {
		t.Fatalf("a stored design naming a font does not check: %v", err)
	}
	bg := context.Background()
	if _, err := f.st.DesignSystemDefCreate(bg, store.DesignSystemDefRow{DefID: "dsd_1", TenantID: "acme", Name: "brand", Definition: canonical, ContentSHA256: signDesignSystemDef("brand", canonical)}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.DesignSystemDefSetActive(bg, "acme", "brand", "dsd_1", ""); err != nil {
		t.Fatal(err)
	}
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"game"}`)
	if res := f.surfaceCall(t, ctx, `{"op":"open","workspace":"game","tree":`+statTree+`,"design":{"system":"brand"}}`); refusalClass(res) != fluid.DesignCodeUnknownFont {
		t.Fatalf("a stored design's missing font: %s", res.Text)
	}
	storeTenantFont(t, f.st, "acme", "brand-sans", "fd_1", fontFaceV1)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"game","tree":`+statTree+`,"design":{"system":"brand"}}`)
	if d := f.storedDesign(t, ctx, "game"); !d.Resolved.NamesFontFile(fontFaceV1) {
		t.Fatalf("the stored design's font was not pinned: %+v", d.Resolved.Fonts)
	}
}
