package sqlshared

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// subjectTrace is one table of a family. In where, {t} stands for the tenant
// and {s} for the subject, {s+x} for the subject after the prefix x, each as
// often as needed; {user_id} and {acl_owner} for a JSON document that names the
// subject under that key. set is what clears the name ("" deletes the row, or keeps it for a kept family).
type subjectTrace struct {
	family, table, where, set string
}

// subjectSessions and subjectRuns are the subject's chats and the runs that go
// with them.
const (
	subjectSessions = `(SELECT id FROM sessions WHERE tenant_id = {t} AND user_id = {s})`
	subjectRuns     = `(SELECT id FROM runs WHERE (tenant_id = {t} AND user_id = {s}) OR session_id IN ` + subjectSessions + `)`
)

// subjectTraceDeletes are the rows an erasure deletes.
func subjectTraceDeletes() []subjectTrace {
	const userScope = "tenant_id = {t} AND scope = 'user' AND scope_id = {s}"
	return []subjectTrace{
		// The hook state before its messages: it holds a copy of the body.
		{family: store.SubjectTraceChannelHookState, table: "channel_hook_state", where: userScope},
		{family: store.SubjectTraceChannelMessages, table: "channel_messages", where: userScope},
		{family: store.SubjectTraceChannelCursors, table: "channel_cursors", where: userScope},
		{family: store.SubjectTraceEvaluations, table: "evaluations", where: "run_id IN " + subjectRuns},
		{family: store.SubjectTraceChatIndex, table: "session_embeddings",
			where: "(tenant_id = {t} AND user_id = {s}) OR session_id IN " + subjectSessions},
		// A conversation queued for an agent's or the tenant's memory. The
		// subject's own user scope goes with its memory rows.
		{family: store.SubjectTraceMemoryQueue, table: "memory_pending",
			where: "tenant_id = {t} AND NOT (scope = 'user' AND scope_id = {s}) AND source_session_id IN " + subjectSessions},
		{family: store.SubjectTraceWebhookArms, table: "team_webhook_arms", where: "tenant_id = {t} AND user_id = {s}"},
		{family: store.SubjectTraceOutboundWebhooks, table: "outbound_webhook_def_active", where: userScope},
		{family: store.SubjectTraceOutboundWebhooks, table: "outbound_webhook_defs", where: userScope},
	}
}

// subjectTraceClears are the rows that belong to someone else, or to the
// tenant, and name the subject as who wrote them. Only columns nothing reads
// as authority are here: credential_defs.placed_by decides who may replace the
// credential, so it is reported (subjectTraceKeeps), and the definition holders
// and an agent credential's writers have rules of their own (subjectHolders,
// credentialWriterRows).
func subjectTraceClears() []subjectTrace {
	author := func(table, column string) subjectTrace {
		return subjectTrace{family: store.SubjectTraceConfigAuthors, table: table,
			where: "tenant_id = {t} AND " + column + " = {s}", set: column + " = ''"}
	}
	// authorOfOthers leaves out the rows the erasure deletes because they are
	// the subject's own, so a dry run does not count them twice.
	authorOfOthers := func(table, column, own string) subjectTrace {
		a := author(table, column)
		a.where += " AND NOT (" + own + ")"
		return a
	}
	const (
		ownSubject   = "subject = {s}"
		ownUserScope = "scope = 'user' AND scope_id = {s}"
	)
	return []subjectTrace{
		{family: store.SubjectTraceChannelPublisher, table: "channel_messages",
			// The second form is a publish over the API by a subject whose id
			// looks like one of the runtime's own. A person's act on a workspace
			// page (_person:<subject>) is on its owner's channel and is reported.
			where: "tenant_id = {t} AND (published_by_user_id = {s} OR published_by_user_id = {s+principal:}) AND NOT (scope = 'user' AND scope_id = {s})",
			set:   "published_by_user_id = NULL"},
		// An agent member of a shared page acts for a person, whom the origin
		// names (wsspec.SurfaceAgentOrigin). It stays an agent's act.
		{family: store.SubjectTraceChannelPublisher, table: "channel_messages",
			where: "tenant_id = {t} AND origin = {s+surface_agent:} AND NOT (scope = 'user' AND scope_id = {s})",
			set:   "origin = 'surface_role:agent'"},
		authorOfOthers("acl_bindings", "created_by", "subject_kind = 'user' AND subject_id = {s}"),
		author("acl_defs", "created_by"),
		authorOfOthers("auth_invites", "created_by", ownSubject+" OR COALESCE(redeemed_subject, '') = {s}"),
		author("auth_removals", "created_by"),
		authorOfOthers("auth_resets", "created_by", ownSubject),
		{family: store.SubjectTraceConfigAuthors, table: "client_defs",
			where: "tenant_id = {t} AND created_by_tenant = {t} AND created_by = {s}", set: "created_by = ''"},
		{family: store.SubjectTraceConfigAuthors, table: "client_secrets",
			where: "created_by = {s} AND client_id IN (SELECT name FROM client_defs WHERE tenant_id = {t})", set: "created_by = ''"},
		author("egress_route_defs", "created_by"),
		author("font_def_active", "promoted_by"),
		author("font_defs", "created_by"),
		authorOfOthers("gate_invitations", "created_by", ownSubject),
		authorOfOthers("gate_invitations", "used_subject", ownSubject),
		authorOfOthers("guest_memberships", "created_by", ownSubject),
		author("model_config_policies", "updated_by"),
		author("model_config_revisions", "created_by"),
		authorOfOthers("outbound_webhook_def_active", "promoted_by", ownUserScope),
		authorOfOthers("outbound_webhook_defs", "created_by", ownUserScope),
		author("retention_overrides", "set_by"),
		author("tenant_auth_policies", "updated_by"),
		author("tenant_telemetry_policies", "updated_by"),
		authorOfOthers("token_limits", "updated_by", ownUserScope),
		authorOfOthers("user_group_members", "added_by", "member_kind = 'user' AND member_id = {s}"),
		author("user_groups", "created_by"),
		author("users", "created_by"),
		author("walk_groups", "updated_by"),
		// Matched by the person's own tenant too: an admin of another one with
		// the same id is someone else. Those on the subject's own runs go with
		// the runs.
		{family: store.SubjectTraceReviewVerdicts, table: "run_verdicts",
			where: "ruled_by_tenant = {t} AND ruled_by = {s} AND run_id IN (SELECT id FROM runs WHERE tenant_id = {t} AND COALESCE(user_id, '') <> {s})", set: "ruled_by = ''"},
		{family: store.SubjectTraceConfigAuthors, table: "workspace_exposure_members",
			where: "tenant_id = {t} AND granted_by_kind <> 'run' AND granted_by = {s} AND NOT (kind = 'user' AND member_id = {s})", set: "granted_by = ''"},
	}
}

// subjectTraceKeeps are the rows an erasure counts and leaves.
func subjectTraceKeeps() []subjectTrace {
	return []subjectTrace{
		// Clearing a team's promoter would WIDEN what its subscription's walks
		// may do: with no owner on record they run under nobody's rules
		// (store.TeamDefPromoter.ACLOwnerUnrecorded).
		{family: store.SubjectTraceKeptTeamOwners, table: "teamdef_active", where: "tenant_id = {t} AND {acl_owner:promoter_acl_owner}"},
		{family: store.SubjectTraceKeptDefinitions, table: "schedule_defs", where: "tenant_id = {t} AND ({acl_owner:definition} OR {user_id:definition})"},
		{family: store.SubjectTraceKeptDefinitions, table: "webhook_defs", where: "tenant_id = {t} AND ({acl_owner:definition} OR {user_id:definition})"},
		{family: store.SubjectTraceKeptPlacedBy, table: "credential_defs",
			where: "tenant_id = {t} AND placed_by = {s} AND NOT (scope = 'user' AND scope_id = {s})"},
		{family: store.SubjectTraceKeptMemoryChanges, table: "memory_changes", where: "tenant_id = {t} AND scope = 'user' AND scope_id = {s}"},
		{family: store.SubjectTraceKeptRunsElsewhere, table: "runs",
			where: "tenant_id = {t} AND user_id = {s} AND session_id NOT IN " + subjectSessions},
		{family: store.SubjectTraceKeptSurfacePages, table: "workspace_exposures", where: "tenant_id = {t} AND user_id = {s}"},
		{family: store.SubjectTraceKeptRunWorkspaces, table: "workspaces",
			where: "tenant_id = {t} AND user_id = {s} AND lifetime <> '" + store.WorkspaceLifetimeDurable + "'"},
	}
}

// subjectTraceDeployment are the kept rows of tables that belong to the whole
// deployment and have no tenant. Their counts say something about every tenant,
// so SubjectTraceCount leaves them out and only an admin is given them. This is
// the one list whose conditions name no tenant
// (TestSubjectTraces_EveryConditionNamesTheTenant).
func subjectTraceDeployment() []subjectTrace {
	return []subjectTrace{
		// The sign-in guard watches the deployment's gates. seen_by is a bare
		// subject id, which another tenant may have too.
		{family: store.SubjectTraceKeptAlarmReaders, table: "auth_guard_alarms", where: "seen_by = {s}"},
		// A snapshot holds the whole instance, so every one stored may hold the
		// subject; which do is not asked.
		{family: store.SubjectTraceKeptStoredSnapshots, table: "snapshots", where: "1 = 1"},
	}
}

// bindSubject turns where into a statement's condition and its arguments.
func bindSubject(where, tenantID, subject string) (string, []any, error) {
	var out strings.Builder
	var args []any
	for {
		i := strings.IndexByte(where, '{')
		if i < 0 {
			out.WriteString(where)
			return out.String(), args, nil
		}
		j := strings.IndexByte(where[i:], '}')
		if j < 0 {
			return "", nil, fmt.Errorf("subject trace: unclosed token in %q", where)
		}
		out.WriteString(where[:i])
		token := where[i+1 : i+j]
		where = where[i+j+1:]
		key, column, isJSON := strings.Cut(token, ":")
		prefix, hasPrefix := strings.CutPrefix(token, "s+")
		switch {
		case hasPrefix:
			out.WriteString("?")
			args = append(args, prefix+subject)
		case token == "t":
			out.WriteString("?")
			args = append(args, tenantID)
		case token == "s":
			out.WriteString("?")
			args = append(args, subject)
		case isJSON:
			cond, condArgs, err := jsonNames(column, key, subject)
			if err != nil {
				return "", nil, err
			}
			out.WriteString(cond)
			args = append(args, condArgs...)
		default:
			return "", nil, fmt.Errorf("subject trace: unknown token %q", token)
		}
	}
}

// jsonNames is the condition that the JSON in column names subject under key:
// user_id itself, or acl_owner's subject. It compares text, with and without
// the space postgres prints after a colon: the sqlite column is TEXT and the
// postgres one JSONB or TEXT, and no one JSON function reads both. The writer
// escapes <, > and & and JSONB prints them plain, so both spellings are looked
// for.
func jsonNames(column, key, subject string) (string, []any, error) {
	if key == "acl_owner" {
		key = "subject"
	}
	escaped, err := json.Marshal(subject)
	if err != nil {
		return "", nil, err
	}
	var plain strings.Builder
	enc := json.NewEncoder(&plain)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(subject); err != nil {
		return "", nil, err
	}
	spellings := []string{string(escaped)}
	if p := strings.TrimSuffix(plain.String(), "\n"); p != spellings[0] {
		spellings = append(spellings, p)
	}
	text := "CAST(" + column + " AS TEXT)"
	var conds []string
	var args []any
	for _, quoted := range spellings {
		for _, sep := range []string{":", ": "} {
			conds = append(conds, "replace("+text+", ?, '') <> "+text)
			args = append(args, `"`+key+`"`+sep+quoted)
		}
	}
	return "(" + strings.Join(conds, " OR ") + ")", args, nil
}

// subjectHolderTables are the active pointers that record who promoted the
// version, and the volumes, leftover files and registered agents that record who
// made them, in the same form (DefPromoterArgs). teamdef_active keeps the subject elsewhere,
// as the owner whose rules bind the team's walks, and is reported instead.
var subjectHolderTables = []subjectHolderTable{
	{"a2a_agent_def_active", "promoter"}, {"a2a_server_card_def_active", "promoter"}, {"agent_def_active", "promoter"},
	{"document_source_def_active", "promoter"}, {"hook_def_active", "promoter"}, {"mcp_server_def_active", "promoter"},
	{"memory_backend_def_active", "promoter"}, {"schedule_def_active", "promoter"}, {"skill_def_active", "promoter"},
	{"webhook_def_active", "promoter"},
	{"volume_defs", creatorRole}, {"volume_def_leftovers", creatorRole}, {"dynamic_agents", creatorRole},
}

// creatorRole is the column prefix of whoever made a volume or registered an
// agent.
const creatorRole = "creator"

// subjectHolderTable is a table that holds a person as <role>_subject and
// <role>_class.
type subjectHolderTable struct{ name, role string }

// cleared is what replaces a holder that is the subject.
func (t subjectHolderTable) cleared() (set string, args []any) {
	if t.role == creatorRole {
		// Not recorded, a run's volume too: a run with no recorded caller may
		// purge the volume of a run without one (heldFromCaller), so keeping
		// the class would hand it the files.
		return `creator_subject = NULL, creator_class = NULL`, nil
	}
	return `promoter_subject = CASE WHEN promoter_class = ? THEN '' ELSE NULL END,
		promoter_class = CASE WHEN promoter_class = ? THEN promoter_class ELSE NULL END`,
		[]any{store.DefPromoterRun, store.DefPromoterRun}
}

// subjectHolder is one stored holder value that names the subject, and the
// columns that replace it.
type subjectHolder struct {
	stored string
	set    string
	args   []any
}

// subjectHolders reads the distinct holders in table that name the subject.
// Only rows of the subject's tenant are read, and in them the holder is
// matched by its own tenant: an operator of another tenant with the same id is
// someone else. What the subject promoted in another tenant is that tenant's,
// and an erasure says it did not look there.
//
// Clearing never frees a name. An operator's or a member's promote becomes "not
// recorded", which only an operator may replace; a run's stays a run's with no
// subject, which is a state the guard already reads. A volume or a registered
// agent becomes "not recorded" whoever made it (cleared). A holder that only lists
// the subject among the people it is held to loses that entry.
func subjectHolders(ctx context.Context, q Querier, table subjectHolderTable, tenantID, subject string) ([]subjectHolder, error) {
	col := table.role + "_subject"
	rows, err := q.Query(ctx, `SELECT DISTINCT `+col+` FROM `+table.name+`
		WHERE tenant_id = ? AND `+col+` IS NOT NULL AND `+col+` <> ''`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := func(r authz.SubjectRef) bool { return r.TenantID == tenantID && r.Subject == subject }
	var out []subjectHolder
	for rows.Next() {
		var stored string
		if err := rows.Scan(&stored); err != nil {
			return nil, err
		}
		var ref authz.SubjectRef
		if json.Unmarshal([]byte(stored), &ref) != nil {
			// Unreadable names nobody; the promote guard refuses on it itself.
			continue
		}
		if names(ref) {
			set, args := table.cleared()
			out = append(out, subjectHolder{stored: stored, set: set, args: args})
			continue
		}
		var held []authz.SubjectRef
		for _, h := range ref.HeldTo {
			if !names(h) {
				held = append(held, h)
			}
		}
		if len(held) == len(ref.HeldTo) {
			continue
		}
		// Only held_to: a registered agent's record says more than the subject.
		var rec map[string]any
		if err := json.Unmarshal([]byte(stored), &rec); err != nil {
			return nil, err
		}
		if rec["held_to"] = held; len(held) == 0 {
			delete(rec, "held_to")
		}
		b, err := json.Marshal(rec)
		if err != nil {
			return nil, err
		}
		out = append(out, subjectHolder{stored: stored, set: col + " = ?", args: []any{string(b)}})
	}
	return out, rows.Err()
}

// credentialWriterRow is a stored credential that names the subject as the
// member who wrote it, or set its lend_to, as the holder of its agent.
type credentialWriterRow struct {
	scope, scopeID, name string
	stored, cleared      string
}

// credentialWriterRows reads the tenant's credentials that name the subject.
//
// The name is removed and the writer stays, with an empty subject. With no
// writer at all the row would read as one nobody has to hold the agent for
// (credential.Writer), and a former holder's refused value would be used
// again. Nobody is the member with no subject, so it stays refused.
//
// The definition is parsed here: it is JSONB on one backend and TEXT on the
// other. Every other field is written back as it was, unknown ones included.
func credentialWriterRows(ctx context.Context, q Querier, tenantID, subject string) ([]credentialWriterRow, error) {
	rows, err := q.Query(ctx, `SELECT scope, scope_id, name, `+q.Dialect().JSONText("definition")+`
		FROM credential_defs WHERE tenant_id = ?`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []credentialWriterRow
	for rows.Next() {
		var r credentialWriterRow
		if err := rows.Scan(&r.scope, &r.scopeID, &r.name, &r.stored); err != nil {
			return nil, err
		}
		var def map[string]json.RawMessage
		if json.Unmarshal([]byte(r.stored), &def) != nil {
			continue // unreadable names nobody, and is refused at every use
		}
		found := false
		for _, field := range []string{"written_by", "lent_by"} {
			var by map[string]json.RawMessage
			var ref authz.SubjectRef
			if json.Unmarshal(def[field], &by) != nil || json.Unmarshal(def[field], &ref) != nil ||
				ref.TenantID != tenantID || ref.Subject != subject {
				continue
			}
			by["subject"] = json.RawMessage(`""`)
			if def[field], err = json.Marshal(by); err != nil {
				return nil, err
			}
			found = true
		}
		if !found {
			continue
		}
		b, err := json.Marshal(def)
		if err != nil {
			return nil, err
		}
		r.cleared = string(b)
		out = append(out, r)
	}
	return out, rows.Err()
}

func checkSubjectTraceArgs(subject string) error {
	if subject == "" {
		// "" is what an unattributed row holds: it would match them all.
		return errors.New("subject traces: a subject is required")
	}
	return nil
}

// SubjectTraceCount counts the rows of every family but the deployment-wide
// ones.
func SubjectTraceCount(ctx context.Context, db DB, tenantID, subject string) (map[string]int, error) {
	if err := checkSubjectTraceArgs(subject); err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, f := range append(store.SubjectTraceErasedFamilies(), store.SubjectTraceKeptFamilies()...) {
		out[f] = 0
	}
	if err := countSubjectTraces(ctx, db, append(append(subjectTraceDeletes(), subjectTraceClears()...), subjectTraceKeeps()...),
		tenantID, subject, out); err != nil {
		return nil, err
	}
	for _, table := range subjectHolderTables {
		holders, err := subjectHolders(ctx, db, table, tenantID, subject)
		if err != nil {
			return nil, fmt.Errorf("subject trace count: %s: %w", table.name, err)
		}
		for _, h := range holders {
			var n int
			if err := db.QueryRow(ctx, `SELECT COUNT(*) FROM `+table.name+` WHERE tenant_id = ? AND `+table.role+`_subject = ?`, tenantID, h.stored).Scan(&n); err != nil {
				return nil, fmt.Errorf("subject trace count: %s: %w", table.name, err)
			}
			out[store.SubjectTraceDefinitionHolders] += n
		}
	}
	writers, err := credentialWriterRows(ctx, db, tenantID, subject)
	if err != nil {
		return nil, fmt.Errorf("subject trace count: credential_defs: %w", err)
	}
	out[store.SubjectTraceCredentialWriters] = len(writers)
	return out, nil
}

// SubjectTraceCountDeployment counts the deployment-wide families.
func SubjectTraceCountDeployment(ctx context.Context, db DB, subject string) (map[string]int, error) {
	if err := checkSubjectTraceArgs(subject); err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, f := range store.SubjectTraceDeploymentFamilies() {
		out[f] = 0
	}
	if err := countSubjectTraces(ctx, db, subjectTraceDeployment(), "", subject, out); err != nil {
		return nil, err
	}
	return out, nil
}

// countSubjectTraces adds the rows of each entry to its family in out.
func countSubjectTraces(ctx context.Context, q Querier, traces []subjectTrace, tenantID, subject string, out map[string]int) error {
	for _, t := range traces {
		where, args, err := bindSubject(t.where, tenantID, subject)
		if err != nil {
			return err
		}
		var n int
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM `+t.table+` WHERE `+where, args...).Scan(&n); err != nil {
			return fmt.Errorf("subject trace count: %s: %w", t.table, err)
		}
		out[t.family] += n
	}
	return nil
}

// SubjectTraceErase deletes and clears, one transaction per table. The clear of
// channel_messages has no index to use and reads the tenant's messages, so one
// transaction for all would hold SQLite's only writer for the whole list. The
// steps do not depend on each other, and each finds only what is left.
func SubjectTraceErase(ctx context.Context, db DB, tenantID, subject string) (map[string]int, error) {
	if err := checkSubjectTraceArgs(subject); err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, f := range store.SubjectTraceErasedFamilies() {
		out[f] = 0
	}
	var errs []error
	step := func(family, table string, fn func(tx Querier) (int, error)) {
		var n int
		err := db.InTx(ctx, func(tx Querier) (err error) {
			n, err = fn(tx)
			return err
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("subject trace erase: %s: %w", table, err))
			return
		}
		out[family] += n
	}
	for _, t := range append(subjectTraceDeletes(), subjectTraceClears()...) {
		step(t.family, t.table, func(tx Querier) (int, error) {
			where, args, err := bindSubject(t.where, tenantID, subject)
			if err != nil {
				return 0, err
			}
			stmt := `DELETE FROM ` + t.table + ` WHERE ` + where
			if t.set != "" {
				stmt = `UPDATE ` + t.table + ` SET ` + t.set + ` WHERE ` + where
			}
			n, err := tx.Exec(ctx, stmt, args...)
			return int(n), err
		})
	}
	for _, table := range subjectHolderTables {
		step(store.SubjectTraceDefinitionHolders, table.name, func(tx Querier) (int, error) {
			holders, err := subjectHolders(ctx, tx, table, tenantID, subject)
			if err != nil {
				return 0, err
			}
			total := 0
			for _, h := range holders {
				n, err := tx.Exec(ctx, `UPDATE `+table.name+` SET `+h.set+` WHERE tenant_id = ? AND `+table.role+`_subject = ?`,
					append(append([]any{}, h.args...), tenantID, h.stored)...)
				if err != nil {
					return 0, err
				}
				total += int(n)
			}
			return total, nil
		})
	}
	step(store.SubjectTraceCredentialWriters, "credential_defs", func(tx Querier) (int, error) {
		writers, err := credentialWriterRows(ctx, tx, tenantID, subject)
		if err != nil {
			return 0, err
		}
		arg, total := tx.Dialect().JSONArg(), 0
		for _, w := range writers {
			// Only over what was read: a value stored meanwhile is not undone.
			// updated_at stays, since the credential did not change.
			n, err := tx.Exec(ctx, `UPDATE credential_defs SET definition = `+arg+`
				WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND name = ? AND definition = `+arg,
				w.cleared, tenantID, w.scope, w.scopeID, w.name, w.stored)
			if err != nil {
				return 0, err
			}
			total += int(n)
		}
		return total, nil
	})
	return out, errors.Join(errs...)
}
