package builtin

import (
	"context"
	"fmt"
	"testing"
)

// TestImageEmbedText_ComposesCaptionAndDescription covers the composition rules
// directly, including the ones whose absence would be invisible in an integration
// test: the empty result that must stay empty, and the data-URI-is-not-a-caption
// case.
func TestImageEmbedText_ComposesTitleCaptionAndDescription(t *testing.T) {
	const dataURI = "![alt](data:image/png;base64,iVBORw0KGgoAAAANSUhEUg==)"
	for _, tc := range []struct {
		name, title, caption, description, want string
	}{
		{"caption only", "", "the login screen", "", "image: the login screen"},
		{"description only", "", "", "a form with two fields", "image: a form with two fields"},
		{
			"caption and description are both kept", "", "login screen", "a form with two fields",
			"image: login screen a form with two fields",
		},
		{
			// Identical text twice would double-weight it in the vector.
			"identical halves collapse", "", "a login form", "A LOGIN FORM",
			"image: a login form",
		},
		// Nothing to index must be "" so the caller stores NO vector. A row that
		// exists ranks against every query, so a placeholder is worse than absence.
		{"nothing at all", "", "", "", ""},
		{"whitespace only", "  ", "   ", "\n\t", ""},
		// A data URI is not a caption: an image chunk can transiently hold the
		// rendered markdown form as its body, and base64 indexes nothing.
		{"data uri is not a caption", "", dataURI, "", ""},
		{"data uri body with a description", "", dataURI, "a red square", "image: a red square"},

		// The TITLE as a third source. This is the case the deferred refinement was
		// about: the description cannot know WHOSE logo it is, so without the title the
		// brand has no searchable mention anywhere.
		{
			"title carries what the model cannot know",
			"Loomcycle Logo 1280x640", "", "five round characters around a spool",
			"image: Loomcycle Logo 1280x640 five round characters around a spool",
		},
		{
			"all three, in title-caption-description order",
			"Logo", "the mark", "a spool",
			"image: Logo the mark a spool",
		},
		{
			// The dedupe spans all three, not just caption vs description.
			"a title equal to the caption is not repeated",
			"login screen", "Login Screen", "a form",
			"image: login screen a form",
		},
		{
			// A scaffold-only or letterless title is no more useful here than anywhere.
			"a scaffolding title is dropped", "---", "", "a red square",
			"image: a red square",
		},
		{"title alone is enough", "Loomcycle Logo", "", "", "image: Loomcycle Logo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := imageEmbedText(tc.title, tc.caption, tc.description)
			if got != tc.want {
				t.Errorf("imageEmbedText(%q, %q, %q)\n want %q\n  got %q",
					tc.title, tc.caption, tc.description, tc.want, got)
			}
		})
	}
}

// createChunkIn creates a document titled docTitle with one chunk and returns
// the chunk's id.
func createChunkIn(t *testing.T, d *Document, ctx context.Context, docTitle, typ, title, body string) string {
	t.Helper()
	docID := mustDef(t, d, ctx, fmt.Sprintf(`{"op":"create_document","title":%q}`, docTitle))["document_id"]
	chunk := map[string]any{"op": "create_chunk", "document_id": docID, "title": title, "body": body}
	if typ != "" {
		chunk["type"] = typ
	}
	return mustDef(t, d, ctx, string(mustMarshal(t, chunk)))["id"].(string)
}

// What a chunk is indexed under: its header (document title — heading path),
// then its text. "" = no vector at all: a row that exists ranks against every
// query, so none is better than a placeholder.
//
// The heading in front of a body was measured before it was adopted
// (pre-registered, 911 Natural Questions): R@5 0.912 → 0.935, p=0.0046, because
// a section's text rarely names its document or its own topic. It must appear
// once.
func TestEmbedBody_WhatAChunkIsIndexedUnder(t *testing.T) {
	for _, tc := range []struct{ rule, typ, title, body, want string }{
		{"a body under its header", "", "heading words", "SAVEPOINT nesting is LIFO", "Doc — heading words\nSAVEPOINT nesting is LIFO"},
		// A heading organises the document and is what a searcher types; when
		// only bodies were embedded, retrieval could not see it.
		{"a heading without a body", "", "Phase 2 — name-links + transclusion", "", "Doc — Phase 2 — name-links + transclusion"},
		{"no body and no usable title", "", "---", "", ""},
		// It does not fall back to the title: a chunk whose body is a fence
		// line usually has such a title too.
		{"a fence line alone", "", "```sh", "```sh", ""},
		// The author's caption needs no vision model, so it is indexed on
		// write. The title is a source of its own here, because an image has no
		// body that restates it.
		{"an image's caption", "image", "Login", "the login screen", "Doc — Login\nimage: Login the login screen"},
		// Base64 matches nothing and uses up the scope's vector quota.
		{"an image whose body is a data URI", "image", "Raw", "![](data:image/png;base64,iVBORw0KGgoAAAANSUhEUg==)", "Doc — Raw\nimage: Raw"},
		{"an image without a caption", "image", "Logo", "", "Doc — Logo\nimage: Logo"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			d, vs, ctx := mermaidDocFixture(t, "heading", "words", "savepoint", "nesting", "phase", "image", "login", "screen", "raw", "logo", "sh")
			if got := embeddedTextFor(t, vs, createChunkIn(t, d, ctx, "Doc", tc.typ, tc.title, tc.body)); got != tc.want {
				t.Errorf("indexed under %q, want %q", got, tc.want)
			}
		})
	}
}

// A description is kept beside the asset and joins the caption in the index
// whenever the chunk is embedded again: text generated anew each time would
// change the ranking without the content having changed.
//
// An image without a caption, as an upload is, was never embedded again: the
// empty body returned before the image's own rule. The describe pass reported
// success and every surface showed the description, while the image stayed
// unsearchable.
func TestEmbedBody_AnImagesDescriptionIsIndexed(t *testing.T) {
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8DwHwAFAAH/q842iQAAAABJRU5ErkJggg=="
	for _, tc := range []struct {
		rule, caption string
		rewrite       bool // the description is only stored; a body rewrite embeds
		want          string
	}{
		{"on the next write of the body", "login screen", true, "Shots — Login\nimage: Login login screen two text fields"},
		{"when it is set, without a caption", "", false, "Shots — Login\nimage: Login two text fields"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			d, vs, ctx := mermaidDocFixture(t, "image", "login", "screen", "two", "text", "fields")
			id := createChunkIn(t, d, ctx, "Shots", "image", "Login", tc.caption)
			mustDef(t, d, ctx, fmt.Sprintf(`{"op":"set_asset","id":%q,"media_type":"image/png","data":%q}`, id, png))
			if tc.rewrite {
				key, _, err := d.resolveScope(ctx, "user")
				must(t, err)
				must(t, d.setAssetDescription(ctx, key, id, "two text fields"))
				mustDef(t, d, ctx, fmt.Sprintf(`{"op":"update_chunk","id":%q,"revision":2,"body":%q}`, id, tc.caption))
			} else {
				must(t, d.SetAssetDescription(ctx, "user", id, "two text fields"))
			}
			if got := embeddedTextFor(t, vs, id); got != tc.want {
				t.Errorf("indexed under %q, want %q", got, tc.want)
			}
		})
	}
}

// TestAssetDescription_MissingRowIsEmptyNotAnError — the reader is on the embed
// path, so a chunk with no asset (or a scope predating the column) must degrade to
// caption-only rather than fail an author's write.
func TestAssetDescription_MissingRowIsEmptyNotAnError(t *testing.T) {
	d, _, ctx := mermaidDocFixture(t, "image")
	key, _, err := d.resolveScope(ctx, "user")
	if err != nil {
		t.Fatalf("resolveScope: %v", err)
	}
	if err := d.ensureSchema(ctx, key); err != nil {
		t.Fatalf("ensureSchema: %v", err)
	}
	if got := d.assetDescription(ctx, key, "no-such-chunk"); got != "" {
		t.Errorf("want \"\" for a chunk with no asset, got %q", got)
	}
}

// What is language and what is only markup. The write path and the admin
// backfill both ask this, so they cannot disagree about a usable title or body.
//
// On the reference deployment "which medicine do I take" ranked "---" (0.477),
// "```sh" (0.452) and "#" (0.451) above the fact that names the medication
// (0.434): a short syntax token sits near every query, and a heading-split
// import makes chunks of fence lines.
//
// The measure for the rest is "has a letter", not a length: of 20 sampled
// bodyless chunks 18 had meaningful titles, the shortest "Active RFCs". Neither
// rule holds the other: "```sh" has letters, and "42" is no markup.
func TestIndexableText_KeepsLanguageDropsMarkup(t *testing.T) {
	for _, keep := range []string{
		"Active RFCs",
		"Configuration",
		"2. Backend additions (loomcycle core)",
		"RFC BE — History Tool (browse / search / rename / annotate past chats)",
		`"replica_id": "replica-a",`, // a fragment used as a heading: weak, but language
		"SAVEPOINT nesting is LIFO",
		// A text that only begins with or holds markup is content: dropping it
		// would take every code example out of the index.
		"```sh\nmake build-all\n```",
		"---\ntitle: front matter\n---",
		"# A real heading with text",
		"## Setup\n\nRun the installer.",
		"-- a SQL comment",
		"#tag",
	} {
		// Trimmed, not rewritten: it is the author's text.
		if got := indexableText("  " + keep + "\n"); got != keep {
			t.Errorf("indexableText(%q) = %q, want the text itself", keep, got)
		}
	}
	for _, drop := range []string{
		"", "   ", "\n\t",
		"42", "...", "1.2.3",
		"```sh", "```bash", "```", "```go", "~~~", "~~~python",
		"---", "----", "***", "___", "#", "##", "######",
		"  ```sh  ", "\n---\n",
	} {
		if got := indexableText(drop); got != "" {
			t.Errorf("indexableText(%q) = %q, want \"\"", drop, got)
		}
	}
}

// TestChunkIDFromBodyKey_OnlyMatchesChunkBodies guards the exported key parser the
// backfill relies on: an ordinary memory row must not be mistaken for a chunk and
// sent looking for a title.
func TestChunkIDFromBodyKey_OnlyMatchesChunkBodies(t *testing.T) {
	if got := ChunkIDFromBodyKey("doc.chunk:abc123"); got != "abc123" {
		t.Errorf("got %q, want abc123", got)
	}
	for _, notAChunk := range []string{"", "memory/fact/x", "doc.chunkabc", "chunk:abc"} {
		if got := ChunkIDFromBodyKey(notAChunk); got != "" {
			t.Errorf("ChunkIDFromBodyKey(%q) = %q, want \"\"", notAChunk, got)
		}
	}
}
