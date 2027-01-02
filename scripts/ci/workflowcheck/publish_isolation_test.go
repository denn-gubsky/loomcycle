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

// runsProjectCode matches a command that runs a file of the repository or of a
// build artifact: a script by its name, a program by its path, a make target.
var runsProjectCode = regexp.MustCompile(
	`(?:^|[\s"'/])[\w.-]+\.(?:sh|py|[cm]?[jt]s)(?:$|[\s"';&|)])` +
		`|(?:^|[;&|(]\s*)\.{1,2}/\w` +
		`|\bmake(?:\s|$|[;&|)])|\bgo\s+(?:run|test|generate)\b`)

// flags are the options between a program and its subcommand, each with at
// most one value of its own.
const flags = `["']?(?:\s+-\S+(?:\s+(?:"[^"]*"|'[^']*'|[^-\s]\S*))?)*\s+["']?`

// The commands that upload a package, or pack what will be uploaded. They are
// looked for anywhere in a line, quoted text included: a message that names one
// is easier to reword than a command that hides is to find.
var (
	npmPublish     = regexp.MustCompile(`\bnpm` + flags + `publish\b`)
	npmPackPublish = regexp.MustCompile(`\bnpm` + flags + `(?:publish|pack)\b`)
	twineUpload    = regexp.MustCompile(`\btwine` + flags + `upload\b`)
)

// trailingComment is a shell comment after a command. A "#" inside quotes
// matches too: cutting there can only hide an option or a check from this
// package and so fail a workflow, never pass one.
var trailingComment = regexp.MustCompile(`(?:^|[\s;&|()])#.*`)

// npm's --provenance, and the forms that turn it off again.
var (
	provenanceOn  = regexp.MustCompile(`\s--provenance(?:=true)?(?:\s|$)`)
	provenanceOff = regexp.MustCompile(`\s--(?:no-provenance\b|provenance[\s=]+["']?false\b)`)
)

// commandsIn are the commands of a line that start with a match of re, each up
// to the next shell separator or comment, so that one command's options, or a
// comment's words, do not pass for another's.
func commandsIn(l string, re *regexp.Regexp) []string {
	var out []string
	for _, at := range re.FindAllStringIndex(l, -1) {
		cmd := trailingComment.ReplaceAllString(l[at[0]:], "")
		if end := strings.IndexAny(cmd, ";&|)`"); end >= 0 {
			cmd = cmd[:end]
		}
		out = append(out, cmd)
	}
	return out
}

const pypiPublishAction = "pypa/gh-action-pypi-publish@"

// uploadsPackage: the job itself uploads to npm or PyPI.
func uploadsPackage(job workflowJob) bool {
	for _, s := range job.Steps {
		if strings.HasPrefix(s.Uses, pypiPublishAction) {
			return true
		}
		for _, l := range shellLines(s.Run) {
			if npmPublish.MatchString(l) || twineUpload.MatchString(l) {
				return true
			}
		}
	}
	return false
}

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

// shellLines are a run script's lines without its comments, a line that a
// backslash continues joined with the next.
func shellLines(run string) []string {
	var out []string
	open := "" // the continued line so far
	for _, l := range strings.Split(run, "\n") {
		l = strings.TrimSpace(l)
		if open == "" && strings.HasPrefix(l, "#") {
			continue
		}
		if part, more := strings.CutSuffix(l, "\\"); more {
			open += part + " "
			continue
		}
		if l = strings.TrimSpace(open + l); l != "" {
			out = append(out, l)
		}
		open = ""
	}
	if open = strings.TrimSpace(open); open != "" {
		out = append(out, open)
	}
	return out
}

// publishViolations lists what a publishing job does that could run a
// dependency's code beside its credentials.
func publishViolations(job workflowJob) []string {
	var out []string
	uploads := uploadsPackage(job)
	for _, s := range job.Steps {
		for _, l := range shellLines(s.Run) {
			if runsPackageCode.MatchString(l) {
				out = append(out, "runs package code: "+l)
			} else if uploads && runsProjectCode.MatchString(l) {
				out = append(out, "runs project code in the job that uploads: "+l)
			}
			// Without a tarball npm packs the directory and runs its scripts.
			for _, cmd := range commandsIn(l, npmPackPublish) {
				if !strings.Contains(cmd, "--ignore-scripts") || !strings.Contains(cmd, "TARBALL") {
					out = append(out, "packs or publishes something other than a packed tarball with --ignore-scripts: "+cmd)
				}
			}
			for _, cmd := range commandsIn(l, npmPublish) {
				if !provenanceOn.MatchString(cmd) || provenanceOff.MatchString(cmd) {
					out = append(out, "publishes to npm without --provenance: "+cmd)
				}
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
	pypi := func() {
		if !checked(".dist-info/METADATA", "PKG-INFO", "TAG_REF") {
			out = append(out, "publishes Python files whose name and version nothing checked")
		}
	}
	for _, s := range job.Steps {
		for _, l := range shellLines(s.Run) {
			if npmPublish.MatchString(l) && !checked("pacote.manifest(", "process.env.WANT", "publishConfig", "m.tag ") {
				out = append(out, "publishes a tarball whose name, version and options nothing checked")
			}
			if twineUpload.MatchString(l) {
				pypi()
			}
			before += trailingComment.ReplaceAllString(l, "") + "\n"
		}
		if strings.HasPrefix(s.Uses, pypiPublishAction) {
			pypi()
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
		{"tarball publish", workflowStep{Run: `npm publish "$TARBALL" --provenance --ignore-scripts`}, false},
		{"tarball publish without provenance", workflowStep{Run: `npm publish "$TARBALL" --ignore-scripts`}, true},
		{"provenance turned off", workflowStep{Run: `npm publish "$TARBALL" --provenance=false --ignore-scripts`}, true},
		{"provenance turned off after it is on", workflowStep{Run: `npm publish "$TARBALL" --provenance --no-provenance --ignore-scripts`}, true},
		{"provenance given false as a word", workflowStep{Run: `npm publish "$TARBALL" --provenance false --ignore-scripts`}, true},
		{"options in a trailing comment", workflowStep{Run: `npm publish --provenance # "$TARBALL" --ignore-scripts`}, true},
		{"provenance in a trailing comment", workflowStep{Run: `npm publish "$TARBALL" --ignore-scripts # --provenance`}, true},
		{"a trailing comment after the options", workflowStep{Run: `npm publish "$TARBALL" --provenance --ignore-scripts # the checked file`}, false},
		{"tarball read", workflowStep{Run: `npm pack "./${TARBALLS[0]}" --dry-run --json --ignore-scripts`}, false},
		{"directory pack", workflowStep{Run: "npm pack"}, true},
		{"directory publish after a flag", workflowStep{Run: "npm --loglevel verbose publish"}, true},
		{"directory publish over two lines", workflowStep{Run: "npm \\\n  publish"}, true},
		{"another command's options", workflowStep{Run: `npm publish; echo "$TARBALL" --ignore-scripts`}, true},
		{"node script beside twine", workflowStep{Run: "node tools/script.js\ntwine upload dist/*"}, true},
		{"script beside npm publish", workflowStep{Run: "./build\nnpm publish \"$TARBALL\" --provenance --ignore-scripts"}, true},
		{"make beside python -m twine", workflowStep{Run: "make dist && python3 -m twine upload dist/*"}, true},
		{"bare make beside twine", workflowStep{Run: "make\ntwine upload dist/*"}, true},
		{"bare make before a separator", workflowStep{Run: "make; twine upload dist/*"}, true},
		{"twine alone", workflowStep{Run: "twine upload dist/*"}, false},
		{"a script in a job that uploads nothing", workflowStep{Run: "node tools/script.js"}, false},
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
		{"npm checked only in a trailing comment", []workflowStep{{Run: "true # " + npmCheck.Run}, npmUpload}, 1},
		{"npm after cd", []workflowStep{{Run: `cd x && npm publish "$TARBALL" --ignore-scripts`}}, 1},
		{"npm in an if", []workflowStep{{Run: `if [ -n "$X" ]; then npm publish "$TARBALL" --ignore-scripts; fi`}}, 1},
		{"npm after a flag", []workflowStep{{Run: `npm --loglevel x publish "$TARBALL" --ignore-scripts`}}, 1},
		{"npm after a quoted flag value", []workflowStep{{Run: `npm --prefix "a b" publish "$TARBALL" --ignore-scripts`}}, 1},
		{"npm over two lines", []workflowStep{{Run: "npm \\\n  publish \"$TARBALL\" --ignore-scripts"}}, 1},
		{"npm after a comment that ends in a backslash", []workflowStep{{Run: "# note \\\nnpm publish \"$TARBALL\" --ignore-scripts"}}, 1},
		{"npm only in a comment", []workflowStep{{Run: "# npm publish"}}, 0},
		{"twine unchecked", []workflowStep{{Run: "python -m twine --no-color upload dist/*"}}, 1},
		{"twine checked", []workflowStep{pyCheck, {Run: "twine upload dist/*"}}, 0},
		{"PyPI checked", []workflowStep{pyCheck, pyUpload}, 0},
		{"PyPI unchecked", []workflowStep{pyUpload}, 1},
	} {
		if got := uncheckedUploads(workflowJob{Steps: tc.steps}); len(got) != tc.want {
			t.Errorf("%s: %v, want %d", tc.name, got, tc.want)
		}
	}
}

func TestPublishViolations_NoProjectCodeBesideThePyPIAction(t *testing.T) {
	upload := workflowStep{Uses: pypiPublishAction + "x"}
	if got := publishViolations(workflowJob{Steps: []workflowStep{upload}}); len(got) != 0 {
		t.Errorf("the upload alone: %v", got)
	}
	if got := publishViolations(workflowJob{Steps: []workflowStep{{Run: "python3 tools/stamp.py"}, upload}}); len(got) != 1 {
		t.Errorf("a script before the upload: %v, want one violation", got)
	}
}
