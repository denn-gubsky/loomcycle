package builtin

// document_ontology_signals_maintain.go — the opt-in signals of ontology_signals that
// keep an ontology in force up to date (RFC GQ P7.7, plan 4.1): `signals:
// ["recurring_subjects", "unused_entries"]`.
//
// OPT-IN, SO THE DEFAULT ANSWER IS UNCHANGED. Without `signals` the answer is the P6.1
// answer byte for byte, and every GET /v1/_ontology, which runs the op on each load,
// costs what it did. Each list is a block of its own beside the P6.1 lists.
//
// IDS AND COUNTS ONLY. No title, body or field value is returned. A subject's title is
// what an instance proposal would be named, but the agent can read it from the
// subject's document by id, so it is left out rather than sent through a read whose
// whole posture is "names nothing".
//
// SAME POSTURE AS THE REST OF THE OP: under noWrites, provisioning nothing, and asked
// only by the callers ontologySignalsRefusal admits.
//
// Every threshold below is a starting value, not a measured one (plan 8.12).

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The opt-in signals. P7.8's undeclared_fields and near_duplicates are in
// document_ontology_signals_fields.go.
const (
	signalRecurringSubjects = "recurring_subjects"
	signalUnusedEntries     = "unused_entries"
)

// knownMaintainSignals is what `signals` takes, in the order the refusal names them.
var knownMaintainSignals = []string{signalRecurringSubjects, signalUndeclaredFields, signalNearDuplicates, signalUnusedEntries}

const (
	// recurringSubjectFloor is how many distinct other documents must hold a live
	// statement pointing at a subject before it is listed. A starting value, not measured.
	recurringSubjectFloor = 3
	// recurringSubjectsListed is the most subjects listed. A starting value, not measured.
	recurringSubjectsListed = 20
	// recurringSubjectsRead bounds the subjects read at or above the floor, largest
	// first, before the exclusions are applied. A starting value, not measured.
	recurringSubjectsRead = 500

	// unusedEntryAge is how old an entry's chunk must be before it may be listed as
	// unused: a young entry may simply not be used yet. A starting value, not measured.
	unusedEntryAge = 90 * 24 * time.Hour
	// unusedEntriesListed is the most entries listed. A starting value, not measured.
	unusedEntriesListed = 20
	// unusedEntriesBatch is how many retirements one plan walk counts: the plan's own
	// limit on changes. A starting value, not measured.
	unusedEntriesBatch = ontologyPlanMaxChanges
)

// RecurringSubjectsSignal is signals recurring_subjects: tenant-scope subjects that
// many documents point at, of a class that already has an instance, which no instance
// stands for yet — candidates for an instance.
type RecurringSubjectsSignal struct {
	Subjects []RecurringSubject `json:"subjects"`
	// Truncated is true when more subjects qualified than are listed, or when the read
	// of the subjects at the floor was cut.
	Truncated bool `json:"truncated"`
}

// RecurringSubject is one subject document and how often others point at it.
type RecurringSubject struct {
	DocumentID  string `json:"document_id"`
	RootChunkID string `json:"root_chunk_id"`
	// Class is the class in force the subject is typed with (a name of the ontology,
	// not of the corpus), under its current name when the document carries a former one.
	Class string `json:"class"`
	// Documents is the distinct other documents holding a live statement that points at
	// the subject; Statements the statements themselves.
	Documents  int `json:"documents"`
	Statements int `json:"statements"`
}

// UnusedEntriesSignal is signals unused_entries: old entries that a plan of their
// retirement finds nothing resting on, in any scope of the tenant.
type UnusedEntriesSignal struct {
	// Complete is false when any plan walk skipped a scope or could not be made, or the
	// budget ran out: Entries is then empty, because a count that is incomplete cannot
	// say "nothing uses this".
	Complete bool `json:"complete"`
	// Checked is the entries old and eligible enough to be counted.
	Checked int           `json:"checked"`
	Entries []UnusedEntry `json:"entries"`
	// Truncated is true when more entries were found unused than are listed.
	Truncated bool `json:"truncated"`
}

// UnusedEntry is one entry of the ontology in force nothing uses.
type UnusedEntry struct {
	ChunkID string `json:"chunk_id"`
	// Kind is class, relation or instance.
	Kind    string `json:"kind"`
	AgeDays int    `json:"age_days"`
}

// parseMaintainSignals checks `signals`: each a known name, duplicates folded. nil
// when none is asked for.
func parseMaintainSignals(names []string) (map[string]bool, error) {
	if len(names) == 0 {
		return nil, nil
	}
	known := map[string]bool{}
	for _, n := range knownMaintainSignals {
		known[n] = true
	}
	out := map[string]bool{}
	for _, n := range names {
		if !known[n] {
			return nil, fmt.Errorf("%s: unknown signal %q (signals takes %s)", ontologySignalsOp, n, strings.Join(knownMaintainSignals, ", "))
		}
		out[n] = true
	}
	return out, nil
}

// fillMaintainSignals adds the signals asked for to out. read is the ontology the
// default signals were read against (the zero read with no ontology document); at and
// held are the tenant scope's plane and whether one exists. ctx is under noWrites.
func (d *Document) fillMaintainSignals(ctx context.Context, key, at sqlmem.ScopeKey, held bool, mscope store.MemoryScope,
	read OntologyRead, want map[string]bool, out *OntologySignals) error {
	if want[signalRecurringSubjects] {
		s, err := d.recurringSubjects(ctx, key, at, held, mscope, read)
		if err != nil {
			return fmt.Errorf("%s: %w", signalRecurringSubjects, err)
		}
		out.RecurringSubjects = &s
	}
	if want[signalUnusedEntries] {
		s, err := d.unusedEntries(ctx, key, at, held, mscope, read)
		if err != nil {
			return fmt.Errorf("%s: %w", signalUnusedEntries, err)
		}
		out.UnusedEntries = &s
	}
	return d.fillFieldSignals(ctx, key, at, held, mscope, read, want, out)
}

// recurringSubjects lists the tenant-scope subjects of an instanced class that live
// statements from at least recurringSubjectFloor other documents point at, leaving out
// a subject an instance already stands for (tagged as one, keyed as one, or named as
// one) and one bound to a user account.
func (d *Document) recurringSubjects(ctx context.Context, key, at sqlmem.ScopeKey, held bool, mscope store.MemoryScope,
	read OntologyRead) (RecurringSubjectsSignal, error) {
	out := RecurringSubjectsSignal{Subjects: []RecurringSubject{}}
	if !held || read.DocumentID == "" {
		return out, nil
	}
	// The classes in force and not retired, by folded name, and the former name each
	// still reads rows under.
	inForce := map[string]string{}
	for _, c := range memrank.EffectiveClasses(read.Terms, read.Confirmed) {
		if c.EntryStatus == "" {
			inForce[signalTypeKeyOf(c.Name)] = c.Name
		}
	}
	// Only a class an instance already names: that the tenant keeps instances of it is
	// what makes a recurring subject of it a candidate for one (plan 4.1, a decision).
	// A retired instance does not make its class instanced.
	instanced := map[string]string{} // folded stored type → current class name
	aliases := memrank.TenantClassAliases(read.Terms, read.Confirmed)
	for _, inst := range read.Instances {
		if inst.EntryStatus != "" {
			continue
		}
		name, ok := inForce[signalTypeKeyOf(inst.Class)]
		if !ok {
			continue
		}
		instanced[signalTypeKeyOf(name)] = name
		if former := aliases.Former(name); former != "" {
			instanced[signalTypeKeyOf(former)] = name
		}
	}
	if len(instanced) == 0 {
		return out, nil
	}
	// What an instance already stands for, retired ones included: a retired instance
	// keeps its subject.
	pairedKey, pairedName := map[string]bool{}, map[string]bool{}
	for _, inst := range read.Instances {
		if inst.RegistryKey != "" {
			pairedKey[inst.RegistryKey] = true
		}
		if class, ok := inForce[signalTypeKeyOf(inst.Class)]; ok {
			pairedKey[memrank.ConsolidatorEntityKey(class, inst.Name)] = true
		}
		for _, n := range append([]string{inst.Name}, inst.Alt...) {
			if k := signalTypeKeyOf(n); k != "" {
				pairedName[k] = true
			}
		}
	}

	// The stored spellings of the instanced classes among the subjects' types, matched
	// here and not in SQL: lower() folds ASCII only on SQLite.
	res, err := d.planQuery(ctx, at, `SELECT DISTINCT doc.type FROM documents doc
		JOIN chunk_memory_meta m ON m.chunk_id = doc.root_chunk_id
		WHERE coalesce(m.natural_key, '') <> '' AND doc.type IS NOT NULL AND doc.type <> ''`)
	if err != nil {
		return out, fmt.Errorf("subject types: %w", err)
	}
	var spellings []string
	for _, r := range res.Rows {
		if len(r) > 0 && instanced[signalTypeKeyOf(asStr(r[0]))] != "" {
			spellings = append(spellings, asStr(r[0]))
		}
	}
	out.Truncated = res.Truncated
	if len(spellings) == 0 {
		return out, nil
	}

	// The subjects at the floor, most pointed at first. Live is the walk's visibility,
	// in force now; a statement from the ontology's own documents is the ontology
	// describing the subject, not the corpus using it.
	tph, targs := inPlaceholders(spellings)
	oph, oargs := inPlaceholders(ontologyReadDocs(read))
	args := append(append(targs, oargs...), time.Now().UnixNano())
	res, err = d.planQuery(ctx, at, `SELECT doc.id, doc.root_chunk_id, doc.type, coalesce(doc.title, ''),
			coalesce(m.natural_key, ''), coalesce(m.subject, ''), count(DISTINCT cf.document_id), count(DISTINCT e.id)
		FROM chunk_edges e
		JOIN chunks ct ON ct.id = e.to_id
		JOIN documents doc ON doc.id = ct.document_id
		JOIN chunk_memory_meta m ON m.chunk_id = doc.root_chunk_id
		JOIN chunks cf ON cf.id = e.from_id
		WHERE coalesce(m.natural_key, '') <> '' AND doc.type IN (`+tph+`)
		  AND cf.document_id <> doc.id AND cf.document_id NOT IN (`+oph+`)
		  AND `+edgeLiveClause+` AND (e.invalid_at IS NULL OR e.invalid_at > ?)
		GROUP BY doc.id, doc.root_chunk_id, doc.type, doc.title, m.natural_key, m.subject
		HAVING count(DISTINCT cf.document_id) >= `+fmt.Sprint(recurringSubjectFloor)+`
		ORDER BY 7 DESC, 8 DESC, 1 LIMIT `+fmt.Sprint(recurringSubjectsRead), args...)
	if err != nil {
		return out, fmt.Errorf("subjects: %w", err)
	}
	if res.Truncated || len(res.Rows) >= recurringSubjectsRead {
		out.Truncated = true
	}
	type candidate struct {
		RecurringSubject
		naturalKey, title, subject string
	}
	var cands []candidate
	var ids []string
	for _, r := range res.Rows {
		if len(r) < 8 {
			continue
		}
		c := candidate{RecurringSubject: RecurringSubject{DocumentID: asStr(r[0]), RootChunkID: asStr(r[1]),
			Class: instanced[signalTypeKeyOf(asStr(r[2]))], Documents: asInt(r[6]), Statements: asInt(r[7])},
			title: asStr(r[3]), naturalKey: asStr(r[4]), subject: asStr(r[5])}
		if pairedKey[c.naturalKey] || pairedName[signalTypeKeyOf(c.title)] || pairedName[signalTypeKeyOf(c.subject)] {
			continue
		}
		cands = append(cands, c)
		ids = append(ids, c.DocumentID)
	}
	if len(cands) == 0 {
		return out, nil
	}
	tagged := map[string]bool{}
	iph, iargs := inPlaceholders(ids)
	res, err = d.planQuery(ctx, at, `SELECT DISTINCT document_id FROM document_tags WHERE tag = ? AND document_id IN (`+iph+`)`,
		append([]any{instanceSubjectTag}, iargs...)...)
	if err != nil {
		return out, fmt.Errorf("subject tags: %w", err)
	}
	for _, r := range res.Rows {
		if len(r) > 0 {
			tagged[asStr(r[0])] = true
		}
	}
	for _, c := range cands {
		if tagged[c.DocumentID] {
			continue
		}
		if len(out.Subjects) == recurringSubjectsListed {
			out.Truncated = true
			break
		}
		// The binding lives in the root's fields, in the Memory plane (a point read): a
		// subject that is a user's own person is not the tenant's to declare.
		bound, err := d.subjectPrincipal(ctx, key, mscope, c.RootChunkID)
		if err != nil {
			return out, fmt.Errorf("subject binding: %w", err)
		}
		if bound != "" {
			continue
		}
		out.Subjects = append(out.Subjects, c.RecurringSubject)
	}
	return out, nil
}

// unusedCandidate is one entry offered to the plan walk.
type unusedCandidate struct {
	chunkID, kind string
	age           time.Duration
}

// unusedEntries lists the classes, relations and instances of the ontology in force
// that are old enough, not locked, seed, adopted or retired, with no child in force,
// and that a plan of their retirement counts no dependent for in any scope. The plan is
// the one authority on what rests on an entry, so the walk asks it, in batches of
// unusedEntriesBatch, and lists nothing unless every batch counted every scope.
func (d *Document) unusedEntries(ctx context.Context, key, at sqlmem.ScopeKey, held bool, mscope store.MemoryScope,
	read OntologyRead) (UnusedEntriesSignal, error) {
	out := UnusedEntriesSignal{Complete: true, Entries: []UnusedEntry{}}
	// Only a confirmed ontology has entries in force; concepts are never offered.
	if !held || read.DocumentID == "" || !read.Confirmed {
		return out, nil
	}
	cands := unusedCandidates(read)
	if len(cands) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(cands))
	for _, c := range cands {
		ids = append(ids, c.chunkID)
	}
	created := map[string]int64{}
	for start := 0; start < len(ids); start += unusedEntriesBatch {
		ph, args := inPlaceholders(ids[start:min(start+unusedEntriesBatch, len(ids))])
		res, err := d.planQuery(ctx, at, `SELECT id, created_at FROM chunks WHERE id IN (`+ph+`)`, args...)
		if err != nil {
			return out, fmt.Errorf("entry ages: %w", err)
		}
		for _, r := range res.Rows {
			if len(r) >= 2 {
				created[asStr(r[0])] = int64(asInt(r[1]))
			}
		}
	}
	now := time.Now()
	var old []unusedCandidate
	for _, c := range cands {
		ts, ok := created[c.chunkID]
		if !ok {
			continue
		}
		if c.age = now.Sub(time.Unix(0, ts)); c.age >= unusedEntryAge {
			old = append(old, c)
		}
	}
	out.Checked = len(old)

	// One budget over the whole walk, the plan's own scope budget: each walk counts every
	// scope, so a walk not started in time leaves the answer incomplete.
	budget := d.planScopeBudget
	if budget <= 0 {
		budget = ontologyPlanScopeBudget
	}
	deadline := now.Add(budget)
	var unused []UnusedEntry
	for start := 0; start < len(old); start += unusedEntriesBatch {
		if time.Now().After(deadline) || ctx.Err() != nil {
			out.Complete = false
			break
		}
		batch := old[start:min(start+unusedEntriesBatch, len(old))]
		changes := make([]connector.OntologyChange, 0, len(batch))
		for _, c := range batch {
			changes = append(changes, connector.OntologyChange{Op: connector.OntologyPlanRetire, Entry: c.chunkID})
		}
		plan, err := d.planOntologyAt(ctx, key, mscope, changes)
		if err != nil {
			// Fail closed: a walk that could not be made says nothing about the entries.
			slog.WarnContext(ctx, "ontology signals: could not plan retirements", "tenant", key.Tenant, "err", err)
			out.Complete = false
			break
		}
		if !plan.Complete || len(plan.Changes) != len(batch) {
			out.Complete = false
			break
		}
		for i, ch := range plan.Changes {
			n := 0
			for _, c := range ch.Counts {
				n += c.N
			}
			if n == 0 {
				unused = append(unused, UnusedEntry{ChunkID: batch[i].chunkID, Kind: batch[i].kind,
					AgeDays: int(batch[i].age / (24 * time.Hour))})
			}
		}
	}
	if !out.Complete {
		return out, nil
	}
	if len(unused) > unusedEntriesListed {
		unused, out.Truncated = unused[:unusedEntriesListed], true
	}
	out.Entries = append(out.Entries, unused...)
	return out, nil
}

// unusedCandidates is the entries the walk may offer, in chunk id order so the batches
// and the listing are stable from call to call: classes, relations and instances with a chunk of their own, not retired, not
// locked, not seed (a seed class or kind is the runtime's vocabulary, whatever the
// tenant's document says), not adopted (an instance whose subject was made has a
// dependent by construction), and with no child in force.
func unusedCandidates(read OntologyRead) []unusedCandidate {
	seedClass := map[string]bool{}
	for _, t := range append(memrank.BaseSeedOntology(), memrank.BaseSeedDocumentClasses()...) {
		seedClass[signalTypeKeyOf(t.Name)] = true
	}
	seedKind := map[string]bool{}
	for _, r := range memrank.SeedRelations() {
		seedKind[r.Name] = true
	}
	for _, n := range memrank.ReservedRelationNames() {
		seedKind[n] = true
	}

	classParent, kindParent, instanceParent := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, t := range read.Terms {
		if t.EntryStatus == "" && t.Parent != "" {
			classParent[signalTypeKeyOf(t.Parent)] = true
		}
	}
	for _, r := range read.Relations {
		if r.EntryStatus == "" && r.Parent != "" {
			kindParent[r.Parent] = true
		}
	}
	for _, in := range read.Instances {
		if in.EntryStatus == "" && in.Parent != "" {
			instanceParent[signalTypeKeyOf(in.Parent)] = true
		}
	}

	var out []unusedCandidate
	seen := map[string]bool{}
	add := func(id, kind string) {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, unusedCandidate{chunkID: id, kind: kind})
		}
	}
	for _, t := range read.Terms {
		if t.ChunkID == "" || t.EntryStatus != "" || t.Locked || t.Source == "base" || seedClass[signalTypeKeyOf(t.Name)] ||
			classParent[signalTypeKeyOf(t.Name)] {
			continue
		}
		add(t.ChunkID, planKindClass)
	}
	for _, r := range read.Relations {
		if r.ChunkID == "" || r.EntryStatus != "" || r.Locked || r.Source == memrank.RelationSourceBase || seedKind[r.Name] || kindParent[r.Name] {
			continue
		}
		add(r.ChunkID, planKindRelation)
	}
	for _, in := range read.Instances {
		if in.ChunkID == "" || in.EntryStatus != "" || in.Locked || in.RegistryKey != "" || instanceParent[signalTypeKeyOf(in.Name)] {
			continue
		}
		add(in.ChunkID, planKindInstance)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].chunkID < out[j].chunkID })
	return out
}
