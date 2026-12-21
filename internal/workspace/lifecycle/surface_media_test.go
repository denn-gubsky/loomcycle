package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
)

// RFC IR §4.2: the idle sweep removes the surface media no surface has
// referred to for the grace, and keeps a younger one.
func TestSweepExposures_CollectsSurfaceMediaPastTheGrace(t *testing.T) {
	f := newFixture(t, Limits{}, worker.Options{Capacity: 2})
	ctx := context.Background()
	put := func(fill string) string {
		b := []byte(fill)
		sum := sha256.Sum256(b)
		m := store.SurfaceMedia{TenantID: "acme", SHA256: hex.EncodeToString(sum[:]), MediaType: "image/png", Size: int64(len(b)), Data: b}
		if _, err := f.st.SurfaceMediaPut(ctx, m, 1<<20); err != nil {
			t.Fatal(err)
		}
		return m.SHA256
	}
	old := put("an old picture")
	f.m.now = func() time.Time { return time.Now().Add(SurfaceMediaGrace / 2) }
	if _, err := f.m.SweepExposures(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.SurfaceMediaGet(ctx, "acme", old); err != nil {
		t.Fatalf("a medium within its grace was collected: %v", err)
	}
	f.m.now = func() time.Time { return time.Now().Add(SurfaceMediaGrace + time.Minute) }
	if _, err := f.m.SweepExposures(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.SurfaceMediaGet(ctx, "acme", old); err == nil {
		t.Fatal("a medium past its grace that no surface refers to was kept")
	}
}
