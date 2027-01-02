package config

import (
	"fmt"
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// notSet is a variable that is absent, where that differs from one set empty.
const notSet = "(not set)"

func setOrUnset(t *testing.T, name, value string) {
	t.Helper()
	t.Setenv(name, value) // also restores what the host had, when it is unset below
	if value == notSet {
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
}

// What each variable gives unset, set well, and set to something it cannot
// mean. Most refuse the last: read as the default, a bound the operator meant
// to lower would stay higher. The refusal names the variable and, for the ones
// with a zz or a 77 in a value, is checked not to carry the value.
func TestEnv_EachKnobReadsItsValueAndRefusesWhatItCannotMean(t *testing.T) {
	const minute, hour, day = time.Minute, time.Hour, 24 * time.Hour
	procs := runtime.GOMAXPROCS(0)
	for _, k := range []struct {
		env, field string
		reads      map[string]any
		refuses    []string
		says       []string // what else the refusal says
	}{
		// How long a batch join waits for its children; 0 is no server bound.
		{env: "LOOMCYCLE_BATCH_JOIN_TIMEOUT", field: "BatchJoinTimeout",
			reads:   map[string]any{"": hour, "30m": 30 * minute, "0": time.Duration(0)},
			refuses: []string{"60", "an hour", "-5m"}},
		// How long a parked interactive run waits for its operator; 0 is forever.
		{env: "LOOMCYCLE_INTERACTIVE_IDLE_TIMEOUT", field: "InteractiveIdleTimeout",
			reads:   map[string]any{"": hour, "30m": 30 * minute, "0": time.Duration(0), "0s": time.Duration(0)},
			refuses: []string{"60", "an hour", "-5m"}},
		// How long a chat's inbox outlives its last run (RFC HE F2). Zero would
		// be "keep nothing", which is not what someone who writes it expects.
		{env: "LOOMCYCLE_FILE_SESSION_INBOX_TTL", field: "FileSessionInboxTTL",
			reads:   map[string]any{"": 7 * day, "30d": 30 * day, "12h": 12 * hour, "1d12h": 36 * hour},
			refuses: []string{"7", "a week", "0", "0s", "-1h"}},
		// The HTTP tools' response ceiling (RFC HO D1), at most 64 MiB.
		{env: "LOOMCYCLE_HTTP_MAX_RESPONSE_BYTES", field: "HTTPMaxResponseBytes",
			reads:   map[string]any{"": 256 << 10, "65536": 64 << 10, "67108864": 64 << 20},
			refuses: []string{"8MiB", "0", "-1", "67108865"}},
		{env: "LOOMCYCLE_MAX_AGENT_DEPTH", field: "MaxAgentDepth",
			reads:   map[string]any{"": MaxAgentDepthDefault, "  ": MaxAgentDepthDefault, "1": 1, " 8 ": 8, "16": 16},
			refuses: []string{"0", "-1", "17", "100", "abc", "3.5"}},
		// Concurrent file extractions: nothing, zero and below take GOMAXPROCS.
		{env: "LOOMCYCLE_EXTRACT_CONCURRENCY", field: "ExtractConcurrency",
			reads:   map[string]any{"": procs, "0": procs, "-3": procs, "5": 5, " 7 ": 7},
			refuses: []string{"four", "2.5", "3x"}},
		// Context op=wait's cap. Above its ceiling it is refused, not cut (RFC II).
		{env: "LOOMCYCLE_CONTEXT_WAIT_CAP_MS", field: "ContextWaitCapMS",
			reads:   map[string]any{"": 60_000, "0": 0, "5000": 5000, "600000": 600_000},
			refuses: []string{"700077", "-77", "zz-1m"}},
		// A suggestion call must have a limit, so 0 is not "none".
		{env: "LOOMCYCLE_SUGGESTION_TIMEOUT_MS", field: "SuggestionTimeoutMS",
			reads:   map[string]any{"": 15_000, "500": 500, "60000": 60_000},
			refuses: []string{"0"}},
		// These three fell back to the default without a word before they were
		// read at load.
		{env: "LOOMCYCLE_MCP_SPAWN_RUN_TIMEOUT_MS", field: "MCPSpawnRunTimeoutMS",
			reads:   map[string]any{"": 0, "120000": 120_000},
			refuses: []string{"zz-soon", "-77"}},
		{env: "LOOMCYCLE_OPERATOR_TOKEN_ROTATION_GRACE_SECONDS", field: "OperatorTokenRotationGraceSeconds",
			reads:   map[string]any{"": 0, "3600": 3600},
			refuses: []string{"zz-1h", "-77"}},
		{env: "LOOMCYCLE_AUTH_CACHE_TTL_SECONDS", field: "AuthCacheTTLSeconds",
			reads:   map[string]any{"": AuthCacheTTLSecondsDefault, "0": 0},
			refuses: []string{"zz-off", "-77"}},
		// Only whitespace is unset, as an empty value is: a blank line in an env
		// file is not a cap or a rate anyone asked for.
		{env: "LOOMCYCLE_USER_TOKEN_MAX_TTL_SECONDS", field: "UserTokenMaxTTLSeconds",
			reads:   map[string]any{"": 0, "  ": 0, "86400": 86_400},
			refuses: []string{"0", "zz-day"}},
		{env: "LOOMCYCLE_RUN_RATE_PER_MINUTE", field: "RunRatePerMinute",
			reads:   map[string]any{"": 0, " \t": 0, "60": 60},
			refuses: []string{"0", "zz-many"}},
		{env: "LOOMCYCLE_LIMITS_ENFORCE", field: "LimitsEnforceStrict",
			reads:   map[string]any{"": false, "strict": true},
			refuses: []string{"zz-strictt"}},
		{env: "LOOMCYCLE_GIT_SOURCE_HOSTS", field: "GitSourceHosts",
			reads:   map[string]any{"": []string{}, " GitHub.com , gitea.internal:3000 ,": []string{"github.com", "gitea.internal:3000"}},
			refuses: []string{"github.com,https://zz-gitea.internal/x", "zz-github.com/acme"}},
		// Whether the dead-link collection runs, and whether it deletes.
		{env: "LOOMCYCLE_DEADLINK_GC", field: "DeadLinkGC",
			reads:   map[string]any{notSet: DeadLinkGCOn, "": DeadLinkGCOn, "on": DeadLinkGCOn, "dry-run": DeadLinkGCDryRun, "off": DeadLinkGCOff, " off ": DeadLinkGCOff},
			refuses: []string{"OFF", "1", "0", "dryrun"}, says: []string{"off", "dry-run", "on"}},
		// Empty leaves cluster mode off.
		{env: "LOOMCYCLE_REPLICA_ID", field: "ReplicaID",
			reads:   map[string]any{"": "", "a": "a", "replica-a": "replica-a", "lc_1": "lc_1", "3f9b0a2e-1234-4abc-89ef-0123456789ab": "3f9b0a2e-1234-4abc-89ef-0123456789ab"},
			refuses: []string{"-leading-dash", "has space", "has/slash"}},

		// A switch is on for exactly 1.
		{env: "LOOMCYCLE_MEMORY_CHANGES_ENABLED", field: "MemoryChangesEnabled", reads: map[string]any{"": false, "1": true, "true": false}},
		{env: "LOOMCYCLE_MOCK_ENABLED", field: "MockEnabled", reads: map[string]any{"": false, "1": true, "true": false}},
		{env: "LOOMCYCLE_ANTHROPIC_OAUTH_DEV_ENABLED", field: "AnthropicOAuthDevEnabled", reads: map[string]any{"": false, "1": true, "true": false}},
		{env: "LOOMCYCLE_WEBHOOKS_ALLOW_UNAUTHENTICATED", field: "WebhooksAllowUnauthenticated", reads: map[string]any{"": false, "1": true, "true": false}},

		// The rest keep their default when the value does not parse.
		//
		// An explicit 0 turns the shutdown pause off.
		{env: "LOOMCYCLE_SHUTDOWN_PAUSE_TIMEOUT_MS", field: "ShutdownPauseTimeoutMs",
			reads: map[string]any{notSet: DefaultShutdownPauseTimeoutMs, "0": 0, "25000": 25_000, "-1": DefaultShutdownPauseTimeoutMs, "8s": DefaultShutdownPauseTimeoutMs}},
		// 0 is "the model's own window". A value lost on the way here left
		// Ollama at 4096 tokens, and a prompt cut short (2026-05-15).
		{env: "LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX", field: "OllamaLocalNumCtx", reads: map[string]any{"": 0, "32768": 32_768, "huge": 0}},
		{env: "LOOMCYCLE_MEMORY_PENDING_DRAINED_TTL_MS", field: "MemoryPendingDrainedTTL",
			reads: map[string]any{notSet: 7 * day, "0": time.Duration(0)}}, // 0 never prunes the drained queue
		{env: "LOOMCYCLE_MEMORY_MAX_SCOPE_BYTES", field: "MemoryMaxScopeBytes", reads: map[string]any{notSet: 1 << 20}},
		{env: "LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST", field: "WebhooksEnvAllowlist",
			reads: map[string]any{" GITEA_SECRET , STRIPE_WH_SECRET ,": []string{"GITEA_SECRET", "STRIPE_WH_SECRET"}}},
		// Empty serves the Web UI embedded in the binary.
		{env: "LOOMCYCLE_WEBUI_DIR", field: "WebUIDir", reads: map[string]any{"": "", "  /srv/webui \n": "/srv/webui"}},
	} {
		t.Run(k.env, func(t *testing.T) {
			for value, want := range k.reads {
				setOrUnset(t, k.env, value)
				got := reflect.ValueOf(mustLoadYAML(t, yamlDefaults).Env).FieldByName(k.field)
				if fmt.Sprint(got) != fmt.Sprint(want) {
					t.Errorf("%q: %s = %v, want %v", value, k.field, got, want)
				}
			}
			for _, value := range k.refuses {
				t.Setenv(k.env, value)
				_, err := loadYAMLString(t, yamlDefaults)
				if err == nil {
					t.Errorf("%q: loaded, want it refused", value)
					continue
				}
				wantError(t, err, append(k.says, k.env)...)
				if strings.Contains(err.Error(), "zz-") || strings.Contains(err.Error(), "77") {
					t.Errorf("%q: the refusal carries the value: %v", value, err)
				}
			}
		})
	}
}

// The burst qualifies the rate. Alone it configures nothing and is not read.
func TestEnv_RunRateBurstNeedsARate(t *testing.T) {
	for _, c := range []struct {
		rate, burst string
		want        int
		refused     bool
	}{
		{rate: "60", burst: "10", want: 10},
		{rate: "60", burst: "zz-big", refused: true},
		{rate: "", burst: "zz-big", want: 0},
	} {
		t.Run(c.rate+"/"+c.burst, func(t *testing.T) {
			t.Setenv("LOOMCYCLE_RUN_RATE_PER_MINUTE", c.rate)
			t.Setenv("LOOMCYCLE_RUN_RATE_BURST", c.burst)
			if c.refused {
				_, err := loadYAMLString(t, yamlDefaults)
				wantError(t, err, "LOOMCYCLE_RUN_RATE_BURST")
				if strings.Contains(err.Error(), c.burst) {
					t.Errorf("the refusal carries the value: %v", err)
				}
				return
			}
			if got := mustLoadYAML(t, yamlDefaults).Env.RunRateBurst; got != c.want {
				t.Errorf("RunRateBurst = %d, want %d", got, c.want)
			}
		})
	}
}

// LOOMCYCLE_FILE_CLIENT_PUT_MAX_BYTES caps one file a run's owner puts into
// its inbox (RFC HE F1). It never goes above the per-file cap: a person's
// upload is a kept file like any other.
func TestEnv_FileClientPutMaxBytesStaysUnderTheFileCap(t *testing.T) {
	for _, c := range []struct {
		name, put, fileMax string
		want               int64
	}{
		{"unset", "", "", 20 << 20},
		{"lowered", "1048576", "", 1 << 20},
		{"raised under the file cap", "33554432", "", 32 << 20},
		{"above the file cap", "104857600", "", 64 << 20},
		{"file cap lowered under the default", "", "10485760", 10 << 20},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("LOOMCYCLE_FILE_CLIENT_PUT_MAX_BYTES", c.put)
			t.Setenv("LOOMCYCLE_FILE_MAX_BYTES", c.fileMax)
			if got := mustLoadYAML(t, yamlDefaults).Env.FileClientPutMaxBytes; got != c.want {
				t.Errorf("FileClientPutMaxBytes = %d, want %d", got, c.want)
			}
		})
	}
	t.Setenv("LOOMCYCLE_FILE_CLIENT_PUT_MAX_BYTES", "20MiB")
	refuseYAML(t, yamlDefaults, "LOOMCYCLE_FILE_CLIENT_PUT_MAX_BYTES")
}

// The default names the binary, its version and the project, and nothing of
// the operator's. LOOMCYCLE_HTTP_USER_AGENT replaces it whole.
func TestEnv_ToolUserAgent(t *testing.T) {
	for _, c := range []struct{ value, version, want string }{
		{"", "v1.2.3", "loomcycle/v1.2.3 (+https://github.com/denn-gubsky/loomcycle)"},
		{"   ", "v1.2.3", "loomcycle/v1.2.3 (+https://github.com/denn-gubsky/loomcycle)"},
		{"", "", "loomcycle (+https://github.com/denn-gubsky/loomcycle)"},
		{" my-fetcher/1.0 ", "v1.2.3", "my-fetcher/1.0"},
	} {
		t.Setenv("LOOMCYCLE_HTTP_USER_AGENT", c.value)
		if got := mustLoadYAML(t, yamlDefaults).Env.ToolUserAgent(c.version); got != c.want {
			t.Errorf("%q: ToolUserAgent(%q) = %q, want %q", c.value, c.version, got, c.want)
		}
	}
	// A control character would split the header, or make Go refuse every
	// request.
	for _, value := range []string{"a\r\nX-Injected: 1", "a\nb", "a\rb", "a\tb", "a\x7fb"} {
		t.Run(fmt.Sprintf("%q", value), func(t *testing.T) {
			t.Setenv("LOOMCYCLE_HTTP_USER_AGENT", value)
			refuseYAML(t, yamlDefaults, "LOOMCYCLE_HTTP_USER_AGENT")
		})
	}
}

// The bundle URL and its digest are set together or not at all, the URL is
// https with a host and no user info, the digest is 64 lowercase hex, and a
// URL with LOOMCYCLE_WEBUI_DIR is ambiguous. Each is refused at load, before
// anything is fetched, and the error never quotes the URL: its query string
// may carry a token.
func TestWebUIBundleURL_EnvValidation(t *testing.T) {
	const sum = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const secret = "sig=s3cr3t"
	for _, c := range []struct {
		name, url, sha, dir string
		wantErr             string // "" = accepted
	}{
		{"neither", "", "", "", ""},
		{"both", "https://example.com/ui.tar.gz?" + secret, sum, "", ""},
		{"url only", "https://example.com/ui.tar.gz?" + secret, "", "", "must be set together"},
		{"digest only", "", sum, "", "must be set together"},
		{"with dir", "https://example.com/ui.tar.gz", sum, "/srv/webui", "LOOMCYCLE_WEBUI_DIR"},
		{"http", "http://example.com/ui.tar.gz?" + secret, sum, "", "https"},
		{"ftp", "ftp://example.com/ui.tar.gz", sum, "", "https"},
		{"no host", "https:///ui.tar.gz", sum, "", "host"},
		{"user info", "https://user:" + secret + "@example.com/ui.tar.gz", sum, "", "user info"},
		{"unparseable", "https://exa mple.com/%zz?" + secret, sum, "", "LOOMCYCLE_WEBUI_BUNDLE_URL"},
		{"upper-case digest", "https://example.com/ui.tar.gz", strings.ToUpper(sum), "", "64 lowercase hex"},
		{"short digest", "https://example.com/ui.tar.gz", sum[:63], "", "64 lowercase hex"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("LOOMCYCLE_WEBUI_BUNDLE_URL", c.url)
			t.Setenv("LOOMCYCLE_WEBUI_BUNDLE_SHA256", c.sha)
			t.Setenv("LOOMCYCLE_WEBUI_DIR", c.dir)
			cfg, err := loadYAMLString(t, "channels: {}\n")
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				if cfg.Env.WebUIBundleURL != c.url || cfg.Env.WebUIBundleSHA256 != c.sha {
					t.Fatalf("read (%q, %q), want (%q, %q)",
						cfg.Env.WebUIBundleURL, cfg.Env.WebUIBundleSHA256, c.url, c.sha)
				}
				return
			}
			if err == nil {
				t.Fatalf("accepted, want an error mentioning %q", c.wantErr)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("error %q does not mention %q", err, c.wantErr)
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "example.com") {
				t.Errorf("error quotes the URL: %q", err)
			}
		})
	}
}

// Ollama's window is set in both planes and the environment wins. When the two
// differ the load says so: the yaml's value used to win.
func TestEnv_OllamaWindowAdvisesWhenTheYAMLDiffers(t *testing.T) {
	for _, c := range []struct {
		options, env string
		advised      bool
	}{
		{"num_ctx: 65536", "32768", true},
		{"num_ctx: 65536", "65536", false},
		{"num_ctx: 65536", "", false},
		{"num_gpu: 99", "32768", false},
		// A yaml zero used to mean the model's own window. It and a value that is
		// no number do not say what the variable now pins.
		{"num_ctx: 0", "32768", true},
		{`num_ctx: "32768"`, "32768", true},
		{"num_ctx: -1", "32768", true},
	} {
		t.Setenv("LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX", c.env)
		cfg := mustLoadYAML(t, yamlDefaults+"providers: { ollama-local: { driver: ollama, options: { "+c.options+" } } }\n")
		if got := warned(cfg, "LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX", "providers.ollama-local.options.num_ctx"); got != c.advised {
			t.Errorf("options %s, env %q: advised = %v, want %v; warnings = %q", c.options, c.env, got, c.advised, cfg.Warnings)
		}
	}
}
