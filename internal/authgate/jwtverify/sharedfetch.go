package jwtverify

import (
	"context"
	"errors"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/safego"
)

// FetchTimeout bounds one fetch of a provider's document (its key set, its
// discovery document) when the HTTP client's own limit is longer or absent: no
// caller's deadline reaches it. It is the longest limit any of those clients has.
const FetchTimeout = 30 * time.Second

// SharedFetch is one fetch that several callers wait for. It runs on the
// server's time, not on that of the caller who happened to start it: an
// anonymous request may start one, and its disconnect must not end the fetch
// for everyone else and leave them to the retry interval.
type SharedFetch struct {
	done chan struct{}
	err  error // read only after done is closed
}

// StartFetch runs fn on its own goroutine under ctx's values, without ctx's
// cancellation, and ends it after timeout. fn stores what it fetched, under
// its owner's lock, before it returns. name names the goroutine in the panic
// metric.
func StartFetch(ctx context.Context, name string, timeout time.Duration, fn func(context.Context) error) *SharedFetch {
	f := &SharedFetch{done: make(chan struct{}), err: errors.New("the fetch did not finish")}
	ctx = context.WithoutCancel(ctx)
	safego.Go(ctx, name, func() {
		defer close(f.done) // also when fn panics, with the error above
		fctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		f.err = fn(fctx)
	})
	return f
}

// Running reports whether the fetch has not ended yet. No fetch (nil) is not
// running.
func (f *SharedFetch) Running() bool {
	if f == nil {
		return false
	}
	select {
	case <-f.done:
		return false
	default:
		return true
	}
}

// Wait waits for the fetch and returns its error, or ctx's when ctx ends
// first; the fetch goes on then.
func (f *SharedFetch) Wait(ctx context.Context) error {
	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		return ctx.Err()
	}
}
