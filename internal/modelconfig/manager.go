package modelconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// InvalidateTopic is the backplane channel a write is announced on, so every
// replica re-reads the stored configuration.
const InvalidateTopic = "loomcycle.model_config_changed"

// RefreshInterval is how often each replica re-reads the stored configuration,
// which makes up for a lost announcement.
const RefreshInterval = time.Minute

// ErrUnavailable means a tenant's stored configuration is not known here: the
// store could not be read, or it holds a document this version cannot. The
// run is refused rather than sent to the operator's models. The tenant may
// have chosen its provider for a reason the operator's default does not meet.
var ErrUnavailable = errors.New("the model configuration is not available")

// Manager holds one replica's copy of the stored layers and policies, and the
// merged configuration of each tenant that asked for one.
type Manager struct {
	st   store.ModelConfigStore
	base func() *config.Config

	bpMu sync.Mutex
	bp   coord.Backplane

	// refreshMu serialises Refresh from its read to its swap, so an older
	// read never replaces a newer one: a write's own refresh starts after it.
	refreshMu sync.Mutex

	mu     sync.RWMutex
	stored *stored // nil until the first successful refresh
	// built is the merged configuration by tenant, for this stored and base.
	built     map[string]*Effective
	builtBase *config.Config
	builtFrom *stored
}

type stored struct {
	deployment held
	tenants    map[string]held
	policies   map[string]heldPolicy
}

type held struct {
	row   store.ModelConfigRow
	layer *Layer
	err   error
}

type heldPolicy struct {
	row    store.ModelConfigPolicyRow
	policy config.ModelTenantPolicy
	err    error
}

// NewManager builds a Manager over the store. base returns the operator's
// running config, which a reload replaces.
func NewManager(st store.ModelConfigStore, base func() *config.Config) *Manager {
	return &Manager{st: st, base: base}
}

// Refresh re-reads every layer and policy. On an error the copy held stays.
func (m *Manager) Refresh(ctx context.Context) error {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	rows, err := m.st.ModelConfigCurrent(ctx)
	if err != nil {
		return fmt.Errorf("model configuration: %w", err)
	}
	policies, err := m.st.ModelConfigPolicyList(ctx)
	if err != nil {
		return fmt.Errorf("model configuration: %w", err)
	}
	s := &stored{tenants: map[string]held{}, policies: map[string]heldPolicy{}}
	for _, r := range rows {
		h := held{row: r}
		if h.layer, h.err = Decode([]byte(r.Body)); h.err != nil {
			slog.Error("model configuration: a stored document cannot be read; the runs it applies to are refused",
				"scope", r.Scope, "tenant", r.TenantID, "revision", r.Revision, "err", h.err)
		}
		if r.Scope == store.ModelConfigDeployment {
			s.deployment = h
		} else {
			s.tenants[r.TenantID] = h
		}
	}
	for _, r := range policies {
		h := heldPolicy{row: r}
		if h.policy, _, h.err = DecodePolicy([]byte(r.Body)); h.err != nil {
			slog.Error("model configuration: a stored tenant policy cannot be read; the tenant's runs are refused", "tenant", r.TenantID, "err", h.err)
		}
		s.policies[r.TenantID] = h
	}
	m.mu.Lock()
	m.stored = s
	m.mu.Unlock()
	return nil
}

// current returns the held copy, reading the store first when nothing has been
// read yet: a boot that could not reach the store recovers on the next run.
func (m *Manager) current(ctx context.Context) (*stored, error) {
	m.mu.RLock()
	s := m.stored
	m.mu.RUnlock()
	if s != nil {
		return s, nil
	}
	if err := m.Refresh(ctx); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.stored, nil
}

// Effective is the configuration tenant's runs resolve against now. The
// result is shared and must not be modified.
func (m *Manager) Effective(ctx context.Context, tenant string) (*Effective, error) {
	s, err := m.current(ctx)
	if err != nil {
		return nil, err
	}
	base := m.base()
	m.mu.RLock()
	if m.builtBase == base && m.builtFrom == s {
		if e := m.built[tenant]; e != nil {
			m.mu.RUnlock()
			return e, nil
		}
	}
	m.mu.RUnlock()

	pol, err := s.policy(base, tenant)
	if err != nil {
		return nil, err
	}
	dep, ten := s.deployment, s.tenants[tenant]
	for _, h := range []held{dep, ten} {
		if h.err != nil {
			return nil, fmt.Errorf("%w: the stored %s configuration (revision %d) cannot be read by this version: %v",
				ErrUnavailable, h.row.Scope, h.row.Revision, h.err)
		}
	}
	e := Build(base, dep.layer, ten.layer, pol)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.builtBase != base || m.builtFrom != s {
		if m.stored != s {
			return e, nil // replaced meanwhile: right for this run, not worth keeping
		}
		m.built, m.builtBase, m.builtFrom = map[string]*Effective{}, base, s
	}
	m.built[tenant] = e
	return e, nil
}

// policy is tenant's: the built-in defaults, the operator's YAML, then what an
// admin stored for it.
func (s *stored) policy(base *config.Config, tenant string) (Policy, error) {
	p := DefaultPolicy().With(base.ModelConfig.TenantPolicy)
	h := s.policies[tenant]
	if h.err != nil {
		return Policy{}, fmt.Errorf("%w: the policy stored for this tenant cannot be read by this version: %v", ErrUnavailable, h.err)
	}
	return p.With(h.policy), nil
}

// Policy is what tenant may change.
func (m *Manager) Policy(ctx context.Context, tenant string) (Policy, error) {
	s, err := m.current(ctx)
	if err != nil {
		return Policy{}, err
	}
	return s.policy(m.base(), tenant)
}

// TenantProblems are the problems each tenant's own layer has under base (the
// running config when nil) and deployment (the stored layer when nil): what a
// change of the operator's would break. Tenants without any are left out.
func (m *Manager) TenantProblems(ctx context.Context, base *config.Config, deployment *Layer) (map[string][]Problem, error) {
	s, err := m.current(ctx)
	if err != nil {
		return nil, err
	}
	if base == nil {
		base = m.base()
	}
	if deployment == nil {
		deployment = s.deployment.layer
	}
	out := map[string][]Problem{}
	for t, h := range s.tenants {
		if h.err != nil || h.layer.Empty() {
			continue
		}
		pol, err := s.policy(base, t)
		if err != nil {
			continue
		}
		if p := Caused(Build(base, deployment, h.layer, pol), Build(base, deployment, nil, pol)); len(p) > 0 {
			out[t] = p
		}
	}
	return out, nil
}

// InvalidError is a change that would leave entries that cannot work.
type InvalidError struct{ Problems []Problem }

func (e *InvalidError) Error() string {
	if len(e.Problems) == 0 {
		return ErrInvalidLayer.Error()
	}
	msg := e.Problems[0].Error()
	if n := len(e.Problems) - 1; n > 0 {
		msg += fmt.Sprintf(" (and %d more)", n)
	}
	return msg
}

func (e *InvalidError) Unwrap() error { return ErrInvalidLayer }

// Change is a checked change that has not been stored.
type Change struct {
	Scope    string
	TenantID string
	// Base is the revision it was made from.
	Base   int64
	Action string
	Body   string
	// Before and After are the configuration of TenantID (of a tenant with no
	// layer, for the deployment's) without and with the change.
	Before, After *Effective
	// Broken are the tenants whose own layer the change breaks (deployment
	// changes only).
	Broken map[string][]Problem
}

// PlanPatch checks a merge patch against the layer's current revision.
func (m *Manager) PlanPatch(ctx context.Context, scope, tenant string, patch []byte) (*Change, error) {
	cur, err := m.row(ctx, scope, tenant, 0)
	if err != nil {
		return nil, err
	}
	l, body, err := Patch([]byte(cur.Body), patch)
	if err != nil {
		return nil, err
	}
	return m.plan(ctx, scope, tenant, cur.Revision, "update", l, body)
}

// PlanDelete is the change that takes the whole layer away.
func (m *Manager) PlanDelete(ctx context.Context, scope, tenant string) (*Change, error) {
	cur, err := m.row(ctx, scope, tenant, 0)
	if err != nil {
		return nil, err
	}
	return m.plan(ctx, scope, tenant, cur.Revision, "delete", &Layer{}, []byte("{}"))
}

// PlanRestore is the change that makes an earlier revision the current one. It
// is checked like any other: what that revision names may be gone.
func (m *Manager) PlanRestore(ctx context.Context, scope, tenant string, revision int64) (*Change, error) {
	cur, err := m.row(ctx, scope, tenant, 0)
	if err != nil {
		return nil, err
	}
	old, err := m.st.ModelConfigGet(ctx, scope, tenant, revision)
	if err != nil {
		return nil, err
	}
	l, err := Decode([]byte(old.Body))
	if err != nil {
		return nil, err
	}
	return m.plan(ctx, scope, tenant, cur.Revision, "restore", l, []byte(old.Body))
}

// row reads a revision from the store, not from the copy held here, which may
// be up to a minute old. A layer that was never set is revision 0.
func (m *Manager) row(ctx context.Context, scope, tenant string, revision int64) (store.ModelConfigRow, error) {
	r, err := m.st.ModelConfigGet(ctx, scope, tenant, revision)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return store.ModelConfigRow{Scope: scope, TenantID: tenant, Body: "{}"}, nil
	}
	return r, err
}

func (m *Manager) plan(ctx context.Context, scope, tenant string, base int64, action string, l *Layer, body []byte) (*Change, error) {
	if len(body) > MaxLayerBytes {
		return nil, fmt.Errorf("%w: the document would be %d bytes, and the limit is %d", ErrInvalidLayer, len(body), MaxLayerBytes)
	}
	// Both layers are read here, so a change is checked against what is stored
	// now and not against this replica's copy.
	if err := m.Refresh(ctx); err != nil {
		return nil, err
	}
	s, err := m.current(ctx)
	if err != nil {
		return nil, err
	}
	cfg := m.base()
	pol, err := s.policy(cfg, tenant)
	if err != nil && scope == store.ModelConfigTenant {
		return nil, err
	}
	c := &Change{Scope: scope, TenantID: tenant, Base: base, Action: action, Body: string(body)}
	var without *Effective
	if scope == store.ModelConfigDeployment {
		c.Before, c.After = Build(cfg, s.deployment.layer, nil, pol), Build(cfg, l, nil, pol)
		without = Build(cfg, nil, nil, pol)
	} else {
		if s.deployment.err != nil {
			return nil, fmt.Errorf("%w: the deployment's stored configuration cannot be read by this version: %v", ErrUnavailable, s.deployment.err)
		}
		c.Before, c.After = Build(cfg, s.deployment.layer, s.tenants[tenant].layer, pol), Build(cfg, s.deployment.layer, l, pol)
		without = Build(cfg, s.deployment.layer, nil, pol)
	}
	// Only what this change breaks: a layer the operator's later change broke
	// must still be editable one entry at a time.
	var broke []Problem
	for _, p := range Caused(c.After, without) {
		if c.Before.problems[p.Path] != p.Message {
			broke = append(broke, p)
		}
	}
	if len(broke) > 0 {
		return nil, &InvalidError{Problems: broke}
	}
	if scope == store.ModelConfigDeployment {
		now, err := m.TenantProblems(ctx, cfg, nil)
		if err != nil {
			return nil, err
		}
		then, err := m.TenantProblems(ctx, cfg, l)
		if err != nil {
			return nil, err
		}
		c.Broken = map[string][]Problem{}
		for t, ps := range then {
			for _, p := range ps {
				if !slices.Contains(now[t], p) {
					c.Broken[t] = append(c.Broken[t], p)
				}
			}
		}
	}
	return c, nil
}

// Commit stores a planned change, applies it here and announces it.
// *store.ErrConflict when the layer moved on since it was planned.
func (m *Manager) Commit(ctx context.Context, c *Change, by string) (store.ModelConfigRow, error) {
	row, err := m.st.ModelConfigAppend(ctx, store.ModelConfigRow{
		Scope: c.Scope, TenantID: c.TenantID, Body: c.Body, Action: c.Action, CreatedBy: by,
	}, c.Base)
	if err != nil {
		return store.ModelConfigRow{}, err
	}
	m.Applied(ctx)
	return row, nil
}

// SetPolicy stores what tenant may change, or takes its policy away when body
// is nil, and applies it.
func (m *Manager) SetPolicy(ctx context.Context, tenant string, body []byte, by string) error {
	if body == nil {
		if _, err := m.st.ModelConfigPolicyDelete(ctx, tenant); err != nil {
			return err
		}
	} else {
		_, canonical, err := DecodePolicy(body)
		if err != nil {
			return err
		}
		if err := m.st.ModelConfigPolicyPut(ctx, store.ModelConfigPolicyRow{TenantID: tenant, Body: string(canonical), UpdatedBy: by}); err != nil {
			return err
		}
	}
	m.Applied(ctx)
	return nil
}

// Layer is the stored document of one layer and its revision (0 and "{}" for
// none).
func (m *Manager) Layer(ctx context.Context, scope, tenant string) (store.ModelConfigRow, error) {
	return m.row(ctx, scope, tenant, 0)
}

// Revisions is a layer's history, newest first.
func (m *Manager) Revisions(ctx context.Context, scope, tenant string) ([]store.ModelConfigRow, error) {
	return m.st.ModelConfigRevisions(ctx, scope, tenant)
}

// StoredPolicy is the policy an admin stored for tenant, nil when none.
func (m *Manager) StoredPolicy(ctx context.Context, tenant string) (*store.ModelConfigPolicyRow, error) {
	r, err := m.st.ModelConfigPolicyGet(ctx, tenant)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Applied re-reads the store and tells the other replicas to: after a write
// here, or after a snapshot restore wrote rows.
func (m *Manager) Applied(ctx context.Context) {
	// The write is stored: a caller that goes away must not leave the
	// replicas on the old configuration.
	ctx = context.WithoutCancel(ctx)
	if err := m.Refresh(ctx); err != nil {
		slog.ErrorContext(ctx, "model configuration: a change is stored but could not be read back; it applies at the next refresh", "err", err)
	}
	m.bpMu.Lock()
	bp := m.bp
	m.bpMu.Unlock()
	if bp == nil {
		return
	}
	payload, _ := json.Marshal(struct{}{})
	if err := bp.Publish(ctx, InvalidateTopic, payload); err != nil {
		slog.WarnContext(ctx, "model configuration: announcing a change failed; the other replicas apply it at their next refresh", "err", err)
	}
}

// Subscribe announces writes on bp and re-reads the store when a peer reports
// one. It returns once subscribed; the listener stops with ctx.
func (m *Manager) Subscribe(ctx context.Context, bp coord.Backplane) error {
	ch, err := bp.Subscribe(ctx, InvalidateTopic)
	if err != nil {
		return err
	}
	m.bpMu.Lock()
	m.bp = bp
	m.bpMu.Unlock()
	safego.Go(ctx, "modelconfig.backplane_listener", func() {
		for range ch {
			safego.Run(ctx, "modelconfig.backplane_listener", func() { m.refreshLogged(ctx) })
		}
	})
	return nil
}

// Run refreshes every RefreshInterval until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(RefreshInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			safego.Run(ctx, "modelconfig.refresh", func() { m.refreshLogged(ctx) })
		}
	}
}

func (m *Manager) refreshLogged(ctx context.Context) {
	if err := m.Refresh(ctx); err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "model configuration: refresh failed; keeping the configuration held", "err", err)
	}
}
