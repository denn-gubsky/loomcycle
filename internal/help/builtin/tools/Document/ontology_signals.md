---
name: Document/ontology_signals
description: "Document op=ontology_signals — what the tenant's corpus uses and the ontology does not declare: types on documents, chunks and facts that no class declares, relation kinds no relation declares, and statements of a declared kind marked ontology_valid:false, grouped by kind and the two ends' types. Counts over every scope of the tenant, sample ids from the tenant scope, never a title or a body. An operator's read, or a code agent's granted ontology; it writes nothing."
---
`ontology_signals` reports where the stored data and the tenant ontology
disagree. It is the material an ontology is built or extended from: each row is
a candidate for a new class, a new relation kind, or a wider domain or range.
It only reads. Proposing an entry is `propose_entity`.

It always works on the tenant, so pass `scope: "tenant"` or no scope; any other
scope is refused. It **writes nothing and provisions nothing**: no scope is
created or migrated, and reading a scope does not count as a use of it.

**Who may call it.** An operator, or a run of a `provider: code-js` agent
granted `statement_methods: [ontology]`. The counts cover every user's and every
agent's scope of the tenant, so a member and any other agent run are refused.
A granted run must also hold the tenant scope (`memory_scopes` and `sql_scopes`)
and read every document of it: a run whose access-control rules hide any tenant
document is refused. The grant also holds the `ontologist` lease and no other;
it allows no write.

## Arguments

- `scope` — `tenant`, or omitted. Any other scope is refused.
- `limit` — the most groups listed per signal: default 20, at most 100.
- `signals` — optional lists to add to the answer, by name:
  `recurring_subjects`, `undeclared_fields`, `near_duplicates` and
  `unused_entries` (below). An unknown name is
  refused. Omit it, or pass `[]`, and the answer is exactly the one described
  here without them. `limit` does not apply to them.

## What counts as declared

The classes and relation kinds in force: the tenant's own (those of a confirmed
ontology), the standard seed, the reserved kinds the runtime writes (`about`,
`references`, …), and **retired** entries, which stay declared for what already
uses them. A relation's former name (`@renamed_from`) is declared too. The
types the document primitive and the runtime write themselves (`root`,
`section`, `image`, `mermaid`, `canvas`, `SourceStub`, `SyncReport`,
`Annotation`) are never listed. A class or kind that is only proposed is not
declared: it is listed, with `proposal` saying so.

A tenant with no ontology document, or an unconfirmed one, is read against the
seed alone.

## Answer

- `ontology` — `document_id`, `confirmed`, and `fingerprint` (the plan
  fingerprint of the ontology the signals were read against; empty with no
  document).
- `complete`, `scopes_counted`, `scopes_skipped` — the user and agent scopes
  read. The pass has a 20-second budget for them; a scope not reached, or one
  that could not be read, is skipped, `complete` is false, and every count is
  then a lower bound. The tenant scope is always read.
- `undeclared_types[]` — one row per type and population:
  `{type, population, n, tenant_scope, other_scopes, documents, sample, proposal}`.
  - `population` is `document` (the type of a document), `chunk` (a chunk that
    is not a fact) or `fact` (a chunk carrying fact metadata). A document's
    root chunk is counted as the document only, so the three do not overlap.
  - Spellings that differ only in case are one type; `type` is the most used.
  - `documents` is how many documents hold the rows.
  - `sample` is up to five rows of the tenant scope: `{chunk_id, document_id}`,
    or `{document_id}` for a document.
- `undeclared_kinds[]` —
  `{kind, n, by_status, tenant_scope, other_scopes, ends, sample, proposal}`.
  - `by_status` counts by statement status; a retired statement counts as
    `expired`.
  - `ends[]` is `{from, to, n}`: the types of the chunks the statements join,
    as stored (`""` for an untyped or missing chunk), at most 20, largest first.
  - `sample` is up to five statement ids of the tenant scope.
- `invalid_ends[]` — `{kind, from, to, n, domain, range, sample}`: the live
  statements (not retired, not rejected) of a **declared** kind that carry
  `ontology_valid: false`, grouped by kind and the two ends' types as stored,
  with the kind's declared `domain` and `range`. The mark does not record which
  rule was broken, so a statement that broke a characteristic or a qualifier is
  counted here as well.
- `proposal` — `""`, `"proposed"` or `"rejected"`: whether the ontology
  document already holds a proposal of that name. `propose_entity` refuses
  both, so a pass skips them.
- `truncated[]` — the lists that are not whole: `undeclared_types`,
  `undeclared_kinds`, `invalid_ends` (cut at `limit`, or read from a scope with
  more distinct values than the store returns in one read) and
  `undeclared_kinds.ends`.

Each list is ordered largest `n` first. `n` covers every scope read;
`tenant_scope` and `other_scopes` split it. Samples come from the tenant scope
only, so a row found only in user or agent scopes has an empty `sample`.

The answer holds ids and counts only. To read what a sample says, fetch it with
`get_chunk`, `get_document` or `get_edge` in the tenant scope.

## Opt-in signals

They keep an ontology in force up to date, and are only in the answer when
`signals` names them. Each is ids and counts only: no title, body or field
value, not even a subject's title (read it with `get_document`). Names are
the ontology's (a class, a field name), never the corpus's values. Every
threshold below is a starting value, not a measured one.

- `recurring_subjects` — `{subjects, truncated}`: subjects that should perhaps
  be instances. Each is `{document_id, root_chunk_id, class, documents,
  statements}`. A subject is listed when all of these hold:
  - it is a subject document of the **tenant scope** (its root carries a
    natural key);
  - its class is in force, not retired, and already named by the `@a` of an
    instance that is not retired (`class` is that class's current name);
  - live statements (asserted, not retired, not refuted, in force now) from at
    least **3 distinct other documents** point at a chunk of it (`documents`;
    `statements` counts them). Statements from its own document and from the
    ontology's documents do not count;
  - no instance stands for it yet: it is not tagged `ontology-instance`, its
    natural key is neither an instance's recorded `registry_key` nor the key
    adoption would give an instance, and its title or subject is not an
    instance's name or `@alt` (case ignored; retired instances count);
  - it is not bound to a user account.

  At most 20 are listed, most `documents` first; `truncated` says more
  qualified.
- `unused_entries` — `{complete, checked, entries, truncated}`: entries nothing
  uses. Each is `{chunk_id, kind, age_days}`, `kind` being `class`, `relation`
  or `instance` (concepts are never offered). An entry is offered when the
  ontology is confirmed and the entry is at least **90 days** old (its chunk's
  creation), not locked, not seed (a class or kind named like the standard
  vocabulary), not an adopted instance, not retired, and has no child in force.
  `checked` counts those. Each is then counted as a plan of its retirement
  would count it (`ontology` tool `plan`), in walks of 50, across every scope
  of the tenant, and listed only when every count is 0. When any walk skips a
  scope or runs past the plan's budget, `complete` is false and **nothing** is
  listed: an incomplete count cannot say an entry is unused. At most 20 are
  listed; `truncated` says more were found.
- `undeclared_fields` — `{complete, classes_scanned, classes, truncated}`:
  fields a class's chunks carry and the class does not declare. Each class is
  `{chunk_id, class, rows, sampled, fields}`, each field `{name, type, chunks,
  documents}`. Scanned are the tenant's classes in force with an entry of their
  own and at least 5 **tenant-scope** chunks (former names included), up to
  **50** classes, most rows first; of each, the newest **200** chunks are read
  (`sampled`; `rows` counts them all). A field is listed when it is neither
  declared nor inherited by the class (case ignored), is not one the runtime
  keeps itself (`classification`, `principal`, `provenance`, `merged_into`,
  `_remote`, `aliases` and the ontology's own marks), is a name `add_fields`
  can file, and at least **5** sampled chunks in at least **2** documents, and
  at least **20%** of the sample, carry it. `type` is `number` when every value
  is a number, `date` when every value is a date (YYYY-MM-DD, YYYY-MM or RFC
  3339), `text` otherwise. When the plan's budget runs out between classes,
  `complete` is false and the rest are not scanned.
- `near_duplicates` — `{complete, classes, relations, instances, truncated}`:
  entries that look like one thing declared twice. Two leaf classes in force
  are a pair when their names normalise to one word (letters and digits, case
  ignored, a plural `-s` or `-ies` taken off: `match: "name"`) or one is the
  other's `@alt` (`match: "alt"`), both have tenant-scope chunks, and their
  field sets (declared and seen in the sample) overlap by at least **0.5**
  (`field_overlap`, Jaccard) or they share an identity value in the tenant
  scope (`identity_collisions` counts them; each refuses a merge until its
  subjects are merged). A pair is `{retire, merge_into, match, field_overlap,
  identity_collisions}`, each side `{chunk_id, class, rows, dependents}`: the
  survivor (`merge_into`) has more dependents, as a plan of its retirement
  counts them in every scope, then is the older entry. When the plan cannot
  count every scope, `complete` is false, `dependents` are 0 and tenant-scope
  rows decide. Relation pairs (by name) and instance pairs of one class (by
  name or `@alt`) are `{a, b, match}` chunk ids, listed only: no merge of them
  is proposed. At most 20 of each.

```json
{"op": "ontology_signals", "scope": "tenant", "signals": ["recurring_subjects", "unused_entries"]}
```

```json result
{"ontology": {"document_id": "…", "confirmed": true, "fingerprint": "…"},
 "complete": true, "scopes_counted": 12, "scopes_skipped": 0,
 "undeclared_types": [], "undeclared_kinds": [], "invalid_ends": [], "truncated": [],
 "recurring_subjects": {"subjects": [{"document_id": "…", "root_chunk_id": "…",
   "class": "organization", "documents": 7, "statements": 9}], "truncated": false},
 "unused_entries": {"complete": true, "checked": 14,
   "entries": [{"chunk_id": "…", "kind": "relation", "age_days": 131}], "truncated": false}}
```

```json
{"op": "ontology_signals", "scope": "tenant", "signals": ["undeclared_fields", "near_duplicates"]}
```

```json result
{"ontology": {"document_id": "…", "confirmed": true, "fingerprint": "…"},
 "complete": true, "scopes_counted": 12, "scopes_skipped": 0,
 "undeclared_types": [], "undeclared_kinds": [], "invalid_ends": [], "truncated": [],
 "undeclared_fields": {"complete": true, "classes_scanned": 3, "classes": [{"chunk_id": "…",
   "class": "Invoice", "rows": 412, "sampled": 200,
   "fields": [{"name": "currency", "type": "text", "chunks": 61, "documents": 17}]}], "truncated": false},
 "near_duplicates": {"complete": true, "classes": [{
   "retire": {"chunk_id": "…", "class": "Contracts", "rows": 4, "dependents": 9},
   "merge_into": {"chunk_id": "…", "class": "Contract", "rows": 38, "dependents": 51},
   "match": "name", "field_overlap": 0.67, "identity_collisions": 1}],
   "relations": [], "instances": [], "truncated": false}}
```

## Examples

```json
{"op": "ontology_signals", "scope": "tenant"}
```

```json result
{"ontology": {"document_id": "…", "confirmed": true, "fingerprint": "…"},
 "complete": true, "scopes_counted": 12, "scopes_skipped": 0,
 "undeclared_types": [{"type": "publication", "population": "chunk", "n": 56,
   "tenant_scope": 56, "other_scopes": 0, "documents": 9,
   "sample": [{"chunk_id": "…", "document_id": "…"}], "proposal": ""}],
 "undeclared_kinds": [{"kind": "supervises", "n": 14, "by_status": {"proposed": 14},
   "tenant_scope": 2, "other_scopes": 12,
   "ends": [{"from": "person", "to": "person", "n": 13}, {"from": "", "to": "person", "n": 1}],
   "sample": ["…"], "proposal": "rejected"}],
 "invalid_ends": [{"kind": "depends_on", "from": "Plan", "to": "product", "n": 6,
   "domain": ["TechnicalDocument"], "range": ["TechnicalDocument"], "sample": ["…"]}],
 "truncated": []}
```
