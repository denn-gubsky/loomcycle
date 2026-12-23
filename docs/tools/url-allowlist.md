# Per-request URL allowlist (HTTP / WebFetch / WebSearch)

[Tools and tool policy](../TOOLS.md)

The operator's `LOOMCYCLE_HTTP_HOST_ALLOWLIST` is a security floor — every host the agent might ever need to reach. It is a comma-separated suffix list (`example.com` matches `example.com` and `api.example.com`). A single `*` entry (`LOOMCYCLE_HTTP_HOST_ALLOWLIST=*`) is the operator's explicit **allow-all**: any hostname passes the name check. This lifts only the name layer — the dial-time IP guard still blocks private/loopback/link-local/metadata addresses, so `*` means "all **public** websites", never "all addresses"; expose specific internal hosts via `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST`. A caller cannot use `*` to widen a narrower operator floor — the intersection below still applies.

"Private" here means every address that is not globally reachable: loopback, link-local (incl. the metadata service `169.254.169.254`), RFC1918 / ULA, CGNAT `100.64.0.0/10` (where Tailscale puts tailnet peers, and where Alibaba Cloud serves its metadata), `0.0.0.0/8`, `192.0.0.0/24`, `198.18.0.0/15`, `240.0.0.0/4`, the documentation ranges (`192.0.2.0/24`, `198.51.100.0/24`, `203.0.113.0/24`, `2001:db8::/32`, `3fff::/20`), the reserved IPv6 ranges (Teredo `2001::/32`, site-local `fec0::/10`, discard-only `100::/64`, benchmarking `2001:2::/48`, ORCHID `2001:10::/28`, segment-routing `5f00::/16`, local-use NAT64 `64:ff9b:1::/48`), and any IPv6 form that carries one of those IPv4 addresses (NAT64 `64:ff9b::/96`, 6to4 `2002::/16`, IPv4-translated / -compatible). An entry of `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST` is either a host name (suffix-matched, exempts that host whatever it resolves to, except a link-local address — `169.254.0.0/16`, `fe80::/10` — or a cloud metadata address — `fd00:ec2::254`, `fd00:ec2::23`, `100.100.100.200` — nor an IPv6 range that may carry one to a gateway where the guard cannot read it (local-use NAT64 `64:ff9b:1::/48`, Teredo `2001::/32`): whoever controls the name's DNS could point it there, so only a CIDR entry covering the address admits it; an IP literal in that space listed as a host entry fails startup, naming the `/32` or `/128` entry to use instead) or a CIDR range such as `100.64.0.0/10` or `100.101.102.103/32` (exempts only the resolved addresses inside the range, for any host name, so one entry admits a whole tailnet including its MagicDNS names; a range covering loopback, such as `127.0.0.0/8`, also keeps `localhost` and the loopback literals on `LOOMCYCLE_HTTP_HOST_ALLOWLIST`, which are otherwise stripped). A malformed range fails startup. The same list, with the same meaning, exempts private peers for MCP servers (always for a server a tenant registered at runtime, which dials through the guard whatever `LOOMCYCLE_MCP_ALLOW_PRIVATE_IPS` says; for the operator's own servers — yaml, or a version saved with operator authority — when `LOOMCYCLE_MCP_ALLOW_PRIVATE_IPS=0` turns the guard on), runtime remote memory backends and document sources, and A2A peers; webhooks other than the operator's static config (a yaml agent's or yaml channel's) — a tenant's, a run request's additions, a runtime definition's or a stored channel's, in any tenant including the shared one — dial through the guard and use the yaml's `hooks.private_host_allowlist`, which takes the same entries.

**Response headers.** The `HTTP` tool returns every response header by name, in name order. The value of a header that may carry a credential reads `[redacted]`: `Set-Cookie`, `Set-Cookie2`, `Authorization`, `Proxy-Authorization`, and any name containing `token`, `secret`, `api-key` / `api_key` / `apikey`, `session`, `cookie`, `credential`, `password`, `jwt`, `bearer` or `auth`, or ending in `key` (case-insensitive). Kept readable by exact name: the challenges `WWW-Authenticate` and `Proxy-Authenticate`, `X-OAuth-Scopes`, `X-Accepted-OAuth-Scopes`, `Access-Control-Allow-Credentials` and `X-Author`. A whole pagination-token name stays readable too: `[X-][Ms-][Next-]Page-Token` or `[X-][Ms-]Continuation-Token` (so `x-ms-continuationtoken`, `Next-Page-Token` and `X-Next-Page-Token` are kept; `X-Access-Page-Token`, `X-Session-Page` and `Cursor-Secret` are not). A cursor header with no credential word in its name is never redacted. Rate-limit, `Location`, `Link`, `ETag` and request-id headers stay readable. `WebFetch` returns no headers.

For a single run, callers usually want to constrain further: this run is about scraping job listings from `linkedin.com` and `indeed.com`, that one is about reading from `bbc.co.uk`. Per-request narrowing exists for exactly this.

```http
POST /v1/runs
{
  "agent": "cv-adapter",
  "allowed_hosts": ["linkedin.com", "indeed.com"],
  "web_search_filter": "drop",       // optional; defaults to "drop"
  "segments": [...]
}
```

## Three-state `allowed_hosts`

| Field state           | Effective allowlist                                  |
|-----------------------|------------------------------------------------------|
| omitted (`null`)      | Operator's full static list (no narrowing)           |
| `[]` (empty array)    | **Deny all** — every HTTP / WebFetch call refuses    |
| `["a.com", "b.com"]`  | Operator list ∩ caller list                          |

Distinguishing `null` from `[]` matters: omitting the field means "I don't have an opinion, use the operator's list"; sending `[]` means "this run does no network calls".

## Intersection-only — caller can shrink, never widen

If the operator's static allowlist is `["api.linkedin.com"]` and the caller asks for `["evil.example", "api.linkedin.com"]`, the effective list is `["api.linkedin.com"]` — `evil.example` is silently dropped. The operator's policy is the floor; nothing the caller does can lift it. Suffix matching applies on both sides: `api.linkedin.com` is allowed under operator entry `linkedin.com`.

## Trust boundary

`allowed_hosts` MUST come from the trusted upstream caller, never from the model. The model can read its own `system` prompt and request body content but cannot construct a /v1/runs request. As long as the application calling loomcycle is the one supplying `allowed_hosts`, the threat model holds. **Don't pipe model-generated text into `allowed_hosts`** — that turns the policy into something the prompt can manipulate.

## `web_search_filter` for WebSearch

Brave Search returns whatever it found. With per-request narrowing in place, the model sees URLs it can't actually fetch, which wastes context tokens. Two options:

| `web_search_filter` | Brave behaviour preserved | Model sees results outside `allowed_hosts`? |
|---------------------|---------------------------|----------------------------------------------|
| `"drop"` (default when `allowed_hosts` is set) | Yes (Brave is paid) | No — non-matching results are filtered out, indices renumber |
| `"keep"`            | Yes                       | Yes — full result list passes through; caller filters downstream |

`drop` is the default because the typical agent is already context-constrained and showing it URLs it can't follow up on is wasteful. `keep` is for callers that want to see what Brave returned before applying their own narrowing logic (e.g. a UI that displays "we found N results on these other hosts too").

Filter mode is ignored when `allowed_hosts` is `null`.

## Session continuation

Continuations on `/v1/sessions/{id}/messages` re-supply `allowed_hosts` and `web_search_filter` per call. The list is **not** persisted on the session. This keeps "what hosts can this turn reach?" answerable from the request alone — no implicit state to chase. A continuation can change (typically narrow) the list as the conversation evolves.

## What this doesn't cover

- **Path-level filtering** (`example.com/api/v1/*` only) — out of scope; operators wanting that wire an HTTP MCP gateway in front.
- **Per-host method limits** (`linkedin.com` GET-only) — same reasoning.
- **Quota / rate limits per host** — orthogonal; belongs in a v0.4 hooks/observability story.
