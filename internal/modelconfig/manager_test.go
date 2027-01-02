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
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

type fixture struct {
	st   store.Store
	conf atomic.Pointer[config.Config]
	m    *Manager
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := teststore.Open(t, t.TempDir()+"/mc.db")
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
	} else if strings.Contains(err.Error(), "refused") {
		t.Errorf("the refusal gives the store's own error: %v", err)
	}
	st.broken.Store(false)
	// Within failureHold the failure answers for the runs behind it.
	if _, err := m.Effective(ctx, "acme"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("right after the failure: %v, want ErrUnavailable", err)
	} else if strings.Contains(err.Error(), "refused") {
		t.Errorf("the refusal gives the store's own error: %v", err)
	}
	m.failedAt = m.failedAt.Add(-failureHold)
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

func TestManager_ARefreshThatFindsNothingNewKeepsTheMergedConfiguration(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.patch(t, store.ModelConfigTenant, "acme", `{"tiers":{"low":["sonnet"]}}`)
	acme, beta := f.effective(t, f.m, "acme"), f.effective(t, f.m, "beta")
	if err := f.m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if f.effective(t, f.m, "acme") != acme || f.effective(t, f.m, "beta") != beta {
		t.Error("a refresh that read the same rows built every tenant's configuration again")
	}
	// Each kind of change is seen: a new layer, a new revision, a policy.
	peer := NewManager(f.st, f.conf.Load)
	for name, change := range map[string]func(){
		"a deployment layer": func() {
			if _, err := f.st.ModelConfigAppend(ctx, store.ModelConfigRow{Scope: store.ModelConfigDeployment, Body: `{"tiers":{"high":["cheap"]}}`}, 0); err != nil {
				t.Fatal(err)
			}
		},
		"a revision": func() {
			if _, err := f.st.ModelConfigAppend(ctx, store.ModelConfigRow{Scope: store.ModelConfigTenant, TenantID: "acme", Body: `{"tiers":{"low":["cheap"]}}`}, 1); err != nil {
				t.Fatal(err)
			}
		},
		"a policy": func() {
			if err := f.st.ModelConfigPolicyPut(ctx, store.ModelConfigPolicyRow{TenantID: "acme", Body: `{"operator_key":"deny"}`}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		was := f.effective(t, peer, "acme")
		change()
		if err := peer.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		if f.effective(t, peer, "acme") == was {
			t.Errorf("%s was not seen", name)
		}
	}
}

// gated holds each read of the layers after it has its rows.
type gated struct {
	store.ModelConfigStore
	read, release chan struct{}
}

func (s *gated) ModelConfigCurrent(ctx context.Context) ([]store.ModelConfigRow, error) {
	rows, err := s.ModelConfigStore.ModelConfigCurrent(ctx)
	s.read <- struct{}{}
	<-s.release
	return rows, err
}

func TestManager_AnOlderReadDoesNotReplaceANewerOne(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	g := &gated{ModelConfigStore: f.st, read: make(chan struct{}, 4), release: make(chan struct{})}
	m := NewManager(g, f.conf.Load)
	older, newer := make(chan error, 1), make(chan error, 1)
	go func() { older <- m.Refresh(ctx) }()
	<-g.read // it has its rows: none
	f.patch(t, store.ModelConfigTenant, "acme", `{"tiers":{"low":["sonnet"]}}`)

	// A run that waits behind it still ends at its own deadline.
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := m.Effective(short, "acme"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("a run past its deadline: %v", err)
	}

	go func() { newer <- m.Refresh(ctx) }()
	select {
	case <-g.read:
		t.Error("a second refresh read while the first had not finished: the first can then replace it")
	case <-time.After(50 * time.Millisecond):
	}
	close(g.release)
	if err := errors.Join(<-older, <-newer); err != nil {
		t.Fatal(err)
	}
	if got := first(f.effective(t, m, "acme"), "low"); got != "sonnet" {
		t.Errorf("acme runs on %s, the configuration of before its change", got)
	}
}

func TestManager_AppliedOutlivesItsCaller(t *testing.T) {
	f := newFixture(t)
	_ = f.effective(t, f.m, "acme")
	if _, err := f.st.ModelConfigAppend(context.Background(), store.ModelConfigRow{Scope: store.ModelConfigTenant, TenantID: "acme", Body: `{"tiers":{"low":["sonnet"]}}`}, 0); err != nil {
		t.Fatal(err)
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	f.m.Applied(gone)
	if got := first(f.effective(t, f.m, "acme"), "low"); got != "sonnet" {
		t.Errorf("a stored change was not applied once its caller left: %s", got)
	}
}

func TestManager_AChangeIsCheckedAgainstWhatIsStoredNow(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	stale := NewManager(f.st, f.conf.Load)
	_ = f.effective(t, stale, "acme")
	f.patch(t, store.ModelConfigDeployment, "", `{"hide":{"models":["sonnet"]},"tiers":{"middle":["cheap"]}}`)
	if _, err := stale.PlanPatch(ctx, store.ModelConfigTenant, "acme", []byte(`{"tiers":{"low":["sonnet"]}}`)); !errors.Is(err, ErrInvalidLayer) {
		t.Errorf("a tenant list of an alias the deployment hides: %v", err)
	}
	if err := f.st.ModelConfigPolicyPut(ctx, store.ModelConfigPolicyRow{TenantID: "acme", Body: `{"providers":["anthropic"]}`}); err != nil {
		t.Fatal(err)
	}
	if _, err := stale.PlanPatch(ctx, store.ModelConfigTenant, "acme", []byte(`{"tiers":{"low":["cheap"]}}`)); !errors.Is(err, ErrInvalidLayer) {
		t.Errorf("a tenant list the policy refuses: %v", err)
	}
	// And a deployment change against a tenant layer this replica never saw.
	f.patch(t, store.ModelConfigTenant, "beta", `{"tiers":{"low":["cheap"]}}`)
	c, err := stale.PlanPatch(ctx, store.ModelConfigDeployment, "", []byte(`{"hide":{"models":["sonnet","cheap"]},"tiers":{"low":[{"provider":"openai","model":"m"}],"middle":[{"provider":"openai","model":"m"}]},"user_tiers":{"free":{"tiers":{"middle":[{"provider":"openai","model":"m"}],"high":[{"provider":"openai","model":"m"}]}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Broken["beta"]) == 0 {
		t.Error("the tenant it breaks is not named")
	}
}

func TestManager_AnUnreadableDocumentIsNotTheWritersMistake(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	for scope, tenant := range map[string]string{store.ModelConfigDeployment: "", store.ModelConfigTenant: "acme"} {
		if _, err := f.st.ModelConfigAppend(ctx, store.ModelConfigRow{Scope: scope, TenantID: tenant, Body: `{"from_the_future":1}`}, 0); err != nil {
			t.Fatal(err)
		}
	}
	patch := []byte(`{"tiers":{"low":["sonnet"]}}`)
	if _, err := f.m.Effective(ctx, "beta"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("a run under an unreadable deployment layer: %v", err)
	}
	for scope, tenant := range map[string]string{store.ModelConfigDeployment: "", store.ModelConfigTenant: "beta"} {
		if _, err := f.m.PlanPatch(ctx, scope, tenant, patch); !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrInvalidLayer) {
			t.Errorf("a change of the %s configuration: %v, want ErrUnavailable", scope, err)
		}
	}
	// Taking it away is the way out.
	c, err := f.m.PlanDelete(ctx, store.ModelConfigDeployment, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Commit(ctx, c, "ops"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.PlanPatch(ctx, store.ModelConfigTenant, "acme", patch); !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrInvalidLayer) {
		t.Errorf("a change over acme's unreadable document: %v, want ErrUnavailable", err)
	}
}

func TestManager_OnlyARealChangeIsStored(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	r := f.patch(t, store.ModelConfigTenant, "acme", `{"tiers":{"low":["sonnet"]}}`)
	if again := f.patch(t, store.ModelConfigTenant, "acme", `{"tiers":{"low":["sonnet"]}}`); again.Revision != r.Revision {
		t.Errorf("the same document became revision %d", again.Revision)
	}
	c, err := f.m.PlanDelete(ctx, store.ModelConfigTenant, "beta")
	if err != nil {
		t.Fatal(err)
	}
	if none, err := f.m.Commit(ctx, c, "ops"); err != nil || none.Revision != 0 {
		t.Errorf("removing a layer that was never set stored revision %d, %v", none.Revision, err)
	}
	for _, rev := range []int64{0, -1} {
		if _, err := f.m.PlanRestore(ctx, store.ModelConfigTenant, "acme", rev); !errors.Is(err, ErrInvalidLayer) {
			t.Errorf("restore of revision %d: %v", rev, err)
		}
	}
}

// lostAck stores a write and then reports that it failed.
type lostAck struct{ store.ModelConfigStore }

func (s lostAck) ModelConfigAppend(ctx context.Context, r store.ModelConfigRow, base int64) (store.ModelConfigRow, error) {
	if _, err := s.ModelConfigStore.ModelConfigAppend(ctx, r, base); err != nil {
		return store.ModelConfigRow{}, err
	}
	return store.ModelConfigRow{}, errors.New("connection reset")
}

func (s lostAck) ModelConfigPolicyPut(ctx context.Context, r store.ModelConfigPolicyRow) error {
	_ = s.ModelConfigStore.ModelConfigPolicyPut(ctx, r)
	return errors.New("connection reset")
}

func TestManager_AWriteWhoseAnswerWasLostIsStillApplied(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	m := NewManager(lostAck{f.st}, f.conf.Load)
	_ = f.effective(t, m, "acme")
	c, err := m.PlanPatch(ctx, store.ModelConfigTenant, "acme", []byte(`{"tiers":{"low":["sonnet"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Commit(ctx, c, "ops"); err == nil {
		t.Fatal("the error was swallowed")
	}
	if got := first(f.effective(t, m, "acme"), "low"); got != "sonnet" {
		t.Errorf("acme runs on %s while the store holds its change", got)
	}
	if err := m.SetPolicy(ctx, "acme", []byte(`{"operator_key":"deny"}`), "ops"); err == nil {
		t.Fatal("the error was swallowed")
	}
	if got := f.effective(t, m, "acme").Policy.OperatorKey; got != OperatorKeyDeny {
		t.Errorf("operator key %s while the store denies it", got)
	}
}

func TestManager_APolicyTakenAwayLeavesItsMark(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	if err := f.m.SetPolicy(ctx, "acme", nil, "ops"); err != nil {
		t.Fatal(err)
	}
	if list, _ := f.st.ModelConfigPolicyList(ctx); len(list) != 0 {
		t.Errorf("removing no policy stored %+v", list)
	}
	for _, body := range [][]byte{[]byte(`{"self_service":false}`), nil} {
		if err := f.m.SetPolicy(ctx, "acme", body, "ops"); err != nil {
			t.Fatal(err)
		}
	}
	if p, err := f.m.StoredPolicy(ctx, "acme"); p != nil || err != nil {
		t.Errorf("stored policy = %+v, %v; want none", p, err)
	}
	if !f.effective(t, f.m, "acme").Policy.SelfService {
		t.Error("the removed policy still applies")
	}
	// The row a snapshot restore looks for.
	if r, err := f.st.ModelConfigPolicyGet(ctx, "acme"); err != nil || r.Body != "{}" {
		t.Errorf("row = %+v, %v", r, err)
	}
}
