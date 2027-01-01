package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/runner"
)

// A reload sets the per-tenant cap; over it a run that will not wait is
// answered 429 with its own code, and the stats name the tenant's runs.
func TestTenantCap_ReloadRefusalAndStats(t *testing.T) {
	s := &Server{sem: concurrency.New(8, 8, 0)}
	s.SetCallScheduler(concurrency.NewCallScheduler(nil))
	end, err := s.sem.Admit(context.Background(), concurrency.AdmitRequest{TenantID: "t", UserID: "u"})
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	s.ReloadConcurrency(&config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 8, MaxQueueDepth: 8, MaxConcurrentRunsPerTenant: 1}})

	_, err = s.sem.Admit(context.Background(), concurrency.AdmitRequest{TenantID: "t", UserID: "v", Reject: true})
	err = admissionError(err)
	if !errors.Is(err, runner.ErrTenantQuotaExhausted) {
		t.Fatalf("over the tenant's cap: %v", err)
	}
	rec := httptest.NewRecorder()
	writeQuotaError(rec, concurrencyCause(err))
	var body struct {
		Code string
		Cap  int
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 429 || rec.Header().Get("Retry-After") != "5" || body.Code != "per_tenant_quota_exhausted" || body.Cap != 1 {
		t.Errorf("answered %d %q, Retry-After %q", rec.Code, rec.Body, rec.Header().Get("Retry-After"))
	}

	rec = httptest.NewRecorder()
	s.handleConcurrencyStats(rec, httptest.NewRequest("GET", "/v1/_concurrency/stats", nil))
	var stats concurrencyStatsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &stats); err != nil {
		t.Fatal(err)
	}
	if got := stats.PerTenant["t"]; got != (tenantRunStat{Active: 1}) {
		t.Errorf("stats say %+v", got)
	}
}
