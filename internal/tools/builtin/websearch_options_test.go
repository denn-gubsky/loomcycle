package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/search"
)

// hkFixedNow is the clock the date-window tests run at.
var hkFixedNow = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

// hkServer answers every request with body and counts the requests, so a test
// can assert that a refused call spent no query.
func hkServer(t *testing.T, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// hkWS builds a brave → searxng WebSearch over two test servers.
func hkWS(t *testing.T, braveURL, searxURL string) *WebSearch {
	t.Helper()
	reg, err := search.BuildRegistry([]search.ProviderSpec{
		{ID: "brave", Options: []search.Option{search.WithEndpoint(braveURL)}},
		{ID: "searxng", BaseURL: searxURL},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &WebSearch{
		Registry: reg,
		Resolver: search.NewResolver([]string{"brave", "searxng"}),
		HostKeys: map[string]string{"brave": "k"},
		Now:      func() time.Time { return hkFixedNow },
	}
}

func hkRun(t *testing.T, s *WebSearch, in map[string]any) (string, bool) {
	t.Helper()
	body, _ := json.Marshal(in)
	res, err := s.Execute(context.Background(), body)
	if err != nil {
		t.Fatal(err)
	}
	return res.Text, res.IsError
}

// TestWebSearch_RefusesBadOptionsBeforeAnyQuery: every malformed option is a
// refusal naming the field, and no provider is called.
func TestWebSearch_RefusesBadOptionsBeforeAnyQuery(t *testing.T) {
	srv, hits := hkServer(t, `{"web":{"results":[]}}`)
	s := braveWS(t, srv.URL, "k")
	cases := []struct {
		in   map[string]any
		want string
	}{
		{map[string]any{"vertical": "images"}, "vertical"},
		{map[string]any{"country": "UKR"}, "country"},
		{map[string]any{"language": "ukrainian language"}, "language"},
		{map[string]any{"freshness": "hour"}, "freshness"},
		{map[string]any{"freshness": "day", "published_after": "2026-11-01"}, "not both"},
		{map[string]any{"published_after": "yesterday"}, "published_after"},
		{map[string]any{"published_after": "2026-11-20", "published_before": "2026-11-10"}, "before"},
		{map[string]any{"page": -1}, "page"},
		{map[string]any{"safesearch": "on"}, "safesearch"},
		{map[string]any{"include_domains": []string{"example.ua OR evil"}}, "include_domains"},
		{map[string]any{"exclude_domains": []string{"https://example.ua/x"}}, "exclude_domains"},
		{map[string]any{"options_mode": "lenient"}, "options_mode"},
		{map[string]any{"format": "xml"}, "format"},
		{map[string]any{"providers": []string{"exa"}}, "providers"},
	}
	for _, tc := range cases {
		tc.in["query"] = "x"
		text, isErr := hkRun(t, s, tc.in)
		if !isErr || !strings.Contains(text, tc.want) {
			t.Errorf("%v: got (%v) %q, want a refusal naming %q", tc.in, isErr, text, tc.want)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("a refused call reached the provider %d times", n)
	}
}

// TestWebSearch_BestEffortListsIgnoredOptions: Brave has no UA country; best
// effort still searches and says country was ignored (RFC HK D1, D6).
func TestWebSearch_BestEffortListsIgnoredOptions(t *testing.T) {
	srv, _ := hkServer(t, `{"web":{"results":[{"title":"T","url":"https://a.ua/","description":"d"}]}}`)
	text, isErr := hkRun(t, braveWS(t, srv.URL, "k"), map[string]any{"query": "x", "country": "UA", "language": "uk"})
	if isErr {
		t.Fatal(text)
	}
	if !strings.Contains(text, "ignored options (brave cannot apply them): country") {
		t.Errorf("output does not report the ignored country:\n%s", text)
	}
}

// TestWebSearch_StrictSkipsAProviderThatCannotApply: under strict, Brave (no
// UA) is passed by without a query and SearXNG, which can, answers.
func TestWebSearch_StrictSkipsAProviderThatCannotApply(t *testing.T) {
	brave, braveHits := hkServer(t, `{"web":{"results":[{"title":"B","url":"https://b.ua/","description":"d"}]}}`)
	searx, _ := hkServer(t, `{"results":[{"title":"S","url":"https://s.ua/","content":"c"}]}`)
	s := hkWS(t, brave.URL, searx.URL)
	text, isErr := hkRun(t, s, map[string]any{"query": "x", "country": "UA", "language": "uk-UA", "options_mode": "strict"})
	if isErr || !strings.Contains(text, "[1] S") {
		t.Fatalf("want SearXNG's answer, got (%v) %q", isErr, text)
	}
	if braveHits.Load() != 0 {
		t.Error("strict mode queried a provider that cannot apply the options")
	}
	if !s.Resolver.Available("brave") {
		t.Error("a strict skip is not a failure and must not put the provider in cooldown")
	}
}

// TestWebSearch_StrictRefusesWhenNoProviderCanApply names, per provider, what
// it lacks.
func TestWebSearch_StrictRefusesWhenNoProviderCanApply(t *testing.T) {
	brave, bh := hkServer(t, `{"web":{"results":[]}}`)
	searx, sh := hkServer(t, `{"results":[]}`)
	text, isErr := hkRun(t, hkWS(t, brave.URL, searx.URL),
		map[string]any{"query": "x", "ui_language": "uk-UA", "options_mode": "strict"})
	if !isErr || !strings.Contains(text, "brave lacks ui_language") || !strings.Contains(text, "searxng lacks ui_language") {
		t.Errorf("got (%v) %q", isErr, text)
	}
	if bh.Load()+sh.Load() != 0 {
		t.Error("no query should be spent")
	}
}

// TestWebSearch_DateWindowDropsOldAndMarksUndated: with freshness=day, a
// result from three days ago is dropped and counted, one from two hours ago is
// kept with its date, and an undated one is kept and marked (RFC HK D3).
func TestWebSearch_DateWindowDropsOldAndMarksUndated(t *testing.T) {
	srv, _ := hkServer(t, `{"results":[
		{"title":"Fresh","url":"https://a.ua/1","description":"d","page_age":"2026-11-29T10:00:00","profile":{"name":"A News"},"meta_url":{"hostname":"a.ua"}},
		{"title":"Old","url":"https://a.ua/2","description":"d","page_age":"2026-11-26T10:00:00"},
		{"title":"Undated","url":"https://a.ua/3","description":"d"}]}`)
	s := braveWS(t, srv.URL, "k")
	s.Now = func() time.Time { return hkFixedNow }
	text, isErr := hkRun(t, s, map[string]any{"query": "x", "vertical": "news", "freshness": "day"})
	if isErr {
		t.Fatal(text)
	}
	want := "[1] Fresh — https://a.ua/1\n   d\n   2026-11-29 10:00 UTC · A News (a.ua)\n" +
		"[2] Undated — https://a.ua/3\n   d\n   date unknown\n" +
		"1 results outside the date window dropped"
	if text != want {
		t.Errorf("got:\n%s\nwant:\n%s", text, want)
	}
}

// TestWebSearch_DomainListsFilterEveryProvider: results off the include list
// or on the exclude list are dropped, pushed down or not.
func TestWebSearch_DomainListsFilterEveryProvider(t *testing.T) {
	var seenQ string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQ = r.URL.Query().Get("q")
		fmt.Fprint(w, `{"web":{"results":[
			{"title":"In","url":"https://news.example.ua/a","description":"d"},
			{"title":"Out","url":"https://other.com/b","description":"d"},
			{"title":"Excluded","url":"https://spam.example.ua/c","description":"d"}]}}`)
	}))
	defer srv.Close()
	text, _ := hkRun(t, braveWS(t, srv.URL, "k"), map[string]any{
		"query": "x", "include_domains": []string{"example.ua"}, "exclude_domains": []string{"spam.example.ua"}})
	if seenQ != "x site:example.ua -site:spam.example.ua" {
		t.Errorf("q = %q, want the domains pushed down", seenQ)
	}
	if !strings.Contains(text, "[1] In") || strings.Contains(text, "Out") || strings.Contains(text, "Excluded") {
		t.Errorf("filtered output wrong:\n%s", text)
	}
}

// TestWebSearch_ProvidersNarrowTheCascade: a per-call providers list pins the
// answer to the named provider (RFC HK D5).
func TestWebSearch_ProvidersNarrowTheCascade(t *testing.T) {
	brave, bh := hkServer(t, `{"web":{"results":[{"title":"B","url":"https://b.ua/","description":"d"}]}}`)
	searx, _ := hkServer(t, `{"results":[{"title":"S","url":"https://s.ua/","content":"c"}]}`)
	text, isErr := hkRun(t, hkWS(t, brave.URL, searx.URL), map[string]any{"query": "x", "providers": []string{"searxng"}})
	if isErr || !strings.Contains(text, "[1] S") || bh.Load() != 0 {
		t.Errorf("got (%v) %q, brave hits %d", isErr, text, bh.Load())
	}
}

// TestWebSearch_JSONSameShapeAcrossFallover: Brave fails, SearXNG answers a
// news query; the JSON carries the same fields whichever provider answered,
// with null for an undated result and the partial signal (a cross-provider news fallover).
func TestWebSearch_JSONSameShapeAcrossFallover(t *testing.T) {
	brave := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer brave.Close()
	searx, _ := hkServer(t, `{"results":[
		{"title":"S1","url":"https://s.ua/1","content":"c","publishedDate":"2026-11-29T09:00:00","engines":["google news"]},
		{"title":"S2","url":"https://s.ua/2","content":"c"}],
		"unresponsive_engines":[["bing news","CAPTCHA"]]}`)
	text, isErr := hkRun(t, hkWS(t, brave.URL, searx.URL), map[string]any{
		"query": "x", "vertical": "news", "freshness": "day", "format": "json", "ui_language": "uk-UA"})
	if isErr {
		t.Fatal(text)
	}
	var got struct {
		Provider string `json:"provider"`
		Results  []struct {
			Title       string   `json:"title"`
			PublishedAt *string  `json:"published_at"`
			Engines     []string `json:"engines"`
		} `json:"results"`
		IgnoredOptions      []string `json:"ignored_options"`
		Partial             bool     `json:"partial"`
		UnresponsiveEngines []string `json:"unresponsive_engines"`
		PassedOver          []string `json:"passed_over"`
	}
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, text)
	}
	if got.Provider != "searxng" || len(got.Results) != 2 || got.PassedOver[0] != "brave" {
		t.Errorf("got %+v", got)
	}
	if got.Results[0].PublishedAt == nil || *got.Results[0].PublishedAt != "2026-11-29T09:00:00Z" || got.Results[1].PublishedAt != nil {
		t.Errorf("published_at = %v / %v", got.Results[0].PublishedAt, got.Results[1].PublishedAt)
	}
	if !got.Partial || got.UnresponsiveEngines[0] != "bing news" {
		t.Errorf("partial = %v %v", got.Partial, got.UnresponsiveEngines)
	}
	if len(got.IgnoredOptions) != 1 || got.IgnoredOptions[0] != "ui_language" {
		t.Errorf("ignored_options = %v, want [ui_language]", got.IgnoredOptions)
	}
}

// TestWebSearch_SnippetCutKeepsRunesWhole: a long Cyrillic snippet is cut on a
// character boundary, never mid-rune.
func TestWebSearch_SnippetCutKeepsRunesWhole(t *testing.T) {
	// One ASCII byte, then 2-byte runes: byte 256 falls inside a rune.
	long := "a" + strings.Repeat("ї", 300)
	srv, _ := hkServer(t, `{"web":{"results":[{"title":"T","url":"https://a.ua/","description":"`+long+`"}]}}`)
	text, _ := hkRun(t, braveWS(t, srv.URL, "k"), map[string]any{"query": "x"})
	if !utf8.ValidString(text) {
		t.Errorf("snippet cut split a rune: %q", text)
	}
	if !strings.Contains(text, "a"+strings.Repeat("ї", 127)+"…") {
		t.Errorf("want the 127 whole runes that fit, then the cut mark, got %q", text)
	}
}

// TestWebSearch_StrictNewsCountryReachesSerper: a strict news search for UA
// skips Brave (UA is not in its country list) and Tavily (its country works
// on general search only) without calling them, and Serper answers.
func TestWebSearch_StrictNewsCountryReachesSerper(t *testing.T) {
	brave, braveHits := hkServer(t, `{"results":[]}`)
	tavily, tavilyHits := hkServer(t, `{"results":[]}`)
	serper, serperHits := hkServer(t, `{"news":[{"title":"UA news","link":"https://news.example.ua/a","snippet":"s","date":"1 hour ago","source":"Example News"}]}`)
	reg, err := search.BuildRegistry([]search.ProviderSpec{
		{ID: "brave", Options: []search.Option{search.WithEndpoint(brave.URL)}},
		{ID: "tavily", Options: []search.Option{search.WithEndpoint(tavily.URL)}},
		{ID: "serper", Options: []search.Option{search.WithEndpoint(serper.URL + "/search")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := &WebSearch{
		Registry: reg,
		Resolver: search.NewResolver([]string{"brave", "tavily", "serper"}),
		HostKeys: map[string]string{"brave": "k", "tavily": "k", "serper": "k"},
		Now:      time.Now,
	}
	out, isErr := hkRun(t, s, map[string]any{
		"query": "x", "vertical": "news", "country": "UA", "freshness": "day",
		"options_mode": "strict", "format": "json",
	})
	if isErr {
		t.Fatalf("strict call failed: %s", out)
	}
	if braveHits.Load() != 0 || tavilyHits.Load() != 0 || serperHits.Load() != 1 {
		t.Errorf("hits brave=%d tavily=%d serper=%d, want 0/0/1", braveHits.Load(), tavilyHits.Load(), serperHits.Load())
	}
	var got struct {
		Provider string `json:"provider"`
		Results  []struct {
			Title       string  `json:"title"`
			PublishedAt *string `json:"published_at"`
			SourceName  string  `json:"source_name"`
		} `json:"results"`
		IgnoredOptions []string `json:"ignored_options"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("json: %v\n%s", err, out)
	}
	if got.Provider != "serper" || len(got.Results) != 1 || got.Results[0].PublishedAt == nil ||
		got.Results[0].SourceName != "Example News" || len(got.IgnoredOptions) != 0 {
		t.Errorf("outcome = %+v", got)
	}
}

// TestWebSearch_JSONCarriesProviderUsage: a provider's own cost report
// reaches the JSON output.
func TestWebSearch_JSONCarriesProviderUsage(t *testing.T) {
	tavily, _ := hkServer(t, `{"results":[{"title":"T","url":"https://a.example/x","content":"c"}],"usage":{"credits":2}}`)
	reg, err := search.BuildRegistry([]search.ProviderSpec{
		{ID: "tavily", Options: []search.Option{search.WithEndpoint(tavily.URL)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := &WebSearch{Registry: reg, Resolver: search.NewResolver([]string{"tavily"}), HostKeys: map[string]string{"tavily": "k"}}
	out, isErr := hkRun(t, s, map[string]any{"query": "x", "format": "json"})
	if isErr || !strings.Contains(out, `"usage":{"credits":2}`) {
		t.Errorf("isErr=%v out=%s, want usage credits 2", isErr, out)
	}
}

// TestWebSearch_RefusesBadProviderOptionsBeforeAnyQuery: a bad entry is
// refused before any provider is called, including one for a provider this
// call would never reach.
func TestWebSearch_RefusesBadProviderOptionsBeforeAnyQuery(t *testing.T) {
	brave, braveHits := hkServer(t, `{"web":{"results":[]}}`)
	searx, searxHits := hkServer(t, `{"results":[]}`)
	s := hkWS(t, brave.URL, searx.URL)
	for in, want := range map[string]string{
		`{"brave":{"goggle":"x"}}`:      "provider_options.brave",
		`{"tavily":{"search_depth":1}}`: "provider_options.tavily",
		`{"bing":{}}`:                   "not a search provider",
	} {
		var po map[string]any
		if err := json.Unmarshal([]byte(in), &po); err != nil {
			t.Fatal(err)
		}
		out, isErr := hkRun(t, s, map[string]any{"query": "x", "provider_options": po})
		if !isErr || !strings.Contains(out, want) {
			t.Errorf("%s: isErr=%v out=%q, want a refusal naming %q", in, isErr, out, want)
		}
	}
	if braveHits.Load()+searxHits.Load() != 0 {
		t.Errorf("providers called %d times, want 0", braveHits.Load()+searxHits.Load())
	}
}

// TestWebSearch_ProviderOptionsReachOnlyTheirProvider: on a brave → searxng
// fallover each provider gets its own entry and only that.
func TestWebSearch_ProviderOptionsReachOnlyTheirProvider(t *testing.T) {
	var braveURL, searxURL atomic.Value
	brave := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		braveURL.Store(r.URL.String())
		w.WriteHeader(500)
	}))
	t.Cleanup(brave.Close)
	searx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		searxURL.Store(r.URL.String())
		fmt.Fprint(w, `{"results":[{"title":"T","url":"https://a.example/x","content":"c"}]}`)
	}))
	t.Cleanup(searx.Close)
	s := hkWS(t, brave.URL, searx.URL)
	out, isErr := hkRun(t, s, map[string]any{"query": "x", "provider_options": map[string]any{
		"brave":   map[string]any{"goggles": []string{"https://g.example/a"}},
		"searxng": map[string]any{"engines": []string{"google news"}},
	}})
	if isErr || !strings.Contains(out, "a.example") {
		t.Fatalf("isErr=%v out=%s", isErr, out)
	}
	bu, _ := braveURL.Load().(string)
	su, _ := searxURL.Load().(string)
	if !strings.Contains(bu, "goggles=") || strings.Contains(bu, "engines=") {
		t.Errorf("brave request = %s, want goggles and no engines", bu)
	}
	if !strings.Contains(su, "engines=google+news") || strings.Contains(su, "goggles=") {
		t.Errorf("searxng request = %s, want engines and no goggles", su)
	}
}

// TestWebSearch_DefaultsApplyAndTheCallWins: a provider's defaults reach its
// request, the call's own value wins per field, and provider_options merge
// key by key.
func TestWebSearch_DefaultsApplyAndTheCallWins(t *testing.T) {
	var got atomic.Value
	searx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Store(r.URL.Query())
		fmt.Fprint(w, `{"results":[{"title":"T","url":"https://a.example/x","content":"c"}]}`)
	}))
	t.Cleanup(searx.Close)
	reg, err := search.BuildRegistry([]search.ProviderSpec{{ID: "searxng", BaseURL: searx.URL, Defaults: &search.Defaults{
		Language: "uk", SafeSearch: "off",
		ProviderOptions: map[string]any{"engines": []any{"google news"}, "categories": []any{"news"}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	s := &WebSearch{Registry: reg, Resolver: search.NewResolver([]string{"searxng"})}
	if _, isErr := hkRun(t, s, map[string]any{"query": "x", "language": "ru",
		"provider_options": map[string]any{"searxng": map[string]any{"engines": []string{"bing news"}}}}); isErr {
		t.Fatal("call failed")
	}
	v, _ := got.Load().(url.Values)
	for k, w := range map[string]string{"language": "ru", "safesearch": "0", "engines": "bing news", "categories": "news"} {
		if v.Get(k) != w {
			t.Errorf("%s = %q, want %q (all: %v)", k, v.Get(k), w, v)
		}
	}
}

// TestWebSearch_StrictChecksOnlyTheCallsOwnOptions: a default the provider
// cannot apply alongside this call's options is reported ignored, but strict
// does not skip the provider for it — strict covers what the call asked.
func TestWebSearch_StrictChecksOnlyTheCallsOwnOptions(t *testing.T) {
	tavily, hits := hkServer(t, `{"results":[{"title":"T","url":"https://a.example/x","content":"c"}]}`)
	reg, err := search.BuildRegistry([]search.ProviderSpec{{ID: "tavily",
		Options: []search.Option{search.WithEndpoint(tavily.URL)}, Defaults: &search.Defaults{Country: "UA"}}})
	if err != nil {
		t.Fatal(err)
	}
	s := &WebSearch{Registry: reg, Resolver: search.NewResolver([]string{"tavily"}), HostKeys: map[string]string{"tavily": "k"}}
	// Tavily's country works on general search only; this call asks for news.
	for _, mode := range []string{"strict", "best_effort"} {
		out, isErr := hkRun(t, s, map[string]any{"query": "x", "vertical": "news", "options_mode": mode})
		if isErr || !strings.Contains(out, "ignored options") || !strings.Contains(out, "country") {
			t.Errorf("%s: isErr=%v out=%s, want an answer listing country as ignored", mode, isErr, out)
		}
	}
	if hits.Load() != 2 {
		t.Errorf("tavily hits = %d, want 2", hits.Load())
	}
}
