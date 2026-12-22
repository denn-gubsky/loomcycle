package http

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/resolve"
)

// runKeys is whose stored keys a run may call with: what a stall or a rate
// limit it meets is recorded under, and what its resolution is judged by. nil
// is the operator's key for every provider.
type runKeys struct {
	// ctx carries the run identity and what its parent lent it, which decide
	// the credential a name resolves to.
	ctx                         context.Context
	tenantID, agentName, userID string
}

// SetCredOwner wires the lookup of whose key a run sends for a provider's key
// name ("" is the operator's). Metadata only. Nil: every call is the
// operator's.
func (s *Server) SetCredOwner(fn func(ctx context.Context, tenantID, agentName, userID, name string) string) {
	s.credOwner = fn
}

// keyOwner is whose key k's run calls provider with, "" for the operator's.
func (s *Server) keyOwner(k *runKeys, provider string) string {
	if k == nil || s.credOwner == nil {
		return ""
	}
	p, err := s.providers.Get(provider)
	if err != nil {
		return ""
	}
	kp, ok := providers.As[providers.KeyedProvider](p)
	if !ok || kp.KeyEnvName() == "" {
		return ""
	}
	// Feedback arrives as a run ends too: the lookup must not die with it.
	return s.credOwner(context.WithoutCancel(k.ctx), k.tenantID, k.agentName, k.userID, kp.KeyEnvName())
}

// keyOwners fills resolve.AgentRequest.KeyOwners for req's candidates. Only
// providers with feedback held against them are looked up: with none, whose key
// it is decides nothing, and the common resolution reads no credential.
func (s *Server) keyOwners(k *runKeys, req resolve.AgentRequest) map[string]string {
	if s.credOwner == nil {
		return nil
	}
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
	seen := make(map[string]bool, len(providerIDs))
	for _, id := range providerIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		if !s.resolver.HasFeedback(id) {
			continue
		}
		if owner := s.keyOwner(k, id); owner != "" {
			if out == nil {
				out = map[string]string{}
			}
			out[id] = owner
		}
	}
	return out
}

// callerSnapshot is the availability matrix as the caller's runs meet it: with
// its own key's stalls and cooldowns where it holds a key for a provider.
// operatorView is the matrix as it is, for a caller that is not one tenant.
func (s *Server) callerSnapshot(ctx context.Context, operatorView bool) map[string]resolve.Availability {
	snap := s.resolver.Snapshot()
	p, ok := auth.PrincipalFromContext(ctx)
	if operatorView || !ok {
		return snap
	}
	ids := make([]string, 0, len(snap))
	for id := range snap {
		ids = append(ids, id)
	}
	owners := s.keyOwnersOf(&runKeys{ctx: ctx, tenantID: p.TenantID, userID: p.Subject}, ids...)
	if len(owners) == 0 {
		return snap
	}
	return s.resolver.SnapshotFor(owners)
}
