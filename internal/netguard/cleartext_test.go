package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"testing"
)

// publicPeerConn is a real connection to a local test server that reports a
// public peer address: what a listed name whose DNS answered a public address
// looks like to the transport.
type publicPeerConn struct{ net.Conn }

func (publicPeerConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("93.184.216.34"), Port: 80}
}

// clientDialingAs returns a client whose every dial reaches the test server
// at addr, the connection wrapped by wrap.
func clientDialingAs(addr string, wrap func(net.Conn) net.Conn) *http.Client {
	var d net.Dialer
	return GuardCleartext(&http.Client{
		CheckRedirect: RedirectPolicy(5),
		Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			c, err := d.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return wrap(c), nil
		}},
	})
}

func get(t *testing.T, c *http.Client, ctx context.Context, url string) error {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}

// RFC IG Q3: a request pinned as cleartext is never written to a connection
// whose peer is public, judged on the connection the transport actually
// uses: a new dial and a pooled one alike.
func TestPinCleartext_NoRequestReachesAPublicPeer(t *testing.T) {
	srv, hits := counter(t)
	addr := srv.Listener.Addr().String()

	t.Run("a listed name that resolved to a public address", func(t *testing.T) {
		before := hits.Load()
		c := clientDialingAs(addr, func(c net.Conn) net.Conn { return publicPeerConn{c} })
		ctx := WithCleartextPinnable(context.Background())
		if !PinCleartext(ctx) {
			t.Fatal("PinCleartext on a pinnable context reported false")
		}
		if err := get(t, c, ctx, "http://forge-mcp/mcp"); err == nil {
			t.Fatal("the request to a public peer succeeded")
		}
		if n := hits.Load() - before; n != 0 {
			t.Fatalf("the server received %d request(s), want none", n)
		}
	})

	t.Run("a pooled connection to a public peer", func(t *testing.T) {
		before := hits.Load()
		c := clientDialingAs(addr, func(c net.Conn) net.Conn { return publicPeerConn{c} })
		if err := get(t, c, context.Background(), "http://forge-mcp/warm"); err != nil {
			t.Fatalf("the unpinned request that warms the pool: %v", err)
		}
		ctx := WithCleartextPinnable(context.Background())
		PinCleartext(ctx)
		if err := get(t, c, ctx, "http://forge-mcp/mcp"); err == nil {
			t.Fatal("the cleartext request on a pooled public connection succeeded")
		}
		if n := hits.Load() - before; n != 1 {
			t.Fatalf("the server received %d request(s), want only the warm-up", n)
		}
	})

	t.Run("a private peer is reached", func(t *testing.T) {
		before := hits.Load()
		c := clientDialingAs(addr, func(c net.Conn) net.Conn { return c })
		ctx := WithCleartextPinnable(context.Background())
		PinCleartext(ctx)
		if err := get(t, c, ctx, "http://forge-mcp/mcp"); err != nil {
			t.Fatalf("the request to a loopback peer: %v", err)
		}
		if n := hits.Load() - before; n != 1 {
			t.Fatalf("the server received %d request(s), want 1", n)
		}
	})

	t.Run("Pin alone leaves the connection alone", func(t *testing.T) {
		c := clientDialingAs(addr, func(c net.Conn) net.Conn { return publicPeerConn{c} })
		ctx := WithPinnable(context.Background())
		Pin(ctx)
		if err := get(t, c, ctx, "http://forge-mcp/mcp"); err != nil {
			t.Fatalf("a request pinned without cleartext was refused: %v", err)
		}
	})
}

// A request pinned as cleartext follows no redirect, like any pinned one.
func TestPinCleartext_FollowsNoRedirect(t *testing.T) {
	target, hits := counter(t)
	from, _ := redirector(t, target.URL)
	ctx := WithCleartextPinnable(context.Background())
	PinCleartext(ctx)
	err := get(t, GuardCleartext(&http.Client{CheckRedirect: RedirectPolicy(5)}), ctx, from.URL)
	if !errors.Is(err, ErrPinnedRedirect) {
		t.Fatalf("err = %v, want ErrPinnedRedirect", err)
	}
	if hits.Load() != 0 {
		t.Fatal("the redirect target was reached")
	}
}

// A sender that only made its context pinnable has not promised to send with
// it (the tenant telemetry exporter resolves with one context and exports
// with another), so nothing can be pinned as cleartext on it.
func TestPinCleartext_RefusedOnAPlainPinnableContext(t *testing.T) {
	ctx := WithPinnable(context.Background())
	if PinCleartext(ctx) {
		t.Fatal("PinCleartext succeeded on a WithPinnable context")
	}
	if Pinned(ctx) {
		t.Fatal("a refused PinCleartext still pinned the context")
	}
	if PinCleartext(context.Background()) {
		t.Fatal("PinCleartext succeeded on a context that is not pinnable")
	}
}

// With a proxy the connection's peer is the proxy, so the peer check would
// judge the wrong address: a cleartext-pinned request is never proxied. Other
// requests still are.
func TestGuardCleartext_NeverSendsACleartextRequestThroughAProxy(t *testing.T) {
	proxy, hits := counter(t)
	pu, _ := url.Parse(proxy.URL)
	c := GuardCleartext(&http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}})

	ctx := WithCleartextPinnable(context.Background())
	PinCleartext(ctx)
	if err := get(t, c, ctx, "http://forge-mcp/mcp"); !errors.Is(err, ErrCleartextViaProxy) {
		t.Fatalf("err = %v, want ErrCleartextViaProxy", err)
	}
	if hits.Load() != 0 {
		t.Fatal("the cleartext request reached the proxy")
	}
	if err := get(t, c, context.Background(), "http://forge-mcp/mcp"); err != nil || hits.Load() != 1 {
		t.Fatalf("an unpinned request through the proxy: err=%v hits=%d", err, hits.Load())
	}
}

type countingRT struct{ n int }

func (r *countingRT) RoundTrip(*http.Request) (*http.Response, error) {
	r.n++
	return nil, errors.New("not sent")
}

// A transport GuardCleartext cannot inspect (it may proxy, it may never call
// the connection hook) gets no cleartext-pinned request at all.
func TestGuardCleartext_RefusesACleartextRequestOnAForeignTransport(t *testing.T) {
	rt := &countingRT{}
	c := GuardCleartext(&http.Client{Transport: rt})
	ctx := WithCleartextPinnable(context.Background())
	PinCleartext(ctx)
	if err := get(t, c, ctx, "http://forge-mcp/mcp"); !errors.Is(err, ErrCleartextTransport) {
		t.Fatalf("err = %v, want ErrCleartextTransport", err)
	}
	if rt.n != 0 {
		t.Fatal("the foreign transport was handed the request")
	}
}
