package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"
)

// An erased user is gone as a deleted one is: the erasure's tombstone
// leaves a deletion mark too, so the gate refuses a run of theirs.
func TestOwnerAlive_AnErasedUsersRunIsRefused(t *testing.T) {
	p := newPersistFixtureWith(t, true, false)
	if _, err := p.st.UserErase(context.Background(), "acme", "alice", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.m.Expose(context.Background(), p.o, "board", 8001, "More", "", 0); !errors.Is(err, ErrOwnerGone) {
		t.Fatalf("expose by an erased user's run = %v; want ErrOwnerGone", err)
	}
	if err := p.m.ownerAlive(context.Background(), p.o); !errors.Is(err, ErrOwnerGone) {
		t.Fatalf("an erased user's run = %v; want ErrOwnerGone", err)
	}
}
