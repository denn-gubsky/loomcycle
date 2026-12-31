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
//
// A pass is bounded in time and in removals, so it may not get through every
// scope. It therefore goes round the scopes in one fixed order and starts after the
// one the previous pass stopped at: while the set of scopes does not change, N
// scopes are all visited within N passes, or 2N while previous Memory values
// are waiting too (the two then take turns at going first). A scope the time
// budget cut off is retried first, with the whole budget unless previous values
// go first in that pass: then it gets what they leave. The position is stored
// (DeletedConfig.Position), so a restart goes on from it and the replicas of a
// cluster, whichever wins the lock, make one round together.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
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

// PositionStore keeps where the sweep stopped. The store satisfies it: the
// sweep's position is a row beside the change subscriptions' own cursors, under
// a name no subscription can have.
type PositionStore interface {
	GetChangeSubscriptionCursor(ctx context.Context, name string) (int64, error)
	SetChangeSubscriptionCursor(ctx context.Context, name string, seq int64) error
}

const deletedPositionName = config.ReservedChangeCursorPrefix + "deleted_sweep"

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
	// Position, when set, keeps the sweep's place across restarts and
	// replicas. Without it the place is only in this process's memory.
	Position PositionStore
	// AdvisoryLock, when set, lets one replica per cluster run a tick.
	AdvisoryLock    AdvisoryLocker
	AdvisoryLockKey int64
	Logger          *slog.Logger
	Now             func() time.Time
}

// DeletedSweeper removes deleted documents past their window.
type DeletedSweeper struct {
	cfg DeletedConfig
	// after is the place (scopePlace) of the last scope a pass took on; the
	// next one starts past it. 0 before the first.
	after int64
	// previousWaiting is set when a pass had no time or removals left for
	// previous Memory values; the next one does them first.
	previousWaiting bool
	savedAt         time.Time
}

const (
	defaultDeletedPerPass = 500
	deletedTickTimeout    = 5 * time.Minute
	// deletedSaveEvery is how much of a round a killed process can lose.
	deletedSaveEvery = 10 * time.Second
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

// SweepOnce removes up to PerPass deleted documents and chunk subtrees older
// than the window, going round the scopes from where the last pass stopped,
// then previous Memory values with what is left of the bound (before the
// scopes, if the last pass had nothing left for them). A scope that fails is
// logged and skipped until the round reaches it again. Not safe to call
// concurrently.
func (s *DeletedSweeper) SweepOnce(parent context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(parent, deletedTickTimeout)
	defer cancel()
	cutoff := s.cfg.Now().Add(-s.cfg.Window)
	removed := 0
	s.load(ctx)
	// Deferred, so that it holds after a scope that panics too.
	defer func() { s.save(ctx) }()
	previousFirst := s.previousWaiting
	if previousFirst {
		s.sweepPrevious(ctx, cutoff, &removed, true)
	}
	if s.cfg.Purger != nil && s.cfg.Scopes != nil {
		if err := s.sweepScopes(ctx, cutoff, &removed); err != nil {
			return removed, err
		}
	}
	if !previousFirst {
		s.sweepPrevious(ctx, cutoff, &removed, false)
	}
	return removed, nil
}

func (s *DeletedSweeper) sweepScopes(ctx context.Context, cutoff time.Time, removed *int) error {
	listed, err := s.cfg.Scopes.ListScopes(ctx)
	if err != nil {
		return err
	}
	scopes := make([]sqlmem.ScopeKey, 0, len(listed))
	for _, key := range listed {
		if _, ok := memScopeFor(key.Scope); ok {
			scopes = append(scopes, key)
		}
	}
	// Sorted here, not by the backend, so the position still means the same
	// when scopes have come and gone.
	slices.SortFunc(scopes, compareScopes)
	start, found := slices.BinarySearchFunc(scopes, s.after, func(k sqlmem.ScopeKey, at int64) int { return cmp.Compare(scopePlace(k), at) })
	if found {
		start++
	}
	done := 0
	for done < len(scopes) && *removed < s.cfg.PerPass && ctx.Err() == nil {
		key := scopes[(start+done)%len(scopes)]
		mscope, _ := memScopeFor(key.Scope)
		before := s.after
		// Moved before the call, so a scope that panics is not the next
		// pass's first one too.
		s.after = scopePlace(key)
		n, err := s.cfg.Purger.PurgeDeleted(ctx, key, mscope, cutoff.UnixNano(), s.cfg.PerPass-*removed)
		*removed += n
		if err != nil {
			s.cfg.Logger.Error("retention: deleted sweep: scope failed", "tenant", key.Tenant, "scope", key.Scope, "scope_id", key.ScopeID, "err", err)
		}
		// Cut off by the deadline after other scopes had used part of it: the
		// next pass gives it a whole one. The first scope of a pass is not
		// repeated, or one too large for a pass would hold the round there.
		if done > 0 && ctx.Err() != nil {
			s.after = before
			break
		}
		done++
		if time.Since(s.savedAt) > deletedSaveEvery {
			s.save(ctx)
		}
	}
	// A shutdown is not the pass running out.
	if left := len(scopes) - done; left > 0 && !errors.Is(ctx.Err(), context.Canceled) {
		s.cfg.Logger.Warn("retention: deleted sweep: pass ended with scopes left", "scopes_left", left, "scopes", len(scopes), "removed", *removed, "per_pass", s.cfg.PerPass, "out_of_time", ctx.Err() != nil)
	}
	return nil
}

// scopePlace is a scope's place in the round: 62 bits of a hash of its key. A
// number fits the stored cursor, does not move when other scopes come and go,
// and does not leave a user's id in a row that erasing the user would miss.
func scopePlace(k sqlmem.ScopeKey) int64 {
	h := sha256.Sum256([]byte(k.Tenant + "\x00" + string(k.Scope) + "\x00" + k.ScopeID))
	return int64(binary.BigEndian.Uint64(h[:8]) >> 2)
}

func compareScopes(a, b sqlmem.ScopeKey) int {
	return cmp.Compare(scopePlace(a), scopePlace(b))
}

// load takes the stored position, whose lowest bit is previousWaiting. A store
// that cannot be read leaves the one in memory.
func (s *DeletedSweeper) load(ctx context.Context) {
	s.savedAt = time.Now()
	if s.cfg.Position == nil {
		return
	}
	at, err := s.cfg.Position.GetChangeSubscriptionCursor(ctx, deletedPositionName)
	if err != nil {
		s.cfg.Logger.Warn("retention: deleted sweep: could not read its position; going on from the one in memory", "err", err)
		return
	}
	s.after, s.previousWaiting = at>>1, at&1 == 1
}

// save stores the position, also when the pass has used up its time.
func (s *DeletedSweeper) save(ctx context.Context) {
	s.savedAt = time.Now()
	if s.cfg.Position == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	at := s.after << 1
	if s.previousWaiting {
		at |= 1
	}
	if err := s.cfg.Position.SetChangeSubscriptionCursor(ctx, deletedPositionName, at); err != nil {
		s.cfg.Logger.Warn("retention: deleted sweep: could not store its position; a restart repeats part of the round", "err", err)
	}
}

// sweepPrevious removes previous Memory values within what is left of the bound.
func (s *DeletedSweeper) sweepPrevious(ctx context.Context, cutoff time.Time, removed *int, first bool) {
	if s.cfg.Previous == nil {
		return
	}
	if *removed >= s.cfg.PerPass || ctx.Err() != nil {
		s.previousWaiting = true
		return
	}
	s.previousWaiting = false
	n, err := s.cfg.Previous.MemoryPreviousSweep(ctx, cutoff, s.cfg.PerPass-*removed)
	*removed += n
	if err != nil {
		s.cfg.Logger.Error("retention: deleted sweep: previous memory values failed", "err", err)
		// Out of time part way: it goes first next pass. Not when it just did,
		// or it would keep the scopes waiting.
		s.previousWaiting = !first && ctx.Err() != nil
	}
}
