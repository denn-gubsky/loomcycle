// Package streamhttp provides HTTP client + body-wrapping utilities for
// long-running streaming responses (LLM SSE streams). It replaces the
// "http.Client.Timeout = 5 * time.Minute" wall-clock pattern with two
// finer timeouts:
//
//   - ResponseHeaderTimeout, set on the Transport: caps time-to-first-byte.
//     The model has this long to start emitting after we POST.
//   - Per-byte idle timeout, applied to the response body via WrapBody:
//     caps stalls *between* body bytes. Long but actively-emitting streams
//     are allowed to run as long as they keep producing — only stalled
//     streams get killed.
//
// Why the change: a single Client.Timeout cancels the entire request,
// including the body read. For long final turns where the model is
// streaming a large structured response (e.g. job-searcher building a
// 25-position ingest payload), the wall-clock timeout fires mid-stream
// and the agent run fails. Per-byte idle is the right shape — it
// distinguishes "model is generating, just slowly" from "model has
// stopped emitting and we should give up."
package streamhttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"
)

// Default timeout values applied when Options is zero.
const (
	// DefaultHeaderTimeout is generous because cold-start LLM endpoints
	// (Anthropic during a regional load spike, Ollama warming a 70b
	// model) can legitimately take 30+ seconds to deliver headers.
	DefaultHeaderTimeout = 60 * time.Second

	// DefaultIdleTimeout is the gap-between-body-bytes ceiling. With
	// reasoning-model thinking blocks (Anthropic extended thinking,
	// DeepSeek-R1 chain-of-thought), pauses of 30-60 seconds between
	// tokens are normal. 90 seconds gives a safety margin without
	// keeping a fully-stalled connection forever.
	DefaultIdleTimeout = 90 * time.Second

	// maxIdleConns is how many idle connections a client keeps, in all and to
	// one host: a driver talks to one host. Go's per-host default is 2, so an
	// HTTP/1.1 backend (a local model server, one connection per call in
	// flight) was reconnected to on most calls above two at once. Vendors on
	// HTTP/2 share one connection and are not affected.
	maxIdleConns = 100
)

// Options configures the timeouts a driver applies to its provider HTTP
// calls. A zero field falls back to the matching Default*. Driver
// constructors should resolve the defaults at New() time so the Driver
// struct holds the real value (no surprise behaviour change if a future
// caller mutates this constant).
type Options struct {
	HeaderTimeout time.Duration
	IdleTimeout   time.Duration
}

// Resolve returns a copy with zero fields replaced by their defaults.
// Drivers call this once in New() so subsequent Call()s see concrete values.
func (o Options) Resolve() Options {
	if o.HeaderTimeout <= 0 {
		o.HeaderTimeout = DefaultHeaderTimeout
	}
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = DefaultIdleTimeout
	}
	return o
}

// NewClient returns an *http.Client suitable for LLM streaming. The
// client has NO Timeout (would cap mid-stream); the Transport carries
// ResponseHeaderTimeout. Per-byte idle detection on the response body
// is the caller's job — wrap resp.Body with WrapBody in each Call().
//
// We build a fresh Transport rather than cloning http.DefaultTransport.
// Sharing the default pool across drivers means one stalled connection
// (e.g. a hung Anthropic session) can starve another driver's reuse —
// observed in production. A per-driver Transport keeps the failure
// domains separate.
func NewClient(headerTimeout time.Duration) *http.Client {
	if headerTimeout <= 0 {
		headerTimeout = DefaultHeaderTimeout
	}
	return &http.Client{
		Transport: &http.Transport{
			ResponseHeaderTimeout: headerTimeout,
			// Defaults from http.DefaultTransport for the rest:
			Proxy:                 http.ProxyFromEnvironment,
			MaxIdleConns:          maxIdleConns,
			MaxIdleConnsPerHost:   maxIdleConns,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		},
	}
}

// PatientTransport is a transport that can copy itself without its
// response-header timeout.
type PatientTransport interface {
	http.RoundTripper
	WithoutHeaderTimeout() http.RoundTripper
}

// WithoutHeaderTimeout is c without its response-header timeout, for a call
// whose answer begins only when the work is done; the caller's ctx bounds it.
// The Transport is copied, keeping its proxy and TLS settings. One that wraps an
// *http.Transport gives its own copy (PatientTransport), so what it guards stays
// guarded. A client with any other Transport (a test's) is returned as it is.
func WithoutHeaderTimeout(c *http.Client) *http.Client {
	if w, ok := c.Transport.(PatientTransport); ok {
		return &http.Client{Transport: w.WithoutHeaderTimeout(), CheckRedirect: c.CheckRedirect, Jar: c.Jar}
	}
	t, ok := c.Transport.(*http.Transport)
	if !ok || t.ResponseHeaderTimeout <= 0 {
		return c
	}
	t = t.Clone()
	t.ResponseHeaderTimeout = 0
	// Clone copies the TLS config net/http made for HTTP/2, and a transport that
	// comes with a TLS config does not turn HTTP/2 on by itself. The copy would
	// offer h2 and then fail to read the answer.
	if t.TLSClientConfig != nil && slices.Contains(t.TLSClientConfig.NextProtos, "h2") {
		t.ForceAttemptHTTP2 = true
	}
	return &http.Client{Transport: t, CheckRedirect: c.CheckRedirect, Jar: c.Jar}
}

// ErrStreamIdle is the cause a request's context is cancelled with when its
// body delivered nothing for the idle timeout.
var ErrStreamIdle = errors.New("the provider sent nothing")

// WrapBody wraps an HTTP response body so that it cancels the request's
// context after idleTimeout elapses without a Read returning bytes.
// Each Read with n>0 resets the timer; Close stops the timer and is
// idempotent.
//
// Use this in driver Call() implementations:
//
//	ctx, cancel := context.WithCancelCause(parentCtx)
//	req, _ := http.NewRequestWithContext(ctx, ...)
//	resp, err := client.Do(req)
//	if err != nil {
//	    cancel(nil)
//	    return nil, err
//	}
//	resp.Body = streamhttp.WrapBody(resp.Body, idleTimeout, cancel)
//	// ... read resp.Body in the SSE loop. defer resp.Body.Close().
//	// defer cancel(nil) at the top of Call() is the standard ctx cleanup.
//
// On idle, cancel(ErrStreamIdle) fires and the next Read on the underlying
// body fails. The read error alone does not say who ended the request, so ask
// context.Cause(ctx): providers.NewStreamReadError does.
//
// There's a small race window: if a Read is in flight when the timer
// fires, cancel runs even though bytes were arriving. The consequence is a
// spurious idle failure right at the threshold.
func WrapBody(rc io.ReadCloser, idleTimeout time.Duration, cancel context.CancelCauseFunc) io.ReadCloser {
	if idleTimeout <= 0 {
		idleTimeout = DefaultIdleTimeout
	}
	return &idleReadCloser{
		rc:   rc,
		idle: idleTimeout,
		timer: time.AfterFunc(idleTimeout, func() {
			cancel(fmt.Errorf("%w for %s", ErrStreamIdle, idleTimeout))
		}),
	}
}

// idleReadCloser is the WrapBody implementation. The timer is created
// in WrapBody (so we don't need a separate Start step) and torn down
// in Close. Concurrent Close vs Read is allowed; the mutex serializes
// every timer operation (Read's Reset vs Close's Stop), makes Close
// idempotent, and prevents a double Stop — exp7 I7: Read previously
// called timer.Reset unlocked while Close called timer.Stop after
// releasing mu, racing two operations on the same *time.Timer.
type idleReadCloser struct {
	rc    io.ReadCloser
	idle  time.Duration
	timer *time.Timer

	mu     sync.Mutex
	closed bool
}

func (i *idleReadCloser) Read(p []byte) (int, error) {
	// Read on the underlying body stays OUTSIDE the lock — it blocks until
	// bytes arrive, and holding mu would serialize a Close behind it.
	n, err := i.rc.Read(p)
	if n > 0 {
		i.mu.Lock()
		// Don't resurrect the timer after Close stopped it; otherwise
		// serialize the Reset against Close's Stop. If the timer already
		// fired, cancel() ran and the next Read sees the context error.
		if !i.closed {
			i.timer.Reset(i.idle)
		}
		i.mu.Unlock()
	}
	return n, err
}

func (i *idleReadCloser) Close() error {
	i.mu.Lock()
	if i.closed {
		i.mu.Unlock()
		return nil
	}
	i.closed = true
	// Stop inside the critical section so it can never race a concurrent
	// Read's Reset on the same timer.
	i.timer.Stop()
	i.mu.Unlock()
	return i.rc.Close()
}
