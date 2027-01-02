package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// An online job is work on a large table that a migration may not do, because
// the boot and every write would wait for it. It runs while the cluster serves,
// by one process at a time, and outside the migration lock: a concurrent index
// build waits for the transactions that are open, and a replica waiting for
// that lock is one of them.
//
// Code that needs a job's result must work without it until the job is done.
type onlineJob struct {
	name string

	// index and table make it an index build: create is the statement, with
	// CONCURRENTLY and without IF NOT EXISTS. Done means the index is valid.
	index, table string
	create       string

	// run makes it any other work. It must be safe to start again from any
	// point. Done is recorded in online_jobs.
	run func(ctx context.Context, conn *pgx.Conn) error
}

// onlineJobs is every job, in the order they run. Never reuse a name.
var onlineJobs = slices.Concat(sessionActivityJobs, memoryKeyOrderJobs)

// memoryKeyOrderJobs index a scope's memory keys in byte order, for
// MemoryListAfter. Without the index a page reads and sorts the whole scope.
var memoryKeyOrderJobs = []onlineJob{
	{name: "memory_by_key_bytes", index: "memory_by_key_bytes", table: "memory",
		create: `CREATE INDEX CONCURRENTLY memory_by_key_bytes ON memory (tenant_id, scope, scope_id, key COLLATE "C")`},
}

// onlineJobsLockKey is held by the connection that does the work. When its
// process dies, Postgres may go on with the statement for a while; the lock
// stays with it, so nobody starts the same build beside it.
const onlineJobsLockKey int64 = 0x6c6f6f6d6f6e6c6e // "loomonln"

// onlineJobsRetry is how long a replica waits before it looks again, when
// another one runs the jobs or a job failed.
const onlineJobsRetry = time.Minute

// PendingOnlineJobs names the jobs this binary carries that are not done. dsn
// must not lead through a pooler in transaction mode: a session's lock does not
// work there (RunOnlineJobs).
func PendingOnlineJobs(ctx context.Context, dsn string) ([]string, error) {
	return pendingNames(ctx, dsn, onlineJobs)
}

func pendingNames(ctx context.Context, dsn string, jobs []onlineJob) ([]string, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("online jobs: connect: %w", err)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	var names []string
	for _, j := range jobs {
		done, err := j.done(ctx, conn)
		if err != nil {
			return nil, err
		}
		if !done {
			names = append(names, j.name)
		}
	}
	return names, nil
}

// RunOnlineJobs does every pending job and returns when all are done. While
// another process does them it waits. A failed job does not stop the ones after
// it; with retry it is tried again, otherwise its error is returned.
func RunOnlineJobs(ctx context.Context, dsn string, retry bool) error {
	return runOnlineJobs(ctx, dsn, onlineJobs, retry, onlineJobsRetry)
}

func runOnlineJobs(ctx context.Context, dsn string, jobs []onlineJob, retry bool, wait time.Duration) error {
	for {
		ran, err := onlineJobsPass(ctx, dsn, jobs)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case ran && err == nil:
			return nil
		case err != nil && !retry:
			return err
		case err != nil:
			slog.WarnContext(ctx, "postgres: online jobs are not done; trying again", "in", wait, "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// onlineJobsPass tries every pending job once. ran is false when another
// process holds the lock.
func onlineJobsPass(ctx context.Context, dsn string, jobs []onlineJob) (ran bool, err error) {
	// Mostly there is nothing to do, so look before taking the lock.
	pending, err := pendingNames(ctx, dsn, jobs)
	if err != nil {
		return false, err
	}
	if len(pending) == 0 {
		return true, nil
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return false, fmt.Errorf("online jobs: connect: %w", err)
	}
	defer conn.Close(context.WithoutCancel(ctx)) // and the lock with it
	// A limit meant for requests would stop a long build every time.
	if _, err := conn.Exec(ctx, `SET statement_timeout = 0; SET lock_timeout = 0`); err != nil {
		return false, fmt.Errorf("online jobs: %w", err)
	}
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, onlineJobsLockKey).Scan(&locked); err != nil {
		return false, fmt.Errorf("online jobs: lock: %w", err)
	}
	if !locked {
		return false, nil
	}
	var errs []error
	for _, j := range jobs {
		if err := j.do(ctx, conn); err != nil {
			errs = append(errs, fmt.Errorf("online job %s: %w", j.name, err))
			if ctx.Err() != nil || conn.IsClosed() {
				break
			}
		}
	}
	return true, errors.Join(errs...)
}

func (j onlineJob) do(ctx context.Context, conn *pgx.Conn) error {
	done, err := j.done(ctx, conn)
	if err != nil || done {
		return err
	}
	start := time.Now()
	slog.InfoContext(ctx, "postgres: online job started", "job", j.name)
	if _, err := conn.Exec(ctx, `INSERT INTO online_jobs (name, started_at) VALUES ($1, now())
		ON CONFLICT (name) DO UPDATE SET started_at = now(), done_at = NULL, error = ''`, j.name); err != nil {
		return err
	}
	if j.create != "" {
		err = j.buildIndex(ctx, conn)
	} else {
		err = j.run(ctx, conn)
	}
	if err != nil {
		if ctx.Err() == nil && !conn.IsClosed() {
			_, _ = conn.Exec(ctx, `UPDATE online_jobs SET error = $2 WHERE name = $1`, j.name, err.Error())
		}
		return err
	}
	if _, err := conn.Exec(ctx, `UPDATE online_jobs SET done_at = now() WHERE name = $1`, j.name); err != nil {
		return err
	}
	slog.InfoContext(ctx, "postgres: online job done", "job", j.name, "took", time.Since(start).Round(time.Millisecond))
	return nil
}

// buildIndex drops what a failed build left, which Postgres keeps as an invalid
// index that costs writes and serves no read, and builds the index.
func (j onlineJob) buildIndex(ctx context.Context, conn *pgx.Conn) error {
	// Found through the table: by its name alone it could be an index of
	// another schema on the search path.
	var left string
	err := conn.QueryRow(ctx, `SELECT format('%I.%I', n.nspname, c.relname)`+indexOfTable, j.index, j.table).Scan(&left)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("look for an unfinished index: %w", err)
	}
	if left != "" {
		if _, err := conn.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+left); err != nil {
			return fmt.Errorf("drop the unfinished index: %w", err)
		}
	}
	_, err = conn.Exec(ctx, j.create)
	return err
}

// indexOfTable finds index $1 of table $2.
const indexOfTable = ` FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace n ON n.oid = c.relnamespace
	WHERE c.relname = $1 AND i.indrelid = to_regclass($2)`

func (j onlineJob) done(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (done bool, err error) {
	if j.create != "" {
		err = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1`+indexOfTable+` AND i.indisvalid AND i.indisready)`, j.index, j.table).Scan(&done)
	} else {
		err = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM online_jobs WHERE name = $1 AND done_at IS NOT NULL)`, j.name).Scan(&done)
	}
	if err != nil {
		return false, fmt.Errorf("online job %s: is it done: %w", j.name, err)
	}
	return done, nil
}
