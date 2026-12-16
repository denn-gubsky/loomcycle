package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A user erased before deletion marks existed has a tombstone row and no
// mark: the tombstone alone refuses a run of theirs (defence in depth
// beside the migration's backfill).
func TestOwnerAlive_ATombstoneWithNoMarkIsGone(t *testing.T) {
	p := newPersistFixtureWith(t, false, false)
	if err := p.st.UserCreate(context.Background(), store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant",
		Status: "active", CreatedAt: time.Now(), ErasedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, marked, _ := p.st.UserLastDeletedAt(context.Background(), "acme", "alice"); marked {
		t.Fatal("the fixture's tombstone has a mark; it must have none")
	}
	if err := p.m.ownerAlive(context.Background(), p.o); !errors.Is(err, ErrOwnerGone) {
		t.Fatalf("a run of a user erased with no mark = %v; want ErrOwnerGone", err)
	}
}
