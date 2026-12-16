package lifecycle

import (
	"context"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// ownerRecheck is how long a page's admission trusts an owner check that
// found the owner there, as a member's facts are trusted (memberRecheck).
const ownerRecheck = memberRecheck

// ownerCacheMax bounds the entries one replica keeps.
const ownerCacheMax = 4096

// ownerCache keeps, per page, when its owner was last found there. Only a
// positive answer is kept: a gone owner closes the page at once. Every
// deletion this replica takes part in (a user delete closing the user's
// pages, an erasure) bumps the epoch, which drops every entry and keeps a
// check that began before it from storing what it read: a positive is never
// served past a deletion mark this replica can see. A mark written by
// another replica is seen within ownerRecheck.
type ownerCache struct {
	mu    sync.Mutex
	epoch uint64
	at    map[string]time.Time
}

func ownerCacheKey(e store.WorkspaceExposure) string {
	return e.TenantID + "\x00" + e.UserID + "\x00" + e.ID + "\x00" + e.RunID
}

// ownerGoneCached is ownerGone for a page's admission (liveExposure),
// reusing a positive answer for up to ownerRecheck.
func (m *Manager) ownerGoneCached(ctx context.Context, e store.WorkspaceExposure) (bool, error) {
	key := ownerCacheKey(e)
	now := m.now()
	c := &m.owners
	c.mu.Lock()
	at, ok := c.at[key]
	epoch := c.epoch
	c.mu.Unlock()
	if ok && now.Sub(at) < ownerRecheck && !now.Before(at) {
		return false, nil
	}
	gone, err := m.ownerGone(ctx, e)
	if err != nil || gone {
		return gone, err
	}
	c.mu.Lock()
	if c.epoch == epoch {
		if c.at == nil || len(c.at) >= ownerCacheMax {
			c.at = map[string]time.Time{}
		}
		c.at[key] = now
	}
	c.mu.Unlock()
	return false, nil
}

// forgetOwners drops every cached owner check: a user of this replica's
// tenants is being deleted or erased now.
func (m *Manager) forgetOwners() {
	c := &m.owners
	c.mu.Lock()
	c.epoch++
	c.at = nil
	c.mu.Unlock()
}
