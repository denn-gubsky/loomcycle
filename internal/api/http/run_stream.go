package http

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runstate"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/walkaccess"
)

// The pace of a store tail (runTailTiming).
const (
	// runStreamPollInterval is how often a tail re-reads a run that is
	// producing events: sub-second, so an interactive terminal feels live.
	runStreamPollInterval = 250 * time.Millisecond
	// runStreamMaxPollInterval is what the interval backs off to while the
	// run is quiet. Only a reader no signal reaches waits this long: a write
	// on this replica, and a run-state change on any, wake the tail at once.
	runStreamMaxPollInterval = 3 * time.Second
	// runStreamQuietGrace is how long a run that is NOT waiting for a person
	// may be quiet before its tail backs off. A model's first token and a
	// tool's result take seconds and, on another replica, come unannounced.
	runStreamQuietGrace = 10 * time.Second
	// runStreamStatusInterval bounds how late a tail learns of an end nothing
	// announced to it (a run swept after its replica died).
	runStreamStatusInterval = 5 * time.Second
	// runStreamAccessTTL is how long a stream trusts that its caller may read
	// the run, as documentFeedAccessTTL is for the document feed.
	runStreamAccessTTL = 30 * time.Second
)

// runTailTiming is a tail's pace. Injected so a test can drive a long idle
// without waiting through it.
type runTailTiming struct {
	base, max, grace, status, access time.Duration
	now                              func() time.Time
	// after is time.NewTimer's channel and stop.
	after func(time.Duration) (<-chan time.Time, func())
}

func defaultRunTailTiming() runTailTiming {
	return runTailTiming{
		base: runStreamPollInterval, max: runStreamMaxPollInterval, grace: runStreamQuietGrace,
		status: runStreamStatusInterval, access: runStreamAccessTTL,
		now: time.Now,
		after: func(d time.Duration) (<-chan time.Time, func()) {
			t := time.NewTimer(d)
			return t.C, func() { t.Stop() }
		},
	}
}

// runEventToFrame converts a persisted transcript row into the streamable
// providers.Event frame a re-attaching client should see, or reports false to
// skip it. Most rows round-trip directly (text / tool_call / tool_result / done
// / …). The exceptions:
//
//   - system_prompt — the resolved system prompt; not a conversational frame.
//     Skipped.
//   - user_input — the operator's own turns (the opening prompt + every steer
//     message), persisted as a []loop.PromptSegment, NOT a providers.Event.
//     RFC AI makes the re-attach stream SELF-SUFFICIENT: a cold client (e.g.
//     resuming on another device) must reconstruct the operator's side, so we
//     synthesize an EventSteer frame (source="replay") from the segments
//     rather than dropping it. The live run already emits its own EventSteer
//     for in-flight steers, so a same-session client de-dupes the replay
//     against its optimistic echo (web/src/hooks/useRunStream.ts).
func runEventToFrame(ev store.Event) (providers.Event, bool) {
	switch ev.Type {
	case "system_prompt", string(providers.EventPromptSnapshot), string(providers.EventTurnReasoning),
		rowChannelListen, rowChannelUnlisten, rowChannelInput, rowWorkspaceNote:
		// Store-only records: the live emitter persists them and never
		// forwards them, so a replay must not either. A channel delivery
		// shows as its channel_delivery events (RFC HL §1), a workspace note
		// as the workspace_lost and workspace_ready events it was made from.
		return providers.Event{}, false
	case "user_input":
		return userInputToSteerFrame(ev.Payload)
	default:
		var pe providers.Event
		if json.Unmarshal(ev.Payload, &pe) != nil {
			return providers.Event{}, false // not a providers.Event — skip defensively
		}
		return pe, true
	}
}

// userInputToSteerFrame turns a persisted user_input row (a JSON
// []loop.PromptSegment) into a replayable EventSteer frame. Joins the segments'
// trusted-text so a cold re-attach shows the operator's turn. Returns false if
// the payload is malformed or carries no text (defensive — never fires in
// practice; the writer always persists a well-formed user segment).
func userInputToSteerFrame(payload json.RawMessage) (providers.Event, bool) {
	var segs []loop.PromptSegment
	if json.Unmarshal(payload, &segs) != nil {
		return providers.Event{}, false
	}
	var b strings.Builder
	for _, seg := range segs {
		for _, c := range seg.Content {
			if c.Text == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(c.Text)
		}
	}
	if b.Len() == 0 {
		return providers.Event{}, false
	}
	return providers.Event{
		Type:      providers.EventSteer,
		UserInput: &providers.UserInputEventInfo{Text: b.String(), Source: "replay"},
	}, true
}

// streamRunEvents tails a run's persisted events to a visitor by reading the
// store, re-emitting each loop event (text / tool_call / tool_result / done /
// …) as the same providers.Event frame the live run stream produces, plus
// replayed operator turns (see runEventToFrame). It is the shared engine behind
// the HTTP re-attach endpoint GET /v1/runs/{run_id}/stream, a POST /v1/runs
// whose idempotency_key a run already holds, and the gRPC StreamRun RPC (via
// connector.StreamRunEvents) — so the visitor abstraction keeps a single tail
// engine across transports (RFC AI). The stream of the request that starts a
// run is fed by the run itself and does not come here.
//
// It returns nil when ctx is done (the client disconnected — which for an
// interactive run does NOT stop the run itself), when the caller may no longer
// read the run (connector.WithStreamReauth), or when the run reaches a terminal
// state and all its events have been streamed. If visit returns an error
// (e.g. a broken SSE/gRPC stream), streamRunEvents returns it immediately.
// fromSeq lets a re-attaching client skip events it already rendered.
func (s *Server) streamRunEvents(ctx context.Context, runID string, fromSeq int64, visit func(providers.Event) error) error {
	return s.tailRunEvents(ctx, runID, fromSeq, visit, defaultRunTailTiming())
}

func (s *Server) tailRunEvents(ctx context.Context, runID string, fromSeq int64, visit func(providers.Event) error, tm runTailTiming) error {
	if s.store == nil {
		return nil
	}
	cursor := fromSeq
	var (
		relayed  int                 // rows read by the current pass
		lastType providers.EventType // of the last frame relayed
	)
	// drain relays everything past the cursor. storeErr: a read failed, so
	// the run's status says nothing about what is left to relay.
	drain := func() (storeErr bool, visitErr error) {
		for {
			evs, more, err := s.runEventsSince(ctx, runID, cursor)
			if err != nil {
				return true, nil
			}
			relayed += len(evs)
			for _, ev := range evs {
				cursor = ev.Seq
				pe, ok := runEventToFrame(ev)
				if !ok {
					continue
				}
				lastType = pe.Type
				if err := visit(pe); err != nil {
					return false, err
				}
			}
			if !more {
				return false, nil
			}
		}
	}

	wake := &runWatch{s: s, runID: runID}
	defer wake.close()

	// The suggestion last relayed (RFC IS). A suggestion is never stored, so
	// the tail reads the one shown at the run's current park from the steer
	// registry — on the replica that runs it only.
	var shown *steer.Suggestion
	start := tm.now()
	var (
		statusAt time.Time // the last status read; zero: none yet
		accessAt = start   // the caller's last access check
		activeAt = start   // the last event or signal
		changed  = true    // something happened since the last status read
		delay    = tm.base // until the next pass
		refused  bool      // the last access check refused the caller
		reauth   = connector.StreamReauthFrom(ctx)
	)
	for {
		passAt := tm.now()
		// Before the pass reads anything, so a write that lands during it
		// ends the wait below.
		wake.arm()
		readable := true
		if reauth != nil && passAt.Sub(accessAt) >= tm.access {
			err := s.recheckRunAccess(ctx, runID, reauth)
			switch {
			case err == nil:
				accessAt, refused = passAt, false
			case errors.Is(err, errFeedAccessUnavailable):
				// Nothing is relayed until the check can be made: it is asked
				// again on every pass.
				readable, refused = false, false
			case !refused:
				// Authentication answers a failed store read as it answers a
				// revoked token, and the store may be back by the time
				// recheckRunAccess looks. So a first refusal only stops the
				// frames; the next pass's, in a row, ends the stream.
				readable, refused = false, true
			default:
				if ctx.Err() == nil {
					slog.InfoContext(ctx, "run stream: the caller may no longer read the run; closing the stream", "run_id", runID, "err", err)
				}
				return nil
			}
		}
		relayed = 0
		if readable {
			storeErr, err := drain()
			if err != nil {
				return err
			}
			if sg := s.currentSuggestion(runID); sg != nil && sg != shown {
				// Drained again first: the park's awaiting_input is stored before
				// its suggestion is shown, and may have landed after the drain.
				if _, err := drain(); err != nil {
					return err
				}
				shown = sg
				if err := visit(providers.Event{Type: providers.EventPromptSuggestion,
					PromptSuggestion: &providers.PromptSuggestionEventInfo{Text: sg.Text, SinceTurn: sg.SinceTurn}}); err != nil {
					return err
				}
			}
			if relayed > 0 {
				changed, activeAt = true, passAt
			}
			// If the run is terminal, we're done once it is drained. A parked
			// interactive run never reaches terminal until it ends, so this loop
			// stays live until the client disconnects (ctx) — exactly what we want.
			//
			// The status is read on the first pass (a finished run's replay ends
			// there), after a done, and else only on a pass that found no events:
			// once after each change, then every tm.status.
			//
			// The run's last events are written before its terminal status, but
			// they can land between the drain above and this read: drained once
			// more, they are relayed rather than dropped with the run's done.
			due := statusAt.IsZero() || lastType == providers.EventDone ||
				(relayed == 0 && (changed || passAt.Sub(statusAt) >= tm.status))
			if !storeErr && due {
				if run, err := s.store.GetRun(ctx, runID); err == nil {
					if isTerminalRunStatus(run.Status) {
						_, err := drain()
						return err
					}
					statusAt, changed = passAt, relayed > 0
					wake.watchState(run.UserID)
				}
			}
		}

		switch parked := lastType == providers.EventAwaitingInput || lastType == providers.EventAwaitingReview; {
		case relayed > 0:
			delay = tm.base
		case parked || tm.now().Sub(activeAt) >= tm.grace:
			// Waiting for a person, or long quiet: each empty pass doubles the
			// wait.
			if delay *= 2; delay > tm.max {
				delay = tm.max
			}
		default:
			delay = tm.base
		}
		woken, ok := wake.wait(ctx, delay, tm)
		if !ok {
			return nil
		}
		if !woken {
			continue
		}
		changed, activeAt, delay = true, tm.now(), tm.base
		// A signal shortens the wait, never below the base interval since the
		// last pass: a run streaming a token at a time is still read in
		// batches, as often as before and no more.
		if rest := tm.base - activeAt.Sub(passAt); rest > 0 {
			timer, stop := tm.after(rest)
			select {
			case <-ctx.Done():
				stop()
				return nil
			case <-timer:
			}
		}
	}
}

// runWatch is what tells a tail, without a store read, that its run moved.
type runWatch struct {
	s     *Server
	runID string
	// waker fires on the next write to the run on this replica; nil when
	// the bus has none (a store handle without one).
	waker chan struct{}
	// state carries the run's run-state changes from every replica: a wait
	// that starts or ends, and the run's end. This is what wakes a tail on
	// another replica when the person's message is taken.
	state *runstate.Subscription
}

// arm registers for the next local write. Called at the start of every pass.
func (w *runWatch) arm() {
	if b := w.s.runWrites(); b != nil {
		b.Unregister(w.runID, w.waker)
		w.waker = b.Register(w.runID)
	}
}

// watchState subscribes to the run's state changes, once: the bus is keyed by
// the run's user, which the tail learns from the row.
func (w *runWatch) watchState(userID string) {
	if w.state != nil || w.s.runStateBus == nil {
		return
	}
	w.state = w.s.runStateBus.SubscribeMatching(userID, 2, func(e runstate.RunStateEvent) bool { return e.RunID == w.runID })
}

func (w *runWatch) close() {
	if b := w.s.runWrites(); b != nil {
		b.Unregister(w.runID, w.waker)
	}
	w.state.Close()
}

// wait returns after d, or at once when the run moved (woken). ok is false
// when ctx ended.
func (w *runWatch) wait(ctx context.Context, d time.Duration, tm runTailTiming) (woken, ok bool) {
	timer, stop := tm.after(d)
	defer stop()
	var state <-chan runstate.RunStateEvent
	if w.state != nil {
		state = w.state.C
	}
	select {
	case <-ctx.Done():
		return false, false
	case <-w.waker:
		return true, true
	case <-state:
		return true, true
	case <-timer:
		return false, true
	}
}

// runWrites is the bus told of every write to a run through this server's
// store handle, or nil without a store.
func (s *Server) runWrites() *channels.Bus {
	if f, ok := s.store.(*traceFilterStore); ok {
		return f.written
	}
	return nil
}

// WakeRunTails wakes the streams tailing runID on this replica for a change
// that was not written through this server's store handle: one that is never
// stored, or an event another component appended through a handle of its own.
func (s *Server) WakeRunTails(runID string) {
	if b := s.runWrites(); b != nil {
		b.Notify(runID)
	}
}

// recheckRunAccess asks again what a run stream was admitted on: its
// credential still authenticates, and the caller, under its current rights,
// may still read the run. errFeedAccessUnavailable means the question could
// not be answered now; any other error is a refusal.
func (s *Server) recheckRunAccess(ctx context.Context, runID string, reauth connector.StreamReauth) error {
	fresh, err := reauth(ctx)
	if err != nil {
		if errors.Is(err, errFeedAccessUnavailable) {
			return err
		}
		// Authentication fails closed while the store is down, with the same
		// answer as for a revoked token. Told apart here, so a short database
		// fault does not end every open stream.
		if _, perr := s.store.GetRun(ctx, runID); perr != nil && !isNotFound(perr) {
			return errFeedAccessUnavailable
		}
		return err
	}
	run, err := s.tenantStore(fresh).GetRun(fresh, runID)
	if err != nil && !isNotFound(err) {
		return errFeedAccessUnavailable
	}
	if err != nil || walkaccess.Of(fresh, run) < walkaccess.Open || !s.allowlistReachesRow(fresh, run) {
		return connector.ErrRunNotInFlight
	}
	return nil
}

// withRunStreamReauth is r's context carrying the re-check of its credential
// (reauthenticateFeed, as the document feed's). Open mode stamps no principal,
// so there is no credential to check.
func (s *Server) withRunStreamReauth(r *http.Request) context.Context {
	if _, ok := auth.PrincipalFromContext(r.Context()); !ok {
		return r.Context()
	}
	return connector.WithStreamReauth(r.Context(), func(ctx context.Context) (context.Context, error) {
		p, err := s.reauthenticateFeed(r.WithContext(context.WithValue(r.Context(), streamRecheckKey{}, true)))
		if err != nil {
			return nil, err
		}
		return auth.WithPrincipal(ctx, p), nil
	})
}

type streamRecheckKey struct{}

// isStreamRecheck reports whether an authentication is an open run stream's
// periodic re-check and not a request of the person's. It must not count as
// session activity: a chat left open would keep its Web UI session from ever
// idling out.
func isStreamRecheck(ctx context.Context) bool {
	v, _ := ctx.Value(streamRecheckKey{}).(bool)
	return v
}

// currentSuggestion is the suggestion shown at runID's current park on this
// replica, or nil.
func (s *Server) currentSuggestion(runID string) *steer.Suggestion {
	if s.steerReg == nil {
		return nil
	}
	return s.steerReg.CurrentSuggestion(runID)
}

// runEventsSince returns the run's events with seq > cursor, ordered ascending.
// `more` reports whether the page hit the limit (caller should drain again).
// Run-scoped + incremental via GetRunEventsSince, so a long-running interactive
// agent's tail doesn't re-read the whole session transcript each tick. Returns
// ([], false, err) on a store error so the caller backs off.
func (s *Server) runEventsSince(ctx context.Context, runID string, cursor int64) ([]store.Event, bool, error) {
	const pageLimit = 500
	out, err := s.store.GetRunEventsSince(ctx, runID, cursor, pageLimit)
	if err != nil {
		return nil, false, err
	}
	return out, len(out) == pageLimit, nil
}

// isTerminalRunStatus reports whether a run has reached an end state (so a
// store-tail can stop).
func isTerminalRunStatus(st store.RunStatus) bool {
	return store.IsTerminalRunStatus(st)
}

// handleRunStream is GET /v1/runs/{run_id}/stream — re-attach to a running (or
// finished) run's event stream. Replays from ?from_seq (default 0) and live-
// tails. The companion to interactive runs surviving a client disconnect: the
// operator leaves the /run terminal and returns to the same live run via the
// runs list. Read scope (ScopeRunsRead, mapped in auth_principal.go) +
// tenant-ownership gated. Single-replica: a run owned by another replica is
// not tailable here (its events are in the shared store, so for a DB-backed
// deployment this still works; an in-memory store on another replica 404s).
func (s *Server) handleRunStream(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		http.Error(w, "run streaming requires a persistence backend", http.StatusServiceUnavailable)
		return
	}
	runID := r.PathValue("run_id")
	if !validIdent(runID) {
		http.Error(w, "run_id must match [A-Za-z0-9_-]{1,128}", http.StatusBadRequest)
		return
	}
	// Tenant-ownership gate via the tenant-scoped accessor: a cross-tenant run
	// is folded into *store.ErrNotFound, so an unknown run and a cross-tenant
	// run both return the same opaque 404 (run_ids are not secret, so the gate
	// must not become an existence oracle). Super-admin / legacy / open see all.
	// The replay carries the run's input and answer, so a member reads its own
	// runs here and those of a walk a rule opens to it.
	run, err := s.tenantStore(r.Context()).GetRun(r.Context(), runID)
	view := walkaccess.Of(r.Context(), run)
	if err != nil || view < walkaccess.Open || !s.allowlistReachesRow(r.Context(), run) {
		http.Error(w, "no such run", http.StatusNotFound)
		return
	}

	var fromSeq int64
	if q := r.URL.Query().Get("from_seq"); q != "" {
		if n, perr := strconv.ParseInt(q, 10, 64); perr == nil && n >= 0 {
			fromSeq = n
		}
	}

	if view == walkaccess.Open && s.RecordWalkOpened(r.Context(), run, "stream") != nil {
		writeWalkOpenUnrecorded(w)
		return
	}
	stream, ok := newSSE(w)
	if !ok {
		http.Error(w, "server does not support streaming on this transport", http.StatusInternalServerError)
		return
	}
	stream.start()
	stream.startKeepalive(r.Context(), sseKeepaliveInterval)
	defer stream.end()
	// Announce the run/session so the re-attached terminal can address steer /
	// cancel without a separate lookup (parity with the POST /v1/runs stream).
	stream.sendRaw("agent", map[string]any{
		"agent_id":   run.AgentID,
		"run_id":     runID,
		"session_id": run.SessionID,
	})
	// send reports no error, so the visitor always returns nil; the tail ends
	// on ctx (a disconnect, or a client that stopped reading), terminal
	// status, or a caller that may no longer read the run.
	_ = s.streamRunEvents(s.withRunStreamReauth(r), runID, fromSeq, openedRunVisitor(view, func(pe providers.Event) error {
		stream.send(pe)
		return nil
	}))
}
