package providers

import (
	"context"
	"log/slog"
)

// EventStream is the sending side of one model call's events: what the drivers
// that read an HTTP stream share (RFC JL §2.2). The parsing stays with each.
type EventStream struct {
	callCtx, streamCtx context.Context
	provider           string
	out                chan<- Event
	skipped            bool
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

// SkippedFrame notes a frame that could not be decoded, once per stream. The
// frame itself is not logged: it may hold a part of the answer.
func (s *EventStream) SkippedFrame(err error) {
	if s.skipped {
		return
	}
	s.skipped = true
	slog.WarnContext(s.callCtx, "skipped a provider stream frame that could not be decoded", "provider", s.provider, "err", err)
}
