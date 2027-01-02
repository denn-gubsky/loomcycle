package workflowcheck

import (
	"strings"
	"testing"
)

// TestCIGoCache_OnlyGoDepsSavesIt: `go test` keeps its results in the Go build
// cache, so a job that ran tests and then saved that cache would let a later
// run, the nightly one included, report those tests without running them.
func TestCIGoCache_OnlyGoDepsSavesIt(t *testing.T) {
	setups, saves := 0, 0
	for _, wf := range readWorkflows(t) {
		if !strings.HasSuffix(wf.path, "ci.yml") {
			continue
		}
		for id, job := range wf.Jobs {
			for _, s := range job.Steps {
				action, _, _ := strings.Cut(s.Uses, "@")
				switch action {
				case "actions/setup-go": // saves the cache unless told not to
					setups++
					if s.With["cache"] != false {
						t.Errorf("job %q: setup-go's cache is %v; want false", id, s.With["cache"])
					}
				case "actions/cache", "actions/cache/save":
					saves++
					if id != "go-deps" {
						t.Errorf("job %q saves a cache with %s; only go-deps may", id, action)
					}
				}
			}
			if id == "go-deps" {
				for _, s := range job.Steps {
					if strings.Contains(s.Run, "go test") {
						t.Errorf("go-deps runs tests: %s", s.Run)
					}
				}
			}
		}
	}
	if setups < 10 || saves != 1 {
		t.Errorf("saw %d setup-go steps and %d cache saves; want 10 or more, and 1", setups, saves)
	}
}
