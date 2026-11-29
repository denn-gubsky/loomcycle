package search

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// searxngDriver is the self-hosted SearXNG meta-search driver — KEYLESS. GET
// {base}/search?q=&format=json; results under results[] with the snippet in the
// "content" field. Because it's operator-hosted (no paid query), it implements a
// real Probe against {base}/healthz for the routing view's availability.
type searxngDriver struct {
	base
	baseURL string // e.g. http://searxng:8080 (no trailing slash)
}

// NewSearXNG constructs the SearXNG driver against the operator's base URL.
func NewSearXNG(baseURL string, opts ...Option) Provider {
	d := &searxngDriver{baseURL: strings.TrimRight(baseURL, "/")}
	for _, o := range opts {
		o(&d.base)
	}
	return d
}

func (d *searxngDriver) ID() string         { return "searxng" }
func (d *searxngDriver) KeyEnvName() string { return "" } // keyless

func (d *searxngDriver) Probe(ctx context.Context) error {
	_, status, err := d.doJSON(ctx, "GET", d.baseURL+"/healthz", nil, nil)
	if err != nil {
		return err
	}
	if status != 200 {
		return fmt.Errorf("searxng: healthz status %d", status)
	}
	return nil
}

// Honours: SearXNG has a news category, a language, pages and safesearch. It
// has no country (some engines read the region from a locale language, so a
// country matching the language's region counts), no ui language, and a
// time_range of day/month/year only — week and a custom range are sent as the
// nearest wider range and finished by the circuit's date post-filter.
func (d *searxngDriver) Honours(q Query) map[QueryOption]Support {
	m := map[QueryOption]Support{
		OptVertical: Native, OptLanguage: Native, OptPage: Native,
		OptSafeSearch: Native, OptExact: Native,
	}
	// provider_options.searxng.categories replaces the news category; a news
	// search whose categories leave news out is not a news search.
	if o, _ := decodeSearXNGOptions(q.ProviderOptions); q.IsNews() && len(o.Categories) > 0 && !contains(o.Categories, "news") {
		m[OptVertical] = Unsupported
	}
	if _, region, ok := strings.Cut(q.Language, "-"); ok && strings.EqualFold(region, q.Country) {
		m[OptCountry] = Native
	}
	switch q.Freshness {
	case FreshnessDay, FreshnessMonth, FreshnessYear:
		m[OptFreshness] = Native
	case FreshnessWeek:
		m[OptFreshness] = Approximated
	}
	if searxngRange(q, time.Now()) != "" {
		m[OptPublishedRange] = Approximated
	}
	_, inc, exc := q.textWithOperators(0)
	m[OptIncludeDomains] = domainSupport(inc)
	m[OptExcludeDomains] = domainSupport(exc)
	return m
}

func (d *searxngDriver) Search(ctx context.Context, q Query, _ string) (Results, error) {
	text, _, _ := q.textWithOperators(0)
	v := url.Values{}
	v.Set("q", text)
	v.Set("format", "json")
	o, err := decodeSearXNGOptions(q.ProviderOptions)
	if err != nil {
		return Results{}, fmt.Errorf("searxng: provider_options: %w", err)
	}
	switch {
	case len(o.Categories) > 0:
		v.Set("categories", strings.Join(o.Categories, ","))
	case q.IsNews():
		v.Set("categories", "news")
	}
	if len(o.Engines) > 0 {
		v.Set("engines", strings.Join(o.Engines, ","))
	}
	if q.Language != "" {
		v.Set("language", searxngLanguage(q.Language))
	}
	if r := searxngRange(q, time.Now()); r != "" {
		v.Set("time_range", r)
	}
	if q.Page > 1 {
		v.Set("pageno", fmt.Sprint(q.Page))
	}
	switch q.SafeSearch {
	case SafeSearchOff:
		v.Set("safesearch", "0")
	case SafeSearchModerate:
		v.Set("safesearch", "1")
	case SafeSearchStrict:
		v.Set("safesearch", "2")
	}
	body, status, err := d.doJSON(ctx, "GET",
		firstNonEmpty(d.endpoint, d.baseURL+"/search")+"?"+v.Encode(),
		map[string]string{"Accept": "application/json"}, nil)
	if err != nil {
		return Results{}, err
	}
	if status != 200 {
		return Results{}, fmt.Errorf("searxng: status %d: %s", status, truncate(body))
	}
	var parsed struct {
		Results []struct {
			Title         string   `json:"title"`
			URL           string   `json:"url"`
			Content       string   `json:"content"`
			PublishedDate *string  `json:"publishedDate"`
			Engines       []string `json:"engines"`
			Score         *float64 `json:"score"`
			Thumbnail     string   `json:"thumbnail"`
			ImgSrc        string   `json:"img_src"`
		} `json:"results"`
		// unresponsive_engines is a list of [engine, reason] pairs.
		UnresponsiveEngines [][]any `json:"unresponsive_engines"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return Results{}, fmt.Errorf("searxng: parse: %w", err)
	}
	out := make([]Result, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		res := Result{
			Title: r.Title, URL: r.URL, Snippet: r.Content,
			SourceHost: hostOf(r.URL),
			Engines:    r.Engines,
			Score:      r.Score,
			Thumbnail:  firstNonEmpty(r.Thumbnail, r.ImgSrc),
		}
		if r.PublishedDate != nil {
			res.PublishedAt = parseTime(*r.PublishedDate)
		}
		out = append(out, res)
	}
	var unresponsive []string
	for _, pair := range parsed.UnresponsiveEngines {
		if len(pair) == 0 {
			continue
		}
		if name, ok := pair[0].(string); ok && name != "" {
			unresponsive = append(unresponsive, name)
		}
	}
	return Results{
		Provider: "searxng", Results: out, Raw: body,
		Partial: len(unresponsive) > 0, UnresponsiveEngines: unresponsive,
	}, nil
}

// searxngRange maps the window to SearXNG's time_range (day, month, year): the
// smallest range that covers the window, so the date post-filter only ever
// narrows. "" when there is no window, or it reaches back beyond a year — then
// nothing narrows at the provider and the window is Unsupported here.
func searxngRange(q Query, now time.Time) string {
	span := FreshnessSpan(q.Freshness)
	if span == 0 {
		if q.PublishedAfter.IsZero() {
			return "" // only an upper bound, or no window: no range narrows it
		}
		span = now.Sub(q.PublishedAfter)
	}
	switch {
	case span <= 24*time.Hour:
		return "day"
	case span <= 31*24*time.Hour:
		return "month"
	case span <= 366*24*time.Hour:
		return "year"
	}
	return ""
}

// searxngLanguage writes a language as SearXNG's locale form ("uk", "uk-UA").
func searxngLanguage(s string) string { return canonicalLocale(s) }

// searxngOptions is provider_options.searxng (RFC HK §3.4).
type searxngOptions struct {
	Engines    []string `json:"engines"`
	Categories []string `json:"categories"`
}

const searxngMaxEngines = 20

var searxngCategories = setOf("general", "images", "videos", "news", "map", "music", "it", "science", "files", "social media")

// decodeSearXNGOptions checks engine names by shape only ([a-z0-9 _.-], no
// comma, so a name cannot add another): which engines an instance runs is the
// instance's own setting, and an unknown name is ignored by SearXNG.
func decodeSearXNGOptions(raw json.RawMessage) (searxngOptions, error) {
	var o searxngOptions
	if err := decodeOptions(raw, &o); err != nil {
		return o, err
	}
	if len(o.Engines) > searxngMaxEngines {
		return o, fmt.Errorf("engines takes at most %d names", searxngMaxEngines)
	}
	for _, e := range o.Engines {
		if !optionName.MatchString(e) {
			return o, fmt.Errorf("engines: %q is not an engine name (lower-case letters, digits, space, _ . -)", e)
		}
	}
	for _, c := range o.Categories {
		if !searxngCategories[c] {
			return o, fmt.Errorf("categories: %q is not one of general, images, videos, news, map, music, it, science, files, social media", c)
		}
	}
	return o, nil
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
