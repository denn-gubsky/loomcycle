package postgres

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// directPoolConns is the size of the pool past the pooler. It carries only the
// sweepers' advisory locks: one connection for each sweep that runs.
const directPoolConns = 4

// DirectPool is for what needs a connection of its own across statements,
// which a pooler in transaction mode does not give: session-level advisory
// locks. It is Pool when Config.DirectDSN named no other address.
func (s *Store) DirectPool() *pgxpool.Pool {
	if s.direct != nil {
		return s.direct
	}
	return s.pool
}

// openDirect opens the pool past the pooler, nil when DirectDSN names none.
// It refuses an address of another database: the two settings are changed
// apart, and a migration would change the wrong one.
func openDirect(ctx context.Context, pool *pgxpool.Pool, cfg Config) (*pgxpool.Pool, error) {
	if cfg.DirectDSN == "" || cfg.DirectDSN == cfg.DSN {
		return nil, nil
	}
	poolCfg, err := pgxpool.ParseConfig(cfg.DirectDSN)
	if err != nil {
		return nil, fmt.Errorf("parse direct DSN: %w", err)
	}
	poolCfg.MaxConns = directPoolConns
	poolCfg.MinConns = 0
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	direct, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("dial postgres directly: %w", err)
	}
	there, err := databaseIdentity(ctx, direct)
	if err != nil {
		direct.Close()
		return nil, fmt.Errorf("postgres direct address: %w", err)
	}
	here, err := databaseIdentity(ctx, pool)
	if err != nil {
		direct.Close()
		return nil, fmt.Errorf("postgres: %w", err)
	}
	if here != there {
		direct.Close()
		return nil, errors.New("postgres: storage.pg_direct_dsn does not reach the same database and schema as storage.pg_dsn on the same running server; correct it, or unset it")
	}
	return direct, nil
}

// databaseIdentity tells one running server's database and schema from another.
func databaseIdentity(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	var id string
	err := pool.QueryRow(ctx, `SELECT concat_ws('/', extract(epoch FROM pg_postmaster_start_time()), current_database(), current_schema())`).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("read which database this is: %w", err)
	}
	return id, nil
}

// prepareSchema migrates, or checks that the schema is current. Both lock with
// a session's advisory lock, so they go past the pooler.
func prepareSchema(cfg Config) error {
	dsn := cmp.Or(cfg.DirectDSN, cfg.DSN)
	if cfg.AutoMigrate {
		return MigrateUp(dsn)
	}
	return VerifySchemaCurrent(dsn)
}
