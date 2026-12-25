package http

import (
	"context"
	"fmt"
	"sync"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/resolve"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// runKeys is whose stored keys a run may call with, which its resolution is
// judged by, and the ctx its calls record the keys they used on. nil is the
// operator's key for every provider.
type runKeys struct {
	// ctx carries the run identity and what its parent lent it, which decide
	// the credential a name resolves to.
	ctx                         context.Context
	tenantID, agentName, userID string
}

// SetCredHolder wires the lookup of whose key a run would send for a
// provider's key name (false is the operator's). Metadata only. Nil: every
// resolution is judged by the operator's key.
func (s *Server) SetCredHolder(fn func(ctx context.Context, tenantID, agentName, userID, name string) (scope, scopeID string, ok bool)) {
	s.credHolder = fn
}

// keyOwnerID is the resolver's owner string for a credential.
func keyOwnerID(tenantID, scope, scopeID string) string {
	return tenantID + "\x00" + scope + "\x00" + scopeID
}

// usedKeys records, by key name, whose key a run's drivers were given: the last
// of its own keys, or "" while it used only the operator's.
type usedKeys struct {
	mu    sync.Mutex
	owner map[string]string
	own   map[string]bool // the tenant's own providers it called, by id
}

func (u *usedKeys) calledOwn(id string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.own[id]
}

type usedKeysCtx struct{}

// withRunCredentials stamps the credential resolver onto a run's ctx and keeps
// what it answers. A stall or a rate limit has to be charged to the key the
// call was SENT with: looked up again once the call has failed, a credential
// deleted meanwhile reads as the operator's, and a tenant could cool a model
// for everyone by deleting its key during a call.
func (s *Server) withRunCredentials(ctx context.Context) context.Context {
	used := &usedKeys{owner: map[string]string{}, own: map[string]bool{}}
	ctx = context.WithValue(ctx, usedKeysCtx{}, used)
	if s.credResolver == nil {
		return ctx
	}
	return providers.WithCredentialResolver(ctx, func(ctx context.Context, name string) (providers.CredentialResolution, bool, error) {
		res, ok, err := s.credResolver(ctx, name)
		owner := ""
		if ok && res.Value != "" {
			owner = keyOwnerID(tools.RunIdentity(ctx).TenantID, res.Scope, res.ScopeID)
		}
		used.mu.Lock()
		// Calls of one run overlap (a turn, an app's call), so the last answer
		// may not be the failing call's. An own key is never replaced by the
		// operator's: a failure charged to the run's own key by mistake holds
		// back that key alone, one charged to the operator's holds back everyone.
		if owner != "" || used.owner[name] == "" {
			used.owner[name] = owner
		}
		used.mu.Unlock()
		return res, ok, err
	})
}

// usedKeyOwner is whose key k's run called provider with, "" for the
// operator's.
func (s *Server) usedKeyOwner(k *runKeys, provider string) string {
	if k == nil {
		return ""
	}
	used, ok := k.ctx.Value(usedKeysCtx{}).(*usedKeys)
	if ok && used.calledOwn(provider) {
		return resolve.OwnProviderOwner(k.tenantID)
	}
	if own := s.ownProviderOwner(k.ctx, k.tenantID, provider); own != "" {
		return own
	}
	if !ok {
		return ""
	}
	name := s.providerKeyName(provider)
	used.mu.Lock()
	defer used.mu.Unlock()
	return used.owner[name]
}

// keyOwner is whose key k's run would call provider with now, "" for the
// operator's.
func (s *Server) keyOwner(k *runKeys, provider string) string {
	name := s.providerKeyName(provider)
	if k == nil || name == "" {
		return ""
	}
	scope, scopeID, ok := s.credHolder(k.ctx, k.tenantID, k.agentName, k.userID, name)
	if !ok {
		return ""
	}
	return keyOwnerID(k.tenantID, scope, scopeID)
}

// providerKeyName is the env-var name of provider's key, "" for a keyless one.
func (s *Server) providerKeyName(provider string) string {
	p, err := s.providers.Get(provider)
	if err != nil {
		return ""
	}
	kp, ok := providers.As[providers.KeyedProvider](p)
	if !ok {
		return ""
	}
	return kp.KeyEnvName()
}

// offRunKeys is whose keys a call made with no run may use: the identity
// withOffRunCredentials stamped on ctx.
func offRunKeys(ctx context.Context) *runKeys {
	id := tools.RunIdentity(ctx)
	return &runKeys{ctx: ctx, tenantID: id.TenantID, userID: id.UserID}
}

// checkOwnKey refuses provider to a run without its own key for it when the
// operator has none either, before the run starts and with the answer a
// provider that is not configured gets.
func (s *Server) checkOwnKey(k *runKeys, provider string) error {
	if s.resolver == nil || !s.resolver.OwnKeyOnly(provider) || len(s.keyOwnersOf(k, provider)) > 0 {
		return nil
	}
	return s.notConfigured(provider)
}

func (s *Server) notConfigured(provider string) error {
	return fmt.Errorf("%w: %s provider not configured (set %s, or store a credential of that name)",
		runner.ErrUnknownProvider, provider, s.providerKeyName(provider))
}

// keyOwners fills resolve.AgentRequest.KeyOwners for req's candidates. Only
// providers with feedback held against them, or that need the run's own key,
// are looked up: for any other whose key it is decides nothing, and the common
// resolution reads no credential.
func (s *Server) keyOwners(k *runKeys, req resolve.AgentRequest) map[string]string {
	if req.PinProvider != "" {
		return s.keyOwnersOf(k, req.PinProvider)
	}
	cascade := s.resolver.Cascade(req)
	ids := make([]string, 0, len(cascade))
	for _, c := range cascade {
		ids = append(ids, c.Provider)
	}
	return s.keyOwnersOf(k, ids...)
}

func (s *Server) keyOwnersOf(k *runKeys, providerIDs ...string) map[string]string {
	var out map[string]string
	set := func(id, owner string) {
		if out == nil {
			out = map[string]string{}
		}
		out[id] = owner
	}
	seen := make(map[string]bool, len(providerIDs))
	for _, id := range providerIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		if k != nil {
			if own := s.ownProviderOwner(k.ctx, k.tenantID, id); own != "" {
				set(id, own)
				continue
			}
		}
		if s.credHolder == nil || !s.resolver.HasFeedback(id) && !s.resolver.OwnKeyDecides(id) {
			continue
		}
		if owner := s.keyOwner(k, id); owner != "" {
			set(id, owner)
		}
	}
	return out
}

// callerKeys is whose keys the caller's runs may use, nil for the operator's
// view.
func callerKeys(ctx context.Context, operatorView bool) *runKeys {
	p, ok := auth.PrincipalFromContext(ctx)
	if operatorView || !ok {
		return nil
	}
	return &runKeys{ctx: ctx, tenantID: p.TenantID, userID: p.Subject}
}

// callerKeyOwners is keyOwners for the caller's runs, so that a view expands a
// pattern to the model it picks on the key the run would use.
func (s *Server) callerKeyOwners(ctx context.Context, operatorView bool, req resolve.AgentRequest) map[string]string {
	keys := callerKeys(ctx, operatorView)
	if keys == nil {
		return nil
	}
	return s.keyOwners(keys, req)
}

// callerSnapshot is the availability matrix as the caller's runs meet it: with
// its own key's stalls and cooldowns where it holds a key for a provider.
// operatorView is the matrix as it is, for a caller that is not one tenant.
func (s *Server) callerSnapshot(ctx context.Context, operatorView bool) map[string]resolve.Availability {
	snap := s.resolver.Snapshot()
	keys := callerKeys(ctx, operatorView)
	if keys == nil {
		return snap
	}
	ids := make([]string, 0, len(snap))
	for id := range snap {
		ids = append(ids, id)
	}
	owners := s.keyOwnersOf(keys, ids...)
	if len(owners) == 0 {
		return snap
	}
	return s.resolver.SnapshotFor(owners)
}
