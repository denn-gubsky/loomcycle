package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IH P4a: a user erased before deletion marks existed (a tombstone
// with no mark) gets one when the store is opened again, at its erasure's
// time. Mirrors postgres 0173's backfill.
func TestUserDeletions_BackfilledFromTombstonesAtOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	ctx := context.Background()
	erased := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant", Status: "active",
		CreatedAt: erased.Add(-time.Hour), ErasedAt: erased}); err != nil {
		t.Fatal(err)
	}
	if _, marked, _ := st.UserLastDeletedAt(ctx, "acme", "alice"); marked {
		t.Fatal("a tombstone written directly already has a mark; the backfill is untested")
	}
	_ = st.Close()
	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	at, marked, err := st.UserLastDeletedAt(ctx, "acme", "alice")
	if err != nil || !marked || !at.Equal(erased) {
		t.Fatalf("after a reopen = %v, %v, %v; want marked at the erasure %v", at, marked, err, erased)
	}
}
