# Changing the ontology

[Documents](../DOCUMENTS.md)

## Retiring, deleting and changing an entry (RFC GQ)

An entry of the tenant ontology (a class, relation kind, scheme, concept or instance) is **retired, not deleted**, while anything rests on it.

**Retiring.** Set the entry's status to `retired` with `update_chunk`, or use **retire** on the Ontology page. Retiring an entry also retires every live entry under it, in the same change. A retired entry stays in the read: `describe_ontology` and `GET /v1/_ontology` mark it `entry_status: "retired"`, and the Ontology page shows `· retired`. What already uses it stays readable and keeps its retention and access policy. Nothing new may use it:
- no new document or entity of the class;
- no new statement of the relation kind, or to the concept or instance;
- no new placement under the concept, and no tag write of its concept tag;
- `classify` does not offer it, and the extraction prompt leaves a retired class out;
- no new `@projects` or `@focus` names it.

To bring an entry back, clear its status in the document editor. A new proposal that uses a retired entry's name is refused and points there. The root and the section headers cannot be retired. `retired` is a reserved status word.

**Deleting.** A delete that would remove an entry in use is refused for every caller, the operator and an admin included, with `entry_has_dependents`. The refusal names each entry in use with its counts (for example `concept "Reporting" (members 1, statements 1)`) and ends "Retire it instead." "In use" is the ontology plan's own answer for a delete (`POST /v1/_ontology/plan`, op `delete`). Every row the delete would destroy or leave naming nothing counts:
- statements to the entry or anything under it;
- documents and chunks typed with a class or subclass, in any scope of the tenant;
- identity and subject keys, concept memberships and concept tags;
- node statistics, series and annotations;
- an instance's adopted subject, schemes whose `@projects` names a class, and review rules that name the entry.

The rule covers `delete_chunk` on an entry or on a parent of one, and `delete_document` of the ontology itself. Other ways of taking an entry in use out of force are refused as well:
- `update_chunk` to `proposed` or `rejected` (retire instead);
- `move_chunk` that takes it out of the ontology read (under a grammar, for example);
- `supersede_chunk` or a Memory `supersede` of an ontology chunk;
- `import_md` with `reimport` onto the ontology, which would replace changed entries under new ids. Plain `import_md` there still only adds.

The retention prune never deletes ontology chunks. An entry nothing rests on, a proposal, a grammar and an empty section can still be deleted. If the check cannot count every user and agent scope in time, the delete is refused and can be retried.

**Proposing a change to an entry in force.** `propose_entity` with `change` files a proposal about an entry the ontology already has, instead of a new one:
- `change: "retire"` asks that nothing new may use the entry, while what already uses it stays readable.
- `change: "edit"` carries any of a new `name`, a new `parent` (by chunk id or name, in the entry's own section), a new `meaning`, and `directives`. `directives` is the entry's complete new directive set as an object: a string value, `true` for a flag, a list for a directive that repeats, and `{}` to clear them. A `null` counts as absent. For an instance, its relation lines (`@<kind> <target>`) belong in the set too.

Name the entry with `entry`: its chunk id from `describe_ontology`, or a name or concept tag that names exactly one entry (`section` narrows it). A section header, the root and another proposal are not entries.

Like every proposal it is inert. It is filed under the entry's section as `edit: <name>` or `retire: <name>`. Its text is the filer's reason, with every directive line quoted, and what it would change travels as data in its fields (`change_proposal`). The Ontology page and `GET /v1/_ontology` list it with that data. Accepting one applies it to the entry in place and keeps the entry's id (see "Accepting a change or retire proposal" in the next section). Rejecting works as for any proposal. Only `propose_entity` writes a proposal's marks: an agent's raw `create_chunk` or `upsert_chunk` that carries one is refused.

Refused when filed:
- an entry not in force;
- a retired entry (an operator brings it back by clearing its status; a proposal does not), or retiring one already retired;
- a new name or parent that is a retired entry;
- a name another entry of that kind already has (under the new parent, for a concept), or a standard relation kind's name;
- a directive the section does not take, a value it cannot use, or a reference to a retired entry;
- `@locked` in either direction; a locked entry; and, for a retire, rename or move, an entry with a locked one under it;
- a second open proposal of the same kind for the same entry.

## Locking, planning and accepting a change (RFC GQ)

**Locking an entry (`@locked`).** Put `@locked` on its own line in the body of an entry of the Classes, Relations, Schemes or Instances section; the bullet spelling `` - `@locked` `` also works. The entry then cannot be renamed, moved, retired or deleted by anyone, the operator included, whether or not anything uses it. Neither can any entry above it, because each of those changes would carry the locked entry with it. A refused change answers `entry_locked` and names the locked entry, and an ontology plan notes a planned change that the lock would refuse. The lock does not freeze the text: you can still edit the entry's meaning and its other directives. Only an operator adds or removes the lock, by editing the entry's body directly. A proposal can never carry it: `propose_entity` quotes the line, a change proposal refuses it, and a proposal whose body carries it cannot be accepted. `@locked` takes no value. On a section header or on the ontology's root it is reported as an issue and locks nothing. A seed class or relation kind has no entry until it is adopted, so adopt it before locking it. The Ontology page marks a locked entry "· locked" and offers neither retire nor delete on it.

**Adopted schemes are locked on accept.** A published classification taken over with `import_scheme` (or a whole-scheme `propose_entity` whose header says `origin: adopted`) is someone else's text: its concepts must keep their names and places. When an operator accepts such a proposal, the accept writes `@locked` on every concept of the scheme, not on the scheme entry. Because a lock holds every entry above it, the scheme itself cannot be renamed or retired while one of its concepts is locked. A concept left proposed after a part-way accept, and accepted on its own later, is locked too when the nearest in-force entry above it belongs to an adopted scheme. Schemes of origin `declared` or `generated`, or with no origin, are not locked. What stays open: the concepts' meaning and other directives remain editable, and a local concept can still be proposed and accepted under an adopted one; it is accepted unlocked and stays renamable. To rename, move or retire an adopted concept, the operator first removes its `@locked` line in the editor; retiring a whole adopted scheme means removing the line from every concept (up to 500). `node_stats` reports these concepts as `fixed` and never proposes retiring them.

**A plan's fingerprint before a change that stales or destroys.** Some changes to an entry can leave stored data pointing at something that has changed. These are: renaming it (its title, or its body's first heading when the title is empty), retiring it, moving it under another parent, or editing its body so its directives change (`@identity`, a relation characteristic such as `@functional` or `@asymmetric`, a policy directive). When something rests on the entry, such a change applies only against a plan of the current ontology. First plan the change with `POST /v1/_ontology/plan` (or the ontology tool's `plan` op) and read what it stales or destroys. Then send the same `update_chunk` or `move_chunk` with `plan_fingerprint` set to the plan's `fingerprint`. Without it the change is refused with `plan_required`. If the ontology changed after you planned, the change is refused with `plan_stale`. Both refusals carry the current fingerprint (on `POST /v1/_document` as a 409 with `code`, `error` and `fingerprint`), so plan again, check the counts and resend. Some changes need no fingerprint: an edit of the meaning alone, any change to an entry nothing rests on, a reorder, and a move the reader can't see. A locked entry answers `entry_locked` first, and no fingerprint lifts a lock. The Ontology page's retire button does all of this for you: it plans the retire, shows the counts, and retires with the fingerprint.

**Accepting a change or retire proposal.** An operator accepts a change or retire proposal from the Ontology page, or with `POST /v1/_ontology/proposals` (`"action": "accept"`). The change is applied to the entry the proposal names, and the entry keeps its chunk id:
- a retire retires the entry and everything under it;
- an edit renames it, moves it under the new parent, and writes its body as the proposed directives above its meaning. A class's field bullets are never changed by a proposal.

Before anything is written, the change is rebuilt from the proposal and checked again against the ontology as it stands. The accept is refused with 422 `invalid_proposal` if the entry has been retired since, the new name is taken, or the proposal was edited into something filing would refuse. It is refused with 409 `entry_locked` if a lock is in the way, and with 409 `target_changed` if the entry was edited while the accept ran.

A change something rests on needs the fingerprint of a current plan in `plan_fingerprint`. Without one the answer is 409 `plan_required`, or `plan_stale` for an old one, and each carries the current fingerprint.

**Planning a proposal.** Send a proposal to the plan by its id: `{"op": "proposal", "id": "<proposal chunk id>"}` in `changes`, on any transport (HTTP, the ontology tool, gRPC `PlanOntology`, the TS and Python clients). A change or retire proposal is checked as the accept checks it and planned as the changes it stands for; each planned change names the proposal in `proposal`. An add proposal plans as `add` with risk `none`. Several proposals, and direct changes beside them, are planned together under one fingerprint. An id that is not an open proposal of the tenant's ontology (unknown, already accepted or rejected, an entry in force, another tenant's) is refused with `entry_not_found`, the same answer for each. A proposal the accept would refuse is refused with `invalid_request` and the reason. The Ontology page plans the proposal you accept this way, shows what rests on the entry, and accepts with the plan's fingerprint.

Renaming a class that anything rests on starts a rename job, and renaming or moving a concept, or renaming a scheme, starts a re-tag job; relation kinds are renamed with the plan alone. See "Releases, rename jobs and rollback (RFC GQ)" for what each job rewrites and the refusals it can answer (`rename_job_running`, `rename_job_pending`, `rename_identity_collision`).

Once the change is applied, the proposal is deleted. Any other open proposal of the same kind for the same entry is rejected, with a note saying which proposal was accepted. The change is recorded in the audit log as `ontology_change_applied`, along with the entry's own revision history.

If the entry was updated but could not then be moved (another write landed in between, or the move failed), the answer is 409 `partially_applied`, listing what was written. The change is recorded and the proposal stays: reject it and finish the move in the editor.

## Releases, rename jobs and rollback (RFC GQ)

**The content version.** The tenant ontology has a content version: 16 hex characters of a SHA-256 over every entry in force (its name, status, meaning and directives). It changes when, and only when, what the ontology declares changes. Proposals, rejections, the Review section, section headers, the root and sibling order are not hashed (a concept's rank in an `@ordered` scheme is). `describe_ontology` and `GET /v1/_ontology` report it as `content_version`. Rows written under the ontology record the version they were written under, in an `ontology_content` column of `chunk_memory_meta`, `chunk_edges`, `chunk_annotations` and `measure_points`. Rows from before this build hold none, and read as unknown.

**Releases.** A release is a copy of the whole ontology document, taken:
- `confirm`: when a confirm flips the ontology to confirmed;
- `apply`: when an accepted change proposal is applied, or a class rename job finishes;
- `rollback`: after a rollback is applied;
- `catch_up`: first, before any of these, when the content version in force is not the newest release's. A direct edit is then never counted as part of the next batch.

The newest 50 releases are kept. A release is a record, not a gate: if one cannot be taken, that is reported, and the confirm or accept still stands. A release keeps the ontology's text after an edit removed it, so only an operator reads releases. A member gets 403.

Taking a release is serialised per tenant across every replica: the release holds a lease in the tenant scope (`principal:ontology-release`, a reserved name no caller can take), so two replicas sharing one database never take releases at once, and one content version gets one `catch_up`. A release waits up to 75 seconds for another replica's to finish; past that it is not taken and the confirm or accept reports a warning (the next one catches up). A replica that dies mid-release frees the lease within 60 seconds.

| Read | HTTP | MCP `ontology` | gRPC | TS · Python |
|---|---|---|---|---|
| list | `GET /v1/_ontology/releases` | `releases` | `ListOntologyReleases` | `listOntologyReleases` · `list_ontology_releases` |
| one | `GET /v1/_ontology/releases/{seq}` | `release` | — | `getOntologyRelease` · — |
| diff | `GET /v1/_ontology/releases/diff?from=<seq>&to=<seq\|current>` | `release_diff` | `DiffOntologyReleases` | `diffOntologyReleases` · `diff_ontology_releases` |

A diff matches entries by chunk id. For each entry it lists what was added, removed, renamed, moved or retired, and whether its meaning or directives changed. It writes nothing. The Ontology page has a **Releases** tab that lists the releases and shows the diff of any two, or of one with the ontology in force.

**A release an erasure redacted.** A subject erasure removes the erased person from every kept release (see [Binding a subject to a user](classification.md#binding-a-subject-to-a-user)). Each release entry of the person's ontology instance has its title replaced by `[erased]` and loses its text and fields, and the release's Markdown export loses the entry's heading and text. A plan summary that names the person has each of those names replaced with `[erased]`. Every release the erasure changed is marked `redacted: true` on list, get and both sides of a diff, on every transport, and shows a **redacted** badge on the Releases tab. Its header, number and recorded content version stay, so a redacted release no longer hashes to the version it records; the diff notes this. A diff lists a redacted entry as `erased`, not as a change, and a rollback to that release leaves the entry as it is.

**Class rename jobs.** Renaming a class that something rests on takes the plan's fingerprint, as any such change does. The rename then writes the new name and a `@renamed_from <old>` line in one write, and starts a job. The job rewrites every stored row that holds the old name, in the tenant scope and in every user and agent scope of the tenant:
- the ontology's own mentions of the class: an instance's `@a`, a scheme's `@projects`, a relation's `@domain`/`@range`, a `ref()` field;
- document and chunk types, a document's own type definitions, identity keys and subject keys;
- annotation classes, node statistics and series points;
- the classification record on each document (`applied_type`, `proposed_type`).

While the job runs, every row still reads as the class through `@renamed_from`. A subject key under the old name keeps working through an alias (old key → new key), so a fact written later under the old key reaches the same subject. When the job finishes it takes an `apply` release. Definitions outside the ontology are not rewritten.

**Concept re-tag jobs.** A document outside the tenant scope is filed under a concept by carrying its tag (`<scheme>/<path>`). Renaming or moving a concept, or renaming a scheme, starts a re-tag job that moves those tags, including every tag under the old one. It moves document tags, chunk tags and the `proposed_tags` of classification records, in every scope. A tag that already holds the new value is kept once. A re-tag takes no release: it changes no ontology content.

**What the plan says about a job.** A planned change that will start a job carries a `job` block. A class rename's says `kind: class_rename`: the rows per step in the tenant scope and in the other scopes, any `blocked` reasons, and the `collisions` the new name would cause. A concept rename or move, or a scheme rename, that moves a tag says `kind: concept_retag`. Its `tag_moves` lists each `{from, to}`, only the topmost (a narrower concept's tag follows as a prefix), and it counts the rows the re-tag would rewrite per step (`chunk_tags`, `document_tags`; `classification_tags` is not counted). An edit of a concept's meaning alone moves no tag and carries no block. In both kinds, `scopes_not_counted` says how many user and agent scopes the plan did not reach, and `running` names an unfinished job: while it stays unfinished, the change would be refused `rename_job_running`.

**How the jobs run.** A tenant has at most one unfinished job, of either kind. A job runs in slices of 20 seconds under the `ontology-rename` lease, one scope at a time, and records how far it has got. Every step can be run again safely, so resuming a job means running it again from that point. The answer to the change carries the job as `rename_job` or `retag_job`: `id`, `kind`, `state`, `step`, the scope kind it is at, scopes done, and rows rewritten and remaining. The refusals:
- `rename_job_running`: another job is unfinished. Resume it first.
- `rename_job_pending`: the plan could not count every scope, so it cannot know which keys would collide.
- `rename_identity_collision`: the new name would give two stored rows the same identity or subject key. The plan lists the collisions first.

A job that cannot write a row stops as `blocked` and says why. Outside the tenant scope it names only the scope kind and the step.

| Job | HTTP | MCP `ontology` | gRPC | TS · Python |
|---|---|---|---|---|
| status | `GET /v1/_ontology/job` | `job` | `GetOntologyJob` | `getOntologyJob` · `get_ontology_job` |
| resume | `POST /v1/_ontology/job/resume` `{"id"}` | `resume_job` (`id`) | `ResumeOntologyJob` | `resumeOntologyJob({id})` · `resume_ontology_job(id=)` |

The status is the unfinished job, else the one updated last, else `null`. A resume names the job it carries on: take the `id` from the status read. Without it the resume is refused (HTTP 400 `invalid_body`, gRPC `INVALID_ARGUMENT`, MCP `invalid_request`). A resume aimed at a job that has since finished is `job_not_found`, so it never carries on a newer one. While another call holds the lease, a resume is `job_busy` (HTTP 409, gRPC `FAILED_PRECONDITION`): try again later. Both routes are for operators only. A tenant operator acts on its own tenant; an admin may name another with `tenant`. The Ontology page shows the job and, while it is unfinished, a **Resume** button.

**Rolling back to a release.** A rollback is a plan, then its application. It never happens by itself. Plan it with `{"op": "release", "seq": N}` as the only change, on `POST /v1/_ontology/plan` or any of its twins (gRPC `PlanOntology` carries `seq` on the change). The plan lists each difference from release N as a direct change, each carrying `release: N`:
- `rename`, `edit`, `move`, `retire` or `unretire` for an entry in both;
- `delete` for an entry added since (`retire` instead, when something rests on it or not every scope was counted);
- `add` for an entry only in the release.

An entry an erasure redacted in release N is left out of the plan. Apply the rollback with the plan's fingerprint, which is always required:

| Apply | HTTP | MCP `ontology` | gRPC | TS · Python |
|---|---|---|---|---|
| rollback | `POST /v1/_ontology/rollback` `{"seq", "plan_fingerprint"}` | `rollback` | `ApplyOntologyRollback` | `rollbackOntology` · `rollback_ontology` |

Each write goes through the usual chunk ops, so locks, the delete refusal and the rename job all apply. A class rename the job cannot carry refuses the whole rollback before anything is written. If another write lands mid-rollback, the rollback stops with `partially_applied` (HTTP 409, gRPC `FAILED_PRECONDITION`) and lists what it applied. `plan_required` and `plan_stale` carry the current fingerprint: in the 409 body on HTTP and MCP, and in the gRPC `ErrorInfo` metadata as `fingerprint` (`applied` for a partial rollback); the Python client raises them as `.fingerprint` and `.applied`. The rollback takes a `catch_up` release before its writes and a `rollback` release after them, and is audited as `ontology_change_applied` with op `rollback` on every transport. One rollback is capped at 500 changes.

The answer's `matches` says whether the content version afterwards equals the release's. It can differ: an entry deleted since the release comes back under a new chunk id, and a class renamed back through the job keeps its `@renamed_from` line.

**Rolling back from the Web UI.** On the Releases tab an operator sees **roll back to this release** on each release. It plans the rollback first and shows every change it would make (op, entry, risk, and what each one stales or destroys), with a warning when the risk is not none. Nothing is written until you press **Apply rollback**, which sends the plan's fingerprint. If the ontology changed in the meantime, the page plans again and shows the new plan for you to confirm; it never applies that plan on its own. If another write interrupts the rollback, the page lists what was applied: roll back again to finish. When it is done, the page shows the release the rollback took, and why the content version differs when it does. A class rename in a rollback starts a rename job, which appears in the job panel. Members see the releases but not the control.
