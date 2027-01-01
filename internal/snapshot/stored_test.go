package snapshot

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TestStored_ASnapshotReadBackFromTheStoreRestores: Postgres keeps the envelope
// as JSONB and hands it back with other spacing and key order, and the checksum
// stamped over the original bytes refused every restore of it.
func TestStored_ASnapshotReadBackFromTheStoreRestores(t *testing.T) {
	for _, be := range coverageBackends() {
		t.Run(be.name, func(t *testing.T) {
			ctx := context.Background()
			src := be.open(t)
			if err := src.MemorySet(ctx, "", store.MemoryScopeAgent, "a", "k", []byte(`{"b":"<1>","a":2}`), 0); err != nil {
				t.Fatal(err)
			}
			row, _, err := Capture(ctx, src, CaptureOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if err := src.SnapshotCreate(ctx, *row); err != nil {
				t.Fatal(err)
			}
			got, err := src.SnapshotGet(ctx, row.ID)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := Stored(got.JSONContent)
			if err != nil {
				t.Fatal(err)
			}
			dst := be.open(t)
			res, err := Restore(ctx, dst, raw, RestoreOptions{})
			if err != nil {
				t.Fatalf("restore of a stored snapshot: %v", err)
			}
			if res.MemoryRestored != 1 {
				t.Errorf("restored %d memory rows, want 1", res.MemoryRestored)
			}
			// The new checksum still guards the envelope once it is handed out.
			if _, err := Restore(ctx, dst, []byte(strings.Replace(string(raw), `\u003c1\u003e`, `\u003c2\u003e`, 1)), RestoreOptions{}); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
				t.Errorf("restore of an altered export: err = %v, want a checksum mismatch", err)
			}
		})
	}
}
