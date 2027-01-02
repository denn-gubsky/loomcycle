package main

import (
	"log/slog"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
)

// buildProviders is boot phase 2: the provider set (behind its call
// scheduler) and the run-admission semaphore.
func (b *boot) buildProviders() {
	cfg := b.cfg

	// Everything built from cfg that obtains secrets at run time (an AWS
	// auth provider's credentials) registers them here; the holder points at
	// the server's redactor once that exists, and at the log redactor now.
	secrets := &secretSink{logs: b.logRedactor}
	cfg.SecretSink = secrets.register
	pr, err := newProviderResolver(cfg)
	if err != nil {
		fatal("provider resolver: building the providers failed", "err", err)
	}
	validateCodeAgents(cfg, pr)
	sem := concurrency.New(
		cfg.Concurrency.MaxConcurrentRuns,
		cfg.Concurrency.MaxQueueDepth,
		0, // no wait timeout: a run, and a direct request, waits until a slot frees
	).WithPerUserCap(cfg.Concurrency.MaxConcurrentRunsPerUser).
		WithQueuedPerUserCap(cfg.Concurrency.MaxQueuedRunsPerUser).
		WithTenantCap(cfg.Concurrency.MaxConcurrentRunsPerTenant).
		WithParkedCap(cfg.Concurrency.MaxParkedRuns)
	if cfg.Concurrency.MaxConcurrentRunsPerUser > 0 {
		slog.Info("concurrency: per-user cap enabled",
			"max_concurrent_runs_per_user", cfg.Concurrency.MaxConcurrentRunsPerUser,
			"max_queued_runs_per_user", cfg.Concurrency.MaxQueuedRunsPerUser,
			"global_cap", cfg.Concurrency.MaxConcurrentRuns)
	}
	if n := cfg.Concurrency.MaxConcurrentSubRuns; n > 0 {
		slog.Info("concurrency: sub-run cap enabled", "max_concurrent_sub_runs", n)
	}
	if n := cfg.Concurrency.MaxConcurrentRunsPerTenant; n > 0 {
		slog.Info("concurrency: per-tenant cap enabled", "max_concurrent_runs_per_tenant", n)
	}

	b.secrets = secrets
	b.pr = pr
	b.sem = sem
}
