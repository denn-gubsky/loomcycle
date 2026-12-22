package snapshot

import (
	"bytes"
	"context"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IR §4.11: a parked surface's pinned pictures travel with it and are
// kept on the target, referenced by the restored surface; one the source no
// longer held draws missing and is no ref; with media off on the target none
// is put.

// pinnedPicture is a picture as a pin keeps it: checked and stripped.
func pinnedPicture(t *testing.T, w int) store.SurfaceMedia {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, 1))
	img.Set(0, 0, color.RGBA{B: 200, A: 255})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return pinnedBytes(t, b.Bytes())
}

func pinnedBytes(t *testing.T, b []byte) store.SurfaceMedia {
	t.Helper()
	info, clean, err := media.CheckPicture(b, media.PictureLimits(1<<20))
	if err != nil {
		t.Fatal(err)
	}
	return store.SurfaceMedia{TenantID: "acme", SHA256: sum(clean), MediaType: info.MediaType, Size: int64(len(clean)),
		Width: info.Width, Height: info.Height, Frames: 1, Data: clean}
}

// parkedWithMedia parks alice's surface on durable workspace board with a
// tree showing a and, in a prepared reaction, b, and a third hash nobody
// holds.
func parkedWithMedia(t *testing.T) (*wsSource, string, store.SurfaceMedia, store.SurfaceMedia, string) {
	t.Helper()
	w, closeSrc := newWSSource(t)
	t.Cleanup(closeSrc)
	ctx := context.Background()
	w.add(t, store.WorkspaceRow{ID: "ws_board", Name: "board", Lifetime: store.WorkspaceLifetimeDurable, OwnerRunID: w.ended}, store.WorkspaceReady)
	const id = "0123456789abcdef01234567"
	held := store.WorkspaceExposure{ID: id, TenantID: "acme", UserID: "alice", WorkspaceID: "ws_board", Port: 8790,
		Kind: store.WorkspaceExposurePage, Title: "Board", RunID: w.ended, WorkspaceName: "board"}
	if _, err := w.st.WorkspaceExposureCreate(ctx, held, 2); err != nil {
		t.Fatal(err)
	}
	a, b := pinnedPicture(t, 2), pinnedBytes(t, []byte(`<svg viewBox="0 0 3 1"><path d="M0 0h3"/></svg>`))
	for _, m := range []store.SurfaceMedia{a, b} {
		if _, err := w.st.SurfaceMediaPut(ctx, m, 1<<30); err != nil {
			t.Fatal(err)
		}
	}
	lost := strings.Repeat("c", 64)
	tree := fmt.Sprintf(`{"rev":2,"root":{"id":"s","type":"stack","children":[
		{"id":"pic","type":"image","alt":"a","src":{"media":%q}},
		{"id":"gone","type":"image","alt":"c","src":{"media":%q}},
		{"id":"go","type":"button","label":"Go","on":{"press":{"event":"go","then":[{"op":"update","id":"pic","props":{"src":{"media":%q}}}]}}}]}}`,
		a.SHA256, lost, b.SHA256)
	rec := `{"agent":"planner","on_event":"queue","persisted_at":"2026-12-16T10:00:00Z","persisted_by":"run x"}`
	for _, step := range []func() (bool, error){
		func() (bool, error) { return w.st.WorkspaceExposureSetTree(ctx, "acme", id, nil, &tree) },
		func() (bool, error) { return w.st.WorkspaceExposureSetPersist(ctx, "acme", id, nil, &rec, 0) },
		func() (bool, error) { return w.st.WorkspaceExposurePark(ctx, "acme", id, w.ended, rec, time.Now()) },
	} {
		if ok, err := step(); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	return w, id, a, b, lost
}

func TestSnapshotSurface_PinnedPicturesTravelAndAreReferenced(t *testing.T) {
	w, id, a, b, lost := parkedWithMedia(t)
	ctx := context.Background()
	dst, closeDst := newTestStore(t)
	defer closeDst()
	opts := workspaceRestoreOptions()
	opts.SurfaceMedia = &SurfaceMediaBounds{MaxPictureBytes: 1 << 20, MaxTenantBytes: 1 << 30}
	res, _ := restoreInto(t, w.st, dst, opts)
	if _, err := dst.WorkspaceExposureGet(ctx, "acme", id); err != nil {
		t.Fatalf("the surface was not restored: %v (%v)", err, res.Warnings)
	}
	for _, m := range []store.SurfaceMedia{a, b} {
		got, err := dst.SurfaceMediaGet(ctx, "acme", m.SHA256)
		if err != nil || !bytes.Equal(got.Data, m.Data) || got.MediaType != m.MediaType || got.Width != m.Width {
			t.Fatalf("picture %s on the target = %+v, %v", m.SHA256, got, err)
		}
	}
	// Both are referenced: a collection past any grace keeps them.
	if n, _, err := dst.SurfaceMediaCollect(ctx, time.Now().Add(48*time.Hour), 100); err != nil || n != 0 {
		t.Fatalf("collected %d restored pictures (%v): they are not referenced", n, err)
	}
	if missing, _ := dst.SurfaceMediaMissing(ctx, "acme", []string{lost}); len(missing) != 1 {
		t.Errorf("a picture the source never held was made up: %v", missing)
	}

	// With media off on the target, none is put and the surface still comes.
	off, closeOff := newTestStore(t)
	defer closeOff()
	res, _ = restoreInto(t, w.st, off, workspaceRestoreOptions())
	if _, err := off.WorkspaceExposureGet(ctx, "acme", id); err != nil {
		t.Fatalf("with media off the surface was not restored: %v", err)
	}
	if n, _ := off.SurfaceMediaUsage(ctx, "acme"); n != 0 {
		t.Errorf("media off on the target, but %d bytes were kept", n)
	}
	if !strings.Contains(strings.Join(res.Warnings, "\n"), "draw missing") {
		t.Errorf("no warning says its pictures draw missing: %v", res.Warnings)
	}
}

// The capture carries pictures up to its bound in all; the rest are named
// and draw missing after a restore.
func TestSnapshotSurface_CaptureHoldsPicturesToItsBound(t *testing.T) {
	w, _, a, b, _ := parkedWithMedia(t)
	rows, err := w.st.SnapshotReadWorkspaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var row store.WorkspaceRow
	for _, r := range rows {
		if r.ID == "ws_board" {
			row = r
		}
	}
	budget := &mediaBudget{left: a.Size, carried: map[string]bool{}} // room for the first only
	e, err := captureParkedSurface(context.Background(), w.st, row, budget)
	if err != nil || e == nil {
		t.Fatal(e, err)
	}
	if len(e.Media) != 1 || len(e.MediaOmitted) != 1 || budget.left != 0 {
		t.Fatalf("carried %d, omitted %v, left %d; want 1, 1, 0", len(e.Media), e.MediaOmitted, budget.left)
	}
	if e.Media[0].SHA256 != a.SHA256 && e.Media[0].SHA256 != b.SHA256 {
		t.Errorf("carried %s, which the tree does not show", e.Media[0].SHA256)
	}

	// A second surface showing the same pictures carries and is charged for
	// none again: the first carried what fit.
	budget.left = 1 << 20
	again, err := captureParkedSurface(context.Background(), w.st, row, budget)
	if err != nil || again == nil {
		t.Fatal(again, err)
	}
	if len(again.Media) != 1 || again.Media[0].SHA256 == e.Media[0].SHA256 {
		t.Errorf("the second capture carried %d (first %s): want only the one the first left out", len(again.Media), e.Media[0].SHA256)
	}
}

// The capture's media are held to 3/8 of its max bytes, whatever the bound
// asks, so their base64 never takes the envelope past its cap.
func TestSnapshotSurface_MediaHeldToTheEnvelope(t *testing.T) {
	for _, c := range []struct{ asked, max, want int64 }{
		{0, DefaultMaxBytes, DefaultSurfaceMediaMaxBytes},
		{1 << 30, DefaultMaxBytes, DefaultMaxBytes / 8 * 3},
		{1 << 20, DefaultMaxBytes, 1 << 20},
		{0, 8 << 20, 3 << 20},
	} {
		if got := surfaceMediaBound(c.asked, c.max); got != c.want {
			t.Errorf("surfaceMediaBound(%d, %d) = %d, want %d", c.asked, c.max, got, c.want)
		}
	}
}

// A snapshot file is unchecked input: a picture its tree does not name, one
// that does not hash to what it says, one the checker would change (not a
// pinned picture) and one over this host's bound are not put.
func TestSnapshotSurface_ForgedPicturesAreNotKept(t *testing.T) {
	dst, closeDst := newTestStore(t)
	defer closeDst()
	ctx := context.Background()
	good := pinnedPicture(t, 2)
	big := pinnedPicture(t, 400)
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	var raw bytes.Buffer
	_ = png.Encode(&raw, img)
	withExif := append(append(append([]byte{}, raw.Bytes()[:33]...), exifChunk()...), raw.Bytes()[33:]...)
	stray := pinnedPicture(t, 5)
	sec := &WorkspaceSurfaceEntry{
		Tree: fmt.Sprintf(`{"rev":1,"root":{"id":"s","type":"stack","children":[
			{"id":"a","type":"image","src":{"media":%q}},{"id":"b","type":"image","src":{"media":%q}},
			{"id":"c","type":"image","src":{"media":%q}},{"id":"d","type":"image","src":{"media":%q}}]}}`,
			good.SHA256, sum(withExif), big.SHA256, strings.Repeat("e", 64)),
		Media: []WorkspaceSurfaceMediaEntry{
			{SHA256: good.SHA256, MediaType: "image/png", Bytes: good.Data},
			{SHA256: sum(withExif), MediaType: "image/png", Bytes: withExif},
			{SHA256: big.SHA256, MediaType: "image/png", Bytes: big.Data},
			{SHA256: stray.SHA256, MediaType: "image/png", Bytes: stray.Data},
			{SHA256: strings.Repeat("e", 64), MediaType: "image/png", Bytes: good.Data},
		},
	}
	var notes []string
	refs := restoredMedia(ctx, dst, "acme", sec, &SurfaceMediaBounds{MaxPictureBytes: int64(len(big.Data)) - 1, MaxTenantBytes: 1 << 30},
		func(s string) { notes = append(notes, s) })
	if len(refs) != 1 || refs[0] != good.SHA256 {
		t.Fatalf("refs = %v, want only the good picture (notes %v)", refs, notes)
	}
	for _, sha := range []string{sum(withExif), big.SHA256, stray.SHA256, strings.Repeat("e", 64)} {
		if _, err := dst.SurfaceMediaGet(ctx, "acme", sha); err == nil {
			t.Errorf("forged picture %s was kept", sha)
		}
	}
	if len(notes) != 4 {
		t.Errorf("notes = %d, want one per dropped picture: %v", len(notes), notes)
	}
}

// exifChunk is a PNG eXIf chunk, which a pin strips.
func exifChunk() []byte {
	data := []byte("MM\x00\x2a\x00\x00\x00\x08\x00\x00")
	var b bytes.Buffer
	n := len(data)
	b.Write([]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)})
	b.WriteString("eXIf")
	b.Write(data)
	c := crc32.ChecksumIEEE(append([]byte("eXIf"), data...))
	b.Write([]byte{byte(c >> 24), byte(c >> 16), byte(c >> 8), byte(c)})
	return b.Bytes()
}

// Video, audio and captions stay behind (RFC IR ruling R5): a clip, which is
// held in parts, is listed and does not fail the capture; its poster travels.
func TestSnapshotSurface_AClipIsListedNotCarried(t *testing.T) {
	ctx := context.Background()
	w, id, a, _, _ := parkedWithMedia(t)
	st, err := store.NewSurfaceMediaStage(ctx, w.st, "acme", 5, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Fill(strings.NewReader("video")); err != nil {
		t.Fatal(err)
	}
	clip, err := st.Commit(store.SurfaceMedia{MediaType: media.TypeMP4, DurationMS: 1000})
	if err != nil {
		t.Fatal(err)
	}
	vtt := store.SurfaceMedia{TenantID: "acme", SHA256: sum([]byte("WEBVTT")), MediaType: media.TypeVTT, Size: 6, Data: []byte("WEBVTT")}
	if _, err := w.st.SurfaceMediaPut(ctx, vtt, 1<<30); err != nil {
		t.Fatal(err)
	}
	e, err := w.st.WorkspaceExposureGet(ctx, "acme", id)
	if err != nil {
		t.Fatal(err)
	}
	tree := fmt.Sprintf(`{"rev":2,"root":{"id":"r","type":"stack","children":[{"id":"v","type":"video","src":{"media":%q,"duration_ms":1000},"poster":{"media":%q},"captions":[{"src":{"media":%q},"lang":"en"}]}]}}`, clip.SHA256, a.SHA256, vtt.SHA256)
	if ok, err := w.st.WorkspaceExposureSetTree(ctx, "acme", id, e.FluidTree, &tree); err != nil || !ok {
		t.Fatal(ok, err)
	}
	rows, err := w.st.WorkspaceExposureGet(ctx, "acme", id)
	if err != nil {
		t.Fatal(err)
	}
	row, err := w.st.WorkspaceGet(ctx, "acme", rows.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := captureParkedSurface(ctx, w.st, row, &mediaBudget{left: 1 << 20, carried: map[string]bool{}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Media) != 1 || got.Media[0].SHA256 != a.SHA256 || !slices.Equal(got.MediaOmitted, []string{clip.SHA256, vtt.SHA256}) && !slices.Equal(got.MediaOmitted, []string{vtt.SHA256, clip.SHA256}) {
		t.Errorf("carried %d, omitted %v; want the poster carried, the clip and captions listed", len(got.Media), got.MediaOmitted)
	}
}
