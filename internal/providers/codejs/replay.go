package codejs

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// This file is the RFC J Appendix B replay engine — the stateless successor to
// the Mechanism-1 parked-goroutine continuation. There is no continuation, no
// registry, no parked goroutine: each Provider.Call builds a fresh runtime,
// REPLAYS the run's recorded tool results (already in the transcript), and
// stops at the first un-recorded call (the "frontier"), which the loop then
// dispatches. The transcript IS the durable memoization log, so a run is
// resumable across restart/replica for free.

// toolRecord is one already-dispatched tool call recovered from the
// transcript: the call the JS made (name+input) and the result the loop
// returned (text+isError). Replayed in order to fast-forward run() to its
// frontier.
type toolRecord struct {
	name    string
	input   json.RawMessage
	text    string
	isError bool
}

// frontierStop is the sentinel Interrupt value for "run() reached its next
// un-recorded tool call." The provider emits an EventToolCall for it.
type frontierStop struct {
	idx   int
	name  string
	input json.RawMessage
}

// replayDivergence is the sentinel for "the replayed call sequence no longer
// matches the recorded one" — a control-flow change across re-execution that
// must never feed a mismatched result into the JS.
type replayDivergence struct {
	idx      int
	expected string
	got      string
}

// replayState drives one Call's execution. It runs entirely on the runtime
// goroutine (the bound tool funcs call emit synchronously); nothing crosses
// goroutines, so there is no goja-Value-escape concern.
type replayState struct {
	rt       *goja.Runtime
	recorded []toolRecord
	k        int // index of the next tool call run() makes this execution

	frontier *frontierStop     // set when run() reaches an un-recorded call
	diverged *replayDivergence // set when the replayed sequence mismatches

	// cause records WHY interruptWatch stopped the runtime — it is the single
	// authoritative signal for the stop reason, set on the watch goroutine
	// immediately before rt.Interrupt and read on the runtime goroutine after
	// run() returns the interrupt error. Both classifyRunErr AND the frontier
	// check branch on it instead of re-deriving the cause: deriving from
	// ctx.Err() races the timer (a genuine budget timeout coinciding with a
	// parent cancel would misreport as cancelled), and a coincident timeout
	// would otherwise be masked by state.frontier (the run would dispatch one
	// more tool call past its deadline). atomic — crosses the two goroutines.
	cause atomic.Int32

	// begun is when this turn began, and lastCall how long after it run() last
	// made a tool call, replayed or new. The runtime goroutine writes lastCall
	// and interruptWatch reads it.
	begun    time.Time
	lastCall atomic.Int64
}

// sinceLastCall is how long the code has run without a tool call. A turn runs
// all the code of the turns before it again, so this, and not the turn's own
// length, says how long one stretch of it takes.
func (s *replayState) sinceLastCall() time.Duration {
	return time.Since(s.begun) - time.Duration(s.lastCall.Load())
}

// interruptCause enumerates why interruptWatch stopped the runtime. causeNone
// means the watcher did not fire: run() finished, or was interrupted by a
// frontier / divergence (both set their own state fields).
type interruptCause int32

const (
	causeNone         interruptCause = iota
	causeCancel                      // ctx cancelled (operator/parent)
	causeTimeout                     // whole-run budget of active time elapsed
	causeStretchLimit                // maxStretch without a tool call, with budget left
)

// interruptCause reads the authoritative stop reason set by interruptWatch.
func (s *replayState) interruptCause() interruptCause { return interruptCause(s.cause.Load()) }

// emit is the toolEmitter the bindings call for every JS tool invocation.
// It either fast-forwards a recorded result, or stops at the frontier — both
// without dispatching anything (the provider/loop dispatches the frontier).
func (s *replayState) emit(name string, input json.RawMessage) (string, bool, error) {
	s.lastCall.Store(int64(time.Since(s.begun)))
	idx := s.k
	s.k++
	if idx < len(s.recorded) {
		rec := s.recorded[idx]
		// Divergence guard: ambient determinism (sandbox.go) keeps the
		// replayed call sequence identical to the recorded one. A mismatch
		// means control flow changed (an unhooked non-determinism source, an
		// anchor/seed shift on a cross-process resume, or tools
		// changed mid-run) — abort rather than feed the wrong result into the
		// JS. We check BOTH the tool name AND the input: a same-name call with
		// different ARGS (e.g. a key derived from the clock/RNG that shifted on
		// resume) would otherwise pass a name-only guard and silently consume
		// a stale result. Inputs are compared canonically (key-order-
		// independent) to avoid false positives from JSON re-encoding.
		if rec.name != name {
			s.diverged = &replayDivergence{idx: idx, expected: rec.name, got: name}
			s.rt.Interrupt(s.diverged)
			return "", false, nil
		}
		if !matchesRecorded(rec.input, input) {
			s.diverged = &replayDivergence{
				idx:      idx,
				expected: rec.name + " " + truncForErr(canonicalJSON(rec.input)),
				got:      name + " " + truncForErr(canonicalJSON(input)),
			}
			s.rt.Interrupt(s.diverged)
			return "", false, nil
		}
		return rec.text, rec.isError, nil // fast-forward: replay recorded result
	}
	// Frontier: the first un-recorded call. Abort this execution; the provider
	// emits the tool_use for the loop to dispatch. Copy the input — the
	// runtime that produced it is discarded after this Call.
	s.frontier = &frontierStop{idx: idx, name: name, input: append(json.RawMessage(nil), input...)}
	s.rt.Interrupt(s.frontier)
	return "", false, nil
}

// canonicalJSON renders raw key-order-independently (unmarshal then
// re-marshal — encoding/json sorts object keys), falling back to the raw
// string when it does not parse (so two byte-identical-but-unparseable inputs
// still compare equal). Used by the divergence guard to compare a replayed
// tool input against the recorded one without false positives from key
// reordering or whitespace.
func canonicalJSON(raw json.RawMessage) string {
	var v interface{}
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return string(raw)
	}
	return string(b)
}

// sameCanonicalJSON reports whether two tool inputs are equal ignoring object
// key order / whitespace.
func sameCanonicalJSON(a, b json.RawMessage) bool {
	return canonicalJSON(a) == canonicalJSON(b)
}

// maskedLeafRe matches a string the stored transcript masked whole, perhaps
// after an auth scheme it keeps ("Bearer [redacted]").
var maskedLeafRe = regexp.MustCompile(`^((?i:bearer|basic|token|digest|negotiate)[ \t]+)?\[redacted\]$`)

// matchesRecorded reports whether a replayed tool input is the recorded one. A
// run resumed from its stored transcript finds the secrets of its earlier calls
// masked there, while the script computes the real ones again: a masked string
// matches any string in its place. Everything around it must still be equal.
func matchesRecorded(recorded, replayed json.RawMessage) bool {
	if sameCanonicalJSON(recorded, replayed) {
		return true
	}
	if !bytes.Contains(recorded, []byte("[redacted]")) {
		return false
	}
	var a, b any
	if json.Unmarshal(recorded, &a) != nil || json.Unmarshal(replayed, &b) != nil {
		return false
	}
	return matchesMasked(a, b)
}

func matchesMasked(recorded, replayed any) bool {
	switch r := recorded.(type) {
	case map[string]any:
		p, ok := replayed.(map[string]any)
		if !ok || len(p) != len(r) {
			return false
		}
		for k, v := range r {
			if pv, ok := p[k]; !ok || !matchesMasked(v, pv) {
				return false
			}
		}
		return true
	case []any:
		p, ok := replayed.([]any)
		if !ok || len(p) != len(r) {
			return false
		}
		for i := range r {
			if !matchesMasked(r[i], p[i]) {
				return false
			}
		}
		return true
	case string:
		p, ok := replayed.(string)
		if !ok {
			return false
		}
		m := maskedLeafRe.FindStringSubmatch(r)
		return p == r || m != nil && strings.HasPrefix(p, m[1])
	default: // a number, a bool or null; a map or list on the other side differs in type
		return recorded == replayed
	}
}

// truncForErr bounds a canonical-input snippet embedded in a divergence error
// so a large argument cannot blow up the message.
func truncForErr(s string) string {
	const max = 120
	if len(s) > max {
		return s[:max] + "…"
	}
	return s
}

// extractRecorded recovers, in order, the tool calls already dispatched in
// this run from the transcript: each assistant tool_use block paired with its
// user tool_result block by tool_use id. A tool_use without a matching result
// (shouldn't happen on a well-formed resume) stops the scan — we never replay
// past a result we don't have.
func extractRecorded(req providers.Request) []toolRecord {
	type res struct {
		text    string
		isError bool
	}
	results := make(map[string]res)
	type use struct {
		id    string
		name  string
		input json.RawMessage
	}
	var uses []use
	for _, m := range req.Messages {
		for _, b := range m.Content {
			switch b.Type {
			case "tool_use":
				uses = append(uses, use{id: b.ToolUseID, name: b.ToolName, input: b.ToolInput})
			case "tool_result":
				results[b.ToolUseID] = res{text: b.Text, isError: b.IsError}
			}
		}
	}
	recs := make([]toolRecord, 0, len(uses))
	for _, u := range uses {
		r, ok := results[u.id]
		if !ok {
			break
		}
		recs = append(recs, toolRecord{name: u.name, input: u.input, text: r.text, isError: r.isError})
	}
	return recs
}

// extractFinalText pulls the final_text out of run()'s return value. run() may
// return {final_text: "...", metadata?}, a bare string, or nothing — all map
// to a string. Must be called on the runtime goroutine.
func extractFinalText(rt *goja.Runtime, v goja.Value) string {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return ""
	}
	if obj, ok := v.(*goja.Object); ok {
		if ft := obj.Get("final_text"); ft != nil && !goja.IsUndefined(ft) && !goja.IsNull(ft) {
			return ft.String()
		}
		if b, err := v.ToObject(rt).MarshalJSON(); err == nil {
			return string(b)
		}
	}
	return v.String()
}
