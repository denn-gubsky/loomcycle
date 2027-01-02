package workflowcheck

import (
	"fmt"
	"regexp"
	"testing"

	"gopkg.in/yaml.v3"
)

// onlyTagPushes: nothing but a pushed tag starts the workflow. Any other
// trigger (workflow_dispatch, a branch push, a schedule) can start it with a
// branch as its ref.
func onlyTagPushes(on any) bool {
	events, ok := on.(map[string]any)
	if !ok || len(events) != 1 {
		return false
	}
	push, ok := events["push"].(map[string]any)
	if !ok || push["tags"] == nil {
		return false
	}
	for k := range push {
		if k != "tags" && k != "tags-ignore" {
			return false
		}
	}
	return true
}

const notFromTheTag = `(?:needs|inputs|github\.event\w*)\b`

var (
	// An expression that reads what a build job wrote, a manual run's input,
	// or which event started the run.
	notFromTheTagExpr = regexp.MustCompile(`\$\{\{[^}]*\b` + notFromTheTag)
	// A step's `if:` is an expression without the braces.
	notFromTheTagIf = regexp.MustCompile(`\b` + notFromTheTag)
	refTypeTest     = regexp.MustCompile(`"\$REF_TYPE" != "tag"`)
)

// refusesBranches: the step stops a run whose ref is not a tag.
func refusesBranches(s workflowStep) bool {
	if s.If != "" || s.Env["REF_TYPE"] != "${{ github.ref_type }}" {
		return false
	}
	for _, l := range shellLines(s.Run) {
		if refTypeTest.MatchString(trailingComment.ReplaceAllString(l, "")) {
			return true
		}
	}
	return false
}

// tagViolations lists what lets a workflow that uploads to npm or PyPI publish
// a version other than its tag's. Like uncheckedUploads, it catches a check
// that was removed, not one that was weakened.
func tagViolations(wf workflowFile) []string {
	var out []string
	publishes := false
	for _, job := range wf.Jobs {
		publishes = publishes || uploadsPackage(job)
	}
	if !publishes {
		return nil
	}
	for id, job := range wf.Jobs {
		uploads := uploadsPackage(job)
		if !onlyTagPushes(wf.On) {
			refused := false
			for _, s := range job.Steps {
				refused = refused || refusesBranches(s)
				if !refused && (uploadsPackage(workflowJob{Steps: []workflowStep{s}}) || runsPackageCode.MatchString(s.Run)) {
					out = append(out, fmt.Sprintf("job %q builds or publishes before it refuses a run that is not for a tag", id))
					break
				}
			}
		}
		if !uploads {
			continue
		}
		tagRead := false
		values := []any{job.Env}
		for _, s := range job.Steps {
			tagRead = tagRead || s.Env["TAG_REF"] == "${{ github.ref_name }}"
			values = append(values, s.Env, s.With, s.Run)
			if notFromTheTagIf.MatchString(s.If) {
				out = append(out, fmt.Sprintf("job %q has a step that depends on something other than the tag: if: %s", id, s.If))
			}
		}
		if !tagRead {
			out = append(out, fmt.Sprintf("job %q does not read the version from the tag (TAG_REF)", id))
		}
		for _, v := range values {
			if m := notFromTheTagExpr.FindString(fmt.Sprint(v)); m != "" {
				out = append(out, fmt.Sprintf("job %q takes a value from something other than the tag: %s", id, m))
			}
		}
	}
	return out
}

// TestPublishWorkflows_PublishOnlyTheTagsVersion: the release environment
// admits only tags and a reviewer approves each run, but the approval does not
// show which version the job will upload. So the uploading job takes the
// version from the tag, however the run was started, and a run for a branch
// stops before it builds.
func TestPublishWorkflows_PublishOnlyTheTagsVersion(t *testing.T) {
	publishing := 0
	for _, wf := range readWorkflows(t) {
		for _, job := range wf.Jobs {
			if uploadsPackage(job) {
				publishing++
			}
		}
		for _, v := range tagViolations(wf) {
			t.Errorf("%s: %s", wf.path, v)
		}
	}
	if publishing < 10 {
		t.Fatalf("found only %d uploading jobs: the check no longer reads the workflows", publishing)
	}
}

func TestTagViolations_CatchesEachShape(t *testing.T) {
	const (
		tagPush    = "on: {push: {tags: ['v*']}}\n"
		manual     = "on: {push: {tags: ['v*']}, workflow_dispatch: {}}\n"
		refuse     = "{env: {REF_TYPE: '${{ github.ref_type }}'}, run: 'if [ \"$REF_TYPE\" != \"tag\" ]; then exit 1; fi'}"
		refuseMute = "{env: {REF_TYPE: '${{ github.ref_type }}'}, run: 'true # \"$REF_TYPE\" != \"tag\"'}"
		install    = "{run: npm ci}"
		upload     = "{env: {TAG_REF: '${{ github.ref_name }}'}, run: npm publish}"
	)
	jobs := func(build, publish string) string {
		return "jobs: {build: {steps: [" + build + "]}, publish: {steps: [" + publish + "]}}\n"
	}
	for _, tc := range []struct {
		name string
		yaml string
		want int
	}{
		{"a tag push", tagPush + jobs(install, upload), 0},
		{"a manual run that refuses branches", manual + jobs(refuse+","+install, refuse+","+upload), 0},
		{"a manual run that does not", manual + jobs(install, upload), 2},
		{"refused only after the install", manual + jobs(install+","+refuse, refuse+","+upload), 1},
		{"refused only in the build job", manual + jobs(refuse+","+install, upload), 1},
		{"refused only in a comment", manual + jobs(refuseMute+","+install, refuse+","+upload), 1},
		{"a branch push", "on: {push: {tags: ['v*'], branches: [main]}}\n" + jobs(install, upload), 2},
		{"events as a list", "on: [push]\n" + jobs(install, upload), 2},
		{"the build job's version, as publish-ts-adapter.yml had it", tagPush + jobs(install,
			"{env: {VERSION: \"${{ github.event_name == 'push' && github.ref_name || needs.build.outputs.version }}\"}, run: npm publish}"), 2},
		{"a manual run's input", tagPush + jobs(install, upload+", {run: 'echo ${{ inputs.version }}'}"), 1},
		{"a check skipped on a manual run", tagPush + jobs(install, "{if: github.event_name == 'push', run: check}, "+upload), 1},
		{"a workflow that uploads nothing", manual + jobs(install, install), 0},
	} {
		var wf workflowFile
		if err := yaml.Unmarshal([]byte(tc.yaml), &wf); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := tagViolations(wf); len(got) != tc.want {
			t.Errorf("%s: %v, want %d", tc.name, got, tc.want)
		}
	}
}
