# hucluster — RFC HU P5 measurement

A standalone program (not part of the `loomcycle` binary) that measures
`Document op=cluster` on a running loomcycle. It posts the calls to
`POST /v1/_document` and judges the answers against the P5 exit criteria.

## What it measures

On the measurement tenant, for each seed (default `1,2`):

1. lens **A** (subspace), written as the draft `hu-<lens>-s<seed>-<stamp>`;
2. lens **B** (subspace), with `compare_drafts` naming A's draft of the same
   seed;
3. the **excluding** lens (subspace, `@excluding topics`).

Then three criteria per seed. They are fixed in `criteria.go`; a failed one is
a finding and is written as such, never passed by changing a threshold.

| criterion | passes when |
|---|---|
| `subspace_lens_vs_scheme` | A or B has a level-1 ARI against `topics` under 0.3 **and** a coverage of at least 70% |
| `lens_a_vs_lens_b` | B's ARI against A's draft is under 0.3, and A and B each kept at least half of the level-1 clusters they found (`kept[0] / found[0] >= 0.5`) |
| `excluding_lens_vs_scheme` | the excluding lens's level-1 ARI against `topics` is under 0.2 |

A criterion is `not_evaluable` when the figure it reads is missing: a refused
call, a server without vectors, a level 1 the time budget cut, no document
compared against the scheme, or (with `-dry-run`) no A draft for B to compare
with.

## Setup, by hand

The program never edits the ontology. Before a run the operator:

1. Declares three lenses in the tenant ontology's Lenses section
   (`@section lenses`): two `@kind subspace` lenses with their `@anchors`, and
   a third subspace lens with `@excluding topics`. A lens is changed by the
   operator's own edit of the ontology, not by a proposal (see "Lenses" in
   `docs/DOCUMENTS.md`). Confirm the ontology.
2. Checks the declaration, which only reads `describe_ontology`:

   ```sh
   export LOOMCYCLE_TOKEN=...   # a tenant operator's bearer, in your shell, not in a file here
   go run ./scripts/measure/hucluster -setup \
     -base-url https://<host> -lens-a <a> -lens-b <b> -lens-excluding <x>
   ```

   It prints, per lens, whether it is declared, in force and subspace, and
   whether the excluding lens excludes the scheme.
3. Fits the subspace bases, either with a full `node_stats mode=compute` of
   its own or by passing `-compute` to the run below.

## Run

```sh
go run ./scripts/measure/hucluster \
  -base-url https://<host> \
  -lens-a <a> -lens-b <b> -lens-excluding <x> \
  -compute \
  -out <directory outside the repo>
```

Other flags (`--help` lists them): `-token-env` (the NAME of the variable
holding the bearer, default `LOOMCYCLE_TOKEN`; its value is never printed or
written), `-tenant` (the `?tenant=` focus for an admin bearer), `-scheme`
(default `topics`), `-seeds`, `-levels` (1 to 3, default 1), `-projects`,
`-dry-run` (asks `dry_run: true`: no drafts are written and the A-vs-B
criterion is not evaluable), `-timeout` (per call, default 15m).

Without `-dry-run` each run writes six drafts under `/taxonomies/.drafts/`.
They are inert; delete them with `delete_document` when done.

Exit code: 0 when the measurement was taken, whatever the criteria say; 1 when
a call failed (the other calls still run and the output is still written); 2
on a usage error. `-out` is refused inside a git checkout.

## Reading the output

`hucluster-<UTC stamp>.json` holds every request, every raw answer and the
verdicts. `hucluster-<UTC stamp>.md` has:

- the lens bases the compute fitted, when `-compute` was given;
- one row per lens and seed: corpus, clustered, routed, skipped, loose, k,
  silhouette, coverage, found and kept per level, the ARI against the scheme,
  B's ARI against A's draft, and the draft's path;
- one line per criterion and seed, with the figures it read.

Silhouette is about 0.5 even on vectors with no structure; read it with
stability (in the raw answer, per cluster) and coverage. A result that differs
between the two seeds is itself a finding.

The output names documents by title and quotes their briefs: keep it out of the
repository.
