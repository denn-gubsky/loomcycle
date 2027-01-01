package loop

import (
	"context"
	"errors"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// callRecovery is what a run does about a model call that failed, in both
// loops: whether Call() refused it, its stream broke, or its stream closed
// before the answer was finished (RFC JL §3.1).
type callRecovery struct {
	// retries counts the failures in a row of the current (provider, model)
	// that were answered by asking it again. Given back when a turn is
	// ACCEPTED or the run moves to another pair — not when a stream opens: a
	// provider that opens every stream and then breaks it would be asked again
	// for ever and never reach the fallback. Capped at
	// RunOptions.MaxSameProviderRetries.
	retries int
	// fallbacks counts the run's provider switches, never given back; capped
	// by the policy's MaxAttempts.
	fallbacks int
	// turnSucceeded: the run has had an accepted turn, after which a pinned
	// run stays on its provider (FallbackPolicy.PinAfterSuccess).
	turnSucceeded bool
}

// accepted notes that the model finished a turn.
func (r *callRecovery) accepted() {
	r.retries = 0
	r.turnSucceeded = true
}

// failedCall is a model call that did not produce a turn.
type failedCall struct {
	err error
	// partial: it had streamed part of an answer to the run's events, which
	// the event announcing the next try has to void.
	partial bool
}

type recoveryOutcome int

const (
	// recoveryFailed: nothing left to try; the run fails with the call's error.
	recoveryFailed recoveryOutcome = iota
	// recoveryAgain: send the same turn again, to whatever provider opts now
	// names.
	recoveryAgain
	// recoveryCancelled: the run or its turn was cancelled while a retry waited.
	recoveryCancelled
)

// recover answers a failed call, in this order: the same provider again after
// a backoff, for a retryable error while that budget lasts; then the resolver
// is told what the failure says about the model; then the next provider, under
// the run's policy. callCtx is the ctx the call was made with: the run's, or
// the turn's where a turn can be cancelled on its own.
func (r *callRecovery) recover(callCtx context.Context, opts *RunOptions, f failedCall,
	emit func(providers.Event), msgs []providers.Message) recoveryOutcome {
	if callCtx.Err() != nil {
		return recoveryCancelled
	}
	if r.retries < opts.MaxSameProviderRetries && providers.ClassifyError(f.err) == providers.ErrorClassRetryable {
		r.retries++
		backoff := sameProviderRetryBackoff(r.retries)
		emit(providers.Event{Type: providers.EventRetry, Retry: &providers.RetryInfo{
			Provider: opts.Provider.ID(), Attempt: r.retries, WaitMs: backoff.Milliseconds(),
			Reason: providers.RetryReasonSchedule, DiscardsAttempt: f.partial,
		}})
		select {
		case <-callCtx.Done():
			return recoveryCancelled
		case <-time.After(backoff):
		}
		return recoveryAgain
	}
	// A restricted run's refusal to use the operator key is a decision about
	// this run, not an outage: it must not touch the matrix every run shares.
	if !errors.Is(f.err, providers.ErrOperatorKeyForbidden) {
		reportCallFault(opts, f.err)
	}
	outcome := tryProviderFallback(callCtx, opts, &r.fallbacks, f, emit, msgs, r.turnSucceeded)
	if outcome == fallbackOutcomeSwitched {
		r.retries = 0
	}
	switch {
	case callCtx.Err() != nil: // while the next provider was being resolved
		return recoveryCancelled
	case outcome == fallbackOutcomeSwitched:
		return recoveryAgain
	}
	return recoveryFailed
}

// callFailedEvent is the error event of a run its model call failed.
func callFailedEvent(err error) providers.Event {
	ev := providers.Event{Type: providers.EventError, Error: err.Error()}
	var se *providers.StreamError
	if errors.As(err, &se) {
		ev.ErrorInfo = se.Info()
	}
	return ev
}
