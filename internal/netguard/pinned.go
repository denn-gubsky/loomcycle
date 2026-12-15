package netguard

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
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
}

// WithPinnable returns a context on which Pin can record that the request it
// carries must not be redirected. Credentials resolved with this context and
// the request sent with it see the same record.
//
// The context also carries an httptrace hook that enforces PinCleartext on
// the connection each request is actually sent on (see refuseCleartextToPublic).
// Every sender of a restricted credential already sends with this context, so
// the check holds whichever client, dialer or connection pool the sender uses.
func WithPinnable(ctx context.Context) context.Context {
	if _, ok := ctx.Value(pinKey{}).(*pinState); ok {
		return ctx
	}
	st := new(pinState)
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
// written, so the secret never crosses a public network in the clear. Same
// false as Pin for a ctx not made by WithPinnable.
func PinCleartext(ctx context.Context) bool {
	st, ok := ctx.Value(pinKey{}).(*pinState)
	if ok {
		st.pinned.Store(true)
		st.cleartext.Store(true)
	}
	return ok
}

// Pinned reports whether Pin was called on ctx.
func Pinned(ctx context.Context) bool {
	st, ok := ctx.Value(pinKey{}).(*pinState)
	return ok && st.pinned.Load()
}

// refuseCleartextToPublic is the GotConn hook of a pinnable context. It runs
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
// Assumed: the sender's transport is net/http's, which calls GotConn. A
// transport that does not (a test double) skips the check; every production
// sender of a restricted credential uses net/http.Transport.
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
