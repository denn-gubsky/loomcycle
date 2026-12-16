package snapshot

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A forged surface's times are held to the restore's now, and its data,
// design and feeds pass the checks a write of them passes: a parked_at far
// ahead must not hold off the idle close, and a resolved design is never
// written as the snapshot carries it.
func TestSnapshotSurface_ForgedTimesAndPayloadsAreHeldOnRestore(t *testing.T) {
	ctx := context.Background()
	dst, row := forgedTarget(t)
	sec := forgedEntry()
	ahead := time.Now().Add(100 * 24 * time.Hour).UTC()
	sec.ParkedAt, sec.CreatedAt = ahead, ahead
	rec, _ := json.Marshal(store.WorkspaceSurfacePersist{Agent: "planner", OnEvent: store.SurfaceOnEventStart, PersistedAt: ahead})
	sec.Persist = string(rec)
	data, feeds, design := `{"rev":1,"values":`, `{"feeds":[`, `{"rev":2,"system":"no-such-system","theme":"x","resolved":{"tokens":{"bg":"red}"}}}`
	sec.Data, sec.Feeds, sec.Design = &data, &feeds, &design
	var res RestoreResult
	before := time.Now()
	restoreParkedSurface(ctx, dst, row, sec, RestoreOptions{}, "ws", &res)
	e, err := dst.WorkspaceExposureGet(ctx, "acme", forgedID)
	if err != nil {
		t.Fatalf("the forged surface was not restored: %v (warnings %v)", err, res.Warnings)
	}
	limit := time.Now().Add(time.Second)
	if !e.Parked() || e.ParkedAt == nil || e.ParkedAt.After(limit) || e.LastUsedAt.After(limit) {
		t.Errorf("parked_at = %v, last_used_at = %v; want at most the restore's now (%v)", e.ParkedAt, e.LastUsedAt, before)
	}
	got, ok := store.ParsePersist(e.Persist)
	if !ok || got.PersistedAt.After(limit) || got.OnEvent != store.SurfaceOnEventQueue {
		t.Errorf("record = %+v; want persisted_at at most now and on_event queue", got)
	}
	if e.FluidData != nil || e.FluidFeeds != nil || e.FluidDesign != nil {
		t.Errorf("data %v, feeds %v, design %v restored; want each that fails its check dropped", e.FluidData, e.FluidFeeds, e.FluidDesign)
	}
	if len(res.Warnings) < 4 {
		t.Errorf("warnings = %v; want one per dropped or changed field", res.Warnings)
	}
}

// A design whose resolved tokens were edited in the file is written as its
// own selection resolves on the target, never with the edited tokens.
func TestSnapshotSurface_RestoredDesignIsResolvedAgain(t *testing.T) {
	ctx := context.Background()
	dst, row := forgedTarget(t)
	sec := forgedEntry()
	d, err := fluid.ResolveDesign(fluid.DesignSelection{System: fluid.BuiltinDesignNames()[0]})
	if err != nil {
		t.Fatal(err)
	}
	d.Rev, d.SetBy = 5, fluid.SetByPerson
	for k := range d.Resolved.Tokens {
		d.Resolved.Tokens[k] = "url(https://evil.example/x)"
	}
	b, _ := json.Marshal(d)
	forged := string(b)
	sec.Design = &forged
	var res RestoreResult
	restoreParkedSurface(ctx, dst, row, sec, RestoreOptions{}, "ws", &res)
	e, err := dst.WorkspaceExposureGet(ctx, "acme", forgedID)
	if err != nil || e.FluidDesign == nil {
		t.Fatalf("restored = %+v, %v (warnings %v); want the design kept", e, err, res.Warnings)
	}
	if strings.Contains(*e.FluidDesign, "evil.example") {
		t.Fatalf("the edited tokens were written: %s", *e.FluidDesign)
	}
	st, err := fluid.ParseDesignState([]byte(*e.FluidDesign))
	if err != nil || st.Rev != 5 || st.SetBy != fluid.SetByPerson {
		t.Fatalf("restored design = %+v, %v; want its revision and setter kept", st, err)
	}
}

// Whom a member's event starts runs as, a start in flight and the hour's
// starts are never taken from a file (RFC IH P4b): a forged unconfined
// identity would start the owner's runs unconfined on the target.
func TestSnapshotSurface_RestoreDropsStarterAndStarts(t *testing.T) {
	ctx := context.Background()
	dst, row := forgedTarget(t)
	sec := forgedEntry()
	now := time.Now().UTC()
	rec, _ := json.Marshal(store.WorkspaceSurfacePersist{Agent: "planner", OnEvent: store.SurfaceOnEventQueue, PersistedAt: now,
		Starter:  &store.WorkspaceSurfaceStarter{ACLTenantID: "acme", ACLSubject: "root", ACLClass: "admin"},
		Starting: &store.WorkspaceSurfaceStarting{At: now, By: "bob", RunID: "run_x"},
		Starts:   []time.Time{now, now}})
	sec.Persist = string(rec)
	var res RestoreResult
	restoreParkedSurface(ctx, dst, row, sec, RestoreOptions{}, "ws", &res)
	e, err := dst.WorkspaceExposureGet(ctx, "acme", forgedID)
	if err != nil {
		t.Fatalf("the surface was not restored: %v (warnings %v)", err, res.Warnings)
	}
	got, ok := store.ParsePersist(e.Persist)
	if !ok || got.Starter != nil || got.Starting != nil || len(got.Starts) != 0 {
		t.Fatalf("restored record = %+v; want no starter, no start in flight, no starts", got)
	}
}
