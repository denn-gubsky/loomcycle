package workflowcheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestSelfHostedRunsOn_ForkPullRequestsStayOnGitHubHosted: a job may target the
// self-hosted runners only through the one expression that sends a pull request from
// a fork to ubuntu-latest and is off unless the CI_SELF_HOSTED variable is "true".
// The self-hosted machine must never run code from outside the repository, and the
// variable is the switch that puts every job back on GitHub-hosted runners.
func TestSelfHostedRunsOn_ForkPullRequestsStayOnGitHubHosted(t *testing.T) {
	const want = `${{ (vars.CI_SELF_HOSTED == 'true' && (github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository)) && fromJSON('["self-hosted","cloud-home"]') || 'ubuntu-latest' }}`

	dir := filepath.Join("..", "..", "..", ".github", "workflows")
	files, err := filepath.Glob(filepath.Join(dir, "*.yml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflows under %s: %v", dir, err)
	}
	selfHosted := 0
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var wf struct {
			Jobs map[string]struct {
				RunsOn any `yaml:"runs-on"`
			} `yaml:"jobs"`
		}
		if err := yaml.Unmarshal(raw, &wf); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for id, job := range wf.Jobs {
			s, isString := job.RunsOn.(string)
			mentions := strings.Contains(s, "self-hosted") || strings.Contains(s, "cloud-home")
			if !isString {
				// A literal list such as [self-hosted, cloud-home] bypasses the guard.
				mentions = strings.Contains(strings.ToLower(yamlString(t, job.RunsOn)), "self-hosted") ||
					strings.Contains(yamlString(t, job.RunsOn), "cloud-home")
			}
			if !mentions {
				continue
			}
			selfHosted++
			if s != want {
				t.Errorf("%s: job %q runs-on = %v; a self-hosted job must use exactly\n  %s", filepath.Base(f), id, job.RunsOn, want)
			}
		}
	}
	if selfHosted == 0 {
		t.Log("no job targets the self-hosted runners")
	}
}

func yamlString(t *testing.T, v any) string {
	t.Helper()
	b, err := yaml.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
