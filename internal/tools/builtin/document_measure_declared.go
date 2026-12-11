package builtin

// document_measure_declared.go — the pass stage of the declared measures (RFC GM 6A.4
// to 6A.6, plan P8.2): a stage of the node_stats pass that computes, per node of the
// measure's taxonomy (and per subject when @subject is set) and per period, the sum the
// Measures section declares, and stores it in measure_points beside the built-in series.
// Document op=measure reads it (document_measure_declared_read.go).
//
// THE VALUE (the syntax the owner confirmed on 2026-11-29, plan P8.0). A member is a
// document of the @members class (subclasses included) placed under a concept of the
// @taxonomy by a live subject statement from one of its chunks. Its value is the
// product of its factors, in the order written:
//
//   - placement.<q>: the qualifier on the member's subject statements to the concepts
//     the point's node covers (the node itself, and with @rollup the concepts under it);
//     several statements give their mean;
//   - member.<f>: a field of the member's root chunk;
//   - path <r>/….<f>: a field of what the relations reach from the member's root chunk,
//     step by step; several things reached give their mean;
//   - edge <r>/….<q>: a qualifier on the last relation of the path; several give their
//     mean;
//   - a constant.
//
// A factor that cannot be read for a member (the field is empty, nothing is reached,
// the value is not a number) takes that member out of the point: it contributes
// nothing and is listed under the point's issues with the factor's name. It is never a
// zero (TestMeasure_UnknownFactorPathIsAnIssueNotAZero).
//
// @distinct_by <r> max|mean|first combines the members related by r to one grouping
// thing before the sum: the largest value, the mean, or the earliest by the @period
// field; ties go to the lowest member id. A member r reaches nothing is a group of its
// own; one r reaches several things groups under the lowest id. With @rollup a member
// under two narrower concepts counts once in the broader node.
//
// WHAT IS STORED. The point's own sum before decay and scale, in measure_points, with
// members (those that contributed), groups (after @distinct_by), sources (= groups) and
// the content version it was computed under (ontology_content), so a re-weighting adds
// new rows and never relabels the old ones. Beside it, in measure_point_terms, the
// largest contributions (capped), the issues (capped) and the sensitivity of the sum to
// each factor. Decay and scale are applied when a point is read, never stored, and are
// not inputs: changing them recomputes nothing (RFC GM 6A.5).
//
// APPEND-ONLY, as the built-in series (document_measure.go): a row is appended only
// when the point's inputs hash differs from its latest stored row, and a point the
// state no longer yields gets an empty row. Its inputs hash covers the measure's
// computing directives and, per member, its id, date, group, factor values or issue —
// so a number changed on one source marks stale exactly the points it contributed to.
// The hash carries declaredFamily, never unrestrictedFamily, so no built-in reader or
// the built-in stage ever loads a declared row.
//
// WHO IS COUNTED (RFC GM 6A.9): every member, whoever asks or runs the pass; reading is
// what the measure's @acl group governs. A measure is computed only when it is in force,
// not retired, and its @acl group exists in the tenant now: groups live outside the
// ontology document, so the read cannot hold that answer (P8.1 decision 1).
//
// SQLite has one connection per scope: every read is made before the write
// transaction opens.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

const (
	// declaredFamily marks a declared measure's inputs hash. The built-in loaders
	// read only unrestrictedFamily rows, so they never see one.
	declaredFamily = "d1:"
	// declaredHashVersion is the version of what a declared row's inputs hash covers.
	declaredHashVersion = "declared/1"
	// declaredTermsCap and declaredIssuesCap bound what a point keeps for explain;
	// the counts beside them are whole.
	declaredTermsCap  = 200
	declaredIssuesCap = 50
)

// measurePointTermsDDL keeps, per declared point row, what explain shows: the largest
// contributions, the issues and the sensitivity (RFC GM 6A.5: "the largest
// contributions of each row of a declared measure are kept in a second table, capped").
// Keyed as measure_points is, append-only with it.
const measurePointTermsDDL = `CREATE TABLE IF NOT EXISTS measure_point_terms (
		measure TEXT NOT NULL, node_id TEXT NOT NULL, subject_id TEXT NOT NULL DEFAULT '',
		period_start BIGINT NOT NULL, computed_at BIGINT NOT NULL,
		terms TEXT NOT NULL, terms_total INTEGER NOT NULL,
		issues TEXT NOT NULL, issues_total INTEGER NOT NULL,
		sensitivity TEXT NOT NULL,
		PRIMARY KEY (measure, node_id, subject_id, period_start, computed_at))`

// declaredKey names one point of a declared measure.
type declaredKey struct {
	measure, node, subject, period string
	start                          int64
}

// declaredFactorValue is one factor of one member, as read.
type declaredFactorValue struct {
	Name  string  `json:"name"`
	Value float64 `json:"value"`
}

// declaredTerm is one member's part of a point: its factors, its value (their product)
// and its contribution — what it adds to the sum after @distinct_by (a max or first
// loser adds 0, a mean member adds its share of the group's mean).
type declaredTerm struct {
	Member       string                `json:"member_id"`
	Group        string                `json:"group_id,omitempty"`
	Factors      []declaredFactorValue `json:"factors"`
	Value        float64               `json:"value"`
	Contribution float64               `json:"contribution"`
}

// declaredSensitivity is the sum the point would have with one factor held at 1 (left
// out of every member's product), @distinct_by applied again.
type declaredSensitivity struct {
	Factor     string  `json:"factor"`
	WithoutSum float64 `json:"without_sum"`
}

// declaredRow is one point the current state yields.
type declaredRow struct {
	key                declaredKey
	sum                float64
	members, groups    int
	memberIDs          []string
	terms              []declaredTerm // every term, largest contribution first
	issues             []string
	sensitivity        []declaredSensitivity
	inputs             string
	empty              bool
	termsTotal, issueN int
}

// declaredMember is what the stage knows of one member document.
type declaredMember struct {
	id, root string
	date     int64
	// placed: concept id → the attributes of each live subject statement to it.
	placed   map[string][]map[string]any
	subjects []string // @subject: the subject chunk ids reached; nil without @subject
	group    string
	// fixed: the factors that do not depend on the node, by factor name.
	fixed map[string]factorRead
}

// factorRead is one factor read for one member: a number, or why there is none.
type factorRead struct {
	value float64
	ok    bool
	why   string
}

// DeclaredMeasuresReport is the declared stage's part of node_stats' answer.
type DeclaredMeasuresReport struct {
	Measures []declaredMeasureStatus `json:"measures"`
}

// declaredMeasureStatus is one declared measure in a pass.
type declaredMeasureStatus struct {
	Name string `json:"name"`
	// Computed is false when the measure is not computed in this pass; Reason says why.
	Computed bool   `json:"computed"`
	Reason   string `json:"reason,omitempty"`
	Fresh    int    `json:"fresh"`
	Stale    int    `json:"stale"`
	Missing  int    `json:"missing"`
	Written  int    `json:"written"`
	// Undated and NoSubject count the placed members left out of every point: no
	// readable @period date, or (with @subject) no subject reached.
	Undated   int `json:"undated,omitempty"`
	NoSubject int `json:"no_subject,omitempty"`
}

// declaredMeasures is the declared stage of a pass: it reports each declared measure
// and, with compute, appends the rows whose inputs changed. scheme narrows it to the
// measures of that taxonomy, as it narrows the pass. nil when the ontology declares no
// measure, so a pass over a tenant without one answers as before.
func (d *Document) declaredMeasures(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, scheme string, compute bool, now int64) (*DeclaredMeasuresReport, error) {
	if !read.Confirmed || len(read.Measures) == 0 {
		return nil, nil
	}
	rep := &DeclaredMeasuresReport{Measures: []declaredMeasureStatus{}}
	groups := d.loadPolicyGroups(ctx)
	var docs map[string]seriesDoc
	var write []declaredRow
	seen := map[string]bool{}
	for _, m := range read.Measures {
		if seen[m.Name] {
			continue // a second measure of a name is out of force; the first keeps it
		}
		seen[m.Name] = true
		if scheme != "" && !strings.EqualFold(m.Taxonomy, scheme) {
			continue
		}
		st := declaredMeasureStatus{Name: m.Name}
		if why := declaredNotComputed(m, groups); why != "" {
			st.Reason = why
			rep.Measures = append(rep.Measures, st)
			continue
		}
		if docs == nil {
			var err error
			if docs, err = d.loadSeriesDocs(ctx, key); err != nil {
				return nil, err
			}
		}
		rows, err := d.declaredMeasureRows(ctx, key, read, m, docs, &st)
		if err != nil {
			return nil, fmt.Errorf("measure %s: %w", m.Name, err)
		}
		stored, err := d.loadDeclaredPoints(ctx, key, 0, m.Name, nil, "")
		if err != nil {
			return nil, err
		}
		due := diffDeclared(rows, stored, &st)
		st.Computed = true
		if compute {
			write = append(write, due...)
			st.Written = len(due)
		}
		rep.Measures = append(rep.Measures, st)
	}
	if err := d.writeDeclaredPoints(ctx, key, write, now); err != nil {
		return nil, err
	}
	return rep, nil
}

// declaredNotComputed says why a measure is not computed now, "" when it is. Fail
// closed: a measure whose group cannot be checked is not computed.
func declaredNotComputed(m memrank.OntologyMeasure, groups policyGroups) string {
	switch {
	case m.EntryStatus != "":
		return "the measure is " + m.EntryStatus + ": its stored points stay readable, no new point is computed"
	case !m.InForce:
		return "the measure is out of force: " + strings.Join(m.Issues, "; ")
	case groups.fault:
		return "the tenant's groups could not be read, so the @acl group was not checked; run the pass again"
	}
	if why := groups.issue(m.ACL); why != "" {
		return "@acl " + strconv.Quote(m.ACL) + " " + why
	}
	return ""
}

// declaredScheme is the scheme a measure is taken on, as P8.1's check matches it.
func declaredScheme(read OntologyRead, name string) (memrank.OntologyScheme, bool) {
	for _, s := range read.Schemes {
		if strings.EqualFold(s.Name, name) || memrank.MirrorTag(s.Name, nil) == name {
			return s, true
		}
	}
	return memrank.OntologyScheme{}, false
}

// declaredMeasureRows computes every point the current state yields for m. Reads only.
func (d *Document) declaredMeasureRows(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, m memrank.OntologyMeasure,
	docs map[string]seriesDoc, st *declaredMeasureStatus) ([]declaredRow, error) {
	s, ok := declaredScheme(read, m.Taxonomy)
	if !ok {
		return nil, fmt.Errorf("no scheme %q", m.Taxonomy)
	}
	tagOf := map[string]string{}
	var conceptIDs []string
	for _, c := range s.Concepts {
		if c.ChunkID != "" && c.Tag != "" {
			tagOf[c.ChunkID] = c.Tag
			conceptIDs = append(conceptIDs, c.ChunkID)
		}
	}
	members, err := d.declaredMembers(ctx, key, read, m, docs, conceptIDs)
	if err != nil {
		return nil, err
	}
	byTag := map[string]string{}
	for id, tag := range tagOf {
		byTag[tag] = id
	}
	// Each member's contribution to each point, by point.
	type entry struct {
		mem    *declaredMember
		values []factorRead // in factor order
	}
	points := map[declaredKey][]entry{}
	for _, mem := range members {
		if mem.date == 0 {
			st.Undated++
			continue
		}
		subjects := []string{""}
		if m.Subject != nil {
			if subjects = mem.subjects; len(subjects) == 0 {
				st.NoSubject++
				continue
			}
		}
		start := periodStart(mem.date, m.Period.Unit)
		for node, covered := range declaredNodes(mem.placed, tagOf, byTag, m.Rollup) {
			values := make([]factorRead, len(m.Factors))
			for i, f := range m.Factors {
				if f.Kind == memrank.MeasureSourcePlacement {
					values[i] = placementFactor(mem.placed, covered, f.Qualifier)
				} else {
					values[i] = mem.fixed[f.Name]
				}
			}
			for _, subj := range subjects {
				k := declaredKey{measure: m.Name, node: node, subject: subj, period: m.Period.Unit, start: start}
				points[k] = append(points[k], entry{mem: mem, values: values})
			}
		}
	}
	decl := declaredInputsDecl(m)
	rows := make([]declaredRow, 0, len(points))
	for k, entries := range points {
		evals := make([]declaredEval, 0, len(entries))
		for _, e := range entries {
			evals = append(evals, declaredEval{member: e.mem.id, group: e.mem.group, date: e.mem.date, values: e.values})
		}
		rows = append(rows, buildDeclaredRow(k, m, decl, evals))
	}
	sort.Slice(rows, func(i, j int) bool { return declaredKeyLess(rows[i].key, rows[j].key) })
	return rows, nil
}

// declaredNodes is, for one member, each node it counts under and the concepts placed
// under that node it reaches it through (whose subject statements a placement factor
// reads). With rollup every broader concept of a placed one counts it, once.
func declaredNodes(placed map[string][]map[string]any, tagOf, byTag map[string]string, rollup bool) map[string][]string {
	out := map[string][]string{}
	for cid := range placed {
		tag := tagOf[cid]
		if tag == "" {
			continue
		}
		if !rollup {
			out[cid] = append(out[cid], cid)
			continue
		}
		for p := tag; ; {
			if id, ok := byTag[p]; ok {
				out[id] = append(out[id], cid)
			}
			i := strings.LastIndex(p, "/")
			if i < 0 {
				break
			}
			p = p[:i]
		}
	}
	for id := range out {
		sort.Strings(out[id])
	}
	return out
}

// placementFactor reads qualifier q off the member's subject statements to the covered
// concepts: the mean of those that carry a number.
func placementFactor(placed map[string][]map[string]any, covered []string, q string) factorRead {
	var vals []float64
	for _, cid := range covered {
		for _, attrs := range placed[cid] {
			if v, ok := measureNumber(attrs[q]); ok {
				vals = append(vals, v)
			}
		}
	}
	if len(vals) == 0 {
		return factorRead{why: "no subject statement to the node carries a number in " + q}
	}
	return factorRead{value: mean(vals), ok: true}
}

func mean(vs []float64) float64 {
	s := 0.0
	for _, v := range vs {
		s += v
	}
	return s / float64(len(vs))
}

// measureNumber reads a stored JSON value as a finite number: a JSON number, or a
// string that parses as one (the field check takes both).
func measureNumber(v any) (float64, bool) {
	var f float64
	switch x := v.(type) {
	case float64:
		f = x
	case json.Number:
		var err error
		if f, err = x.Float64(); err != nil {
			return 0, false
		}
	case string:
		var err error
		if f, err = strconv.ParseFloat(strings.TrimSpace(x), 64); err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// measureDate reads a date field as unix nanos: the layouts the field check takes, or a
// number of unix seconds. 0 when it does not read.
func measureDate(v any) int64 {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Abs(x) > 1e11 {
			return 0
		}
		return int64(x) * int64(time.Second)
	case string:
		s := strings.TrimSpace(x)
		for _, layout := range []string{"2006-01-02", time.RFC3339, time.RFC3339Nano, "2006-01"} {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UnixNano()
			}
		}
	}
	return 0
}

// declaredEval is one member at one point: its factor reads in factor order.
type declaredEval struct {
	member, group string
	date          int64
	values        []factorRead
}

// buildDeclaredRow combines the members of one point into its row.
func buildDeclaredRow(k declaredKey, m memrank.OntologyMeasure, decl string, evals []declaredEval) declaredRow {
	sort.Slice(evals, func(i, j int) bool { return evals[i].member < evals[j].member })
	row := declaredRow{key: k}
	var ok []declaredEval
	lines := make([]string, 0, len(evals))
	for _, e := range evals {
		line := fmt.Sprintf("%s %d %s", e.member, e.date, e.group)
		bad := false
		for i, v := range e.values {
			name := m.Factors[i].Name
			if !v.ok {
				bad = true
				row.issues = append(row.issues, fmt.Sprintf("member %s: factor %s cannot be read (%s)", e.member, name, v.why))
				line += " " + name + "=? " + v.why
				continue
			}
			line += " " + name + "=" + strconv.FormatFloat(v.value, 'g', -1, 64)
		}
		lines = append(lines, line)
		if !bad {
			ok = append(ok, e)
			row.memberIDs = append(row.memberIDs, e.member)
		}
	}
	row.issueN = len(row.issues)
	row.terms, row.sum, row.groups = combineDeclared(m, ok, -1)
	row.members = len(ok)
	row.termsTotal = len(row.terms)
	for i, f := range m.Factors {
		_, without, _ := combineDeclared(m, ok, i)
		row.sensitivity = append(row.sensitivity, declaredSensitivity{Factor: f.Name, WithoutSum: without})
	}
	row.inputs = declaredHash(k, decl, lines)
	return row
}

// combineDeclared applies @distinct_by and sums: the terms (largest contribution
// first, ties by member id), the sum and the number of groups. skip >= 0 holds that
// factor at 1 (the sensitivity's sum).
func combineDeclared(m memrank.OntologyMeasure, evals []declaredEval, skip int) ([]declaredTerm, float64, int) {
	terms := make([]declaredTerm, len(evals))
	byGroup := map[string][]int{}
	var order []string
	for i, e := range evals {
		t := declaredTerm{Member: e.member, Value: 1}
		for j, v := range e.values {
			t.Factors = append(t.Factors, declaredFactorValue{Name: m.Factors[j].Name, Value: v.value})
			if j != skip {
				t.Value *= v.value
			}
		}
		g := "member:" + e.member
		if m.DistinctBy != nil && e.group != "" {
			g, t.Group = e.group, e.group
		}
		terms[i] = t
		if _, seen := byGroup[g]; !seen {
			order = append(order, g)
		}
		byGroup[g] = append(byGroup[g], i)
	}
	combine := ""
	if m.DistinctBy != nil {
		combine = m.DistinctBy.Combine
	}
	sum := 0.0
	for _, g := range order {
		idx := byGroup[g] // ascending member id: evals are sorted
		switch combine {
		case "mean":
			for _, i := range idx {
				terms[i].Contribution = terms[i].Value / float64(len(idx))
			}
		case "max", "first":
			win := idx[0]
			for _, i := range idx[1:] {
				if combine == "max" && terms[i].Value > terms[win].Value ||
					combine == "first" && evals[i].date < evals[win].date {
					win = i
				}
			}
			terms[win].Contribution = terms[win].Value
		default:
			terms[idx[0]].Contribution = terms[idx[0]].Value
		}
		for _, i := range idx {
			sum += terms[i].Contribution
		}
	}
	sort.SliceStable(terms, func(i, j int) bool {
		a, b := math.Abs(terms[i].Contribution), math.Abs(terms[j].Contribution)
		if a != b {
			return a > b
		}
		return terms[i].Member < terms[j].Member
	})
	return terms, sum, len(order)
}

// declaredInputsDecl is the part of a measure's declaration its values are computed
// from: not its name's meaning, @decay, @scale or @acl, which a read applies (RFC GM
// 6A.5: changing the half-life or the scale recomputes nothing).
func declaredInputsDecl(m memrank.OntologyMeasure) string {
	b, _ := json.Marshal(struct {
		Taxonomy   string                   `json:"taxonomy"`
		Members    string                   `json:"members"`
		Subject    *memrank.MeasureSubject  `json:"subject"`
		Period     *memrank.MeasurePeriod   `json:"period"`
		Factors    []memrank.MeasureFactor  `json:"factors"`
		DistinctBy *memrank.MeasureDistinct `json:"distinct_by"`
		Rollup     bool                     `json:"rollup"`
	}{m.Taxonomy, m.Members, m.Subject, m.Period, m.Factors, m.DistinctBy, m.Rollup})
	return string(b)
}

func declaredHash(k declaredKey, decl string, lines []string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\n%s\n%s\n%s %s %d\n%s\n", declaredHashVersion, k.measure, k.node, k.subject, k.period, k.start, decl)
	for _, l := range lines {
		fmt.Fprintf(h, "%s\n", l)
	}
	return declaredFamily + hex.EncodeToString(h.Sum(nil))
}

func declaredKeyLess(a, b declaredKey) bool {
	if a.node != b.node {
		return a.node < b.node
	}
	if a.subject != b.subject {
		return a.subject < b.subject
	}
	return a.start < b.start
}

// declaredMembers reads every member of m placed under one of conceptIDs: its
// placements, root fields, date, subjects, group and node-independent factors.
func (d *Document) declaredMembers(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, m memrank.OntologyMeasure,
	docs map[string]seriesDoc, conceptIDs []string) ([]*declaredMember, error) {
	classes := describeOntologyRead(read).Classes
	aliases := memrank.TenantClassAliases(read.Terms, read.Confirmed)
	memberClass := projectedClasses([]string{m.Members}, classes)
	byID := map[string]*declaredMember{}
	err := d.eachPlacement(ctx, key, conceptIDs, func(conceptID, docID string, attrs map[string]any) {
		sd, ok := docs[docID]
		if !ok || docID == read.DocumentID || !classIn(memberClass, aliases.Resolve(sd.typ)) {
			return
		}
		mem := byID[docID]
		if mem == nil {
			mem = &declaredMember{id: docID, root: sd.root, placed: map[string][]map[string]any{}, fixed: map[string]factorRead{}}
			byID[docID] = mem
		}
		mem.placed[conceptID] = append(mem.placed[conceptID], attrs)
	})
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]*declaredMember, 0, len(ids))
	hops := newHopCache(d, key)
	for _, id := range ids {
		mem := byID[id]
		fields, err := d.chunkFields(ctx, key, mem.root)
		if err != nil {
			return nil, err
		}
		mem.date = measureDate(fields[m.Period.Field])
		if err := d.declaredMemberLinks(ctx, hops, read, m, mem, classes, aliases); err != nil {
			return nil, err
		}
		for _, f := range m.Factors {
			if f.Kind == memrank.MeasureSourcePlacement {
				continue
			}
			r, err := d.fixedFactor(ctx, key, hops, f, mem.root, fields)
			if err != nil {
				return nil, err
			}
			mem.fixed[f.Name] = r
		}
		out = append(out, mem)
	}
	return out, nil
}

// declaredMemberLinks fills a member's subjects (@subject) and group (@distinct_by).
func (d *Document) declaredMemberLinks(ctx context.Context, hops *hopCache, read OntologyRead, m memrank.OntologyMeasure,
	mem *declaredMember, classes []describedClass, aliases memrank.ClassAliases) error {
	if m.DistinctBy != nil {
		next, err := hops.from(ctx, m.DistinctBy.Relation, []string{mem.root})
		if err != nil {
			return err
		}
		if len(next) > 0 {
			mem.group = next[0].to // the lowest id reached
		}
	}
	if m.Subject == nil {
		return nil
	}
	next, err := hops.from(ctx, m.Subject.Relation, []string{mem.root})
	if err != nil {
		return err
	}
	want := projectedClasses([]string{m.Subject.Class}, classes)
	var targets []string
	for _, h := range next {
		targets = append(targets, h.to)
	}
	typed, err := d.chunkClasses(ctx, hops.key, targets)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, h := range next {
		if seen[h.to] {
			continue
		}
		for _, typ := range typed[h.to] {
			if classIn(want, aliases.Resolve(typ)) {
				seen[h.to] = true
				mem.subjects = append(mem.subjects, h.to)
				break
			}
		}
	}
	return nil
}

// fixedFactor reads a factor that does not depend on the node.
func (d *Document) fixedFactor(ctx context.Context, key sqlmem.ScopeKey, hops *hopCache, f memrank.MeasureFactor, root string, fields map[string]any) (factorRead, error) {
	switch f.Kind {
	case memrank.MeasureSourceConstant:
		if f.Value == nil {
			return factorRead{why: "the constant is missing"}, nil
		}
		return factorRead{value: *f.Value, ok: true}, nil
	case memrank.MeasureSourceMember:
		v, ok := measureNumber(fields[f.Field])
		if !ok {
			return factorRead{why: "the member's " + f.Field + " is empty or not a number"}, nil
		}
		return factorRead{value: v, ok: true}, nil
	}
	frontier := []string{root}
	steps := f.Path
	if f.Kind == memrank.MeasureSourceEdge {
		steps = f.Path[:len(f.Path)-1]
	}
	for _, rel := range steps {
		next, err := hops.from(ctx, rel, frontier)
		if err != nil {
			return factorRead{}, err
		}
		frontier = hopTargets(next)
		if len(frontier) == 0 {
			return factorRead{why: "nothing is reached along " + rel}, nil
		}
	}
	var vals []float64
	if f.Kind == memrank.MeasureSourceEdge {
		last := f.Path[len(f.Path)-1]
		next, err := hops.from(ctx, last, frontier)
		if err != nil {
			return factorRead{}, err
		}
		if len(next) == 0 {
			return factorRead{why: "nothing is reached along " + last}, nil
		}
		for _, h := range next {
			if v, ok := measureNumber(h.attrs[f.Qualifier]); ok {
				vals = append(vals, v)
			}
		}
		if len(vals) == 0 {
			return factorRead{why: "no " + last + " relation reached carries a number in " + f.Qualifier}, nil
		}
		return factorRead{value: mean(vals), ok: true}, nil
	}
	for _, id := range frontier {
		fs, err := d.chunkFields(ctx, key, id)
		if err != nil {
			return factorRead{}, err
		}
		if v, ok := measureNumber(fs[f.Field]); ok {
			vals = append(vals, v)
		}
	}
	if len(vals) == 0 {
		return factorRead{why: "nothing reached has a number in " + f.Field}, nil
	}
	return factorRead{value: mean(vals), ok: true}, nil
}

// chunkFields reads a chunk's fields as a map; an absent chunk or field set is empty.
func (d *Document) chunkFields(ctx context.Context, key sqlmem.ScopeKey, chunkID string) (map[string]any, error) {
	cb, err := d.readBody(ctx, store.MemoryScopeTenant, key, chunkID)
	if err != nil {
		return nil, fmt.Errorf("the fields of chunk %s: %w", chunkID, err)
	}
	out := map[string]any{}
	if len(cb.Fields) > 0 {
		_ = json.Unmarshal(cb.Fields, &out) // a malformed field set reads as empty: an issue, never a zero
	}
	return out, nil
}

// chunkClasses is, per chunk id, the classes it is of: its own type and its
// document's.
func (d *Document) chunkClasses(ctx context.Context, key sqlmem.ScopeKey, ids []string) (map[string][]string, error) {
	out := map[string][]string{}
	for start := 0; start < len(ids); start += nodeStatsDocBatch {
		ph, args := inPlaceholders(ids[start:min(start+nodeStatsDocBatch, len(ids))])
		res, err := d.query(ctx, key, `SELECT c.id, c.type, doc.type FROM chunks c
			LEFT JOIN documents doc ON doc.deleted_at IS NULL AND doc.id = c.document_id WHERE c.deleted_at IS NULL AND c.id IN (`+ph+`)`, args...)
		if err != nil {
			return nil, err
		}
		for _, r := range res.Rows {
			for _, t := range []string{asStr(r[1]), asStr(r[2])} {
				if t != "" {
					out[asStr(r[0])] = append(out[asStr(r[0])], t)
				}
			}
		}
	}
	return out, nil
}

// eachPlacement hands fn each live subject statement from a chunk of a document to one
// of conceptIDs, with its qualifiers. The membership rule is eachConceptMember's.
func (d *Document) eachPlacement(ctx context.Context, key sqlmem.ScopeKey, conceptIDs []string, fn func(conceptID, docID string, attrs map[string]any)) error {
	kinds, _ := d.expandKindFilter(ctx, []string{"subject"})
	kph, kargs := inPlaceholders(kinds)
	live, largs := statementVisibility{}.clause()
	for start := 0; start < len(conceptIDs); start += ontologyCountConceptBatch {
		iph, iargs := inPlaceholders(conceptIDs[start:min(start+ontologyCountConceptBatch, len(conceptIDs))])
		stmt := `SELECT e.id, e.to_id, c.document_id, e.attributes FROM chunk_edges e
		           JOIN chunks c ON c.deleted_at IS NULL AND c.id = e.from_id
		          WHERE e.kind IN (` + kph + `) AND e.to_id IN (` + iph + `) AND ` + live + ` AND e.id > ?
		          ORDER BY e.id LIMIT ?`
		after := ""
		for {
			args := append(append(append(append([]any{}, kargs...), iargs...), largs...), after, searchFilterPage)
			res, err := d.query(ctx, key, stmt, args...)
			if err != nil {
				return err
			}
			for _, r := range res.Rows {
				fn(asStr(r[1]), asStr(r[2]), edgeAttrs(r[3]))
			}
			if len(res.Rows) == 0 || (!res.Truncated && len(res.Rows) < searchFilterPage) {
				break
			}
			after = asStr(res.Rows[len(res.Rows)-1][0])
		}
	}
	return nil
}

// classIn reports whether class is in set, ignoring case: a class set is keyed as the
// class list spells a name, and a stored type need not share that spelling.
func classIn(set map[string]bool, class string) bool {
	if set[class] {
		return true
	}
	for c := range set {
		if strings.EqualFold(c, class) {
			return true
		}
	}
	return false
}

func edgeAttrs(v any) map[string]any {
	out := map[string]any{}
	if s := asStr(v); s != "" {
		_ = json.Unmarshal([]byte(s), &out) // malformed qualifiers read as none
	}
	return out
}

// hop is one live relation from a chunk.
type hop struct {
	to    string
	attrs map[string]any
}

// hopCache reads the live relations of one kind from chunks, once per (kind, chunk)
// for the pass: members share the things they reach (an outlet, a story).
type hopCache struct {
	d    *Document
	key  sqlmem.ScopeKey
	seen map[string][]hop // kind \x00 from → relations, sorted by target id
}

func newHopCache(d *Document, key sqlmem.ScopeKey) *hopCache {
	return &hopCache{d: d, key: key, seen: map[string][]hop{}}
}

// from is the relations of kind (its declared sub-kinds included) leaving any of ids,
// sorted by target id then statement order.
func (c *hopCache) from(ctx context.Context, kind string, ids []string) ([]hop, error) {
	var need []string
	for _, id := range ids {
		if _, ok := c.seen[kind+"\x00"+id]; !ok {
			need = append(need, id)
		}
	}
	if len(need) > 0 {
		kinds, _ := c.d.expandKindFilter(ctx, []string{kind})
		kph, kargs := inPlaceholders(kinds)
		live, largs := statementVisibility{}.clause()
		for start := 0; start < len(need); start += nodeStatsDocBatch {
			part := need[start:min(start+nodeStatsDocBatch, len(need))]
			for _, id := range part {
				c.seen[kind+"\x00"+id] = []hop{}
			}
			iph, iargs := inPlaceholders(part)
			// Keyset-paged on the statement id, so the operator's row cap never cuts a
			// thing's relations silently; hops are ordered by target below.
			after := ""
			for {
				args := append(append(append(append([]any{}, kargs...), iargs...), largs...), after, searchFilterPage)
				res, err := c.d.query(ctx, c.key, `SELECT e.id, e.from_id, e.to_id, e.attributes FROM chunk_edges e
					WHERE e.kind IN (`+kph+`) AND e.from_id IN (`+iph+`) AND `+live+` AND e.id > ? ORDER BY e.id LIMIT ?`, args...)
				if err != nil {
					return nil, err
				}
				for _, r := range res.Rows {
					k := kind + "\x00" + asStr(r[1])
					c.seen[k] = append(c.seen[k], hop{to: asStr(r[2]), attrs: edgeAttrs(r[3])})
				}
				if len(res.Rows) == 0 || (!res.Truncated && len(res.Rows) < searchFilterPage) {
					break
				}
				after = asStr(res.Rows[len(res.Rows)-1][0])
			}
		}
	}
	var out []hop
	for _, id := range ids {
		out = append(out, c.seen[kind+"\x00"+id]...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].to < out[j].to })
	return out, nil
}

// hopTargets is the distinct targets of hops, sorted.
func hopTargets(hs []hop) []string {
	seen := map[string]bool{}
	for _, h := range hs {
		seen[h.to] = true
	}
	return sortedSet(seen)
}

// storedDeclared is the latest stored row of one declared point.
type storedDeclared struct {
	sum                     float64
	members, groups         int
	inputs, content         string
	computedAt              int64
	issues                  []string
	issuesTotal, termsTotal int
}

// empty: a row that says the point holds no value now (members 0 and no issue).
func (s storedDeclared) empty() bool { return s.members == 0 && s.issuesTotal == 0 }

// diffDeclared compares the rows the state yields with the stored ones and returns the
// rows to append: missing and changed points, and an empty row for each stored point
// with a value the state no longer yields.
func diffDeclared(rows []declaredRow, stored map[declaredKey]storedDeclared, st *declaredMeasureStatus) []declaredRow {
	var out []declaredRow
	yielded := map[declaredKey]bool{}
	for _, r := range rows {
		yielded[r.key] = true
		s, ok := stored[r.key]
		switch {
		case !ok:
			st.Missing++
			out = append(out, r)
		case s.inputs != r.inputs:
			st.Stale++
			out = append(out, r)
		default:
			st.Fresh++
		}
	}
	var gone []declaredKey
	for k, s := range stored {
		if !yielded[k] && !s.empty() {
			gone = append(gone, k)
		}
	}
	sort.Slice(gone, func(i, j int) bool { return declaredKeyLess(gone[i], gone[j]) })
	for _, k := range gone {
		st.Stale++
		out = append(out, declaredRow{key: k, empty: true, inputs: declaredHash(k, "empty", nil)})
	}
	return out
}

// writeDeclaredPoints appends rows and their terms in one transaction. ON CONFLICT DO
// NOTHING, as writeMeasurePoints: two passes may append the same row.
func (d *Document) writeDeclaredPoints(ctx context.Context, key sqlmem.ScopeKey, rows []declaredRow, now int64) error {
	if len(rows) == 0 {
		return nil
	}
	// Before the transaction: the ontology is read on the tenant scope, which may be
	// this one, and a SQLite scope has one connection.
	content := d.ontologyContentArg(ctx)
	return d.withSqlTxn(ctx, key, func(txnID string) error {
		for _, r := range rows {
			k := r.key
			if err := d.execTxn(ctx, txnID, `INSERT INTO measure_points (measure, node_id, subject_id, period_start, period,
				value_sum, members, groups, sources, basis, fallback_share, inputs_sha256, members_sha256, computed_at, ontology_content)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?, ?, ?)
				ON CONFLICT (measure, node_id, subject_id, period_start, computed_at) DO NOTHING`,
				k.measure, k.node, k.subject, k.start, k.period, r.sum, r.members, r.groups, r.groups,
				r.inputs, membersHash(r.memberIDs), now, content); err != nil {
				return fmt.Errorf("measure_points %s %s %d: %w", k.measure, k.node, k.start, err)
			}
			terms, issues, sens := r.terms, r.issues, r.sensitivity
			if len(terms) > declaredTermsCap {
				terms = terms[:declaredTermsCap]
			}
			if len(issues) > declaredIssuesCap {
				issues = issues[:declaredIssuesCap]
			}
			tj, _ := json.Marshal(nonNilTerms(terms))
			ij, _ := json.Marshal(nonNilStrings(issues))
			sj, _ := json.Marshal(nonNilSens(sens))
			if err := d.execTxn(ctx, txnID, `INSERT INTO measure_point_terms (measure, node_id, subject_id, period_start, computed_at,
				terms, terms_total, issues, issues_total, sensitivity) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (measure, node_id, subject_id, period_start, computed_at) DO NOTHING`,
				k.measure, k.node, k.subject, k.start, now, string(tj), r.termsTotal, string(ij), r.issueN, string(sj)); err != nil {
				return fmt.Errorf("measure_point_terms %s %s %d: %w", k.measure, k.node, k.start, err)
			}
		}
		return nil
	})
}

func nonNilTerms(t []declaredTerm) []declaredTerm {
	if t == nil {
		return []declaredTerm{}
	}
	return t
}

func nonNilSens(s []declaredSensitivity) []declaredSensitivity {
	if s == nil {
		return []declaredSensitivity{}
	}
	return s
}

// loadDeclaredPoints reads, per point of measure, the latest stored row computed at or
// before shownAt (0: the latest), with its issues. nodes (nil: all) narrows it, and
// subject ("" : every subject) too. Keyset-paged. Only declaredFamily rows exist for it.
func (d *Document) loadDeclaredPoints(ctx context.Context, key sqlmem.ScopeKey, shownAt int64, measure string, nodes []string, subject string) (map[declaredKey]storedDeclared, error) {
	if shownAt <= 0 {
		shownAt = 1<<63 - 1
	}
	filter, fargs := "", []any{}
	if len(nodes) > 0 {
		ph, args := inPlaceholders(nodes)
		filter += ` AND m.node_id IN (` + ph + `)`
		fargs = append(fargs, args...)
	}
	if subject != "" {
		filter += ` AND m.subject_id = ?`
		fargs = append(fargs, subject)
	}
	stmt := `SELECT m.node_id, m.subject_id, m.period, m.period_start, m.value_sum, m.members, m.groups,
			m.inputs_sha256, m.ontology_content, m.computed_at, t.issues, t.issues_total, t.terms_total
		FROM measure_points m
		LEFT JOIN measure_point_terms t ON t.measure = m.measure AND t.node_id = m.node_id AND t.subject_id = m.subject_id
		     AND t.period_start = m.period_start AND t.computed_at = m.computed_at
		WHERE m.measure = ? AND m.computed_at <= ? AND m.inputs_sha256 LIKE ?` + filter + `
		  AND (m.node_id, m.subject_id, m.period, m.period_start) > (?, ?, ?, ?)
		  AND m.computed_at = (SELECT max(x.computed_at) FROM measure_points x
		        WHERE x.measure = m.measure AND x.node_id = m.node_id AND x.subject_id = m.subject_id
		          AND x.period = m.period AND x.period_start = m.period_start AND x.computed_at <= ?
		          AND x.inputs_sha256 LIKE ?)
		ORDER BY m.node_id, m.subject_id, m.period, m.period_start LIMIT ?`
	family := declaredFamily + "%"
	out := map[declaredKey]storedDeclared{}
	after := declaredKey{start: -1 << 63}
	for {
		args := append(append([]any{measure, shownAt, family}, fargs...), after.node, after.subject, after.period, after.start, shownAt, family, measurePointsPage)
		res, err := d.query(ctx, key, stmt, args...)
		if err != nil {
			return nil, err
		}
		for _, r := range res.Rows {
			k := declaredKey{measure: measure, node: asStr(r[0]), subject: asStr(r[1]), period: asStr(r[2]), start: asInt64Val(r[3])}
			s := storedDeclared{members: asInt(r[5]), groups: asInt(r[6]), inputs: asStr(r[7]), content: asStr(r[8]),
				computedAt: asInt64Val(r[9]), issuesTotal: asInt(r[11]), termsTotal: asInt(r[12])}
			if f := asFloat64Ptr(r[4]); f != nil {
				s.sum = *f
			}
			if j := asStr(r[10]); j != "" {
				_ = json.Unmarshal([]byte(j), &s.issues) // written by this file; malformed reads as none
			}
			out[k] = s
			after = k
		}
		if len(res.Rows) == 0 || (!res.Truncated && len(res.Rows) < measurePointsPage) {
			return out, nil
		}
	}
}
