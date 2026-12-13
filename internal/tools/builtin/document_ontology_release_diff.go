package builtin

// Reading ontology releases (RFC GQ P3.4): list them, read one, and diff two — or one
// against the ontology in force — entry by entry.
//
// A diff parses BOTH sides with the reader every other caller uses (parseOntology): a
// release's copied chunks are an ontologySource just as the stored document is, so a
// release reads exactly as the document it copied did, and the entries compared are the
// ones the content version counts (ontologyContentItems). Entries are matched by chunk
// id, so a rename is one changed entry, never an add and a remove.
//
// Every read here runs under noWrites: a tenant scope from before the release tables
// reads as having no release rather than being migrated by a GET. Who may read releases
// is the connector's question (operators only: a release keeps text an edit removed
// from the ontology). An entry a subject erasure redacted (release_erasure.go) is
// reported as erased, never compared.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// releaseReadKey resolves the tenant scope a release read works in, under noWrites.
func (d *Document) releaseReadKey(ctx context.Context) (context.Context, sqlmem.ScopeKey, store.MemoryScope, error) {
	if d.Store == nil || d.SqlMem == nil {
		return ctx, sqlmem.ScopeKey{}, "", connector.WithMessage(connector.ErrOntologyReleaseUnavailable,
			"ontology releases need SQL Memory; none is configured")
	}
	key, mscope, err := d.ontologyTenantKey(ctx)
	if err != nil {
		return ctx, sqlmem.ScopeKey{}, "", connector.WithMessage(connector.ErrOntologyReleaseUnavailable, err.Error())
	}
	return noWrites(ctx), key, mscope, nil
}

// noReleaseTables reports a scope that has never had the release tables (or no
// document plane at all): it has no release, which is not a fault.
func noReleaseTables(err error) bool {
	return schemaMissing(err) || errors.Is(err, sqlmem.ErrPlaneAbsent)
}

func connectorRelease(r OntologyRelease) connector.OntologyRelease {
	return connector.OntologyRelease{Seq: r.Seq, ContentVersion: r.ContentVersion, Fingerprint: r.Fingerprint,
		Reason: r.Reason, Actor: r.Actor, CreatedAt: r.CreatedAt, Entries: r.Entries, Redacted: r.Redacted}
}

// ListOntologyReleases lists the complete releases of ctx's tenant, newest first.
func (d *Document) ListOntologyReleases(ctx context.Context) ([]connector.OntologyRelease, error) {
	ctx, key, _, err := d.releaseReadKey(ctx)
	if err != nil {
		return []connector.OntologyRelease{}, err
	}
	rels, err := d.ontologyReleases(ctx, key, 0)
	if noReleaseTables(err) {
		return []connector.OntologyRelease{}, nil
	}
	if err != nil {
		return []connector.OntologyRelease{}, fmt.Errorf("list ontology releases: %w", err)
	}
	out := make([]connector.OntologyRelease, 0, len(rels))
	for _, r := range rels {
		out = append(out, connectorRelease(r))
	}
	return out, nil
}

// GetOntologyRelease reads one complete release: its header, its plan summary and the
// ontology it copied as Markdown.
func (d *Document) GetOntologyRelease(ctx context.Context, seq int64) (connector.GetOntologyReleaseResult, error) {
	if seq <= 0 {
		return connector.GetOntologyReleaseResult{}, connector.WithMessage(connector.ErrOntologyReleaseInvalid,
			"seq must be a release's sequence number, a positive integer")
	}
	ctx, key, _, err := d.releaseReadKey(ctx)
	if err != nil {
		return connector.GetOntologyReleaseResult{}, err
	}
	res, err := d.query(ctx, key, `SELECT seq, content_version, fingerprint, reason, coalesce(actor, ''), created_at, entries,
		coalesce(plan_summary, ''), coalesce(export_md, ''), `+d.redactedCol(ctx, key)+`
		FROM ontology_releases WHERE seq = ? AND complete = 1`, seq)
	if err != nil && !noReleaseTables(err) {
		return connector.GetOntologyReleaseResult{}, fmt.Errorf("read ontology release %d: %w", seq, err)
	}
	if err != nil || len(res.Rows) == 0 || len(res.Rows[0]) < 10 {
		return connector.GetOntologyReleaseResult{}, releaseNotFound(seq)
	}
	r := res.Rows[0]
	out := connector.GetOntologyReleaseResult{
		Release: connector.OntologyRelease{Seq: asInt64Val(r[0]), ContentVersion: asStr(r[1]), Fingerprint: asStr(r[2]),
			Reason: asStr(r[3]), Actor: asStr(r[4]), CreatedAt: asInt64Val(r[5]), Entries: asInt(r[6]),
			Redacted: asInt(r[9]) == 1},
		ExportMD: asStr(r[8]),
	}
	if s := asStr(r[7]); s != "" && json.Valid([]byte(s)) {
		out.PlanSummary = json.RawMessage(s)
	}
	return out, nil
}

func releaseNotFound(seq int64) error {
	return connector.WithMessage(connector.ErrOntologyReleaseNotFound,
		"no complete ontology release has seq "+strconv.FormatInt(seq, 10))
}

// DiffOntologyReleases compares release from with release to, or with the ontology in
// force when to is 0.
func (d *Document) DiffOntologyReleases(ctx context.Context, from, to int64) (connector.DiffOntologyReleasesResult, error) {
	out := connector.DiffOntologyReleasesResult{Changes: []connector.OntologyEntryDiff{}, Issues: []string{}}
	if from <= 0 || to < 0 {
		return out, connector.WithMessage(connector.ErrOntologyReleaseInvalid,
			"from must be a release's sequence number, and to another's or current")
	}
	ctx, key, mscope, err := d.releaseReadKey(ctx)
	if err != nil {
		return out, err
	}
	erased := map[string]bool{}
	before, beforeSide, err := d.releaseSide(ctx, key, from, &out.Issues, erased)
	if err != nil {
		return out, err
	}
	var after map[string]diffItem
	var afterSide connector.OntologyDiffSide
	if to == 0 {
		read, treeParent, err := d.ontologyTreeForKey(ctx, key, mscope, memrank.OntologyPath, nil)
		if noReleaseTables(err) || (err == nil && read.DocumentID == "") {
			return out, connector.WithMessage(connector.ErrOntologyReleaseNotFound, "this tenant has no ontology document")
		}
		if err != nil {
			return out, fmt.Errorf("read the ontology: %w", err)
		}
		if read.partial {
			out.Issues = append(out.Issues, "the ontology in force could not be read whole; entries whose text was not read may show as changed")
		}
		after = diffItems(read, treeParent)
		afterSide = connector.OntologyDiffSide{Current: true, ContentVersion: read.ContentVersion}
	} else if after, afterSide, err = d.releaseSide(ctx, key, to, &out.Issues, erased); err != nil {
		return out, err
	}
	out.From, out.To = beforeSide, afterSide
	out.Changes = diffEntries(before, after, erased)
	return out, nil
}

// releaseSide reads one release as the reader reads the document, and its entries; it
// adds the entries an erasure redacted from it to erased.
func (d *Document) releaseSide(ctx context.Context, key sqlmem.ScopeKey, seq int64, issues *[]string, erased map[string]bool) (map[string]diffItem, connector.OntologyDiffSide, error) {
	side := connector.OntologyDiffSide{Seq: seq}
	rel, err := d.loadRelease(ctx, key, seq)
	if err != nil {
		return nil, side, err
	}
	side.ContentVersion, side.Redacted = rel.contentVersion, rel.redacted
	for id := range rel.erased {
		erased[id] = true
	}
	if rel.orphans > 0 {
		*issues = append(*issues, fmt.Sprintf("release %d: %d entries sit under a proposal the release did not copy, or under an erased entry, and are not compared", seq, rel.orphans))
	}
	if len(rel.erased) > 0 {
		*issues = append(*issues, fmt.Sprintf("release %d: %d entries were erased by a subject erasure; its copy no longer hashes to the content version it records", seq, len(rel.erased)))
	}
	if rel.partial {
		*issues = append(*issues, fmt.Sprintf("release %d could not be read whole; entries whose text was not read may show as changed", seq))
	}
	return rel.items, side, nil
}

// loadedRelease is one complete release as stored and as the reader reads it.
type loadedRelease struct {
	contentVersion string
	// redacted: a subject erasure changed the release.
	redacted bool
	// rows are the release's chunks by chunk id, as copied.
	rows map[string]releaseRow
	// items are its in-force entries, as diffItems lists them; partial says some
	// body could not be read.
	items   map[string]diffItem
	partial bool
	// questions are its Questions section as read back (RFC GQ P7.2): copied as every
	// non-inert chunk is, never compared, since they are not entries.
	questions []memrank.OntologyQuestion
	// orphans counts chunks under a proposal the release did not copy, or under an
	// erased entry.
	orphans int
	// erased names the entries a subject erasure redacted (release_erasure.go).
	erased map[string]bool
	// structural names the chunks that are no entry: the root, section headers and
	// scheme documents' roots.
	structural map[string]bool
	// docOf is each chunk's document; schemeDocs maps each scheme document the release
	// copied (RFC GM P1.5) to the scheme entry its root is grafted under.
	docOf, schemeDocs map[string]string
	// body reads one chunk's body and fields from the release.
	body func(id string) (chunkBody, error)
}

// releaseRow is one chunk of a release.
type releaseRow struct {
	parentID, title, status, typ string
	position                     int
}

// loadRelease reads release seq: its header, its chunks, and its entries parsed with
// the reader every other caller uses. releaseNotFound for a release that is not
// complete or does not exist.
func (d *Document) loadRelease(ctx context.Context, key sqlmem.ScopeKey, seq int64) (*loadedRelease, error) {
	hdr, err := d.query(ctx, key, `SELECT content_version, `+d.redactedCol(ctx, key)+` FROM ontology_releases WHERE seq = ? AND complete = 1`, seq)
	if err != nil && !noReleaseTables(err) {
		return nil, fmt.Errorf("read ontology release %d: %w", seq, err)
	}
	if err != nil || len(hdr.Rows) == 0 || len(hdr.Rows[0]) < 2 {
		return nil, releaseNotFound(seq)
	}
	rel := &loadedRelease{contentVersion: asStr(hdr.Rows[0][0]), redacted: asInt(hdr.Rows[0][1]) == 1, erased: map[string]bool{}}

	all, err := d.releaseEntryRows(ctx, key, seq)
	if err != nil {
		return nil, err
	}
	src := ontologySource{}
	shaOf := make(map[string]string, len(all))
	rel.rows = make(map[string]releaseRow, len(all))
	rel.docOf = make(map[string]string, len(all))
	for _, r := range all {
		rel.docOf[r.c.id] = r.doc // erased ones too: a scheme document's root is told by its parent's document
	}
	// The main document's chunks are the source. Each scheme document's (RFC GM P1.5) are
	// what the reader grafts when a scheme entry names that document. A scheme document's
	// root is stored under its scheme entry (copyOntologyForRelease), so the release's one
	// parentless chunk is the main root; the reader is handed a scheme document's root
	// parentless, as it reads the stored document.
	schemeDocs := map[string]*schemeDocRead{}
	rel.schemeDocs = map[string]string{}
	for _, r := range all {
		// An entry a subject erasure redacted holds no text to read or compare; it is
		// listed as erased, and what sits under it is placed as under a proposal.
		if r.sha == releaseErasedSHA {
			rel.erased[r.c.id] = true
			continue
		}
		shaOf[r.c.id] = r.sha
		rel.rows[r.c.id] = releaseRow{parentID: r.c.parentID, title: r.c.title, status: r.c.status, typ: r.typ, position: r.c.position}
		if r.c.parentID == "" {
			if src.rootID != "" {
				return nil, fmt.Errorf("ontology release %d has more than one root chunk", seq)
			}
			src.rootID, src.docID = r.c.id, r.doc
		}
	}
	for _, r := range all {
		switch {
		case rel.erased[r.c.id]:
		case r.doc == src.docID:
			src.rows = append(src.rows, r.c)
		default:
			sd := schemeDocs[r.doc]
			if sd == nil {
				sd = &schemeDocRead{}
				schemeDocs[r.doc] = sd
			}
			c := r.c
			// The root is the one chunk stored under the main document (its scheme
			// entry); a chunk under a proposal the release did not copy is not it.
			if rel.docOf[c.parentID] == src.docID {
				if sd.rootID != "" {
					return nil, fmt.Errorf("ontology release %d: scheme document %s has more than one root chunk", seq, r.doc)
				}
				sd.rootID, rel.schemeDocs[r.doc] = c.id, c.parentID
				c.parentID = ""
			}
			sd.rows = append(sd.rows, c)
		}
	}
	src.schemeDoc = func(id string) (schemeDocRead, error) {
		if sd := schemeDocs[id]; sd != nil && sd.rootID != "" {
			return *sd, nil
		}
		// A release from before releases copied scheme documents, or one taken while
		// the reference was out of force.
		return schemeDocRead{problem: "names a document this release did not copy"}, nil
	}
	// A chunk under a proposal is copied with its stored parent, the proposal, which a
	// release does not copy (P3.3); the reader cannot place it, so it is not compared.
	for _, r := range rel.rows {
		if _, ok := shaOf[r.parentID]; r.parentID != "" && !ok {
			rel.orphans++
		}
	}
	// Bodies are read one by one as the parser asks, each its own materialised query
	// (a SQLite scope has one connection), as the stored reader reads one per chunk.
	src.body = func(id string) (chunkBody, error) {
		b, err := d.query(ctx, key, `SELECT body, fields FROM ontology_release_bodies WHERE sha = ?`, shaOf[id])
		if err != nil {
			return chunkBody{}, err
		}
		if len(b.Rows) == 0 || len(b.Rows[0]) < 2 {
			return chunkBody{}, fmt.Errorf("release %d: no body for %s", seq, id)
		}
		cb := chunkBody{Body: asStr(b.Rows[0][0])}
		if f := asStr(b.Rows[0][1]); f != "" {
			cb.Fields = json.RawMessage(f)
		}
		return cb, nil
	}
	rel.body = src.body
	read, treeParent := parseOntology(src, nil)
	rel.items, rel.partial, rel.questions = diffItems(read, treeParent), read.partial, read.Questions
	// What the release shows is not an entry at all: its root, its section headers and
	// each scheme document's root.
	rel.structural = map[string]bool{src.rootID: true}
	for _, id := range read.SectionChunks {
		rel.structural[id] = true
	}
	for _, sd := range schemeDocs {
		if sd.rootID != "" {
			rel.structural[sd.rootID] = true
		}
	}
	return rel, nil
}

// releaseEntryRow is one stored release entry.
type releaseEntryRow struct {
	c        ontologyChunk
	doc, typ string
	sha      string
}

// releaseEntryRows reads release seq's entries in pages under the SQL row cap (a scheme
// document may hold up to schemeDocMaxConcepts concepts), in (position, chunk id) order.
func (d *Document) releaseEntryRows(ctx context.Context, key sqlmem.ScopeKey, seq int64) ([]releaseEntryRow, error) {
	var out []releaseEntryRow
	for after := ""; ; {
		res, err := d.query(ctx, key, `SELECT chunk_id, coalesce(parent_id, ''), title, position, coalesce(status, ''), body_sha,
			coalesce(type, ''), document_id
			FROM ontology_release_entries WHERE release_seq = ? AND chunk_id > ? ORDER BY chunk_id LIMIT ?`, seq, after, schemeDocPageRows)
		if err != nil {
			return nil, fmt.Errorf("read ontology release %d's entries: %w", seq, err)
		}
		if len(res.Rows) == 0 && res.Truncated {
			return nil, fmt.Errorf("an entry of ontology release %d is larger than one read returns", seq)
		}
		for _, r := range res.Rows {
			if len(r) < 8 {
				continue
			}
			out = append(out, releaseEntryRow{c: ontologyChunk{id: asStr(r[0]), parentID: asStr(r[1]), title: asStr(r[2]),
				position: asInt(r[3]), status: asStr(r[4])}, sha: asStr(r[5]), typ: asStr(r[6]), doc: asStr(r[7])})
		}
		if len(res.Rows) == 0 || (!res.Truncated && len(res.Rows) < schemeDocPageRows) {
			break
		}
		after = asStr(res.Rows[len(res.Rows)-1][0])
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].c.position != out[j].c.position {
			return out[i].c.position < out[j].c.position
		}
		return out[i].c.id < out[j].c.id
	})
	return out, nil
}

// notAnInstance reports whether the release shows chunk id to be something other than
// an instance entry: an entry of another kind, a section header or the root. An entry
// the reader did not place (under an uncopied proposal or an erased entry, past a
// partial read) is not shown to be anything, and reports false.
func (r *loadedRelease) notAnInstance(id string) bool {
	if it, ok := r.items[id]; ok {
		return it.kind != planKindInstance
	}
	return r.structural[id]
}

// diffItem is one in-force entry of a side, as compared.
type diffItem struct {
	kind  string
	state connector.OntologyEntryState
}

// derivedKeys are the declaration keys a diff reports on their own (name, status,
// meaning, parent) or that follow from another entry (a concept's scheme, path and tag
// from its ancestors' names; an instance's parent kind from its parent): left out of
// directives, so renaming a scheme is not a directive change of each of its concepts.
var derivedKeys = []string{"name", "entry_status", "meaning", "parent", "parent_kind", "chunk_id", "scheme", "path", "tag"}

// diffItems lists a read's in-force entries by chunk id, each with its declared state.
//
// A concept kept in a scheme document (RFC GM P1.5) carries that document in its
// directives (document), as its scheme entry does: a concept that comes into the read
// or leaves it with an @document added or dropped says which document it is in, and a
// concept moved between documents keeping its chunk is a directive change. Only the
// diff shows it; the content version hashes the declaration, which has no such key.
func diffItems(r OntologyRead, treeParent map[string]string) map[string]diffItem {
	items := ontologyContentItems(r, treeParent)
	conceptDoc := map[string]string{}
	for _, s := range r.Schemes {
		if s.Document == "" {
			continue
		}
		for _, c := range s.Concepts {
			conceptDoc[c.ChunkID] = s.Document
		}
	}
	out := make(map[string]diffItem, len(items))
	names := make(map[string]string, len(items))
	decl := make(map[string]map[string]json.RawMessage, len(items))
	for _, it := range items {
		m := map[string]json.RawMessage{}
		if b, err := json.Marshal(it.Entry); err == nil {
			_ = json.Unmarshal(b, &m)
		}
		decl[it.ChunkID] = m
		names[it.ChunkID] = rawJSONString(m["name"])
	}
	for _, it := range items {
		m := decl[it.ChunkID]
		st := connector.OntologyEntryState{Name: names[it.ChunkID], Parent: it.Parent, ParentName: names[it.Parent],
			Status: rawJSONString(m["entry_status"]), Meaning: rawJSONString(m["meaning"])}
		for _, k := range derivedKeys {
			delete(m, k)
		}
		if it.Kind == planKindGrammar {
			delete(m, "class") // the class it sits under: its parent
		}
		if doc := conceptDoc[it.ChunkID]; doc != "" && it.Kind == planKindConcept {
			m["document"], _ = json.Marshal(doc)
		}
		st.Directives, _ = json.Marshal(m) // a map's keys are written sorted
		out[it.ChunkID] = diffItem{kind: it.Kind, state: st}
	}
	return out
}

func rawJSONString(raw json.RawMessage) string {
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

// diffEntries compares two sides by chunk id. An entry in erased (redacted from either
// side's release by a subject erasure) is reported as erased, with no state: its text
// is gone from the release, so whether it changed cannot be told, and the side that
// still holds it must not show it.
func diffEntries(before, after map[string]diffItem, erased map[string]bool) []connector.OntologyEntryDiff {
	out := []connector.OntologyEntryDiff{}
	for id := range erased {
		// An erasure redacts instance entries only (release_erasure.go), so an entry
		// erased on both sides is an instance.
		kind := planKindInstance
		if b, ok := before[id]; ok {
			kind = b.kind
		}
		if a, ok := after[id]; ok {
			kind = a.kind
		}
		out = append(out, connector.OntologyEntryDiff{ChunkID: id, Kind: kind, Change: connector.OntologyDiffErased})
	}
	for id, b := range before {
		if erased[id] {
			continue
		}
		bs := b.state
		a, ok := after[id]
		if !ok {
			out = append(out, connector.OntologyEntryDiff{ChunkID: id, Kind: b.kind, Change: connector.OntologyDiffRemoved, Before: &bs})
			continue
		}
		as := a.state
		var changed []string
		if b.kind != a.kind {
			changed = append(changed, connector.OntologyDiffKind)
		}
		if bs.Name != as.Name {
			changed = append(changed, connector.OntologyDiffRenamed)
		}
		if bs.Parent != as.Parent {
			changed = append(changed, connector.OntologyDiffMoved)
		}
		if bs.Status != as.Status {
			changed = append(changed, connector.OntologyDiffStatus)
		}
		if bs.Meaning != as.Meaning {
			changed = append(changed, connector.OntologyDiffMeaning)
		}
		if string(bs.Directives) != string(as.Directives) {
			changed = append(changed, connector.OntologyDiffDirectives)
		}
		if len(changed) > 0 {
			out = append(out, connector.OntologyEntryDiff{ChunkID: id, Kind: a.kind, Change: connector.OntologyDiffChanged,
				Changed: changed, Before: &bs, After: &as})
		}
	}
	for id, a := range after {
		if _, ok := before[id]; !ok && !erased[id] {
			as := a.state
			out = append(out, connector.OntologyEntryDiff{ChunkID: id, Kind: a.kind, Change: connector.OntologyDiffAdded, After: &as})
		}
	}
	rank := map[string]int{planKindClass: 0, planKindGrammar: 1, planKindRelation: 2, planKindScheme: 3, planKindConcept: 4, planKindInstance: 5, planKindMeasure: 6, planKindLens: 7}
	name := func(e connector.OntologyEntryDiff) string {
		if e.After != nil {
			return e.After.Name
		}
		if e.Before != nil {
			return e.Before.Name
		}
		return ""
	}
	sort.Slice(out, func(i, j int) bool {
		if ri, rj := rank[out[i].Kind], rank[out[j].Kind]; ri != rj {
			return ri < rj
		}
		if ni, nj := name(out[i]), name(out[j]); ni != nj {
			return ni < nj
		}
		return out[i].ChunkID < out[j].ChunkID
	})
	return out
}
