package snapshot

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// plantDesign stores a design as the DesignSystemDef tool does: the body
// checked and compacted, the version promoted.
func plantDesign(t *testing.T, s store.Store, tenant, name, id string, edit func(map[string]any)) {
	t.Helper()
	raw, _ := fluid.BuiltinDesign("slate")
	var d map[string]any
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	d["name"] = name
	body, _ := json.Marshal(d)
	if edit == nil {
		if body, _, _ = fluid.CheckStoredDesign(name, body); body == nil {
			t.Fatal("the planted design does not check")
		}
	} else {
		edit(d)
		body, _ = json.Marshal(d)
	}
	ctx := context.Background()
	if _, err := s.DesignSystemDefCreate(ctx, store.DesignSystemDefRow{DefID: id, TenantID: tenant, Name: name, Definition: body, ContentSHA256: "sha-" + id}); err != nil {
		t.Fatal(err)
	}
	if err := s.DesignSystemDefSetActive(ctx, tenant, name, id, ""); err != nil {
		t.Fatal(err)
	}
}

func TestDesignSystemDefs_RoundTripKeepsEachTenantsDesigns(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	plantDesign(t, src, "acme", "brand", "dsd_1", nil)
	plantDesign(t, src, "beta", "brand", "dsd_2", nil)

	res := mustRestore(t, dst, mustCapture(t, src), RestoreOptions{Validators: passValidators()})
	c := res.Counts()
	if c["design_system_defs"] != 2 || c["design_system_def_active"] != 2 {
		t.Fatalf("counts %v (warnings %v)", c, res.Warnings)
	}
	for _, tenant := range []string{"acme", "beta"} {
		got, err := dst.DesignSystemDefGetActive(context.Background(), tenant, "brand")
		if err != nil || got.TenantID != tenant {
			t.Errorf("%s's design after restore: %+v, %v", tenant, got, err)
		}
	}
	// A second restore into the same store inserts nothing.
	again := mustRestore(t, dst, mustCapture(t, src), RestoreOptions{Validators: passValidators()})
	if c := again.Counts(); c["design_system_defs"] != 0 || c["design_system_def_active"] != 0 {
		t.Errorf("a repeated restore inserted %v", c)
	}
}

// A captured body is checked as create checks a new one: a hand-edited
// design under the contrast floor stays out, and so does its pointer.
func TestDesignSystemDefs_RestoreRefusesADesignCreateWouldRefuse(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	plantDesign(t, src, "acme", "grey", "dsd_1", func(d map[string]any) {
		d["themes"].(map[string]any)["light"].(map[string]any)["fg"] = "#eeeeee"
	})

	res := mustRestore(t, dst, mustCapture(t, src), RestoreOptions{Validators: passValidators()})
	if c := res.Counts(); c["design_system_defs"] != 0 || c["design_system_def_active"] != 0 {
		t.Fatalf("a refused design restored: %v", c)
	}
	if res.DesignSystemDefsRefused != 1 || !warningWith(res.Warnings, "design_system_def acme/grey", "low_contrast") && !warningWith(res.Warnings, "grey", "fg on bg") {
		t.Errorf("refused %d, warnings %v", res.DesignSystemDefsRefused, res.Warnings)
	}
	if _, err := dst.DesignSystemDefGetActive(context.Background(), "acme", "grey"); err == nil {
		t.Error("the refused design resolves on the target")
	}
}

// A host that never stored a design captures no design section, so its
// snapshots read as they did before.
func TestDesignSystemDefs_NoDesignsNoSection(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	if raw := string(mustCapture(t, src)); strings.Contains(raw, "design_system_def") {
		t.Error("an empty host captured a design section")
	}
}
