package workflowcheck

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// runsPackageCode matches a command that runs code an npm or Python package
// brings with it: an install (lifecycle scripts), a package script, a build
// backend, or a repository script or make target that does one of these.
var runsPackageCode = regexp.MustCompile(
	`\bnpm\s+(?:-\S+\s+(?:[^-\s]\S*\s+)?)*(ci|i|install|add|update|run|run-script|test|t|start|exec|rebuild)\b` +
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
			if (strings.Contains(l, "npm publish") || strings.Contains(l, "npm pack")) &&
				(!strings.Contains(l, "--ignore-scripts") || !strings.Contains(l, "TARBALL")) {
				out = append(out, "packs or publishes something other than a packed tarball with --ignore-scripts: "+l)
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
		if strings.HasPrefix(s.Uses, "actions/download-artifact@") {
			path := strings.TrimSuffix(strings.TrimSpace(fmt.Sprint(s.With["path"])), "/")
			if s.With["path"] == nil || path == "" || path == "." || path == "${{ github.workspace }}" {
				out = append(out, "extracts an artifact over the workspace root")
			}
		}
	}
	return out
}

// uncheckedUploads lists the uploads to npm or PyPI with no check of the files
// before them: the build job that made those files ran packages' code. It
// looks for what the checks cannot do without, so it catches a check that was
// removed, not one that was weakened.
func uncheckedUploads(job workflowJob) []string {
	var out []string
	before := "" // every command so far
	checked := func(marks ...string) bool {
		for _, m := range marks {
			if !strings.Contains(before, m) {
				return false
			}
		}
		return true
	}
	for _, s := range job.Steps {
		for _, l := range shellLines(s.Run) {
			if strings.HasPrefix(l, "npm publish") && !checked("pacote.manifest(", "process.env.WANT", "publishConfig", "m.tag ") {
				out = append(out, "publishes a tarball whose name, version and options nothing checked")
			}
			before += l + "\n"
		}
		if strings.HasPrefix(s.Uses, "pypa/gh-action-pypi-publish@") && !checked(".dist-info/METADATA", "PKG-INFO", "TAG_REF") {
			out = append(out, "publishes Python files whose name and version nothing checked")
		}
	}
	return out
}

// cacheViolations lists the steps of a job that restore a cache. Other jobs
// write the cache, some after running packages' code. setup-go, setup-node,
// setup-qemu-action and setup-buildx-action cache unless told not to.
func cacheViolations(job workflowJob) []string {
	var out []string
	for _, s := range job.Steps {
		action, _, _ := strings.Cut(s.Uses, "@")
		with := func(k string) string {
			if s.With[k] == nil {
				return ""
			}
			return fmt.Sprint(s.With[k])
		}
		bad := false
		switch {
		case action == "actions/setup-go":
			bad = with("cache") != "false"
		case action == "actions/setup-node":
			bad = with("cache") != "" || with("package-manager-cache") != "false"
		case action == "actions/setup-python":
			bad = with("cache") != ""
		case action == "docker/setup-qemu-action":
			bad = with("cache-image") != "false"
		case action == "docker/setup-buildx-action":
			bad = with("cache-binary") != "false"
		case action == "docker/build-push-action":
			bad = with("cache-from") != ""
		case action == "actions/cache", strings.HasPrefix(action, "actions/cache/"):
			bad = true
		}
		if bad {
			out = append(out, "may restore a cache other jobs write: "+action)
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
			credentialed := environmentName(job.Environment) == releaseEnvironment ||
				len(publishSecrets(job.node)) > 0 || grantsIDTokenWrite(job.Permissions, wf.Permissions)
			if !credentialed && !writesSomething(job.Permissions, wf.Permissions) {
				continue
			}
			publishing++
			violations := append(publishViolations(job), uncheckedUploads(job)...)
			if credentialed {
				violations = append(violations, cacheViolations(job)...)
			}
			for _, v := range violations {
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
		{"install after a flag", workflowStep{Run: "npm --prefix x ci"}, true},
		{"install after a bare flag", workflowStep{Run: "npm --silent ci"}, true},
		{"npm's own directory", workflowStep{Run: "npm root -g"}, false},
		{"global npm", workflowStep{Run: "npm install -g npm@latest"}, true},
		{"web build", workflowStep{Run: "make build-ui"}, true},
		{"pip", workflowStep{Run: "python -m pip install --upgrade build"}, true},
		{"directory publish", workflowStep{Run: "npm publish --access public --provenance"}, true},
		{"tarball publish", workflowStep{Run: `npm publish "$TARBALL" --ignore-scripts`}, false},
		{"tarball read", workflowStep{Run: `npm pack "./${TARBALLS[0]}" --dry-run --json --ignore-scripts`}, false},
		{"directory pack", workflowStep{Run: "npm pack"}, true},
		{"artifact over the root", workflowStep{Uses: "actions/download-artifact@x", With: map[string]any{"path": "."}}, true},
		{"artifact with no path", workflowStep{Uses: "actions/download-artifact@x"}, true},
		{"artifact in a directory", workflowStep{Uses: "actions/download-artifact@x", With: map[string]any{"path": "out"}}, false},
		{"setup-go's default cache", workflowStep{Uses: "actions/setup-go@x"}, true},
		{"setup-go without one", workflowStep{Uses: "actions/setup-go@x", With: map[string]any{"cache": false}}, false},
		{"setup-node's default cache", workflowStep{Uses: "actions/setup-node@x"}, true},
		{"setup-node without one", workflowStep{Uses: "actions/setup-node@x", With: map[string]any{"package-manager-cache": false}}, false},
		{"setup-qemu's default cache", workflowStep{Uses: "docker/setup-qemu-action@x"}, true},
		{"setup-qemu without one", workflowStep{Uses: "docker/setup-qemu-action@x", With: map[string]any{"cache-image": false}}, false},
		{"setup-buildx's default cache", workflowStep{Uses: "docker/setup-buildx-action@x"}, true},
		{"setup-buildx without one", workflowStep{Uses: "docker/setup-buildx-action@x", With: map[string]any{"cache-binary": false}}, false},
		{"a comment", workflowStep{Run: "# not npm ci\ncosign sign --yes x"}, false},
		{"goreleaser with hooks", workflowStep{Uses: "goreleaser/goreleaser-action@x", With: map[string]any{"args": "release --clean"}}, true},
		{"goreleaser, one arm", workflowStep{Uses: "goreleaser/goreleaser-action@x", With: map[string]any{"args": "a && 'release --clean --skip=before' || 'release --clean --skip=docker'"}}, true},
		{"goreleaser without hooks", workflowStep{Uses: "goreleaser/goreleaser-action@x", With: map[string]any{"args": "release --clean --skip=before,docker"}}, false},
	} {
		job := workflowJob{Steps: []workflowStep{tc.step}}
		if got := append(publishViolations(job), cacheViolations(job)...); (len(got) > 0) != tc.bad {
			t.Errorf("%s: violations %v, want some = %v", tc.name, got, tc.bad)
		}
	}
}

func TestUncheckedUploads_NeedTheCheckBeforeTheUpload(t *testing.T) {
	npmCheck := workflowStep{Run: "pacote.manifest(x) process.env.WANT m.publishConfig m.tag !== undefined"}
	npmUpload := workflowStep{Run: `npm publish "$TARBALL" --ignore-scripts`}
	pyCheck := workflowStep{Run: "${TAG_REF#python-v} .dist-info/METADATA PKG-INFO"}
	pyUpload := workflowStep{Uses: "pypa/gh-action-pypi-publish@x"}
	for _, tc := range []struct {
		name  string
		steps []workflowStep
		want  int
	}{
		{"npm checked", []workflowStep{npmCheck, npmUpload}, 0},
		{"npm unchecked", []workflowStep{npmUpload}, 1},
		{"npm checked too late", []workflowStep{npmUpload, npmCheck}, 1},
		{"PyPI checked", []workflowStep{pyCheck, pyUpload}, 0},
		{"PyPI unchecked", []workflowStep{pyUpload}, 1},
	} {
		if got := uncheckedUploads(workflowJob{Steps: tc.steps}); len(got) != tc.want {
			t.Errorf("%s: %v, want %d", tc.name, got, tc.want)
		}
	}
}
