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
func (d *exaDriver) Honours(Query) map[QueryOption]Support {
	return map[QueryOption]Support{
		OptVertical: Native, OptCountry: Native,
		OptFreshness: Native, OptPublishedRange: Native,
		OptSafeSearch:     Native,
		OptIncludeDomains: Native, OptExcludeDomains: Native,
	}
}

func (d *exaDriver) Search(ctx context.Context, q Query, apiKey string) (Results, error) {
	req := map[string]any{
		"query":      q.Text,
		"numResults": q.MaxResults,
		"contents":   map[string]any{"text": map[string]any{"maxCharacters": 300}},
	}
	if q.IsNews() {
		req["category"] = "news"
	}
	if q.Country != "" && q.Country != "ALL" {
		req["userLocation"] = q.Country
	}
	from, to, ok := q.Window(time.Now())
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
	if len(q.ExcludeDomains) > 0 {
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
