package workflowcheck

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestRulesetFile_EveryRequiredCheckNamesARealJob: a required check whose job
// was renamed or removed never reports, so every merge waits for it for ever,
// and the temptation is to drop the rule. The rule is to rename the context in
// .github/rulesets/main-protect.json (and the live ruleset) with the job.
// A matrix job's name carries a ${{ }} expression; it matches on the text
// before it.
func TestRulesetFile_EveryRequiredCheckNamesARealJob(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	raw, err := os.ReadFile(filepath.Join(root, ".github", "rulesets", "main-protect.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rs struct {
		Rules []struct {
			Type       string `json:"type"`
			Parameters struct {
				Checks []struct {
					Context string `json:"context"`
				} `json:"required_status_checks"`
			} `json:"parameters"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(raw, &rs); err != nil {
		t.Fatal(err)
	}
	var contexts []string
	for _, r := range rs.Rules {
		if r.Type == "required_status_checks" {
			for _, c := range r.Parameters.Checks {
				contexts = append(contexts, c.Context)
			}
		}
	}
	if len(contexts) == 0 {
		t.Fatal("the ruleset file requires no status check")
	}

	files, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	expr := regexp.MustCompile(`\$\{\{[^}]*\}\}`)
	var names []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var wf struct {
			Jobs map[string]struct {
				Name string `yaml:"name"`
			} `yaml:"jobs"`
		}
		if err := yaml.Unmarshal(b, &wf); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, j := range wf.Jobs {
			names = append(names, j.Name)
		}
	}
	for _, c := range contexts {
		found := false
		for _, n := range names {
			if n == c {
				found = true
			} else if expr.MatchString(n) {
				// "govulncheck (${{ matrix.module }})" -> prefix "govulncheck ("
				if prefix, _, _ := strings.Cut(n, "${{"); prefix != "" && strings.HasPrefix(c, prefix) {
					found = true
				}
			}
		}
		if !found {
			t.Errorf("required check %q matches no workflow job name; rename it in the ruleset file and the live ruleset together", c)
		}
	}
}
