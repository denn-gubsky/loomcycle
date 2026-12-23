package modelconfig

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// CallInterval is how often one tenant may have the server call a provider
// from the configuration surfaces: a model test, or a provider's model list.
// Each is an outbound request a caller can repeat at no cost to itself.
const CallInterval = 10 * time.Second

// maxPaths bounds the entries one audit record names.
const maxPaths = 100

// Same reports whether the change leaves the stored document as it is.
func (c *Change) Same() bool { return c.Body == c.current.Body }

// Paths are the entries of the document the change touches ("models.writer",
// "user_tiers.free", "provider_priority"), sorted. An audit record names them.
func (c *Change) Paths() []string {
	var was, now map[string]any
	_ = json.Unmarshal([]byte(c.current.Body), &was) // a body no version here can read: every entry is new
	_ = json.Unmarshal([]byte(c.Body), &now)
	var out []string
	for _, k := range keysOf(was, now) {
		a, aMap := was[k].(map[string]any)
		b, bMap := now[k].(map[string]any)
		if !aMap && !bMap {
			if !reflect.DeepEqual(was[k], now[k]) {
				out = append(out, k)
			}
			continue
		}
		for _, name := range keysOf(a, b) {
			if !reflect.DeepEqual(a[name], b[name]) {
				out = append(out, k+"."+name)
			}
		}
	}
	slices.Sort(out)
	if len(out) > maxPaths {
		out = append(out[:maxPaths], "…")
	}
	return out
}

func keysOf(ms ...map[string]any) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range ms {
		for k := range m {
			if !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	return out
}

// Refuses says why the tenant's configuration may not name (provider, model),
// or "" when it may: what a test call or a model list is held to, so that
// neither reaches what the configuration itself could not.
func (e *Effective) Refuses(provider, model string) string {
	b := &builder{e: e, known: e.Config.KnownProviderIDs()}
	if msg := b.refusesProvider(provider, SourceTenant); msg != "" || model == "" || e.isOwn(provider) {
		return msg
	}
	return e.Policy.refuses(provider, model, "")
}

// CanRoute reports whether stored configuration may send an agent to provider
// under any policy: it is served by a model, not by code.
func CanRoute(c *config.Config, provider string) bool { return tenantMayUse(c, provider) }

// Inherited is what tenant's runs would resolve against without its own layer;
// without the deployment's, for an empty tenant.
func (m *Manager) Inherited(ctx context.Context, tenant string) (*Effective, error) {
	s, err := m.current(ctx)
	if err != nil {
		return nil, err
	}
	base := m.base()
	pol, err := s.policy(base, tenant)
	if err != nil {
		return nil, err
	}
	if tenant == "" {
		return Build(base, nil, nil, pol), nil
	}
	if s.deployment.err != nil {
		return nil, errors.Join(ErrUnavailable, s.deployment.err)
	}
	return Build(base, s.deployment.layer, nil, pol), nil
}

// Revision reads one revision of a layer; *store.ErrNotFound when it was never
// written or has left the history.
func (m *Manager) Revision(ctx context.Context, scope, tenant string, revision int64) (store.ModelConfigRow, error) {
	return m.st.ModelConfigGet(ctx, scope, tenant, revision)
}

// callLimiter spaces the outbound calls of one key.
type callLimiter struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// MayCall reports whether an outbound call may be made now for key, and counts
// it when it may.
func (m *Manager) MayCall(key string) bool { return m.calls.allow(key, time.Now()) }

func (l *callLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, t := range l.last { // old entries decide nothing, and tenants are many
		if now.Sub(t) >= CallInterval {
			delete(l.last, k)
		}
	}
	if _, waiting := l.last[key]; waiting {
		return false
	}
	if l.last == nil {
		l.last = map[string]time.Time{}
	}
	l.last[key] = now
	return true
}
