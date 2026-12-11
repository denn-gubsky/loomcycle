package builtin

// The entity-tier WRITE path (RFC BL P4c PR 2): idempotent upsert keyed by a
// natural key, and supersede-not-delete.
//
// WHY THERE IS NO SEPARATE "CURATOR" GATE HERE, though the phase plan called for
// one. Document.Execute resolves the scope CENTRALLY, before it dispatches, so
// every op below already passes through the check P4b added: reaching `tenant`
// scope requires the operator to have listed `tenant` in BOTH memory_scopes (the
// chunk bodies) and sql_scopes (the structure). An agent holding those grants IS
// the operator's designated curator for that tenant's shared memory.
//
// Adding a second, entity-specific gate on top would duplicate that decision and
// leave two places to get it wrong — the argument made against exactly this in
// P4b, and it holds in the other direction too. What PR 2 owes instead is proof
// that the new ops cannot BYPASS the existing gate, which is asserted rather than
// assumed (see TestEntity_TenantWritesRequireBothGrants).
//
// An agent writing entities in its OWN agent scope needs no curator: that graph is
// private to it, and there is nothing shared to poison.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// entityClasses is the closed set for chunk_memory_meta.class (Locked decision
// 10). `evidential` is EXEMPT from the retention sweeper's memory-content family,
// so it is a privilege a caller can claim — validated against this set, and worth
// knowing that a model could mark its own writes evidential to make them
// un-prunable. That is tolerated because the alternative is worse: the server has
// no signal from which to infer the distinction, and dropping it would lose the
// exemption that keeps source-of-truth material from being aged out.
var entityClasses = map[string]bool{"derived": true, "evidential": true}

// upsertChunk is create-or-update keyed by natural_key within the scope — the
// idempotency primitive the entity tier is built on. Calling it twice with the
// same key yields ONE chunk, which is what stops an entity accumulating a row per
// mention.
//
// It deliberately does NOT take a `revision`, unlike update_chunk. Optimistic
// concurrency assumes the caller read the row and knows its version; an upsert's
// whole premise is that the caller knows only the natural KEY. Last-writer-wins is
// the correct semantics when the key is the identity, and pretending otherwise
// would make every consolidation pass guess a revision it has no way to hold.
func (d *Document) upsertChunk(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput) (tools.Result, error) {
	if strings.TrimSpace(in.NaturalKey) == "" {
		return errValidation("upsert_chunk: missing required field: natural_key (the idempotency handle — without it this is create_chunk)", "Pass `natural_key`, or use op=create_chunk for a chunk with no idempotency handle."), nil
	}
	if in.Class != "" && !entityClasses[in.Class] {
		return errValidation(fmt.Sprintf("upsert_chunk: unknown class %q (want derived or evidential)", in.Class), "Omit `class`, or pass derived or evidential."), nil
	}
	// The ontology governs what an entity assertion may be about, so every writer is
	// held to it here rather than only the one that carries its own list.
	if refused := d.gateEntityType(ctx, in); refused != nil {
		return *refused, nil
	}

	// Checked before anything is written: a source that does not hold refuses the
	// whole fact rather than leaving it without the link it was meant to carry.
	src, refused, err := d.checkFactSource(ctx, key, mscope, in)
	if err != nil {
		return errFrom("upsert_chunk: source: "+err.Error(), err), nil
	}
	if refused != nil {
		return *refused, nil
	}
	if src != nil && in.SourceQuote == "" {
		in.SourceQuote = src.quote
	}
	in.newSource = src != nil

	existing, held, err := d.chunkByNaturalKey(ctx, key, in.NaturalKey)
	if err != nil {
		return errFrom("upsert_chunk: lookup: "+err.Error(), err), nil
	}
	if existing != "" && held != in.NaturalKey {
		// Reached through a renamed class's alias: the subject keeps the key it holds,
		// which the metadata write below would otherwise put back to the old one.
		in.NaturalKey = held
	}
	// Backstop for the op gate (RFC FY P2): a key naming the root of a reserved
	// document would rewrite that root in place.
	if existing != "" {
		if r := d.reservedRootWriteRefusal(ctx, key, "upsert_chunk", existing); r != nil {
			return *r, nil
		}
		// An ontology entry changes through update_chunk, past its checks (RFC GQ P2.3).
		if r := d.ontologyUpsertRefusal(ctx, key, existing); r != nil {
			return *r, nil
		}
	}
	// Re-typing a subject through its key is checked before anything is written and
	// announced after. A type with a subject was already held to the entity types above.
	var retype *subjectRetype
	if existing != "" && in.Type != "" {
		rt, refused, rerr := d.checkSubjectRetype(ctx, key, "upsert_chunk", existing, in.Type, strings.TrimSpace(in.Subject) != "")
		if rerr != nil {
			return errFrom("upsert_chunk: "+rerr.Error(), rerr), nil
		}
		if refused != nil {
			return *refused, nil
		}
		retype = rt
	}
	// The `principal` field is the operator's (see update_chunk); a new chunk is held
	// to it by create_chunk.
	if existing != "" {
		refused, herr := d.holdPrincipalField(ctx, key, mscope, "upsert_chunk", existing, in.Fields)
		if herr != nil {
			return errFrom("upsert_chunk: "+herr.Error(), herr), nil
		}
		if refused != nil {
			return *refused, nil
		}
	}

	// upsert_chunk IS the fact-tier write op — every write through it gets a
	// sidecar row — so it is the right place to decide that this chunk's body row
	// carries provenance. Set once, before either branch, because a fact reaches
	// the k/v plane through create_chunk when it is new and through the entity body
	// writer when it already exists; stamping only one of those would leave the
	// discriminator depending on whether a fact had been seen before.
	//
	// A drained pending row, when the caller named one, OVERRIDES the ambient
	// attribution — the same override the k/v path applies, and for the same reason:
	// a server-recorded producer beats an ambient guess. It also fills session_id,
	// which had NO writer in this plane at all, because the run id is on the context
	// and the session id is not.
	in.bodyOrigin = originForEntityWrite(ctx)
	if prov, ok := d.resolveChunkPending(ctx, mscope, docMemScopeID(mscope, key), in.FromPending); ok {
		if prov.Origin != "" {
			in.bodyOrigin = prov.Origin
		}
		in.pendingProv = &prov
	}

	if existing == "" {
		// Delegate the INSERT to create_chunk rather than writing a second insert
		// path. It owns the parent/position/document-exists validation, and a
		// duplicate would drift from it silently.
		// The fact's valid_at/invalid_at belong to its sidecar (writeChunkMeta
		// below), not to the chunk's own interval: the two are separate claims,
		// and copying one onto the other would make every fact a dated chunk.
		cin := in
		cin.ValidAt, cin.InvalidAt = nil, nil
		res, cerr := d.createChunk(ctx, key, mscope, cin)
		if cerr != nil || res.IsError {
			return res, cerr
		}
		var created struct {
			ID string `json:"id"`
		}
		if uerr := json.Unmarshal([]byte(res.Text), &created); uerr != nil || created.ID == "" {
			return errBusiness("upsert_chunk: created the chunk but could not read its id back", "The chunk may exist without its natural_key. Find it with op=search before writing again, so a retry does not create a duplicate."), nil
		}
		if werr := d.writeChunkMeta(ctx, key, created.ID, in); werr != nil {
			return errFrom("upsert_chunk: chunk created but its metadata write failed: "+werr.Error(), werr), nil
		}
		out := map[string]any{"id": created.ID, "natural_key": in.NaturalKey, "created": true}
		d.afterFactUpsert(ctx, key, mscope, created.ID, in, src, out)
		return okJSON(out)
	}

	// Update in place. Only the fields the caller actually supplied move, so an
	// upsert that carries a new body does not blank a title it never mentioned.
	if uerr := d.updateChunkForUpsert(ctx, key, mscope, existing, in); uerr != nil {
		return errFrom("upsert_chunk: "+uerr.Error(), uerr), nil
	}
	// A keyed chunk can be a document's root (a homed subject's document is rooted
	// at its subject chunk), so mirror what moved onto the documents row. Here
	// rather than in the upsert_chunk op handler so remember and sync, which call
	// this directly, mirror too. Only when updateChunkForUpsert could have moved
	// one (it sets title/type/status only when supplied); otherwise it is a
	// guaranteed 0-row UPDATE on the entity tier's hot path.
	if in.Title != "" || in.Type != "" || in.Status != "" {
		if merr := d.mirrorRootFacets(ctx, key, existing); merr != nil {
			return errFrom("upsert_chunk: "+merr.Error(), merr), nil
		}
	}
	if werr := d.writeChunkMeta(ctx, key, existing, in); werr != nil {
		return errFrom("upsert_chunk: metadata write failed: "+werr.Error(), werr), nil
	}
	out := map[string]any{"id": existing, "natural_key": in.NaturalKey, "created": false}
	d.afterFactUpsert(ctx, key, mscope, existing, in, src, out)
	if why := d.announceRetype(ctx, key, mscope, retype); why != "" {
		out["not_announced"] = why
	}
	return okJSON(out)
}

// chunkIDByNaturalKey resolves the scope's chunk for a natural key, or "" when
// absent. The lookup is an indexed point read on chunk_memory_meta — the reason
// the key lives in SQL rather than in the chunk's `fields` blob.
func (d *Document) chunkIDByNaturalKey(ctx context.Context, key sqlmem.ScopeKey, naturalKey string) (string, error) {
	id, _, err := d.chunkByNaturalKey(ctx, key, naturalKey)
	return id, err
}

// chunkByNaturalKey is chunkIDByNaturalKey with the key the chunk holds: naturalKey
// itself, or — for a subject key a class rename rewrote (subject_key_aliases, RFC GQ
// ruling Q1) — the key it became, so a writer still deriving the old key reaches the
// same subject instead of minting a second one. A key held directly always wins over an
// alias. One round trip: the alias lookup rides in the same statement.
func (d *Document) chunkByNaturalKey(ctx context.Context, key sqlmem.ScopeKey, naturalKey string) (string, string, error) {
	res, err := d.query(ctx, key, `SELECT chunk_id, natural_key, 0 FROM chunk_memory_meta WHERE natural_key = ?
		UNION ALL SELECT m.chunk_id, m.natural_key, 1 FROM subject_key_aliases a
		  JOIN chunk_memory_meta m ON m.natural_key = a.to_key WHERE a.from_key = ?`, naturalKey, naturalKey)
	if schemaMissing(err) {
		// A scope read without provisioning (a plan's read) may predate the alias
		// table; it holds no alias then.
		res, err = d.query(ctx, key, `SELECT chunk_id, natural_key, 0 FROM chunk_memory_meta WHERE natural_key = ?`, naturalKey)
	}
	if err != nil {
		return "", "", err
	}
	id, held, best := "", "", 2
	for _, r := range res.Rows {
		if len(r) < 3 {
			continue
		}
		if p := asInt(r[2]); p < best {
			id, held, best = asStr(r[0]), asStr(r[1]), p
		}
	}
	return id, held, nil
}

// updateChunkForUpsert applies the supplied fields to an existing chunk without a
// revision check (see upsertChunk). Absent fields are left alone.
func (d *Document) updateChunkForUpsert(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, chunkID string, in docInput) error {
	// The revision bump and the body write below are one write of the chunk: under
	// update_chunk's lease, no update_chunk lands between them and has its body
	// overwritten by this one's (F-5).
	release, err := d.holdChunkUpdateLease(ctx, key, chunkID)
	if err != nil {
		return err
	}
	defer release()
	sets := []string{"updated_at = ?", "revision = revision + 1"}
	args := []any{time.Now().UnixNano()}
	if in.Title != "" {
		sets = append(sets, "title = ?")
		args = append(args, in.Title)
	}
	if in.Type != "" {
		sets = append(sets, "type = ?")
		args = append(args, in.Type)
	}
	if in.Status != "" {
		sets = append(sets, "status = ?")
		args = append(args, in.Status)
	}
	args = append(args, chunkID)
	if err := d.exec(ctx, key, `UPDATE chunks SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...); err != nil {
		return err
	}
	// Body/fields live in the Memory k/v plane. Only rewrite when the caller sent
	// something: writeBody replaces BOTH halves, so an unconditional write would
	// erase fields on a body-only upsert — the failure that emptied this store once.
	if in.Body != "" || len(in.Fields) > 0 {
		body, fields := in.Body, in.Fields
		if in.Body == "" || len(in.Fields) == 0 {
			cur, rerr := d.readBody(ctx, mscope, key, chunkID)
			if rerr != nil {
				return rerr
			}
			if in.Body == "" {
				body = cur.Body
			}
			if len(in.Fields) == 0 {
				fields = cur.Fields
			}
		}
		// The SAME origin the sidecar records, so the body row carries the one
		// signal that distinguishes a fact from prose. Without it a collapsed fact
		// — whose body row becomes its only home — reads as a document.
		return d.writeBodyAs(ctx, mscope, key, chunkID, "", body, fields, in.bodyOrigin)
	}
	return nil
}

// chunkMetaRow is a sidecar row as stored. Nullable columns are pointers so
// "absent" survives a read/write round trip — writing 0 where NULL was is the
// difference between "never retired" and "retired at the unix epoch".
type chunkMetaRow struct {
	ValidAt    *int64
	InvalidAt  *int64
	CreatedAt  *int64
	ExpiredAt  *int64
	Class      string
	Origin     string
	Confidence *float64
	SessionID  string
	RunID      string
	EventSeq   *int64
	NaturalKey string
	// SourceQuote is the span the claim was derived from — the text a verifier
	// checks the claim against. Empty means unverifiable, not false: every fact
	// written before the column existed has none.
	SourceQuote string
	// Subject is what the assertion is about. Paired with the chunk's type; a document
	// chunk has neither.
	Subject string
	// JudgedAt and JudgeReason are the PROVENANCE of Confidence — when a verdict was
	// reached and on what ground. Nil JudgedAt means never judged, which is a different
	// state from judged-and-refuted and the one withholding depends on.
	JudgedAt    *int64
	JudgeReason string
	// JudgedBy is "operator" or the agent's name — server-stamped, never supplied by
	// the caller. NULL on a verdict recorded before the column existed, which reads as
	// unknown rather than as either party.
	JudgedBy string
	// ObservedAt is WHEN THE CLAIM WAS SAID — a third timeline, independent of both
	// pairs above. A fact can be undated in the world (no valid_at) and still have a
	// precise utterance time, which is what `when` narrows on; conflating the two
	// loses the only date most facts actually carry.
	ObservedAt *int64
	// AccessCount / LastAccessedAt are RETRIEVAL telemetry, not content: access_count
	// feeds the recall ranker's frequency term. Nil means never recorded, which is a
	// different state from a count of zero.
	AccessCount    *int64
	LastAccessedAt *int64
	// SourceGone is set once the chunk this fact was derived from was deleted
	// (snapshotDerivedQuotes). Its quote stays on the fact; this says where it came
	// from is gone.
	SourceGone bool
}

// readChunkMeta returns the chunk's sidecar row, or found=false when it has none.
func (d *Document) readChunkMeta(ctx context.Context, key sqlmem.ScopeKey, chunkID string) (row chunkMetaRow, found bool, err error) {
	res, err := d.query(ctx, key,
		`SELECT valid_at, invalid_at, created_at, expired_at, class, origin, confidence, session_id, run_id, event_seq, natural_key, coalesce(source_quote, ''), coalesce(subject, ''), judged_at, coalesce(judge_reason, ''), coalesce(judged_by, ''), observed_at, access_count, last_accessed_at, source_gone
		   FROM chunk_memory_meta WHERE chunk_id = ?`, chunkID)
	if err != nil || len(res.Rows) == 0 {
		return chunkMetaRow{}, false, err
	}
	r := res.Rows[0]
	return chunkMetaRow{
		ValidAt: asInt64Ptr(r[0]), InvalidAt: asInt64Ptr(r[1]),
		CreatedAt: asInt64Ptr(r[2]), ExpiredAt: asInt64Ptr(r[3]),
		Class: asStr(r[4]), Origin: asStr(r[5]), Confidence: asFloat64Ptr(r[6]),
		SessionID: asStr(r[7]), RunID: asStr(r[8]), EventSeq: asInt64Ptr(r[9]),
		NaturalKey: asStr(r[10]), SourceQuote: asStr(r[11]), Subject: asStr(r[12]),
		JudgedAt: asInt64Ptr(r[13]), JudgeReason: asStr(r[14]), JudgedBy: asStr(r[15]),
		ObservedAt:  asInt64Ptr(r[16]),
		AccessCount: asInt64Ptr(r[17]), LastAccessedAt: asInt64Ptr(r[18]),
		SourceGone: asInt(r[19]) != 0,
	}, true, nil
}

// chunkMetaToJSON renders a fact's sidecar row as the get_chunk / list_facts
// `entity` block. Timestamps stay raw unix-nanos int64 (lossless — the UI
// formats them), matching graph_recall's valid_at/invalid_at output. Nil/empty
// fields are omitted (as graphChunk omits nil timestamps), EXCEPT `retired`,
// which is always present so a reader never has to infer it from an absent key.
//
// `retired` keys on expired_at (SYSTEM time), not invalid_at: the supersede path
// closes expired_at and the retired predicate keys on it (see writeChunkMeta). A
// future world-time invalid_at is a still-current fact with a known end, so
// keying `retired` on invalid_at would report such a fact as retired.
func chunkMetaToJSON(m chunkMetaRow) map[string]any {
	out := map[string]any{"retired": m.ExpiredAt != nil}
	if m.ValidAt != nil {
		out["valid_at"] = *m.ValidAt
	}
	if m.InvalidAt != nil {
		out["invalid_at"] = *m.InvalidAt
	}
	// observed_at is emitted beside the two intervals because it answers a
	// different question from either: not when the claim was true, but when it was
	// made. A reader that only sees valid_at cannot date an undated fact at all.
	if m.ObservedAt != nil {
		out["observed_at"] = *m.ObservedAt
	}
	if m.CreatedAt != nil {
		out["created_at"] = *m.CreatedAt
	}
	if m.ExpiredAt != nil {
		out["expired_at"] = *m.ExpiredAt
	}
	if m.Class != "" {
		out["class"] = m.Class
	}
	if m.Origin != "" {
		out["origin"] = m.Origin
	}
	if m.NaturalKey != "" {
		out["natural_key"] = m.NaturalKey
	}
	if m.Confidence != nil {
		out["confidence"] = *m.Confidence
	}
	if m.SessionID != "" {
		out["session_id"] = m.SessionID
	}
	if m.RunID != "" {
		out["run_id"] = m.RunID
	}
	if m.EventSeq != nil {
		out["event_seq"] = *m.EventSeq
	}
	if m.SourceQuote != "" {
		out["source_quote"] = m.SourceQuote
	}
	if m.Subject != "" {
		out["subject"] = m.Subject
	}
	if m.JudgedAt != nil {
		out["judged_at"] = *m.JudgedAt
		// Reported alongside, never instead: a withheld fact whose ground is not stated
		// is indistinguishable from a bug.
		out["withheld"] = m.Confidence != nil && *m.Confidence < withholdBelowConfidence
	}
	if m.JudgeReason != "" {
		out["judge_reason"] = m.JudgeReason
	}
	if m.JudgedBy != "" {
		out["judged_by"] = m.JudgedBy
	}
	return out
}

// identityNodeExclusion drops entity IDENTITY nodes from a fact population. It
// expects chunk_memory_meta aliased `m`.
//
// The consolidation pass mirrors one extracted fact as TWO chunks: the claim, and
// an identity node for the subject the claim is about, joined by an `about` edge
// pointing FROM the claim TO the subject. Both carry entity metadata — a
// natural_key is what makes either upsert idempotent — so both land in
// chunk_memory_meta. But an identity node can never carry a source span, and not
// for want of trying: a subject is not a claim, and there is nothing about
// "Ollama" for a quote to support. The pass says so where it writes them.
//
// Counting them as facts made verification_stats understate coverage by a margin
// that GROWS with the graph, since every new subject adds another permanently
// span-less row. Measured on a live store: 0.579 reported against 0.846 true, and
// 7 facts reported as impossible to check where the real answer was 1. An operator
// watching that number would read a healthy store as a failing one.
//
// WHY THE EDGE, AND NOT THE CHUNK TYPE. A distilled fact's type is the constant
// "fact", which makes `type = 'fact'` look like the obvious test — but `remember`
// stamps the CALLER's type, so that filter drops operator-remembered facts.
// Measured on the same store: one remembered fact landed as type `object` while
// CARRYING a span. Dropping verified facts from the coverage figure is the error
// direction that loses data, which is the one this whole line exists to avoid. A
// body test is not available either — the chunks table has no body column, because
// bodies live in the Memory k/v plane where SQL cannot reach them.
//
// Being the target of an `about` edge is what an identity node structurally IS. It
// needs no schema change and no re-stamping, so it holds for stores that already
// exist. An orphan subject whose edge write failed still counts, which is exactly
// today's behaviour — the over-counting direction, not the data-losing one.
//
// A live `about` statement only, as every other `about` reader: one rejected or
// judged unsupported no longer says its target is the subject of anything.
var identityNodeExclusion = `NOT EXISTS (SELECT 1 FROM chunk_edges e ` +
	`WHERE e.to_id = m.chunk_id AND e.kind = 'about' AND ` + edgeLiveClause + `)`

// listFacts returns the scope's facts — chunks that HAVE a chunk_memory_meta
// sidecar — as metadata only, no bodies. It is the browse surface behind the
// human-facing memory view: a viewer fetches a fact's body via get_chunk on
// click, exactly as graph_recall returns no body. The INNER JOIN is what makes
// "fact" mean "has a sidecar" rather than "any chunk".
func (d *Document) listFacts(ctx context.Context, key sqlmem.ScopeKey, in docInput) (tools.Result, error) {
	if in.Class != "" && !entityClasses[in.Class] {
		return errValidation("list_facts: class must be one of: derived, evidential", ""), nil
	}
	// Same default/cap as graph_recall — a fact list is a browse surface, so the
	// bound is a page size, not a correctness limit.
	limit := graphDefaultLimit
	if in.Limit > 0 {
		limit = in.Limit
	}
	if limit > graphMaxLimit {
		limit = graphMaxLimit
	}

	where := []string{}
	args := []any{}
	// RFC BZ subtype expansion: listing facts of type `event` must also list the
	// `incident` facts, or the taxonomy an operator built changes no answers.
	typeExpansion := d.expandTypeFilter(ctx, in.Type)
	if frag, targs := typeFilterSQL("c.type", typeExpansion); frag != "" {
		where = append(where, frag)
		args = append(args, targs...)
	}
	// A refuted fact is withheld here rather than deleted anywhere. Fails open on NULL:
	// nothing supplies a confidence today, so a floor that treated NULL as low would hide
	// every fact in every existing store.
	if frag := withholdClause("m.confidence", in.IncludeRefuted); frag != "" {
		where = append(where, frag)
	}
	if in.Class != "" {
		where = append(where, "m.class = ?")
		args = append(args, in.Class)
	}
	if in.ClaimsOnly {
		where = append(where, identityNodeExclusion)
	}
	// THE INVERSE DIRECTION. The SELECT below already returns m.run_id, so a
	// caller could read provenance off every fact and filter client-side; making
	// it a WHERE is what turns "where did this come from" into a two-way
	// relation rather than a field you can only inspect after fetching
	// everything.
	if in.SourceRunID != "" {
		where = append(where, "m.run_id = ?")
		args = append(args, in.SourceRunID)
	}
	if in.DocumentID != "" {
		where = append(where, "c.document_id = ?")
		args = append(args, in.DocumentID)
	}
	// THE SUBJECT FILTER, which document_id deliberately is NOT. Filing is
	// single-parent, so "Dave works at the shop" lives in Dave's document and only
	// points at the shop; a document filter would answer "what do we know about the
	// shop" without it, and the second subject would silently lose every relation
	// fact it is named in. Children UNION inbound references — one document read
	// plus one indexed probe, not a traversal.
	if in.About != "" {
		docID, ok, derr := d.documentOfChunk(ctx, key, in.About)
		if derr != nil {
			return errFrom("list_facts: about: "+derr.Error(), derr), nil
		}
		if !ok {
			// Reported rather than answered with an empty list: a filter naming a
			// chunk that does not exist is a caller mistake, and "no facts about it"
			// is indistinguishable from "that subject has none".
			return errNotFound("list_facts: no such chunk: "+in.About+
				" (about takes a SUBJECT's entity chunk id — a subject document's root_chunk_id)", "Pass a subject document's root_chunk_id; find one with op=query_documents or op=search."), nil
		}
		frag, fargs := factsAboutSubjectSQL(in.About, docID)
		where = append(where, frag)
		args = append(args, fargs...)
	} else if in.Across {
		// REFUSED rather than ignored. `across_scopes` unifies ONE SUBJECT across the
		// scopes that know it, and without `about` there is no subject to unify — so
		// the flag would silently do nothing and the caller would read the local answer
		// as the wide one. That silent-downgrade shape is what a dropped source
		// selector already cost once.
		return errValidation("list_facts: across_scopes needs `about` — it finds the SAME "+
			"SUBJECT in your other readable scopes, so there has to be a subject to find", "Pass `about` with across_scopes, or drop across_scopes."), nil
	}
	// Reuse graph_recall's temporal filter so "currently true" means the same
	// thing on both surfaces. The INNER JOIN makes m.chunk_id non-null, so the
	// clause's `m.chunk_id IS NULL OR ...` disjunct is inert here (which is
	// correct: a JOINed row always has a sidecar). Empty when include_retired.
	//
	// as_of is the shared both-intervals rule: a fact chunk that carries its own
	// valid_at/invalid_at must contain the instant on both. The "true now" default
	// deliberately stays sidecar-only here, unlike graph_recall's: document sync
	// enumerates a peer's keyed chunks through this op's default, so filtering it
	// on a chunk's own dates would stop a repealed edition from syncing.
	temporal, targs := graphTemporalClause(in)
	if in.AsOf != nil && !in.IncludeRetired {
		temporal, targs = asOfClause(*in.AsOf)
	}
	if temporal != "" {
		where = append(where, temporal)
		args = append(args, targs...)
	}

	stmt := `SELECT c.id, c.document_id, c.parent_id, c.position, c.title, c.type, c.status, c.revision,
	                m.valid_at, m.invalid_at, m.created_at, m.expired_at, m.class, m.origin, m.confidence,
	                m.session_id, m.run_id, m.event_seq, m.natural_key, coalesce(m.source_quote, ''), coalesce(m.subject, ''),
	                m.judged_at, coalesce(m.judge_reason, ''), coalesce(m.judged_by, '')
	           FROM chunks c JOIN chunk_memory_meta m ON m.chunk_id = c.id WHERE c.deleted_at IS NULL`
	if len(where) > 0 {
		stmt += " AND " + strings.Join(where, " AND ")
	}
	// Over-fetch by one to detect truncation without a second COUNT round trip.
	stmt += " ORDER BY m.created_at DESC LIMIT ?"
	args = append(args, limit+1)

	res, err := d.query(ctx, key, stmt, args...)
	if err != nil {
		return errFrom("list_facts: "+err.Error(), err), nil
	}
	truncated := len(res.Rows) > limit
	rows := res.Rows
	if truncated {
		rows = rows[:limit]
	}

	facts := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		// Scan the m.* columns back into a chunkMetaRow so the per-fact `entity`
		// block is byte-identical to get_chunk's — one formatter, no drift.
		meta := chunkMetaRow{
			ValidAt: asInt64Ptr(r[8]), InvalidAt: asInt64Ptr(r[9]),
			CreatedAt: asInt64Ptr(r[10]), ExpiredAt: asInt64Ptr(r[11]),
			Class: asStr(r[12]), Origin: asStr(r[13]), Confidence: asFloat64Ptr(r[14]),
			SessionID: asStr(r[15]), RunID: asStr(r[16]), EventSeq: asInt64Ptr(r[17]),
			NaturalKey: asStr(r[18]), SourceQuote: asStr(r[19]), Subject: asStr(r[20]),
			JudgedAt: asInt64Ptr(r[21]), JudgeReason: asStr(r[22]), JudgedBy: asStr(r[23]),
		}
		fact := map[string]any{
			"id":          asStr(r[0]),
			"document_id": asStr(r[1]),
			"position":    asInt(r[3]),
			"title":       asStr(r[4]),
			"revision":    asInt(r[7]),
			"entity":      chunkMetaToJSON(meta),
		}
		if pid := asStr(r[2]); pid != "" {
			fact["parent_id"] = pid
		}
		if typ := asStr(r[5]); typ != "" {
			fact["type"] = typ
		}
		if status := asStr(r[6]); status != "" {
			fact["status"] = status
		}
		facts = append(facts, fact)
	}
	out := map[string]any{"facts": facts, "count": len(facts), "truncated": truncated}
	// REPORTED for the same reason query_chunks reports it: the filter that ran is
	// wider than the one that was asked for, and a count nobody can account for reads
	// as a bug rather than as a working taxonomy.
	if len(typeExpansion) > 1 {
		out["type_expanded_to"] = typeExpansion
	}
	// THE SAME SUBJECT, WHEREVER ELSE IT IS KNOWN. A subject exists once per scope, so
	// its facts split across them the moment one is placed in the tenant plane or an
	// adoption mints a registry entry. Without this, "what do we know about X" answers
	// with whichever half the caller happened to be reading.
	//
	// Present only when asked for, so every existing caller's response is unchanged.
	if in.Across && in.About != "" {
		if elsewhere := d.subjectAcrossScopes(ctx, key.Scope,
			d.naturalKeyOf(ctx, key, in.About), limit, true); len(elsewhere) > 0 {
			out["across_scopes"] = elsewhere
		}
	}
	// WHERE THE SUBJECT IS MENTIONED. Facts are ABOUT it; passages that name it in
	// a [[link]] MENTION it, and a dossier that listed only the facts would hide
	// where else the subject comes up. Present only when there are any, so a scope
	// without mentions answers exactly as before.
	if in.About != "" {
		if mentions, merr := d.mentionedIn(ctx, key, in.About, limit); merr == nil && len(mentions) > 0 {
			out["mentioned_in"] = mentions
		}
	}
	return okJSONCount(out, len(facts))
}

// writeChunkMeta upserts the sidecar row, PRESERVING every field the caller did not
// supply.
//
// The preservation is the whole point and it was missing. `upsertChunk` already
// takes care not to blank a title an upsert never mentioned — then called this,
// which rebuilt the sidecar from defaults. So the two halves of one operation had
// opposite semantics, and a re-observation of an existing fact silently:
//
//   - dropped `class: evidential` back to `derived`, defeating the retention
//     exemption that keeps source-of-truth material from being aged out;
//   - reset `created_at`, so "when did we first believe this" became "when did we
//     last write it" — the bi-temporal record erased by re-observation;
//   - cleared `invalid_at` and `expired_at`, UN-RETIRING a superseded fact. The
//     stale row came back as current beside the one that replaced it, while the
//     `supersedes` edge still said it had been replaced. Two contradictory facts,
//     both live, in a store other agents read as ground truth.
//
// That last one is the failure supersede-not-delete exists to prevent, and a
// consolidator upserts by natural key on EVERY pass — so corrections were
// impermanent by construction.
//
// A retired fact is NOT revivable through this op, and that is deliberate rather
// than an omission. `invalid_at` (world time) is caller-settable, so an upsert can
// move when the fact stopped being true; `expired_at` (system time) is not, and the
// retired predicate keys on it. So pushing invalid_at into the future does not bring
// a superseded fact back — measured, not assumed.
//
// That is the correct shape for a bi-temporal store: system time is append-only.
// "We stopped believing X at T" is itself a historical fact, and erasing it would be
// rewriting history rather than recording a change of mind. The way to retract a
// correction is to record another one — write a new fact and supersede the
// superseder, which leaves the whole chain and its timestamps intact.
//
// Delete-then-insert rather than ON CONFLICT, matching the two existing upserts in
// this file — one portable statement beats a per-dialect split.
//
// `origin` and the provenance triple stay SERVER-STAMPED and deliberately not
// readable from the input. A forgeable origin would let any agent label its own
// writes as machine-distilled, and the column has to stay a trustworthy filter for
// the ones that really are — the same rule the consolidation queue's origin follows.
func (d *Document) writeChunkMeta(ctx context.Context, key sqlmem.ScopeKey, chunkID string, in docInput) error {
	now := time.Now().UnixNano()
	prev, hadPrev, err := d.readChunkMeta(ctx, key, chunkID)
	if err != nil {
		// Refuse rather than fall back to defaults. Falling back is exactly the bug
		// above: a read fault would silently un-retire a fact and strip its class.
		return err
	}

	// valid_at — caller, else what was already believed, else UNSET.
	//
	// It used to default to `now`, and that was a fabrication: world-time is not
	// write-time, and on a measured corpus 117 of 120 sidecar rows carried a
	// valid_at that was simply when the row was written, while the same facts were
	// honestly undated in the k/v plane. An instant nobody asserted is worse than
	// no instant, because a reader cannot tell it from one that was.
	//
	// Leaving it NULL is safe by construction, not by luck: the as-of predicate is
	// already `(m.valid_at IS NULL OR m.valid_at <= ?)`, so an undated fact still
	// answers "what was true then" — it is only excluded from a window it never
	// claimed to be in.
	var validAt *int64
	if hadPrev && prev.ValidAt != nil {
		validAt = prev.ValidAt
	}
	if in.ValidAt != nil {
		validAt = in.ValidAt
	}
	// observed_at — caller, else preserved. Preserved for the same reason as the
	// provenance triple: an operator rewording a fact is not withdrawing the claim
	// about when it was said.
	observedAt := prev.ObservedAt
	if in.ObservedAt != nil {
		observedAt = in.ObservedAt
	}
	// invalid_at — caller, else preserved. Preserving is what keeps a retirement
	// retired across a re-observation.
	invalidAt := int64Arg(prev.InvalidAt)
	if in.InvalidAt != nil {
		invalidAt = *in.InvalidAt
	}
	// created_at / expired_at are SYSTEM time and never caller-settable: the first
	// is when the store began believing this, the second when it stopped. Only a
	// first write sets one and only supersede sets the other.
	createdAt := now
	if hadPrev && prev.CreatedAt != nil {
		createdAt = *prev.CreatedAt
	}
	expiredAt := int64Arg(prev.ExpiredAt)

	class := prev.Class
	if in.Class != "" {
		class = in.Class
	}
	if class == "" {
		class = "derived"
	}
	confidence := float64Arg(prev.Confidence)
	if in.Confidence != nil {
		confidence = *in.Confidence
	}
	// The provenance triple is preserved when this write cannot supply it — an
	// operator editing a fact an agent recorded should not erase which run recorded
	// it. `origin` DOES re-stamp, because it describes whoever wrote the content
	// that is there now.
	runID := tools.RunID(ctx)
	if runID == "" {
		runID = prev.RunID
	}
	// The pending row WINS over the ambient run context when the caller attributed
	// this write to one: it names the run and session the fact was distilled FROM,
	// which is the source reference, whereas the ctx run id is merely the run doing
	// the writing. sessionID has no other writer in this plane at all.
	sessionID := prev.SessionID
	// The caller's, when it has one and the server has not resolved a better answer
	// from a drained row. A transcript-path fact has no pending row, so this is its
	// only route to the chat half of its source reference.
	if in.SourceSessionID != "" {
		sessionID = in.SourceSessionID
	}
	if in.pendingProv != nil {
		if in.pendingProv.SourceRunID != "" {
			runID = in.pendingProv.SourceRunID
		}
		if in.pendingProv.SourceSessionID != "" {
			sessionID = in.pendingProv.SourceSessionID
		}
	}
	naturalKey := in.NaturalKey
	if naturalKey == "" {
		naturalKey = prev.NaturalKey
	}
	// PRESERVED when this write cannot supply it, like the provenance triple above.
	// An operator correcting a fact's wording must not strip the span that fact was
	// derived from — the evidence outlives the edit.
	sourceQuote := in.SourceQuote
	if sourceQuote == "" {
		sourceQuote = prev.SourceQuote
	}
	// Preserved on absence, like the span: an edit that does not restate the subject is
	// not withdrawing it.
	subject := in.Subject
	if subject == "" {
		subject = prev.Subject
	}
	// The verdict's provenance is PRESERVED, never re-stamped here. Only judge_fact sets
	// it, so an ordinary edit neither invents a judgement nor erases one — and a fact
	// whose text changed after being judged keeps the reason, which is what tells an
	// operator the verdict may be stale.
	judgedAt := int64Arg(prev.JudgedAt)
	judgeReason := prev.JudgeReason
	judgedBy := prev.JudgedBy
	// PRESERVED, except when this write names a new source. The column came by ALTER
	// with DEFAULT 0, so leaving it out of the insert below silently cleared it: a
	// rewording made a fact whose source was deleted look sourced again. A write that
	// supplies a source_chunk_id checked live (checkFactSource) gives the fact a
	// source again, so that one write clears it.
	sourceGone := 0
	if prev.SourceGone && !in.newSource {
		sourceGone = 1
	}

	// Read before the delete, so the ontology read does not widen the window in which
	// the fact has no sidecar row.
	ontologyContent := d.ontologyContentArg(ctx)
	if err := d.exec(ctx, key, `DELETE FROM chunk_memory_meta WHERE chunk_id = ?`, chunkID); err != nil {
		return err
	}
	return d.exec(ctx, key,
		`INSERT INTO chunk_memory_meta
		   (chunk_id, valid_at, invalid_at, created_at, expired_at, class, origin, confidence, session_id, run_id, event_seq, natural_key, source_quote, subject, judged_at, judge_reason, judged_by, observed_at, access_count, last_accessed_at, ontology_version, ontology_content, source_gone)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		chunkID, int64Arg(validAt), invalidAt, createdAt, expiredAt, class,
		originForEntityWriteWith(ctx, in), confidence,
		// session_id has no writer yet: it is not on the run ctx, only the run id is.
		// Preserved rather than nulled so the consolidation path — which CAN fill it
		// when it relays a drained pending row — does not lose it to the next upsert.
		nullIfEmpty(sessionID), nullIfEmpty(runID), int64Arg(prev.EventSeq),
		nullIfEmpty(naturalKey), nullIfEmpty(sourceQuote), nullIfEmpty(subject),
		judgedAt, nullIfEmpty(judgeReason), nullIfEmpty(judgedBy),
		int64Arg(observedAt),
		// PRESERVED, never stamped here. Nothing in the chunk plane counts a read
		// yet — the k/v row still owns retrieval telemetry — so an upsert must not
		// reset a count it cannot produce.
		int64Arg(prev.AccessCount), int64Arg(prev.LastAccessedAt),
		// STAMPED, never preserved: the vocabulary a fact is "written under" is the one
		// in force at its latest write (RFC FO §3.6), by revision and by content (RFC GQ
		// P3.2). This delete-and-insert names every column it keeps; one left out here
		// is cleared by every upsert.
		d.ontologyVersionArg(ctx), ontologyContent,
		sourceGone)
}

// int64Arg / float64Arg turn a nullable read back into a bind arg that round-trips
// NULL as NULL. A plain zero would assert an instant (the unix epoch) or a
// confidence of 0 where the column said "unknown".
func int64Arg(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

func float64Arg(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

// asInt64Ptr / asFloat64Ptr read a nullable numeric cell as a pointer, so a NULL
// survives the round trip. asInt64Ptr reuses asInt64's presence/value split (see
// its comment: NULL and a real 0 are different claims here).
func asInt64Ptr(v any) *int64 {
	if n, ok := asInt64(v); ok {
		return &n
	}
	return nil
}

func asFloat64Ptr(v any) *float64 {
	switch t := v.(type) {
	case nil:
		return nil
	case float64:
		return &t
	case float32:
		f := float64(t)
		return &f
	case int64:
		f := float64(t)
		return &f
	case int:
		f := float64(t)
		return &f
	}
	return nil
}

// originForEntityWrite decides the provenance label from the RUN, never the input.
// A write arriving with no run id is an operator acting by hand (the MCP/off-run
// plane); one inside a run is an agent.
// resolveChunkPending reads the provenance the server recorded on a drained
// pending row. A miss is SILENT and the write still succeeds, matching Memory set:
// an unknown or unowned id must not cost a fact its write, and distinguishing "no
// such row" from "not yours" would leak which ids exist.
//
// The cross-scope retry is the one the k/v path already needs, for the same
// measured reason: a consolidation pass drains the queue in the USER scope and,
// when the ontology declares the fact's type shared, writes the fact to the TENANT
// scope — so the primary lookup misses and the placed fact lands with no
// server-stamped origin and no session id. NOT an authorization widening: the
// fallback tuple is built from the run's OWN identity, never from caller input.
func (d *Document) resolveChunkPending(ctx context.Context, scope store.MemoryScope, scopeID, pendingID string) (store.MemoryProvenance, bool) {
	if pendingID == "" || d.Store == nil {
		return store.MemoryProvenance{}, false
	}
	ident := tools.RunIdentity(ctx)
	row, err := d.Store.MemoryPendingGet(ctx, ident.TenantID, scope, scopeID, pendingID)
	if err != nil && ident.UserID != "" && !(scope == store.MemoryScopeUser && scopeID == ident.UserID) {
		row, err = d.Store.MemoryPendingGet(ctx, ident.TenantID, store.MemoryScopeUser, ident.UserID, pendingID)
	}
	if err != nil {
		return store.MemoryProvenance{}, false
	}
	return store.MemoryProvenance{
		Origin:          row.Origin,
		SourceSessionID: row.SourceSessionID,
		SourceRunID:     row.SourceRunID,
	}, true
}

// originForEntityWriteWith is originForEntityWrite with the server's resolution of
// a drained pending row layered on top, so the SIDECAR and the BODY row agree about
// who wrote the fact. They are two halves of one record; disagreeing would make a
// fact's provenance depend on which half a reader consulted.
func originForEntityWriteWith(ctx context.Context, in docInput) string {
	if in.pendingProv != nil && in.pendingProv.Origin != "" {
		return in.pendingProv.Origin
	}
	return originForEntityWrite(ctx)
}

func originForEntityWrite(ctx context.Context) string {
	if tools.RunID(ctx) == "" {
		return "operator"
	}
	// A CONSOLIDATION PASS SAYS SO, exactly as the k/v path does. provenanceForSet
	// stamps `consolidator` when the run holds the Consolidation memory policy, and
	// this used to check only that a run existed — so the same distillation landed
	// origin=consolidator on its k/v row and agent_explicit on its chunk. Harmless
	// only while the k/v twin held the real answer; once the chunk is the fact's
	// only home, every machine-distilled fact would claim to have been written by
	// hand, and origin is the column that exists to say otherwise.
	//
	// The RUN requirement is the same safeguard and for the same measured reason:
	// the operator planes hand out Consolidation alongside wildcard memory scopes
	// and carry no run id, so keying on the grant alone would let any authenticated
	// operator session mint facts that claim a machine distilled them.
	if tools.PolicyOf(ctx).Memory.Consolidation {
		return memoryOriginConsolidator
	}
	return "agent_explicit"
}

// supersedeChunk retires a chunk without deleting it: it closes BOTH of the old
// row's end-timestamps and links the replacement to it.
//
// Closing invalid_at AND expired_at together is the correction case — the fact
// stopped being true in the world at the same moment the system learned it had.
// (A fact that merely stopped being true, with no replacement, closes invalid_at
// alone via upsert_chunk.)
//
// The old chunk stays live and queryable, which is what keeps "as of June…"
// answerable. It becomes a "retired entity": eligible for the retention sweeper's
// memory-content family past an age, gated by its class.
func (d *Document) supersedeChunk(ctx context.Context, key sqlmem.ScopeKey, in docInput) (tools.Result, error) {
	if in.ID == "" {
		return errValidation("supersede_chunk: missing required field: id (the REPLACEMENT chunk)", ""), nil
	}
	if in.SupersedesID == "" {
		return errValidation("supersede_chunk: missing required field: supersedes_id (the chunk being retired)", ""), nil
	}
	if in.ID == in.SupersedesID {
		return errValidation("supersede_chunk: a chunk cannot supersede itself", "Pass a different chunk as `id` — the replacement that carries the corrected fact."), nil
	}

	// Both chunks must exist, checked BEFORE anything is written: a supersede that
	// closed a real row and then failed to link a missing one would retire a fact
	// with nothing replacing it, which reads as "we forgot this" rather than "this
	// was corrected".
	for _, id := range []string{in.ID, in.SupersedesID} {
		res, err := d.query(ctx, key, `SELECT id FROM chunks WHERE chunks.deleted_at IS NULL AND id = ?`, id)
		if err != nil {
			return errFrom("supersede_chunk: lookup: "+err.Error(), err), nil
		}
		if len(res.Rows) == 0 {
			return errNotFound(fmt.Sprintf("supersede_chunk: chunk %q not found in this scope", id), "Pass chunk ids from this scope; find them with op=list_facts or op=search."), nil
		}
	}

	// A chunk may be retired ONCE. Without this, two different replacements can
	// each supersede the same fact — both succeed, both stay live, and a recall
	// returns two contradictory "current" answers. That defeats the entire point of
	// supersede-not-delete, which is that there is always exactly one current
	// answer and the old ones remain queryable behind it.
	//
	// A correction chain is A -> B -> C: to correct B you supersede B, not A.
	// Forking A twice is a caller error, so it is refused by NAMING the existing
	// replacement — that is the id the caller almost certainly meant to pass.
	//
	// Re-superseding with the SAME replacement is different: it is genuinely
	// idempotent, and must be a clean no-op rather than an error. These ops are
	// driven by a background consolidator that retries after a partial failure, and
	// a retry that reports failure for work already done is indistinguishable from
	// one that could not do it. Previously this surfaced the raw PK violation
	// ("UNIQUE constraint failed: chunk_edges.from_id, ..."), leaking schema
	// internals into a model-visible result.
	existing, err := d.priorSuperseder(ctx, key, in.SupersedesID)
	if err != nil {
		return errFrom("supersede_chunk: supersession lookup: "+err.Error(), err), nil
	}
	if existing == in.ID {
		return okJSON(map[string]any{
			"id": in.ID, "supersedes": in.SupersedesID, "already": true,
		})
	}
	if existing != "" {
		return errBusiness(fmt.Sprintf(
			"supersede_chunk: chunk %q is already superseded by %q. To correct that newer "+
				"fact, supersede %q instead — superseding the same chunk twice would leave two "+
				"contradictory current facts.", in.SupersedesID, existing, existing), ""), nil
	}

	now, _, txErr := d.retireChunk(ctx, key, in.SupersedesID, in.ID)
	if errors.Is(txErr, errOntologyChunkClosed) {
		return errBusiness("supersede_chunk: "+txErr.Error(), "Supersede facts, not ontology entries."), nil
	}
	if txErr != nil {
		return errFrom("supersede_chunk: "+txErr.Error(), txErr), nil
	}
	return okJSON(map[string]any{
		"id": in.ID, "supersedes": in.SupersedesID, "retired_at": now,
	})
}

// retireChunk closes a chunk in the graph and, when a replacement is named, links
// it. It is the ONE place the graph half of a retirement is written, shared by
// `Document supersede_chunk` and `Memory supersede` — the same reason
// conversationTurns is shared between windowing and rendering: two writers of the
// same invariant drift, and a retirement that is recorded differently depending on
// which tool was called is a retirement nobody can reason about.
//
// replacementID may be empty. That is a DISPLACEMENT rather than a correction —
// the fact was rewritten under the same key in another scope, so the pointer is
// the key itself and there is no second chunk to point at. The row is still
// closed; it simply carries no `supersedes` edge, which is honest: an edge to
// nothing would assert a replacement that does not exist.
func (d *Document) retireChunk(ctx context.Context, key sqlmem.ScopeKey, retiredID, replacementID string) (int64, string, error) {
	// RFC GQ D3: an ontology chunk is never closed, or the retention prune deletes it.
	if err := d.ontologyCloseRefusal(ctx, key, retiredID); err != nil {
		return 0, "", err
	}
	// IDEMPOTENCE BELONGS TO THE WRITER, not to each caller. These retirements are
	// driven by a background consolidator that retries after a partial failure, and
	// a retry that reports failure for work already done is indistinguishable from
	// one that could not do it. The edge is a primary key, so re-inserting it raises
	// a UNIQUE violation that would surface as a corrupted-looking error on a run
	// that in fact had nothing left to do.
	prior, err := d.priorSuperseder(ctx, key, retiredID)
	if err != nil {
		return 0, "", err
	}
	// A replacement already recorded — the same one, or a different one — is never
	// overwritten. The caller decides what that means (supersede_chunk refuses a
	// second fork by name; a consolidator treats the retirement as already reached),
	// so this reports it rather than choosing.
	if prior != "" {
		replacementID = ""
	}
	now := time.Now().UnixNano()
	// Read before the transaction opens: the version lives in the TENANT scope's
	// database, and a lookup there must not happen while this scope holds a write txn.
	ontologyVersionArgFor := d.ontologyVersionArg(ctx)
	ontologyContentFor := d.ontologyContentArg(ctx)
	err = d.withSqlTxn(ctx, key, func(txnID string) error {
		// The retired row may have no sidecar yet (it predates the entity tier, or
		// was written by plain create_chunk), so seed one before closing it —
		// otherwise the UPDATE silently affects zero rows and the fact stays current.
		res, err := d.queryTxn(ctx, txnID, `SELECT chunk_id FROM chunk_memory_meta WHERE chunk_id = ?`, retiredID)
		if err != nil {
			return err
		}
		if len(res.Rows) == 0 {
			if err := d.execTxn(ctx, txnID,
				`INSERT INTO chunk_memory_meta (chunk_id, valid_at, created_at, class, origin, ontology_version, ontology_content) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				retiredID, now, now, "derived", originForEntityWrite(ctx), ontologyVersionArgFor, ontologyContentFor); err != nil {
				return err
			}
		}
		if err := d.execTxn(ctx, txnID,
			`UPDATE chunk_memory_meta SET invalid_at = ?, expired_at = ? WHERE chunk_id = ?`,
			now, now, retiredID); err != nil {
			return err
		}
		// A relation recorded from the fact ends with it, unless another fact states it.
		if err := d.expireUnsupportedRelations(ctx, key, txnID, "", `{col} = ?`, retiredID); err != nil {
			return err
		}
		if replacementID == "" {
			return nil
		}
		return d.execTxn(ctx, txnID,
			`INSERT INTO chunk_edges (id, from_id, to_id, kind, created_at, method) VALUES (?, ?, ?, ?, ?, ?)`,
			newDocID(), replacementID, retiredID, "supersedes", now, edgeMethodRuntime)
	})
	if err != nil {
		return 0, "", err
	}
	return now, prior, nil
}

// priorSuperseder names the chunk that already retired this one, or "" when none
// has. One row at most: the edge is (from_id, to_id, kind) and a chunk may be
// retired once, which is the invariant that keeps exactly one current answer.
func (d *Document) priorSuperseder(ctx context.Context, key sqlmem.ScopeKey, retiredID string) (string, error) {
	res, err := d.query(ctx, key,
		`SELECT from_id FROM chunk_edges WHERE to_id = ? AND kind = 'supersedes'`, retiredID)
	if err != nil {
		return "", err
	}
	if len(res.Rows) == 0 {
		return "", nil
	}
	return asStr(res.Rows[0][0]), nil
}
