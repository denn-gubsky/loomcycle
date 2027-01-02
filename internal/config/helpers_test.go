package config

import (
	"strings"
	"testing"
)

// yamlDefaults is the smallest config text that loads.
const yamlDefaults = "defaults: { provider: anthropic, model: claude-sonnet-4-6 }\n"

// mustLoadYAML loads src as the operator's only config file.
func mustLoadYAML(t *testing.T, src string) *Config {
	t.Helper()
	cfg, err := loadYAMLString(t, src)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg
}

// refuseYAML wants the load of src to fail with an error that holds every one
// of wants, so a row cannot pass on some other refusal.
func refuseYAML(t *testing.T, src string, wants ...string) {
	t.Helper()
	_, err := loadYAMLString(t, src)
	wantError(t, err, wants...)
}

// wantError wants a non-nil error that holds every one of wants.
func wantError(t *testing.T, err error, wants ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want one that says %q", wants)
	}
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want it to say %q", err, want)
		}
	}
}

// warned says whether one of the load's warnings holds every one of subs.
func warned(cfg *Config, subs ...string) bool {
next:
	for _, w := range cfg.Warnings {
		for _, sub := range subs {
			if !strings.Contains(w, sub) {
				continue next
			}
		}
		return true
	}
	return false
}
