package providers

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// The idle timer cancels the request's context. The error saying so must still
// reach a consumer whose channel is full at that moment.
func TestEventStream_IdleTimeoutDoesNotDropTheError(t *testing.T) {
	// A select picks at random between two ready cases, so once proves little.
	for range 50 {
		streamCtx, cancel := context.WithCancelCause(context.Background())
		out := make(chan Event, 1)
		s := NewEventStream(context.Background(), streamCtx, "p", out)
		s.Send(Event{Type: EventText, Text: "a"})
		cancel(fmt.Errorf("%w for 1s", streamhttp.ErrStreamIdle))
		go func() {
			defer close(out)
			s.ReadFailed(context.Canceled)
		}()
		var last Event
		for ev := range out {
			last = ev
		}
		var se *StreamError
		if !errors.As(last.Err, &se) || se.Kind != StreamIdle || se.Provider != "p" {
			t.Fatalf("last event = %+v, want the idle error", last)
		}
	}
}

// A caller that is gone frees the driver's goroutine, full channel or not.
func TestEventStream_CallerCancelStopsASend(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := NewEventStream(ctx, ctx, "p", make(chan Event))
	done := make(chan bool)
	go func() { done <- s.Send(Event{Type: EventText}) }()
	cancel()
	select {
	case sent := <-done:
		if sent {
			t.Error("Send reported an event nobody received as sent")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Send still blocks after the caller cancelled")
	}
}
