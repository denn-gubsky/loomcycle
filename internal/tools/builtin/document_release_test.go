package builtin

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IB P1a — document releases: take, list, get and delete.

// releaseGranted is ctx holding release_scopes for the user and tenant scopes.
func releaseGranted(ctx context.Context) context.Context {
	return tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) {
		p.Release = tools.ReleasePolicyValue{Scopes: []string{"user", "tenant"}}
	})
}

func takeDocRelease(t *testing.T, d *Document, ctx context.Context, body string) DocumentRelease {
	t.Helper()
	out := copyExec(t, d, ctx, body)
	m, _ := out["release"].(map[string]any)
	if m == nil {
		t.Fatalf("%s: no release in %v", body, out)
	}
	return DocumentRelease{ID: asStr(m["id"]), Name: asStr(m["name"]), RootPath: asStr(m["root_path"]),
		ContentVersion: asStr(m["content_version"]), Documents: asInt(m["documents"]), Chunks: asInt(m["chunks"]),
		Statements: asInt(m["statements"]), Assets: asInt(m["assets"]), Bytes: asInt64Val(m["bytes"])}
}

func countIn(t *testing.T, d *Document, ctx context.Context, key sqlmem.ScopeKey, q string, args ...any) int {
	t.Helper()
	res, err := d.query(ctx, key, q, args...)
	if err != nil || len(res.Rows) != 1 {
		t.Fatalf("%s: %v", q, err)
	}
	return asInt(res.Rows[0][0])
}

func releasesListed(t *testing.T, d *Document, ctx context.Context, body string) []map[string]any {
	t.Helper()
	out := copyExec(t, d, ctx, body)
	raw, _ := out["releases"].([]any)
	var got []map[string]any
	for _, r := range raw {
		got = append(got, r.(map[string]any))
	}
	return got
}

// TestDocumentRelease_TakeListGetDeleteRoundTrip: a take records the set's documents,
// chunks and the statement between them; list and get (by id and by name under its
// root) return it; a delete removes it with its rows, statements and bodies.
func TestDocumentRelease_TakeListGetDeleteRoundTrip(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		ctx := releaseGranted(base)
		s := seedCopyDocs(t, d, ctx)
		rel := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"approved","note":"stage 2"}`)
		if rel.Name != "approved" || rel.RootPath != "/proj" || rel.Documents != 2 || rel.Chunks != 4 || rel.Statements != 1 || rel.ContentVersion == "" {
			t.Fatalf("release = %+v, want 2 documents, 4 chunks, 1 statement under /proj", rel)
		}
		listed := releasesListed(t, d, ctx, `{"op":"list_releases","scope":"user","under_path":"/proj"}`)
		if len(listed) != 1 || listed[0]["id"] != rel.ID || listed[0]["note"] != "stage 2" {
			t.Fatalf("list_releases = %v", listed)
		}
		if got := releasesListed(t, d, ctx, `{"op":"list_releases","scope":"user","under_path":"/elsewhere"}`); len(got) != 0 {
			t.Errorf("a list under another path = %v", got)
		}
		byName := copyExec(t, d, ctx, `{"op":"get_release","scope":"user","name":"approved","under_path":"/proj"}`)
		if r, _ := byName["release"].(map[string]any); r == nil || r["id"] != rel.ID {
			t.Errorf("get_release by name = %v", byName)
		}
		byID := copyExec(t, d, ctx, `{"op":"get_release","scope":"user","id":"`+rel.ID+`"}`)
		if r, _ := byID["release"].(map[string]any); r == nil || r["content_version"] != rel.ContentVersion {
			t.Errorf("get_release by id = %v", byID)
		}

		key := userKey(t, d, ctx)
		if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_rows WHERE release_id = ? AND table_name = 'dirents'`, rel.ID); n != 2 {
			t.Errorf("release holds %d Path names, want 2", n)
		}
		if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_rows r JOIN document_release_bodies b ON b.sha = r.body_sha
			WHERE r.release_id = ? AND r.row_key = ? AND b.body = 'the second draft of the plan'`, rel.ID, s.planChunk); n != 1 {
			t.Errorf("the plan chunk's recorded body is not its current one (%d)", n)
		}

		out := copyExec(t, d, ctx, `{"op":"delete_release","scope":"user","id":"`+rel.ID+`"}`)
		if out["deleted"] != true {
			t.Fatalf("delete_release = %v", out)
		}
		if got := releasesListed(t, d, ctx, `{"op":"list_releases","scope":"user"}`); len(got) != 0 {
			t.Errorf("after delete, list = %v", got)
		}
		for _, table := range []string{"document_releases", "document_release_rows", "document_release_edges", "document_release_bodies", "document_release_assets"} {
			if n := countIn(t, d, ctx, key, `SELECT count(*) FROM `+table); n != 0 {
				t.Errorf("%s holds %d rows after the only release was deleted", table, n)
			}
		}
		if _, r := docExec(t, d, ctx, `{"op":"get_release","scope":"user","id":"`+rel.ID+`"}`); !r.IsError {
			t.Error("a deleted release is still found")
		}
	})
}

// TestDocumentRelease_StatementLeavingTheSetIsExternalWithTheOutsideTitle: a statement
// from a recorded chunk to one outside the set is recorded, marked external, with the
// outside end's id and title (RFC IB Q5).
func TestDocumentRelease_StatementLeavingTheSetIsExternalWithTheOutsideTitle(t *testing.T) {
	d, base, _ := documentFixture(t)
	ctx := releaseGranted(base)
	s := seedCopyDocs(t, d, ctx)
	rel := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","document_ids":["`+s.planDoc+`"],"name":"plan only"}`)
	if rel.RootPath != "/" || rel.Documents != 1 || rel.Statements != 1 {
		t.Fatalf("release = %+v", rel)
	}
	res, err := d.query(ctx, userKey(t, d, ctx), `SELECT external, external_end, external_id, external_title FROM document_release_edges WHERE release_id = ?`, rel.ID)
	if err != nil || len(res.Rows) != 1 {
		t.Fatalf("edges: %v %v", err, res)
	}
	r := res.Rows[0]
	if asInt(r[0]) != 1 || asStr(r[1]) != "to" || asStr(r[2]) != s.guideChunk || asStr(r[3]) != "Guide part" {
		t.Errorf("external edge = %v, want external to %s titled Guide part", r, s.guideChunk)
	}
}

// TestDocumentRelease_RecordedRowKeepsAColumnTheCodeDoesNotName: each row is kept as
// its SELECT * row, so a column a later migration adds is recorded too.
func TestDocumentRelease_RecordedRowKeepsAColumnTheCodeDoesNotName(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		ctx := releaseGranted(base)
		s := seedCopyDocs(t, d, ctx)
		key := userKey(t, d, ctx)
		if err := d.exec(ctx, key, `ALTER TABLE chunks ADD COLUMN zz_later TEXT`); err != nil {
			t.Fatal(err)
		}
		if err := d.exec(ctx, key, `UPDATE chunks SET zz_later = 'carried' WHERE id = ?`, s.planChunk); err != nil {
			t.Fatal(err)
		}
		rel := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v1"}`)
		res, err := d.query(ctx, key, `SELECT row_json FROM document_release_rows WHERE release_id = ? AND table_name = 'chunks' AND row_key = ?`, rel.ID, s.planChunk)
		if err != nil || len(res.Rows) != 1 {
			t.Fatalf("row: %v", err)
		}
		if row := asStr(res.Rows[0][0]); !strings.Contains(row, `"zz_later":"carried"`) {
			t.Errorf("recorded row lacks the added column: %s", row)
		}
	})
}

// TestDocumentRelease_BodiesAndAssetsAreSharedAndGoWithTheirLastRelease: two
// releases of an unchanged set carry the same content version and store each body and
// image once; deleting one keeps what the other uses, deleting both removes it all.
func TestDocumentRelease_BodiesAndAssetsAreSharedAndGoWithTheirLastRelease(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		ctx := releaseGranted(base)
		s := seedCopyDocs(t, d, ctx)
		png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0xff, 0xfe, 0x01}
		img := copyExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+s.guideDoc+`","title":"Diagram"}`)
		copyExec(t, d, ctx, `{"op":"set_asset","scope":"user","id":"`+asStr(img["id"])+`","media_type":"image/png","data":"`+base64.StdEncoding.EncodeToString(png)+`"}`)
		key := userKey(t, d, ctx)

		v1 := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v1"}`)
		bodies := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_bodies`)
		v2 := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v2"}`)
		if v1.ContentVersion != v2.ContentVersion {
			t.Errorf("an unchanged set gave two content versions: %s, %s", v1.ContentVersion, v2.ContentVersion)
		}
		if v1.Assets != 1 {
			t.Errorf("release records %d assets, want 1", v1.Assets)
		}
		if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_bodies`); n != bodies {
			t.Errorf("a second release of the same set added bodies: %d, then %d", bodies, n)
		}
		if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_assets`); n != 1 {
			t.Errorf("assets stored %d times, want once", n)
		}
		if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_assets WHERE size = ?`, len(png)); n != 1 {
			t.Errorf("the stored asset is not the image's bytes")
		}
		copyExec(t, d, ctx, `{"op":"delete_release","scope":"user","id":"`+v1.ID+`"}`)
		if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_bodies`); n != bodies {
			t.Errorf("deleting v1 removed bodies v2 uses: %d left of %d", n, bodies)
		}
		if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_assets`); n != 1 {
			t.Errorf("deleting v1 removed the asset v2 uses")
		}
		copyExec(t, d, ctx, `{"op":"delete_release","scope":"user","id":"`+v2.ID+`"}`)
		if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_bodies`) + countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_assets`); n != 0 {
			t.Errorf("%d bodies and assets left after the last release went", n)
		}
	})
}

// TestDocumentRelease_ContentVersionMovesWithEveryRecordedChange: an edit of a body
// and a tag change (which bumps no revision) each give a new content version.
func TestDocumentRelease_ContentVersionMovesWithEveryRecordedChange(t *testing.T) {
	d, base, _ := documentFixture(t)
	ctx := releaseGranted(base)
	s := seedCopyDocs(t, d, ctx)
	v1 := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v1"}`)
	copyExec(t, d, ctx, `{"op":"update_chunk","scope":"user","id":"`+s.guideChunk+`","revision":1,"body":"how to use the plan, revised"}`)
	v2 := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v2"}`)
	copyExec(t, d, ctx, `{"op":"add_tags","scope":"user","id":"`+s.guideChunk+`","tags":["reviewed"]}`)
	v3 := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v3"}`)
	if v1.ContentVersion == v2.ContentVersion || v2.ContentVersion == v3.ContentVersion {
		t.Errorf("content versions %s, %s, %s: each change must give a new one", v1.ContentVersion, v2.ContentVersion, v3.ContentVersion)
	}
}

// TestDocumentRelease_SetMovedDuringTheCopyIsTakenAgainThenRefused: a change under the
// copy — even a tag, which bumps no revision — makes the take read the set again; a
// set that keeps changing is refused and leaves no release behind.
func TestDocumentRelease_SetMovedDuringTheCopyIsTakenAgainThenRefused(t *testing.T) {
	d, base, _ := documentFixture(t)
	ctx := releaseGranted(base)
	s := seedCopyDocs(t, d, ctx)
	calls := 0
	d.duringReleaseCopy = func() {
		calls++
		if calls == 1 {
			copyExec(t, d, ctx, `{"op":"add_tags","scope":"user","id":"`+s.guideChunk+`","tags":["moved"]}`)
		}
	}
	rel := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v1"}`)
	if calls != 2 {
		t.Errorf("the copy ran %d times, want 2 (taken again after the move)", calls)
	}
	key := userKey(t, d, ctx)
	if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_rows WHERE release_id = ? AND table_name = 'chunk_tags' AND row_key LIKE '%moved'`, rel.ID); n != 1 {
		t.Errorf("the release does not hold the tag added under its first copy (%d)", n)
	}

	calls = 0
	d.duringReleaseCopy = func() {
		calls++
		copyExec(t, d, ctx, `{"op":"add_tags","scope":"user","id":"`+s.guideChunk+`","tags":["again-`+string(rune('a'+calls))+`"]}`)
	}
	_, r := docExec(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v2"}`)
	if !r.IsError || !strings.Contains(r.Text, ErrDocumentsMovedDuringRelease.Error()) {
		t.Fatalf("a set that keeps moving: %s", r.Text)
	}
	if calls != documentReleaseRetries+1 {
		t.Errorf("the copy ran %d times, want %d", calls, documentReleaseRetries+1)
	}
	if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_releases WHERE name = 'v2'`); n != 0 {
		t.Errorf("a refused take left %d headers", n)
	}
}

// TestDocumentRelease_IncompleteReleaseIsNeverListedAndGoesWithTheNextTake: a take cut
// off mid-write is not listed, and the next take under the same root removes it.
func TestDocumentRelease_IncompleteReleaseIsNeverListedAndGoesWithTheNextTake(t *testing.T) {
	d, base, _ := documentFixture(t)
	ctx := releaseGranted(base)
	seedCopyDocs(t, d, ctx)
	d.afterReleaseBatch = func() error { return errors.New("cut off") }
	if _, r := docExec(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"cut"}`); !r.IsError {
		t.Fatal("a cut-off take answered as taken")
	}
	d.afterReleaseBatch = nil
	key := userKey(t, d, ctx)
	if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_releases WHERE complete = 0`); n != 1 {
		t.Fatalf("want the cut-off header left incomplete, found %d", n)
	}
	if got := releasesListed(t, d, ctx, `{"op":"list_releases","scope":"user"}`); len(got) != 0 {
		t.Errorf("an incomplete release is listed: %v", got)
	}
	takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"cut"}`)
	if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_releases WHERE complete = 0`); n != 0 {
		t.Errorf("the next take left %d incomplete headers", n)
	}
}

// TestDocumentRelease_UnreadableDocumentRefusesTheWholeTakeWithoutNamingIt: RFC IB Q4.
func TestDocumentRelease_UnreadableDocumentRefusesTheWholeTakeWithoutNamingIt(t *testing.T) {
	d, base, _ := documentFixture(t)
	s := seedACLDocs(t, d, tenantDocCtx(base, nil))
	deny := aclSet(t, authz.Rule{Effect: authz.Deny, Actions: []string{"read"}, Resources: []string{"document:tenant:/kb/secret/**"}})
	ctx := releaseGranted(tenantDocCtx(base, deny))
	_, r := docExec(t, d, ctx, `{"op":"take_release","scope":"tenant","under_path":"/kb","name":"all"}`)
	if !r.IsError || r.Error == nil || r.Error.Category != tools.CategoryPermission {
		t.Fatalf("a set holding an unreadable document: %s", r.Text)
	}
	for _, leak := range []string{s.secretDoc, s.secretChunk, "secret", "Plan"} {
		if strings.Contains(r.Text, leak) {
			t.Errorf("the refusal names %q: %s", leak, r.Text)
		}
	}
	// A named id that does not exist gets the same answer.
	_, missing := docExec(t, d, ctx, `{"op":"take_release","scope":"tenant","document_ids":["00000000000000000000000000000000"],"name":"x"}`)
	if missing.Text != r.Text {
		t.Errorf("a missing id is answered apart from an unreadable one:\n%s\n%s", missing.Text, r.Text)
	}
	takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"tenant","under_path":"/kb/public","name":"public"}`)

	// A release the reader may not read is left out of the list and answered as missing.
	all := takeDocRelease(t, d, releaseGranted(tenantDocCtx(base, nil)), `{"op":"take_release","scope":"tenant","under_path":"/kb","name":"all"}`)
	if got := releasesListed(t, d, ctx, `{"op":"list_releases","scope":"tenant"}`); len(got) != 1 || got[0]["name"] != "public" {
		t.Errorf("the reader lists %v, want only the public release", got)
	}
	if _, r := docExec(t, d, ctx, `{"op":"get_release","scope":"tenant","id":"`+all.ID+`"}`); !r.IsError || !strings.Contains(r.Text, "no such release") {
		t.Errorf("get_release of an unreadable release: %s", r.Text)
	}
}

// TestDocumentRelease_DuplicateNameUnderOneRootIsRefused: RFC IB Q3.
func TestDocumentRelease_DuplicateNameUnderOneRootIsRefused(t *testing.T) {
	d, base, _ := documentFixture(t)
	ctx := releaseGranted(base)
	seedCopyDocs(t, d, ctx)
	takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"approved"}`)
	if _, r := docExec(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"approved"}`); !r.IsError || !strings.Contains(r.Text, "already exists") {
		t.Errorf("a second release of the same name under /proj: %s", r.Text)
	}
	takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj/rfcs","name":"approved"}`)
}

// TestDocumentRelease_OperatorLimitsRefuseTheTake: documents per release, bytes per
// release and releases per root path, each from storage.document_releases.
func TestDocumentRelease_OperatorLimitsRefuseTheTake(t *testing.T) {
	one, ten := 1, int64(10)
	for _, c := range []struct {
		name   string
		limits config.DocumentReleaseLimits
		want   string
	}{
		{"documents", config.DocumentReleaseLimits{MaxDocuments: &one}, "max_documents"},
		{"bytes", config.DocumentReleaseLimits{MaxBytes: &ten}, "max_bytes"},
		{"per root", config.DocumentReleaseLimits{MaxPerRoot: &one}, "max_per_root"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, base, _ := documentFixture(t)
			ctx := releaseGranted(base)
			seedCopyDocs(t, d, ctx)
			d.Cfg = &config.Config{}
			d.Cfg.Storage.DocumentReleases = c.limits
			if c.name == "per root" {
				takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"first"}`)
			}
			_, r := docExec(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"over"}`)
			if !r.IsError || !strings.Contains(r.Text, c.want) {
				t.Errorf("over the %s limit: %s", c.name, r.Text)
			}
		})
	}
}

// TestDocumentRelease_RunNeedsTheReleaseGrant: RFC IB Q7. A run holding the scope's
// write grant but not release_scopes may neither take nor delete a release.
func TestDocumentRelease_RunNeedsTheReleaseGrant(t *testing.T) {
	d, base, _ := documentFixture(t)
	granted := releaseGranted(inRunCtx(base))
	seedCopyDocs(t, d, granted)
	rel := takeDocRelease(t, d, granted, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v1"}`)
	plain := inRunCtx(base)
	for _, body := range []string{
		`{"op":"take_release","scope":"user","under_path":"/proj","name":"v2"}`,
		`{"op":"delete_release","scope":"user","id":"` + rel.ID + `"}`,
	} {
		if _, r := docExec(t, d, plain, body); !r.IsError || r.Error.Category != tools.CategoryPermission || !strings.Contains(r.Text, "release grant") {
			t.Errorf("%s without the grant: %s", body, r.Text)
		}
	}
	// Reading needs no grant.
	if got := releasesListed(t, d, plain, `{"op":"list_releases","scope":"user"}`); len(got) != 1 {
		t.Errorf("list without the grant = %v", got)
	}
	copyExec(t, d, granted, `{"op":"delete_release","scope":"user","id":"`+rel.ID+`"}`)
}

// TestDocumentRelease_TheOntologyIsRefused: the tenant ontology keeps releases of its own.
func TestDocumentRelease_TheOntologyIsRefused(t *testing.T) {
	d, base, _ := documentFixture(t)
	ctx := operatorCtx(installTenantOntology(t, d, base, retiredOntologyMD, memrank.OntologyConfirmedStatus))
	key := mustTenantKey(t, d, ctx)
	ontID, err := d.resolveOntologyID(ctx, key)
	if err != nil || ontID == "" {
		t.Fatalf("ontology: %q %v", ontID, err)
	}
	_, r := docExec(t, d, ctx, `{"op":"take_release","scope":"tenant","document_ids":["`+ontID+`"],"name":"ont"}`)
	if !r.IsError || !strings.Contains(r.Text, "ontology") {
		t.Errorf("a release of the ontology: %s", r.Text)
	}
}

// TestDocumentRelease_DeleteNeedsWriteAtTheRootPath: a caller who may read a release
// but not write (or delete) under its root path may not delete it, whatever its grant.
func TestDocumentRelease_DeleteNeedsWriteAtTheRootPath(t *testing.T) {
	for _, verb := range []string{"write", "delete"} {
		t.Run(verb, func(t *testing.T) {
			d, base, _ := documentFixture(t)
			open := releaseGranted(tenantDocCtx(base, nil))
			seedACLDocs(t, d, open)
			rel := takeDocRelease(t, d, open, `{"op":"take_release","scope":"tenant","under_path":"/kb/public","name":"v1"}`)
			deny := aclSet(t, authz.Rule{Effect: authz.Deny, Actions: []string{verb}, Resources: []string{"document:tenant:/kb/**"}})
			ctx := releaseGranted(tenantDocCtx(base, deny))
			if got := releasesListed(t, d, ctx, `{"op":"list_releases","scope":"tenant"}`); len(got) != 1 {
				t.Fatalf("the reader must still read the release: %v", got)
			}
			if _, r := docExec(t, d, ctx, `{"op":"delete_release","scope":"tenant","id":"`+rel.ID+`"}`); !r.IsError {
				t.Fatalf("delete_release without %s under the root path was allowed", verb)
			}
			if got := releasesListed(t, d, open, `{"op":"list_releases","scope":"tenant"}`); len(got) != 1 {
				t.Errorf("a refused delete removed the release: %v", got)
			}
		})
	}
}

// TestDocumentRelease_ByteLimitStopsTheReadEarly: the byte limit is enforced while the
// set is read, not after it is all in memory: bodies past the limit are never read, and
// an image over the limit is refused before any body is read.
func TestDocumentRelease_ByteLimitStopsTheReadEarly(t *testing.T) {
	d, base, _ := documentFixture(t)
	ctx := releaseGranted(base)
	doc := copyExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"Big","path":"/big/doc"}`)
	docID := asStr(doc["document_id"])
	for i := 0; i < 6; i++ {
		copyExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","title":"part","body":"`+strings.Repeat("x", 5000)+`"}`)
	}
	reads := 0
	d.afterReleaseBodyRead = func() { reads++ }
	limit := int64(12000)
	d.Cfg = &config.Config{}
	d.Cfg.Storage.DocumentReleases = config.DocumentReleaseLimits{MaxBytes: &limit}
	_, r := docExec(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/big","name":"v1"}`)
	if !r.IsError || !strings.Contains(r.Text, "max_bytes") {
		t.Fatalf("over the byte limit: %s", r.Text)
	}
	if reads == 0 || reads >= 7 {
		t.Errorf("read %d of 7 bodies; the read must stop once the limit is passed", reads)
	}

	img := copyExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","title":"Image"}`)
	copyExec(t, d, ctx, `{"op":"set_asset","scope":"user","id":"`+asStr(img["id"])+`","media_type":"image/png","data":"`+base64.StdEncoding.EncodeToString(make([]byte, 20000))+`"}`)
	reads = 0
	_, r = docExec(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/big","name":"v2"}`)
	if !r.IsError || !strings.Contains(r.Text, "max_bytes") {
		t.Fatalf("an image over the byte limit: %s", r.Text)
	}
	if reads != 0 {
		t.Errorf("read %d bodies though the images alone pass the limit", reads)
	}
}

// TestDocumentRelease_LeaseNameFitsTheLeaseGrammar: the root's lease is a valid
// document lease name whatever the root path, and differs per scope and root.
func TestDocumentRelease_LeaseNameFitsTheLeaseGrammar(t *testing.T) {
	long := "/" + strings.Repeat("Ünïcode folder with spaces/", 20)
	a := documentReleaseLease(sqlmem.ScopeKey{Scope: "tenant"}, long)
	b := documentReleaseLease(sqlmem.ScopeKey{Scope: "user"}, long)
	for _, n := range []string{a, b, documentReleaseStoreLease} {
		if !documentLeaseNameRE.MatchString(n) || !strings.HasPrefix(n, principalLeasePrefix) {
			t.Errorf("lease name %q is not a valid runtime lease name", n)
		}
	}
	if a == b {
		t.Error("two scopes share a root's lease")
	}
}
