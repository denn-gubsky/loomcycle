package snapshot

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HW §3.7: a key's previous value travels with the memory section, so a
// restore can still undo an overwrite or a delete, and its times come back as
// they were (the sweep on the target then removes what ran out).
func TestRoundTrip_MemoryPreviousValueKeepsItsTimes(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()
	keep := store.WithKeepPrevious(ctx)

	if err := src.MemorySet(ctx, "t1", store.MemoryScopeUser, "alice", "note", json.RawMessage(`"first"`), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := src.MemoryDelete(keep, "t1", store.MemoryScopeUser, "alice", "note"); err != nil {
		t.Fatal(err)
	}
	want, err := src.MemoryPreviousGet(ctx, "t1", store.MemoryScopeUser, "alice", "note")
	if err != nil {
		t.Fatal(err)
	}

	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, dst, raw, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	got, err := dst.MemoryPreviousGet(ctx, "t1", store.MemoryScopeUser, "alice", "note")
	if err != nil {
		t.Fatalf("the restored store has no previous value: %v", err)
	}
	if string(got.Value) != `"first"` || !got.Deleted ||
		!got.ReplacedAt.Equal(want.ReplacedAt) || !got.UpdatedAt.Equal(want.UpdatedAt) || !got.CreatedAt.Equal(want.CreatedAt) {
		t.Fatalf("restored previous = %s deleted=%v replaced=%v set=%v created=%v; want %s deleted=true replaced=%v set=%v created=%v",
			got.Value, got.Deleted, got.ReplacedAt, got.UpdatedAt, got.CreatedAt,
			want.Value, want.ReplacedAt, want.UpdatedAt, want.CreatedAt)
	}
	// And the delete can be undone on the target.
	if _, err := dst.MemoryRestorePrevious(ctx, "t1", store.MemoryScopeUser, "alice", "note"); err != nil {
		t.Fatal(err)
	}
	if e, err := dst.MemoryGet(ctx, "t1", store.MemoryScopeUser, "alice", "note"); err != nil || string(e.Value) != `"first"` {
		t.Fatalf("after restore on the target the key reads %s, %v", e.Value, err)
	}
}
