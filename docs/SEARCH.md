# Search providers (RFC BB)

Web search in loomcycle is a **first-class, config-declared provider catalog with
a fallback circuit** — the search analog of the LLM `provider_priority` / `tiers`
stack. The `WebSearch` tool walks an ordered list of providers, resolves each
one's key, and on an error / rate-limit / empty result **falls over to the next**
— the model sees the same `title / URL / snippet` output regardless of which
provider answered, and follows no protocol.

This guide covers the catalog, the config, per-agent lists, keys, the routing
view, and — the reason most people land here — **how to run a self-hosted SearXNG
provider** (a reproducible deploy recipe).

> **Why this, not a raw Brave key?** Brave killed its free tier in the 2026
> restructure ($5/1K, no volume discount). Serper/Exa/Tavily are 5–50× cheaper or
> add capabilities Brave can't, and **SearXNG is free** (you host it). The
> fallback circuit lets you prefer a cheap/self-hosted primary and keep a paid
> provider as a safety net — without the agent knowing.

## The catalog

Five built-in providers ship today:

| id        | backend                              | key env var       |
|-----------|--------------------------------------|-------------------|
| `brave`   | Brave Search API (own index)         | `BRAVE_API_KEY`   |
| `serper`  | Serper.dev — cheap Google SERP JSON  | `SERPER_API_KEY`  |
| `exa`     | Exa — neural/semantic + free tier    | `EXA_API_KEY`     |
| `tavily`  | Tavily — RAG-tuned search            | `TAVILY_API_KEY`  |
| `searxng` | Self-hosted metasearch (70+ engines) | **keyless** (needs `base_url`) |

## Config

Declare the enabled providers + the global fallback order in `loomcycle.yaml`:

```yaml
search_providers:
  searxng:
    base_url: "http://searxng:8080"   # required for SearXNG (see the recipe below)
  brave: {}                            # key from BRAVE_API_KEY
  # serper: {}                         # key from SERPER_API_KEY
  # exa: {}
  # tavily: {}
search_priority: [searxng, brave]      # try SearXNG first, fall over to Brave
```

- **`search_priority`** is the global cascade. Every entry must be an enabled
  `search_providers` key. Empty = the enabled set in map order.
- **Back-compat:** with **no** `search_providers` block, `WebSearch` defaults to
  Brave when `BRAVE_API_KEY` is set — existing deployments need no change.
- **Availability** is tracked by *last outcome* (a short cooldown after a failed
  call), not active probing — paid APIs aren't health-checked on a timer.

### Per-agent override

An agent can narrow/re-order the cascade with its own list (a full replacement of
`search_priority`; empty = the global default). It's content-identifying (part of
`content_sha256`, like `providers:`):

```yaml
agents:
  researcher:
    tools: [WebSearch]
    search_providers: [serper, exa]   # this agent: Serper then Exa, nothing else
```

## Keys — operator and tenant

Each keyed provider resolves its key the same way LLM providers do (see
[`docs/CREDENTIALS.md`](CREDENTIALS.md)):

1. A **tenant/user `CredentialDef`** of the provider's env-var name (e.g.
   `SERPER_API_KEY`) — a tenant searches on its own quota. Author it via the
   `CredentialDef` tool or the Web UI's **tenant credentials** page.
2. Else the **operator host key** from that env var (unless the run is
   operator-key-restricted).

SearXNG is keyless — no key needed. A provider with no usable key is skipped in
the cascade (not a failure).

## The routing view

The **Routing** page shows the search cascade with, per provider, whether you
can key it, whether it's available right now, and which one is **selected** (the
first available = what runs now). Same data over `GET /v1/_routing` (the `search`
block). Set `LOOMCYCLE_WEBSEARCH_PROVENANCE=1` to also append a `(via searxng)` /
`(via brave — searxng fell over)` footer to each result, so a fallover is visible
per query.

## Narrowing a search (RFC HK)

`WebSearch` takes optional inputs that narrow a search, in one provider-neutral form. Each provider maps them to its own parameters, or says it cannot. A call that sets none of them reaches every provider exactly as before.

| Input | Meaning |
|---|---|
| `vertical` | `web` (default) or `news` |
| `country` | ISO 3166-1 alpha-2 code (`UA`, `DE`) or `ALL` |
| `language` | content language: `uk`, `ru`, `pt-br`, `uk-UA` |
| `ui_language` | label language, where a provider has one (`de-DE`) |
| `freshness` | `day`, `week`, `month` or `year` |
| `published_after` / `published_before` | a date (`2026-11-28`) or RFC 3339 date-time; not with `freshness`. A bare `published_before` date includes that whole day |
| `page` | 1–100 |
| `safesearch` | `off`, `moderate` or `strict` |
| `include_domains` / `exclude_domains` | up to 50 hostnames each (`example.ua`, no scheme or path) |
| `exact` | search the query as one phrase |
| `providers` | narrow the cascade to these providers, in this order (pin one to page through results) |
| `options_mode` | `best_effort` (default) or `strict` |
| `format` | `text` (default) or `json` |
| `provider_options` | options one provider has and the others do not, keyed by provider id |

A bad value is refused before any provider is queried, with the field named.

### What each provider applies

**native** = the provider applies it as asked. **≈** = approximated: the provider is sent the nearest wider value and loomcycle's own filter narrows the rest; it counts as applied. **—** = unsupported.

| Option | Brave | SearXNG | Serper | Exa | Tavily |
|---|---|---|---|---|---|
| `vertical=news` | native (news endpoint) | native (`categories=news`) | native (`/news`) | native (`category=news`) | native (`topic=news`) |
| `country` | native for Brave's country list (**no `UA`**) | only when `language` is a locale of that country (`uk-UA` + `UA`) | native (`gl`) | native (`userLocation`) | native on web search, by Tavily's country list; **— on news** |
| `language` | native for Brave's list | native | native (`hl`) | — | native (filters) |
| `ui_language` | native for Brave's list | — | — | — | — |
| `freshness` | ≈ (Brave filters by discovery date) | native; `week` ≈ (sent as `month`) | native | native | native |
| `published_after/before` | ≈ | ≈ (smallest covering range; — past a year) | ≈ (day-granular) | native | ≈ (day-granular) |
| `page` | native up to page 10 | native | native | — | — |
| `safesearch` | native | native | — | native | native (— at the `fast` depths) |
| domains | native while they fit the query (one include domain; excludes as `-site:`), else ≈ | same | same | native | native |
| `exact` | native | native | native | — | native |

Domain lists and date windows are also applied by loomcycle to every provider's results (see *Dates, sources and output*), so a list a provider did not take is still honoured, at the cost of result count.

A country outside a provider's list is never mapped to something else: `country=UA` on Brave is reported as ignored, not sent as `ALL`. For Ukrainian news on Brave, use `language: uk` plus domains or a goggle instead.

### Strict and best effort

Before spending a query, the circuit asks each provider which of the requested options it can apply.

- **`best_effort`** (default): the provider answers anyway, and the result always says what it ignored, in a footer line (`ignored options (brave cannot apply them): country`) or the JSON `ignored_options`. A news search that quietly became a web search is the failure this exists to show.
- **`strict`**: a provider that cannot apply every option the call set is passed by without a query and without a cooldown, and the next one is tried. If none can, the call is refused and names what each provider lacks.

Approximated options count as applied in both modes. Strict checks only the call's own options; operator defaults (below) are checked when the config loads.

The fallover rules are unchanged: an error or an empty result moves on to the next provider, and the result looks the same whichever provider answered.

### Dates, sources and output

Results carry what the provider says about them: publication time, the provider's own age text ("2 hours ago"), the site's name and host, extra excerpts, the SearXNG engines that found it, a relevance score, the author. Serper's relative dates are resolved against the time of the answer.

**Date window.** With `freshness` or `published_after/before`, loomcycle drops results published outside the window and counts them. A result with no date is kept and marked `date unknown`; it is never guessed. A window that leaves nothing falls over to the next provider like any empty result.

**Domains.** `include_domains` / `exclude_domains` are applied to every provider's results, a subdomain counting as its domain. The operator's `allowed_hosts` still applies first and is never widened.

**Partial answers.** When SearXNG engines did not respond (a captcha suspends an engine for a day by default), the result says so: `partial answer: engines that did not respond: …`.

**Text output** keeps the numbered list, with one line under a result when there is a date or a site (`2026-11-29 07:40 UTC · Example News (example.ua)`) and footer lines for ignored options, a partial answer and dropped results. Snippets are capped at 256 characters.

**JSON output** (`format: json`), for code-js agents:

```json
{"provider": "searxng",
 "results": [{"title": "…", "url": "…", "snippet": "…", "published_at": "2026-11-29T07:40:00Z",
              "age": "2 hours ago", "source_name": "Example News", "source_host": "example.ua",
              "extra_snippets": [], "engines": ["google news"], "score": 1.5}],
 "ignored_options": ["country"], "partial": true, "unresponsive_engines": ["qwant news"],
 "more_results_available": true, "dropped_out_of_window": 3, "passed_over": ["brave"],
 "usage": {"credits": 1}}
```

`published_at` is `null` for an undated result. `usage` is the provider's own cost report (Exa dollars, Tavily credits) when it sends one. Snippets are capped at 1024 characters, extra excerpts at 5 × 256.

### Provider options

`provider_options` passes what only one provider has. Each provider checks its own entry against a fixed list: an unknown key, a wrong type or an out-of-range value refuses the whole call before any query, also for a provider this call would not reach. Nothing in it reaches a provider except as one of these typed fields.

| Provider | Options |
|---|---|
| `brave` | `extra_snippets`, `spellcheck`, `text_decorations` (booleans); `goggles` (up to 3: an `https://` URL, which Brave fetches, or an inline goggle up to 4 KB); `result_filter` and `units` (web search only) |
| `searxng` | `engines` (up to 20 names; SearXNG ignores names the instance does not run); `categories` (replace the news category; leaving `news` out of a news search makes `vertical` unsupported) |
| `serper` | `location` (up to 200 characters, e.g. `"Kyiv, Ukraine"`); `autocorrect` |
| `exa` | `type` (`auto`, `fast`, `instant`, `lite`, `deep-lite`, `deep`); `category` (`company`, `publication`, `news`, `personal site`, `financial report`, `people` — company and people take no dates, people no `exclude_domains`); `contents.highlights`; `contents.text.maxCharacters` (1–2000); `maxAgeHours` (−1..720) |
| `tavily` | `search_depth` (`basic`, `advanced`, `fast`, `ultra-fast` — the fast depths have no safe search); `chunks_per_source` (1–3); `include_raw_content` (`false`, `true`, `"text"`, `"markdown"` — the page text replaces the snippet, still capped); `max_age_hours` (−1..720) |

```json
{"query": "новини економіки", "vertical": "news", "language": "uk", "freshness": "day",
 "provider_options": {"searxng": {"engines": ["google news", "bing news"]},
                      "brave": {"extra_snippets": true}}}
```

### Operator defaults

An operator can give each provider standing options in `loomcycle.yaml`:

```yaml
search_providers:
  searxng:
    base_url: "http://searxng:8080"
    defaults: { language: uk, provider_options: { engines: ["google news", "bing news"] } }
  brave:
    defaults: { country: ALL, language: uk, safesearch: "off" }
```

- `defaults` takes `vertical`, `country`, `language`, `ui_language`, `freshness`, `safesearch`, the domain lists and that provider's `provider_options`. Not a page, a date range or `exact`.
- A call's own value wins, field by field. The date window counts as one field: a call's `published_after` replaces a default `freshness`. `provider_options` merge key by key.
- Defaults are checked when the config loads, by the same rules as a call. A default the provider cannot apply is a config error, so it never reaches a search: `brave: { defaults: { country: UA } }` fails boot with `search_providers.brave.defaults: brave cannot apply country`.
- A default the provider cannot apply together with a call's options (Tavily's country on a news search) is reported as ignored; strict mode does not skip the provider for it.

Defaults are per provider and set by the operator. Per-agent defaults are not supported.

### Storing results

Search providers set their own terms for keeping results. Brave's standard plans grant no right to store them (its FAQ points to custom plans). loomcycle does not store search results itself; whether an agent may keep what it found is the deployment's concern.

---

## Deploying self-hosted SearXNG (recipe)

This is the exact pattern used on the reference VM. SearXNG runs as a **sidecar
container on the same network as loomcycle**, reachable in-network at
`http://searxng:8080` — no host port required.

### 1. Add the SearXNG service

Docker-compose sibling of your `loomcycle` service (same network):

```yaml
services:
  searxng:
    image: searxng/searxng:latest
    container_name: searxng
    restart: unless-stopped
    volumes:
      - ./searxng:/etc/searxng:rw
    environment:
      - SEARXNG_BASE_URL=http://searxng:8080/
    # No ports: — only loomcycle needs to reach it, in-network.
```

### 2. `searxng/settings.yml` — the THREE required knobs

Create `./searxng/settings.yml` next to your compose file:

```yaml
use_default_settings: true
server:
  # ① REQUIRED — SearXNG refuses to start on the default key.
  secret_key: "PASTE THE OUTPUT OF: openssl rand -hex 32"
  # ② REQUIRED — the bot-detection limiter 429s loomcycle's plain HTTP GET.
  #    Safe here: this instance is private + in-network only.
  limiter: false
search:
  formats:
    - html
    - json   # ③ REQUIRED — loomcycle calls /search?format=json (403 without it).
```

> **The three failure modes if a knob is missing:** no `secret_key` → SearXNG
> won't start; `limiter` on → loomcycle's requests are 429'd; no `json` format →
> `/search?format=json` returns **403** and the WebSearch driver errors (and, if
> you configured a fallback like Brave, quietly falls over to it — so SearXNG
> would look "configured" but never actually serve). All three are required.

### 3. Point loomcycle at it

In `loomcycle.yaml`:

```yaml
search_providers:
  searxng:
    base_url: "http://searxng:8080"   # the compose service name
  brave: {}                            # optional paid fallback
search_priority: [searxng, brave]
```

SearXNG needs no key. Keep whatever paid providers you also want as fallbacks.

### 4. Verify (in order)

```sh
# a) SearXNG returns JSON in-network — the decisive check:
docker run --rm --network <your-net> curlimages/curl -s \
  "http://searxng:8080/search?q=test&format=json" | head -c 200
#    → JSON with "results": [...]   (NOT HTML, NOT 403/429)

# b) loomcycle boot log names the provider:
docker logs loomcycle | grep 'search:'
#    → search: N provider(s) configured; priority [searxng ...]

# c) end-to-end — watch SearXNG receive a real WebSearch:
docker logs -f searxng 2>&1 | grep 'GET /search'
#    then run an agent that uses WebSearch (or check the Routing page:
#    searxng should show SELECTED). A `GET /search?...&format=json → 200`
#    line = loomcycle → SearXNG confirmed live.
```

If the Routing page shows `searxng` **SELECTED** and the SearXNG access log
shows the `/search?format=json → 200`, it's working end-to-end. If a fallback
provider is `selected` instead, SearXNG failed the call — re-check the three
`settings.yml` knobs (usually the `json` format or the limiter).

## See also

- `loomcycle help search-providers` — the in-agent help topic.
- [`loomcycle.example.yaml`](../loomcycle.example.yaml) — the full `search_providers` block.
- [`docker-compose.example.yaml`](../docker-compose.example.yaml) — the commented SearXNG sidecar.
- [`docs/CREDENTIALS.md`](CREDENTIALS.md) — per-tenant provider keys via `CredentialDef`.
