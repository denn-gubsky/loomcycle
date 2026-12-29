package snapshot

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IF Q3b: a capture carries the stored deployment id and a restore
// adopts it, replacing the target's, so a moved deployment keeps its commit
// addresses; the adopted id goes into the refresh, and a re-restore of the
// same id changes nothing.
func TestSnapshotDeployment_RestoreAdoptsTheSourceID(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()

	if raw := mustCapture(t, src); strings.Contains(string(raw), `"deployment"`) {
		t.Fatal("a capture of a store with no deployment id carries the section")
	}
	srcID, err := src.DeploymentIDGetOrCreate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dstID, err := dst.DeploymentIDGetOrCreate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if srcID == dstID {
		t.Fatalf("two stores generated the same deployment id %q", srcID)
	}

	raw := mustCapture(t, src)
	var e Envelope
	if err := json.Unmarshal(raw, &e); err != nil {
		t.Fatal(err)
	}
	if e.Sections.Deployment == nil || e.Sections.Deployment.ID != srcID {
		t.Fatalf("section = %+v, want id %q", e.Sections.Deployment, srcID)
	}

	res := mustRestore(t, dst, raw, RestoreOptions{Validators: passValidators()})
	if !res.DeploymentIDAdopted || res.Refresh.DeploymentID != srcID {
		t.Errorf("adopted %v, refresh %q; want the source id %q", res.DeploymentIDAdopted, res.Refresh.DeploymentID, srcID)
	}
	if got, err := dst.DeploymentIDGet(ctx); err != nil || got != srcID {
		t.Fatalf("target id after restore = %q err=%v, want the source's %q", got, err, srcID)
	}

	again := mustRestore(t, dst, raw, RestoreOptions{Validators: passValidators()})
	if again.DeploymentIDAdopted || again.Refresh.DeploymentID != "" {
		t.Errorf("re-restoring the same id: adopted %v, refresh %q; want nothing", again.DeploymentIDAdopted, again.Refresh.DeploymentID)
	}
}

// An id of the wrong shape is a warning; the target keeps its own.
func TestSnapshotDeployment_MalformedIDLeavesTheTargetsOwn(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()
	if _, err := src.DeploymentIDGetOrCreate(ctx); err != nil {
		t.Fatal(err)
	}
	dstID, err := dst.DeploymentIDGetOrCreate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var e Envelope
	if err := json.Unmarshal(mustCapture(t, src), &e); err != nil {
		t.Fatal(err)
	}
	e.Sections.Deployment.ID = "NOT-AN-ID"
	e.Checksum = ""
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	res := mustRestore(t, dst, raw, RestoreOptions{Validators: passValidators()})
	if res.DeploymentIDAdopted || !hasWarning(res, "deployment", "skipped") {
		t.Errorf("adopted %v, warnings %v", res.DeploymentIDAdopted, res.Warnings)
	}
	if got, _ := dst.DeploymentIDGet(ctx); got != dstID {
		t.Errorf("target id = %q, want its own %q", got, dstID)
	}
}

// RFC JF: a restore closes who may author code by default when the source had
// closed it, with or without a deployment id, and never opens it on a target
// that closed it itself.
func TestSnapshotDeployment_TheClosedMarkIsSetAndNeverCleared(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct{ withID, source, target, want bool }{
		"the source closed it":                {true, true, false, true},
		"the source closed it, and has no id": {false, true, false, true},
		"only the target closed it":           {true, false, true, true},
		"neither":                             {true, false, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			src, srcClose := newTestStore(t)
			defer srcClose()
			dst, dstClose := newTestStore(t)
			defer dstClose()
			if tc.withID {
				if _, err := src.DeploymentIDGetOrCreate(ctx); err != nil {
					t.Fatal(err)
				}
			}
			for _, side := range []struct {
				s      store.Store
				closed bool
			}{{src, tc.source}, {dst, tc.target}} {
				if side.closed {
					if err := side.s.CodeAuthoringClose(ctx); err != nil {
						t.Fatal(err)
					}
				}
			}
			res := mustRestore(t, dst, mustCapture(t, src), RestoreOptions{Validators: passValidators()})
			if got, err := dst.CodeAuthoringClosed(ctx); err != nil || got != tc.want {
				t.Errorf("closed after the restore = %v (%v), want %v", got, err, tc.want)
			}
			if res.Refresh.CodeAuthoringClosed != tc.source || hasWarning(res, "deployment", "skipped") {
				t.Errorf("refresh = %v, warnings = %v", res.Refresh.CodeAuthoringClosed, res.Warnings)
			}
		})
	}
}
