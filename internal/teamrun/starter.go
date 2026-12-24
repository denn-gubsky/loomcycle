package teamrun

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/jsonpath"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
)

// The Starter runner — the dispatcher a workflow reads its work from.
//
// It is the one node kind that brings data INTO a walk: it reads a channel,
// turns each message into an agent run, and publishes each result onward. The
// channel is its wire, not its executor — "a node kind is something that RUNS,
// a channel is something that CARRIES".
//
// THIS FILE DOES NOT KNOW WHAT A CHANNEL IS. teamrun's contract is that it is a
// pure graph-walker; the store, the ACL and the cursor all live behind the
// narrow ChannelIO seam below, injected the way SpawnFunc already is. That is
// what keeps this package at three internal dependencies instead of twenty.

// ChannelMessage is one message a Starter read. Payload is the raw JSON the
// publisher wrote; the runner treats it as opaque DATA and never as template
// text — see composeWavePrompt.
type ChannelMessage struct {
	ID      string
	Payload json.RawMessage
}

// ChannelIO is everything a Starter needs from the channel substrate. Three
// methods, deliberately: read, acknowledge, publish. Anything richer would pull
// the cursor model into the walk, and the cursor is exactly what the Starter
// exists to own on the workflow's behalf.
//
// The implementation resolves the channel under the TEAM's ACL
// (Definition.Channels), which is why an agent in a wave needs no channel grant
// in either direction.
type ChannelIO interface {
	// Read returns up to `batch` messages and the cursor that acknowledges
	// them. It blocks up to waitMS for at least `want` messages; returning
	// fewer is not an error, and the caller decides what a short read means.
	Read(ctx context.Context, channel string, want, batch, waitMS int) ([]ChannelMessage, string, error)
	// Ack commits a cursor returned by Read.
	Ack(ctx context.Context, channel, cursor string) error
	// Publish appends one message to a channel.
	Publish(ctx context.Context, channel string, payload json.RawMessage) error
}

// SinkPublisher is a ChannelIO that can mark a message as a Starter's
// per-run result, which a channel hook on the sink may not make disappear.
// The sink is published through it when the ChannelIO has it.
type SinkPublisher interface {
	PublishSink(ctx context.Context, channel string, payload json.RawMessage) error
}

// SinkMessage is what the RUNTIME publishes for every spawned run — one
// message each, on a guaranteed path, so a downstream fan-in count is never
// short. A timed-out or crashed agent publishes `status: timeout` / `error`
// rather than vanishing: a wait unblocked by failure beats a wait that hangs
// on it, and a downstream judge sees the failure as content.
type SinkMessage struct {
	Wave     string `json:"wave"`
	WaveSize int    `json:"wave_size"`
	Index    int    `json:"index"`
	Agent    string `json:"agent"`
	// RunID is the member run that produced this message (RFC DI): the handle a
	// downstream reader uses to open that run's result, prompt and transcript.
	RunID  string `json:"run_id,omitempty"`
	Status string `json:"status"`
	// Output is the member's final answer as it wrote it — no attribution
	// header, which run_id and agent already provide — so a downstream
	// Starter's binds can read it with `$.output`.
	Output string `json:"output,omitempty"`
	// Structured is the member's answer parsed against its output_format, when
	// it had one and the answer was a JSON object: `$.structured.<field>`.
	Structured map[string]any `json:"structured,omitempty"`
	Error      string         `json:"error,omitempty"`
}

// Sink statuses.
const (
	SinkOK    = "ok"
	SinkError = "error"
	// SinkTimeout: the run outlived the state's timeout_ms and was cancelled.
	// Like an error it does not count toward the wave's wait.
	SinkTimeout = "timeout"
	// SinkRejected: a member held for review was turned down (or its review
	// deadline passed). Not a success and not a failure; one message per run
	// either way, so a downstream fan-in still gets its count.
	SinkRejected = "rejected"
)

// runStarter executes one starter state: read, dispatch the wave, publish one
// sink message per run, ack.
func (r *agentRunner) runStarter(ctx context.Context, st teamgraph.State, task *Task) (Outcome, error) {
	h := st.Handler
	if h.Source.IsDocument() {
		return r.runDocumentStarter(ctx, st, task)
	}
	if h.Source.IsInput() {
		return r.runInputStarter(ctx, st, task)
	}
	if r.channels == nil {
		return Outcome{}, fmt.Errorf("state %q is a starter but no channel executor is wired", st.ID)
	}

	width, err := r.waveWidth(st)
	if err != nil {
		return Outcome{}, err
	}
	want := 1
	if h.Source.Wait == teamgraph.WaitAtLeast && h.Source.N > want {
		want = h.Source.N
	}
	msgs, cursor, err := r.channels.Read(ctx, h.Source.Channel, want, width, h.Source.WaitMS)
	if err != nil {
		return Outcome{}, fmt.Errorf("state %q read %q: %w", st.ID, h.Source.Channel, err)
	}
	if len(msgs) == 0 {
		// Nothing arrived inside the wait. A walk that silently proceeded on an
		// empty wave would hand the next state an answer nobody produced, so
		// this is an error — the RFC's "expiring the wait is a walk error,
		// never a silent proceed".
		return Outcome{}, fmt.Errorf("state %q: no message on %q within the wait", st.ID, h.Source.Channel)
	}
	// The read is already bounded by width, but a store that returned more
	// would otherwise widen the wave past the author's ceiling.
	if len(msgs) > width {
		msgs = msgs[:width]
	}
	// after_read acks before the wave: at-most-once, so a crash mid-wave loses
	// the batch rather than redelivering it — the tradeoff the definition
	// asked for.
	if h.Ack == teamgraph.AckAfterRead && cursor != "" {
		if aerr := r.channels.Ack(ctx, h.Source.Channel, cursor); aerr != nil {
			return Outcome{}, fmt.Errorf("state %q ack %q: %w", st.ID, h.Source.Channel, aerr)
		}
	}

	results, waveErr := r.runWave(ctx, st, task, msgs)

	// Ack LAST, and only on success. after_results is at-least-once by
	// construction: a crash — or a failed wave — between the results and this
	// line redelivers the batch, which is the tradeoff the definition asked
	// for. after_read acks on read instead and loses the batch to a crash.
	if waveErr == nil && h.Ack != teamgraph.AckAfterRead && cursor != "" {
		if aerr := r.channels.Ack(ctx, h.Source.Channel, cursor); aerr != nil {
			r.log().Warn("teamrun: starter ack failed — the batch will be redelivered",
				"walk_id", task.WalkID, "state", st.ID, "channel", h.Source.Channel, "err", aerr)
		}
	}
	if waveErr != nil {
		return Outcome{}, fmt.Errorf("state %q wave: %w", st.ID, waveErr)
	}

	// The state's output is ALWAYS the results envelope, even for a wave of
	// one. A Starter's output shape must not depend on how many messages
	// happened to arrive, or a downstream consolidator works on Tuesday and
	// breaks on Wednesday. It is the same envelope a parallel handler produces,
	// so one consolidator agent reads either.
	envelope, err := resultsEnvelope(results)
	if err != nil {
		return Outcome{}, err
	}
	return r.captured(st, task, Outcome{Output: envelope})
}

// waveWidth is how many runs this state may dispatch at once: the author's
// ceiling, bounded by the deployment's.
//
// A definition that asks for more than the deployment allows is REFUSED rather
// than quietly given less. Silently capping is the shape of bug that has cost
// this codebase real time — an operator sets a number, the runtime uses a
// different one, and nothing says so.
func (r *agentRunner) waveWidth(st teamgraph.State) (int, error) {
	h := st.Handler
	if h.Fanout.Per == teamgraph.FanoutPerOnce {
		// One run holding the whole batch; the read is bounded by `batch` alone.
		w := h.Source.Batch
		if w <= 0 {
			w = defaultStarterBatch
		}
		return w, nil
	}
	w := h.Fanout.Max
	if b := h.Source.Batch; b > 0 && b < w {
		// Reading fewer than the ceiling is legitimate: the ceiling says "never
		// more than this", the batch says "take this many at a time".
		w = b
	}
	if r.maxWave > 0 && h.Fanout.Max > r.maxWave {
		return 0, fmt.Errorf("state %q fanout max=%d exceeds this deployment's ceiling of %d — "+
			"lower the definition's max, or raise the substrate's", st.ID, h.Fanout.Max, r.maxWave)
	}
	return w, nil
}

// defaultStarterBatch is how many messages a per=once wave reads when the
// definition says nothing. Matches the Channel tool's own subscribe default, so
// an author who reasons about one reasons about both.
const defaultStarterBatch = 10

// runWave dispatches the wave and returns one result per spawned run, in index
// order. Every result has a sink message published for it, whatever happened.
//
// Concurrency and the wait threshold mirror runParallel — a Starter wave IS a
// fan-out, and having two answers for "how many must succeed" would be two
// places to get it wrong.
func (r *agentRunner) runWave(ctx context.Context, st teamgraph.State, task *Task, msgs []ChannelMessage) ([]agentResult, error) {
	h := st.Handler
	waveID := mintWaveID()

	// per=once is ONE run holding every message; per=message is one run each.
	dispatches := len(msgs)
	if h.Fanout.Per == teamgraph.FanoutPerOnce {
		dispatches = 1
	}
	agentFor := func(i int) string {
		if h.Fanout.Agent != "" {
			return h.Fanout.Agent
		}
		// A list of agents fans the SAME message set across them; with
		// per=message and more messages than agents it cycles, so `agents` is
		// "these roles" rather than "this many runs".
		return h.Fanout.Agents[i%len(h.Fanout.Agents)]
	}

	// binds project THE source message, so they run only where there is one.
	if h.Fanout.Per != teamgraph.FanoutPerOnce {
		r.bindFromMessage(st, task, msgs[0])
	}
	env := r.envFor(st, task)

	need, err := requiredSuccesses(h.Fanout.Wait, dispatches)
	if err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make([]agentResult, dispatches)
	published := make([]bool, dispatches)
	sem := make(chan struct{}, parallelConcurrency(dispatches))
	var mu sync.Mutex // guards successes and published
	successes := 0

	// A staged dispatch must not short-circuit. The wait threshold exists to
	// stop runs nobody is waiting for, but an operator stepping through a wave
	// released each batch deliberately — cancelling one because an earlier batch
	// already met the threshold would make the debugger lie about what it ran.
	shortCircuit := !r.armed(st, BeforeDispatch)

	// emit publishes run i's sink message exactly once. The claim is taken under
	// the lock and the publish made outside it: publishSink is a store write
	// with its own timeout, and holding the wave's lock across it would
	// serialize a fan-out that exists to be parallel.
	emit := func(i int) {
		mu.Lock()
		if published[i] {
			mu.Unlock()
			return
		}
		published[i] = true
		mu.Unlock()
		r.publishSink(ctx, st, waveID, dispatches, results[i])
	}
	dispatched := 0
	dispatch := func(idx []int) error {
		var wg sync.WaitGroup
		for _, i := range idx {
			i := i
			agent := agentFor(i)
			slots := waveSlots(h, msgs, i)
			wg.Add(1)
			safego.Go(runCtx, "teamrun.wave_member", func() {
				defer wg.Done()
				// The count is the contract here too: a goroutine that
				// panicked outside dispatchOne's own recover still leaves a
				// result and its sink message (emit is exactly-once).
				decided, done := false, false
				defer func() {
					if done {
						return
					}
					if !decided {
						results[i] = agentResult{Index: i, Agent: agent, Ok: false, Error: fmt.Sprintf("agent %q panicked", agent)}
					}
					emit(i)
				}()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-runCtx.Done():
					// Cancelled before it ever ran — still a result, and still
					// a sink message, because the count is the contract.
					results[i] = agentResult{Index: i, Agent: agent, Ok: false, Error: runCtx.Err().Error()}
					decided = true
					emit(i)
					done = true
					return
				}
				res := r.dispatchOne(runCtx, st, env, agent, waveID, i, slots)
				func() {
					mu.Lock()
					defer mu.Unlock() // emit takes it again, panic or not
					results[i] = res
					decided = true
					if res.Ok {
						successes++
						// Never while review is armed: the rest may be held, and
						// cancelling a run a person is reviewing would throw their
						// review away. Asked at the moment of deciding, so arming
						// mid-wave protects the members still out.
						if shortCircuit && !r.reviewArmed(st) && successes >= need {
							cancel() // enough succeeded → stop the rest (no-op for wait:all)
						}
					}
				}()
				emit(i)
				done = true
			})
		}
		wg.Wait()
		dispatched += len(idx)
		return nil
	}
	pendingDispatch := func() []int {
		out := make([]int, 0, dispatches-dispatched)
		for i := dispatched; i < dispatches; i++ {
			out = append(out, i)
		}
		return out
	}

	// The one pause — before_dispatch. Every prompt is composed and nothing has
	// run. (There used to be a second, after the wave, holding its results off
	// the sink; holding results is now each member run's review hold, so the
	// Starter publishes every result as it settles and holds none itself.)
	if r.armed(st, BeforeDispatch) {
		err = stage(ctx, pendingDispatch,
			func(idx []int) (BreakDecision, error) {
				// Disarmed between two asks — the operator turned Debug off (one
				// disarmed during an ask is pauseAt's to release). That
				// means RELEASE the rest, never abandon it: the runs still owe
				// the sink a message each, and a wave that silently came up
				// short would hang a downstream fan-in.
				if !r.armed(st, BeforeDispatch) {
					return BreakDecision{Action: BreakContinue}, nil
				}
				return r.pauseAt(ctx, st, Breakpoint{
					State: st.ID, StateVisit: task.StateVisit, Phase: BeforeDispatch, Wave: waveID,
					WaveSize: dispatches, Pending: len(idx),
					Prompts: previewPrompts(h, msgs, agentFor, idx),
				})
			}, dispatch)
	} else {
		err = dispatch(pendingDispatch())
	}
	if err != nil {
		return results, err
	}

	if successes < need {
		wait := h.Fanout.Wait
		if wait == "" {
			wait = teamgraph.WaitAll
		}
		var fails []string
		for _, res := range results {
			if !res.Ok {
				fails = append(fails, fmt.Sprintf("%s: %s", res.Agent, res.Error))
			}
		}
		return results, fmt.Errorf("%d of %d runs succeeded, need %d (wait=%q): %s",
			successes, dispatches, need, wait, strings.Join(fails, "; "))
	}
	return results, nil
}

// dispatchOne spawns one run of the wave and ALWAYS returns a result, including
// for a panic in the spawner.
//
// It returns the result rather than publishing it: the wave publishes, through
// its exactly-once emit. The guarantee the recover protects is load-bearing: a fan-in
// counting sink messages cannot tell "still running" from "died", so a wave that
// produced fewer results than runs would turn a downstream wait into a hang.
// The count is the contract.
func (r *agentRunner) dispatchOne(ctx context.Context, st teamgraph.State, env Env, agent, waveID string, index int, slots map[string]string) (res agentResult) {
	res = agentResult{Index: index, Agent: agent}
	defer func() {
		if rec := recover(); rec != nil {
			res = agentResult{Index: index, Agent: agent, Ok: false,
				Error: fmt.Sprintf("agent %q panicked: %v", agent, rec)}
		}
	}()

	// BOTH authored: a starter node's System and Input come from the team's own
	// template. The attacker-influenceable part — the source message — is
	// carried in DataSlots, which are substituted AFTER expansion and never
	// scanned, so it is already outside the expander's reach.
	prompt := Prompt{Values: env.Values(), DataSlots: slots,
		SystemAuthored: r.operatorAuthored, InputAuthored: r.operatorAuthored}
	if st.Handler.Prompt != nil {
		prompt.System, prompt.Input = st.Handler.Prompt.System, st.Handler.Prompt.Input
	}
	// The wave this run belongs to rides ctx to the run-creation seam, which
	// stamps it on the run's ParentContext. A join, not a copy.
	// The member's review arming rides ctx to its run, read live: a state armed
	// part-way through a wave holds the members that have not finished yet.
	mctx := r.withMemberReview(r.withWave(ctx, env.WalkID, waveID, index), st)
	// timeout_ms bounds EACH run of a wave, from its dispatch — see timeout.go.
	var clk *heldClock
	var timeout *TimeoutError
	if ms := st.Handler.TimeoutMS; ms > 0 {
		timeout = &TimeoutError{State: st.ID, TimeoutMS: ms, Agent: agent}
		mctx, clk = startClock(mctx, time.Duration(ms)*time.Millisecond, timeout, r.pause)
		defer clk.finish()
	}
	sp, err := r.spawnMember(mctx, agent, prompt, "")
	res.RunID = sp.RunID
	if err != nil {
		res.Error = err.Error()
		if sp.Capped {
			// It ended, at its iteration limit — it was not cut, even if the
			// clock ran out as it did. Not a success; its sink message is an
			// error that still carries its last answer.
			res.Status, res.Output = MemberMaxIterations, sp.Output
			res.answer, res.structured = sp.FinalText, sp.Structured
			return res
		}
		if clk != nil && clk.timedOut() && ctx.Err() == nil {
			// Not a failure of the agent's: it ran out of the time the
			// definition gave it. The sink says which.
			res.Status, res.Error = SinkTimeout, timeout.Error()
		}
		return res
	}
	if sp.Status == MemberRejected {
		// Rejected is not a success: it does not count toward the wave's wait.
		// Its sink message still carries the answer the way a success's does.
		res.Status, res.Output, res.Error = SinkRejected, sp.Output, "rejected by the reviewer"
		res.answer, res.structured = sp.FinalText, sp.Structured
		return res
	}
	res.Ok, res.Output = true, sp.Output
	res.answer, res.structured = sp.FinalText, sp.Structured
	return res
}

// publishSink writes one run's outcome to the sink. Called through the wave's
// emit, which claims each index once, so no path can publish a run twice.
func (r *agentRunner) publishSink(ctx context.Context, st teamgraph.State, waveID string, waveSize int, res agentResult) {
	if st.Handler.Sink == nil {
		return
	}
	msg := SinkMessage{
		Wave: waveID, WaveSize: waveSize, Index: res.Index, Agent: res.Agent, RunID: res.RunID,
		Status: SinkOK, Output: res.answer, Structured: res.structured,
	}
	switch {
	case res.Status == SinkTimeout:
		msg.Status, msg.Output, msg.Error = SinkTimeout, "", res.Error
	case res.Status == SinkRejected:
		// The answer a person rejected is kept: the downstream decides what a
		// rejection means, and it cannot decide without seeing what was
		// rejected. Kept bare, with its structured form, as a success's is, so
		// the same binds read it.
		msg.Status, msg.Error = SinkRejected, res.Error
	case res.Status == MemberMaxIterations:
		// A failure, as an error says, but with its last answer kept bare
		// beside it, as a rejected answer is: it may be enough, and only the
		// downstream can judge that.
		msg.Status, msg.Error = SinkError, res.Error
	case !res.Ok:
		msg.Status, msg.Output, msg.Error = SinkError, "", res.Error
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		r.log().Error("teamrun: sink marshal failed — result not published", "state", st.ID, "wave_id", waveID, "err", err)
		return
	}
	// A survival ctx: the wave's result must reach the sink even when the
	// walk's ctx is already cancelled — by a sibling hitting the wait
	// threshold, or by the parent run. A cancelled parent must not be able to
	// make a downstream fan-in wait forever.
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	publish := r.channels.Publish
	if sp, ok := r.channels.(SinkPublisher); ok {
		publish = sp.PublishSink
	}
	if perr := publish(pctx, st.Handler.Sink.Channel, payload); perr != nil {
		r.log().Error("teamrun: sink publish failed — result not delivered",
			"state", st.ID, "wave_id", waveID, "channel", st.Handler.Sink.Channel, "err", perr)
	}
}

// waveSlots builds the data slots for one dispatch: the single message for
// per=message, the whole batch as a JSON array for per=once.
func waveSlots(h teamgraph.Handler, msgs []ChannelMessage, i int) map[string]string {
	if h.Fanout.Per == teamgraph.FanoutPerOnce {
		parts := make([]json.RawMessage, 0, len(msgs))
		for _, m := range msgs {
			parts = append(parts, m.Payload)
		}
		all, err := json.Marshal(parts)
		if err != nil {
			all = []byte("[]")
		}
		return map[string]string{StarterMessagesSlot: string(all)}
	}
	return map[string]string{StarterMessageSlot: string(msgs[i].Payload)}
}

// The reserved slots a Starter's prompt receives its payload in. Reserved: an
// operator writing one into a prompt that fills no slots gets it back
// unchanged, because nothing fills it there.
//
// Two, because the two fan-out shapes hand the agent different things: one
// message each (per=message), or the whole batch as a JSON array (per=once).
// Naming them separately means a template says which shape it expects, instead
// of a singular name quietly holding a list.
const (
	StarterMessageSlot  = teamgraph.StarterMessageSlot
	StarterMessagesSlot = teamgraph.StarterMessagesSlot
)

// log is the sink for what a Starter could not do but must not fail for.
func (r *agentRunner) log() *slog.Logger {
	if r.logger != nil {
		return r.logger
	}
	return slog.Default()
}

// bindFromMessage projects the source message into ${var.*} per `binds`, using
// the same strict-subset JSONPath the webhook projector uses — one dialect in
// the runtime, not two. A path that does not resolve binds nothing, matching
// capture's posture toward a document nobody promised.
func (r *agentRunner) bindFromMessage(st teamgraph.State, task *Task, msg ChannelMessage) {
	if len(st.Handler.Binds) == 0 {
		return
	}
	var doc interface{}
	if err := json.Unmarshal(msg.Payload, &doc); err != nil {
		return
	}
	for name, path := range st.Handler.Binds {
		segs, err := jsonpath.Parse(path)
		if err != nil {
			continue
		}
		if v, ok := jsonpath.Eval(doc, segs); ok {
			task.SetVar(name, jsonpath.Stringify(v))
		}
	}
}

// withWave puts this run's wave identity on ctx for the run-creation seam.
func (r *agentRunner) withWave(ctx context.Context, walkID, waveID string, index int) context.Context {
	if r.wave == nil {
		return ctx
	}
	return r.wave(ctx, walkID, waveID, index)
}

// mintWaveID / mintWalkID return fresh correlation ids. Short and opaque: they
// are join keys, not things anyone types.
func mintWaveID() string { return mintID("wav_") }
func mintWalkID() string { return mintID("wlk_") }

func mintID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}
