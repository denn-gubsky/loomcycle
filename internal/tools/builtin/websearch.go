package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/search"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// WebSearch is a lightweight discovery tool: query → ranked list of
// (title, URL, snippet). The model uses it to find pages, then follows up with
// WebFetch for actual content. Capped at 25 results and 256 chars per snippet so
// a search call can never blow the context window.
//
// RFC BB: WebSearch is now a multi-provider FALLBACK CIRCUIT over the
// internal/search catalog (brave/serper/exa/tavily/searxng). It walks the
// resolver's cascade, resolves each provider's key (a tenant CredentialDef
// overrides the operator host key; RFC AR/AX), and on error/empty falls over to
// the next provider — the model sees the same title/URL/snippet text regardless
// of which provider answered.
type WebSearch struct {
	// Registry is the constructed set of search providers; Resolver holds the
	// fallback order + last-outcome availability. Both nil = WebSearch refuses
	// (no providers configured).
	Registry *search.Registry
	Resolver *search.Resolver
	// HostKeys maps provider id → operator host API key (from cfg.Env). Each
	// is passed to ResolveKeyOrOperator so a tenant CredentialDef of the same
	// env-var name overrides it; a keyless provider (searxng) has no entry.
	HostKeys map[string]string

	// MaxResultsDefault is the default for max_results when unspecified.
	// Plan default is 5. Hard ceiling 25 regardless of caller value.
	MaxResultsDefault int
	// Timeout per provider attempt. Default 15s.
	Timeout time.Duration
	// AllowedHosts narrows results to URLs whose host suffix-matches one of
	// these. nil = no narrowing. The per-run wrapper in narrowing.go sets it.
	AllowedHosts []string
	// FilterMode: WebSearchFilterDrop (default when AllowedHosts is set) omits
	// non-matching results; WebSearchFilterKeep returns everything. Ignored
	// when AllowedHosts is nil.
	FilterMode string
	// ShowProvenance appends a compact "(via <provider>)" footer to a successful
	// result naming which provider answered (and any that fell over first), so
	// operators/agents can see the effective engine per query — a fallover is
	// otherwise invisible in the uniform output. Off by default (byte-identical
	// output for parsers that don't want it); enabled by
	// LOOMCYCLE_WEBSEARCH_PROVENANCE=1. RFC BB.
	ShowProvenance bool
	// Now is the clock the date-window post-filter reads; nil = time.Now (tests).
	Now func() time.Time
}

// FilterMode constants for WebSearch.FilterMode.
const (
	WebSearchFilterDrop = "drop"
	WebSearchFilterKeep = "keep"
)

func (s *WebSearch) Name() string { return "WebSearch" }
func (s *WebSearch) Description() string {
	return "Search the web and return ranked results as title + URL + short snippet. " +
		"Takes `query` (free text) and optional `max_results` (default 5, hard ceiling 25). " +
		"Use this to DISCOVER pages when you do not have a URL — \"who currently maintains X\", \"recent changes to Y\". " +
		"Then follow up with WebFetch on a result URL to read the page: snippets are capped at 256 characters and are not enough to answer from. " +
		"Do NOT use it to read a page you already have the URL for — that is WebFetch. " +
		"It searches the public web only; it cannot see this deployment's documents, memory or files. " +
		"With no search provider configured the call is refused rather than returning an empty list. " +
		"Optional narrowing: `vertical` (web|news), `country` (ISO code or ALL), `language`, `ui_language`, " +
		"`freshness` (day|week|month|year) or `published_after`/`published_before`, `page`, `safesearch`, " +
		"`include_domains`/`exclude_domains`, `exact`. A provider that cannot apply an option still answers and the result " +
		"lists it under \"ignored options\"; `options_mode: strict` skips such a provider instead. " +
		"Results carry the publication date and site when the provider gives them; with a date window, results published " +
		"outside it are dropped and undated ones are marked. `providers` narrows which configured providers may answer, in order " +
		"(pin one to page through results). `format: json` returns the results as JSON for code. " +
		"`provider_options` passes options one provider has and the others do not (see the schema), keyed by provider id."
}

func (s *WebSearch) InputSchema() json.RawMessage {
	// max_results: model-facing cap is wide enough that overshoot (model
	// trained on WebSearch APIs that allow up to 100) does not produce a
	// schema-violation error round-trip; the runtime silently clamps to
	// maxResultsHard = 25 in Execute(). Without this widening, a single
	// overshoot like max_results=30 made the agent believe the tool itself was
	// broken and cascade into elaborate-query retry loops (see job-searcher
	// prod failure 2026-05-05).
	//
	// RFC HK: the narrowing fields are validated in Execute (buildSearchRequest)
	// with a message naming the field, rather than by schema enums alone, so a
	// bad value is a readable refusal, not a schema round-trip.
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"query":            {"type": "string"},
			"max_results":      {"type": "integer", "minimum": 1, "maximum": 100},
			"vertical":         {"type": "string", "enum": ["web", "news"]},
			"country":          {"type": "string", "description": "ISO 3166-1 alpha-2 code (UA, DE) or ALL"},
			"language":         {"type": "string", "description": "content language: uk, ru, pt-br"},
			"ui_language":      {"type": "string", "description": "label language where the provider has one: uk-UA"},
			"freshness":        {"type": "string", "enum": ["day", "week", "month", "year"]},
			"published_after":  {"type": "string", "description": "date (2026-11-28) or RFC 3339 date-time; not with freshness"},
			"published_before": {"type": "string", "description": "date or RFC 3339 date-time; a date includes that whole day"},
			"page":             {"type": "integer", "minimum": 1, "maximum": 100},
			"safesearch":       {"type": "string", "enum": ["off", "moderate", "strict"]},
			"include_domains":  {"type": "array", "items": {"type": "string"}, "maxItems": 50},
			"exclude_domains":  {"type": "array", "items": {"type": "string"}, "maxItems": 50},
			"exact":            {"type": "boolean", "description": "search the query as one phrase"},
			"providers":        {"type": "array", "items": {"type": "string"}, "description": "narrow to these configured providers, in this order"},
			"options_mode":     {"type": "string", "enum": ["best_effort", "strict"]},
			"format":           {"type": "string", "enum": ["text", "json"]},
			"provider_options": {"type": "object", "description": "per-provider options keyed by provider id; unknown keys are refused. brave: extra_snippets, spellcheck, goggles, result_filter, units, text_decorations. searxng: engines, categories. serper: location, autocorrect. exa: type, category, contents {highlights, text {maxCharacters}}, maxAgeHours. tavily: search_depth, chunks_per_source, include_raw_content, max_age_hours"}
		},
		"required": ["query"]
	}`)
}

const (
	maxResultsHard    = 25
	maxSnippetChars   = 256
	defaultMaxResults = 5
)

func (s *WebSearch) Execute(ctx context.Context, input json.RawMessage) (tools.Result, error) {
	var args webSearchArgs
	if err := json.Unmarshal(input, &args); err != nil {
		return tools.Result{Text: "invalid input: " + err.Error(), IsError: true}, nil
	}
	if strings.TrimSpace(args.Query) == "" {
		return tools.Result{Text: "query is required", IsError: true}, nil
	}
	if s.Registry == nil || s.Resolver == nil {
		return tools.Result{Text: "WebSearch is not configured (no search providers)", IsError: true}, nil
	}

	max := args.MaxResults
	if max <= 0 {
		max = s.MaxResultsDefault
		if max <= 0 {
			max = defaultMaxResults
		}
	}
	if max > maxResultsHard {
		max = maxResultsHard
	}
	req, err := buildSearchRequest(args, max)
	if err != nil {
		return tools.Result{Text: "WebSearch: " + err.Error(), IsError: true}, nil
	}
	q := req.q
	// The per-agent search_providers list (RFC BB Phase 3, stamped on ctx at
	// run-start) overrides the global order; nil/empty = the global
	// search_priority. A per-call providers list may only narrow that (RFC HK D5).
	cascade, err := narrowCascade(s.Resolver.Cascade(tools.SearchProviders(ctx)), req.providers)
	if err != nil {
		return tools.Result{Text: "WebSearch: " + err.Error(), IsError: true}, nil
	}
	timeout := s.Timeout
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}

	// The fallback circuit: walk the cascade, skip un-keyable / cooled-down
	// providers, and fall over on a failed or empty result.
	var lastErr error
	sawSuccess := false
	attempted := 0
	dropped := 0
	var passedOver []string  // providers tried that didn't serve (errored or empty), for the provenance footer
	var strictSkips []string // "<id> lacks a, b" for each provider strict mode passed by
	for _, id := range cascade {
		p, ok := s.Registry.Get(id)
		if !ok {
			continue // in the priority list but not built (shouldn't happen post-validate)
		}
		if !s.Resolver.Available(id) {
			continue // in a failure cooldown from an earlier call this process
		}
		// RFC HK: what this provider cannot apply, decided before any query is
		// spent. Strict passes it by — not a failure, so no cooldown — and
		// best effort uses it and says what was dropped.
		pq, err := providerQuery(req, s.Registry.Defaults(id), id)
		if err != nil {
			// Defaults and call were each validated; a merge that fails is a
			// bug, so search with the call's own options rather than fail.
			// The error is not logged: it quotes operator config values, and
			// the config struct also carries the providers' API keys.
			slog.WarnContext(ctx, "websearch: provider defaults not applied", "provider", id)
			pq = q
			pq.ProviderOptions = req.providerOptions[id]
		}
		ignored := unsupportedOptions(p, pq, pq.Requested())
		// Strict skips for the call's own options only (RFC HK §3.7): a default
		// was checked against this provider at config load. One it cannot
		// apply next to this call's options is still reported as ignored.
		if lacks := unsupportedOptions(p, pq, q.Requested()); req.strict && len(lacks) > 0 {
			strictSkips = append(strictSkips, id+" lacks "+strings.Join(lacks, ", "))
			continue
		}
		apiKey := ""
		if env := p.KeyEnvName(); env != "" {
			// RFC AR: a tenant/user CredentialDef of this env-var name overrides
			// the operator host key. RFC AX: a restricted run with no override
			// gets ErrOperatorKeyForbidden. Either "no key" case → skip this
			// provider silently (it isn't a failure, so no cooldown).
			k, _, _, err := providers.ResolveKeyOrOperator(reqCtx, env, s.HostKeys[id])
			if errors.Is(err, providers.ErrCredentialUnusable) {
				// The tenant's own key for this provider lapsed. Falling over
				// would search on the next provider's operator key instead —
				// the replacement the refusal exists to stop. Say why.
				return tools.Result{Text: "WebSearch: " + err.Error(), IsError: true}, nil
			}
			if err != nil || k == "" {
				continue
			}
			apiKey = k
		}
		attempted++
		res, err := p.Search(reqCtx, pq, apiKey)
		if err != nil {
			s.Resolver.MarkOutcome(id, err)
			lastErr = err
			passedOver = append(passedOver, id)
			slog.WarnContext(ctx, "websearch: provider failed (falling over)", "provider", id, "err", err)
			continue
		}
		s.Resolver.MarkOutcome(id, nil)
		sawSuccess = true
		results := filterSearchHosts(res.Results, s.AllowedHosts, s.FilterMode)
		results = filterSearchDomains(results, pq.IncludeDomains, pq.ExcludeDomains)
		results, n := filterSearchWindow(results, pq, now())
		dropped += n
		if len(results) == 0 {
			passedOver = append(passedOver, id) // succeeded-but-empty → fell over
			continue                            // empty (or filtered to empty) → try the next provider
		}
		out := searchOutcome{
			provider: id, results: results, max: max, ignored: ignored,
			partial: res.Partial, unresponsive: res.UnresponsiveEngines,
			moreAvailable: res.MoreAvailable, usage: res.Usage, dropped: dropped, passedOver: passedOver,
			window: hasWindow(pq),
		}
		if req.json {
			return tools.Result{Text: out.renderJSON()}, nil
		}
		text := out.renderText()
		if s.ShowProvenance {
			text += "\n" + searchProvenance(id, passedOver)
		}
		return tools.Result{Text: text}, nil
	}

	switch {
	case attempted == 0 && len(strictSkips) > 0:
		return tools.Result{Text: "WebSearch: no search provider can apply every requested option (options_mode strict): " +
			strings.Join(strictSkips, "; ") + ". Drop those options or use options_mode best_effort.", IsError: true}, nil
	case attempted == 0:
		return tools.Result{Text: "WebSearch: no keyable search provider is available; configure a search provider (search_providers/search_priority) and its API key", IsError: true}, nil
	case sawSuccess:
		if req.json {
			return tools.Result{Text: searchOutcome{dropped: dropped, passedOver: passedOver}.renderJSON()}, nil
		}
		if dropped > 0 {
			return tools.Result{Text: fmt.Sprintf("no results (%d outside the date window dropped)", dropped)}, nil
		}
		return tools.Result{Text: "no results"}, nil
	default:
		msg := "WebSearch: all providers failed; last error: " + lastErr.Error()
		if len(strictSkips) > 0 {
			msg += " (options_mode strict passed by: " + strings.Join(strictSkips, "; ") + ")"
		}
		return tools.Result{Text: msg, IsError: true}, nil
	}
}

// providerQuery is the query provider id gets: the call's options over the
// operator's defaults for id, the call's value winning per field.
func providerQuery(req webSearchRequest, d *search.Defaults, id string) (search.Query, error) {
	pq := req.q
	if d != nil {
		var err error
		if pq, err = d.Under(req.common).Query(req.q.Text, req.q.MaxResults); err != nil {
			return search.Query{}, err
		}
	}
	po, err := d.ProviderOptionsUnder(req.providerOptions[id])
	if err != nil {
		return search.Query{}, err
	}
	pq.ProviderOptions = po
	return pq, nil
}

// unsupportedOptions lists, by input field name, which of the options in req
// p cannot apply to q.
func unsupportedOptions(p search.Provider, q search.Query, req []search.QueryOption) []string {
	if len(req) == 0 {
		return nil
	}
	h := p.Honours(q)
	var out []string
	for _, o := range req {
		if h[o] == search.Unsupported {
			out = append(out, string(o))
		}
	}
	return out
}

func hasWindow(q search.Query) bool {
	return q.Freshness != "" || !q.PublishedAfter.IsZero() || !q.PublishedBefore.IsZero()
}

// hostOfURL is the host of a result URL, "" when it does not parse.
func hostOfURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// filterSearchHosts applies the per-run host narrowing to the normalized
// results — provider-agnostic, so it's the last thing to touch the list.
func filterSearchHosts(in []search.Result, allowed []string, mode string) []search.Result {
	if allowed == nil || mode == WebSearchFilterKeep {
		return in
	}
	out := make([]search.Result, 0, len(in))
	for _, r := range in {
		if u, err := url.Parse(r.URL); err == nil && hostAllowed(u.Hostname(), allowed) {
			out = append(out, r)
		}
	}
	return out
}

// searchProvenance is the compact footer appended to a successful result when
// ShowProvenance is on: "(via <provider>)", or "(via <provider> — <a>, <b> fell
// over)" when earlier providers were tried and passed over (errored or empty).
func searchProvenance(used string, passedOver []string) string {
	if len(passedOver) == 0 {
		return "(via " + used + ")"
	}
	return "(via " + used + " — " + strings.Join(passedOver, ", ") + " fell over)"
}
