package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/golang-migrate/migrate/v4/source"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// A migration that waits for a table lock makes every later statement on that
// table wait behind it. So it waits a few seconds, lets the queue through and
// tries again.
const (
	migrationLockWait  = 5 * time.Second
	migrationRetryWait = 2 * time.Second
	migrationRetryFor  = 5 * time.Minute
)

// migrateUpLockKey keeps a second replica out between a try that timed out and
// the next one: golang-migrate lets its own lock go there, with the version
// marked dirty, and a replica that read that would refuse to start.
const migrateUpLockKey int64 = 0x6c6f6f6d6d696772 // "loommigr"

// lockWaitSource adds the wait limit to every up migration. SET LOCAL holds for
// the file's transaction: the file is sent as one message, which Postgres runs
// as one transaction. Set on the connection instead, the limit would also cover
// golang-migrate's own lock, which a replica must be able to wait for.
type lockWaitSource struct {
	source.Driver
	wait time.Duration
}

func (s lockWaitSource) ReadUp(version uint) (io.ReadCloser, string, error) {
	r, name, err := s.Driver.ReadUp(version)
	if err != nil {
		return nil, name, err
	}
	defer r.Close()
	text, err := io.ReadAll(r)
	if err != nil {
		return nil, name, err
	}
	set := fmt.Appendf(nil, "SET LOCAL lock_timeout = %d; ", s.wait.Milliseconds())
	return io.NopCloser(bytes.NewReader(append(set, text...))), name, nil
}

// withMigrateUpLock runs fn while no other process migrates up.
func withMigrateUpLock(ctx context.Context, dsn string, fn func() error) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return fmt.Errorf("migrate up: connect: %w", err)
	}
	defer conn.Close(context.WithoutCancel(ctx)) // and the lock with it
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrateUpLockKey); err != nil {
		return fmt.Errorf("migrate up: wait for another process's migration: %w", err)
	}
	return fn()
}

// migrateUpRetrying applies the pending migrations. One that could not get a
// lock in time changed nothing; it is marked not applied and tried again.
func migrateUpRetrying(m *migrate.Migrate, retryFor, pause time.Duration) error {
	giveUp := time.Now().Add(retryFor)
	for {
		err := m.Up()
		if err == nil || errors.Is(err, migrate.ErrNoChange) {
			return nil
		}
		if !isLockTimeout(err) {
			return err
		}
		version, dirty, verr := m.Version()
		if verr != nil || !dirty {
			return errors.Join(err, verr)
		}
		prev, perr := embeddedVersionBefore(version)
		if perr != nil {
			return errors.Join(err, perr)
		}
		if ferr := m.Force(prev); ferr != nil {
			return errors.Join(err, ferr)
		}
		if time.Now().After(giveUp) {
			return fmt.Errorf("migration %d could not lock a table for %s; a long transaction or another program holds it (see pg_stat_activity). Nothing of it was applied: %w", version, retryFor, err)
		}
		slog.Warn("postgres: a migration waits for a table lock; trying again", "version", version)
		time.Sleep(pause)
	}
}

func isLockTimeout(err error) bool {
	var merr database.Error // does not unwrap
	if errors.As(err, &merr) {
		err = merr.OrigErr
	}
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "55P03"
}

// embeddedVersionBefore is the migration before version, as Force takes it: -1
// for none.
func embeddedVersionBefore(version uint) (int, error) {
	versions, err := embeddedVersions()
	if err != nil {
		return 0, err
	}
	prev := database.NilVersion
	for _, v := range versions {
		if v < version && int(v) > prev {
			prev = int(v)
		}
	}
	return prev, nil
}
