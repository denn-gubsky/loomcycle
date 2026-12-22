package storetest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IR P2 — surface media held in parts, written through a stage.

func surfaceMediaPartsCases() map[string]func(*testing.T, store.Store) {
	return map[string]func(*testing.T, store.Store){
		"StageCommitsUnderItsHash":          testSurfaceStageCommit,
		"StageReservesAndGivesBack":         testSurfaceStageQuota,
		"StageOfHeldBytesIsDropped":         testSurfaceStageDedup,
		"StageRefusesAWrongLength":          testSurfaceStageLength,
		"SealedStageTakesNoPart":            testSurfaceStageSealed,
		"StageIsItsTenants":                 testSurfaceStageTenant,
		"StageCollectTakesOnlyTheAbandoned": testSurfaceStageCollect,
		"PartsGoWithTheirMedia":             testSurfacePartsDeleted,
		"InlineMediaReadsInParts":           testSurfaceInlineParts,
	}
}

// partsData is size bytes with no two parts alike, so a part read in
// another's place shows.
func partsData(size int) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(i>>20) ^ byte(i*7)
	}
	return b
}

func shaOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func stageOf(t *testing.T, s store.Store, tenant string, data []byte, bound int64) *store.SurfaceMediaStage {
	t.Helper()
	st, err := store.NewSurfaceMediaStage(context.Background(), s, tenant, int64(len(data)), bound)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Fill(bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	return st
}

func wantSurfaceUsage(t *testing.T, s store.Store, tenant string, want int64) {
	t.Helper()
	if n, err := s.SurfaceMediaUsage(context.Background(), tenant); err != nil || n != want {
		t.Errorf("%s's usage %d %v, want %d", tenant, n, err, want)
	}
}

const mib = store.SurfaceMediaPartSize

func testSurfaceStageCommit(t *testing.T, s store.Store) {
	ctx := context.Background()
	data := partsData(2*mib + 123)
	st := stageOf(t, s, "t1", data, 10*mib)
	// Changed in place across a part's edge, as a check that blanks a tag does.
	patch := []byte("0123456789")
	if n, err := st.WriteAt(patch, mib-4); err != nil || n != len(patch) {
		t.Fatalf("write across parts: %d %v", n, err)
	}
	copy(data[mib-4:], patch)
	back := make([]byte, 20)
	if _, err := st.ReadAt(back, mib-10); err != nil || !bytes.Equal(back, data[mib-10:mib+10]) {
		t.Fatalf("the stage reads back %q %v", back, err)
	}
	if n, err := st.ReadAt(back, int64(len(data))-5); n != 5 || !errors.Is(err, io.EOF) {
		t.Errorf("a read past the end: %d %v, want 5 and EOF", n, err)
	}
	if _, err := st.WriteAt(patch, int64(len(data))-3); err == nil {
		t.Error("a write past the end was taken")
	}
	m, err := st.Commit(store.SurfaceMedia{MediaType: "video/mp4", Width: 640, Height: 360, DurationMS: 5250})
	if err != nil {
		t.Fatal(err)
	}
	if m.SHA256 != shaOf(data) || m.Size != int64(len(data)) || m.TenantID != "t1" || m.MediaType != "video/mp4" || m.Width != 640 || m.DurationMS != 5250 {
		t.Fatalf("committed %+v", m)
	}
	wantSurfaceUsage(t, s, "t1", int64(len(data)))
	got, err := s.SurfaceMediaStat(ctx, "t1", m.SHA256)
	if err != nil || got.DurationMS != 5250 || got.Size != m.Size || got.Data != nil {
		t.Fatalf("stat %+v %v", got, err)
	}
	r := store.OpenSurfaceMedia(ctx, s, got)
	if all, err := io.ReadAll(r); err != nil || !bytes.Equal(all, data) {
		t.Fatalf("read back %d bytes %v", len(all), err)
	}
	if _, err := r.Seek(2*mib-7, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(r, back); err != nil || !bytes.Equal(back, data[2*mib-7:2*mib+13]) {
		t.Errorf("a range across parts differs: %v", err)
	}
	// Reading it whole is refused, never answered empty.
	if _, err := s.SurfaceMediaGet(ctx, "t1", m.SHA256); err == nil {
		t.Error("media held in parts was read whole")
	}
	if _, err := s.SurfaceMediaPart(ctx, "t1", m.SHA256, 3); err == nil {
		t.Error("a part past the end was answered")
	}
	// The stage is over: dropping it now takes nothing from the media.
	if err := st.Drop(); err != nil {
		t.Fatal(err)
	}
	wantSurfaceUsage(t, s, "t1", int64(len(data)))
	if p, err := s.SurfaceMediaPart(ctx, "t1", m.SHA256, 2); err != nil || len(p) != 123 {
		t.Errorf("last part after the drop: %d bytes %v", len(p), err)
	}
}

func testSurfaceStageQuota(t *testing.T, s store.Store) {
	ctx := context.Background()
	st, err := store.NewSurfaceMediaStage(ctx, s, "t1", 700, 1000)
	if err != nil {
		t.Fatal(err)
	}
	// Reserved before a byte is written: neither a stage nor a picture may
	// pass the bound beside it.
	wantSurfaceUsage(t, s, "t1", 700)
	var q *store.ErrSurfaceMediaQuota
	if _, err := store.NewSurfaceMediaStage(ctx, s, "t1", 301, 1000); !errors.As(err, &q) || q.Used != 700 || q.Adding != 301 {
		t.Errorf("a second stage over the bound: %v", err)
	}
	if _, err := s.SurfaceMediaPut(ctx, mkSurfaceMedia("t1", 'a', 301), 1000); !errors.As(err, &q) {
		t.Errorf("a picture over the bound beside a stage: %v", err)
	}
	if err := st.Drop(); err != nil {
		t.Fatal(err)
	}
	if err := st.Drop(); err != nil {
		t.Errorf("a second drop: %v", err)
	}
	wantSurfaceUsage(t, s, "t1", 0)
	if _, err := s.SurfaceMediaStageOpen(ctx, "t1", 0, 1000); err == nil {
		t.Error("an empty stage was opened")
	}
}

func testSurfaceStageDedup(t *testing.T, s store.Store) {
	data := partsData(mib + 5)
	first, err := stageOf(t, s, "t1", data, 10*mib).Commit(store.SurfaceMedia{MediaType: "video/mp4"})
	if err != nil {
		t.Fatal(err)
	}
	again := stageOf(t, s, "t1", data, 10*mib)
	wantSurfaceUsage(t, s, "t1", 2*int64(len(data)))
	second, err := again.Commit(store.SurfaceMedia{MediaType: "video/mp4"})
	if err != nil || second.SHA256 != first.SHA256 {
		t.Fatalf("second commit %+v %v", second, err)
	}
	wantSurfaceUsage(t, s, "t1", int64(len(data)))
	if all, err := io.ReadAll(store.OpenSurfaceMedia(context.Background(), s, first)); err != nil || !bytes.Equal(all, data) {
		t.Errorf("the held copy after the second: %d bytes %v", len(all), err)
	}
}

func testSurfaceStageLength(t *testing.T, s store.Store) {
	ctx := context.Background()
	for name, given := range map[string]int{"short": 99, "long": 101} {
		st, err := store.NewSurfaceMediaStage(ctx, s, "t1", 100, 1000)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Fill(strings.NewReader(strings.Repeat("x", given))); err == nil {
			t.Errorf("a %s source was taken", name)
		}
		if err := st.Drop(); err != nil {
			t.Fatal(err)
		}
	}
	id, err := s.SurfaceMediaStageOpen(ctx, "t1", mib+10, 10*mib)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ idx, n int }{{0, 10}, {1, 11}, {2, 1}, {-1, 1}} {
		if err := s.SurfaceMediaStagePut(ctx, "t1", id, c.idx, make([]byte, c.n)); err == nil {
			t.Errorf("part %d of %d bytes was taken", c.idx, c.n)
		}
	}
	// A stage with a part missing commits nothing.
	if err := s.SurfaceMediaStagePut(ctx, "t1", id, 0, make([]byte, mib)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SurfaceMediaStageCommit(ctx, id, store.SurfaceMedia{TenantID: "t1", MediaType: "video/mp4"}); err == nil {
		t.Error("a stage with a part missing was committed")
	}
	if err := s.SurfaceMediaStageDrop(ctx, "t1", id); err != nil {
		t.Fatal(err)
	}
	wantSurfaceUsage(t, s, "t1", 0)
}

// Once a commit has begun the parts it hashes cannot change under it: a
// commit that failed leaves the stage sealed.
func testSurfaceStageSealed(t *testing.T, s store.Store) {
	ctx := context.Background()
	id, err := s.SurfaceMediaStageOpen(ctx, "t1", mib+1, 10*mib)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SurfaceMediaStageCommit(ctx, id, store.SurfaceMedia{TenantID: "t1", MediaType: "video/mp4"}); err == nil {
		t.Fatal("an empty stage was committed")
	}
	var nf *store.ErrNotFound
	if err := s.SurfaceMediaStagePut(ctx, "t1", id, 1, []byte{1}); !errors.As(err, &nf) {
		t.Errorf("a sealed stage took a part: %v", err)
	}
}

func testSurfaceStageTenant(t *testing.T, s store.Store) {
	ctx := context.Background()
	id, err := s.SurfaceMediaStageOpen(ctx, "t1", 3, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SurfaceMediaStagePut(ctx, "t1", id, 0, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	var nf *store.ErrNotFound
	if err := s.SurfaceMediaStagePut(ctx, "t2", id, 0, []byte("xyz")); !errors.As(err, &nf) {
		t.Errorf("t2 wrote t1's stage: %v", err)
	}
	if _, err := s.SurfaceMediaStagePart(ctx, "t2", id, 0); !errors.As(err, &nf) {
		t.Errorf("t2 read t1's stage: %v", err)
	}
	if _, err := s.SurfaceMediaStageCommit(ctx, id, store.SurfaceMedia{TenantID: "t2", MediaType: "video/mp4"}); !errors.As(err, &nf) {
		t.Errorf("t2 committed t1's stage: %v", err)
	}
	if err := s.SurfaceMediaStageDrop(ctx, "t2", id); err != nil {
		t.Fatal(err)
	}
	m, err := s.SurfaceMediaStageCommit(ctx, id, store.SurfaceMedia{TenantID: "t1", MediaType: "video/mp4"})
	if err != nil {
		t.Fatalf("t1's own stage after t2's tries: %v", err)
	}
	if _, err := s.SurfaceMediaStat(ctx, "t2", m.SHA256); !errors.As(err, &nf) {
		t.Errorf("t2 sees t1's media: %v", err)
	}
	if _, err := s.SurfaceMediaPart(ctx, "t2", m.SHA256, 0); !errors.As(err, &nf) {
		t.Errorf("t2 read t1's part: %v", err)
	}
}

func testSurfaceStageCollect(t *testing.T, s store.Store) {
	ctx := context.Background()
	kept, err := stageOf(t, s, "t1", partsData(50), 1000).Commit(store.SurfaceMedia{MediaType: "video/mp4"})
	if err != nil {
		t.Fatal(err)
	}
	stageOf(t, s, "t1", partsData(100), 1000)
	stageOf(t, s, "t2", partsData(200), 1000)
	if n, _, err := s.SurfaceMediaStageCollect(ctx, time.Now().Add(-time.Hour), 100); err != nil || n != 0 {
		t.Fatalf("collected %d stages still being written %v", n, err)
	}
	if n, _, err := s.SurfaceMediaStageCollect(ctx, time.Now().Add(time.Hour), 1); err != nil || n != 1 {
		t.Fatalf("with limit 1: %d %v", n, err)
	}
	if n, _, err := s.SurfaceMediaStageCollect(ctx, time.Now().Add(time.Hour), 100); err != nil || n != 1 {
		t.Fatalf("the rest: %d %v", n, err)
	}
	wantSurfaceUsage(t, s, "t1", 50)
	wantSurfaceUsage(t, s, "t2", 0)
	if _, err := s.SurfaceMediaPart(ctx, "t1", kept.SHA256, 0); err != nil {
		t.Errorf("committed media went with the abandoned stages: %v", err)
	}
}

func testSurfacePartsDeleted(t *testing.T, s store.Store) {
	ctx := context.Background()
	a, err := stageOf(t, s, "t1", partsData(mib+1), 10*mib).Commit(store.SurfaceMedia{MediaType: "video/mp4"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := stageOf(t, s, "t1", partsData(77), 10*mib).Commit(store.SurfaceMedia{MediaType: "audio/mpeg"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SurfaceMediaSetRefs(ctx, "t1", "exp_1", []string{b.SHA256}); err != nil {
		t.Fatal(err)
	}
	if n, freed, err := s.SurfaceMediaCollect(ctx, time.Now().Add(time.Hour), 100); err != nil || n != 1 || freed != mib+1 {
		t.Fatalf("collect: %d rows %d bytes %v, want a alone", n, freed, err)
	}
	var nf *store.ErrNotFound
	if _, err := s.SurfaceMediaPart(ctx, "t1", a.SHA256, 0); !errors.As(err, &nf) {
		t.Errorf("a's part after its collection: %v", err)
	}
	if p, err := s.SurfaceMediaPart(ctx, "t1", b.SHA256, 0); err != nil || len(p) != 77 {
		t.Errorf("the referenced media's part: %d bytes %v", len(p), err)
	}
	wantSurfaceUsage(t, s, "t1", 77)
}

func testSurfaceInlineParts(t *testing.T, s store.Store) {
	ctx := context.Background()
	data := partsData(mib + 300)
	m := store.SurfaceMedia{TenantID: "t1", SHA256: shaOf(data), MediaType: "image/png", Size: int64(len(data)), Data: data}
	if _, err := s.SurfaceMediaPut(ctx, m, 10*mib); err != nil {
		t.Fatal(err)
	}
	row, err := s.SurfaceMediaStat(ctx, "t1", m.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if all, err := io.ReadAll(store.OpenSurfaceMedia(ctx, s, row)); err != nil || !bytes.Equal(all, data) {
		t.Errorf("read in parts: %d bytes %v", len(all), err)
	}
}
