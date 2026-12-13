package builtin

// document_ontology_concept_merge_test.go — RFC HU P3: merging two concepts of a scheme.
//
// The fixture: the scheme topics with Risk (and its narrower Credit risk), Reporting (and
// its narrower Filings) and Safety. In the tenant scope, documents placed by subject
// statements: one on Risk only, one on Risk and Reporting, one proposed on Risk, one on
// Risk whose copy's key a rejected statement on Reporting holds, one on Credit risk and
// one on Safety. In the tenant, user and agent scopes, documents and chunks tagged with
// Risk's and Credit risk's tags, and the minimal pairs topics/risk-management and
// topics/safety. Risk is merged into Reporting the way an operator does it: plan
// {op: merge}, then update_chunk with merge_into and the plan's fingerprint.

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const conceptMergeMD = "# Tenant Ontology\n\n" +
	"## Classes\n@section classes\n\n### Document\n\n" +
	"## Schemes\n@section schemes\n\n" +
	"### topics\n\n#### Risk\n\n##### Credit risk\n\n#### Reporting\n\n##### Filings\n\n#### Safety\n"

type conceptMergeFixture struct {
	*renameFixture
	risk, reporting, credit, safety string
	// Tenant documents by what they are placed on.
	onlyRisk, both, proposed, ruled, onCredit, onSafety string
}

func newConceptMergeFixtureOn(t *testing.T, d *Document, base context.Context, md string) *conceptMergeFixture {
	t.Helper()
	ctx := tools.UpdateRunPolicy(operatorCtx(installTenantOntology(t, d, base, md, memrank.OntologyConfirmedStatus)),
		func(rp *tools.RunPolicy) {
			rp.Memory = tools.MemoryPolicyValue{AllowedScopes: renameFixtureScopes}
			rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: renameFixtureScopes}
		})
	f := &conceptMergeFixture{renameFixture: &renameFixture{retiredFixture: &retiredFixture{t: t, d: d, ctx: ctx}, scopes: map[string]renameScope{}}}
	for _, s := range renameFixtureScopes {
		key, mscope, err := d.resolveScope(ctx, s)
		if err != nil {
			t.Fatalf("scope %s: %v", s, err)
		}
		f.scopes[s] = renameScope{key: key, mscope: mscope, tenant: s == "tenant", name: s}
	}
	f.key = f.scopes["tenant"].key
	return f
}

// newConceptMergeFixture builds the fixture on d with its placements and tags.
func newConceptMergeFixtureWith(t *testing.T, d *Document, base context.Context) *conceptMergeFixture {
	t.Helper()
	f := newConceptMergeFixtureOn(t, d, base, conceptMergeMD)
	f.risk, f.reporting, f.credit, f.safety = f.chunk("Risk"), f.chunk("Reporting"), f.chunk("Credit risk"), f.chunk("Safety")
	f.onlyRisk, _ = f.place("Only on risk", f.risk, "link_chunks")
	f.both, _ = f.place("On both", f.risk, "link_chunks")
	f.link(f.rootOf(f.both), f.reporting, "link_chunks")
	f.proposed, _ = f.place("Proposed on risk", f.risk, "propose_statement")
	f.ruled, _ = f.place("Ruled off reporting", f.risk, "link_chunks")
	f.must(map[string]any{"op": "reject_statement", "scope": "tenant", "reason": "not about it",
		"id": f.link(f.rootOf(f.ruled), f.reporting, "propose_statement")})
	f.onCredit, _ = f.place("On credit risk", f.credit, "link_chunks")
	f.onSafety, _ = f.place("On safety", f.safety, "link_chunks")
	for _, s := range renameFixtureScopes {
		doc := func(title string, tags ...string) string {
			out := f.must(map[string]any{"op": "create_document", "scope": s, "title": title})
			f.must(map[string]any{"op": "add_tags", "scope": s, "document_id": out["document_id"], "tags": tags})
			return asStr(out["root_chunk_id"])
		}
		root := doc("Risk memo", "topics/risk")
		doc("Credit memo", "topics/risk/credit-risk")
		doc("Management note", "topics/risk-management")
		doc("Fire drill", "topics/safety")
		pack := f.must(map[string]any{"op": "create_document", "scope": s, "title": "Board pack"})
		section := f.must(map[string]any{"op": "create_chunk", "scope": s, "document_id": pack["document_id"], "title": "Section", "body": "Text."})
		f.must(map[string]any{"op": "add_tags", "scope": s, "id": section["id"], "tags": []string{"topics/risk"}})
		(&retagFixture{renameFixture: f.renameFixture}).proposeTags(s, root, "topics/risk", "topics/safety")
	}
	return f
}

// place files a new tenant document on concept with op (link_chunks: asserted,
// propose_statement: proposed); it returns the document and the statement.
func (f *conceptMergeFixture) place(title, concept, op string) (string, string) {
	f.t.Helper()
	out := f.must(map[string]any{"op": "create_document", "scope": "tenant", "title": title})
	return asStr(out["document_id"]), f.link(asStr(out["root_chunk_id"]), concept, op)
}

func (f *conceptMergeFixture) link(from, to, op string) string {
	f.t.Helper()
	return asStr(f.must(map[string]any{"op": op, "scope": "tenant", "from_id": from, "to_id": to, "kind": "subject"})["id"])
}

func (f *conceptMergeFixture) rootOf(doc string) string {
	f.t.Helper()
	return f.strings(`SELECT root_chunk_id FROM documents WHERE id = ?`, doc)[0]
}

func (f *conceptMergeFixture) plan(entry, into string) (connector.PlanOntologyResult, error) {
	f.t.Helper()
	return f.d.PlanOntology(f.ctx, []connector.OntologyChange{{Op: connector.OntologyPlanMerge, Entry: entry, Into: into}})
}

// merge sends update_chunk with merge_into on ctx, with fingerprint fp ("" for none).
func (f *conceptMergeFixture) merge(ctx context.Context, entry, into, fp string, extra map[string]any) (map[string]any, tools.Result) {
	f.t.Helper()
	g := f.must(map[string]any{"op": "get_chunk", "scope": "tenant", "id": entry})
	v := map[string]any{"op": "update_chunk", "scope": "tenant", "id": entry, "revision": int(g["revision"].(float64)), "merge_into": into}
	if fp != "" {
		v["plan_fingerprint"] = fp
	}
	for k, x := range extra {
		v[k] = x
	}
	return f.do(ctx, v)
}

// mergeRisk plans Risk into Reporting and applies the plan.
func (f *conceptMergeFixture) mergeRisk() (connector.OntologyPlannedChange, map[string]any) {
	f.t.Helper()
	plan, err := f.plan(f.risk, f.reporting)
	if err != nil {
		f.t.Fatalf("plan: %v", err)
	}
	out, r := f.merge(f.ctx, f.risk, f.reporting, plan.Fingerprint, nil)
	if r.IsError {
		f.t.Fatalf("merge: %s", r.Text)
	}
	return plan.Changes[0], out
}

// liveOn is "<document title>→<status>" of each live subject statement to concept.
func (f *conceptMergeFixture) liveOn(concept string) []string {
	f.t.Helper()
	return f.strings(`SELECT d.title, e.status FROM chunk_edges e JOIN chunks c ON c.id = e.from_id JOIN documents d ON d.id = c.document_id
		WHERE e.to_id = ? AND e.kind = 'subject' AND e.expired_at IS NULL`, concept)
}

// mergeState is what the merge changes, read back.
func (f *conceptMergeFixture) mergeState() map[string][]string {
	f.t.Helper()
	st := map[string][]string{
		"on risk":                f.liveOn(f.risk),
		"on reporting":           f.liveOn(f.reporting),
		"on credit":              f.liveOn(f.credit),
		"credit under reporting": f.strings(`SELECT count(*) FROM chunks WHERE id = ? AND parent_id = ?`, f.credit, f.reporting),
		"risk status":            f.strings(`SELECT coalesce(status, '') FROM chunks WHERE id = ?`, f.risk),
		"expired":                f.strings(`SELECT judge_reason FROM chunk_edges WHERE to_id = ? AND expired_at IS NOT NULL`, f.risk),
	}
	for _, s := range renameFixtureScopes {
		st["tags "+s] = (&retagFixture{renameFixture: f.renameFixture}).tags(s)
	}
	return st
}

// TestConceptMerge_PlacementsTagsAndNarrowerFollowTheSurvivor: after a merge no live
// placement points at Risk but the one a ruling keeps there; Reporting holds Risk's
// documents once each, a proposal still a proposal; Credit risk sits under Reporting
// with its own placement; every tag at or under Risk's is Reporting's in every scope;
// Risk is retired with @merged_into Reporting; and an apply release is taken.
func TestConceptMerge_PlacementsTagsAndNarrowerFollowTheSurvivor(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		d, base, _ := documentFixture(t)
		assertConceptMergeApplied(t, newConceptMergeFixtureWith(t, d, base))
	})
	t.Run("postgres", func(t *testing.T) {
		d, base := pgDocumentOrSkip(t)
		assertConceptMergeApplied(t, newConceptMergeFixtureWith(t, d, base))
	})
}

func assertConceptMergeApplied(t *testing.T, f *conceptMergeFixture) {
	t.Helper()
	sink := &recordingAudit{mu: make(chan struct{}, 1)} // workspace_connect_test.go
	f.d.Audit = sink
	_, out := f.mergeRisk()
	job, _ := out["merge_job"].(map[string]any)
	if job == nil || job["kind"] != ontologyJobKindConceptMerge || job["state"] != jobStateDone {
		t.Fatalf("merge_job = %v, want a concept_merge done", job)
	}
	if got, want := f.liveOn(f.risk), []string{"Ruled off reporting→asserted"}; !reflect.DeepEqual(got, want) {
		t.Errorf("live on Risk = %v, want only %v (its copy's key is held by a rejected statement)", got, want)
	}
	if got, want := f.liveOn(f.reporting), []string{"On both→asserted", "Only on risk→asserted", "Proposed on risk→proposed", "Ruled off reporting→rejected"}; !reflect.DeepEqual(got, want) {
		t.Errorf("live on Reporting = %v, want %v (the rejection kept as it was)", got, want)
	}
	if got := f.liveOn(f.credit); !reflect.DeepEqual(got, []string{"On credit risk→asserted"}) {
		t.Errorf("live on Credit risk = %v, want its own placement kept", got)
	}
	if got := f.strings(`SELECT parent_id FROM chunks WHERE id = ?`, f.credit); !reflect.DeepEqual(got, []string{f.reporting}) {
		t.Errorf("Credit risk's parent = %v, want Reporting", got)
	}
	read := f.read()
	risk, credit := conceptOfTag(read, "topics/risk"), conceptOfTag(read, "topics/reporting/credit-risk")
	if risk.EntryStatus != memrank.OntologyStatusRetired || risk.MergedInto != f.reporting {
		t.Errorf("Risk = status %q merged_into %q, want retired into Reporting", risk.EntryStatus, risk.MergedInto)
	}
	if credit.ChunkID != f.credit || credit.EntryStatus != "" {
		t.Errorf("topics/reporting/credit-risk = %+v, want Credit risk in force", credit)
	}
	// The originals are expired as merged by the job; each copy names its original.
	jobID := asStr(job["id"])
	expired := f.strings(`SELECT id FROM chunk_edges WHERE to_id = ? AND expired_at IS NOT NULL AND judge_reason = 'merged' AND judged_by = ?`, f.risk, jobID)
	if len(expired) != 3 {
		t.Errorf("statements expired as merged by the job = %d, want 3 (only, both, proposed)", len(expired))
	}
	var copies []string
	for _, raw := range f.strings(`SELECT coalesce(attributes, '') FROM chunk_edges WHERE to_id = ? AND expired_at IS NULL`, f.reporting) {
		var a map[string]any
		if json.Unmarshal([]byte(raw), &a) == nil && a["revision_of"] != nil {
			copies = append(copies, asStr(a["revision_of"]))
		}
	}
	sort.Strings(copies)
	if len(copies) != 2 || !containsString(expired, copies[0]) || !containsString(expired, copies[1]) {
		t.Errorf("copies' revision_of = %v, want two of the expired originals %v", copies, expired)
	}
	for _, s := range renameFixtureScopes {
		tags := strings.Join((&retagFixture{renameFixture: f.renameFixture}).tags(s), " ")
		for _, want := range []string{"Risk memo→topics/reporting", "Credit memo→topics/reporting/credit-risk", "Section→topics/reporting",
			"Management note→topics/risk-management", "Fire drill→topics/safety"} {
			if !strings.Contains(tags, want) {
				t.Errorf("%s scope tags = %s, want %s", s, tags, want)
			}
		}
		if strings.Contains(tags, "→topics/risk ") || strings.Contains(tags, "→topics/risk/") || strings.HasSuffix(tags, "→topics/risk") {
			t.Errorf("%s scope still holds a tag at or under topics/risk: %s", s, tags)
		}
		if got := (&retagFixture{renameFixture: f.renameFixture}).proposed(s)["Risk memo"]; !reflect.DeepEqual(got, []string{"topics/reporting", "topics/safety"}) {
			t.Errorf("%s scope proposed tags = %v, want Reporting's and Safety's", s, got)
		}
	}
	rel, err := f.d.ontologyReleases(f.ctx, f.key, 1)
	if err != nil || len(rel) != 1 || rel[0].Reason != string(OntologyReleaseApply) {
		t.Errorf("newest release = %+v (%v), want an apply release", rel, err)
	}
	if len(sink.evs) != 1 || sink.evs[0].Action != "ontology_change_applied" || sink.evs[0].OntologyOp != connector.OntologyPlanMerge ||
		sink.evs[0].OntologyEntryID != f.risk {
		t.Errorf("audit = %+v, want one ontology_change_applied of op merge on Risk", sink.evs)
	}
}

// TestConceptMerge_PlanCountsAreWhatTheApplyChanges: the plan's placements, the part
// already on the survivor, the part left, the narrower concepts and the tag rows per
// step are what the job then changes.
func TestConceptMerge_PlanCountsAreWhatTheApplyChanges(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		d, base, _ := documentFixture(t)
		assertConceptMergeCounts(t, newConceptMergeFixtureWith(t, d, base))
	})
	t.Run("postgres", func(t *testing.T) {
		d, base := pgDocumentOrSkip(t)
		assertConceptMergeCounts(t, newConceptMergeFixtureWith(t, d, base))
	})
}

func assertConceptMergeCounts(t *testing.T, f *conceptMergeFixture) {
	t.Helper()
	ch, out := f.mergeRisk()
	n := func(name string) int { return ch.Counts[name].N }
	if n("placements") != 4 || ch.Counts["placements"].ByStatus["asserted"] != 3 || ch.Counts["placements"].ByStatus["proposed"] != 1 {
		t.Errorf("placements = %+v, want 4: 3 asserted, 1 proposed", ch.Counts["placements"])
	}
	if n("placements_already_on_into") != 1 || n("placements_left") != 1 || n("narrower_concepts") != 1 {
		t.Errorf("on into %d, left %d, narrower %d; want 1, 1, 1", n("placements_already_on_into"), n("placements_left"), n("narrower_concepts"))
	}
	if ch.Risk != connector.OntologyRiskStales || ch.Job == nil || ch.Job.Kind != ontologyJobKindConceptMerge || !ch.Job.Runnable ||
		!reflect.DeepEqual(ch.Job.TagMoves, []connector.OntologyTagMove{{From: "topics/risk", To: "topics/reporting"}}) {
		t.Fatalf("plan = risk %s job %+v, want stales and a runnable concept_merge topics/risk -> topics/reporting", ch.Risk, ch.Job)
	}
	done, _ := out["merge_job"].(map[string]any)["done"].(map[string]any)
	planned := map[string]int{}
	for _, s := range ch.Job.Steps {
		planned[s.Name] = s.TenantScope + s.OtherScopes
	}
	for _, step := range []string{"narrower", "placements", "chunk_tags", "document_tags"} {
		if got := asInt(done[step]); got != planned[step] {
			t.Errorf("step %s: the job changed %d rows, the plan said %d", step, got, planned[step])
		}
	}
	if planned["placements"] != n("placements")-n("placements_left") || planned["document_tags"] != 6 || planned["chunk_tags"] != 3 {
		t.Errorf("planned steps = %v, want placements %d, document_tags 6, chunk_tags 3", planned, n("placements")-n("placements_left"))
	}
	copies := len(f.strings(`SELECT id FROM chunk_edges WHERE to_id = ? AND expired_at IS NULL AND attributes LIKE '%revision_of%'`, f.reporting))
	if want := n("placements") - n("placements_left") - n("placements_already_on_into"); copies != want {
		t.Errorf("copies made = %d, the plan's counts give %d", copies, want)
	}
}

// TestPlanOntology_ConceptMergeRefusals: each check refuses the plan with its code, and
// a valid pair beside them plans.
func TestPlanOntology_ConceptMergeRefusals(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		d, base, _ := documentFixture(t)
		assertConceptMergeRefusals(t, d, base)
	})
	t.Run("postgres", func(t *testing.T) {
		d, base := pgDocumentOrSkip(t)
		assertConceptMergeRefusals(t, d, base)
	})
}

const conceptMergeRefusalMD = "# Tenant Ontology\n\n" +
	"## Classes\n@section classes\n\n### Document\n\n" +
	"## Schemes\n@section schemes\n\n" +
	"### topics\n\n#### Risk\n\n##### Credit risk\n@locked\n\n#### Reporting\n\n##### Filings\n\n#### Safety\n@locked\n\n" +
	"#### Duties\n\n##### Filings\n\n#### Spare\n\n" +
	"### regions\n\n#### North\n\n" +
	"### standards\n@origin adopted\n\n#### Alpha\n\n#### Beta\n"

func assertConceptMergeRefusals(t *testing.T, d *Document, base context.Context) {
	t.Helper()
	f := newConceptMergeFixtureOn(t, d, base, conceptMergeRefusalMD)
	read := f.read()
	id := func(tag string) string { return conceptOfTag(read, tag).ChunkID }
	for _, c := range []struct {
		name, entry, into string
		want              error
		code              string
	}{
		{"itself", "topics/reporting", "topics/reporting", connector.ErrOntologyPlanInvalid, "not merged into itself"},
		{"into under entry", "topics/reporting", "topics/reporting/filings", connector.ErrOntologyPlanInvalid, "is under"},
		{"other scheme", "topics/reporting", "regions/north", connector.ErrOntologyPlanInvalid, "different schemes"},
		{"locked narrower", "topics/risk", "topics/reporting", connector.ErrOntologyPlanInvalid, entryLockedCode},
		{"locked entry", "topics/safety", "topics/reporting", connector.ErrOntologyPlanInvalid, entryLockedCode},
		{"locked into", "topics/reporting", "topics/safety", connector.ErrOntologyPlanInvalid, entryLockedCode},
		{"adopted", "standards/alpha", "standards/beta", connector.ErrOntologyPlanInvalid, "adopted"},
		{"narrower name taken", "topics/duties", "topics/reporting", connector.ErrOntologyPlanInvalid, "has the name of one already under"},
	} {
		if _, err := f.plan(id(c.entry), id(c.into)); !errors.Is(err, c.want) || !strings.Contains(err.Error(), c.code) {
			t.Errorf("%s: plan = %v, want %v naming %q", c.name, err, c.want, c.code)
		}
	}
	if _, err := f.plan(id("topics/reporting"), f.chunk("Document")); !errors.Is(err, connector.ErrOntologyPlanNotFound) {
		t.Errorf("into a class: plan = %v, want not found", err)
	}
	// The minimal pair: two plain concepts of one scheme plan as a concept merge.
	p, err := f.plan(id("topics/spare"), id("topics/reporting"))
	if err != nil || p.Changes[0].Job == nil || p.Changes[0].Job.Kind != ontologyJobKindConceptMerge {
		t.Fatalf("Spare into Reporting = %+v, %v; want a concept_merge", p, err)
	}
	// A retired concept is not merged, nor merged into.
	f.retire("Spare")
	for _, pair := range [][2]string{{"topics/spare", "topics/reporting"}, {"topics/reporting", "topics/spare"}} {
		if _, err := f.plan(id(pair[0]), id(pair[1])); !errors.Is(err, connector.ErrOntologyPlanInvalid) || !strings.Contains(err.Error(), "entry_retired") {
			t.Errorf("%s into %s after Spare retired = %v, want entry_retired", pair[0], pair[1], err)
		}
	}
}

// TestConceptMerge_ApplyIsGatedAndRefusesWithoutWriting: the merge needs the current
// plan's fingerprint, carries nothing else, is the operator's only, and a refused one
// writes nothing — no job row, no retired concept, no statement moved.
func TestConceptMerge_ApplyIsGatedAndRefusesWithoutWriting(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		d, base, _ := documentFixture(t)
		assertConceptMergeGated(t, newConceptMergeFixtureWith(t, d, base))
	})
	t.Run("postgres", func(t *testing.T) {
		d, base := pgDocumentOrSkip(t)
		assertConceptMergeGated(t, newConceptMergeFixtureWith(t, d, base))
	})
}

func assertConceptMergeGated(t *testing.T, f *conceptMergeFixture) {
	t.Helper()
	before := f.mergeState()
	fp := ontologyFingerprintNow(t, f.d, f.ctx)
	stale := fp
	f.must(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": f.read().DocumentID, "parent_id": f.safety,
		"title": "Fire", "body": "Fires."})
	for _, c := range []struct {
		name  string
		ctx   context.Context
		fp    string
		extra map[string]any
		want  string
	}{
		{"no fingerprint", f.ctx, "", nil, planRequiredCode},
		{"stale fingerprint", f.ctx, stale, nil, planStaleCode},
		{"another field", f.ctx, "current", map[string]any{"title": "Risks"}, `"title" was sent too`},
		{"a status other than retired", f.ctx, "current", map[string]any{"status": "draft"}, "status may only be"},
		{"from a run", tools.WithCallerTier(inRunCtx(f.ctx), tools.TierRun), "current", nil, ""},
	} {
		if c.fp == "current" {
			c.fp = ontologyFingerprintNow(t, f.d, f.ctx)
		}
		_, r := f.merge(c.ctx, f.risk, f.reporting, c.fp, c.extra)
		if !r.IsError || !strings.Contains(r.Text, c.want) {
			t.Errorf("%s: %v %s, want a refusal naming %q", c.name, r.IsError, r.Text, c.want)
		}
	}
	// A class's merge_into on update_chunk is not this path's.
	if _, r := f.merge(f.ctx, f.chunk("Document"), f.reporting, ontologyFingerprintNow(t, f.d, f.ctx), nil); !r.IsError {
		t.Errorf("merge_into on a class was applied: %s", r.Text)
	}
	if got := f.mergeState(); !reflect.DeepEqual(got, before) {
		t.Errorf("a refused merge changed the store:\n got %v\nwant %v", got, before)
	}
	if got := f.strings(`SELECT count(*) FROM ontology_jobs`); !reflect.DeepEqual(got, []string{"0"}) {
		t.Errorf("a refused merge recorded a job: %v", got)
	}
}

// TestConceptMerge_InterruptedJobResumes: a merge stopped after each tenant step and
// resumed leaves what an uninterrupted one leaves; a job whose retire never landed is
// abandoned and moves nothing.
func TestConceptMerge_InterruptedJobResumes(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		assertConceptMergeResumes(t, func(t *testing.T) *conceptMergeFixture {
			d, base, _ := documentFixture(t)
			return newConceptMergeFixtureWith(t, d, base)
		})
	})
	t.Run("postgres", func(t *testing.T) {
		pgDocumentOrSkip(t)
		assertConceptMergeResumes(t, func(t *testing.T) *conceptMergeFixture {
			d, base := pgDocumentOrSkip(t)
			return newConceptMergeFixtureWith(t, d, base)
		})
	})
}

func assertConceptMergeResumes(t *testing.T, newFixture func(*testing.T) *conceptMergeFixture) {
	t.Helper()
	whole := newFixture(t)
	whole.mergeRisk()
	want := whole.mergeState()
	steps := conceptMergeSteps()
	for i, step := range steps[:len(steps)-1] {
		t.Run(step.name, func(t *testing.T) {
			f := newFixture(t)
			f.d.renameJobStop = func(scope, s string) bool { return scope == "tenant" && s == step.name }
			if _, out := f.mergeRisk(); out["merge_job"].(map[string]any)["state"] != jobStateRunning {
				t.Fatalf("stopped after %s: %v, want running", step.name, out["merge_job"])
			}
			job, _ := f.d.unfinishedOntologyJob(f.ctx, f.key)
			if job == nil || job.Kind != ontologyJobKindConceptMerge || job.Step != steps[i+1].name || job.Into != f.reporting {
				t.Fatalf("stopped after %s: job %+v, want a concept_merge into Reporting at %s", step.name, job, steps[i+1].name)
			}
			f.d.renameJobStop = nil
			st, err := f.d.ResumeOntologyJob(f.ctx, job.ID)
			if err != nil || st.State != jobStateDone {
				t.Fatalf("resume: %+v, %v", st, err)
			}
			if got := f.mergeState(); !reflect.DeepEqual(got, want) {
				t.Errorf("resumed after %s:\n got %v\nwant %v", step.name, got, want)
			}
		})
	}
	f := newFixture(t)
	before := f.mergeState()
	j := &ontologyJob{ID: newDocID(), Kind: ontologyJobKindConceptMerge, Entry: f.risk, From: []string{"topics/risk"},
		ToTags: []string{"topics/reporting"}, Into: f.reporting, State: jobStatePending, Step: conceptMergeFirstStep}
	if err := f.d.recordConceptMergeJob(f.ctx, f.key, j); err != nil {
		t.Fatal(err)
	}
	if st, err := f.d.ResumeOntologyJob(f.ctx, j.ID); err != nil || st.State != jobStateAbandoned {
		t.Fatalf("resume of a pending merge whose retire never landed = %+v, %v; want abandoned", st, err)
	}
	if got := f.mergeState(); !reflect.DeepEqual(got, before) {
		t.Errorf("an abandoned merge moved rows:\n got %v\nwant %v", got, before)
	}
}

// TestConceptMerge_InASchemeDocument: concepts kept in a scheme document (RFC GM P1.5)
// merge as inline ones do: the narrower concept moves within the scheme document, the
// placements follow, and the merged concept is retired there.
func TestConceptMerge_InASchemeDocument(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		d, base, _ := documentFixture(t)
		assertConceptMergeInSchemeDoc(t, d, base)
	})
	t.Run("postgres", func(t *testing.T) {
		d, base := pgDocumentOrSkip(t)
		assertConceptMergeInSchemeDoc(t, d, base)
	})
}

func assertConceptMergeInSchemeDoc(t *testing.T, d *Document, base context.Context) {
	t.Helper()
	f := newConceptMergeFixtureOn(t, d, base, "# Tenant Ontology\n\n## Classes\n@section classes\n\n### Document\n\n## Schemes\n@section schemes\n")
	doc := f.must(map[string]any{"op": "create_document", "scope": "tenant", "title": "Topic concepts", "path": "/kb/schemes/topics"})
	docID, root := asStr(doc["document_id"]), asStr(doc["root_chunk_id"])
	mk := func(parent, title string) string {
		return asStr(f.must(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": docID, "parent_id": parent,
			"title": title, "body": title + "."})["id"])
	}
	risk := mk(root, "Risk")
	credit := mk(risk, "Credit risk")
	reporting := mk(root, "Reporting")
	f.must(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": f.read().DocumentID, "parent_id": f.chunk("Schemes"),
		"title": "topics", "body": "@document " + docID})
	if c := conceptOfTag(f.read(), "topics/risk/credit-risk"); c.ChunkID != credit {
		t.Fatalf("the scheme document's concepts are not read: %+v", c)
	}
	onRisk, _ := f.place("Only on risk", risk, "link_chunks")
	f.risk, f.reporting, f.credit = risk, reporting, credit
	plan, err := f.plan(risk, reporting)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if ch := plan.Changes[0]; ch.Counts["placements"].N != 1 || ch.Counts["narrower_concepts"].N != 1 {
		t.Errorf("plan counts = %+v, want one placement and one narrower concept", ch.Counts)
	}
	out, r := f.merge(f.ctx, risk, reporting, plan.Fingerprint, nil)
	if r.IsError {
		t.Fatalf("merge: %s", r.Text)
	}
	if st := out["merge_job"].(map[string]any)["state"]; st != jobStateDone {
		t.Fatalf("merge_job = %v", out["merge_job"])
	}
	if got := f.strings(`SELECT parent_id, document_id FROM chunks WHERE id = ?`, credit); !reflect.DeepEqual(got, []string{reporting + "→" + docID}) {
		t.Errorf("Credit risk = %v, want under Reporting in the scheme document", got)
	}
	if got := f.liveOn(reporting); !reflect.DeepEqual(got, []string{"Only on risk→asserted"}) {
		t.Errorf("live on Reporting = %v (document %s), want the placement moved", got, onRisk)
	}
	if c := conceptOfTag(f.read(), "topics/risk"); c.EntryStatus != memrank.OntologyStatusRetired || c.MergedInto != reporting {
		t.Errorf("Risk = %+v, want retired with @merged_into Reporting", c)
	}
}

// TestPlanOntology_ConceptMergeRunsQuestionsAsARetire: a concept merge takes the merged
// concept out of force, so a plan of one run with run_questions carries the out-of-force
// note a retire carries.
func TestPlanOntology_ConceptMergeRunsQuestionsAsARetire(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		d, base, _ := documentFixture(t)
		assertConceptMergeQuestionsNote(t, newConceptMergeFixtureWith(t, d, base))
	})
	t.Run("postgres", func(t *testing.T) {
		d, base := pgDocumentOrSkip(t)
		assertConceptMergeQuestionsNote(t, newConceptMergeFixtureWith(t, d, base))
	})
}

func assertConceptMergeQuestionsNote(t *testing.T, f *conceptMergeFixture) {
	t.Helper()
	plan, err := f.plan(f.risk, f.reporting)
	if err != nil {
		t.Fatal(err)
	}
	read := f.read()
	oof, counted, err := f.d.questionsOutOfForce(f.ctx, f.key, read, plan.Changes)
	if err != nil || !counted || oof == nil {
		t.Errorf("questions out of force = %v counted %v (%v), want the merge counted as a retire", oof, counted, err)
	}
}
