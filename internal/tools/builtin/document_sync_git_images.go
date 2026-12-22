package builtin

// document_sync_git_images.go — RFC IC Amendment 1: a git binding may leave
// image bytes out of the file.
//
// A git binding renders the file with export_md's renderer, which writes an
// image chunk's asset as a data URI: one generated picture makes a 4 KB file
// 150 KB, and each redraw is a commit. A binding with images:omit writes
// ![caption](loom-image:<chunk id>) in its place. The link names the chunk, not
// the bytes, so a redraw alone changes nothing in the rendered file: the parts,
// the base and the binding's local hash all stay as they were, and no sync
// writes anything.
//
// A pull never takes the bytes away: an untouched link matches the base as any
// unchanged part does, and the stored asset is never removed or replaced
// because the file lacks it. A link replaced in git by a real data URI is
// pulled as the chunk's new asset (pullGitImages). A link edited in git (its
// caption) writes only the caption (unwrapGitImagePlaceholder).
//
// The setting lives on the binding row (images, NULL = inline), so every
// binding made before it, and every one made without it, renders as today.

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The images setting of a git binding. Stored as "" (NULL) for inline.
const (
	syncImagesInline = "inline"
	syncImagesOmit   = "omit"
)

// gitImageScheme is the link scheme of an omitted image.
const gitImageScheme = "loom-image:"

// gitImagePlaceholderRe is a body that is ENTIRELY one omitted image's link, as
// gitImagePlaceholder writes it: the caption (no ']' and no newline, as
// imgAltForExport leaves it) and the chunk id.
var gitImagePlaceholderRe = regexp.MustCompile(`^!\[([^\]\n\r]*)\]\(` + gitImageScheme + `([A-Za-z0-9_-]+)\)$`)

// gitImagePlaceholder is what an omitted image's part holds in place of the
// data URI: a Markdown image link to the chunk, with its caption.
func gitImagePlaceholder(caption, chunkID string) string {
	return "![" + imgAltForExport(caption) + "](" + gitImageScheme + chunkID + ")"
}

// unwrapGitImagePlaceholder is the caption a pulled body sets on chunk id: a
// body that is wholly the link to that same chunk carries only its caption
// (the chunk keeps its asset); any other body is returned as it is.
func unwrapGitImagePlaceholder(body, id string) string {
	m := gitImagePlaceholderRe.FindStringSubmatch(strings.TrimSpace(body))
	if m == nil || m[2] != id {
		return body
	}
	return m[1]
}

// normalizeSyncImages checks set_remote's images and returns it as stored: ""
// for inline (the default), "omit" for omit.
func normalizeSyncImages(v string) (string, error) {
	switch v {
	case "", syncImagesInline:
		return "", nil
	case syncImagesOmit:
		return syncImagesOmit, nil
	}
	return "", fmt.Errorf("images must be \"inline\" (default) or \"omit\", got %q", v)
}

// omitImages reports whether the binding writes images as links.
func (b syncBinding) omitImages() bool { return b.Images == syncImagesOmit }

// imagesView is the binding's setting as get_binding answers it.
func (b syncBinding) imagesView() string {
	if b.omitImages() {
		return syncImagesOmit
	}
	return syncImagesInline
}

// migrateSyncImages adds the images column to the binding tables of a scope
// provisioned before it. It probes first: provisioning runs on every op.
func (d *Document) migrateSyncImages(ctx context.Context, key sqlmem.ScopeKey) error {
	for _, table := range []string{"document_sync_bindings", "document_sync_folders"} {
		if d.tableHasColumn(ctx, key, table, "images") {
			continue
		}
		if err := d.exec(ctx, key, `ALTER TABLE `+table+` ADD COLUMN images TEXT`); err != nil {
			return err
		}
	}
	return nil
}

// bindingImagesNoProvision reads a document binding's images setting without
// provisioning (the auto-push trigger's read, which keeps the column off its
// shared SELECT list). A scope whose table predates the column, or any read
// fault, reads inline: what such a binding renders.
func (d *Document) bindingImagesNoProvision(ctx context.Context, key sqlmem.ScopeKey, docID string) bool {
	res, err := d.sqlRead(noWrites(ctx), key, `SELECT COALESCE(images, '') FROM document_sync_bindings WHERE document_id = ?`, []any{docID})
	if err != nil {
		slog.DebugContext(ctx, "document sync: reading a binding's images setting failed; reading inline", "document_id", docID, "err", err)
		return false
	}
	if len(res.Rows) == 0 {
		return false
	}
	return asStr(res.Rows[0][0]) == syncImagesOmit
}

// pullGitImage sets chunk id's asset from a pulled part that carries a data URI
// (an image put in git over its link). A refusal (an unsupported type, an image
// over the size cap) is answered as the reason, and nothing is written.
func (d *Document) pullGitImage(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, id string, p incomingPart) (string, error) {
	if !validImageMediaTypes[p.c.assetMediaType] {
		return fmt.Sprintf("%q is not an image type a document holds", p.c.assetMediaType), nil
	}
	res, err := d.setAsset(ctx, key, mscope, docInput{ID: id, MediaType: p.c.assetMediaType, Data: p.c.assetData})
	if err != nil {
		return "", err
	}
	if res.IsError {
		return strings.TrimSpace(res.Text), nil
	}
	return "", nil
}

// keptImages is the images setting a set_remote stores: the one passed, else,
// when the same file (or directory) is bound again, the one the binding holds.
// The setting is kept on the binding, so a re-bind that changes only the
// direction, the rule or auto leaves it, and a folder's documents with it.
func keptImages(in docInput, images string, old syncBinding, bound bool) string {
	if in.Images != "" || !bound || old.Kind != config.DocumentSourceKindGit ||
		old.Source != in.Source || old.RemoteRef != in.RemoteRef {
		return images
	}
	return old.Images
}

// documentHasImage reports whether the document holds an image part with its
// bytes, the only part a switch of images renders differently. A read fault
// answers true: local_ahead costs one push that writes nothing.
func (d *Document) documentHasImage(ctx context.Context, key sqlmem.ScopeKey, docID string) bool {
	res, err := d.query(ctx, key, `SELECT 1 FROM chunk_assets a JOIN chunks c ON c.deleted_at IS NULL AND c.id = a.chunk_id
		WHERE c.document_id = ? AND a.media_type LIKE 'image/%' LIMIT 1`, docID)
	return err != nil || len(res.Rows) > 0
}

// imagesSwitched reports a binding made again to the same file with only its
// images setting changed, after a sync. The base still holds what both sides
// agreed on, and now differs from this side's render only in its image parts,
// so the binding is local_ahead: its next push rewrites the file once (RFC IC
// Amendment 1, point 5).
func imagesSwitched(old, b syncBinding) bool {
	return old.Kind == config.DocumentSourceKindGit && b.Kind == config.DocumentSourceKindGit &&
		old.Source == b.Source && old.RemoteRef == b.RemoteRef && old.Images != b.Images && old.LastSyncAt != nil
}

// gitImageTakenIn reports a local part that is its own chunk's image link and a
// remote part with the same title that holds an image's bytes under the same
// caption: the remote's image is the one this side holds (just pulled, or the
// file a document was made from).
func gitImageTakenIn(local, remote incomingPart) bool {
	if remote.c.assetData == "" || strings.TrimSpace(local.c.title) != strings.TrimSpace(remote.c.title) {
		return false
	}
	caption := unwrapGitImagePlaceholder(local.c.body, local.c.oldID)
	return caption != local.c.body && strings.TrimSpace(caption) == strings.TrimSpace(remote.c.body)
}

// markRedrawnImages marks, under omit, each local image part whose asset was
// set after the binding's last sync. Its text (the link) does not show the
// redraw, so without the mark a sync would see the part unchanged here and
// take an image put in git over the link, losing the redraw for good
// (set_asset replaces the row). Marked, the part is changed on both sides and
// the binding's conflict_rule decides, with a record.
//
// The marker is chunk_assets.created_at against last_sync_at, both this
// runtime's clock; a binding with no last sync (made again since) counts every
// image redrawn, which can only turn a pull into a recorded conflict.
func (d *Document) markRedrawnImages(ctx context.Context, key sqlmem.ScopeKey, l *gitLocalDoc, b syncBinding) error {
	if !b.omitImages() {
		return nil
	}
	idx := map[string]int{}
	var ids []any
	for i, p := range l.parts {
		if unwrapGitImagePlaceholder(p.c.body, p.c.oldID) != p.c.body {
			idx[p.c.oldID] = i
			ids = append(ids, p.c.oldID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	res, err := d.query(ctx, key, `SELECT chunk_id, created_at FROM chunk_assets WHERE chunk_id IN (`+placeholders(len(ids))+`)`, ids...)
	if err != nil {
		return fmt.Errorf("read the images' times: %w", err)
	}
	for _, row := range res.Rows {
		at, _ := asInt64(row[1])
		if b.LastSyncAt == nil || at > *b.LastSyncAt {
			l.parts[idx[asStr(row[0])]].redrawn = true
		}
	}
	return nil
}
