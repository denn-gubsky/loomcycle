package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeCfg writes a throwaway yaml and returns its path.
func writeCfg(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return p
}

// says is every phrase an error has to hold.
type says = []string

// refusal is one config text the loader refuses, named for the rule it breaks.
type refusal struct {
	name, yaml string
	want       says
}

// loadOn loads base with text after it, as the operator's one layer.
func loadOn(base, text string) (*Config, error) {
	return LoadLayers(Layer{Name: "op", Data: []byte(base + text)})
}

func mustLoadOn(t *testing.T, base, text string) *Config {
	t.Helper()
	cfg, err := loadOn(base, text)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return cfg
}

func refuseOn(t *testing.T, base, text string, want ...string) {
	t.Helper()
	_, err := loadOn(base, text)
	wantError(t, err, want...)
}

// refuseEach wants each row, written after base, refused for its own reason.
func refuseEach(t *testing.T, base string, rows []refusal) {
	t.Helper()
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) { refuseOn(t, base, r.yaml, r.want...) })
	}
}

// refuseTexts is refuseEach for rows of {text, phrase}, where the phrase the
// loader answers with states the rule.
func refuseTexts(t *testing.T, base string, rows [][2]string) {
	t.Helper()
	for _, r := range rows {
		t.Run(strings.Join(strings.Fields(r[0]), " "), func(t *testing.T) { refuseOn(t, base, r[0], r[1]) })
	}
}

// warningsSaying are the load's warnings that hold sub.
func warningsSaying(cfg *Config, sub string) []string {
	var out []string
	for _, w := range cfg.Warnings {
		if strings.Contains(w, sub) {
			out = append(out, w)
		}
	}
	return out
}

// checkRefusal wants err to hold every one of want, or no error at all when
// want is empty: for a table of accepted and refused values together.
func checkRefusal(t *testing.T, err error, want ...string) {
	t.Helper()
	if len(want) == 0 || want[0] == "" {
		if err != nil {
			t.Errorf("refused: %v", err)
		}
		return
	}
	wantError(t, err, want...)
}
