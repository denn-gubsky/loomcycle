---
name: search-providers
description: "Web search is a first-class, config-declared provider catalog with a fallback circuit — Brave/Serper/Exa/Tavily/SearXNG behind the WebSearch tool, with per-agent priority + operator/tenant keys + a routing view."
aliases: [search, websearch, web-search]
---
The `WebSearch` tool is a **multi-provider fallback circuit**, not a
single backend. You call it the same way — `WebSearch("your query")` → a numbered
list of title / URL / snippet — and the runtime routes the query to the first
usable provider in a configured cascade, falling over to the next on an error,
rate-limit, or empty result. The model sees the same shape regardless of which
provider answered.

The operator configures the catalog + a default order; an agent may narrow or
re-order it with a per-agent list, and one call may narrow it further with
`providers` (see *Narrowing a search*).

## The catalog

Five built-in providers ship today:

```
brave     Brave Search API (own index).          key: BRAVE_API_KEY
serper    Serper.dev — cheap Google SERP.        key: SERPER_API_KEY
exa       Exa — neural/semantic + free tier.     key: EXA_API_KEY
tavily    Tavily — RAG-tuned search.             key: TAVILY_API_KEY
searxng   Self-hosted meta-search (70+ engines). KEYLESS (needs base_url)
```

## Operator config

```yaml
search_providers:            # which providers are enabled
  serper: {}
  exa: {}
  brave: {}
  searxng: { base_url: "http://searxng:8080" }   # SearXNG needs its URL
search_priority: [serper, exa, brave, searxng]   # the global fallback order
```

With no `search_providers:` block, WebSearch defaults to Brave when
`BRAVE_API_KEY` is set (the original behaviour, unchanged).

## Per-agent fallback list

An agent narrows or re-orders the cascade with its own `search_providers:` — a
full override of the global order (empty = use the global default):

```yaml
agents:
  researcher:
    tools: [WebSearch]
    search_providers: [serper, exa]   # try Serper, then Exa; nothing else
```

Every entry must be an enabled top-level `search_providers` key (validated at
config load). A runtime-authored agent (AgentDef create/fork) carries the same
field; it is content-identifying (part of `content_sha256`, like `providers:`).

## Keys — operator and tenant

Each keyed provider resolves its key the same way LLM providers do
(`help(topic="per-run-credentials")`):

1. A **tenant/user CredentialDef** of the provider's env-var name (e.g.
   `SERPER_API_KEY`) — a tenant searches on its own quota. Author it via the
   `CredentialDef` tool or the Web UI's tenant credentials page.
2. Else the **operator host key** from that env var (unless the run is
   operator-key-restricted).

A provider you have no key for is skipped silently (not a failure); SearXNG is
keyless, so it always runs. A failed provider is put in a short cooldown before
the circuit tries it again.

## The routing view

The **Routing** page shows the search cascade with, per provider: whether you
can key it, whether it's available right now (last-outcome — paid APIs aren't
health-probed), and which one is **selected** (the first available = what runs
now). A restricted tenant sees only the providers it can key itself. Same data
over `GET /v1/_routing` (the `search` block).

## Which provider answered a query?

The routing view's `selected` is the *current* pick — not necessarily what served
a specific call (a fallover is otherwise invisible in the uniform output). Set
`LOOMCYCLE_WEBSEARCH_PROVENANCE=1` to append a compact footer to each successful
result: `(via searxng)`, or `(via brave — searxng fell over)` when earlier
providers were tried and passed over. Off by default (byte-identical output).

## Narrowing a search

Optional inputs narrow a call. Each provider maps them to its own parameters,
or says it cannot:

```
vertical          web | news
country           ISO code (UA, DE) or ALL
language          uk, ru, pt-br, uk-UA
ui_language       label language where a provider has one (de-DE)
freshness         day | week | month | year
published_after / published_before    a date or RFC 3339 time; not with freshness
page              1–100
safesearch        off | moderate | strict
include_domains / exclude_domains     up to 50 hostnames each
exact             the query as one phrase
providers         narrow the cascade to these, in this order (pin one to page)
options_mode      best_effort (default) | strict
format            text (default) | json
provider_options  options one provider has, keyed by provider id
```

A bad value is refused before any provider is queried.

**best_effort** (default): a provider that cannot apply an option still answers,
and the result lists it under `ignored options`. Check that line: a news search
that became a web search, or a country that was dropped, shows up only there.
**strict**: such a provider is passed by without a query; if none can apply
every option, the call is refused and says what each lacks.

Not every provider has every option. Brave has no `UA` country (use
`language: uk` with domains instead); Tavily's country works on web search only;
Exa has no language, page or phrase search; Serper has no safesearch. An option
marked approximated (Brave's freshness, SearXNG's `week`) is sent wider and
finished by loomcycle's own date filter; it counts as applied.

**Dates.** Results carry the publication date and site when the provider gives
them. With a date window, results published outside it are dropped and counted;
undated results are kept and marked `date unknown`.

**JSON** (`format: json`) returns the results as data — `published_at` (null when
undated), `source_name`, `source_host`, `extra_snippets`, `engines`, `score`,
`ignored_options`, `partial`, `more_results_available`, `usage` — for code.

**provider_options**, by provider:

```
brave    extra_snippets, spellcheck, goggles (≤3), result_filter, units, text_decorations
searxng  engines (≤20), categories
serper   location, autocorrect
exa      type, category, contents {highlights, text {maxCharacters}}, maxAgeHours
tavily   search_depth, chunks_per_source, include_raw_content, max_age_hours
```

An unknown key is refused. Example:

```json
{"query": "новини економіки", "vertical": "news", "language": "uk", "freshness": "day",
 "provider_options": {"searxng": {"engines": ["google news", "bing news"]}}}
```

The operator may set per-provider defaults (`search_providers.<id>.defaults` in
yaml); a call's own value wins field by field.

## Provider-specific power features

Beyond `provider_options`, a provider's richer capabilities (Exa's
`findSimilar`, Firecrawl's scrape) are **out** of the circuit — reach them by
mounting that provider's own MCP server and calling its specific tool.

## Cross-references

- `help(topic="per-run-credentials")` — how `$cred:` / tenant keys resolve.
- `Context op=self` — the resolved provider/model + your scope.
- `Context op=tools` — confirm you hold the `WebSearch` tool.
