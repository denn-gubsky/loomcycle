package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HM Amendment 4 §A4.9: the DesignSystemDef tool.

func designDefFixture(t *testing.T) *DesignSystemDef {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return &DesignSystemDef{Store: s}
}

// designRunCtx is a run of tenant whose design_def_scopes are scopes.
func designRunCtx(tenant string, scopes ...string) context.Context {
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "designer", TenantID: tenant})
	ctx = tools.WithRunID(ctx, "run-"+tenant)
	return tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.DesignDef = tools.DesignDefPolicyValue{Scopes: scopes} })
}

// brandDesign is the loom built-in as a tenant's design, with edit applied.
func brandDesign(t *testing.T, edit func(map[string]any)) map[string]any {
	t.Helper()
	raw, _ := fluid.BuiltinDesign("loom")
	var d map[string]any
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	delete(d, "name")
	d["label"] = "Acme"
	if edit != nil {
		edit(d)
	}
	return d
}

func designOp(t *testing.T, tool *DesignSystemDef, ctx context.Context, in map[string]any) (map[string]any, string, bool) {
	t.Helper()
	b, _ := json.Marshal(in)
	res, err := tool.Execute(ctx, b)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.IsError {
		return nil, res.Text, true
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatalf("decode %s: %v", res.Text, err)
	}
	return out, res.Text, false
}

func mustDesignOp(t *testing.T, tool *DesignSystemDef, ctx context.Context, in map[string]any) map[string]any {
	t.Helper()
	out, text, refused := designOp(t, tool, ctx, in)
	if refused {
		t.Fatalf("%v refused: %s", in["op"], text)
	}
	return out
}

func TestDesignSystemDef_CreateForkPromoteRetireFollowSkillDefSemantics(t *testing.T) {
	tool := designDefFixture(t)
	ctx := designRunCtx("acme", "named:brand")

	v1 := mustDesignOp(t, tool, ctx, map[string]any{"op": "create", "name": "brand", "design": brandDesign(t, nil)})
	if v1["version"] != float64(1) || v1["promoted"] != true || v1["content_sha256"] == "" {
		t.Fatalf("create: %v", v1)
	}
	active, err := tool.Store.DesignSystemDefGetActive(ctx, "acme", "brand")
	if err != nil || active.DefID != v1["def_id"] {
		t.Fatalf("create did not promote: %+v, %v", active, err)
	}

	v2 := mustDesignOp(t, tool, ctx, map[string]any{"op": "fork", "name": "brand", "design": brandDesign(t, func(d map[string]any) {
		d["type"].(map[string]any)["base_px"] = 18
	})})
	if v2["version"] != float64(2) || v2["promoted"] != false || v2["parent_def_id"] != v1["def_id"] {
		t.Fatalf("fork: %v", v2)
	}
	if v2["content_sha256"] == v1["content_sha256"] {
		t.Error("a changed design kept its hash")
	}
	if a, _ := tool.Store.DesignSystemDefGetActive(ctx, "acme", "brand"); a.DefID != v1["def_id"] {
		t.Fatal("a fork without promote moved the active pointer")
	}
	mustDesignOp(t, tool, ctx, map[string]any{"op": "promote", "def_id": v2["def_id"]})
	if a, _ := tool.Store.DesignSystemDefGetActive(ctx, "acme", "brand"); a.DefID != v2["def_id"] {
		t.Fatal("promote did not move the pointer")
	}

	list := mustDesignOp(t, tool, ctx, map[string]any{"op": "list", "name": "brand"})
	if vs := list["versions"].([]any); len(vs) != 2 {
		t.Fatalf("list: %v", list)
	}
	names := mustDesignOp(t, tool, ctx, map[string]any{"op": "list"})
	if ns := names["names"].([]any); len(ns) != 1 || ns[0].(map[string]any)["active_def_id"] != v2["def_id"] {
		t.Fatalf("list names: %v", names)
	}
	if b := mustDesignOp(t, tool, ctx, map[string]any{"op": "get", "name": "paper"}); b["builtin"] != true || b["definition"] == nil {
		t.Fatalf("get a built-in by name: %v", b)
	}
	if a := mustDesignOp(t, tool, ctx, map[string]any{"op": "get", "name": "brand"}); a["def_id"] != v2["def_id"] || a["active"] != true {
		t.Fatalf("get the active version by name: %v", a)
	}
	got := mustDesignOp(t, tool, ctx, map[string]any{"op": "get", "def_id": v1["def_id"]})
	if def, _ := got["definition"].(map[string]any); def["label"] != "Acme" {
		t.Fatalf("get: %v", got)
	}

	// Retiring the active version leaves the name with none.
	mustDesignOp(t, tool, ctx, map[string]any{"op": "retire", "def_id": v2["def_id"], "retired": true})
	if _, err := tool.Store.DesignSystemDefGetActive(ctx, "acme", "brand"); err == nil {
		t.Fatal("the retired active version still resolves")
	}
	if _, text, refused := designOp(t, tool, ctx, map[string]any{"op": "promote", "def_id": v2["def_id"]}); !refused || !strings.Contains(text, "retired") {
		t.Fatalf("promote of a retired version: %s", text)
	}
}

// Writing needs design_def_scopes naming the design; reading and check need
// none, and the operator's own off-run call needs none.
func TestDesignSystemDef_WritesNeedTheGrantReadsDoNot(t *testing.T) {
	tool := designDefFixture(t)
	writer := designRunCtx("acme", "named:brand")
	v1 := mustDesignOp(t, tool, writer, map[string]any{"op": "create", "name": "brand", "design": brandDesign(t, nil)})

	for _, scopes := range [][]string{nil, {"named:other"}} {
		ctx := designRunCtx("acme", scopes...)
		for _, in := range []map[string]any{
			{"op": "create", "name": "brand", "design": brandDesign(t, nil)},
			{"op": "fork", "name": "brand"},
			{"op": "promote", "def_id": v1["def_id"]},
			{"op": "retire", "def_id": v1["def_id"], "retired": true},
		} {
			if _, text, refused := designOp(t, tool, ctx, in); !refused || !strings.Contains(text, "design_def_scopes") {
				t.Errorf("scopes %v, %v: %s", scopes, in["op"], text)
			}
		}
		mustDesignOp(t, tool, ctx, map[string]any{"op": "get", "def_id": v1["def_id"]})
		mustDesignOp(t, tool, ctx, map[string]any{"op": "list"})
		mustDesignOp(t, tool, ctx, map[string]any{"op": "check", "design": brandDesign(t, nil)})
	}

	op := tools.WithCallerTier(tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_http-admin", TenantID: "acme"}), tools.TierOperatorPlane)
	mustDesignOp(t, tool, op, map[string]any{"op": "fork", "name": "brand", "promote": true})
}

// A built-in's name cannot be taken, and the body is held to every check a
// built-in with overrides is, contrast included.
func TestDesignSystemDef_RefusesBuiltinNamesAndUnreadableDesigns(t *testing.T) {
	tool := designDefFixture(t)
	ctx := designRunCtx("acme", "any")
	for _, name := range fluid.BuiltinDesignNames() {
		if _, text, refused := designOp(t, tool, ctx, map[string]any{"op": "create", "name": name, "design": brandDesign(t, nil)}); !refused || !strings.Contains(text, "built-in") {
			t.Errorf("built-in name %q: %s", name, text)
		}
	}
	for _, c := range []struct {
		edit func(map[string]any)
		want string
	}{
		{func(d map[string]any) { d["themes"].(map[string]any)["light"].(map[string]any)["fg"] = "#eeeeee" }, "low_contrast"},
		{func(d map[string]any) { d["type"].(map[string]any)["base_px"] = 99 }, "out_of_range"},
		{func(d map[string]any) { d["css"] = "body{}" }, "unknown_token"},
		{func(d map[string]any) { d["themes"].(map[string]any)["dark"].(map[string]any)["bg"] = "url(x)" }, "invalid_color"},
		{func(d map[string]any) { delete(d, "motion") }, "invalid_design"},
	} {
		for _, op := range []string{"create", "check"} {
			if _, text, refused := designOp(t, tool, ctx, map[string]any{"op": op, "name": "brand", "design": brandDesign(t, c.edit)}); !refused || !strings.Contains(text, c.want) {
				t.Errorf("%s: %s, want %s", op, text, c.want)
			}
		}
	}
	if rows, _ := tool.Store.DesignSystemDefListNames(ctx, "acme"); len(rows) != 0 {
		t.Errorf("a refused design was stored: %+v", rows)
	}
}

// A design of tenant A is never read, listed, forked, promoted or retired
// by tenant B, even by def_id: each answers as not found.
func TestDesignSystemDef_TenantsNeverReachEachOthersDesigns(t *testing.T) {
	tool := designDefFixture(t)
	a := designRunCtx("tenant-a", "any")
	b := designRunCtx("tenant-b", "any")
	v := mustDesignOp(t, tool, a, map[string]any{"op": "create", "name": "brand", "design": brandDesign(t, nil)})
	id := v["def_id"]

	for _, in := range []map[string]any{
		{"op": "get", "def_id": id},
		{"op": "get", "name": "brand"},
		{"op": "promote", "def_id": id},
		{"op": "retire", "def_id": id, "retired": true},
		{"op": "fork", "name": "brand", "parent_def_id": id},
	} {
		if _, text, refused := designOp(t, tool, b, in); !refused || !strings.Contains(text, "not found") {
			t.Errorf("tenant B %v: %s", in["op"], text)
		}
	}
	if out := mustDesignOp(t, tool, b, map[string]any{"op": "list"}); len(out["names"].([]any)) != 0 {
		t.Errorf("tenant B lists tenant A's designs: %v", out)
	}
	if out := mustDesignOp(t, tool, b, map[string]any{"op": "list", "name": "brand"}); len(out["versions"].([]any)) != 0 {
		t.Errorf("tenant B lists tenant A's versions: %v", out)
	}
	if _, text, refused := designOp(t, tool, b, map[string]any{"op": "fork", "name": "brand"}); !refused || !strings.Contains(text, "no active version") {
		t.Errorf("tenant B forked tenant A's active version: %s", text)
	}
	if got, err := tool.Store.DesignSystemDefGetActive(a, "tenant-a", "brand"); err != nil || got.DefID != id || got.Retired {
		t.Errorf("tenant A's design after B's attempts: %+v, %v", got, err)
	}
}

func TestDesignSystemDef_CheckReturnsTheResolvedDesignAndStoresNothing(t *testing.T) {
	tool := designDefFixture(t)
	ctx := designRunCtx("acme")
	out := mustDesignOp(t, tool, ctx, map[string]any{"op": "check", "name": "brand", "design": brandDesign(t, nil)})
	resolved, _ := out["resolved"].(map[string]any)
	if out["ok"] != true || resolved["label"] != "Acme" || resolved["themes"] == nil {
		t.Fatalf("check: %v", out)
	}
	if rows, _ := tool.Store.DesignSystemDefListNames(ctx, "acme"); len(rows) != 0 {
		t.Errorf("check stored a design: %+v", rows)
	}
}
