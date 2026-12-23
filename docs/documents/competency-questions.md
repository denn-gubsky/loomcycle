# Competency questions

[Documents](../DOCUMENTS.md)

## Competency questions (RFC GQ P7)

A tenant ontology can carry the questions its knowledge base must keep answering, and say which documents answer each one. Running them tells an operator whether search still finds those documents, and whether a planned change would cut one off.

**Writing them.** Questions live in their own section of the ontology document: a chunk whose body is `@section questions`. Under it, each question is a chunk whose title is the question and whose body has one or more `@expect` lines naming a document that answers it:

```
## Questions
@section questions

### Which rule decides who approves leave?
@expect path /kb/policies/leave
@expect key Policy:leave-approval
```

- `@expect path <Path>`: the document at that Path name.
- `@expect key <identity key>`: the document of the chunk with that identity key. A key under a class's former name (`@renamed_from`) still resolves, so a rename never breaks a question.
- `@expect work <work key>#<anchor>`: a part of an edition-tracked work, by its anchor or stable id. The anchor is read, never assigned, so a work whose anchors are not assigned yet reads as unresolved until `resolve_anchor` or a reimport runs.

A chunk with no `@expect` and with children is a group heading; groups only nest. Each question carries its own issues, never the ontology's: a chunk with no `@expect` and no children, an unknown form, a chunk id given as a source, `work` without `#anchor`, any other directive (`@locked`, `@as_of`, a status word), a proposed or rejected chunk under the section, and chunks below depth 8. At most 200 questions and 10 `@expect` lines per question are read; the rest are cut, with an issue.

Questions are not entries. Editing or deleting one needs no plan, they are outside the content version, and releases copy them but never compare or restore them. They do move the plan fingerprint, so editing a question stales open plans. Agents cannot write them: `propose_entity` takes no questions section.

**Who sees them.** Questions never reach a prompt render or the ontology issues shown to agents. Off the operator plane every Document read of the tenant scope withholds the whole Questions subtree: search, related, graph_recall, query_chunks (raw SQL included, answered through per-statement views without those rows), graph_snapshot, get_chunk, lineage, export_md, export_canvas, edges and annotations. A withheld chunk reads as one that does not exist. If the ontology cannot be read, every chunk of the ontology document is withheld from that call. On the operator plane they read as any chunk.

**Running them on a plan.** Add `run_questions: true` to a plan. With it, `changes` may be empty, which runs the ontology as it stands under the same fingerprint; without it an empty change list is still refused.

| Plan | HTTP | MCP `ontology` | gRPC | TS · Python |
|---|---|---|---|---|
| run the questions | `POST /v1/_ontology/plan` `{"changes", "run_questions": true}` | `plan` with `run_questions` | `PlanOntologyRequest.run_questions`, answer `PlanOntologyResponse.questions` | `planOntology(changes, {runQuestions: true})` · `plan_ontology(changes, run_questions=True)` |

For each question, in document order, its sources are resolved and its title is searched in the tenant scope with the in-process backend: 50 chunks, no rerank, every ontology document left out, folded to documents in rank order.
- `pass`: a resolved source is among the first 10 documents.
- `fail`: some source resolved, and none is among the 10.
- `unresolved`: no source resolved. A source naming nothing, a folder or an ontology document is an issue on that source, not a failure.
- `not_run`: there is no embedder, or the questions' 20-second budget ran out (`complete: false`).

Under the planned changes, only retires and deletes count, including what a `proposal` or `release` op expands to. A source is `out_of_force` when its document's type is a retired or deleted class (a subclass or a former name included), or it is the subject document of a retired or deleted instance. `would_fail` is true when the question passes now and every source in the first 10 is out of force. That is a dependency verdict: a retired class's documents stay searchable, and the answer's `note` says so.

The `questions` block has the counts `ran`, `pass`, `fail`, `unresolved` and `not_run`, plus `complete`, `top_documents` (10), `backend`, `unavailable` and `issues`. Per question it gives `chunk_id`, `question`, `groups`, `result`, `sources` (each with `form`, `value`, `document_id`, `rank` and `issue`), `out_of_force` and `would_fail`. It returns no document titles and stores nothing.

**Running them around an accept or a rollback.** Accepting a change proposal and rolling back to a release take `run_questions` too. The questions are run before the write and again after it, each under its own 20-second budget and outside the write's own budget and lock. The answer's `questions_run` has `before`, `after` and `stopped_passing`: the questions that passed before and do not after, each with its result after (`fail`, `unresolved`, `not_run`, or `absent` when it left the section). A `note` says when an ontology job (a rename, re-tag or merge) is still unfinished, so `after` is the state before the job's remaining work. A refused or partly applied write answers no `questions_run`. If the run before fails, the write is refused with nothing written.

| Write | HTTP | MCP `ontology` | gRPC | TS · Python |
|---|---|---|---|---|
| accept a change or retire proposal | `POST /v1/_ontology/proposals` `{"chunk_id", "action": "accept", "plan_fingerprint", "run_questions"}` | `accept` (`chunk_id`, `plan_fingerprint`, `run_questions`) | `AcceptOntologyChange` | `acceptOntologyChange(chunkId, {planFingerprint, runQuestions})` · `accept_ontology_change(chunk_id, plan_fingerprint=, run_questions=)` |
| roll back | `POST /v1/_ontology/rollback` `{"seq", "plan_fingerprint", "run_questions"}` | `rollback` with `run_questions` | `ApplyOntologyRollbackRequest.run_questions`, answer `questions_run` | `rollbackOntology(seq, fp, {runQuestions})` · `rollback_ontology(..., run_questions=)` |

The accept on MCP, gRPC and Python takes change and retire proposals only, and answers `{tenant, change_accepted, questions_run}`; another kind is refused `not_a_change_proposal`. Over HTTP (and so TS) the route accepts every kind as before, and answers with the ontology state; `run_questions` with `action: reject` is refused. The accept is an operator's: a tenant operator for its own tenant, an admin for any. Its refusals carry HTTP's codes: on gRPC `not_a_proposal` is `NOT_FOUND`; `invalid_proposal` and `not_a_change_proposal` are `INVALID_ARGUMENT`; `not_pending`, `entry_locked`, `rename_job_pending`, `target_changed`, `plan_required`, `plan_stale` (with `metadata.fingerprint`) and `partially_applied` (with `metadata.applied`) are `FAILED_PRECONDITION`.

## Reading the declared questions (RFC GQ P7.3)

An operator reads the questions as declared, without running them, in two places:

| Read | How | Answer |
|---|---|---|
| Document tool | `describe_ontology` with `with_questions: true` | `questions` and `question_issues` beside the rest of the ontology |
| HTTP | `GET /v1/_ontology` | `questions` and `question_issues`, to an operator only |

Each question gives `chunk_id`, `question`, `groups` (the group headings above it, outermost first), `sources` (each `@expect` as written: its `form` and `value`, and for a `work` source its `work_key` and `anchor`) and its own `issues`. `question_issues` holds the section's own issues, such as a `@locked` header. Nothing is resolved or searched; run them on a plan for that.

- **Operators only.** `with_questions` is answered on the operator plane alone. From inside a run, or for a member, it is refused with a permission error. A member's `GET /v1/_ontology` carries neither field.
- **Without the flag** `describe_ontology` lists no questions and no question issues, and off the operator plane `questions` is not among the listed `sections` either. An ontology with no Questions section answers as before.
- **Not with paging.** `with_questions` together with `scheme` (the concept paging of a large scheme) is refused, as `with_counts` is.

The ontology console's Questions tab reads them from `GET /v1/_ontology`.

## Questions and large schemes in the console (RFC GQ P7.6)

**Competency questions.** When the ontology document declares a Questions section, an operator sees a **questions** tab on the Ontology page. It lists each question under its group headings, with the documents it expects (its `@expect` lines) and any problem the runtime found in it or in the section. **Run now** plans no change with `run_questions` (`{"changes": [], "run_questions": true}`): it searches the tenant scope for every question, leaving the ontology's own documents out, and checks whether an expected document is among the first results. Nothing is written or stored. Each question is marked *pass*, *fail*, *unresolved* (none of its expected documents could be found) or *not run*. Each expected document shows its place among the results, and its id links to the document. A run that could not finish, for example with no embedder configured, says so rather than reporting a partial result as whole.

The questions also guard changes. When questions are declared, planning a retire, accepting a proposal or rolling back to a release asks `run_questions` too. The plan names every question that rests on what the change takes out of force, and highlights those that pass now and would stop passing. After an accept or a rollback, the page compares the questions before and after the write and lists any that stopped passing. A direct retire through the document editor shows the would-fail lines in its confirmation, with no before-and-after comparison. A member sees none of this: questions are the operator's.

**Large schemes.** A concept scheme of more than 500 concepts is first shown with its first 500 ("500 of 1,240 shown"). **Load more concepts** reads the next page from `GET /v1/_ontology/schemes/concepts` with `after`. If the ontology changed between pages (`409 cursor_stale`, or a different `content_version`), the scheme is read again from its first concept, so its concepts never mix two editions. Loaded pages last until the page next reads the ontology. The TS client reads the same route with `getOntologySchemeConcepts`.
