package netguard

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync/atomic"
)

// A request can carry a credential that may be sent only to the URLs it is
// restricted to. The request itself was checked against those URLs; a
// redirect is the server choosing another destination, and Go forwards most
// headers to it (Authorization only within the same domain, a custom header
// such as X-API-Key anywhere). So a request whose context is pinned follows no
// redirect at all.
//
// The caller pins the context it will send the request with, before it
// resolves the credentials for that request; whatever hands out a restricted
// credential marks it (Pin); the client's redirect policy reads it.

type pinKey struct{}

// pinState is the record WithPinnable puts on a context.
type pinState struct {
	// pinned: the request carries a restricted credential (Pin).
	pinned atomic.Bool
	// cleartext: it carries one to a plain-http URL (PinCleartext).
	cleartext atomic.Bool
	// cleartextOK: the sender made the context with WithCleartextPinnable,
	// so it sends the request with it through a GuardCleartext client.
	cleartextOK bool
}

// WithPinnable returns a context on which Pin can record that the request it
// carries must not be redirected. Credentials resolved with this context and
// the request sent with it see the same record.
func WithPinnable(ctx context.Context) context.Context {
	if _, ok := ctx.Value(pinKey{}).(*pinState); ok {
		return ctx
	}
	return context.WithValue(ctx, pinKey{}, new(pinState))
}

// WithCleartextPinnable is WithPinnable for a sender that may carry a
// restricted credential over plain http (RFC IG). The sender promises two
// things the check depends on: it sends the request with the returned
// context, so the connection hook runs on that send, and through a client
// wrapped by GuardCleartext, so the request goes to its peer directly and
// over net/http. A credential resolved with a plain WithPinnable context
// cannot be pinned as cleartext (PinCleartext reports false): a sender that
// resolves with one context and sends with another (or through a gRPC or
// proxied transport) would skip the check, so it is refused instead.
//
// It always starts a fresh record, never sharing an outer context's: the
// promise is about this one request.
func WithCleartextPinnable(ctx context.Context) context.Context {
	st := &pinState{cleartextOK: true}
	ctx = context.WithValue(ctx, pinKey{}, st)
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { refuseCleartextToPublic(st, info.Conn) },
	})
}

// Pin records that the request sent with ctx carries a credential restricted
// to its destination. It reports false when ctx was not made by WithPinnable:
// the caller then has no way to keep the request from being redirected.
func Pin(ctx context.Context) bool {
	st, ok := ctx.Value(pinKey{}).(*pinState)
	if ok {
		st.pinned.Store(true)
	}
	return ok
}

// PinCleartext is Pin for a credential about to be sent to a plain-http URL
// (RFC IG). On top of Pin's no-redirect rule, a request sent with ctx over a
// connection that is not TLS must be connected to a private, loopback or
// link-local address (IsPrivateIP); any other is closed before the request is
// written, so the secret never crosses a public network in the clear. It
// reports false, and records nothing, for a ctx not made by
// WithCleartextPinnable: that sender has not promised the send the check needs.
func PinCleartext(ctx context.Context) bool {
	st, ok := ctx.Value(pinKey{}).(*pinState)
	if !ok || !st.cleartextOK {
		return false
	}
	st.pinned.Store(true)
	st.cleartext.Store(true)
	return true
}

// cleartextPinned reports whether PinCleartext was called on ctx.
func cleartextPinned(ctx context.Context) bool {
	st, ok := ctx.Value(pinKey{}).(*pinState)
	return ok && st.cleartext.Load()
}

// ErrCleartextViaProxy refuses a cleartext-pinned request its transport would
// send through a proxy: the connection hook would then judge the proxy's
// address, not the destination's, and the credential would cross whatever
// network lies beyond the proxy unencrypted.
var ErrCleartextViaProxy = errors.New("netguard: a request carrying a restricted credential over http is never sent through a proxy")

// ErrCleartextTransport refuses a cleartext-pinned request on a transport
// that is not net/http's: nothing proves it calls the connection hook or
// keeps off a proxy.
var ErrCleartextTransport = errors.New("netguard: a request carrying a restricted credential over http needs the runtime's own net/http transport")

// GuardCleartext returns a shallow copy of c that sends a cleartext-pinned
// request (PinCleartext) only directly to its peer: a proxy its transport
// would use for that request (an explicit one, or HTTP_PROXY from the
// environment, which http.DefaultTransport reads) refuses the request with
// ErrCleartextViaProxy before any connection is made. A transport that is not
// an *http.Transport refuses every cleartext-pinned request
// (ErrCleartextTransport). Other requests are sent as c sent them. A sender
// using WithCleartextPinnable sends through a client wrapped by this.
//
// The transport is cloned, so the copy has its own connection pool: call it
// once per client, not per request.
func GuardCleartext(c *http.Client) *http.Client {
	if c == nil {
		c = &http.Client{}
	}
	out := *c
	base := c.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	t, ok := base.(*http.Transport)
	if !ok {
		out.Transport = cleartextRefuser{base}
		return &out
	}
	t = t.Clone()
	inner := t.Proxy
	t.Proxy = func(req *http.Request) (*url.URL, error) {
		if inner == nil {
			return nil, nil
		}
		u, err := inner(req)
		if u != nil && cleartextPinned(req.Context()) {
			return nil, ErrCleartextViaProxy
		}
		return u, err
	}
	out.Transport = t
	return &out
}

// cleartextRefuser is GuardCleartext's wrapper around a transport it cannot
// inspect.
type cleartextRefuser struct{ inner http.RoundTripper }

func (r cleartextRefuser) RoundTrip(req *http.Request) (*http.Response, error) {
	if cleartextPinned(req.Context()) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, ErrCleartextTransport
	}
	return r.inner.RoundTrip(req)
}

// Pinned reports whether Pin was called on ctx.
func Pinned(ctx context.Context) bool {
	st, ok := ctx.Value(pinKey{}).(*pinState)
	return ok && st.pinned.Load()
}

// refuseCleartextToPublic is the GotConn hook of a WithCleartextPinnable
// context. It runs
// after the transport has the connection a request will be written to (a new
// dial or a pooled one) and before any byte of the request is written, and it
// judges the address that connection is actually connected to: no second
// resolution, so no gap between a check and the dial. A connection carrying a
// cleartext-pinned request that is not TLS and whose peer is not private is
// closed; the transport's write then fails, and a fresh connection is never
// retried (net/http retries only a reused one, and the retry meets this hook
// again). A peer address that is not an IP (a Unix socket, an unknown
// net.Conn) is refused too: fail closed.
//
// The sender's client is wrapped by GuardCleartext, so the transport is
// net/http's (which calls GotConn) and the peer is never a proxy.
func refuseCleartextToPublic(st *pinState, conn net.Conn) {
	if conn == nil || !st.cleartext.Load() {
		return
	}
	if _, isTLS := conn.(*tls.Conn); isTLS {
		return
	}
	var ip net.IP
	if tcp, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		ip = tcp.IP
	} else if host, _, err := net.SplitHostPort(conn.RemoteAddr().String()); err == nil {
		if a, ok := ipLiteral(host); ok {
			ip = net.IP(a.AsSlice())
		}
	}
	if ip != nil && IsPrivateIP(ip) {
		return
	}
	slog.Warn("netguard: refused to send a restricted credential over http to a public address",
		"remote_addr", conn.RemoteAddr().String())
	_ = conn.Close()
}

// ErrPinnedRedirect is the error a pinned request's redirect stops with.
var ErrPinnedRedirect = errors.New("not following a redirect: the request carries a credential restricted to the URL it was sent to")

// RedirectPolicy is an http.Client CheckRedirect that stops after max hops
// and refuses any hop of a pinned request.
func RedirectPolicy(max int) func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if Pinned(req.Context()) {
			return ErrPinnedRedirect
		}
		if len(via) >= max {
			return errors.New("too many redirects")
		}
		return nil
	}
}

// HonorPins returns a shallow copy of c whose redirect policy refuses every
// hop of a pinned request and otherwise does what c's own policy did (Go's
// default of ten hops when c had none). For a client the caller did not build
// with RedirectPolicy: one injected by a test or an embedder.
func HonorPins(c *http.Client) *http.Client {
	if c == nil {
		c = &http.Client{}
	}
	out := *c
	inner := c.CheckRedirect
	out.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if Pinned(req.Context()) {
			return ErrPinnedRedirect
		}
		if inner != nil {
			return inner(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &out
}
