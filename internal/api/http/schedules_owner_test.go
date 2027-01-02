package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HO D7: the schedules list reports each active schedule's recorded owner
// and whether the token that wrote it still authenticates, so an operator can
// find the schedules that outlived their author's token. A tenant operator
// sees only its own tenant's schedules, and the status of another tenant's
// token (an admin of tenant ops writing into acme) is not its to read.
func TestSchedulesList_ReportsRetiredOwnerToken(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	mint := func(id, tenant string, retired bool) {
		if _, err := st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{
			DefID: id, Name: id, TenantID: tenant, Subject: "author", TokenHash: "hash-" + id, AllowedScopes: []string{"runs:create"},
		}); err != nil {
			t.Fatal(err)
		}
		if retired {
			if err := st.OperatorTokenDefSetRetiredAt(ctx, id, time.Now().Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
	}
	sched := func(defID, name, tenant, ownerTenant, tokenID string) {
		def, _ := json.Marshal(map[string]any{
			"agent": "researcher", "schedule": "0 9 * * 1", "enabled": true,
			"acl_owner": map[string]any{"tenant_id": ownerTenant, "subject": "author", "token_def_id": tokenID, "class": "member"},
		})
		if _, err := st.ScheduleDefCreate(ctx, store.ScheduleDefRow{DefID: defID, Name: name, TenantID: tenant, Definition: def}); err != nil {
			t.Fatal(err)
		}
		if err := st.ScheduleDefSetActive(ctx, tenant, name, defID, "test", store.DefPromoter{}); err != nil {
			t.Fatal(err)
		}
	}
	mint("tok-gone", "acme", true)
	mint("tok-live", "acme", false)
	mint("tok-ops", "ops", true)
	mint("tok-globex", "globex", true)
	sched("sd-gone", "gone", "acme", "acme", "tok-gone")
	sched("sd-live", "live", "acme", "acme", "tok-live")
	sched("sd-cross", "cross", "acme", "ops", "tok-ops")
	sched("sd-globex", "globex-sched", "globex", "globex", "tok-globex")

	cfg := &config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1}}
	cfg.Env.AuthToken = "test-token"
	srv := New(cfg, &stubResolver{}, []tools.Tool{}, concurrency.New(1, 1, time.Second), st)

	list := func(p auth.Principal) map[string]ScheduleListEntry {
		req := httptest.NewRequest("GET", "/v1/_schedules/list-all", nil)
		req = req.WithContext(auth.WithPrincipal(req.Context(), p))
		rec := httptest.NewRecorder()
		srv.handleListSchedules(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
		}
		var env schedulesListResponse
		if err := json.NewDecoder(rec.Body).Decode(&env); err != nil {
			t.Fatal(err)
		}
		out := map[string]ScheduleListEntry{}
		for _, e := range env.Entries {
			out[e.Name] = e
		}
		return out
	}
	retired := func(e ScheduleListEntry) any {
		if e.ACLOwner == nil || e.ACLOwner.TokenRetired == nil {
			return nil
		}
		return *e.ACLOwner.TokenRetired
	}

	acme := list(auth.Principal{TenantID: "acme", Subject: "acme-op", Scopes: []string{auth.ScopeTenant}})
	if len(acme) != 3 {
		t.Fatalf("acme sees %d schedules, want its own 3", len(acme))
	}
	if _, ok := acme["globex-sched"]; ok {
		t.Error("acme sees globex's schedule")
	}
	if got := retired(acme["gone"]); got != true {
		t.Errorf("gone: token_retired = %v, want true", got)
	}
	if got := retired(acme["live"]); got != false {
		t.Errorf("live: token_retired = %v, want false", got)
	}
	if e := acme["cross"]; e.ACLOwner == nil || e.ACLOwner.Subject != "author" || retired(e) != nil {
		t.Errorf("cross: acl_owner = %+v, want the owner without token_retired (another tenant's token)", e.ACLOwner)
	}

	admin := list(auth.Principal{TenantID: "default", Subject: "ops", Scopes: []string{auth.ScopeAdmin}})
	if got := retired(admin["cross"]); got != true {
		t.Errorf("admin cross: token_retired = %v, want true", got)
	}
	if got := retired(admin["globex-sched"]); got != true {
		t.Errorf("admin globex: token_retired = %v, want true", got)
	}
}
