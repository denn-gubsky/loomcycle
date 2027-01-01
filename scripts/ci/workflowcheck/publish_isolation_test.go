package workflowcheck

import (
	"regexp"
	"strings"
	"testing"
)

// runsPackageCode matches a command that runs code an npm or Python package
// brings with it: an install (lifecycle scripts), a package script, a build
// backend, or a repository script or make target that does one of these.
var runsPackageCode = regexp.MustCompile(
	`\bnpm\s+(ci|i|install|add|update|run|run-script|test|t|start|exec|pack|rebuild)\b` +
		`|\b(npx|yarn|pnpm|vite|vitest|tsc)\b` +
		`|\bpip3?\s+install\b|\bpython3?\s+-m\s+(build|pip|pytest)\b|\bpytest\b` +
		`|\bmake\s+(build-ui|build-all|webui-bundle|js-\w+)\b` +
		`|js-packages\.sh|third-party-licenses\.sh|ts-workspace-bundle\.sh`)

// writesSomething: a job whose own permissions include any write can publish
// or change something with them.
func writesSomething(job, workflow any) bool {
	perms := job
	if perms == nil {
		perms = workflow
	}
	switch p := perms.(type) {
	case string:
		return p == "write-all"
	case map[string]any:
		for _, v := range p {
			if v == "write" {
				return true
			}
		}
	}
	return false
}

// shellLines are a run script's lines without its comments.
func shellLines(run string) []string {
	var out []string
	for _, l := range strings.Split(run, "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

// publishViolations lists what a publishing job does that could run a
// dependency's code beside its credentials.
func publishViolations(job workflowJob) []string {
	var out []string
	for _, s := range job.Steps {
		for _, l := range shellLines(s.Run) {
			if runsPackageCode.MatchString(l) {
				out = append(out, "runs package code: "+l)
			}
			// Without a tarball npm packs the directory and runs its scripts.
			if strings.Contains(l, "npm publish") &&
				(!strings.Contains(l, "--ignore-scripts") || !strings.Contains(l, "TARBALL")) {
				out = append(out, "publishes something other than a packed tarball with --ignore-scripts: "+l)
			}
		}
		if strings.HasPrefix(s.Uses, "goreleaser/goreleaser-action@") {
			args, _ := s.With["args"].(string)
			// Both arms of a conditional need it: .goreleaser.yaml's before
			// hooks install npm packages.
			if n := strings.Count(args, "release --clean"); n == 0 || strings.Count(args, "--skip=before") != n {
				out = append(out, "goreleaser runs its before hooks: "+args)
			}
		}
	}
	return out
}

// TestPublishJobs_NoneRunsADependencysCode: an npm install runs every
// dependency's install scripts, and a build or a test runs its code. In a job
// that holds a publish secret or an OIDC token, one hostile package could
// publish or sign as the project, and the provenance would verify. Such code
// runs in a job with a read-only token, and the publishing job uploads what
// that job made.
func TestPublishJobs_NoneRunsADependencysCode(t *testing.T) {
	publishing := 0
	for _, wf := range readWorkflows(t) {
		for id, job := range wf.Jobs {
			// The write clause alone would take in jobs that only comment on
			// an issue; they install nothing either, so hold them to it too.
			if environmentName(job.Environment) != releaseEnvironment &&
				len(publishSecrets(job.node)) == 0 &&
				!writesSomething(job.Permissions, wf.Permissions) {
				continue
			}
			publishing++
			for _, v := range publishViolations(job) {
				t.Errorf("%s: job %q %s", wf.path, id, v)
			}
		}
	}
	if publishing < 10 {
		t.Fatalf("found only %d publishing jobs: the check no longer reads the workflows", publishing)
	}
}

func TestPublishViolations_CatchesEachShape(t *testing.T) {
	for _, tc := range []struct {
		name string
		step workflowStep
		bad  bool
	}{
		{"install", workflowStep{Run: "npm ci"}, true},
		{"global npm", workflowStep{Run: "npm install -g npm@latest"}, true},
		{"web build", workflowStep{Run: "make build-ui"}, true},
		{"pip", workflowStep{Run: "python -m pip install --upgrade build"}, true},
		{"directory publish", workflowStep{Run: "npm publish --access public --provenance"}, true},
		{"tarball publish", workflowStep{Run: `npm publish "./${TARBALLS[0]}" --ignore-scripts`}, false},
		{"a comment", workflowStep{Run: "# not npm ci\ncosign sign --yes x"}, false},
		{"goreleaser with hooks", workflowStep{Uses: "goreleaser/goreleaser-action@x", With: map[string]any{"args": "release --clean"}}, true},
		{"goreleaser, one arm", workflowStep{Uses: "goreleaser/goreleaser-action@x", With: map[string]any{"args": "a && 'release --clean --skip=before' || 'release --clean --skip=docker'"}}, true},
		{"goreleaser without hooks", workflowStep{Uses: "goreleaser/goreleaser-action@x", With: map[string]any{"args": "release --clean --skip=before,docker"}}, false},
	} {
		if got := publishViolations(workflowJob{Steps: []workflowStep{tc.step}}); (len(got) > 0) != tc.bad {
			t.Errorf("%s: violations %v, want some = %v", tc.name, got, tc.bad)
		}
	}
}
