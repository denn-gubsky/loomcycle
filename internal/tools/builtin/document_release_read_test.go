package builtin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IB P2 — reading a document release: release_snapshot, the release argument on
// get_chunk / get_document / export_md, and release_diff.

// releaseExport is export_md of docID, live (rel "") or from a release.
func releaseExport(t *testing.T, d *Document, ctx context.Context, rel, docID string, meta bool) string {
	t.Helper()
	body := fmt.Sprintf(`{"op":"export_md","scope":"user","document_id":%q,"include_metadata":%v`, docID, meta)
	if rel != "" {
		body += fmt.Sprintf(`,"release":%q`, rel)
	}
	return asStr(copyExec(t, d, ctx, body+"}")["markdown"])
}

// TestDocumentReleaseRead_ExportMatchesTheLiveExportAtTheTake: export_md from a
// release gives the Markdown export_md gave live when the release was taken — with
// metadata and clean, an image and a statement with evidence included — after the
// live document was edited.
func TestDocumentReleaseRead_ExportMatchesTheLiveExportAtTheTake(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		ctx := releaseGranted(base)
		s := seedCopyDocs(t, d, ctx)
		png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0xff}
		img := copyExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+s.planDoc+`","title":"Diagram","body":"the flow"}`)
		copyExec(t, d, ctx, `{"op":"set_asset","scope":"user","id":"`+asStr(img["id"])+`","media_type":"image/png","data":"`+base64.StdEncoding.EncodeToString(png)+`"}`)
		copyExec(t, d, ctx, fmt.Sprintf(`{"op":"link_chunks","scope":"user","from_id":%q,"to_id":%q,"kind":"cites","evidence":[{"chunk_id":%q,"quote":"second draft"}]}`,
			s.planChunk, s.guideChunk, s.planChunk))
		before := map[bool]string{}
		for _, meta := range []bool{true, false} {
			before[meta] = releaseExport(t, d, ctx, "", s.planDoc, meta)
		}
		if !strings.Contains(before[true], "loom-edges") || !strings.Contains(before[true], "data:image/png;base64,") {
			t.Fatalf("the live export lacks the statement or the image:\n%s", before[true])
		}
		rel := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v1"}`)

		copyExec(t, d, ctx, `{"op":"update_chunk","scope":"user","id":"`+s.planChunk+`","revision":2,"title":"Plan part, renamed","body":"a third draft"}`)
		copyExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+s.planDoc+`","title":"Later","body":"added after the take"}`)
		for _, meta := range []bool{true, false} {
			if got := releaseExport(t, d, ctx, rel.ID, s.planDoc, meta); got != before[meta] {
				t.Errorf("include_metadata=%v: the release's export differs from the live export at the take:\n--- live then\n%s\n--- release\n%s", meta, before[meta], got)
			}
			if now := releaseExport(t, d, ctx, "", s.planDoc, meta); now == before[meta] {
				t.Errorf("include_metadata=%v: the live export did not change, so the test proves nothing", meta)
			}
		}
	})
}

// TestDocumentReleaseRead_GetChunkAndDocumentReturnTheRecordedStateAndWriteNothing:
// get_chunk and get_document with release answer as recorded — a chunk edited since,
// a document deleted since, a document named by its recorded path — and leave the
// scope as it was.
func TestDocumentReleaseRead_GetChunkAndDocumentReturnTheRecordedStateAndWriteNothing(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		ctx := releaseGranted(base)
		s := seedCopyDocs(t, d, ctx)
		rel := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v1"}`)
		copyExec(t, d, ctx, `{"op":"update_chunk","scope":"user","id":"`+s.planChunk+`","revision":2,"title":"Renamed","body":"a third draft"}`)
		copyExec(t, d, ctx, `{"op":"add_tags","scope":"user","document_id":"`+s.planDoc+`","tags":["late"]}`)
		copyExec(t, d, ctx, `{"op":"delete_document","scope":"user","id":"`+s.guideDoc+`"}`)
		key := userKey(t, d, ctx)
		state := func() string {
			var parts []string
			for _, q := range []string{`SELECT count(*) FROM document_releases`, `SELECT count(*) FROM document_release_rows`,
				`SELECT count(*) FROM document_release_bodies`, `SELECT count(*) FROM document_release_edges`,
				`SELECT count(*) FROM chunks`, `SELECT coalesce(sum(revision), 0) FROM chunks`, `SELECT count(*) FROM documents`} {
				parts = append(parts, fmt.Sprint(countIn(t, d, ctx, key, q)))
			}
			return strings.Join(parts, ",")
		}
		was := state()

		c := copyExec(t, d, ctx, `{"op":"get_chunk","scope":"user","id":"`+s.planChunk+`","release":"`+rel.ID+`"}`)
		if c["body"] != "the second draft of the plan" || c["title"] != "Plan part" || asInt(c["revision"]) != 2 {
			t.Errorf("get_chunk from the release = %v, want the recorded body, title and revision", c)
		}
		if r, _ := c["release"].(map[string]any); r == nil || r["id"] != rel.ID {
			t.Errorf("get_chunk from the release does not say which release: %v", c)
		}
		doc := copyExec(t, d, ctx, `{"op":"get_document","scope":"user","id":"`+s.planDoc+`","release":"`+rel.ID+`"}`)
		if doc["title"] != "Plan" || fmt.Sprint(doc["tags"]) != "[area/plans]" || fmt.Sprint(doc["paths"]) != "[/proj/rfcs/plan]" {
			t.Errorf("get_document from the release = %v, want the recorded title, tags and path", doc)
		}
		guide := copyExec(t, d, ctx, `{"op":"get_document","scope":"user","path":"/proj/docs/guide","release":"`+rel.ID+`"}`)
		if guide["document_id"] != s.guideDoc {
			t.Errorf("get_document by the recorded path of a document deleted since = %v", guide)
		}
		if g := copyExec(t, d, ctx, `{"op":"get_chunk","scope":"user","id":"`+s.guideChunk+`","release":"`+rel.ID+`"}`); g["body"] != "how to use the plan" {
			t.Errorf("get_chunk of a chunk deleted since = %v", g)
		}
		if _, r := docExec(t, d, ctx, `{"op":"get_chunk","scope":"user","id":"00000000000000000000000000000000","release":"`+rel.ID+`"}`); !r.IsError || !strings.Contains(r.Text, "holds no chunk") {
			t.Errorf("a chunk the release does not hold: %s", r.Text)
		}
		if _, r := docExec(t, d, ctx, `{"op":"get_chunk","scope":"user","id":"`+s.planChunk+`","release":"00000000000000000000000000000000"}`); !r.IsError || !strings.Contains(r.Text, "no such release") {
			t.Errorf("a release that does not exist: %s", r.Text)
		}
		if now := state(); now != was {
			t.Errorf("reading the release changed the scope: %s, then %s", was, now)
		}
	})
}

// snapshotSections are the graph_snapshot sections a release_snapshot reproduces.
var snapshotSections = []string{"documents", "chunks", "edges", "dirents", "codes"}

// TestDocumentReleaseRead_SnapshotIsTheGraphSnapshotAtTheTake: release_snapshot
// answers in graph_snapshot's shape, column for column what graph_snapshot gave under
// the release's root when the release was taken (its sections a release records:
// facts and projection are not), after the live set changed; it pages by whole
// documents with the same cursor.
func TestDocumentReleaseRead_SnapshotIsTheGraphSnapshotAtTheTake(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		ctx := releaseGranted(base)
		s := seedCopyDocs(t, d, ctx)
		live := copyExec(t, d, ctx, `{"op":"graph_snapshot","scope":"user","under_path":"/proj","include":["documents","chunks","edges","dirents"]}`)
		rel := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v1"}`)
		copyExec(t, d, ctx, `{"op":"update_chunk","scope":"user","id":"`+s.planChunk+`","revision":2,"title":"Renamed","status":"done"}`)
		copyExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+s.guideDoc+`","title":"Later"}`)

		got := copyExec(t, d, ctx, `{"op":"release_snapshot","scope":"user","id":"`+rel.ID+`"}`)
		for _, sec := range snapshotSections {
			want, _ := json.Marshal(live[sec])
			have, _ := json.Marshal(got[sec])
			if string(want) != string(have) {
				t.Errorf("section %s:\n graph_snapshot at the take %s\n release_snapshot          %s", sec, want, have)
			}
		}
		if r, _ := got["release"].(map[string]any); r == nil || r["id"] != rel.ID {
			t.Errorf("release_snapshot does not say which release: %v", got["release"])
		}

		first := copyExec(t, d, ctx, `{"op":"release_snapshot","scope":"user","id":"`+rel.ID+`","page_documents":1}`)
		page, _ := first["page"].(map[string]any)
		cursor := asStr(page["next_cursor"])
		if asInt(page["documents"]) != 1 || cursor == "" || first["dirents"] == nil {
			t.Fatalf("first page = %v, want one document, a cursor and the dirents", first["page"])
		}
		second := copyExec(t, d, ctx, `{"op":"release_snapshot","scope":"user","id":"`+rel.ID+`","page_documents":1,"after":"`+cursor+`"}`)
		page2, _ := second["page"].(map[string]any)
		if asInt(page2["documents"]) != 1 || page2["next_cursor"] != nil || second["dirents"] != nil {
			t.Errorf("second page = %v, want the last document, no cursor and no dirents", second["page"])
		}
		ids := fmt.Sprint(first["documents"].(map[string]any)["ids"], second["documents"].(map[string]any)["ids"])
		if !strings.Contains(ids, s.planDoc) || !strings.Contains(ids, s.guideDoc) {
			t.Errorf("the two pages hold %s, want both documents", ids)
		}
		if _, r := docExec(t, d, ctx, `{"op":"release_snapshot","scope":"user","id":"`+rel.ID+`","include":["chunks","facts","documents"]}`); !r.IsError {
			t.Error("release_snapshot served facts, which a release does not record")
		}
	})
}

// diffChanges is release_diff's changes keyed kind/id.
func diffChanges(t *testing.T, out map[string]any) map[string]map[string]any {
	t.Helper()
	got := map[string]map[string]any{}
	raw, _ := out["changes"].([]any)
	for _, e := range raw {
		m := e.(map[string]any)
		got[asStr(m["kind"])+"/"+asStr(m["id"])] = m
	}
	return got
}

// TestDocumentReleaseDiff_ReportsEachChangeAgainstAReleaseAndCurrent: release_diff
// matches documents, chunks and statements by id and reports a changed body and
// title, a tag change, a move, an added chunk, document and statement, and a removed
// chunk — the same between two releases as against the live set — and nothing
// between a release and the unchanged live set.
func TestDocumentReleaseDiff_ReportsEachChangeAgainstAReleaseAndCurrent(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		ctx := releaseGranted(base)
		s := seedCopyDocs(t, d, ctx)
		gone := asStr(copyExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+s.guideDoc+`","title":"Gone","body":"to be deleted"}`)["id"])
		v1 := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v1"}`)

		copyExec(t, d, ctx, `{"op":"update_chunk","scope":"user","id":"`+s.planChunk+`","revision":2,"title":"Plan part v2","body":"a third draft"}`)
		copyExec(t, d, ctx, `{"op":"add_tags","scope":"user","id":"`+s.guideChunk+`","tags":["reviewed"]}`)
		added := asStr(copyExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+s.planDoc+`","title":"New part","body":"new"}`)["id"])
		copyExec(t, d, ctx, `{"op":"reorder_chunk","scope":"user","id":"`+added+`","direction":"up"}`)
		copyExec(t, d, ctx, `{"op":"delete_chunk","scope":"user","id":"`+gone+`"}`)
		newDoc := asStr(copyExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"Notes","path":"/proj/notes/n1"}`)["document_id"])
		stmt := asStr(copyExec(t, d, ctx, `{"op":"link_chunks","scope":"user","from_id":"`+s.guideChunk+`","to_id":"`+s.planChunk+`","kind":"cites"}`)["id"])
		v2 := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v2"}`)

		for _, to := range []string{v2.ID, "current"} {
			out := copyExec(t, d, ctx, `{"op":"release_diff","scope":"user","from_release":"`+v1.ID+`","to_release":"`+to+`"}`)
			got := diffChanges(t, out)
			expect := func(key, change string, fields ...string) {
				t.Helper()
				e := got[key]
				if e == nil || e["change"] != change {
					t.Errorf("to %s: %s = %v, want %s", to, key, e, change)
					return
				}
				for _, f := range fields {
					if !strings.Contains(fmt.Sprint(e["changed"]), f) {
						t.Errorf("to %s: %s changed %v, want %s among them", to, key, e["changed"], f)
					}
				}
			}
			expect("chunk/"+s.planChunk, "changed", "body", "title")
			expect("chunk/"+s.guideChunk, "changed", "tags")
			expect("chunk/"+added, "added")
			expect("chunk/"+gone, "removed")
			expect("document/"+newDoc, "added")
			if stmt != "" {
				expect("statement/"+stmt, "added")
			}
			if e := got["document/"+s.planDoc]; e != nil {
				t.Errorf("to %s: the plan document's own row did not change, yet %v", to, e)
			}
			if out["truncated"] == true {
				t.Errorf("to %s: a small diff is truncated", to)
			}
		}
		if stmt == "" {
			t.Error("link_chunks returned no statement id")
		}
		same := copyExec(t, d, ctx, `{"op":"release_diff","scope":"user","from_release":"`+v2.ID+`","to_release":"current"}`)
		if c, _ := same["changes"].([]any); len(c) != 0 {
			t.Errorf("a release against the unchanged live set differs: %v", c)
		}
		capped := copyExec(t, d, ctx, `{"op":"release_diff","scope":"user","from_release":"`+v1.ID+`","to_release":"`+v2.ID+`","limit":1}`)
		if c, _ := capped["changes"].([]any); len(c) != 1 || capped["truncated"] != true {
			t.Errorf("limit 1: %d changes, truncated %v", len(c), capped["truncated"])
		}
		full := copyExec(t, d, ctx, `{"op":"release_diff","scope":"user","from_release":"`+v1.ID+`","to_release":"`+v2.ID+`"}`)
		if fmt.Sprint(capped["counts"]) != fmt.Sprint(full["counts"]) {
			t.Errorf("the capped diff counts %v, the full one %v: counts cover every change", capped["counts"], full["counts"])
		}
	})
}

// TestDocumentReleaseRead_UnreadableReleaseIsAnsweredAsMissing (RFC IB §3.4, Q4): every
// read of a release the caller may not read in full — a recorded document unreadable
// at its recorded name — is refused as missing without naming what is hidden; a
// release readable at its recorded names stays readable after its document moved
// into a denied folder, and a diff against the live set does not show where it went.
func TestDocumentReleaseRead_UnreadableReleaseIsAnsweredAsMissing(t *testing.T) {
	d, base, _ := documentFixture(t)
	open := releaseGranted(tenantDocCtx(base, nil))
	s := seedACLDocs(t, d, open)
	all := takeDocRelease(t, d, open, `{"op":"take_release","scope":"tenant","under_path":"/kb","name":"all"}`)
	pub := takeDocRelease(t, d, open, `{"op":"take_release","scope":"tenant","under_path":"/kb/public","name":"public"}`)
	deny := aclSet(t, authz.Rule{Effect: authz.Deny, Actions: []string{"read"}, Resources: []string{"document:tenant:/kb/secret/**"}})
	reader := releaseGranted(tenantDocCtx(base, deny))

	for _, call := range []string{
		`{"op":"release_snapshot","scope":"tenant","id":"` + all.ID + `"}`,
		`{"op":"get_chunk","scope":"tenant","id":"` + s.publicChunk + `","release":"` + all.ID + `"}`,
		`{"op":"get_chunk","scope":"tenant","id":"` + s.secretChunk + `","release":"` + all.ID + `"}`,
		`{"op":"get_document","scope":"tenant","id":"` + s.publicDoc + `","release":"` + all.ID + `"}`,
		`{"op":"export_md","scope":"tenant","document_id":"` + s.publicDoc + `","release":"` + all.ID + `"}`,
		`{"op":"release_diff","scope":"tenant","from_release":"` + all.ID + `","to_release":"current"}`,
		`{"op":"release_diff","scope":"tenant","from_release":"` + pub.ID + `","to_release":"` + all.ID + `"}`,
	} {
		_, r := docExec(t, d, reader, call)
		if !r.IsError || !strings.Contains(r.Text, "no such release") {
			t.Errorf("%s: want no such release, got %s", call, r.Text)
		}
		for _, leak := range []string{s.secretDoc, "Plan", "savepoint nesting secret", "/kb/secret"} {
			if strings.Contains(r.Text, leak) {
				t.Errorf("%s: the refusal names %q", call, leak)
			}
		}
	}
	copyExec(t, d, reader, `{"op":"release_snapshot","scope":"tenant","id":"`+pub.ID+`"}`)

	// The public document now also has a name in the denied folder: its live reads are
	// refused, its recorded name still answers for the release.
	copyExec(t, d, open, `{"op":"set_path","scope":"tenant","id":"`+s.publicDoc+`","path":"/kb/secret/moved"}`)
	if _, r := docExec(t, d, reader, `{"op":"get_document","scope":"tenant","id":"`+s.publicDoc+`"}`); !r.IsError {
		t.Fatalf("the live document is still readable after the move: %s", r.Text)
	}
	if got := copyExec(t, d, reader, `{"op":"get_document","scope":"tenant","id":"`+s.publicDoc+`","release":"`+pub.ID+`"}`); got["title"] != "Notes" {
		t.Errorf("the release read at its recorded name = %v", got)
	}
	out, r := docExec(t, d, reader, `{"op":"release_diff","scope":"tenant","from_release":"`+pub.ID+`","to_release":"current"}`)
	if r.IsError {
		t.Fatalf("diff against current: %s", r.Text)
	}
	if e := diffChanges(t, out)["document/"+s.publicDoc]; e == nil || e["change"] != "removed" {
		t.Errorf("a live document the caller may no longer read = %v, want removed", e)
	}
	if strings.Contains(r.Text, "/kb/secret") {
		t.Errorf("the diff names the denied folder: %s", r.Text)
	}
}

// TestDocumentReleaseRead_ErasedDocumentStaysErasedInEveryRead (RFC IB §3.6, Q9): a
// document redacted from a release reads as [erased] in get_document, get_chunk,
// export_md, release_snapshot and release_diff, and none of them shows its text. With
// no recorded Path name left, its read asks the bare scope, so a rule on its old name
// no longer hides the release.
func TestDocumentReleaseRead_ErasedDocumentStaysErasedInEveryRead(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		ctx := releaseAllScopes(base)
		s := seedReleaseErasure(t, d, ctx, "user")
		denyJane := tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) {
			p.ACL = aclSet(t, authz.Rule{Effect: authz.Deny, Actions: []string{"read"}, Resources: []string{"document:user:/people/jane"}})
		})
		if _, r := docExec(t, d, denyJane, `{"op":"release_snapshot","scope":"user","id":"`+s.both.ID+`"}`); !r.IsError {
			t.Fatalf("before the purge, a reader denied the subject's name reads the release: %s", r.Text)
		}
		copyExec(t, d, tools.WithCallerTier(ctx, tools.TierOperatorPlane),
			fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q,"purge":true,"purge_releases":true}`, s.subject))

		for _, call := range []string{
			`{"op":"get_document","scope":"user","id":"` + s.subject + `","release":"` + s.both.ID + `"}`,
			`{"op":"get_chunk","scope":"user","id":"` + s.jane + `","release":"` + s.both.ID + `"}`,
			`{"op":"export_md","scope":"user","document_id":"` + s.subject + `","release":"` + s.both.ID + `"}`,
			`{"op":"export_md","scope":"user","document_id":"` + s.subject + `","release":"` + s.both.ID + `","include_metadata":false}`,
			`{"op":"release_snapshot","scope":"user","id":"` + s.both.ID + `"}`,
			`{"op":"release_diff","scope":"user","from_release":"` + s.both.ID + `","to_release":"current"}`,
			`{"op":"release_diff","scope":"user","from_release":"` + s.otherOnly.ID + `","to_release":"` + s.both.ID + `"}`,
		} {
			_, r := docExec(t, d, denyJane, call)
			if r.IsError {
				t.Errorf("%s: %s", call, r.Text)
				continue
			}
			if strings.Contains(r.Text, "Jane") || strings.Contains(r.Text, "Main St") || strings.Contains(r.Text, "jane-roe") {
				t.Errorf("%s shows the erased text: %s", call, r.Text)
			}
			if strings.Contains(call, s.subject) && !strings.Contains(r.Text, releaseErasedTitle) {
				t.Errorf("%s does not read the document as %s: %s", call, releaseErasedTitle, r.Text)
			}
		}
		out := copyExec(t, d, ctx, `{"op":"release_diff","scope":"user","from_release":"`+s.both.ID+`","to_release":"current"}`)
		if e := diffChanges(t, out)["document/"+s.subject]; e == nil || e["change"] != "erased" || e["title"] != releaseErasedTitle {
			t.Errorf("the erased document in the diff = %v, want change erased titled %s", e, releaseErasedTitle)
		}
	})
}

// TestDocumentReleaseRead_ReleaseArgumentOutsideTheReadOpsIsRefused: release is taken
// by get_chunk, get_document and export_md only, never silently ignored elsewhere,
// and never with an addition the release does not record.
func TestDocumentReleaseRead_ReleaseArgumentOutsideTheReadOpsIsRefused(t *testing.T) {
	d, base, _ := documentFixture(t)
	ctx := releaseGranted(base)
	s := seedCopyDocs(t, d, ctx)
	rel := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v1"}`)
	for _, call := range []string{
		`{"op":"update_chunk","scope":"user","id":"` + s.planChunk + `","revision":2,"title":"x","release":"` + rel.ID + `"}`,
		`{"op":"get_edges","scope":"user","document_id":"` + s.planDoc + `","release":"` + rel.ID + `"}`,
		`{"op":"get_document","scope":"user","id":"` + s.planDoc + `","with_memberships":true,"release":"` + rel.ID + `"}`,
		`{"op":"get_chunk","scope":"user","id":"` + s.planChunk + `","with_summary":true,"release":"` + rel.ID + `"}`,
		`{"op":"release_diff","scope":"user","from_release":"` + rel.ID + `"}`,
	} {
		if _, r := docExec(t, d, ctx, call); !r.IsError || r.Error.Category != tools.CategoryValidation {
			t.Errorf("%s: want a validation refusal, got %s", call, r.Text)
		}
	}
	if c := copyExec(t, d, ctx, `{"op":"get_chunk","scope":"user","id":"`+s.planChunk+`"}`); asInt(c["revision"]) != 2 {
		t.Errorf("a refused call changed the chunk: %v", c)
	}
}
