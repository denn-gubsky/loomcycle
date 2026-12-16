package lifecycle

import (
	"context"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// markRecheck is how long a page's admission trusts a subject's deletion
// mark lookup, as a member's facts are trusted (memberRecheck).
const markRecheck = memberRecheck

// markCacheMax bounds the entries one replica keeps.
const markCacheMax = 4096

// markCache keeps each subject's last deletion mark as an admission read
// it: only that lookup. The user row (disabled, an erasure's tombstone) is
// read fresh on every admission. Every deletion this replica takes part in
// (a user delete closing the user's pages, an erasure's account step) bumps
// the epoch, which drops every entry and keeps a lookup begun before it from
// storing what it read: no admission here serves a page on a mark lookup
// from before a deletion this replica can see. A mark written by another
// replica is seen within markRecheck.
type markCache struct {
	mu    sync.Mutex
	epoch uint64
	marks map[string]cachedMark
}

type cachedMark struct {
	at     time.Time
	marked bool
	readAt time.Time
}

// ownerGoneCached is ownerGone for a page's admission (liveExposure): the
// deletion mark read through the cache, the user row read fresh.
func (m *Manager) ownerGoneCached(ctx context.Context, e store.WorkspaceExposure) (bool, error) {
	return m.ownerGoneWith(ctx, e, m.cachedMark)
}

// cachedMark is UserLastDeletedAt, reused for up to markRecheck.
func (m *Manager) cachedMark(ctx context.Context, tenantID, subject string) (time.Time, bool, error) {
	key := tenantID + "\x00" + subject
	now := m.now()
	c := &m.marks
	c.mu.Lock()
	hit, ok := c.marks[key]
	epoch := c.epoch
	c.mu.Unlock()
	if ok && now.Sub(hit.readAt) < markRecheck && !now.Before(hit.readAt) {
		return hit.at, hit.marked, nil
	}
	at, marked, err := m.store.UserLastDeletedAt(ctx, tenantID, subject)
	if err != nil {
		return time.Time{}, false, err
	}
	c.mu.Lock()
	if c.epoch == epoch {
		if c.marks == nil || len(c.marks) >= markCacheMax {
			c.marks = map[string]cachedMark{}
		}
		c.marks[key] = cachedMark{at: at, marked: marked, readAt: now}
	}
	c.mu.Unlock()
	return at, marked, nil
}

// forgetMarks drops every cached mark lookup: a user of this replica's
// tenants is being deleted or erased now.
func (m *Manager) forgetMarks() {
	c := &m.marks
	c.mu.Lock()
	c.epoch++
	c.marks = nil
	c.mu.Unlock()
}
