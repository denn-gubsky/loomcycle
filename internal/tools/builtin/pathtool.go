package builtin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// Path is the RFC AL Path-tree tool: a Unix-like VFS over the dirents
// substrate, addressing Documents / Volume mounts / Memory entries by
// human-readable, tenant-rooted, scope-aware paths. Resources keep their
// native ids; a dirent is just the name (Linux inode/dirent separation).
//
// Gated by tools:[Path]. Tenant + scope isolation is enforced at the
// store boundary — every op scopes by (tenant, scope, scope_id), and a crafted
// path can't escape its tree because normalizePath rejects "..". A dirent is a
// NAME, not an authority grant: resolving one returns a resource_ref, but
// using the resource still goes through that resource's own tool + gates.
type Path struct {
	Store store.Store
	// Identities, when set, records which document holds each tenant-wide role
	// before an operator renames or removes a reserved name (RFC FY Part C), so the
	// rename cannot lose track of the tenant ontology. Nil in a deployment without
	// SQL Memory, where there are no documents to lose track of.
	Identities TenantIdentityRecorder
	// Annotations, when set, answers ls with_summary from the documents'
	// annotations. Nil in a deployment without SQL Memory.
	Annotations PathAnnotations
	// Documents, when set, answers ls with_counts and the listing filters from
	// the documents' metadata (RFC HA). Nil, or a scope whose documents cannot
	// be queried, leaves counts out and refuses the filters.
	Documents PathDocumentSource
	// Taxonomies, when set, serves the read-only taxonomy mount /taxonomies of the
	// tenant tree (RFC HU P2). Nil in a deployment without SQL Memory: no mount.
	Taxonomies PathTaxonomySource
	// listingBudget overrides lsListingBudget when positive (tests only).
	listingBudget int
}

// PathAnnotations is what ls asks of the Document tool for with_summary: the
// summary of each listed entry, keyed by full path.
type PathAnnotations interface {
	PathEntrySummaries(ctx context.Context, scope string, entries []PathSummaryEntry, summaryChars int) map[string]PathEntrySummary
}

// PathSummaryEntry is one listed entry ls asks a summary for.
type PathSummaryEntry struct {
	FullPath    string
	Kind        string
	DocumentID  string
	HasChildren bool
}

// PathEntrySummary is what an entry gains: its own summary, and for a document
// that also has names below it, the folder's.
type PathEntrySummary struct {
	Summary       map[string]any
	FolderSummary map[string]any
}

func (p *Path) Name() string { return "Path" }

// UsageHint implements tools.HintedTool — surfaced by Context op=guide.
func (p *Path) UsageHint() string {
	return "Paths are absolute; segments are [A-Za-z0-9._-] with no '..'. Directories are implicit — mkdir is only needed to keep an EMPTY one."
}

func (p *Path) Description() string {
	return "A Unix-like NAMING layer over your Memory, Volumes and Documents — it addresses resources by human-readable path (e.g. /docs/launch) instead of by id. " +
		"Ops: resolve (path to the thing it names), ls, stat, mkdir, mv, rm. " +
		"Takes `op` and `path`; paths are scoped (agent / user / tenant, default agent) and tenant-isolated, segments are [a-zA-Z0-9._-] and \"..\" is refused. " +
		"Use this to BROWSE or reorganise — to see what exists under /docs, or to rename something without touching its content. " +
		"Do NOT use it to read or write the content behind a name: resolve the path, then use the Document tool for a document, Memory for a memory entry, or Read/Write for a file on a volume. " +
		"`rm` removes the NAME, not the thing it points at, so a document unlinked from the tree still exists and is still reachable by id. " +
		"In the tenant scope /taxonomies is a read-only mount: each taxonomy of the ontology as folders of its concepts, holding the documents placed on them; walk it with ls and resolve like any folder. " +
		"When you mention a document in your answer, link it as [title](loom:doc/<document_id>) with the document_id this tool resolved, adding ?scope=tenant or ?scope=agent when it is not in the user scope (help topic Document/citing)."
}

// pathInputSchema is a package const so the LoomCycle MCP server can source
// the wrapper's advertised inputSchema verbatim (via MCPWrapperInputSchema)
// rather than restating it — the same pattern as memoryInputSchema.
const pathInputSchema = `{
	"type": "object",
	"properties": {
		"op":            {"type": "string", "enum": ["resolve","ls","stat","mkdir","mv","rm"], "description": "The operation."},
		"path":          {"type": "string", "description": "Absolute path, e.g. /docs/launch. Segments are [a-zA-Z0-9._-]; no \"..\"."},
		"to":            {"type": "string", "description": "Destination path (mv only)."},
		"scope":         {"type": "string", "enum": ["agent","user","tenant"], "description": "Which tree (default agent). user requires a user_id on the run; tenant is shared across the tenant and needs the agent to hold tenant in both memory_scopes and sql_scopes."},
		"recursive":     {"type": "boolean", "description": "ls: list all descendants. rm: required to remove a path that has descendants."},
		"kind_filter":   {"type": "string", "description": "ls: only entries of this kind (document/volume_mount/memory_entry/directory)."},
		"limit":         {"type": "integer", "minimum": 1, "description": "ls: maximum entries to return (default 500, max 5000). A truncated listing reports truncated:true and a next_cursor — pass that back as the cursor field to continue. Subject-homed facts make a directory as large as the tenant's entity count, so a listing has to be pageable rather than whole."},
		"cursor":        {"type": "string", "description": "ls: continue a truncated listing — pass the next_cursor from the previous response. Opaque: its encoding is not part of the contract, so do not construct one."},
		"resource_too":  {"type": "boolean", "description": "rm: also delete the backing resource. NOT supported in v1 (dirent-only removal)."},
		"with_summary":  {"type": "boolean", "description": "ls (tenant scope): add each entry's annotation as summary — a document's {brief, stale?}, a folder's {brief, abstract, stale?} from its _annotation document. An entry with none has no summary."},
		"summary_chars": {"type": "integer", "description": "ls with_summary: the most abstract characters the page carries (default 2000, at most 8000)."},
		"with_counts":   {"type": "boolean", "description": "ls (one level): add documents to each directory entry, and to a document entry with names below it — how many documents you may read are named at or under it, each once, not counting the entry's own document. Exact up to 10000; above that documents is 10000 with documents_capped:true. With a filter, how many match. Absent where the scope's documents cannot be counted."},
		"name_contains": {"type": "string", "description": "ls (one level): keep only the entries with a matching document at or under them — one whose Path name or title contains this text, ignoring case (% and _ are literal). A folder's own name is not matched. The answer echoes the filters it applied as filters."},
		"type":          {"type": "string", "description": "ls (one level): filter as name_contains does, by the document's type, including its subtypes."},
		"status":        {"type": "string", "description": "ls (one level): filter as name_contains does, by the document's exact status."}
	},
	"required": ["op"]
}`

func (p *Path) InputSchema() json.RawMessage { return json.RawMessage(pathInputSchema) }

type pathInput struct {
	Op           string `json:"op"`
	Path         string `json:"path"`
	To           string `json:"to"`
	Scope        string `json:"scope"`
	Recursive    bool   `json:"recursive"`
	KindFilter   string `json:"kind_filter"`
	ResourceToo  bool   `json:"resource_too"`
	Limit        int    `json:"limit"`
	Cursor       string `json:"cursor"`
	WithSummary  bool   `json:"with_summary"`
	SummaryChars int    `json:"summary_chars"`
	// RFC HA: ls counts and filters (pathtool_listing.go).
	WithCounts   bool   `json:"with_counts"`
	NameContains string `json:"name_contains"`
	Type         string `json:"type"`
	Status       string `json:"status"`
}

func (p *Path) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	if p.Store == nil {
		return errBusiness("Path tool: not configured (no Store backend)", "This deployment has no Path store; do not retry."), nil
	}
	var in pathInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return errValidation("invalid input JSON: "+err.Error(), "Send the input as a JSON object matching the tool schema."), nil
	}
	// A read mode holds here too, for a call that does not come through the
	// run's dispatcher (see documentModeRefusal).
	if refused := pathModeRefusal(ctx, in.Op); refused != nil {
		return *refused, nil
	}
	tenantID, scope, scopeID, err := p.resolveScope(ctx, in.Scope)
	if err != nil {
		return pathScopeFailure(ctx, in.Scope, err), nil
	}

	switch in.Op {
	case "resolve":
		return p.resolve(ctx, tenantID, scope, scopeID, in)
	case "ls":
		return p.ls(ctx, tenantID, scope, scopeID, in)
	case "stat":
		return p.stat(ctx, tenantID, scope, scopeID, in)
	case "mkdir":
		return p.mkdir(ctx, tenantID, scope, scopeID, in)
	case "mv":
		return p.mv(ctx, tenantID, scope, scopeID, in)
	case "rm":
		return p.rm(ctx, tenantID, scope, scopeID, in)
	case "":
		return errValidation("missing required field: op", "Pass `op`: one of resolve, ls, stat, mkdir, mv, rm."), nil
	default:
		return errValidation(fmt.Sprintf("unknown op %q (must be one of: resolve, ls, stat, mkdir, mv, rm)", in.Op), ""), nil
	}
}

// resolveScope derives the authoritative (tenant, scope, scope_id) from the run
// identity — never the wire (mirrors Memory.resolveScope). scope defaults to
// agent. tenant_id is always the principal's tenant (the isolation axis).
func (p *Path) resolveScope(ctx context.Context, requested string) (tenantID, scope, scopeID string, err error) {
	tenantID = tools.RunIdentity(ctx).TenantID
	if requested == "" {
		requested = "agent"
	}
	// RFC BX P2b: an isolated member (substrate:user) may name only its own
	// user/agent-scoped Path entries — refuse the tenant-shared scope. Server-
	// derived from the run's Isolated bit; a non-isolated run is unaffected.
	if err := tools.ConfineIsolatedScope(ctx, store.MemoryScope(requested)); err != nil {
		return "", "", "", err
	}
	switch requested {
	case "agent":
		name := tools.AgentName(ctx)
		if name == "" {
			return "", "", "", fmt.Errorf("Path: scope=agent requires a yaml-declared agent (no agent name on the run)")
		}
		return tenantID, "agent", name, nil
	case "user":
		uid := tools.RunIdentity(ctx).UserID
		if uid == "" {
			return "", "", "", fmt.Errorf("Path: scope=user requires a user_id on the run (caller must supply user_id)")
		}
		return tenantID, "user", uid, nil
	case "tenant":
		// GATED like Document's tenant scope (RFC FY Part C): a tenant name is shared
		// by every user and agent in the tenant, and renaming one re-points what they
		// all resolve. Ungated, an agent holding only tools:[Path] could unname any
		// tenant document. The same two grants a tenant document needs open it.
		if missing := missingTenantGrants(ctx); missing != "" {
			return "", "", "", fmt.Errorf("Path: scope=tenant is not granted to this agent — a tenant path is "+
				"shared by every user and agent in the tenant, so the operator must opt in. Missing on the agent: %s", missing)
		}
		return tenantID, "tenant", "", nil
	default:
		return "", "", "", fmt.Errorf("Path: unknown scope %q (agent | user | tenant)", requested)
	}
}

// missingTenantGrants names the tenant grants ctx's policy lacks, "" when it holds
// both — the same pair Document's tenant scope requires, so one rule opens the whole
// tenant scope whichever tool an operator reasons about.
func missingTenantGrants(ctx context.Context) string {
	missing := make([]string, 0, 2)
	if !contains(tools.PolicyOf(ctx).Memory.AllowedScopes, "tenant") {
		missing = append(missing, "memory_scopes: [tenant]")
	}
	if !contains(tools.PolicyOf(ctx).SqlMem.AllowedScopes, "tenant") {
		missing = append(missing, "sql_scopes: [tenant]")
	}
	return strings.Join(missing, " and ")
}

// pathScopeFailure classifies a resolveScope refusal. Its reasons differ in
// kind: an isolated user's own grant (permission), a scope this run cannot key
// (no agent name / no user_id — state of the run, not the call), or a scope
// name that does not exist (validation). The re-check mirrors resolveScope's
// own order and reads only the run's identity, so it cannot disagree with the
// refusal it classifies, and no answer depends on whether any entry exists.
func pathScopeFailure(ctx context.Context, requested string, err error) tools.Result {
	if requested == "" {
		requested = "agent"
	}
	switch {
	case tools.ConfineIsolatedScope(ctx, store.MemoryScope(requested)) != nil:
		return errPermission(err.Error(), "Use scope=user or scope=agent; this run may not address the shared tenant scope.")
	case requested == "tenant" && missingTenantGrants(ctx) != "":
		return errPermission(err.Error(), "Use scope=user or scope=agent, or ask an operator to grant the tenant scope.")
	case requested == "agent":
		return errBusiness(err.Error(), "Use scope=user or scope=tenant instead.")
	case requested == "user":
		return errBusiness(err.Error(), "Use scope=agent or scope=tenant instead.")
	default:
		return errValidation(err.Error(), "")
	}
}

type pathEntry struct {
	Name        string          `json:"name"`
	Kind        string          `json:"kind"`
	FullPath    string          `json:"full_path"`
	ResourceRef json.RawMessage `json:"resource_ref,omitempty"`
	// HasChildren marks a non-directory entry (a document, memory entry or
	// volume mount) that also has names beneath it. One-level ls emits one
	// entry per name, so the implicit directory of the same name is dropped
	// and this flag is the only trace of the subtree. Set only when a
	// descendant survives the caller's read filter, so it never reveals that
	// hidden names exist.
	HasChildren bool `json:"has_children,omitempty"`
	// Summary / FolderSummary are the entry's annotation (ls with_summary).
	Summary       map[string]any `json:"summary,omitempty"`
	FolderSummary map[string]any `json:"folder_summary,omitempty"`
	// Documents is the count under the entry (ls with_counts): a pointer, so a
	// folder holding nothing readable says 0 while an entry with no count says
	// nothing. DocumentsCapped marks it as the cap, not the exact number.
	Documents       *int `json:"documents,omitempty"`
	DocumentsCapped bool `json:"documents_capped,omitempty"`
	// Matched marks, in a filtered listing, a document entry that matches the
	// filters itself; one kept only for what is below it does not carry it.
	Matched bool `json:"matched,omitempty"`
	// Taxonomy marks an entry of the taxonomy mount (RFC HU P2): the scheme, concept
	// or document it stands for.
	Taxonomy *pathTaxonomy `json:"taxonomy,omitempty"`
}

func (p *Path) resolve(ctx context.Context, tenantID, scope, scopeID string, in pathInput) (tools.Result, error) {
	canonical, err := normalizePath(in.Path)
	if err != nil {
		return errValidation(err.Error(), "Pass an absolute path such as /notes/today, with segments of letters, digits, . _ -."), nil
	}
	parent, name, isRoot := splitPath(canonical)
	if isRoot {
		return jsonResult(map[string]any{"kind": "directory", "full_path": "/"})
	}
	if scope == "tenant" && inTaxonomyMount(canonical) {
		return p.resolveInMount(ctx, "resolve", scope, scopeID, canonical)
	}
	row, err := p.Store.DirentGet(ctx, tenantID, scope, scopeID, parent, name)
	if err != nil {
		var nf *store.ErrNotFound
		if asNotFound(err, &nf) {
			if scope == "tenant" && canonical == taxonomiesPath && p.mountShown(ctx) {
				return jsonResult(map[string]any{"kind": "directory", "full_path": canonical, "mount": "taxonomies"})
			}
			return errNotFound("no such path: "+canonical, "List the parent directory with op=ls to find the right path."), nil
		}
		return errFrom("resolve: "+err.Error(), err), nil
	}
	if r := newPathACL(ctx, scope, scopeID).allows(ctx, "resolve", row.Kind, canonical, row.ResourceRef, "read"); r != nil {
		return *r, nil
	}
	return jsonResult(pathEntry{Name: name, Kind: row.Kind, FullPath: canonical, ResourceRef: row.ResourceRef})
}

func (p *Path) ls(ctx context.Context, tenantID, scope, scopeID string, in pathInput) (tools.Result, error) {
	canonical, err := normalizePath(in.Path)
	if err != nil {
		return errValidation(err.Error(), "Pass an absolute path such as /notes/today, with segments of letters, digits, . _ -."), nil
	}
	prefix := dirPrefix(canonical)
	if r := validateListing(in); r != nil {
		return *r, nil
	}
	if scope == "tenant" && inTaxonomyMount(canonical) {
		return p.lsInMount(ctx, scope, scopeID, canonical, in)
	}

	// Recursive ls returns every descendant dirent, flat (full paths).
	if in.Recursive {
		rows, err := p.Store.DirentListUnder(ctx, tenantID, scope, scopeID, prefix)
		if err != nil {
			return errFrom("ls: "+err.Error(), err), nil
		}
		entries := make([]pathEntry, 0, len(rows))
		for _, r := range rows {
			if in.KindFilter != "" && r.Kind != in.KindFilter {
				continue
			}
			// A name in the taxonomy mount is hidden by it; the mount itself is listed
			// one level at a time.
			if scope == "tenant" && inTaxonomyMount(r.ParentPath+r.Name) {
				continue
			}
			entries = append(entries, pathEntry{Name: r.Name, Kind: r.Kind, FullPath: r.ParentPath + r.Name, ResourceRef: r.ResourceRef})
		}
		// A recursive listing is flat, so FULL PATH is its identity — names repeat
		// across directories. Sorting here is not cosmetic: it is what makes the
		// cursor a stable position rather than a bet on the store's row order.
		entries = newPathACL(ctx, scope, scopeID).filter(ctx, entries)
		sort.Slice(entries, func(i, j int) bool { return entries[i].FullPath < entries[j].FullPath })
		return lsPage(canonical, entries, in, func(e pathEntry) string { return e.FullPath }, p.summarize(ctx, scope, in))
	}

	// One-level ls. Directories are IMPLICIT (S3-style, RFC AL): a document at
	// /a/b/c writes a dirent under parent_path=/a/b/ but no row for /a or /a/b.
	// A plain DirentList (exact parent match) would therefore return only the
	// explicit direct children (leaves + mkdir'd dirs) and hide the /a/b
	// "folder" that clearly exists. So scan the subtree once and synthesize the
	// immediate child directories from descendants' parent paths. (Path segments
	// are ASCII per pathSegmentRe, so byte-index splitting is safe; ls is an
	// operator/agent op over a per-scope tree, not a run hot-path.)
	rows, err := p.Store.DirentListUnder(ctx, tenantID, scope, scopeID, prefix)
	if err != nil {
		return errFrom("ls: "+err.Error(), err), nil
	}
	entries := make([]pathEntry, 0, len(rows))
	seen := make(map[string]bool)                  // explicit direct-child names (leaf or dir)
	implicit := make(map[string][]store.DirentRow) // synthesized child-directory name -> its descendants
	for _, r := range rows {
		if r.ParentPath == prefix {
			// An explicit direct child.
			seen[r.Name] = true
			if in.KindFilter != "" && r.Kind != in.KindFilter {
				continue
			}
			entries = append(entries, pathEntry{Name: r.Name, Kind: r.Kind, FullPath: r.ParentPath + r.Name, ResourceRef: r.ResourceRef})
			continue
		}
		// A deeper descendant: its first segment below prefix is an implicit
		// directory child of the listed path.
		rest := strings.TrimPrefix(r.ParentPath, prefix)
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			rest = rest[:i]
		}
		if rest != "" {
			implicit[rest] = append(implicit[rest], r)
		}
	}
	// Add implicit directories that aren't shadowed by an explicit direct child
	// (a mkdir'd directory of the same name wins). Skipped when a kind_filter
	// excludes directories.
	if in.KindFilter == "" || in.KindFilter == "directory" {
		for name := range implicit {
			if seen[name] {
				continue
			}
			entries = append(entries, pathEntry{Name: name, Kind: "directory", FullPath: prefix + name})
		}
	}
	if scope == "tenant" {
		if entries, err = p.mountTopEntries(ctx, canonical, entries, in); err != nil {
			return mountFailure("ls", canonical, err), nil
		}
	}
	acl := newPathACL(ctx, scope, scopeID)
	entries = acl.filter(ctx, entries)
	// A non-directory entry shadowing an implicit directory still has children;
	// asked after the filter, over the descendants the caller may read.
	for i := range entries {
		if entries[i].Kind != "directory" && acl.anyReadable(ctx, implicit[entries[i].Name]) {
			entries[i].HasChildren = true
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	if in.listingAsked() {
		return p.lsListing(ctx, canonical, scope, entries, implicit, in)
	}
	return lsPage(canonical, entries, in, func(e pathEntry) string { return e.Name }, p.summarize(ctx, scope, in))
}

// lsDefaultLimit / lsMaxLimit bound a listing's RESPONSE.
//
// WHY A DEFAULT AT ALL, given it changes what an existing caller receives: a
// subject-homed fact store makes a directory exactly as large as the tenant's
// entity count, so `ls /facts` on a ten-thousand-subject tenant returned ten
// thousand entries in one response. Postgres serves that; an agent's context
// window does not. The truncation is REPORTED (truncated + next_cursor) rather
// than silent, which is the difference between a bound and a lie.
const (
	lsDefaultLimit = 500
	lsMaxLimit     = 5000
)

// lsPage applies the cursor and the limit to an ALREADY-SORTED slice, and reports
// how to continue. keyOf names the ordering key — the same value the sort used, or
// the cursor would point into a different order than the one it was issued from.
//
// The cursor is the last emitted key, base64url-encoded to keep it opaque: the
// encoding is deliberately not part of the contract so it can become a composite
// (or move into the store as a keyset predicate) without a wire change. It is a
// POSITION, not an offset, so entries created before it do not shift the page.
//
// decorate, when not nil, is applied to the page alone (ls with_summary), so a
// summary is computed only for what is returned.
func lsPage(canonical string, entries []pathEntry, in pathInput, keyOf func(pathEntry) string, decorate func([]pathEntry)) (tools.Result, error) {
	if in.Cursor != "" {
		after, err := decodeLsCursor(in.Cursor)
		if err != nil {
			return errValidation("ls: "+err.Error(), ""), nil
		}
		i := sort.Search(len(entries), func(i int) bool { return keyOf(entries[i]) > after })
		entries = entries[i:]
	}
	limit := in.Limit
	if limit <= 0 {
		limit = lsDefaultLimit
	}
	if limit > lsMaxLimit {
		limit = lsMaxLimit
	}
	out := map[string]any{"path": canonical}
	if len(entries) > limit {
		page := entries[:limit]
		if decorate != nil {
			decorate(page)
		}
		out["entries"] = page
		out["truncated"] = true
		out["next_cursor"] = encodeLsCursor(keyOf(page[len(page)-1]))
		return jsonResult(out)
	}
	if decorate != nil {
		decorate(entries)
	}
	out["entries"] = entries
	return jsonResult(out)
}

// summarize is ls's with_summary decoration, or nil when it was not asked for or
// cannot be answered here.
func (p *Path) summarize(ctx context.Context, scope string, in pathInput) func([]pathEntry) {
	if !in.WithSummary || p.Annotations == nil {
		return nil
	}
	return func(page []pathEntry) {
		asks := make([]PathSummaryEntry, 0, len(page))
		for _, e := range page {
			var ref struct {
				DocumentID string `json:"document_id"`
			}
			if e.Kind == "document" {
				_ = json.Unmarshal(e.ResourceRef, &ref)
			}
			asks = append(asks, PathSummaryEntry{FullPath: e.FullPath, Kind: e.Kind, DocumentID: ref.DocumentID, HasChildren: e.HasChildren})
		}
		got := p.Annotations.PathEntrySummaries(ctx, scope, asks, in.SummaryChars)
		for i := range page {
			if sm, ok := got[page[i].FullPath]; ok {
				page[i].Summary, page[i].FolderSummary = sm.Summary, sm.FolderSummary
			}
		}
	}
}

func encodeLsCursor(key string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(key))
}

func decodeLsCursor(cursor string) (string, error) {
	b, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		// Named as the caller's mistake rather than echoed back: a hand-built
		// cursor is the one way to get here, and the fix is to pass the
		// next_cursor from the previous response verbatim.
		return "", errors.New("cursor is not a value this tool issued — pass back the next_cursor from the previous response")
	}
	return string(b), nil
}

func (p *Path) stat(ctx context.Context, tenantID, scope, scopeID string, in pathInput) (tools.Result, error) {
	canonical, err := normalizePath(in.Path)
	if err != nil {
		return errValidation(err.Error(), "Pass an absolute path such as /notes/today, with segments of letters, digits, . _ -."), nil
	}
	parent, name, isRoot := splitPath(canonical)
	if isRoot {
		return jsonResult(map[string]any{"kind": "directory", "full_path": "/", "scope": scope})
	}
	if scope == "tenant" && inTaxonomyMount(canonical) {
		return p.resolveInMount(ctx, "stat", scope, scopeID, canonical)
	}
	row, err := p.Store.DirentGet(ctx, tenantID, scope, scopeID, parent, name)
	if err != nil {
		var nf *store.ErrNotFound
		if asNotFound(err, &nf) {
			if scope == "tenant" && canonical == taxonomiesPath && p.mountShown(ctx) {
				return jsonResult(map[string]any{"kind": "directory", "full_path": canonical, "scope": scope, "mount": "taxonomies"})
			}
			return errNotFound("no such path: "+canonical, "List the parent directory with op=ls to find the right path."), nil
		}
		return errFrom("stat: "+err.Error(), err), nil
	}
	acl := newPathACL(ctx, scope, scopeID)
	if r := acl.allows(ctx, "stat", row.Kind, canonical, row.ResourceRef, "read"); r != nil {
		return *r, nil
	}
	out := map[string]any{
		"full_path": canonical, "name": row.Name, "kind": row.Kind,
		"scope": scope, "resource_ref": row.ResourceRef,
		"created_at": row.CreatedAt, "updated_at": row.UpdatedAt,
	}
	// Same rule as ls: a non-directory name with readable names beneath it.
	if row.Kind != "directory" {
		under, err := p.Store.DirentListUnder(ctx, tenantID, scope, scopeID, dirPrefix(canonical))
		if err != nil {
			return errFrom("stat: "+err.Error(), err), nil
		}
		if acl.anyReadable(ctx, under) {
			out["has_children"] = true
		}
	}
	return jsonResult(out)
}

// parentIsDocumentWarnings is the advisory a name-creating call returns when
// the new name's parent is a DOCUMENT name (RFC GC P2): the call still
// succeeds — a document that heads a section is a fair shape — but the caller
// learns that the document now has children, which a reader of the tree can
// miss. Only the immediate parent is asked (one lookup), as the RFC words it.
//
// The warning names the parent, so it is given only when the caller may read
// that name; otherwise it would say a hidden document exists. A failed lookup
// gives no warning: the advice must never fail or block the call.
func parentIsDocumentWarnings(ctx context.Context, st store.Store, tenantID, scope, scopeID, canonical string) []string {
	parent, _, isRoot := splitPath(canonical)
	if isRoot || parent == "/" {
		return nil
	}
	dir := strings.TrimSuffix(parent, "/")
	gp, name, _ := splitPath(dir)
	row, err := st.DirentGet(ctx, tenantID, scope, scopeID, gp, name)
	if err != nil || row.Kind != "document" {
		return nil
	}
	if acl := newPathACL(ctx, scope, scopeID); acl != nil &&
		!acl.readable(ctx, pathEntry{Kind: row.Kind, FullPath: dir, ResourceRef: row.ResourceRef}) {
		return nil
	}
	return []string{"parent_is_document: " + dir + " names a document; this name is listed under it"}
}

// mkdir materializes an explicit `directory` dirent so an empty branch
// persists and is listable. RFC AL shipped mkdir as a no-op (directories are
// implicit, S3-style) and parked explicit directories as a v2 item (RFC AL
// §11); RFC AM pulls it forward so the Web UI can create empty folders.
// Idempotent: ok if a directory already exists at the path (an explicit row OR
// one implied by descendants); refuses to clobber a non-directory resource
// (DirentCreate is an upsert, so the clobber guard is load-bearing).
func (p *Path) mkdir(ctx context.Context, tenantID, scope, scopeID string, in pathInput) (tools.Result, error) {
	canonical, err := normalizePath(in.Path)
	if err != nil {
		return errValidation(err.Error(), "Pass an absolute path such as /notes/today, with segments of letters, digits, . _ -."), nil
	}
	parent, name, isRoot := splitPath(canonical)
	if isRoot {
		return errValidation("cannot mkdir the root path (it always exists)", ""), nil
	}
	if r := taxonomyMountRefusal("mkdir", scope, canonical); r != nil {
		return *r, nil
	}
	if r := newPathACL(ctx, scope, scopeID).allows(ctx, "mkdir", "directory", canonical, nil, "write"); r != nil {
		return *r, nil
	}
	if r := reservedNameRefusal(ctx, "mkdir", scope, canonical); r != nil {
		return *r, nil
	}
	// Something already named here? ok if it's a directory; never overwrite a
	// document / volume_mount / memory_entry with a directory.
	row, gerr := p.Store.DirentGet(ctx, tenantID, scope, scopeID, parent, name)
	if gerr == nil {
		if row.Kind == "directory" {
			return jsonResult(map[string]any{"ok": true, "path": canonical, "created": false, "note": "already a directory"})
		}
		return errBusiness(fmt.Sprintf("path exists and is not a directory: %s (kind=%s)", canonical, row.Kind), "Choose another path, or move or remove the existing entry first."), nil
	}
	var nf *store.ErrNotFound
	if !asNotFound(gerr, &nf) {
		return errFrom("mkdir: "+gerr.Error(), gerr), nil
	}
	// No explicit row. If the path is already implied (has descendants) it
	// effectively exists — no-op success, don't rewrite history (RFC AM §13).
	kids, lerr := p.Store.DirentListUnder(ctx, tenantID, scope, scopeID, dirPrefix(canonical))
	if lerr != nil {
		return errFrom("mkdir: "+lerr.Error(), lerr), nil
	}
	if len(kids) > 0 {
		return jsonResult(map[string]any{"ok": true, "path": canonical, "created": false, "note": "directory already implied by descendants"})
	}
	// Materialize an empty directory dirent. ResourceRef is left nil (a
	// directory backs no resource); the store coerces it to "{}" for backend
	// parity.
	if _, err := createDirent(ctx, p.Store, store.DirentRow{
		TenantID: tenantID, Scope: scope, ScopeID: scopeID,
		ParentPath: parent, Name: name, Kind: "directory",
	}); err != nil {
		return errFrom("mkdir: "+err.Error(), err), nil
	}
	return jsonResult(map[string]any{"ok": true, "path": canonical, "created": true})
}

func (p *Path) mv(ctx context.Context, tenantID, scope, scopeID string, in pathInput) (tools.Result, error) {
	fromC, err := normalizePath(in.Path)
	if err != nil {
		return errValidation("from: "+err.Error(), "Pass `path` as an absolute path such as /notes/today."), nil
	}
	toC, err := normalizePath(in.To)
	if err != nil {
		return errValidation("to: "+err.Error(), "Pass `to` as an absolute path such as /notes/today."), nil
	}
	fromParent, fromName, fromRoot := splitPath(fromC)
	toParent, toName, toRoot := splitPath(toC)
	if fromRoot || toRoot {
		return errValidation("cannot move the root path", ""), nil
	}
	if fromC == toC {
		return errValidation("source and destination are the same path", "Pass a `to` that differs from `path`."), nil
	}
	if r := taxonomyMountRefusal("mv", scope, fromC, toC); r != nil {
		return *r, nil
	}
	// A directory can't be moved into itself or its own subtree — the
	// descendant-rewrite would reparent the moved node beneath itself and
	// orphan the whole subtree (real filesystems reject this, EINVAL). The
	// trailing-slash form avoids a /docs vs /docs2 false positive.
	if strings.HasPrefix(toC+"/", fromC+"/") {
		return errValidation("cannot move a path into itself or its own subtree: "+fromC+" -> "+toC, "Pass a `to` outside the source path's subtree."), nil
	}
	// A reserved name may not leave (source) nor arrive (destination) — moving an
	// ancestor such as /memory takes the names below it along.
	if r := p.guardReserved(ctx, "mv", scope, append(reservedAtOrUnder(fromC), reservedAtOrUnder(toC)...)); r != nil {
		return *r, nil
	}
	if acl := newPathACL(ctx, scope, scopeID); acl != nil {
		if r, err := p.aclSubtree(ctx, acl, "mv", "write", tenantID, scope, scopeID, fromC, toC); err != nil || r != nil {
			if err != nil {
				return errFrom("mv: "+err.Error(), err), nil
			}
			return *r, nil
		}
	}
	// No-clobber: the destination must not already exist.
	if _, err := p.Store.DirentGet(ctx, tenantID, scope, scopeID, toParent, toName); err == nil {
		return errBusiness("destination already exists: "+toC, "Choose another destination, or remove it with op=rm first."), nil
	}
	moved, err := moveDirent(ctx, p.Store, tenantID, scope, scopeID, fromParent, fromName, toParent, toName)
	if err != nil {
		return errFrom("mv: "+err.Error(), err), nil
	}
	if !moved {
		return errNotFound("no such path: "+fromC, "List the parent directory with op=ls to find the source path."), nil
	}
	out := map[string]any{"ok": true, "from": fromC, "to": toC}
	if w := parentIsDocumentWarnings(ctx, p.Store, tenantID, scope, scopeID, toC); len(w) > 0 {
		out["warnings"] = w
	}
	return jsonResult(out)
}

func (p *Path) rm(ctx context.Context, tenantID, scope, scopeID string, in pathInput) (tools.Result, error) {
	canonical, err := normalizePath(in.Path)
	if err != nil {
		return errValidation(err.Error(), "Pass an absolute path such as /notes/today, with segments of letters, digits, . _ -."), nil
	}
	parent, name, isRoot := splitPath(canonical)
	if isRoot {
		return errValidation("cannot remove the root path", ""), nil
	}
	if r := taxonomyMountRefusal("rm", scope, canonical); r != nil {
		return *r, nil
	}
	if in.ResourceToo {
		return errValidation("resource_too is not supported in v1 — rm removes only the path entry; delete the backing resource via its own tool (Memory/Volume/Document)", ""), nil
	}
	// Refuse to remove a path with descendants unless recursive (Linux semantics).
	prefix := dirPrefix(canonical)
	descendants, err := p.Store.DirentListUnder(ctx, tenantID, scope, scopeID, prefix)
	if err != nil {
		return errFrom("rm: "+err.Error(), err), nil
	}
	if len(descendants) > 0 && !in.Recursive {
		return errBusiness(fmt.Sprintf("path %q has %d descendant(s); pass recursive:true to remove them", canonical, len(descendants)), ""), nil
	}
	if r := p.guardReserved(ctx, "rm", scope, reservedAtOrUnder(canonical)); r != nil {
		return *r, nil
	}
	if acl := newPathACL(ctx, scope, scopeID); acl != nil {
		if r, err := p.aclSubtree(ctx, acl, "rm", "delete", tenantID, scope, scopeID, canonical, ""); err != nil || r != nil {
			if err != nil {
				return errFrom("rm: "+err.Error(), err), nil
			}
			return *r, nil
		}
	}
	removed := 0
	if in.Recursive && len(descendants) > 0 {
		n, derr := deleteDirentsUnder(ctx, p.Store, tenantID, scope, scopeID, prefix)
		if derr != nil {
			return errFrom("rm: "+derr.Error(), derr), nil
		}
		removed += n
	}
	found, err := deleteDirent(ctx, p.Store, tenantID, scope, scopeID, parent, name)
	if err != nil {
		return errFrom("rm: "+err.Error(), err), nil
	}
	if found {
		removed++
	}
	if !found && removed == 0 {
		return errNotFound("no such path: "+canonical, "List the parent directory with op=ls to find the right path."), nil
	}
	return jsonResult(map[string]any{"ok": true, "removed": canonical, "n_removed": removed})
}

// guardReserved refuses an rm or mv that would take away or create one of the
// reserved tenant names (RFC FY Part C). The operator may; for the operator it first
// has the tenant's roles recorded, so an ontology renamed here stays the ontology
// even in a tenant nothing had resolved since the upgrade. Existence is not consulted:
// the names are reserved whether or not their documents exist yet, so no answer
// depends on what the tenant holds.
func (p *Path) guardReserved(ctx context.Context, op, scope string, reserved []string) *tools.Result {
	if scope != "tenant" || len(reserved) == 0 {
		return nil
	}
	if r := reservedNameRefusal(ctx, op, scope, reserved[0]); r != nil {
		return r
	}
	if p.Identities != nil {
		if err := p.Identities.RecordTenantIdentities(ctx); err != nil {
			r := errFrom(op+": could not record which documents the tenant's reserved names hold, so "+
				"nothing was changed: "+err.Error(), err)
			return &r
		}
	}
	return nil
}

// asNotFound reports whether err is a *store.ErrNotFound (the store's miss
// sentinel), tolerant of wrapping.
func asNotFound(err error, target **store.ErrNotFound) bool {
	return errors.As(err, target)
}

func jsonResult(v any) (tools.Result, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return errFrom("internal: marshal result: "+err.Error(), err), nil
	}
	return tools.Result{Text: string(b)}, nil
}
