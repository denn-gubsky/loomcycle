package providers

import (
	"bufio"
	"context"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/errkind"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// StreamErrorKind says how a model stream that had already begun failed.
type StreamErrorKind string

const (
	// StreamProviderError — the provider said so itself, in an error frame
	// inside a 200 stream. StreamError.Status says which error, when known.
	StreamProviderError StreamErrorKind = "provider_error"
	// StreamIdle — no byte arrived for the driver's idle timeout.
	StreamIdle StreamErrorKind = "idle"
	// StreamTransport — the connection broke while the body was being read.
	StreamTransport StreamErrorKind = "transport"
	// StreamTruncated — the body ended cleanly without the provider's own
	// finish marker, so the answer is cut.
	StreamTruncated StreamErrorKind = "truncated"
	// StreamPanic — the driver itself panicked while it read the stream.
	StreamPanic StreamErrorKind = "panic"
)

// StreamError is a model call that failed after its stream began. A driver
// sends it as an event (Event()), because Call() has returned by then.
//
// It exists because an error frame carries no HTTP status and no "<name>
// <code>:" prefix, so the text rules in ClassifyError, written for the errors
// Call() returns, read every such failure as unknown (RFC JL §2.1).
type StreamError struct {
	// Provider is the id of the provider instance that failed.
	Provider string
	Kind     StreamErrorKind
	// Status is the HTTP status the provider gives the same error outside a
	// stream; 0 when unknown.
	Status int
	// Msg is the text shown to people: Event.Error.
	Msg string
	// Err is the cause, when there is one.
	Err error
}

func (e *StreamError) Error() string { return e.Msg }
func (e *StreamError) Unwrap() error { return e.Err }

// Event is e as the terminal event of a stream.
func (e *StreamError) Event() Event {
	return Event{Type: EventError, Error: e.Msg, Err: e}
}

// NewStreamProviderError is an error the provider reported inside the stream.
// status is the HTTP status it stands for, 0 when unknown.
func NewStreamProviderError(provider string, status int, msg string) *StreamError {
	return &StreamError{Provider: provider, Kind: StreamProviderError, Status: status, Msg: msg}
}

// NewStreamTruncated is a stream that ended without its finish marker; msg
// names the marker.
func NewStreamTruncated(provider, msg string) *StreamError {
	return &StreamError{Provider: provider, Kind: StreamTruncated, Msg: msg}
}

// NewStreamPanic is a stream whose driver panicked. The panic's own text goes to
// the log only: it describes our code, and may quote a part of the answer.
func NewStreamPanic(provider string) *StreamError {
	return &StreamError{Provider: provider, Kind: StreamPanic, Msg: provider + ": the driver failed while it read the response stream"}
}

// NewStreamReadError is a body that could not be read to its end. ctx is the
// context the request was sent with: a read fails the same way when the idle
// timer ended it and when the caller did, and only ctx's cause tells them apart.
func NewStreamReadError(ctx context.Context, provider string, err error) *StreamError {
	e := &StreamError{Provider: provider, Kind: StreamTransport, Msg: "stream read: " + err.Error(), Err: err}
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, streamhttp.ErrStreamIdle):
		e.Kind, e.Err = StreamIdle, cause
	case cause != nil:
		// The caller's cancel or deadline, whatever the transport made of it.
		// ctx.Err() keeps a cancel with a cause of its own (an operator's turn
		// cancel) recognisable as one.
		e.Err = fmt.Errorf("%w: %w", ctx.Err(), cause)
	case errors.Is(err, bufio.ErrTooLong):
		// One frame larger than the driver's buffer. The connection is fine,
		// and the same answer would fail again.
		e.Kind = StreamProviderError
	}
	return e
}

// class is e's ErrorClass.
func (e *StreamError) class() ErrorClass {
	switch e.Kind {
	case StreamIdle, StreamTruncated, StreamPanic:
		return ErrorClassRetryable
	case StreamTransport:
		switch {
		case errors.Is(e.Err, context.Canceled):
			return ErrorClassCancelled
		case errors.Is(e.Err, context.DeadlineExceeded):
			return ErrorClassDeadlineExceeded
		}
		return ErrorClassRetryable
	default:
		return classifyStatus(e.Status, e.Msg)
	}
}

// stallsModel reports whether e says the model is unusable for every run. A
// stream that was cut, stalled or refused for load does not: the next call may
// well be served, so it asks for the short cooldown instead (RFC JL D6).
func (e *StreamError) stallsModel() bool {
	if e.Kind != StreamProviderError || e.Status == statusOverloaded {
		return false
	}
	return e.class() != ErrorClassPermanent || e.Status == 404
}

// Info says what e means for whoever has to act on it, when it ended the run.
// Nil when e is not a failure another try may get past: the caller's cancel, or
// a refusal whose meaning only its text has.
func (e *StreamError) Info() *errkind.Info {
	if e.class() != ErrorClassRetryable {
		return nil
	}
	return &errkind.Info{Category: errkind.CategoryTransient, Retryable: true,
		Description: "The model provider's answer broke off before it was complete. The request is valid; send it again."}
}

// StreamFailure is the error an EventError carries: the driver's typed one, or
// its text for a sender that set none.
func StreamFailure(ev Event) error {
	if ev.Err != nil {
		return ev.Err
	}
	return errors.New(ev.Error)
}

// statusOverloaded is Anthropic's "temporarily overloaded" status.
const statusOverloaded = 529
