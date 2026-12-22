package ratelimit

import (
	"context"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
)

// DoGeneration is Do for a call that costs money whether or not its answer
// arrives. With an error it also reports whether the last request reached the
// wire with no answer to it: only then may something have been made and billed.
func DoGeneration(ctx context.Context, cfg Config, attempt func(ctx context.Context) (*http.Response, error)) (resp *http.Response, unanswered bool, err error) {
	var sent atomic.Bool
	resp, err = Do(ctx, cfg, func(c context.Context) (*http.Response, error) {
		sent.Store(false)
		r, err := attempt(httptrace.WithClientTrace(c, &httptrace.ClientTrace{WroteHeaders: func() { sent.Store(true) }}))
		if err == nil {
			// The engine answered, so a cancel while a 429 is waited out
			// leaves nothing unknown.
			sent.Store(false)
		}
		return r, err
	})
	return resp, err != nil && sent.Load(), err
}
