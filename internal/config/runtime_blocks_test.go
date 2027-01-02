package config

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const minimalQueueYAML = `
defaults: { provider: anthropic, model: claude-sonnet-4-6 }
`

// A block of the runtime's own settings that cannot be applied stops the load,
// and the error names the key.
func TestLoad_RefusesARuntimeBlockItCannotApply(t *testing.T) {
	for _, c := range []struct{ yaml, want string }{
		{"concurrency: { max_queued_runs_per_user: -1 }", "max_queued_runs_per_user"},
		{"concurrency: { max_concurrent_runs_per_tenant: -1 }", "concurrency.max_concurrent_runs_per_tenant"},
		{"cluster: { session_lock: leases }", "cluster.session_lock"},
		{"cluster: { sesion_lock: lease }", "sesion_lock"},
		// 50ms for 5s is a likely typo, and a sample row many times a second. The
		// old variable floored it in silence.
		{"metrics: { sample_interval: 50ms }", "metrics.sample_interval"},
		{"metrics: { sample_interval: 5000 }", "not a duration"},
		{"metrics: { sample_interval: -5s }", "negative"},
		{"metrics: { enabled: 1 }", "into bool"},
		{"observability: { tracing: { tenant_sampler_ratios: { acme: 2 } } }", "from 0 to 1"},
		{`observability: { tracing: { tenant_sampler_ratios: { "a/b": 1 } } }`, "not a tenant id"},
		// A host name or *.suffix, and nothing else.
		{`observability: { tenant_telemetry: { allowed_hosts: ["a*.b"] } }`, "observability.tenant_telemetry.allowed_hosts"},
		{`observability: { tenant_telemetry: { allowed_hosts: ["*"] } }`, "observability.tenant_telemetry.allowed_hosts"},
		{`observability: { tenant_telemetry: { allowed_hosts: ["*.a.*"] } }`, "observability.tenant_telemetry.allowed_hosts"},
		{`observability: { tenant_telemetry: { allowed_hosts: [""] } }`, "observability.tenant_telemetry.allowed_hosts"},
		{"memory: { node_stats: { interval: soon } }", "memory.node_stats.interval"},
		{"memory: { node_stats: { interval: -1h } }", "memory.node_stats.interval"},
		{"memory: { projection: { interval: soon } }", "memory.projection.interval"},
		{"memory: { projection: { interval: -1h } }", "memory.projection.interval"},
		{"memory: { projection: { refit_after: -1h } }", "memory.projection.refit_after"},
		{"memory: { projection: { sample_max: -1 } }", "memory.projection.sample_max"},
		{"memory: { projection: { method: tsne } }", "memory.projection.method"},
		{"memory: { projection: { method: UMAP } }", "memory.projection.method"},
		{"memory: { projection: { umap_sample_max: -5 } }", "memory.projection.umap_sample_max"},
		// The Postgres store splices this name into DDL.
		{`memory: { fulltext: { config: "english'); DROP TABLE memory; --" } }`, "memory.fulltext.config"},
		{"memory: { fulltext: { config: two words } }", "memory.fulltext.config"},
	} {
		t.Run(c.yaml, func(t *testing.T) {
			refuseYAML(t, yamlDefaults+c.yaml+"\n", c.want)
		})
	}
}

// The default queue depth of 32 has room for two users' full queues, and a
// provider queue with no depth of its own takes it.
func TestConcurrency_DefaultsAndYAML(t *testing.T) {
	for _, c := range []struct {
		yaml                                          string
		perUser, queuedPerUser, perTenant, queue, prv int
	}{
		{"", 0, 16, 0, 32, 32},
		{"max_queued_runs_per_user: 0", 0, 0, 0, 32, 32}, // 0 is kept: refuse at once over the cap
		{"max_concurrent_runs_per_user: 4, max_queued_runs_per_user: 2, max_concurrent_runs_per_tenant: 20, provider_queue_depth: 7", 4, 2, 20, 32, 7},
	} {
		got := mustLoadYAML(t, yamlDefaults+"concurrency: { "+c.yaml+" }\n").Concurrency
		if got.MaxConcurrentRunsPerUser != c.perUser || got.MaxQueuedRunsPerUser != c.queuedPerUser || got.MaxConcurrentRunsPerTenant != c.perTenant ||
			got.MaxQueueDepth != c.queue || got.ProviderQueueDepthOrDefault() != c.prv {
			t.Errorf("%q: %+v, want %+v", c.yaml, got, c)
		}
	}
}

func TestCluster_SessionLock(t *testing.T) {
	for yaml, want := range map[string]string{
		"":                                    "",
		"cluster: { session_lock: lease }":    "lease",
		"cluster: { session_lock: advisory }": "advisory",
	} {
		if got := mustLoadYAML(t, yamlDefaults+yaml+"\n").Cluster.SessionLock; got != want {
			t.Errorf("%q: session_lock = %q, want %q", yaml, got, want)
		}
	}
}

// In cluster mode each computing continuation pins a pool connection, so a
// run limit the pool cannot cover is warned about at load: boot logs it and
// `loomcycle doctor` reports it. The load itself still succeeds.
func TestLoad_WarnsWhenTheClusterPoolCannotCoverTheRunLimit(t *testing.T) {
	for _, c := range []struct {
		name    string
		replica string
		runs    int
		lock    string // cluster.session_lock
		pool    string // LOOMCYCLE_PG_MAX_OPEN_CONNS; "" is the default of 32
		want    string // the pool size the rule asks for; "" is no warning
	}{
		{name: "single replica", runs: 64},
		{name: "defaults", replica: "a", runs: 8},
		{name: "exactly one and a half times", replica: "a", runs: 32, pool: "48"},
		{name: "one short", replica: "a", runs: 32, pool: "47", want: "at least 48"},
		{name: "default pool, odd limit", replica: "a", runs: 23, want: "at least 35"},
		{name: "leases pin no connection", replica: "a", runs: 32, lock: "lease"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("LOOMCYCLE_REPLICA_ID", c.replica)
			t.Setenv("LOOMCYCLE_PG_MAX_OPEN_CONNS", c.pool)
			cfg := mustLoadYAML(t, fmt.Sprintf("concurrency: { max_concurrent_runs: %d }\ncluster: { session_lock: %q }\n", c.runs, c.lock))
			if got := warned(cfg, "max_concurrent_runs", "pg_max_open_conns", c.want); got != (c.want != "") {
				t.Errorf("warned = %v, want a warning only for %q; warnings = %q", got, c.want, cfg.Warnings)
			}
		})
	}
}

// The process metrics sampler is off unless the yaml turns it on, samples
// every 5s, and leaves system-wide CPU and memory out.
func TestMetrics_DefaultsAndYAML(t *testing.T) {
	for _, c := range []struct {
		yaml        string
		on, system  bool
		sampleEvery time.Duration
	}{
		{"", false, false, 5 * time.Second},
		{"enabled: true", true, false, 5 * time.Second},
		{"enabled: true, collect_system: true, sample_interval: 1s", true, true, time.Second},
	} {
		e := mustLoadYAML(t, "metrics: { "+c.yaml+" }\n").Env
		if e.MetricsEnabled != c.on || e.MetricsCollectSystem != c.system || e.MetricsSampleInterval != c.sampleEvery {
			t.Errorf("%q: enabled %v, system %v, every %v; want %+v", c.yaml, e.MetricsEnabled, e.MetricsCollectSystem, e.MetricsSampleInterval, c)
		}
	}
}

func TestObservability_TenantSettings(t *testing.T) {
	if got := mustLoadYAML(t, "agents: {}\n").Observability.TenantTelemetry.AllowedHosts; len(got) != 0 {
		t.Errorf("no block: allowed hosts = %v, want none, which is any host", got)
	}
	o := mustLoadYAML(t, `observability:
  tracing: { tenant_sampler_ratios: { acme: 1, beta: 0.1 } }
  tenant_telemetry: { allowed_hosts: ["Grafana.NET", " *.otel.example "] }
`).Observability
	if got, want := o.Tracing.TenantSamplerRatios, map[string]float64{"acme": 1, "beta": 0.1}; !reflect.DeepEqual(got, want) {
		t.Errorf("tenant_sampler_ratios = %v, want %v", got, want)
	}
	if got, want := o.TenantTelemetry.AllowedHosts, []string{"grafana.net", "*.otel.example"}; !slices.Equal(got, want) {
		t.Errorf("allowed_hosts = %q, want %q", got, want)
	}
}

// No block, like no config: off, and with no interval nothing sweeps.
func TestDocumentNodeStats_DefaultsAndYAML(t *testing.T) {
	var none *Config
	for name, c := range map[string]struct {
		cfg  *Config
		want NodeStatsSettings
	}{
		"nil config": {none, NodeStatsSettings{}},
		"no block":   {mustLoadYAML(t, "agents: {}\n"), NodeStatsSettings{}},
		"set":        {mustLoadYAML(t, "memory: { node_stats: { enabled: true, interval: 6h } }\n"), NodeStatsSettings{Enabled: true, Interval: 6 * time.Hour}},
	} {
		if got := c.cfg.DocumentNodeStats(); got != c.want {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
}

func TestDocumentProjection_DefaultsAndYAML(t *testing.T) {
	off := ProjectionSettings{RefitAfter: 7 * 24 * time.Hour, RefitMinNew: 500, SampleMax: 20000, Method: ProjectionMethodPCA, UMAPSampleMax: 10000}
	onDemand := off
	onDemand.Enabled = true
	for yaml, want := range map[string]ProjectionSettings{
		"":                             off,
		`enabled: true, interval: "0"`: onDemand, // on, with no sweeper
		"enabled: true, interval: 30m, refit_after: 48h, refit_min_new: 50, sample_max: 1000, method: umap, umap_sample_max: 4000": {
			Enabled: true, Interval: 30 * time.Minute, RefitAfter: 48 * time.Hour, RefitMinNew: 50, SampleMax: 1000, Method: ProjectionMethodUMAP, UMAPSampleMax: 4000},
	} {
		if got := mustLoadYAML(t, "memory: { projection: { "+yaml+" } }\n").DocumentProjection(); got != want {
			t.Errorf("%q: %+v, want %+v", yaml, got, want)
		}
	}
	var none *Config
	if none.DocumentProjection().Enabled {
		t.Error("a nil config resolved to enabled")
	}
}

func TestFullText_TakesAConfigurationName(t *testing.T) {
	for _, name := range []string{"russian", "public.ukrainian", ""} {
		got := mustLoadYAML(t, `memory: { fulltext: { config: "`+name+`", unaccent: true } }`+"\n").Memory.FullText
		if got.Config != name || !got.Unaccent {
			t.Errorf("config %q: %+v, want it with unaccent", name, got)
		}
	}
}

// An agent's optional block: absent is off, and history_preload turns on by
// being there at all, even empty.
func TestLoad_AgentHistoryPreloadAndSuggestions(t *testing.T) {
	const day = 24 * time.Hour
	agents := mustLoadYAML(t, yamlDefaults+`agents:
  set:
    history_preload: { sessions: 5, within: 7d, include: summary+tail, tail_turns: 2, max_tokens: 900 }
    suggestions: { enabled: true, max_words: 8 }
  empty: { history_preload: {}, suggestions: { enabled: false } }
  plain: {}
`).Agents
	if a := agents["plain"]; a.HistoryPreload != nil || a.Suggestions != nil || a.Suggestions.On() {
		t.Errorf("an agent without the blocks has %+v and %+v", a.HistoryPreload, a.Suggestions)
	}
	for name, c := range map[string]struct {
		want   HistoryPreload
		within time.Duration
	}{
		"set":   {HistoryPreload{Sessions: 5, Within: "7d", Include: "summary+tail", TailTurns: 2, MaxTokens: 900}, 7 * day},
		"empty": {HistoryPreload{Sessions: 3, Include: "summary", TailTurns: 4, MaxTokens: 1500}, 14 * day},
	} {
		got := agents[name].HistoryPreload
		if got == nil {
			t.Errorf("%s: no preload", name)
			continue
		}
		if eff := got.Effective(); !reflect.DeepEqual(eff, c.want) || eff.WithinDuration() != c.within {
			t.Errorf("%s: %+v within %v, want %+v within %v", name, eff, eff.WithinDuration(), c.want, c.within)
		}
	}
	if got := agents["set"].Suggestions; !got.On() || got.Words() != 8 {
		t.Errorf("set: suggestions = %+v, want on with 8 words", got)
	}
	if got := agents["empty"].Suggestions; got.On() || got.Words() != SuggestionsMaxWordsDefault {
		t.Errorf("empty: suggestions = %+v, want off with the default words", got)
	}
}

func TestLoad_RefusesABadHistoryPreloadOrSuggestions(t *testing.T) {
	for _, c := range []struct{ block, want string }{
		{"history_preload: { sessions: 21 }", "history_preload.sessions"},
		{"history_preload: { tail_turns: 21 }", "history_preload.tail_turns"},
		{"history_preload: { max_tokens: 8001 }", "history_preload.max_tokens"},
		{"history_preload: { include: everything }", "history_preload.include"},
		{"history_preload: { within: soon }", "history_preload.within"},
		{"history_preload: { within: 0 }", "history_preload.within"},
		{"history_preload: { bogus: 1 }", "bogus"},
		{"suggestions: { max_words: 1 }", "suggestions.max_words must be 2..30, got 1"},
		{"suggestions: { max_words: 31 }", "suggestions.max_words must be 2..30, got 31"},
		{"suggestions: { model: x }", `suggestions: unknown key "model"`},
	} {
		t.Run(c.block, func(t *testing.T) {
			refuseYAML(t, yamlDefaults+"agents: { a: { "+c.block+" } }\n", c.want)
		})
	}
	for _, n := range []int{0, SuggestionsMaxWordsMin, SuggestionsMaxWordsMax} {
		if err := (&Suggestions{MaxWords: n}).Validate(); err != nil {
			t.Errorf("max_words %d: %v, want accepted", n, err)
		}
	}
}

func TestMergeHistoryPreload_SetFieldsWinAndTheBaseIsNotTouched(t *testing.T) {
	if MergeHistoryPreload(nil, nil) != nil {
		t.Error("nil over nil is not nil")
	}
	if MergeHistoryPreload(nil, &HistoryPreload{}) == nil {
		t.Error("an empty overlay over no block left it off")
	}
	base := &HistoryPreload{Sessions: 2, Within: "3d"}
	got := MergeHistoryPreload(base, &HistoryPreload{Within: "1d", MaxTokens: 100})
	if want := (&HistoryPreload{Sessions: 2, Within: "1d", MaxTokens: 100}); !reflect.DeepEqual(got, want) {
		t.Errorf("merged = %+v, want %+v", got, want)
	}
	if got == base || base.Within != "3d" {
		t.Error("the merge aliased or changed its base")
	}
}

func TestMergeSuggestions_SetFieldsWinAndTheBaseIsNotTouched(t *testing.T) {
	base := &Suggestions{Enabled: boolPtr(true), MaxWords: 8}
	for _, c := range []struct {
		base, over, want *Suggestions
	}{
		{base, &Suggestions{Enabled: boolPtr(false)}, &Suggestions{Enabled: boolPtr(false), MaxWords: 8}},
		{base, &Suggestions{MaxWords: 5}, &Suggestions{Enabled: boolPtr(true), MaxWords: 5}},
		{nil, &Suggestions{}, nil},
	} {
		got := MergeSuggestions(c.base, c.over)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%+v over %+v = %+v, want %+v", c.over, c.base, got, c.want)
		}
		if got != nil && (got == base || got.Enabled == base.Enabled) {
			t.Error("the merge aliases its base")
		}
	}
	// The same merge for an agent file under a yaml override.
	out := mergeAgentDef(AgentDef{Suggestions: &Suggestions{MaxWords: 6}}, AgentDef{Suggestions: &Suggestions{Enabled: boolPtr(true)}})
	if want := (&Suggestions{Enabled: boolPtr(true), MaxWords: 6}); !reflect.DeepEqual(out.Suggestions, want) {
		t.Errorf("mergeAgentDef: %+v, want %+v", out.Suggestions, want)
	}
}

// A prompt may hold {{tool:...}} calls of a few read-only tools and
// {{help:<topic>}} for the topics this binary embeds with call examples (RFC GL
// P4). Any other fails the load: one that rendered to nothing would leave a
// prompt that looks wired, and "allowlist" would be no bound.
func TestLoad_ChecksThePlaceholdersOfAPrompt(t *testing.T) {
	const allowed = "Context.tools" // the refusal lists what may be written
	for _, c := range []struct {
		prompt string
		wants  []string
	}{
		{"{{tool:Context.tools}} {{tool:context.tools}}", nil},
		{`docs say \\{{tool:Bash.run}} is not allowed`, nil}, // escaped: a literal
		{"do it {{tool:Bash.run}}", []string{"Bash.run", allowed}},
		{"{{tool:Write.file}}", []string{"Write.file", allowed}},
		{"{{tool:Agent.spawn}}", []string{"Agent.spawn", allowed}},
		{"{{tool:Memory.add}}", []string{"Memory.add", allowed}},
		{"{{tool:Context.tols}}", []string{"Context.tols", allowed}},
		{"{{tool:Context}}", []string{"{{tool:Context}}", allowed}}, // no op, and no default to assume

		// What Context op=help resolves: any case, `.` or a space between, an alias.
		{"{{help:Document/search}} {{help:document.SEARCH}} {{help:Document search}} {{help:Path/ls}} {{help:scopes}}", nil},
		{`docs say \\{{help:no-such-topic}} is a literal`, nil},
		{"{{help:Document/no_such_op}}", []string{"{{help:Document/no_such_op}}"}},
		{"{{help:no-such-topic}}", []string{"LOOMCYCLE_HELP_ROOT"}},
		{"{{help:loomcycle}}", []string{"no call examples"}},
		{"{{help:Document/search/extra}}", []string{"{{help:Document/search/extra}}"}},
		{"{{help:../loader}}", []string{"not a help topic name"}},
		{"{{help:{{identity}}", []string{"not a help topic name"}},
		{"{{help:}}", []string{"not a help topic name"}},
		// A prompt whose examples overflow the render budget is refused, so an
		// accepted one renders whole. Each repeat counts: knowledge-base is about
		// 2.4 KiB of the 8 KiB.
		{"{{help:knowledge-base}}", nil},
		{strings.Repeat("{{help:knowledge-base}} ", 4), []string{"budget"}},
	} {
		t.Run(c.prompt, func(t *testing.T) {
			src := yamlDefaults + `agents: { a: { model: claude-sonnet-4-6, system_prompt: "` + c.prompt + `" } }` + "\n"
			if c.wants == nil {
				mustLoadYAML(t, src)
				return
			}
			refuseYAML(t, src, c.wants...)
		})
	}
}
