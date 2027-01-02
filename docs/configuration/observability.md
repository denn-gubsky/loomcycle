# Observability

[All configuration pages](../CONFIGURATION.md)

| Variable | Default | Effect |
|---|---|---|
| yaml `metrics.enabled` | `false` | Not a variable: `true` samples process metrics (CPU, memory, goroutines, active runs) into the store while a run is active, served at `/v1/_metrics/*`. |
| yaml `metrics.sample_interval` | `5s` | Sampling interval, a duration; under `1s` stops the load. |
| yaml `metrics.collect_system` | `false` | `true` also samples system-wide CPU and memory (Linux only). |
| `LOOMCYCLE_METRICS_RETENTION_DAYS` | `7` | Days of samples kept; `0` keeps them all. |
| `LOOMCYCLE_METRICS_LISTEN` | unset | An address (`127.0.0.1:9464`, or `0.0.0.0:9464` inside a compose network) for a second plain-HTTP listener that serves only `GET`/`HEAD /metrics`, **with no authentication**; nothing else is served there. It omits every series that names a user (today `loomcycle_concurrency_per_user`, whose `user_hash` label the authenticated `/metrics` carries). For a scraper on the same host or a network only it reaches. Boot fails if the address cannot be bound, and warns when it is beyond loopback. The main listener's `/metrics` keeps its token. See [Scraping /metrics](#scraping-metrics). |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | unset | OTLP endpoint, a URL with its scheme (`http://otel-collector:4318`); setting it (or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`) turns on tracing (per run, iteration, provider and tool call). |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | `http/protobuf` | Or `grpc`. `OTEL_EXPORTER_OTLP_TRACES_PROTOCOL` wins when set. `http/json` is refused at startup. |
| `OTEL_EXPORTER_OTLP_HEADERS` | — | Collector headers as `key=value,key2=value2`. A secret: never interpolated into config, never nameable as a definition's secret source. |
| `OTEL_TRACES_EXPORTER` | `otlp` | A comma-separated list: naming `otlp` exports over OTLP; `none`, or only exporters loomcycle does not ship (`console`, `zipkin`), turns tracing off. Unsupported names are logged and ignored. |
| `OTEL_SDK_DISABLED` | `false` | `true` turns tracing off, a tenant's own trace export included. |
| `OTEL_TRACES_SAMPLER` | `parentbased_always_on` | `always_on`, `always_off`, `traceidratio`, `parentbased_always_on`, `parentbased_always_off` or `parentbased_traceidratio`. |
| `OTEL_TRACES_SAMPLER_ARG` | `1` | The ratio for the two ratio samplers, 0–1; anything else stops the startup. |
| `OTEL_SERVICE_NAME` | `loomcycle` | Service name on the spans. |
| `OTEL_RESOURCE_ATTRIBUTES` | — | Resource attributes as `key=value,...`; override loomcycle's defaults below. |
| `OTEL_PROPAGATORS` | `tracecontext,baggage` | `none` alone turns propagation off; other propagators (`b3`, `jaeger`, …) are logged and ignored. |
| `OTEL_BSP_MAX_QUEUE_SIZE` | `2048` | Spans waiting for export; past it they are dropped (and counted), never waited on. |
| `OTEL_BSP_MAX_EXPORT_BATCH_SIZE` | `512` | Spans per export call. |
| `OTEL_BSP_EXPORT_TIMEOUT` | `10000` | Milliseconds one export call may take. |
| `OTEL_BSP_SCHEDULE_DELAY` | `5000` | Milliseconds between exports. |
| `LOOMCYCLE_OTEL_EXPORTER_OTLP_HEADERS_FILE` | — | A file holding the collector headers (`key=value`, comma- or newline-separated, `#` comments, values URL-decoded), read once at startup so the secret stays out of the process environment. Setting it beside `OTEL_EXPORTER_OTLP_HEADERS` or `OTEL_EXPORTER_OTLP_TRACES_HEADERS`, or an unreadable file, stops the startup. |
| `LOOMCYCLE_OTEL_INBOUND_CONTEXT` | `parent` | What an authenticated caller's `traceparent` does: `parent` joins the run to the caller's trace, `link` starts a new trace linked to it (the caller cannot steer sampling), `ignore` reads nothing. |
| `LOOMCYCLE_OTEL_RAW_USER_ID` | off | `1` also puts the raw `loomcycle.user_id` on spans, beside `loomcycle.user_hash`. See "Users on spans". |
| `LOOMCYCLE_METRICS_CARDINALITY_LIMIT` | `2000` | Series one `/metrics` instrument may hold; past it new label sets fold into one series labelled `otel_metric_overflow="true"`. A value that is not a positive integer stops the startup. See "Metrics". |
| `LOOMCYCLE_METRICS_AGENT_LABEL` | off | `1` adds an `agent` label (the agent name) to `loomcycle_runs_total` and `loomcycle_tokens_total`. Only for a bounded agent catalogue. See "Metrics". |
| `OTEL_METRICS_EXPORTER` | `none` | `otlp` also exports the `/metrics` instruments over OTLP (needs `OTEL_EXPORTER_OTLP_ENDPOINT` or `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`, or the startup stops). A comma-separated list as the specification allows; a name loomcycle does not support (`prometheus`, `console`) is ignored with a warning. See "Metrics". |
| `LOOMCYCLE_ENVIRONMENT` | — | The `deployment.environment.name` resource attribute. |
| `LOOMCYCLE_TENANT_TELEMETRY` | off | `1` lets each tenant export its own traces, and its own series of the in-process metrics, to an OTLP collector of its own, beside the operator's export. Off, the `/v1/_telemetry` routes answer 404 `feature_disabled` and tracing is exactly as without it. See "Tenant telemetry export". |
| `LOOMCYCLE_TENANT_TELEMETRY_ALLOW_HTTP` | off | `1` accepts an `http://` collector endpoint (a lab without TLS). Off, only `https://`. A header credential can be bound only to an https endpoint, so an http one takes no headers. |
| yaml `observability.tenant_telemetry.allowed_hosts` | — | Not a variable: a yaml list of the hosts a tenant's endpoint may name, each exact (`otel.example.com`) or `"*.suffix"` (`"*.grafana.net"`, quoted, which does not match `grafana.net` itself). Empty allows any host the address guard lets through. An entry of any other shape stops the load. |
| `LOOMCYCLE_TENANT_TELEMETRY_MAX_RATIO` | `1` | The highest `sampler_ratio` a tenant may set, 0–1. |
| `LOOMCYCLE_TENANT_CONTENT_CAPTURE` | off | `1` lets a tenant turn on content capture: its runs' prompts, answers and tool calls, redacted and cut, on the spans its own collector receives (never the operator's). Read only with `LOOMCYCLE_TENANT_TELEMETRY` on. Off, a policy asking for `content_capture: on` is refused, and one stored with it on exports its traces without content. See "Tenant content capture". |
| `LOOMCYCLE_TRACE_URL_TEMPLATE` | — | An http(s) URL containing `{trace_id}`, e.g. `https://grafana.example/explore?traceId={trace_id}`: the Web UI's run view links each traced run there. Shown to every signed-in user who can see the run. Anything else stops the startup. |

## Tracing configuration

Tracing takes the standard OpenTelemetry environment. The OTLP exporter
reads `OTEL_EXPORTER_OTLP_*` (and the `_TRACES_` forms) itself:
`_ENDPOINT`, `_HEADERS`, `_TIMEOUT`, `_COMPRESSION`, `_CERTIFICATE`,
`_CLIENT_CERTIFICATE`, `_CLIENT_KEY` and `_INSECURE`, so TLS and mTLS to
the collector are configured there. loomcycle decides only whether tracing
is on, the protocol, the sampler, the resource and the queue bounds.

With tracing on, a value that would make it silently not work stops the
startup with an error naming the variable: an endpoint that is not an
http(s) URL with a host, an unknown protocol or sampler, a ratio outside
0–1, a non-positive batch bound, a malformed collector header (the error
gives the entry's position, never its content), or headers set both in the
environment and in a file. With tracing off, no `OTEL_*` value stops the
startup — the environment may be shared with other OpenTelemetry programs —
and unsupported ones are mentioned in one Info line. The
`LOOMCYCLE_OTEL_*` settings are always checked.

The resource carries `service.name=loomcycle`, `service.version` (the
binary's), `service.instance.id` (`LOOMCYCLE_REPLICA_ID`, the replica label
`/metrics` uses) and `deployment.environment.name` (`LOOMCYCLE_ENVIRONMENT`);
`OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES` override any of them.

A caller's trace context is read only from an authenticated request (a
bearer over HTTP or gRPC, a webhook whose signature verified, an accepted
A2A peer); open mode reads none. A run's `traceparent` goes on to the
operator's own MCP servers over HTTP (yaml, or saved with operator
authority), never to a model provider, a server a tenant registered, or the
HTTP and WebFetch tools. A sampled run's trace id is stored on the run and
returned as `trace_id` by get_run and the run's `started` event.

When the collector is unreachable, spans are dropped rather than waited on;
the outage is logged once (`otel: span export failing`), summarised every
five minutes, and its end logged (`otel: span export recovered`). `/metrics`
carries `loomcycle_otel_spans_ended_total`, `loomcycle_otel_spans_exported_total`,
`loomcycle_otel_spans_dropped_total` and
`loomcycle_otel_span_export_failures_total` (zeros while tracing is off). A
dropped span was discarded with the export queue full, sent in a batch whose
export failed, or rejected by a collector that accepted the rest of its batch
(an OTLP partial success: counted as an export that worked, its rejected spans
as dropped, and logged at most every five minutes).

## Metrics

`GET /metrics` serves two kinds of series in the Prometheus text format.
The substrate (process, concurrency, provider lanes, model throughput,
the trace-export pipeline, build info) is read from live state. After it
come in-process instruments, counted where the work happens: they are
right at any trace sampling ratio (a rate derived from exported spans sees
only the sampled runs), and a scrape still runs no database scan (the one
query it makes is the pre-existing per-user quota snapshot in cluster mode,
bounded by a 1 s timeout).

| Series | Labels | What it counts |
|---|---|---|
| `loomcycle_runs_total` | `tenant`, `status`, `trigger` | Runs that ended. `status` is the stored one: `completed`, `failed`, `cancelled`, `rejected` (`unknown` for a run whose end an internal error path never recorded). `trigger`: `http`, `grpc`, `mcp`, `schedule`, `webhook`, `a2a`, `subagent`, `resume` (a paused run resumed, or a queued run restarted after a reboot), `surface` (a member's event on a parked persistent surface, RFC IH P4b). |
| `loomcycle_run_duration_seconds` | `tenant`, `status` | Histogram of a run's wall time. |
| `loomcycle_runs_active` | `tenant` | Runs started and not yet ended on this replica. |
| `loomcycle_tokens_total` | `tenant`, `provider`, `model`, `type`, `key` | Tokens written to the usage ledger, counted at the ledger write (a row the store refused is in neither). `type`: `input`, `output`, `cache_read`, `cache_write`; `key` is who paid, as the ledger records it: `operator`, `tenant` or `user`. |
| `loomcycle_cost_usd_total` | `tenant`, `provider`, `model` | The ledger's cost, for calls priced in US dollars. |
| `loomcycle_provider_requests_total` | `provider`, `model`, `outcome` | HTTP requests (attempts) to model providers. `outcome`: `ok`, `rate_limited`, `overloaded`, `client_error`, `server_error`, `timeout`, `network`, `cancelled` — the attempt span's `error.type`. |
| `loomcycle_provider_request_duration_seconds` | `provider`, `model` | Histogram of the time to the response headers. |
| `loomcycle_provider_retries_total` | `provider`, `reason` | Requests retried after a rate limit; `reason` is `header` (the provider's Retry-After) or `schedule`. |
| `loomcycle_provider_fallbacks_total` | `from`, `to` | Runs moved mid-run from one `provider/model` to another. |
| `loomcycle_model_call_duration_seconds` | `provider`, `model`, `purpose` | Histogram of a model call from the request to the end of its stream, for every model call: `purpose` is `turn` (a run's own turn), `compaction`, `recap`, `summary`, `emit_state` or `gateway` (the LLM gateway and its OpenAI-compatible routes), as `loomcycle.model.purpose` on the span. |
| `loomcycle_model_ttft_seconds` | `provider`, `model`, `purpose` | Histogram of the time to the first streamed event, counted from the call's provider-lane admission when it finished (as `loomcycle.ttft_ms`). |
| `loomcycle_tool_calls_total` | `tool`, `outcome` | Tool calls. An MCP tool of a server the operator's config declares (yaml `mcp_servers:`) is `mcp:<server>`; one of a runtime-defined server (an `MCPServerDef`, a tenant's included) is `mcp`, so a tenant cannot add series by naming servers; a client tool is `client`, a name the run was not given `unknown`. `outcome`: `ok`, `error` (the tool failed), `is_error` (it answered with an error result). |
| `loomcycle_tool_call_duration_seconds` | `tool` | Histogram of a tool call's time. |
| `loomcycle_db_pool_open`, `_in_use`, `_idle` | `db` | The store's connection pool (`db="store"`; SQLite's `sql.DB`, Postgres's pgx pool). The per-scope SQL Memory databases are not reported. |
| `loomcycle_db_pool_wait_total`, `loomcycle_db_pool_wait_duration_seconds_total` | `db` | Acquires that waited for a free connection, and their total wait. |
| `loomcycle_memory_consolidation_lag_seconds` | `backend` | Now minus the watermark (the newest settled chat folded in) that the latest consolidation pass left its target at. Passes run only for targets with new work, so it also grows on an idle system and stays high just after a catch-up: it is a backlog only while `loomcycle_memory_consolidation_pending` is above 0 (the shipped alert asks for both). |
| `loomcycle_memory_consolidation_pending` | `backend` | Consolidation targets with work at the latest fan-out. |
| `loomcycle_token_budget_used_ratio` | `tenant`, `period` | A tenant's month-to-date use of its token budget (`period="month"`): of the hard limit, else the soft one. Only tenants with a tenant budget. |
| `loomcycle_http_requests_total` | `route`, `status` | HTTP requests answered, guards' refusals included. A stream counts when it closes, under the status it opened with, so a run that fails in its stream is a `200` here. `route` is a class: `runs` (runs, sessions, agents, team walks), `llm` (the gateway and its OpenAI-compatible routes, audio), `mcp`, `a2a`, `webhook` (inbound deliveries), `exposure` (a workspace program's own answers), `admin` (the other `/v1/_` routes), `api` (the other `/v1/` routes), `ui`, `health`, `other`. `status` is the code; `499` is a server error whose caller had already left, or whose request body did not arrive before its read deadline, `other` a number HTTP does not define. |
| `loomcycle_grpc_requests_total` | `method`, `code` | gRPC calls answered, streams when they end. `method` is the full name (`/package.Service/Method`), `code` the status code's name (`OK`, `Internal`, …); a server error whose caller had already left is `Canceled`. |
| `loomcycle_calc_refusals_total` | `error` | `Calc` tool calls refused, by error code (`syntax`, `domain`, `step_limit`, … — the codes `Context op=help topic=Calc/errors` lists, a closed set). A series appears with its first refusal. A high `syntax` or `type` rate means agents write expressions the language does not take; `step_limit` or `time_limit`, that they compute by brute force. |
| `loomcycle_audit_unrecorded_total` | `action` | Changes that took access away (a token retired, a user disabled or deleted) although their audit record could not be written ahead. `action` is the audited action, or `other`. A series appears with the first such change and lasts until the replica restarts; any value above 0 means the audit store failed (the shipped alert). |

A run, a user, a session or (by default) an agent is never a label. A
`model` label (on the token, cost, provider-request and model-call series,
and a fallback's `from`/`to`) names only models the operator configured:
`defaults.model`, the `models:` aliases and the models they point at,
`tiers`, `user_tiers`, yaml agents and the `pricing` table; re-read after a
config reload. A model only a `model_pattern` admits is labelled with the
pattern itself (`model="claude-haiku-*"`), since anyone can name a string
the pattern matches. Any other model — a gateway
caller's pinned model, a tenant-authored agent's — is counted as
`model="other"`, so no caller can grow the series set. A `provider` label is
always one the registry resolved.
`LOOMCYCLE_METRICS_AGENT_LABEL=1` adds `agent` (the agent name) to
`loomcycle_runs_total` and `loomcycle_tokens_total`, for a deployment with a
bounded agent catalogue. Every instrument holds at most
`LOOMCYCLE_METRICS_CARDINALITY_LIMIT` series (default 2000); past it, new
label sets are counted in one series labelled `otel_metric_overflow="true"`,
so totals stay right while the breakdown stops growing. The limit is
permanent for the process: series are cumulative and none expire until a
restart, so once an instrument is full every label set that appears later
lands in the overflow series, a tenant's included. With many active tenants
(roughly the limit divided by the series one tenant adds to an instrument:
for `loomcycle_tokens_total`, one per provider, model, `type` and `key`), the
tenants seen last are counted only in that overflow series, which carries no
`tenant` label: a scrape confined to such a tenant, and its own metric push
(see "Tenant telemetry export"), show nothing for it. Raise
`LOOMCYCLE_METRICS_CARDINALITY_LIMIT` for a deployment with that many
tenants, at the cost of the memory each series holds. Each series also
carries `replica_id` when `LOOMCYCLE_REPLICA_ID` is set, like the substrate
series.

`loomcycle_concurrency_per_user` (emitted only when the per-user cap is on)
names each user by `user_hash`, the keyed hash its spans carry as
`loomcycle.user_hash`, not by `user_id`: a scrape lands in a monitoring
system, outside the reach of erasure. With no `LOOMCYCLE_SECRET_KEY` there
is nothing to key the hash with and the series is left out. A query on
`loomcycle_concurrency_per_user{user_id=...}` must move to `user_hash`
(`loomcycle otel user-hash <tenant> <user>` prints it).

A reader confined to a tenant sees only the series labelled with its own
tenant: none of another tenant's, none of the operator-wide substrate (process,
lanes, semaphore, pools, export pipeline) and none without a tenant label (the
provider, tool and overflow series). Every token that reaches `/metrics` today
is an operator's and sees everything.

**OTLP export.** `OTEL_METRICS_EXPORTER=otlp` also exports the same
instruments over OTLP, plus the OpenTelemetry GenAI semantic-convention
histograms `gen_ai.client.token.usage` and `gen_ai.client.operation.duration`
(those only on this path). Off by default, also when traces are exported. It
needs `OTEL_EXPORTER_OTLP_ENDPOINT` or `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`,
an absolute http(s) URL, or the startup stops; an unsupported exporter name in
`OTEL_METRICS_EXPORTER` is ignored with a warning. The protocol is `OTEL_EXPORTER_OTLP_METRICS_PROTOCOL`,
else `OTEL_EXPORTER_OTLP_PROTOCOL` (`http/protobuf` or `grpc`); the exporter
reads the rest of `OTEL_EXPORTER_OTLP_*` and its `_METRICS_` forms itself
(headers, TLS, timeout, compression), and the reader
`OTEL_METRIC_EXPORT_INTERVAL` / `OTEL_METRIC_EXPORT_TIMEOUT` (milliseconds,
defaults 60000 / 30000). `LOOMCYCLE_OTEL_EXPORTER_OTLP_HEADERS_FILE` applies
too (read once, shared with traces), and is refused beside
`OTEL_EXPORTER_OTLP_HEADERS` or `OTEL_EXPORTER_OTLP_METRICS_HEADERS`; a
malformed header entry stops the startup without quoting it. With export off,
these values are not read and cannot stop the startup. Points carry
exemplars with the `trace_id` of a sampled run (the SDK's trace-based filter,
`OTEL_METRICS_EXEMPLAR_FILTER`). A failing collector is logged once
(`otel: metric export failing`), summarised every five minutes, and its
recovery logged; the next export carries the cumulative totals again.

Dashboards, alert rules and a collector configuration for these series ship
in [`deploy/observability/`](../../deploy/observability/). Every alert links to
its section of the [alert runbook](../../deploy/observability/README.md#alert-runbook).

## Sampling per tenant

A trace a tenant's work starts can be sampled at a ratio of that tenant's,
in place of the `OTEL_TRACES_SAMPLER` ratio — keep every trace of one
tenant while sampling the rest:

```yaml
observability:
  tracing:
    tenant_sampler_ratios:
      acme: 1      # every acme run
      beta: 0.1    # one beta run in ten
```

The yaml is the only source (a bad tenant id or a ratio outside 0–1 stops the
load). The ratio applies to every span that
starts a trace and names its tenant (`loomcycle.tenant`): a run's span, a
memory consolidation pass, a tool call made outside a run (the MCP, HTTP and
gRPC tool surfaces), and a model gateway call (`/v1/_llm/chat`,
`/v1/chat/completions`). A span with a parent follows the decision already
made for its trace — a run that joins a caller's trace (`traceparent`), a
sub-agent's run, everything under a run — and a tenant not listed uses the
global sampler. Keys are tenant ids, ratios 0–1;
anything else stops the startup. Read at startup; a config reload does not
change it.

To keep failed and slow runs whatever the ratio, sample at the collector
instead (the OpenTelemetry Collector's or Alloy's tail-sampling processor:
keep `status=ERROR`, keep `loomcycle.run` spans longer than your threshold,
sample the rest). A failed or cancelled run's span is an error; a tool call
that returned an error result is not (it sets `loomcycle.tool_is_error`).

## Users on spans

A span names a run's user by `loomcycle.user_hash`: the first 16 hex
characters of HMAC-SHA256 over the tenant id and the user id, each preceded by
its length in bytes as a 4-byte big-endian number, keyed by a key derived from
`LOOMCYCLE_SECRET_KEY` (HKDF, its own label). The hash is stable, so one
user's traces are still found together, but the trace backend never holds the
user id. To find a user's traces, run the command with `LOOMCYCLE_SECRET_KEY`
set in the environment, as it is for the server (never type the key on the
command line, where the shell history keeps it):

```sh
loomcycle otel user-hash acme alice
```

and search `loomcycle.user_hash=<printed value>`. The command prints the hash
and nothing else; it never prints the key. Rotating the secret key
changes every hash; traces recorded before the rotation keep the old ones. To
find those, run the command with the old key as `LOOMCYCLE_SECRET_KEY`.

`LOOMCYCLE_OTEL_RAW_USER_ID=1` adds the raw `loomcycle.user_id` beside the
hash. Without `LOOMCYCLE_SECRET_KEY` there is nothing to key the hash with:
spans carry the raw `loomcycle.user_id` alone, and the startup logs a warning
saying so (only when tracing is on). A query on `loomcycle.user_id` written
before this change matches nothing once a secret key is set.

## Renamed tracing variables

The four `LOOMCYCLE_OTEL_*` tracing variables are retired, with no fallback:
setting only one of them leaves tracing off. Rename them:

| Retired | Use |
|---|---|
| `LOOMCYCLE_OTEL_EXPORTER_OTLP_ENDPOINT` (retired) | `OTEL_EXPORTER_OTLP_ENDPOINT`. The value now keeps its scheme: `http://otel-collector:4318`, not `otel-collector:4318`. |
| `LOOMCYCLE_OTEL_EXPORTER_OTLP_HEADERS` (retired) | `OTEL_EXPORTER_OTLP_HEADERS`, or a file named by `LOOMCYCLE_OTEL_EXPORTER_OTLP_HEADERS_FILE`. The retired name stays an infrastructure secret: it is never interpolated, in case a stale value is still set. |
| `LOOMCYCLE_OTEL_SERVICE_NAME` (retired) | `OTEL_SERVICE_NAME`. |
| `LOOMCYCLE_OTEL_TRACES_SAMPLER_RATIO` (retired) | `OTEL_TRACES_SAMPLER=parentbased_traceidratio` with `OTEL_TRACES_SAMPLER_ARG=<ratio>`. An out-of-range ratio now stops the startup instead of being clamped. |

## Tenant telemetry export

With `LOOMCYCLE_TENANT_TELEMETRY=1`, a tenant operator (or an admin, for any
tenant) can point loomcycle at the tenant's own OTLP collector, and that tenant's
spans (and, with `metrics` in `signals`, its own metric series) are exported
there as well as to the operator's collector. Nothing else changes: the
operator keeps its own export, its sampling and its resource.

A tenant's destination receives only spans stamped with its own
`loomcycle.tenant`; a span with no tenant (substrate work) is never sent to a
tenant, and neither is any span of a no-trace run. Each span is sent as the
tenant's copy: the resource is only `service.name`, `service.version` and
`loomcycle.tenant` (never the operator's host, replica or
`OTEL_RESOURCE_ATTRIBUTES`), the attributes are only those classified as the
tenant's (run, agent, model, token and tool attributes and the `gen_ai.*` ones,
not the operator's lane waits or code hashes), and error text is left out.

The endpoint must be `https://` (unless `LOOMCYCLE_TENANT_TELEMETRY_ALLOW_HTTP`)
and, when `observability.tenant_telemetry.allowed_hosts` is set in the yaml, one of those hosts.
The collector's headers live in a tenant credential (`headers_credential`)
whose value is the header block (`authorization=Basic …,x-scope-orgid=…`),
restricted by its `allowed_urls` to the endpoint; a credential that may be
sent anywhere is refused. Every connection goes through the same address guard
as the HTTP tool (`LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST` exempts what it
exempts), redirects are never followed, and the operator's
`OTEL_EXPORTER_OTLP_*` headers and certificates are never sent to a tenant's
collector.

With the operator's own tracing off (no `OTEL_EXPORTER_OTLP_ENDPOINT`), turning
tenant export on installs a recording tracer where there was none: every span
the sampler keeps is built and ended for every run, whether or not its tenant
has a destination, a small CPU and allocation cost per span. Those spans go to
tenants only: runs record no trace id (there is no operator trace to link
to) and no `traceparent` is sent to MCP servers. That tracer samples with the
operator's `OTEL_TRACES_SAMPLER` / `OTEL_TRACES_SAMPLER_ARG`, read and checked
as they are with tracing on (a bad value stops the startup).
`OTEL_SDK_DISABLED=true` turns off tenant trace export as well: no span is
recorded for anyone, and the startup logs a warning saying so.

Each tenant has its own bounded queue; a slow or unreachable collector drops
that tenant's spans (counted) and holds up nobody else's, and no run ever waits
on an export. Exports share 16 slots on a replica, and one tenant holds at most
two of them at once (span batches, metric pushes and tests together), so a few
tenants whose collectors never answer cannot take every slot; an export that
finds no slot within a second is dropped as busy and counted. `/metrics` counts the exports per tenant:
`loomcycle_tenant_telemetry_exported_total`, `…_dropped_total`,
`…_export_failures_total`, and `loomcycle_tenant_telemetry_pipelines`.

With `metrics` in `signals`, the tenant's own series of the in-process
instruments (the `loomcycle_*` families of `/metrics`: runs, tokens and cost,
model and tool calls, its own export counters) are pushed to
`<endpoint>/v1/metrics` (or over gRPC) every 60 seconds, as cumulative OTLP
metrics under the same minimal resource as its spans. They are exactly the
series a tenant's confined `/metrics` scrape shows: a series without a
`tenant` label (database pools, provider attempts, the overflow series),
another tenant's, one naming a user, and the GenAI convention histograms are
never sent, and exemplars are left out. No instrument is added for it: each
interval reads the instruments once and splits them by tenant. A push goes
through the same address guard, header credential, export slots and timeout
as a span export, one in flight per tenant, so a hung collector delays no
other tenant. A tenant whose series have not changed for 10 minutes stops
being pushed (the values it last received stand) until they change again; at
most 256 tenants are pushed at once on
a replica, and the last values are pushed when the process stops. A failed
push counts in `export_failures` and reads `metrics: <category>` in
`last_error`, which only a later successful push clears;
`loomcycle_tenant_telemetry_metric_pushes_total{tenant,outcome}` counts pushes
on `/metrics`. The header credential's `allowed_urls` must cover the URL of
every signal sent: a credential bound to `<endpoint>/v1/traces` alone is
refused for a policy that pushes metrics.

Setting it up, as the tenant operator (an admin adds `"tenant": "<id>"`, or
`?tenant=` on the other routes):

```sh
# 1. The collector headers, as a tenant credential bound to the endpoint.
curl -X POST "$LOOMCYCLE/v1/_credentialdef" -H "Authorization: Bearer $TOKEN" \
  -d '{"op":"create","scope":"tenant","name":"otel-headers","value":"authorization=Basic …,x-scope-orgid=acme","allowed_urls":["https://otlp.example.net/otlp"]}'
# 2. The policy.
curl -X PUT "$LOOMCYCLE/v1/_telemetry" -H "Authorization: Bearer $TOKEN" \
  -d '{"endpoint":"https://otlp.example.net/otlp","headers_credential":"otel-headers"}'
# 3. One test span (and, with metrics, one test metric), answered at once:
#    {"test":{"ok":true,...}} or a category of failure.
curl -X POST "$LOOMCYCLE/v1/_telemetry:test" -H "Authorization: Bearer $TOKEN"
# What is set, and this replica's status (exported, dropped, the last error).
curl "$LOOMCYCLE/v1/_telemetry" -H "Authorization: Bearer $TOKEN"
# Stop.
curl -X DELETE "$LOOMCYCLE/v1/_telemetry" -H "Authorization: Bearer $TOKEN"
```

The same operations are the `TenantTelemetry` gRPC call, the `telemetry` MCP
tool, `getTelemetry` / `setTelemetry` / `deleteTelemetry` / `testTelemetry`
in the TypeScript client, their Python twins, and Settings → Telemetry in the
Web UI. `protocol` is `http/protobuf` (spans posted to `<endpoint>/v1/traces`)
or `grpc`; `signals` is `traces` (the default), `metrics` or both;
`sampler_ratio` (0–1, at most `LOOMCYCLE_TENANT_TELEMETRY_MAX_RATIO`, default
1 or the cap) is the share of the tenant's traces it receives (see "Sampling
for two destinations" below; a destination without `traces` has no ratio and
raises no spans). A set is written to the audit log
(`tenant_telemetry_set`) before it takes effect and is refused when the record
cannot be written; a delete is recorded as `tenant_telemetry_delete`.

**Sampling for two destinations.** A trace is sampled once, when it starts,
and each destination then keeps its own share by trace id. A span that starts
a trace of a tenant with a destination is sampled when the operator's sampler
(`OTEL_TRACES_SAMPLER`, or the tenant's ratio in "Sampling per tenant") keeps
it, or when its trace id falls under the tenant's `sampler_ratio`. The
operator's collector receives exactly the spans its own sampler keeps: a trace
sampled only because of the tenant's ratio is marked as such and never
exported to the operator, nor counted in its export statistics, nor linked
from a run (no trace id is recorded) or propagated to an MCP server. The
tenant's collector receives a span only when its trace id falls under the
tenant's ratio, by the same test `traceidratio` uses. Both tests depend on the
trace id alone, so each destination receives whole traces, never fragments
(where the operator's sampler is not parent-based, a child span it would drop
is still kept for the tenant). The operator's volume does not change when a
tenant raises its ratio; what grows is the number of spans recorded in the
process, bounded by `LOOMCYCLE_TENANT_TELEMETRY_MAX_RATIO`. Spans under a
caller's trace (`traceparent`) follow the operator's decision and are only
thinned, never raised; a no-trace run is never raised. A trace is decided at
its root, so a run whose span has a parent the operator's sampler dropped
gets no raise either: a run a webhook starts (its parent is the
`webhook.receive` span, which names no `loomcycle.tenant` and so is sampled
by the operator's sampler alone), and a run under a caller's unsampled
`traceparent`. The tenant's ratio applies to those runs only as far as the
operator's sampler kept their trace. A new ratio applies to
traces that start after it reaches the replica; one in progress keeps its
start-time decision, and may be cut short on the tenant's side if the tenant
lowered its ratio meanwhile.

A failed export, in the test's answer and in the status's `last_error`
alike, is reported as a category only — `blocked` (the address guard refused
every address), `dns`, `connect`, `timeout`, `tls`, `redirect` (never
followed), `http_<status>`, `grpc_<code>`, `rejected` (the collector took the
request and refused the span), `busy` (every export slot was held) or
`export_failed` — never the addresses, the network error's text or the
collector's answer; the operator's log keeps the error itself, scrubbed of
header values. A tenant may run one test every 10 seconds on each replica (a
second is refused, `429 rate_limited`), and a test takes one of the 16 export
slots every tenant shares.

With `LOOMCYCLE_TENANT_TELEMETRY_ALLOW_HTTP` an `http://` endpoint is accepted,
but it can carry no header credential: a credential's `allowed_urls` are
https-only, so none can be bound to it. With the gate off, the Web UI hides the
Telemetry page and the MCP server does not list the `telemetry` tool.

A stored policy is held to the operator's rules every time it is used, not
only when it was set: after the operator removes a host from
`observability.tenant_telemetry.allowed_hosts`, takes the http override away or
lowers the ratio cap, a policy that no longer passes stops exporting and its
status says `policy no longer valid: <reason>`. A snapshot carries the policies
(never the header credential, which stays behind like every sealed
credential); a restore keeps only those the target's rules allow, and a
restored policy that names a header credential exports once the tenant stores
that credential again on the target. The status is per replica; each replica
re-reads the policies and their credentials every minute, so a rotated or
expired header credential is picked up within a minute.

## Tenant content capture

Off by default, behind two gates: the operator sets
`LOOMCYCLE_TENANT_CONTENT_CAPTURE=1`, and the tenant sets
`"content_capture": "on"` on its policy (optionally `"content_max_chars"`,
256–65536, default 4096). Content travels on spans, so the policy's `signals`
must include `traces`: a metrics-only policy asking for capture is refused, and
one stored that way exports its metrics without content. A run of that tenant then records, on the spans its
collector receives, what the model was given and answered and what its tools
were called with and returned, as the GenAI semantic conventions (release
1.41.0) name them: `gen_ai.system_instructions`, `gen_ai.input.messages` and
`gen_ai.output.messages` on `loomcycle.model.call`, and
`gen_ai.tool.call.arguments` and `gen_ai.tool.call.result` on
`loomcycle.tool.call`.

- **Only the tenant's collector gets it.** The operator's exporter strips every
  one of those keys before export, whatever the tenant's policy; the operator's
  copy of a span is what it was without capture.
- **Redacted, then cut.** Each value passes the same redactor the stored
  transcript does (the operator's secret env values, credentials resolved for
  the tenant's runs, secrets a run observed, the secret-shaped patterns, signed
  URL parameters; a `credentialdef` value and a `crypto` plaintext by field)
  before it is serialised, and each attribute is then cut to
  `content_max_chars` characters with a `…[truncated N chars]` marker (a cut
  value is no longer valid JSON). Images and other binary attachments are
  recorded as `{"type", "media_type", "bytes"}`, never their data. With
  `LOOMCYCLE_REDACT_SECRETS=0` nothing is captured.
- **Not for every run.** A no-trace run captures nothing and sends nothing, and
  neither does content a no-trace sub-run handed its parent (recorded as
  `[content not retained]`). An agent whose definition says
  `telemetry: { content_capture: never }` never captures, whatever its
  tenant's policy; a fork cannot take that away, and no run request can
  change it. It takes its spawn tree with it: a sub-run of a never run (at any
  depth) captures nothing whatever its own agent says, and a never sub-run's
  answer is recorded as `[content not captured]` on its parent's tool span and
  in the parent's later captured model input (the parent still reads and
  stores it). Otherwise a sub-run decides for its own agent. A resumed
  sub-run reads `never` back from its ancestors' runs, and captures nothing
  when any of them cannot be read. Two places can still carry a never
  sub-run's answer, reworded, into what its capturing parent captures: a
  stateful parent's state, which copies what its tools returned, and a
  compaction summary of the parent's history. An agent whose sub-runs'
  answers must never leave belongs under a parent that is `never` itself.
- **Stops when the tenant turns it off.** Whether a run may capture is decided
  when it starts, and every recording then asks again whether the tenant still
  captures: turning capture off (or deleting the policy) stops it at once for
  runs already going too. A span batch leaving for the collector carries
  content only while the destination, as it is then, captures; a destination
  set without capture never receives any, even from a run that started under
  the old one.
- **Outside erasure.** Content in the tenant's backend is beyond loomcycle's
  reach, as content in the operator's is. Each replica records, at most once a
  minute per tenant, that capture was used (a run that cannot be recorded
  captures nothing, and after a failed write the tenant's runs start without
  capture for 30 seconds before it is tried again; a long run moves the
  record's last time while it records, in the background), and a subject erasure's report and result name the window:
  "content exported to the tenant telemetry destination between <first> and
  <last>". The Web UI says so where capture is turned on.
- **Audited.** A set's audit record carries its `telemetry_content_capture`.

Capture costs CPU in proportion to what each model call is shown: every
message of the conversation is redacted and serialised on every call, before
the field is cut.

## Scraping /metrics

`GET /metrics` is the Prometheus text endpoint. It needs a token, and two kinds reach it: `substrate:admin` (the legacy `LOOMCYCLE_AUTH_TOKEN` counts as one) and the single-purpose **`metrics:read`**. Give Prometheus the second: it opens no other route, so a leaked scrape file exposes the metrics and nothing more.

```bash
loomcycle operator-token create --name prometheus --tenant ops --scopes metrics:read
```

(`POST /v1/_operatortokendef {"op":"create","name":"prometheus","tenant_id":"ops","scopes":["metrics:read"]}` with an admin token does the same.) Point Prometheus at a file holding the token, not at the token itself; Prometheus re-reads `credentials_file` on every scrape:

```yaml
scrape_configs:
  - job_name: loomcycle
    metrics_path: /metrics
    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/loomcycle.token
    static_configs:
      - targets: ["loomcycle:8787"]
```

**Rotating it** needs no restart on either side:

1. Mint a new `metrics:read` token (a new name, or `operator-token rotate`, which keeps the old secret working for its grace window).
2. Write the new token into the file Prometheus reads. The next scrape uses it.
3. Retire the old token (`operator-token retire`). Both work in between, so no scrape fails.

**A tenant's own scrape token.** A `metrics:read` token holding the **`tenant_metrics`** restriction reads only its own tenant's series: the instrument series labelled with its tenant (`loomcycle_runs_total`, `loomcycle_tokens_total`, cost, provider and tool calls …) and none of the runtime-wide ones — no process, concurrency, lane, throughput, pool, export-pipeline or `build_info` series, and no other tenant's. A tenant operator (`substrate:tenant`) may mint one, and only that, for its own tenant, over HTTP, gRPC or MCP:

```bash
curl -fsS -H "Authorization: Bearer $TENANT_OPERATOR_TOKEN" -H "Content-Type: application/json" \
  -d '{"op":"create","name":"prom","scopes":["metrics:read"]}' \
  https://loomcycle.example/v1/_operatortokendef
```

The token lands in the operator's own tenant with `tenant_metrics` set; `tenant_id`, when given, must be that tenant, and `tenant_metrics: false` is refused. Its name is stored as `u-metrics-<name>` (names in that namespace may repeat across tenants, so a create is never refused for a name another tenant holds), and its subject is a machine's: it defaults to `metrics-<name>`, an explicit one must start with `metrics-`, and one a user of the tenant holds is refused. A tenant holds at most **32** live scrape tokens (a retired one frees its place). Its lifetime (`ttl_seconds`) is held to the minting token's own: a lifetime past it is refused, an unasked one ends with it. The same operator lists (`op:"list"`, every scrape token of its tenant, or one name's history), reads (`get`), rotates and retires them by `def_id` or name; a rotation keeps the tenant and the restriction, ends no later than the rotating token, and takes a `grace_seconds` no longer than the server's default. A retired token cannot be rotated (on every path, an admin's too), and neither a rotation nor a retire moves a token's end later. Every other token — an admin's, another tenant's, or a `metrics:read` token without the restriction — answers as a token that does not exist, and every other scope set or field is refused. A member token is refused the route. Under `LOOMCYCLE_ACL` each op asks its own verb of `principal:token:metrics` (`mint` for create and rotate, `manage` for retire, `read` for get and list); the tenant-operator baseline allows them, and an explicit deny refuses that op. An admin's token ops ask the same verbs of `principal:token:*`, and the route itself (and the `OperatorTokenDef` RPC) asks only `read principal:token:*`. **Changed:** the route used to ask `mint principal:token:*`, so a `deny mint principal:token:*` refused every op; it now refuses create and rotate, while `get` and `list` of token metadata (never a secret) stay open to that subject — add a `deny read principal:token:*` to refuse those too. An admin may also mint a confined scrape token by passing `"tenant_metrics": true` (`operator-token create --tenant-metrics`), which is refused on any token whose scopes are not exactly `["metrics:read"]`. A `metrics:read` token without the restriction keeps the full view whatever its tenant, so a scrape token minted earlier is unchanged. The Web UI's Tokens page stays the admin's: it lists every token. A single-purpose credential (`metrics:read`, `scim:provision`, `auth:manage`), whoever mints it, is no person: its create provisions no identity documents for its subject and does not close the subject's manager-issued password links.

**The scope gate comes before the access-control rules.** A route's scope is checked first and the ACL is asked only of a request the scope admitted. So under `LOOMCYCLE_ACL` an explicit deny on `read runtime:metrics` refuses `/metrics` to a token holding `metrics:read` or `substrate:admin`, but no rule can grant `/metrics` to a token holding neither: an allow on `runtime:metrics` bound to a member or tenant token changes nothing. Under `enforce` a `metrics:read` token needs no rule of its own: its class baseline, `builtin:metrics-reader`, allows `read runtime:metrics`.

**Without a token.** `LOOMCYCLE_METRICS_LISTEN=<host:port>` opens a second plain-HTTP listener that serves only `GET`/`HEAD /metrics`, with **no authentication**; nothing else is served there. It is for a scraper on the same host (`127.0.0.1:9464`) or on a network only it reaches (`0.0.0.0:9464` inside a compose network that publishes no port). Boot fails when the address cannot be bound, logs the address, and warns when it is not loopback, since anyone who reaches the port reads it. It serves the operator-wide view **less every series that names a user**: `loomcycle_concurrency_per_user` (its `user_id` label) appears only on the authenticated `/metrics`. The main listener's `/metrics` keeps its token either way.
