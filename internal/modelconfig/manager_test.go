package modelconfig

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlite"
)

type fixture struct {
	st   store.Store
	conf atomic.Pointer[config.Config]
	m    *Manager
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := sqlite.Open(t.TempDir() + "/mc.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &fixture{st: st}
	f.conf.Store(base())
	f.m = NewManager(st, f.conf.Load)
	return f
}

// patch plans and commits a change of a tenant's layer ("" scope tenant "" is
// the shared one).
func (f *fixture) patch(t *testing.T, scope, tenant, doc string) store.ModelConfigRow {
	t.Helper()
	c, err := f.m.PlanPatch(context.Background(), scope, tenant, []byte(doc))
	if err != nil {
		t.Fatalf("plan %s: %v", doc, err)
	}
	r, err := f.m.Commit(context.Background(), c, "ops")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (f *fixture) effective(t *testing.T, m *Manager, tenant string) *Effective {
	t.Helper()
	e, err := m.Effective(context.Background(), tenant)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func first(e *Effective, tier string) string { return e.Config.Tiers[tier][0].Model }

func TestManager_ATenantsChangeIsItsOwn(t *testing.T) {
	f := newFixture(t)
	if e := f.effective(t, f.m, "acme"); e.Config != f.conf.Load() {
		t.Error("with nothing stored, a tenant must run on the operator's config itself")
	}
	f.patch(t, store.ModelConfigTenant, "acme", `{"tiers":{"low":["sonnet"]}}`)
	if got := first(f.effective(t, f.m, "acme"), "low"); got != "sonnet" {
		t.Errorf("acme runs low on %s: a change applies to the next run", got)
	}
	for _, other := range []string{"beta", ""} {
		if e := f.effective(t, f.m, other); e.Config != f.conf.Load() {
			t.Errorf("tenant %q changed with acme", other)
		}
	}
	// The shared tenant's layer is not the deployment's.
	f.patch(t, store.ModelConfigTenant, "", `{"tiers":{"middle":["cheap"]}}`)
	if got := first(f.effective(t, f.m, "beta"), "middle"); got != "sonnet" {
		t.Errorf("beta runs middle on %s after the shared tenant's change", got)
	}
	f.patch(t, store.ModelConfigDeployment, "", `{"tiers":{"middle":["cheap"]}}`)
	if got := first(f.effective(t, f.m, "beta"), "middle"); got != "cheap" {
		t.Errorf("beta runs middle on %s after the deployment's change", got)
	}
	if e := f.effective(t, f.m, "acme"); e != f.effective(t, f.m, "acme") {
		t.Error("the merge runs again for every read")
	}
}

func TestManager_AReloadedYAMLIsMergedAgain(t *testing.T) {
	f := newFixture(t)
	f.patch(t, store.ModelConfigTenant, "acme", `{"tiers":{"low":["sonnet"]}}`)
	_ = f.effective(t, f.m, "acme")
	next := base()
	next.Tiers["high"] = []config.TierCandidate{{Model: "cheap"}}
	f.conf.Store(next)
	if e := f.effective(t, f.m, "acme"); len(e.Config.Tiers["high"]) != 1 || first(e, "low") != "sonnet" {
		t.Errorf("after a reload acme runs on %v", e.Config.Tiers)
	}
}

func TestManager_UndoAndHistory(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.patch(t, store.ModelConfigTenant, "acme", `{"tiers":{"low":["sonnet"]}}`)
	f.patch(t, store.ModelConfigTenant, "acme", `{"tiers":{"low":["cheap","sonnet"]}}`)
	c, err := f.m.PlanDelete(ctx, store.ModelConfigTenant, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Commit(ctx, c, "ops"); err != nil {
		t.Fatal(err)
	}
	if e := f.effective(t, f.m, "acme"); e.Layered() {
		t.Error("the layer is still in force after it was deleted")
	}
	if c, err = f.m.PlanRestore(ctx, store.ModelConfigTenant, "acme", 1); err != nil {
		t.Fatal(err)
	}
	if first(c.Before, "low") != "cheap" || first(c.After, "low") != "sonnet" {
		t.Error("a plan says what it changes before it is stored")
	}
	r, err := f.m.Commit(ctx, c, "ops")
	if err != nil || r.Revision != 4 || first(f.effective(t, f.m, "acme"), "low") != "sonnet" {
		t.Errorf("restored as %+v, %v", r, err)
	}
	if h, err := f.m.Revisions(ctx, store.ModelConfigTenant, "acme"); err != nil || len(h) != 4 || h[0].Action != "restore" || h[1].Action != "delete" {
		t.Errorf("history = %+v, %v", h, err)
	}
	var nf *store.ErrNotFound
	if _, err := f.m.PlanRestore(ctx, store.ModelConfigTenant, "acme", 9); !errors.As(err, &nf) {
		t.Errorf("restoring a revision that is not there: %v", err)
	}
}

func TestManager_TwoEditorsDoNotOverwriteEachOther(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	a, err := f.m.PlanPatch(ctx, store.ModelConfigTenant, "acme", []byte(`{"tiers":{"low":["sonnet"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	f.patch(t, store.ModelConfigTenant, "acme", `{"tiers":{"middle":["cheap"]}}`)
	var conflict *store.ErrConflict
	if _, err := f.m.Commit(ctx, a, "ops"); !errors.As(err, &conflict) {
		t.Fatalf("a change planned before another was stored: %v, want a conflict", err)
	}
}

func TestManager_RefusesOnlyWhatTheChangeBreaks(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	var bad *InvalidError
	_, err := f.m.PlanPatch(ctx, store.ModelConfigTenant, "acme", []byte(`{"tiers":{"low":["nobody"],"middle":["nobody"]}}`))
	if !errors.As(err, &bad) || len(bad.Problems) != 2 || !errors.Is(err, ErrInvalidLayer) {
		t.Fatalf("a broken change: %v", err)
	}
	f.patch(t, store.ModelConfigTenant, "acme", `{"models":{"w":{"provider":"openai","model":"m"}},"tiers":{"low":["w"],"middle":["w"]}}`)
	// The operator removes the provider. The tenant repairs one entry at a time.
	next := base()
	delete(next.Providers, "openai")
	next.Providers["openai"] = config.ProviderConfig{Driver: "code-js"}
	f.conf.Store(next)
	f.patch(t, store.ModelConfigTenant, "acme", `{"tiers":{"low":["cheap"]}}`)
	e := f.effective(t, f.m, "acme")
	if e.TierProblem("", "low") != nil || e.TierProblem("", "middle") == nil {
		t.Errorf("problems = %v", e.Problems())
	}
}

func TestManager_ADeploymentChangeNamesTheTenantsItBreaks(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.patch(t, store.ModelConfigDeployment, "", `{"models":{"fast":{"provider":"openai","model":"m"}}}`)
	f.patch(t, store.ModelConfigTenant, "acme", `{"tiers":{"low":["fast"]}}`)
	f.patch(t, store.ModelConfigTenant, "beta", `{"tiers":{"low":["cheap"]}}`)
	c, err := f.m.PlanDelete(ctx, store.ModelConfigDeployment, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Broken) != 1 || len(c.Broken["acme"]) != 1 || c.Broken["acme"][0].Path != "tiers.low" {
		t.Errorf("broken = %v", c.Broken)
	}
}

func TestManager_PolicyIsDefaultsThenYAMLThenTheTenantsOwn(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	no, some := false, []string{"deepseek"}
	conf := base()
	conf.ModelConfig.TenantPolicy = config.ModelTenantPolicy{SelfService: &no, Providers: &some}
	f.conf.Store(conf)
	if err := f.m.SetPolicy(ctx, "acme", []byte(`{"self_service":true,"models":[]}`), "admin"); err != nil {
		t.Fatal(err)
	}
	p, err := f.m.Policy(ctx, "acme")
	if err != nil || !p.SelfService || strings.Join(p.Providers, ",") != "deepseek" || len(p.Models) != 0 || p.OperatorKey != OperatorKeyAllow {
		t.Errorf("acme = %+v, %v", p, err)
	}
	// An empty list is none, not the default all.
	if _, err := f.m.PlanPatch(ctx, store.ModelConfigTenant, "acme", []byte(`{"tiers":{"low":["cheap"]}}`)); !errors.Is(err, ErrInvalidLayer) {
		t.Errorf("a model was allowed by an empty list: %v", err)
	}
	if p, _ := f.m.Policy(ctx, "beta"); p.SelfService || len(p.Models) != 1 {
		t.Errorf("beta = %+v", p)
	}
	for _, doc := range []string{`null`, `{"models":null}`, `{"modles":[]}`, `{"operator_key":"maybe"}`, `{"providers":[""]}`, `[]`, `{"Models":[]}`} {
		if err := f.m.SetPolicy(ctx, "acme", []byte(doc), "admin"); !errors.Is(err, ErrInvalidLayer) {
			t.Errorf("policy %s: %v", doc, err)
		}
	}
	if err := f.m.SetPolicy(ctx, "acme", nil, "admin"); err != nil {
		t.Fatal(err)
	}
	if p, _ := f.m.Policy(ctx, "acme"); p.SelfService {
		t.Error("the tenant's own policy is still in force after it was taken away")
	}
}

// flaky fails its reads while broken is set.
type flaky struct {
	store.ModelConfigStore
	broken atomic.Bool
}

func (s *flaky) ModelConfigCurrent(ctx context.Context) ([]store.ModelConfigRow, error) {
	if s.broken.Load() {
		return nil, errors.New("connection refused")
	}
	return s.ModelConfigStore.ModelConfigCurrent(ctx)
}

func TestManager_AStoreThatCannotBeRead(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.patch(t, store.ModelConfigTenant, "acme", `{"tiers":{"low":["sonnet"]}}`)
	st := &flaky{ModelConfigStore: f.st}
	st.broken.Store(true)
	m := NewManager(st, f.conf.Load)
	// Never read: which provider the tenant chose is unknown, so no run may go
	// to the operator's.
	if _, err := m.Effective(ctx, "acme"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("effective = %v, want ErrUnavailable", err)
	}
	st.broken.Store(false)
	if got := first(f.effective(t, m, "acme"), "low"); got != "sonnet" {
		t.Errorf("after the store is back acme runs on %s", got)
	}
	st.broken.Store(true)
	if err := m.Refresh(ctx); err == nil {
		t.Error("a failed refresh reported nothing")
	}
	if got := first(f.effective(t, m, "acme"), "low"); got != "sonnet" {
		t.Errorf("a failed refresh dropped what was held: %s", got)
	}
}

func TestManager_ADocumentThisVersionCannotReadStopsOnlyItsTenant(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	if _, err := f.st.ModelConfigAppend(ctx, store.ModelConfigRow{Scope: store.ModelConfigTenant, TenantID: "acme", Body: `{"from_the_future":1}`}, 0); err != nil {
		t.Fatal(err)
	}
	if err := f.st.ModelConfigPolicyPut(ctx, store.ModelConfigPolicyRow{TenantID: "beta", Body: `{"from_the_future":1}`}); err != nil {
		t.Fatal(err)
	}
	for tenant, ok := range map[string]bool{"acme": false, "beta": false, "gamma": true} {
		if _, err := f.m.Effective(ctx, tenant); (err == nil) != ok || err != nil && !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: %v", tenant, err)
		}
	}
}

// memBackplane delivers every publish to every subscriber.
type memBackplane struct {
	mu   sync.Mutex
	subs []chan coord.Event
}

func (b *memBackplane) Publish(_ context.Context, topic string, payload []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, ch := range b.subs {
		ch <- coord.Event{Topic: topic, Payload: payload}
	}
	return nil
}

func (b *memBackplane) Subscribe(context.Context, string) (<-chan coord.Event, error) {
	ch := make(chan coord.Event, 16)
	b.mu.Lock()
	b.subs = append(b.subs, ch)
	b.mu.Unlock()
	return ch, nil
}

func (b *memBackplane) Close() error { return nil }

func TestManager_AWriteOnOneReplicaReachesAnother(t *testing.T) {
	f := newFixture(t)
	peer := NewManager(f.st, f.conf.Load)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bp := &memBackplane{}
	for _, m := range []*Manager{f.m, peer} {
		if err := m.Subscribe(ctx, bp); err != nil {
			t.Fatal(err)
		}
	}
	_ = f.effective(t, peer, "acme")
	f.patch(t, store.ModelConfigTenant, "acme", `{"tiers":{"low":["sonnet"]}}`)
	deadline := time.Now().Add(20 * time.Second)
	for first(f.effective(t, peer, "acme"), "low") != "sonnet" {
		if time.Now().After(deadline) {
			t.Fatal("the peer still runs the old configuration")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Reads race with writes and reloads; run with -race.
func TestManager_ReadsDuringWritesSeeAWholeConfiguration(t *testing.T) {
	f := newFixture(t)
	f.patch(t, store.ModelConfigTenant, "acme", `{"tiers":{"low":["sonnet"],"middle":["sonnet"]}}`)
	done := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				e, err := f.m.Effective(context.Background(), "acme")
				if err != nil || first(e, "low") != first(e, "middle") {
					t.Errorf("half of a change is visible: %v, %v", e.Config.Tiers, err)
					return
				}
			}
		}()
	}
	for i := range 20 {
		m := []string{"cheap", "sonnet"}[i%2]
		f.patch(t, store.ModelConfigTenant, "acme", `{"tiers":{"low":["`+m+`"],"middle":["`+m+`"]}}`)
		f.conf.Store(base())
	}
	close(done)
	wg.Wait()
}
