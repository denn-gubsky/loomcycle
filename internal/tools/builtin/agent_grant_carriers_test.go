package builtin

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// An agent's memory grants and decision block are copied field by field: from
// the definition through each adapter, and into the run policy at each place one
// is built. A copy that misses a field leaves it zero on exactly the path nobody
// tested, which for a grant means denied. These guards read the source and count
// a field against a sibling that every such place carries; a hand-written list
// of the places would be a second copy that drifts.

// fieldCarries counts the places src carries a field: a struct-literal field
// ("Name: …") or an assignment ("x.Name = …"). A comment, a type or a helper
// named after the field must not stand in for a carry that is missing, and
// normalising the field away ("= nil") is not one.
func fieldCarries(src, name string) int {
	n := 0
	for _, m := range regexp.MustCompile(`(?m)(^\s+`+name+`:\s|\.`+name+` = ).*$`).FindAllString(src, -1) {
		if !strings.HasSuffix(strings.TrimSpace(m), "= nil") {
			n++
		}
	}
	return n
}

func readSource(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// Every place a run's policy is built from an agent sets each of these, the empty
// value included: a site that skipped one would run a child under its parent's.
func TestAgentGrants_AreSetWhereverARunsPolicyIsBuilt(t *testing.T) {
	// Every non-test file of the HTTP server package, where RunOnce, resume and
	// the spawn path build it: listed from the directory, so a site that moves
	// between files stays in the sweep.
	files, err := filepath.Glob("../../api/http/*.go")
	if err != nil {
		t.Fatal(err)
	}
	// The operator plane (substrate_admin.go) grants consolidation outright; it
	// has no agent to take the rest from.
	fromAgent := regexp.MustCompile(`(?m)^\s+Consolidation:\s+\w+\.MemoryConsolidation,`)
	total := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src := readSource(t, f)
		sites := len(fromAgent.FindAllString(src, -1))
		total += sites
		for field, re := range map[string]string{
			"RecallIncludeTurns": `(?m)^\s+RecallIncludeTurns:\s`,
			"RecallAttachTraces": `(?m)^\s+RecallAttachTraces:\s`,
			"Rerank":             `(?m)^\s+Rerank:\s`,
			"Units":              `(?m)^\s+Units:\s`,
			"Decision":           `(?m)^\s+Decision:\s+\w+\.Decision,`,
		} {
			if got := len(regexp.MustCompile(re).FindAllString(src, -1)); got != sites {
				t.Errorf("%s builds a run's memory policy %d times but sets %s %d times", f, sites, field, got)
			}
		}
	}
	if total == 0 {
		t.Fatal("found no place that builds a run's memory policy")
	}
}

// Declared in yaml, frontmatter or an AgentDef overlay, each must survive every
// adapter: an agent authored with a grant and reloaded must still hold it. The
// *_def_scopes overlay once did not.
func TestAgentGrants_RoundTripTheAgentDefinition(t *testing.T) {
	for _, f := range []string{"../../agents/loader.go", "../../agents/sign.go", "../../lookup/agent.go", "agentdef.go"} {
		src := readSource(t, f)
		sibling := fieldCarries(src, "RecallIncludeTurns")
		if sibling == 0 {
			t.Fatalf("%s carries RecallIncludeTurns nowhere, so there is nothing to count against", f)
		}
		for _, field := range []string{"RecallAttachTraces", "MemoryRerank", "MemoryUnits", "Decision"} {
			if got := fieldCarries(src, field); got < sibling {
				t.Errorf("%s carries RecallIncludeTurns %d times but %s only %d", f, sibling, field, got)
			}
		}
	}
}
