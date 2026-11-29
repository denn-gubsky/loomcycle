package search

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

const braveDefaultEndpoint = "https://api.search.brave.com/res/v1/web/search"

// braveMaxQueryChars is Brave's documented limit on q (400 characters); the
// domain push-down stops short of it and leaves the rest to the post-filter.
const braveMaxQueryChars = 400

// braveMaxOffset is the largest offset Brave takes (0–9), so page 10 is the last.
const braveMaxOffset = 9

// braveCountries is the country enum Brave's API documents. It has no UA: a
// query narrowed to a country outside it is Unsupported on Brave, never sent as
// ALL (RFC HK D6).
var braveCountries = setOf("ALL", "AR", "AU", "AT", "BE", "BR", "CA", "CL", "DK", "FI", "FR", "DE",
	"HK", "IN", "ID", "IT", "JP", "KR", "MY", "MX", "NL", "NZ", "NO", "CN", "PL", "PT", "PH", "RU",
	"SA", "ZA", "ES", "SE", "CH", "TW", "TR", "GB", "US")

// braveSearchLangs is the search_lang enum, lower case.
var braveSearchLangs = setOf("ar", "eu", "bn", "bg", "ca", "zh-hans", "zh-hant", "hr", "cs", "da", "nl",
	"en", "en-gb", "et", "fi", "fr", "gl", "de", "el", "gu", "he", "hi", "hu", "is", "it", "ja", "jp",
	"kn", "ko", "lv", "lt", "ms", "ml", "mr", "nb", "pl", "pt-br", "pt-pt", "pa", "ro", "ru", "sr",
	"sk", "sl", "es", "sv", "ta", "te", "th", "tr", "uk", "vi")

// braveUILangs is the ui_lang enum (38 locales), lower case for matching.
var braveUILangs = setOf("es-ar", "en-au", "de-at", "nl-be", "fr-be", "pt-br", "en-ca", "fr-ca",
	"es-cl", "da-dk", "fi-fi", "fr-fr", "de-de", "zh-hk", "en-in", "en-id", "it-it", "ja-jp", "ko-kr",
	"en-my", "es-mx", "nl-nl", "en-nz", "no-no", "zh-cn", "pl-pl", "en-ph", "ru-ru", "en-za", "es-es",
	"sv-se", "fr-ch", "de-ch", "zh-tw", "tr-tr", "en-gb", "en-us", "es-us")

// braveDriver is the Brave Search API driver (lifted from the pre-RFC-BB
// WebSearch). GET with the key in the X-Subscription-Token header. The web index
// answers under web.results[], the news index (RFC HK) at /news/search under a
// top-level results[]. Titles/descriptions carry <strong> highlight tags — the
// WebSearch render path strips them, so the normalized Snippet keeps them raw.
type braveDriver struct{ base }

// NewBrave constructs the Brave driver.
func NewBrave(opts ...Option) Provider {
	d := &braveDriver{}
	for _, o := range opts {
		o(&d.base)
	}
	return d
}

func (d *braveDriver) ID() string                  { return "brave" }
func (d *braveDriver) KeyEnvName() string          { return "BRAVE_API_KEY" }
func (d *braveDriver) Probe(context.Context) error { return nil }

// webURL is the web endpoint; newsURL swaps its last path for /news/search, so
// a test endpoint (a bare httptest URL) gets news at <url>/news/search and the
// default gets Brave's real /res/v1/news/search.
func (d *braveDriver) webURL() string { return firstNonEmpty(d.endpoint, braveDefaultEndpoint) }
func (d *braveDriver) newsURL() string {
	return strings.TrimSuffix(strings.TrimSuffix(d.webURL(), "/"), "/web/search") + "/news/search"
}

func (d *braveDriver) Honours(q Query) map[QueryOption]Support {
	m := map[QueryOption]Support{OptVertical: Native, OptSafeSearch: Native, OptExact: Native}
	if braveCountries[strings.ToUpper(q.Country)] {
		m[OptCountry] = Native
	}
	if braveSearchLangs[strings.ToLower(q.Language)] {
		m[OptLanguage] = Native
	}
	if braveUILangs[strings.ToLower(q.UILanguage)] {
		m[OptUILanguage] = Native
	}
	// Brave's freshness filters by discovery date, not publication date: the
	// circuit's PublishedAt post-filter finishes the job (RFC HK D2).
	m[OptFreshness] = Approximated
	m[OptPublishedRange] = Approximated
	if q.Page-1 <= braveMaxOffset {
		m[OptPage] = Native
	}
	_, inc, exc := q.textWithOperators(braveMaxQueryChars)
	m[OptIncludeDomains] = domainSupport(inc)
	m[OptExcludeDomains] = domainSupport(exc)
	return m
}

func (d *braveDriver) Search(ctx context.Context, q Query, apiKey string) (Results, error) {
	h := d.Honours(q)
	text, _, _ := q.textWithOperators(braveMaxQueryChars)
	v := url.Values{}
	v.Set("q", text)
	count := q.MaxResults
	if !q.IsNews() && count > 20 {
		count = 20 // web caps count at 20; news at 50, above the tool's own ceiling
	}
	v.Set("count", fmt.Sprint(count))
	if h[OptCountry] == Native {
		v.Set("country", strings.ToUpper(q.Country))
	}
	if h[OptLanguage] == Native {
		v.Set("search_lang", strings.ToLower(q.Language))
	}
	if h[OptUILanguage] == Native {
		v.Set("ui_lang", canonicalLocale(q.UILanguage))
	}
	if q.SafeSearch != "" {
		v.Set("safesearch", string(q.SafeSearch))
	}
	if f := braveFreshness(q); f != "" {
		v.Set("freshness", f)
	}
	if q.Page > 1 && h[OptPage] == Native {
		v.Set("offset", fmt.Sprint(q.Page-1))
	}
	endpoint := d.webURL()
	if q.IsNews() {
		endpoint = d.newsURL()
	}
	body, status, err := d.doJSON(ctx, "GET", endpoint+"?"+v.Encode(),
		map[string]string{"Accept": "application/json", "X-Subscription-Token": apiKey}, nil)
	if err != nil {
		return Results{}, err
	}
	if status != 200 {
		return Results{}, fmt.Errorf("brave: status %d: %s", status, truncate(body))
	}
	var parsed struct {
		Query struct {
			MoreResultsAvailable *bool `json:"more_results_available"`
		} `json:"query"`
		Web struct {
			Results []braveResult `json:"results"`
		} `json:"web"`
		Results []braveResult `json:"results"` // the news endpoint's list
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return Results{}, fmt.Errorf("brave: parse: %w", err)
	}
	raw := parsed.Web.Results
	if q.IsNews() {
		raw = parsed.Results
	}
	out := make([]Result, 0, len(raw))
	for _, r := range raw {
		out = append(out, r.normalize())
	}
	return Results{Provider: "brave", Results: out, Raw: body, MoreAvailable: parsed.Query.MoreResultsAvailable}, nil
}

// braveResult is one hit as both the web and news endpoints return it.
type braveResult struct {
	Title         string   `json:"title"`
	URL           string   `json:"url"`
	Description   string   `json:"description"`
	Age           string   `json:"age"`
	PageAge       string   `json:"page_age"`
	Language      string   `json:"language"`
	ExtraSnippets []string `json:"extra_snippets"`
	MetaURL       struct {
		Hostname string `json:"hostname"`
	} `json:"meta_url"`
	Profile struct {
		Name string `json:"name"`
	} `json:"profile"`
	Thumbnail struct {
		Src string `json:"src"`
	} `json:"thumbnail"`
}

func (r braveResult) normalize() Result {
	host := strings.ToLower(r.MetaURL.Hostname)
	if host == "" {
		host = hostOf(r.URL)
	}
	return Result{
		Title: r.Title, URL: r.URL, Snippet: r.Description,
		PublishedAt:   parseTime(r.PageAge),
		Age:           r.Age,
		SourceName:    r.Profile.Name,
		SourceHost:    host,
		Language:      r.Language,
		ExtraSnippets: r.ExtraSnippets,
		Thumbnail:     r.Thumbnail.Src,
	}
}

// braveFreshness maps the window to Brave's freshness: pd/pw/pm/py, or a
// YYYY-MM-DDtoYYYY-MM-DD range. An open end of a range is filled with a date
// far enough out that Brave applies only the bound that was set.
func braveFreshness(q Query) string {
	switch q.Freshness {
	case FreshnessDay:
		return "pd"
	case FreshnessWeek:
		return "pw"
	case FreshnessMonth:
		return "pm"
	case FreshnessYear:
		return "py"
	}
	if q.PublishedAfter.IsZero() && q.PublishedBefore.IsZero() {
		return ""
	}
	from, to := "1970-01-01", "2999-12-31"
	if !q.PublishedAfter.IsZero() {
		from = q.PublishedAfter.UTC().Format("2006-01-02")
	}
	if !q.PublishedBefore.IsZero() {
		to = q.PublishedBefore.UTC().Format("2006-01-02")
	}
	return from + "to" + to
}

// canonicalLocale writes a locale as xx-YY ("uk-ua" → "uk-UA").
func canonicalLocale(s string) string {
	lang, region, ok := strings.Cut(s, "-")
	if !ok {
		return strings.ToLower(s)
	}
	return strings.ToLower(lang) + "-" + strings.ToUpper(region)
}

func setOf(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}
