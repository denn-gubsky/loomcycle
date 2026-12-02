package sqlite

import (
	"context"
	"database/sql"
)

// A SQLite transaction that reads before it writes must take the write lock at
// BEGIN. database/sql's BeginTx opens a DEFERRED transaction: it holds a read
// snapshot until its first write, and when another connection has committed in
// between, the upgrade to a writer fails at once with SQLITE_BUSY ("database is
// locked") — busy_timeout does not wait it out, because waiting cannot make the
// snapshot current. BEGIN IMMEDIATE takes the write lock up front, where
// busy_timeout does wait, so concurrent read-then-write transactions queue
// instead of failing (code review 2026-11-29, H-3: ChannelAck failed 52 of 2,000
// calls with four writers).
//
// BEGIN IMMEDIATE alone is not enough under load: SQLite's busy handler polls, it
// does not queue, so with several writers holding the lock back to back a waiter
// can find it taken at every poll and give up when busy_timeout runs out (seen on
// a slow host: 12 of 2,000 acks). So a write transaction of this process also waits
// its turn on writeGate first, a queue that honours the caller's context; BEGIN
// IMMEDIATE then contends only with other processes on the file and with
// single-statement writes. SQLite admits one writer at a time anyway, so the gate
// costs no throughput.
//
// beginWrite is the one way this package opens such a transaction; immediateTx is
// its callback form. TestWriteTxns_EveryReadThenWriteTransactionBeginsImmediate
// keeps BeginTx(ctx, nil) to transactions whose first statement writes.

// writeTx is a transaction opened with BEGIN IMMEDIATE on a pinned connection. It
// has the methods of *sql.Tx its callers use, so a call site changes only the line
// that opens it. Commit and Rollback end it once; a later call returns
// sql.ErrTxDone and releases nothing twice, so the deferred Rollback every caller
// registers right after beginWrite is harmless after a Commit — and is what ends
// the transaction, frees the connection and opens the gate when the caller panics.
type writeTx struct {
	conn    *sql.Conn
	done    bool
	release func()
}

// beginWrite opens a write transaction: BEGIN IMMEDIATE on a connection pinned
// until Commit or Rollback.
func (s *Store) beginWrite(ctx context.Context) (*writeTx, error) {
	release := func() {}
	if s.writeGate != nil {
		select {
		case s.writeGate <- struct{}{}:
			release = func() { <-s.writeGate }
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		release()
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		_ = conn.Close()
		release()
		return nil, err
	}
	return &writeTx{conn: conn, release: release}, nil
}

func (t *writeTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return t.conn.ExecContext(ctx, query, args...)
}

func (t *writeTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return t.conn.QueryContext(ctx, query, args...)
}

func (t *writeTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return t.conn.QueryRowContext(ctx, query, args...)
}

// Commit commits and releases the connection. A failed COMMIT is rolled back, so
// the connection goes back to the pool with no transaction open. It runs under a
// fresh context: a caller's cancelled one must not leave the transaction open.
func (t *writeTx) Commit() error {
	if t.done {
		return sql.ErrTxDone
	}
	t.done = true
	defer t.finish()
	if _, err := t.conn.ExecContext(context.Background(), "COMMIT"); err != nil {
		_, _ = t.conn.ExecContext(context.Background(), "ROLLBACK")
		return err
	}
	return nil
}

// Rollback rolls back and releases the connection.
func (t *writeTx) Rollback() error {
	if t.done {
		return sql.ErrTxDone
	}
	t.done = true
	defer t.finish()
	_, err := t.conn.ExecContext(context.Background(), "ROLLBACK")
	return err
}

// finish releases the connection and lets the next write transaction in.
func (t *writeTx) finish() {
	_ = t.conn.Close()
	t.release()
}

// immediateTx runs fn in a write transaction (beginWrite), committing when fn
// returns nil and rolling back otherwise — and when fn panics. A panic is recovered
// higher up (safego, the HTTP server) and the process keeps running, so a
// transaction left open would keep the whole database write-locked, the pinned
// connection out of the pool and the write gate shut until a restart. The deferred
// Rollback ends it on every way out; after a Commit it is a no-op.
func (s *Store) immediateTx(ctx context.Context, fn func(conn *sql.Conn) error) error {
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx.conn); err != nil {
		return err
	}
	return tx.Commit()
}

// sqlTxLike is what a helper running inside either kind of transaction needs:
// *sql.Tx and *writeTx both satisfy it.
type sqlTxLike interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}
