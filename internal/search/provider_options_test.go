package search

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestValidateProviderOptions_RefusesWhatIsNotAllowlisted: an unknown key, a
// wrong type, an out-of-range value or an unknown provider is refused, and the
// message names what was wrong.
func TestValidateProviderOptions_RefusesWhatIsNotAllowlisted(t *testing.T) {
	cases := []struct {
		id, raw, want string
	}{
		{"brave", `{"country_override":"UA"}`, "country_override"},
		{"brave", `{"extra_snippets":"yes"}`, "extra_snippets"},
		{"brave", `{"goggles":["http://g.example/x"]}`, "https"},
		{"brave", `{"goggles":["a","b","c","d"]}`, "at most 3"},
		{"brave", `{"goggles":["` + strings.Repeat("x", 4097) + `"]}`, "inline goggle"},
		{"brave", `{"result_filter":["images"]}`, "result_filter"},
		{"brave", `{"units":"si"}`, "units"},
		{"searxng", `{"engines":["google,bing"]}`, "engine name"},
		{"searxng", `{"engines":[` + strings.TrimSuffix(strings.Repeat(`"e",`, 21), ",") + `]}`, "at most 20"},
		{"searxng", `{"categories":["porn"]}`, "categories"},
		{"serper", `{"location":"Kyiv\nX-Injected: 1"}`, "control character"},
		{"serper", `{"location":"` + strings.Repeat("k", 201) + `"}`, "at most 200"},
		{"exa", `{"type":"neural"}`, "type"},
		{"exa", `{"category":"tweet"}`, "category"},
		{"exa", `{"contents":{"text":{"maxCharacters":0}}}`, "maxCharacters"},
		{"exa", `{"contents":{"summary":true}}`, "summary"},
		{"exa", `{"maxAgeHours":721}`, "maxAgeHours"},
		{"tavily", `{"search_depth":"deep"}`, "search_depth"},
		{"tavily", `{"chunks_per_source":4}`, "chunks_per_source"},
		{"tavily", `{"include_raw_content":"html"}`, "include_raw_content"},
		{"tavily", `{"include_domains_mode":"prefer"}`, "include_domains_mode"},
		{"tavily", `{} {}`, "trailing"},
		{"bing", `{}`, "not a search provider"},
	}
	for _, tc := range cases {
		err := ValidateProviderOptions(tc.id, json.RawMessage(tc.raw))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %s: err = %v, want one naming %q", tc.id, tc.raw, err, tc.want)
		}
	}
	valid := map[string]string{
		"brave":   `{"extra_snippets":true,"spellcheck":false,"goggles":["https://g.example/ua.goggle","! name: inline\n$boost=3,site=example.ua"],"result_filter":["web","news"],"units":"metric","text_decorations":false}`,
		"searxng": `{"engines":["google news","bing news"],"categories":["news"]}`,
		"serper":  `{"location":"Kyiv, Ukraine","autocorrect":false}`,
		"exa":     `{"type":"auto","category":"news","contents":{"highlights":true,"text":{"maxCharacters":500}},"maxAgeHours":24}`,
		"tavily":  `{"search_depth":"advanced","chunks_per_source":2,"include_raw_content":"text","max_age_hours":-1}`,
	}
	for id, raw := range valid {
		if err := ValidateProviderOptions(id, json.RawMessage(raw)); err != nil {
			t.Errorf("%s valid options refused: %v", id, err)
		}
	}
}

// TestBrave_ProviderOptionsReachTheRequest: goggles go as repeated
// parameters, and the web-only options stay off a news request.
func TestBrave_ProviderOptionsReachTheRequest(t *testing.T) {
	opts := json.RawMessage(`{"extra_snippets":true,"goggles":["https://g.example/a","https://g.example/b"],"result_filter":["web"],"units":"metric"}`)
	for _, news := range []bool{false, true} {
		c := &captured{}
		srv := serve(t, 200, `{}`, c)
		q := Query{Text: "x", MaxResults: 5, ProviderOptions: opts}
		if news {
			q.Vertical = VerticalNews
		}
		if _, err := NewBrave(WithEndpoint(srv.URL)).Search(context.Background(), q, "K"); err != nil {
			t.Fatal(err)
		}
		v := mustQuery(t, c.rawURL)
		if v.Get("extra_snippets") != "true" || !reflect.DeepEqual(v["goggles"], []string{"https://g.example/a", "https://g.example/b"}) {
			t.Errorf("news=%v: extra_snippets/goggles = %v", news, v)
		}
		if gotWebOnly := v.Has("result_filter") || v.Has("units"); gotWebOnly == news {
			t.Errorf("news=%v: result_filter/units sent = %v", news, gotWebOnly)
		}
	}
}

// TestSearXNG_EnginesAndCategories: engines are sent as SearXNG's list, and
// categories replace the news category — a news search whose categories leave
// news out is not one, and Honours says so.
func TestSearXNG_EnginesAndCategories(t *testing.T) {
	c := &captured{}
	srv := serve(t, 200, `{"results":[]}`, c)
	q := Query{Text: "x", MaxResults: 5, Vertical: VerticalNews,
		ProviderOptions: json.RawMessage(`{"engines":["google news","bing news"],"categories":["general"]}`)}
	p := NewSearXNG(srv.URL)
	if h := p.Honours(q); h[OptVertical] != Unsupported {
		t.Errorf("news under categories=general = %v, want Unsupported", h[OptVertical])
	}
	if _, err := p.Search(context.Background(), q, ""); err != nil {
		t.Fatal(err)
	}
	v := mustQuery(t, c.rawURL)
	if v.Get("engines") != "google news,bing news" || v.Get("categories") != "general" {
		t.Errorf("engines=%q categories=%q", v.Get("engines"), v.Get("categories"))
	}
}

// TestSerper_ProviderOptionsReachTheRequest: location and autocorrect go in the body.
func TestSerper_ProviderOptionsReachTheRequest(t *testing.T) {
	c := &captured{}
	srv := serve(t, 200, `{}`, c)
	q := Query{Text: "x", MaxResults: 5, ProviderOptions: json.RawMessage(`{"location":"Kyiv, Ukraine","autocorrect":false}`)}
	if _, err := NewSerper(WithEndpoint(srv.URL)).Search(context.Background(), q, "K"); err != nil {
		t.Fatal(err)
	}
	checkFields(t, "serper", decodeBody(t, c), map[string]any{"location": "Kyiv, Ukraine", "autocorrect": false})
}

// TestExa_CategoryChangesWhatIsHonoured: the people category refuses dates and
// excludeDomains, so they are neither claimed nor sent (the circuit's
// post-filter still drops excluded hosts); the contents options are sent.
func TestExa_CategoryChangesWhatIsHonoured(t *testing.T) {
	c := &captured{}
	srv := serve(t, 200, `{"results":[]}`, c)
	q := Query{
		Text: "x", MaxResults: 5, Freshness: FreshnessWeek, ExcludeDomains: []string{"b.example"},
		ProviderOptions: json.RawMessage(`{"type":"auto","category":"people","contents":{"highlights":true,"text":{"maxCharacters":500}},"maxAgeHours":24}`),
	}
	p := NewExa(WithEndpoint(srv.URL))
	h := p.Honours(q)
	if h[OptFreshness] != Unsupported || h[OptExcludeDomains] != Approximated {
		t.Errorf("Honours = %v", h)
	}
	if _, err := p.Search(context.Background(), q, "K"); err != nil {
		t.Fatal(err)
	}
	body := decodeBody(t, c)
	for _, k := range []string{"startPublishedDate", "excludeDomains"} {
		if _, ok := body[k]; ok {
			t.Errorf("%s sent under category people", k)
		}
	}
	checkFields(t, "exa", body, map[string]any{
		"type": "auto", "category": "people",
		"contents": map[string]any{"highlights": true, "text": map[string]any{"maxCharacters": 500.0}, "maxAgeHours": 24.0},
	})
}

// TestTavily_OptionsReachRequestAndRawContentIsTheSnippet: the options are
// sent, raw content asked for replaces the snippet, and a fast depth (which
// has no safe search) neither claims nor sends safe_search.
func TestTavily_OptionsReachRequestAndRawContentIsTheSnippet(t *testing.T) {
	c := &captured{}
	srv := serve(t, 200, `{"results":[{"title":"T","url":"https://a.example/x","content":"short","raw_content":"the full page text"}]}`, c)
	q := Query{Text: "x", MaxResults: 5, SafeSearch: SafeSearchStrict,
		ProviderOptions: json.RawMessage(`{"search_depth":"fast","chunks_per_source":2,"include_raw_content":"text","max_age_hours":12}`)}
	p := NewTavily(WithEndpoint(srv.URL))
	if h := p.Honours(q); h[OptSafeSearch] != Unsupported {
		t.Errorf("safesearch at depth fast = %v, want Unsupported", h[OptSafeSearch])
	}
	res, err := p.Search(context.Background(), q, "K")
	if err != nil {
		t.Fatal(err)
	}
	body := decodeBody(t, c)
	checkFields(t, "tavily", body, map[string]any{
		"search_depth": "fast", "chunks_per_source": 2.0, "include_raw_content": "text", "max_age_hours": 12.0,
	})
	if _, ok := body["safe_search"]; ok {
		t.Error("safe_search sent at depth fast")
	}
	if res.Results[0].Snippet != "the full page text" {
		t.Errorf("snippet = %q, want the raw content", res.Results[0].Snippet)
	}
}

// TestProviderOptions_AbsentLeavesTheRequestAlone: no provider_options sends
// what P2 sent (the plain-query bodies are asserted in options_p2_test.go;
// this covers a narrowed query).
func TestProviderOptions_AbsentLeavesTheRequestAlone(t *testing.T) {
	c := &captured{}
	srv := serve(t, 200, `{}`, c)
	q := Query{Text: "x", MaxResults: 5, Vertical: VerticalNews, PublishedAfter: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)}
	if _, err := NewExa(WithEndpoint(srv.URL)).Search(context.Background(), q, "K"); err != nil {
		t.Fatal(err)
	}
	body := decodeBody(t, c)
	if _, ok := body["type"]; ok {
		t.Error("type sent with no provider_options")
	}
	checkFields(t, "exa", body, map[string]any{"contents": map[string]any{"text": map[string]any{"maxCharacters": 300.0}}})
}
