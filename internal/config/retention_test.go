package config

import (
	"reflect"
	"testing"
	"time"
)

func TestParseHumanDuration_ReadsDaysAndGoDurations(t *testing.T) {
	const day = 24 * time.Hour
	for in, want := range map[string]time.Duration{
		"30d":    30 * day,
		"1d12h":  36 * time.Hour,
		"0.5d":   12 * time.Hour,
		"12h":    12 * time.Hour,
		"90m":    90 * time.Minute,
		"1h30m":  90 * time.Minute,
		"1500ms": 1500 * time.Millisecond,
		"0":      0,
		"0s":     0,
		" 7d ":   7 * day,
		"0d":     0,
	} {
		got, err := ParseHumanDuration(in)
		if err != nil || got != want {
			t.Errorf("ParseHumanDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"30", "-1d", "-12h", "d", "1d-2h", "thirty days", "1w", "30d12", "9999999d", "", "  ", "nand", "NaNd", "nand12h", "infd", "+Infd", "-infd"} {
		if got, err := ParseHumanDuration(in); err == nil {
			t.Errorf("ParseHumanDuration(%q) = %v, want an error", in, got)
		}
	}
}

// retentionEnv returns the fields of env the retention block sets.
func retentionEnv(e Env) Env {
	return Env{
		RetentionEnabled: e.RetentionEnabled, RetentionInterval: e.RetentionInterval, RetentionMaxPassDuration: e.RetentionMaxPassDuration, RetentionExportDir: e.RetentionExportDir,
		RetentionDefsMode: e.RetentionDefsMode, RetentionDefsMaxAge: e.RetentionDefsMaxAge, RetentionDefsKeepLastN: e.RetentionDefsKeepLastN,
		RetentionChatsMode: e.RetentionChatsMode, RetentionChatsMaxAge: e.RetentionChatsMaxAge,
		RetentionMemMode: e.RetentionMemMode, RetentionMemMaxAge: e.RetentionMemMaxAge,
		RetentionMemContentMode: e.RetentionMemContentMode, RetentionMemContentMaxAge: e.RetentionMemContentMaxAge,
		RetentionEmptyDossierMode: e.RetentionEmptyDossierMode, RetentionEmptyDossierMaxAge: e.RetentionEmptyDossierMaxAge,
		UsageDetailRetention: e.UsageDetailRetention, MemoryTraceMaxAge: e.MemoryTraceMaxAge,
	}
}

func TestRetention_TheBlockSetsEveryFamily(t *testing.T) {
	const day = 24 * time.Hour
	for _, c := range []struct {
		name, site, over string // over is a second layer
		want             Env
	}{
		// Every family is off. A zero age is the consumer's default or "any age".
		{name: "no block", want: Env{RetentionDefsMode: "off", RetentionDefsKeepLastN: 5}},
		{name: "every key", site: `retention:
  enabled: true
  interval: 24h
  max_pass_duration: 45m
  export_dir: /data/retention-exports
  defs: { mode: prune, max_age: 30d, keep_last_n: 0 }
  chats: { mode: export+prune, max_age: 90d }
  mem: { mode: prune, max_age: 7d }
  mem_content: { mode: prune, max_age: 1d12h }
  empty_dossier: { mode: prune, max_age: 12h }
  usage_detail: { max_age: 60d }
  trace: { max_age: 14d }
`, want: Env{
			RetentionEnabled: true, RetentionInterval: day, RetentionMaxPassDuration: 45 * time.Minute, RetentionExportDir: "/data/retention-exports",
			RetentionDefsMode: "prune", RetentionDefsMaxAge: 30 * day,
			RetentionChatsMode: "export+prune", RetentionChatsMaxAge: 90 * day,
			RetentionMemMode: "prune", RetentionMemMaxAge: 7 * day,
			RetentionMemContentMode: "prune", RetentionMemContentMaxAge: 36 * time.Hour,
			RetentionEmptyDossierMode: "prune", RetentionEmptyDossierMaxAge: 12 * time.Hour,
			UsageDetailRetention: 60 * day, MemoryTraceMaxAge: 14 * day,
		}},
		{name: "a later layer replaces only the keys it names",
			site: "retention: { chats: { mode: prune, max_age: 90d } }\n", over: "retention: { chats: { max_age: 30d }, defs: { mode: prune, max_age: 7d } }\n",
			want: Env{RetentionChatsMode: "prune", RetentionChatsMaxAge: 30 * day, RetentionDefsMode: "prune", RetentionDefsMaxAge: 7 * day, RetentionDefsKeepLastN: 5}},
		// "No minimum age" is a choice a pruning family has to write down.
		{name: "an explicit zero age", site: "retention: { chats: { mode: prune, max_age: 0 }, mem: { mode: prune, max_age: 0s }, defs: { mode: prune, max_age: 0d } }\n",
			want: Env{RetentionChatsMode: "prune", RetentionMemMode: "prune", RetentionDefsMode: "prune", RetentionDefsKeepLastN: 5}},
		{name: "a family that is off needs no age", site: "retention: { chats: { mode: off }, mem: { max_age: 30d } }\n",
			want: Env{RetentionChatsMode: "off", RetentionMemMaxAge: 30 * day, RetentionDefsMode: "off", RetentionDefsKeepLastN: 5}},
		{name: "every family that exports", site: "retention: { export_dir: /x, chats: { mode: export+prune, max_age: 1d }, defs: { mode: export+prune, max_age: 1d }, mem: { mode: export+prune, max_age: 1d }, empty_dossier: { mode: export+prune, max_age: 1d } }\n",
			want: Env{RetentionExportDir: "/x", RetentionDefsKeepLastN: 5,
				RetentionChatsMode: "export+prune", RetentionChatsMaxAge: day, RetentionDefsMode: "export+prune", RetentionDefsMaxAge: day,
				RetentionMemMode: "export+prune", RetentionMemMaxAge: day, RetentionEmptyDossierMode: "export+prune", RetentionEmptyDossierMaxAge: day}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := LoadLayers(Layer{Name: "base.yaml", Data: []byte(yamlDefaults + c.site)}, Layer{Name: "site.yaml", Data: []byte("agents: {}\n" + c.over)})
			if err != nil {
				t.Fatal(err)
			}
			if got := retentionEnv(cfg.Env); !reflect.DeepEqual(got, c.want) {
				t.Errorf("got  %+v\nwant %+v", got, c.want)
			}
		})
	}
}

// Zero is "any age" for a family that deletes, so only a written zero may mean
// it. An empty string (a quoted "${VAR}" whose variable is empty expands to
// one) and a not-a-number day count both used to read as zero.
func TestRetention_RefusesAValueItCannotApply(t *testing.T) {
	t.Setenv("LOOMCYCLE_TEST_UNSET_AGE", "")
	for _, c := range []struct {
		block string
		wants []string
	}{
		{"retention: { chats: { mode: delete } }", []string{"retention.chats.mode"}},
		{"retention: { defs: { mode: Prune } }", []string{"retention.defs.mode"}},
		{"retention: { empty_dossier: { mode: on } }", []string{"retention.empty_dossier.mode"}},
		{"retention: { defs: { keep_last_n: -1 } }", []string{"retention.defs.keep_last_n"}},
		{"retention: { chats: { max_age: 30 } }", []string{"not a duration"}},
		{"retention: { chats: { max_age: -1d } }", []string{"negative"}},
		{"retention: { interval: hourly }", []string{"not a duration"}},
		{"retention: { max_pass_duration: 0 }", []string{"retention.max_pass_duration"}},
		{"retention: { max_pass_duration: 5ms }", []string{"retention.max_pass_duration"}},
		{"retention: { trace: { max_age: [1d, 2d] } }", []string{"one value"}},
		{"retention: { enabled: sometimes }", []string{"into bool"}},
		// A family that prunes says from what age, even when that is "any".
		{"retention: { chats: { mode: prune } }", []string{"retention.chats.max_age"}},
		{"retention: { enabled: true, defs: { mode: export+prune } }", []string{"retention.defs.max_age"}},
		{"retention: { mem: { mode: prune } }", []string{"retention.mem.max_age"}},
		{"retention: { mem_content: { mode: prune } }", []string{"retention.mem_content.max_age"}},
		{"retention: { empty_dossier: { mode: prune, max_age: null } }", []string{"retention.empty_dossier.max_age"}},
		// This family has no export: the sweeper would prune and write nothing.
		// Refused, so that nobody reads the mode as "a copy is kept".
		{"retention: { enabled: true, export_dir: /data/exports, mem_content: { mode: export+prune, max_age: 30d } }", []string{"retention.mem_content.mode", "no export", "prune"}},
		// What would read as zero.
		{`retention: { chats: { mode: prune, max_age: "" } }`, []string{"retention.chats.max_age:"}},
		{`retention: { chats: { mode: prune, max_age: "${LOOMCYCLE_TEST_UNSET_AGE}" } }`, []string{"retention.chats.max_age:"}},
		{"retention: { enabled: true, defs: { mode: export+prune, max_age: NaNd } }", []string{"retention.defs.max_age:"}},
		{`retention: { mem: { mode: prune, max_age: " " } }`, []string{"retention.mem.max_age:"}},
		{`retention: { mem_content: { max_age: "" } }`, []string{"retention.mem_content.max_age:"}},
		{"retention: { empty_dossier: { mode: prune, max_age: nand12h } }", []string{"retention.empty_dossier.max_age:"}},
		{`retention: { interval: "" }`, []string{"retention.interval:"}},
		{"retention: { interval: nand }", []string{"retention.interval:"}},
		{`retention: { usage_detail: { max_age: "" } }`, []string{"retention.usage_detail.max_age:"}},
		{"retention: { trace: { max_age: nand } }", []string{"retention.trace.max_age:"}},
		{`metrics: { sample_interval: "" }`, []string{"metrics.sample_interval:"}},
		{"metrics: { sample_interval: nand }", []string{"metrics.sample_interval:"}},
	} {
		t.Run(c.block, func(t *testing.T) {
			// A lone file and a layer over another parse the yaml differently.
			body := yamlDefaults + c.block + "\n"
			refuseYAML(t, body, c.wants...)
			_, err := LoadLayers(Layer{Name: "base.yaml", Data: []byte("agents: {}\n")}, Layer{Name: "site.yaml", Data: []byte(body)})
			wantError(t, err, c.wants...)
		})
	}
}

// Every duration key of the config is checked by name before the config is
// decoded. A HumanDuration field added anywhere under Config is found by its
// type, so it cannot be left out of the check.
func TestHumanDurationKeys_ListsEveryDurationOfTheConfig(t *testing.T) {
	got := humanDurationKeys()
	for _, want := range []string{
		"retention.interval", "retention.defs.max_age", "retention.chats.max_age", "retention.mem.max_age",
		"retention.mem_content.max_age", "retention.empty_dossier.max_age", "retention.usage_detail.max_age",
		"retention.trace.max_age", "metrics.sample_interval",
	} {
		if !got[want] {
			t.Errorf("humanDurationKeys() lacks %s (has %v)", want, got)
		}
	}
}

// A family's mode configures what the sweeper deletes and never starts it:
// that is said, or an operator would believe the data is being pruned.
func TestRetention_WarnsAboutAFamilyThatPrunesWithTheSweeperOff(t *testing.T) {
	for _, family := range []string{"defs", "chats", "mem", "mem_content", "empty_dossier"} {
		for _, c := range []struct {
			enabled, mode string
			warns         bool
		}{
			{"false", "prune", true},
			{"false", "off", false},
			{"true", "prune", false},
		} {
			cfg := mustLoadYAML(t, yamlDefaults+"retention: { enabled: "+c.enabled+", "+family+": { mode: "+c.mode+", max_age: 30d } }\n")
			if got := warned(cfg, "retention."+family+".mode", "nothing is deleted"); got != c.warns {
				t.Errorf("%s: %+v: warned = %v; warnings = %q", family, c, got, cfg.Warnings)
			}
		}
	}
}
