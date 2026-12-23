# Measures (RFC GM P8)

[Documents](../DOCUMENTS.md)

A `measures` section declares numbers taken on a scheme's nodes per period, from factors of the scheme's members. One heading per measure; the first paragraph says in plain words what it reads.

```markdown
## Measures
@section measures

### standing
How the press presents a person on each trait, per day.
@taxonomy traits
@members Claim
@subject about Person
@period day by published
@factor polarity = placement.polarity
@factor reliability = path published_by.reliability
@distinct_by story max
@rollup yes
@decay 30d
@scale -100 100 per 10
@acl analysts
```

| Directive | Required | Meaning |
|---|---|---|
| heading | yes | The name, `[a-z][a-z0-9_-]*`, unique among measures. `count`, `share`, `shift` and `unplaced` are reserved. |
| `@taxonomy <scheme>` | yes | The scheme in force whose nodes it is taken on. |
| `@members <Class>` | yes | The class of things aggregated; subclasses included. |
| `@subject <relation> <Class>` | no | Takes the measure per subject reached from the member by the relation; the relation's domain and range must fit. |
| `@period day\|week\|month by <field>` | yes | The bucket, and the member's `date` field it counts under. |
| `@factor <name> = <source>` | yes, one or more | One number; the value is the product of every factor. |
| `@distinct_by <relation> max\|mean\|first` | no | Members related to one grouping thing are combined first (ties to the lowest member id; `first` = earliest by the period field), then summed. |
| `@rollup yes\|no` | no (`yes`) | A broader node includes its narrower nodes' members; a member under two counts once. |
| `@decay <n>d` | no | A half-life in days, 1–3650, applied when read, never stored. |
| `@scale <lo> <hi> per <s>` | no | `clamp(sum / s, -1, 1)` mapped linearly onto `[lo, hi]`; without it the raw sum is shown. |
| `@acl <group>` | yes | The only group that may read the measure. |

**Factor sources:** `placement.<qualifier>` (a numeric qualifier on the member's `subject` statement), `member.<field>` (a number field), `path <rel>[/<rel>…].<field>` (a number field of the thing reached; each step's domain and range checked), `edge <rel>[/<rel>…].<qualifier>` (a numeric qualifier of the last relation), or a constant. A path has at most 4 relations; several things reached give their mean. A factor that cannot be read for a member makes that member contribute nothing and is listed under the point's issues, never counted as a zero.

**Force.** Any issue takes that measure alone out of force: an unknown or misspelt directive, a repeated required directive, a reserved or taken name, a retired or unknown scheme, class, relation or field, a path that does not type-check, or a chunk nested under the measure. `retired` and `@locked` apply as to any entry. Any edit to a measure changes the ontology's content version.

**Declaring them.** `describe_ontology` lists the measures of a confirmed ontology as `measures` (name, meaning, taxonomy, members, subject, period, factors, distinct_by, rollup, decay_days, scale, acl, in_force, issues, entry_status, locked, chunk_id) and checks there that the `@acl` group exists: a measure whose group is missing is out of force until the group exists, with no edit. `GET /v1/_ontology` lists them too. `propose_entity` cannot target a measure with a change; an operator edits it directly.

**Computing.** The `node_stats` pass (`mode=compute`) computes every measure that is in force, not retired, and whose `@acl` group exists now. Its report gives the reason for each measure it skips; its `declared` field is absent when the ontology declares no measure. A member is a document of the `@members` class (subclasses included) placed under a concept of the `@taxonomy` by a live `subject` statement. Every member counts, whoever runs the pass. Points are append-only, like the built-in series, and each records the content version it was computed under, so a re-weighting never relabels old points. Changing `@decay`, `@scale`, `@acl` or the meaning writes nothing: they apply when a measure is read.

**Reading.** `Document op=measure measure:<name>` reads a declared measure. Each point carries:
- `sum`: the period's own sum;
- `decayed_sum`: with `@decay`, every stored period up to this one, each weighted by 2^(−age/half-life);
- `value`: the shown value, after `@scale`;
- `members`, `groups`, `computed_at`, `content_version` and `issues`.

`as_of` sets the moment the decay is taken at (default: each period's end); `shown_at` reads the points as stored at a past moment. `explain: true` with `node` (and `subject` for a measure taken per subject) returns the node's latest point term by term: each member's factors, value and contribution, `rest` (the stored sum less the listed terms; at most 200 are kept), the issues, and the sensitivity (the sum with each factor held at 1).

**Access.** The ontology document's access check runs first. Then only a member of the measure's `@acl` group may read it, and the group must exist now. An unknown name, a measure with no group, a missing group and a caller outside the group all get the same refusal, so a caller learns neither that a measure exists nor what its group is called. In `explain`, a member the reader may not read shows only its contribution, under an opaque index (`withheld-N`), with no id, title, group or factors; issues naming such a member are rewritten the same way.
