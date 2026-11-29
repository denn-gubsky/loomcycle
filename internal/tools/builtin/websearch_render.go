package builtin

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/search"
)

const (
	maxMetaLineChars     = 160  // the date · source line under a text result
	maxJSONSnippetChars  = 1024 // a snippet in format=json
	maxExtraSnippets     = 5
	maxExtraSnippetChars = 256
)

// searchOutcome is what one served call renders: the results that survived
// the post-filters, plus what the caller should know about how they were got.
type searchOutcome struct {
	provider      string
	results       []search.Result
	max           int
	ignored       []string // requested options the serving provider could not apply
	partial       bool
	unresponsive  []string
	moreAvailable *bool
	dropped       int // results outside the date window, across every provider tried
	passedOver    []string
	window        bool // a date window was asked, so an undated result is marked
	usage         *search.Usage
}

// renderText is the numbered list the model has always seen. RFC HK adds a
// line under a result when the provider said when it was published or which
// site published it, and footer lines for what the caller must not miss: the
// options that were ignored, a partial answer, results the window dropped.
// stripHTML handles Brave's <strong> highlight tags (a no-op on the other
// providers' plain text).
func (o searchOutcome) renderText() string {
	var b strings.Builder
	rendered := 0
	for _, r := range o.results {
		if rendered >= o.max {
			break
		}
		title := stripHTML(r.Title)
		// capChars cuts on a rune boundary: a byte cut split Cyrillic and
		// other multi-byte snippets mid-character.
		desc := capChars(stripHTML(r.Snippet), maxSnippetChars)
		rendered++
		fmt.Fprintf(&b, "[%d] %s — %s\n   %s\n", rendered, title, r.URL, desc)
		if meta := resultMetaLine(r, o.window); meta != "" {
			fmt.Fprintf(&b, "   %s\n", meta)
		}
	}
	if len(o.ignored) > 0 {
		fmt.Fprintf(&b, "ignored options (%s cannot apply them): %s\n", o.provider, strings.Join(o.ignored, ", "))
	}
	if o.partial {
		fmt.Fprintf(&b, "partial answer: engines that did not respond: %s\n", strings.Join(o.unresponsive, ", "))
	}
	if o.dropped > 0 {
		fmt.Fprintf(&b, "%d results outside the date window dropped\n", o.dropped)
	}
	return strings.TrimRight(b.String(), "\n")
}

// resultMetaLine is "2026-11-29 07:40 UTC · Example News (example.ua)", or the
// parts of it the provider gave. The site appears only when the provider names
// it: the host alone is already in the URL. Empty when there is nothing to add
// — so a provider that returns no dates or names renders as it always did.
func resultMetaLine(r search.Result, window bool) string {
	var parts []string
	switch {
	case r.PublishedAt != nil:
		parts = append(parts, r.PublishedAt.UTC().Format("2006-01-02 15:04 UTC"))
	case r.Age != "":
		parts = append(parts, stripHTML(r.Age))
	case window:
		parts = append(parts, "date unknown")
	}
	if name := stripHTML(r.SourceName); name != "" {
		if r.SourceHost != "" {
			name += " (" + r.SourceHost + ")"
		}
		parts = append(parts, name)
	}
	return capChars(strings.Join(parts, " · "), maxMetaLineChars)
}

// searchJSON is the format=json body (RFC HK §3.6), for code that wants data.
type searchJSON struct {
	Provider            string           `json:"provider,omitempty"`
	Results             []searchJSONItem `json:"results"`
	IgnoredOptions      []string         `json:"ignored_options,omitempty"`
	Partial             bool             `json:"partial,omitempty"`
	UnresponsiveEngines []string         `json:"unresponsive_engines,omitempty"`
	MoreAvailable       *bool            `json:"more_results_available,omitempty"`
	DroppedOutOfWindow  int              `json:"dropped_out_of_window,omitempty"`
	PassedOver          []string         `json:"passed_over,omitempty"`
	Usage               *searchJSONUsage `json:"usage,omitempty"`
}

type searchJSONItem struct {
	Title         string   `json:"title"`
	URL           string   `json:"url"`
	Snippet       string   `json:"snippet"`
	PublishedAt   *string  `json:"published_at"` // null = undated (RFC HK D3)
	Age           string   `json:"age,omitempty"`
	SourceName    string   `json:"source_name,omitempty"`
	SourceHost    string   `json:"source_host,omitempty"`
	Language      string   `json:"language,omitempty"`
	ExtraSnippets []string `json:"extra_snippets,omitempty"`
	Engines       []string `json:"engines,omitempty"`
	Score         *float64 `json:"score,omitempty"`
	Author        string   `json:"author,omitempty"`
	Thumbnail     string   `json:"thumbnail,omitempty"`
}

func (o searchOutcome) renderJSON() string {
	body := searchJSON{
		Provider:            o.provider,
		Results:             []searchJSONItem{},
		IgnoredOptions:      o.ignored,
		Partial:             o.partial,
		UnresponsiveEngines: o.unresponsive,
		MoreAvailable:       o.moreAvailable,
		Usage:               jsonUsage(o.usage),
		DroppedOutOfWindow:  o.dropped,
		PassedOver:          o.passedOver,
	}
	for i, r := range o.results {
		if i >= o.max {
			break
		}
		item := searchJSONItem{
			Title:      stripHTML(r.Title),
			URL:        r.URL,
			Snippet:    capChars(stripHTML(r.Snippet), maxJSONSnippetChars),
			Age:        r.Age,
			SourceName: stripHTML(r.SourceName),
			SourceHost: r.SourceHost,
			Language:   r.Language,
			Engines:    r.Engines,
			Score:      r.Score,
			Author:     r.Author,
			Thumbnail:  r.Thumbnail,
		}
		if r.PublishedAt != nil {
			ts := r.PublishedAt.UTC().Format(time.RFC3339)
			item.PublishedAt = &ts
		}
		for j, x := range r.ExtraSnippets {
			if j >= maxExtraSnippets {
				break
			}
			item.ExtraSnippets = append(item.ExtraSnippets, capChars(stripHTML(x), maxExtraSnippetChars))
		}
		body.Results = append(body.Results, item)
	}
	out, err := json.Marshal(body)
	if err != nil { // unreachable: every field is a plain value
		return `{"results":[]}`
	}
	return string(out)
}

// capChars cuts s to at most n bytes, on a rune boundary, marking the cut.
func capChars(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

// searchJSONUsage is what the provider said the call cost (Exa, Tavily).
type searchJSONUsage struct {
	CostDollars *float64 `json:"cost_dollars,omitempty"`
	Credits     *float64 `json:"credits,omitempty"`
}

func jsonUsage(u *search.Usage) *searchJSONUsage {
	if u == nil {
		return nil
	}
	return &searchJSONUsage{CostDollars: u.CostDollars, Credits: u.Credits}
}
