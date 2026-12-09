package builtin

// document_ontology_signals_fields.go — two more opt-in signals of ontology_signals
// (RFC GQ P7.8, plan 4.1): `undeclared_fields`, the fields a class's tenant-scope
// chunks carry that the class does not declare, and `near_duplicates`, pairs of entries
// that look like one thing declared twice.
//
// Same posture as the P7.7 signals (document_ontology_signals_maintain.go): opt-in, so
// the default answer is unchanged; under noWrites, provisioning nothing; COUNTS, IDS AND
// NAMES ONLY. A field's NAME is returned, never a value it holds: the values are the
// corpus's, and a field name is what an add_fields proposal needs.
//
// TENANT SCOPE ONLY. Fields live in each chunk's body row (the Memory plane), one point
// read per chunk, so the scan is bounded (a sample per class, a number of classes per
// call) and covers the tenant scope alone (plan 8.8: the signal will be sparse).
//
// Every threshold below is a starting value, not a measured one (plan 8.12).

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The P7.8 signals.
const (
	signalUndeclaredFields = "undeclared_fields"
	signalNearDuplicates   = "near_duplicates"
)

const (
	// fieldScanSample is the most chunks of one class the scan reads, newest first.
	fieldScanSample = 200
	// fieldScanClasses is the most classes one call scans, those with the most
	// tenant-scope rows first.
	fieldScanClasses = 50
	// A field is listed when at least undeclaredFieldMinChunks chunks of the sample, in
	// at least undeclaredFieldMinDocs documents, and at least undeclaredFieldMinShare of
	// the sample carry it.
	undeclaredFieldMinChunks = 5
	undeclaredFieldMinDocs   = 2
	undeclaredFieldMinShare  = 0.2

	// nearDuplicateOverlap is the field-set overlap (Jaccard) at or above which two
	// classes of a near-duplicate name are listed without a shared identity value.
	nearDuplicateOverlap = 0.5
	// nearDuplicatesListed is the most pairs listed per list.
	nearDuplicatesListed = 20

	// The field types an undeclared field is inferred as: the ones add_fields takes.
	fieldTypeText   = memrank.FieldText
	fieldTypeNumber = memrank.FieldNumber
	fieldTypeDate   = memrank.FieldDate
)

// RuntimeChunkFields are the chunk fields the runtime itself writes, so no class is
// asked to declare them: a field the operator never wrote must not come back as a
// proposal. Each is named after the constant of the code that writes it, and the
// fields root chunks keep (memrank.ReservedRootFields) are among them.
//
//   - classification — a document's pending classification (classify).
//   - principal — a subject bound to a user account.
//   - provenance — an imported document's source.
//   - merged_into — a subject merged into another.
//   - _remote — a document bound to a peer (set_remote).
//   - aliases — a subject's former titles, kept when its instance is renamed.
//   - the proposal marks and registry_key, which sit on the ontology document's own
//     chunks (never scanned, but runtime-owned all the same).
//   - kind, media_type, size, filename — an image's asset facts (set_asset, also
//     reached from import_md). They stay on the chunk when it is re-typed from image
//     to a class, so that class's scan meets them. filename is the caller's value,
//     but the runtime picks the key.
//   - color_enabled, color_scheme — a document's display palette (RFC BN), which the
//     runtime reads off the root chunk and returns with the document; the Web UI and
//     doc/colorizer write it.
//
// The image's description lives in chunk_assets, not in fields, so it is not here.
var RuntimeChunkFields = []string{
	classifyField,
	subjectPrincipalField,
	importProvenanceKey,
	subjectMergedIntoField,
	"_remote",
	"aliases",
	entryProposalField,
	changeProposalField,
	schemeProposalField,
	conceptProposalField,
	"registry_key",
	"kind",
	"media_type",
	"size",
	"filename",
	"color_enabled",
	"color_scheme",
}

// runtimeChunkField reports whether name is a field the runtime keeps, case ignored.
func runtimeChunkField(name string) bool {
	if memrank.ReservedRootFields[name] || memrank.ReservedRootFields[strings.ToLower(name)] {
		return true
	}
	for _, f := range RuntimeChunkFields {
		if strings.EqualFold(f, name) {
			return true
		}
	}
	return false
}

// UndeclaredFieldsSignal is signals undeclared_fields: per class, the fields its
// tenant-scope chunks carry and it does not declare.
type UndeclaredFieldsSignal struct {
	// Complete is false when the budget ran out before every class was scanned.
	Complete bool `json:"complete"`
	// ClassesScanned is the classes whose sample was read.
	ClassesScanned int                     `json:"classes_scanned"`
	Classes        []UndeclaredFieldsClass `json:"classes"`
	// Truncated is true when more classes had rows than one call scans, or a read of
	// the tenant scope's types was cut at the store's row cap.
	Truncated bool `json:"truncated"`
}

// UndeclaredFieldsClass is one class and the undeclared fields of its sample.
type UndeclaredFieldsClass struct {
	ChunkID string `json:"chunk_id"`
	Class   string `json:"class"`
	// Rows is the tenant-scope chunks of the class; Sampled the newest of them read.
	Rows    int               `json:"rows"`
	Sampled int               `json:"sampled"`
	Fields  []UndeclaredField `json:"fields"`
}

// UndeclaredField is one field name and how much of the sample carries it.
type UndeclaredField struct {
	Name string `json:"name"`
	// Type is text, number or date: number when every value is a number, date when
	// every value is a date, text otherwise.
	Type      string `json:"type"`
	Chunks    int    `json:"chunks"`
	Documents int    `json:"documents"`
}

// NearDuplicatesSignal is signals near_duplicates: entries that look like one thing
// declared twice.
type NearDuplicatesSignal struct {
	// Complete is false when the plan could not count every pair's dependents in every
	// scope; the survivor is then chosen by tenant-scope rows.
	Complete bool                   `json:"complete"`
	Classes  []NearDuplicateClasses `json:"classes"`
	// Relations and Instances are listed only: no merge of them is filed (plan 4.3.5).
	Relations []NearDuplicatePair `json:"relations"`
	Instances []NearDuplicatePair `json:"instances"`
	Truncated bool                `json:"truncated"`
}

// NearDuplicateClasses is a pair of classes, as a retire of one merged into the other.
type NearDuplicateClasses struct {
	// Retire is the class a proposal would retire, merged into MergeInto: the survivor
	// has more dependents, then is the older entry.
	Retire    NearDuplicateClass `json:"retire"`
	MergeInto NearDuplicateClass `json:"merge_into"`
	// Match is name (the names normalise to one word) or alt (one is the other's @alt).
	Match string `json:"match"`
	// FieldOverlap is the Jaccard overlap of the two field sets, declared and seen.
	FieldOverlap float64 `json:"field_overlap"`
	// IdentityCollisions counts the identity values both classes hold in the tenant
	// scope: each would refuse the merge until its subjects are merged.
	IdentityCollisions int `json:"identity_collisions"`
}

// NearDuplicateClass is one side of a class pair.
type NearDuplicateClass struct {
	ChunkID string `json:"chunk_id"`
	Class   string `json:"class"`
	// Rows is the class's tenant-scope chunks; Dependents what a plan of its retirement
	// counts in every scope (0 when the count is incomplete).
	Rows       int `json:"rows"`
	Dependents int `json:"dependents"`
}

// NearDuplicatePair is a pair of relations or instances, by entry chunk id.
type NearDuplicatePair struct {
	A     string `json:"a"`
	B     string `json:"b"`
	Match string `json:"match"`
}

// fieldsScan is what one call reads of the tenant scope's classes: the rows per class
// and, per class scanned, the field names its sample carries. Both signals share it.
type fieldsScan struct {
	read      OntologyRead
	byName    map[string]memrank.OntologyTerm // folded name → class as layered
	spellings map[string][]string             // folded class name → stored types of it
	rows      map[string]int                  // folded class name → tenant-scope chunks
	truncated bool
	samples   map[string]*classSample // folded class name → its sample, once read
}

type classSample struct {
	sampled int
	fields  map[string]*fieldSeen // folded field name → what was seen
}

type fieldSeen struct {
	spellings    map[string]int
	chunks       int
	docs         map[string]bool
	number, date bool // every value seen so far is one
	values       int
}

// newFieldsScan reads the tenant scope's chunk types once and folds them to the
// classes of read, former names included.
func (d *Document) newFieldsScan(ctx context.Context, at sqlmem.ScopeKey, read OntologyRead) (*fieldsScan, error) {
	s := &fieldsScan{read: read, byName: map[string]memrank.OntologyTerm{}, spellings: map[string][]string{},
		rows: map[string]int{}, samples: map[string]*classSample{}}
	aliases := memrank.TenantClassAliases(read.Terms, read.Confirmed)
	stored := map[string]string{} // folded stored type → folded class name
	for _, c := range memrank.EffectiveClasses(read.Terms, read.Confirmed) {
		k := signalTypeKeyOf(c.Name)
		s.byName[k] = c
		stored[k] = k
		if former := aliases.Former(c.Name); former != "" {
			stored[signalTypeKeyOf(former)] = k
		}
	}
	oph, oargs := inPlaceholders(ontologyReadDocs(read))
	res, err := d.planQuery(ctx, at, `SELECT type, count(*) FROM chunks
		WHERE type IS NOT NULL AND type <> '' AND document_id NOT IN (`+oph+`) GROUP BY type ORDER BY 2 DESC, 1`, oargs...)
	if err != nil {
		return nil, fmt.Errorf("chunk types: %w", err)
	}
	s.truncated = res.Truncated
	for _, r := range res.Rows {
		if len(r) < 2 {
			continue
		}
		class, ok := stored[signalTypeKeyOf(asStr(r[0]))]
		if !ok {
			continue
		}
		s.spellings[class] = append(s.spellings[class], asStr(r[0]))
		s.rows[class] += asInt(r[1])
	}
	return s, nil
}

// declaredFields is the field names a class declares or inherits, folded, walked up by
// parent name over the classes as layered (the read's terms carry no resolved
// Inherited), as checkAddFields walks them.
func (s *fieldsScan) declaredFields(class string) map[string]bool {
	out := map[string]bool{}
	name := class
	for depth := 0; name != "" && depth < 64; depth++ {
		t, ok := s.byName[signalTypeKeyOf(name)]
		if !ok {
			break
		}
		for _, f := range t.Fields {
			out[strings.ToLower(f)] = true
		}
		for _, f := range t.FieldSpecs {
			out[strings.ToLower(f.Name)] = true
		}
		name = t.Parent
	}
	return out
}

// fieldsSample reads the newest fieldScanSample tenant-scope chunks of a class and the
// field names their bodies carry. Read once per call.
func (d *Document) fieldsSample(ctx context.Context, key, at sqlmem.ScopeKey, mscope store.MemoryScope, s *fieldsScan, class string) (*classSample, error) {
	if cs, ok := s.samples[class]; ok {
		return cs, nil
	}
	cs := &classSample{fields: map[string]*fieldSeen{}}
	s.samples[class] = cs
	if len(s.spellings[class]) == 0 {
		return cs, nil
	}
	tph, targs := inPlaceholders(s.spellings[class])
	oph, oargs := inPlaceholders(ontologyReadDocs(s.read))
	res, err := d.planQuery(ctx, at, `SELECT id, document_id FROM chunks WHERE type IN (`+tph+`) AND document_id NOT IN (`+oph+`)
		ORDER BY created_at DESC, id DESC LIMIT `+strconv.Itoa(fieldScanSample), append(targs, oargs...)...)
	if err != nil {
		return nil, fmt.Errorf("the chunks of %s: %w", class, err)
	}
	for _, r := range res.Rows {
		if len(r) < 2 {
			continue
		}
		cs.sampled++
		cb, err := d.readBody(ctx, mscope, key, asStr(r[0]))
		if err != nil {
			return nil, fmt.Errorf("a chunk body of %s: %w", class, err)
		}
		var fields map[string]any
		if len(cb.Fields) == 0 || json.Unmarshal(cb.Fields, &fields) != nil {
			continue // a malformed field set carries no field name
		}
		for name, v := range fields {
			k := strings.ToLower(name)
			f := cs.fields[k]
			if f == nil {
				f = &fieldSeen{spellings: map[string]int{}, docs: map[string]bool{}, number: true, date: true}
				cs.fields[k] = f
			}
			f.spellings[name]++
			f.chunks++
			f.docs[asStr(r[1])] = true
			if v == nil {
				continue
			}
			f.values++
			f.number = f.number && fieldIsNumber(v)
			f.date = f.date && fieldIsDate(v)
		}
	}
	return cs, nil
}

// fieldIsNumber and fieldIsDate are the add_fields types' value rules, as the write
// path's field check reads them (memrank checkFieldValue): a number or a numeric
// string; a date string (YYYY-MM-DD, YYYY-MM or RFC 3339). A bare number is a number,
// never a date, though the write path would accept it as unix time.
func fieldIsNumber(v any) bool {
	switch x := v.(type) {
	case float64, int, int64:
		return true
	case string:
		_, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return err == nil
	}
	return false
}

func fieldIsDate(v any) bool {
	x, ok := v.(string)
	if !ok {
		return false
	}
	for _, layout := range []string{"2006-01-02", time.RFC3339, time.RFC3339Nano, "2006-01"} {
		if _, err := time.Parse(layout, strings.TrimSpace(x)); err == nil {
			return true
		}
	}
	return false
}

// inferred is a field's type from every value seen: number before date, since a
// numeric string is never a date; text when the field was seen with no value.
func (f *fieldSeen) inferred() string {
	switch {
	case f.values == 0:
		return fieldTypeText
	case f.number:
		return fieldTypeNumber
	case f.date:
		return fieldTypeDate
	}
	return fieldTypeText
}

// name is the field's most used spelling.
func (f *fieldSeen) name() string {
	name, best := "", -1
	for s, n := range f.spellings {
		if n > best || (n == best && s < name) {
			name, best = s, n
		}
	}
	return name
}

// fillFieldSignals adds the P7.8 signals asked for to out.
func (d *Document) fillFieldSignals(ctx context.Context, key, at sqlmem.ScopeKey, held bool, mscope store.MemoryScope,
	read OntologyRead, want map[string]bool, out *OntologySignals) error {
	if !want[signalUndeclaredFields] && !want[signalNearDuplicates] {
		return nil
	}
	var scan *fieldsScan
	if held && read.DocumentID != "" && read.Confirmed {
		var err error
		if scan, err = d.newFieldsScan(ctx, at, read); err != nil {
			return err
		}
	}
	if want[signalUndeclaredFields] {
		s, err := d.undeclaredFields(ctx, key, at, mscope, scan)
		if err != nil {
			return fmt.Errorf("%s: %w", signalUndeclaredFields, err)
		}
		out.UndeclaredFields = &s
	}
	if want[signalNearDuplicates] {
		s, err := d.nearDuplicates(ctx, key, at, mscope, scan)
		if err != nil {
			return fmt.Errorf("%s: %w", signalNearDuplicates, err)
		}
		out.NearDuplicates = &s
	}
	return nil
}

// undeclaredFields lists, per class of the confirmed ontology with an entry of its own,
// in force and not retired, the field names at least the floor of its sample carries
// that it neither declares nor inherits, and that the runtime does not keep.
func (d *Document) undeclaredFields(ctx context.Context, key, at sqlmem.ScopeKey, mscope store.MemoryScope, scan *fieldsScan) (UndeclaredFieldsSignal, error) {
	out := UndeclaredFieldsSignal{Complete: true, Classes: []UndeclaredFieldsClass{}}
	if scan == nil {
		return out, nil
	}
	out.Truncated = scan.truncated
	type cand struct {
		term memrank.OntologyTerm
		rows int
	}
	var cands []cand
	for _, t := range scan.read.Terms {
		k := signalTypeKeyOf(t.Name)
		// A class an add_fields proposal can edit: an entry of the tenant's, in force.
		if t.ChunkID == "" || t.EntryStatus != "" || scan.rows[k] < undeclaredFieldMinChunks {
			continue
		}
		cands = append(cands, cand{term: t, rows: scan.rows[k]})
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].rows != cands[j].rows {
			return cands[i].rows > cands[j].rows
		}
		return cands[i].term.Name < cands[j].term.Name
	})
	if len(cands) > fieldScanClasses {
		cands, out.Truncated = cands[:fieldScanClasses], true
	}
	budget := d.planScopeBudget
	if budget <= 0 {
		budget = ontologyPlanScopeBudget
	}
	deadline := time.Now().Add(budget)
	for _, c := range cands {
		if time.Now().After(deadline) || ctx.Err() != nil {
			out.Complete = false
			break
		}
		k := signalTypeKeyOf(c.term.Name)
		cs, err := d.fieldsSample(ctx, key, at, mscope, scan, k)
		if err != nil {
			return out, err
		}
		out.ClassesScanned++
		declared := scan.declaredFields(c.term.Name)
		row := UndeclaredFieldsClass{ChunkID: c.term.ChunkID, Class: c.term.Name, Rows: c.rows, Sampled: cs.sampled,
			Fields: []UndeclaredField{}}
		for fk, f := range cs.fields {
			name := f.name()
			// A name an add_fields proposal could not file is not offered.
			if declared[fk] || runtimeChunkField(name) || !directiveNameRe.MatchString(name) {
				continue
			}
			if f.chunks < undeclaredFieldMinChunks || len(f.docs) < undeclaredFieldMinDocs ||
				float64(f.chunks) < undeclaredFieldMinShare*float64(cs.sampled) {
				continue
			}
			row.Fields = append(row.Fields, UndeclaredField{Name: name, Type: f.inferred(), Chunks: f.chunks, Documents: len(f.docs)})
		}
		if len(row.Fields) == 0 {
			continue
		}
		sort.Slice(row.Fields, func(i, j int) bool {
			if row.Fields[i].Chunks != row.Fields[j].Chunks {
				return row.Fields[i].Chunks > row.Fields[j].Chunks
			}
			return row.Fields[i].Name < row.Fields[j].Name
		})
		out.Classes = append(out.Classes, row)
	}
	return out, nil
}

// nearDuplicateKey is the word a name normalises to: letters and digits only, case
// folded, and a plural ending taken off (-ies to -y, a final -s but not -ss).
func nearDuplicateKey(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	k := b.String()
	switch {
	case len(k) > 4 && strings.HasSuffix(k, "ies"):
		return k[:len(k)-3] + "y"
	case len(k) > 3 && strings.HasSuffix(k, "s") && !strings.HasSuffix(k, "ss"):
		return k[:len(k)-1]
	}
	return k
}

// nearDuplicateMatch says how two names with their alts match: name, alt or "".
func nearDuplicateMatch(a string, aAlt []string, b string, bAlt []string) string {
	ka, kb := nearDuplicateKey(a), nearDuplicateKey(b)
	if ka == "" || kb == "" {
		return ""
	}
	if ka == kb {
		return "name"
	}
	for _, alt := range aAlt {
		if nearDuplicateKey(alt) == kb {
			return "alt"
		}
	}
	for _, alt := range bAlt {
		if nearDuplicateKey(alt) == ka {
			return "alt"
		}
	}
	return ""
}

// nearDuplicates lists the leaf classes in force whose names match (nearDuplicateMatch)
// and that both have tenant-scope rows, when their field sets overlap at least
// nearDuplicateOverlap or they share an identity value; and, listed only, relation and
// instance pairs whose names match.
func (d *Document) nearDuplicates(ctx context.Context, key, at sqlmem.ScopeKey, mscope store.MemoryScope, scan *fieldsScan) (NearDuplicatesSignal, error) {
	out := NearDuplicatesSignal{Complete: true, Classes: []NearDuplicateClasses{}, Relations: []NearDuplicatePair{},
		Instances: []NearDuplicatePair{}}
	if scan == nil {
		return out, nil
	}
	read := scan.read
	parent := map[string]bool{}
	for _, t := range read.Terms {
		if t.EntryStatus == "" && t.Parent != "" {
			parent[signalTypeKeyOf(t.Parent)] = true
		}
	}
	var leaves []memrank.OntologyTerm
	for _, t := range read.Terms {
		k := signalTypeKeyOf(t.Name)
		if t.ChunkID != "" && t.EntryStatus == "" && !parent[k] && scan.rows[k] > 0 {
			leaves = append(leaves, t)
		}
	}
	sort.Slice(leaves, func(i, j int) bool { return leaves[i].ChunkID < leaves[j].ChunkID })

	type classPair struct {
		a, b  memrank.OntologyTerm
		match string
	}
	var pairs []classPair
	for i := range leaves {
		for j := i + 1; j < len(leaves); j++ {
			if m := nearDuplicateMatch(leaves[i].Name, leaves[i].Alt, leaves[j].Name, leaves[j].Alt); m != "" {
				pairs = append(pairs, classPair{a: leaves[i], b: leaves[j], match: m})
			}
		}
	}
	identities := map[string]map[string]bool{}
	identityOf := func(k string) (map[string]bool, error) {
		if ids, ok := identities[k]; ok {
			return ids, nil
		}
		ids := map[string]bool{}
		identities[k] = ids
		if len(scan.spellings[k]) == 0 {
			return ids, nil
		}
		tph, targs := inPlaceholders(scan.spellings[k])
		oph, oargs := inPlaceholders(ontologyReadDocs(read))
		res, err := d.planQuery(ctx, at, `SELECT identity_key FROM chunks WHERE identity_key IS NOT NULL
			AND type IN (`+tph+`) AND document_id NOT IN (`+oph+`)`, append(targs, oargs...)...)
		if err != nil {
			return nil, fmt.Errorf("identity keys: %w", err)
		}
		if res.Truncated {
			out.Truncated = true
		}
		for _, r := range res.Rows {
			// <class>:<values>; the class part differs between the two by construction.
			if v := asStr(r[0]); strings.Contains(v, ":") {
				ids[v[strings.Index(v, ":")+1:]] = true
			}
		}
		return ids, nil
	}
	fieldSet := func(t memrank.OntologyTerm) (map[string]bool, error) {
		set := scan.declaredFields(t.Name)
		cs, err := d.fieldsSample(ctx, key, at, mscope, scan, signalTypeKeyOf(t.Name))
		if err != nil {
			return nil, err
		}
		for fk, f := range cs.fields {
			if !runtimeChunkField(f.name()) {
				set[fk] = true
			}
		}
		return set, nil
	}
	var listed []NearDuplicateClasses
	for _, p := range pairs {
		fa, err := fieldSet(p.a)
		if err != nil {
			return out, err
		}
		fb, err := fieldSet(p.b)
		if err != nil {
			return out, err
		}
		overlap := jaccard(fa, fb)
		ia, err := identityOf(signalTypeKeyOf(p.a.Name))
		if err != nil {
			return out, err
		}
		ib, err := identityOf(signalTypeKeyOf(p.b.Name))
		if err != nil {
			return out, err
		}
		collisions := 0
		for v := range ia {
			if ib[v] {
				collisions++
			}
		}
		if overlap < nearDuplicateOverlap && collisions == 0 {
			continue
		}
		listed = append(listed, NearDuplicateClasses{
			Retire:       NearDuplicateClass{ChunkID: p.a.ChunkID, Class: p.a.Name, Rows: scan.rows[signalTypeKeyOf(p.a.Name)]},
			MergeInto:    NearDuplicateClass{ChunkID: p.b.ChunkID, Class: p.b.Name, Rows: scan.rows[signalTypeKeyOf(p.b.Name)]},
			Match:        p.match,
			FieldOverlap: math.Round(overlap*100) / 100, IdentityCollisions: collisions})
	}
	sort.SliceStable(listed, func(i, j int) bool {
		return listed[i].Retire.Rows+listed[i].MergeInto.Rows > listed[j].Retire.Rows+listed[j].MergeInto.Rows
	})
	if len(listed) > nearDuplicatesListed {
		listed, out.Truncated = listed[:nearDuplicatesListed], true
	}
	if err := d.nearDuplicateSurvivors(ctx, key, at, mscope, listed, &out); err != nil {
		return out, err
	}
	out.Classes = append(out.Classes, listed...)

	// Relations and instances: by name alone, listed only.
	var rels []memrank.OntologyRelation
	for _, r := range read.Relations {
		if r.ChunkID != "" && r.EntryStatus == "" {
			rels = append(rels, r)
		}
	}
	sort.Slice(rels, func(i, j int) bool { return rels[i].ChunkID < rels[j].ChunkID })
	for i := range rels {
		for j := i + 1; j < len(rels); j++ {
			if m := nearDuplicateMatch(rels[i].Name, nil, rels[j].Name, nil); m != "" {
				if len(out.Relations) == nearDuplicatesListed {
					out.Truncated = true
					break
				}
				out.Relations = append(out.Relations, NearDuplicatePair{A: rels[i].ChunkID, B: rels[j].ChunkID, Match: m})
			}
		}
	}
	var insts []memrank.OntologyInstance
	for _, in := range read.Instances {
		if in.ChunkID != "" && in.EntryStatus == "" {
			insts = append(insts, in)
		}
	}
	sort.Slice(insts, func(i, j int) bool { return insts[i].ChunkID < insts[j].ChunkID })
	for i := range insts {
		for j := i + 1; j < len(insts); j++ {
			// Two instances of different classes may share a name and be different things.
			if signalTypeKeyOf(insts[i].Class) != signalTypeKeyOf(insts[j].Class) {
				continue
			}
			if m := nearDuplicateMatch(insts[i].Name, insts[i].Alt, insts[j].Name, insts[j].Alt); m != "" {
				if len(out.Instances) == nearDuplicatesListed {
					out.Truncated = true
					break
				}
				out.Instances = append(out.Instances, NearDuplicatePair{A: insts[i].ChunkID, B: insts[j].ChunkID, Match: m})
			}
		}
	}
	return out, nil
}

// nearDuplicateSurvivors counts each listed class's dependents with one plan of their
// retirement (the plan is the one authority on what rests on an entry), then orders
// each pair so the survivor is MergeInto: more dependents, then the older entry. When
// the plan cannot count every scope, Complete is false, Dependents stay 0 and the
// tenant-scope rows decide in their place.
func (d *Document) nearDuplicateSurvivors(ctx context.Context, key, at sqlmem.ScopeKey, mscope store.MemoryScope,
	listed []NearDuplicateClasses, out *NearDuplicatesSignal) error {
	if len(listed) == 0 {
		return nil
	}
	var ids []string
	seen := map[string]bool{}
	for _, p := range listed {
		for _, id := range []string{p.Retire.ChunkID, p.MergeInto.ChunkID} {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	dependents := map[string]int{}
	for start := 0; start < len(ids) && out.Complete; start += ontologyPlanMaxChanges {
		batch := ids[start:min(start+ontologyPlanMaxChanges, len(ids))]
		changes := make([]connector.OntologyChange, 0, len(batch))
		for _, id := range batch {
			changes = append(changes, connector.OntologyChange{Op: connector.OntologyPlanRetire, Entry: id})
		}
		plan, err := d.planOntologyAt(ctx, key, mscope, changes)
		if err != nil || !plan.Complete || len(plan.Changes) != len(batch) {
			out.Complete = false // fail closed: the rows decide, and no count is shown
			break
		}
		for i, ch := range plan.Changes {
			for _, c := range ch.Counts {
				dependents[batch[i]] += c.N
			}
		}
	}
	ph, args := inPlaceholders(ids)
	res, err := d.planQuery(ctx, at, `SELECT id, created_at FROM chunks WHERE id IN (`+ph+`)`, args...)
	if err != nil {
		return fmt.Errorf("entry ages: %w", err)
	}
	created := map[string]int64{}
	for _, r := range res.Rows {
		if len(r) >= 2 {
			created[asStr(r[0])] = int64(asInt(r[1]))
		}
	}
	for i := range listed {
		p := &listed[i]
		if out.Complete {
			p.Retire.Dependents, p.MergeInto.Dependents = dependents[p.Retire.ChunkID], dependents[p.MergeInto.ChunkID]
		}
		weight := func(c NearDuplicateClass) int {
			if out.Complete {
				return c.Dependents
			}
			return c.Rows
		}
		a, b := p.Retire, p.MergeInto // a is retired unless b should be
		switch wa, wb := weight(a), weight(b); {
		case wa > wb:
			p.Retire, p.MergeInto = b, a
		case wa == wb:
			ca, cb := created[a.ChunkID], created[b.ChunkID]
			if ca < cb || (ca == cb && a.ChunkID < b.ChunkID) {
				p.Retire, p.MergeInto = b, a
			}
		}
	}
	return nil
}

// jaccard is |a ∩ b| / |a ∪ b|; two empty sets share nothing to compare, so 0.
func jaccard(a, b map[string]bool) float64 {
	union := len(a)
	inter := 0
	for k := range b {
		if a[k] {
			inter++
		} else {
			union++
		}
	}
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}
