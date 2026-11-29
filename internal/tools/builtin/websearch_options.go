package builtin

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/search"
)

// RFC HK: the WebSearch inputs past query + max_results, and their validation.
// Everything here runs once, before the fallback circuit, so a malformed call is
// refused without spending a query on any provider. Drivers only ever see the
// typed search.Query this builds; no caller text reaches a provider as a raw
// parameter, header or URL.

// webSearchArgs is the decoded tool input.
type webSearchArgs struct {
	Query           string   `json:"query"`
	MaxResults      int      `json:"max_results"`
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
	Providers       []string `json:"providers"`
	OptionsMode     string   `json:"options_mode"`
	Format          string   `json:"format"`
	// ProviderOptions is keyed by provider id; each entry is checked against
	// that driver's allowlist (RFC HK P3).
	ProviderOptions map[string]json.RawMessage `json:"provider_options"`
}

const (
	optionsModeBestEffort = "best_effort"
	optionsModeStrict     = "strict"
	formatText            = "text"
	formatJSON            = "json"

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

// webSearchRequest is a validated call: the query for the drivers, plus the
// circuit's own settings.
type webSearchRequest struct {
	q         search.Query
	providers []string
	strict    bool
	json      bool
	// providerOptions is the validated provider_options, by provider id.
	providerOptions map[string]json.RawMessage
}

// buildSearchRequest validates the input and builds the search.Query. max is
// the already-clamped result count. Errors are phrased for the model: they name
// the field and say what it takes.
func buildSearchRequest(a webSearchArgs, max int) (webSearchRequest, error) {
	q := search.Query{Text: a.Query, MaxResults: max, Exact: a.Exact}

	switch a.Vertical {
	case "", "web":
	case "news":
		q.Vertical = search.VerticalNews
	default:
		return webSearchRequest{}, fmt.Errorf("vertical must be web or news, not %q", a.Vertical)
	}

	if c := strings.TrimSpace(a.Country); c != "" {
		if !strings.EqualFold(c, "ALL") && !countryRe.MatchString(c) {
			return webSearchRequest{}, fmt.Errorf("country must be a two-letter ISO 3166-1 code (UA, DE) or ALL, not %q", a.Country)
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
			return webSearchRequest{}, fmt.Errorf("%s must be a language code such as uk, pt-br or uk-UA, not %q", f.name, f.in)
		}
		*f.out = v
	}

	switch search.Freshness(a.Freshness) {
	case "":
	case search.FreshnessDay, search.FreshnessWeek, search.FreshnessMonth, search.FreshnessYear:
		q.Freshness = search.Freshness(a.Freshness)
	default:
		return webSearchRequest{}, fmt.Errorf("freshness must be day, week, month or year, not %q", a.Freshness)
	}
	if a.PublishedAfter != "" || a.PublishedBefore != "" {
		if q.Freshness != "" {
			return webSearchRequest{}, fmt.Errorf("give freshness or published_after/published_before, not both")
		}
		var err error
		if q.PublishedAfter, err = parseSearchTime("published_after", a.PublishedAfter, false); err != nil {
			return webSearchRequest{}, err
		}
		if q.PublishedBefore, err = parseSearchTime("published_before", a.PublishedBefore, true); err != nil {
			return webSearchRequest{}, err
		}
		if !q.PublishedAfter.IsZero() && !q.PublishedBefore.IsZero() && !q.PublishedAfter.Before(q.PublishedBefore) {
			return webSearchRequest{}, fmt.Errorf("published_after must be before published_before")
		}
	}

	if a.Page < 0 || a.Page > maxSearchPage {
		return webSearchRequest{}, fmt.Errorf("page must be between 1 and %d, not %d", maxSearchPage, a.Page)
	}
	q.Page = a.Page

	switch search.SafeSearch(a.SafeSearch) {
	case "":
	case search.SafeSearchOff, search.SafeSearchModerate, search.SafeSearchStrict:
		q.SafeSearch = search.SafeSearch(a.SafeSearch)
	default:
		return webSearchRequest{}, fmt.Errorf("safesearch must be off, moderate or strict, not %q", a.SafeSearch)
	}

	var err error
	if q.IncludeDomains, err = cleanDomains("include_domains", a.IncludeDomains); err != nil {
		return webSearchRequest{}, err
	}
	if q.ExcludeDomains, err = cleanDomains("exclude_domains", a.ExcludeDomains); err != nil {
		return webSearchRequest{}, err
	}

	req := webSearchRequest{q: q}
	switch a.OptionsMode {
	case "", optionsModeBestEffort:
	case optionsModeStrict:
		req.strict = true
	default:
		return webSearchRequest{}, fmt.Errorf("options_mode must be best_effort or strict, not %q", a.OptionsMode)
	}
	switch a.Format {
	case "", formatText:
	case formatJSON:
		req.json = true
	default:
		return webSearchRequest{}, fmt.Errorf("format must be text or json, not %q", a.Format)
	}
	// Every entry is checked, also for a provider outside this call's cascade,
	// so a typo surfaces now and not on some later fallover. Sorted so the
	// first error is the same on every call.
	ids := make([]string, 0, len(a.ProviderOptions))
	for id := range a.ProviderOptions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := search.ValidateProviderOptions(id, a.ProviderOptions[id]); err != nil {
			return webSearchRequest{}, fmt.Errorf("provider_options.%s: %v", id, err)
		}
	}
	req.providerOptions = a.ProviderOptions
	seen := map[string]bool{}
	for _, id := range a.Providers {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		req.providers = append(req.providers, id)
	}
	return req, nil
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

// narrowCascade applies the per-call providers list (RFC HK D5): it may only
// narrow the effective cascade, never widen it, and it sets the order.
func narrowCascade(cascade, asked []string) ([]string, error) {
	if len(asked) == 0 {
		return cascade, nil
	}
	in := make(map[string]bool, len(cascade))
	for _, id := range cascade {
		in[id] = true
	}
	for _, id := range asked {
		if !in[id] {
			return nil, fmt.Errorf("providers: %q is not a search provider this agent may use (it may use %s)", id, strings.Join(cascade, ", "))
		}
	}
	return asked, nil
}

// domainMatches reports whether host is d or a subdomain of it.
func domainMatches(host, d string) bool {
	return host == d || strings.HasSuffix(host, "."+d)
}

// filterSearchDomains applies include_domains / exclude_domains to the
// normalized results. It runs for every provider, whether or not the provider
// took the lists itself, which is what makes a list that was not pushed down
// still honoured.
func filterSearchDomains(in []search.Result, include, exclude []string) []search.Result {
	if len(include) == 0 && len(exclude) == 0 {
		return in
	}
	out := make([]search.Result, 0, len(in))
	for _, r := range in {
		host := strings.TrimSuffix(strings.ToLower(hostOfURL(r.URL)), ".")
		if len(include) > 0 && !anyDomainMatches(host, include) {
			continue
		}
		if anyDomainMatches(host, exclude) {
			continue
		}
		out = append(out, r)
	}
	return out
}

func anyDomainMatches(host string, ds []string) bool {
	for _, d := range ds {
		if domainMatches(host, d) {
			return true
		}
	}
	return false
}

// filterSearchWindow drops results whose publication time falls outside the
// asked window, returning how many it dropped. A result with no date is kept
// (RFC HK D3) — the render marks it undated.
func filterSearchWindow(in []search.Result, q search.Query, now time.Time) ([]search.Result, int) {
	from, to, ok := q.Window(now)
	if !ok {
		return in, 0
	}
	out := make([]search.Result, 0, len(in))
	dropped := 0
	for _, r := range in {
		if r.PublishedAt != nil {
			if (!from.IsZero() && r.PublishedAt.Before(from)) || (!to.IsZero() && !r.PublishedAt.Before(to)) {
				dropped++
				continue
			}
		}
		out = append(out, r)
	}
	return out, dropped
}
