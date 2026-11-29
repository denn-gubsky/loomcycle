package builtin

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/search"
)

// RFC HK: the WebSearch inputs past query + max_results, and their validation.
// Everything here runs once, before the fallback circuit, so a malformed call is
// refused without spending a query on any provider. Drivers only ever see the
// typed search.Query this builds; no caller text reaches a provider as a raw
// parameter, header or URL. The common options are parsed by
// search.CommonOptions, the same code that checks an operator's defaults.

// webSearchArgs is the decoded tool input.
type webSearchArgs struct {
	Query      string `json:"query"`
	MaxResults int    `json:"max_results"`
	search.CommonOptions
	Providers   []string `json:"providers"`
	OptionsMode string   `json:"options_mode"`
	Format      string   `json:"format"`
	// ProviderOptions is keyed by provider id; each entry is checked against
	// that driver's allowlist (RFC HK P3).
	ProviderOptions map[string]json.RawMessage `json:"provider_options"`
}

const (
	optionsModeBestEffort = "best_effort"
	optionsModeStrict     = "strict"
	formatText            = "text"
	formatJSON            = "json"
)

// webSearchRequest is a validated call: the query for the drivers, plus the
// circuit's own settings.
type webSearchRequest struct {
	q         search.Query
	common    search.CommonOptions // the call's own options, for merging under a provider's defaults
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
	q, err := a.CommonOptions.Query(a.Query, max)
	if err != nil {
		return webSearchRequest{}, err
	}
	req := webSearchRequest{q: q, common: a.CommonOptions}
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
