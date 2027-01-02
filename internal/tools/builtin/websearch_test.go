package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/search"
)

// braveWS builds a WebSearch whose only provider is Brave, pointed at a test
// server — the single-provider shape that exercises the render/clamp/filter
// behaviour the pre-RFC-BB tests covered. hostKey is the operator Brave key
// (resolved via ResolveKeyOrOperator, so a ctx CredentialDef can override it).
func braveWS(t *testing.T, endpoint, hostKey string) *WebSearch {
	t.Helper()
	reg, err := search.BuildRegistry([]search.ProviderSpec{
		{ID: "brave", Options: []search.Option{search.WithEndpoint(endpoint)}},
	})
	if err != nil {
		t.Fatalf("BuildRegistry: %v", err)
	}
	return &WebSearch{
		Registry: reg,
		Resolver: search.NewResolver([]string{"brave"}),
		HostKeys: map[string]string{"brave": hostKey},
	}
}

// braveAnswers serves body as every answer of a fake Brave and returns the
// server's address.
func braveAnswers(t *testing.T, status int, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestWebSearch_RefusalsNameTheirCause(t *testing.T) {
	for _, tc := range []struct {
		name, query, mentions string
		tool                  *WebSearch
	}{
		{"no provider configured", "x", "not configured", &WebSearch{}},
		// Checked before the providers, so an unconfigured tool says it too.
		{"blank query", "   ", "query", &WebSearch{}},
		{"provider with no operator key and no tenant credential", "x", "no keyable",
			braveWS(t, braveAnswers(t, 200, `{"web":{"results":[]}}`), "")},
		// Surfaced after the fallback circuit has used up the cascade.
		{"every provider failed", "x", "429", braveWS(t, braveAnswers(t, 429, `{"error":"slow down"}`), "k")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(map[string]string{"query": tc.query})
			wantRefused(t, execDef(t, tc.tool, context.Background(), string(body)), tc.name, tc.mentions)
		})
	}
}

// Plumb a fake Brave server. Verifies: token header is sent (resolved from the
// operator key), count comes from max_results, response is rendered in the
// documented "[N] Title — URL\n   snippet" shape.
func TestWebSearchSuccessfulQuery(t *testing.T) {
	var seenToken, seenQuery, seenCount string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenToken = r.Header.Get("X-Subscription-Token")
		seenQuery = r.URL.Query().Get("q")
		seenCount = r.URL.Query().Get("count")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"web":{"results":[
			{"title":"<strong>Foo</strong>","url":"https://foo.example/","description":"about foo"},
			{"title":"Bar","url":"https://bar.example/","description":"about bar"}
		]}}`)
	}))
	defer srv.Close()

	s := braveWS(t, srv.URL, "secret123")
	body, _ := json.Marshal(map[string]any{"query": "what is foo", "max_results": 2})
	res, err := s.Execute(context.Background(), body)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("unexpected error: %q", res.Text)
	}
	if seenToken != "secret123" {
		t.Errorf("token header = %q, want secret123", seenToken)
	}
	if seenQuery != "what is foo" {
		t.Errorf("q = %q", seenQuery)
	}
	if seenCount != "2" {
		t.Errorf("count = %q, want 2", seenCount)
	}
	want := "[1] Foo — https://foo.example/\n   about foo\n[2] Bar — https://bar.example/\n   about bar"
	if res.Text != want {
		t.Errorf("rendered output mismatch:\n got: %q\nwant: %q", res.Text, want)
	}
}

// Hard ceiling: caller asks for 999 results, we cap at 25. Brave's news index
// takes up to 50, so it sees the tool's own ceiling; its web index takes at most
// 20 (RFC HK), so the driver sends 20 there rather than a count Brave refuses.
func TestWebSearchHardMaxResultsCeiling(t *testing.T) {
	var seenCount string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCount = r.URL.Query().Get("count")
		fmt.Fprint(w, `{"web":{"results":[]},"results":[]}`)
	}))
	defer srv.Close()

	s := braveWS(t, srv.URL, "k")
	body, _ := json.Marshal(map[string]any{"query": "x", "max_results": 999, "vertical": "news"})
	_, _ = s.Execute(context.Background(), body)
	if seenCount != "25" {
		t.Errorf("news count = %q, want 25 (hard ceiling)", seenCount)
	}
	body, _ = json.Marshal(map[string]any{"query": "x", "max_results": 999})
	_, _ = s.Execute(context.Background(), body)
	if seenCount != "20" {
		t.Errorf("web count = %q, want 20 (Brave's web maximum)", seenCount)
	}
}

// Defence in depth: even if the provider returns more results than asked, the
// rendering loop must still cap at max.
func TestWebSearchClampsProviderOverflow(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`{"web":{"results":[`)
	for i := 0; i < 30; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, `{"title":"R%d","url":"https://r%d/","description":"d"}`, i, i)
	}
	sb.WriteString(`]}}`)
	resp := sb.String()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, resp)
	}))
	defer srv.Close()

	s := braveWS(t, srv.URL, "k")
	body, _ := json.Marshal(map[string]any{"query": "x", "max_results": 9999})
	res, err := s.Execute(context.Background(), body)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("unexpected error: %q", res.Text)
	}
	count := strings.Count(res.Text, "\n[")
	if !strings.HasPrefix(res.Text, "[") {
		t.Fatalf("output should start with [1] marker; got %q", res.Text[:min(len(res.Text), 80)])
	}
	count++
	if count != 25 {
		t.Errorf("rendered %d result blocks, want 25 (hard cap on provider-side overflow)", count)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func TestWebSearchTruncatesLongSnippet(t *testing.T) {
	long := strings.Repeat("x", 400)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"web":{"results":[{"title":"T","url":"https://t/","description":%q}]}}`, long)
	}))
	defer srv.Close()

	s := braveWS(t, srv.URL, "k")
	body, _ := json.Marshal(map[string]string{"query": "x"})
	res, err := s.Execute(context.Background(), body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, strings.Repeat("x", 256)+"…") {
		t.Errorf("snippet not truncated to 256 chars + ellipsis: %q", res.Text)
	}
}

// The run's host allowlist filters the results, and what is left is numbered
// from 1 without gaps.
func TestWebSearch_AllowedHostsFilterTheResults(t *testing.T) {
	url := braveAnswers(t, 200, `{"web":{"results":[
		{"title":"A","url":"https://allowed.example/a","description":"da"},
		{"title":"B","url":"https://blocked.example/b","description":"db"},
		{"title":"C","url":"https://api.allowed.example/c","description":"dc"}
	]}}`)
	const (
		a = " A — https://allowed.example/a\n   da"
		b = " B — https://blocked.example/b\n   db"
		c = " C — https://api.allowed.example/c\n   dc"
	)
	for _, tc := range []struct {
		name, mode, url, want string
		hosts                 []string
	}{
		{name: "dropped when no mode is set", hosts: []string{"allowed.example"}, url: url, want: "[1]" + a + "\n[2]" + c},
		{name: "kept for a caller that filters downstream", hosts: []string{"allowed.example"}, mode: WebSearchFilterKeep,
			url: url, want: "[1]" + a + "\n[2]" + b + "\n[3]" + c},
		{name: "every result dropped", hosts: []string{"only.example"}, url: url, want: "no results"},
		{name: "the provider found nothing", url: braveAnswers(t, 200, `{"web":{"results":[]}}`), want: "no results"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := braveWS(t, tc.url, "k")
			s.AllowedHosts, s.FilterMode = tc.hosts, tc.mode
			if res := execDef(t, s, context.Background(), `{"query":"x"}`); res.IsError || res.Text != tc.want {
				t.Errorf("answer = %q (refused %v), want %q", res.Text, res.IsError, tc.want)
			}
		})
	}
}
