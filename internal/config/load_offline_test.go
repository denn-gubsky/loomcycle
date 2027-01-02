package config

import (
	"reflect"
	"strings"
	"testing"
)

// The offline tools (tokens rewrap, audit verify, migrate) are what an
// operator reaches for when the server will not start. A value the server
// refuses in a variable the tool never uses must not stop the tool as well:
// it loads as if the variable were unset, and says what it did not enforce.
func TestLoadLayersWith_OfflineToolWarnsWhereTheServerRefuses(t *testing.T) {
	for _, c := range []struct {
		name  string
		env   []string // NAME=value, the first one refused by the server
		wants []string // what NotEnforced says beside that first name
	}{
		{"a number that is not one", []string{"LOOMCYCLE_AUTH_CACHE_TTL_SECONDS=zz-soon"}, nil},
		{"a cap written as zero", []string{"LOOMCYCLE_USER_TOKEN_MAX_TTL_SECONDS=0"}, nil},
		{"a rate and a burst that do not parse", []string{"LOOMCYCLE_RUN_RATE_PER_MINUTE=zz-many", "LOOMCYCLE_RUN_RATE_BURST=zz-big"}, nil},
		// The rate goes with its burst.
		{"a burst out of range", []string{"LOOMCYCLE_RUN_RATE_BURST=77000000", "LOOMCYCLE_RUN_RATE_PER_MINUTE=60"}, nil},
		{"an unknown enforcement mode", []string{"LOOMCYCLE_LIMITS_ENFORCE=zz-strictt"}, nil},
		{"a git host that is a URL", []string{"LOOMCYCLE_GIT_SOURCE_HOSTS=https://zz-gitea.example.com/x"}, nil},
		{"the retired config-files variable", []string{"LOOMCYCLE_CONFIG_FILES=/zz-x.yaml"}, nil},
		{"several at once", []string{"LOOMCYCLE_SCHEDULER_ENABLED=0", "LOOMCYCLE_MCP_SPAWN_RUN_TIMEOUT_MS=-77", "LOOMCYCLE_LIMITS_ENFORCE=zz-on"},
			[]string{"LOOMCYCLE_MCP_SPAWN_RUN_TIMEOUT_MS", "LOOMCYCLE_LIMITS_ENFORCE"}},
		// A setting that moved to the yaml is refused and reported in the same way.
		{"settings the yaml lacks", []string{"LOOMCYCLE_METRICS_ENABLED=1", "LOOMCYCLE_MAX_CONCURRENT_RUNS_PER_USER=7"},
			[]string{"metrics.enabled", "LOOMCYCLE_MAX_CONCURRENT_RUNS_PER_USER"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := loadOffline(t, yamlDefaults, c.env, c.wants...)
			for _, kv := range c.env {
				name, _, _ := strings.Cut(kv, "=")
				setOrUnset(t, name, notSet)
			}
			unset, err := LoadLayers(Layer{Name: "t.yaml", Data: []byte(yamlDefaults)})
			if err != nil {
				t.Fatal(err)
			}
			cfg.NotEnforced, cfg.Warnings, unset.Warnings = nil, nil, nil
			if !reflect.DeepEqual(cfg, unset) {
				t.Errorf("a value that could not be honoured was applied:\n%+v\nwant\n%+v", cfg, unset)
			}
		})
	}
}

// loadOffline wants the server's load of src to refuse the first variable of
// env (or the case would test nothing) and the offline tool's load to take it
// and report it, along with wants and without any value.
func loadOffline(t *testing.T, src string, env []string, wants ...string) *Config {
	t.Helper()
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		t.Setenv(name, value)
	}
	first, _, _ := strings.Cut(env[0], "=")
	layer := Layer{Name: "t.yaml", Data: []byte(src)}
	_, err := LoadLayers(layer)
	wantError(t, err, first)
	cfg, err := LoadLayersWith(LoadOptions{OfflineTool: true}, layer)
	if err != nil {
		t.Fatalf("the offline tool's load failed: %v", err)
	}
	notes := strings.Join(cfg.NotEnforced, "\n")
	for _, want := range append(wants, first) {
		if !strings.Contains(notes, want) {
			t.Errorf("NotEnforced does not say %s:\n%s", want, notes)
		}
	}
	if strings.Contains(notes, "zz-") || strings.Contains(notes, "77") {
		t.Errorf("NotEnforced carries a value:\n%s", notes)
	}
	return cfg
}

// Two values read as unset would do harm: the dead-link sweep would run, and a
// yaml pg_automigrate: true, with which tokens and audit open the store, would
// migrate it. Both are held off.
func TestLoadLayersWith_OfflineToolReadsABadSweepOrAutomigrateValueAsOff(t *testing.T) {
	if got := loadOffline(t, yamlDefaults, []string{"LOOMCYCLE_DEADLINK_GC=zz-disabled"}).Env.DeadLinkGC; got != DeadLinkGCOff {
		t.Errorf("DeadLinkGC = %q, want off", got)
	}
	setOrUnset(t, "LOOMCYCLE_DEADLINK_GC", notSet)
	s := loadOffline(t, yamlDefaults+"storage: { backend: postgres, pg_dsn: \"postgres://u@127.0.0.1:1/x\", pg_automigrate: true }\n",
		[]string{"LOOMCYCLE_PG_AUTOMIGRATE=zz-false", "LOOMCYCLE_PG_DSN="}).Storage
	if s.PgAutoMigrate {
		t.Error("PgAutoMigrate is on under a variable that could not be read")
	}
	// The rest of the block is still read: the backend is what the tool opens.
	if s.Backend != "postgres" || s.BackendInferred {
		t.Errorf("backend = %q inferred=%v, want the yaml's postgres", s.Backend, s.BackendInferred)
	}
}

// Which store is opened is never relaxed: a tool that writes to a store must
// stop where the server would rather than open the other one.
func TestLoadLayersWith_OfflineToolStillRefusesAStoreDisagreement(t *testing.T) {
	t.Setenv("LOOMCYCLE_PG_DSN", "")
	t.Setenv("LOOMCYCLE_STORAGE_BACKEND", "postgres") // no DSN: the store would be SQLite
	t.Setenv("LOOMCYCLE_SCHEDULER_ENABLED", "0")
	_, err := LoadLayersWith(LoadOptions{OfflineTool: true}, Layer{Name: "t.yaml", Data: []byte("defaults: {provider: mock}\n")})
	if err == nil || !strings.Contains(err.Error(), "LOOMCYCLE_STORAGE_BACKEND") {
		t.Fatalf("err = %v, want the refusal of LOOMCYCLE_STORAGE_BACKEND", err)
	}
	if strings.Contains(err.Error(), "LOOMCYCLE_SCHEDULER_ENABLED") {
		t.Errorf("the error also carries a refusal this load only warns about: %v", err)
	}
}

// The option changes nothing for an environment the server accepts, and the
// plain load never fills NotEnforced.
func TestLoadLayersWith_OfflineToolIsTheSameLoadOtherwise(t *testing.T) {
	layer := Layer{Name: "t.yaml", Data: []byte("defaults: {provider: mock}\n")}
	t.Setenv("LOOMCYCLE_AUTH_CACHE_TTL_SECONDS", "5")
	t.Setenv("LOOMCYCLE_RUN_RATE_PER_MINUTE", "60")
	strict, err := LoadLayers(layer)
	if err != nil {
		t.Fatal(err)
	}
	offline, err := LoadLayersWith(LoadOptions{OfflineTool: true}, layer)
	if err != nil {
		t.Fatal(err)
	}
	if len(strict.NotEnforced) != 0 || len(offline.NotEnforced) != 0 {
		t.Errorf("NotEnforced = %v / %v, want none", strict.NotEnforced, offline.NotEnforced)
	}
	if offline.Env.AuthCacheTTLSeconds != 5 || offline.Env.RunRatePerMinute != 60 || strict.Env.AuthCacheTTLSeconds != 5 {
		t.Errorf("valid values were not applied: %d %d", offline.Env.AuthCacheTTLSeconds, offline.Env.RunRatePerMinute)
	}
}
