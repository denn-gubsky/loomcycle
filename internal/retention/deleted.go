package retention

// deleted.go — the sweep of deleted documents and chunks (RFC HW §3.4).
//
// A caller's delete_document / delete_chunk keeps the rows, marked deleted, so a
// restore can bring them back. This sweep removes them for good once the
// window (storage.deleted_retention_days) has passed.
//
// ON BY DEFAULT, unlike this package's other families: it removes only what a
// caller already asked to delete, and keeping deleted data forever is its own
// risk. So it is its own runner, started whenever the Document tool and SQL
// Memory are wired, and does not wait for retention.enabled. One replica per
// cluster runs a tick, under its own advisory lock.

import (
	"context"
	"log/slog"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// DeletedPurger removes deleted documents and chunk subtrees of one scope whose
// deleted_at is before cutoff, at most limit, re-reading each candidate inside
// its deleting transaction. Implemented by the Document tool, which owns the
// cascade.
type DeletedPurger interface {
	PurgeDeleted(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, cutoff int64, limit int) (int, error)
}

// PreviousPurger removes the previous Memory values (RFC HW §3.5) set aside
// before cutoff, and expired ones, at most limit. The store satisfies it.
type PreviousPurger interface {
	MemoryPreviousSweep(ctx context.Context, cutoff time.Time, limit int) (int, error)
}

// ScopeLister lists the SQL Memory scopes. *sqlmem.Manager satisfies it.
type ScopeLister interface {
	ListScopes(ctx context.Context) ([]sqlmem.ScopeKey, error)
}

// DeletedConfig tunes the deleted sweep. Zero values take the defaults.
type DeletedConfig struct {
	// Interval between ticks. Default 1h.
	Interval time.Duration
	// Window is how long a deleted row stays restorable. Required: the
	// caller passes config's StorageConfig.DeletedRetention().
	Window time.Duration
	// PerPass bounds the documents and subtrees removed in one tick, across
	// every scope. Default 500.
	PerPass int
	Purger  DeletedPurger
	Scopes  ScopeLister
	// Previous, when set, also removes previous Memory values past the same
	// window, within the same pass bound. It needs no Purger: Memory keeps
	// previous values without SQL Memory.
	Previous PreviousPurger
	// AdvisoryLock, when set, lets one replica per cluster run a tick.
	AdvisoryLock    AdvisoryLocker
	AdvisoryLockKey int64
	Logger          *slog.Logger
	Now             func() time.Time
}

// DeletedSweeper removes deleted documents past their window.
type DeletedSweeper struct {
	cfg DeletedConfig
}

const (
	defaultDeletedPerPass = 500
	deletedTickTimeout    = 5 * time.Minute
)

// NewDeletedSweeper builds the sweeper; Run drives it.
func NewDeletedSweeper(cfg DeletedConfig) *DeletedSweeper {
	if cfg.Interval <= 0 {
		cfg.Interval = defaultInterval
	}
	if cfg.PerPass <= 0 {
		cfg.PerPass = defaultDeletedPerPass
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &DeletedSweeper{cfg: cfg}
}

// Run ticks until ctx is done. The first tick fires after Interval.
func (s *DeletedSweeper) Run(ctx context.Context) {
	if (s.cfg.Purger == nil || s.cfg.Scopes == nil) && s.cfg.Previous == nil || s.cfg.Window <= 0 {
		return
	}
	s.cfg.Logger.Info("retention: deleted sweeper starting", "interval", s.cfg.Interval, "window", s.cfg.Window, "per_pass", s.cfg.PerPass)
	t := time.NewTicker(s.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			var n int
			var err error
			work := func(ctx context.Context) error {
				n, err = s.SweepOnce(ctx)
				return nil
			}
			if s.cfg.AdvisoryLock != nil {
				acquired, lockErr := s.cfg.AdvisoryLock.TryRun(ctx, s.cfg.AdvisoryLockKey, work)
				if lockErr != nil {
					s.cfg.Logger.Warn("retention: deleted sweeper: advisory lock", "err", lockErr)
					continue
				}
				if !acquired {
					continue
				}
			} else {
				_ = work(ctx)
			}
			if err != nil {
				s.cfg.Logger.Error("retention: deleted sweep failed", "err", err)
			} else if n > 0 {
				s.cfg.Logger.Info("retention: removed deleted documents, chunks and previous memory values past their window", "removed", n, "window", s.cfg.Window)
			}
		}
	}
}

// SweepOnce removes, across every scope, up to PerPass deleted documents and
// chunk subtrees older than the window, then previous Memory values with what
// is left of the bound. A scope that fails is logged and skipped; the next
// tick retries it.
func (s *DeletedSweeper) SweepOnce(parent context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(parent, deletedTickTimeout)
	defer cancel()
	cutoff := s.cfg.Now().Add(-s.cfg.Window)
	removed := 0
	if s.cfg.Purger != nil && s.cfg.Scopes != nil {
		scopes, err := s.cfg.Scopes.ListScopes(ctx)
		if err != nil {
			return 0, err
		}
		for _, key := range scopes {
			if removed >= s.cfg.PerPass || ctx.Err() != nil {
				break
			}
			mscope, ok := memScopeFor(key.Scope)
			if !ok {
				continue
			}
			n, err := s.cfg.Purger.PurgeDeleted(ctx, key, mscope, cutoff.UnixNano(), s.cfg.PerPass-removed)
			removed += n
			if err != nil {
				s.cfg.Logger.Error("retention: deleted sweep: scope failed", "tenant", key.Tenant, "scope", key.Scope, "scope_id", key.ScopeID, "err", err)
			}
		}
	}
	if s.cfg.Previous != nil && removed < s.cfg.PerPass && ctx.Err() == nil {
		n, err := s.cfg.Previous.MemoryPreviousSweep(ctx, cutoff, s.cfg.PerPass-removed)
		removed += n
		if err != nil {
			s.cfg.Logger.Error("retention: deleted sweep: previous memory values failed", "err", err)
		}
	}
	return removed, nil
}
