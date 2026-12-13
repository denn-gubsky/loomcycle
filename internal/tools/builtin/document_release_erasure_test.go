package builtin

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IB P1b — document releases under subject erasure (§3.6).

// releaseAllScopes is ctx granted every document scope and release_scopes for each.
func releaseAllScopes(ctx context.Context) context.Context {
	return tools.UpdateRunPolicy(grantedTenantCtx(ctx), func(p *tools.RunPolicy) {
		p.Release = tools.ReleasePolicyValue{Scopes: []string{"agent", "user", "tenant"}}
	})
}

// releaseErasureSeed is two documents of one scope and two releases of them.
//
//	subject  /people/jane   "Jane Roe" (Jane Roe lives at 1 Main St, tagged), "Shared" (shared text)
//	other    /people/other  "Shared copy" (shared text), "Globex" (Globex makes widgets)
//
// Two statements: Globex -> Jane Roe (an end in the subject), and Shared copy ->
// Globex quoting the subject's chunk as evidence. Release "both" holds the two
// documents, release "other only" holds the other one, so the first statement is
// external there with the subject chunk's title.
type releaseErasureSeed struct {
	scope, subject, other, jane string
	both, otherOnly             DocumentRelease
}

func seedReleaseErasure(t *testing.T, d *Document, ctx context.Context, scope string) releaseErasureSeed {
	t.Helper()
	s := releaseErasureSeed{scope: scope}
	exec := func(format string, args ...any) map[string]any {
		return copyExec(t, d, ctx, fmt.Sprintf(format, args...))
	}
	doc := func(title, path string) string {
		return asStr(exec(`{"op":"create_document","scope":%q,"title":%q,"path":%q}`, scope, title, path)["document_id"])
	}
	chunk := func(docID, title, body string) string {
		return asStr(exec(`{"op":"create_chunk","scope":%q,"document_id":%q,"title":%q,"body":%q}`, scope, docID, title, body)["id"])
	}
	s.subject = doc("Jane Roe", "/people/jane")
	s.jane = chunk(s.subject, "Jane Roe", "Jane Roe lives at 1 Main St")
	chunk(s.subject, "Shared", "shared text")
	exec(`{"op":"add_tags","scope":%q,"id":%q,"tags":["person/jane-roe"]}`, scope, s.jane)
	s.other = doc("Other", "/people/other")
	shared := chunk(s.other, "Shared copy", "shared text")
	globex := chunk(s.other, "Globex", "Globex makes widgets")
	exec(`{"op":"link_chunks","scope":%q,"from_id":%q,"to_id":%q,"kind":"related"}`, scope, globex, s.jane)
	exec(`{"op":"link_chunks","scope":%q,"from_id":%q,"to_id":%q,"kind":"cites","evidence":[{"chunk_id":%q,"quote":"Jane Roe lives"}]}`,
		scope, shared, globex, s.jane)
	s.both = takeDocRelease(t, d, ctx, fmt.Sprintf(`{"op":"take_release","scope":%q,"under_path":"/people","name":"both"}`, scope))
	s.otherOnly = takeDocRelease(t, d, ctx, fmt.Sprintf(`{"op":"take_release","scope":%q,"document_ids":[%q],"name":"other only"}`, scope, s.other))
	return s
}

// releaseRowsOf is a document's recorded rows in the scope's releases, keyed
// release/table/row_key, with their JSON and body sha.
func releaseRowsOf(t *testing.T, d *Document, ctx context.Context, key sqlmem.ScopeKey, docID string) map[string]string {
	t.Helper()
	res, err := d.query(ctx, key, `SELECT release_id, table_name, row_key, row_json, coalesce(body_sha, '') FROM document_release_rows WHERE document_id = ?`, docID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, r := range res.Rows {
		out[asStr(r[0])+"/"+asStr(r[1])+"/"+asStr(r[2])] = asStr(r[3]) + "|" + asStr(r[4])
	}
	return out
}

func scopeKeyOf(t *testing.T, d *Document, ctx context.Context, scope string) sqlmem.ScopeKey {
	t.Helper()
	key, _, err := d.resolveScope(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// TestDocumentReleaseErasure_RedactsTheSubjectsRowsAndKeepsTheRest: in a tenant and an
// agent scope, an erasure redacts the subject document's rows in every release (its
// chunks and document keep their place titled [erased], its tags and Path names go),
// drops the body only it used and keeps the one another row shares, erases the
// statements' text that names it, flags both releases redacted with their recorded
// content version, and leaves the other document's rows as they were. The dry run
// counts the same and writes nothing; a second run finds nothing left.
func TestDocumentReleaseErasure_RedactsTheSubjectsRowsAndKeepsTheRest(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		for _, scope := range []string{"tenant", "agent"} {
			t.Run(scope, func(t *testing.T) {
				ctx := releaseAllScopes(base)
				s := seedReleaseErasure(t, d, ctx, scope)
				key := scopeKeyOf(t, d, ctx, scope)
				subjectRows := releaseRowsOf(t, d, ctx, key, s.subject)
				otherRows := releaseRowsOf(t, d, ctx, key, s.other)
				bound := []SubjectBinding{{DocumentID: s.subject}}

				dry, err := d.EraseSubjectsFromDocumentReleases(ctx, bound, true)
				if err != nil {
					t.Fatalf("dry run: %v", err)
				}
				if dry.Rows != len(subjectRows) || dry.Releases != 2 || dry.Statements != 4 {
					t.Errorf("dry run = %+v, want %d rows, 2 releases, 4 statements", dry, len(subjectRows))
				}
				if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_bodies WHERE body LIKE '%Jane Roe%'`); n != 1 {
					t.Fatalf("the dry run changed the bodies (%d hold the subject's text)", n)
				}

				got, err := d.EraseSubjectsFromDocumentReleases(ctx, bound, false)
				if err != nil {
					t.Fatalf("erase: %v", err)
				}
				if got != dry {
					t.Errorf("erasure = %+v, want what the dry run counted, %+v", got, dry)
				}
				if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_bodies WHERE body LIKE '%Jane Roe%'`); n != 0 {
					t.Errorf("%d body row(s) still hold the subject's text", n)
				}
				if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_bodies WHERE body = 'shared text'`); n != 1 {
					t.Errorf("the body another document's row shares went (%d left)", n)
				}
				if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_rows WHERE document_id = ?
					AND (row_json LIKE '%Jane%' OR row_key LIKE '%jane%' OR table_name NOT IN ('documents', 'chunks'))`, s.subject); n != 0 {
					t.Errorf("%d recorded row(s) of the subject still name it, or are not its documents and chunks rows", n)
				}
				chunkRows := 0
				for k := range subjectRows {
					if strings.Contains(k, "/chunks/") {
						chunkRows++
					}
				}
				if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_rows WHERE document_id = ?
					AND table_name = 'chunks' AND body_sha = ? AND row_json LIKE ?`, s.subject, releaseErasedSHA, "%"+releaseErasedTitle+"%"); chunkRows != 3 || n != chunkRows {
					t.Errorf("%d of the subject's %d recorded chunk rows are marked erased, want all 3", n, chunkRows)
				}
				if after := releaseRowsOf(t, d, ctx, key, s.other); fmt.Sprint(after) != fmt.Sprint(otherRows) {
					t.Errorf("the other document's rows changed:\n%v\n---\n%v", otherRows, after)
				}
				if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_edges
					WHERE row_json LIKE '%Jane%' OR evidence_json LIKE '%Jane%' OR coalesce(external_title, '') LIKE '%Jane%'`); n != 0 {
					t.Errorf("%d recorded statement(s) still hold the subject's text", n)
				}
				if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_edges WHERE row_json LIKE '%"kind":"cites"%' AND row_json LIKE '%"method"%'`); n != 2 {
					t.Errorf("the statement between the other document's chunks lost its row (%d kept whole), want only its quote erased", n)
				}
				for _, rel := range []DocumentRelease{s.both, s.otherOnly} {
					if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_releases WHERE id = ? AND redacted = 1 AND content_version = ?`,
						rel.ID, rel.ContentVersion); n != 1 {
						t.Errorf("release %q is not flagged redacted with its recorded content version", rel.Name)
					}
				}
				if again, err := d.EraseSubjectsFromDocumentReleases(ctx, bound, false); err != nil || again != (DocumentReleaseErasure{}) {
					t.Errorf("second erasure = %+v %v, want nothing left", again, err)
				}
			})
		}
	})
}

// TestDocumentReleaseErasure_UserScopeIsNotWalked: the erasure walks the tenant and
// agent scopes only; a user scope's releases go with the scope (DropScope), so its rows
// are never redacted one by one.
func TestDocumentReleaseErasure_UserScopeIsNotWalked(t *testing.T) {
	d, base, _ := documentFixture(t)
	ctx := releaseAllScopes(base)
	s := seedReleaseErasure(t, d, ctx, "user")
	got, err := d.EraseSubjectsFromDocumentReleases(ctx, []SubjectBinding{{DocumentID: s.subject}}, false)
	if err != nil || got != (DocumentReleaseErasure{}) {
		t.Errorf("erasure = %+v %v, want nothing done in a user scope", got, err)
	}
}

// TestDocumentRelease_UserScopeReleasesGoWithTheErasedUsersScope (RFC IB §3.6): an
// erasure of the user drops the user's whole SQL scope, its releases with it.
func TestDocumentRelease_UserScopeReleasesGoWithTheErasedUsersScope(t *testing.T) {
	d, base, st := documentFixture(t)
	ctx := releaseAllScopes(base)
	s := seedReleaseErasure(t, d, ctx, "user")
	key := userKey(t, d, ctx)
	if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_releases WHERE id = ?`, s.both.ID); n != 1 {
		t.Fatalf("the release is not there before the erasure (%d)", n)
	}
	svc := &erasure.Service{Store: st, SqlMem: d.SqlMem}
	user := tools.RunIdentity(ctx).UserID
	res, err := svc.Execute(context.Background(), erasure.ExecuteRequest{Tenant: tools.RunIdentity(ctx).TenantID, Subject: user, Confirm: user})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted["sql_memory_scopes"] != 1 {
		t.Fatalf("erasure dropped %d SQL scopes, want the user's (errors %v)", res.Deleted["sql_memory_scopes"], res.Errors)
	}
	if ok, err := d.SqlMem.ScopeExists(context.Background(), key); err != nil || ok {
		t.Errorf("the user's scope, and its releases, are still there: %v %v", ok, err)
	}
}

// TestDocumentReleaseErasure_ReRunFinishesARedactionCutOffAfterItsWrites: a redaction
// that committed its rows and statements and then failed (a lost lease, a store fault)
// left the releases unflagged and the subject's body rows in the scope; a re-run finds
// no row or statement left to rewrite and must still flag the releases and remove the
// bodies nothing uses.
func TestDocumentReleaseErasure_ReRunFinishesARedactionCutOffAfterItsWrites(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		ctx := releaseAllScopes(base)
		s := seedReleaseErasure(t, d, ctx, "tenant")
		key := scopeKeyOf(t, d, ctx, "tenant")
		bound := []SubjectBinding{{DocumentID: s.subject}}
		d.afterReleaseRedactWrites = func() error { return fmt.Errorf("store fault") }
		if _, err := d.EraseSubjectsFromDocumentReleases(ctx, bound, false); err == nil {
			t.Fatal("the cut-off redaction reported success")
		}
		d.afterReleaseRedactWrites = nil
		if _, err := d.EraseSubjectsFromDocumentReleases(ctx, bound, false); err != nil {
			t.Fatalf("re-run: %v", err)
		}
		if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_bodies WHERE body LIKE '%Jane Roe%'`); n != 0 {
			t.Errorf("after the re-run %d body row(s) still hold the subject's text", n)
		}
		if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_releases WHERE redacted = 1`); n != 2 {
			t.Errorf("after the re-run %d of 2 releases are flagged redacted", n)
		}
	})
}
