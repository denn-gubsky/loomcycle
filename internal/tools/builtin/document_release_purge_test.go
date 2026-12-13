package builtin

import (
	"context"
	"fmt"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IB Q9: delete_document purge_releases.

// TestDeleteDocument_PurgeReleasesRedactsTheDocumentInEveryRelease (RFC IB Q9): an
// operator's purge with purge_releases redacts the document's rows in every release of
// the scope, flags them, and counts them; without it the releases keep the rows; and
// purge_releases without purge is refused.
func TestDeleteDocument_PurgeReleasesRedactsTheDocumentInEveryRelease(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		ctx := releaseAllScopes(base)
		s := seedReleaseErasure(t, d, ctx, "user")
		key := userKey(t, d, ctx)
		op := tools.WithCallerTier(ctx, tools.TierOperatorPlane)
		before := releaseRowsOf(t, d, ctx, key, s.subject)

		if _, r := docExec(t, d, op, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q,"purge_releases":true}`, s.subject)); !r.IsError {
			t.Error("purge_releases without purge was accepted")
		}
		out := copyExec(t, d, op, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q,"purge":true,"purge_releases":true}`, s.subject))
		if asInt(out["release_rows_redacted"]) != len(before) || asInt(out["releases_redacted"]) != 2 || asInt(out["release_statements_redacted"]) != 4 {
			t.Errorf("answer = %v, want %d rows in 2 releases and 4 statements", out, len(before))
		}
		if n := countIn(t, d, ctx, key, `SELECT count(*) FROM documents WHERE id = ?`, s.subject); n != 0 {
			t.Errorf("the purge left the document")
		}
		if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_bodies WHERE body LIKE '%Jane Roe%'`); n != 0 {
			t.Errorf("%d release body row(s) still hold the purged document's text", n)
		}
		if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_release_rows WHERE document_id = ? AND row_json LIKE '%Jane%'`, s.subject); n != 0 {
			t.Errorf("%d recorded row(s) still name the purged document", n)
		}
		if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_releases WHERE redacted = 1`); n != 2 {
			t.Errorf("%d releases flagged redacted, want 2", n)
		}
	})
}

// TestDeleteDocument_PurgeLeavesReleasesByDefault (RFC IB Q9): a purge without
// purge_releases leaves every release as it was.
func TestDeleteDocument_PurgeLeavesReleasesByDefault(t *testing.T) {
	d, base, _ := documentFixture(t)
	ctx := releaseAllScopes(base)
	s := seedReleaseErasure(t, d, ctx, "user")
	key := userKey(t, d, ctx)
	before := releaseRowsOf(t, d, ctx, key, s.subject)
	out := copyExec(t, d, tools.WithCallerTier(ctx, tools.TierOperatorPlane), fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q,"purge":true}`, s.subject))
	if _, ok := out["release_rows_redacted"]; ok {
		t.Errorf("a plain purge reports release redaction: %v", out)
	}
	if after := releaseRowsOf(t, d, ctx, key, s.subject); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("a plain purge changed the releases:\n%v\n---\n%v", before, after)
	}
	if n := countIn(t, d, ctx, key, `SELECT count(*) FROM document_releases WHERE redacted = 1`); n != 0 {
		t.Errorf("%d releases flagged redacted by a plain purge", n)
	}
}
