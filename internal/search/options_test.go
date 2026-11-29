package search

import (
	"context"
	"net/url"
	"testing"
	"time"
)

func mustQuery(t *testing.T, raw string) url.Values {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return u.Query()
}

// TestQuery_PlainQueryRequestsNothing: a query with only text and a count asks
// for no option, so every driver sends exactly what it sent before RFC HK.
func TestQuery_PlainQueryRequestsNothing(t *testing.T) {
	if got := (Query{Text: "x", MaxResults: 5}).Requested(); len(got) != 0 {
		t.Fatalf("Requested() = %v, want none", got)
	}
	c := &captured{}
	srv := serve(t, 200, `{"web":{"results":[]}}`, c)
	if _, err := NewBrave(WithEndpoint(srv.URL)).Search(context.Background(), Query{Text: "x", MaxResults: 5}, "K"); err != nil {
		t.Fatal(err)
	}
	if v := mustQuery(t, c.rawURL); len(v) != 2 || v.Get("q") != "x" || v.Get("count") != "5" {
		t.Errorf("brave plain query sent %v, want only q and count", v)
	}
	c2 := &captured{}
	srv2 := serve(t, 200, `{"results":[]}`, c2)
	if _, err := NewSearXNG(srv2.URL).Search(context.Background(), Query{Text: "x", MaxResults: 5}, ""); err != nil {
		t.Fatal(err)
	}
	if v := mustQuery(t, c2.rawURL); len(v) != 2 || v.Get("q") != "x" || v.Get("format") != "json" {
		t.Errorf("searxng plain query sent %v, want only q and format", v)
	}
}

// TestBrave_NewsQueryMapsOptionsAndParsesDates: the news vertical goes to
// /news/search with each honoured option mapped, and the response's dates,
// site and paging flag reach the normalized results.
func TestBrave_NewsQueryMapsOptionsAndParsesDates(t *testing.T) {
	c := &captured{}
	srv := serve(t, 200, `{
		"query": {"more_results_available": true},
		"results": [{
			"title": "<strong>Economy</strong> news", "url": "https://news.example.ua/a",
			"description": "d", "age": "2 hours ago", "page_age": "2026-11-29T06:00:00",
			"meta_url": {"hostname": "news.example.ua"}, "profile": {"name": "Example News"},
			"extra_snippets": ["e1", "e2"], "thumbnail": {"src": "https://img/x.png"}
		}]}`, c)
	q := Query{
		Text: "новини економіки", MaxResults: 25, Vertical: VerticalNews, Country: "DE",
		Language: "uk", UILanguage: "de-de", Freshness: FreshnessDay, Page: 3,
		SafeSearch: SafeSearchOff, Exact: true, IncludeDomains: []string{"example.ua"},
	}
	res, err := NewBrave(WithEndpoint(srv.URL)).Search(context.Background(), q, "K")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(c.rawURL)
	if u.Path != "/news/search" {
		t.Errorf("path = %q, want /news/search", u.Path)
	}
	v := u.Query()
	want := map[string]string{
		"q": `"новини економіки" site:example.ua`, "count": "25", "country": "DE", "search_lang": "uk",
		"ui_lang": "de-DE", "freshness": "pd", "offset": "2", "safesearch": "off",
	}
	for k, w := range want {
		if got := v.Get(k); got != w {
			t.Errorf("%s = %q, want %q", k, got, w)
		}
	}
	if len(res.Results) != 1 {
		t.Fatalf("results = %d, want 1", len(res.Results))
	}
	r := res.Results[0]
	if r.PublishedAt == nil || !r.PublishedAt.Equal(time.Date(2026, 11, 29, 6, 0, 0, 0, time.UTC)) {
		t.Errorf("PublishedAt = %v, want 2026-11-29T06:00Z", r.PublishedAt)
	}
	if r.Age != "2 hours ago" || r.SourceName != "Example News" || r.SourceHost != "news.example.ua" ||
		len(r.ExtraSnippets) != 2 || r.Thumbnail != "https://img/x.png" {
		t.Errorf("result fields = %+v", r)
	}
	if res.MoreAvailable == nil || !*res.MoreAvailable {
		t.Error("MoreAvailable should carry query.more_results_available")
	}
}

// TestBrave_HonoursOnlyItsEnums: a country, language or locale outside
// Brave's enums is Unsupported and never sent — UA is not in Brave's country
// list, so it must not become ALL (RFC HK D6).
func TestBrave_HonoursOnlyItsEnums(t *testing.T) {
	q := Query{Text: "x", MaxResults: 5, Country: "UA", Language: "uk", UILanguage: "uk-UA", Page: 11}
	h := NewBrave().Honours(q)
	for _, o := range []QueryOption{OptCountry, OptUILanguage, OptPage} {
		if h[o] != Unsupported {
			t.Errorf("%s = %v, want Unsupported", o, h[o])
		}
	}
	if h[OptLanguage] != Native {
		t.Errorf("language uk = %v, want Native", h[OptLanguage])
	}
	if h[OptFreshness] != Approximated {
		t.Errorf("freshness = %v, want Approximated (Brave filters by discovery date)", h[OptFreshness])
	}
	c := &captured{}
	srv := serve(t, 200, `{"web":{"results":[]}}`, c)
	if _, err := NewBrave(WithEndpoint(srv.URL)).Search(context.Background(), q, "K"); err != nil {
		t.Fatal(err)
	}
	v := mustQuery(t, c.rawURL)
	for _, k := range []string{"country", "ui_lang", "offset"} {
		if v.Has(k) {
			t.Errorf("%s = %q sent for an unsupported value", k, v.Get(k))
		}
	}
}

// TestBrave_CustomRangeFreshness: a published window maps to Brave's
// YYYY-MM-DDtoYYYY-MM-DD form, an open end filled so only the set bound bites.
func TestBrave_CustomRangeFreshness(t *testing.T) {
	q := Query{PublishedAfter: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)}
	if got := braveFreshness(q); got != "2026-11-01to2999-12-31" {
		t.Errorf("freshness = %q", got)
	}
}

// TestSearXNG_NewsQueryMapsOptionsAndReportsPartial: the news category,
// locale, time range, page and safesearch go on the wire; dates, engines and
// scores come back; engines that did not answer make the result partial.
func TestSearXNG_NewsQueryMapsOptionsAndReportsPartial(t *testing.T) {
	c := &captured{}
	srv := serve(t, 200, `{
		"results": [
			{"title": "A", "url": "https://a.example.ua/x", "content": "c", "publishedDate": "2026-11-29T05:00:00",
			 "engines": ["google news", "bing news"], "score": 1.5},
			{"title": "B", "url": "https://b.example/y", "content": "c", "publishedDate": null}
		],
		"unresponsive_engines": [["duckduckgo news", "CAPTCHA"], ["qwant news", "timeout"]]}`, c)
	q := Query{
		Text: "x", MaxResults: 5, Vertical: VerticalNews, Language: "uk-ua", Country: "UA",
		Freshness: FreshnessWeek, Page: 2, SafeSearch: SafeSearchOff,
	}
	p := NewSearXNG(srv.URL)
	h := p.Honours(q)
	if h[OptCountry] != Native {
		t.Errorf("country UA with language uk-UA = %v, want Native", h[OptCountry])
	}
	if h[OptFreshness] != Approximated {
		t.Errorf("freshness week = %v, want Approximated (no week range)", h[OptFreshness])
	}
	res, err := p.Search(context.Background(), q, "")
	if err != nil {
		t.Fatal(err)
	}
	v := mustQuery(t, c.rawURL)
	want := map[string]string{"categories": "news", "language": "uk-UA", "time_range": "month", "pageno": "2", "safesearch": "0"}
	for k, w := range want {
		if got := v.Get(k); got != w {
			t.Errorf("%s = %q, want %q", k, got, w)
		}
	}
	if !res.Partial || len(res.UnresponsiveEngines) != 2 || res.UnresponsiveEngines[0] != "duckduckgo news" {
		t.Errorf("Partial = %v, UnresponsiveEngines = %v", res.Partial, res.UnresponsiveEngines)
	}
	a := res.Results[0]
	if a.PublishedAt == nil || a.PublishedAt.Hour() != 5 || len(a.Engines) != 2 || a.Score == nil || *a.Score != 1.5 {
		t.Errorf("result A = %+v", a)
	}
	if res.Results[1].PublishedAt != nil {
		t.Error("a null publishedDate must stay undated")
	}
}

// TestSearXNG_RangeCoversTheWindow: the time_range is the smallest that covers
// the window; a window reaching past a year has none and is Unsupported.
func TestSearXNG_RangeCoversTheWindow(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		q    Query
		want string
	}{
		{Query{Freshness: FreshnessDay}, "day"},
		{Query{Freshness: FreshnessWeek}, "month"},
		{Query{PublishedAfter: now.Add(-3 * 24 * time.Hour)}, "month"},
		{Query{PublishedAfter: now.Add(-200 * 24 * time.Hour)}, "year"},
		{Query{PublishedAfter: now.Add(-800 * 24 * time.Hour)}, ""},
		{Query{PublishedBefore: now}, ""},
	}
	for _, tc := range cases {
		if got := searxngRange(tc.q, now); got != tc.want {
			t.Errorf("searxngRange(%+v) = %q, want %q", tc.q, got, tc.want)
		}
	}
	h := NewSearXNG("http://x").Honours(Query{PublishedAfter: time.Now().Add(-800 * 24 * time.Hour)})
	if h[OptPublishedRange] != Unsupported {
		t.Errorf("a window past a year = %v, want Unsupported", h[OptPublishedRange])
	}
}

func TestParseTime_ProviderForms(t *testing.T) {
	want := time.Date(2026, 11, 29, 6, 30, 0, 0, time.UTC)
	for _, s := range []string{"2026-11-29T06:30:00Z", "2026-11-29T08:30:00+02:00", "2026-11-29T06:30:00", "2026-11-29 06:30:00"} {
		if got := parseTime(s); got == nil || !got.Equal(want) {
			t.Errorf("parseTime(%q) = %v, want %v", s, got, want)
		}
	}
	if got := parseTime("2026-11-29"); got == nil || got.Day() != 29 {
		t.Errorf("bare date = %v", got)
	}
	for _, s := range []string{"", "yesterday", "2 hours ago"} {
		if got := parseTime(s); got != nil {
			t.Errorf("parseTime(%q) = %v, want nil", s, got)
		}
	}
}

// TestQuery_DomainPushDownRespectsTheLimit: one include domain and the
// exclude list go into q while they fit; past the limit they are left to the
// post-filter, and Honours says so.
func TestQuery_DomainPushDownRespectsTheLimit(t *testing.T) {
	q := Query{Text: "x", IncludeDomains: []string{"a.ua"}, ExcludeDomains: []string{"b.ua", "c.ua"}}
	text, inc, exc := q.textWithOperators(400)
	if text != "x site:a.ua -site:b.ua -site:c.ua" || !inc || !exc {
		t.Errorf("text = %q inc=%v exc=%v", text, inc, exc)
	}
	_, inc, exc = q.textWithOperators(10)
	if inc || exc {
		t.Error("lists that do not fit must not be pushed down")
	}
	q2 := Query{Text: "x", IncludeDomains: []string{"a.ua", "b.ua"}}
	if _, inc, _ := q2.textWithOperators(400); inc {
		t.Error("several include domains are left to the post-filter")
	}
	if h := NewBrave().Honours(q2); h[OptIncludeDomains] != Approximated {
		t.Errorf("include_domains = %v, want Approximated", h[OptIncludeDomains])
	}
}
