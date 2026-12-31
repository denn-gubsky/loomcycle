package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	storepostgres "github.com/denn-gubsky/loomcycle/internal/store/postgres"
)

// jobLocker is the cluster singleton gate of the work that runs for minutes:
// an advisory lock, or a lease.
type jobLocker interface {
	TryRun(ctx context.Context, lockKey int64, fn func(ctx context.Context) error) (bool, error)
}

// resolveSessionLock is how this replica locks sessions: cluster.session_lock,
// or when that is unset the live replicas' way, or advisory. It retries for a
// while and then fails: a replica that guessed could run a turn of a session
// another replica has locked in the other way.
func resolveSessionLock(ctx context.Context, rs *coord.ReplicaStore, configured, replicaID string, staleAfter time.Duration) (string, error) {
	if configured != "" {
		return configured, nil // Claim compares it with the live replicas'
	}
	var err error
	for try := range 5 {
		if try > 0 {
			select {
			case <-time.After(2 * time.Second):
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		tryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		var live string
		live, err = rs.LiveSessionLock(tryCtx, replicaID, staleAfter)
		cancel()
		if err == nil {
			if live == "" {
				live = coord.SessionLockAdvisory
			}
			return live, nil
		}
	}
	return "", fmt.Errorf("cluster.session_lock is unset, and how the live replicas lock sessions could not be read: %w", err)
}

// directDSNNeedsLeases refuses advisory session locks behind a pooler: a second
// address says pg_dsn is one, and a lock taken through a transaction-mode
// pooler belongs to whichever client gets that connection next.
func directDSNNeedsLeases(cfg *config.Config) error {
	if !cfg.Storage.SeparateDirectDSN() || cfg.Cluster.SessionLock == coord.SessionLockLease {
		return nil
	}
	return errors.New("storage.pg_direct_dsn is set, so storage.pg_dsn may be a transaction-mode pooler, which cannot carry advisory session locks: set cluster.session_lock to lease on every replica, or unset pg_direct_dsn")
}

// startSessionLock wires the cluster-wide session lock, so that two
// continuations of one session on two replicas get the same 409, and returns
// what boot logs of it.
func (b *boot) startSessionLock(pgStore *storepostgres.Store, mode string) string {
	if mode != coord.SessionLockLease {
		b.jobLock = b.advisoryLock
		b.srv.SetPgSessionLocker(runner.NewPgSessionLocker(pgStore.Pool()))
		return "pg-advisory"
	}
	leases := coord.NewLeases(pgStore.Pool(), b.cfg.Env.ReplicaID)
	// Not the shared background context: that ends when a shutdown begins, and
	// the runs still draining then keep their sessions.
	ctx, cancel := context.WithCancel(context.Background())
	goSupervised(ctx, "coord.leases", leases.Run)
	b.addCleanup(func() {
		cancel()
		// A lease left behind would keep its session busy for a minute.
		if err := leases.DropAll(context.Background()); err != nil {
			slog.Warn("coord: dropping this replica's leases failed; they expire by themselves", "err", err)
		}
	})
	b.jobLock = leases
	b.srv.SetSessionLeases(leases)
	return "lease"
}
