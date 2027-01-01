package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	lchttp "github.com/denn-gubsky/loomcycle/internal/api/http"
	webhookapi "github.com/denn-gubsky/loomcycle/internal/api/webhook"
	"github.com/denn-gubsky/loomcycle/internal/authwatch"
	"github.com/denn-gubsky/loomcycle/internal/changesub"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/heartbeat"
	"github.com/denn-gubsky/loomcycle/internal/limits"
	memory "github.com/denn-gubsky/loomcycle/internal/memory"
	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/retention"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/usage"
	"github.com/denn-gubsky/loomcycle/internal/webhookout"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// startBackground is boot phase 8, first part: the shared background
// context every later goroutine runs under (cancelled first at shutdown),
// the webhook sweeper and delivery-count flusher, and the heartbeat runner.
func (b *boot) startBackground() {
	heartbeatRunner := b.heartbeatRunner
	heartbeatSpecs := b.heartbeatSpecs
	webhookReceiver := b.webhookReceiver

	// Background goroutines (heartbeat sweeper + session-lock map GC)
	// share a single ctx tied to the signal handler below — graceful
	// shutdown cancels them alongside the HTTP server. We rely on the
	// goroutines to exit promptly on ctx.Done(); both are documented
	// to do so in their packages.
	bgCtx, bgCancel := context.WithCancel(context.Background())
	b.addCleanup(bgCancel)
	// Work the server starts on its own (a busy-session resume retry) stops
	// with the background goroutines.
	b.srv.SetLifetime(bgCtx)
	if !b.bootAuthConfigured {
		startOpenModeWarning(bgCtx, openModeWarnInterval, b.srv.AuthConfiguredErr, slog.Default())
	}

	// Webhook delivery counters: each replica adds what it counted every
	// half minute (never per delivery — the receiver answers unauthenticated
	// requests); the shutdown below flushes the last of them.
	// countFlusherDone closes when the flusher has returned; the final flush
	// below waits for it, so the two never run at once.
	countFlusherDone := make(chan struct{})
	if webhookReceiver != nil {
		goSupervised(bgCtx, "webhook.sweeper", func(ctx context.Context) {
			webhookReceiver.RunSweeper(ctx, webhookapi.SweepInterval)
		})
		safego.Go(bgCtx, "webhook.count_flusher", func() {
			defer close(countFlusherDone)
			superviseLoop(bgCtx, "webhook.count_flusher", func(ctx context.Context) {
				webhookReceiver.RunCountFlusher(ctx, webhookapi.CountFlushInterval)
			}, supervisedRestartMin, supervisedRestartMax)
		})
	} else {
		close(countFlusherDone)
	}

	// v0.8.6 heartbeat runner — start AFTER bgCtx is available so
	// bgCancel() on SIGTERM (or a future pause hook) cancels the
	// heartbeat goroutines naturally.
	if heartbeatRunner != nil {
		slog.Info("system channels: starting heartbeat goroutines", "goroutines", len(heartbeatSpecs))
		heartbeatRunner.Start(bgCtx)
	}

	// OAuth device pollers end with the background work.
	b.oauthMgr.SetBackground(bgCtx)

	b.bgCtx = bgCtx
	b.bgCancel = bgCancel
	b.countFlusherDone = countFlusherDone
}

// startCluster wires multi-replica coordination when LOOMCYCLE_REPLICA_ID
// is set: the backplane, replica heartbeat, DB-backed user quotas, the
// cross-replica cancel / steer / turn-cancel coordinators, bus fanout, the
// replicas sweeper and the cluster session lock. advisoryLock stays nil in
// single-replica mode.
func (b *boot) startCluster() {
	cfg := b.cfg
	sem := b.sem
	storeIface := b.storeIface
	srv := b.srv
	bgCtx := b.bgCtx

	// v0.12.0 multi-replica HA foundation. Activates only when the
	// operator sets LOOMCYCLE_REPLICA_ID. openStore already guards
	// against SQLite + cluster mode, so reaching here with a non-
	// empty ReplicaID guarantees a Postgres store.
	//
	// advisoryLock is declared outside the cluster block so the
	// sweeper launch sites below can pass it as nil in single-replica
	// mode (no locking) or the real *AdvisoryLock in cluster mode
	// (only one replica sweeps per tick). v0.12.4 Phase 5.
	var advisoryLock *coord.AdvisoryLock
	if cfg.Env.ReplicaID != "" {
		pgStore, ok := asPostgresStore(storeIface)
		if !ok {
			fatal("coord: REPLICA_ID set but store is not *storepostgres.Store (openStore guard bypassed?)")
		}
		if err := directDSNNeedsLeases(cfg); err != nil {
			fatal("coord: session lock", "err", err)
		}
		bp, err := coord.NewPostgresBackplane(coord.PostgresBackplaneConfig{
			Pool:      pgStore.Pool(),
			DSN:       cmp.Or(cfg.Storage.PgDirectDSN, cfg.Storage.PgDSN), // LISTEN
			ReplicaID: cfg.Env.ReplicaID,
		})
		if err != nil {
			fatal("coord: backplane init failed", "err", err)
		}
		b.addCleanup(func() {
			if err := bp.Close(); err != nil {
				slog.Warn("coord: backplane close failed", "err", err)
			}
		})
		replicaStore := coord.NewReplicaStore(pgStore.Pool())
		sessionLock, err := resolveSessionLock(bgCtx, replicaStore, cfg.Cluster.SessionLock, cfg.Env.ReplicaID, cfg.Env.ReplicasStaleAfter)
		if err != nil {
			fatal("coord: session lock", "err", err)
		}
		hostname, _ := os.Hostname()
		hb := coord.NewHeartbeat(replicaStore, coord.HeartbeatConfig{
			ReplicaID: cfg.Env.ReplicaID,
			Hostname:  hostname,
			Version:   buildVersion,

			SessionLock: sessionLock,
			StaleAfter:  cfg.Env.ReplicasStaleAfter,
			// Another process claimed this id: stop admitting new runs on
			// every surface (the runs in flight finish), until a restart.
			OnTakenOver: srv.SetReplicaIDClash,
		})
		// Claimed here, synchronously, before this process resumes, re-queues
		// or admits any run: a claim that finds an earlier process's row under
		// this id (a restart inside the stale window) reaps that process's
		// runs and slots, and must not mistake this process's runs for them.
		// A failure is not fatal: the heartbeat claims at its first beat
		// without the reap, and the sweepers and slot recount catch up.
		claimCtx, claimCancel := context.WithTimeout(bgCtx, 30*time.Second)
		if err := hb.Claim(claimCtx, processStartedAt); errors.Is(err, coord.ErrSessionLockMismatch) {
			fatal("coord: this replica would lock sessions in another way than the live ones; stop every replica, set cluster.session_lock alike, and start them", "err", err)
		} else if err != nil {
			slog.Warn("coord: claiming the replica id at boot failed; an earlier process's runs are left to the sweepers", "replica", cfg.Env.ReplicaID, "err", err)
		}
		claimCancel()
		// Joined before the pool closes (a cleanup, so it runs before the
		// store's): the heartbeat's shutdown DELETE of this replica's row must
		// land. A row it leaves behind ages into the replicas sweeper, which
		// reads this replica as dead (RFC ES F1).
		hbDone := make(chan struct{})
		safego.Go(bgCtx, "coord.heartbeat", func() {
			defer close(hbDone)
			superviseLoop(bgCtx, "coord.heartbeat", hb.Run, supervisedRestartMin, supervisedRestartMax)
		})
		bgCancel := b.bgCancel
		b.addCleanup(func() {
			bgCancel() // a no-op after the shutdown; ends the heartbeat on any other exit
			select {
			case <-hbDone:
			case <-time.After(heartbeatJoinTimeout):
				slog.Warn("coord: the heartbeat's shutdown DELETE did not finish in time", "timeout", heartbeatJoinTimeout)
			}
		})
		// Wire the cluster view onto /healthz. Phase 1 ships the
		// backplane behind the interface but with no live publisher/
		// subscriber — Phase 2+ adds those.
		srv.SetCoord(bp, replicaStore, cfg.Env.ReplicaID)

		// v0.12.1 Phase 2: cluster-wide per-user fairness. Replaces the
		// in-process perUser counter inside Semaphore with a DB-backed
		// user_quotas atomic counter. No-op when MaxConcurrentRunsPerUser
		// is 0 (per-user check disabled); the wiring is unconditional
		// because WithUserQuotaStore is cheap and the gate is only
		// reached when perUserActive evaluates true.
		quotaStore := coord.NewUserQuotaStore(pgStore.Pool())
		sem.WithUserQuotaStore(quotaStore)

		// The cap on a tenant's runs counts over the cluster too. Wired whether
		// or not it is set: a config reload can set it.
		tenantRuns := coord.NewTenantRunStore(pgStore.Pool(), cfg.Env.ReplicaID)
		clearCtx, clearCancel := context.WithTimeout(bgCtx, 10*time.Second)
		if err := tenantRuns.Clear(clearCtx); err != nil {
			slog.Warn("coord: clearing an earlier process's tenant run counts failed; until this replica writes a tenant's own it counts more runs than there are", "err", err)
		}
		clearCancel()
		sem.WithTenantGate(tenantRuns)
		goSupervised(bgCtx, "coord.tenant_run_sync", func(ctx context.Context) {
			sem.RunTenantSync(ctx, tenantSyncInterval)
		})

		// v0.12.2 Phase 3: cross-replica cancel coordinator. When a
		// cancel hits a replica that doesn't own the run, the registry
		// delegates to CancelCoordinator.CancelRemote which broadcasts
		// on the backplane + awaits an ack from the owning replica.
		// Two long-lived subscribers carry the wire side: one listens
		// for incoming cancel requests (RunCancelSubscriber), the other
		// receives acks (RunAckSubscriber).
		// How long a cancel waits for the owning replica's ack before it
		// answers owner_replica_unreachable: several backplane round trips,
		// short enough for a caller to wait on.
		const ackTimeout = 5 * time.Second
		cancelCoord, err := coord.NewCancelCoordinator(coord.CancelCoordinatorConfig{
			Backplane:    bp,
			ReplicaID:    cfg.Env.ReplicaID,
			Store:        pgStore,
			ReplicaStore: replicaStore,
			AckTimeout:   ackTimeout,
		})
		if err != nil {
			fatal("coord: cancel coordinator init failed", "err", err)
		}
		// A cancel for a run whose replica is recorded dead ends the run the
		// way the server ends any run no live loop holds.
		cancelCoord.SetOwnerGoneFinisher(srv.FinishRunOwnerGone)
		srv.CancelRegistry().SetClusterCanceller(cancelCoord)
		cancelReg := srv.CancelRegistry()
		goSupervised(bgCtx, "coord.cancel_subscriber", func(ctx context.Context) {
			cancelCoord.RunCancelSubscriber(ctx, cancelReg)
		})
		goSupervised(bgCtx, "coord.cancel_ack_subscriber", cancelCoord.RunAckSubscriber)

		// Cross-replica operator steering (the twin of cancel): a
		// POST /v1/runs/{run_id}/input that lands on a replica not running the
		// target run routes over the backplane to the owning replica.
		if steerReg := srv.SteerRegistry(); steerReg != nil {
			steerCoord, err := coord.NewSteerCoordinator(coord.SteerCoordinatorConfig{
				Backplane:    bp,
				ReplicaID:    cfg.Env.ReplicaID,
				Store:        pgStore,
				ReplicaStore: replicaStore,
				AckTimeout:   ackTimeout,
			})
			if err != nil {
				fatal("coord: steer coordinator init failed", "err", err)
			}
			steerReg.SetClusterSteerer(steerCoord)
			goSupervised(bgCtx, "coord.steer_subscriber", func(ctx context.Context) {
				steerCoord.RunSteerSubscriber(ctx, steerReg)
			})
			goSupervised(bgCtx, "coord.steer_ack_subscriber", steerCoord.RunSteerAckSubscriber)
		}

		// Cross-replica turn-cancel (RFC BH P3a; the twin of cancel/steer): a
		// POST /v1/runs/{run_id}/cancel that lands on a replica not running the
		// target run routes over the backplane to the owning replica by
		// runs.replica_id, so a turn-cancel works cluster-wide.
		if tcReg := srv.TurnCancelRegistry(); tcReg != nil {
			tcCoord, err := coord.NewTurnCancelCoordinator(coord.TurnCancelCoordinatorConfig{
				Backplane:    bp,
				ReplicaID:    cfg.Env.ReplicaID,
				Store:        pgStore,
				ReplicaStore: replicaStore,
				AckTimeout:   ackTimeout,
			})
			if err != nil {
				fatal("coord: turn-cancel coordinator init failed", "err", err)
			}
			tcReg.SetClusterCanceller(tcCoord)
			goSupervised(bgCtx, "coord.turncancel_subscriber", func(ctx context.Context) {
				tcCoord.RunTurnCancelSubscriber(ctx, tcReg)
			})
			goSupervised(bgCtx, "coord.turncancel_ack_subscriber", tcCoord.RunTurnCancelAckSubscriber)
		}

		// v0.12.3 Phase 4: runstate + channel bus backplane fanout.
		// Both buses were constructed earlier (lines ~1003/1012) and
		// wired into the server via SetRunStateBus / SetChannelBus.
		// Here we add the cluster-mode fanout: every local Publish/
		// Notify also goes onto the backplane so remote replicas wake
		// their local subscribers (PostgresBackplane self-filter
		// prevents the originator from looping).
		if rsb := srv.RunStateBus(); rsb != nil {
			rsb.SetBackplane(bp)
			if err := rsb.SubscribeBackplane(bgCtx, bp); err != nil {
				fatal("coord: runstate bus subscribe failed", "err", err)
			}
		}
		if cb := srv.ChannelBus(); cb != nil {
			cb.SetBackplane(bp)
			if err := cb.SubscribeBackplane(bgCtx, bp); err != nil {
				fatal("coord: channel bus subscribe failed", "err", err)
			}
		}
		if b.fluidEffects != nil {
			if err := b.fluidEffects.Join(bgCtx, bp); err != nil {
				fatal("coord: surface effects subscribe failed", "err", err)
			}
		}
		// RFC L Decision 11: flush the local auth-token cache when a peer
		// replica creates/rotates/retires a token.
		if err := srv.SubscribeTokenInvalidations(bgCtx, bp); err != nil {
			fatal("coord: token-cache invalidation subscribe failed", "err", err)
		}
		// A tenant telemetry policy written on a peer replica: reload that
		// tenant's export here at once (the minute refresh is the backstop).
		if m := b.tenantTelemetry; m != nil {
			m.SetBackplane(bp)
			if err := m.Subscribe(bgCtx, bp); err != nil {
				fatal("coord: tenant telemetry invalidation subscribe failed", "err", err)
			}
		}
		// RFC IU: re-read the stored model configuration when a peer replica
		// changed it (the minute refresh is the backstop).
		if m := srv.ModelConfigManager(); m != nil {
			if err := m.Subscribe(bgCtx, bp); err != nil {
				fatal("coord: model configuration invalidation subscribe failed", "err", err)
			}
		}
		// RFC EY: drop a tenant's compiled ACL sets when a peer replica
		// changed its rules, groups or bindings.
		if r := srv.ACLResolver(); r != nil {
			if err := r.Subscribe(bgCtx, bp); err != nil {
				fatal("coord: acl invalidation subscribe failed", "err", err)
			}
		}

		// v0.12.4 Phase 5: advisory-lock helper + replicas TTL sweeper.
		// AdvisoryLock gates the other sweepers below; ReplicasSweeper
		// reaps dead replicas + closes Phases 2 and 3 crash-safety gaps.
		advisoryLock = coord.NewAdvisoryLock(pgStore.DirectPool())
		if cfg.Storage.SeparateDirectDSN() {
			advisoryLock.ReserveForUrgent()
		}
		replicasSweeper := coord.NewReplicasSweeper(pgStore.Pool(), coord.ReplicasSweeperConfig{
			Lock:       advisoryLock,
			ReplicaID:  cfg.Env.ReplicaID,
			Interval:   cfg.Env.ReplicasSweepInterval,
			StaleAfter: cfg.Env.ReplicasStaleAfter,
		})
		goSupervised(bgCtx, "coord.replicas_sweeper", replicasSweeper.Run)

		b.advisoryLock = advisoryLock
		lockName := b.startSessionLock(pgStore, sessionLock)

		// Message kept verbatim: examples/cluster/README.md quotes it.
		slog.Info(fmt.Sprintf("coord: cluster mode active — replica_id=%s heartbeat=30s backplane=postgres-listen-notify user_quotas=db-backed cancel_ack_timeout=%s bus_fanout=on singleton_sweepers=on session_lock=%s", cfg.Env.ReplicaID, ackTimeout, lockName),
			"replica_id", cfg.Env.ReplicaID, "cancel_ack_timeout", ackTimeout)
	}

	b.advisoryLock = advisoryLock
}

// tenantSyncInterval is how often a replica writes its tenants' run counts
// again. Only a replica whose rows were deleted while it lived needs it.
const tenantSyncInterval = 30 * time.Second

// memorySweepInterval is how often expired Memory entries are deleted. Reads
// skip expired entries, so the sweep only keeps the table small.
const memorySweepInterval = 15 * time.Minute

// channelsSweepInterval is how often expired channel messages are deleted and
// expired interruptions timed out. Reads skip both, as for Memory.
const channelsSweepInterval = 15 * time.Minute

// startRunSweepers starts the sweepers that must see advisoryLock: the
// heartbeat sweeper, the channel-hook worker, the configured-run sweeper,
// and the usage and retention sweepers.
func (b *boot) startRunSweepers() {
	cfg := b.cfg
	channelScheduler := b.channelScheduler
	documentTool := b.documentTool
	interruptionTool := b.interruptionTool
	storeIface := b.storeIface
	srv := b.srv
	sqlMemMgr := b.sqlMemMgr
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// Heartbeat sweeper — must run AFTER the cluster block so it can
	// pick up the advisoryLock (v0.12.4 Phase 5). In single-replica
	// mode advisoryLock stays nil and the sweeper's lock-gating branch
	// is bypassed — behavior identical to v0.11.x.
	if storeIface != nil {
		// Interval is left to the sweeper's own 60s default.
		hbCfg := heartbeat.Config{
			StaleAfter: cfg.Env.HeartbeatStaleAfter,
		}
		// Only assign the interface field when we have a non-nil
		// pointer — assigning a typed-nil *coord.AdvisoryLock to the
		// interface would yield a non-nil interface value whose
		// underlying pointer is nil, causing the sweeper's nil-check
		// to incorrectly think a lock was wired.
		if advisoryLock != nil {
			hbCfg.AdvisoryLock = advisoryLock
			hbCfg.AdvisoryLockKey = coord.LockKeyHeartbeatSweeper
		}
		sweeper := heartbeat.New(storeIface, hbCfg)
		goSupervised(bgCtx, "heartbeat.sweeper", sweeper.Run)
	} else {
		slog.Warn("heartbeat: sweeper disabled (no Store)")
	}

	// Channel hooks: the worker that decides the messages of channels that
	// carry hooks. Every replica runs one; per-message leases share the work.
	// A channel with no hooks gives it nothing to do.
	hookOwner := cfg.Env.ReplicaID
	if hookOwner == "" {
		host, _ := os.Hostname()
		hookOwner = fmt.Sprintf("%s-%d", host, os.Getpid())
	}
	if srv != nil && storeIface != nil {
		slog.Info("channel hooks: worker started", "owner", hookOwner)
		goSupervised(bgCtx, "channelhooks.worker", srv.NewChannelHookWorker(hookOwner, channelScheduler, interruptionTool).Run)
	}

	// Outbound webhooks (RFC HX): the outbox that makes queued sends. Every
	// replica runs one; per-delivery leases share the work, and with nothing
	// queued it only polls.
	if b.webhookOutbox != nil && storeIface != nil {
		goSupervised(bgCtx, "webhookout.outbox", b.webhookOutbox.Run)
		// The channel feed (RFC HX P4): queues each message of a channel
		// bound to outbound webhooks for the outbox. Every replica runs one;
		// a message's delivery id is its own, so two replicas queue it once.
		// With no channel bound it reads the channel definitions and stops.
		if srv != nil {
			feed := webhookout.NewChannelFeed(webhookout.ChannelFeedConfig{
				Store: storeIface, Sender: b.webhookSender, Static: srv.StaticChannels,
				MaxPending: func() int { return cfg.OutboundWebhooks.Resolved().MaxPendingPerTenant },
				Kick:       b.webhookOutbox.Kick,
				Audit: func(l webhookout.Line) {
					if b.webhookOutAudit != nil {
						b.webhookOutAudit(l)
					}
				},
			})
			goSupervised(bgCtx, "webhookout.channelfeed", feed.Run)
		}
	}

	// RFC DI D5: discard configured runs (drafts) older than their TTL. Each
	// discard is one guarded transaction, so every replica may run it without
	// a lock; LOOMCYCLE_CONFIGURED_RUN_TTL_MS=0 turns it off.
	if srv != nil && storeIface != nil && cfg.Env.ConfiguredRunTTL > 0 {
		goSupervised(bgCtx, "configured_runs.sweeper", srv.RunConfiguredRunSweeper)
	}

	// The usage and retention sweepers below keep the settings they are
	// started with; the server reports those, not a later reload's.
	if srv != nil {
		srv.SetRetentionRunning(lchttp.RetentionRunningFrom(cfg.Env))
		srv.SetSurfaceMediaRunning(lchttp.SurfaceMediaRunningFrom(cfg.Workspace)) // as the Surface tool
	}

	// Usage rollup-and-prune sweeper (RFC AV Phase 2b) — same placement
	// rationale as the heartbeat sweeper above: runs AFTER the cluster
	// block so it can pick up the advisoryLock. In single-replica mode
	// advisoryLock stays nil and the sweeper's lock-gating branch is
	// bypassed. Pruning is a compaction to daily usage_archive buckets,
	// not data loss — billing totals are preserved.
	if storeIface != nil {
		// Interval is left to the sweeper's own hourly default.
		uCfg := usage.Config{
			DetailRetention: cfg.Env.UsageDetailRetention,
		}
		// Same typed-nil guard as the heartbeat block: only assign the
		// interface field from a non-nil pointer, or the sweeper's
		// nil-check would see a non-nil interface wrapping a nil pointer.
		if advisoryLock != nil {
			uCfg.AdvisoryLock = advisoryLock
			uCfg.AdvisoryLockKey = coord.LockKeyUsageSweeper
		}
		usageSweeper := usage.New(storeIface, uCfg)
		goSupervised(bgCtx, "usage.sweeper", usageSweeper.Run)
	} else {
		slog.Warn("usage: sweeper disabled (no Store)")
	}

	// RFC BM data-retention sweeper — same placement rationale as the usage
	// sweeper above (runs AFTER the cluster block so it can pick up the
	// advisoryLock). OPT-IN (default OFF): destructive (it deletes retired def
	// versions), unlike the lossless usage rollup. When the mode is
	// export+prune each version is written to the export dir before deletion.
	// The audit stream's retention (RFC FZ Part E) is its own knob and runs on
	// this sweeper even when the RFC BM families are off; it then gets a
	// config holding only the audit fields, so no other family's env setting
	// is picked up behind retention.enabled's back.
	auditKeys := b.auditRetentionKeys
	if !cfg.Env.RetentionEnabled && auditKeys != nil && storeIface != nil {
		rCfg := retention.Config{
			Interval:    cfg.Env.RetentionInterval,
			AuditMaxAge: cfg.Env.AuditRetention,
			AuditKeys:   auditKeys,
		}
		if advisoryLock != nil {
			rCfg.AdvisoryLock = advisoryLock
			rCfg.AdvisoryLockKey = coord.LockKeyRetentionSweeper
		}
		goSupervised(bgCtx, "retention.sweeper", retention.New(storeIface, rCfg).Run)
	} else if cfg.Env.RetentionEnabled && storeIface != nil {
		rCfg := retention.Config{
			Interval:      cfg.Env.RetentionInterval,
			DefsMode:      cfg.Env.RetentionDefsMode,
			DefsMaxAge:    cfg.Env.RetentionDefsMaxAge,
			DefsKeepLastN: cfg.Env.RetentionDefsKeepLastN,
			// RFC BM Phase 2 aged-chat archiver (opt-in; default OFF).
			ChatsMode:       cfg.Env.RetentionChatsMode,
			ChatsMaxAge:     cfg.Env.RetentionChatsMaxAge,
			MaxPassDuration: cfg.Env.RetentionMaxPassDuration,
			// The runtime's own maintenance chats age out faster, and are deleted
			// rather than exported. Same static-config resolution the consolidator
			// and History use, so all three agree on what "internal" means.
			ChatsInternalMaxAge: retention.InternalChatsMaxAge,
			InternalAgents:      cfg.InternalAgentNames(),
			// RFC BM Phase 3 retired-agent memory reclamation (opt-in; default OFF).
			MemMode:   cfg.Env.RetentionMemMode,
			MemMaxAge: cfg.Env.RetentionMemMaxAge,
			// RFC BL P4d class-aware memory-CONTENT prune (opt-in; default OFF).
			MemContentMode:     cfg.Env.RetentionMemContentMode,
			EmptyDossierMode:   cfg.Env.RetentionEmptyDossierMode,
			EmptyDossierMaxAge: cfg.Env.RetentionEmptyDossierMaxAge,
			MemContentMaxAge:   cfg.Env.RetentionMemContentMaxAge,
			ExportDir:          cfg.Env.RetentionExportDir,
			AuditMaxAge:        cfg.Env.AuditRetention,
			AuditKeys:          auditKeys,
		}
		// SQL-Memory scope reclamation needs the manager; nil (SQL Memory off) is
		// fine — the mem sweep then reclaims base memory + dirents only. Typed-nil
		// guard: only assign the interface field from a non-nil pointer.
		if sqlMemMgr != nil {
			// The document plane's view: the one statement the sweeper writes
			// (the archival span snapshot) updates chunk_memory_meta, a Document
			// table, which lives on that plane (its own schema on postgres, its own
			// file on sqlite). Listing, export and drop cover the whole scope from
			// either view.
			rCfg.SQLMem = sqlMemMgr.DocPlane()
			// The content prune needs the Document tool, which owns the chunk cascade —
			// the family stays off without it, so a deployment with no SQL Memory is
			// unaffected. Same typed-nil discipline as the interface assignments around it.
			if documentTool != nil {
				rCfg.ChunkPruner = documentTool
			}
		}
		// Same typed-nil guard as the usage block: only assign the interface field
		// from a non-nil pointer, or the sweeper's nil-check would see a non-nil
		// interface wrapping a nil pointer.
		if advisoryLock != nil {
			rCfg.AdvisoryLock = advisoryLock
			rCfg.AdvisoryLockKey = coord.LockKeyRetentionSweeper
		}
		retentionSweeper := retention.New(storeIface, rCfg)
		goSupervised(bgCtx, "retention.sweeper", retentionSweeper.Run)
	} else {
		slog.Info("retention: sweeper disabled (retention.enabled is not true in the yaml, or no Store)")
	}

	// RFC HW: deleted documents and chunks, and previous Memory values, past
	// storage.deleted_retention_days are removed for good. On whenever there is
	// a store, apart from the opt-in sweeper above: it removes only what a
	// caller already deleted or overwrote, and keeping that forever is its own
	// risk. Documents only when the Document tool and SQL Memory are wired;
	// same typed-nil discipline.
	if storeIface != nil {
		dCfg := retention.DeletedConfig{
			Interval: cfg.Env.RetentionInterval,
			Window:   cfg.Storage.DeletedRetention(),
			Previous: storeIface,
			Position: storeIface,
		}
		if documentTool != nil && sqlMemMgr != nil {
			dCfg.Purger = documentTool
			dCfg.Scopes = sqlMemMgr.DocPlane()
		}
		if advisoryLock != nil {
			dCfg.AdvisoryLock = advisoryLock
			dCfg.AdvisoryLockKey = coord.LockKeyDeletedSweeper
		}
		goSupervised(bgCtx, "retention.deleted_sweeper", retention.NewDeletedSweeper(dCfg).Run)

		// Chats are kept for good unless the operator says otherwise, so the
		// size of their events is watched even with the sweeper off (RFC JM).
		chatsPruned := cfg.Env.RetentionEnabled && (cfg.Env.RetentionChatsMode == "prune" || cfg.Env.RetentionChatsMode == "export+prune")
		goSupervised(bgCtx, "retention.events_size", func(ctx context.Context) {
			retention.WatchEventsSize(ctx, storeIface, chatsPruned, slog.Default())
		})
	}
}

// seedServerState seeds the token-budget tracker and the throughput
// estimate from the ledger, and provisions the declared principals'
// identity documents in the background.
func (b *boot) seedServerState() {
	srv := b.srv
	bgCtx := b.bgCtx

	// RFC AW: seed the per-scope token-budget tracker from the RFC AV ledger
	// (month-to-date counters + the token_limits ceilings). Non-fatal — a
	// seeding fault leaves the counters empty (fail-open: budgets must never
	// block the runtime from starting). No-op when the server has no store.
	if err := srv.SeedLimits(bgCtx); err != nil {
		slog.Error("limits: seed failed (budgets start empty until next write)", "err", err)
	}
	// The model label of every instrument names only models the operator
	// configured; the rest (a gateway caller's, a tenant agent's) is "other".
	b.addCleanup(srv.InstallMetricModelLabels())
	// The budget gauge on /metrics reads the tracker's in-memory counters.
	tracker := srv.LimitsTracker()
	b.addCleanup(lcotel.SetTokenBudgetSource(func() []lcotel.TokenBudget {
		budgets := tracker.TenantBudgets()
		out := make([]lcotel.TokenBudget, len(budgets))
		for i, tb := range budgets {
			out[i] = lcotel.TokenBudget{Tenant: tb.TenantID, Period: "month", Used: tb.Used, Limit: tb.Limit}
		}
		return out
	}))
	// Each replica caches the limit rows it read at boot and those it wrote
	// itself, so a limit written on another replica (PUT /v1/_limits, or the
	// budget a gate writes for a user it provisions) is enforced here only
	// once the cache is re-read. The same goes for the tokens another replica
	// spent: they are in the shared ledger, not in this process's counters.
	goSupervised(bgCtx, "limits.reloader", func(ctx context.Context) {
		limits.RunLimitsReloader(ctx, tracker, limitsReloadInterval, b.cfg.Env.ReplicaID != "")
	})
	// RFC DT: seed the per-model throughput estimate from the ledger's latest
	// timed calls. Non-fatal — an empty estimate learns again from live calls,
	// and nothing depends on it yet (measure-only).
	if err := srv.SeedThroughput(bgCtx); err != nil {
		slog.Warn("throughput: seed failed (estimate starts empty)", "err", err)
	}

	// Identity Documents for config-declared principals. They exist because an operator
	// wrote them into the yaml, so they are established before anybody authenticates —
	// which makes them the case lazy provisioning serves worst, since their templates
	// should be waiting rather than appearing on some later run. Backgrounded: a hand-
	// written principal list is small, but it is one store round-trip each and boot
	// should not wait on a convenience. Best-effort inside.
	safego.Go(bgCtx, "principals.provision_docs", func() { srv.ProvisionDeclaredPrincipalDocs(bgCtx) })
}

// limitsReloadInterval is how often a replica re-reads the token limit rows
// and, in a cluster, the month's usage: the longest a budget written on
// another replica goes unenforced here, and the longest a call made through
// another replica goes uncounted.
const limitsReloadInterval = time.Minute

// authGateLinkRetention is how long a used, revoked or expired invite or
// reset row is kept before the sweeper deletes it.
const authGateLinkRetention = 7 * 24 * time.Hour

// startStoreSweepers starts the periodic store sweepers: expired tokens,
// memory TTL, drained queue rows, the change feed and its push engine,
// dead-link GC, channels, interrupts and the FluidUI feed runner.
//
// The steps run in this order, each starting its own goroutine (if its
// settings enable it) before the next step runs:
//
//	expired_token > ui_session > auth_gate > auth_watch >
//	auth_lifecycle > memory > memory_pending > memory_changes > change_subscriptions > deadlink >
//	document_boot_pass > projection > channels > interrupts > fluid_feeds
//
// The steps share no in-memory state, and each periodic sweeper takes its
// own advisory lock key, so one replica per cluster runs a tick (auth_watch
// takes none: every replica writes what it saw itself). Their
// first tick fires one interval after the start (runAdvisoryGatedSweeper),
// so the order sets the boot log's order, not which tick runs first. One
// position is still kept on purpose: document_boot_pass is the one step that
// works at once (the sqlite document-plane split, then the ontology identity
// pass); it starts after the dead-link GC goroutine, whose first tick waits
// a full interval (config.DeadLinkGCInterval). The whole function runs after
// buildServer: auth_watch and auth_lifecycle check b.srv when they start.
func (b *boot) startStoreSweepers() {
	b.runStoreSweeperSteps(nil)
}

// runStoreSweeperSteps starts the store sweepers in the order above.
// sweeperStepHook, when set, is told each step's name as it starts: a test
// seam only (TestStartStoreSweepers_StepsRunInOrder); production passes nil.
func (b *boot) runStoreSweeperSteps(sweeperStepHook func(step string)) {
	steps := []struct {
		name  string
		start func()
	}{
		{"expired_token", b.startExpiredTokenSweeper},
		{"ui_session", b.startUISessionSweeper},
		{"auth_gate", b.startAuthGateSweeper},
		{"auth_watch", b.startAuthWatch},
		{"auth_lifecycle", b.startAuthLifecycleSweeper},
		{"memory", b.startMemorySweeper},
		{"memory_pending", b.startMemoryPendingSweeper},
		{"memory_changes", b.startMemoryChangesSweeper},
		{"change_subscriptions", b.startChangeSubscriptionPush},
		{"document_sync_push", b.startDocumentSyncPush},
		{"deadlink", b.startDeadLinkGC},
		{"document_boot_pass", b.startDocumentBootPass},
		{"projection", b.startDocumentProjectionSweeper},
		{"channels", b.startChannelsSweeper},
		{"interrupts", b.startInterruptsSweeper},
		{"fluid_feeds", b.startFluidFeeds},
	}
	for _, s := range steps {
		if sweeperStepHook != nil {
			sweeperStepHook(s.name)
		}
		s.start()
	}
}

// startExpiredTokenSweeper starts the expired operator-token sweeper.
func (b *boot) startExpiredTokenSweeper() {
	storeIface := b.storeIface
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// Expired token rows are removed once they have been dead a week, as a
	// used invite or reset row is. A deployment minting short-lived tokens
	// daily would otherwise keep every one of them. Only rows that carry an
	// expiry are ever removed; a token minted without one stays until an
	// operator retires it, and stays after. One replica per cluster per
	// tick; the delete is idempotent.
	const expiredTokenRetention = authGateLinkRetention
	if storeIface != nil {
		goAdvisoryGatedSweeper(bgCtx, time.Hour, advisoryLock, coord.LockKeyExpiredTokenSweeper, "expired-token",
			func(ctx context.Context) {
				n, err := storeIface.OperatorTokenDefDeleteExpired(ctx, time.Now().Add(-expiredTokenRetention))
				if err != nil {
					slog.Error("expired-token sweep: failed", "err", err)
					return
				}
				if n > 0 {
					slog.Info("expired-token sweep: deleted expired token rows", "rows", n)
				}
			})
	}
}

// startUISessionSweeper starts the Web UI session sweeper (sessions, login
// states, passkey ceremonies, app sign-ins).
func (b *boot) startUISessionSweeper() {
	storeIface := b.storeIface
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// Web UI session sweeper (RFC FA §5): a revoked or expired session can no
	// longer authenticate, so its row only takes space. Every ten minutes,
	// because it also deletes started logins, which anyone can make: they then
	// live 20 minutes at most. One replica per cluster per tick; the delete is
	// idempotent.
	if storeIface != nil {
		goAdvisoryGatedSweeper(bgCtx, 10*time.Minute, advisoryLock, coord.LockKeyUISessionSweeper, "ui-session",
			func(ctx context.Context) {
				n, err := storeIface.UISessionDeleteExpired(ctx, time.Now())
				if err != nil {
					slog.Error("ui-session sweep: failed", "err", err)
					return
				}
				if n > 0 {
					slog.Info("ui-session sweep: deleted ended sessions", "rows", n)
				}
				// Started redirect logins (RFC FA P1): a used or expired one
				// can never be consumed again, so deleting it changes no
				// answer — a replayed callback finds nothing either way.
				m, err := storeIface.AuthLoginStateDeleteExpired(ctx, time.Now())
				if err != nil {
					slog.Error("ui-session sweep: deleting login states failed", "err", err)
					return
				}
				if m > 0 {
					slog.Info("ui-session sweep: deleted finished login states", "rows", m)
				}
				// Begun passkey ceremonies (RFC FA P6): an expired one can
				// never be answered, so deleting it changes no answer.
				if c, err := storeIface.WebAuthnCeremonyDeleteExpired(ctx, time.Now()); err != nil {
					slog.Error("ui-session sweep: deleting passkey ceremonies failed", "err", err)
				} else if c > 0 {
					slog.Info("ui-session sweep: deleted expired passkey ceremonies", "rows", c)
				}
				// App sign-ins (RFC FL): expired codes and ended refresh
				// families. An hour's margin keeps a tombstone (a family
				// revoked before its exchange created it) past any exchange
				// still running.
				o, err := storeIface.OAuthDeleteExpired(ctx, time.Now().Add(-time.Hour))
				if err != nil {
					slog.Error("ui-session sweep: deleting ended app sign-ins failed", "err", err)
					return
				}
				if o > 0 {
					slog.Info("ui-session sweep: deleted ended app sign-ins", "rows", o)
				}
			})
	}
}

// startAuthGateSweeper starts the password gate sweeper (invites, resets,
// throttle counters, device logins).
func (b *boot) startAuthGateSweeper() {
	storeIface := b.storeIface
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// Password gate sweeper (RFC FA P2): invites and resets that can no
	// longer be used, kept a week for the audit trail's sake, and throttle
	// counters whose window and block have both ended. The rows hold only
	// code hashes; deleting them changes no answer.
	if storeIface != nil {
		goAdvisoryGatedSweeper(bgCtx, time.Hour, advisoryLock, coord.LockKeyAuthGateSweeper, "auth-gate",
			func(ctx context.Context) {
				now := time.Now()
				inv, err := storeIface.AuthInviteDeleteExpired(ctx, now.Add(-authGateLinkRetention))
				if err == nil {
					var rst int
					rst, err = storeIface.AuthResetDeleteExpired(ctx, now.Add(-authGateLinkRetention))
					inv += rst
				}
				var thr int
				if err == nil {
					thr, err = storeIface.AuthThrottleDeleteExpired(ctx, now)
				}
				// RFC FA P5: device logins live ten minutes; an expired
				// row only answers "expired" until it goes.
				if err == nil {
					var dev int
					dev, err = storeIface.DeviceAuthDeleteExpired(ctx, now)
					inv += dev
				}
				// RFC JB P3: what the auth guard keeps.
				if err == nil {
					var seen int
					seen, err = storeIface.AuthGuardDeleteExpired(ctx, now, now.Add(-24*time.Hour), now.Add(-authwatch.Retention))
					thr += seen
				}
				if err != nil {
					slog.Error("auth-gate sweep: failed", "err", err)
					return
				}
				if inv+thr > 0 {
					slog.Info("auth-gate sweep: deleted dead links and idle counters", "links", inv, "counters", thr)
				}
			})
	}
}

// startAuthWatch starts the search for guessing spread over many addresses
// (RFC JB). Every replica runs it: each writes what it saw itself.
func (b *boot) startAuthWatch() {
	if b.srv != nil {
		b.srv.StartAuthWatch(b.bgCtx)
	}
}

// startAuthLifecycleSweeper starts the user removal policy sweeper.
func (b *boot) startAuthLifecycleSweeper() {
	storeIface := b.storeIface
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// User removal policy (RFC FA §3.7c): disables users dormant past
	// auth.lifecycle.dormant_after and advances each removal by one stage
	// (unbind, then erase only when erase_after is set). Hourly, one
	// replica per cluster per tick.
	if storeIface != nil && b.srv != nil {
		goAdvisoryGatedSweeper(bgCtx, time.Hour, advisoryLock, coord.LockKeyAuthLifecycleSweeper, "auth-lifecycle",
			func(ctx context.Context) { b.srv.AuthLifecycleSweep(ctx, time.Now()) })
	}
}

// startMemorySweeper starts the Memory tool TTL sweeper.
func (b *boot) startMemorySweeper() {
	storeIface := b.storeIface
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// Memory tool TTL sweeper. Cheap periodic DELETE of expired rows.
	// The store also filters expired entries at read time, so this
	// goroutine only matters for keeping the table small over the
	// long haul. v0.12.4: gated behind advisoryLock so only one
	// replica per cluster sweeps per tick.
	if storeIface != nil {
		goAdvisoryGatedSweeper(bgCtx, memorySweepInterval, advisoryLock, coord.LockKeyMemorySweeper, "memory",
			func(ctx context.Context) {
				swept, err := storeIface.MemorySweep(ctx)
				if err != nil {
					slog.Error("memory sweep: failed", "err", err)
					return
				}
				if swept > 0 {
					slog.Info("memory sweep: deleted expired rows", "rows", swept)
				}
			})
		slog.Info("memory: sweeper enabled", "interval", memorySweepInterval)
	} else {
		slog.Warn("memory: sweeper disabled (no Store)")
	}
}

// startMemoryPendingSweeper starts the drained consolidation-queue prune.
func (b *boot) startMemoryPendingSweeper() {
	cfg := b.cfg
	storeIface := b.storeIface
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// Drained consolidation-queue rows. An ack only stamps drained_at, so
	// without this the queue keeps every row ever enqueued, raw chat payload
	// included. Hourly and advisory-gated like the change-feed prune below.
	if ttl := cfg.Env.MemoryPendingDrainedTTL; ttl > 0 && storeIface != nil {
		goAdvisoryGatedSweeper(bgCtx, time.Hour, advisoryLock, coord.LockKeyMemoryPendingSweeper, "memory_pending",
			func(ctx context.Context) {
				pruned, err := memory.PruneDrainedPending(ctx, storeIface, ttl, time.Now(), memory.PendingPruneBatch)
				if err != nil {
					slog.Error("memory_pending prune: failed", "err", err)
				}
				if pruned > 0 {
					slog.Info("memory_pending prune: deleted rows drained longer than the ttl", "rows", pruned, "ttl", ttl)
				}
			})
		slog.Info("memory: drained-queue prune enabled", "interval", time.Hour, "ttl", ttl)
	} else if storeIface != nil {
		slog.Warn("memory: drained-queue prune disabled (LOOMCYCLE_MEMORY_PENDING_DRAINED_TTL_MS=0)")
	}
}

// startMemoryChangesSweeper starts the change-feed retention prune.
func (b *boot) startMemoryChangesSweeper() {
	storeIface := b.storeIface
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// RFC CD Part C — prune the change-feed table so the opt-in feed stays
	// bounded. Only when the feed is enabled; the DELETE is idempotent and
	// advisory-gated so one replica prunes per tick.
	if b.cfg.Env.MemoryChangesEnabled && storeIface != nil {
		const window = memoryChangesRetention
		goAdvisoryGatedSweeper(bgCtx, time.Hour, advisoryLock, coord.LockKeyMemoryChangesSweeper, "memory_changes",
			func(ctx context.Context) {
				pruned, err := storeIface.PruneMemoryChanges(ctx, time.Now().Add(-window))
				if err != nil {
					slog.Error("memory_changes prune: failed", "err", err)
					return
				}
				if pruned > 0 {
					slog.Info("memory_changes prune: deleted rows older than the window", "rows", pruned, "window", window)
				}
			})
		slog.Info("memory: change-feed retention sweeper enabled", "interval", time.Hour, "window", window)
	}
}

// startChangeSubscriptionPush starts the change-subscription push engine.
func (b *boot) startChangeSubscriptionPush() {
	cfg := b.cfg
	storeIface := b.storeIface
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// RFC CD Part C (push) — deliver change events to operator-declared HTTP
	// callbacks. Only when the feed is enabled AND subscriptions are declared;
	// advisory-gated so ONE replica delivers per tick (the persisted cursor is
	// shared). Each subscription's callback is dialed through its own
	// SSRF-guarded client (private hosts blocked unless allow_private_host).
	if b.cfg.Env.MemoryChangesEnabled && storeIface != nil && len(cfg.ChangeSubscriptions) > 0 {
		subs := resolveChangeSubscriptions(cfg)
		if len(subs) > 0 {
			deliverer := changesub.New(storeIface, resolveChangeSubSecret, slog.Default())
			const interval = changeSubDeliveryInterval
			goAdvisoryGatedSweeper(bgCtx, interval, advisoryLock, coord.LockKeyChangeSubDelivery, "change_subscriptions",
				func(ctx context.Context) { deliverer.RunOnce(ctx, subs) })
			slog.Info("memory: change-subscription push engine enabled", "subscriptions", len(subs), "interval", interval)
		}
	}
}

// startDocumentSyncPush starts the RFC IC P4 change-driven push: a local edit
// to a document bound with auto, in direction push or both, syncs it. It reads
// the change feed, so it runs only when the feed is on; advisory-gated so ONE
// replica pushes per tick (its cursor is shared). With the feed off a binding
// syncs only when called or on a schedule.
func (b *boot) startDocumentSyncPush() {
	if !b.cfg.Env.MemoryChangesEnabled || b.storeIface == nil || b.sqlMemMgr == nil || b.documentTool == nil {
		return
	}
	pusher := builtin.NewDocumentSyncPusher(b.documentTool, slog.Default())
	goAdvisoryGatedSweeper(b.bgCtx, builtin.DocumentSyncPushInterval, b.advisoryLock, coord.LockKeyDocumentSyncPush, "document_sync_push",
		pusher.RunOnce)
	slog.Info("document sync: change-driven push enabled (bindings with auto)", "interval", builtin.DocumentSyncPushInterval)
}

// deadLinkGCRun turns the configured mode into what the sweeper does: whether
// it starts, and whether a tick only counts. The collection deletes chunk
// bodies, so both answers fail safe: it starts for the two modes that name
// it and nothing else (an empty mode is a Config that did not come from the
// loader), and it deletes for "on" alone.
func deadLinkGCRun(mode string) (start, dryRun bool) {
	return mode == config.DeadLinkGCOn || mode == config.DeadLinkGCDryRun, mode != config.DeadLinkGCOn
}

// startDeadLinkGC starts the dead-link reconciliation sweeper.
func (b *boot) startDeadLinkGC() {
	cfg := b.cfg
	storeIface := b.storeIface
	sqlMemMgr := b.sqlMemMgr
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// Dead-link reconciliation: the only layer that actually COLLECTS chunk
	// references nothing can reach.
	//
	// The other two layers are incomplete by construction. delete_chunk cleans every
	// reference, but the body delete runs after the transaction commits because it
	// is a different store — so a crash in that window leaves an orphan. And the
	// read-time guard HIDES an orphan, which is right for a read and is exactly why
	// nothing ever notices one is there. An out-of-band delete bypasses both.
	//
	// On by default, unlike retention, because everything it removes is unreachable:
	// it restores an invariant rather than enacting a policy.
	start, dryRun := deadLinkGCRun(cfg.Env.DeadLinkGC)
	if start && storeIface != nil && sqlMemMgr != nil {
		docTool := &builtin.Document{Store: storeIface, SqlMem: sqlMemMgr, Cfg: cfg}
		goAdvisoryGatedSweeper(bgCtx, config.DeadLinkGCInterval, advisoryLock, coord.LockKeyDeadLinkGC, "deadlink",
			func(ctx context.Context) {
				scopes, err := sqlMemMgr.ListScopes(ctx)
				if err != nil {
					slog.Error("deadlink gc: list scopes failed", "err", err)
					return
				}
				for _, sk := range scopes {
					// A run scope is dropped whole at run end, so reconciling it is
					// work with no beneficiary — and it has no durable body partition
					// to reconcile against.
					ms, ok := deadLinkMemoryScope(sk.Scope)
					if !ok {
						continue
					}
					rep, err := docTool.ReconcileDeadLinks(ctx, sk, ms, dryRun)
					if err != nil {
						// Per-scope: one unreadable scope must not stop the sweep.
						slog.Error("deadlink gc: scope reconcile failed", "tenant", sk.Tenant, "scope", sk.Scope, "scope_id", sk.ScopeID, "err", err)
						continue
					}
					if !rep.Empty() {
						verb := "collected"
						if dryRun {
							verb = "would collect"
						}
						slog.Info("deadlink gc: "+verb, "report", rep)
					}
				}
			})
		slog.Info("deadlink gc: enabled", "interval", config.DeadLinkGCInterval, "dry_run", dryRun)
	} else if storeIface != nil && sqlMemMgr == nil {
		slog.Info("deadlink gc: disabled (no SQL Memory — no chunk tables to reconcile)")
	} else {
		slog.Warn("deadlink gc: disabled (LOOMCYCLE_DEADLINK_GC=off or no Store)")
	}
}

// startDocumentBootPass starts the one-shot document boot pass (the sqlite
// document-plane split, then the tenant ontology identity pass).
func (b *boot) startDocumentBootPass() {
	cfg := b.cfg
	storeIface := b.storeIface
	sqlMemMgr := b.sqlMemMgr
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// The tenant ontology's recorded identity (RFC FY Part C, D3): one pass at boot
	// records the id of every tenant ontology that is still known only by its name, so
	// no tenant sits in the window before its first resolve. One replica per cluster
	// runs it, as the other boot passes do; the lazy migration in the resolver stays as
	// the fallback.
	if storeIface != nil && sqlMemMgr != nil {
		ontologyDoc := &builtin.Document{Store: storeIface, SqlMem: sqlMemMgr, Cfg: cfg}
		record := func(ctx context.Context) error {
			n, err := ontologyDoc.RecordTenantOntologies(ctx)
			if err != nil {
				slog.Error("ontology: boot pass over tenant scopes failed", "err", err)
				return nil
			}
			slog.Info("ontology: recorded tenant ontology identities", "tenants", n)
			return nil
		}
		safego.Go(bgCtx, "document.boot_pass", func() {
			// First, on sqlite, move every scope from before the document plane had
			// a file of its own into it (RFC FZ Part A), so the ontology pass below
			// and the other readers that do not provision find the documents where
			// they now live. A sqlite data dir belongs to one replica: no lock.
			if n, err := ontologyDoc.SplitDocumentPlanes(bgCtx); err != nil {
				slog.Error("document: boot pass moving document tables into their own files failed", "err", err)
			} else if n > 0 {
				slog.Info("document: moved scopes' document tables into their own files", "scopes", n)
			}
			if advisoryLock != nil {
				if _, err := advisoryLock.TryRun(bgCtx, coord.LockKeyOntologyIdentityPass, record); err != nil {
					slog.Error("ontology: advisory-gated boot pass failed", "err", err)
				}
				return
			}
			_ = record(bgCtx)
		})
	}
}

// startDocumentProjectionSweeper starts the document projection sweeper.
func (b *boot) startDocumentProjectionSweeper() {
	cfg := b.cfg
	storeIface := b.storeIface
	sqlMemMgr := b.sqlMemMgr
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// The document projection (RFC FQ P2): off unless memory.projection asks.
	startProjectionSweeper(bgCtx, cfg, storeIface, sqlMemMgr, b.embedder, b.memberAudience(), advisoryLock)
	// The taxonomy's node statistics (RFC GM P2.1): off unless memory.node_stats asks.
	startNodeStatsSweeper(bgCtx, cfg, storeIface, sqlMemMgr, b.embedder, b.memberAudience(), advisoryLock)
}

// memberAudience is the access-control resolver the node statistics count by (RFC
// GM C8): what wireAuth set on the Document tool. nil in a boot that built no tools.
func (b *boot) memberAudience() builtin.MemberAudience {
	if b.documentTool == nil {
		return nil
	}
	return b.documentTool.Audience
}

// startChannelsSweeper starts the Channel tool TTL sweeper (and the idle
// document-feed purge).
func (b *boot) startChannelsSweeper() {
	storeIface := b.storeIface
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// Channel tool TTL sweeper (v0.8.4). Same shape as MemorySweeper.
	if storeIface != nil {
		// Idle document change feeds are swept on the same singleton, at most
		// hourly: the sweep reads every channel's stats, and a feed lives a
		// day, so a minute's resolution buys nothing.
		var lastFeedSweep time.Time
		goAdvisoryGatedSweeper(bgCtx, channelsSweepInterval, advisoryLock, coord.LockKeyChannelsSweeper, "channels",
			func(ctx context.Context) {
				swept, err := storeIface.ChannelSweepExpired(ctx)
				if err != nil {
					slog.Error("channels sweep: failed", "err", err)
					return
				}
				if swept > 0 {
					slog.Info("channels sweep: deleted expired rows", "rows", swept)
				}
				// RFC HL: the cursors of listening runs that ended without
				// removing them (a crash, a lost replica).
				if n, err := storeIface.ChannelSweepRunCursors(ctx); err != nil {
					slog.Error("channels sweep: run cursors", "err", err)
				} else if n > 0 {
					slog.Info("channels sweep: deleted the cursors of ended runs", "cursors", n)
				}
				// RFC HL P2: the channels of workspaces whose row is gone
				// (a release whose drop failed, a worker's reconciliation).
				if n, err := lifecycle.SweepOrphanChannels(ctx, storeIface, lifecycle.OrphanChannelSweepLimit); err != nil {
					slog.Error("channels sweep: orphaned workspace channels", "err", err)
				} else if n > 0 {
					slog.Info("channels sweep: dropped orphaned workspace channels", "messages", n)
				}
				if now := time.Now(); now.Sub(lastFeedSweep) >= time.Hour {
					lastFeedSweep = now
					purged, err := builtin.SweepDocumentFeeds(ctx, storeIface, builtin.DocumentFeedIdleTTL, now)
					if err != nil {
						slog.Error("channels sweep: document feeds", "err", err)
					} else if purged > 0 {
						slog.Info("channels sweep: purged idle document feeds", "feeds", purged)
					}
				}
			})
		slog.Info("channels: sweeper enabled", "interval", channelsSweepInterval)
	}
}

// startInterruptsSweeper starts the Interruption tool TTL sweeper.
func (b *boot) startInterruptsSweeper() {
	storeIface := b.storeIface
	bgCtx := b.bgCtx
	advisoryLock := b.advisoryLock

	// v0.8.16 Interruption tool TTL sweeper. Marks pending rows
	// whose expires_at < now as timed_out.
	if storeIface != nil {
		goAdvisoryGatedSweeper(bgCtx, channelsSweepInterval, advisoryLock, coord.LockKeyInterruptsSweeper, "interrupts",
			func(ctx context.Context) {
				swept, err := storeIface.InterruptSweepExpired(ctx)
				if err != nil {
					slog.Error("interrupts sweep: failed", "err", err)
					return
				}
				if swept > 0 {
					slog.Info("interrupts sweep: timed out expired rows", "rows", swept)
				}
			})
		slog.Info("interrupts: sweeper enabled", "interval", channelsSweepInterval)
	}
}

// heartbeatJoinTimeout bounds the wait for the replica heartbeat's shutdown
// DELETE, which runs under its own 5 s timeout.
const heartbeatJoinTimeout = 6 * time.Second
