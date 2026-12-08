package lifecycle

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/workspace/egress"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
)

// RFC HR P3: a route feed's request goes through the workspace's own egress
// gate, and every way it can fail comes back as one safe line.

func feedLine(t *testing.T, err error) string {
	t.Helper()
	var fe *FeedError
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v (%T), want a *FeedError", err, err)
	}
	return fe.Line
}

func TestFeedFetch_GetsJSONThroughTheWorkspacesOwnRoutesOnly(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	var hits atomic.Int32
	var method, accept, query atomic.Value
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		method.Store(r.Method)
		accept.Store(r.Header.Get("Accept"))
		query.Store(r.URL.RawQuery)
		switch r.URL.Path {
		case "/wx/v1/forecast":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = io.WriteString(w, `{"current":{"temperature_2m":4.2}}`)
		case "/wx/geo":
			w.Header().Set("Content-Type", "application/geo+json")
			_, _ = io.WriteString(w, `{"type":"Point"}`)
		case "/wx/html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, `<p>no</p>`)
		case "/wx/big":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `"`+strings.Repeat("a", MaxFeedAnswerBytes)+`"`)
		default:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(up.Close)
	f.m.SetEgress(testProxy(t, f.m, nil, egress.Limits{}), OperatorRoutes(map[string]config.EgressRoute{
		"weather": {URL: up.URL + "/wx/"},
		"secret":  {URL: up.URL + "/secret/"},
	}))
	o := f.run(t, "alice")
	row, err := f.m.Open(context.Background(), o, OpenRequest{Name: "board", Toolchains: []string{"python"}, Egress: []string{"weather"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	b, err := f.m.FeedFetch(ctx, row.TenantID, row.ID, "weather", "v1/forecast?latitude=50.45")
	if err != nil || string(b) != `{"current":{"temperature_2m":4.2}}` {
		t.Fatalf("answer = %s, %v", b, err)
	}
	if method.Load() != http.MethodGet || accept.Load() != "application/json" || query.Load() != "latitude=50.45" {
		t.Fatalf("sent %v, accept %v, query %v", method.Load(), accept.Load(), query.Load())
	}
	if _, err := f.m.FeedFetch(ctx, row.TenantID, row.ID, "weather", "geo"); err != nil {
		t.Fatalf("a +json answer: %v", err)
	}

	before := hits.Load()
	if line := feedLine(t, mustFail(f.m.FeedFetch(ctx, row.TenantID, row.ID, "secret", "x"))); !strings.Contains(line, `route "secret" is not one this workspace holds`) {
		t.Fatalf("a route the workspace does not hold: %q", line)
	}
	if hits.Load() != before {
		t.Fatal("a route the workspace does not hold reached the network")
	}
	for path, want := range map[string]string{
		"down": "upstream answered 503",
		"html": "the answer is not JSON (text/html)",
		"big":  "the answer is over 1048576 bytes",
	} {
		if line := feedLine(t, mustFail(f.m.FeedFetch(ctx, row.TenantID, row.ID, "weather", path))); line != want {
			t.Errorf("%s: line = %q, want %q", path, line, want)
		}
	}
	if line := feedLine(t, mustFail(f.m.FeedFetch(ctx, row.TenantID, "nope", "weather", "v1/forecast"))); line != "the surface's workspace cannot be read" {
		t.Fatalf("an unknown workspace: %q", line)
	}
}

// An upstream that cannot be reached is reported by its class only: the
// transport's error names the URL with its query, which a feed's status
// must not carry.
func TestFeedFetch_ATransportFailureKeepsOnlyItsClass(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	up := httptest.NewTLSServer(http.NotFoundHandler())
	gone := up.URL
	up.Close()
	f.m.SetEgress(testProxy(t, f.m, nil, egress.Limits{}), OperatorRoutes(map[string]config.EgressRoute{
		"weather": {URL: gone + "/wx/"},
	}))
	o := f.run(t, "alice")
	row, err := f.m.Open(context.Background(), o, OpenRequest{Name: "board", Toolchains: []string{"python"}, Egress: []string{"weather"}})
	if err != nil {
		t.Fatal(err)
	}
	line := feedLine(t, mustFail(f.m.FeedFetch(context.Background(), row.TenantID, row.ID, "weather", "v1?key=private-value")))
	if line != "the upstream could not be reached" {
		t.Fatalf("line = %q", line)
	}
}

func mustFail(_ []byte, err error) error { return err }
