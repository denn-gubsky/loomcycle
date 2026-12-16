package builtin

// document_scheme_placements_job.go — the placements job an accepted generated scheme
// starts (RFC HU §7 "After acceptance", D5; plan 3e PR4, owner rulings R2 and R4).
//
// WHAT IT DOES. A scheme accepted from an op=cluster draft (@origin generated, with the
// draft_link its accept kept, document_scheme_draft_link.go) has concepts that each
// stand for a draft cluster (draft_cluster). The job files a `subject` placement
// proposal for each member of each such cluster where the member is clearly its own
// cluster's: for each level, the member's lens vector is compared with the centroids
// (taxonomy_draft_clusters) of its cluster's concept and of that concept's siblings
// drawn from the draft (the concepts of the level that share its parent; at level 1,
// the scheme's top concepts). The margin is the nearest cosine less the second's (the
// nearest alone when there is no second), node_stats assign's margin. A proposal is
// filed, as rule:cluster and propose-only, only when the nearest is the member's own
// concept and the margin clears the level's threshold; a member nearer another concept
// is left unplaced, never filed there. Confidence is the margin clamped to [0, 1], as
// assign's, so the tenant's review policy routes it the same way (a rule: method).
//
// THRESHOLDS are assign's (R2): the margins given on the accept, else assign's
// level-2 default of 0.03 with level 1 on at 0: a member nearest its own top
// concept is proposed there however small its lead, and the reviewer rules on it.
// Assign leaves level 1 off because it guesses where nothing is placed yet; here
// the clustering already placed every member, so an accepted draft with one level
// would otherwise file nothing (owner, 2026-12-16). They are resolved once, at the accept, and
// stored on the job, so a resumed job uses what the operator accepted with. A level
// with no threshold files nothing, as assign's; placement rolls up, so a member filed
// under a level-2 concept is placed under its level-1 concept as well. Of a member's
// eligible rankings only the deepest is filed (the others count as narrower), as
// assign files only the most specific.
//
// A THIRD KIND OF ONTOLOGY JOB (R4), beside the rename and merge jobs: a row of
// ontology_jobs (kind placements; entry the scheme's chunk id, from the draft's
// document id, to the lens), worked in slices under the ontology-rename lease through
// continueOntologyJob, so the job status, the resume and the next ontology change carry
// it exactly as they carry the others. The accept answers at once: it writes the row
// and starts a background worker that gives the job slices until it ends. A restart
// loses the worker, not the job: the row's cursor (the last member finished) and
// counts are saved after each page, and the resume (or the next rename) carries on
// from there. A second run is idempotent: a placement already live, proposed or
// rejected is counted blocked (misfitBlockedPlacements), never filed again.
//
// THE LENS. The members' vectors are taken in the draft's lens as it stands. When its
// basis was refitted since the draft (another lens_version), each centroid is
// recomputed from its members' current lens vectors before anything is ranked. A lens
// that cannot be used (retired, out of force, no basis, another embed model, no
// vectors kept) fails the job with the reason, and nothing is filed.
//
// WHO. The job works on the accepting operator's context (the resume's, or the next
// change's, when one of them carries it), so propose_statement checks that caller as it
// checks an operator's node_stats assign. It never asserts: every filing is a proposal.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/memory/nodestats"
	"github.com/denn-gubsky/loomcycle/internal/projection"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// placementsDefaultMargins is the threshold per level when the accept gives none.
var placementsDefaultMargins = map[int]float64{1: 0, 2: 0.03}

const (
	// ontologyJobKindPlacements files the placement proposals of a scheme accepted from
	// a draft.
	ontologyJobKindPlacements = "placements"
	// jobStateFailed ends a job that cannot be carried out (a placements job whose lens
	// cannot be used); unlike blocked, it is finished, so it holds up no other job.
	jobStateFailed = "failed"
	// clusterPlacementsMethod is the method of every proposal the job files.
	clusterPlacementsMethod = "rule:cluster"
	// placementsPage is the members one page ranks before the job saves its place.
	placementsPage = 200
	// placementsWorkerLimit bounds how long the background worker keeps giving the job
	// slices; a job still unfinished after it is carried by the resume or the next
	// ontology change.
	placementsWorkerLimit = 30 * time.Minute
	// placementsLeaseRetry is how long the worker waits for a lease another caller holds.
	placementsLeaseRetry = 2 * time.Second
)

// The counts a placements job keeps (connector.OntologyJobStatus.Done).
const (
	placementsFiled       = "filed"
	placementsBelowMargin = "below_margin"
	placementsNotNearest  = "not_nearest"
	placementsBlocked     = "blocked"
	placementsNoVector    = "skipped_no_vector"
	placementsLevelOff    = "level_off"
	placementsNarrower    = "narrower"
	placementsRefused     = "refused"
)

// placementsStart is what an accept hands the job: the scheme it put in force, the
// draft it was drawn from, the draft's lens and the thresholds per level.
type placementsStart struct {
	scheme, draftDoc, lens string
	margins                map[int]float64
}

// startPlacementsJob records the job and starts the worker that carries it. It answers
// the job's id. key and mscope are the tenant scope's.
func (d *Document) startPlacementsJob(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, s placementsStart) (string, error) {
	j := &ontologyJob{ID: newDocID(), Kind: ontologyJobKindPlacements, Entry: s.scheme, From: []string{s.draftDoc}, To: s.lens,
		State: jobStateRunning, Counts: map[string]int{}, Margins: map[string]float64{}}
	for l, m := range s.margins {
		j.Margins[strconv.Itoa(l)] = m
	}
	from, _ := json.Marshal(j.From)
	now := time.Now().UnixNano()
	if err := d.exec(ctx, key, `INSERT INTO ontology_jobs (id, kind, entry, from_names, to_name, state, step, scope_cursor, counts, error, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)`,
		j.ID, j.Kind, j.Entry, string(from), j.To, j.State, "", j.cursor(), "{}", now, now); err != nil {
		return "", err
	}
	// The worker outlives the request: it keeps the caller's identity and values, never
	// its cancellation.
	wctx := context.WithoutCancel(ctx)
	run := d.runBackground
	if run == nil {
		run = safego.Go
	}
	run(wctx, "document.placements_job", func() { d.carryPlacementsJob(wctx, key, mscope, j.ID) })
	return j.ID, nil
}

// carryPlacementsJob gives the tenant's unfinished jobs slices under the lease until
// job id is finished, as a rename's gate would: an older unfinished job is carried
// first. It gives up after placementsWorkerLimit; the job then waits for the resume.
func (d *Document) carryPlacementsJob(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, id string) {
	until := time.Now().Add(placementsWorkerLimit)
	for time.Now().Before(until) {
		owner := "runtime:" + ontologyRenameLeaseName + ":" + newDocID()
		lease, err := d.acquireDocumentLease(ctx, key, ontologyRenameLeaseName, owner, time.Now(), renameLeaseTTL)
		if err != nil {
			slog.WarnContext(ctx, "placements job: could not take the ontology job lease", "tenant", key.Tenant, "job", id)
			return
		}
		if !lease.Acquired {
			time.Sleep(placementsLeaseRetry)
			continue
		}
		j, err := d.unfinishedOntologyJob(ctx, key)
		if err == nil && j != nil {
			j = d.continueOntologyJob(ctx, key, mscope, j)
		}
		_, _ = d.releaseDocumentLease(ctx, key, ontologyRenameLeaseName, owner)
		if err != nil {
			slog.WarnContext(ctx, "placements job: could not read the ontology jobs", "tenant", key.Tenant, "job", id)
			return
		}
		if j == nil {
			return
		}
		if j.ID == id && !j.unfinished() {
			slog.InfoContext(ctx, "placements job ended", "tenant", key.Tenant, "job", id, "state", j.State, "counts", j.Counts)
			return
		}
		if j.State == jobStateBlocked {
			return // a blocked job waits for an operator; the resume carries it on
		}
	}
}

// placementsConcept is an accepted concept drawn from a draft cluster.
type placementsConcept struct {
	id, cluster string
	level       int
	group       string // the concepts it is ranked against share it: its parent's path
	centroid    nodestats.Vector
	members     []draftMember
}

// placementsDraftRow is one taxonomy_draft_clusters row as the job reads it.
type placementsDraftRow struct {
	lens, model string
	version     int
	centroid    nodestats.Vector
	members     []draftMember
}

// placementsRun is what one slice reads before it ranks: the concepts with their
// centroids, each member's clusters, and the lens.
type placementsRun struct {
	concepts  map[string]*placementsConcept // by cluster chunk id
	groups    map[string][]*placementsConcept
	memberOf  map[string][]string // member document id → the cluster chunk ids it is in
	members   []string            // every member, sorted
	lens      *planLens
	model     string
	recompute bool
}

// runPlacementsJob works on a placements job for one slice: done, still running (out
// of time, or stopped by a test), or failed.
func (d *Document) runPlacementsJob(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, j *ontologyJob) *ontologyJob {
	budget := d.renameJobBudget
	if budget <= 0 {
		budget = renameJobSlice
	}
	deadline := time.Now().Add(budget)
	if j.Counts == nil {
		j.Counts = map[string]int{}
	}
	j.State, j.Error, j.Step = jobStateRunning, "", ontologyJobKindPlacements
	fail := func(why string) *ontologyJob {
		j.State, j.Error, j.Step = jobStateFailed, why, ""
		_ = d.saveOntologyJob(ctx, key, j)
		return j
	}
	r, why, err := d.placementsPlan(ctx, key, mscope, j)
	if err != nil {
		// A store fault's text can carry what a statement was bound with: logged by kind
		// only, and the job stays where it was for the resume.
		slog.WarnContext(ctx, "placements job: could not read its inputs", "tenant", key.Tenant, "job", j.ID)
		j.State, j.Error = jobStateBlocked, "the job's inputs could not be read; resume it"
		_ = d.saveOntologyJob(ctx, key, j)
		return j
	}
	if why != "" {
		return fail(why)
	}
	start := sort.SearchStrings(r.members, j.Doc)
	if start < len(r.members) && r.members[start] == j.Doc {
		start++
	}
	if j.Doc == "" {
		start = 0
	}
	for at := start; at < len(r.members); {
		end := min(at+placementsPage, len(r.members))
		stopped, err := d.placementsPage(ctx, key, r, j, r.members[at:end])
		if err != nil {
			slog.WarnContext(ctx, "placements job: a page could not be filed", "tenant", key.Tenant, "job", j.ID)
			j.State, j.Error = jobStateBlocked, "a page of placements could not be filed; resume it"
			_ = d.saveOntologyJob(ctx, key, j)
			return j
		}
		_ = d.saveOntologyJob(ctx, key, j)
		if stopped {
			return j
		}
		at = end
		if at < len(r.members) && pastDeadline(ctx, deadline) {
			return j
		}
	}
	j.State, j.Step = jobStateDone, ""
	_ = d.saveOntologyJob(ctx, key, j)
	return j
}

// placementsPlan reads what the job ranks against. why is set (and r nil) when the job
// cannot go on: the scheme or the draft's clusters are gone, or the lens cannot be used.
func (d *Document) placementsPlan(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, j *ontologyJob) (*placementsRun, string, error) {
	if len(j.From) != 1 {
		return nil, "the job names no draft", nil
	}
	draftDoc := j.From[0]
	read, err := d.ontologyForKey(noWrites(ctx), key, mscope, memrank.OntologyPath, nil)
	if err != nil {
		return nil, "", err
	}
	var concepts []placementsConcept
	found := false
	for _, s := range read.Schemes {
		if s.ChunkID != j.Entry {
			continue
		}
		found = s.EntryStatus == ""
		for _, c := range s.Concepts {
			if c.ChunkID == "" || c.EntryStatus != "" || len(c.Path) == 0 {
				continue // a retired concept takes no new placement
			}
			b, err := d.readBody(ctx, mscope, key, c.ChunkID)
			if err != nil {
				return nil, "", err
			}
			var m map[string]json.RawMessage
			var cluster string
			if json.Unmarshal(b.Fields, &m) == nil {
				_ = json.Unmarshal(m[conceptDraftClusterField], &cluster)
			}
			if cluster == "" {
				continue
			}
			concepts = append(concepts, placementsConcept{id: c.ChunkID, cluster: cluster, level: len(c.Path),
				group: strings.Join(c.Path[:len(c.Path)-1], "\x00")})
		}
	}
	if !found {
		return nil, "the scheme is no longer in force, so its placements are not filed", nil
	}
	if len(concepts) == 0 {
		return nil, "no concept of the scheme in force is drawn from a draft cluster", nil
	}
	rows, err := d.query(ctx, key, `SELECT chunk_id, lens, lens_version, embed_model, centroid, members
		FROM taxonomy_draft_clusters WHERE document_id = ?`, draftDoc)
	if err != nil {
		return nil, "", err
	}
	if rows.Truncated {
		return nil, "", fmt.Errorf("the draft's clusters were cut short")
	}
	byCluster := map[string]placementsDraftRow{}
	for _, row := range rows.Rows {
		ms, err := decodeDraftMembers(asStr(row[5]))
		if err != nil {
			return nil, "", err
		}
		b := asBytes(row[4])
		cen, err := projection.DecodeFloat32s(b, len(b)/4)
		if err != nil {
			return nil, "", err
		}
		byCluster[asStr(row[0])] = placementsDraftRow{lens: asStr(row[1]), version: asInt(row[2]), model: asStr(row[3]),
			centroid: nodestats.Vector(cen), members: ms}
	}
	r := &placementsRun{concepts: map[string]*placementsConcept{}, groups: map[string][]*placementsConcept{}, memberOf: map[string][]string{}}
	version := -1
	for i := range concepts {
		c := &concepts[i]
		row, ok := byCluster[c.cluster]
		if !ok {
			continue // a cluster the draft no longer holds is ranked against nothing
		}
		if row.lens != j.To {
			return nil, fmt.Sprintf("the draft's cluster %s was clustered in the lens %q, not the scheme's %q", c.cluster, row.lens, j.To), nil
		}
		if r.model != "" && row.model != r.model {
			return nil, "the draft's clusters were clustered with more than one embed model", nil
		}
		r.model = row.model
		if version >= 0 && row.version != version {
			r.recompute = true
		}
		version = row.version
		c.centroid, c.members = row.centroid, row.members
		r.concepts[c.cluster] = c
		r.groups[c.group] = append(r.groups[c.group], c)
		for _, m := range row.members {
			if len(r.memberOf[m.ID]) == 0 {
				r.members = append(r.members, m.ID)
			}
			r.memberOf[m.ID] = append(r.memberOf[m.ID], c.cluster)
		}
	}
	if len(r.concepts) == 0 {
		return nil, "the draft " + draftDoc + " holds no cluster of the scheme's concepts any more", nil
	}
	sort.Strings(r.members)
	if note := d.nodeStatsVectorsNote(); note != "" {
		return nil, lensUnavailablePrefix + j.To + " (" + note + ")", nil
	}
	if model := d.projectionModel(); model != r.model {
		return nil, fmt.Sprintf("%s%s (the draft was clustered with embed model %q, the scope's is now %q)", lensUnavailablePrefix, j.To, r.model, model), nil
	}
	l, err := d.resolveLens(ctx, key, read, j.To, r.model)
	if err != nil {
		return nil, "", err
	}
	if !l.usable() {
		return nil, l.unavailableReason(), nil
	}
	r.lens = l
	if l.versionOrZero() != version {
		r.recompute = true
	}
	if r.recompute {
		if err := d.recomputePlacementCentroids(ctx, key, r); err != nil {
			return nil, "", err
		}
	}
	return r, "", nil
}

// recomputePlacementCentroids sets each concept's centroid to the normalised mean of
// its members' vectors in the lens as it stands: the basis was refitted since the
// draft, so the stored centroids are in another space. A concept none of whose
// members has a vector keeps no centroid and is ranked against by nothing.
func (d *Document) recomputePlacementCentroids(ctx context.Context, key sqlmem.ScopeKey, r *placementsRun) error {
	seen := map[string]bool{}
	var ids []string
	for _, c := range r.concepts {
		for _, m := range c.members {
			if !seen[m.ID] {
				seen[m.ID] = true
				ids = append(ids, m.ID)
			}
		}
	}
	sort.Strings(ids)
	vecs, _, err := d.editVectors(ctx, key, r.lens, r.model, ids)
	if err != nil {
		return err
	}
	for _, c := range r.concepts {
		var vs []nodestats.Vector
		for _, m := range c.members {
			if v, ok := vecs[m.ID]; ok {
				vs = append(vs, v)
			}
		}
		c.centroid = nil
		if cen, err := nodestats.CentroidOf(vs); err == nil {
			c.centroid = nodestats.Vector(float32s(cen.Unit))
		}
	}
	return nil
}

// placementRanking is one comparison of a member with its cluster's concept and that
// concept's siblings.
type placementRanking struct {
	concept *placementsConcept
	margin  float64
	nearest float64
	second  *placementsConcept
	secSim  float64
}

// placementDecision is what the job does with one member: the counts it adds and, when
// eligible, the ranking it files.
type placementDecision struct {
	counts map[string]int
	file   *placementRanking
}

// placementsPage ranks members and files their placements, moving j's cursor and
// counts as it goes. stopped says a test hook stopped the slice.
func (d *Document) placementsPage(ctx context.Context, key sqlmem.ScopeKey, r *placementsRun, j *ontologyJob, members []string) (bool, error) {
	vecs, docs, err := d.editVectors(ctx, key, r.lens, r.model, members)
	if err != nil {
		return false, err
	}
	margins := map[int]float64{}
	for k, m := range j.Margins {
		if l, err := strconv.Atoi(k); err == nil {
			margins[l] = m
		}
	}
	decisions := make([]placementDecision, len(members))
	var fileDocs, targets []string
	for i, m := range members {
		decisions[i] = r.decide(m, vecs, margins)
		if f := decisions[i].file; f != nil {
			fileDocs = append(fileDocs, m)
			targets = append(targets, f.concept.id)
		}
	}
	blocked, err := d.misfitBlockedPlacements(ctx, key, fileDocs, targets)
	if err != nil {
		return false, err
	}
	titles, err := d.rootTitles(ctx, key, &nodeStatsPlan{docs: docs}, fileDocs)
	if err != nil {
		return false, err
	}
	for i, m := range members {
		dec := decisions[i]
		for k, n := range dec.counts {
			j.Counts[k] += n
		}
		if f := dec.file; f != nil {
			switch {
			case blocked[m+"\x00"+f.concept.id] != "":
				j.Counts[placementsBlocked]++
			case docs[m] == nil || docs[m].root == "":
				j.Counts[placementsNoVector]++
			case d.proposePlacement(ctx, j, docs[m].root, titles[m], f):
				j.Counts[placementsFiled]++
			default:
				j.Counts[placementsRefused]++
			}
		}
		j.Doc = m
		if d.placementsJobStop != nil && d.placementsJobStop(m) {
			return true, nil
		}
	}
	return false, nil
}

// decide ranks member m at the level of each of its clusters and picks the deepest
// eligible ranking to file.
func (r *placementsRun) decide(m string, vecs map[string]nodestats.Vector, margins map[int]float64) placementDecision {
	dec := placementDecision{counts: map[string]int{}}
	v, ok := vecs[m]
	if !ok {
		dec.counts[placementsNoVector]++
		return dec
	}
	var eligible []*placementRanking
	for _, cid := range r.memberOf[m] {
		c := r.concepts[cid]
		thr, on := margins[c.level]
		if !on {
			dec.counts[placementsLevelOff]++
			continue
		}
		rk, ok := r.rank(c, v)
		switch {
		case !ok:
			dec.counts[placementsNoVector]++
		case rk.concept != c:
			dec.counts[placementsNotNearest]++
		case rk.margin < thr:
			dec.counts[placementsBelowMargin]++
		default:
			eligible = append(eligible, rk)
		}
	}
	if len(eligible) == 0 {
		return dec
	}
	sort.SliceStable(eligible, func(a, b int) bool { return eligible[a].concept.level > eligible[b].concept.level })
	dec.file = eligible[0]
	if n := len(eligible) - 1; n > 0 {
		dec.counts[placementsNarrower] += n
	}
	return dec
}

// rank compares v with the centroids of c's group (c and its siblings drawn from the
// draft): the nearest, the second, and the margin between them (the nearest's cosine
// alone when there is no second). ok is false when no centroid can be compared.
func (r *placementsRun) rank(c *placementsConcept, v nodestats.Vector) (*placementRanking, bool) {
	type scored struct {
		c   *placementsConcept
		sim float64
	}
	var ss []scored
	for _, o := range r.groups[c.group] {
		if o.centroid == nil {
			continue
		}
		if s, ok := cosine32(v, o.centroid); ok {
			ss = append(ss, scored{o, s})
		}
	}
	if len(ss) == 0 {
		return nil, false
	}
	sort.SliceStable(ss, func(a, b int) bool {
		if ss[a].sim != ss[b].sim {
			return ss[a].sim > ss[b].sim
		}
		return ss[a].c.id < ss[b].c.id
	})
	rk := &placementRanking{concept: ss[0].c, nearest: ss[0].sim, margin: ss[0].sim}
	if len(ss) > 1 {
		rk.second, rk.secSim, rk.margin = ss[1].c, ss[1].sim, ss[0].sim-ss[1].sim
	}
	return rk, true
}

// proposePlacement files one placement through propose_statement, as
// proposeAssignment does, and reports whether it was filed.
func (d *Document) proposePlacement(ctx context.Context, j *ontologyJob, root, rootTitle string, rk *placementRanking) bool {
	conf := math.Min(1, math.Max(0, rk.margin))
	attrs := map[string]any{"assigned_by": "cluster", "job": j.ID, "draft": j.From[0], "level": rk.concept.level,
		"margin": rk.margin, "nearest_similarity": rk.nearest}
	if rk.second != nil {
		attrs["second"], attrs["second_similarity"] = rk.second.id, rk.secSim
	}
	in := docInput{
		Op: "propose_statement", Scope: "tenant", FromID: root, ToID: rk.concept.id, Kind: "subject",
		Confidence: &conf, edgeMethod: clusterPlacementsMethod, proposeOnly: true, Attributes: attrs,
		Evidence: misfitEvidence(root, rootTitle),
	}
	res, err := d.executeInput(ctx, in, nil)
	return err == nil && !res.IsError
}
