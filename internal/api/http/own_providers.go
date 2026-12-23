package http

import (
	"context"
	"errors"
	"maps"
	"sync"

	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/resolve"
)

// OwnProviderBuilder makes the driver of a tenant's own provider (RFC IU §6):
// one that sends that tenant's key, and no other, to the address in p.
type OwnProviderBuilder func(tenant, id string, p modelconfig.OwnProvider) (providers.Provider, error)

// ownProviders holds the drivers built for tenants' own providers, so their
// connections are reused.
type ownProviders struct {
	build OwnProviderBuilder

	mu    sync.Mutex
	built map[string]map[string]builtProvider // tenant → id
}

type builtProvider struct {
	from modelconfig.OwnProvider
	p    providers.Provider
}

// SetOwnProviderBuilder wires the drivers of tenants' own providers. Without
// it a run that names one is refused.
func (s *Server) SetOwnProviderBuilder(build OwnProviderBuilder) { s.own.build = build }

// get is the driver of one entry, built again when the entry changed. all are
// the tenant's entries now: a driver kept for one that is gone is dropped.
func (o *ownProviders) get(tenant, id string, all map[string]modelconfig.OwnProvider) (providers.Provider, error) {
	if o.build == nil {
		return nil, errors.New("this server cannot call a tenant's own provider")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	mine := o.built[tenant]
	if b, ok := mine[id]; ok && b.from == all[id] {
		return b.p, nil
	}
	p, err := o.build(tenant, id, all[id])
	if err != nil {
		return nil, err
	}
	kept := map[string]builtProvider{id: {all[id], p}}
	for k, b := range mine {
		if k != id && b.from == all[k] {
			kept[k] = b
		}
	}
	if o.built == nil {
		o.built = map[string]map[string]builtProvider{}
	}
	o.built[tenant] = kept
	return p, nil
}

// providerFor is the driver tenant's calls to provider id go to: its own
// provider of that name, else the operator's. Every path that serves a tenant
// asks here (internal/archtest holds it): the operator's registry alone does
// not know a tenant's providers.
func (s *Server) providerFor(ctx context.Context, tenant, id string) (providers.Provider, error) {
	models, err := s.tenantModels(ctx, tenant)
	if err != nil {
		return nil, err
	}
	return s.providerIn(models, tenant, id)
}

// providerIn is providerFor under models, tenant's configuration.
func (s *Server) providerIn(models *modelconfig.Effective, tenant, id string) (providers.Provider, error) {
	_, own, err := models.Own(id)
	switch {
	case err != nil:
		return nil, invalidModels(err)
	case own:
		return s.own.get(tenant, id, models.OwnProviders())
	}
	return s.providers.Get(id)
}

// ownProviderOwner is the key owner of provider where it is tenant's own, else
// "" (resolve.OwnProviderOwner).
func (s *Server) ownProviderOwner(ctx context.Context, tenant, provider string) string {
	// Also asked once a run has ended, to say whose key its last call failed on.
	models, err := s.tenantModels(context.WithoutCancel(ctx), tenant)
	if err != nil {
		return "" // the call itself is refused for it
	}
	if _, own, err := models.Own(provider); err != nil || !own {
		return ""
	}
	return resolve.OwnProviderOwner(tenant)
}

// operatorsProvider reports whether id is one of the operator's: what the
// deployment-wide statistics are kept for.
func (s *Server) operatorsProvider(id string) bool {
	_, err := s.providers.Get(id)
	return err == nil
}

// withOwnProviders is snap with the providers of models that are tenant's own,
// as its runs meet them.
func (s *Server) withOwnProviders(snap map[string]resolve.Availability, tenant string, models *modelconfig.Effective) map[string]resolve.Availability {
	own := models.OwnProviders()
	if len(own) == 0 {
		return snap
	}
	owners := make(map[string]string, len(own))
	for id := range own {
		owners[id] = resolve.OwnProviderOwner(tenant)
	}
	seen := s.resolver.SnapshotFor(owners)
	out := maps.Clone(snap)
	for id := range own {
		out[id] = seen[id]
	}
	return out
}
