package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// ---- Test fakes ----
//
// vectorAdminStore wraps a real Store and overrides the vector
// methods with an in-memory map + reports SupportsVectors() = true.
// Lets the admin endpoint tests exercise both the refusal path
// (SupportsVectors=false, set via wrapper field) and the round-trip
// path without a Postgres+pgvector container.

type vectorAdminStore struct {
	store.Store
	mu          sync.Mutex
	embeds      map[string]store.MemoryEmbedding // (scope,id,key) → embedding
	supports    bool
	staticStats *store.MemoryEmbedStats // when set, returned verbatim
}

func newVectorAdminStore(s store.Store, supports bool) *vectorAdminStore {
	return &vectorAdminStore{Store: s, embeds: map[string]store.MemoryEmbedding{}, supports: supports}
}

func (v *vectorAdminStore) SupportsVectors() bool { return v.supports }

func (v *vectorAdminStore) MemoryEmbedSet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string, e store.MemoryEmbedding) error {
	if !v.supports {
		return store.ErrVectorUnsupported
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.embeds[embedKey(tenantID, scope, scopeID, key)] = e
	return nil
}

func (v *vectorAdminStore) MemoryEmbedGet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string) (store.MemoryEmbedding, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	e, ok := v.embeds[embedKey(tenantID, scope, scopeID, key)]
	if !ok {
		return store.MemoryEmbedding{}, &store.ErrNotFound{Kind: "memory_embedding", ID: key}
	}
	return e, nil
}

// MemoryEmbedDelete drops the fake's row, keyed with the tenant like every other method
// here. Without it the call fell through to the embedded sqlite store, which never held
// these embeddings, so a delete silently did nothing and a test of it could not fail.
func (v *vectorAdminStore) MemoryEmbedDelete(_ context.Context, tenantID string, scope store.MemoryScope, scopeID, key string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.embeds, embedKey(tenantID, scope, scopeID, key))
	return nil
}

func (v *vectorAdminStore) MemoryEmbedListByModel(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, currentProvider, currentModel string, limit int) ([]store.MemoryEntry, error) {
	if !v.supports {
		return nil, store.ErrVectorUnsupported
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	out := []store.MemoryEntry{}
	prefix := embedKey(tenantID, scope, scopeID, "")
	for k, e := range v.embeds {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		if e.Provider == currentProvider && e.Model == currentModel {
			continue
		}
		key := strings.TrimPrefix(k, prefix)
		entry, err := v.Store.MemoryGet(ctx, tenantID, scope, scopeID, key)
		if err != nil {
			continue
		}
		out = append(out, entry)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (v *vectorAdminStore) MemoryEmbedSearch(ctx context.Context, _ string, scope store.MemoryScope, scopeID string, filter store.MemorySearchFilter, query []float32, topK int) ([]store.MemorySearchEntry, error) {
	return nil, errors.New("MemoryEmbedSearch not implemented in admin fake")
}

// MemoryEmbedListVectors pages the fake's rows by key under one tenant, scope and
// scope id, like the store does.
func (v *vectorAdminStore) MemoryEmbedListVectors(_ context.Context, tenantID string, scope store.MemoryScope, scopeID, keyPrefix, afterKey string, limit int) ([]store.MemoryEmbedRow, error) {
	if !v.supports {
		return nil, store.ErrVectorUnsupported
	}
	if limit <= 0 {
		limit = 200
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	head := embedKey(tenantID, scope, scopeID, "")
	var out []store.MemoryEmbedRow
	for k, e := range v.embeds {
		key, ok := strings.CutPrefix(k, head)
		if !ok || !strings.HasPrefix(key, keyPrefix) || key <= afterKey {
			continue
		}
		out = append(out, store.MemoryEmbedRow{Key: key, Provider: e.Provider, Model: e.Model,
			Dimension: e.Dimension, Vector: e.Vector, CreatedAt: e.CreatedAt})
	}
	slices.SortFunc(out, func(a, b store.MemoryEmbedRow) int { return strings.Compare(a.Key, b.Key) })
	if len(out) > min(limit, 1000) {
		out = out[:min(limit, 1000)]
	}
	return out, nil
}

func (v *vectorAdminStore) MemoryEmbedStats(ctx context.Context, tenantID string, scope store.MemoryScope) (store.MemoryEmbedStats, error) {
	if !v.supports {
		return store.MemoryEmbedStats{}, store.ErrVectorUnsupported
	}
	if v.staticStats != nil {
		return *v.staticStats, nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	counts := map[string]int{}
	dims := map[string]int{}
	prefix := tenantID + "|" + string(scope) + "|"
	var totalBytes int64
	for k, e := range v.embeds {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		key := e.Provider + "/" + e.Model
		counts[key]++
		dims[key] = e.Dimension
		totalBytes += int64(e.Dimension) * 4
	}
	stats := store.MemoryEmbedStats{Scope: scope, TotalEmbeddingBytes: totalBytes}
	for k, c := range counts {
		parts := strings.SplitN(k, "/", 2)
		stats.Models = append(stats.Models, store.MemoryEmbedModelStats{
			Provider:  parts[0],
			Model:     parts[1],
			Dimension: dims[k],
			RowCount:  c,
		})
	}
	return stats, nil
}

// adminFakeEmbedder is a deterministic embedder for the reembed endpoint tests.
// Returns dim-wide vectors derived from input length.
//
//   - failNext: the NEXT Embed() errors, once. A TRANSIENT fault.
//   - failText: any Embed() whose batch contains this text errors, always. A
//     PERMANENTLY bad row.
//
// The distinction exists because the handler embeds in batches and falls back to
// per-row on a batch error. A transient fault is therefore RETRIED and recovers, while
// a permanently bad row fails its retry too and is reported — and only the second is a
// guarantee worth asserting. `failNext` alone could not tell the two apart, so a test
// using it was really asserting the handler's call pattern.
//
// calls counts Embed invocations, which is how the batching itself is asserted: a
// per-row loop and a batched one produce identical rows and differ only here.
type adminFakeEmbedder struct {
	provider string
	model    string
	dim      int
	failNext bool
	failText string
	calls    int
}

func (e *adminFakeEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	e.calls++
	if e.failText != "" {
		for _, tx := range texts {
			if tx == e.failText {
				return nil, errors.New("fake embedder: permanently bad row in batch")
			}
		}
	}
	if e.failNext {
		e.failNext = false
		return nil, errors.New("fake embedder injected failure")
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v := make([]float32, e.dim)
		for j := 0; j < e.dim; j++ {
			v[j] = float32(len(t) + j)
		}
		out[i] = v
	}
	return out, nil
}
func (e *adminFakeEmbedder) Provider() string { return e.provider }
func (e *adminFakeEmbedder) Model() string    { return e.model }
func (e *adminFakeEmbedder) Dimension() int   { return e.dim }

// vectorAdminFixture builds a Server with a vector-capable Store
// backed by SQLite + the admin fake embedder. Returns the server
// + the embedder so tests can poke the failNext flag.
func vectorAdminFixture(t *testing.T, supportsVectors bool) (*Server, *adminFakeEmbedder, *vectorAdminStore) {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	vs := newVectorAdminStore(st, supportsVectors)
	emb := &adminFakeEmbedder{provider: "openai", model: "text-embedding-3-large", dim: 4}
	cfg := &config.Config{}
	hookReg := hooks.NewSet()
	srv := &Server{
		cfgHolder:      config.NewHolder(cfg),
		store:          vs,
		cancelReg:      cancel.NewRegistry(),
		sessionLocks:   runner.NewSessionLockMap(),
		hookDispatcher: hooks.NewDispatcher(hookReg, nil),
		sem:            concurrency.New(8, 16, 30000),
	}
	srv.SetEmbedder(emb)
	return srv, emb, vs
}

// embedKey is the fake store's row address. IT INCLUDES THE TENANT, and that is the
// point: this double previously dropped the tenant argument (`_ string`) and keyed on
// scope|scope_id alone, so every tenant's rows shared one address. A double blind to the
// tenant cannot fail a tenant bug — which is exactly how the reembed handler shipped
// resolving the tenant from the caller's principal instead of ?tenant=.
func embedKey(tenantID string, scope store.MemoryScope, scopeID, key string) string {
	return tenantID + "|" + string(scope) + "|" + scopeID + "|" + key
}

// Pre-load: write k/v rows + matching embeddings under (user, alice).
// Two rows are on the OLD embedder (provider+model differ from
// current); one row is on the CURRENT embedder.
func preloadReembedFixture(t *testing.T, srv *Server, vs *vectorAdminStore) {
	t.Helper()
	ctx := context.Background()
	// k/v rows.
	for _, k := range []string{"old1", "old2", "current"} {
		if err := srv.store.MemorySet(ctx, "", store.MemoryScopeUser, "alice", k, []byte(`"x"`), 0); err != nil {
			t.Fatal(err)
		}
	}
	// Embeddings — two old, one current. Use Store directly to avoid
	// the upfront SupportsVectors check in the admin store wrapper
	// (we want explicit control).
	old := store.MemoryEmbedding{Provider: "openai", Model: "text-embedding-3-small", Dimension: 4, Vector: []float32{1, 0, 0, 0}, EmbedText: "x", CreatedAt: time.Now().UTC()}
	current := store.MemoryEmbedding{Provider: "openai", Model: "text-embedding-3-large", Dimension: 4, Vector: []float32{0, 1, 0, 0}, EmbedText: "x", CreatedAt: time.Now().UTC()}
	vs.embeds[embedKey("", store.MemoryScopeUser, "alice", "old1")] = old
	vs.embeds[embedKey("", store.MemoryScopeUser, "alice", "old2")] = old
	vs.embeds[embedKey("", store.MemoryScopeUser, "alice", "current")] = current
}

// preloadReembedFixtureForTenant is preloadReembedFixture keyed on a NAMED tenant, so a
// test can prove which partition a sweep actually read.
func preloadReembedFixtureForTenant(t *testing.T, srv *Server, vs *vectorAdminStore, tenant string) {
	t.Helper()
	ctx := context.Background()
	for _, k := range []string{"old1", "old2"} {
		if err := srv.store.MemorySet(ctx, tenant, store.MemoryScopeUser, "alice", k, []byte(`"x"`), 0); err != nil {
			t.Fatal(err)
		}
	}
	old := store.MemoryEmbedding{Provider: "openai", Model: "text-embedding-3-small", Dimension: 4,
		Vector: []float32{1, 0, 0, 0}, EmbedText: "x", CreatedAt: time.Now().UTC()}
	vs.embeds[embedKey(tenant, store.MemoryScopeUser, "alice", "old1")] = old
	vs.embeds[embedKey(tenant, store.MemoryScopeUser, "alice", "old2")] = old
}

// TestReembed_AdminMustNameATenant.
//
// Memory rows are keyed on the tenant, and this route took it from the caller's
// principal ALONE — so an admin migrating another tenant's scope after an embedder
// change swept their OWN partition and got `rows_total: 0`, indistinguishable from
// "already migrated". Observed on a live three-tenant deployment: an operator ran the
// sweep for a tenant holding thousands of stale embeddings and was told there was
// nothing to do, while vector search kept silently excluding those rows.
//
// The same defect was already fixed in embed_stats and guarded in backfill_embeddings,
// purge_stale_embeddings, erasure, directory and orphan-repair. This route was the one
// sibling that got neither treatment.
func TestReembed_AdminMustNameATenant(t *testing.T) {
	srv, _, vs := vectorAdminFixture(t, true)
	preloadReembedFixture(t, srv, vs)

	adminReq := func(qs string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/_memory/reembed?scope=user&scope_id=alice"+qs, nil).
			WithContext(auth.WithPrincipal(context.Background(), auth.Principal{
				Subject: "root", Scopes: []string{auth.ScopeAdmin},
			}))
		srv.handleMemoryReembed(rec, req)
		return rec
	}

	rec := adminReq("")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 when an authenticated admin names no tenant; body: %s",
			rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "tenant_required") {
		t.Errorf("body = %s, want code tenant_required", rec.Body.String())
	}

	// An EXPLICIT empty tenant is a legitimate target — the default partition, i.e. the
	// whole deployment on a single-tenant install. Refusing it would make that partition
	// unsweepable.
	if rec2 := adminReq("&tenant="); rec2.Code != http.StatusOK {
		t.Errorf("explicit ?tenant= (the default partition) got %d, want 200; body: %s",
			rec2.Code, rec2.Body.String())
	}
}

// TestReembed_OpenModeNeedsNoTenant.
//
// The refusal above is scoped to an AUTHENTICATED ADMIN on purpose.
// principalTenantScope reports all=true for a request with NO principal, which is every
// request on an open-mode deployment — and an open-mode install has no tenants, so
// demanding one there would break a route that has worked since v0.9.0 to buy no safety.
func TestReembed_OpenModeNeedsNoTenant(t *testing.T) {
	srv, _, vs := vectorAdminFixture(t, true)
	preloadReembedFixture(t, srv, vs)

	rec := httptest.NewRecorder()
	// No principal in context at all.
	req := httptest.NewRequest("POST", "/v1/_memory/reembed?scope=user&scope_id=alice", nil)
	srv.handleMemoryReembed(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("open mode got %d, want 200 — the guard must not fire without a principal; body: %s",
			rec.Code, rec.Body.String())
	}
}

// TestReembed_HonoursTheNamedTenant.
//
// The refusal is only half the fix; this is the half that was actually blocking a
// migration. `?tenant=` has to REACH the store read, or an admin can name the right
// tenant and still sweep the wrong partition — a confident zero, which is the failure
// mode being removed.
//
// Two tenants hold stale rows under the same (scope, scope_id). Naming one must find
// exactly its own.
func TestReembed_HonoursTheNamedTenant(t *testing.T) {
	srv, _, vs := vectorAdminFixture(t, true)
	preloadReembedFixtureForTenant(t, srv, vs, "acme")

	plan := func(tenant string) memoryReembedDryRunResponse {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST",
			"/v1/_memory/reembed?scope=user&scope_id=alice&tenant="+tenant, nil).
			WithContext(auth.WithPrincipal(context.Background(), auth.Principal{
				Subject: "root", Scopes: []string{auth.ScopeAdmin},
			}))
		srv.handleMemoryReembed(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("tenant %q: status=%d body=%s", tenant, rec.Code, rec.Body.String())
		}
		var resp memoryReembedDryRunResponse
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}

	if got := plan("acme").RowsToReembed; got != 2 {
		t.Errorf("tenant=acme found %d stale rows, want 2 — ?tenant= did not reach the store read, "+
			"so an admin naming the right tenant still sweeps the wrong partition", got)
	}
	// A tenant that holds nothing must report zero — otherwise the first assertion
	// could pass by reading every tenant at once.
	if got := plan("other").RowsToReembed; got != 0 {
		t.Errorf("tenant=other found %d stale rows, want 0 — the sweep is not tenant-scoped", got)
	}
}

// ---- /v1/_memory/embed_stats tests ----

func TestEmbedStats_HappyPath(t *testing.T) {
	srv, _, vs := vectorAdminFixture(t, true)
	preloadReembedFixture(t, srv, vs)

	req := httptest.NewRequest("GET", "/v1/_memory/embed_stats?scope=user", nil)
	rec := httptest.NewRecorder()
	srv.handleMemoryEmbedStats(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp memoryEmbedStatsResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp.Scope != "user" {
		t.Errorf("scope=%q want user", resp.Scope)
	}
	// 3 rows total — 2 small + 1 large.
	got := map[string]int{}
	for _, m := range resp.Models {
		got[m.Provider+"/"+m.Model] = m.RowCount
	}
	if got["openai/text-embedding-3-small"] != 2 {
		t.Errorf("small row_count=%d want 2", got["openai/text-embedding-3-small"])
	}
	if got["openai/text-embedding-3-large"] != 1 {
		t.Errorf("large row_count=%d want 1", got["openai/text-embedding-3-large"])
	}
	// 3 rows × 4 dim × 4 bytes = 48.
	if resp.TotalEmbeddingBytes != 48 {
		t.Errorf("total bytes=%d want 48", resp.TotalEmbeddingBytes)
	}
}

func TestEmbedStats_NoVectorSupportReturns503(t *testing.T) {
	srv, _, _ := vectorAdminFixture(t, false)
	req := httptest.NewRequest("GET", "/v1/_memory/embed_stats?scope=user", nil)
	rec := httptest.NewRecorder()
	srv.handleMemoryEmbedStats(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status=%d want 503: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "vector_unsupported") {
		t.Errorf("expected vector_unsupported error code: %s", rec.Body.String())
	}
}

func TestEmbedStats_InvalidScopeReturns400(t *testing.T) {
	srv, _, _ := vectorAdminFixture(t, true)
	req := httptest.NewRequest("GET", "/v1/_memory/embed_stats?scope=bogus", nil)
	rec := httptest.NewRecorder()
	srv.handleMemoryEmbedStats(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status=%d want 400", rec.Code)
	}
}

func TestEmbedStats_EmptyScopeReturnsEmptyArray(t *testing.T) {
	srv, _, _ := vectorAdminFixture(t, true)
	// No preload — scope is empty.
	req := httptest.NewRequest("GET", "/v1/_memory/embed_stats?scope=agent", nil)
	rec := httptest.NewRecorder()
	srv.handleMemoryEmbedStats(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d: %s", rec.Code, rec.Body.String())
	}
	// Must serialise an empty array, not null (the UI relies on this).
	if !strings.Contains(rec.Body.String(), `"models":[]`) {
		t.Errorf("expected models:[] for empty scope, got %s", rec.Body.String())
	}
}

func TestEmbedStats_NoStoreReturns503(t *testing.T) {
	srv := &Server{}
	req := httptest.NewRequest("GET", "/v1/_memory/embed_stats?scope=user", nil)
	rec := httptest.NewRecorder()
	srv.handleMemoryEmbedStats(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status=%d want 503", rec.Code)
	}
}

// TestEmbedStats_AdminNamingNoTenantMeasuresItsOwnTenant.
//
// The PUT ?embed=true route writes an admin's embeddings under the admin's own
// tenant (adminFocusedTenant → the principal's tenant; "default" for the legacy
// LOOMCYCLE_AUTH_TOKEN). embed_stats with no ?tenant= measured the "" partition
// instead, so a caller that had just embedded four rows read models:[] — the
// test/runtime/memory-vector suite failed exactly so. A named ?tenant= must still
// reach another tenant.
func TestEmbedStats_AdminNamingNoTenantMeasuresItsOwnTenant(t *testing.T) {
	srv, _, vs := vectorAdminFixture(t, true)
	preloadReembedFixtureForTenant(t, srv, vs, "default")
	preloadReembedFixtureForTenant(t, srv, vs, "other")
	delete(vs.embeds, embedKey("other", store.MemoryScopeUser, "alice", "old2"))

	get := func(qs string) memoryEmbedStatsResponse {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/v1/_memory/embed_stats?scope=user"+qs, nil).
			WithContext(auth.WithPrincipal(context.Background(), auth.Principal{
				TenantID: "default", Subject: "default", Scopes: []string{auth.ScopeAdmin}, Legacy: true,
			}))
		srv.handleMemoryEmbedStats(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp memoryEmbedStatsResponse
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}
	rows := func(resp memoryEmbedStatsResponse) int {
		n := 0
		for _, m := range resp.Models {
			n += m.RowCount
		}
		return n
	}

	own := get("")
	if own.Tenant != "default" || rows(own) != 2 {
		t.Errorf("no ?tenant=: tenant=%q rows=%d, want tenant=\"default\" rows=2 (the admin's own embeddings)",
			own.Tenant, rows(own))
	}
	other := get("&tenant=other")
	if other.Tenant != "other" || rows(other) != 1 {
		t.Errorf("?tenant=other: tenant=%q rows=%d, want tenant=\"other\" rows=1", other.Tenant, rows(other))
	}
}

// ---- /v1/_memory/reembed tests ----

func TestReembed_DryRunListsRowsAndSampleKeys(t *testing.T) {
	srv, _, vs := vectorAdminFixture(t, true)
	preloadReembedFixture(t, srv, vs)

	req := httptest.NewRequest("POST", "/v1/_memory/reembed?scope=user&scope_id=alice", nil)
	rec := httptest.NewRecorder()
	srv.handleMemoryReembed(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp memoryReembedDryRunResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if !resp.DryRun {
		t.Errorf("DryRun=false, default should be true")
	}
	if resp.RowsToReembed != 2 {
		t.Errorf("RowsToReembed=%d want 2 (old1+old2; current excluded)", resp.RowsToReembed)
	}
	if len(resp.SampleKeys) != 2 {
		t.Errorf("SampleKeys len=%d want 2: %v", len(resp.SampleKeys), resp.SampleKeys)
	}
	if resp.CurrentEmbedder.Provider != "openai" || resp.CurrentEmbedder.Model != "text-embedding-3-large" {
		t.Errorf("current_embedder=%+v", resp.CurrentEmbedder)
	}
}

func TestReembed_DryRunDefaultEvenWithoutFlag(t *testing.T) {
	srv, _, vs := vectorAdminFixture(t, true)
	preloadReembedFixture(t, srv, vs)

	// No dry_run flag → must default to TRUE (safety) — operator
	// typing `curl -X POST .../reembed?scope=user&scope_id=alice`
	// must NOT accidentally re-embed everything.
	req := httptest.NewRequest("POST", "/v1/_memory/reembed?scope=user&scope_id=alice", nil)
	rec := httptest.NewRecorder()
	srv.handleMemoryReembed(rec, req)
	var resp memoryReembedDryRunResponse
	_ = json.NewDecoder(rec.Body).Decode(&resp)
	if !resp.DryRun {
		t.Errorf("default dry_run must be true; got false (safety regression)")
	}
	// Confirm no writes happened by re-checking the embedder
	// versions on the two old rows.
	for _, k := range []string{"old1", "old2"} {
		emb, err := vs.MemoryEmbedGet(context.Background(), "", store.MemoryScopeUser, "alice", k)
		if err != nil {
			t.Fatalf("%s: %v", k, err)
		}
		if emb.Model != "text-embedding-3-small" {
			t.Errorf("dry_run unexpectedly re-embedded %s: model=%s", k, emb.Model)
		}
	}
}

func TestReembed_RealRunReembedsRowsAndUpdatesModel(t *testing.T) {
	srv, _, vs := vectorAdminFixture(t, true)
	preloadReembedFixture(t, srv, vs)

	req := httptest.NewRequest("POST", "/v1/_memory/reembed?scope=user&scope_id=alice&dry_run=false", nil)
	rec := httptest.NewRecorder()
	srv.handleMemoryReembed(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp memoryReembedRealResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp.DryRun {
		t.Errorf("DryRun should be false")
	}
	if resp.RowsReembedded != 2 {
		t.Errorf("RowsReembedded=%d want 2", resp.RowsReembedded)
	}
	if resp.RowsFailed != 0 {
		t.Errorf("RowsFailed=%d want 0", resp.RowsFailed)
	}
	// Both old rows must now report the new model.
	for _, k := range []string{"old1", "old2"} {
		emb, err := vs.MemoryEmbedGet(context.Background(), "", store.MemoryScopeUser, "alice", k)
		if err != nil {
			t.Fatalf("%s: %v", k, err)
		}
		if emb.Model != "text-embedding-3-large" {
			t.Errorf("%s still on old model: %s", k, emb.Model)
		}
	}
	// The already-current row must NOT have been re-embedded —
	// MemoryEmbedListByModel excludes it.
	emb, _ := vs.MemoryEmbedGet(context.Background(), "", store.MemoryScopeUser, "alice", "current")
	if emb.Model != "text-embedding-3-large" {
		t.Errorf("current row unexpectedly changed: %+v", emb)
	}
}

func TestReembed_PartialFailureCollectsFailedKeys(t *testing.T) {
	srv, emb, vs := vectorAdminFixture(t, true)
	preloadReembedFixture(t, srv, vs)
	// A PERMANENTLY bad row, not "the next call fails". The rows carry the value `"x"`,
	// so this makes every attempt on them fail — including the per-row retry after the
	// batch error. Previously this test set failNext, which asserted the handler's
	// call pattern rather than the guarantee: with batching, a one-shot fault is
	// retried and recovers, so failNext no longer describes a failed ROW.
	emb.failText = `"x"`

	req := httptest.NewRequest("POST", "/v1/_memory/reembed?scope=user&scope_id=alice&dry_run=false", nil)
	rec := httptest.NewRecorder()
	srv.handleMemoryReembed(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d", rec.Code)
	}
	var resp memoryReembedRealResponse
	_ = json.NewDecoder(rec.Body).Decode(&resp)
	// Both stale rows are unembeddable, so both are reported — never silently dropped.
	if resp.RowsReembedded != 0 || resp.RowsFailed != 2 {
		t.Errorf("counts: reembedded=%d failed=%d, want 0/2", resp.RowsReembedded, resp.RowsFailed)
	}
	if len(resp.FailedKeys) != 2 {
		t.Errorf("FailedKeys=%v, want both keys named — an operator reads these to decide "+
			"whether a sweep is done", resp.FailedKeys)
	}
}

// TestReembed_TransientEmbedFailureIsRetried.
//
// The batch path falls back to per-row on ANY batch error, which means a one-shot fault
// no longer costs the whole batch its rows. Asserted because the fallback is the only
// thing standing between "one flaky call" and "63 rows silently left stale" — and a
// future simplification that drops it would still pass the permanent-failure test above.
func TestReembed_TransientEmbedFailureIsRetried(t *testing.T) {
	srv, emb, vs := vectorAdminFixture(t, true)
	preloadReembedFixture(t, srv, vs)
	emb.failNext = true // the batch call errors once; the per-row retries succeed

	req := httptest.NewRequest("POST", "/v1/_memory/reembed?scope=user&scope_id=alice&dry_run=false", nil)
	rec := httptest.NewRecorder()
	srv.handleMemoryReembed(rec, req)

	var resp memoryReembedRealResponse
	_ = json.NewDecoder(rec.Body).Decode(&resp)
	if resp.RowsReembedded != 2 || resp.RowsFailed != 0 {
		t.Errorf("counts: reembedded=%d failed=%d, want 2/0 — a transient batch error must "+
			"not cost its batch-mates", resp.RowsReembedded, resp.RowsFailed)
	}
}

// TestReembed_EmbedsInBatchesNotOnePerRow.
//
// The performance claim, asserted rather than assumed. Per-row calling is what made a
// real migration take ~12 rows/minute against a local Ollama — 3,633 document chunks,
// about five hours — because each row paid a fresh round trip and prefill. Rows and
// vectors are identical either way, so the CALL COUNT is the only observable difference,
// and without this a revert to the simpler loop would pass every other test here.
func TestReembed_EmbedsInBatchesNotOnePerRow(t *testing.T) {
	srv, emb, vs := vectorAdminFixture(t, true)
	preloadReembedFixture(t, srv, vs) // 2 stale rows

	req := httptest.NewRequest("POST", "/v1/_memory/reembed?scope=user&scope_id=alice&dry_run=false", nil)
	rec := httptest.NewRecorder()
	srv.handleMemoryReembed(rec, req)

	var resp memoryReembedRealResponse
	_ = json.NewDecoder(rec.Body).Decode(&resp)
	if resp.RowsReembedded != 2 {
		t.Fatalf("reembedded=%d, want 2", resp.RowsReembedded)
	}
	if emb.calls != 1 {
		t.Errorf("embedder was called %d times for 2 rows, want 1 — the rows are batched "+
			"(reembedEmbedBatch=%d), and one call per row is the cost this exists to remove",
			emb.calls, reembedEmbedBatch)
	}
}

func TestReembed_NoVectorSupportReturns503(t *testing.T) {
	srv, _, _ := vectorAdminFixture(t, false)
	req := httptest.NewRequest("POST", "/v1/_memory/reembed?scope=user&scope_id=alice", nil)
	rec := httptest.NewRecorder()
	srv.handleMemoryReembed(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status=%d want 503", rec.Code)
	}
}

func TestReembed_NoEmbedderReturns503(t *testing.T) {
	srv, _, _ := vectorAdminFixture(t, true)
	srv.embedder = nil
	req := httptest.NewRequest("POST", "/v1/_memory/reembed?scope=user&scope_id=alice", nil)
	rec := httptest.NewRecorder()
	srv.handleMemoryReembed(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status=%d want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "embedder_not_configured") {
		t.Errorf("expected embedder_not_configured code: %s", rec.Body.String())
	}
}

func TestReembed_MissingScopeIDReturns400(t *testing.T) {
	srv, _, _ := vectorAdminFixture(t, true)
	req := httptest.NewRequest("POST", "/v1/_memory/reembed?scope=user", nil)
	rec := httptest.NewRecorder()
	srv.handleMemoryReembed(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status=%d want 400", rec.Code)
	}
}

func TestReembed_InvalidScopeReturns400(t *testing.T) {
	srv, _, _ := vectorAdminFixture(t, true)
	req := httptest.NewRequest("POST", "/v1/_memory/reembed?scope=bogus&scope_id=x", nil)
	rec := httptest.NewRecorder()
	srv.handleMemoryReembed(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status=%d want 400", rec.Code)
	}
}

func TestReembed_EmptyScopeReturnsZeroCounts(t *testing.T) {
	srv, _, _ := vectorAdminFixture(t, true)
	// No preload — nothing in (user, ghost).
	req := httptest.NewRequest("POST", "/v1/_memory/reembed?scope=user&scope_id=ghost", nil)
	rec := httptest.NewRecorder()
	srv.handleMemoryReembed(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d", rec.Code)
	}
	var resp memoryReembedDryRunResponse
	_ = json.NewDecoder(rec.Body).Decode(&resp)
	if resp.RowsToReembed != 0 {
		t.Errorf("expected 0 rows in empty scope, got %d", resp.RowsToReembed)
	}
}

// Sanity: SetEmbedder is the wire point for the live instance.
// Verify the same instance survives round-trip via the server.
func TestSetEmbedder_StoresLiveInstance(t *testing.T) {
	srv, emb, _ := vectorAdminFixture(t, true)
	var got providers.Embedder = srv.embedder
	if got != emb {
		t.Errorf("expected same embedder instance")
	}
}
