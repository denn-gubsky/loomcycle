package providers

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

// A panic after the answer was delivered whole must not turn it into a failure,
// nor may one whose caller is gone keep the goroutine.
func TestEventStream_RecoverSendsAtMostOneTerminalEvent(t *testing.T) {
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		ctx  context.Context
		cap  int
		send []Event
		want []EventType
	}{
		"mid-stream":     {context.Background(), 4, []Event{{Type: EventText}}, []EventType{EventText, EventError}},
		"after done":     {context.Background(), 4, []Event{{Type: EventDone}}, []EventType{EventDone}},
		"after an error": {context.Background(), 4, []Event{{Type: EventError}}, []EventType{EventError}},
		"caller gone":    {gone, 0, nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			out := make(chan Event, tc.cap)
			func() {
				defer close(out)
				s := NewEventStream(tc.ctx, tc.ctx, "p", out)
				defer s.Recover("m")
				for _, ev := range tc.send {
					s.Send(ev)
				}
				panic("broken")
			}()
			var got []EventType
			for ev := range out {
				got = append(got, ev.Type)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("events = %v, want %v", got, tc.want)
			}
		})
	}
}
