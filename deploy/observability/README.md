# loomcycle observability: dashboards, alerts, collector

The dashboards, alert rules and collector configuration shipped with
loomcycle, versioned with the binary. Every `loomcycle_*` metric a
dashboard or rule here names is one `/metrics` serves: a Go test
(`TestObservabilityAssets_EveryMetricIsEmitted` in `internal/api/http`)
fails the build when one names a metric that is no longer emitted.

| File | What it is |
|---|---|
| `grafana/dashboards/loomcycle-overview.json` | Runs, failure rate, p95 duration, active runs and the queue; tokens and cost by tenant and model; provider outcomes and the rate-limited ratio; retries and fallbacks; tool calls; database pool; memory consolidation lag; trace-export drops. |
| `grafana/dashboards/loomcycle-genai.json` | Model calls: the OpenTelemetry GenAI semantic-convention histograms (`gen_ai.client.operation.duration`, `gen_ai.client.token.usage`, OTLP only) beside loomcycle's own time-to-first-token and model-call series. |
| `grafana/provisioning/dashboards.yaml` | Grafana provisioning for the two dashboards. |
| `prometheus/prometheus.yml` | Scrapes `/metrics` with a `metrics:read` token from a file (`credentials_file`), and loads the rules. |
| `prometheus/rules/loomcycle-alerts.yml` | Replica not scraped, HTTP and gRPC error ratios, run failure rate, provider error ratio, provider rate-limited ratio, a change with no audit record, queue saturated for 5 minutes, database pool waits, consolidation lag, dropped spans, token budget at 90 %. Each links to its section of the [alert runbook](#alert-runbook). |
| `alloy/config.alloy` | Grafana Alloy receiving OTLP from loomcycle behind a bearer check, tail-sampling traces (keep every failed run and every run slower than 30 s, 10 % of the rest) into Tempo, and forwarding OTLP metrics to Prometheus. |

## Metrics: /metrics or OTLP

`/metrics` carries the substrate (process, concurrency, provider lanes,
model throughput) and the in-process instruments: runs, tokens, cost,
provider requests, model calls, tool calls, database pools, consolidation
and token budgets. They are counted inside loomcycle, so they are right at
any trace sampling ratio, and a scrape runs no database scan (in cluster
mode it reads the per-user quota snapshot, one bounded query, as it always
has).

The same instruments go out over OTLP with `OTEL_METRICS_EXPORTER=otlp`
(and an endpoint): useful when the collector is the only thing that can
reach loomcycle. The GenAI convention histograms exist only on that path.
See `docs/CONFIGURATION.md`, "Metrics", for the catalogue, the labels and the
cardinality limit.

## Prometheus

The scrape set-up below requires the `metrics:read` scope and the optional
`LOOMCYCLE_METRICS_LISTEN` listener, which ship in the same release as these
files. On a loomcycle without them, `/metrics` answers only a
`substrate:admin` token (or `LOOMCYCLE_AUTH_TOKEN`): that works, but it puts
a credential that can mint tokens and pause the runtime in a file on the
monitoring host, so it is not recommended — upgrade instead.

1. Mint a scrape token that reaches `/metrics` and nothing else:

   ```sh
   curl -fsS -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" -H "Content-Type: application/json" \
     -d '{"op":"create","name":"prometheus","tenant_id":"ops","scopes":["metrics:read"]}' \
     https://loomcycle.example/v1/_operatortokendef
   ```

   Write the returned `token` into `/etc/prometheus/secrets/loomcycle.token`.
   Prometheus reads it on every scrape, so a rotation needs no restart. With
   `metrics:read` available, never scrape with an admin token. Or set
   `LOOMCYCLE_METRICS_LISTEN` and scrape that listener with no token (it is
   unauthenticated and leaves out the per-user series: keep it on a network
   only the scraper reaches).

2. Mount `prometheus/prometheus.yml` and `prometheus/rules/` into Prometheus
   (`/etc/prometheus/prometheus.yml`, `/etc/prometheus/rules/`).

### One tenant's Prometheus

A tenant operator (a `substrate:tenant` token) can give its own monitoring a
scrape token that reads only its tenant's series — runs, tokens, cost,
provider and tool calls labelled with its tenant, and nothing of the runtime
or of other tenants:

```sh
curl -fsS -H "Authorization: Bearer $TENANT_OPERATOR_TOKEN" -H "Content-Type: application/json" \
  -d '{"op":"create","name":"prom","scopes":["metrics:read"]}' \
  https://loomcycle.example/v1/_operatortokendef
```

The token is minted in the operator's tenant with `tenant_metrics` set, and
the same operator rotates (`{"op":"rotate","def_id":"…"}`) and retires it.
Use the same `prometheus.yml` with the token in its `credentials_file`. The
dashboards' runtime panels (process, lanes, concurrency) stay empty for such
a token: those series are the operator's.

## Grafana

Mount `grafana/dashboards/` at `/var/lib/grafana/dashboards/loomcycle` and
`grafana/provisioning/dashboards.yaml` under
`/etc/grafana/provisioning/dashboards/`. The dashboards pick the Prometheus
data source through their `datasource` variable. Prometheus with exemplar
storage (`--enable-feature=exemplar-storage`) and a Tempo data source turn the
OTLP path's exemplars into links from a latency point to its trace.

## Alloy

`alloy/config.alloy` reads `LOOMCYCLE_OTLP_TOKEN`, `TEMPO_ENDPOINT` and
`PROMETHEUS_REMOTE_WRITE_URL` from its environment. Point loomcycle at it
with `OTEL_EXPORTER_OTLP_ENDPOINT=http://alloy:4318` and the collector header
in a file (`LOOMCYCLE_OTEL_EXPORTER_OTLP_HEADERS_FILE`, holding
`Authorization=Bearer%20<token>`). Keep loomcycle's sampler at
`parentbased_always_on` so Alloy sees every trace it is to choose from.

Tail sampling judges a trace `decision_wait` (5 minutes here) after its
first span arrives, on the spans it has by then. A run that fails or runs
past the latency threshold after that point is judged on a partial trace
and kept only at the probabilistic rate, so set `decision_wait` above your
longest usual run. The trade-off is memory: Alloy holds every undecided
trace, so `num_traces` must cover `expected_new_traces_per_sec` x
`decision_wait` (100 000 covers about 300 new traces a second); past it the
oldest traces are judged early. The
remote-write target must accept writes (Prometheus:
`--web.enable-remote-write-receiver`).

## Alert runbook

What to do first when an alert of `prometheus/rules/loomcycle-alerts.yml`
fires. Each alert's `runbook_url` opens its section.

### LoomcycleReplicaDown

Prometheus cannot read `/metrics`. Ask the replica directly:

- `/healthz` does not answer: the process is down or unreachable. Read its
  last log lines and the container's or service's exit reason.
- `/healthz` answers and `/readyz` does not: it is up but cannot serve yet,
  most often because the database is unreachable.
- Both answer: the scrape is refused. Check the scrape token (retired or
  expired) and the address in `prometheus.yml`.

### LoomcycleHTTPErrorRateHigh

One class of routes answers many 5xx. See which statuses:

```promql
sum by (route, status) (rate(loomcycle_http_requests_total{status=~"5.."}[10m]))
```

- `503` on `runs`: the runtime is paused (`POST /v1/_resume` ends a pause), or
  what the route needs is not available. Before a planned pause of more than a
  few minutes, silence this alert and
  [LoomcycleGRPCErrorRateHigh](#loomcyclegrpcerrorratehigh) for its length.
- `500`: a fault in the server or its database. The log line at that time has
  the cause; `panic recovered in HTTP handler` is a bug to report.
- `502` or `504` on `llm`: a model provider. See
  [LoomcycleProviderErrorRateHigh](#loomcycleprovidererrorratehigh).

Several classes at once point at the database: see
[LoomcycleDBPoolWaiting](#loomcycledbpoolwaiting).

### LoomcycleGRPCErrorRateHigh

As above, for gRPC callers. The method and the code say where to look:

```promql
sum by (method, code) (rate(loomcycle_grpc_requests_total{code!="OK"}[10m]))
```

`Internal` with `grpc: handler panicked` in the log is a bug to report.
`Unavailable` on the calls that start runs: the runtime is paused, as for HTTP.

### LoomcycleRunFailureRateHigh

Open a few of the tenant's failed runs (the runs list, or traces with status
ERROR) and compare their errors. One provider in all of them: see the next
section. One agent: its definition or its tools. Every tenant at once: the
provider, the database or a new release.

### LoomcycleProviderErrorRateHigh

Check the provider's status page, then the network path from the replica. A
fallback candidate in the model's tier keeps runs going; without one, add it
or move the affected agents to another model.

### LoomcycleProviderRateLimited

Runs wait on retries. Raise the quota at the provider, lower what loomcycle
sends at once (`providers.<id>.max_concurrent`), or add a fallback.

### LoomcycleQueueSaturated

Runs wait for a slot. If the active runs are healthy, raise
`concurrency.max_concurrent_runs` or add a replica. If they do not end, look
for a slow provider or a stuck tool in the longest ones first.

### LoomcycleDBPoolWaiting

Requests wait for a database connection. Look for slow or blocked queries
(`pg_stat_activity`) before raising the pool size, and keep the sum over all
replicas under the database's own connection limit.

### LoomcycleConsolidationLagging

Memory consolidation has work and is not getting through it. Look in the log
for failed passes, and check the model it uses. Chats are not lost: they are
folded in when passes complete again.

### LoomcycleAuditUnrecorded

Someone's access was taken away and the audit store failed at that moment. The
change itself was made. Check the database, then that the audit trail holds the
change: its record is retried afterwards. The alert stays until the replica
restarts.

### LoomcycleSpansDropped

The trace collector is unreachable or slow. Traces have gaps; runs and metrics
are not affected.

### LoomcycleTokenBudgetNearlyUsed

At the hard limit the tenant's new runs are refused with 429. Raise the limit
(`PUT /v1/_limits`) or tell the tenant.

### Not covered: the age of a backup

Backups run outside loomcycle ([docs/BACKUP.md](../../docs/BACKUP.md)), so it
has no series for them. Let the backup job report its own success, for example
through node_exporter's textfile collector, and alert on that:

```yaml
- alert: LoomcycleBackupTooOld
  # Write my_loomcycle_backup_success_timestamp_seconds as the last step of
  # the backup job, after it checked the files.
  expr: time() - my_loomcycle_backup_success_timestamp_seconds > 36 * 3600 or absent(my_loomcycle_backup_success_timestamp_seconds)
```

## A demo stack

`examples/observability/grafana-tempo/` runs loomcycle with Postgres, an
OpenTelemetry Collector, Tempo, Prometheus, Loki and Grafana in one
`docker compose up`; its Grafana also loads the dashboards in this directory.
