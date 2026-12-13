package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// syncBaseDoc imports md as a new user-scope document, stores its parts as the
// document's base, and returns the scope key and the document id.
func syncBaseDoc(t *testing.T, d *Document, ctx context.Context, md string) (sqlmem.ScopeKey, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"op": "import_md", "scope": "user", "markdown": md})
	out, res := docExec(t, d, ctx, string(body))
	if res.IsError {
		t.Fatalf("import_md: %s", res.Text)
	}
	docID := asStr(out["document_id"])
	key, _, err := d.resolveScope(ctx, "user")
	if err != nil {
		t.Fatal(err)
	}
	root, err := d.documentRootChunk(ctx, key, docID)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.assignAnchors(ctx, key, store.MemoryScopeUser, docID, root); err != nil {
		t.Fatal(err)
	}
	parts, err := d.currentParts(ctx, key, store.MemoryScopeUser, docID, root, 1<<62, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.saveSyncBase(ctx, key, docID, parts); err != nil {
		t.Fatalf("saveSyncBase: %v", err)
	}
	return key, docID
}

const syncBaseEdition1 = `# Act

## Article 1. Scope

The act applies to every member.

## Article 2. Terms

A member is a person who joined.

## Annex

### Fees

Fees are paid yearly.

## Notes

Old notes that go away.
`

const syncBaseEdition2 = `# Act

## Article 1. Scope

The act applies to every member and guest.

## Article 2. Guests

A guest is invited.

## Article 3. Terms

A member is a person who joined.

## Fees

Fees are paid yearly.

## Annex

## Contacts

Write to the office.
`

// RFC IC 3.3: a text is matched against a stored base part by part, with the
// anchors import_md reimport assigns, and nothing is written. An inserted
// article renumbers the next one (a move), a section moved under another
// heading keeps its part (a move), a changed text under the same heading is a
// supersede, a new heading is new, and a heading the text dropped is left
// unmatched.
func TestDocumentSyncBase_MatchFindsRenumberedMovedSupersededAndNewParts(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		key, docID := syncBaseDoc(t, d, ctx, syncBaseEdition1)
		base, err := d.loadSyncBase(ctx, key, docID)
		if err != nil || len(base) != 5 {
			t.Fatalf("base = %d parts, %v; want 5 (two articles, the annex, its fees, the notes)", len(base), err)
		}

		m, err := d.matchAgainstBase(ctx, key, docID, syncBaseEdition2)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for i, p := range m.Parts {
			act := map[int]string{actCreate: "new", actUnchanged: "unchanged", actMove: "move", actSupersede: "supersede"}[m.Steps[i].act]
			got[p.c.title] = act
		}
		want := map[string]string{
			"Article 1. Scope":  "supersede", // same anchor, new text
			"Article 2. Guests": "new",       // the inserted article
			"Article 3. Terms":  "move",      // renumbered: its text under another anchor
			"Fees":              "move",      // moved out of the annex
			"Annex":             "unchanged", // the empty heading, still there
			"Contacts":          "new",
		}
		for title, act := range want {
			if got[title] != act {
				t.Errorf("%q matched as %q, want %q (all: %v)", title, got[title], act, got)
			}
		}
		if len(m.Unmatched) != 1 || strings.TrimSpace(m.Unmatched[0].body) != "Old notes that go away." {
			t.Errorf("unmatched base parts = %+v, want only Notes", m.Unmatched)
		}

		// Nothing was written: the document and its base are as they were.
		again, err := d.loadSyncBase(ctx, key, docID)
		if err != nil || len(again) != len(base) {
			t.Fatalf("the base changed under a match: %d parts, %v", len(again), err)
		}
		out, _ := docExec(t, d, ctx, `{"op":"export_md","scope":"user","document_id":"`+docID+`","include_metadata":false}`)
		if md := asStr(out["markdown"]); !strings.Contains(md, "Old notes that go away.") || !strings.Contains(md, "Article 2. Terms") {
			t.Errorf("the local document changed under a match:\n%s", md)
		}
	})
}

// A base is taken again in place: a second save replaces the parts and drops
// the texts no base uses any more.
func TestDocumentSyncBase_SaveReplacesThePartsAndDropsUnusedTexts(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		key, docID := syncBaseDoc(t, d, ctx, syncBaseEdition1)
		if err := d.saveSyncBase(ctx, key, docID, []editionPart{{id: "c1", anchor: "only", stableID: "s1", body: "only text"}}); err != nil {
			t.Fatal(err)
		}
		base, err := d.loadSyncBase(ctx, key, docID)
		if err != nil || len(base) != 1 || base[0].body != "only text" {
			t.Fatalf("base = %+v, %v", base, err)
		}
		res, err := d.query(ctx, key, `SELECT count(*) FROM document_sync_base_text`)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := asInt64(res.Rows[0][0]); n != 1 {
			t.Errorf("%d base texts kept, want 1: a replaced base leaves no text behind", n)
		}
	})
}
