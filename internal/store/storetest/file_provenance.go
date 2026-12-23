package storetest

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HE F4 / RFC HS S1 — who a file came from and which run wrote it
// (store.FileProvenanceStore).

// RunFileProvenance asserts the file_provenance contract against a backend,
// each case on a fresh store from factory. Its own runner beside Run, as
// RunEgressRouteDefs is, so Run stays in its length budget.
func RunFileProvenance(t *testing.T, factory Factory) {
	t.Helper()
	for name, fn := range map[string]func(*testing.T, store.Store){
		"PutReadsBackEveryField":              testFileProvenancePutReadsBackEveryField,
		"PutReplacesTheRowAtItsKey":           testFileProvenancePutReplacesTheRowAtItsKey,
		"TenantsAndVolumesAreApart":           testFileProvenanceTenantsAndVolumesAreApart,
		"DeleteUnderTakesOnlyThatFolder":      testFileProvenanceDeleteUnderTakesOnlyThatFolder,
		"ClearSubjectEmptiesOnlyItsName":      testFileProvenanceClearSubjectEmptiesOnlyItsName,
		"DeleteSessionInboxTakesOnlyThatChat": testFileProvenanceDeleteSessionInboxTakesOnlyThatChat,
		"GeneratedRecordRoundTrips":           testFileProvenanceGeneratedRecordRoundTrips,
		"ClearSubjectReachesACopiedPrompt":    testFileProvenanceClearSubjectReachesACopiedPrompt,
	} {
		t.Run(name, func(t *testing.T) {
			s, cleanup := factory(t)
			defer cleanup()
			fn(t, s)
		})
	}
}

func mkFileProvenance(tenant, volume, path, sha string) store.FileProvenanceRow {
	return store.FileProvenanceRow{TenantID: tenant, Volume: volume, Path: path, SHA256: sha,
		Source: store.FileProvenanceSourceRun, MediaType: "application/pdf", RunID: "run-1",
		WrittenBy: "alice", WrittenByRun: "run-1", WrittenByAgent: "chat"}
}

// testFileProvenancePutReadsBackEveryField: what a put stores is what get
// returns, uploaded_at included and kept NULL when unset.
func testFileProvenancePutReadsBackEveryField(t *testing.T, s store.Store) {
	ctx := context.Background()
	at := time.Date(2026, 12, 7, 10, 30, 0, 123456000, time.UTC)
	want := mkFileProvenance("acme", "inbox:root-1", "documents/a.pdf", "aa")
	want.Source, want.UploadedBy, want.UploadedAt = store.FileProvenanceSourceClient, "alice", &at
	if err := s.FileProvenancePut(ctx, want); err != nil {
		t.Fatalf("put: %v", err)
	}
	got, err := s.FileProvenanceGet(ctx, "acme", "inbox:root-1", "documents/a.pdf")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.CreatedAt.IsZero() {
		t.Error("created_at not stamped")
	}
	if got.UploadedAt == nil || !got.UploadedAt.Equal(at) {
		t.Errorf("uploaded_at = %v, want %v", got.UploadedAt, at)
	}
	want.CreatedAt, want.UploadedAt = got.CreatedAt, got.UploadedAt
	if !reflect.DeepEqual(got, want) {
		t.Errorf("get = %+v\nwant %+v", got, want)
	}

	plain := mkFileProvenance("acme", "docs", "b.pdf", "bb")
	if err := s.FileProvenancePut(ctx, plain); err != nil {
		t.Fatalf("put: %v", err)
	}
	got, err = s.FileProvenanceGet(ctx, "acme", "docs", "b.pdf")
	if err != nil || got.UploadedAt != nil {
		t.Errorf("a row with no upload: uploaded_at = %v, err %v; want nil", got.UploadedAt, err)
	}
	var nf *store.ErrNotFound
	if _, err := s.FileProvenanceGet(ctx, "acme", "docs", "missing.pdf"); !errors.As(err, &nf) {
		t.Errorf("get of a missing row err = %v, want *ErrNotFound", err)
	}
}

// testFileProvenancePutReplacesTheRowAtItsKey: an overwrite replaces the
// file's provenance whole, an upload's columns included.
func testFileProvenancePutReplacesTheRowAtItsKey(t *testing.T, s store.Store) {
	ctx := context.Background()
	at := time.Now().UTC()
	first := mkFileProvenance("acme", "docs", "a.pdf", "aa")
	first.Source, first.UploadedBy, first.UploadedAt = store.FileProvenanceSourceClient, "alice", &at
	if err := s.FileProvenancePut(ctx, first); err != nil {
		t.Fatalf("put: %v", err)
	}
	second := mkFileProvenance("acme", "docs", "a.pdf", "bb")
	second.WrittenBy, second.WrittenByRun, second.WrittenByAgent = "bob", "run-2", "writer"
	if err := s.FileProvenancePut(ctx, second); err != nil {
		t.Fatalf("second put: %v", err)
	}
	got, err := s.FileProvenanceGet(ctx, "acme", "docs", "a.pdf")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.SHA256 != "bb" || got.WrittenBy != "bob" || got.WrittenByRun != "run-2" || got.WrittenByAgent != "writer" ||
		got.Source != store.FileProvenanceSourceRun || got.UploadedBy != "" || got.UploadedAt != nil {
		t.Errorf("after overwrite = %+v, want the second row whole", got)
	}
}

// testFileProvenanceTenantsAndVolumesAreApart: one path in two tenants, or
// two volumes, is two rows.
func testFileProvenanceTenantsAndVolumesAreApart(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, r := range []store.FileProvenanceRow{
		mkFileProvenance("acme", "docs", "a.pdf", "acme-docs"),
		mkFileProvenance("globex", "docs", "a.pdf", "globex-docs"),
		mkFileProvenance("acme", "inbox:root-1", "a.pdf", "acme-inbox"),
	} {
		if err := s.FileProvenancePut(ctx, r); err != nil {
			t.Fatalf("put: %v", err)
		}
	}
	for _, c := range [][3]string{{"acme", "docs", "acme-docs"}, {"globex", "docs", "globex-docs"}, {"acme", "inbox:root-1", "acme-inbox"}} {
		got, err := s.FileProvenanceGet(ctx, c[0], c[1], "a.pdf")
		if err != nil || got.SHA256 != c[2] {
			t.Errorf("%s/%s: sha %q err %v, want %q", c[0], c[1], got.SHA256, err, c[2])
		}
	}
	if n, err := s.FileProvenanceDelete(ctx, "acme", "docs", "a.pdf", false); err != nil || n != 1 {
		t.Fatalf("delete = %d, %v; want 1", n, err)
	}
	if _, err := s.FileProvenanceGet(ctx, "globex", "docs", "a.pdf"); err != nil {
		t.Errorf("another tenant's row went with the delete: %v", err)
	}
}

// testFileProvenanceDeleteUnderTakesOnlyThatFolder: a folder's delete takes
// the rows at and under it, never a sibling that shares its name's prefix or
// differs only in case; "" takes the whole volume.
func testFileProvenanceDeleteUnderTakesOnlyThatFolder(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, p := range []string{"images", "images/a.png", "images/sub/b.png", "images2/c.png", "Images/d.png", "e.pdf"} {
		if err := s.FileProvenancePut(ctx, mkFileProvenance("acme", "inbox:root-1", p, "x")); err != nil {
			t.Fatalf("put %s: %v", p, err)
		}
	}
	if err := s.FileProvenancePut(ctx, mkFileProvenance("acme", "inbox:root-2", "images/a.png", "x")); err != nil {
		t.Fatalf("put: %v", err)
	}
	n, err := s.FileProvenanceDelete(ctx, "acme", "inbox:root-1", "images", true)
	if err != nil || n != 3 {
		t.Fatalf("delete under images = %d, %v; want 3", n, err)
	}
	for _, p := range []string{"images2/c.png", "Images/d.png", "e.pdf"} {
		if _, err := s.FileProvenanceGet(ctx, "acme", "inbox:root-1", p); err != nil {
			t.Errorf("%s went with images/: %v", p, err)
		}
	}
	n, err = s.FileProvenanceDelete(ctx, "acme", "inbox:root-1", "", true)
	if err != nil || n != 3 {
		t.Fatalf("delete the whole volume = %d, %v; want 3", n, err)
	}
	if _, err := s.FileProvenanceGet(ctx, "acme", "inbox:root-2", "images/a.png"); err != nil {
		t.Errorf("another volume's row went with the whole-volume delete: %v", err)
	}
}

// testFileProvenanceDeleteSessionInboxTakesOnlyThatChat: a chat inbox's
// delete takes that session's rows in the tenant that holds them, and never
// another session's, a run tree's inbox or a named volume.
func testFileProvenanceDeleteSessionInboxTakesOnlyThatChat(t *testing.T, s store.Store) {
	ctx := context.Background()
	chat := store.FileProvenanceSessionInboxVolume("s_1")
	keep := []store.FileProvenanceRow{
		mkFileProvenance("acme", store.FileProvenanceSessionInboxVolume("s_2"), "a.pdf", "x"),
		mkFileProvenance("acme", store.FileProvenanceInboxVolume("s_1"), "a.pdf", "x"),
		mkFileProvenance("acme", "docs", "a.pdf", "x"),
	}
	for _, r := range append([]store.FileProvenanceRow{
		mkFileProvenance("globex", chat, "a.pdf", "x"),
		mkFileProvenance("globex", chat, "images/b.png", "x"),
	}, keep...) {
		if err := s.FileProvenancePut(ctx, r); err != nil {
			t.Fatalf("put: %v", err)
		}
	}
	if n, err := s.FileProvenanceDeleteSessionInbox(ctx, "s_1"); err != nil || n != 2 {
		t.Fatalf("delete session inbox = %d, %v; want 2", n, err)
	}
	if _, err := s.FileProvenanceGet(ctx, "globex", chat, "a.pdf"); err == nil {
		t.Error("the chat's row is still there")
	}
	for _, r := range keep {
		if _, err := s.FileProvenanceGet(ctx, r.TenantID, r.Volume, r.Path); err != nil {
			t.Errorf("%s/%s went with the chat's delete: %v", r.Volume, r.Path, err)
		}
	}
	if n, err := s.FileProvenanceDeleteSessionInbox(ctx, ""); err != nil || n != 0 {
		t.Errorf("delete of no session = %d, %v; want 0", n, err)
	}
}

// testFileProvenanceClearSubjectEmptiesOnlyItsName: an erasure clears the
// subject from both columns in its own tenant, keeps the rows and every
// other name, and counts a row once.
func testFileProvenanceClearSubjectEmptiesOnlyItsName(t *testing.T, s store.Store) {
	ctx := context.Background()
	at := time.Now().UTC()
	both := mkFileProvenance("acme", "docs", "both.pdf", "x")
	both.Source, both.UploadedBy, both.UploadedAt = store.FileProvenanceSourceClient, "alice", &at
	uploaded := mkFileProvenance("acme", "docs", "uploaded.pdf", "x")
	uploaded.Source, uploaded.UploadedBy, uploaded.UploadedAt, uploaded.WrittenBy = store.FileProvenanceSourceClient, "alice", &at, "bob"
	other := mkFileProvenance("acme", "docs", "other.pdf", "x")
	other.WrittenBy = "bob"
	elsewhere := mkFileProvenance("globex", "docs", "both.pdf", "x")
	for _, r := range []store.FileProvenanceRow{both, uploaded, other, elsewhere} {
		if err := s.FileProvenancePut(ctx, r); err != nil {
			t.Fatalf("put: %v", err)
		}
	}
	if n, err := s.FileProvenanceCountSubject(ctx, "acme", "alice"); err != nil || n != 2 {
		t.Fatalf("count = %d, %v; want 2", n, err)
	}
	if n, err := s.FileProvenanceClearSubject(ctx, "acme", "alice"); err != nil || n != 2 {
		t.Fatalf("clear = %d, %v; want 2", n, err)
	}
	if n, _ := s.FileProvenanceCountSubject(ctx, "acme", "alice"); n != 0 {
		t.Errorf("count after clear = %d, want 0", n)
	}
	got, err := s.FileProvenanceGet(ctx, "acme", "docs", "both.pdf")
	if err != nil || got.UploadedBy != "" || got.WrittenBy != "" || got.SHA256 != "x" || got.Source != store.FileProvenanceSourceClient {
		t.Errorf("both.pdf after clear = %+v, %v; want the row kept with no name", got, err)
	}
	got, _ = s.FileProvenanceGet(ctx, "acme", "docs", "uploaded.pdf")
	if got.UploadedBy != "" || got.WrittenBy != "bob" {
		t.Errorf("uploaded.pdf after clear: uploaded_by %q written_by %q; want \"\" and bob", got.UploadedBy, got.WrittenBy)
	}
	if got, _ := s.FileProvenanceGet(ctx, "globex", "docs", "both.pdf"); got.WrittenBy != "alice" {
		t.Errorf("another tenant's alice was cleared: %+v", got)
	}
	if n, err := s.FileProvenanceCountSubject(ctx, "acme", ""); err != nil || n != 0 {
		t.Errorf("count of the empty subject = %d, %v; want 0", n, err)
	}
}

func mkGenerated(by string) *store.GeneratedRecord {
	seed := int64(0)  // a real seed, not "none"
	finished := false // likewise not "no sound"
	return &store.GeneratedRecord{Profile: "photo", Model: "z-image", Seed: &seed, License: "commercial",
		Terms: "Not to be passed off as made by a human.", Cost: 0.0102, Currency: "USD", RunID: "run-1",
		Agent: "artist", At: time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC),
		By: by, Prompt: "Alice's kitchen, morning light", ReferencesSHA256: []string{"aa", "bb"}, Finished: &finished, Loop: &store.GeneratedLoop{Start: 31.32, End: 79.32, Match: 0.84},
		Drawing: &store.GeneratedDrawing{Ref: "volume:docs:alice.svg", SHA256: "cc", Profile: "icon", Model: "nano"}}
}

// testFileProvenanceGeneratedRecordRoundTrips: a generated file's record reads
// back whole, a file with none reads back none, and an overwrite drops it.
func testFileProvenanceGeneratedRecordRoundTrips(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := mkFileProvenance("acme", "docs", "a.png", "x")
	row.Source, row.Generated = store.FileProvenanceSourceGenerated, mkGenerated("alice")
	if err := s.FileProvenancePut(ctx, row); err != nil {
		t.Fatalf("put: %v", err)
	}
	got, err := s.FileProvenanceGet(ctx, "acme", "docs", "a.png")
	if err != nil || !reflect.DeepEqual(got.Generated, row.Generated) {
		t.Errorf("generated = %+v, %v; want %+v", got.Generated, err, row.Generated)
	}
	if err := s.FileProvenancePut(ctx, mkFileProvenance("acme", "docs", "a.png", "y")); err != nil {
		t.Fatalf("put: %v", err)
	}
	if got, err := s.FileProvenanceGet(ctx, "acme", "docs", "a.png"); err != nil || got.Generated != nil {
		t.Errorf("after an overwrite generated = %+v, %v; want none", got.Generated, err)
	}
}

// testFileProvenanceClearSubjectReachesACopiedPrompt: erasing the person who
// asked for a file clears their name, prompt and references from every copy,
// one another person's run wrote included, and keeps the facts; erasing the
// one who only copied it leaves what the first one asked.
func testFileProvenanceClearSubjectReachesACopiedPrompt(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, path := range []string{"alices.png", "copy.png"} {
		row := mkFileProvenance("acme", "docs", path, "x")
		row.Source, row.Generated = store.FileProvenanceSourceGenerated, mkGenerated("alice")
		if path == "copy.png" {
			row.WrittenBy = "bob"
		}
		if err := s.FileProvenancePut(ctx, row); err != nil {
			t.Fatalf("put: %v", err)
		}
	}
	if n, err := s.FileProvenanceClearSubject(ctx, "acme", "bob"); err != nil || n != 1 {
		t.Fatalf("clear bob = %d, %v; want 1", n, err)
	}
	got, err := s.FileProvenanceGet(ctx, "acme", "docs", "copy.png")
	if err != nil || got.WrittenBy != "" || !reflect.DeepEqual(got.Generated, mkGenerated("alice")) {
		t.Errorf("after clearing the copier: written_by %q, generated %+v, %v; want alice's record whole", got.WrittenBy, got.Generated, err)
	}
	if n, err := s.FileProvenanceCountSubject(ctx, "acme", "alice"); err != nil || n != 2 {
		t.Fatalf("count alice = %d, %v; want 2", n, err)
	}
	if n, err := s.FileProvenanceClearSubject(ctx, "acme", "alice"); err != nil || n != 2 {
		t.Fatalf("clear alice = %d, %v; want 2", n, err)
	}
	want := mkGenerated("")
	want.Prompt, want.ReferencesSHA256, want.Drawing = "", nil, nil
	for _, path := range []string{"alices.png", "copy.png"} {
		if got, err := s.FileProvenanceGet(ctx, "acme", "docs", path); err != nil || !reflect.DeepEqual(got.Generated, want) {
			t.Errorf("%s after clearing the asker: %+v, %v; want the facts alone", path, got.Generated, err)
		}
	}
	if n, _ := s.FileProvenanceCountSubject(ctx, "acme", "alice"); n != 0 {
		t.Errorf("count after clear = %d, want 0", n)
	}
}
