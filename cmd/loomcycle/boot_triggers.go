package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/help"
	"github.com/denn-gubsky/loomcycle/internal/lanegate"
	"github.com/denn-gubsky/loomcycle/internal/metrics"
	"github.com/denn-gubsky/loomcycle/internal/pause"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/scheduler"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// startPauseAndResume wires the pause manager (cluster-wide when
// clustered), fails the no-trace runs lost in the last stop, requeues the
// queued ones, and re-dispatches paused runs in the background.
func (b *boot) startPauseAndResume() {
	cfg := b.cfg
	storeIface := b.storeIface
	srv := b.srv
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// v0.8.17 PR 4: pause/resume/state HTTP endpoints. The Manager is
	// always constructed (cheap; one atomic + one channel) so the
	// endpoints respond rather than 503. A pause request names its own
	// timeout_ms; 0 here leaves the manager's pause.DefaultPauseTimeout for
	// one that does not.
	// pauseMgrRef stays nil unless storeIface is non-nil; the scheduler
	// branch below uses it to gate its tick on runtime state.
	var pauseMgrRef *pause.Manager
	if storeIface != nil {
		pauseMgr := pause.NewManager(storeIface, 0)
		pauseMgrRef = pauseMgr
		srv.SetPauseManager(pauseMgr)
		slog.Info("pause: manager wired", "default_timeout", pause.DefaultPauseTimeout)

		// v0.12.3 Phase 4: cluster-wide pause/resume. The pause
		// manager's cluster paths read/write a singleton runtime_state
		// row + publish on `loomcycle.pause`. Only active in cluster
		// mode; single-replica mode keeps the v0.11.x in-process path
		// byte-identical.
		if cfg.Env.ReplicaID != "" {
			pgStoreForPause, ok := asPostgresStore(storeIface)
			if !ok {
				fatal("coord: pause cluster wiring requires Postgres store (REPLICA_ID set + non-Postgres store — should have been caught by openStore)")
			}
			rss := coord.NewRuntimeStateStore(pgStoreForPause.Pool())
			// One second: the worst-case lag between a pause request and
			// another replica refusing new runs, for one row read a second.
			const pauseCacheTTL = time.Second
			pauseMgr.SetRuntimeStateStore(rss, pauseCacheTTL)
			// Reuse the same Backplane the cluster block constructed.
			// We can't directly reference `bp` here because it's
			// scoped to the cluster block above; instead read it via
			// srv's existing wiring (SetCoord stashed it).
			// Backplane is interface-typed; type-assert through the
			// known-only path via a separate fetch.
			//
			// Simpler approach: rather than re-fetch, do the pause
			// cluster wiring INSIDE the cluster block where `bp` is
			// in scope. We can't because pauseMgr isn't constructed
			// yet at that point. Solution: declare a package-private
			// hook on Server to retrieve the backplane.
			if bp := srv.Backplane(); bp != nil {
				pauseMgr.SetBackplane(bp)
				if err := pauseMgr.SubscribeBackplane(bgCtx, bp); err != nil {
					fatal("coord: pause backplane subscribe failed", "err", err)
				}
				slog.Info("coord: cluster pause/resume wired", "cache_ttl", pauseCacheTTL)
			}
		}
	}

	// F42 / RFC X Phase 2: re-dispatch any pause_state='paused' runs left in
	// the store at boot (crash recovery / restart on a restored data dir) by
	// reconstructing each run's loop from its transcript. One-shot, run after
	// the server is fully wired (providers/tools/cancel/steer/pause). In a
	// cluster, gate behind an advisory lock so exactly ONE replica resurrects
	// each run; single-replica runs it directly. The lock only orders booting
	// replicas: a run whose loop is still alive on another replica (parked at
	// a cluster pause) is left alone by ResumePausedRuns itself, which checks
	// the owner's heartbeat. Backgrounded so a long-lived resumed loop never
	// blocks the rest of boot.
	if storeIface != nil {
		// A no-trace run has nothing stored to resume from, so the ones this
		// process was running when it last stopped are lost. Say so on their
		// rows and release their idempotency keys, so a caller's retry runs
		// the work instead of being answered with a run that cannot finish.
		// Synchronous and first: nothing may resume or retry before it.
		if n, err := srv.FailLostNoTraceRuns(bgCtx, processStartedAt); err != nil {
			slog.Error("no-trace: could not fail the runs lost in the last stop", "err", err)
		} else if n > 0 {
			slog.Warn("no-trace: failed the runs lost in the last stop (not resumable); their idempotency keys are released", "runs", n)
		}
		// A run still queued for a slot when this process stopped lost its
		// wait with it. Each is queued again, in its old order, from the
		// request stored when it queued; one that cannot be (no request, or
		// sealed secrets this key cannot open) is failed with the reason and
		// its idempotency keys released.
		if n, failed, err := srv.RestartQueuedRuns(bgCtx, processStartedAt); err != nil {
			slog.Error("queue: could not restart the runs queued when loomcycle last stopped", "err", err)
		} else if n > 0 || failed > 0 {
			slog.Info("queue: the runs queued when loomcycle last stopped are queued again; those that could not be were failed", "requeued", n, "failed", failed)
		}
		// Team walks that wait in a walk group start as it gets room; the ones
		// stored before this boot too.
		safego.Go(bgCtx, "team.walk_queue_loop", func() { srv.RunWalkQueue(bgCtx) })
		safego.Go(bgCtx, "resume.boot_pass", func() {
			resume := func(ctx context.Context) error {
				n, warnings := srv.ResumePausedRuns(ctx)
				if n > 0 || len(warnings) > 0 {
					slog.Info("resume(boot): re-dispatched paused runs", "resumed", n, "flagged", len(warnings))
				}
				return nil
			}
			if advisoryLock != nil {
				if _, err := advisoryLock.TryRun(bgCtx, coord.LockKeyResumePausedRuns, resume); err != nil {
					slog.Error("resume(boot): advisory-gated resume failed", "err", err)
				}
			} else {
				_ = resume(bgCtx)
			}
		})

		// RFC ES F1: in a cluster, a replica that stops parks its runs and
		// leaves; nothing else would resume them until some replica boots. A
		// rolling update that starts the new replica before it stops the old
		// one boots nothing afterwards, so the parked runs would wait for the
		// next deploy. Every replica therefore also runs the resume pass
		// periodically, one at a time under the same lock. The pass leaves alone
		// a row this process holds or whose replica is still alive, so it picks
		// up only the runs a stopped or dead replica parked. Not while this
		// runtime is paused — an operator's cluster pause, or this replica's
		// own shutdown — when a resumed run would only park again. Without a
		// replicas table (single instance) there is no other replica, and the
		// boot pass is the only one.
		if advisoryLock != nil && cfg.Env.ReplicaID != "" && pauseMgrRef != nil {
			interval := cfg.Env.ReplicasSweepInterval
			if interval <= 0 {
				interval = time.Minute // the replicas sweeper's own default
			}
			mgr := pauseMgrRef
			goAdvisoryGatedSweeper(bgCtx, interval, advisoryLock, coord.LockKeyResumePausedRuns, "resume_paused",
				func(ctx context.Context) {
					resumeOrphanedPausedRuns(ctx, func() bool { return mgr.State() != pause.StateRunning }, srv.ResumePausedRuns)
				})
		}
	}

	b.pauseMgrRef = pauseMgrRef
}

// reconcileConfigTeams writes the yaml's teams into the store's shared tier
// (RFC GS P2), and retires the ones it wrote that the yaml no longer holds. It
// runs once, before the subscription sweep and the scheduler, so neither ever
// sees the previous boot's teams. In a cluster one replica writes them; the
// others would write the same rows.
//
// It does not stop the boot: a team the deployment refuses, or a name an
// operator already holds in the shared tier over the API, is left out and
// logged, and every other team and tenant is served.
func (b *boot) reconcileConfigTeams() {
	if b.storeIface == nil || b.srv == nil {
		return
	}
	reconcile := func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		rep, err := b.srv.ReconcileConfigTeams(ctx, b.cfg.Teams)
		for _, p := range rep.Conflicts {
			slog.Warn("config teams: a team of this name is already an operator's own in the shared tier; not replaced", "team", p.Name, "detail", p.Detail)
		}
		for _, p := range rep.Refused {
			slog.Error("config teams: team refused, not written", "team", p.Name, "detail", p.Detail)
		}
		if len(rep.Written)+len(rep.Restored)+len(rep.Retired) > 0 {
			slog.Info("config teams: reconciled", "written", rep.Written, "restored", rep.Restored, "retired", rep.Retired, "unchanged", len(rep.Unchanged))
		}
		if err != nil {
			slog.Error("config teams: reconcile failed", "err", err)
		}
		return nil
	}
	if b.advisoryLock != nil {
		if _, err := b.advisoryLock.TryRun(b.bgCtx, coord.LockKeyTeamConfigReconcile, reconcile); err != nil {
			slog.Error("config teams: advisory-gated reconcile failed", "err", err)
		}
		return
	}
	_ = reconcile(b.bgCtx)
}

// startTeamSubscriptions starts the armed team-subscription sweep when
// LOOMCYCLE_TEAM_SUBSCRIPTIONS is on.
func (b *boot) startTeamSubscriptions() {
	cfg := b.cfg
	storeIface := b.storeIface
	srv := b.srv
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// RFC CY L5: the armed-subscription sweep. A PROMOTED team whose entry
	// state is a Starter runs on its own when its source channel has work.
	//
	// DEFAULT OFF, deliberately. This is the only part of the runtime that
	// starts agent runs unprompted — turning it on turns the definition plane
	// into a spend commitment, because every message on a subscribed source
	// becomes a wave of runs. An operator should arrive at that on purpose.
	//
	// The sweep needs no arm/disarm bookkeeping: each tick asks the store which
	// teams are promoted, so promote arms and retire/delete disarm with no
	// runtime state to leak or reconcile after a crash.
	if cfg.Env.TeamSubscriptions && srv != nil && storeIface != nil {
		if advisoryLock != nil {
			// Cluster singleton per TEAM (not per process): exactly one replica
			// drives a given team at a time, and the lock is held across the
			// whole walk so a second tick cannot start a concurrent one.
			srv.SetAdvisoryLock(b.jobLock)
		}
		// The worst-case latency between a message landing on a subscribed
		// source and its wave starting; an idle sweep is one cheap query.
		const tick = 15 * time.Second
		safego.Go(bgCtx, "team_subscriptions.sweeper", func() {
			t := time.NewTicker(tick)
			defer t.Stop()
			for {
				select {
				case <-bgCtx.Done():
					return
				case <-t.C:
					// One sweep that panics costs that sweep, not the ones after it.
					safego.Run(bgCtx, "team_subscriptions.sweeper", func() {
						started, err := srv.SweepTeamSubscriptions(bgCtx)
						if err != nil {
							slog.Error("team-subscriptions: sweep failed", "err", err)
							return
						}
						if started > 0 {
							slog.Info("team-subscriptions: started walks", "walks", started)
						}
					})
				}
			}
		})
		slog.Info("team-subscriptions: enabled", "tick", tick, "cluster_gated", advisoryLock != nil)
	}
}

// startBootReconciles starts the one-shot background checks: team-local
// agent-name clashes and the help-topic search index.
func (b *boot) startBootReconciles() {
	helpSet := b.helpSet
	embedder := b.embedder
	storeIface := b.storeIface
	srv := b.srv
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// RFC BL P1: reconcile the boot-time help-topic search index. The go:embed
	// help corpus is immutable in-process (no hot-reload), so this is one-shot at
	// boot. Content-hash gated — an unchanged corpus re-embeds nothing; only
	// changed/new sections are re-embedded and removed sections pruned. No-op
	// without an embedder or vector support (help search then degrades to an
	// in-memory substring scan). Backgrounded so a first-boot full embed never
	// blocks the rest of boot; advisory-gated in a cluster so exactly ONE replica
	// re-embeds. Non-fatal: on any error help search just degrades.
	// A static agent added since a team was written can share a name with one
	// of that team's own agents; say so at boot rather than at the first walk.
	// Backgrounded and bounded: it reads every active team, and how many there
	// are — and how many agents each declares — is the tenants' to decide, so
	// it must not be able to hold up boot.
	if storeIface != nil {
		safego.Go(bgCtx, "teams.name_clash_check", func() {
			ctx, cancel := context.WithTimeout(bgCtx, 30*time.Second)
			defer cancel()
			srv.LogTeamLocalNameClashes(ctx)
		})
	}

	if storeIface != nil && helpSet != nil {
		safego.Go(bgCtx, "help.index_reconcile", func() {
			reconcile := func(ctx context.Context) error {
				// Indexing the help docs is maintenance: behind live runs.
				stats, err := help.ReconcileIndex(lanegate.WithBackground(ctx), helpSet, storeIface, embedder)
				if err != nil {
					slog.Error("help index: reconcile failed (search degrades)", "err", err)
					return nil // non-fatal — degrade, don't fail boot
				}
				switch {
				case stats.Degraded:
					slog.Warn("help index: no embedder/vector support — query uses in-memory substring scan")
				case stats.Written > 0 || stats.Pruned > 0 || stats.Failed > 0:
					slog.Info("help index: reconciled", "written", stats.Written, "pruned", stats.Pruned, "unchanged", stats.Unchanged, "failed", stats.Failed)
				default:
					slog.Info("help index: up to date (0 embed calls)", "sections", stats.Unchanged)
				}
				return nil
			}
			if advisoryLock != nil {
				if _, err := advisoryLock.TryRun(bgCtx, coord.LockKeyHelpIndexReconcile, reconcile); err != nil {
					slog.Error("help index: advisory-gated reconcile failed", "err", err)
				}
			} else {
				_ = reconcile(bgCtx)
			}
		})
	}
}

// startMetrics starts the process-resource metrics sampler and its sweeper
// when metrics are enabled.
func (b *boot) startMetrics() {
	cfg := b.cfg
	sem := b.sem
	storeIface := b.storeIface
	srv := b.srv
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// v0.8.x process-resource metrics sampler. Default OFF;
	// operator opts in with metrics.enabled in the yaml. When
	// enabled, samples loomcycle's CPU + memory usage at
	// cfg.Env.MetricsSampleInterval cadence while at least one
	// agent run is active (the semaphore's Stats() is the idle
	// gate — no DB write, no /proc read while idle).
	if cfg.Env.MetricsEnabled && storeIface != nil {
		metricsSampler := metrics.New(storeIface, sem, metrics.Config{
			Interval:      cfg.Env.MetricsSampleInterval,
			CollectSystem: cfg.Env.MetricsCollectSystem,
			ReplicaID:     cfg.Env.ReplicaID,
		})
		goSupervised(bgCtx, "metrics.sampler", metricsSampler.Run)
		srv.SetMetricsSampler(metricsSampler)
		slog.Info("metrics: sampler enabled",
			"interval", cfg.Env.MetricsSampleInterval, "system", cfg.Env.MetricsCollectSystem)
		if cfg.Env.MetricsRetentionDays > 0 {
			retentionDays := cfg.Env.MetricsRetentionDays
			goAdvisoryGatedSweeper(bgCtx, metricsSweepInterval, advisoryLock, coord.LockKeyMetricsSweeper, "metrics",
				func(ctx context.Context) {
					cutoff := time.Now().Add(-time.Duration(retentionDays) * 24 * time.Hour)
					swept, err := storeIface.MetricsSweep(ctx, cutoff)
					if err != nil {
						slog.Error("metrics sweep: failed", "err", err)
						return
					}
					if swept > 0 {
						slog.Info("metrics sweep: deleted expired rows", "rows", swept)
					}
				})
			slog.Info("metrics: sweeper enabled",
				"retention_days", cfg.Env.MetricsRetentionDays, "interval", metricsSweepInterval)
		} else {
			slog.Warn("metrics: sweeper disabled (retention=0)")
		}
	} else if cfg.Env.MetricsEnabled {
		slog.Warn("metrics: sampler disabled (no Store backend)")
	} else {
		slog.Info("metrics: sampler disabled (metrics.enabled is not true)")
	}
}

// startScheduler materializes the static schedules and starts the
// scheduler when it is enabled.
func (b *boot) startScheduler() {
	cfg := b.cfg
	storeIface := b.storeIface
	srv := b.srv
	sysPublisher := b.sysPublisher
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock
	pauseMgrRef := b.pauseMgrRef

	// Scheduler runtime. The sweeper goroutine fires due schedules from
	// the substrate (schedule_run_state table); with no ScheduleDef it has
	// nothing to fire. NIL MCPCaller is passed because mcp.call hook
	// dispatch is not wired — channel.publish + memory.set hooks work.
	if storeIface != nil && srv != nil {
		envAllowlist := cfg.SchedulerCredentialEnvAllowlist()
		schedCfg := scheduler.Config{
			TickInterval: time.Duration(cfg.Env.SchedulerTickSeconds) * time.Second,
			EnvAllowlist: envAllowlist,
			// RFC BL P2 consolidation fan-out caps. Zero here means "use the
			// scheduler's documented defaults" (Config.defaults()), so an operator
			// who sets neither env var still gets 32 targets / 4 concurrent.
			MaxConsolidationTargets:     cfg.Env.MaxConsolidationTargets,
			MaxConsolidationConcurrency: cfg.Env.MaxConsolidationConcurrency,
			// The agents declared `internal:` — the fan-out neither reads their
			// sessions as evidence of new work nor hands them to a pass. Passed
			// as names because internal/scheduler takes no config dependency.
			InternalAgents: cfg.InternalAgentNames(),
			// The same gate the runtime enforces: while it is on, an
			// operator-layer sweep's runs in other tenants may not spend the
			// operator's provider key.
			OperatorKeyRestriction: cfg.Env.OperatorKeyRestriction,
			// Names this replica on the slots it claims. Every replica may run
			// the scheduler: the slot claim fires each slot once.
			ReplicaID: cfg.Env.ReplicaID,
		}
		// Materialize static yaml `scheduled_runs:` into the substrate so
		// they fire autonomously — symmetric with dynamically-created
		// schedules (which seed run_state on promoted create). The sweeper's
		// due-query is substrate-only, so without this a yaml-only schedule
		// never fires. Idempotent + fork-respecting; runs before the sweeper
		// so the first tick already sees the seeded rows. A minimal tool
		// instance suffices (bootstrap needs only Store + Cfg).
		bootSched := &builtin.ScheduleDef{Store: storeIface, Cfg: cfg}
		bootCtx := tools.WithRunIdentity(bgCtx, tools.RunIdentityValue{AgentID: "scheduler-bootstrap"})
		if n, err := bootSched.BootstrapStaticSchedules(bootCtx); err != nil {
			slog.Error("scheduler: static-schedule bootstrap failed (continuing)", "err", err)
		} else if n > 0 {
			slog.Info("scheduler: materialized static schedules into the substrate", "schedules", n)
		}
		// Read-only: name any stored schedule whose runs execute outside its
		// owning tenant (a non-admin could author one before the guard).
		if warns, err := bootSched.ForeignExecTenantWarnings(bootCtx); err != nil {
			slog.Error("scheduler: execution-tenant audit failed (continuing)", "err", err)
		} else {
			for _, warn := range warns {
				slog.Warn("scheduler: " + warn)
			}
		}

		// srv satisfies runner.Runner via its RunOnce method (the same
		// seam HTTP + gRPC drive interactive runs through). pauseMgr is
		// guaranteed non-nil in this branch (storeIface != nil ⇒ pause
		// manager constructed earlier in this function).
		sched := scheduler.New(schedCfg, storeIface, srv, pauseMgrRef, nil, slog.Default())
		// Resolve on_complete: channel.publish to the channel's DECLARED scope
		// (F37 / RFC T) so a hook on a scope:global channel lands at global,
		// not under the run's user scope. Must be set before Start.
		// Adapt the server's channel def to the scheduler's DeclaredChannel:
		// the two packages meet here rather than importing each other for the
		// sake of one struct.
		sched.SetChannelScope(func(ctx context.Context, tenantID, name string) (scheduler.DeclaredChannel, bool) {
			def, ok := srv.ResolveChannelScope(ctx, tenantID, name)
			if !ok {
				return scheduler.DeclaredChannel{}, false
			}
			return scheduler.DeclaredChannel{
				Scope:       def.Scope,
				DefaultTTL:  def.DefaultTTL,
				MaxMessages: def.MaxMessages,
			}, true
		})
		// A schedule's channel writes go through the channel writer, which
		// decides from the channel's definition whether they are held.
		sched.SetChannelWriter(sysPublisher)
		// A `delivery: team` tick starts its walk through the server, which
		// owns the walk — the same instance that runs a tick's agent run.
		sched.SetTeamWalkStarter(srv)
		// RFC IC P4: a `delivery: sync` tick syncs a bound document through
		// the Document tool (nil when SQL Memory is off: such a tick fails).
		sched.SetDocumentSyncer(documentSyncer(b.documentTool))
		// A def whose author's account was disabled or removed fires nothing.
		sched.SetAuthorCheck(srv.TriggerAuthorRemoved)
		// RFC DZ: a concurrency_policy: replace slot cancels the schedule's
		// running run through the server, on whichever replica runs it.
		sched.SetRunCanceller(srv)
		// RFC BL P2 consolidation fan-out: the provider resolver decides
		// parallel-vs-serial dispatch (a local model runtime is serialized), and
		// the advisory lock makes exactly one replica per tick enumerate the
		// targets — otherwise every replica would dispatch a full fan-out and
		// burn N× the tokens. advisoryLock is nil in single-replica mode, which
		// leaves the fan-out correctly unguarded; guard the assignment so a
		// typed-nil never reaches the non-nil interface check.
		sched.SetProviderResolver(srv)
		if advisoryLock != nil {
			sched.SetFanoutCoordination(b.jobLock, coord.MemoryConsolidatorLockKey)
			// RFC DZ: one replica per tick finishes the scheduled runs whose
			// replica died. Only saves work — a run is finished once whoever
			// tries — so single-replica leaves it unguarded.
			sched.SetReconcileCoordination(advisoryLock, coord.LockKeyScheduleReconcile)
		}
		sched.Start(bgCtx)
		slog.Info("scheduler: enabled",
			"tick_seconds", cfg.Env.SchedulerTickSeconds, "env_allowlist_names", len(cfg.Env.SchedulerEnvAllowlist))
	} else {
		slog.Warn("scheduler: disabled (no Store backend or no HTTP server)")
	}
}

// logChannelSummary names the operator-declared channels at boot.
func (b *boot) logChannelSummary() {
	cfg := b.cfg

	// Boot summary of operator-declared channels. Mirrors the
	// "user_tiers: configured N — ..." line shape so operators see
	// the framework-primitive state at startup.
	if n := len(cfg.Channels); n > 0 {
		names := make([]string, 0, n)
		for name := range cfg.Channels {
			names = append(names, name)
		}
		sort.Strings(names)
		// Message kept verbatim: docs/PLAN.md quotes it.
		slog.Info(fmt.Sprintf("channels: configured %d — %s", n, strings.Join(names, " / ")), "channels", n)
	}
}

// Cadences of the background sweeps started below. Each only reclaims rows
// that reads already ignore (or, for ephemeral volumes, backstops an inline
// purge), so none is worth an operator setting.
const (
	metricsSweepInterval         = 15 * time.Minute
	dynamicAgentSweepInterval    = 15 * time.Minute
	ephemeralVolumeSweepInterval = 60 * time.Second
	workspaceSweepInterval       = 60 * time.Second
)

// startSessionGC starts the session-lock map GC and the resident
// sub-agent sweeper.
func (b *boot) startSessionGC() {
	srv := b.srv
	bgCtx := b.bgCtx

	// Session-lock map GC: prune entries idle ≥ 10 min, on a 5-min tick.
	// Map hygiene only; an idle lock holds a few hundred bytes.
	const (
		sessionGCInterval = 5 * time.Minute
		sessionGCMaxIdle  = 10 * time.Minute
	)
	goSupervised(bgCtx, "session_locks.gc", func(ctx context.Context) {
		srv.RunSessionLockGC(ctx, sessionGCInterval, sessionGCMaxIdle)
	})
	// RFC BK: idle-reap resident interactive sub-agents (per-replica; in-process
	// registry, no cluster coordination needed).
	goSupervised(bgCtx, "resident.sweeper", srv.RunResidentSweeper)

	b.sessionGCInterval = sessionGCInterval
	b.sessionGCMaxIdle = sessionGCMaxIdle
}

// startVolumeAndAgentSweepers starts the dynamic-agent TTL sweeper and the
// ephemeral-volume crash-recovery sweeper.
func (b *boot) startVolumeAndAgentSweepers() {
	cfg := b.cfg
	storeIface := b.storeIface
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// v0.8.15: LoomCycle MCP — when launched via `loomcycle mcp --config Y`,
	// expose the runtime as an MCP server over stdio alongside the HTTP
	// listener. Per the RFC, both surfaces run together; the HTTP server
	// keeps serving /healthz, /v1/*, and the Web UI while MCP clients
	// (Claude Code first) drive the same business logic through
	// Connector dispatch.
	//
	// The dynamic-agent TTL sweeper runs in BOTH default and mcp modes:
	// the dynamic_agents table is shared. operators who never use the
	// `register_agent` MCP tool simply have an empty table the sweeper
	// passes over with zero rows deleted.
	goAdvisoryGatedSweeper(bgCtx, dynamicAgentSweepInterval, advisoryLock, coord.LockKeyDynamicAgentSweeper, "dynamic_agents",
		func(ctx context.Context) {
			n, err := storeIface.DynamicAgentSweep(ctx)
			if err != nil {
				slog.Error("dynamic_agents sweep: failed", "err", err)
				return
			}
			if n > 0 {
				slog.Info("dynamic_agents sweep: deleted expired rows", "rows", n)
			}
		})
	slog.Info("dynamic_agents: sweeper enabled", "interval", dynamicAgentSweepInterval)

	// RFC AH Phase 2b ephemeral-volume crash-recovery sweeper. The inline
	// run-completion purge is the primary path; this backstops a host that
	// crashed before the inline purge ran. Each tick lists (root_run_id,
	// tenant_id) of TERMINAL-and-NOT-paused runs that still own ephemeral
	// rows, then runs the SAME fenced RemoveAll the inline purge uses +
	// deletes the rows. Cluster-gated so one replica per tick does the work.
	// Needs a dynamic_root to have anything to clean (no root → no ephemeral
	// volumes); skipped otherwise.
	if dynRoot, hasDynRoot := builtin.DynamicVolumeRoot(cfg); storeIface != nil && hasDynRoot {
		goAdvisoryGatedSweeper(bgCtx, ephemeralVolumeSweepInterval, advisoryLock, coord.LockKeyEphemeralVolumeSweeper, "ephemeral_volumes",
			func(ctx context.Context) {
				cands, err := storeIface.EphemeralVolumeSweepCandidates(ctx)
				if err != nil {
					slog.Error("ephemeral_volumes sweep: list candidates failed", "err", err)
					return
				}
				purged := 0
				for _, c := range cands {
					// Fenced RemoveAll of the per-run subtree (re-derived;
					// never a stored path). removed=false → already gone.
					if _, perr := builtin.PurgeEphemeralRunTree(dynRoot, c.RootRunID, "ephemeral sweeper"); perr != nil {
						slog.Error("ephemeral_volumes sweep: purge failed", "run_id", c.RootRunID, "err", perr)
						// Still drop the rows below — a purge fault must not
						// wedge the row forever (the dir may be partly gone).
					}
					if _, derr := storeIface.EphemeralVolumeDeleteByRun(ctx, c.RootRunID); derr != nil {
						slog.Error("ephemeral_volumes sweep: delete rows failed", "run_id", c.RootRunID, "err", derr)
						continue
					}
					purged++
				}
				if purged > 0 {
					slog.Info("ephemeral_volumes sweep: purged terminal run trees", "trees", purged)
				}
			})
		slog.Info("ephemeral_volumes: sweeper enabled", "interval", ephemeralVolumeSweepInterval, "dynamic_root", dynRoot)
		// RFC HE F2: a chat's inbox outlives its runs, so the row-driven sweep
		// above never removes it. This one walks the session inboxes on THIS
		// replica's disk, so it runs on every replica, not behind the lock.
		if b.srv != nil {
			goSupervised(bgCtx, "session_inbox.sweeper", b.srv.RunSessionInboxSweeper)
			slog.Info("session_inbox: sweeper enabled", "ttl", cfg.Env.FileSessionInboxTTL)
		}
	}

	// RFC GW workspace sweeper. The run-end release is the primary path;
	// this releases what runs that ended without it left (a core killed
	// mid-run), and the workspaces of runs whose row is gone, and marks lost
	// the workspaces of a worker no replica has seen for lost_after_s.
	// Cluster-gated: one replica per tick.
	if wsm := b.workspaces; wsm != nil {
		rule := workspacePrincipalRule(cfg.Workspace.Resolved().MCP, storeIface)
		goAdvisoryGatedSweeper(bgCtx, workspaceSweepInterval, advisoryLock, coord.LockKeyWorkspaceSweeper, "workspaces",
			func(ctx context.Context) { sweepWorkspaces(ctx, wsm, rule) })
		slog.Info("workspaces: sweeper enabled", "interval", workspaceSweepInterval)
	}
}

// sweepWorkspaces is one tick of the workspace sweeper.
func sweepWorkspaces(ctx context.Context, m *lifecycle.Manager, rule lifecycle.PrincipalRule) {
	if n, err := m.Sweep(ctx); err != nil {
		slog.Error("workspaces sweep: list candidates failed", "err", err)
	} else if n > 0 {
		slog.Info("workspaces sweep: released workspaces of ended runs", "count", n)
	}
	// The workspaces opened over the MCP server have no run: their own
	// release rule (RFC GW D35, P9 plan D-P9-1). Run whether or not the
	// tool is on now, so turning it off still ends what it opened.
	if n, err := m.SweepPrincipals(ctx, rule); err != nil {
		slog.Error("workspaces sweep: list MCP workspaces failed", "err", err)
	} else if n > 0 {
		slog.Info("workspaces sweep: released workspaces opened over MCP", "count", n)
	}
	if _, err := m.MarkLost(ctx); err != nil {
		slog.Error("workspaces sweep: lost check failed", "err", err)
	}
	// Exposures no request used for workspace.expose.idle_timeout_s (RFC
	// GW §5.3). The route also refuses one past it, so this only tidies.
	if n, err := m.SweepExposures(ctx); err != nil {
		slog.Error("workspaces sweep: list idle exposures failed", "err", err)
	} else if n > 0 {
		slog.Info("workspaces sweep: closed idle exposures", "count", n)
	}
}

// resumeOrphanedPausedRuns is one tick of the cluster resume sweep: unless the
// runtime is paused, it re-dispatches the paused rows no live replica holds.
// The pass logs what it did.
func resumeOrphanedPausedRuns(ctx context.Context, paused func() bool, resume func(context.Context) (int, []string)) {
	if !paused() {
		resume(ctx)
	}
}

// workspacePrincipalRule is the release rule of the workspaces opened over
// the MCP server: the operator's idle and lifetime bounds, and the end of the
// token that opened each (a token definition gone, retired or expired).
func workspacePrincipalRule(c config.WorkspaceMCPConfig, st store.Store) lifecycle.PrincipalRule {
	rule := lifecycle.PrincipalRule{
		Idle:        time.Duration(c.IdleReleaseS) * time.Second,
		MaxLifetime: time.Duration(c.MaxLifetimeS) * time.Second,
	}
	if st == nil {
		return rule
	}
	rule.TokenValid = func(ctx context.Context, id string) (bool, error) {
		// A principal declared in config (principals:) carries "cfg:<name>",
		// no token definition: it lives as long as the config does, and only
		// the two times end its workspaces. Read as a definition it would be
		// "gone", and released on the next tick.
		if strings.HasPrefix(id, "cfg:") {
			return true, nil
		}
		row, err := st.OperatorTokenDefGet(ctx, id)
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return row.ValidAt(time.Now()), nil
	}
	return rule
}

// documentSyncer is the Document tool as a trigger's sync seam, nil (a nil
// interface, not a nil pointer in one) when there is no Document tool, so a
// delivery=sync trigger reports it is not wired instead of panicking.
func documentSyncer(d *builtin.Document) runner.DocumentSyncer {
	if d == nil || d.SqlMem == nil {
		return nil
	}
	return triggerDocumentSyncer{d: d}
}

// triggerDocumentSyncer adapts the Document tool's SyncFromTrigger to the
// trigger seam. It lives here, in the wiring, so internal/tools/builtin does
// not import internal/runner (a sibling subsystem of the same layer).
type triggerDocumentSyncer struct{ d *builtin.Document }

// syncOutcomeMax bounds the op's answer a trigger logs or records.
const syncOutcomeMax = 300

func (s triggerDocumentSyncer) SyncDocument(ctx context.Context, in runner.DocumentSyncInput) (runner.DocumentSyncOutcome, error) {
	res, err := s.d.SyncFromTrigger(ctx, builtin.SyncTarget{
		TenantID: in.TenantID, Scope: in.Scope, ScopeID: in.UserID,
		DocumentID: in.DocumentID, UnderPath: in.UnderPath, Direction: in.Direction,
		Actor: in.ACLOwner, AllowedDirections: in.AllowedDirections,
	})
	if err != nil {
		return runner.DocumentSyncOutcome{}, err
	}
	msg := res.Text
	if len(msg) > syncOutcomeMax {
		msg = msg[:syncOutcomeMax] + "…"
	}
	return runner.DocumentSyncOutcome{OK: !res.IsError, Message: msg}, nil
}
