package http

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluid/shell"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HM Amendment 5 §A5.2: the core serves a tenant's font face on the
// surface's own path, ./_fluid/fonts/t/<sha256>.woff2, only for a face the
// surface's pinned design names and only from the surface's own tenant.

const (
	pinnedFace   = "abababababababababababababababababababababababababababababababab"
	unpinnedFace = "2222222222222222222222222222222222222222222222222222222222222222"
	foreignFace  = "3333333333333333333333333333333333333333333333333333333333333333"
)

// tenantFontSurface is a surface whose design pins faces, served by a
// Server reading the fixture's store. acme holds the pinned face and an
// unpinned one; other holds foreignFace, which acme's design also names.
func tenantFontSurface(t *testing.T) *exposureFixture {
	t.Helper()
	f := surfaceExposure(t, true)
	ctx := context.Background()
	face := func(sha string, data []byte) store.FontFile {
		return store.FontFile{SHA256: sha, Size: int64(len(data)), Data: data}
	}
	inter, _, _ := shell.Font("inter.129128c3830a.woff2")
	put := func(tenant, id, sha string, data []byte) {
		if _, err := f.st.FontDefCreate(ctx, store.FontDefRow{DefID: id, TenantID: tenant, Name: "brand-" + id, Definition: json.RawMessage(`{}`), ContentSHA256: id},
			[]string{sha}, []store.FontFile{face(sha, data)}, fluid.MaxTenantFontBytes); err != nil {
			t.Fatal(err)
		}
	}
	put("acme", "fd_1", pinnedFace, inter)
	put("acme", "fd_2", unpinnedFace, []byte("wOF2-unpinned"))
	put("other", "fd_3", foreignFace, []byte("wOF2-foreign"))

	d, err := fluid.ResolveDesign(fluid.DesignSelection{System: "loom"})
	if err != nil {
		t.Fatal(err)
	}
	for _, sha := range []string{pinnedFace, foreignFace} {
		d.Resolved.Fonts = append(d.Resolved.Fonts, fluid.ResolvedFontFace{Family: "fl-t-brand-v1", Weight: 400, Style: "normal", SHA256: sha})
	}
	b, _ := json.Marshal(d)
	text := string(b)
	if ok, err := f.st.WorkspaceExposureSetDesign(ctx, "acme", testExposureID, nil, &text); err != nil || !ok {
		t.Fatalf("design: %v, %v", ok, err)
	}
	srv := &Server{store: f.st}
	f.fluid = srv.fluidSurface
	f.rebuild()
	return f
}

var tenantFontsBase = surfaceBase + fluidFontsPath + "t/"

func TestFluidSurface_ServesThePinnedTenantFace(t *testing.T) {
	f := tenantFontSurface(t)
	w := f.as(alice, http.MethodGet, tenantFontsBase+pinnedFace+".woff2", nil)
	want, _, _ := shell.Font("inter.129128c3830a.woff2")
	if w.Code != http.StatusOK || w.Body.String() != string(want) {
		t.Fatalf("pinned face: %d (%d bytes)", w.Code, w.Body.Len())
	}
	h := w.Header()
	if h.Get("Content-Type") != "font/woff2" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != shell.FontCacheControl {
		t.Errorf("headers %v", h)
	}
	if n := f.seenCount(); n != 0 {
		t.Errorf("the workspace was asked %d times for a font", n)
	}
}

// One answer for every face the surface may not have: a face of its tenant
// its design does not pin, another tenant's face even when the design names
// it, an unknown hash, and any name that is not <sha256>.woff2. So the route
// is no oracle of what any tenant stores.
func TestFluidSurface_TenantFaceRouteIsOneNotFoundForAllElse(t *testing.T) {
	f := tenantFontSurface(t)
	for _, name := range []string{
		unpinnedFace + ".woff2",
		foreignFace + ".woff2",
		strings.Repeat("4", 64) + ".woff2",
		pinnedFace,
		pinnedFace + ".ttf",
		strings.ToUpper(pinnedFace) + ".woff2",
		"x/" + pinnedFace + ".woff2",
		"",
	} {
		w := f.as(alice, http.MethodGet, tenantFontsBase+name, nil)
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "no such font") {
			t.Errorf("%q: %d %q, want the one 404", name, w.Code, w.Body.String())
		}
	}
}

// A surface with no design, or with a design of bundled fonts only, serves
// no tenant face at all.
func TestFluidSurface_SurfaceWithoutPinnedFontsServesNoTenantFace(t *testing.T) {
	f := surfaceExposure(t, true)
	if _, err := f.st.FontDefCreate(context.Background(), store.FontDefRow{DefID: "fd_1", TenantID: "acme", Name: "brand", Definition: json.RawMessage(`{}`), ContentSHA256: "x"},
		[]string{pinnedFace}, []store.FontFile{{SHA256: pinnedFace, Size: 4, Data: []byte("wOF2")}}, fluid.MaxTenantFontBytes); err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: f.st}
	f.fluid = srv.fluidSurface
	f.rebuild()
	if w := f.as(alice, http.MethodGet, tenantFontsBase+pinnedFace+".woff2", nil); w.Code != http.StatusNotFound {
		t.Errorf("no design: %d", w.Code)
	}
}
