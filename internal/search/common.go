package search

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// CommonOptions is the provider-neutral options as a caller writes them: the
// WebSearch input fields past query and max_results (RFC HK §3.1). Query
// validates them and builds the typed Query; an operator's Defaults go
// through the same code, so a default and a call value are checked alike.
type CommonOptions struct {
	Vertical        string   `json:"vertical"`
	Country         string   `json:"country"`
	Language        string   `json:"language"`
	UILanguage      string   `json:"ui_language"`
	Freshness       string   `json:"freshness"`
	PublishedAfter  string   `json:"published_after"`
	PublishedBefore string   `json:"published_before"`
	Page            int      `json:"page"`
	SafeSearch      string   `json:"safesearch"`
	IncludeDomains  []string `json:"include_domains"`
	ExcludeDomains  []string `json:"exclude_domains"`
	Exact           bool     `json:"exact"`
}

const (
	maxDomainsPerList = 50
	maxSearchPage     = 100
)

var (
	countryRe = regexp.MustCompile(`^[A-Za-z]{2}$`)
	// A language tag: a 2–3 letter language, an optional script or region
	// subtag ("uk", "pt-br", "uk-UA", "zh-hans").
	languageRe = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})?$`)
	// A hostname of at least two labels. No scheme, port, path, wildcard, space
	// or operator character, so a domain pushed down into a query as site:<d>
	// cannot add search syntax of its own.
	domainLabel = `[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?`
	domainRe    = regexp.MustCompile(`^` + domainLabel + `(\.` + domainLabel + `)+$`)
)

// Query validates the options and builds the search.Query. max is the
// already-clamped result count. Errors are phrased for the model: they name
// the field and say what it takes.
func (a CommonOptions) Query(text string, max int) (Query, error) {
	q := Query{Text: text, MaxResults: max, Exact: a.Exact}

	switch a.Vertical {
	case "", "web":
	case "news":
		q.Vertical = VerticalNews
	default:
		return Query{}, fmt.Errorf("vertical must be web or news, not %q", a.Vertical)
	}

	if c := strings.TrimSpace(a.Country); c != "" {
		if !strings.EqualFold(c, "ALL") && !countryRe.MatchString(c) {
			return Query{}, fmt.Errorf("country must be a two-letter ISO 3166-1 code (UA, DE) or ALL, not %q", a.Country)
		}
		q.Country = strings.ToUpper(c)
	}
	for _, f := range []struct {
		name string
		in   string
		out  *string
	}{{"language", a.Language, &q.Language}, {"ui_language", a.UILanguage, &q.UILanguage}} {
		v := strings.TrimSpace(f.in)
		if v == "" {
			continue
		}
		if !languageRe.MatchString(v) {
			return Query{}, fmt.Errorf("%s must be a language code such as uk, pt-br or uk-UA, not %q", f.name, f.in)
		}
		*f.out = v
	}

	switch Freshness(a.Freshness) {
	case "":
	case FreshnessDay, FreshnessWeek, FreshnessMonth, FreshnessYear:
		q.Freshness = Freshness(a.Freshness)
	default:
		return Query{}, fmt.Errorf("freshness must be day, week, month or year, not %q", a.Freshness)
	}
	if a.PublishedAfter != "" || a.PublishedBefore != "" {
		if q.Freshness != "" {
			return Query{}, fmt.Errorf("give freshness or published_after/published_before, not both")
		}
		var err error
		if q.PublishedAfter, err = parseSearchTime("published_after", a.PublishedAfter, false); err != nil {
			return Query{}, err
		}
		if q.PublishedBefore, err = parseSearchTime("published_before", a.PublishedBefore, true); err != nil {
			return Query{}, err
		}
		if !q.PublishedAfter.IsZero() && !q.PublishedBefore.IsZero() && !q.PublishedAfter.Before(q.PublishedBefore) {
			return Query{}, fmt.Errorf("published_after must be before published_before")
		}
	}

	if a.Page < 0 || a.Page > maxSearchPage {
		return Query{}, fmt.Errorf("page must be between 1 and %d, not %d", maxSearchPage, a.Page)
	}
	q.Page = a.Page

	switch SafeSearch(a.SafeSearch) {
	case "":
	case SafeSearchOff, SafeSearchModerate, SafeSearchStrict:
		q.SafeSearch = SafeSearch(a.SafeSearch)
	default:
		return Query{}, fmt.Errorf("safesearch must be off, moderate or strict, not %q", a.SafeSearch)
	}

	var err error
	if q.IncludeDomains, err = cleanDomains("include_domains", a.IncludeDomains); err != nil {
		return Query{}, err
	}
	if q.ExcludeDomains, err = cleanDomains("exclude_domains", a.ExcludeDomains); err != nil {
		return Query{}, err
	}
	return q, nil
}

// parseSearchTime reads an RFC 3339 date-time or a bare date. A bare date as an
// upper bound means the end of that day, so published_before=2026-11-28 keeps
// results published on the 28th.
func parseSearchTime(field, s string, upper bool) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s must be a date (2026-11-28) or an RFC 3339 date-time, not %q", field, s)
	}
	if upper {
		t = t.Add(24 * time.Hour)
	}
	return t, nil
}

// cleanDomains lower-cases, de-duplicates and validates a domain list.
func cleanDomains(field string, in []string) ([]string, error) {
	if len(in) > maxDomainsPerList {
		return nil, fmt.Errorf("%s takes at most %d domains, not %d", field, maxDomainsPerList, len(in))
	}
	var out []string
	seen := map[string]bool{}
	for _, d := range in {
		d = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")
		if d == "" || seen[d] {
			continue
		}
		if len(d) > 253 || !domainRe.MatchString(d) {
			return nil, fmt.Errorf("%s: %q is not a hostname (give example.ua, without scheme, path or wildcard)", field, d)
		}
		seen[d] = true
		out = append(out, d)
	}
	return out, nil
}

// Defaults is an operator's default options for one provider
// (search_providers.<id>.defaults, RFC HK §3.7). It takes the common options
// that make sense as a standing setting — not a page, an absolute date range
// or a phrase flag — and this provider's provider_options.
type Defaults struct {
	Vertical        string         `yaml:"vertical" json:"vertical,omitempty"`
	Country         string         `yaml:"country" json:"country,omitempty"`
	Language        string         `yaml:"language" json:"language,omitempty"`
	UILanguage      string         `yaml:"ui_language" json:"ui_language,omitempty"`
	Freshness       string         `yaml:"freshness" json:"freshness,omitempty"`
	SafeSearch      string         `yaml:"safesearch" json:"safesearch,omitempty"`
	IncludeDomains  []string       `yaml:"include_domains" json:"include_domains,omitempty"`
	ExcludeDomains  []string       `yaml:"exclude_domains" json:"exclude_domains,omitempty"`
	ProviderOptions map[string]any `yaml:"provider_options" json:"provider_options,omitempty"`
}

// Under fills the fields the call left unset from d: the call's value wins
// per field. The date window is one field — a call that sets freshness or
// either published bound replaces a default freshness whole.
func (d *Defaults) Under(c CommonOptions) CommonOptions {
	if d == nil {
		return c
	}
	fill := func(v *string, def string) {
		if *v == "" {
			*v = def
		}
	}
	fill(&c.Vertical, d.Vertical)
	fill(&c.Country, d.Country)
	fill(&c.Language, d.Language)
	fill(&c.UILanguage, d.UILanguage)
	fill(&c.SafeSearch, d.SafeSearch)
	if c.Freshness == "" && c.PublishedAfter == "" && c.PublishedBefore == "" {
		c.Freshness = d.Freshness
	}
	if c.IncludeDomains == nil {
		c.IncludeDomains = d.IncludeDomains
	}
	if c.ExcludeDomains == nil {
		c.ExcludeDomains = d.ExcludeDomains
	}
	return c
}

// ProviderOptionsUnder is the call's provider_options entry over d's: a key
// the call sets replaces the default's, the rest are kept. call is already
// validated; the result is validated again by the caller's driver.
func (d *Defaults) ProviderOptionsUnder(call json.RawMessage) (json.RawMessage, error) {
	if d == nil || len(d.ProviderOptions) == 0 {
		return call, nil
	}
	merged := map[string]any{}
	for k, v := range d.ProviderOptions {
		merged[k] = v
	}
	if len(call) > 0 && string(call) != "null" {
		var over map[string]any
		if err := json.Unmarshal(call, &over); err != nil {
			return nil, err
		}
		for k, v := range over {
			merged[k] = v
		}
	}
	return json.Marshal(merged)
}

// ValidateDefaults checks an operator's defaults for provider p at config
// load: each field as a call value would be, the provider_options against p's
// allowlist, and every option the defaults set must be one p can apply — a
// default the provider would ignore is a config error, never a silent one.
func ValidateDefaults(p Provider, d *Defaults) error {
	if d == nil {
		return nil
	}
	q, err := d.Under(CommonOptions{}).Query("defaults", 1)
	if err != nil {
		return err
	}
	if q.ProviderOptions, err = d.ProviderOptionsUnder(nil); err != nil {
		return fmt.Errorf("provider_options: %w", err)
	}
	if err := ValidateProviderOptions(p.ID(), q.ProviderOptions); err != nil {
		return fmt.Errorf("provider_options: %w", err)
	}
	h := p.Honours(q)
	var lacks []string
	for _, o := range q.Requested() {
		if h[o] == Unsupported {
			lacks = append(lacks, string(o))
		}
	}
	if len(lacks) > 0 {
		sort.Strings(lacks)
		return fmt.Errorf("%s cannot apply %s", p.ID(), strings.Join(lacks, ", "))
	}
	return nil
}
