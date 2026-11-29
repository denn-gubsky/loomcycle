package search

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const exaDefaultEndpoint = "https://api.exa.ai/search"

// exaDriver is the Exa neural-search driver. POST with the key in the x-api-key
// header + a JSON body {query, numResults, contents}. We request a short text
// snippet via contents.text so the normalized Snippet is populated; the snippet
// falls back to the first highlight when text is absent.
//
// The option names follow Exa's OpenAPI reference (docs.exa.ai
// reference/search, read 2026-11-29): category, userLocation,
// startPublishedDate / endPublishedDate, moderation, includeDomains /
// excludeDomains.
type exaDriver struct{ base }

// NewExa constructs the Exa driver.
func NewExa(opts ...Option) Provider {
	d := &exaDriver{}
	for _, o := range opts {
		o(&d.base)
	}
	return d
}

func (d *exaDriver) ID() string                  { return "exa" }
func (d *exaDriver) KeyEnvName() string          { return "EXA_API_KEY" }
func (d *exaDriver) Probe(context.Context) error { return nil }

// Honours: Exa filters by publication date natively, takes the domain lists
// as fields, has a news category, a country (userLocation) and a moderation
// flag. It has no language, no UI language, no paging, and no phrase search —
// quoting a neural query does not make it a phrase match.
//
// provider_options.exa.category changes that: it replaces the news category
// (a news search under another category is not one), company and people
// reject published dates, and people rejects excludeDomains.
func (d *exaDriver) Honours(q Query) map[QueryOption]Support {
	m := map[QueryOption]Support{
		OptVertical: Native, OptCountry: Native,
		OptFreshness: Native, OptPublishedRange: Native,
		OptSafeSearch:     Native,
		OptIncludeDomains: Native, OptExcludeDomains: Native,
	}
	o, _ := decodeExaOptions(q.ProviderOptions)
	if q.IsNews() && o.Category != "" && o.Category != "news" {
		m[OptVertical] = Unsupported
	}
	if o.Category == "company" || o.Category == "people" {
		m[OptFreshness], m[OptPublishedRange] = Unsupported, Unsupported
	}
	if o.Category == "people" {
		// Exa refuses the list; the circuit's post-filter still drops the hosts.
		m[OptExcludeDomains] = Approximated
	}
	return m
}

func (d *exaDriver) Search(ctx context.Context, q Query, apiKey string) (Results, error) {
	o, err := decodeExaOptions(q.ProviderOptions)
	if err != nil {
		return Results{}, fmt.Errorf("exa: provider_options: %w", err)
	}
	h := d.Honours(q)
	req := map[string]any{
		"query":      q.Text,
		"numResults": q.MaxResults,
		"contents":   o.contents(),
	}
	switch {
	case o.Category != "":
		req["category"] = o.Category
	case q.IsNews():
		req["category"] = "news"
	}
	if o.Type != "" {
		req["type"] = o.Type
	}
	if q.Country != "" && q.Country != "ALL" {
		req["userLocation"] = q.Country
	}
	from, to, ok := q.Window(time.Now())
	ok = ok && h[OptPublishedRange] != Unsupported // company and people refuse dates
	if ok && !from.IsZero() {
		req["startPublishedDate"] = from.UTC().Format(time.RFC3339)
	}
	if ok && !to.IsZero() {
		req["endPublishedDate"] = to.UTC().Format(time.RFC3339)
	}
	if q.SafeSearch == SafeSearchModerate || q.SafeSearch == SafeSearchStrict {
		req["moderation"] = true
	}
	if len(q.IncludeDomains) > 0 {
		req["includeDomains"] = q.IncludeDomains
	}
	if len(q.ExcludeDomains) > 0 && h[OptExcludeDomains] == Native {
		req["excludeDomains"] = q.ExcludeDomains
	}
	reqBody, _ := json.Marshal(req)
	body, status, err := d.doJSON(ctx, "POST",
		firstNonEmpty(d.endpoint, exaDefaultEndpoint),
		map[string]string{"x-api-key": apiKey, "Content-Type": "application/json"},
		bytes.NewReader(reqBody))
	if err != nil {
		return Results{}, err
	}
	if status != 200 {
		return Results{}, fmt.Errorf("exa: status %d: %s", status, truncate(body))
	}
	var parsed struct {
		Results []struct {
			Title         string   `json:"title"`
			URL           string   `json:"url"`
			Text          string   `json:"text"`
			Highlights    []string `json:"highlights"`
			PublishedDate string   `json:"publishedDate"`
			Author        *string  `json:"author"`
			Image         string   `json:"image"`
		} `json:"results"`
		CostDollars *struct {
			Total *float64 `json:"total"`
		} `json:"costDollars"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return Results{}, fmt.Errorf("exa: parse: %w", err)
	}
	out := make([]Result, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		snippet := strings.TrimSpace(r.Text)
		extra := r.Highlights
		if snippet == "" && len(extra) > 0 {
			snippet, extra = strings.TrimSpace(extra[0]), extra[1:]
		}
		res := Result{
			Title: r.Title, URL: r.URL, Snippet: snippet,
			PublishedAt: parseTime(r.PublishedDate), SourceHost: hostOf(r.URL),
			ExtraSnippets: extra, Thumbnail: r.Image,
		}
		if r.Author != nil {
			res.Author = *r.Author
		}
		out = append(out, res)
	}
	res := Results{Provider: "exa", Results: out, Raw: body}
	if parsed.CostDollars != nil && parsed.CostDollars.Total != nil {
		res.Usage = &Usage{CostDollars: parsed.CostDollars.Total}
	}
	return res, nil
}

// exaOptions is provider_options.exa (RFC HK §3.4), in Exa's own field names.
type exaOptions struct {
	Type        string       `json:"type"`
	Category    string       `json:"category"`
	Contents    *exaContents `json:"contents"`
	MaxAgeHours *int         `json:"maxAgeHours"`
}

type exaContents struct {
	Highlights *bool `json:"highlights"`
	Text       *struct {
		MaxCharacters *int `json:"maxCharacters"`
	} `json:"text"`
}

// exaDefaultTextChars is the text excerpt the driver asks for: enough for a
// snippet, which the tool caps anyway.
const exaDefaultTextChars = 300

func decodeExaOptions(raw json.RawMessage) (exaOptions, error) {
	var o exaOptions
	if err := decodeOptions(raw, &o); err != nil {
		return o, err
	}
	if err := oneOf("type", o.Type, "auto", "fast", "instant", "lite", "deep-lite", "deep"); err != nil {
		return o, err
	}
	if err := oneOf("category", o.Category, "company", "publication", "news", "personal site", "financial report", "people"); err != nil {
		return o, err
	}
	if o.Contents != nil && o.Contents.Text != nil {
		if err := intRange("contents.text.maxCharacters", o.Contents.Text.MaxCharacters, 1, 2000); err != nil {
			return o, err
		}
	}
	return o, intRange("maxAgeHours", o.MaxAgeHours, -1, 720)
}

// contents is the request's contents object: a text excerpt always (the
// snippet), highlights and a cache age when asked.
func (o exaOptions) contents() map[string]any {
	chars := exaDefaultTextChars
	c := map[string]any{}
	if o.Contents != nil {
		if o.Contents.Text != nil && o.Contents.Text.MaxCharacters != nil {
			chars = *o.Contents.Text.MaxCharacters
		}
		if o.Contents.Highlights != nil && *o.Contents.Highlights {
			c["highlights"] = true
		}
	}
	c["text"] = map[string]any{"maxCharacters": chars}
	if o.MaxAgeHours != nil {
		c["maxAgeHours"] = *o.MaxAgeHours
	}
	return c
}
