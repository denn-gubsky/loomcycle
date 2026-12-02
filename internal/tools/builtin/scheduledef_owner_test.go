package builtin

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// ownerFixture writes a schedule def in tenant whose recorded owner is
// (ownerTenant, subject) through the token tokenID.
func ownerFixture(t *testing.T, st store.Store, defID, name, tenant, ownerTenant, tokenID string) {
	t.Helper()
	def, _ := json.Marshal(map[string]any{
		"agent": "job-search-batch", "schedule": "0 6 * * *",
		"acl_owner": map[string]any{"tenant_id": ownerTenant, "subject": "author", "token_def_id": tokenID, "class": "member"},
	})
	if _, err := st.ScheduleDefCreate(context.Background(), store.ScheduleDefRow{DefID: defID, Name: name, TenantID: tenant, Definition: def}); err != nil {
		t.Fatal(err)
	}
}

func mintToken(t *testing.T, st store.Store, defID, tenant string, retired bool) {
	t.Helper()
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	if _, err := st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{
		DefID: defID, Name: defID, TenantID: tenant, Subject: "author", TokenHash: "hash-" + defID,
		AllowedScopes: []string{"runs:create"},
	}); err != nil {
		t.Fatal(err)
	}
	if retired {
		if err := st.OperatorTokenDefSetRetiredAt(ctx, defID, time.Now().Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
}

func ownerOf(t *testing.T, resp map[string]any) map[string]any {
	t.Helper()
	o, ok := resp["acl_owner"].(map[string]any)
	if !ok {
		t.Fatalf("no acl_owner in %v", resp)
	}
	return o
}

// RFC HO D7: a schedule whose author's token is retired still fires as its
// (tenant, subject) owner; get and list say the token is retired so an
// operator can find it. A live token reads false.
func TestScheduleDefTool_GetReportsRetiredOwnerToken(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test", TenantID: "acme"})
	mintToken(t, tool.Store, "tok-gone", "acme", true)
	mintToken(t, tool.Store, "tok-live", "acme", false)
	ownerFixture(t, tool.Store, "sd-gone", "nightly", "acme", "acme", "tok-gone")
	ownerFixture(t, tool.Store, "sd-live", "nightly", "acme", "acme", "tok-live")

	for id, want := range map[string]bool{"sd-gone": true, "sd-live": false} {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"get","def_id":"`+id+`"}`))
		if res.IsError {
			t.Fatalf("get %s: %s", id, res.Text)
		}
		o := ownerOf(t, decodeResult(t, res.Text))
		if o["subject"] != "author" || o["token_def_id"] == "" || o["token_retired"] != want {
			t.Errorf("get %s acl_owner = %v, want subject author, token_retired %v", id, o, want)
		}
	}

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"list","name":"nightly"}`))
	if res.IsError {
		t.Fatalf("list: %s", res.Text)
	}
	versions, _ := decodeResult(t, res.Text)["versions"].([]any)
	if len(versions) != 2 {
		t.Fatalf("versions = %d, want 2", len(versions))
	}
	for _, v := range versions {
		row := v.(map[string]any)
		want := row["def_id"] == "sd-gone"
		if got := ownerOf(t, row)["token_retired"]; got != want {
			t.Errorf("list %v token_retired = %v, want %v", row["def_id"], got, want)
		}
	}
}

// A schedule an admin of another tenant wrote into this one names that
// admin's token: its status is not this tenant's to read. An admin sees it.
func TestScheduleOwners_OtherTenantsTokenStatusHiddenFromTenant(t *testing.T) {
	tool, _, cleanup := scheduleDefFixture(t)
	defer cleanup()
	mintToken(t, tool.Store, "tok-ops", "ops", true)
	ownerFixture(t, tool.Store, "sd-x", "cross", "acme", "ops", "tok-ops")
	row, err := tool.Store.ScheduleDefGet(context.Background(), "sd-x")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()

	owners, err := ScheduleOwners(context.Background(), tool.Store, []store.ScheduleDefRow{row}, false, now)
	if err != nil {
		t.Fatal(err)
	}
	if o := owners["sd-x"]; o.Subject != "author" || o.TokenRetired != nil {
		t.Errorf("tenant view = %+v, want the owner with no token_retired", o)
	}
	owners, _ = ScheduleOwners(context.Background(), tool.Store, []store.ScheduleDefRow{row}, true, now)
	if o := owners["sd-x"]; o.TokenRetired == nil || !*o.TokenRetired {
		t.Errorf("admin view = %+v, want token_retired true", o)
	}
}

// A removed token reads retired; no recorded token, or a token whose tenant
// disagrees with the record, says nothing; a def with no owner has none.
func TestScheduleOwners_TokenStates(t *testing.T) {
	tool, _, cleanup := scheduleDefFixture(t)
	defer cleanup()
	mintToken(t, tool.Store, "tok-elsewhere", "beta", false)
	ownerFixture(t, tool.Store, "sd-removed", "a", "acme", "acme", "tok-removed")
	ownerFixture(t, tool.Store, "sd-notoken", "b", "acme", "acme", "")
	ownerFixture(t, tool.Store, "sd-mismatch", "c", "acme", "acme", "tok-elsewhere")
	if _, err := tool.Store.ScheduleDefCreate(context.Background(), store.ScheduleDefRow{
		DefID: "sd-noowner", Name: "d", TenantID: "acme", Definition: json.RawMessage(`{"agent":"job-search-batch"}`),
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := tool.Store.ScheduleDefGetMany(context.Background(), []string{"sd-removed", "sd-notoken", "sd-mismatch", "sd-noowner"})
	if err != nil {
		t.Fatal(err)
	}
	owners, err := ScheduleOwners(context.Background(), tool.Store, rows, false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if o := owners["sd-removed"]; o.TokenRetired == nil || !*o.TokenRetired {
		t.Errorf("removed token: %+v, want token_retired true", o)
	}
	if o, ok := owners["sd-notoken"]; !ok || o.TokenRetired != nil {
		t.Errorf("no token: %+v (present %v), want the owner without token_retired", o, ok)
	}
	if o := owners["sd-mismatch"]; o.TokenRetired != nil {
		t.Errorf("tenant mismatch: %+v, want no token_retired", o)
	}
	if _, ok := owners["sd-noowner"]; ok {
		t.Error("a def with no recorded owner has one")
	}
}

// Reporting the owner opens no new read: another tenant's schedule, retired
// owner token or not, stays not found to a tenant operator.
func TestScheduleDefTool_GetOtherTenantsScheduleStaysHidden(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()
	mintToken(t, tool.Store, "tok-b", "beta", true)
	ownerFixture(t, tool.Store, "sd-b", "b-sched", "beta", "beta", "tok-b")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test", TenantID: "acme"})
	ctx = auth.WithPrincipal(ctx, auth.Principal{TenantID: "acme", Subject: "op", Scopes: []string{auth.ScopeTenant}})
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"get","def_id":"sd-b"}`))
	if !res.IsError {
		t.Fatalf("get another tenant's schedule: want not found, got %s", res.Text)
	}
}
