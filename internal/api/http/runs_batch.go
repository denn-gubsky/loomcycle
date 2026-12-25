package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/errclassify"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// errRunGoroutinePanicked stands for the outcome of a run goroutine that
// panicked: safego logs and counts the panic, and whatever waits on the
// goroutine is told it failed instead of waiting forever.
var errRunGoroutinePanicked = errors.New("the run ended on an internal error")

// handleRunsBatch implements the RFC Y external fan-out: POST /v1/runs:batch
// spawns every child in `spawns` concurrently and returns the combined
// index-aligned envelope — once all settle (mode "join"), or once all have
// started (mode "detach", whose runs go on after the response). Per-child
// failures are captured in that child's result; the call only 400s on a
// MALFORMED batch (empty / over-cap / unsupported mode / timeout_ms with
// detach).
//
// Authoritative tenant/principal flows from the auth middleware via the request
// ctx: SpawnRunBatch → SpawnRun → RunOnce re-applies the principal per child
// (server.go applyPrincipal), so a forged per-spawn `tenant_id` can never widen
// scope — every child runs under the batch caller's authoritative identity.
func (s *Server) handleRunsBatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	// A batch carries up to MaxBatchSpawns prompts, so cap the body more
	// generously than a single /v1/runs (1 MiB) while still bounding abuse.
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	var req connector.BatchSpawnRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}

	res, err := s.SpawnRunBatch(r.Context(), req)
	if err != nil {
		// SpawnRunBatch errors only on a malformed request (empty / over-cap /
		// unsupported mode) — a client error, not a 500. Per-child run failures
		// are reported inside res, not as an error here.
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// spawnDetached starts one child of a mode "detach" batch and returns its
// handle as soon as the run exists — admitted, registered, about to run — or
// the refusal that kept it from starting, reported in its slot the way a join
// child's failure is.
//
// The run outlives this call: the HTTP handler, the MCP tool call and the gRPC
// RPC all end when the batch returns. So it runs under context.WithoutCancel —
// keeping the caller's values (principal, tenant, confinement) — and stops only
// through the cancel registry, like an interactive run. It is an ordinary
// RunOnce on that ctx, not RunInput.Detached: a Detached RunOnce releases its
// admission slots when it returns, which here would be at once, leaving the
// batch's runs outside the per-user gate. This way each child holds its slots
// until it ends, exactly as a join child does.
//
// A child that cannot start at once is registered as a queued run (RFC EI
// P3) and its handle says "queued": like a started child it outlives the call,
// and starts when a run slot frees. Until the run is registered the caller can
// still withdraw it, so no run starts that nobody holds a handle to.
func (s *Server) spawnDetached(ctx context.Context, req connector.SpawnRunRequest) connector.SpawnRunResult {
	req.ParentContext = connector.StripRuntimeParentContext(req.ParentContext)
	runCtx, abort := context.WithCancel(context.WithoutCancel(ctx))
	var (
		mu         sync.Mutex
		registered bool
		queued     bool
	)
	handle := make(chan connector.SpawnRunResult, 1)
	ended := make(chan error, 1)
	cb := runner.RunCallbacks{
		OnQueued: func() {
			mu.Lock()
			queued = true
			mu.Unlock()
		},
		OnRegistered: func(agentID, runID, sessionID, _ string) {
			mu.Lock()
			registered = true
			status := store.RunRunning
			if queued {
				status = store.RunQueued
			}
			mu.Unlock()
			handle <- connector.SpawnRunResult{
				AgentID:       agentID,
				RunID:         runID,
				SessionID:     sessionID,
				UserID:        s.userOfRun(runCtx, runID),
				Status:        string(status),
				ParentContext: req.ParentContext,
			}
		},
	}
	safego.Go(runCtx, "runs.spawn_detached", func() {
		defer abort() // releases runCtx once the run is over
		// Sent on a panic too: the select below waits for it when the run
		// never registered.
		err := errRunGoroutinePanicked
		defer func() { ended <- err }()
		err = s.RunOnce(runCtx, connector.SpawnRequestToRunInput(req), cb)
	})

	callerDone := ctx.Done()
	withdrawn := false
	for {
		select {
		case h := <-handle:
			return h
		case err := <-ended:
			// A run fast enough to finish before this select ran has a handle
			// waiting too; it started, so report it as started.
			select {
			case h := <-handle:
				return h
			default:
			}
			if dup := (*runner.DuplicateRunError)(nil); errors.As(err, &dup) {
				// The key was already held: this child is that run, as it is now.
				return s.existingRunResult(ctx, dup, false, req.ParentContext)
			}
			res := connector.SpawnRunResult{Status: string(store.RunFailed), ParentContext: req.ParentContext}
			switch {
			case withdrawn:
				// RunOnce reports the aborted admission wait as an internal
				// error; say what happened instead.
				res.Status = string(store.RunCancelled)
				res.Error = "not started: the caller left before the run was admitted"
			case err == nil:
				res.Error = "run did not start"
			default:
				res.Error = err.Error()
				if info, ok := errclassify.CategoryOf(err); ok {
					res.ErrorInfo = &info
				}
				res.NoteQueueBound(err)
			}
			return res
		case <-callerDone:
			mu.Lock()
			if !registered {
				abort()
				withdrawn = true
			}
			mu.Unlock()
			callerDone = nil // wait for the handle or the refusal
		}
	}
}
