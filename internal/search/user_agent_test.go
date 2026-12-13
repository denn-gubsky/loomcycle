package search

import (
	"context"
	"testing"
)

// Some self-hosted engines refuse Go's default User-Agent: a driver built with
// WithUserAgent sends it on the search and on the probe.
func TestDriver_WithUserAgentSendsItOnEveryRequest(t *testing.T) {
	var c captured
	srv := serve(t, 200, `{"results":[]}`, &c)
	p := NewSearXNG(srv.URL, WithUserAgent("loomcycle/v9.9.9"))
	if _, err := p.Search(context.Background(), Query{Text: "hi", MaxResults: 1}, ""); err != nil {
		t.Fatalf("Search: %v", err)
	}
	if got := c.header.Get("User-Agent"); got != "loomcycle/v9.9.9" {
		t.Errorf("search User-Agent = %q, want loomcycle/v9.9.9", got)
	}
	c = captured{}
	if err := p.Probe(context.Background()); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if got := c.header.Get("User-Agent"); got != "loomcycle/v9.9.9" {
		t.Errorf("probe User-Agent = %q, want loomcycle/v9.9.9", got)
	}
}
