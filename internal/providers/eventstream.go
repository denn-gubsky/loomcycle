package providers

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
)

// EventStream is the sending side of one model call's events: what the drivers
// that read an HTTP stream share (RFC JL §2.2). The parsing stays with each.
type EventStream struct {
	callCtx, streamCtx context.Context
	provider           string
	out                chan<- Event
	skipped            bool
	ended              bool // the terminal event was delivered
}

// NewEventStream sends to out for the provider instance named provider.
//
// callCtx is the caller's; streamCtx is its child the request was sent with,
// which the idle timer cancels (streamhttp.WrapBody). They are separate because
// only the caller's cancel means that nobody wants the events any more: sent
// under streamCtx, the error reporting an idle timeout was dropped about half
// the time.
func NewEventStream(callCtx, streamCtx context.Context, provider string, out chan<- Event) *EventStream {
	return &EventStream{callCtx: callCtx, streamCtx: streamCtx, provider: provider, out: out}
}

// Send delivers ev, or returns false when the caller is gone: return at once
// then, so that the channel is closed. A consumer therefore reads to the end or
// cancels the ctx it called with.
func (s *EventStream) Send(ev Event) bool {
	select {
	case s.out <- ev:
		if ev.Type == EventDone || ev.Type == EventError {
			s.ended = true
		}
		return true
	case <-s.callCtx.Done():
		return false
	}
}

// ReadFailed ends the stream with err, what reading the body returned.
func (s *EventStream) ReadFailed(err error) {
	s.Send(NewStreamReadError(s.streamCtx, s.provider, err).Event())
}

// ProviderFailed ends the stream with an error the provider reported in it.
// status is the HTTP status it stands for, 0 when unknown.
func (s *EventStream) ProviderFailed(status int, msg string) {
	s.Send(NewStreamProviderError(s.provider, status, msg).Event())
}

// Truncated ends a stream whose body ended without the finish marker; msg
// names the marker.
func (s *EventStream) Truncated(msg string) {
	s.Send(NewStreamTruncated(s.provider, msg).Event())
}

// Recover turns a panic while the stream was read into the stream's error, so
// that a fault in a parser costs the call and not the process, with every
// tenant's runs in it. Defer it directly in the goroutine that reads, after the
// deferred close of the channel: it then runs before that close.
//
// It stands in for internal/safego, which this module cannot import, so the
// panic is logged but not counted in loomcycle_goroutine_panics_total.
func (s *EventStream) Recover(model string) {
	p := recover()
	if p == nil {
		return
	}
	slog.ErrorContext(s.callCtx, "reading a provider stream panicked; recovered",
		"provider", s.provider, "model", model, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
	if !s.ended {
		s.Send(NewStreamPanic(s.provider).Event())
	}
}

// SkippedFrame notes a frame that could not be decoded, once per stream. The
// frame itself is not logged: it may hold a part of the answer.
func (s *EventStream) SkippedFrame(err error) {
	if s.skipped {
		return
	}
	s.skipped = true
	slog.WarnContext(s.callCtx, "skipped a provider stream frame that could not be decoded", "provider", s.provider, "err", err)
}
