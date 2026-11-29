package search

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const serperDefaultEndpoint = "https://google.serper.dev/search"

// serperMaxQueryChars bounds the domain push-down into q. Google's own query
// limit is about 2048 characters.
const serperMaxQueryChars = 2048

// serperDriver is the Serper.dev driver — cheap Google SERP JSON. POST with the
// key in the X-API-KEY header + a JSON body {q, num}; organic results under
// organic[] with the URL in the "link" field. The news vertical is POST /news,
// with results under news[].
//
// ASSUMPTION (RFC HK P2): the option names (gl, hl, page, tbs) and the news
// endpoint come from Serper's public examples; its docs were unreachable when
// this was written. They mirror Google's own URL parameters.
type serperDriver struct{ base }

// NewSerper constructs the Serper driver.
func NewSerper(opts ...Option) Provider {
	d := &serperDriver{}
	for _, o := range opts {
		o(&d.base)
	}
	return d
}

func (d *serperDriver) ID() string                  { return "serper" }
func (d *serperDriver) KeyEnvName() string          { return "SERPER_API_KEY" }
func (d *serperDriver) Probe(context.Context) error { return nil }

func (d *serperDriver) webURL() string { return firstNonEmpty(d.endpoint, serperDefaultEndpoint) }

// newsURL is the web URL with /search swapped for /news, so a test endpoint
// gets news at <url>/news and the default gets google.serper.dev/news.
func (d *serperDriver) newsURL() string {
	return strings.TrimSuffix(strings.TrimSuffix(d.webURL(), "/"), "/search") + "/news"
}

// Honours: Serper passes Google's own parameters, so the news index, country
// (gl), language (hl), recency (tbs=qdr:) and page are native. A custom window
// is day-granular (tbs=cdr:), so it is approximated and the circuit's date
// filter finishes it. Serper has no safesearch and no separate UI language.
func (d *serperDriver) Honours(q Query) map[QueryOption]Support {
	m := map[QueryOption]Support{
		OptVertical: Native, OptCountry: Native, OptLanguage: Native,
		OptFreshness: Native, OptPublishedRange: Approximated,
		OptPage: Native, OptExact: Native,
	}
	_, inc, exc := q.textWithOperators(serperMaxQueryChars)
	m[OptIncludeDomains] = domainSupport(inc)
	m[OptExcludeDomains] = domainSupport(exc)
	return m
}

func (d *serperDriver) Search(ctx context.Context, q Query, apiKey string) (Results, error) {
	text, _, _ := q.textWithOperators(serperMaxQueryChars)
	req := map[string]any{"q": text, "num": q.MaxResults}
	if q.Country != "" && q.Country != "ALL" {
		req["gl"] = strings.ToLower(q.Country)
	}
	if q.Language != "" {
		req["hl"] = strings.ToLower(q.Language)
	}
	if tbs := serperTBS(q); tbs != "" {
		req["tbs"] = tbs
	}
	if q.Page > 1 {
		req["page"] = q.Page
	}
	o, err := decodeSerperOptions(q.ProviderOptions)
	if err != nil {
		return Results{}, fmt.Errorf("serper: provider_options: %w", err)
	}
	if o.Location != "" {
		req["location"] = o.Location
	}
	if o.Autocorrect != nil {
		req["autocorrect"] = *o.Autocorrect
	}
	endpoint := d.webURL()
	if q.IsNews() {
		endpoint = d.newsURL()
	}
	reqBody, _ := json.Marshal(req)
	body, status, err := d.doJSON(ctx, "POST", endpoint,
		map[string]string{"X-API-KEY": apiKey, "Content-Type": "application/json"},
		bytes.NewReader(reqBody))
	if err != nil {
		return Results{}, err
	}
	if status != 200 {
		return Results{}, fmt.Errorf("serper: status %d: %s", status, truncate(body))
	}
	type serperItem struct {
		Title    string `json:"title"`
		Link     string `json:"link"`
		Snippet  string `json:"snippet"`
		Date     string `json:"date"`
		Source   string `json:"source"`
		ImageURL string `json:"imageUrl"`
	}
	var parsed struct {
		Organic []serperItem `json:"organic"`
		News    []serperItem `json:"news"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return Results{}, fmt.Errorf("serper: parse: %w", err)
	}
	items := parsed.Organic
	if q.IsNews() {
		items = parsed.News
	}
	// Serper's dates are display text, often relative ("2 hours ago"): they
	// resolve against the time the answer came back.
	now := time.Now()
	out := make([]Result, 0, len(items))
	for _, r := range items {
		out = append(out, Result{
			Title: r.Title, URL: r.Link, Snippet: r.Snippet,
			Age: r.Date, PublishedAt: parseAge(r.Date, now),
			SourceName: r.Source, SourceHost: hostOf(r.Link),
			Thumbnail: r.ImageURL,
		})
	}
	return Results{Provider: "serper", Results: out, Raw: body}, nil
}

// serperTBS is Google's tbs time filter: qdr:d|w|m|y for a recency window, or
// cdr:1,cd_min:MM/DD/YYYY,cd_max:MM/DD/YYYY for a custom one (a bound left
// out is open). "" when the query sets no window.
func serperTBS(q Query) string {
	switch q.Freshness {
	case FreshnessDay:
		return "qdr:d"
	case FreshnessWeek:
		return "qdr:w"
	case FreshnessMonth:
		return "qdr:m"
	case FreshnessYear:
		return "qdr:y"
	}
	if q.PublishedAfter.IsZero() && q.PublishedBefore.IsZero() {
		return ""
	}
	tbs := "cdr:1"
	if !q.PublishedAfter.IsZero() {
		tbs += ",cd_min:" + q.PublishedAfter.UTC().Format("01/02/2006")
	}
	if !q.PublishedBefore.IsZero() {
		tbs += ",cd_max:" + lastDay(q.PublishedBefore).Format("01/02/2006")
	}
	return tbs
}

// serperOptions is provider_options.serper (RFC HK §3.4).
type serperOptions struct {
	Location    string `json:"location"`
	Autocorrect *bool  `json:"autocorrect"`
}

func decodeSerperOptions(raw json.RawMessage) (serperOptions, error) {
	var o serperOptions
	if err := decodeOptions(raw, &o); err != nil {
		return o, err
	}
	return o, plainText("location", o.Location, 200)
}
