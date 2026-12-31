package coord

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// leaseReplicas is two replicas' leases on one database, each with a pool of
// two connections, and a name of the test's own.
func leaseReplicas(t *testing.T) (a, b *Leases, name string) {
	t.Helper()
	open := func(replica string) *Leases {
		cfg, err := pgxpool.ParseConfig(poolDSN(pgDSNFromEnv(t)))
		if err != nil {
			t.Fatal(err)
		}
		cfg.MaxConns = 2
		pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		l := NewLeases(pool, replica)
		t.Cleanup(func() { _ = l.DropAll(context.Background()) })
		return l
	}
	return open("a"), open("b"), "s-lease-" + leakStamp()
}

func mustTake(t *testing.T, l *Leases, name string, onLost func()) *Lease {
	t.Helper()
	e, err := l.Take(context.Background(), name, onLost)
	if err != nil {
		t.Fatal(err)
	}
	if e == nil {
		t.Fatalf("lease %q is held by somebody else", name)
	}
	return e
}

func mustNotTake(t *testing.T, l *Leases, name string) {
	t.Helper()
	if e, err := l.Take(context.Background(), name, nil); err != nil || e != nil {
		t.Fatalf("took a held lease (%v, %v)", e, err)
	}
}

func expireLease(t *testing.T, l *Leases, name string) {
	t.Helper()
	if _, err := l.pool.Exec(context.Background(), `UPDATE cluster_leases SET expires_at = now() - interval '1 second' WHERE name = $1`, name); err != nil {
		t.Fatal(err)
	}
}

func waitLost(t *testing.T, lost <-chan struct{}) {
	t.Helper()
	select {
	case <-lost:
	case <-time.After(20 * time.Second):
		t.Fatal("the holder was not told that its lease is lost")
	}
}

// Two replicas that race for one session: one gets it, each time.
func TestLeases_OneReplicaWinsTheRace(t *testing.T) {
	a, b, name := leaseReplicas(t)
	var last int64
	for range 20 {
		var mu sync.Mutex
		var won []*Lease
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				e, err := []*Leases{a, b}[i%2].Take(context.Background(), name, nil)
				if err != nil {
					t.Error(err)
				}
				if e != nil {
					mu.Lock()
					won = append(won, e)
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		if len(won) != 1 {
			t.Fatalf("%d of 8 takers hold the lease, want 1", len(won))
		}
		if won[0].epoch <= last {
			t.Fatalf("epoch %d after %d: a number was used again", won[0].epoch, last)
		}
		last = won[0].epoch
		won[0].Release()
	}
}

// Held leases pin no connection, and one statement renews them all.
func TestLeases_ManyHeldLeasesPinNoConnectionAndAreRenewedTogether(t *testing.T) {
	a, _, name := leaseReplicas(t)
	for i := range 20 {
		n := fmt.Sprintf("%s-%d", name, i)
		mustTake(t, a, n, nil)
		if _, err := a.pool.Exec(context.Background(), `UPDATE cluster_leases SET expires_at = now() + interval '5 seconds' WHERE name = $1`, n); err != nil {
			t.Fatal(err)
		}
	}
	if n := a.pool.Stat().AcquiredConns(); n != 0 {
		t.Errorf("%d connections in use by held leases, want 0", n)
	}
	if err := a.renew(context.Background()); err != nil {
		t.Fatal(err)
	}
	var renewed int
	if err := a.pool.QueryRow(context.Background(), `SELECT count(*) FROM cluster_leases WHERE starts_with(name, $1) AND expires_at > now() + interval '30 seconds'`, name).Scan(&renewed); err != nil {
		t.Fatal(err)
	}
	if renewed != 20 {
		t.Errorf("%d of 20 leases renewed", renewed)
	}
}

// A lease another replica took after it expired is lost to its first holder,
// who is told at the next renewal and cannot take the new holder's away.
func TestLeases_AnExpiredLeaseTakenByAnotherReplicaIsLost(t *testing.T) {
	a, b, name := leaseReplicas(t)
	lost := make(chan struct{})
	first := mustTake(t, a, name, func() { close(lost) })
	mustNotTake(t, b, name)
	expireLease(t, a, name)
	second := mustTake(t, b, name, nil)

	if err := a.renew(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitLost(t, lost)
	if !first.Lost() {
		t.Error("the first holder does not know that its lease is lost")
	}
	first.Release()
	mustNotTake(t, a, name)
	if err := b.renew(context.Background()); err != nil || second.Lost() {
		t.Errorf("the second holder lost its lease (%v)", err)
	}
	if f, ok := first.Fence(); !ok || f.Epoch != first.epoch {
		t.Errorf("a lost lease's fence = %v, %v; want its own epoch for good", f, ok)
	}
}

// A holder that cannot renew is told before the lease expires, and its work
// stays the only copy on this replica until it lets go.
func TestLeases_AHolderThatCannotRenewIsTold(t *testing.T) {
	a, b, name := leaseReplicas(t)
	a.giveUpAfter, a.renewEvery = 300*time.Millisecond, time.Hour // no renewal ever comes
	lost := make(chan struct{})
	e := mustTake(t, a, name, func() { close(lost) })
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go a.Run(ctx)
	waitLost(t, lost)
	mustNotTake(t, b, name) // not expired yet: the holder has time to stop
	mustNotTake(t, a, name)
	e.Release()
	mustTake(t, a, name, nil).Release()
	mustTake(t, b, name, nil).Release()
}

// A renewal that overlaps a release does not bring the lease back.
func TestLeases_AReleasedLeaseIsFreeAndNeedsNoFence(t *testing.T) {
	a, b, name := leaseReplicas(t)
	e := mustTake(t, a, name, nil)
	if _, ok := e.Fence(); !ok {
		t.Error("a held lease has no fence")
	}
	e.Release()
	if _, ok := e.Fence(); ok {
		t.Error("a lease let go still has a fence")
	}
	if err := a.renew(context.Background()); err != nil {
		t.Fatal(err)
	}
	mustTake(t, b, name, nil).Release()
}

// What a take whose answer was lost left behind does not lock its own replica
// out.
func TestLeases_ALeaseLeftByThisProcessIsTakenBackAtOnce(t *testing.T) {
	a, b, name := leaseReplicas(t)
	mustTake(t, a, name, nil)
	a.mu.Lock()
	delete(a.held, name)
	a.mu.Unlock()
	mustNotTake(t, b, name)
	mustTake(t, a, name, nil)
}

// A long job's lease keeps the other replica out, and its loss ends the job.
func TestLeases_TryRunEndsTheJobWhenTheLeaseIsLost(t *testing.T) {
	a, b, name := leaseReplicas(t)
	key := fnvKey(name)
	ran, err := a.TryRun(context.Background(), key, func(ctx context.Context) error {
		if ran, err := b.TryRun(context.Background(), key, func(context.Context) error { return nil }); ran || err != nil {
			t.Errorf("a second copy of the job ran (%v)", err)
		}
		if n := a.pool.Stat().AcquiredConns(); n != 0 {
			t.Errorf("the job pins %d connections", n)
		}
		expireLease(t, a, fmt.Sprintf("job:%d", key))
		mustTake(t, b, fmt.Sprintf("job:%d", key), nil)
		if err := a.renew(context.Background()); err != nil {
			t.Error(err)
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(20 * time.Second):
			return errors.New("the job was not stopped")
		}
	})
	if !ran || err == nil || !strings.Contains(err.Error(), "lease") {
		t.Errorf("TryRun = %v, %v; want the job stopped for its lost lease", ran, err)
	}
}

func TestLeases_PurgeKeepsWhatExpiredLately(t *testing.T) {
	a, b, name := leaseReplicas(t)
	mustTake(t, a, name+"-old", nil)
	mustTake(t, a, name+"-new", nil)
	if _, err := a.pool.Exec(context.Background(), `UPDATE cluster_leases SET expires_at = now() - CASE WHEN name = $1 THEN interval '2 days' ELSE interval '1 hour' END WHERE starts_with(name, $2)`, name+"-old", name); err != nil {
		t.Fatal(err)
	}
	b.purge(context.Background())
	var left string
	if err := a.pool.QueryRow(context.Background(), `SELECT string_agg(name, ',') FROM cluster_leases WHERE starts_with(name, $1)`, name).Scan(&left); err != nil || left != name+"-new" {
		t.Errorf("left %q (%v), want only the one that expired an hour ago", left, err)
	}
}

// ownReplicasTable is a pool whose replicas table is the test's own: claims
// look at every live replica, and other tests leave some.
func ownReplicasTable(t *testing.T) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(pgDSNFromEnv(t))
	if err != nil {
		t.Fatal(err)
	}
	schema := strings.ToLower("lease_" + strings.ReplaceAll(leakStamp(), "-", "_"))
	admin := freshReplicasTable(t, pgDSNFromEnv(t))
	if _, err := admin.Exec(context.Background(), fmt.Sprintf(`CREATE SCHEMA %q; CREATE TABLE %q.replicas (LIKE public.replicas INCLUDING ALL)`, schema, schema)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA %q CASCADE`, schema)) })
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Replicas that lock sessions in two ways never run side by side.
func TestReplicaClaim_RefusesAnotherSessionLockThanTheLiveReplicas(t *testing.T) {
	pool := ownReplicasTable(t)
	rs, ctx := NewReplicaStore(pool), context.Background()
	if lock, err := rs.LiveSessionLock(ctx, "a", 0); err != nil || lock != "" {
		t.Fatalf("no replica: %q, %v", lock, err)
	}
	if _, err := rs.Claim(ctx, "a", "h", "v", "na", SessionLockLease, 0); err != nil {
		t.Fatal(err)
	}
	if lock, err := rs.LiveSessionLock(ctx, "b", 0); err != nil || lock != SessionLockLease {
		t.Errorf("live lock = %q, %v; want lease", lock, err)
	}
	if _, err := rs.Claim(ctx, "b", "h", "v", "nb", SessionLockAdvisory, 0); !errors.Is(err, ErrSessionLockMismatch) {
		t.Errorf("advisory beside lease: %v, want ErrSessionLockMismatch", err)
	}
	if _, err := rs.Claim(ctx, "b", "h", "v", "nb", SessionLockLease, 0); err != nil {
		t.Errorf("lease beside lease: %v", err)
	}
	// The replica's own earlier row does not count, nor do dead ones: all
	// stopped, the setting may change.
	if _, err := pool.Exec(ctx, `UPDATE replicas SET last_heartbeat_at = now() - interval '10 minutes' WHERE id = 'b'`); err != nil {
		t.Fatal(err)
	}
	if _, err := rs.Claim(ctx, "a", "h", "v", "na2", SessionLockAdvisory, 0); err != nil {
		t.Errorf("a's restart with another lock: %v", err)
	}
	// A row an older binary wrote says nothing, and means advisory.
	if _, err := pool.Exec(ctx, `UPDATE replicas SET session_lock = NULL WHERE id = 'a'`); err != nil {
		t.Fatal(err)
	}
	if _, err := rs.Claim(ctx, "c", "h", "v", "nc", SessionLockLease, 0); !errors.Is(err, ErrSessionLockMismatch) {
		t.Errorf("lease beside an older binary: %v, want ErrSessionLockMismatch", err)
	}
}

// Two that start at once with different locks: one is refused.
func TestReplicaClaim_TwoAtOnceCannotDisagree(t *testing.T) {
	pool := ownReplicasTable(t)
	rs := NewReplicaStore(pool)
	for i := range 10 {
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for j, lock := range []string{SessionLockLease, SessionLockAdvisory} {
			wg.Go(func() { _, errs[j] = rs.Claim(context.Background(), lock, "h", "v", fmt.Sprint(i), lock, 0) })
		}
		wg.Wait()
		if (errs[0] == nil) == (errs[1] == nil) {
			t.Fatalf("round %d: %v / %v, want exactly one refused", i, errs[0], errs[1])
		}
		if _, err := pool.Exec(context.Background(), `DELETE FROM replicas`); err != nil {
			t.Fatal(err)
		}
	}
}
