package workflowcheck

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// releaseEnvironment is the protected environment every publishing job runs
// in. The owner gives it a required reviewer and deployment-tag rules (fix
// plan §6), so a write account that pushes a tag, or a workflow on a new
// branch, cannot publish or read the publish secrets without the owner's
// approval.
const releaseEnvironment = "release"

// nonPublishSecrets are the secrets a job may read outside the release
// environment: the workflow's own token, and the read-only token the
// governance job reads the ruleset history with.
var nonPublishSecrets = map[string]bool{
	"GITHUB_TOKEN":       true,
	"RULESET_READ_TOKEN": true,
}

type workflowJob struct {
	Environment any            `yaml:"environment"` // a name, or {name, url}
	Permissions any            `yaml:"permissions"` // a map, or read-all / write-all
	Needs       any            `yaml:"needs"`       // a job id, or a list of them
	Env         map[string]any `yaml:"env"`
	Steps       []workflowStep `yaml:"steps"`
	node        yaml.Node
}

type workflowStep struct {
	If   string         `yaml:"if"`
	Env  map[string]any `yaml:"env"`
	Run  string         `yaml:"run"`
	Uses string         `yaml:"uses"`
	With map[string]any `yaml:"with"`
}

type workflowFile struct {
	path        string
	raw         string
	On          any `yaml:"on"` // an event, a list of them, or a map
	Permissions any `yaml:"permissions"`
	Jobs        map[string]workflowJob
}

func readWorkflows(t *testing.T) []workflowFile {
	t.Helper()
	dir := filepath.Join("..", "..", "..", ".github", "workflows")
	files, err := filepath.Glob(filepath.Join(dir, "*.yml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflows under %s: %v", dir, err)
	}
	var out []workflowFile
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var wf workflowFile
		if err := yaml.Unmarshal(raw, &wf); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		// Each job's raw YAML, to find the secrets it names anywhere in it.
		var doc struct {
			Jobs map[string]yaml.Node `yaml:"jobs"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for id, job := range wf.Jobs {
			job.node = doc.Jobs[id]
			wf.Jobs[id] = job
		}
		wf.path = filepath.Base(f)
		wf.raw = string(raw)
		out = append(out, wf)
	}
	return out
}

// grantsIDTokenWrite: a job-level permissions block replaces the workflow's, so
// the workflow's grant counts only for a job with none of its own.
func grantsIDTokenWrite(job, workflow any) bool {
	perms := job
	if perms == nil {
		perms = workflow
	}
	switch p := perms.(type) {
	case string:
		return p == "write-all"
	case map[string]any:
		v, _ := p["id-token"].(string)
		return v == "write"
	}
	return false
}

// grantsPublishWrite: the job's own token can create a release or push a
// package. As with id-token, a job-level block replaces the workflow's.
func grantsPublishWrite(job, workflow any) bool {
	perms := job
	if perms == nil {
		perms = workflow
	}
	switch p := perms.(type) {
	case string:
		return p == "write-all"
	case map[string]any:
		return p["contents"] == "write" || p["packages"] == "write"
	}
	return false
}

var secretRef = regexp.MustCompile(`secrets\.([A-Za-z_][A-Za-z0-9_]*)`)

func publishSecrets(n yaml.Node) []string {
	b, err := yaml.Marshal(&n)
	if err != nil {
		return nil
	}
	var out []string
	for _, m := range secretRef.FindAllStringSubmatch(string(b), -1) {
		if !nonPublishSecrets[m[1]] {
			out = append(out, m[1])
		}
	}
	return out
}

func environmentName(env any) string {
	switch e := env.(type) {
	case string:
		return e
	case map[string]any:
		s, _ := e["name"].(string)
		return s
	}
	return ""
}

// TestPublishJobs_EveryOneDeclaresTheReleaseEnvironment: a job that reads a
// publish secret (Docker Hub, the Homebrew tap), can mint an OIDC token
// (npm and PyPI trusted publishing, cosign, build attestations) or can create a
// release or push a package with its own token publishes in the project's name,
// so it runs in the `release` environment. Outside it, a
// write account can push a workflow on a new branch that reads the secrets,
// or a tag on an unreviewed commit that publishes from it.
func TestPublishJobs_EveryOneDeclaresTheReleaseEnvironment(t *testing.T) {
	publishing := 0
	for _, wf := range readWorkflows(t) {
		for id, job := range wf.Jobs {
			secrets := publishSecrets(job.node)
			oidc := grantsIDTokenWrite(job.Permissions, wf.Permissions)
			write := grantsPublishWrite(job.Permissions, wf.Permissions)
			if len(secrets) == 0 && !oidc && !write {
				continue
			}
			publishing++
			if got := environmentName(job.Environment); got != releaseEnvironment {
				t.Errorf("%s: job %q (secrets %v, id-token write %v, contents or packages write %v) runs in environment %q; want %q",
					wf.path, id, secrets, oidc, write, got, releaseEnvironment)
			}
		}
	}
	if publishing < 10 {
		t.Fatalf("found only %d publishing jobs: the check no longer reads the workflows", publishing)
	}
}

// usesLine is a step's or a job's `uses:` (a list item or a key).
var usesLine = regexp.MustCompile(`(?m)^\s*(?:-\s+)?uses:\s*["']?([^\s"'#]+)`)
var pinnedRef = regexp.MustCompile(`@[0-9a-f]{40}$`)

// TestWorkflowUses_EveryOneIsPinnedToACommitSHA: a tag or branch of an action
// can be moved to other code by whoever controls the action's repository; a
// commit SHA cannot. A local action (./…) is this repository's own code.
func TestWorkflowUses_EveryOneIsPinnedToACommitSHA(t *testing.T) {
	seen := 0
	for _, wf := range readWorkflows(t) {
		for _, m := range usesLine.FindAllStringSubmatch(wf.raw, -1) {
			ref := m[1]
			seen++
			if strings.HasPrefix(ref, "./") {
				continue
			}
			if !pinnedRef.MatchString(ref) {
				t.Errorf("%s: uses %q is not pinned to a 40-hex commit SHA", wf.path, ref)
			}
		}
	}
	if seen < 50 {
		t.Fatalf("saw only %d uses: lines: the pattern no longer matches the workflows", seen)
	}
}

const onMainScript = "scripts/ci/tag-on-main.sh"

func jobChecksOnMain(job workflowJob) bool {
	for _, s := range job.Steps {
		if strings.Contains(s.Run, onMainScript) {
			return true
		}
	}
	return false
}

func needsList(n any) []string {
	switch v := n.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, e := range v {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// TestReleaseJobs_EveryOneRunsAfterTheOnMainCheck: a tag on a commit that is
// not on main was never reviewed under the main ruleset, so a release-
// environment job runs only after scripts/ci/tag-on-main.sh passed, in the job
// itself or in a job it needs (directly or through others). This catches a
// mistaken tag; a deliberate one can also edit the workflow at its own commit,
// which is what the environment's reviewer and the tag ruleset are for.
func TestReleaseJobs_EveryOneRunsAfterTheOnMainCheck(t *testing.T) {
	checked := 0
	for _, wf := range readWorkflows(t) {
		var ids []string
		for id := range wf.Jobs {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			if environmentName(wf.Jobs[id].Environment) != releaseEnvironment {
				continue
			}
			checked++
			seen := map[string]bool{}
			var reaches func(string) bool
			reaches = func(j string) bool {
				if seen[j] {
					return false
				}
				seen[j] = true
				job, ok := wf.Jobs[j]
				if !ok {
					return false
				}
				if jobChecksOnMain(job) {
					return true
				}
				for _, n := range needsList(job.Needs) {
					if reaches(n) {
						return true
					}
				}
				return false
			}
			if !reaches(id) {
				t.Errorf("%s: job %q runs in the release environment without %s in it or in a job it needs",
					wf.path, id, onMainScript)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no job runs in the release environment")
	}
}
