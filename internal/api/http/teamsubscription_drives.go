package http

import (
	"context"
	"sync"
)

// At most this many subscribed walks run at once on a replica, and half as
// many of one tenant's. A walk may wait for a person for as long as it takes,
// so without the second bound one tenant's walks could hold every place.
//
// Small on purpose: without `cluster.session_lock: lease`, each walk in a
// cluster pins a database connection until it ends (coord.AdvisoryLock).
const (
	maxSubscribedWalks          = 4
	maxSubscribedWalksPerTenant = maxSubscribedWalks / 2
)

// subscriptionDrives is what this replica's sweeps share: which teams are
// being driven, and the places their walks take. The zero value works, for the
// same reason subscriptionBackoff's does.
type subscriptionDrives struct {
	// listing is held while a sweep looks for work, so ticks that overlap a
	// slow store do not pile up behind it.
	listing sync.Mutex

	mu      sync.Mutex
	teams   map[string]bool          // driven or waiting for a place, by team
	places  chan struct{}            // every walk's
	tenants map[string]chan struct{} // one tenant's
}

// claim reports whether the team is free to drive, and marks it driven until
// done. Keyed by name, not version: a team promoted again while its walk runs
// waits for that walk.
func (d *subscriptionDrives) claim(sub teamSubscription) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	key := sub.TenantID + "\x00" + sub.Name
	if d.teams[key] {
		return false
	}
	if d.teams == nil {
		d.teams = map[string]bool{}
	}
	d.teams[key] = true
	return true
}

func (d *subscriptionDrives) done(sub teamSubscription) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.teams, sub.TenantID+"\x00"+sub.Name)
}

// place waits for a place for one of tenant's walks: the tenant's first, so a
// tenant at its bound takes none of the others' while it waits. ok is false
// when ctx ended first.
func (d *subscriptionDrives) place(ctx context.Context, tenant string) (release func(), ok bool) {
	d.mu.Lock()
	if d.places == nil {
		d.places, d.tenants = make(chan struct{}, maxSubscribedWalks), map[string]chan struct{}{}
	}
	all, own := d.places, d.tenants[tenant]
	if own == nil {
		own = make(chan struct{}, maxSubscribedWalksPerTenant)
		d.tenants[tenant] = own
	}
	d.mu.Unlock()
	select {
	case own <- struct{}{}:
	case <-ctx.Done():
		return nil, false
	}
	select {
	case all <- struct{}{}:
		return func() { <-all; <-own }, true
	case <-ctx.Done():
		<-own
		return nil, false
	}
}
