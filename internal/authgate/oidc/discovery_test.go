package oidc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

// Anyone may start a login, and leave at once. That must not end the discovery
// fetch for the people waiting for it, nor hold sign-in off for the retry
// interval: the next caller gets the document from the same single fetch.
func TestDiscovery_ACallerWhoLeavesDoesNotEndTheFetch(t *testing.T) {
	p := newProvider(t)
	target, err := url.Parse(p.Server.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	var hits atomic.Int64
	arrived, open := make(chan struct{}, 16), make(chan struct{})
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		arrived <- struct{}{}
		select {
		case <-open:
			proxy.ServeHTTP(w, r)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(front.Close)

	cfg := generic(p)
	cfg.DiscoveryURL = front.URL + "/.well-known/openid-configuration"
	g := New("idp", cfg, nil)

	ctx, leave := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := g.discover(ctx)
		first <- err
	}()
	<-arrived
	leave()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the caller who left got %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		close(open)
		t.Fatal("the caller who left still waits for the fetch")
	}

	type result struct {
		m   *metadata
		err error
	}
	second := make(chan result, 1)
	go func() {
		m, err := g.discover(context.Background())
		second <- result{m, err}
	}()
	close(open)
	got := <-second
	if got.err != nil {
		t.Fatalf("the second caller: %v", got.err)
	}
	if got.m.Issuer != p.Issuer {
		t.Errorf("issuer = %q, want %q", got.m.Issuer, p.Issuer)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("the discovery document was fetched %d times, want once", n)
	}
}
