package search

import (
	"context"
	"encoding/json"
	"net/url"
	"reflect"
	"testing"
	"time"
)

func decodeBody(t *testing.T, c *captured) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(c.body), &m); err != nil {
		t.Fatalf("request body %q: %v", c.body, err)
	}
	return m
}

func checkFields(t *testing.T, who string, got map[string]any, want map[string]any) {
	t.Helper()
	for k, w := range want {
		if !reflect.DeepEqual(got[k], w) {
			t.Errorf("%s %s = %#v, want %#v", who, k, got[k], w)
		}
	}
}

// TestPostDrivers_PlainQueryBodyUnchanged: a query with only text and a count
// sends Serper, Exa and Tavily exactly the body they took before RFC HK.
func TestPostDrivers_PlainQueryBodyUnchanged(t *testing.T) {
	cases := []struct {
		name string
		newP func(string) Provider
		want string
	}{
		{"serper", func(u string) Provider { return NewSerper(WithEndpoint(u)) }, `{"num":5,"q":"x"}`},
		{"exa", func(u string) Provider { return NewExa(WithEndpoint(u)) }, `{"contents":{"text":{"maxCharacters":300}},"numResults":5,"query":"x"}`},
		{"tavily", func(u string) Provider { return NewTavily(WithEndpoint(u)) }, `{"max_results":5,"query":"x"}`},
	}
	for _, tc := range cases {
		c := &captured{}
		srv := serve(t, 200, `{}`, c)
		if _, err := tc.newP(srv.URL).Search(context.Background(), Query{Text: "x", MaxResults: 5}, "K"); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if c.body != tc.want {
			t.Errorf("%s body = %s, want %s", tc.name, c.body, tc.want)
		}
	}
}

// TestSerper_NewsQueryMapsOptionsAndParsesDates: the news vertical goes to
// /news with gl, hl, tbs and page set, and a relative date becomes a
// publication time while its text stays as the age.
func TestSerper_NewsQueryMapsOptionsAndParsesDates(t *testing.T) {
	c := &captured{}
	srv := serve(t, 200, `{"news":[{"title":"T","link":"https://news.example.ua/a","snippet":"s",
		"date":"2 hours ago","source":"Example News","imageUrl":"https://img/x.png"}],
		"organic":[{"title":"web","link":"https://w.example/"}]}`, c)
	q := Query{
		Text: "новини економіки", MaxResults: 10, Vertical: VerticalNews, Country: "UA",
		Language: "uk", Freshness: FreshnessDay, Page: 2, Exact: true, IncludeDomains: []string{"example.ua"},
	}
	before := time.Now()
	res, err := NewSerper(WithEndpoint(srv.URL+"/search")).Search(context.Background(), q, "K")
	if err != nil {
		t.Fatal(err)
	}
	if u, _ := url.Parse(c.rawURL); u.Path != "/news" {
		t.Errorf("path = %q, want /news", u.Path)
	}
	checkFields(t, "serper", decodeBody(t, c), map[string]any{
		"q": `"новини економіки" site:example.ua`, "gl": "ua", "hl": "uk", "tbs": "qdr:d", "page": 2.0, "num": 10.0,
	})
	if len(res.Results) != 1 || res.Results[0].Title != "T" {
		t.Fatalf("results = %+v, want the news[] item only", res.Results)
	}
	r := res.Results[0]
	if r.PublishedAt == nil || r.PublishedAt.After(before.Add(-2*time.Hour+time.Minute)) || r.PublishedAt.Before(before.Add(-2*time.Hour-time.Minute)) {
		t.Errorf("PublishedAt = %v, want about 2 hours before %v", r.PublishedAt, before)
	}
	if r.Age != "2 hours ago" || r.SourceName != "Example News" || r.SourceHost != "news.example.ua" || r.Thumbnail != "https://img/x.png" {
		t.Errorf("result fields = %+v", r)
	}
	h := NewSerper().Honours(q)
	if h[OptSafeSearch] != Unsupported || h[OptCountry] != Native || h[OptFreshness] != Native {
		t.Errorf("Honours = %v", h)
	}
}

// TestSerper_CustomWindowTBS: a custom window is Google's cdr form, the
// exclusive upper bound turned into the inclusive last day.
func TestSerper_CustomWindowTBS(t *testing.T) {
	q := Query{
		PublishedAfter:  time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		PublishedBefore: time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC),
	}
	if got := serperTBS(q); got != "cdr:1,cd_min:11/01/2026,cd_max:11/28/2026" {
		t.Errorf("tbs = %q", got)
	}
	if got := serperTBS(Query{PublishedBefore: q.PublishedBefore}); got != "cdr:1,cd_max:11/28/2026" {
		t.Errorf("open-start tbs = %q", got)
	}
}

// TestExa_NewsQueryMapsOptionsAndParsesFields: category, country, the
// window, moderation and the domain lists go in as Exa's fields; the date,
// author, image, highlights and cost come back.
func TestExa_NewsQueryMapsOptionsAndParsesFields(t *testing.T) {
	c := &captured{}
	srv := serve(t, 200, `{"results":[{"title":"T","url":"https://a.example.ua/x","highlights":["h1","h2"],
		"publishedDate":"2026-11-29T05:00:00.000Z","author":"A. Writer","image":"https://img/e.png"}],
		"costDollars":{"total":0.005}}`, c)
	q := Query{
		Text: "x", MaxResults: 5, Vertical: VerticalNews, Country: "UA", SafeSearch: SafeSearchStrict,
		PublishedAfter:  time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC),
		PublishedBefore: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC),
		IncludeDomains:  []string{"a.example.ua"}, ExcludeDomains: []string{"b.example"},
	}
	res, err := NewExa(WithEndpoint(srv.URL)).Search(context.Background(), q, "K")
	if err != nil {
		t.Fatal(err)
	}
	checkFields(t, "exa", decodeBody(t, c), map[string]any{
		"category": "news", "userLocation": "UA", "moderation": true,
		"startPublishedDate": "2026-11-28T00:00:00Z", "endPublishedDate": "2026-11-29T12:00:00Z",
		"includeDomains": []any{"a.example.ua"}, "excludeDomains": []any{"b.example"},
	})
	r := res.Results[0]
	if r.Snippet != "h1" || !reflect.DeepEqual(r.ExtraSnippets, []string{"h2"}) {
		t.Errorf("snippet %q extra %v: the first highlight is the snippet, the rest are extra", r.Snippet, r.ExtraSnippets)
	}
	if r.PublishedAt == nil || r.PublishedAt.Hour() != 5 || r.Author != "A. Writer" || r.Thumbnail != "https://img/e.png" || r.SourceHost != "a.example.ua" {
		t.Errorf("result fields = %+v", r)
	}
	if res.Usage == nil || res.Usage.CostDollars == nil || *res.Usage.CostDollars != 0.005 {
		t.Errorf("Usage = %+v, want cost 0.005", res.Usage)
	}
	h := NewExa().Honours(Query{Language: "uk", Page: 2, Exact: true})
	for _, o := range []QueryOption{OptLanguage, OptPage, OptExact, OptUILanguage} {
		if h[o] != Unsupported {
			t.Errorf("exa %s = %v, want Unsupported", o, h[o])
		}
	}
}

// TestTavily_GeneralQueryMapsOptions: country as Tavily's name, language as a
// filter, a day-granular window that asks for dates, phrase matching and safe
// search; the count is capped at Tavily's 20; dates, scores and credits parse.
func TestTavily_GeneralQueryMapsOptions(t *testing.T) {
	c := &captured{}
	srv := serve(t, 200, `{"results":[{"title":"T","url":"https://a.example.ua/x","content":"c","score":0.8,
		"published_date":"Sun, 29 Nov 2026 05:00:00 GMT"}],"usage":{"credits":1}}`, c)
	q := Query{
		Text: "x y", MaxResults: 25, Country: "UA", Language: "uk-UA", Exact: true, SafeSearch: SafeSearchModerate,
		PublishedAfter:  time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC),
		PublishedBefore: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
	}
	res, err := NewTavily(WithEndpoint(srv.URL)).Search(context.Background(), q, "K")
	if err != nil {
		t.Fatal(err)
	}
	checkFields(t, "tavily", decodeBody(t, c), map[string]any{
		"query": `"x y"`, "exact_match": true, "max_results": 20.0, "country": "ukraine",
		"language": "uk", "filter_by_language": true, "start_date": "2026-11-28", "end_date": "2026-11-29",
		"include_published_date": true, "safe_search": true,
	})
	r := res.Results[0]
	if r.PublishedAt == nil || !r.PublishedAt.Equal(time.Date(2026, 11, 29, 5, 0, 0, 0, time.UTC)) || r.Score == nil || *r.Score != 0.8 {
		t.Errorf("result fields = %+v", r)
	}
	if res.Usage == nil || res.Usage.Credits == nil || *res.Usage.Credits != 1 {
		t.Errorf("Usage = %+v, want 1 credit", res.Usage)
	}
}

// TestTavily_CountryOnNewsIsUnsupported: Tavily's country works on the
// general topic only, so a news search with a country neither claims it nor
// sends it; nor is a code outside Tavily's list guessed.
func TestTavily_CountryOnNewsIsUnsupported(t *testing.T) {
	q := Query{Text: "x", MaxResults: 5, Vertical: VerticalNews, Country: "UA", Freshness: FreshnessDay}
	if h := NewTavily().Honours(q); h[OptCountry] != Unsupported {
		t.Errorf("news + country = %v, want Unsupported", h[OptCountry])
	}
	if h := NewTavily().Honours(Query{Country: "XK"}); h[OptCountry] != Unsupported {
		t.Errorf("a code outside Tavily's list = %v, want Unsupported", h[OptCountry])
	}
	c := &captured{}
	srv := serve(t, 200, `{"results":[]}`, c)
	if _, err := NewTavily(WithEndpoint(srv.URL)).Search(context.Background(), q, "K"); err != nil {
		t.Fatal(err)
	}
	body := decodeBody(t, c)
	checkFields(t, "tavily", body, map[string]any{"topic": "news", "time_range": "day"})
	for _, k := range []string{"country", "include_published_date"} {
		if _, ok := body[k]; ok {
			t.Errorf("%s sent on a news search", k)
		}
	}
}

func TestTavilyLanguage_KeepsARegionOnlyForChinese(t *testing.T) {
	for in, want := range map[string]string{"uk": "uk", "uk-UA": "uk", "pt-br": "pt", "zh-CN": "zh-cn"} {
		if got := tavilyLanguage(in); got != want {
			t.Errorf("tavilyLanguage(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseAge_RelativeAndDisplayForms(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	cases := map[string]time.Time{
		"2 hours ago":  now.Add(-2 * time.Hour),
		"an hour ago":  now.Add(-time.Hour),
		"1 day ago":    now.Add(-24 * time.Hour),
		"3 weeks ago":  now.Add(-21 * 24 * time.Hour),
		"45 mins ago":  now.Add(-45 * time.Minute),
		"yesterday":    now.Add(-24 * time.Hour),
		"Nov 28, 2026": time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC),
		"28 Nov 2026":  time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC),
		"2026-11-28":   time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC),
	}
	for in, want := range cases {
		if got := parseAge(in, now); got == nil || !got.Equal(want) {
			t.Errorf("parseAge(%q) = %v, want %v", in, got, want)
		}
	}
	for _, in := range []string{"", "soon", "2 fortnights ago", "x hours ago", "0 days ago"} {
		if got := parseAge(in, now); got != nil {
			t.Errorf("parseAge(%q) = %v, want nil", in, got)
		}
	}
}
