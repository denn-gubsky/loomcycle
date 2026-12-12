package erasure_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HW §3.6: an erasure keeps no restorable copy. A subject's previous
// Memory values are held data — the dry run counts them — and the erasure
// removes them, so get previous answers nothing afterwards.
func TestService_ErasureRemovesPreviousMemoryValues(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	keep := store.WithKeepPrevious(ctx)
	st := s.Store
	if err := st.MemorySet(ctx, "acme", store.MemoryScopeUser, "alice", "note", json.RawMessage(`"secret v1"`), 0); err != nil {
		t.Fatal(err)
	}
	if err := st.MemorySet(keep, "acme", store.MemoryScopeUser, "alice", "note", json.RawMessage(`"secret v2"`), 0); err != nil {
		t.Fatal(err)
	}
	if err := st.MemorySet(ctx, "acme", store.MemoryScopeUser, "alice", "gone", json.RawMessage(`"deleted"`), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MemoryDelete(keep, "acme", store.MemoryScopeUser, "alice", "gone"); err != nil {
		t.Fatal(err)
	}
	// One live row and two previous values.
	const want = 3
	dry, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := dry.Deleted["memory_rows"]; got != want {
		t.Fatalf("dry run memory_rows = %d, want %d (previous values are held data)", got, want)
	}
	real, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: false, Confirm: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if got := real.Deleted["memory_rows"]; got != want {
		t.Errorf("the erasure removed %d rows, want %d", got, want)
	}
	var nf *store.ErrNotFound
	for _, k := range []string{"note", "gone"} {
		if p, err := st.MemoryPreviousGet(ctx, "acme", store.MemoryScopeUser, "alice", k); !errors.As(err, &nf) {
			t.Errorf("after the erasure, get previous %s = %s, %v; want nothing", k, p.Value, err)
		}
	}
}
