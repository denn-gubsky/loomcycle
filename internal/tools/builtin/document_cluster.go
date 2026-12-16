package builtin

// document_cluster.go — Document op=cluster (RFC HU §6, P5; implementation plan 3b,
// owner rulings 2026-12-14): the tenant's documents in one lens, clustered into a
// tree and written as a DRAFT document at /taxonomies/.drafts/<name>.
//
// WHAT IT IS. A clustering of the document-level annotation vectors (the node_stats
// rule: projectionModel()'s embed row, documents every member may read, metadata-only
// annotations left out) as the lens compares them, by nodestats.ClusterTree: levels
// breadth-first, every cluster's stability measured by re-clustering, unstable or
// small clusters left in their parent's (loose) bucket. No model call. The draft is
// an untyped document, part of no ontology, and governs nothing: the studio (P6)
// renames, merges and proposes from it with the ordinary ops.
//
// WHO. As node_stats: the tenant scope, granted; an operator or a code agent granted
// statement_methods; a caller whose rules hide no document of the scope (the figures
// read every member's text). The draft is written through create_document /
// create_chunk on the caller's context, so every gate of those ops applies to it.
//
// NO RAW FALLBACK (P4). A lens that cannot be used is refused lens_unavailable and
// nothing is clustered: raw clusters under a lens's name would be read as the lens's.
//
// WHERE IT CANNOT RUN. Without vectors (SQLite, or no embedder) the answer is a
// success with vectors:false and node_stats' note, and nothing is written.
//
// BUDGET. One clusterTimeBudget over the clustering and the routing of the documents
// past the sample. A level 1 the budget leaves unfinished writes nothing and answers
// truncated; a deeper level is cut and the rest kept (overall.truncated).
//
// The files: this one (inputs, gates, the answer), document_cluster_corpus.go (which
// documents, their vectors, the sample and the streamed routing),
// document_cluster_figures.go (each cluster's figures and the overall ones) and
// document_cluster_draft.go (the draft document and its side table).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/memory/nodestats"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const (
	clusterOp = "cluster"

	// clusterTimeBudget bounds the clustering and the routing (RFC HU §6: at most two
	// minutes).
	clusterTimeBudget = 2 * time.Minute
	// clusterDefaultSeed seeds every draw when the call gives no seed.
	clusterDefaultSeed = 1
	// clusterRunsMin..clusterRunsMax bound runs (plan choice 4).
	clusterRunsMin = 3
	clusterRunsMax = 10
	// clusterMinSizeMax bounds min_size: ClusterTree needs a node's sample cap to hold
	// two clusters of it.
	clusterMinSizeMax = nodestats.TreeSampleCap / 2
	// clusterCompareMax bounds compare_drafts.
	clusterCompareMax = 10
)

// clusterInputs is the call's inputs, defaults applied: what the draft's root
// records and the answer echoes.
type clusterInputs struct {
	Lens          string   `json:"lens"`
	Projects      []string `json:"projects,omitempty"`
	UnderPath     string   `json:"under_path,omitempty"`
	Levels        int      `json:"levels"`
	K             []int    `json:"k,omitempty"`
	MinSize       int      `json:"min_size"`
	Runs          int      `json:"runs"`
	Seed          int64    `json:"seed"`
	CompareDrafts []string `json:"compare_drafts,omitempty"`
}

// ClusterReport is op=cluster's answer.
type ClusterReport struct {
	Lens        string `json:"lens"`
	LensVersion int    `json:"lens_version,omitempty"`
	// Vectors: the clustering ran; Note says why it did not.
	Vectors    bool          `json:"vectors"`
	Note       string        `json:"note,omitempty"`
	EmbedModel string        `json:"embed_model,omitempty"`
	DryRun     bool          `json:"dry_run"`
	Inputs     clusterInputs `json:"inputs"`
	// Corpus is the documents the call covers (class, path, readable by every member,
	// no draft); Clustered of them were clustered, Routed were routed down the tree
	// past the sample cap, Skipped had nothing to cluster.
	Corpus    int            `json:"corpus"`
	Clustered int            `json:"clustered"`
	Routed    int            `json:"routed"`
	Skipped   clusterSkipped `json:"skipped"`
	// Truncated: the budget ended level 1, so nothing was clustered or written.
	Truncated bool            `json:"truncated,omitempty"`
	Overall   *clusterOverall `json:"overall,omitempty"`
	// Clusters are the level-1 clusters kept, largest first, each with its children;
	// Loose the documents in none of them.
	Clusters []clusterView `json:"clusters"`
	Loose    int           `json:"loose"`
	// Draft is the document written; absent with dry_run or when nothing was written.
	Draft *clusterDraftRef `json:"draft,omitempty"`
}

// clusterDraftRef names the draft written.
type clusterDraftRef struct {
	Path       string `json:"path"`
	DocumentID string `json:"document_id"`
	Chunks     int    `json:"chunks"`
}

// cluster is Document op=cluster.
func (d *Document) cluster(ctx context.Context, in docInput) (tools.Result, error) {
	ci, name, refusal := clusterInputsOf(in)
	if refusal != nil {
		return *refusal, nil
	}
	dryRun := in.DryRun != nil && *in.DryRun
	key, mscope, refusal := d.clusterGate(ctx)
	if refusal != nil {
		return *refusal, nil
	}
	read, ok := d.tenantOntologyRead(ctx)
	if !ok || read.partial {
		return errBusiness(clusterOp+": the tenant ontology could not be read completely", "Retry the call; a store fault is usually transient."), nil
	}
	if refusal := projectsRefusal(read, ci.Projects); refusal != nil {
		return *refusal, nil
	}
	ans := ClusterReport{Lens: ci.Lens, DryRun: dryRun, Inputs: ci, Clusters: []clusterView{}}
	if ans.Note = d.nodeStatsVectorsNote(); ans.Note != "" {
		if !lensDeclared(read, ci.Lens) {
			return lensUnavailable(&planLens{name: ci.Lens, unavailable: "no lens of the Lenses section is named so"}), nil
		}
		return jsonResult(ans)
	}
	model := d.projectionModel()
	lens, refusal, err := d.clusterLens(ctx, key, read, ci.Lens, model)
	if err != nil {
		return errFrom(clusterOp+": "+err.Error(), err), nil
	}
	if refusal != nil {
		return *refusal, nil
	}
	ans.LensVersion = lens.versionOrZero()
	if !dryRun {
		if name == "" {
			name = ci.Lens + "-" + time.Now().UTC().Format("20060102-150405")
		}
		if refusal, err := d.clusterDraftFree(ctx, key, name); err != nil || refusal != nil {
			if err != nil {
				return errFrom(clusterOp+": "+err.Error(), err), nil
			}
			return *refusal, nil
		}
	}
	earlier, refusal, err := d.loadCompareDrafts(ctx, key, ci.CompareDrafts)
	if err != nil {
		return errFrom(clusterOp+": "+err.Error(), err), nil
	}
	if refusal != nil {
		return *refusal, nil
	}

	run, err := d.runCluster(ctx, key, read, ci, lens, model)
	if errors.Is(err, store.ErrVectorUnsupported) {
		ans.Note = "the store keeps no vectors (that needs Postgres with pgvector): nothing was clustered"
		return jsonResult(ans)
	}
	if err != nil {
		return errFrom(clusterOp+": "+err.Error(), err), nil
	}
	ans.Vectors, ans.EmbedModel = true, model
	ans.Corpus, ans.Clustered, ans.Routed, ans.Skipped = len(run.corpus.ids), len(run.corpus.members), run.routed.n, run.corpus.skipped
	if run.truncated {
		ans.Truncated = true
		ans.Note = fmt.Sprintf("the %s budget ended before level 1 was clustered: nothing was clustered or written; narrow the corpus (projects, under_path) or retry", clusterTimeBudget)
		return jsonResult(ans)
	}
	fig, err := d.clusterFigures(ctx, key, read, ci, run)
	if err != nil {
		return errFrom(clusterOp+": "+err.Error(), err), nil
	}
	fig.overall.Compare = compareWithDrafts(run, earlier)
	ans.Overall, ans.Clusters, ans.Loose = fig.overall, fig.views, fig.rootLoose
	if dryRun {
		return jsonResult(ans)
	}
	ref, refusal, err := d.writeClusterDraft(ctx, key, mscope, name, &ans, run)
	if err != nil {
		return errFrom(clusterOp+": "+err.Error(), err), nil
	}
	if refusal != nil {
		return *refusal, nil
	}
	ans.Draft = ref
	return jsonResult(ans)
}

// clusterInputsOf checks the inputs and applies the defaults; name is the draft's
// name as given ("" for the default).
func clusterInputsOf(in docInput) (clusterInputs, string, *tools.Result) {
	bad := func(msg, fix string) (clusterInputs, string, *tools.Result) {
		r := errValidation(clusterOp+": "+msg, fix)
		return clusterInputs{}, "", &r
	}
	if in.Scope != "tenant" {
		return bad("scope must be tenant: the documents clustered and the draft are the tenant's", `Pass scope: "tenant".`)
	}
	ci := clusterInputs{Lens: strings.TrimSpace(in.Lens), Projects: in.Projects, Levels: in.Levels, K: in.K,
		MinSize: in.MinSize, Runs: in.Runs, Seed: clusterDefaultSeed}
	if ci.Lens == "" {
		return bad("lens is required", "Name a lens of the tenant ontology's Lenses section (describe_ontology lists them); a lens of kind raw compares the vectors as they are.")
	}
	if in.UnderPath != "" {
		canonical, err := normalizePath(in.UnderPath)
		if err != nil {
			return bad("under_path: "+err.Error(), "Pass a Path-tree path such as /kb.")
		}
		ci.UnderPath = canonical
	}
	if ci.Levels == 0 {
		ci.Levels = 1
	}
	if ci.Levels < 1 || ci.Levels > nodestats.TreeMaxLevels {
		return bad(fmt.Sprintf("levels %d is not 1 to %d", ci.Levels, nodestats.TreeMaxLevels), "Pass levels 1, 2 or 3, or omit it for one level.")
	}
	if len(ci.K) > ci.Levels {
		return bad(fmt.Sprintf("k has %d entries for %d levels", len(ci.K), ci.Levels), "Give at most one k per level, k[0] for level 1.")
	}
	for i, k := range ci.K {
		if k < 0 || k == 1 || k > nodestats.TreeTopKMax {
			return bad(fmt.Sprintf("k[%d] = %d is not 0 or 2 to %d", i, k, nodestats.TreeTopKMax), "Pass 0 to choose k by silhouette, or a number of clusters from 2.")
		}
	}
	if ci.MinSize == 0 {
		ci.MinSize = nodestats.TreeMinSize
	}
	if ci.MinSize < nodestats.MinMembers || ci.MinSize > clusterMinSizeMax {
		return bad(fmt.Sprintf("min_size %d is not %d to %d", ci.MinSize, nodestats.MinMembers, clusterMinSizeMax), "Omit min_size for the default of 10.")
	}
	if ci.Runs == 0 {
		ci.Runs = nodestats.TreeRuns
	}
	if ci.Runs < clusterRunsMin || ci.Runs > clusterRunsMax {
		return bad(fmt.Sprintf("runs %d is not %d to %d", ci.Runs, clusterRunsMin, clusterRunsMax), "Omit runs for the default of 5.")
	}
	if in.Seed != nil {
		if *in.Seed < 0 {
			return bad("seed must be 0 or more", "Pass a natural number, or omit it for 1.")
		}
		ci.Seed = *in.Seed
	}
	if len(in.CompareDrafts) > clusterCompareMax {
		return bad(fmt.Sprintf("compare_drafts names %d drafts, at most %d", len(in.CompareDrafts), clusterCompareMax), "Compare with fewer drafts per call.")
	}
	for _, p := range in.CompareDrafts {
		canonical, err := normalizePath(p)
		parent, seg, _ := splitPath(canonical)
		if err != nil || parent != dirPrefix(clusterDraftsPath) || seg == "" {
			return bad(fmt.Sprintf("compare_drafts: %q is not a draft's path", p), "Name drafts as "+clusterDraftsPath+"/<name>.")
		}
		ci.CompareDrafts = append(ci.CompareDrafts, canonical)
	}
	name := strings.TrimSpace(in.Name)
	if name != "" {
		if why := clusterDraftNameIssue(name); why != "" {
			return bad("name: "+why, "Pass a name of letters, digits and . _ - not starting with a dot, or omit it for <lens>-<UTC time>.")
		}
	}
	return ci, name, nil
}

// clusterGate is node_stats' gate (document_node_stats.go nodeStats): the tenant
// scope granted, an operator or a code agent granted statement_methods, and a
// caller whose rules hide no document of the scope.
func (d *Document) clusterGate(ctx context.Context) (sqlmem.ScopeKey, store.MemoryScope, *tools.Result) {
	return d.clusterGateFor(ctx, clusterOp)
}

// clusterGateFor is clusterGate with op's name on its refusals (cluster_edit
// shares the gate).
func (d *Document) clusterGateFor(ctx context.Context, op string) (sqlmem.ScopeKey, store.MemoryScope, *tools.Result) {
	key, mscope, err := d.ontologyTenantKey(ctx)
	if err != nil {
		r := docFail(op, err)
		return key, mscope, &r
	}
	if _, _, err := d.resolveScope(ctx, "tenant"); err != nil {
		r := errPermission(op+": permission: the documents clustered and the draft are kept in the tenant scope, which this caller is not granted",
			"Ask an operator to grant the tenant scope in memory_scopes and sql_scopes.")
		return key, mscope, &r
	}
	if !callerDecidesIn(ctx, key) && !HasStatementMethodGrant(ctx) {
		r := errPermission(op+": permission: only an operator, or a code agent granted statement_methods, clusters the tenant's documents",
			"Ask an operator to run it, or to grant this agent statement_methods.")
		return key, mscope, &r
	}
	list, err := d.readableDocList(ctx, d.newDocACL(ctx, key))
	if err != nil {
		r := errFrom(op+": "+err.Error(), err)
		return key, mscope, &r
	}
	if !readsEverything(list) {
		r := errPermission(op+": permission: the clustering reads every document of the tenant scope, and this caller's access-control rules hide some",
			"Run it as an operator, or from an agent whose rules let it read the whole tenant scope.")
		return key, mscope, &r
	}
	return key, mscope, nil
}

// projectsRefusal refuses a projects entry that names no class of the ontology:
// projectedClasses would drop it silently and cluster another set than asked.
func projectsRefusal(read OntologyRead, projects []string) *tools.Result {
	if len(projects) == 0 {
		return nil
	}
	known := map[string]bool{}
	for _, c := range describeOntologyRead(read).Classes {
		known[strings.ToLower(c.Name)] = true
	}
	for _, p := range projects {
		if !known[strings.ToLower(strings.TrimSpace(p))] {
			r := errValidation(fmt.Sprintf("%s: projects: no class %q is declared", clusterOp, p),
				"Name classes from describe_ontology's classes, or omit projects for every document.")
			return &r
		}
	}
	return nil
}

// lensDeclared reports whether read's Lenses section has an entry named name.
func lensDeclared(read OntologyRead, name string) bool {
	for _, l := range read.Lenses {
		if l.Name == name {
			return true
		}
	}
	return false
}

// clusterLens is the lens the call compares in: nil (raw space) for a raw lens, a
// usable subspace lens, or the lens_unavailable refusal.
func (d *Document) clusterLens(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, name, model string) (*planLens, *tools.Result, error) {
	if !read.Confirmed {
		r := lensUnavailable(&planLens{name: name, unavailable: "the tenant ontology is not confirmed"})
		return nil, &r, nil
	}
	l, err := d.resolveLens(ctx, key, read, name, model)
	if err != nil {
		return nil, nil, err
	}
	if !l.usable() {
		r := lensUnavailable(l)
		return nil, &r, nil
	}
	return l, nil, nil
}

func lensUnavailable(l *planLens) tools.Result {
	return errBusiness(clusterOp+": "+l.unavailableReason()+"; nothing was clustered",
		"Name a lens in force; a subspace lens needs its basis, which a node_stats compute without scheme fits.")
}
