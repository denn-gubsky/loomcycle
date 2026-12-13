package builtin

// document_ontology_questions_run.go — run_questions on the ontology plan (RFC GQ P7.4,
// the D14 format).
//
// A competency question is a question the knowledge base must keep answering: its
// title is searched in the tenant scope, and it passes when a document its @expect
// lines name is among the first ten documents the search returns. The plan runs every
// question against the scope as it is now and, for the changes it plans, says which
// passing questions rest only on documents those changes take out of force.
//
// WHAT THE RUN READS. The Questions section whole. The plan is the operator plane, but
// the Document is reachable off it too, and a question withholding left on the ctx
// (document_ontology_questions_withhold.go) would make the section's chunks read as
// absent — the run would answer "no questions" rather than fail. So the run clears it.
//
// WHAT THE SEARCH IS. The in-process backend over the server's store and embedder, at
// most 50 chunks, with no rerank and no access-count bump (a fresh backend has no
// flusher): a plain search, the same on every call, not an agent's (plan §8 risk 2,
// which the answer names in backend). Every chunk of the ontology's documents is
// excluded before the store cuts at 50, so a question never finds itself or another
// entry; hits are folded to documents in rank order.
//
// WHAT IS OUT OF FORCE. Only retire and delete changes count, including what a proposal
// or a release expands to (they reach here already expanded, as the plan's changes). A
// retired class's documents stay searchable, so would_fail is a dependency verdict, not
// a search result (§8 risk 3); the answer says so in note.
//
// NOTHING IS STORED. Every read runs under noWrites, and @expect lines are resolved
// read-only: a work's anchor is looked up, never assigned (assignAnchors writes), so a
// work part reads as unresolved until resolve_anchor or a reimport assigns it (§8 risk 5).

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/memory/backends/inprocess"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Limits of a run. Starting values, not measured (plan §8.12).
const (
	// questionsRunBudget bounds one run's searches; it is separate from the plan's
	// counting budget. Questions not reached are not_run.
	questionsRunBudget = 20 * time.Second
	// questionsRunWindow is how many chunks one question's search returns.
	questionsRunWindow = 50
	// questionsTopDocuments is how many documents a source must be among to pass.
	questionsTopDocuments = 10
)

// questionsBackend names the search a run uses (OntologyQuestionsRun.Backend).
const questionsBackend = "in_process"

// questionsOutOfForceNote is the run's note when a retire or delete was counted.
const questionsOutOfForceNote = "out_of_force and would_fail are a dependency verdict: a retired or deleted entry's documents stay searchable, so the search results above are the same after the change"

// PlanOntologyOptions are what a plan does beside counting.
type PlanOntologyOptions struct {
	// RunQuestions runs the competency questions (connector.PlanOntologyRequest).
	RunQuestions bool
}

// questionsRunClock is the run's budget and clock; the zero value is the default
// budget on the wall clock. Tests set them to cut a run where they choose.
type questionsRunClock struct {
	budget time.Duration
	now    func() time.Time
}

// PlanOntologyWith is PlanOntology with options. With RunQuestions the plan also runs
// the competency questions, and changes may be empty: the plan is then of the ontology
// as it stands, with no change.
func (d *Document) PlanOntologyWith(ctx context.Context, changes []connector.OntologyChange, opts PlanOntologyOptions) (connector.PlanOntologyResult, error) {
	return d.planOntologyWith(ctx, changes, opts, questionsRunClock{})
}

func (d *Document) planOntologyWith(ctx context.Context, changes []connector.OntologyChange, opts PlanOntologyOptions,
	clock questionsRunClock) (connector.PlanOntologyResult, error) {
	if !opts.RunQuestions {
		return d.PlanOntology(ctx, changes)
	}
	// The run reads the Questions section whole: a withholding stamped on ctx would
	// silently empty it.
	ctx = context.WithValue(ctx, questionWithholdingKey{}, (*questionWithholding)(nil))
	var out connector.PlanOntologyResult
	var err error
	if len(changes) == 0 {
		out, err = d.planCurrentState(ctx)
	} else {
		out, err = d.PlanOntology(ctx, changes)
	}
	if err != nil {
		return out, err
	}
	key, mscope, err := d.ontologyTenantKey(ctx)
	if err != nil {
		return out, connector.WithMessage(connector.ErrOntologyPlanUnavailable, err.Error())
	}
	run, err := d.runQuestions(noWrites(ctx), key, mscope, out.Changes, clock)
	if err != nil {
		return out, planReadErr(err)
	}
	out.Questions = &run
	return out, nil
}

// questionsAfterJobNote is the note of a before-and-after comparison when a job is
// unfinished once the write returned (OntologyQuestionsCompare.Note).
const questionsAfterJobNote = "after is the ontology right after the call returned: a job the write started (a class rename, a concept re-tag " +
	"or a class merge) is still carrying the change through stored rows, so after does not show what the job has yet to do"

// RunOntologyQuestions runs the competency questions against the tenant ontology as it
// stands, counting no change (RFC GQ P7.4b): the run an accept or a rollback asked with
// run_questions takes immediately before its write and again after it. It is the plan's
// run (runQuestions) with its own budget, so its search time never counts against the
// write's. Nothing is stored.
func (d *Document) RunOntologyQuestions(ctx context.Context) (connector.OntologyQuestionsRun, error) {
	return d.runOntologyQuestions(ctx, questionsRunClock{})
}

func (d *Document) runOntologyQuestions(ctx context.Context, clock questionsRunClock) (connector.OntologyQuestionsRun, error) {
	if d.Store == nil || d.SqlMem == nil {
		return connector.OntologyQuestionsRun{}, connector.WithMessage(connector.ErrOntologyPlanUnavailable,
			"running the competency questions needs SQL Memory; none is configured")
	}
	// As the plan's run: the Questions section is read whole.
	ctx = context.WithValue(ctx, questionWithholdingKey{}, (*questionWithholding)(nil))
	key, mscope, err := d.ontologyTenantKey(ctx)
	if err != nil {
		return connector.OntologyQuestionsRun{}, connector.WithMessage(connector.ErrOntologyPlanUnavailable, err.Error())
	}
	run, err := d.runQuestions(noWrites(ctx), key, mscope, nil, clock)
	if err != nil {
		return run, planReadErr(err)
	}
	return run, nil
}

// OntologyQuestionsAfter runs the questions once a write returned and compares the run
// with before, the run taken immediately before the write. A failed run leaves the
// comparison without an after (CompareOntologyQuestions); the write stands either way.
// The note says when a job is unfinished then: the write started one (a class rename
// whose job did not finish inside it, a concept re-tag, a class merge), so after shows
// the state before the job's remaining slices.
func (d *Document) OntologyQuestionsAfter(ctx context.Context, before connector.OntologyQuestionsRun) connector.OntologyQuestionsCompare {
	after, err := d.RunOntologyQuestions(ctx)
	if err != nil {
		slog.WarnContext(ctx, "ontology questions: the run after the write failed", "err", err)
	}
	return CompareOntologyQuestions(before, after, err, d.ontologyJobUnfinished(ctx))
}

// ontologyJobUnfinished says whether the tenant has an unfinished ontology job. A read
// that fails answers false: the note is advice, and the run's verdicts stand without it.
func (d *Document) ontologyJobUnfinished(ctx context.Context) bool {
	key, _, err := d.ontologyJobKey(ctx)
	if err != nil {
		return false
	}
	j, err := d.unfinishedOntologyJob(noWrites(ctx), key)
	return err == nil && j != nil
}

// CompareOntologyQuestions answers a write's run_questions: before and after, and the
// questions that passed before and do not pass after. afterErr is the run after the
// write's failure: the comparison then has no after and lists nothing, since the write
// stands either way and a run that did not happen must not read as one that found no
// change. jobStarted says the write started a job, which the note names.
func CompareOntologyQuestions(before connector.OntologyQuestionsRun, after connector.OntologyQuestionsRun, afterErr error,
	jobStarted bool) connector.OntologyQuestionsCompare {
	out := connector.OntologyQuestionsCompare{Before: before, StoppedPassing: []connector.OntologyQuestionChange{}}
	if jobStarted {
		out.Note = questionsAfterJobNote
	}
	if afterErr != nil {
		out.Unavailable = "the questions could not be run after the write, which was made; see the server log"
		return out
	}
	out.After = &after
	now := make(map[string]string, len(after.Questions))
	for _, q := range after.Questions {
		now[q.ChunkID] = q.Result
	}
	for _, q := range before.Questions {
		if q.Result != connector.OntologyQuestionPass {
			continue
		}
		res, ok := now[q.ChunkID]
		if !ok {
			res = connector.OntologyQuestionAbsent
		}
		if res != connector.OntologyQuestionPass {
			out.StoppedPassing = append(out.StoppedPassing, connector.OntologyQuestionChange{ChunkID: q.ChunkID, Question: q.Question, Result: res})
		}
	}
	return out
}

// planCurrentState is a plan of no change: the ontology's fingerprint, content version
// and issues as it stands. Only run_questions asks for one; a plan of changes still
// needs at least one (validatePlanChanges).
func (d *Document) planCurrentState(ctx context.Context) (connector.PlanOntologyResult, error) {
	out := connector.PlanOntologyResult{Changes: []connector.OntologyPlannedChange{}, Issues: []string{}, NewIssues: []string{}, Complete: true}
	if d.Store == nil || d.SqlMem == nil {
		return out, connector.WithMessage(connector.ErrOntologyPlanUnavailable, "planning ontology changes needs SQL Memory; none is configured")
	}
	key, mscope, err := d.ontologyTenantKey(ctx)
	if err != nil {
		return out, connector.WithMessage(connector.ErrOntologyPlanUnavailable, err.Error())
	}
	ctx = noWrites(ctx)
	docID, err := d.resolveOntologyID(ctx, key)
	if err != nil {
		return out, planReadErr(err)
	}
	if docID == "" {
		return out, connector.WithMessage(connector.ErrOntologyPlanNotFound, "this tenant has no ontology document")
	}
	// Before the read, as planChangesAt takes it: an edit between the two stales the
	// fingerprint, never the reverse.
	if out.Fingerprint, err = d.ontologyPlanFingerprint(ctx, key, docID); err != nil {
		return out, planReadErr(err)
	}
	read, err := d.ontologyForKey(ctx, key, mscope, memrank.OntologyPath, nil)
	if err != nil {
		return out, planReadErr(err)
	}
	if read.DocumentID == "" {
		return out, connector.WithMessage(connector.ErrOntologyPlanNotFound, "this tenant has no ontology document")
	}
	out.ContentVersion = read.ContentVersion
	out.Issues = append(out.Issues, ontologyIssues(read)...)
	return out, nil
}

// runQuestions runs read's questions in document order. changes are the plan's
// planned changes, already expanded from proposals and releases.
func (d *Document) runQuestions(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope,
	changes []connector.OntologyPlannedChange, clock questionsRunClock) (connector.OntologyQuestionsRun, error) {
	out := connector.OntologyQuestionsRun{TopDocuments: questionsTopDocuments, Backend: questionsBackend,
		Issues: []string{}, Questions: []connector.OntologyQuestionResult{}}
	read, err := d.ontologyForKey(ctx, key, mscope, memrank.OntologyPath, nil)
	if err != nil {
		return out, err
	}
	out.Issues = append(out.Issues, read.QuestionIssues...)
	if read.partial {
		out.Issues = append(out.Issues, "part of the ontology document could not be read, so a question may be missing from this run")
	}
	if len(read.Questions) == 0 {
		out.Complete = true
		return out, nil
	}
	// Every chunk of the ontology's documents: excluded from each search before its cut,
	// and each document a hit is never counted.
	rows, err := d.planChunkRows(ctx, key, read)
	if err != nil {
		return out, err
	}
	exclude := make([]string, 0, len(rows.doc))
	ontologyDocs := map[string]bool{}
	for id, doc := range rows.doc {
		exclude = append(exclude, id)
		ontologyDocs[doc] = true
	}
	for _, doc := range ontologyReadDocs(read) {
		ontologyDocs[doc] = true
	}
	oof, counted, err := d.questionsOutOfForce(ctx, key, read, changes)
	if err != nil {
		return out, err
	}
	if counted {
		out.Note = questionsOutOfForceNote
	}

	budget, now := clock.budget, clock.now
	if budget <= 0 {
		budget = questionsRunBudget
	}
	if now == nil {
		now = time.Now
	}
	deadline := now().Add(budget)
	sctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	res := questionResolver{d: d, key: key, ontologyDocs: ontologyDocs, aliases: memrank.TenantClassAliases(read.Terms, true)}
	backend := inprocess.New(d.Store, d.Embedder)
	if d.Embedder == nil {
		out.Unavailable = "no embedder is configured on this server, so no question can be searched"
	}
	stopped := d.Embedder == nil

	for _, q := range read.Questions {
		for _, iss := range q.Issues {
			out.Issues = append(out.Issues, strconv.Quote(q.Question)+": "+iss)
		}
		r := connector.OntologyQuestionResult{ChunkID: q.ChunkID, Question: q.Question, Groups: q.Groups,
			Sources: make([]connector.OntologyQuestionSource, 0, len(q.Sources))}
		resolved := 0
		for _, s := range q.Sources {
			src := connector.OntologyQuestionSource{Form: s.Form, Value: s.Value}
			if src.DocumentID, src.Issue, err = res.resolve(ctx, s); err != nil {
				return out, err
			}
			if src.DocumentID != "" {
				resolved++
				if src.OutOfForce, err = oof.has(ctx, src.DocumentID); err != nil {
					return out, err
				}
				r.OutOfForce = r.OutOfForce || src.OutOfForce
			}
			r.Sources = append(r.Sources, src)
		}
		switch {
		case resolved == 0:
			r.Result = connector.OntologyQuestionUnresolved
		case stopped:
			r.Result = connector.OntologyQuestionNotRun
		case !now().Before(deadline):
			stopped, r.Result = true, connector.OntologyQuestionNotRun
		default:
			ranks, err := d.questionRanks(sctx, key, mscope, backend, q.Question, exclude, ontologyDocs)
			if err != nil {
				stopped, r.Result = true, connector.OntologyQuestionNotRun
				if sctx.Err() == nil {
					// A provider or store fault: its text can carry a host or a DSN, so the
					// answer names it and the log holds it.
					slog.WarnContext(ctx, "ontology questions: search failed", "tenant", key.Tenant, "err", err)
					out.Unavailable = "a question's search failed, so the rest were not run; see the server log"
				}
				break
			}
			r.Result = connector.OntologyQuestionFail
			r.WouldFail = true
			for i := range r.Sources {
				src := &r.Sources[i]
				if src.DocumentID == "" {
					continue
				}
				src.Rank = ranks[src.DocumentID]
				if src.Rank > 0 && src.Rank <= questionsTopDocuments {
					r.Result = connector.OntologyQuestionPass
					r.WouldFail = r.WouldFail && src.OutOfForce
				}
			}
			r.WouldFail = r.WouldFail && r.Result == connector.OntologyQuestionPass
		}
		switch r.Result {
		case connector.OntologyQuestionPass:
			out.Pass++
		case connector.OntologyQuestionFail:
			out.Fail++
		case connector.OntologyQuestionUnresolved:
			out.Unresolved++
		default:
			out.NotRun++
		}
		out.Questions = append(out.Questions, r)
	}
	out.Ran = out.Pass + out.Fail + out.Unresolved
	out.Complete = out.NotRun == 0
	return out, nil
}

// questionRanks searches the tenant scope for question and returns each document's
// place among the documents the hits fold to, 1 first. Chunks of the ontology's
// documents are excluded before the cut and, as a backstop, never counted.
func (d *Document) questionRanks(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, backend memrank.Backend,
	question string, exclude []string, ontologyDocs map[string]bool) (map[string]int, error) {
	sq := memrank.SearchQuery{QueryText: question, Prefix: chunkBodyKeyPrefix, TopK: questionsRunWindow, ExcludeIDs: exclude}
	res, err := backend.Search(ctx, mscope, docMemScopeID(mscope, key), sq, memrank.DefaultRankConfig(), memrank.DedupConfig{})
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(res.Entries))
	for _, e := range res.Entries {
		if cid := ChunkIDFromBodyKey(e.Key); cid != "" {
			ids = append(ids, cid)
		}
	}
	meta, err := d.chunkMetaByIDs(ctx, key, ids)
	if err != nil {
		return nil, err
	}
	ranks := map[string]int{}
	for _, cid := range ids {
		doc := meta[cid].documentID
		if doc == "" || ontologyDocs[doc] {
			continue
		}
		if _, seen := ranks[doc]; !seen {
			ranks[doc] = len(ranks) + 1
		}
	}
	return ranks, nil
}

// questionResolver resolves @expect lines to documents, read-only, in the tenant scope.
type questionResolver struct {
	d            *Document
	key          sqlmem.ScopeKey
	ontologyDocs map[string]bool
	aliases      memrank.ClassAliases
}

// resolve answers the document a source names, or an issue saying why it names none.
// A store fault is an error; a source that names nothing is an issue, never a failure.
func (r questionResolver) resolve(ctx context.Context, s memrank.QuestionSource) (docID, issue string, err error) {
	switch s.Form {
	case memrank.ExpectFormKey:
		docID, issue, err = r.byKey(ctx, s.Value)
	case memrank.ExpectFormWork:
		docID, issue, err = r.byWork(ctx, s.WorkKey, s.Anchor)
	case memrank.ExpectFormPath:
		docID, issue, err = r.byPath(ctx, s.Value)
	default:
		return "", "the form is not key, work or path", nil
	}
	if err != nil || docID == "" {
		return "", issue, err
	}
	if r.ontologyDocs[docID] {
		return "", "the source is a document of the ontology, which a question's search never returns", nil
	}
	return docID, "", nil
}

// byKey is the document of the chunk whose identity_key is v: as written, then
// normalised as a class identity is spelt. When neither matches and the prefix is a
// former class name, it is tried again under the class's current name, so a rename
// (whose job rewrites the stored keys) never breaks a question.
func (r questionResolver) byKey(ctx context.Context, v string) (string, string, error) {
	tries := []string{v}
	if norm := normaliseWorkKey(v); norm != v {
		tries = append(tries, norm)
	}
	if i := strings.Index(v, ":"); i > 0 {
		if cur := r.aliases.Resolve(v[:i]); !strings.EqualFold(cur, strings.TrimSpace(v[:i])) {
			tries = append(tries, normaliseWorkKey(cur+v[i:]))
		}
	}
	for _, k := range tries {
		res, err := r.d.query(ctx, r.key, `SELECT document_id FROM chunks WHERE chunks.deleted_at IS NULL AND identity_key = ? LIMIT 1`, k)
		if err != nil {
			if schemaMissing(err) {
				return "", "no chunk holds this identity key", nil
			}
			return "", "", err
		}
		if len(res.Rows) > 0 && len(res.Rows[0]) > 0 {
			return asStr(res.Rows[0][0]), "", nil
		}
	}
	return "", "no chunk holds this identity key", nil
}

// byWork is the document holding work wk, when it has a part in force under anchor
// (its anchor or its stable_id). The anchor is read, never assigned.
func (r questionResolver) byWork(ctx context.Context, wk, anchor string) (string, string, error) {
	docID, _, _, err := r.d.documentByWorkKey(ctx, r.key, wk)
	if err != nil {
		if schemaMissing(err) {
			return "", "no document holds this work key", nil
		}
		return "", "", err
	}
	if docID == "" {
		return "", "no document holds this work key", nil
	}
	at := time.Now().UnixNano()
	res, err := r.d.query(ctx, r.key, `SELECT id FROM chunks
		WHERE chunks.deleted_at IS NULL AND document_id = ? AND (anchor = ? OR stable_id = ?)
		  AND (valid_at IS NULL OR valid_at <= ?) AND (invalid_at IS NULL OR invalid_at > ?) LIMIT 1`, docID, anchor, anchor, at, at)
	if err != nil && !schemaMissing(err) {
		return "", "", err
	}
	if err != nil || len(res.Rows) == 0 {
		return "", "the work has no part with this anchor yet (resolve_anchor or a reimport assigns anchors)", nil
	}
	return docID, "", nil
}

// byPath is the document named at path p; a folder, or nothing there, names none.
func (r questionResolver) byPath(ctx context.Context, p string) (string, string, error) {
	docID, err := r.d.docIDFromInput(ctx, r.key, docInput{Path: p})
	if err == nil {
		if docID == "" {
			return "", "no document at this path", nil
		}
		return docID, "", nil
	}
	// A path that is malformed, missing or a folder is classified by docIDFromInput; any
	// other error is the store's.
	var dc *docClassified
	if errors.As(err, &dc) {
		return "", dc.err.Error(), nil
	}
	return "", "", err
}

// outOfForce answers whether a document rests on what a plan's retire and delete
// changes take out of force: its class is a retired or deleted class, one of the
// in-force classes under it, or a former name of either (case ignored, as a type is
// matched); or it is the subject document of a retired or deleted instance. Concepts
// are not counted (plan §3.4). Each document's type is read once, when a source names
// it, so the cost follows the questions, not the size of a class.
type outOfForce struct {
	d        *Document
	key      sqlmem.ScopeKey
	classes  map[string]bool
	subjects map[string]bool
	seen     map[string]bool
}

func (o *outOfForce) has(ctx context.Context, docID string) (bool, error) {
	if len(o.classes) == 0 && len(o.subjects) == 0 {
		return false, nil
	}
	if v, ok := o.seen[docID]; ok {
		return v, nil
	}
	v := o.subjects[docID]
	if !v && len(o.classes) > 0 {
		res, err := o.d.query(ctx, o.key, `SELECT coalesce(type, '') FROM documents WHERE documents.deleted_at IS NULL AND id = ? LIMIT 1`, docID)
		if err != nil {
			return false, err
		}
		v = len(res.Rows) > 0 && len(res.Rows[0]) > 0 && o.classes[strings.ToLower(strings.TrimSpace(asStr(res.Rows[0][0])))]
	}
	o.seen[docID] = v
	return v, nil
}

// questionsOutOfForce builds the outOfForce of changes. counted says whether any
// retire or delete was among them.
func (d *Document) questionsOutOfForce(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead,
	changes []connector.OntologyPlannedChange) (*outOfForce, bool, error) {
	out := &outOfForce{d: d, key: key, classes: map[string]bool{}, subjects: map[string]bool{}, seen: map[string]bool{}}
	aliases := memrank.TenantClassAliases(read.Terms, true)
	registry := map[string]string{}
	for _, in := range read.Instances {
		registry[in.ChunkID] = in.RegistryKey
	}
	var keys []string
	counted := false
	for _, ch := range changes {
		// A concept merge takes the merged concept out of force, as a retire does (RFC HU P3).
		conceptMerge := ch.Op == connector.OntologyPlanMerge && ch.Entry.Kind == planKindConcept
		if ch.Op != connector.OntologyPlanRetire && ch.Op != connector.OntologyPlanDelete && !conceptMerge {
			continue
		}
		counted = true
		// The subtree is the in-force entries under the entry: a class's subclasses, and
		// the instances under an instance.
		for _, e := range append([]connector.OntologyPlanEntry{ch.Entry}, ch.Subtree...) {
			switch e.Kind {
			case planKindClass:
				out.classes[strings.ToLower(e.Name)] = true
				if f := aliases.Former(e.Name); f != "" {
					out.classes[strings.ToLower(f)] = true
				}
			case planKindInstance:
				if k := registry[e.ChunkID]; k != "" {
					keys = appendUnique(keys, k)
				}
			}
		}
	}
	if len(keys) > 0 {
		// The subject an instance was adopted as, by the key recorded on it, as the plan
		// counts it (countInstanceSubjects).
		ph, a := inPlaceholders(keys)
		res, err := d.query(ctx, key, `SELECT DISTINCT c.document_id FROM chunk_memory_meta m JOIN chunks c ON c.deleted_at IS NULL AND c.id = m.chunk_id
			WHERE m.natural_key IN (`+ph+`)`, a...)
		if err != nil && !schemaMissing(err) {
			return nil, counted, err
		}
		if err == nil {
			for _, r := range res.Rows {
				out.subjects[asStr(r[0])] = true
			}
		}
	}
	return out, counted, nil
}
