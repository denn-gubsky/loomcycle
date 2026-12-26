package config

import (
	"strings"
	"testing"
)

func TestCryptoConfig_PostQuantumDefaultsToWarnAndRefusesOtherValues(t *testing.T) {
	for yaml, want := range map[string]string{
		"":                                   PostQuantumWarn,
		"crypto: {}\n":                       PostQuantumWarn,
		"crypto:\n  post_quantum: allow\n":   PostQuantumAllow,
		"crypto:\n  post_quantum: require\n": PostQuantumRequire,
	} {
		cfg, err := loadYAMLString(t, workspaceYAMLHead+yaml)
		if err != nil {
			t.Fatalf("%q: %v", yaml, err)
		}
		if got := cfg.Crypto.ResolvedPostQuantum(); got != want {
			t.Errorf("%q: %q, want %q", yaml, got, want)
		}
	}
	for yaml, want := range map[string]string{
		"crypto:\n  post_quantum: required\n": "post_quantum",
		"crypto:\n  postquantum: require\n":   "postquantum",
	} {
		if _, err := loadYAMLString(t, workspaceYAMLHead+yaml); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want a refusal naming %s", yaml, err, want)
		}
	}
}
