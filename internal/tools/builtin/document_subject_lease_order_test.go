package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// whileUpdateLeaseHeld runs hook once, at the first read of chunkID's body made
// while update_chunk's lease on it is held: inside an update, after it took the
// chunk's lease and before its body write (which takes the subject's lease).
type whileUpdateLeaseHeld struct {
	store.Store
	d       *Document
	key     sqlmem.ScopeKey
	chunkID string
	fired   atomic.Bool
	hook    func()
}

func (w *whileUpdateLeaseHeld) MemoryGet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string) (store.MemoryEntry, error) {
	if key == chunkBodyKey(w.chunkID) && !w.fired.Load() && leaseRowExists(ctx, w.d, w.key, principalLeasePrefix+"chunk-update:"+w.chunkID) &&
		w.fired.CompareAndSwap(false, true) {
		w.hook()
	}
	return w.Store.MemoryGet(ctx, tenantID, scope, scopeID, key)
}

func leaseRowExists(ctx context.Context, d *Document, key sqlmem.ScopeKey, name string) bool {
	res, err := d.query(ctx, key, `SELECT 1 FROM document_leases WHERE name = ? AND owner <> ''`, name)
	return err == nil && len(res.Rows) > 0
}

// TestSubjectLeases_UpdateAndBindingQueueInsteadOfStalling: an update_chunk of a
// subject root has taken the chunk's update lease when an operator's binding write
// (setSubjectPrincipal) of the same root starts. Both take the subject lease and the
// chunk lease; taken in the same order, the second waits for the first and both
// succeed at once. In opposite orders each held what the other waited for, until
// the update gave up with "busy" after its wait (code review 2026-11-29 F-5
// follow-up).
func TestSubjectLeases_UpdateAndBindingQueueInsteadOfStalling(t *testing.T) {
	f := newMergeFixture(t)
	key := mustTenantKey(t, f.d, f.ctx)
	_, mscope, err := f.d.resolveScope(f.ctx, "tenant")
	if err != nil {
		t.Fatal(err)
	}
	got, r := docExec(t, f.d, f.ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"tenant","id":%q}`, f.dupRoot))
	if r.IsError {
		t.Fatalf("get_chunk: %s", r.Text)
	}
	bindDone := make(chan error, 1)
	inner := f.d.Store
	w := &whileUpdateLeaseHeld{Store: inner, d: f.d, key: key, chunkID: f.dupRoot}
	w.hook = func() {
		go func() { bindDone <- f.d.setSubjectPrincipal(f.ctx, key, mscope, f.dupRoot, "principal-under-test") }()
		// Let the binding write take whatever it takes first before the update goes on.
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) && !leaseRowExists(context.Background(), f.d, key, principalLeasePrefix+f.dupRoot) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	f.d.Store = w
	start := time.Now()
	_, r = docExec(t, f.d, f.ctx, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":%q,"revision":%d,"body":"Edited beside a binding."}`,
		f.dupRoot, int(got["revision"].(float64))))
	var bindErr error
	select {
	case bindErr = <-bindDone:
	case <-time.After(30 * time.Second):
		bindErr = fmt.Errorf("never finished")
	}
	took := time.Since(start)
	f.d.Store = inner
	if !w.fired.Load() {
		t.Fatal("the update never read the root under its lease; the test did not run the race")
	}
	if r.IsError {
		t.Errorf("update_chunk beside the binding write: %s", r.Text)
	}
	if bindErr != nil {
		t.Errorf("binding write beside the update: %v", bindErr)
	}
	if took >= 3*time.Second {
		t.Errorf("the two writes took %v; queued they finish in well under a second", took)
	}
	if _, fields := f.rootFields(t, f.dupRoot); fields[subjectPrincipalField] != "principal-under-test" {
		b, _ := json.Marshal(fields)
		t.Errorf("root fields = %s, want the binding written", b)
	}
}
