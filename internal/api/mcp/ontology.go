package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// ontologyToolDescription is the `ontology` tool's description, kept beside its
// handler.
const ontologyToolDescription = "Operator actions on the tenant ontology. " +
	"op=merge_subjects folds one SUBJECT (duplicate) into another (survivor) when both name the same entity — say person:ada-king and person:ada-lovelace. " +
	"Name each by its document id or its natural key; both must be subjects of the tenant scope. " +
	"In one transaction the duplicate's facts move under the survivor (their keys unchanged), every statement about the duplicate is copied onto the survivor and the original expired as merged (kept for as-of reads, never deleted), " +
	"and the duplicate stays as a retired document that keeps its key and path and records where it went (fields.merged_into, status merged). " +
	"A user the duplicate is bound to is bound to the survivor instead; if the survivor is bound to a different user the merge is refused (principal_conflict). " +
	"A `merged` event then goes to the tenant's memory/subjects channel for the links agent, unless your access-control rules hide part of the tenant's documents from you; not_announced then says why. " +
	"Returns {tenant, duplicate, survivor, facts_moved, statements_repointed, statements_retired, statements_left, not_announced}. " +
	"It cannot be undone by another call: choose the survivor with care. " +
	"op=bind_principal records which user of the tenant a subject IS (person:ada-lovelace is the account u-ada): name the subject by document id or natural key, and the user by subject id; principal \"\" clears the binding. " +
	"Erasing that user then finds the subject, reports it, clears the binding and announces `erased` — the subject itself is never deleted. " +
	"One user per subject (clear a binding before binding another user) and one subject per user. The user must be registered in the tenant (any status). " +
	"Returns {tenant, document_id, root_chunk_id, natural_key, path, principal, previous, changed}. " +
	"op=plan says what changes to the ontology's entries WOULD do before any is made, and writes nothing: pass changes, 1 to 50 of {op, entry, name?, parent?, body?} (or none with run_questions: a plan of the ontology as it stands), " +
	"where op is retire, rename (needs name), move (needs parent: an entry of the same section, or the section), edit (needs body: the entry's new body) or delete, and entry is the entry's chunk id (from describe_ontology or the ontology document). " +
	"A change may instead be {op: proposal, id}: an open proposal by its chunk id. A change or retire proposal plans as the direct changes accepting it makes (each carrying proposal: the id), checked again as accepting would; an add proposal plans as op add, risk none. Proposals and direct changes in one call are planned together, under one fingerprint. " +
	"{op: merge, entry, into} plans merging the class entry into the class into (both leaf classes in force, not retired): a retire proposal with merge_into plans as it, and carries job with kind class_merge — the rename job's steps toward into's name and the collisions in every scope, any of which refuses the accept; two concepts of one scheme (both in force, neither nor its scheme @locked or adopted, into not under entry) plan as a concept merge with job kind concept_merge: entry's narrower concepts move under into, entry's placements are re-pointed to into (a document already on into is only expired), its tags follow in every scope, and entry is retired with @merged_into; an operator applies it with the Document tool's update_chunk on entry with merge_into and the plan's fingerprint; a relation or instance merge is refused (listed_only). {op: unretire, entry} plans clearing a retired entry's status (risk none). {op: release, seq}, the call's only change, plans rolling the ontology back to release seq: the direct changes that make it declare what the release declared (rename, edit, move, retire, unretire of entries in both; delete of an entry added since, retire when something rests on it; {op: add, seq, entry} of an entry only in the release), each carrying release: seq. An operator applies it with op=rollback (or POST /v1/_ontology/rollback) and the plan's fingerprint. " +
	"Per change it returns the entry, a risk (destroys: stored rows would be lost; stales: rows would need rework; none), counts of each kind of dependent across the tenant scope and every user and agent scope of the tenant ({n, effect, tenant_scope, other_scopes, by_status, sample}: sample ids from the tenant scope only), the subtree that goes with it and notes. " +
	"An edit stales what rests on the entry when it changes any of the entry's directives; one of the meaning alone is risk none. " +
	"A rename of a class something rests on carries job: the rows the rename job would rewrite per step, blocked (why it cannot carry the rename: a plan that could not count every scope) and collisions (stored keys that would collide under the new name: the tenant scope's listed, collisions_other_scopes counted). When blocked, the change carries a note starting rename_job_pending: the rename is refused, with or without a fingerprint; with collisions, a note starting rename_identity_collision. Otherwise the rename applies with the fingerprint and the job carries the new name through the ontology's own mentions of the class and the stored rows and classification records of the tenant scope and every user and agent scope (relations and classes nothing rests on rename with the plan, with no job; renaming or moving a concept starts the re-tag job, which carries the tags of what is filed under it to the new path). " +
	"A concept rename or move, or a scheme rename, that moves a tag carries job too, with kind concept_retag (a class rename's has kind class_rename): tag_moves (each {from, to}, the topmost only; a narrower concept's tag follows as a prefix), the rows per step it would rewrite (chunk_tags, document_tags; classification_tags is not counted), scopes_not_counted, and running (an unfinished job; the change would be refused rename_job_running while it stays unfinished). An edit of the meaning alone carries none. " +
	"Returns {tenant, fingerprint, content_version, changes, issues, new_issues, scopes_counted, scopes_skipped, complete}: issues are the ontology's advisories as it would read after every change, new_issues those it does not report now, and complete is false when some scope was not counted (the other-scope counts are then a floor). " +
	"The fingerprint names the ontology the plan was computed against. " +
	"content_version names what the ontology in force declares now, before the changes: it moves only when an in-force entry is added, changed, retired, moved or removed, never on a proposal, a review rule or a reorder. " +
	"With run_questions: true the plan also runs the competency questions (the ontology's Questions section) against the tenant scope as it stands and adds questions: {ran, pass, fail, unresolved, not_run, complete, top_documents, backend, unavailable, issues, note, questions: [{chunk_id, question, groups, result (pass, fail, unresolved, not_run), sources: [{form, value, document_id, rank, issue, out_of_force}], out_of_force, would_fail}]}: " +
	"a question passes when one of its expected sources is among the first top_documents documents a search for it returns; out_of_force marks a source resting on what the planned retires and deletes take out of force, and would_fail a passing question every source of which in the top documents is out of force. It has its own time budget (questions not reached are not_run, as are all with no embedder) and stores nothing. " +
	"op=accept accepts an open change or retire proposal (chunk_id: its chunk id): the change it carries is applied to the entry it names through the ontology's own guards, as the Ontology page's accept applies it. Pass plan_fingerprint, the fingerprint of a plan of {op: proposal, id} (op=plan), when that plan classes the change destroys or stales. " +
	"Returns {tenant, change_accepted: {proposal, target, target_name, kind, op, applied, risk, counts, complete, superseded, warnings, job}}: applied lists what was written to the entry (retire, rename, move, edit), superseded the other open proposals of the same entry and op, now rejected, and job the class_merge job a retire with merge_into started. " +
	"A scheme proposal (a whole scheme filed with propose_entity section=schemes and concepts, a concept carrying structured directives, or an import) is accepted with its concepts as the Ontology page accepts it, its directives (the header's @lens included) written from the data it carries, checked again, and its draft link kept; it returns {tenant, scheme_accepted: {scheme, concepts, section_created, warnings, job}} instead: job is the placements job a generated scheme drawn from a draft starts, which files a subject proposal (rule:cluster) for each draft member clearly nearest its own concept, in the background (op=job reads it); margins sets its threshold per level. " +
	"With run_questions: true the competency questions are run immediately before the accept writes and again once it applied, and the answer adds questions_run, shaped as op=rollback's. A refused accept answers no run; nothing is stored. An add or subject proposal is not accepted here (not_a_change_proposal): accept it on the Ontology page (POST /v1/_ontology/proposals). " +
	"op=releases lists the ontology's releases, newest first: the copies taken when it was confirmed (reason confirm), when an accepted change was applied (apply) or rolled back (rollback), and before either when it had moved without one (catch_up); the newest 50 are kept. " +
	"Returns {tenant, releases: [{seq, content_version, fingerprint, reason, actor, created_at, entries, redacted}]}; redacted is true once a subject erasure changed the release, whose content_version stays as recorded. " +
	"op=release_diff compares release from with release to, or with the ontology as it stands when to is omitted, entry by entry. A rename keeps the entry's chunk, so it is one changed entry, never an add and a remove; proposals, the Review section, section headers and sibling order are not compared. " +
	"Returns {tenant, from, to (each {seq, current, content_version, redacted}), changes: [{chunk_id, kind, change (added, removed, changed, or erased: redacted by a subject erasure, no before or after), changed (renamed, moved, kind, status, meaning, directives), before, after (each {name, parent, parent_name, status, meaning, directives})}], issues}. " +
	"Both write nothing. A release keeps text an edit removed from the ontology, which is why they are an operator's. " +
	"op=job reads the tenant's ontology job: the class rename or concept re-tag carrying a change through the stored rows of the tenant scope and every user and agent scope — the unfinished one, else the one updated last, else job null. It writes nothing. " +
	"Returns {tenant, job: {id, kind (class_rename or concept_retag), entry, from, to, to_tags, state (pending, running, blocked, done, abandoned), step, done (rows rewritten per step), error (why a blocked job cannot go on), remaining (rows still under an old name in the scope it is at), scope, scopes_done, scopes_total, created_at, updated_at}}. " +
	"op=rollback applies the plan of {op: release, seq}: pass seq and plan_fingerprint, the fingerprint of that plan. It plans again and is refused unless the fingerprint is still the ontology's; the writes go through the ontology's own guards (an entry added since is deleted only when nothing rests on it, else retired; an entry removed since is added back under a new chunk id; a class rename is carried by the rename job), and a write by anyone else stops it. A concept merge recorded since the release is undone too: the plan carries a change of op unmerge, and a concept_unmerge job (in rename_jobs) puts the merged concept's placements and its restored tenant documents' tags back, leaving a copy changed since the merge as it is. Never automatic. " +
	"Returns {tenant, rollback: {release, release_content_version, content_version, matches, risk, applied: [{op, entry, name, new_id}], rename_jobs, rollback_release, notes, warnings}}; matches says whether the ontology in force now declares the release's content version. " +
	"With run_questions: true the competency questions are run immediately before the rollback writes and again once it applied, each with its own time budget, and the answer adds questions_run: {before, after, stopped_passing: [{chunk_id, question, result}], unavailable, note}, before and after shaped as op=plan's questions block (counting no change); stopped_passing lists the questions that passed before and not after. A refused rollback answers no run; nothing is stored. " +
	"op=move_scheme moves a scheme's concepts, keeping every chunk id, into a scheme document (to: \"document\", optionally document_id: an existing empty tenant document; without it one is created) or back into the ontology document (to: \"inline\"; the emptied scheme document is left in place, unreferenced). Pass scheme (the scheme entry's chunk id or name) and plan_fingerprint, the fingerprint of the plan of {op: move_scheme, entry, parent?} (op=plan); without it, or with an old one, the answer is plan_required or plan_stale carrying that plan. Tags, placements, statements, annotations and history stay as they are, and no re-tag job runs. " +
	"Returns {tenant, move: {scheme, to, from_document, to_document, document_created, concepts, chunks, content_version_before, content_version, release, notes, warnings}}. " +
	"op=tree reads one level of a scheme as a document tree (RFC HU): pass scheme (its name) and node (a concept's chunk id or tag, or \"(unplaced)\"; omit it for the scheme's top). " +
	"Returns {tenant, scheme: {name, chunk_id, domain, origin, retired, members, unplaced}, node: {chunk_id, tag, name, members, direct_members, has_children, retired} (absent at the top), children: [the node's narrower concepts, or the top concepts, each with the same counts], documents: [{document_id, title, type, path, brief, placement: {status, method, confidence}, also: [the tags of the scheme's other concepts it is placed on]}], next_cursor}. " +
	"members counts the documents at a node or under it, each once, exactly as describe_ontology with_counts does; documents lists only those placed on the node itself, by document id, limit at a time (default 100, at most 500), continued with after: next_cursor. The (unplaced) node lists the documents of the classes the scheme arranges that no concept of it holds. include_proposed: true also lists documents placed on the node by a proposal, with placement status proposed; counts never include them. " +
	"Every count and row is over the documents you may read; you must be able to read the ontology document. It writes nothing. " +
	"op=placements adds, removes and moves documents' placements under one scheme's concepts in bulk (RFC HU): pass scheme (its name) and placements: [{document_id, add?, remove?}], 1 to 500, each add and remove a concept's chunk id or tag; both is a move. " +
	"A placement is a subject statement from the document's root to the concept. An add asserts one (method manual), or accepts the document's proposed placement on that concept; a remove expires the live one with reason removed, or rejects a proposed one. " +
	"Each change is made or refused on its own. dry_run: true answers the same outcomes and writes nothing. " +
	"Returns {tenant, scheme, dry_run, results: [{index, document_id, add, remove, outcome, reason?, detail?, add_outcome?, remove_outcome?, statement_id?}], counts: {outcome: n}}: outcome added, accepted, proposed, moved, removed, rejected, exists, absent, or refused with reason invalid, not_found, forbidden, not_projected (the document's class is not one the scheme arranges), retired, run_plane, statement_rejected or write_refused (with detail). Never a title. " +
	"An operator's write, for an admin or a tenant operator; the document must be readable to you and in the tenant scope. " +
	"op=resume_job gives the unfinished job one slice of work (about 20 seconds) under the ontology rename lease, from the scope and step it is at, as the next class rename or concept move would; a job whose change never reached the ontology is marked abandoned. It needs id (from op=job): the resume is refused unless that job is still the unfinished one. Returns the same shape, as the slice left the job; call again while it is unfinished. " +
	"op=refit_lens_map refits one lens's 3D map of the tenant's documents now (RFC HU), rather than waiting for the projection sweeper, and places the documents on it: pass lens, a lens of the Lenses section in force or the built-in raw. " +
	"Returns {tenant, lens, status, note?, model, version, lens_version, documents, placed, removed, more?}: status fitted (a new map version), raced (another pass saved that version first; nothing placed) or skipped (nothing fitted: note says why, e.g. the 3D map is off). graph_snapshot include=projection lens=<name> serves the map. No model call. " +
	"For an admin or a tenant operator only, holding write on the subject's document for merge_subjects (both documents) and bind_principal; plan reads the whole tenant. The tenant is your own unless you are an admin and pass another. " +
	"A refusal is {code, error}. merge_subjects: same_subject, not_a_subject, subject_not_in_scope, already_merged, principal_conflict, forbidden, merge_conflict. " +
	"bind_principal: subject_not_found, not_a_subject, binding_conflict (names the subject that holds the binding), principal_not_found, forbidden, invalid_request, unavailable. " +
	"plan: invalid_request (also a proposal accepting would refuse as it stands), invalid_body (over 64 KiB), entry_not_found (no in-force entry by that id, no open proposal by that id, or no ontology), forbidden, unavailable. " +
	"accept: not_a_proposal (no proposal by that chunk_id in the tenant's ontology), not_pending (the proposal was rejected), not_a_change_proposal, plan_required and plan_stale (each with fingerprint, the ontology's current one; nothing was written), invalid_proposal (the stored proposal fails its checks), entry_locked, rename_job_pending, target_changed, partially_applied (with applied, the writes made), invalid_request (no chunk_id), forbidden, unavailable (also: the questions run before the accept failed, and nothing was written), ontology_write_failed. " +
	"releases and release_diff: invalid_request (a from or to that is not a release's number), release_not_found (no such release, or no ontology to compare with), forbidden, unavailable. " +
	"rollback: plan_required and plan_stale (each with fingerprint, the ontology's current one; nothing was written), rename_job_pending, entry_locked, partially_applied (with applied, the writes made before one was refused), invalid_request (a seq that is not a release's number, or a write refused before anything was written), entry_not_found (no such release, or no ontology), forbidden, unavailable, ontology_write_failed. " +
	"move_scheme: plan_required and plan_stale (each with fingerprint and plan; nothing was written), scheme_move_refused (a retired scheme, a direction the scheme is already in, a target document that is not empty or may not hold a scheme, an open change proposal of the scheme, chunks under the entry the read skips, or a move inline past the SQL row cap), invalid_request, entry_not_found (no scheme in force by that id or name), forbidden, unavailable, ontology_write_failed. " +
	"tree: invalid_limit, invalid_request (no scheme), scheme_not_found (no scheme of that name in a confirmed ontology), node_not_found, forbidden (the ontology document is not readable to you, or you hold no tenant scope), ontology_unavailable. " +
	"placements: invalid_request (no scheme, or not 1 to 500 placements), scheme_not_found, forbidden (not an operator, the ontology document is not readable to you, or you hold no tenant scope), ontology_unavailable, ontology_write_failed. " +
	"refit_lens_map: lens_unavailable (no lens of the name in force, or a subspace lens with no basis yet: a full node_stats compute fits it), invalid_request (no lens), forbidden, unavailable. " +
	"job and resume_job: job_not_found (resume: no unfinished job, or not the one id names), job_busy (resume: a class rename or concept move is being checked or carried out right now), invalid_request (resume: no id, or an id that is not a string), forbidden, unavailable. " +
	"Do NOT use it to rename a subject or change its type — edit the subject's document with the document tool."

// ontologyToolSchema is the `ontology` tool's input schema.
const ontologyToolSchema = `{
	"type": "object",
	"required": ["op"],
	"properties": {
		"op":        {"type": "string", "enum": ["merge_subjects", "bind_principal", "plan", "accept", "rollback", "move_scheme", "tree", "placements", "releases", "release_diff", "job", "resume_job", "refit_lens_map"], "description": "merge_subjects (needs duplicate and survivor), bind_principal (needs subject and principal), plan (needs changes, or run_questions alone), accept (needs chunk_id), rollback (needs seq and plan_fingerprint), move_scheme (needs scheme, to and plan_fingerprint), tree (needs scheme), placements (needs scheme and placements), releases, release_diff (needs from), job, resume_job (needs id), or refit_lens_map (needs lens)."},
		"duplicate": {"type": "string", "description": "merge_subjects: the subject that goes: its document id or natural key."},
		"survivor":  {"type": "string", "description": "merge_subjects: the subject that stays and receives the duplicate's facts and statements: its document id or natural key."},
		"subject":   {"type": "string", "description": "bind_principal: the subject to bind or clear: its document id, root chunk id or natural key."},
		"principal": {"type": "string", "description": "bind_principal: the user's subject id in the tenant, or \"\" to clear the binding. Required: leaving it out does not clear."},
		"changes":   {"type": "array", "minItems": 1, "maxItems": 50, "description": "plan: the changes to plan, each against the ontology as it stands.", "items": {
			"type": "object",
			"required": ["op"],
			"properties": {
				"op":     {"type": "string", "enum": ["retire", "unretire", "rename", "move", "edit", "delete", "merge", "add", "release", "move_scheme", "proposal"]},
				"entry":  {"type": "string", "description": "Every op but proposal and release (required): the entry's chunk id; for add, a chunk id of release seq."},
				"seq":    {"type": "integer", "minimum": 1, "description": "release (required, nothing else with it, the call's only change) and add (required): a release's sequence number."},
				"id":     {"type": "string", "description": "proposal (required, nothing else with it): an open proposal's chunk id."},
				"name":   {"type": "string", "description": "rename: the new name, one line."},
				"parent": {"type": "string", "description": "move: the new parent's chunk id (an entry of the same section, or the section). move_scheme (the call's only change; entry is the scheme entry): for a move into a document, an existing empty tenant document's id; omitted, the move creates one."},
				"body":   {"type": "string", "description": "edit: the entry's new body (its meaning and directives), at most 32 KiB."},
				"into":   {"type": "string", "description": "merge (required): the survivor's chunk id: a class, or a concept of the same scheme."}
			}
		}},
		"from":      {"type": "integer", "minimum": 1, "description": "release_diff (required): the earlier release's sequence number (seq from releases)."},
		"to":        {"type": ["integer", "string"], "description": "release_diff: the later release's sequence number (an integer of at least 1); omit it to compare with the ontology as it stands now. move_scheme (required): \"document\" or \"inline\"."},
		"scheme":    {"type": "string", "description": "move_scheme (required): the scheme entry's chunk id or the scheme's name. tree and placements (required): the scheme's name."},
		"node":      {"type": "string", "description": "tree: the level to list — a concept's chunk id or tag, or \"(unplaced)\"; omit it for the scheme's top."},
		"after":     {"type": "string", "description": "tree: the next_cursor of the previous page of the node's documents."},
		"limit":     {"type": "integer", "minimum": 1, "maximum": 500, "description": "tree: the most documents a page lists (default 100)."},
		"include_proposed": {"type": "boolean", "description": "tree: also list documents placed on the node by a proposal (never counted)."},
		"placements": {"type": "array", "minItems": 1, "maxItems": 500, "description": "placements (required): the changes, each made or refused on its own.", "items": {
			"type": "object",
			"required": ["document_id"],
			"properties": {
				"document_id": {"type": "string", "description": "A tenant document's id."},
				"add":         {"type": "string", "description": "Place it under this concept (chunk id or tag)."},
				"remove":      {"type": "string", "description": "Take it off this concept (chunk id or tag). With add, a move."}
			}
		}},
		"dry_run":   {"type": "boolean", "description": "placements: answer the outcomes and write nothing."},
		"document_id": {"type": "string", "description": "move_scheme with to \"document\": an existing empty tenant document to hold the concepts; omitted, the move creates one."},
		"seq":       {"type": "integer", "minimum": 1, "description": "rollback (required): the release to roll back to."},
		"chunk_id":  {"type": "string", "description": "accept (required): the open change, retire or scheme proposal's chunk id."},
		"plan_fingerprint": {"type": "string", "description": "rollback (required): the fingerprint of the plan of {op: release, seq} (op=plan). move_scheme: the fingerprint of the plan of {op: move_scheme, entry, parent?}. accept: the fingerprint of a plan of {op: proposal, id}, needed when that plan classes the change destroys or stales."},
		"run_questions": {"type": "boolean", "description": "plan: run the competency questions and answer in questions. accept and rollback: run them before and after the write and answer both in questions_run."},
		"margins":   {"type": "object", "additionalProperties": {"type": ["number", "null"]}, "description": "accept, a generated scheme drawn from a draft: the margin (nearest less second, at most 1) its placements job needs per level, keyed by the level as a string, e.g. {\"1\": 0.05}; a negative or null margin turns a level off. Default {\"1\": 0, \"2\": 0.03}: every member nearest its own concept at level 1 is proposed."},
		"id":       {"type": "string", "description": "resume_job (required): the job's id from op=job; the resume is refused unless that job is still the unfinished one."},
		"lens":     {"type": "string", "description": "refit_lens_map (required): the lens's name, a lens of the Lenses section in force or raw."},
		"tenant":    {"type": "string", "description": "Admin only: whose ontology. Ignored for a tenant operator, which always acts on its own tenant."}
	}
}`

// handleOntology serves the `ontology` tool. Each op delegates to the shared
// connector, which holds who may act, the tenant and the operation itself, so this
// transport cannot differ from HTTP or gRPC.
func handleOntology(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var p struct {
		Op        string  `json:"op"`
		Duplicate string  `json:"duplicate"`
		Survivor  string  `json:"survivor"`
		Subject   string  `json:"subject"`
		Principal *string `json:"principal"`
		Tenant    string  `json:"tenant"`

		// Decoded in op plan only, after the size bound and with unknown keys
		// refused, as HTTP does.
		Changes json.RawMessage `json:"changes"`

		// release_diff: decoded by releaseSeqArg, so a value that is not a
		// release's number is invalid_request, as HTTP's query parse answers.
		From json.RawMessage `json:"from"`
		To   json.RawMessage `json:"to"`

		// resume_job: decoded in its op, so a value that is not a string is
		// invalid_request, as HTTP's body decode refuses it.
		ID json.RawMessage `json:"id"`

		// rollback: seq is decoded by releaseSeqArg, as release_diff's from is.
		Seq             json.RawMessage `json:"seq"`
		PlanFingerprint string          `json:"plan_fingerprint"`
		RunQuestions    bool            `json:"run_questions"`

		// accept: the change or retire proposal's chunk id (plan_fingerprint and
		// run_questions as rollback's).
		ChunkID string `json:"chunk_id"`
		// accept: the placements job's threshold per level; null turns a level off.
		Margins map[string]*float64 `json:"margins"`

		// refit_lens_map: the lens's name.
		Lens string `json:"lens"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &p); err != nil {
			return toolErr("invalid ontology arguments: " + err.Error()), nil
		}
	}
	switch p.Op {
	case "merge_subjects":
		res, err := env.connector.MergeSubjects(ctx, connector.MergeSubjectsRequest{
			Tenant: p.Tenant, Duplicate: p.Duplicate, Survivor: p.Survivor,
		})
		if err != nil {
			return ontologyRefusal("merge_subjects", connector.SubjectMergeCode(err), err), nil
		}
		return toolResultJSON(res), nil
	case "bind_principal":
		// An empty principal clears a binding, so a call that left the field out
		// must not be read as one: a model dropping an argument would otherwise
		// unbind the person an erasure is meant to find.
		if p.Principal == nil {
			return toolErrValidation("ontology bind_principal: principal is required",
				`pass principal: the user's subject id, or "" to clear the binding`), nil
		}
		res, err := env.connector.BindSubjectPrincipal(ctx, connector.BindSubjectPrincipalRequest{
			Tenant: p.Tenant, Subject: p.Subject, Principal: *p.Principal,
		})
		if err != nil {
			return ontologyRefusal("bind_principal", connector.SubjectBindCode(err), err), nil
		}
		return toolResultJSON(res), nil
	case "plan":
		// HTTP's body bound, so this transport accepts no larger plan than HTTP does.
		if len(args) > connector.OntologyPlanMaxRequestBytes {
			return ontologyRefusal("plan", "invalid_body",
				fmt.Errorf("the plan arguments are %d bytes; at most %d", len(args), connector.OntologyPlanMaxRequestBytes)), nil
		}
		var changes []connector.OntologyChange
		if len(p.Changes) > 0 {
			dec := json.NewDecoder(bytes.NewReader(p.Changes))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&changes); err != nil {
				return ontologyRefusal("plan", "invalid_body",
					fmt.Errorf(`expected changes: [{"op": "retire|rename|move|edit|delete", "entry": "<chunk id>", …} or {"op": "proposal", "id": "<proposal chunk id>"}]: %w`, err)), nil
			}
		}
		res, err := env.connector.PlanOntology(ctx, connector.PlanOntologyRequest{Tenant: p.Tenant, Changes: changes,
			RunQuestions: p.RunQuestions})
		if err != nil {
			code := connector.OntologyPlanCode(err)
			if code == "" {
				// As HTTP: a store fault's text can carry a path or a DSN, and the
				// connector has logged it.
				code, err = "plan_failed", errors.New("the plan could not be computed; see the server log")
			}
			return ontologyRefusal("plan", code, err), nil
		}
		return toolResultJSON(res), nil
	case "releases":
		res, err := env.connector.ListOntologyReleases(ctx, connector.ListOntologyReleasesRequest{Tenant: p.Tenant})
		if err != nil {
			return ontologyReleaseRefusal("releases", err), nil
		}
		return toolResultJSON(res), nil
	case "release_diff":
		from, err := releaseSeqArg(p.From, "from", false)
		if err != nil {
			return ontologyRefusal("release_diff", "invalid_request", err), nil
		}
		to, err := releaseSeqArg(p.To, "to", true)
		if err != nil {
			return ontologyRefusal("release_diff", "invalid_request", err), nil
		}
		res, err := env.connector.DiffOntologyReleases(ctx, connector.DiffOntologyReleasesRequest{Tenant: p.Tenant, From: from, To: to})
		if err != nil {
			return ontologyReleaseRefusal("release_diff", err), nil
		}
		return toolResultJSON(res), nil
	case "rollback":
		seq, err := releaseSeqArg(p.Seq, "seq", false)
		if err != nil {
			return ontologyRefusal("rollback", "invalid_request", err), nil
		}
		res, err := env.connector.ApplyOntologyRollback(ctx, connector.ApplyOntologyRollbackRequest{
			Tenant: p.Tenant, Seq: seq, PlanFingerprint: p.PlanFingerprint, RunQuestions: p.RunQuestions,
		})
		if err != nil {
			return ontologyRollbackRefusal(err), nil
		}
		return toolResultJSON(res), nil
	case "accept":
		var margins map[string]float64
		if p.Margins != nil {
			margins = make(map[string]float64, len(p.Margins))
			for k, m := range p.Margins {
				margins[k] = -1 // null turns the level off, as a negative margin does
				if m != nil {
					margins[k] = *m
				}
			}
		}
		res, err := env.connector.AcceptOntologyChange(ctx, connector.AcceptOntologyChangeRequest{
			Tenant: p.Tenant, ChunkID: p.ChunkID, PlanFingerprint: p.PlanFingerprint, RunQuestions: p.RunQuestions,
			Margins: margins,
		})
		if err != nil {
			return ontologyAcceptRefusal(err), nil
		}
		return toolResultJSON(res), nil
	case "job":
		res, err := env.connector.GetOntologyJob(ctx, connector.GetOntologyJobRequest{Tenant: p.Tenant})
		if err != nil {
			return ontologyJobRefusal("job", err), nil
		}
		return toolResultJSON(res), nil
	case "resume_job":
		var id string
		if len(p.ID) > 0 && string(p.ID) != "null" {
			if err := json.Unmarshal(p.ID, &id); err != nil {
				return ontologyRefusal("resume_job", "invalid_request", errors.New("id must be a job's id, a string")), nil
			}
		}
		if id == "" {
			// The connector refuses it too; refused here, as a non-string id is.
			return ontologyRefusal("resume_job", "invalid_request", errors.New("id is required: the job's id from op=job")), nil
		}
		res, err := env.connector.ResumeOntologyJob(ctx, connector.ResumeOntologyJobRequest{Tenant: p.Tenant, ID: id})
		if err != nil {
			return ontologyJobRefusal("resume_job", err), nil
		}
		return toolResultJSON(res), nil
	case "refit_lens_map":
		if p.Lens == "" {
			// The connector refuses it too; refused here, before the call.
			return ontologyRefusal("refit_lens_map", "invalid_request", errors.New("lens is required: a lens of the Lenses section in force, or raw")), nil
		}
		res, err := env.connector.RefitLensMap(ctx, connector.RefitLensMapRequest{Tenant: p.Tenant, Lens: p.Lens})
		if err != nil {
			code := connector.LensMapCode(err)
			if code == "" {
				code, err = "refit_failed", errors.New("the lens map could not be refitted; see the server log")
			}
			return ontologyRefusal("refit_lens_map", code, err), nil
		}
		return toolResultJSON(res), nil
	case "move_scheme":
		return handleOntologySchemeMove(ctx, env, args), nil
	case "tree":
		return handleOntologySchemeTree(ctx, env, args), nil
	case "placements":
		return handleOntologyPlacements(ctx, env, args), nil
	}
	return toolErrValidation(`ontology: unknown op "`+p.Op+`" (must be merge_subjects, bind_principal, plan, accept, rollback, move_scheme, tree, placements, releases, release_diff, job, resume_job or refit_lens_map)`,
		"pass op merge_subjects, bind_principal, plan, accept, rollback, move_scheme, tree, placements, releases, release_diff, job, resume_job or refit_lens_map"), nil
}

// ontologyRollbackRefusal renders a rollback that did not complete as HTTP's 409
// body: {code, error} with fingerprint (plan_required, plan_stale) or applied
// (partially_applied). The plan's own refusals carry their codes; an internal
// failure carries no text, as on HTTP.
func ontologyRollbackRefusal(err error) *loommcp.CallToolResult {
	var ref *connector.OntologyRollbackRefusal
	if !errors.As(err, &ref) {
		if code := connector.OntologyPlanCode(err); code != "" {
			return ontologyRefusal("rollback", code, err)
		}
		return ontologyRefusal("rollback", "ontology_write_failed", errors.New("the rollback could not be applied; see the server log"))
	}
	body := map[string]any{"code": ref.Code, "error": ref.Message}
	switch ref.Code {
	case connector.RollbackPlanRequired, connector.RollbackPlanStale:
		body["fingerprint"] = ref.Fingerprint
	case connector.RollbackPartiallyApplied:
		applied := ref.Applied
		if applied == nil {
			applied = []connector.OntologyRollbackStep{}
		}
		body["applied"] = applied
	}
	b, _ := json.Marshal(body)
	return toolErr(string(b))
}

// ontologyAcceptRefusal renders an accept that did not complete as HTTP's error body:
// {code, error} with fingerprint (plan_required, plan_stale) or applied
// (partially_applied). The plan's own refusals carry their codes; an internal
// failure carries no text, as the gRPC twin.
func ontologyAcceptRefusal(err error) *loommcp.CallToolResult {
	var ref *connector.OntologyAcceptRefusal
	if !errors.As(err, &ref) {
		if code := connector.OntologyPlanCode(err); code != "" {
			return ontologyRefusal("accept", code, err)
		}
		return ontologyRefusal("accept", "ontology_write_failed", errors.New("the accept could not be applied; see the server log"))
	}
	body := map[string]any{"code": ref.Code, "error": ref.Message}
	switch ref.Code {
	case connector.AcceptPlanRequired, connector.AcceptPlanStale:
		body["fingerprint"] = ref.Fingerprint
	case connector.AcceptPartiallyApplied:
		applied := ref.Applied
		if applied == nil {
			applied = []string{}
		}
		body["applied"] = applied
	}
	b, _ := json.Marshal(body)
	return toolErr(string(b))
}

// ontologyJobRefusal renders a job refusal as HTTP's {code, error}; an internal
// failure carries no text, as on HTTP.
func ontologyJobRefusal(op string, err error) *loommcp.CallToolResult {
	code := connector.OntologyJobCode(err)
	if code == "" {
		code, err = "job_failed", errors.New("the ontology job could not be read or resumed; see the server log")
	}
	return ontologyRefusal(op, code, err)
}

// releaseSeqArg reads a release's sequence number: a positive integer, or — when
// current is allowed — "current", null or an absent value for the ontology as it
// stands (0). Anything else is refused here with the sentence HTTP's query parse
// answers, so a string where a number belongs is invalid_request on both rather
// than an argument-decoding failure on this transport alone.
func releaseSeqArg(raw json.RawMessage, name string, current bool) (int64, error) {
	if current {
		var s string
		if len(raw) == 0 || string(raw) == "null" || (json.Unmarshal(raw, &s) == nil && s == "current") {
			return 0, nil
		}
	}
	var seq int64
	if err := json.Unmarshal(raw, &seq); err != nil || seq <= 0 {
		return 0, fmt.Errorf("%s must be a release's sequence number, a positive integer", name)
	}
	return seq, nil
}

// ontologyReleaseRefusal renders a release-read refusal as HTTP's {code, error}. An
// internal failure carries no text, as on HTTP: a store fault's text can carry a
// path or a DSN, and the connector has logged it.
func ontologyReleaseRefusal(op string, err error) *loommcp.CallToolResult {
	code := connector.OntologyReleaseCode(err)
	if code == "" {
		code, err = "release_read_failed", errors.New("the ontology releases could not be read; see the server log")
	}
	return ontologyRefusal(op, code, err)
}

// ontologyRefusal renders a refusal as the HTTP error body's {code, error}, so a
// caller branches on the same code whichever transport it used. An error with no
// code is an internal failure and is classified by its type.
func ontologyRefusal(op, code string, err error) *loommcp.CallToolResult {
	if code == "" {
		return toolErrFrom("ontology "+op, err)
	}
	body, _ := json.Marshal(struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}{code, err.Error()})
	return toolErr(string(body))
}
