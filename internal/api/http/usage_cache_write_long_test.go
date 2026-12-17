package http

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// TestRunUsage_CarriesLongTTLCacheWrites (RFC IL P1): a call's long-TTL cache
// writes reach the ledger row, are priced at cache_write_long, and show on
// GET /v1/runs/{id} as usage.cache_write_long_tokens.
func TestRunUsage_CarriesLongTTLCacheWrites(t *testing.T) {
	cfg := &config.Config{
		Defaults:    config.Defaults{Provider: "scripted", Model: "stub-model"},
		Agents:      map[string]config.AgentDef{"solo": {Model: "stub-model", SystemPrompt: "you are solo"}},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
		Pricing: config.PricingConfig{Currency: "USD", Models: map[string]config.ModelPrice{
			"scripted/stub-model": {Input: 3, Output: 15, CacheWrite: 3.75, CacheWriteLong: 6, CacheRead: 0.3},
		}},
	}
	done := []providers.Event{
		{Type: providers.EventText, Text: "hi"},
		{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{
			InputTokens: 28, OutputTokens: 10, Model: "stub-model",
			CacheCreationTokens: 300, CacheCreation5m: 100, CacheCreationLong: 200,
			CacheReadTokens: 15600,
		}},
	}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv := New(cfg, &stubResolver{p: &scriptedProvider{defaultS: done}}, []tools.Tool{}, concurrency.New(4, 4, time.Second), st)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	postFKRun(t, ts, `{"agent":"solo","agent_id":"a-cache-long","user_id":"u1",`+
		`"segments":[{"role":"user","content":[{"type":"trusted-text","text":"go"}]}]}`)
	run, err := st.GetRunByAgentID(context.Background(), "a-cache-long")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := st.TokenUsageForRun(context.Background(), run.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ledger rows = %+v, %v; want 1", rows, err)
	}
	// 28*3 + 10*15 + 100*3.75 + 200*6 + 15600*0.3 = 84+150+375+1200+4680 = 6489.
	if r := rows[0]; r.CacheWriteLongTokens != 200 || math.Abs(r.Cost-0.006489) > 1e-12 {
		t.Errorf("ledger row = (long %d, cost %v), want (200, 0.006489)", r.CacheWriteLongTokens, r.Cost)
	}

	resp, err := http.Get(ts.URL + "/v1/runs/" + run.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got struct {
		Usage map[string]any `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if v := got.Usage["cache_write_long_tokens"]; v != float64(200) {
		t.Errorf("usage.cache_write_long_tokens = %v, want 200 (usage %v)", v, got.Usage)
	}
	if v := got.Usage["cache_creation_tokens"]; v != float64(300) {
		t.Errorf("usage.cache_creation_tokens = %v, want 300", v)
	}
}

// TestStoreRunToConnector_CacheWriteSplitSumsToTotal: the run row keeps the
// cache-write total and its long part; the connector's usage fills the 5m
// part so the split sums to the total.
func TestStoreRunToConnector_CacheWriteSplitSumsToTotal(t *testing.T) {
	r := storeRunToConnector(store.Run{InputTokens: 10, OutputTokens: 2, CacheCreationTokens: 300, CacheWriteLongTokens: 200, Model: "m"})
	if r.Usage == nil {
		t.Fatal("no usage")
	}
	if u := r.Usage; u.CacheCreation5m != 100 || u.CacheCreationLong != 200 {
		t.Errorf("5m/long = %d/%d, want 100/200", u.CacheCreation5m, u.CacheCreationLong)
	}
}
