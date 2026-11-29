package builtin

// document_measure_declared_read.go — reading a declared measure (RFC GM 6A.8, 6A.9,
// plan P8.2): Document op=measure with a declared measure's name.
//
// WHAT A POINT SHOWS. sum is the period's own sum as stored (document_measure_declared.go).
// value is what the measure shows: with @decay, the decayed sum of every stored period
// up to and including this one, taken at the reference moment (each period's own end,
// or as_of when given: RFC GM 6A.8 "as_of is the moment a decayed value is taken at"),
// each period weighted by 2^(-age/half-life) where age runs from the period's end; then
// @scale, clamp(x/per, -1, 1) mapped linearly onto [lo, hi]. Without @decay a point is
// its own period's sum. Neither is stored, so changing them recomputes nothing.
// shown_at reads the rows as stored at a past moment, as for the built-in series.
//
// explain: true adds, for one point (the node's latest in the range), the stored
// contributions term by term — they sum to the stored sum, less what the cap left out
// (rest) — its issues, and the sensitivity: per factor, the value the point would show
// with that factor held at 1, and how far that moves it.
//
// ACCESS (RFC GM 6A.9). Only a member of the measure's @acl group reads it, and the
// group must exist now: groups live outside the ontology document, so the cached read
// cannot hold the answer (P8.1 decision 1). Every refusal comes before any point is
// read. The points are computed over every member whoever asks, so they are the same
// to every reader of the group; a term's member title is shown only to a reader who may
// read that member, the rest seeing its contribution and not its text.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// declaredAnswer is op=measure's answer for a declared measure.
type declaredAnswer struct {
	Measure     string `json:"measure"`
	Declared    bool   `json:"declared"`
	InForce     bool   `json:"in_force"`
	EntryStatus string `json:"entry_status,omitempty"`
	Taxonomy    string `json:"taxonomy"`
	Period      string `json:"period"`
	DecayDays   int    `json:"decay_days,omitempty"`
	// Scale is @scale, applied to every value shown.
	Scale *memrank.MeasureScale `json:"scale,omitempty"`
	// ContentVersion is the ontology's content version now; each point carries the
	// one it was computed under.
	ContentVersion string               `json:"content_version,omitempty"`
	From           *int64               `json:"from,omitempty"`
	To             *int64               `json:"to,omitempty"`
	ShownAt        *int64               `json:"shown_at,omitempty"`
	AsOf           *int64               `json:"as_of,omitempty"`
	Nodes          []declaredNodeSeries `json:"nodes"`
	Explain        *declaredExplain     `json:"explain,omitempty"`
}

// declaredNodeSeries is one node's (and subject's) series.
type declaredNodeSeries struct {
	NodeID    string          `json:"node_id"`
	Name      string          `json:"name,omitempty"`
	Tag       string          `json:"tag,omitempty"`
	SubjectID string          `json:"subject_id,omitempty"`
	Retired   bool            `json:"retired,omitempty"`
	Points    []declaredPoint `json:"points"`
}

// declaredPoint is one period of a declared measure.
type declaredPoint struct {
	PeriodStart int64  `json:"period_start"`
	Label       string `json:"label"`
	// Value is what the measure shows: decay and scale applied.
	Value float64 `json:"value"`
	// Sum is the period's own sum as stored; DecayedSum the decayed sum Value scales.
	Sum            float64  `json:"sum"`
	DecayedSum     *float64 `json:"decayed_sum,omitempty"`
	Members        int      `json:"members"`
	Groups         int      `json:"groups"`
	ComputedAt     int64    `json:"computed_at"`
	ContentVersion string   `json:"content_version,omitempty"`
	// Issues are the members left out of the point and why; IssuesTotal counts them
	// all when the stored list was capped.
	Issues      []string `json:"issues,omitempty"`
	IssuesTotal int      `json:"issues_total,omitempty"`
}

// declaredExplain is one point term by term.
type declaredExplain struct {
	NodeID      string                `json:"node_id"`
	SubjectID   string                `json:"subject_id,omitempty"`
	PeriodStart int64                 `json:"period_start"`
	Label       string                `json:"label"`
	Sum         float64               `json:"sum"`
	Value       float64               `json:"value"`
	Terms       []declaredExplainTerm `json:"terms"`
	TermsTotal  int                   `json:"terms_total"`
	// Rest is the sum less the contributions listed: what the stored cap left out.
	Rest        float64                   `json:"rest"`
	Issues      []string                  `json:"issues,omitempty"`
	IssuesTotal int                       `json:"issues_total,omitempty"`
	Sensitivity []declaredSensitivityView `json:"sensitivity"`
}

// declaredExplainTerm is one member's term; Title only for a reader who may read it.
type declaredExplainTerm struct {
	declaredTerm
	Title string `json:"title,omitempty"`
}

// declaredSensitivityView is how far the point's value moves when one factor is held
// at 1: ValueWithout is the value it would show, Move the value less that.
type declaredSensitivityView struct {
	Factor       string  `json:"factor"`
	WithoutSum   float64 `json:"without_sum"`
	ValueWithout float64 `json:"value_without"`
	Move         float64 `json:"move"`
}

// isBuiltinSeries: name is one of the taxonomy's built-in series.
func isBuiltinSeries(name string) bool { return memrank.IsReservedMeasureName(name) }

// checkDeclaredMeasureInput refuses what a declared measure's read cannot answer,
// before anything is read.
func checkDeclaredMeasureInput(in docInput) *tools.Result {
	fail := func(msg, hint string) *tools.Result {
		r := errValidation(measureOp+": "+msg, hint)
		return &r
	}
	switch {
	case in.Compare != nil:
		return fail("compare orders nodes by share change, a built-in series; a declared measure has none", "Omit compare, or pass measure: share.")
	case in.Explain && in.Node == "":
		return fail("explain shows one point: it needs node", "Pass node (a concept's chunk id or tag) with explain.")
	case in.From != nil && in.To != nil && *in.To <= *in.From:
		return fail("a range's to must be after its from", "Pass from before to; to is exclusive.")
	}
	return nil
}

// declaredMeasureNamed is the measure of that name the read holds: the first, as a
// second of the same name is out of force.
func declaredMeasureNamed(read OntologyRead, name string) (memrank.OntologyMeasure, bool) {
	if !read.Confirmed {
		return memrank.OntologyMeasure{}, false
	}
	for _, m := range read.Measures {
		if m.Name == name {
			return m, true
		}
	}
	return memrank.OntologyMeasure{}, false
}

// measureDeclared is Document op=measure for a declared measure. Always the tenant scope.
func (d *Document) measureDeclared(ctx context.Context, in docInput) (tools.Result, error) {
	key, _, err := d.ontologyTenantKey(ctx)
	if err != nil {
		return docFail(measureOp, err), nil
	}
	if _, _, err := d.resolveScope(ctx, "tenant"); err != nil {
		return errPermission(measureOp+": permission: the measures are kept in the tenant scope, which this caller is not granted",
			"Ask an operator to grant the tenant scope in memory_scopes and sql_scopes."), nil
	}
	read, ok := d.tenantOntologyRead(ctx)
	if !ok {
		return errBusiness(measureOp+": the tenant ontology could not be read", "Retry the call; a store fault is usually transient."), nil
	}
	m, found := declaredMeasureNamed(read, in.Measure)
	if !found {
		return errValidation(fmt.Sprintf("%s: %q is not a built-in series, nor a measure the confirmed ontology declares", measureOp, in.Measure),
			"Pass count, share, shift or unplaced, or a measure describe_ontology lists under measures."), nil
	}
	if r := d.declaredReadAccess(ctx, m); r != nil {
		return *r, nil
	}
	acl := d.newDocACL(ctx, key)
	if read.DocumentID != "" && acl != nil {
		if r, err := acl.document(ctx, measureOp, "read", read.DocumentID); err != nil {
			return errFrom(measureOp+": "+err.Error(), err), nil
		} else if r != nil {
			return *r, nil
		}
	}
	targets, res := d.declaredTargets(ctx, key, read, m, in)
	if res != nil {
		return *res, nil
	}
	var shownAt int64
	if in.ShownAt != nil {
		shownAt = *in.ShownAt
	}
	ids := make([]string, len(targets))
	for i, t := range targets {
		ids[i] = t.id
	}
	stored, err := d.loadDeclaredPoints(ctx, key, shownAt, m.Name, ids, in.Subject)
	if err != nil {
		return errFrom(measureOp+": "+err.Error(), err), nil
	}
	ans := declaredAnswer{Measure: m.Name, Declared: true, InForce: m.InForce, EntryStatus: m.EntryStatus, Taxonomy: m.Taxonomy,
		DecayDays: m.DecayDays, Scale: m.Scale, ContentVersion: read.ContentVersion,
		From: in.From, To: in.To, ShownAt: in.ShownAt, AsOf: in.AsOf, Nodes: []declaredNodeSeries{}}
	if m.Period != nil {
		ans.Period = m.Period.Unit
	}
	rng := measureRange{From: in.From, To: in.To}
	for _, t := range targets {
		ans.Nodes = append(ans.Nodes, declaredSeriesOf(t, m, stored, rng, in.AsOf)...)
	}
	if in.Explain {
		ex, res, err := d.declaredExplainPoint(ctx, key, acl, m, ans.Nodes, stored, in.Subject)
		if err != nil {
			return errFrom(measureOp+": "+err.Error(), err), nil
		}
		if res != nil {
			return *res, nil
		}
		ans.Explain = ex
	}
	return jsonResult(ans)
}

// declaredReadAccess refuses a caller who may not read m: a measure naming no group, a
// group the tenant does not have now, a catalogue that cannot be read (fail closed), and
// a caller outside the group.
func (d *Document) declaredReadAccess(ctx context.Context, m memrank.OntologyMeasure) *tools.Result {
	refuse := func(msg, hint string) *tools.Result {
		r := errPermission(measureOp+": permission: "+msg, hint)
		return &r
	}
	if m.ACL == "" {
		return refuse(fmt.Sprintf("measure %q names no @acl group, so nobody may read it", m.Name), "Ask an operator to give the measure an @acl group.")
	}
	groups := d.loadPolicyGroups(ctx)
	if groups.fault {
		r := errBusiness(measureOp+": the tenant's groups could not be read, so access to the measure cannot be checked", "Retry the call; a store fault is usually transient.")
		return &r
	}
	if why := groups.issue(m.ACL); why != "" {
		return refuse(fmt.Sprintf("measure %q is read by its @acl group %q, which %s; nobody may read it until the group exists", m.Name, m.ACL, why),
			"Ask an operator to create the group, or to name an existing one in the measure's @acl.")
	}
	in, err := d.callerInGroup(ctx, groups, m.ACL)
	if err != nil {
		r := errBusiness(measureOp+": the caller's groups could not be read: "+err.Error(), "Retry the call; a store fault is usually transient.")
		return &r
	}
	if !in {
		return refuse(fmt.Sprintf("only members of the group %q may read measure %q", m.ACL, m.Name),
			"Ask an operator to add you to the group.")
	}
	return nil
}

// callerInGroup reports whether the caller's subject is in group, nested groups
// included: from its compiled access-control set when it has one (what its gates decide
// by), else from the tenant's stored and configured groups. A caller acting for no
// subject of this tenant is in no group.
func (d *Document) callerInGroup(ctx context.Context, groups policyGroups, group string) (bool, error) {
	subject, subjectTenant, eff := identitySubject(ctx)
	if subject == "" || subjectTenant != groups.tenant {
		return false, nil
	}
	if eff != nil && eff.Subject.ID == subject {
		return slices.Contains(eff.Subject.Groups, group), nil
	}
	direct, err := d.Store.GroupsOfSubject(ctx, groups.tenant, subject)
	if err != nil {
		return false, err
	}
	staticDirect, _ := groups.static.GroupsOf(groups.tenant, subject)
	closed, _ := authz.ClosureVia(groups.graph, append(direct, staticDirect...))
	return slices.Contains(closed, group), nil
}

// declaredTargets is the nodes a read answers for: node's, else every concept of the
// measure's taxonomy. A node no longer in force is read by its id when it has rows.
func (d *Document) declaredTargets(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, m memrank.OntologyMeasure, in docInput) ([]measureTarget, *tools.Result) {
	var concepts []measureTarget
	if s, ok := declaredScheme(read, m.Taxonomy); ok {
		for _, c := range s.Concepts {
			if c.ChunkID != "" && c.Tag != "" {
				concepts = append(concepts, measureTarget{id: c.ChunkID, kind: nodeKindConcept, name: c.Name, tag: c.Tag, scheme: s.Name})
			}
		}
	}
	if in.Node == "" {
		return concepts, nil
	}
	for _, t := range concepts {
		if t.id == in.Node || t.tag == in.Node {
			return []measureTarget{t}, nil
		}
	}
	stored, err := d.loadDeclaredPoints(ctx, key, 0, m.Name, []string{in.Node}, "")
	if err != nil {
		r := errFrom(measureOp+": "+err.Error(), err)
		return nil, &r
	}
	if len(stored) > 0 {
		return []measureTarget{{id: in.Node, retired: true}}, nil
	}
	r := errValidation(fmt.Sprintf("%s: no node %q in the taxonomy %q of measure %q", measureOp, in.Node, m.Taxonomy, m.Name),
		"Name a concept of the measure's taxonomy by its chunk id or tag (describe_ontology lists them).")
	return nil, &r
}

// declaredSeriesOf is t's series per subject from stored, within rng, with the shown
// values. A row that says the point holds nothing now is left out.
func declaredSeriesOf(t measureTarget, m memrank.OntologyMeasure, stored map[declaredKey]storedDeclared, rng measureRange, asOf *int64) []declaredNodeSeries {
	bySubject := map[string][]declaredKey{}
	for k, s := range stored {
		if k.node != t.id || s.empty() {
			continue
		}
		if !t.retired && m.Period != nil && k.period != m.Period.Unit {
			continue // rows of an earlier @period
		}
		bySubject[k.subject] = append(bySubject[k.subject], k)
	}
	subjects := make([]string, 0, len(bySubject))
	for s := range bySubject {
		subjects = append(subjects, s)
	}
	sort.Strings(subjects)
	var out []declaredNodeSeries
	for _, subj := range subjects {
		keys := bySubject[subj]
		sort.Slice(keys, func(i, j int) bool { return keys[i].start < keys[j].start })
		n := declaredNodeSeries{NodeID: t.id, Name: t.name, Tag: t.tag, SubjectID: subj, Retired: t.retired, Points: []declaredPoint{}}
		var all []declaredPoint
		for _, k := range keys {
			s := stored[k]
			all = append(all, declaredPoint{PeriodStart: k.start, Label: periodLabel(k.start, k.period), Sum: s.sum,
				Members: s.members, Groups: s.groups, ComputedAt: s.computedAt, ContentVersion: s.content,
				Issues: s.issues, IssuesTotal: s.issuesTotal})
		}
		period := ""
		if len(keys) > 0 {
			period = keys[0].period
		}
		shown := declaredShown(m, period, all, asOf)
		for _, p := range shown {
			if rng.holds(p.PeriodStart) {
				n.Points = append(n.Points, p)
			}
		}
		out = append(out, n)
	}
	return out
}

// declaredShown fills each point's shown value: the decayed sum of it and every earlier
// period at the reference moment (with @decay), then @scale. With asOf, points that
// start at or after it are left out and every point is taken at asOf.
func declaredShown(m memrank.OntologyMeasure, period string, pts []declaredPoint, asOf *int64) []declaredPoint {
	var out []declaredPoint
	for i := range pts {
		if asOf != nil && pts[i].PeriodStart >= *asOf {
			break
		}
		p := pts[i]
		x := p.Sum
		if m.DecayDays > 0 {
			ref := shiftPeriod(p.PeriodStart, period, 1)
			if asOf != nil {
				ref = *asOf
			}
			x = decayedSum(pts[:i+1], period, ref, m.DecayDays)
			dx := x
			p.DecayedSum = &dx
		}
		p.Value = scaleValue(m.Scale, x)
		out = append(out, p)
	}
	return out
}

// decayedSum is Σ sum·2^(-age/half-life) over pts, age from each period's end to ref
// (never negative: a period still open at ref counts whole).
func decayedSum(pts []declaredPoint, period string, ref int64, halfLifeDays int) float64 {
	h := float64(halfLifeDays) * 24 * 3600 * 1e9
	total := 0.0
	for _, p := range pts {
		age := math.Max(0, float64(ref-shiftPeriod(p.PeriodStart, period, 1)))
		total += p.Sum * math.Exp2(-age/h)
	}
	return total
}

// scaleValue is @scale: clamp(x/per, -1, 1) mapped linearly onto [lo, hi]; x itself
// without one.
func scaleValue(s *memrank.MeasureScale, x float64) float64 {
	if s == nil {
		return x
	}
	c := math.Max(-1, math.Min(1, x/s.Per))
	return s.Lo + (c+1)/2*(s.Hi-s.Lo)
}

// declaredExplainPoint explains the latest point of the one node read (and of the
// subject named, which a measure taken per subject needs): its stored terms, issues and
// sensitivity, as stored with the row read.
func (d *Document) declaredExplainPoint(ctx context.Context, key sqlmem.ScopeKey, acl *docACL, m memrank.OntologyMeasure,
	nodes []declaredNodeSeries, stored map[declaredKey]storedDeclared, subject string) (*declaredExplain, *tools.Result, error) {
	if m.Subject != nil && subject == "" {
		r := errValidation(measureOp+": explain shows one point, and this measure is taken per subject: it needs subject",
			"Pass subject (a subject's chunk id from the series) with explain.")
		return nil, &r, nil
	}
	var series *declaredNodeSeries
	for i := range nodes {
		if nodes[i].SubjectID == subject && len(nodes[i].Points) > 0 {
			series = &nodes[i]
		}
	}
	if series == nil {
		r := errBusiness(measureOp+": explain: the node holds no point in the range read", "Widen from/to, or run node_stats mode=compute first.")
		return nil, &r, nil
	}
	pt := series.Points[len(series.Points)-1]
	var k declaredKey
	for sk := range stored {
		if sk.node == series.NodeID && sk.subject == subject && sk.start == pt.PeriodStart {
			k = sk
		}
	}
	res, err := d.query(ctx, key, `SELECT terms, terms_total, issues, issues_total, sensitivity FROM measure_point_terms
		WHERE measure = ? AND node_id = ? AND subject_id = ? AND period_start = ? AND computed_at = ?`,
		m.Name, k.node, k.subject, k.start, pt.ComputedAt)
	if err != nil {
		return nil, nil, err
	}
	ex := &declaredExplain{NodeID: series.NodeID, SubjectID: subject, PeriodStart: pt.PeriodStart, Label: pt.Label,
		Sum: pt.Sum, Value: pt.Value, Terms: []declaredExplainTerm{}, Sensitivity: []declaredSensitivityView{}}
	if len(res.Rows) == 0 {
		return ex, nil, nil
	}
	r := res.Rows[0]
	var terms []declaredTerm
	var sens []declaredSensitivity
	_ = json.Unmarshal([]byte(asStr(r[0])), &terms) // written by the pass; malformed reads as none
	_ = json.Unmarshal([]byte(asStr(r[2])), &ex.Issues)
	_ = json.Unmarshal([]byte(asStr(r[4])), &sens)
	ex.TermsTotal, ex.IssuesTotal = asInt(r[1]), asInt(r[3])
	titles, err := d.readableTitles(ctx, key, acl, terms)
	if err != nil {
		return nil, nil, err
	}
	listed := 0.0
	for _, t := range terms {
		ex.Terms = append(ex.Terms, declaredExplainTerm{declaredTerm: t, Title: titles[t.Member]})
		listed += t.Contribution
	}
	ex.Rest = pt.Sum - listed
	decayed := pt.Sum
	if pt.DecayedSum != nil {
		decayed = *pt.DecayedSum
	}
	for _, s := range sens {
		without := scaleValue(m.Scale, decayed-pt.Sum+s.WithoutSum)
		ex.Sensitivity = append(ex.Sensitivity, declaredSensitivityView{Factor: s.Factor, WithoutSum: s.WithoutSum,
			ValueWithout: without, Move: pt.Value - without})
	}
	return ex, nil, nil
}

// readableTitles is the title of each term's member the caller may read; a member it
// may not read has none (RFC GM 6A.9: its contribution, not its text).
func (d *Document) readableTitles(ctx context.Context, key sqlmem.ScopeKey, acl *docACL, terms []declaredTerm) (map[string]string, error) {
	list, err := d.readableDocList(ctx, acl)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, t := range terms {
		if list.readable(t.Member) {
			ids = append(ids, t.Member)
		}
	}
	out := map[string]string{}
	for start := 0; start < len(ids); start += nodeStatsDocBatch {
		ph, args := inPlaceholders(ids[start:min(start+nodeStatsDocBatch, len(ids))])
		res, err := d.query(ctx, key, `SELECT d.id, c.title FROM documents d JOIN chunks c ON c.id = d.root_chunk_id WHERE d.id IN (`+ph+`)`, args...)
		if err != nil {
			return nil, err
		}
		for _, r := range res.Rows {
			out[asStr(r[0])] = asStr(r[1])
		}
	}
	return out, nil
}
