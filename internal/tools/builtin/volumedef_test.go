package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/dynvol"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// volumeDefFixture builds a VolumeDef tool over in-memory SQLite + a config
// with a dynamic_root pointing at a real temp dir. Returns the tool, an
// "any"-scope ctx for the shared tenant, the resolved dynamic root path,
// and cleanup. scopes lets a test override the volume_def_scopes grant.
func volumeDefFixture(t *testing.T, scopes ...string) (*VolumeDef, context.Context, string, func()) {
	t.Helper()
	s, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	// EvalSymlinks so the derived/resolved paths match on macOS (/var ->
	// /private/var), where the purge fence's EvalSymlinks would otherwise
	// see a different real path than the configured one.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Volumes: map[string]config.Volume{
			"pool":   {Path: root, Mode: "rw", DynamicRoot: true},
			"static": {Path: root, Mode: "ro"}, // a non-root static volume (ground-truth collision test)
		},
	}
	tool := &VolumeDef{Store: s, Cfg: cfg, MaxNameLen: 64}
	if len(scopes) == 0 {
		scopes = []string{"any"}
	}
	ctx := tools.WithRunIdentity(ephemeralWritable(authz.WithMode(context.Background(), authz.ModeCompat)), tools.RunIdentityValue{AgentID: "a_admin"})
	// As the operator: whose volume a caller may remove is
	// volumedef_creator_test.go's subject.
	ctx = tools.WithCallerTier(ctx, tools.TierOperatorPlane)
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.VolumeDef = tools.VolumeDefPolicyValue{Scopes: scopes} })
	return tool, ctx, root, func() { _ = s.Close() }
}

func vdExec(t *testing.T, tool *VolumeDef, ctx context.Context, body string) (map[string]any, tools.Result) {
	t.Helper()
	res, err := tool.Execute(ctx, json.RawMessage(body))
	if err != nil {
		t.Fatalf("Execute(%s): %v", body, err)
	}
	if res.IsError {
		return nil, res
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatalf("decode %q: %v", res.Text, err)
	}
	return out, res
}

// create derives <root>/_shared/<name> and mkdirs it.
func TestVolumeDefTool_CreateDerivesPathAndMkdirs(t *testing.T) {
	tool, ctx, root, cleanup := volumeDefFixture(t)
	defer cleanup()

	out, res := vdExec(t, tool, ctx, `{"op":"create","name":"repo-a","mode":"rw"}`)
	if res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	want := filepath.Join(root, "_shared", "repo-a")
	if out["path"] != want {
		t.Errorf("path = %v, want %v", out["path"], want)
	}
	if out["mode"] != "rw" {
		t.Errorf("mode = %v, want rw", out["mode"])
	}
	if info, err := os.Stat(want); err != nil || !info.IsDir() {
		t.Errorf("directory not created at %q: err=%v", want, err)
	}
}

// A tenant create lands under <root>/<tenant>/<name>.
func TestVolumeDefTool_CreateTenantSegment(t *testing.T) {
	tool, baseCtx, root, cleanup := volumeDefFixture(t)
	defer cleanup()
	ctx := tools.WithRunIdentity(baseCtx, tools.RunIdentityValue{AgentID: "a", TenantID: "acme"})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.VolumeDef = tools.VolumeDefPolicyValue{Scopes: []string{"any"}} })

	out, res := vdExec(t, tool, ctx, `{"op":"create","name":"work"}`)
	if res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	want := filepath.Join(root, "acme", "work")
	if out["path"] != want {
		t.Errorf("path = %v, want %v", out["path"], want)
	}
	if out["mode"] != "rw" { // default mode
		t.Errorf("default mode = %v, want rw", out["mode"])
	}
}

// create refuses a bad name (path injection attempts).
func TestVolumeDefTool_CreateRefusesBadName(t *testing.T) {
	tool, ctx, _, cleanup := volumeDefFixture(t)
	defer cleanup()
	for _, bad := range []string{"../x", "a/b", ".x", "Repo", "with space", ""} {
		body := `{"op":"create","name":` + mustJSON(bad) + `}`
		_, res := vdExec(t, tool, ctx, body)
		if !res.IsError {
			t.Errorf("name %q should be refused", bad)
		}
	}
}

// create refuses a derived path that is already a symlink out of the dynamic
// root: MkdirAll would follow it, and the row would bind an agent to the
// directory it points at. No row is written.
func TestVolumeDefTool_CreateRefusesASymlinkedDerivedPath(t *testing.T) {
	tool, ctx, root, cleanup := volumeDefFixture(t)
	defer cleanup()
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "_shared"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "_shared", "planted")); err != nil {
		t.Fatal(err)
	}
	_, res := vdExec(t, tool, ctx, `{"op":"create","name":"planted"}`)
	if !res.IsError || !strings.Contains(res.Text, "symlink") {
		t.Fatalf("create over a symlinked path should be refused, got: %s", res.Text)
	}
	if _, err := tool.Store.VolumeDefGetByName(ctx, "", "planted"); err == nil {
		t.Error("a refused create still wrote a volume row")
	}
}

// A snapshot restore refuses what create refuses: a name that is not one
// charset-clean segment, a mode other than rw/ro, a reserved tenant segment.
func TestValidateVolumeDefBody_RefusesWhatCreateRefuses(t *testing.T) {
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{`{"tenant_id":"acme","name":"data","mode":"rw"}`, true},
		{`{"name":"data","mode":"ro"}`, true},
		{`{"tenant_id":"acme","name":"../etc","mode":"rw"}`, false},
		{`{"tenant_id":"acme","name":"a/b","mode":"rw"}`, false},
		{`{"tenant_id":"acme","name":"","mode":"rw"}`, false},
		{`{"tenant_id":"acme","name":"data","mode":"rwx"}`, false},
		{`{"tenant_id":"acme","name":"data","mode":""}`, false},
		{`{"tenant_id":"_shared","name":"data","mode":"rw"}`, false},
		{`{"tenant_id":"_ephemeral","name":"data","mode":"rw"}`, false},
		{`not json`, false},
	} {
		err := ValidateVolumeDefBody(json.RawMessage(tc.body))
		if (err == nil) != tc.ok {
			t.Errorf("ValidateVolumeDefBody(%s) err = %v, want ok=%v", tc.body, err, tc.ok)
		}
	}
}

// A hand-edited snapshot entry's tenant_id is used verbatim as a path segment
// on restore, so one carrying path components (or a reserved name in another
// case) would derive another tenant's tree.
func TestValidateVolumeDefBody_RefusesSlashTenant(t *testing.T) {
	for _, tenant := range []string{"x/..", "a/b", "..", ".", "acme/work", "_Shared", "_EPHEMERAL"} {
		body, _ := json.Marshal(map[string]string{"tenant_id": tenant, "name": "data", "mode": "rw"})
		if err := ValidateVolumeDefBody(body); err == nil {
			t.Errorf("ValidateVolumeDefBody accepted tenant_id %q", tenant)
		}
	}
}

// Purge derives <root>/<tenant>/<name> and deletes it. For a run whose tenant
// id is "x/.." that is <root>/acme — the whole of tenant acme's volume tree —
// so the tool must refuse the tenant before deriving anything.
func TestVolumeDefTool_PurgeRefusesTenantWithPathComponents(t *testing.T) {
	tool, _, root, cleanup := volumeDefFixture(t)
	defer cleanup()
	precious := filepath.Join(root, "acme", "data", "precious.txt")
	if err := os.MkdirAll(filepath.Dir(precious), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(precious, []byte("tenant acme's data"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_x", TenantID: "x/.."})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.VolumeDef = tools.VolumeDefPolicyValue{Scopes: []string{"any"}} })
	def, _ := json.Marshal(dynvol.Body{Path: filepath.Join(root, "acme"), Mode: "rw"})
	if _, err := tool.Store.VolumeDefCreate(ctx, store.VolumeDefRow{TenantID: "x/..", Name: "acme", Definition: def}, store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}

	_, res := vdExec(t, tool, ctx, `{"op":"purge","name":"acme"}`)
	if !res.IsError || !strings.Contains(res.Text, "tenant id") {
		t.Errorf("purge under tenant %q = %s, want a tenant-id refusal", "x/..", res.Text)
	}
	if _, err := os.Stat(precious); err != nil {
		t.Errorf("purge under tenant \"x/..\" deleted tenant acme's tree: %v", err)
	}
}

// create refuses a name colliding with a static volume (yaml is ground truth).
func TestVolumeDefTool_CreateRefusesStaticCollision(t *testing.T) {
	tool, ctx, _, cleanup := volumeDefFixture(t)
	defer cleanup()
	_, res := vdExec(t, tool, ctx, `{"op":"create","name":"static"}`)
	if !res.IsError || !strings.Contains(res.Text, "ground truth") {
		t.Errorf("static collision should be refused, got: %s", res.Text)
	}
}

// create refuses when no dynamic_root is configured.
func TestVolumeDefTool_CreateRefusesNoDynamicRoot(t *testing.T) {
	s, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	root, _ := filepath.EvalSymlinks(t.TempDir())
	cfg := &config.Config{Volumes: map[string]config.Volume{
		"plain": {Path: root, Mode: "rw"}, // no dynamic_root
	}}
	tool := &VolumeDef{Store: s, Cfg: cfg}
	ctx := tools.UpdateRunPolicy(tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{}), func(rp *tools.RunPolicy) { rp.VolumeDef = tools.VolumeDefPolicyValue{Scopes: []string{"any"}} })
	_, res := vdExec(t, tool, ctx, `{"op":"create","name":"x"}`)
	if !res.IsError || !strings.Contains(res.Text, "no dynamic volume root configured") {
		t.Errorf("expected no-dynamic-root refusal, got: %s", res.Text)
	}
}

// Idempotent: identical re-create is a no-op-OK; a different mode updates it.
func TestVolumeDefTool_CreateIdempotentAndUpdatesMode(t *testing.T) {
	tool, ctx, _, cleanup := volumeDefFixture(t)
	defer cleanup()
	if _, res := vdExec(t, tool, ctx, `{"op":"create","name":"data","mode":"rw"}`); res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	out, res := vdExec(t, tool, ctx, `{"op":"create","name":"data","mode":"rw"}`)
	if res.IsError {
		t.Fatalf("re-create identical: %s", res.Text)
	}
	if out["mode"] != "rw" {
		t.Errorf("mode = %v", out["mode"])
	}
	// Different mode updates.
	out, res = vdExec(t, tool, ctx, `{"op":"create","name":"data","mode":"ro"}`)
	if res.IsError || out["mode"] != "ro" {
		t.Errorf("mode update failed: %v %s", out, res.Text)
	}
	// Still exactly one row.
	listOut, _ := vdExec(t, tool, ctx, `{"op":"list"}`)
	if vols, _ := listOut["volumes"].([]any); len(vols) != 1 {
		t.Errorf("update minted a new row: %d volumes", len(vols))
	}
}

// delete removes the row but LEAVES files on disk.
func TestVolumeDefTool_DeleteLeavesFiles(t *testing.T) {
	tool, ctx, root, cleanup := volumeDefFixture(t)
	defer cleanup()
	vdExec(t, tool, ctx, `{"op":"create","name":"keep","mode":"rw"}`)
	dir := filepath.Join(root, "_shared", "keep")
	marker := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(marker, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, res := vdExec(t, tool, ctx, `{"op":"delete","name":"keep"}`)
	if res.IsError {
		t.Fatalf("delete: %s", res.Text)
	}
	if out["files_removed"] != false {
		t.Errorf("delete should not remove files: %v", out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("delete removed the files (should leave them): %v", err)
	}
	// Row is gone.
	if _, res := vdExec(t, tool, ctx, `{"op":"get","name":"keep"}`); !res.IsError {
		t.Error("row still present after delete")
	}
}

// purge removes the row AND the directory.
func TestVolumeDefTool_PurgeRemovesRowAndFiles(t *testing.T) {
	tool, ctx, root, cleanup := volumeDefFixture(t)
	defer cleanup()
	vdExec(t, tool, ctx, `{"op":"create","name":"gone","mode":"rw"}`)
	dir := filepath.Join(root, "_shared", "gone")
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, res := vdExec(t, tool, ctx, `{"op":"purge","name":"gone"}`)
	if res.IsError {
		t.Fatalf("purge: %s", res.Text)
	}
	if out["files_removed"] != true {
		t.Errorf("purge should remove files: %v", out)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("purge left the directory: err=%v", err)
	}
	if _, res := vdExec(t, tool, ctx, `{"op":"get","name":"gone"}`); !res.IsError {
		t.Error("row still present after purge")
	}
}

// THE FENCE TEST. A row whose stored definition.path was tampered to escape
// the dynamic root must NOT cause purge to delete the tampered target —
// purge RE-DERIVES the path from (root, tenant, name) and only ever
// RemoveAll's the derived path. We assert the escape target survives.
//
// FAIL-BEFORE: if purge trusted the stored path (os.RemoveAll(body.Path)),
// the escape directory below would be deleted and this test would fail.
func TestVolumeDefTool_PurgeReDerivesIgnoringTamperedPath(t *testing.T) {
	tool, ctx, root, cleanup := volumeDefFixture(t)
	defer cleanup()

	// A directory OUTSIDE the dynamic root that an attacker would target.
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	escapeFile := filepath.Join(outside, "precious.txt")
	if err := os.WriteFile(escapeFile, []byte("do not delete"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create the volume legitimately, then tamper the stored path directly
	// in the store to point at `outside`.
	vdExec(t, tool, ctx, `{"op":"create","name":"evil","mode":"rw"}`)
	tampered, _ := json.Marshal(dynvol.Body{Path: outside, Mode: "rw"})
	row, err := tool.Store.VolumeDefGetByName(ctx, "", "evil")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Store.VolumeDefUpdate(ctx, row, tampered); err != nil {
		t.Fatal(err)
	}

	// The derived (real) directory still exists from create.
	derived := filepath.Join(root, "_shared", "evil")
	if _, err := os.Stat(derived); err != nil {
		t.Fatalf("derived dir missing: %v", err)
	}

	out, res := vdExec(t, tool, ctx, `{"op":"purge","name":"evil"}`)
	if res.IsError {
		t.Fatalf("purge: %s", res.Text)
	}
	// The DERIVED dir is gone; the TAMPERED escape target is untouched.
	if _, err := os.Stat(derived); !os.IsNotExist(err) {
		t.Errorf("purge did not remove the derived dir: %v", err)
	}
	if _, err := os.Stat(escapeFile); err != nil {
		t.Errorf("FENCE BREACH: purge followed the tampered path and deleted %q: %v", escapeFile, err)
	}
	_ = out
}

// Tenant isolation: tenant A cannot get/delete/purge tenant B's volume.
func TestVolumeDefTool_TenantIsolationOpaque404(t *testing.T) {
	tool, baseCtx, _, cleanup := volumeDefFixture(t)
	defer cleanup()
	ctxA := tools.UpdateRunPolicy(tools.WithRunIdentity(baseCtx, tools.RunIdentityValue{TenantID: "a"}), func(rp *tools.RunPolicy) { rp.VolumeDef = tools.VolumeDefPolicyValue{Scopes: []string{"any"}} })
	ctxB := tools.UpdateRunPolicy(tools.WithRunIdentity(baseCtx, tools.RunIdentityValue{TenantID: "b"}), func(rp *tools.RunPolicy) { rp.VolumeDef = tools.VolumeDefPolicyValue{Scopes: []string{"any"}} })

	vdExec(t, tool, ctxA, `{"op":"create","name":"secret","mode":"rw"}`)

	// B cannot get / delete / purge A's volume → opaque not-found.
	for _, op := range []string{`{"op":"get","name":"secret"}`, `{"op":"delete","name":"secret"}`, `{"op":"purge","name":"secret"}`} {
		_, res := vdExec(t, tool, ctxB, op)
		if !res.IsError || !strings.Contains(res.Text, "not found") {
			t.Errorf("B op %s should be opaque-404, got: %s", op, res.Text)
		}
	}
	// A's volume still resolves for A.
	if _, res := vdExec(t, tool, ctxA, `{"op":"get","name":"secret"}`); res.IsError {
		t.Errorf("A lost its own volume: %s", res.Text)
	}
}

// Capability gate: default-deny on empty scopes; named:x allows only x; any allows all.
func TestVolumeDefTool_CapabilityGate(t *testing.T) {
	// Empty scopes → default-deny on create/delete/purge.
	tool, baseCtx, _, cleanup := volumeDefFixture(t)
	defer cleanup()
	denyCtx := tools.UpdateRunPolicy(tools.WithRunIdentity(baseCtx, tools.RunIdentityValue{}), func(rp *tools.RunPolicy) { rp.VolumeDef = tools.VolumeDefPolicyValue{} })
	for _, op := range []string{`{"op":"create","name":"x"}`, `{"op":"delete","name":"x"}`, `{"op":"purge","name":"x"}`} {
		_, res := vdExec(t, tool, denyCtx, op)
		if !res.IsError || !strings.Contains(res.Text, "default-deny") {
			t.Errorf("empty scopes should default-deny %s, got: %s", op, res.Text)
		}
	}

	// named:allowed permits "allowed" but refuses "other".
	namedCtx := tools.UpdateRunPolicy(tools.WithRunIdentity(baseCtx, tools.RunIdentityValue{}), func(rp *tools.RunPolicy) {
		rp.VolumeDef = tools.VolumeDefPolicyValue{Scopes: []string{"named:allowed"}}
	})
	if _, res := vdExec(t, tool, namedCtx, `{"op":"create","name":"allowed"}`); res.IsError {
		t.Errorf("named:allowed should permit create allowed: %s", res.Text)
	}
	if _, res := vdExec(t, tool, namedCtx, `{"op":"create","name":"other"}`); !res.IsError {
		t.Error("named:allowed should refuse create other")
	}
	// The gate applies to delete + purge too — not just create.
	for _, op := range []string{`{"op":"delete","name":"other"}`, `{"op":"purge","name":"other"}`} {
		if _, res := vdExec(t, tool, namedCtx, op); !res.IsError {
			t.Errorf("named:allowed should refuse %s on other", op)
		}
	}
}

// A tenant whose minted id is literally the reserved shared segment is refused
// on every op — it would otherwise collide on-disk with the shared tenant
// (one could purge the other's volume tree). Operator-gated, cheaply fenced.
func TestVolumeDefTool_ReservedTenantRefused(t *testing.T) {
	tool, baseCtx, _, cleanup := volumeDefFixture(t)
	defer cleanup()
	ctx := tools.UpdateRunPolicy(tools.WithRunIdentity(baseCtx, tools.RunIdentityValue{TenantID: "_shared"}), func(rp *tools.RunPolicy) { rp.VolumeDef = tools.VolumeDefPolicyValue{Scopes: []string{"any"}} })
	for _, op := range []string{`{"op":"create","name":"x"}`, `{"op":"purge","name":"x"}`, `{"op":"list"}`} {
		if _, res := vdExec(t, tool, ctx, op); !res.IsError || !strings.Contains(res.Text, "reserved") {
			t.Errorf("reserved tenant must be refused on %s; got %s", op, res.Text)
		}
	}
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// ---- RFC AH Phase 2b ephemeral volume tool tests ----

// ephemeralCtx derives an ephemeral-capable ctx (RootRunID + a fresh
// EphemeralVolumeSet) from the fixture's base ctx.
func ephemeralCtx(base context.Context, rootRunID string) (context.Context, *tools.EphemeralVolumeSet) {
	set := tools.NewEphemeralVolumeSet()
	ctx := tools.WithRunIdentity(base, tools.RunIdentityValue{AgentID: "a", RootRunID: rootRunID})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.VolumeDef = tools.VolumeDefPolicyValue{Scopes: []string{"any"}} })
	ctx = tools.WithEphemeralVolumes(ctx, set)
	return ctx, set
}

// create ephemeral derives <root>/_ephemeral/<run>/<name>, mkdirs it, and
// registers it in the run-scoped set.
func TestVolumeDefTool_CreateEphemeralDerivesPathAndRegisters(t *testing.T) {
	tool, base, root, cleanup := volumeDefFixture(t)
	defer cleanup()
	ctx, set := ephemeralCtx(base, "run-xyz")

	out, res := vdExec(t, tool, ctx, `{"op":"create","name":"work","mode":"rw","ephemeral":true}`)
	if res.IsError {
		t.Fatalf("create ephemeral: %s", res.Text)
	}
	want := filepath.Join(root, "_ephemeral", "run-xyz", "work")
	if out["path"] != want {
		t.Errorf("path = %v, want %v", out["path"], want)
	}
	if out["ephemeral"] != true {
		t.Errorf("ephemeral flag = %v, want true", out["ephemeral"])
	}
	if info, err := os.Stat(want); err != nil || !info.IsDir() {
		t.Errorf("ephemeral directory not created at %q: err=%v", want, err)
	}
	// Registered in the run-scoped set for resolution.
	ref, ok := set.Get("work")
	if !ok || ref.Root != want || ref.ReadOnly {
		t.Errorf("set.Get(work) = %+v ok=%v, want root=%q ro=false", ref, ok, want)
	}
}

// create ephemeral refuses when no RootRunID is on ctx (no active run).
func TestVolumeDefTool_CreateEphemeralRefusesWithoutRootRun(t *testing.T) {
	tool, base, _, cleanup := volumeDefFixture(t)
	defer cleanup()
	// RootRunID="" but a set IS attached — the missing run id is the refusal.
	ctx := tools.WithRunIdentity(base, tools.RunIdentityValue{AgentID: "a"})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.VolumeDef = tools.VolumeDefPolicyValue{Scopes: []string{"any"}} })
	ctx = tools.WithEphemeralVolumes(ctx, tools.NewEphemeralVolumeSet())
	if _, res := vdExec(t, tool, ctx, `{"op":"create","name":"work","ephemeral":true}`); !res.IsError || !strings.Contains(res.Text, "active run") {
		t.Errorf("ephemeral create without root run id must refuse; got %s", res.Text)
	}
}

// create ephemeral refuses a duplicate name within the SAME run tree, but a
// DIFFERENT run's identically-named ephemeral volume is fine (run-scoped).
func TestVolumeDefTool_CreateEphemeralRefusesDuplicateInRun(t *testing.T) {
	tool, base, _, cleanup := volumeDefFixture(t)
	defer cleanup()
	ctx1, _ := ephemeralCtx(base, "run-1")
	if _, res := vdExec(t, tool, ctx1, `{"op":"create","name":"work","ephemeral":true}`); res.IsError {
		t.Fatalf("first create: %s", res.Text)
	}
	if _, res := vdExec(t, tool, ctx1, `{"op":"create","name":"work","ephemeral":true}`); !res.IsError || !strings.Contains(res.Text, "already exists") {
		t.Errorf("duplicate ephemeral name in same run must refuse; got %s", res.Text)
	}
	// A different run can create the same name — fresh set, no collision.
	ctx2, _ := ephemeralCtx(base, "run-2")
	if _, res := vdExec(t, tool, ctx2, `{"op":"create","name":"work","ephemeral":true}`); res.IsError {
		t.Errorf("different run's ephemeral `work` must succeed; got %s", res.Text)
	}
}

// A duplicate found only in the record (the run's set lacks it) is refused,
// and the record is not trusted for where the volume is: a row's path is
// whatever the replica that wrote it had, and a path is derived on this
// replica. The set takes the volume as this replica places it, and not at
// all when its files are on another replica.
func TestVolumeDefTool_ARecordedDuplicateIsPlacedOnThisReplica(t *testing.T) {
	tool, base, root, cleanup := volumeDefFixture(t)
	defer cleanup()
	for _, name := range []string{"far", "near"} {
		if _, err := tool.Store.EphemeralVolumeCreate(context.Background(), store.EphemeralVolumeDefRow{
			RootRunID: "run-1", Name: name,
			Definition: json.RawMessage(`{"path":"/srv/other-replica/_ephemeral/run-1/` + name + `","mode":"ro"}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	nearRoot := filepath.Join(root, "_ephemeral", "run-1", "near")
	ctx, set := ephemeralCtx(base, "run-1")
	ctx = tools.WithEphemeralRecords(ctx, func(context.Context) ([]tools.EphemeralRecord, error) {
		return []tools.EphemeralRecord{
			{Name: "far", ReadOnly: true, Elsewhere: true},
			{Name: "near", ReadOnly: true, Root: nearRoot},
		}, nil
	})
	for _, name := range []string{"far", "near"} {
		if _, res := vdExec(t, tool, ctx, `{"op":"create","name":"`+name+`","ephemeral":true}`); !res.IsError || !strings.Contains(res.Text, "already exists") {
			t.Errorf("%s: a recorded duplicate: %q, want it refused", name, res.Text)
		}
	}
	if ref, ok := set.Get("far"); ok {
		t.Errorf("a volume whose files are on another replica was put in the set at %q", ref.Root)
	}
	if ref, ok := set.Get("near"); !ok || ref.Root != nearRoot || !ref.ReadOnly {
		t.Errorf("near = %+v (in set %v), want it at %s, read-only", ref, ok, nearRoot)
	}
}

// create ephemeral refuses a name colliding with a static volume (static is
// ground truth — an ephemeral volume must never shadow it).
func TestVolumeDefTool_CreateEphemeralRefusesStaticCollision(t *testing.T) {
	tool, base, _, cleanup := volumeDefFixture(t)
	defer cleanup()
	ctx, _ := ephemeralCtx(base, "run-1")
	if _, res := vdExec(t, tool, ctx, `{"op":"create","name":"static","ephemeral":true}`); !res.IsError || !strings.Contains(res.Text, "static volumes") {
		t.Errorf("ephemeral name colliding with a static volume must refuse; got %s", res.Text)
	}
}

// create ephemeral refuses a name colliding with a PERSISTENT DYNAMIC volume —
// else the ephemeral (resolved first by effectiveRoot) would silently shadow
// the durable one and writes meant for it would be purged at run end.
func TestVolumeDefTool_CreateEphemeralRefusesPersistentDynamicCollision(t *testing.T) {
	tool, base, _, cleanup := volumeDefFixture(t)
	defer cleanup()
	ctx, _ := ephemeralCtx(base, "run-1")
	// A persistent dynamic volume "durable" in the same (shared) tenant.
	if _, res := vdExec(t, tool, ctx, `{"op":"create","name":"durable","mode":"rw"}`); res.IsError {
		t.Fatalf("persistent create: %s", res.Text)
	}
	// An ephemeral volume of the same name must be refused (would shadow it).
	if _, res := vdExec(t, tool, ctx, `{"op":"create","name":"durable","ephemeral":true}`); !res.IsError || !strings.Contains(res.Text, "collides") {
		t.Errorf("ephemeral name colliding with a persistent dynamic volume must refuse; got %s", res.Text)
	}
}

// faultyVolumeStore fails the named volume calls with a non-not-found error,
// standing in for a store fault on a live ctx.
type faultyVolumeStore struct {
	store.Store
	failGetByName, failEphemeralCreate, failCreate bool
	// commitThenFail records the row, then reports a fault: an insert that
	// committed before its re-read failed.
	commitThenFail bool
}

var errVolumeStoreFault = errors.New("store fault")

// isStoreFaultRefusal reports whether res is what a caller can tell from a
// refusal by rule: transient, worth sending again, and without the store's text.
func isStoreFaultRefusal(res tools.Result) bool {
	return res.IsError && res.Error != nil && res.Error.Category == tools.CategoryTransient && res.Error.Retryable &&
		!strings.Contains(res.Text, errVolumeStoreFault.Error())
}

func (f *faultyVolumeStore) VolumeDefGetByName(ctx context.Context, tenantID, name string) (store.VolumeDefRow, error) {
	if f.failGetByName {
		return store.VolumeDefRow{}, errVolumeStoreFault
	}
	return f.Store.VolumeDefGetByName(ctx, tenantID, name)
}

func (f *faultyVolumeStore) EphemeralVolumeCreate(ctx context.Context, row store.EphemeralVolumeDefRow) (store.EphemeralVolumeDefRow, error) {
	if f.failEphemeralCreate {
		return store.EphemeralVolumeDefRow{}, errVolumeStoreFault
	}
	if f.commitThenFail {
		if _, err := f.Store.EphemeralVolumeCreate(ctx, row); err != nil {
			return store.EphemeralVolumeDefRow{}, err
		}
		return store.EphemeralVolumeDefRow{}, errVolumeStoreFault
	}
	return f.Store.EphemeralVolumeCreate(ctx, row)
}

func (f *faultyVolumeStore) VolumeDefCreate(ctx context.Context, row store.VolumeDefRow, left store.DefPromoter) (store.VolumeDefRow, error) {
	if f.failCreate {
		return store.VolumeDefRow{}, errVolumeStoreFault
	}
	if f.commitThenFail {
		if _, err := f.Store.VolumeDefCreate(ctx, row, left); err != nil {
			return store.VolumeDefRow{}, err
		}
		return store.VolumeDefRow{}, errVolumeStoreFault
	}
	return f.Store.VolumeDefCreate(ctx, row, left)
}

// A cancelled run (a background child cancelled as its root ends) can still
// dispatch a create. It must refuse before making a directory: the row insert
// would fail on the ctx, and an ephemeral directory with no row — possibly
// re-made after the root's purge — is never swept.
func TestVolumeDefTool_CreateOnCancelledCtxMakesNoDirectory(t *testing.T) {
	for _, tc := range []struct {
		name, body, dir string
	}{
		{"ephemeral", `{"op":"create","name":"work","ephemeral":true}`, filepath.Join("_ephemeral", "run-1")},
		{"persistent", `{"op":"create","name":"work"}`, filepath.Join("_shared", "work")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool, base, root, cleanup := volumeDefFixture(t)
			defer cleanup()
			ctx, set := ephemeralCtx(base, "run-1")
			ctx, cancel := context.WithCancel(ctx)
			cancel()
			if _, res := vdExec(t, tool, ctx, tc.body); !res.IsError {
				t.Fatalf("create on a cancelled ctx succeeded: %s", res.Text)
			}
			if _, err := os.Stat(filepath.Join(root, tc.dir)); !os.IsNotExist(err) {
				t.Errorf("create on a cancelled ctx left %s on disk (err=%v)", tc.dir, err)
			}
			if set.Has("work") {
				t.Error("create on a cancelled ctx registered the volume")
			}
		})
	}
}

// A collision lookup that fails for any reason but not-found is no evidence
// there is no collision: the create refuses, and makes no directory.
func TestVolumeDefTool_CreateEphemeralRefusesOnCollisionLookupFault(t *testing.T) {
	tool, base, root, cleanup := volumeDefFixture(t)
	defer cleanup()
	tool.Store = &faultyVolumeStore{Store: tool.Store, failGetByName: true}
	ctx, set := ephemeralCtx(base, "run-1")
	if _, res := vdExec(t, tool, ctx, `{"op":"create","name":"work","ephemeral":true}`); !isStoreFaultRefusal(res) {
		t.Fatalf("create with a failing collision lookup must refuse as a retryable fault; got %s (%+v)", res.Text, res.Error)
	}
	if _, err := os.Stat(filepath.Join(root, "_ephemeral")); !os.IsNotExist(err) {
		t.Errorf("refused create left an _ephemeral directory (err=%v)", err)
	}
	if set.Has("work") {
		t.Error("refused create registered the volume")
	}
}

// A row insert that fails after the directory was made removes what this
// create made — and only that: another volume of the same run keeps its
// directory and the run dir that holds it.
func TestVolumeDefTool_CreateEphemeralInsertFaultRemovesItsDirectory(t *testing.T) {
	tool, base, root, cleanup := volumeDefFixture(t)
	defer cleanup()
	faulty := &faultyVolumeStore{Store: tool.Store, failEphemeralCreate: true}
	tool.Store = faulty
	runDir := filepath.Join(root, "_ephemeral", "run-1")

	ctx, set := ephemeralCtx(base, "run-1")
	if _, res := vdExec(t, tool, ctx, `{"op":"create","name":"work","ephemeral":true}`); !res.IsError {
		t.Fatalf("create with a failing insert succeeded: %s", res.Text)
	}
	if _, err := os.Stat(runDir); !os.IsNotExist(err) {
		t.Errorf("failed insert left the run dir it made (err=%v)", err)
	}
	if set.Has("work") {
		t.Error("failed insert registered the volume")
	}

	faulty.failEphemeralCreate = false
	if _, res := vdExec(t, tool, ctx, `{"op":"create","name":"kept","ephemeral":true}`); res.IsError {
		t.Fatalf("create kept: %s", res.Text)
	}
	faulty.failEphemeralCreate = true
	if _, res := vdExec(t, tool, ctx, `{"op":"create","name":"work","ephemeral":true}`); !res.IsError {
		t.Fatalf("create with a failing insert succeeded: %s", res.Text)
	}
	if _, err := os.Stat(filepath.Join(runDir, "work")); !os.IsNotExist(err) {
		t.Errorf("failed insert left the leaf it made (err=%v)", err)
	}
	if info, err := os.Stat(filepath.Join(runDir, "kept")); err != nil || !info.IsDir() {
		t.Errorf("failed insert removed another volume's directory (err=%v)", err)
	}
}

// A persistent row insert that fails on a live ctx removes the directory this
// create made, so no directory is left that no row names.
func TestVolumeDefTool_CreatePersistentInsertFaultRemovesItsDirectory(t *testing.T) {
	tool, base, root, cleanup := volumeDefFixture(t)
	defer cleanup()
	tool.Store = &faultyVolumeStore{Store: tool.Store, failCreate: true}
	ctx, _ := ephemeralCtx(base, "run-1")
	_, res := vdExec(t, tool, ctx, `{"op":"create","name":"work"}`)
	if !isStoreFaultRefusal(res) {
		t.Fatalf("create with a failing insert must refuse as a retryable fault; got %s (%+v)", res.Text, res.Error)
	}
	if !strings.Contains(res.Text, "was not created") {
		t.Errorf("nothing was created and the answer does not say so: %s", res.Text)
	}
	if _, err := os.Stat(filepath.Join(root, "_shared", "work")); !os.IsNotExist(err) {
		t.Errorf("failed insert left the directory it made (err=%v)", err)
	}
}

// A create that reused a directory already on disk did not make it, so a
// failed insert leaves it — even an empty one, which os.Remove would take.
func TestVolumeDefTool_CreatePersistentInsertFaultKeepsAPreexistingDirectory(t *testing.T) {
	tool, base, root, cleanup := volumeDefFixture(t)
	defer cleanup()
	tool.Store = &faultyVolumeStore{Store: tool.Store, failCreate: true}
	dir := filepath.Join(root, "_shared", "work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, _ := ephemeralCtx(base, "run-1")
	if _, res := vdExec(t, tool, ctx, `{"op":"create","name":"work"}`); !res.IsError {
		t.Fatalf("create with a failing insert succeeded: %s", res.Text)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Errorf("failed insert removed a directory it did not make (err=%v)", err)
	}
}

// An insert that committed before it reported a fault left a row naming the
// directory, so the create keeps it: removing it would leave a row whose
// directory is gone.
func TestVolumeDefTool_CreatePersistentFaultAfterCommitKeepsTheDirectory(t *testing.T) {
	tool, base, root, cleanup := volumeDefFixture(t)
	defer cleanup()
	tool.Store = &faultyVolumeStore{Store: tool.Store, commitThenFail: true}
	ctx, _ := ephemeralCtx(base, "run-1")
	_, res := vdExec(t, tool, ctx, `{"op":"create","name":"work"}`)
	if !isStoreFaultRefusal(res) {
		t.Fatalf("create whose insert reported a fault must refuse as a retryable fault; got %s (%+v)", res.Text, res.Error)
	}
	if strings.Contains(res.Text, "was not created") {
		t.Errorf("the row is there and the answer denies it: %s", res.Text)
	}
	if info, err := os.Stat(filepath.Join(root, "_shared", "work")); err != nil || !info.IsDir() {
		t.Errorf("removed a directory a committed row names (err=%v)", err)
	}
}

// The ephemeral upsert re-reads its row outside a transaction, so it can
// report a fault for a row that is stored. The create must not deny the
// volume, and must keep the directory that row names.
func TestVolumeDefTool_CreateEphemeralFaultAfterCommitKeepsTheDirectory(t *testing.T) {
	tool, base, root, cleanup := volumeDefFixture(t)
	defer cleanup()
	tool.Store = &faultyVolumeStore{Store: tool.Store, commitThenFail: true}
	ctx, _ := ephemeralCtx(base, "run-1")
	_, res := vdExec(t, tool, ctx, `{"op":"create","name":"work","ephemeral":true}`)
	if !isStoreFaultRefusal(res) {
		t.Fatalf("create whose insert reported a fault must refuse as a retryable fault; got %s (%+v)", res.Text, res.Error)
	}
	if strings.Contains(res.Text, "was not created") || !strings.Contains(res.Text, "is not known") {
		t.Errorf("the row is there and the answer denies it: %s", res.Text)
	}
	dir := filepath.Join(root, "_ephemeral", "run-1", "work")
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Errorf("removed a directory a committed row names (err=%v)", err)
	}
	_, res = vdExec(t, tool, ctx, `{"op":"create","name":"work","ephemeral":true}`)
	if !res.IsError || !strings.Contains(res.Text, "already exists") {
		t.Fatalf("retry over a stored row = %s", res.Text)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Errorf("the retry answers that the volume exists and its directory is gone (err=%v)", err)
	}
}

// the reserved _ephemeral tenant id is refused at the op boundary (same as
// _shared), so a persistent volume can never collide with the run-scoped
// _ephemeral subtree.
func TestVolumeDefTool_ReservedEphemeralTenantRefused(t *testing.T) {
	tool, base, _, cleanup := volumeDefFixture(t)
	defer cleanup()
	ctx := tools.UpdateRunPolicy(tools.WithRunIdentity(base, tools.RunIdentityValue{TenantID: "_ephemeral"}), func(rp *tools.RunPolicy) { rp.VolumeDef = tools.VolumeDefPolicyValue{Scopes: []string{"any"}} })
	if _, res := vdExec(t, tool, ctx, `{"op":"create","name":"x"}`); !res.IsError || !strings.Contains(res.Text, "reserved") {
		t.Errorf("_ephemeral tenant must be refused; got %s", res.Text)
	}
}

// ---- PurgeEphemeralRunTree fence (RFC AH Phase 2b) ----

// the shared purge fence removes a real per-run ephemeral subtree.
func TestPurgeEphemeralRunTree_RemovesSubtree(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(root, "_ephemeral", "run-1")
	if err := os.MkdirAll(filepath.Join(runDir, "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "work", "f.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	removed, err := PurgeEphemeralRunTree(root, "run-1", "test")
	if err != nil || !removed {
		t.Fatalf("purge: removed=%v err=%v", removed, err)
	}
	if _, err := os.Stat(runDir); !os.IsNotExist(err) {
		t.Errorf("run dir survived purge: %v", err)
	}
	// Idempotent: a second purge of the (now-gone) subtree is a no-op success.
	if removed, err := PurgeEphemeralRunTree(root, "run-1", "test"); err != nil || removed {
		t.Errorf("second purge: removed=%v err=%v, want (false, nil)", removed, err)
	}
}

// the fence refuses to follow a symlinked run dir that escapes the dynamic
// root — a swapped symlink can't redirect the RemoveAll outside the volume.
func TestPurgeEphemeralRunTree_RefusesSymlinkEscape(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// A precious dir OUTSIDE the dynamic root.
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	precious := filepath.Join(outside, "precious.txt")
	if err := os.WriteFile(precious, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	// <root>/_ephemeral/run-evil -> outside  (a symlink that escapes).
	if err := os.MkdirAll(filepath.Join(root, "_ephemeral"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "_ephemeral", "run-evil")); err != nil {
		t.Fatal(err)
	}

	removed, err := PurgeEphemeralRunTree(root, "run-evil", "test")
	if removed || err == nil {
		t.Fatalf("FENCE BREACH: symlink escape was followed (removed=%v err=%v)", removed, err)
	}
	if _, statErr := os.Stat(precious); statErr != nil {
		t.Errorf("FENCE BREACH: purge followed the symlink and deleted %q: %v", precious, statErr)
	}
}

// the fence refuses an empty run id (which would otherwise resolve to the
// _ephemeral parent dir itself — a far wider delete).
func TestPurgeEphemeralRunTree_RefusesEmptyRunID(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := PurgeEphemeralRunTree(root, "", "test"); removed || err == nil {
		t.Errorf("empty run id must be refused; removed=%v err=%v", removed, err)
	}
}

// ---- effectiveRoot ephemeral tier (RFC AH Phase 2b) ----

// a NAMED ephemeral volume resolves to its root via effectiveRoot; rw allows
// a write, ro refuses; a name not in the set falls through (and with no
// VolumePolicy → DENY, RFC AH Phase 3 sandbox-by-default; the legacy
// fallback root is gone).
func TestEffectiveRoot_EphemeralTier(t *testing.T) {
	set := tools.NewEphemeralVolumeSet()
	set.Add("work", tools.EphemeralVolumeRef{Root: "/pool/_ephemeral/run-1/work", ReadOnly: false})
	set.Add("ref", tools.EphemeralVolumeRef{Root: "/pool/_ephemeral/run-1/ref", ReadOnly: true})
	ctx := tools.WithEphemeralVolumes(ephemeralWritable(context.Background()), set)

	// rw ephemeral resolves for both read + write.
	if got, _, err := effectiveRoot(ctx, "work", false); err != nil || got != "/pool/_ephemeral/run-1/work" {
		t.Errorf("read work = %q err=%v", got, err)
	}
	if got, _, err := effectiveRoot(ctx, "work", true); err != nil || got != "/pool/_ephemeral/run-1/work" {
		t.Errorf("write work = %q err=%v", got, err)
	}
	// ro ephemeral allows read, refuses write.
	if got, _, err := effectiveRoot(ctx, "ref", false); err != nil || got != "/pool/_ephemeral/run-1/ref" {
		t.Errorf("read ref = %q err=%v", got, err)
	}
	if _, _, err := effectiveRoot(ctx, "ref", true); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Errorf("write ref must refuse ro; err=%v", err)
	}
	// A name not in the set + no VolumePolicy → DENY (no fallback root).
	if _, _, err := effectiveRoot(ctx, "other", false); err == nil || !strings.Contains(err.Error(), "no filesystem volume available") {
		t.Errorf("unknown name + no policy must deny; err=%v", err)
	}
}

// containment is still enforced for an ephemeral volume: effectiveRoot only
// picks the root; resolveInsideRoot rejects a `..` escape under it.
func TestEffectiveRoot_EphemeralStillContains(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realRoot := filepath.Join(parent, "vol")
	if err := os.MkdirAll(realRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realRoot, "ok.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A real file OUTSIDE the volume root (a sibling under the parent), so the
	// `..` escape targets an EXISTING file — the rejection is the containment
	// check, not an ENOENT.
	if err := os.WriteFile(filepath.Join(parent, "secret.txt"), []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	set := tools.NewEphemeralVolumeSet()
	set.Add("work", tools.EphemeralVolumeRef{Root: realRoot})
	ctx := tools.WithEphemeralVolumes(authz.WithMode(context.Background(), authz.ModeCompat), set)

	root, _, err := effectiveRoot(ctx, "work", false)
	if err != nil {
		t.Fatalf("effectiveRoot: %v", err)
	}
	// In-root path resolves.
	if _, err := resolveInsideRoot(root, "ok.txt"); err != nil {
		t.Errorf("in-root resolve failed: %v", err)
	}
	// `..` escape to an EXISTING sibling is rejected — the ephemeral tier
	// never bypasses containment (resolveInsideRoot still applies).
	if _, err := resolveInsideRoot(root, "../secret.txt"); err == nil {
		t.Errorf("escape under ephemeral volume was NOT rejected")
	}
}

// RFC FF D9: "inbox" is the name of the runtime's run inbox. An agent's own
// volume by it would be resolved as the inbox, ephemeral or persistent.
func TestVolumeDefTool_CreateRefusesTheReservedInboxName(t *testing.T) {
	tool, base, root, cleanup := volumeDefFixture(t)
	defer cleanup()
	ctx, set := ephemeralCtx(base, "run-xyz")
	for _, body := range []string{
		`{"op":"create","name":"inbox"}`,
		`{"op":"create","name":"inbox","ephemeral":true}`,
	} {
		_, res := vdExec(t, tool, ctx, body)
		if !res.IsError || !strings.Contains(res.Text, "reserved") {
			t.Errorf("%s: %q", body, res.Text)
		}
	}
	if set.Has("inbox") {
		t.Error("the refused create still registered the volume")
	}
	if _, err := os.Stat(filepath.Join(root, "_ephemeral", "run-xyz", "inbox")); !os.IsNotExist(err) {
		t.Errorf("the refused create made a directory: %v", err)
	}
}

// get of a volume whose row cannot be read is not "not found": the model would
// take the volume for gone, and create it again or tell its user so.
func TestVolumeDefTool_GetOfAnUnreadableVolumeIsATransientRefusal(t *testing.T) {
	tool, ctx, _, cleanup := volumeDefFixture(t)
	defer cleanup()
	tool.Store = failingVolumeReads{tool.Store}
	_, res := vdExec(t, tool, ctx, `{"op":"get","name":"work"}`)
	if !res.IsError || res.Error == nil || !res.Error.Retryable || strings.Contains(res.Text, "not found") {
		t.Fatalf("get = %+v (%+v), want a retryable refusal", res, res.Error)
	}
	if !strings.Contains(res.Text, "volume_unavailable") || strings.Contains(res.Text, "connection reset") {
		t.Errorf("text %q, want volume_unavailable without the store's error", res.Text)
	}
}

// brokenVolumeStore answers the volume calls named in on ("get", "list",
// "leftover", "create", "delete", "ephemeral", "dirent") with err.
type brokenVolumeStore struct {
	store.Store
	err error
	on  string
}

func (s brokenVolumeStore) broken(call string) bool {
	return strings.Contains("|"+s.on+"|", "|"+call+"|")
}

func (s brokenVolumeStore) VolumeDefGetByName(ctx context.Context, tenantID, name string) (store.VolumeDefRow, error) {
	if s.broken("get") {
		return store.VolumeDefRow{}, s.err
	}
	return s.Store.VolumeDefGetByName(ctx, tenantID, name)
}

func (s brokenVolumeStore) VolumeDefList(ctx context.Context, tenantID string) ([]store.VolumeDefRow, error) {
	if s.broken("list") {
		return nil, s.err
	}
	return s.Store.VolumeDefList(ctx, tenantID)
}

func (s brokenVolumeStore) VolumeDefLeftoverCreator(ctx context.Context, tenantID, name string) (store.DefPromoter, error) {
	if s.broken("leftover") {
		return store.DefPromoter{}, s.err
	}
	return s.Store.VolumeDefLeftoverCreator(ctx, tenantID, name)
}

func (s brokenVolumeStore) VolumeDefCreate(ctx context.Context, row store.VolumeDefRow, left store.DefPromoter) (store.VolumeDefRow, error) {
	if s.broken("create") {
		return store.VolumeDefRow{}, s.err
	}
	return s.Store.VolumeDefCreate(ctx, row, left)
}

func (s brokenVolumeStore) VolumeDefDelete(ctx context.Context, row store.VolumeDefRow, filesLeft bool) (bool, error) {
	if s.broken("delete") {
		return false, s.err
	}
	return s.Store.VolumeDefDelete(ctx, row, filesLeft)
}

func (s brokenVolumeStore) EphemeralVolumeCreate(ctx context.Context, row store.EphemeralVolumeDefRow) (store.EphemeralVolumeDefRow, error) {
	if s.broken("ephemeral") {
		return store.EphemeralVolumeDefRow{}, s.err
	}
	return s.Store.EphemeralVolumeCreate(ctx, row)
}

func (s brokenVolumeStore) DirentCreate(ctx context.Context, row store.DirentRow) (store.DirentRow, error) {
	if s.broken("dirent") {
		return store.DirentRow{}, s.err
	}
	return s.Store.DirentCreate(ctx, row)
}

// A store fault under any op is a refusal worth another try, and its text does
// not carry the store's error: a database's can name the server and its user.
func TestVolumeDefTool_StoreFaultsAreRetryableAndKeepTheirCause(t *testing.T) {
	for _, tc := range []struct{ on, body string }{
		{"get", `{"op":"get","name":"work"}`},
		{"get", `{"op":"create","name":"fresh"}`},
		{"get", `{"op":"create","name":"fresh","ephemeral":true}`},
		{"get", `{"op":"delete","name":"work"}`},
		{"get", `{"op":"purge","name":"work"}`},
		{"list", `{"op":"list"}`},
		{"leftover", `{"op":"create","name":"fresh"}`},
		{"create", `{"op":"create","name":"fresh"}`},
		{"ephemeral", `{"op":"create","name":"fresh","ephemeral":true}`},
		{"delete", `{"op":"delete","name":"work"}`},
		{"delete", `{"op":"purge","name":"work"}`},
	} {
		t.Run(tc.on+" "+tc.body, func(t *testing.T) {
			tool, base, _, cleanup := volumeDefFixture(t)
			defer cleanup()
			ctx, _ := ephemeralCtx(base, "run-1")
			if _, res := vdExec(t, tool, ctx, `{"op":"create","name":"work"}`); res.IsError {
				t.Fatal(res.Text)
			}
			tool.Store = brokenVolumeStore{Store: tool.Store, err: errors.New("connection reset"), on: tc.on}
			_, res := vdExec(t, tool, ctx, tc.body)
			if !res.IsError || strings.Contains(res.Text, "connection reset") || strings.Contains(res.Text, "not found") {
				t.Errorf("text %q, want a refusal without the store's error", res.Text)
			}
			if res.Error == nil || res.Error.Category != tools.CategoryTransient || !res.Error.Retryable || strings.Contains(res.Error.Description, "run was") {
				t.Errorf("refusal %+v, want a transient one about this call", res.Error)
			}
		})
	}
}

// The mount is a warning beside a volume that was created; it does not carry the
// store's error either.
func TestVolumeDefTool_MountWarningKeepsTheStoresError(t *testing.T) {
	tool, ctx, _, cleanup := volumeDefFixture(t)
	defer cleanup()
	tool.Store = brokenVolumeStore{Store: tool.Store, err: errors.New("connection reset"), on: "dirent"}
	out, res := vdExec(t, tool, ctx, `{"op":"create","name":"work"}`)
	warning, _ := out["mount_warning"].(string)
	if res.IsError || warning == "" || strings.Contains(warning, "connection reset") {
		t.Errorf("answer %s, want the volume with a mount_warning without the store's error", res.Text)
	}
}

// A damaged row is refused for good under every op, in words about the volume:
// no run was asked for here.
func TestVolumeDefTool_ADamagedRowIsAPermanentRefusal(t *testing.T) {
	tool, ctx, _, cleanup := volumeDefFixture(t)
	defer cleanup()
	tool.Store = brokenVolumeStore{Store: tool.Store, err: fmt.Errorf("%w: creator martian", store.ErrVolumeCorrupt), on: "get|list"}
	for _, body := range []string{
		`{"op":"get","name":"work"}`, `{"op":"create","name":"work"}`, `{"op":"delete","name":"work"}`,
		`{"op":"purge","name":"work"}`, `{"op":"list"}`,
	} {
		_, res := vdExec(t, tool, ctx, body)
		if !res.IsError || !strings.Contains(res.Text, "volume_corrupt") || strings.Contains(res.Text, "martian") {
			t.Errorf("%s: text %q, want volume_corrupt without the stored value", body, res.Text)
		}
		if res.Error == nil || res.Error.Category != tools.CategoryBusiness || res.Error.Retryable ||
			res.Error.Description == "" || strings.Contains(res.Error.Description, "run was") {
			t.Errorf("%s: refusal %+v, want a permanent one about the volume", body, res.Error)
		}
	}
}

// The guide's repair of a damaged definition: a create of the same name writes
// it again, keeping the files, and a delete removes it.
func TestVolumeDefTool_ADamagedDefinitionIsRepairedByCreateAndRemovedByDelete(t *testing.T) {
	for _, op := range []string{"create", "delete"} {
		tool, ctx, root, cleanup := volumeDefFixture(t)
		defer cleanup()
		if _, res := vdExec(t, tool, ctx, `{"op":"create","name":"work"}`); res.IsError {
			t.Fatal(res.Text)
		}
		file := filepath.Join(root, "_shared", "work", "notes.txt")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		row, err := tool.Store.VolumeDefGetByName(ctx, "", "work")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tool.Store.VolumeDefUpdate(ctx, row, json.RawMessage(`{}`)); err != nil {
			t.Fatal(err)
		}
		if _, res := vdExec(t, tool, ctx, `{"op":"`+op+`","name":"work"}`); res.IsError {
			t.Fatalf("%s: %s", op, res.Text)
		}
		_, found, err := lookup.VolumeDef(ctx, tool.Cfg, tool.Store, "", "work")
		if err != nil || found != (op == "create") {
			t.Errorf("after %s: found=%v err=%v", op, found, err)
		}
		if _, err := os.Stat(file); err != nil {
			t.Errorf("after %s the file is gone: %v", op, err)
		}
	}
}
