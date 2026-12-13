package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HX §3.3 — outbound webhooks at tenant and user level
// (store.OutboundWebhookDefStore).

// RunOutboundWebhookDefs asserts the outbound_webhook_defs contract against a
// backend, each case on a fresh store from factory. Its own runner beside
// Run, as RunEgressRouteDefs is, so Run stays in its length budget.
func RunOutboundWebhookDefs(t *testing.T, factory Factory) {
	t.Helper()
	for name, fn := range map[string]func(*testing.T, store.Store){
		"CreateNumbersVersionsPerKey":          testOutboundWebhookDefCreateNumbersVersions,
		"CreateRefusesAnInvalidScope":          testOutboundWebhookDefCreateRefusesInvalidScope,
		"UserAndTenantLevelsAreSeparateKeys":   testOutboundWebhookDefLevelsAreSeparateKeys,
		"ActivePointerFollowsPromoteAndRetire": testOutboundWebhookDefActivePointer,
		"TenantsDoNotSeeEachOther":             testOutboundWebhookDefTenantsDoNotSeeEachOther,
		"ResolvePrefersUserThenTenant":         testOutboundWebhookDefResolve,
		"DeleteRemovesOneVersionAndItsPointer": testOutboundWebhookDefDelete,
		"DefinitionKeepsItsBytes":              testOutboundWebhookDefDefinitionKeepsBytes,
		"SnapshotRestoreIsIdempotent":          testOutboundWebhookDefSnapshotRestore,
	} {
		t.Run(name, func(t *testing.T) {
			s, cleanup := factory(t)
			defer cleanup()
			fn(t, s)
		})
	}
}

func tenantHook(tenant, name string) store.OutboundWebhookKey {
	return store.OutboundWebhookKey{TenantID: tenant, Scope: store.OutboundWebhookScopeTenant, Name: name}
}

func userHook(tenant, user, name string) store.OutboundWebhookKey {
	return store.OutboundWebhookKey{TenantID: tenant, Scope: store.OutboundWebhookScopeUser, ScopeID: user, Name: name}
}

func mkOutboundDef(k store.OutboundWebhookKey, id string) store.OutboundWebhookDefRow {
	return store.OutboundWebhookDefRow{DefID: id, TenantID: k.TenantID, Scope: k.Scope, ScopeID: k.ScopeID, Name: k.Name,
		Definition: json.RawMessage(`{"url":"https://example.com/` + id + `"}`), ContentSHA256: "sha-" + id, CreatedBy: "ops"}
}

func mustCreateOutbound(t *testing.T, s store.Store, row store.OutboundWebhookDefRow) store.OutboundWebhookDefRow {
	t.Helper()
	got, err := s.OutboundWebhookDefCreate(context.Background(), row)
	if err != nil {
		t.Fatalf("create %s: %v", row.DefID, err)
	}
	return got
}

func mustPromoteOutbound(t *testing.T, s store.Store, k store.OutboundWebhookKey, id string) {
	t.Helper()
	if err := s.OutboundWebhookDefSetActive(context.Background(), k, id, "ops"); err != nil {
		t.Fatalf("promote %s: %v", id, err)
	}
}

func testOutboundWebhookDefCreateNumbersVersions(t *testing.T, s store.Store) {
	ctx := context.Background()
	k := tenantHook("t1", "crm")
	v1 := mustCreateOutbound(t, s, mkOutboundDef(k, "owd_1"))
	v2row := mkOutboundDef(k, "owd_2")
	v2row.ParentDefID = v1.DefID
	v2 := mustCreateOutbound(t, s, v2row)
	other := mustCreateOutbound(t, s, mkOutboundDef(tenantHook("t1", "slack"), "owd_3"))
	if v1.Version != 1 || v2.Version != 2 || other.Version != 1 {
		t.Fatalf("versions %d %d %d, want 1 2 1", v1.Version, v2.Version, other.Version)
	}
	got, err := s.OutboundWebhookDefGet(ctx, "t1", "owd_2")
	if err != nil {
		t.Fatal(err)
	}
	if got.Key() != k || got.ParentDefID != "owd_1" || got.ContentSHA256 != "sha-owd_2" || got.CreatedBy != "ops" ||
		got.CreatedAt.IsZero() || got.Retired || got.Version != 2 {
		t.Errorf("read back %+v", got)
	}
	list, err := s.OutboundWebhookDefListByName(ctx, k)
	if err != nil || len(list) != 2 || list[0].Version != 2 || list[1].Version != 1 {
		t.Fatalf("list by name: %+v, %v", list, err)
	}
	if _, err := s.OutboundWebhookDefCreate(ctx, mkOutboundDef(k, "owd_1")); err == nil {
		t.Error("a def_id already used was stored again")
	}
}

func testOutboundWebhookDefCreateRefusesInvalidScope(t *testing.T, s store.Store) {
	ctx := context.Background()
	for name, k := range map[string]store.OutboundWebhookKey{
		"tenant level with a scope_id": {TenantID: "t1", Scope: store.OutboundWebhookScopeTenant, ScopeID: "u1", Name: "crm"},
		"user level without a user":    {TenantID: "t1", Scope: store.OutboundWebhookScopeUser, Name: "crm"},
		"an unknown scope":             {TenantID: "t1", Scope: "agent", ScopeID: "a1", Name: "crm"},
		"an empty scope":               {TenantID: "t1", Name: "crm"},
		"no name":                      {TenantID: "t1", Scope: store.OutboundWebhookScopeTenant},
	} {
		if _, err := s.OutboundWebhookDefCreate(ctx, mkOutboundDef(k, "owd_bad")); err == nil {
			t.Errorf("%s: stored", name)
		}
	}
	if rows, _ := s.SnapshotReadOutboundWebhookDefs(ctx); len(rows) != 0 {
		t.Errorf("a refused create left %d rows", len(rows))
	}
}

// The same name at tenant level and at two users' levels is three lineages,
// each numbered from 1 with its own pointer.
func testOutboundWebhookDefLevelsAreSeparateKeys(t *testing.T, s store.Store) {
	ctx := context.Background()
	tk, ak, bk := tenantHook("t1", "crm"), userHook("t1", "alice", "crm"), userHook("t1", "bob", "crm")
	mustCreateOutbound(t, s, mkOutboundDef(tk, "owd_t1"))
	mustCreateOutbound(t, s, mkOutboundDef(tk, "owd_t2"))
	if got := mustCreateOutbound(t, s, mkOutboundDef(ak, "owd_a1")); got.Version != 1 {
		t.Errorf("alice's first version is %d", got.Version)
	}
	if got := mustCreateOutbound(t, s, mkOutboundDef(bk, "owd_b1")); got.Version != 1 {
		t.Errorf("bob's first version is %d", got.Version)
	}
	mustPromoteOutbound(t, s, tk, "owd_t2")
	mustPromoteOutbound(t, s, ak, "owd_a1")
	if err := s.OutboundWebhookDefSetActive(ctx, bk, "owd_a1", "ops"); err == nil {
		t.Error("alice's version was promoted at bob's level")
	}
	if err := s.OutboundWebhookDefSetActive(ctx, tk, "owd_a1", "ops"); err == nil {
		t.Error("a user-level version was promoted at tenant level")
	}
	if err := s.OutboundWebhookDefSetActive(ctx, tenantHook("t1", "slack"), "owd_t1", "ops"); err == nil {
		t.Error("a version was promoted under another name")
	}
	for k, want := range map[store.OutboundWebhookKey]string{tk: "owd_t2", ak: "owd_a1"} {
		if got, err := s.OutboundWebhookDefGetActive(ctx, k); err != nil || got.DefID != want {
			t.Errorf("active at %+v: %+v, %v; want %s", k, got, err, want)
		}
	}
	var nf *store.ErrNotFound
	if _, err := s.OutboundWebhookDefGetActive(ctx, bk); !errors.As(err, &nf) {
		t.Errorf("bob has no pointer: %v, want not found", err)
	}
	if rows, err := s.OutboundWebhookDefListByName(ctx, tk); err != nil || len(rows) != 2 {
		t.Errorf("tenant level lists %d versions, %v", len(rows), err)
	}
	if rows, err := s.OutboundWebhookDefListByName(ctx, ak); err != nil || len(rows) != 1 || rows[0].DefID != "owd_a1" {
		t.Errorf("alice lists %+v, %v", rows, err)
	}
	names, err := s.OutboundWebhookDefListNames(ctx, "t1", store.OutboundWebhookScopeUser, "alice")
	if err != nil || len(names) != 1 || names[0].VersionCount != 1 || names[0].ActiveDefID != "owd_a1" {
		t.Errorf("alice's names %+v, %v", names, err)
	}
	names, err = s.OutboundWebhookDefListNames(ctx, "t1", store.OutboundWebhookScopeTenant, "")
	if err != nil || len(names) != 1 || names[0].VersionCount != 2 || names[0].LatestVersion != 2 || names[0].ActiveDefID != "owd_t2" {
		t.Errorf("tenant names %+v, %v", names, err)
	}
	if active, err := s.OutboundWebhookDefListActive(ctx, "t1", store.OutboundWebhookScopeUser, "bob"); err != nil || len(active) != 0 {
		t.Errorf("bob's active list %+v, %v", active, err)
	}
	if active, err := s.OutboundWebhookDefListActive(ctx, "t1", store.OutboundWebhookScopeTenant, ""); err != nil || len(active) != 1 || active[0].DefID != "owd_t2" {
		t.Errorf("tenant active list %+v, %v", active, err)
	}
	if _, err := s.OutboundWebhookDefListNames(ctx, "t1", store.OutboundWebhookScopeUser, ""); err == nil {
		t.Error("a user-level listing with no user was answered")
	}
}

func testOutboundWebhookDefActivePointer(t *testing.T, s store.Store) {
	ctx := context.Background()
	k := tenantHook("t1", "crm")
	mustCreateOutbound(t, s, mkOutboundDef(k, "owd_1"))
	mustCreateOutbound(t, s, mkOutboundDef(k, "owd_2"))
	var nf *store.ErrNotFound
	if _, err := s.OutboundWebhookDefGetActive(ctx, k); !errors.As(err, &nf) {
		t.Fatalf("no pointer yet: %v, want not found", err)
	}
	mustPromoteOutbound(t, s, k, "owd_1")
	mustPromoteOutbound(t, s, k, "owd_2")
	if got, err := s.OutboundWebhookDefGetActive(ctx, k); err != nil || got.DefID != "owd_2" {
		t.Fatalf("active %+v, %v", got, err)
	}
	// Retiring a version that is not active keeps the pointer, and the
	// retired version cannot be promoted.
	if err := s.OutboundWebhookDefSetRetired(ctx, "t1", "owd_1", true); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.OutboundWebhookDefGetActive(ctx, k); got.DefID != "owd_2" {
		t.Fatalf("retiring another version moved the pointer to %q", got.DefID)
	}
	if err := s.OutboundWebhookDefSetActive(ctx, k, "owd_1", "ops"); err == nil {
		t.Error("a retired version was promoted")
	}
	// Retiring the active version clears the pointer.
	if err := s.OutboundWebhookDefSetRetired(ctx, "t1", "owd_2", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OutboundWebhookDefGetActive(ctx, k); !errors.As(err, &nf) {
		t.Fatalf("after retiring the active version: %v, want not found", err)
	}
	names, _ := s.OutboundWebhookDefListNames(ctx, "t1", store.OutboundWebhookScopeTenant, "")
	if len(names) != 1 || names[0].LiveVersionCount != 0 || names[0].ActiveDefID != "" {
		t.Fatalf("names after retire %+v", names)
	}
	if err := s.OutboundWebhookDefSetRetired(ctx, "t1", "owd_2", false); err != nil {
		t.Fatal(err)
	}
	mustPromoteOutbound(t, s, k, "owd_2")
	if err := s.OutboundWebhookDefSetRetired(ctx, "t1", "owd_missing", true); !errors.As(err, &nf) {
		t.Errorf("retire a missing version: %v, want not found", err)
	}
}

// No read returns another tenant's row, by def_id or by key, and no write
// reaches it.
func testOutboundWebhookDefTenantsDoNotSeeEachOther(t *testing.T, s store.Store) {
	ctx := context.Background()
	ka := tenantHook("tA", "crm")
	mustCreateOutbound(t, s, mkOutboundDef(ka, "owd_a"))
	mustPromoteOutbound(t, s, ka, "owd_a")
	kb := tenantHook("tB", "crm")
	var nf *store.ErrNotFound
	if _, err := s.OutboundWebhookDefGet(ctx, "tB", "owd_a"); !errors.As(err, &nf) {
		t.Errorf("get by def_id across tenants: %v", err)
	}
	if _, err := s.OutboundWebhookDefGetActive(ctx, kb); !errors.As(err, &nf) {
		t.Errorf("get active across tenants: %v", err)
	}
	if _, err := s.OutboundWebhookDefResolve(ctx, "tB", "", "crm"); !errors.As(err, &nf) {
		t.Errorf("resolve across tenants: %v", err)
	}
	if rows, _ := s.OutboundWebhookDefListByName(ctx, kb); len(rows) != 0 {
		t.Errorf("list by name across tenants: %d rows", len(rows))
	}
	if rows, _ := s.OutboundWebhookDefListActive(ctx, "tB", store.OutboundWebhookScopeTenant, ""); len(rows) != 0 {
		t.Errorf("list active across tenants: %d rows", len(rows))
	}
	if names, _ := s.OutboundWebhookDefListNames(ctx, "tB", store.OutboundWebhookScopeTenant, ""); len(names) != 0 {
		t.Errorf("list names across tenants: %d", len(names))
	}
	if err := s.OutboundWebhookDefSetActive(ctx, kb, "owd_a", ""); err == nil {
		t.Error("tenant B promoted tenant A's version")
	}
	if err := s.OutboundWebhookDefSetRetired(ctx, "tB", "owd_a", true); !errors.As(err, &nf) {
		t.Errorf("tenant B retired tenant A's version: %v", err)
	}
	if ok, err := s.OutboundWebhookDefDelete(ctx, "tB", "owd_a"); err != nil || ok {
		t.Errorf("tenant B deleted tenant A's version: %v, %v", ok, err)
	}
	if got := mustCreateOutbound(t, s, mkOutboundDef(kb, "owd_b")); got.Version != 1 {
		t.Errorf("tenant B's first version is %d", got.Version)
	}
	if got, err := s.OutboundWebhookDefGetActive(ctx, ka); err != nil || got.DefID != "owd_a" || got.Retired {
		t.Errorf("tenant A's definition after B's writes: %+v, %v", got, err)
	}
}

// RFC HX D2: a run for a user resolves the user's level first, then the
// tenant's; a run with no user sees the tenant's only; a retired or
// unpromoted version never resolves.
func testOutboundWebhookDefResolve(t *testing.T, s store.Store) {
	ctx := context.Background()
	tk, ak := tenantHook("t1", "crm"), userHook("t1", "alice", "crm")
	var nf *store.ErrNotFound
	if _, err := s.OutboundWebhookDefResolve(ctx, "t1", "alice", "crm"); !errors.As(err, &nf) {
		t.Fatalf("nothing stored: %v, want not found", err)
	}
	mustCreateOutbound(t, s, mkOutboundDef(tk, "owd_t"))
	mustCreateOutbound(t, s, mkOutboundDef(ak, "owd_a"))
	if _, err := s.OutboundWebhookDefResolve(ctx, "t1", "alice", "crm"); !errors.As(err, &nf) {
		t.Errorf("no version promoted yet: %v, want not found", err)
	}
	mustPromoteOutbound(t, s, tk, "owd_t")
	mustPromoteOutbound(t, s, ak, "owd_a")
	for _, c := range []struct{ user, want string }{
		{"alice", "owd_a"}, // her own level wins
		{"bob", "owd_t"},   // no level of his own: the tenant's
		{"", "owd_t"},      // no user: the tenant's only
	} {
		if got, err := s.OutboundWebhookDefResolve(ctx, "t1", c.user, "crm"); err != nil || got.DefID != c.want {
			t.Errorf("resolve for %q: %+v, %v; want %s", c.user, got, err, c.want)
		}
	}
	// Retiring alice's active version falls her back to the tenant's.
	if err := s.OutboundWebhookDefSetRetired(ctx, "t1", "owd_a", true); err != nil {
		t.Fatal(err)
	}
	if got, err := s.OutboundWebhookDefResolve(ctx, "t1", "alice", "crm"); err != nil || got.DefID != "owd_t" {
		t.Errorf("after retiring alice's: %+v, %v; want owd_t", got, err)
	}
	// Retiring the tenant's leaves nothing.
	if err := s.OutboundWebhookDefSetRetired(ctx, "t1", "owd_t", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OutboundWebhookDefResolve(ctx, "t1", "alice", "crm"); !errors.As(err, &nf) {
		t.Errorf("all retired: %v, want not found", err)
	}
	// A user-level definition never resolves for a run with no user.
	mustCreateOutbound(t, s, mkOutboundDef(userHook("t1", "alice", "slack"), "owd_s"))
	mustPromoteOutbound(t, s, userHook("t1", "alice", "slack"), "owd_s")
	if _, err := s.OutboundWebhookDefResolve(ctx, "t1", "", "slack"); !errors.As(err, &nf) {
		t.Errorf("a user-level definition resolved with no user: %v", err)
	}
}

func testOutboundWebhookDefDelete(t *testing.T, s store.Store) {
	ctx := context.Background()
	k := tenantHook("t1", "crm")
	mustCreateOutbound(t, s, mkOutboundDef(k, "owd_1"))
	mustCreateOutbound(t, s, mkOutboundDef(k, "owd_2"))
	mustPromoteOutbound(t, s, k, "owd_2")
	// Deleting a version that is not active keeps the pointer.
	if ok, err := s.OutboundWebhookDefDelete(ctx, "t1", "owd_1"); err != nil || !ok {
		t.Fatalf("delete owd_1: %v, %v", ok, err)
	}
	var nf *store.ErrNotFound
	if _, err := s.OutboundWebhookDefGet(ctx, "t1", "owd_1"); !errors.As(err, &nf) {
		t.Errorf("deleted version still read: %v", err)
	}
	if got, err := s.OutboundWebhookDefGetActive(ctx, k); err != nil || got.DefID != "owd_2" {
		t.Errorf("active after deleting another version: %+v, %v", got, err)
	}
	// Deleting the active version drops the pointer with it.
	if ok, err := s.OutboundWebhookDefDelete(ctx, "t1", "owd_2"); err != nil || !ok {
		t.Fatalf("delete owd_2: %v, %v", ok, err)
	}
	if _, err := s.OutboundWebhookDefGetActive(ctx, k); !errors.As(err, &nf) {
		t.Errorf("pointer after deleting its version: %v, want not found", err)
	}
	if active, _ := s.SnapshotReadOutboundWebhookDefActive(ctx); len(active) != 0 {
		t.Errorf("a dangling pointer is left: %+v", active)
	}
	if ok, err := s.OutboundWebhookDefDelete(ctx, "t1", "owd_2"); err != nil || ok {
		t.Errorf("a second delete: %v, %v", ok, err)
	}
}

// The body comes back byte for byte: content_sha256 is over the bytes the
// tool wrote, and a JSON column that reorders keys would break that.
func testOutboundWebhookDefDefinitionKeepsBytes(t *testing.T, s store.Store) {
	row := mkOutboundDef(tenantHook("t1", "crm"), "owd_1")
	row.Definition = json.RawMessage(`{"url":"https://crm.example.com","method":"POST","auth":{"kind":"bearer","credential":"$cred:crm"}}`)
	mustCreateOutbound(t, s, row)
	got, err := s.OutboundWebhookDefGet(context.Background(), "t1", "owd_1")
	if err != nil || string(got.Definition) != string(row.Definition) {
		t.Fatalf("definition %s, %v", got.Definition, err)
	}
}

func testOutboundWebhookDefSnapshotRestore(t *testing.T, s store.Store) {
	ctx := context.Background()
	ak := userHook("t1", "alice", "crm")
	mustCreateOutbound(t, s, mkOutboundDef(ak, "owd_1"))
	mustPromoteOutbound(t, s, ak, "owd_1")
	rows, err := s.SnapshotReadOutboundWebhookDefs(ctx)
	if err != nil || len(rows) != 1 || rows[0].Key() != ak {
		t.Fatalf("snapshot read %+v, %v", rows, err)
	}
	active, err := s.SnapshotReadOutboundWebhookDefActive(ctx)
	if err != nil || len(active) != 1 || active[0].DefID != "owd_1" || active[0].PromotedBy != "ops" ||
		active[0].Scope != store.OutboundWebhookScopeUser || active[0].ScopeID != "alice" {
		t.Fatalf("snapshot read active %+v, %v", active, err)
	}
	// Into a store that holds them: nothing is inserted.
	if ok, err := s.SnapshotRestoreOutboundWebhookDef(ctx, rows[0]); err != nil || ok {
		t.Errorf("restore over the same row: %v, %v", ok, err)
	}
	if ok, err := s.SnapshotRestoreOutboundWebhookDefActive(ctx, active[0]); err != nil || ok {
		t.Errorf("restore over the same pointer: %v, %v", ok, err)
	}
	// A new row restores; its pointer restores only at its own key.
	fresh := rows[0]
	fresh.DefID, fresh.TenantID = "owd_9", "t2"
	if ok, err := s.SnapshotRestoreOutboundWebhookDef(ctx, fresh); err != nil || !ok {
		t.Fatalf("restore a new row: %v, %v", ok, err)
	}
	for name, e := range map[string]store.OutboundWebhookDefActiveEntry{
		"another tenant": {TenantID: "t3", Scope: store.OutboundWebhookScopeUser, ScopeID: "alice", Name: "crm", DefID: "owd_9"},
		"another user":   {TenantID: "t2", Scope: store.OutboundWebhookScopeUser, ScopeID: "bob", Name: "crm", DefID: "owd_9"},
		"tenant level":   {TenantID: "t2", Scope: store.OutboundWebhookScopeTenant, Name: "crm", DefID: "owd_9"},
	} {
		if ok, err := s.SnapshotRestoreOutboundWebhookDefActive(ctx, e); err != nil || ok {
			t.Errorf("a pointer at %s restored: %v, %v", name, ok, err)
		}
	}
	own := store.OutboundWebhookDefActiveEntry{TenantID: "t2", Scope: store.OutboundWebhookScopeUser, ScopeID: "alice", Name: "crm", DefID: "owd_9"}
	if ok, err := s.SnapshotRestoreOutboundWebhookDefActive(ctx, own); err != nil || !ok {
		t.Errorf("a pointer at its own version: %v, %v", ok, err)
	}
	got, err := s.OutboundWebhookDefResolve(ctx, "t2", "alice", "crm")
	if err != nil || got.DefID != "owd_9" || string(got.Definition) != string(rows[0].Definition) {
		t.Errorf("restored definition resolves to %+v, %v", got, err)
	}
	// A row with an invalid level is refused, not stored.
	bad := rows[0]
	bad.DefID, bad.ScopeID = "owd_bad", ""
	if ok, err := s.SnapshotRestoreOutboundWebhookDef(ctx, bad); err == nil || ok {
		t.Errorf("a user-level row with no user restored: %v, %v", ok, err)
	}
}
