package coord

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// How a cluster's replicas lock sessions (cluster.session_lock).
const (
	SessionLockAdvisory = "advisory"
	SessionLockLease    = "lease"
)

const (
	// leaseDuration is how long a lease lives without a renewal. A crashed
	// replica's sessions stay busy for up to this long.
	leaseDuration = 60 * time.Second
	// leaseRenewEvery is the pause between renewals: one statement for all of
	// the replica's leases.
	leaseRenewEvery = 15 * time.Second
	// leaseRenewRetry is the pause after a renewal that failed.
	leaseRenewRetry = 3 * time.Second
	// leaseGiveUpAfter is how long a holder goes on without a confirmed
	// renewal. Below leaseDuration by enough for the work to stop before
	// another replica may take the lease.
	leaseGiveUpAfter = 45 * time.Second
	// leaseStatementTimeout bounds one statement, and the wait for a
	// connection to run it on.
	leaseStatementTimeout = 5 * time.Second
	// leasePurgeAfter is how long a crashed replica's expired rows are kept.
	leasePurgeAfter = 24 * time.Hour
	leasePurgeEvery = time.Hour
)

// Leases is this replica's leases: named locks held as rows of cluster_leases,
// renewed together while held. Unlike an advisory lock a lease pins no
// connection, so it works through a pooler and holding one costs no pool slot.
//
// A lease can be lost while its holder works, which an advisory lock's holder
// never notices either: the database was unreachable for too long. The holder
// is told after leaseGiveUpAfter without a confirmed renewal (onLost), before
// another replica may take the lease; what it still writes is refused by the
// fence once another has.
//
// Run must be running for as long as leases are held.
type Leases struct {
	pool      *pgxpool.Pool
	replicaID string
	nonce     string // this process's; a lease under it is ours, held or left behind

	duration, renewEvery, renewRetry, giveUpAfter time.Duration

	mu   sync.Mutex
	held map[string]*Lease // by name; a nil entry is a take in progress
}

// NewLeases wraps the pool, which the caller owns.
func NewLeases(pool *pgxpool.Pool, replicaID string) *Leases {
	return &Leases{pool: pool, replicaID: replicaID, nonce: newBootNonce(), held: map[string]*Lease{},
		duration: leaseDuration, renewEvery: leaseRenewEvery, renewRetry: leaseRenewRetry, giveUpAfter: leaseGiveUpAfter}
}

// Lease is one taking of a named lease.
type Lease struct {
	owner  *Leases
	name   string
	epoch  int64
	onLost func()

	// Guarded by owner.mu.
	confirmed time.Time // when the last statement that extended it was sent
	released  bool
	lost      bool
}

// Take takes the lease if nobody holds it: (nil, nil) means it is held, here
// or on another replica. onLost, if set, is called once, on its own goroutine,
// if the lease is lost before Release.
func (l *Leases) Take(ctx context.Context, name string, onLost func()) (*Lease, error) {
	l.mu.Lock()
	if _, taken := l.held[name]; taken {
		l.mu.Unlock()
		return nil, nil
	}
	l.held[name] = nil
	l.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, leaseStatementTimeout)
	defer cancel()
	lease := &Lease{owner: l, name: name, onLost: onLost, confirmed: time.Now()}
	// A row under this process's own nonce that is not in held is one it let
	// go of without the database hearing it: a delete that failed, or a take
	// whose answer never came.
	err := l.pool.QueryRow(ctx, `
		INSERT INTO cluster_leases AS c (name, replica_id, nonce, expires_at)
		VALUES ($1, $2, $3, now() + make_interval(secs => $4))
		ON CONFLICT (name) DO UPDATE SET
		  replica_id = EXCLUDED.replica_id, nonce = EXCLUDED.nonce,
		  epoch = EXCLUDED.epoch, expires_at = EXCLUDED.expires_at
		  WHERE c.expires_at < now() OR c.nonce = EXCLUDED.nonce
		RETURNING epoch`, name, l.replicaID, l.nonce, l.duration.Seconds()).Scan(&lease.epoch)

	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil {
		delete(l.held, name)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("take lease %q: %w", name, err)
	}
	l.held[name] = lease
	return lease, nil
}

// TryLock is Take for a holder whose work is far shorter than a lease lives.
// A database error reads as held, as with the advisory lock.
func (l *Leases) TryLock(ctx context.Context, name string) (release func(), ok bool) {
	lease, err := l.Take(ctx, name, nil)
	if err != nil {
		slog.Warn("lease: take failed", "name", name, "err", err)
	}
	if lease == nil {
		return nil, false
	}
	return lease.Release, true
}

// TryRun is AdvisoryLock.TryRun held as a lease, for work that runs for
// minutes: it pins no connection meanwhile. fn's ctx ends if the lease is lost.
func (l *Leases) TryRun(ctx context.Context, lockKey int64, fn func(ctx context.Context) error) (bool, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	lease, err := l.Take(ctx, "job:"+strconv.FormatInt(lockKey, 10), func() {
		cancel(errors.New("the lease of this job was lost: the database could not be reached to renew it"))
	})
	if err != nil || lease == nil {
		return false, err
	}
	defer lease.Release()
	return true, fn(ctx)
}

// Fence is what the holder's writes must carry: ok while the lease is held,
// and for good once it was lost. A lease let go needs none.
func (e *Lease) Fence() (f store.LeaseFence, ok bool) {
	e.owner.mu.Lock()
	defer e.owner.mu.Unlock()
	return store.LeaseFence{Name: e.name, Epoch: e.epoch}, !e.released
}

// Lost reports whether the lease was lost.
func (e *Lease) Lost() bool {
	e.owner.mu.Lock()
	defer e.owner.mu.Unlock()
	return e.lost
}

// TakenOver marks the lease lost: the store refused a write that carried its
// fence, so another replica has taken it, before a renewal would have told.
func (e *Lease) TakenOver() {
	e.owner.mu.Lock()
	lost := e.owner.loseLocked(e)
	e.owner.mu.Unlock()
	if lost {
		tellLost([]*Lease{e}, "another replica took it")
	}
}

// Release lets the lease go. A lost one is left to expire: its holder's last
// writes still carry it, and land as long as nobody else has taken it.
func (e *Lease) Release() {
	l := e.owner
	l.mu.Lock()
	if e.lost && l.held[e.name] == e {
		delete(l.held, e.name)
	}
	if e.released || e.lost {
		l.mu.Unlock()
		return
	}
	e.released = true
	l.mu.Unlock()

	// Not the holder's ctx: that has often ended by now.
	ctx, cancel := context.WithTimeout(context.Background(), leaseStatementTimeout)
	defer cancel()
	// By epoch, so a delete that comes late cannot remove a later taking.
	if _, err := l.pool.Exec(ctx, `DELETE FROM cluster_leases WHERE name = $1 AND epoch = $2`, e.name, e.epoch); err != nil {
		slog.Warn("lease: release failed; it expires by itself", "name", e.name, "err", err)
	}
	// After the delete, so that a Take here in between reads held, not free.
	l.mu.Lock()
	if l.held[e.name] == e {
		delete(l.held, e.name)
	}
	l.mu.Unlock()
}

// Run renews the held leases and gives up those it cannot renew, until ctx
// ends.
func (l *Leases) Run(ctx context.Context) {
	// Apart from the renewals, which may hang on a dead connection for just the
	// time that matters here.
	watchCtx, stop := context.WithCancel(ctx)
	defer stop()
	safego.Go(watchCtx, "coord.lease_watch", func() {
		t := time.NewTicker(max(l.giveUpAfter/45, time.Millisecond))
		defer t.Stop()
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-t.C:
				l.giveUpUnrenewed()
			}
		}
	})
	purge := time.Now()
	t := time.NewTimer(l.renewEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		next := l.renewEvery
		if err := l.renew(ctx); err != nil {
			slog.Warn("lease: renewal failed (will retry)", "err", err)
			next = l.renewRetry
		}
		if time.Since(purge) >= leasePurgeEvery {
			purge = time.Now()
			l.purge(ctx)
		}
		t.Reset(next)
	}
}

// renew extends every held lease in one statement. One it does not find
// belongs to somebody else now, and is lost.
func (l *Leases) renew(ctx context.Context) error {
	sent := time.Now()
	var names []string
	var epochs []int64
	asked := map[int64]*Lease{}
	l.mu.Lock()
	for name, e := range l.held {
		if e == nil || e.released || e.lost {
			continue
		}
		names, epochs = append(names, name), append(epochs, e.epoch)
		asked[e.epoch] = e
	}
	l.mu.Unlock()
	if len(names) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, leaseStatementTimeout)
	defer cancel()
	rows, err := l.pool.Query(ctx, `
		UPDATE cluster_leases c SET expires_at = now() + make_interval(secs => $3)
		  FROM unnest($1::text[], $2::bigint[]) AS h(name, epoch)
		 WHERE c.name = h.name AND c.epoch = h.epoch
		RETURNING c.epoch`, names, epochs, l.duration.Seconds())
	if err != nil {
		return err
	}
	renewed, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	l.mu.Lock()
	for _, epoch := range renewed {
		asked[epoch].confirmed = sent
		delete(asked, epoch)
	}
	var lost []*Lease
	for _, e := range asked {
		if l.loseLocked(e) {
			lost = append(lost, e)
		}
	}
	l.mu.Unlock()
	tellLost(lost, "another replica took it")
	return nil
}

// giveUpUnrenewed loses the leases without a confirmed renewal for too long.
func (l *Leases) giveUpUnrenewed() {
	var lost []*Lease
	l.mu.Lock()
	for _, e := range l.held {
		if e != nil && time.Since(e.confirmed) >= l.giveUpAfter && l.loseLocked(e) {
			lost = append(lost, e)
		}
	}
	l.mu.Unlock()
	tellLost(lost, "it could not be renewed in time")
}

// loseLocked marks e lost, unless it is let go or lost already. It stays in
// held until its holder lets go, so its work never runs twice on this replica.
func (l *Leases) loseLocked(e *Lease) bool {
	if e.released || e.lost {
		return false
	}
	e.lost = true
	return true
}

func tellLost(lost []*Lease, why string) {
	for _, e := range lost {
		slog.Error("lease: lost while held; its work is stopped", "name", e.name, "why", why)
		if e.onLost != nil {
			safego.Go(context.Background(), "coord.lease_lost", e.onLost)
		}
	}
}

// DropAll deletes this process's leases, at its end.
func (l *Leases) DropAll(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, leaseStatementTimeout)
	defer cancel()
	_, err := l.pool.Exec(ctx, `DELETE FROM cluster_leases WHERE nonce = $1`, l.nonce)
	return err
}

// purge deletes rows long expired: what crashed replicas left of sessions
// nobody has continued since.
func (l *Leases) purge(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, leaseStatementTimeout)
	defer cancel()
	if _, err := l.pool.Exec(ctx, `DELETE FROM cluster_leases WHERE expires_at < now() - make_interval(secs => $1)`, leasePurgeAfter.Seconds()); err != nil {
		slog.Warn("lease: purge failed (will retry)", "err", err)
	}
}
