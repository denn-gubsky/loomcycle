package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HM Amendment 4 §A4.9: a surface names a tenant's stored design as it
// names a built-in.

// storeTenantDesign stores and promotes a design for tenant as the
// DesignSystemDef tool does, with the light accent set to accent.
func storeTenantDesign(t *testing.T, st store.Store, tenant, name, id, accent string) {
	t.Helper()
	raw, _ := fluid.BuiltinDesign("paper")
	var d map[string]any
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	d["name"], d["label"] = name, "Brand of "+tenant
	d["themes"].(map[string]any)["light"].(map[string]any)["accent"] = accent
	body, _ := json.Marshal(d)
	canonical, _, err := fluid.CheckStoredDesign(name, body)
	if err != nil {
		t.Fatalf("the design does not check: %v", err)
	}
	ctx := context.Background()
	if _, err := st.DesignSystemDefCreate(ctx, store.DesignSystemDefRow{DefID: id, TenantID: tenant, Name: name, Definition: canonical, ContentSHA256: signDesignSystemDef(name, canonical)}); err != nil {
		t.Fatal(err)
	}
	if err := st.DesignSystemDefSetActive(ctx, tenant, name, id, ""); err != nil {
		t.Fatal(err)
	}
}

func TestSurface_OpensWithTheTenantsStoredDesignAndItsOverrides(t *testing.T) {
	f := newFluidFixture(t)
	storeTenantDesign(t, f.st, "acme", "brand", "dsd_acme", "#0b6e4f")
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"game"}`)
	out := f.surfaceOK(t, ctx, `{"op":"open","workspace":"game","tree":`+statTree+`,"design":{"system":"brand","theme":"sepia","overrides":{"type":{"base_px":20}}}}`)
	if out["design_rev"] != float64(1) || out["theme"] != "sepia" {
		t.Fatalf("open answered %v", out)
	}
	d := f.storedDesign(t, ctx, "game")
	if d == nil || d.System != "brand" || d.Resolved.Themes["light"].Tokens["accent"] != "#0b6e4f" || d.Resolved.Tokens["size-base"] != "20px" {
		t.Fatalf("stored design = %+v", d)
	}
	// An override under the floor is refused over a stored design too.
	res := f.surfaceCall(t, ctx, `{"op":"design","workspace":"game","design":{"system":"brand","overrides":{"themes":{"light":{"fg":"#eeeeee"}}}}}`)
	if refusalClass(res) != fluid.DesignCodeLowContrast {
		t.Fatalf("an unreadable override: %s", res.Text)
	}
}

// Pinned at use: a new version of the stored design changes surfaces set
// after it, not the one already showing; op=design takes the new one.
func TestSurface_StoredDesignIsPinnedWhenTheSurfaceTakesIt(t *testing.T) {
	f := newFluidFixture(t)
	storeTenantDesign(t, f.st, "acme", "brand", "dsd_v1", "#0b6e4f")
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"game"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"game","tree":`+statTree+`,"design":{"system":"brand"}}`)

	storeTenantDesign(t, f.st, "acme", "brand", "dsd_v2", "#8a3b12")
	if d := f.storedDesign(t, ctx, "game"); d.Resolved.Themes["light"].Tokens["accent"] != "#0b6e4f" {
		t.Fatalf("a new version reached the open surface: %s", d.Resolved.Themes["light"].Tokens["accent"])
	}
	f.surfaceOK(t, ctx, `{"op":"design","workspace":"game","design":{"system":"brand"}}`)
	if d := f.storedDesign(t, ctx, "game"); d.Resolved.Themes["light"].Tokens["accent"] != "#8a3b12" || d.Rev != 2 {
		t.Fatalf("op=design did not take the new version: %+v", d)
	}
}

// op=designs lists the tenant's stored designs beside the built-ins, marked
// stored, and returns one whole by name; another tenant's never appear,
// resolve or read.
func TestSurface_DesignsListsOnlyTheRunTenantsStoredDesigns(t *testing.T) {
	f := newFluidFixture(t)
	storeTenantDesign(t, f.st, "acme", "brand", "dsd_acme", "#0b6e4f")
	storeTenantDesign(t, f.st, "other", "rival", "dsd_other", "#8a3b12")
	ctx := f.runCtx(t, "alice", "", wsSurface)

	out := f.surfaceOK(t, ctx, `{"op":"designs"}`)
	list, _ := out["designs"].([]any)
	if len(list) != 7 {
		t.Fatalf("designs = %v", out)
	}
	last, _ := list[6].(map[string]any)
	if last["name"] != "brand" || last["stored"] != true || last["label"] != "Brand of acme" {
		t.Errorf("the stored entry = %v", last)
	}
	for _, e := range list[:6] {
		if e.(map[string]any)["stored"] != nil {
			t.Errorf("a built-in is marked stored: %v", e)
		}
	}
	one := f.surfaceOK(t, ctx, `{"op":"designs","name":"brand"}`)
	if one["stored"] != true || one["design"].(map[string]any)["label"] != "Brand of acme" {
		t.Errorf("designs brand = %v", one)
	}

	if res := f.surfaceCall(t, ctx, `{"op":"designs","name":"rival"}`); refusalClass(res) != fluid.DesignCodeUnknownSystem {
		t.Errorf("another tenant's design read by name: %s", res.Text)
	}
	f.mustOK(t, ctx, `{"op":"open","name":"game"}`)
	res := f.surfaceCall(t, ctx, `{"op":"open","workspace":"game","tree":`+statTree+`,"design":{"system":"rival"}}`)
	if refusalClass(res) != fluid.DesignCodeUnknownSystem {
		t.Fatalf("another tenant's design resolved: %s", res.Text)
	}
	if !strings.Contains(res.Text, "brand") || strings.Contains(res.Text, "rival\",") || strings.Count(res.Text, "rival") != 1 {
		t.Errorf("the refusal should list the built-ins and acme's own design only: %s", res.Text)
	}
}

// A retired design no longer resolves for a new surface.
func TestSurface_RetiredStoredDesignNoLongerResolves(t *testing.T) {
	f := newFluidFixture(t)
	storeTenantDesign(t, f.st, "acme", "brand", "dsd_acme", "#0b6e4f")
	if err := f.st.DesignSystemDefSetRetired(context.Background(), "acme", "dsd_acme", true); err != nil {
		t.Fatal(err)
	}
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"game"}`)
	res := f.surfaceCall(t, ctx, `{"op":"open","workspace":"game","tree":`+statTree+`,"design":{"system":"brand"}}`)
	if refusalClass(res) != fluid.DesignCodeUnknownSystem {
		t.Fatalf("a retired design resolved: %s", res.Text)
	}
}
