package jwtverify

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

// gatedJWKS serves keys once release is closed. arrived gets one value per
// request.
func gatedJWKS(t *testing.T, keys http.HandlerFunc) (url string, hits *atomic.Int64, arrived <-chan struct{}, release func()) {
	t.Helper()
	hits = &atomic.Int64{}
	in, open := make(chan struct{}, 16), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		in <- struct{}{}
		select {
		case <-open:
			keys(w, r)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	var done atomic.Bool
	release = func() {
		if done.CompareAndSwap(false, true) {
			close(open)
		}
	}
	t.Cleanup(release) // before srv.Close, which waits for the handlers
	return srv.URL, hits, in, release
}

// A caller who goes away while the key set is being fetched stops waiting at
// once and ends nothing for the others: the fetch goes on, and the next caller
// gets its key from that same fetch. Before, the fetch died with the first
// caller and the retry interval then refused everyone for a minute.
func TestRemoteJWKS_ACallerWhoLeavesDoesNotEndTheFetch(t *testing.T) {
	k := rsaKey(t)
	good := newJWKSServer(t, pub("k1", k))
	url, hits, arrived, release := gatedJWKS(t, good.srv.Config.Handler.ServeHTTP)
	c := &clock{t: time.Now()}
	src := &RemoteJWKS{URL: url, Now: c.now}

	ctx, leave := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := src.Key(ctx, "k1", jose.RS256)
		first <- err
	}()
	<-arrived
	leave()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrKeySetUnavailable) {
			t.Errorf("the caller who left got %v, want ErrKeySetUnavailable wrapping context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the caller who left still waits for the fetch")
	}

	second := make(chan error, 1)
	go func() {
		_, err := src.Key(context.Background(), "k1", jose.RS256)
		second <- err
	}()
	release()
	if err := <-second; err != nil {
		t.Fatalf("the second caller: %v", err)
	}
	if n := hits.Load(); n != 1 || src.Fetches() != 1 {
		t.Errorf("the key set was fetched %d times (Fetches %d), want once", n, src.Fetches())
	}
}

// A provider that does not answer ends the fetch at its own limit, and a
// failed fetch tells every waiter so.
func TestSharedFetch_EndsAtItsOwnLimitAndReportsTheError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := StartFetch(ctx, "test.fetch", 20*time.Millisecond, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if err := f.Wait(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Wait = %v, want the fetch's own deadline, not its starter's cancellation", err)
	}
	if f.Running() {
		t.Error("an ended fetch still counts as running")
	}
	f = StartFetch(context.Background(), "test.panics", time.Minute, func(context.Context) error { panic("boom") })
	if err := f.Wait(context.Background()); err == nil {
		t.Error("a fetch that panicked reported success")
	}
	if (*SharedFetch)(nil).Running() {
		t.Error("no fetch counts as running")
	}
}
