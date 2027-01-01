package http

// The HTTP side of a run start. POST /v1/runs and POST /v1/sessions/{id}/messages
// check their request's wire shape, build a runner.RunInput and start it through
// RunOnce — the start every other transport uses — answering with the run's SSE
// stream. What is HTTP's own lives here: the stream, and the status and body
// each refusal has always been answered with on these routes.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/heartbeat"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// unknownAgentError is RunOnce's refusal of an agent that does not resolve.
// Its text is the runner sentinel's ("unknown agent: x"); the name is kept so
// an HTTP caller can be answered in the routes' own words.
type unknownAgentError struct{ agent string }

func (e *unknownAgentError) Error() string { return runner.ErrUnknownAgent.Error() + ": " + e.agent }
func (e *unknownAgentError) Unwrap() error { return runner.ErrUnknownAgent }

// tokenLimitError is RunOnce's refusal of a run over a hard token budget. It
// carries the budget, which the HTTP answer reports in full.
type tokenLimitError struct{ info *providers.LimitInfo }

func (e *tokenLimitError) Error() string {
	return runner.ErrTokenLimitExceeded.Error() + ": " + e.info.Message
}
func (e *tokenLimitError) Unwrap() error { return runner.ErrTokenLimitExceeded }

// holdSession takes the lock a run in session id holds while it runs: this
// replica's, and with acrossReplicas the cluster's too (sessionHold). It
// reports false when another request holds it.
func (s *Server) holdSession(id string, acrossReplicas bool) (*sessionHold, bool) {
	if acrossReplicas {
		return s.trySessionLock(id)
	}
	local, ok := s.sessionLocks.TryLock(id)
	if !ok {
		return nil, false
	}
	return &sessionHold{id: id, local: local}, true
}

// runStartStream is one HTTP run start's SSE stream. It opens when RunOnce
// registers the run — when the run queues, for one that has to wait — with the
// `session` and `agent` frames, and then carries the run's events.
type runStartStream struct {
	s      *Server
	w      http.ResponseWriter
	r      *http.Request
	parent *store.ParentContext // echoed on the agent frame
	stream *sse
}

// run starts in through RunOnce and answers the request: with the run's
// stream once RunOnce registers it, or — for a refusal before that — with
// refuse. A queued run that then does not start ends its stream with why.
func (rs *runStartStream) run(in runner.RunInput, refuse func(error)) {
	defer func() {
		if rs.stream != nil {
			rs.stream.end()
		}
	}()
	// The loop emits its own error event for most failures (a cancel mid-turn
	// among them); the stream's last frame repeats it only when it adds
	// something, as a detached run's does (startDetachedLoop).
	var loopErr lastErrorEvent
	cb := runner.RunCallbacks{
		OnRegistered: func(agentID, runID, sessionID, _ string) {
			st, ok := newSSE(rs.w)
			if !ok {
				return
			}
			st.start()
			// Keeps the connection warm through long quiet stretches (a parent
			// waiting on its sub-agents, a run waiting for its slot). Ends with
			// the request, or with the deferred end above.
			st.startKeepalive(rs.r.Context(), sseKeepaliveInterval)
			rs.stream = st
			if sessionID != "" {
				st.send(providers.Event{Type: "session", Text: sessionID})
			}
			st.sendRaw("agent", map[string]any{
				"agent_id":        agentID,
				"run_id":          runID,
				"session_id":      sessionID,
				"user_id":         rs.s.userOfRun(rs.r.Context(), runID),
				"parent_agent_id": nil,
				"parent_context":  rs.parent,
			})
		},
		OnEvent: loopErr.watch(func(ev providers.Event) {
			if rs.stream != nil {
				rs.stream.send(ev)
			}
		}),
		// The loop's failure, as the stream's last frame. Not recorded: the
		// loop recorded its own error event. Skipped when that event already
		// said exactly this; a classified copy still goes out, since it
		// carries the category the loop's event lacks.
		OnRunError: func(err error) {
			if rs.stream == nil {
				return
			}
			if ev := runErrorEvent(err); ev.ErrorInfo != nil || !loopErr.is(ev.Error) {
				rs.stream.send(ev)
			}
		},
	}
	err := rs.s.RunOnce(rs.r.Context(), in, cb)
	switch {
	case rs.stream == nil && err == nil:
		// RunOnce registers every run it starts; reaching here without a
		// stream means the ResponseWriter could not flush.
		http.Error(rs.w, "server does not support streaming on this transport", http.StatusInternalServerError)
	case rs.stream == nil:
		refuse(err)
	case err != nil:
		var tl *tokenLimitError
		if errors.As(err, &tl) {
			rs.stream.send(providers.Event{Type: providers.EventError, Error: tl.info.Message})
			return
		}
		rs.stream.send(providers.Event{Type: providers.EventError, Error: "the run did not start: " + startDetail(err)})
	}
}

// writeRunStartError answers a run start RunOnce refused before the stream
// opened, with the status and body the HTTP routes have always used. agent is
// the agent the request named ("" for a continuation, whose agent is its
// session's).
func (s *Server) writeRunStartError(w http.ResponseWriter, r *http.Request, err error, continuation bool) {
	var (
		dup *runner.DuplicateRunError
		nt  *noTraceRefusal
		tl  *tokenLimitError
		ua  *unknownAgentError
		sam *sessionAgentMismatchError
	)
	switch {
	case errors.As(err, &dup):
		s.serveExistingRun(w, r, dup)
	case errors.As(err, &nt):
		writeNoTraceRefusal(w, nt)
	case errors.As(err, &tl):
		writeTokenLimitError(w, tl.info)
	case errors.As(err, &sam):
		http.Error(w, sam.msg, http.StatusBadRequest)
	case errors.Is(err, errContinuationRefused):
		http.Error(w, "session cannot be continued: "+continuationRefusal(err).Error(), http.StatusBadRequest)
	case errors.As(err, &ua) && continuation:
		http.Error(w, fmt.Sprintf("session refers to unknown agent %q", ua.agent), http.StatusBadRequest)
	case errors.As(err, &ua):
		http.Error(w, fmt.Sprintf("unknown agent %q", ua.agent), http.StatusBadRequest)
	case errors.Is(err, runner.ErrRuntimePaused):
		writeRuntimePaused(w, err)
	case errors.Is(err, runner.ErrPerUserQuotaExhausted), errors.Is(err, runner.ErrTenantQuotaExhausted), errors.Is(err, runner.ErrBackpressure):
		writeQuotaError(w, concurrencyCause(err))
	case errors.Is(err, runner.ErrSessionNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, runner.ErrSessionBusy):
		writeJSONError(w, http.StatusConflict, "session_busy", detail(err, runner.ErrSessionBusy))
	case errors.Is(err, runner.ErrAgentIDInUse):
		writeJSONError(w, http.StatusConflict, "agent_id_in_use", detail(err, runner.ErrAgentIDInUse))
	case errors.Is(err, runner.ErrUnknownProvider):
		http.Error(w, detail(err, runner.ErrUnknownProvider), http.StatusBadRequest)
	case errors.Is(err, runner.ErrInternal):
		http.Error(w, detail(err, runner.ErrInternal), http.StatusInternalServerError)
	default:
		// The token-restriction refusals (typed bodies), the resolver's and the
		// per-run overrides' refusals: what both routes answered them with.
		writeResolveError(w, err)
	}
}

// sessionAgentMismatchError refuses a continuation that names an agent other
// than its session's. Its text is the refusal, as POST /v1/runs words it; it
// is an invalid argument to every other transport.
type sessionAgentMismatchError struct{ msg string }

func (e *sessionAgentMismatchError) Error() string { return e.msg }
func (e *sessionAgentMismatchError) Unwrap() error { return runner.ErrInvalidArgument }

// sessionAgentMismatch is the refusal of a continuation of session sessionID
// (whose agent is sessionAgent) that names requested instead. The caller's
// token reaches the session, so may run sessionAgent (RunOnce answers any
// other token as for a missing session, whatever it names), and naming it
// tells the caller nothing new; an agent the token may not run is refused as
// any start of it is.
func (s *Server) sessionAgentMismatch(ctx context.Context, sessionID, sessionAgent, requested string) error {
	if err := s.admitPrincipalAgent(ctx, requested); err != nil {
		return err
	}
	return &sessionAgentMismatchError{msg: fmt.Sprintf("session %q belongs to agent %q, not %q: a session continues with its own agent", sessionID, sessionAgent, requested)}
}

// detail is err's text without the sentinel's own leading "<sentinel>: ",
// which is how the HTTP routes worded the same refusal.
func detail(err, sentinel error) string {
	return strings.TrimPrefix(err.Error(), sentinel.Error()+": ")
}

// startDetail is why a run that had already opened its stream did not start.
func startDetail(err error) string {
	for _, sentinel := range []error{runner.ErrInternal, runner.ErrSessionBusy, runner.ErrPerUserQuotaExhausted, runner.ErrTenantQuotaExhausted, runner.ErrBackpressure} {
		if errors.Is(err, sentinel) {
			return detail(err, sentinel)
		}
	}
	return err.Error()
}

// concurrencyCause is the semaphore's own refusal inside an admission error,
// which writeQuotaError answers with its details.
func concurrencyCause(err error) error {
	var pue *concurrency.ErrPerUserQuotaExhausted
	if errors.As(err, &pue) {
		return pue
	}
	var te *concurrency.ErrTenantQuotaExhausted
	if errors.As(err, &te) {
		return te
	}
	var be *concurrency.BackpressureError
	if errors.As(err, &be) {
		return be
	}
	return err
}

// continuationRefusal is the reason RunOnce wrapped beside ErrUnknownAgent
// when a session's team version can no longer be continued.
func continuationRefusal(err error) error {
	if u, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range u.Unwrap() {
			if errors.Is(e, errContinuationRefused) {
				return e
			}
		}
	}
	return err
}

// parkLock lets the cluster half of a continuation's session lock go while
// the run is parked — waiting for its operator's next message, a review's
// verdict or an answer to its question, or for a run slot to go on with — and
// takes it back for the run's next turn. The cluster
// lock may be a Postgres advisory lock, which pins a pool connection, and a
// parked run holds no run slot: kept through the park, it would let a user
// pin a connection per parked session, outside every cap. While the lock is
// let go, a second turn on the session is still refused on every replica by
// the session's live run (sessionHasLiveRun), and on this one by the
// in-process lock, which the run keeps until it ends.
//
// Used only on the run's goroutine (the loop's park, steer and slot hooks), or
// on one it is waiting for.
type parkLock struct {
	hold      *sessionHold
	sessionID string
	runID     string
	released  bool
	// slotPatience is how long the run, with a slot again after a wait, tries
	// to take the lock back (slotRetakePatience).
	slotPatience time.Duration
	// steered: an operator's message ended the park, and the run has not
	// waited for a slot since. Its turn tries resumeBackoff's time only: a
	// person is waiting to hear, and can send the message again.
	steered bool
}

// park lets the cluster lock go, once per park.
func (p *parkLock) park() {
	p.steered = false
	if p.released {
		return
	}
	p.hold.releaseCluster()
	p.released = true
}

// resumeBackoff is how long resume waits between tries, about 1.6 s in all.
// A failed re-take is a contender that is about to be refused: while this
// run's row is live, every other request on the session is refused by
// sessionHasLiveRun, and holds the lock only for that one query. Waiting it
// out keeps a retrying or polling client on another replica from cancelling a
// legitimate turn.
var resumeBackoff = []time.Duration{25 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond,
	200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond}

// slotRetakePatience is how long a run that has its slot again after a question
// or a wait for one keeps trying for the lock. Longer than resumeBackoff: giving
// up cancels a run that is not interactive, with its person's answer, and no
// client waits on the other side of this one. A database that cannot answer for
// a moment reads as a held lock too. Bounded, as the run holds its slot.
const slotRetakePatience = 30 * time.Second

// lockTryTimeout bounds one try of resume: a try waits for a pool connection
// and a query, and an exhausted pool would hold it, and the run's slot, for as
// long as it stays exhausted.
const lockTryTimeout = 5 * time.Second

// resume takes the cluster lock back for the run's next turn, trying again
// through resumeBackoff and then, at its last interval, until patience has
// passed. Each try ends with ctx, and after lockTryTimeout. false: another
// replica held it throughout (or ctx ended), and the turn must not run.
func (p *parkLock) resume(ctx context.Context, patience time.Duration) bool {
	if !p.released {
		return true
	}
	deadline := time.Now().Add(patience)
	last := len(resumeBackoff) - 1
	for i := 0; ; i++ {
		tryCtx, cancel := context.WithTimeout(ctx, lockTryTimeout)
		ok := p.hold.reacquire(tryCtx)
		cancel()
		if ok {
			p.released = false
			return true
		}
		if i > last && !time.Now().Before(deadline) {
			return false
		}
		t := time.NewTimer(resumeBackoff[min(i, last)])
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return false
		}
	}
}

func (p *parkLock) busy() string {
	return fmt.Sprintf("another request is in flight on session %q", p.sessionID)
}

// sessionHasLiveRun reports whether a run of the session other than except
// is a live turn. It is the one-live-turn rule for a moment the session's
// cluster lock may be let go (parkLock), so it applies only where there is a
// cluster lock: on a single replica the in-process lock is the rule — a parked
// continuation keeps it to its end — and a crash takes that lock with it, so
// no row of a dead process can block a session there.
//
// Across replicas a row is live when it is queued, or running with a fresh
// heartbeat — the heartbeat sweeper's own rule (SweepStaleRuns): its last
// heartbeat, or its start when it never beat, is within HeartbeatStaleAfter —
// or held by a runtime pause, which beats no heartbeat on purpose. A parked
// run is running and beats while it waits. So a row orphaned by a crash stops
// blocking its session once its heartbeat is stale, with or without the
// sweeper. A queued row is judged by its start, the same way.
func (s *Server) sessionHasLiveRun(ctx context.Context, sessionID, except string) (bool, error) {
	if s.sessionLockPG == nil {
		return false, nil
	}
	return s.store.SessionHasLiveRun(ctx, sessionID, except, time.Now().Add(-s.heartbeatStaleAfter()))
}

// heartbeatStaleAfter is how long a run may go without a heartbeat before it
// is presumed dead: the sweeper's setting, and its default when unset.
func (s *Server) heartbeatStaleAfter() time.Duration {
	if d := s.cfg().Env.HeartbeatStaleAfter; d > 0 {
		return d
	}
	return heartbeat.DefaultStaleAfter
}

// sessionLiveFunc reports whether a run of the session other than except is
// live (sessionHasLiveRun, sessionLiveForResume).
type sessionLiveFunc func(ctx context.Context, sessionID, except string) (bool, error)

// retakeSession takes back a session's cluster lock, let go while its run
// waited for a slot, and with live (a session held across replicas) checks no
// other run of the session went live meanwhile: another replica may have
// started one and parked it. except is the waiting run's own row; nil live
// checks nothing.
func (s *Server) retakeSession(ctx context.Context, hold *sessionHold, sessionID string, live sessionLiveFunc, except string) error {
	busy := fmt.Errorf("%w: another request is in flight on session %q", runner.ErrSessionBusy, sessionID)
	if !hold.reacquire(context.Background()) {
		return busy
	}
	if live == nil {
		return nil
	}
	isLive, err := live(ctx, sessionID, except)
	if err != nil {
		hold.releaseCluster()
		return fmt.Errorf("%w: %v", runner.ErrInternal, err)
	}
	if isLive {
		hold.releaseCluster()
		return busy
	}
	return nil
}

// sessionLiveForResume is sessionHasLiveRun for a paused run being resumed. A
// paused sibling that no live loop holds — not here, and not on a replica
// that is alive (pausedRunIsLive) — is not a live turn but another row
// waiting to be resumed, which takes the session through the same lock and
// this same check: counted live, as sessionHasLiveRun counts it for a
// continuation, two such rows refuse each other on every pass, forever. A
// pausing sibling is still running its turn, and a paused one held by a live
// loop resumes in place: both count. Every other run is judged by
// sessionHasLiveRun's rule, so a resumed sibling — which beats a heartbeat for
// as long as it has let the cluster lock go — still refuses it, and one
// session never runs two turns.
func (s *Server) sessionLiveForResume(ctx context.Context, sessionID, except string) (bool, error) {
	if s.sessionLockPG == nil {
		return false, nil
	}
	runs, err := s.store.RunsForSession(ctx, sessionID)
	if err != nil {
		return false, err
	}
	cutoff := time.Now().Add(-s.heartbeatStaleAfter())
	for _, r := range runs {
		if r.ID == except {
			continue
		}
		switch {
		case r.Status == store.RunQueued:
			if !r.StartedAt.Before(cutoff) {
				return true, nil
			}
		case r.Status == store.RunRunning && r.PauseState == store.PauseStatePausing:
			return true, nil
		case r.Status == store.RunRunning && r.PauseState == store.PauseStatePaused:
			held, err := s.pausedRunIsLive(ctx, r)
			if err != nil || held {
				return true, err
			}
		case r.Status == store.RunRunning:
			beat := r.LastHeartbeatAt
			if beat.IsZero() {
				beat = r.StartedAt
			}
			if !beat.Before(cutoff) {
				return true, nil
			}
		}
	}
	return false, nil
}

// releaseSessionWhileParked wires p into the loop's hooks.
//
// The lock is let go when the run parks for its operator (awaiting_input) or
// is held for a verdict, and taken back at the start of the turn that ends the
// park, once the run holds its slot (OnSlotBack): many chats woken at once ask
// the pool for no more connections than there are run slots. It is NOT taken
// back when a hold ends without a turn — approved, rejected, expired, aborted:
// an approved interactive run then parks for input, and a run that ends needs
// no lock.
//
// It is let go too for as long as the run holds no run slot (OnSlotIdle): lent
// for a question to a person, or waited for after a park, however long the
// other runs take.
//
// A turn that cannot take the lock back does not run. An interactive run's
// turn is stopped with the busy reason, and the run parks again. A run with no
// turn to stop — a stateful one, or one that is not interactive (a review's
// send-back) — is cancelled with the busy reason, which its end records.
func (s *Server) releaseSessionWhileParked(opts *loop.RunOptions, p *parkLock, loopCtx context.Context, stateful bool, cancelBusy func(reason string)) {
	onEvent := opts.OnEvent
	opts.OnEvent = func(ev providers.Event) {
		onEvent(ev)
		if ev.Type == providers.EventAwaitingInput {
			p.park()
		}
	}
	opts.OnReviewHold = func(held bool) {
		if held {
			p.park()
		}
	}
	interactiveNow := func() bool {
		if opts.InteractiveNow != nil {
			return opts.InteractiveNow(loopCtx)
		}
		return opts.Interactive
	}
	// The lease was lost while the turn runs: the turn is stopped as below.
	p.hold.fence.stopOnLoss(func() {
		if !stateful && interactiveNow() && s.turnCancelReg.CancelLocal(p.runID, sessionLostReason) {
			return
		}
		cancelBusy(sessionLostReason)
	})
	onSteer := opts.OnSteer
	opts.OnSteer = func(m steer.Message) {
		if onSteer != nil {
			onSteer(m)
		}
		p.steered = true
	}
	opts.OnSlotIdle = p.park
	opts.OnSlotBack = func() func(context.Context) error {
		if !p.released || p.hold.cluster == nil { // a single replica has nothing to take back
			return nil
		}
		patience := p.slotPatience
		if p.steered {
			patience = 0
		}
		return func(ctx context.Context) error {
			switch {
			case p.resume(ctx, patience):
				return nil
			case ctx.Err() != nil:
				return ctx.Err()
			case stateful || !interactiveNow():
				cancelBusy(p.busy())
				return errors.New(p.busy())
			}
			return loop.TurnCancelCause(p.busy())
		}
	}
}

// sessionRunSet is the runs of each session this replica is running: tracked
// from their registration until they have ended and let their session go.
type sessionRunSet struct {
	mu   sync.Mutex
	runs map[string]map[string]string // session id -> run id -> agent id
	// finishing: the tracked runs that have closed their input (see
	// finishingWhenClosed), by run id.
	finishing map[string]bool
}

// track adds a run of sessionID; the returned func removes it. A run with no
// session ("" — no store) is not tracked.
func (rs *sessionRunSet) track(sessionID, agentID, runID string) (untrack func()) {
	if sessionID == "" {
		return func() {}
	}
	rs.mu.Lock()
	if rs.runs == nil {
		rs.runs = map[string]map[string]string{}
	}
	if rs.runs[sessionID] == nil {
		rs.runs[sessionID] = map[string]string{}
	}
	rs.runs[sessionID][runID] = agentID
	rs.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			rs.mu.Lock()
			defer rs.mu.Unlock()
			delete(rs.runs[sessionID], runID)
			if len(rs.runs[sessionID]) == 0 {
				delete(rs.runs, sessionID)
			}
			delete(rs.finishing, runID)
		})
	}
}

// finishingWhenClosed wraps a run's CloseSteerIfEmpty so that once it has
// closed the run's input the run counts as finishing. A run closes its input
// only at its end (an interactive run's idle timeout, a run settling its last
// message), so from then on a message to it is refused — and a client told so
// continues the session at once, while the run is still writing its end and
// still holds the session. ending lets that continuation wait.
func (rs *sessionRunSet) finishingWhenClosed(sessionID, runID string, closeSteer func() bool) func() bool {
	if closeSteer == nil || sessionID == "" {
		return closeSteer
	}
	return func() bool {
		if !closeSteer() {
			return false
		}
		rs.mu.Lock()
		defer rs.mu.Unlock()
		if _, tracked := rs.runs[sessionID][runID]; tracked {
			if rs.finishing == nil {
				rs.finishing = map[string]bool{}
			}
			rs.finishing[runID] = true
		}
		return true
	}
}

// ending reports whether the session's runs on this replica are all ending —
// each tracked, and each either being cancelled (out of the cancel registry:
// a cancel takes a run out of it at once) or finishing with its input closed
// (finishingWhenClosed); either lets its session go once it has finished —
// and there is at least one.
func (rs *sessionRunSet) ending(sessionID string, reg *cancel.Registry) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	runs := rs.runs[sessionID]
	if len(runs) == 0 {
		return false
	}
	for runID, agentID := range runs {
		if rs.finishing[runID] {
			continue
		}
		if e, ok := reg.Get(agentID); ok && e.RunID == runID {
			return false
		}
	}
	return true
}

// cancelledRunGrace is how long a continuation waits for a session whose run
// on this replica is being cancelled, or is finishing with its input closed.
// The bridges end a parked run (or are told it has ended) and continue the
// session at once; the run lets the session go only once it has finished, a
// moment later.
const cancelledRunGrace = 5 * time.Second

// takeSession takes a continuation's session: its lock (holdSession) and,
// across replicas, the session free of another live run (sessionHasLiveRun).
// A session busy only because its run on this replica is ending (cancelled,
// or finishing with its input closed) is waited for, up to
// cancelledRunGrace; any other busy session is refused at once. except is a run of the session not to count (a restarted queued
// run's own).
func (s *Server) takeSession(ctx context.Context, sessionID string, acrossReplicas bool, except string) (*sessionHold, error) {
	return s.takeSessionWith(ctx, sessionID, acrossReplicas, except, s.sessionHasLiveRun)
}

// takeSessionWith is takeSession judging the session's other runs with live.
func (s *Server) takeSessionWith(ctx context.Context, sessionID string, acrossReplicas bool, except string, live sessionLiveFunc) (*sessionHold, error) {
	busy := fmt.Errorf("%w: another request is in flight on session %q", runner.ErrSessionBusy, sessionID)
	deadline := time.Now().Add(cancelledRunGrace)
	for {
		if hold, ok := s.holdSession(sessionID, acrossReplicas); ok {
			isLive := false
			if acrossReplicas {
				var err error
				if isLive, err = live(ctx, sessionID, except); err != nil {
					hold.release()
					return nil, fmt.Errorf("%w: %v", runner.ErrInternal, err)
				}
			}
			if !isLive {
				return hold, nil
			}
			hold.release()
		}
		if !s.sessionRuns.ending(sessionID, s.cancelReg) || !time.Now().Before(deadline) {
			return nil, busy
		}
		t := time.NewTimer(50 * time.Millisecond)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil, busy
		}
	}
}
