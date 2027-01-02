package builtin

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/snapshot"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// TestDocumentRelease_TablesTravelInTheSnapshotSqlmemSection (RFC IB Q8, review point
// 10): the release tables are document-plane tables of their scope, so the sqlmem
// section of a runtime snapshot carries them, image bytes included, and a restore
// gives back a release that reads as it did. No snapshot section of their own.
func TestDocumentRelease_TablesTravelInTheSnapshotSqlmemSection(t *testing.T) {
	d, base, st := documentFixture(t)
	ctx := releaseGranted(base)
	s := seedCopyDocs(t, d, ctx)
	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0xff, 0xfe, 0x01}
	img := copyExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+s.guideDoc+`","title":"Diagram"}`)
	copyExec(t, d, ctx, `{"op":"set_asset","scope":"user","id":"`+asStr(img["id"])+`","media_type":"image/png","data":"`+base64.StdEncoding.EncodeToString(png)+`"}`)
	rel := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"approved"}`)
	key := userKey(t, d, ctx)
	counts := func(d *Document) map[string]int {
		out := map[string]int{}
		for _, table := range []string{"document_releases", "document_release_rows", "document_release_edges", "document_release_bodies", "document_release_assets"} {
			out[table] = countIn(t, d, ctx, key, `SELECT count(*) FROM `+table)
		}
		return out
	}
	want := counts(d)

	_, raw, err := snapshot.Capture(context.Background(), st, snapshot.CaptureOptions{SqlMem: d.SqlMem})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	st2, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	mgr2, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr2.Close() })
	res, err := snapshot.Restore(context.Background(), st2, raw, snapshot.RestoreOptions{SqlMem: mgr2})
	if err != nil || res.SqlMemScopesRestored != 1 {
		t.Fatalf("Restore = %+v, %v", res, err)
	}

	d2 := &Document{Store: st2, SqlMem: mgr2, Bus: channels.NewBus()}
	if got := counts(d2); len(got) != len(want) || got["document_release_rows"] == 0 {
		t.Fatalf("restored release tables = %v, want %v", got, want)
	} else {
		for table, n := range want {
			if got[table] != n {
				t.Errorf("%s: %d rows after the restore, want %d", table, got[table], n)
			}
		}
	}
	out := copyExec(t, d2, ctx, `{"op":"get_release","scope":"user","id":"`+rel.ID+`"}`)
	if r, _ := out["release"].(map[string]any); r == nil || r["content_version"] != rel.ContentVersion {
		t.Errorf("the restored release reads %v, want content version %s", out, rel.ContentVersion)
	}
	res2, err := d2.query(ctx, key, `SELECT bytes FROM document_release_assets`)
	if err != nil || len(res2.Rows) != 1 || string(asBytes(res2.Rows[0][0])) != string(png) {
		t.Errorf("the restored image bytes differ: %v %v", res2, err)
	}
}
