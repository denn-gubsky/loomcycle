// Package search is loomcycle's first-class, config-declared catalog of
// web-search providers behind one interface — the search analog of
// internal/providers (RFC BB). Each driver normalizes its provider's JSON to a
// common []Result shape so the WebSearch tool can fall over from one provider to
// the next transparently, with a per-agent priority list and a routing view.
//
// Design boundary: drivers are PURE HTTP clients. They take an already-resolved
// apiKey and never touch credential/ctx machinery — key resolution, the RFC AR
// tenant-override, and the RFC AX operator-key restriction are the WebSearch
// tool's job. That keeps this package free of internal/providers + internal/tools
// imports and makes each driver testable with a plain key + a fake HTTP client.
package search

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// maxResponseBytes caps a provider response the same way the legacy WebSearch
// did (1 MiB) — a runaway body can never blow the process or the context window.
const maxResponseBytes = 1 << 20

// Result is one normalized hit — the lowest-common-denominator "web discovery"
// shape (title/url/snippet) every provider maps onto, so the fallback circuit
// can swap providers without the agent seeing a different shape (RFC BB). A
// provider's richer output rides Results.Raw, out of the fallback circuit.
//
// RFC HK adds what a provider says about the hit beyond those three: when it
// was published, which site published it, and the provider's own ranking
// signals. Each is optional; a driver fills what its provider returns.
type Result struct {
	Title   string
	URL     string
	Snippet string

	PublishedAt   *time.Time // parsed publication time, UTC; nil when absent or unparseable
	Age           string     // the provider's own age text, unparsed ("2 hours ago")
	SourceName    string     // the publishing site's name, when the provider gives one
	SourceHost    string     // the publishing site's host
	Language      string     // content language, when the provider reports it
	ExtraSnippets []string   // further excerpts (Brave extra_snippets, Exa highlights)
	Engines       []string   // the meta-search engines that found it (SearXNG)
	Score         *float64   // the provider's relevance score
	Author        string
	Thumbnail     string // image URL; JSON output only, never rendered as text
}

// Results is a provider's normalized response.
type Results struct {
	Provider string
	Results  []Result
	Raw      json.RawMessage // the provider's original body, for future power-ops

	// MoreAvailable is the provider's own "there is a next page" flag; nil when
	// the provider does not say.
	MoreAvailable *bool
	// Partial is true when the provider answered with only some of its sources
	// (SearXNG engines that did not respond, e.g. suspended after a captcha);
	// UnresponsiveEngines names them.
	Partial             bool
	UnresponsiveEngines []string
	// Usage is what the provider says the call cost, when it says (Exa
	// costDollars.total, Tavily usage.credits); nil otherwise.
	Usage *Usage
}

// Usage is a provider's own report of what one call cost.
type Usage struct {
	CostDollars *float64 // Exa
	Credits     *float64 // Tavily
}

// Provider is one search backend (brave/serper/exa/tavily/searxng). Mirrors the
// shape of providers.Provider but search-flavored.
type Provider interface {
	ID() string
	// Search runs the query with the already-resolved apiKey ("" for keyless
	// providers like SearXNG). Key resolution + the operator-key restriction
	// are the caller's job — the driver is a pure HTTP client.
	Search(ctx context.Context, q Query, apiKey string) (Results, error)
	// Honours reports how the driver treats each option q.Requested() lists:
	// Native, Approximated or Unsupported (RFC HK). A pure function of the
	// query, so the circuit decides a strict-mode skip, or which options to
	// report ignored, without spending a query. An option missing from the
	// map is Unsupported.
	Honours(q Query) map[QueryOption]Support
	// KeyEnvName is the well-known env-var name the provider's key resolves
	// from (e.g. "SERPER_API_KEY"); "" for a keyless provider. Used by the
	// WebSearch tool + routing view to test tenant/operator keyability without
	// spending a paid query.
	KeyEnvName() string
	// Probe is a cheap reachability check. Most paid search APIs have no free
	// probe, so their Probe is a no-op returning nil (availability is tracked
	// by last-outcome instead); SearXNG implements a real /healthz probe.
	Probe(ctx context.Context) error
}

// base carries the test-injectable endpoint + client shared by every driver.
type base struct {
	endpoint string       // "" → the driver's default
	client   *http.Client // nil → http.DefaultClient (relies on the ctx deadline)
	// userAgent is sent on every request; "" leaves Go's default.
	userAgent string
}

// Option customizes a driver at construction — the seam tests use to point a
// driver at a fake server + client.
type Option func(*base)

// WithEndpoint overrides a driver's default upstream URL (tests).
func WithEndpoint(url string) Option { return func(b *base) { b.endpoint = url } }

// WithHTTPClient injects an *http.Client (tests control dialing).
func WithHTTPClient(c *http.Client) Option { return func(b *base) { b.client = c } }

// WithUserAgent sets the User-Agent every request of the driver carries (some
// self-hosted engines refuse Go's default one).
func WithUserAgent(ua string) Option { return func(b *base) { b.userAgent = ua } }

func (b base) httpClient() *http.Client {
	if b.client != nil {
		return b.client
	}
	return http.DefaultClient
}

// doJSON issues one request and returns the (byte-capped) body + status code.
// The caller sets the ctx deadline; drivers don't own timeout policy.
func (b base) doJSON(ctx context.Context, method, url string, headers map[string]string, body io.Reader) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, 0, err
	}
	if b.userAgent != "" {
		req.Header.Set("User-Agent", b.userAgent)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := b.httpClient()
	if len(headers) > 0 {
		// Go strips only Authorization and Cookie on a cross-host redirect,
		// not the vendor key headers (X-Subscription-Token, X-API-KEY). The
		// endpoints are fixed vendor URLs that never redirect, so a 3xx is
		// returned as-is (and reported as a non-200) rather than followed.
		c := *client
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &c
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return data, resp.StatusCode, nil
}

// firstNonEmpty returns a if non-empty, else b — used for endpoint defaulting.
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// parseTime reads a provider's publication timestamp. Providers disagree on
// the form (RFC 3339, a zoneless ISO date-time, a bare date, a space for the
// T); a zoneless value is taken as UTC. nil when empty or unparseable — a
// result with no date is kept and shown as undated, never guessed (RFC HK D3).
func parseTime(s string) *time.Time {
	if s == "" {
		return nil
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02",
		time.RFC1123Z, // Tavily news: "Mon, 25 Nov 2026 14:20:00 +0000"
		time.RFC1123,  // and "Mon, 25 Nov 2026 14:20:00 GMT"
	} {
		if t, err := time.Parse(layout, s); err == nil {
			t = t.UTC()
			return &t
		}
	}
	return nil
}

// ageUnits are the units of a relative age ("3 hours ago"). Month and year are
// the calendar-agnostic 30 and 365 days: an age that coarse is an estimate on
// the provider's side too.
var ageUnits = map[string]time.Duration{
	"second": time.Second, "sec": time.Second,
	"minute": time.Minute, "min": time.Minute,
	"hour": time.Hour, "hr": time.Hour,
	"day": 24 * time.Hour, "week": 7 * 24 * time.Hour,
	"month": 30 * 24 * time.Hour, "year": 365 * 24 * time.Hour,
}

// parseAge reads a date a provider gives as display text: a relative age
// ("2 hours ago", "an hour ago", "yesterday"), a Google-style date
// ("Nov 28, 2026", "28 Nov 2026"), or any form parseTime takes. Relative ages
// resolve against now. nil when it is none of those.
func parseAge(s string, now time.Time) *time.Time {
	s = strings.TrimSpace(s)
	if t := parseTime(s); t != nil {
		return t
	}
	for _, layout := range []string{"Jan 2, 2006", "2 Jan 2006", "January 2, 2006", "2 January 2006"} {
		if t, err := time.Parse(layout, s); err == nil {
			return &t
		}
	}
	l := strings.ToLower(s)
	if l == "yesterday" {
		t := now.Add(-24 * time.Hour).UTC()
		return &t
	}
	f := strings.Fields(l)
	if len(f) != 3 || f[2] != "ago" {
		return nil
	}
	n := 0
	switch f[0] {
	case "a", "an":
		n = 1
	default:
		for _, c := range f[0] {
			if c < '0' || c > '9' || n > 100000 {
				return nil
			}
			n = n*10 + int(c-'0')
		}
	}
	unit, ok := ageUnits[strings.TrimSuffix(f[1], "s")]
	if !ok || n == 0 {
		return nil
	}
	t := now.Add(-time.Duration(n) * unit).UTC()
	return &t
}

// hostOf is the lower-cased host of a result URL, "" when it does not parse.
func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// truncate bounds an upstream error body so a driver's error stays log-friendly.
func truncate(b []byte) string {
	const n = 200
	if len(b) > n {
		return string(b[:n]) + "…"
	}
	return string(b)
}
