package sqlmem

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// batch.go — RFC HN §3.2: several statements in one call, run in ONE
// transaction on one connection, all or nothing. It is the off-run caller's
// transaction (an application has no run for sql_begin to key on), and it is
// built from the explicit-transaction machinery rather than beside it: the
// batch registers an ordinary transaction under a key no run can produce, runs
// each statement through QueryTxnCapped / ExecTxn (the same validator, width
// checks, per-statement timeout and quota as sql_query / sql_exec inside
// sql_begin), and commits or rolls back. It therefore counts against the
// open-transaction caps while it runs, and the reaper bounds it like any other.

// DefaultMaxBatchStatements is the statement limit of one batch when
// Config.MaxBatchStatements is not set.
const DefaultMaxBatchStatements = 50

// BatchStatement is one statement of a batch and its bind arguments.
type BatchStatement struct {
	Statement string
	Args      []any
}

// BatchResult is one statement's result, in batch order: Query for a statement
// that reads (IsReadStatement), Exec for one that writes.
type BatchResult struct {
	Query *QueryResult
	Exec  *ExecResult
}

// BatchError is a batch that failed at one statement. Nothing the batch did is
// kept: the transaction was rolled back.
type BatchError struct {
	// Index is the failed statement's position, from 0.
	Index int
	Err   error
}

func (e *BatchError) Error() string { return fmt.Sprintf("statement %d: %v", e.Index, e.Err) }
func (e *BatchError) Unwrap() error { return e.Err }

// ErrReadOnlyBatch refuses a statement that writes in a batch the caller asked
// to be read-only.
var ErrReadOnlyBatch = errors.New("this batch is read-only (read_only: true) and the statement writes; send writes in a batch without read_only")

// batchTxnPrefix starts the root of a batch's transaction key. A run's root id
// never starts with it, so RollbackRunTxns never reaches a batch, and a batch
// never routes onto a run's transaction.
const batchTxnPrefix = "batch:"

// Batch runs stmts in one transaction on the scope key names and returns each
// statement's result. The first failure rolls the whole batch back and is
// returned as a *BatchError naming the statement. readOnly refuses a statement
// that writes before anything runs, and on postgres also runs the transaction
// READ ONLY (on sqlite the read-only validator is the guarantee, as it is for
// sql_query). quotaOverride is the per-call quota, as Exec takes it.
//
// Each statement keeps the per-statement timeout; the batch as a whole is
// bounded by that timeout times the number of statements, capped at the
// explicit-transaction timeout (TxnTimeoutMS) — the reaper rolls back any
// transaction older than that anyway, so a longer bound would only be a later
// failure.
func (m *Manager) Batch(ctx context.Context, key ScopeKey, stmts []BatchStatement, readOnly bool, quotaOverride int) ([]BatchResult, error) {
	if err := key.validate(); err != nil {
		return nil, err
	}
	if m.onPlane(key).isDoc() {
		return nil, fmt.Errorf("sqlmem: a batch runs on the agent plane only")
	}
	if len(stmts) == 0 {
		return nil, refuse("a batch needs at least one statement")
	}
	if limit := m.maxBatchStatements(); len(stmts) > limit {
		return nil, refuse("a batch takes at most %d statements (this one has %d); split it", limit, len(stmts))
	}
	reads := make([]bool, len(stmts))
	for i, st := range stmts {
		reads[i] = m.IsReadStatement(st.Statement)
		if readOnly && !reads[i] {
			return nil, &BatchError{Index: i, Err: ErrReadOnlyBatch}
		}
	}

	bctx, cancel := m.batchContext(ctx, len(stmts))
	defer cancel()
	root, err := newBatchRoot()
	if err != nil {
		return nil, err
	}
	txnID := BuildTxnID(root, key.Scope, key.ScopeID)
	if _, err := m.BeginTxn(bctx, txnID, root, key); err != nil {
		return nil, err
	}
	// Until the batch commits, any exit rolls it back: an error, a panic a
	// caller recovers, a cancelled request. RollbackTxn after a commit finds
	// nothing and is a no-op.
	finished := false
	defer func() {
		if !finished {
			_, _ = m.RollbackTxn(txnID)
		}
	}()
	if readOnly && m.dialect == dialectPostgres {
		if err := m.setTxnReadOnly(bctx, txnID); err != nil {
			return nil, err
		}
	}

	out := make([]BatchResult, len(stmts))
	for i, st := range stmts {
		if reads[i] {
			res, err := m.QueryTxnCapped(bctx, txnID, st.Statement, st.Args)
			if err != nil {
				return nil, &BatchError{Index: i, Err: err}
			}
			out[i].Query = res
			continue
		}
		res, err := m.ExecTxn(bctx, txnID, st.Statement, st.Args, quotaOverride)
		if err != nil {
			return nil, &BatchError{Index: i, Err: err}
		}
		out[i].Exec = res
	}
	finished = true
	if _, err := m.CommitTxn(txnID); err != nil {
		return nil, err
	}
	return out, nil
}

func (m *Manager) maxBatchStatements() int {
	if m.cfg.MaxBatchStatements > 0 {
		return m.cfg.MaxBatchStatements
	}
	return DefaultMaxBatchStatements
}

// batchContext bounds the whole batch (see Batch). No statement timeout means
// no batch bound beyond the caller's own ctx.
func (m *Manager) batchContext(ctx context.Context, n int) (context.Context, context.CancelFunc) {
	if m.cfg.StatementTimeoutMS <= 0 {
		return ctx, func() {}
	}
	d := time.Duration(m.cfg.StatementTimeoutMS) * time.Millisecond * time.Duration(n)
	if m.cfg.TxnTimeoutMS > 0 {
		d = min(d, time.Duration(m.cfg.TxnTimeoutMS)*time.Millisecond)
	}
	return context.WithTimeout(ctx, d)
}

// setTxnReadOnly makes the open transaction txnID read-only. It must be the
// transaction's first statement (postgres refuses SET TRANSACTION after a
// query), which Batch guarantees. Runtime-written, so it does not pass the
// agent validator, which refuses SET.
func (m *Manager) setTxnReadOnly(ctx context.Context, txnID string) error {
	t := m.txnFor(txnID)
	if t == nil {
		return fmt.Errorf("no open transaction for this scope")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_, err := t.tx.ExecContext(ctx, "SET TRANSACTION READ ONLY")
	return err
}

// newBatchRoot is a fresh root for one batch's transaction key, standing where
// a run's root id stands in a sql_begin key.
func newBatchRoot() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("sqlmem: batch id: %w", err)
	}
	return batchTxnPrefix + hex.EncodeToString(b[:]), nil
}
