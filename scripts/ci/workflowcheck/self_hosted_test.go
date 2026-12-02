package workflowcheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestSelfHostedRunsOn_ForkPullRequestsStayOnGitHubHosted: a job may target the
// self-hosted runners only through one of the two expressions below, each off unless
// the CI_SELF_HOSTED variable is "true", sending a fork's pull request to
// ubuntu-latest, and keeping pull requests (cloud-home*) and main (cloud-home-main*)
// on separate runner classes, whose caches must never mix. The runners enforce the
// same rules themselves, since a fork runs its own copy of the workflow; this keeps
// the repository's own jobs routed where the runners will admit them.
//
// The two expressions differ only in the pool: the regular one for the Go suites,
// the light one for short jobs (checks, audits, Node and Python builds), which get
// runners of their own so they never wait behind a long race shard.
func TestSelfHostedRunsOn_ForkPullRequestsStayOnGitHubHosted(t *testing.T) {
	const regular = `${{ vars.CI_SELF_HOSTED == 'true' && (github.event_name == 'pull_request' && github.event.pull_request.head.repo.full_name == github.repository && fromJSON('["self-hosted","cloud-home"]') || github.event_name != 'pull_request' && github.ref == 'refs/heads/main' && fromJSON('["self-hosted","cloud-home-main"]')) || 'ubuntu-latest' }}`
	const light = `${{ vars.CI_SELF_HOSTED == 'true' && (github.event_name == 'pull_request' && github.event.pull_request.head.repo.full_name == github.repository && fromJSON('["self-hosted","cloud-home-light"]') || github.event_name != 'pull_request' && github.ref == 'refs/heads/main' && fromJSON('["self-hosted","cloud-home-main-light"]')) || 'ubuntu-latest' }}`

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
			if s != regular && s != light {
				t.Errorf("%s: job %q runs-on = %v; a self-hosted job must use exactly\n  %s\nor\n  %s", filepath.Base(f), id, job.RunsOn, regular, light)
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
