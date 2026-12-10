package postgres

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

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

// channelStreamLockKey is a stream's advisory lock, in Postgres's two-int4
// form. That form is a keyspace of its own (its lock tag is distinct from the
// single-bigint form's), and every other advisory lock in the tree uses the
// single-bigint form — TestAdvisoryLocks_OnlyChannelStreamUsesTheTwoKeyForm
// keeps it so — so a stream lock can never be another subsystem's lock.
//
// Both halves are the first 8 bytes of HMAC-SHA-256 over the stream's fields,
// each length-prefixed so no two different (tenant, channel, scope, scope_id)
// encode alike. The HMAC key is a fixed public label, there to keep this use
// of the hash apart from any other; nothing here is secret. A tenant names
// its own channels and scope ids, so a weak or short hash would let it search
// offline for a name whose lock is another tenant's stream and then hold that
// stream back with its own reads (a read takes the lock exclusive). Hitting a
// chosen stream's 64-bit key is a second preimage of the truncated MAC under
// a known key: about 2^64 hashes. Two streams colliding by chance is about
// n^2 / 2^65 for n streams; it costs contention, never correctness. It cannot
// be a per-process random key: every replica has to agree on it.
func channelStreamLockKey(tenantID, channel string, scope store.MemoryScope, scopeID string) [2]int32 {
	h := hmac.New(sha256.New, []byte("loomcycle/channel-stream/v1"))
	var n [8]byte
	for _, part := range []string{tenantID, channel, string(scope), scopeID} {
		binary.BigEndian.PutUint64(n[:], uint64(len(part)))
		_, _ = h.Write(n[:])
		_, _ = h.Write([]byte(part))
	}
	sum := h.Sum(nil)
	return [2]int32{
		int32(binary.BigEndian.Uint32(sum[0:4])), // #nosec G115 -- a hash; any bit pattern is a valid key
		int32(binary.BigEndian.Uint32(sum[4:8])), // #nosec G115 -- a hash; any bit pattern is a valid key
	}
}

// channelReadLockTimeout bounds how long a read waits for its streams'
// exclusive locks. While a read waits, Postgres queues every later writer on
// the stream behind it, so one slow writer transaction plus one waiting read
// would otherwise stall every publish to the stream for as long as that
// writer takes. The bound is far above a normal commit (milliseconds), so it
// trips only behind a writer that is itself stuck; the read then gives up its
// place, the queued writers go on, and the caller reads again later
// (store.ErrChannelBusy). A writer waits for the shared lock only behind a
// read, so its wait is bounded by this plus one indexed query.
const channelReadLockTimeout = 2 * time.Second

// lockChannelStreamForWrite takes one stream's lock in shared mode for the
// rest of tx. Call it before the statement that stamps visible_at, and stamp
// from clock_timestamp(): NOW() is the transaction's start, which may precede
// the wait for this lock.
func lockChannelStreamForWrite(ctx context.Context, tx pgx.Tx, tenantID, channel string, scope store.MemoryScope, scopeID string) error {
	k := channelStreamLockKey(tenantID, channel, scope, scopeID)
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared($1, $2)`, k[0], k[1])
	return err
}

// queryChannelStreamsLocked runs one read query of the streams (tenants ×
// channel, scope, scope_id) after taking each stream's lock exclusively, all
// in one implicit transaction (a pgx batch, one round trip). The query must
// be a separate statement from the locks: in READ COMMITTED its snapshot is
// then taken after the locks are granted, so it sees the writers it waited
// for. Locks go in key order so two readers of the same pair of layers cannot
// deadlock. The lock waits are bounded by the store's read lock timeout
// (set_config(..., true), not SET LOCAL, because SET LOCAL is a no-op outside
// an explicit transaction block); running out returns store.ErrChannelBusy.
// The caller closes the rows, then calls done.
func (s *Store) queryChannelStreamsLocked(ctx context.Context, tenants []string, channel string, scope store.MemoryScope, scopeID string, sql string, args ...any) (rows pgx.Rows, done func() error, err error) {
	keys := make([][2]int32, 0, len(tenants))
	for _, t := range tenants {
		keys = append(keys, channelStreamLockKey(t, channel, scope, scopeID))
	}
	slices.SortFunc(keys, func(a, b [2]int32) int {
		if c := cmp.Compare(a[0], b[0]); c != 0 {
			return c
		}
		return cmp.Compare(a[1], b[1])
	})
	keys = slices.Compact(keys)

	timeout := s.channelReadLockTimeout
	if timeout <= 0 {
		timeout = channelReadLockTimeout
	}
	err = retryOnTransientConn(ctx, func() error {
		b := &pgx.Batch{}
		b.Queue(`SELECT set_config('lock_timeout', $1, true)`, strconv.FormatInt(timeout.Milliseconds(), 10))
		for _, k := range keys {
			b.Queue(`SELECT pg_advisory_xact_lock($1, $2)`, k[0], k[1])
		}
		b.Queue(sql, args...)
		br := s.pool.SendBatch(ctx, b)
		for range len(keys) + 1 {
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
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" /* lock_not_available */ {
		err = fmt.Errorf("%w: %w", store.ErrChannelBusy, err)
	}
	return rows, done, err
}
