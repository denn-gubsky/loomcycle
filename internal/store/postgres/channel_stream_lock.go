package postgres

import (
	"context"
	"hash/fnv"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Channel stream lock: makes a channel's delivery order agree with commit
// order, which a cursor reader depends on.
//
// A reader's cursor is a (visible_at, id) position, and a read returns only
// what sorts after it, up to visible_at <= NOW(). A writer used to stamp
// visible_at from NOW() — its transaction's START — and commit later. Any row
// that became readable in between at a later position (another publish that
// committed first, a release, a deferred message falling due) let a reader
// move its cursor past the still-uncommitted row, which then committed behind
// the cursor and was never delivered to that reader.
//
// So every writer that makes a message readable (publish, release, a hook
// chain's release) takes its stream's lock SHARED and stamps visible_at from
// clock_timestamp() AFTER taking it; every cursor-producing read takes the
// locks of the streams it reads EXCLUSIVE, in the same implicit transaction as
// its query. A read therefore waits for the writers already stamping to
// commit, and its query's snapshot (taken after the lock) sees them; a writer
// that starts while the read holds the lock stamps after the read has
// released it, later than the read's NOW() bound, so it lands ahead of any
// cursor the read returns.
//
// Writers share the lock: concurrent publishers to one stream (a fan-in
// channel) never wait for each other, and keep their group commit. Reads are
// the side that serialises, per stream, for the length of one indexed SELECT
// with no WAL flush; a read also waits for at most the commits already in
// flight on its stream, and writers queued behind a waiting read (Postgres
// grants waiters in order) wait for that read. Streams are independent: the
// lock is per (tenant, channel, scope, scope_id).

// channelStreamLockClass is the first key of the two-key advisory lock form,
// which keeps these locks out of the single-bigint keyspace the coordination
// and session locks use. The value only has to be unique among two-key users.
const channelStreamLockClass int32 = 0x63686e6c // "chnl"

// channelStreamLockKey is a stream's second advisory key. Two streams that
// hash alike only share a lock, which costs contention, never correctness.
func channelStreamLockKey(tenantID, channel string, scope store.MemoryScope, scopeID string) int32 {
	h := fnv.New32a()
	for _, part := range []string{tenantID, channel, string(scope), scopeID} {
		_, _ = h.Write([]byte(part))
		_, _ = h.Write([]byte{0})
	}
	return int32(h.Sum32()) // #nosec G115 -- a hash; any bit pattern is a valid key
}

// lockChannelStreamForWrite takes one stream's lock in shared mode for the
// rest of tx. Call it before the statement that stamps visible_at, and stamp
// from clock_timestamp(): NOW() is the transaction's start, which may precede
// the wait for this lock.
func lockChannelStreamForWrite(ctx context.Context, tx pgx.Tx, tenantID, channel string, scope store.MemoryScope, scopeID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared($1, $2)`,
		channelStreamLockClass, channelStreamLockKey(tenantID, channel, scope, scopeID))
	return err
}

// queryChannelStreamsLocked runs one read query of the streams (tenants ×
// channel, scope, scope_id) after taking each stream's lock exclusively, all
// in one implicit transaction (a pgx batch, one round trip). The query must
// be a separate statement from the locks: in READ COMMITTED its snapshot is
// then taken after the locks are granted, so it sees the writers it waited
// for. Locks go in key order so two readers of the same pair of layers cannot
// deadlock. The caller closes the rows, then calls done.
func (s *Store) queryChannelStreamsLocked(ctx context.Context, tenants []string, channel string, scope store.MemoryScope, scopeID string, sql string, args ...any) (rows pgx.Rows, done func() error, err error) {
	keys := make([]int32, 0, len(tenants))
	for _, t := range tenants {
		keys = append(keys, channelStreamLockKey(t, channel, scope, scopeID))
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)

	err = retryOnTransientConn(ctx, func() error {
		b := &pgx.Batch{}
		for _, k := range keys {
			b.Queue(`SELECT pg_advisory_xact_lock($1, $2)`, channelStreamLockClass, k)
		}
		b.Queue(sql, args...)
		br := s.pool.SendBatch(ctx, b)
		for range keys {
			if _, lockErr := br.Exec(); lockErr != nil {
				_ = br.Close()
				return lockErr
			}
		}
		r, qErr := br.Query()
		if qErr != nil {
			_ = br.Close()
			return qErr
		}
		rows, done = r, br.Close
		return nil
	})
	return rows, done, err
}
