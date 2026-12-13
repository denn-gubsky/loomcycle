package builtin

// pathtool_taxonomies.go — the read-only taxonomy mount of the tenant Path tree (RFC HU
// P2, decision D2): every scheme of the tenant's confirmed ontology appears at
// /taxonomies/<scheme>/<concept>/…/, its documents as entries naming the real document
// (the same id, never a copy), and the documents it arranges that no concept holds
// under /taxonomies/<scheme>/_unplaced/. So the walker and every Path-aware agent walk a
// taxonomy with the moves they already have, ls and resolve.
//
// COMPUTED ON READ. Nothing of the mount is a dirent: each answer is the ontology and
// the live placements at the time of the call (SchemeTree), so it is never out of date
// and has nothing to keep in step. Writes in it are refused (read_only_mount), at the
// dirent chokepoint as well as here, so no tool can file a real name there that the
// mount would hide.
//
// NAMES. Path segments are [A-Za-z0-9._-], a concept's name is free text, so a folder is
// named from the concept's tag segment cut to those characters, and two siblings that
// come out alike (or a name that comes out empty) both carry their chunk id's first
// eight characters after an underscore. A folder's name never holds a dot and never
// starts with an underscore, so it can meet neither _unplaced nor a document's name. A
// document's name is its own Path name's last segment (else its title, cut the same
// way) and, after a dot, its id's first twelve characters: unique within a folder, and
// the prefix a name is resolved by in one read.
//
// /taxonomies ITSELF is not part of the mount: a name there that starts with a dot is
// an ordinary name (RFC HU D3 keeps the studio's drafts at /taxonomies/.drafts/), every
// other name below it is the mount's.

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const (
	// taxonomiesPath is the mount's directory in the tenant Path tree.
	taxonomiesPath = "/taxonomies"
	// taxonomyUnplacedName is a scheme's unplaced folder in the mount (SchemeTree's
	// "(unplaced)", whose parentheses a Path segment cannot hold).
	taxonomyUnplacedName = "_unplaced"
	// taxonomyResolveWindow is how many documents a name's resolution reads from its id
	// prefix on: ids sharing twelve leading characters are the only ones it can meet.
	taxonomyResolveWindow = 20
)

// PathTaxonomySource is what the mount asks of the Document tool.
type PathTaxonomySource interface {
	TaxonomySchemes(ctx context.Context) ([]TaxonomyMountScheme, error)
	SchemeTree(ctx context.Context, req SchemeTreeRequest) (SchemeTree, error)
}

// pathTaxonomy is what a mount entry says of itself beside its name.
type pathTaxonomy struct {
	Scheme        string `json:"scheme,omitempty"`
	ChunkID       string `json:"chunk_id,omitempty"`
	Tag           string `json:"tag,omitempty"`
	Name          string `json:"name,omitempty"`
	Members       *int   `json:"members,omitempty"`
	DirectMembers *int   `json:"direct_members,omitempty"`
	Retired       bool   `json:"retired,omitempty"`
	// A document's: its title and class, its own Path name, how it is placed on the
	// folder's concept, and the other concepts of the scheme it is placed on.
	Title     string               `json:"title,omitempty"`
	Type      string               `json:"type,omitempty"`
	Path      string               `json:"path,omitempty"`
	Placement *SchemeTreePlacement `json:"placement,omitempty"`
	Also      []string             `json:"also,omitempty"`
}

// inTaxonomyMount reports whether canonical lies in the mount: below /taxonomies, under
// a name that does not start with a dot.
func inTaxonomyMount(canonical string) bool {
	rest, ok := strings.CutPrefix(canonical, taxonomiesPath+"/")
	return ok && rest != "" && rest[0] != '.'
}

// taxonomyMountWriteErr is the chokepoint's refusal of a dirent write at or in the
// mount, in the tenant scope: the mount itself and every name the mount owns.
func taxonomyMountWriteErr(scope string, canonical ...string) error {
	if scope != "tenant" {
		return nil
	}
	for _, c := range canonical {
		if c == taxonomiesPath || inTaxonomyMount(c) {
			return &reservedNameError{name: c, why: "read_only_mount: " + taxonomiesPath +
				" is the taxonomy mount, computed from the ontology's schemes and placements; nothing may be named, moved or removed in it " +
				"(names starting with a dot directly under it, such as " + taxonomiesPath + "/.drafts, are ordinary)"}
		}
	}
	return nil
}

// taxonomyMountRefusal is Path's own answer to a write in the mount.
func taxonomyMountRefusal(op, scope string, canonical ...string) *tools.Result {
	if err := taxonomyMountWriteErr(scope, canonical...); err != nil {
		r := errBusiness(op+": "+err.Error(), "Change the placements or the scheme instead (the ontology tool, or the Ontology page); choose another path to name a document.")
		return &r
	}
	return nil
}

// mountSegment cuts s to a folder name: lower-case letters, digits, '-' and '_', runs
// of anything else one '-', no '-' or '_' at either end, at most 48 bytes.
func mountSegment(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
			dash = false
		default:
			if !dash {
				b.WriteByte('-')
				dash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-_")
	if len(out) > 48 {
		out = strings.TrimRight(out[:48], "-_")
	}
	return out
}

// uniqueMountNames names siblings from bases, giving each base that comes out empty or
// that two siblings share the first eight characters of its id.
func uniqueMountNames(bases, ids []string) []string {
	seen := map[string]int{}
	for _, b := range bases {
		seen[b]++
	}
	out := make([]string, len(bases))
	for i, b := range bases {
		out[i] = b
		if b == "" || seen[b] > 1 {
			id := ids[i]
			if len(id) > 8 {
				id = id[:8]
			}
			if b == "" {
				b = "concept"
			}
			out[i] = b + "_" + mountSegment(id)
		}
	}
	return out
}

// mountSchemeNames names the schemes' folders, index-aligned.
func mountSchemeNames(schemes []TaxonomyMountScheme) []string {
	bases, ids := make([]string, len(schemes)), make([]string, len(schemes))
	for i, s := range schemes {
		bases[i], ids[i] = mountSegment(s.Name), s.ChunkID
	}
	return uniqueMountNames(bases, ids)
}

// mountChild is one concept folder below a node.
type mountChild struct {
	name    string
	concept *TaxonomyMountConcept
}

// mountChildren lists the concepts directly below the concept at parent (nil: the
// scheme's top), named, in the scheme's order.
func mountChildren(s *TaxonomyMountScheme, parent []string) []mountChild {
	var kids []mountChild
	var bases, ids []string
	for i := range s.Concepts {
		c := &s.Concepts[i]
		if len(c.Path) != len(parent)+1 || !pathUnder(c.Path, parent) {
			continue
		}
		base := c.Tag
		if j := strings.LastIndexByte(base, '/'); j >= 0 {
			base = base[j+1:]
		}
		if base == "" {
			base = c.Name
		}
		kids = append(kids, mountChild{concept: c})
		bases, ids = append(bases, mountSegment(base)), append(ids, c.ChunkID)
	}
	for i, n := range uniqueMountNames(bases, ids) {
		kids[i].name = n
	}
	return kids
}

// mountDocumentName names a document in a mount folder: its own Path name's last
// segment, else its title cut to a folder name, then a dot and the id's first twelve
// characters.
func mountDocumentName(row SchemeTreeDocument) string {
	stem := ""
	if i := strings.LastIndexByte(row.Path, '/'); i >= 0 {
		stem = row.Path[i+1:]
	}
	if stem == "" {
		stem = mountSegment(row.Title)
	}
	if len(stem) > 48 {
		stem = stem[:48]
	}
	if stem == "" {
		stem = "document"
	}
	id := row.DocumentID
	if len(id) > 12 {
		id = id[:12]
	}
	return stem + "." + id
}

// mountNode is a folder of the mount (or, with doc set, a document in one).
type mountNode struct {
	scheme   *TaxonomyMountScheme
	concept  *TaxonomyMountConcept // nil at the scheme's top and in _unplaced
	unplaced bool
	doc      *SchemeTreeDocument
}

// treeNode is the node as SchemeTree takes it.
func (n mountNode) treeNode() string {
	switch {
	case n.unplaced:
		return SchemeTreeUnplaced
	case n.concept != nil:
		return n.concept.ChunkID
	}
	return ""
}

// info is what the node's own entry says of it.
func (n mountNode) info() *pathTaxonomy {
	t := &pathTaxonomy{Scheme: n.scheme.Name}
	switch {
	case n.doc != nil:
		t.Title, t.Type, t.Path, t.Placement, t.Also = n.doc.Title, n.doc.Type, n.doc.Path, n.doc.Placement, n.doc.Also
	case n.unplaced:
		t.Name = SchemeTreeUnplaced
	case n.concept != nil:
		t.ChunkID, t.Tag, t.Name, t.Retired = n.concept.ChunkID, n.concept.Tag, n.concept.Name, n.concept.Retired
	default:
		t.ChunkID, t.Name, t.Retired = n.scheme.ChunkID, n.scheme.Name, n.scheme.Retired
	}
	return t
}

// errNoMountPath is a mount path that names nothing.
var errNoMountPath = errors.New("no such path")

// taxonomySchemes is the mount's schemes for ctx, nil where there is no mount.
func (p *Path) taxonomySchemes(ctx context.Context) ([]TaxonomyMountScheme, error) {
	if p.Taxonomies == nil {
		return nil, nil
	}
	return p.Taxonomies.TaxonomySchemes(ctx)
}

// resolveMount walks a path in the mount to the folder or document it names.
func (p *Path) resolveMount(ctx context.Context, canonical string) (mountNode, error) {
	schemes, err := p.taxonomySchemes(ctx)
	if err != nil {
		return mountNode{}, err
	}
	segs := strings.Split(strings.TrimPrefix(canonical, taxonomiesPath+"/"), "/")
	var n mountNode
	for i, name := range mountSchemeNames(schemes) {
		if name == segs[0] {
			n = mountNode{scheme: &schemes[i]}
			break
		}
	}
	if n.scheme == nil {
		return mountNode{}, errNoMountPath
	}
	for i, seg := range segs[1:] {
		last := i == len(segs)-2
		if n.doc != nil {
			return mountNode{}, errNoMountPath
		}
		if !n.unplaced && n.concept == nil && seg == taxonomyUnplacedName {
			n.unplaced = true
			continue
		}
		if !n.unplaced {
			var parent []string
			if n.concept != nil {
				parent = n.concept.Path
			}
			found := false
			for _, k := range mountChildren(n.scheme, parent) {
				if k.name == seg {
					n.concept, found = k.concept, true
					break
				}
			}
			if found {
				continue
			}
		}
		if !last {
			return mountNode{}, errNoMountPath
		}
		doc, err := p.mountDocument(ctx, n, seg)
		if err != nil {
			return mountNode{}, err
		}
		n.doc = doc
	}
	return n, nil
}

// mountDocument finds the document named name in folder n, reading the folder from the
// id prefix the name ends in.
func (p *Path) mountDocument(ctx context.Context, n mountNode, name string) (*SchemeTreeDocument, error) {
	i := strings.LastIndexByte(name, '.')
	if i < 0 || i == len(name)-1 || (n.concept == nil && !n.unplaced) {
		return nil, errNoMountPath
	}
	tree, err := p.Taxonomies.SchemeTree(ctx, SchemeTreeRequest{Scheme: n.scheme.Name, Node: n.treeNode(),
		From: name[i+1:], Limit: taxonomyResolveWindow})
	if err != nil {
		return nil, err
	}
	for j := range tree.Documents {
		if mountDocumentName(tree.Documents[j]) == name {
			return &tree.Documents[j], nil
		}
	}
	return nil, errNoMountPath
}

// mountFailure answers a mount read that failed: a path naming nothing reads as any
// missing path does, a refusal of the tree read as what it is.
func mountFailure(op, canonical string, err error) tools.Result {
	switch {
	case errors.Is(err, errNoMountPath), errors.Is(err, ErrSchemeNotInForce), errors.Is(err, ErrSchemeTreeNodeNotFound):
		return errNotFound("no such path: "+canonical, "List the parent directory with op=ls to find the right path.")
	case errors.Is(err, ErrSchemeTreeForbidden):
		return errPermission(op+": the taxonomy mount reads the tenant ontology and its documents: "+err.Error(),
			"Ask an operator for read on the tenant ontology, or browse the folders instead.")
	case errors.Is(err, ErrSchemeReadPartial):
		return errTransient(op+": the tenant ontology could not be read completely", "Retry the call.")
	}
	return errFrom(op+": "+err.Error(), err)
}

// mountEntry is the entry naming node n at full path.
func mountEntry(n mountNode, name, full string) pathEntry {
	e := pathEntry{Name: name, Kind: "directory", FullPath: full, Taxonomy: n.info()}
	if n.doc != nil {
		e.Kind = "document"
		e.ResourceRef, _ = json.Marshal(map[string]any{"document_id": n.doc.DocumentID})
	}
	return e
}

// resolveInMount answers resolve and stat for a path in the mount.
func (p *Path) resolveInMount(ctx context.Context, op, scope, scopeID, canonical string) (tools.Result, error) {
	n, err := p.resolveMount(ctx, canonical)
	if err != nil {
		return mountFailure(op, canonical, err), nil
	}
	_, name, _ := splitPath(canonical)
	e := mountEntry(n, name, canonical)
	if r := newPathACL(ctx, scope, scopeID).allows(ctx, op, e.Kind, canonical, e.ResourceRef, "read"); r != nil {
		return *r, nil
	}
	if op == "stat" {
		return jsonResult(map[string]any{"full_path": canonical, "name": name, "kind": e.Kind, "scope": scope,
			"resource_ref": e.ResourceRef, "taxonomy": e.Taxonomy, "mount": "taxonomies"})
	}
	return jsonResult(e)
}

// lsInMount lists one folder of the mount: on the first page its concept folders (and,
// at a scheme's top, _unplaced) by name, then a page of its documents in id order.
func (p *Path) lsInMount(ctx context.Context, scope, scopeID, canonical string, in pathInput) (tools.Result, error) {
	if in.Recursive {
		return errValidation("ls: the taxonomy mount lists one level at a time; recursive is not taken under "+taxonomiesPath,
			"List the folder without recursive, and each folder below it in turn."), nil
	}
	if in.filtering() {
		return errValidation("ls: name_contains, type and status are not taken in the taxonomy mount",
			"Drop the filters; each document entry carries its title and type under taxonomy."), nil
	}
	after := ""
	if in.Cursor != "" {
		c, err := decodeLsCursor(in.Cursor)
		if err != nil || !strings.HasPrefix(c, "taxonomy:") {
			return errValidation("ls: cursor is not a value this listing issued — pass back the next_cursor from the previous response", ""), nil
		}
		after = strings.TrimPrefix(c, "taxonomy:")
	}
	n, err := p.resolveMount(ctx, canonical)
	if err != nil {
		return mountFailure("ls", canonical, err), nil
	}
	out := map[string]any{"path": canonical, "mount": "taxonomies"}
	if n.doc != nil {
		// A document has nothing below it in the mount.
		out["entries"] = []pathEntry{}
		return jsonResult(out)
	}

	var dirs []pathEntry
	if in.Cursor == "" && !n.unplaced && (in.KindFilter == "" || in.KindFilter == "directory") {
		var parent []string
		if n.concept != nil {
			parent = n.concept.Path
		}
		for _, k := range mountChildren(n.scheme, parent) {
			kn := n
			kn.concept = k.concept
			dirs = append(dirs, mountEntry(kn, k.name, canonical+"/"+k.name))
		}
		if n.concept == nil {
			dirs = append(dirs, mountEntry(mountNode{scheme: n.scheme, unplaced: true}, taxonomyUnplacedName, canonical+"/"+taxonomyUnplacedName))
		}
		sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
	}
	limit := in.Limit
	if limit <= 0 {
		limit = lsDefaultLimit
	}
	limit = min(limit, schemeTreeMaxLimit)
	docLimit := limit - len(dirs)
	wantDocs := (n.concept != nil || n.unplaced) && (in.KindFilter == "" || in.KindFilter == "document")

	// One tree read gives the folders' counts and the page of documents.
	treeLimit := max(docLimit, 1)
	tree, err := p.Taxonomies.SchemeTree(ctx, SchemeTreeRequest{Scheme: n.scheme.Name, Node: n.treeNode(), After: after, Limit: treeLimit})
	if err != nil {
		return mountFailure("ls", canonical, err), nil
	}
	counts := map[string]SchemeTreeNode{}
	for _, c := range tree.Children {
		counts[c.ChunkID] = c
	}
	for i := range dirs {
		t := dirs[i].Taxonomy
		var members, direct int
		switch {
		case t.Name == SchemeTreeUnplaced && t.ChunkID == "":
			members, direct = tree.Scheme.Unplaced, tree.Scheme.Unplaced
		default:
			c := counts[t.ChunkID]
			members, direct = c.Members, c.DirectMembers
		}
		t.Members, t.DirectMembers = &members, &direct
		if in.WithCounts {
			m := members
			dirs[i].Documents = &m
		}
	}
	entries := dirs
	more, nextAfter := false, ""
	if wantDocs {
		switch {
		case docLimit > 0:
			for j := range tree.Documents {
				row := tree.Documents[j]
				name := mountDocumentName(row)
				dn := n
				dn.doc = &row
				entries = append(entries, mountEntry(dn, name, canonical+"/"+name))
			}
			more, nextAfter = tree.NextCursor != "", tree.NextCursor
		case len(tree.Documents) > 0:
			// The folders filled the page: the documents start on the next one.
			more = true
		}
	}
	entries = newPathACL(ctx, scope, scopeID).filter(ctx, entries)
	if decorate := p.summarize(ctx, scope, in); decorate != nil {
		decorate(entries)
	}
	if entries == nil {
		entries = []pathEntry{}
	}
	out["entries"] = entries
	if more {
		out["truncated"] = true
		out["next_cursor"] = encodeLsCursor("taxonomy:" + nextAfter)
	}
	return jsonResult(out)
}

// mountTopEntries adds the mount's names to a one-level listing of the tenant tree:
// at the root, a /taxonomies folder when there is any scheme to show and no name holds
// it; in /taxonomies, a folder per scheme in place of any name the mount owns.
func (p *Path) mountTopEntries(ctx context.Context, canonical string, entries []pathEntry, in pathInput) ([]pathEntry, error) {
	if canonical != "/" && canonical != taxonomiesPath {
		return entries, nil
	}
	schemes, err := p.taxonomySchemes(ctx)
	if errors.Is(err, ErrSchemeTreeForbidden) {
		// A listing is a search: what the caller may not read is absent.
		schemes, err = nil, nil
	}
	if err != nil {
		return nil, err
	}
	if canonical == "/" {
		if len(schemes) == 0 || (in.KindFilter != "" && in.KindFilter != "directory") {
			return entries, nil
		}
		for _, e := range entries {
			if e.Name == "taxonomies" {
				return entries, nil
			}
		}
		return append(entries, pathEntry{Name: "taxonomies", Kind: "directory", FullPath: taxonomiesPath,
			Taxonomy: &pathTaxonomy{}}), nil
	}
	kept := entries[:0]
	for _, e := range entries {
		if !inTaxonomyMount(e.FullPath) {
			kept = append(kept, e)
		}
	}
	if in.KindFilter != "" && in.KindFilter != "directory" {
		return kept, nil
	}
	for i, name := range mountSchemeNames(schemes) {
		e := mountEntry(mountNode{scheme: &schemes[i]}, name, taxonomiesPath+"/"+name)
		if in.WithCounts && p.Taxonomies != nil {
			top, err := p.Taxonomies.SchemeTree(ctx, SchemeTreeRequest{Scheme: schemes[i].Name, Limit: 1})
			if err == nil {
				m := top.Scheme.Members
				e.Taxonomy.Members = &m
			}
		}
		kept = append(kept, e)
	}
	return kept, nil
}

// mountShown reports whether /taxonomies is listed for ctx: there is a scheme the
// caller may read.
func (p *Path) mountShown(ctx context.Context) bool {
	schemes, err := p.taxonomySchemes(ctx)
	return err == nil && len(schemes) > 0
}
