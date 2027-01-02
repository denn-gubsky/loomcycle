package main

import (
	"cmp"
	"context"
	"log/slog"
	"time"

	storepostgres "github.com/denn-gubsky/loomcycle/internal/store/postgres"
)

// startOnlineJobs does the work on large tables that the migrations leave out,
// beside the traffic. Like the migrations it runs by itself only with
// automatic migration on; otherwise the log says what is left to do.
func (b *boot) startOnlineJobs() {
	if _, ok := asPostgresStore(b.storeIface); !ok {
		return
	}
	dsn := cmp.Or(b.cfg.Storage.PgDirectDSN, b.cfg.Storage.PgDSN)
	if b.cfg.Storage.PgAutoMigrate {
		goSupervised(b.bgCtx, "postgres.online_jobs", func(ctx context.Context) {
			_ = storepostgres.RunOnlineJobs(ctx, dsn, true) // it logs; only shutdown ends it
		})
		return
	}
	ctx, cancel := context.WithTimeout(b.bgCtx, 10*time.Second)
	defer cancel()
	names, err := storepostgres.PendingOnlineJobs(ctx, dsn)
	if err != nil {
		slog.Warn("postgres: could not read which online jobs are left", "err", err)
		return
	}
	if len(names) > 0 {
		slog.Warn("postgres: online jobs are not done, so some listings use slower queries; run `loomcycle migrate online` (the server may keep running)", "jobs", names)
	}
}
