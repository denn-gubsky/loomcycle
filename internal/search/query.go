package search

import (
	"encoding/json"
	"strings"
	"time"
)

// Vertical is which index a query searches (RFC HK).
type Vertical string

const (
	VerticalWeb  Vertical = "web"
	VerticalNews Vertical = "news"
)

// Freshness is a relative recency window (RFC HK).
type Freshness string

const (
	FreshnessDay   Freshness = "day"
	FreshnessWeek  Freshness = "week"
	FreshnessMonth Freshness = "month"
	FreshnessYear  Freshness = "year"
)

// SafeSearch is the provider-neutral content filter level (RFC HK).
type SafeSearch string

const (
	SafeSearchOff      SafeSearch = "off"
	SafeSearchModerate SafeSearch = "moderate"
	SafeSearchStrict   SafeSearch = "strict"
)

// QueryOption names one common query option, as reported in ignored_options and in
// a strict-mode refusal. The names are the WebSearch input field names, so the
// agent sees the field it set, not an internal label.
type QueryOption string

const (
	OptVertical       QueryOption = "vertical"
	OptCountry        QueryOption = "country"
	OptLanguage       QueryOption = "language"
	OptUILanguage     QueryOption = "ui_language"
	OptFreshness      QueryOption = "freshness"
	OptPublishedRange QueryOption = "published_after/published_before"
	OptPage           QueryOption = "page"
	OptSafeSearch     QueryOption = "safesearch"
	OptIncludeDomains QueryOption = "include_domains"
	OptExcludeDomains QueryOption = "exclude_domains"
	OptExact          QueryOption = "exact"
)

// Support is how a driver treats one requested option for one query.
type Support int

const (
	// Unsupported: the driver sends nothing for it. Under strict the circuit
	// skips the provider; under best_effort the option is reported ignored.
	Unsupported Support = iota
	// Native: the provider applies it as asked.
	Native
	// Approximated: the driver sends the nearest wider value and the circuit's
	// post-filter (dates, domains) narrows the rest. Counts as honoured (RFC HK D2).
	Approximated
)

// Query is a normalized search request. Host narrowing + result rendering are
// the WebSearch tool's concern (applied to the normalized Results, provider-
// agnostic), NOT a driver's — so every driver stays a thin "text → SERP" client.
//
// Every field past MaxResults is optional; the zero value means "not asked",
// and a query with only Text + MaxResults reaches every provider exactly as it
// did before RFC HK.
type Query struct {
	Text       string
	MaxResults int

	Vertical        Vertical   // "" = web
	Country         string     // ISO 3166-1 alpha-2, upper case, or "ALL"
	Language        string     // BCP 47 / ISO 639-1, lower case language part ("uk", "pt-br", "uk-UA")
	UILanguage      string     // BCP 47 locale ("uk-UA")
	Freshness       Freshness  // relative window; exclusive with the Published* pair
	PublishedAfter  time.Time  // zero = open
	PublishedBefore time.Time  // zero = open
	Page            int        // 0 or 1 = first page
	SafeSearch      SafeSearch // "" = provider default
	IncludeDomains  []string   // validated hostnames
	ExcludeDomains  []string   // validated hostnames
	Exact           bool       // search the text as one phrase

	// ProviderOptions is this provider's provider_options entry, already
	// checked by ValidateProviderOptions; the circuit sets it per provider.
	ProviderOptions json.RawMessage
}

// Requested lists the common options this query sets, in a stable order — the
// set a driver's Honours answer is checked against.
func (q Query) Requested() []QueryOption {
	var out []QueryOption
	add := func(set bool, o QueryOption) {
		if set {
			out = append(out, o)
		}
	}
	add(q.Vertical != "" && q.Vertical != VerticalWeb, OptVertical)
	add(q.Country != "", OptCountry)
	add(q.Language != "", OptLanguage)
	add(q.UILanguage != "", OptUILanguage)
	add(q.Freshness != "", OptFreshness)
	add(!q.PublishedAfter.IsZero() || !q.PublishedBefore.IsZero(), OptPublishedRange)
	add(q.Page > 1, OptPage)
	add(q.SafeSearch != "", OptSafeSearch)
	add(len(q.IncludeDomains) > 0, OptIncludeDomains)
	add(len(q.ExcludeDomains) > 0, OptExcludeDomains)
	add(q.Exact, OptExact)
	return out
}

// IsNews reports whether the query asks for the news index.
func (q Query) IsNews() bool { return q.Vertical == VerticalNews }

// Window is the publication-time window the query asks for, resolved against
// now. ok is false when the query sets no window. A zero bound is open.
func (q Query) Window(now time.Time) (from, to time.Time, ok bool) {
	if q.Freshness != "" {
		return now.Add(-FreshnessSpan(q.Freshness)), time.Time{}, true
	}
	if q.PublishedAfter.IsZero() && q.PublishedBefore.IsZero() {
		return time.Time{}, time.Time{}, false
	}
	return q.PublishedAfter, q.PublishedBefore, true
}

// FreshnessSpan is the length of a relative window. Month and year are the
// calendar-agnostic 31 and 366 days: the post-filter must never drop a result
// the provider's own "past month" kept.
func FreshnessSpan(f Freshness) time.Duration {
	switch f {
	case FreshnessDay:
		return 24 * time.Hour
	case FreshnessWeek:
		return 7 * 24 * time.Hour
	case FreshnessMonth:
		return 31 * 24 * time.Hour
	case FreshnessYear:
		return 366 * 24 * time.Hour
	}
	return 0
}

// textWithOperators is the query text with exact-phrase quoting and the domain
// push-down a provider that reads search operators in q applies. maxLen bounds
// the result (Brave: 400 characters); domains that do not fit are left to the
// circuit's post-filter. It reports which domain lists went in whole.
//
// Only one include domain is pushed down: OR-ing site: terms is not a documented
// operator on every provider, and a lone site: term is. Several include domains
// are left to the post-filter. Domains are hostname-validated by the tool before
// they get here, so they cannot add operators of their own.
func (q Query) textWithOperators(maxLen int) (text string, includePushed, excludePushed bool) {
	text = q.Text
	if q.Exact {
		text = quotePhrase(text)
	}
	if len(q.IncludeDomains) == 1 {
		if cand := text + " site:" + q.IncludeDomains[0]; maxLen <= 0 || len(cand) <= maxLen {
			text, includePushed = cand, true
		}
	}
	if len(q.ExcludeDomains) > 0 {
		cand := text
		for _, d := range q.ExcludeDomains {
			cand += " -site:" + d
		}
		if maxLen <= 0 || len(cand) <= maxLen {
			text, excludePushed = cand, true
		}
	}
	return text, includePushed, excludePushed
}

// quotePhrase wraps text as one phrase, unless it is already one. Inner double
// quotes are dropped: a phrase cannot nest, and leaving them would split it.
func quotePhrase(text string) string {
	t := strings.TrimSpace(text)
	if len(t) >= 2 && strings.HasPrefix(t, `"`) && strings.HasSuffix(t, `"`) && strings.Count(t, `"`) == 2 {
		return t
	}
	return `"` + strings.ReplaceAll(t, `"`, "") + `"`
}

// domainSupport is the Support for a domain list given whether it was pushed
// down. The circuit post-filters every result by both lists, so a list that
// was not pushed down is still honoured, at the cost of result count.
func domainSupport(pushed bool) Support {
	if pushed {
		return Native
	}
	return Approximated
}

// lastDay is the calendar day (UTC) holding the last instant before an
// exclusive upper bound — the inclusive end date a day-granular provider takes.
func lastDay(before time.Time) time.Time {
	return before.Add(-time.Nanosecond).UTC()
}
