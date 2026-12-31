package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// document_profile_cleanup.go: `loomcycle sqlmem drop-empty-profiles` (RFC JM §2).
// Servers used to write every new user a profile from the template, and with it a
// SQL Memory scope of their own. This drops the scopes that hold nothing else.

// DropUneditedProfile drops a user scope whose whole content is one profile nobody
// has edited: the scope, the profile's text and its place in the tree. With apply
// false it only answers. kept says why a scope stays; "" is one that is (or would be)
// dropped. The caller must know that no server is running: nothing here holds off a
// write between the look and the drop.
//
// The text and the tree entry go before the scope, which is what names them: a run
// cut short leaves a scope the next run still recognises, never orphans.
func (d *Document) DropUneditedProfile(ctx context.Context, key sqlmem.ScopeKey, apply bool) (kept string, err error) {
	if key.Scope != string(store.MemoryScopeUser) {
		return "not a user's scope", nil
	}
	docID, chunks, kept, err := d.onlyDocument(ctx, key)
	if err != nil || kept != "" {
		return kept, err
	}
	tenants := bodyTenantsFor(key.Tenant)
	memScopeID := docMemScopeID(store.MemoryScopeUser, key)
	displayNames := map[string]bool{"": true}
	for _, tenant := range tenants {
		row, err := d.Store.UserGet(ctx, tenant, key.ScopeID)
		if err != nil && !isNotFound(err) {
			return "", err
		}
		if err == nil {
			displayNames[row.DisplayName] = true
		}
	}

	var sections []memrank.ProfileSection
	lost := map[string]bool{}
	for _, c := range chunks {
		s := memrank.ProfileSection{Title: c.title}
		found := false
		for _, tenant := range tenants {
			entry, err := d.Store.MemoryGet(ctx, tenant, store.MemoryScopeUser, memScopeID, chunkBodyKey(c.id))
			if isNotFound(err) {
				continue
			}
			if err != nil {
				return "", err
			}
			var cb chunkBody
			if err := json.Unmarshal(entry.Value, &cb); err != nil {
				return "a section's text cannot be read", nil
			}
			if f := string(cb.Fields); f != "" && f != "null" && f != "{}" {
				return "a section has fields", nil
			}
			s.Body, found = cb.Body, true
		}
		if !found {
			lost[c.title] = true
		}
		sections = append(sections, s)
	}
	unedited := false
	for name := range displayNames {
		unedited = unedited || memrank.UneditedProfile(name, sections, lost)
	}
	if !unedited {
		return "the profile differs from the template", nil
	}

	type entry struct{ tenant, parent, name string }
	var entries []entry
	for _, tenant := range tenants {
		rows, err := d.Store.DirentListByDocuments(ctx, tenant, key.Scope, direntScopeID(key), []string{docID})
		if err != nil {
			return "", err
		}
		for _, r := range rows {
			if parent, name, _ := splitPath(memrank.UserRootPath); r.ParentPath != parent || r.Name != name {
				return "the document is not at " + memrank.UserRootPath, nil
			}
			entries = append(entries, entry{tenant, r.ParentPath, r.Name})
		}
	}
	if !apply {
		return "", nil
	}

	for _, tenant := range tenants {
		for _, c := range chunks {
			if _, err := d.deleteBody(ctx, docID, tenant, store.MemoryScopeUser, memScopeID, c.id); err != nil {
				return "", fmt.Errorf("delete the profile's text: %w", err)
			}
			d.deleteUnitsOf(ctx, tenant, store.MemoryScopeUser, memScopeID, c.id) // its units live beside it
		}
	}
	for _, e := range entries {
		if _, err := deleteDirent(ctx, d.Store, e.tenant, key.Scope, direntScopeID(key), e.parent, e.name); err != nil {
			return "", fmt.Errorf("delete the profile's tree entry: %w", err)
		}
	}
	if _, err := d.SqlMem.DropScope(ctx, key); err != nil {
		return "", fmt.Errorf("drop the scope: %w", err)
	}
	return "", nil
}

type profileChunk struct{ id, title string }

// onlyDocument returns the id and chunks of the one document a scope holds, or in
// kept what else is there. Every table counts, the agent's own included.
func (d *Document) onlyDocument(ctx context.Context, key sqlmem.ScopeKey) (docID string, chunks []profileChunk, kept string, err error) {
	// Cheap, and first: a scope in real use is not read whole to be turned down.
	n, err := d.countDocuments(ctx, key)
	if err != nil {
		return "", nil, "", err
	}
	if n != 1 {
		return "", nil, fmt.Sprintf("it holds %d documents", n), nil
	}
	dump, err := d.SqlMem.ExportScope(ctx, key)
	if err != nil {
		return "", nil, "", err
	}
	if len(dump.LeftOut) > 0 {
		return "", nil, "it holds database objects of the agent's own", nil
	}
	// Without a document plane the agent plane holds the document tables, as before
	// the planes split; anything beside them is the agent's.
	if tail := dump.DocTail; tail != nil && (len(dump.Tables) > tail.Tables || len(dump.DDL) > tail.DDL) {
		return "", nil, "it holds the agent's own tables", nil
	}
	for _, t := range dump.Tables {
		if !slices.Contains(documentTableNames, t.Name) {
			return "", nil, "it holds the agent's own tables", nil
		}
		cell := func(row []any, col string) string {
			i := slices.Index(t.Columns, col)
			if i < 0 || row[i] == nil {
				return ""
			}
			if tagged, ok := row[i].(map[string]any); ok { // a sqlite integer
				return asStr(tagged["$int"])
			}
			return asStr(row[i])
		}
		switch {
		case len(t.Rows) == 0:
		case t.Name == "documents":
			docID = cell(t.Rows[0], "id")
		case t.Name == "chunks":
			for _, r := range t.Rows {
				if rev, _ := strconv.Atoi(cell(r, "revision")); rev != 1 || cell(r, "deleted_at") != "" {
					return "", nil, "the profile was edited", nil
				}
				chunks = append(chunks, profileChunk{cell(r, "id"), cell(r, "title")})
			}
		case t.Name == "chunk_revisions":
			// A new chunk is recorded as its first revision.
			for _, r := range t.Rows {
				if rev, _ := strconv.Atoi(cell(r, "revision")); rev != 1 {
					return "", nil, "the profile was edited", nil
				}
			}
		default:
			return "", nil, "it holds more than the profile (" + t.Name + ")", nil
		}
	}
	return docID, chunks, "", nil
}

// countDocuments counts a scope's documents on whichever plane has them, creating
// neither.
func (d *Document) countDocuments(ctx context.Context, key sqlmem.ScopeKey) (int64, error) {
	const count = `SELECT count(*) FROM documents`
	res, err := d.docSQL().QueryExisting(ctx, key, count, nil)
	if errors.Is(err, sqlmem.ErrPlaneAbsent) {
		held, herr := d.SqlMem.AgentPlaneTables(ctx, key, []string{"documents"})
		if herr != nil || len(held) == 0 {
			return 0, herr
		}
		res, err = d.SqlMem.QueryExisting(ctx, key, count, nil)
	}
	if err != nil {
		return 0, err
	}
	return asInt64Val(res.Rows[0][0]), nil
}
