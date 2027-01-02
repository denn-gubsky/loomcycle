package erasure_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// The erasure census. Every column of the store whose name says it can hold a
// person's id or name has a decision here, and so has every such column of the
// document plane. A new column with no decision fails the test, so whoever adds
// it says what an erasure does with it; an entry for a column that is gone
// fails too.
//
// What it catches is by column name. A person named inside a JSON document, a
// message body or a free text is not seen by it.

type fate string

const (
	erased  fate = "erased"  // the row goes
	cleared fate = "cleared" // the row stays, the name goes
	kept    fate = "kept"    // the row and the name stay, and Retained says so
	noName  fate = "noname"  // the column does not name a person
)

// decision is what an erasure does with one column. For erased and cleared,
// key is the plane in Deleted; for kept, the key in Retained; for noName, what
// the column holds. seed, when set, makes TestCensus_TheErasureDoesWhatTheCensusSays
// write a row through it: the other columns the plane's predicate reads.
type decision struct {
	fate fate
	key  string
	seed map[string]any
}

var (
	plain     = map[string]any{}
	userScope = map[string]any{"scope": "user"}
	signIn    = func(family string) decision { return decision{erased, family, nil} }
	author    = decision{cleared, store.SubjectTraceConfigAuthors, plain}
	holder    = decision{cleared, store.SubjectTraceDefinitionHolders, map[string]any{"promoter_class": "member"}}
	creator   = decision{cleared, store.SubjectTraceDefinitionHolders, map[string]any{"creator_class": "member"}}
	usage     = decision{kept, "usage_ledger", nil}
	audit     = decision{kept, "audit_chain", nil}
	kind      = decision{noName, "a kind, a class or a state", nil}
	replica   = decision{noName, "a replica or a worker", nil}
	guard     = decision{noName, "a keyed hash, an address hash or a gate name", nil}
)

var storeCensus = map[string]decision{
	"agent_defs.code_author_class":                kind,
	"hook_defs.code_author_class":                 kind,
	"teamdefs.code_author_class":                  kind,
	"a2a_agent_def_active.promoter_subject":       holder,
	"a2a_server_card_def_active.promoter_subject": holder,
	"agent_def_active.promoter_subject":           holder,
	"document_source_def_active.promoter_subject": holder,
	"hook_def_active.promoter_subject":            holder,
	"mcp_server_def_active.promoter_subject":      holder,
	"memory_backend_def_active.promoter_subject":  holder,
	"schedule_def_active.promoter_subject":        holder,
	"skill_def_active.promoter_subject":           holder,
	"webhook_def_active.promoter_subject":         holder,
	"volume_defs.creator_subject":                 creator,
	"volume_def_leftovers.creator_subject":        creator,
	"dynamic_agents.creator_subject":              creator,
	"teamdef_active.promoter_acl_owner":           {kept, store.SubjectTraceKeptTeamOwners, plain},

	"acl_bindings.subject_kind": kind,
	"acl_bindings.subject_id":   {erased, "acl_bindings", map[string]any{"subject_kind": "user"}},
	"acl_bindings.created_by":   author,
	"acl_defs.created_by":       author,

	"audit_events.actor":   audit,
	"audit_events.subject": audit,

	"auth_guard_alarms.source":       guard,
	"auth_guard_alarms.target":       guard,
	"auth_guard_alarms.account":      guard,
	"auth_guard_alarms.seen_by":      {kept, store.SubjectTraceKeptAlarmReaders, plain},
	"auth_guard_attacks.target":      guard,
	"auth_guard_guesses.source":      guard,
	"auth_guard_guesses.target":      guard,
	"auth_guard_sources.source":      guard,
	"auth_guard_sources.target":      guard,
	"auth_invites.subject":           signIn(store.AuthFamilyInvites),
	"auth_invites.login":             signIn(store.AuthFamilyInvites),
	"auth_invites.email":             signIn(store.AuthFamilyInvites),
	"auth_invites.created_by":        author,
	"auth_login_states.link_subject": signIn(store.AuthFamilyLinkLogins),
	"auth_invites.redeemed_subject":  {erased, store.AuthFamilyInvites, plain},
	"auth_removals.subject":          {kept, "auth_removal_record", plain},
	"auth_removals.created_by":       author,
	"auth_resets.subject":            {erased, store.AuthFamilyResets, plain},
	"auth_resets.created_by":         author,

	"channel_cursors.scope_id":              {erased, store.SubjectTraceChannelCursors, userScope},
	"channel_hook_state.scope_id":           {erased, store.SubjectTraceChannelHookState, userScope},
	"channel_hook_state.lease_owner":        replica,
	"channel_messages.scope_id":             {erased, store.SubjectTraceChannelMessages, userScope},
	"channel_messages.published_by_user_id": {cleared, store.SubjectTraceChannelPublisher, map[string]any{"scope": "global"}},
	"channel_messages.origin":               {cleared, store.SubjectTraceChannelPublisher, map[string]any{"scope": "global"}},
	"channel_cursors.subscriber":            {noName, "a run that listens for itself, or empty for the shared cursor", nil},
	"auth_invites.invite_id":                {noName, "the invite's id", nil},
	"gate_invitations.note":                 {kept, "written_text", nil},
	"guest_memberships.note":                {kept, "written_text", nil},
	"memory.origin":                         kind,
	"memory_pending.origin":                 kind,
	"memory_prev.origin":                    kind,
	"operator_token_defs.rotated_from":      {noName, "the id of the token it replaced", nil},
	"token_usage.origin":                    kind,
	"usage_archive.origin":                  kind,
	"channels.publisher":                    {noName, "who may publish: system or an agent", nil},

	"client_defs.created_by":                {cleared, store.SubjectTraceConfigAuthors, map[string]any{"created_by_tenant": "acme", "tenant_id": "acme", "name": "app"}},
	"client_secrets.created_by":             {cleared, store.SubjectTraceConfigAuthors, map[string]any{"client_id": "app"}},
	"credential_defs.scope_id":              {erased, "credentials", userScope},
	"credential_defs.placed_by":             {kept, store.SubjectTraceKeptPlacedBy, map[string]any{"scope": "user", "scope_id": "carol"}},
	"device_authorizations.user_code_hash":  guard,
	"device_authorizations.decided_subject": signIn(store.AuthFamilyDeviceLogins),
	"dirents.scope_id":                      {erased, "path_entries", nil},
	"egress_route_defs.created_by":          author,
	"evaluations.run_id":                    {erased, store.SubjectTraceEvaluations, nil},
	"file_provenance.source":                kind,
	"file_provenance.uploaded_by":           {cleared, "file_provenance_names", plain},
	"file_provenance.written_by":            {cleared, "file_provenance_names", plain},
	"file_provenance.generated_by":          {cleared, "file_provenance_names", nil},
	"font_def_active.promoted_by":           author,
	"font_defs.created_by":                  author,
	"gate_invitations.email_norm":           signIn(store.AuthFamilyGateInvitations),
	"gate_invitations.subject":              {erased, store.AuthFamilyGateInvitations, plain},
	"gate_invitations.created_by":           author,
	"gate_invitations.used_subject":         author,
	"guest_memberships.subject":             signIn(store.AuthFamilyGuestMembership),
	"guest_memberships.home_subject":        {kept, "other_tenants", nil},
	"guest_memberships.created_by":          author,
	"interrupts.resolved_by":                {noName, "the way it was answered: webui, mcp, api, timeout", nil},
	"interrupts.user_id":                    {erased, "interrupts", nil},
	"memory.scope_id":                       {erased, "memory_rows", nil},
	"memory_changes.scope_id":               {kept, store.SubjectTraceKeptMemoryChanges, userScope},
	"memory_cursors.scope_id":               {erased, "memory_rows", nil},
	"memory_cursors.leased_by":              replica,
	"memory_pending.scope_id":               {erased, "memory_rows", nil},
	"memory_prev.scope_id":                  {erased, "memory_rows", nil},
	"model_config_policies.updated_by":      author,
	"model_config_revisions.created_by":     author,
	"oauth_codes.subject":                   signIn(store.AuthFamilyAppCodes),
	"oauth_refresh_families.subject":        signIn(store.AuthFamilyAppFamilies),
	"operator_token_defs.subject":           {kept, "operator_token_rows", nil},

	"outbound_webhook_def_active.scope_id":    {erased, store.SubjectTraceOutboundWebhooks, userScope},
	"outbound_webhook_def_active.promoted_by": {cleared, store.SubjectTraceConfigAuthors, map[string]any{"scope": "tenant"}},
	"outbound_webhook_defs.scope_id":          {erased, store.SubjectTraceOutboundWebhooks, userScope},
	"outbound_webhook_defs.created_by":        {cleared, store.SubjectTraceConfigAuthors, map[string]any{"scope": "tenant"}},
	"outbound_webhook_deliveries.user_id":     {erased, "outbound_webhook_deliveries", plain},
	"outbound_webhook_deliveries.scope_id":    {erased, "outbound_webhook_deliveries", nil},

	// An unlinked account: whom it was unlinked from, and its id at the gate.
	"user_identity_unlinks.subject":          signIn(store.AuthFamilyUnlinkedAccounts),
	"user_identity_unlinks.external_subject": signIn(store.AuthFamilyUnlinkedAccounts),
	"user_identity_unlinks.by_operator":      kind,
	"user_identity_unlinks.landed_by":        kind,
	"user_identities.landed_by":              kind,

	"retention_overrides.set_by":           author,
	"run_verdicts.ruled_by":                {cleared, store.SubjectTraceReviewVerdicts, map[string]any{"ruled_by_tenant": "acme"}},
	"runs.user_id":                         {erased, "chats", nil},
	"runs.user_tier":                       kind,
	"runs.credential_scope_id":             {erased, "chats", nil},
	"runs.credentials_no_user_scope":       kind,
	"runs.user_slot":                       kind,
	"schedule_active_runs.claimed_by":      replica,
	"schedule_run_state.claimed_by":        replica,
	"scim_group_members.subject":           signIn(store.AuthFamilySCIMMemberships),
	"scim_groups.display_name":             {noName, "a group's name", nil},
	"scim_users.subject":                   signIn(store.AuthFamilySCIMUsers),
	"scim_users.user_name":                 signIn(store.AuthFamilySCIMUsers),
	"scim_users.user_name_key":             signIn(store.AuthFamilySCIMUsers),
	"session_embeddings.user_id":           {erased, store.SubjectTraceChatIndex, nil},
	"sessions.user_id":                     {erased, "chats", nil},
	"team_webhook_arms.user_id":            {erased, store.SubjectTraceWebhookArms, plain},
	"tenant_auth_policies.updated_by":      author,
	"tenant_telemetry_policies.updated_by": author,
	"token_limits.scope_id":                {erased, "token_limits", userScope},
	"token_limits.updated_by":              {cleared, store.SubjectTraceConfigAuthors, map[string]any{"scope": "tenant"}},
	"token_usage.user_id":                  usage,
	"token_usage.credential_scope_id":      usage,
	"token_usage.user_tier":                kind,
	"walk_groups.updated_by":               author,
	"usage_archive.user_id":                usage,
	"usage_archive.user_tier":              kind,
	"usage_carry.user_id":                  {erased, "usage_carry", plain},
	"ui_sessions.subject":                  signIn(store.AuthFamilySessions),
	"user_credentials.subject":             signIn(store.AuthFamilyPasswords),
	"user_deletions.subject":               {kept, "user_deletions", plain},
	"user_group_members.member_id":         {erased, "acl_memberships", nil},
	"user_group_members.added_by":          author,
	"user_groups.created_by":               author,
	"user_identities.subject":              {erased, store.AuthFamilyIdentities, plain},
	"user_identities.external_subject":     signIn(store.AuthFamilyIdentities),
	"user_identities.email":                signIn(store.AuthFamilyIdentities),
	"user_identities.email_verified":       kind,
	"user_identities.last_login_at":        signIn(store.AuthFamilyIdentities),
	"user_passkeys.subject":                signIn(store.AuthFamilyPasskeys),
	"user_passkeys.user_handle":            signIn(store.AuthFamilyPasskeys),
	"user_recovery_codes.subject":          signIn(store.AuthFamilyRecoveryCodes),
	"user_totp.subject":                    signIn(store.AuthFamilyTOTP),
	"users.subject":                        {kept, "account_tombstone", nil},
	"users.display_name":                   {cleared, store.AuthFamilyAccount, nil},
	"users.created_by":                     author,
	"webauthn_ceremonies.subject":          signIn(store.AuthFamilyPasskeyCeremony),

	"workspace_exposure_members.member_id":  {erased, "workspace_surface_members", nil},
	"workspace_exposure_members.granted_by": {cleared, store.SubjectTraceConfigAuthors, map[string]any{"granted_by_kind": "user", "kind": "user"}},
	"workspace_exposure_presence.subject":   {erased, "workspace_surface_presence", nil},
	"workspace_exposures.user_id":           {kept, store.SubjectTraceKeptSurfacePages, plain},
	"workspace_exposures.feed_lease_holder": replica,
	"workspace_exposures.owner_state":       kind,
	"workspace_templates.scope_id":          {erased, "workspace_templates", nil},
	"workspace_templates.author_user":       {kept, "workspace_templates_tenant", nil},
	"workspaces.user_id":                    {kept, store.SubjectTraceKeptRunWorkspaces, map[string]any{"lifetime": "ephemeral", "state": "ready"}},
	"workspaces.owner_kind":                 kind,
}

// storeNoColumn is what holds a person's data with no column that names one.
var storeNoColumn = map[string]decision{
	"snapshots.json_content":     {kept, store.SubjectTraceKeptStoredSnapshots, nil},
	"credential_defs.definition": {cleared, store.SubjectTraceCredentialWriters, nil},
	"schedule_defs.definition":   {kept, store.SubjectTraceKeptDefinitions, nil},
	"webhook_defs.definition":    {kept, store.SubjectTraceKeptDefinitions, nil},
	"memory_pending.payload":     {erased, store.SubjectTraceMemoryQueue, nil},
	"events.payload":             {erased, "chats", nil},
}

// personColumn is a column name that can hold a person's id or name. Names
// ending in _agent_id and _run_id are an agent's and a run's.
var personColumn = regexp.MustCompile(`subject|user|account|login|email|author|actor|principal|holder|owner|publisher|` +
	`approv|review|assign|recipient|participant|subscriber|request(er|ed_from)|invite|guest|sender|editor|writer|reader|creator|` +
	`promoter|person|claimant|behalf|origin|_by$|_for$|_from$|_as$|^set_by$|^scope_id$|^member_id$|credential_scope_id|` +
	`^display_name$|^source$|^target$|^note$`)

var notPersonColumn = regexp.MustCompile(`_agent_id$|_run_id$|_run$|_authored$|authority|^(promoter|creator)_(class|isolated|operator_key_restricted)$`)

func namesAPerson(column string) bool {
	return personColumn.MatchString(column) && !notPersonColumn.MatchString(column)
}

type column struct {
	name, typ string
	notNull   bool
	hasDef    bool
}

// openCensusStore opens a store on a file and a second handle on that file.
func openCensusStore(t *testing.T) (teststore.Store, *sql.DB, map[string][]column) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "census.db")
	st, err := teststore.SQLite(t, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := db.Query(`SELECT m.name, c.name, c.type, c."notnull", c.dflt_value IS NOT NULL
		FROM sqlite_master m JOIN pragma_table_info(m.name) c WHERE m.type = 'table' ORDER BY m.name, c.cid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	tables := map[string][]column{}
	for rows.Next() {
		var table string
		var c column
		if err := rows.Scan(&table, &c.name, &c.typ, &c.notNull, &c.hasDef); err != nil {
			t.Fatal(err)
		}
		tables[table] = append(tables[table], c)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return st, db, tables
}

func TestCensus_EveryStoreColumnThatNamesAPersonHasADecision(t *testing.T) {
	_, _, tables := openCensusStore(t)
	have := map[string]bool{}
	found := 0
	for table, cols := range tables {
		for _, c := range cols {
			key := table + "." + c.name
			have[key] = true
			if !namesAPerson(c.name) {
				continue
			}
			found++
			if _, ok := storeCensus[key]; !ok {
				t.Errorf("%s can name a person and has no decision: say in storeCensus whether an erasure deletes the row, "+
					"clears the name or reports it, and make the erasure do so", key)
			}
		}
	}
	if found < 120 {
		t.Errorf("the scan found %d columns that can name a person; it has stopped looking", found)
	}
	for _, m := range []map[string]decision{storeCensus, storeNoColumn} {
		for key := range m {
			if !have[key] {
				t.Errorf("%s has a decision and the store has no such column", key)
			}
		}
	}
}

// documentCensus is the document plane's part, by table and column. The plane is
// created by internal/tools/builtin, one database per scope, so its columns are
// read from that package's source.
var documentCensus = map[string]decision{
	"chunk_annotations.written_by":         {cleared, "document_actor_names", nil},
	"chunk_assets.generated_by":            {cleared, "document_picture_requests", nil},
	"chunk_edges.actor":                    {cleared, "document_actor_names", nil},
	"chunk_edges.ruled_by":                 {cleared, "document_actor_names", nil},
	"chunk_edges.judged_by":                {noName, "operator or an agent's name", nil},
	"chunk_memory_meta.judged_by":          {noName, "operator or an agent's name", nil},
	"chunk_memory_meta.subject":            {noName, "what a fact is about, by its key in the knowledge base; a principal's binding is in subject_bindings", nil},
	"chunk_memory_meta.origin":             kind,
	"document_releases.note":               {kept, "written_text", nil},
	"chunk_revisions.actor":                {cleared, "document_actor_names", nil},
	"chunks.deleted_by":                    {cleared, "document_actor_names", nil},
	"document_leases.owner":                {cleared, "document_actor_names", nil},
	"document_releases.actor":              {cleared, "document_actor_names", nil},
	"document_renders.actor":               {cleared, "document_render_actors", nil},
	"document_sync_bindings.subject":       {cleared, "document_sync_binding_subjects", nil},
	"document_sync_bindings.subject_class": {cleared, "document_sync_binding_subjects", nil},
	"document_sync_bindings.subject_token": {cleared, "document_sync_binding_subjects", nil},
	"document_sync_folders.subject":        {cleared, "document_sync_binding_subjects", nil},
	"document_sync_folders.subject_class":  {cleared, "document_sync_binding_subjects", nil},
	"document_sync_folders.subject_token":  {cleared, "document_sync_binding_subjects", nil},
	"documents.deleted_by":                 {cleared, "document_actor_names", nil},
	"measure_points.subject_id":            {noName, "the chunk a measure is of", nil},
	"measure_point_terms.subject_id":       {noName, "the chunk a measure is of", nil},
	"ontology_releases.actor":              {cleared, "document_actor_names", nil},
	"statement_rulings.actor":              {cleared, "document_actor_names", nil},
	"statement_rulings.ruled_by":           {cleared, "document_actor_names", nil},
	"statement_rulings.reverted_by":        {noName, "the id of the ruling that reverted it", nil},
}

// computedColumns are the ALTER statements whose table or column is a Go value,
// by file and statement, with the text columns they add. A new one fails the
// test until it is listed.
var computedColumns = map[string][]string{
	"document_asset_file.go ALTER TABLE chunk_assets ADD COLUMN `+col+` TEXT":             {"chunk_assets.generated", "chunk_assets.generated_input", "chunk_assets.generated_by"},
	"document_deleted.go ALTER TABLE `+c.table+` ADD COLUMN `+c.col+` `+c.typ":            {"documents.deleted_by", "chunks.deleted_by"},
	"document_editions.go ALTER TABLE chunks ADD COLUMN `+col+` TEXT":                     {"chunks.anchor", "chunks.stable_id"},
	"document_ontology_content.go ALTER TABLE `+table+` ADD COLUMN ontology_content TEXT": nil,
	"document_sync_git_images.go ALTER TABLE `+table+` ADD COLUMN images TEXT":            nil,
	"document.go ALTER TABLE chunk_memory_meta ADD COLUMN `+col+` BIGINT":                 nil,
	"document.go ALTER TABLE chunks ADD COLUMN `+col+` BIGINT":                            nil,
}

var (
	goConst      = regexp.MustCompile("(\\w+)\\s*=\\s*`([^`]*)`")
	constInDDL   = regexp.MustCompile("` \\+ (\\w+) \\+ `")
	createTable  = regexp.MustCompile(`CREATE TABLE (?:IF NOT EXISTS )?(\w+) \(`)
	ddlColumn    = regexp.MustCompile(`(?:^|,)\s*(\w+)\s+(?:TEXT|JSONB)\b`)
	alterColumn  = regexp.MustCompile("ALTER TABLE (\\w+) ADD COLUMN (\\w+) (\\w+)")
	computedStmt = regexp.MustCompile("ALTER TABLE [^\n]* ADD COLUMN [^\n]*")
)

// documentColumns reads the text columns the package declares, as table.column.
func documentColumns(t *testing.T) map[string]bool {
	t.Helper()
	files, err := filepath.Glob("../tools/builtin/*.go")
	if err != nil {
		t.Fatal(err)
	}
	src, consts := map[string]string{}, map[string]string{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src[filepath.Base(f)] = string(b)
		for _, m := range goConst.FindAllStringSubmatch(string(b), -1) {
			consts[m[1]] = m[2]
		}
	}
	out, computed := map[string]bool{}, map[string]bool{}
	for file, text := range src {
		text = constInDDL.ReplaceAllStringFunc(text, func(s string) string {
			if v, ok := consts[constInDDL.FindStringSubmatch(s)[1]]; ok {
				return v
			}
			return s
		})
		for _, loc := range createTable.FindAllStringSubmatchIndex(text, -1) {
			table, depth, end := text[loc[2]:loc[3]], 1, loc[1]
			for ; end < len(text) && depth > 0; end++ {
				switch text[end] {
				case '(':
					depth++
				case ')':
					depth--
				}
			}
			// The rebuild of chunk_edges makes it under this name.
			table = strings.TrimSuffix(table, "_statements")
			for _, m := range ddlColumn.FindAllStringSubmatch(text[loc[1]:end], -1) {
				out[table+"."+m[1]] = true
			}
		}
		for _, stmt := range computedStmt.FindAllString(text, -1) {
			if m := alterColumn.FindStringSubmatch(stmt); m != nil {
				if m[3] == "TEXT" || m[3] == "JSONB" {
					out[m[1]+"."+m[2]] = true
				}
				continue
			}
			found := false
			for known, columns := range computedColumns {
				knownFile, knownStmt, _ := strings.Cut(known, " ")
				if knownFile != file || !strings.HasPrefix(stmt, knownStmt) {
					continue
				}
				found, computed[known] = true, true
				for _, c := range columns {
					if _, column, _ := strings.Cut(c, "."); !strings.Contains(text, `"`+column+`"`) {
						t.Errorf("%s: computedColumns says %q adds %s, which the file does not name", file, knownStmt, c)
					}
					out[c] = true
				}
			}
			if !found && strings.Contains(stmt, "`+") {
				t.Errorf("%s: %s: list the text columns this adds in computedColumns", file, stmt)
			}
		}
	}
	for known := range computedColumns {
		if !computed[known] {
			t.Errorf("computedColumns: no statement %q is left", known)
		}
	}
	return out
}

func TestCensus_EveryDocumentColumnThatNamesAPersonHasADecision(t *testing.T) {
	columns := documentColumns(t)
	// Tables as they are declared: in one literal, with a shared constant, by an
	// ALTER of its own and by one over a list.
	for _, c := range []string{"documents.title", "chunk_edges.actor", "chunk_edges.ruled_by", "chunks.deleted_by", "measure_points.subject_id"} {
		if !columns[c] {
			t.Errorf("the scan does not find %s; it has stopped looking", c)
		}
	}
	for c := range columns {
		_, name, _ := strings.Cut(c, ".")
		if _, ok := documentCensus[c]; !ok && namesAPerson(name) && name != "source" {
			t.Errorf("%s can name a person and has no decision: say in documentCensus whether an erasure clears it or reports it, "+
				"and make the erasure do so", c)
		}
	}
	clears, err := erasure.DocumentPlaneClears()
	if err != nil {
		t.Fatal(err)
	}
	for c, d := range documentCensus {
		if !columns[c] {
			t.Errorf("%s has a decision and no such column is declared", c)
		}
		if (d.fate == cleared) != clears[c] {
			t.Errorf("%s: the census says %s, and an erasure's statement clears it: %v", c, d.fate, clears[c])
		}
	}
}

// A new column is caught by its name, so the names have to be the ones people
// give a column that holds a person.
func TestCensus_TheNamePatternKnowsHowAPersonIsNamed(t *testing.T) {
	for _, name := range []string{"subject", "user_id", "created_by", "approver", "reviewer", "assignee", "recipient", "participant",
		"subscriber", "created_for", "requested_from", "origin", "sender", "editor", "invitee", "on_behalf_of", "acting_as", "claimant"} {
		if !namesAPerson(name) {
			t.Errorf("a column called %q would be added without a decision", name)
		}
	}
	for _, name := range []string{"payload", "created_at", "run_id", "def_id", "created_by_agent_id", "content_sha256"} {
		if namesAPerson(name) {
			t.Errorf("%q does not name a person", name)
		}
	}
}

// censusRow is one row written through one column of the census.
type censusRow struct {
	table, column string
	d             decision
	rowid         int64
}

// nameIn is how column holds subject.
func nameIn(column, subject string) string {
	if column == "origin" {
		return "surface_agent:" + subject
	}
	if column == "promoter_subject" || column == "creator_subject" || column == "promoter_acl_owner" {
		return fmt.Sprintf(`{"tenant_id":"acme","subject":%q,"class":"member"}`, subject)
	}
	return subject
}

// seedCensusRow inserts a row of table naming subject in column. Every other
// column without a default gets a value of its own, so two rows never collide.
func seedCensusRow(t *testing.T, db *sql.DB, cols []column, table, col, subject string, with map[string]any, n int) int64 {
	t.Helper()
	vals := map[string]any{}
	for _, c := range cols {
		if c.notNull && !c.hasDef || strings.HasSuffix(c.name, "_id") || c.name == "name" {
			if strings.HasPrefix(strings.ToUpper(c.typ), "TEXT") {
				vals[c.name] = fmt.Sprintf("x%d", n)
			} else {
				vals[c.name] = n
			}
		}
		if c.name == "tenant_id" {
			vals["tenant_id"] = "acme"
		}
	}
	for k, v := range with {
		vals[k] = v
	}
	vals[col] = nameIn(col, subject)
	var names, marks []string
	var args []any
	for k, v := range vals {
		names, marks, args = append(names, `"`+k+`"`), append(marks, "?"), append(args, v)
	}
	res, err := db.Exec(`INSERT INTO `+table+` (`+strings.Join(names, ", ")+`) VALUES (`+strings.Join(marks, ", ")+`)`, args...)
	if err != nil {
		t.Fatalf("seed %s.%s: %v", table, col, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// The census is not only a list: one row is written through each column it can
// seed, for the subject and for somebody else, and after one erasure the
// subject's row is gone, nameless or named in Retained as the census says, and
// the other person's is untouched. The dry run before it counts the same.
func TestCensus_TheErasureDoesWhatTheCensusSays(t *testing.T) {
	st, db, tables := openCensusStore(t)
	keys := make([]string, 0, len(storeCensus))
	for k := range storeCensus {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// A verdict is cleared on a run of the tenant that is not the subject's.
	sess, err := st.CreateSession(context.Background(), "acme", "chat", "carol")
	if err != nil {
		t.Fatal(err)
	}
	reviewed, err := st.CreateRun(context.Background(), sess.ID, store.RunIdentity{AgentID: "a_reviewed", UserID: "carol", TenantID: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	var mine, others, elsewhere []censusRow
	hasTenant := func(table string) bool {
		return slices.ContainsFunc(tables[table], func(c column) bool { return c.name == "tenant_id" })
	}
	for i, key := range keys {
		d := storeCensus[key]
		if d.seed == nil {
			continue
		}
		table, col, _ := strings.Cut(key, ".")
		with := map[string]any{}
		for k, v := range d.seed {
			with[k] = v
		}
		if table == "run_verdicts" {
			with["run_id"] = reviewed.ID
		}
		mine = append(mine, censusRow{table, col, d, seedCensusRow(t, db, tables[table], table, col, "alice", with, 3*i+3)})
		if table == "client_defs" {
			with["name"], with["def_id"] = "app2", "app2"
		}
		if table == "model_config_policies" || table == "tenant_auth_policies" || table == "tenant_telemetry_policies" {
			with["tenant_id"] = "globex" // one row per tenant
		}
		others = append(others, censusRow{table, col, d, seedCensusRow(t, db, tables[table], table, col, "bob", with, 3*i+4)})
		// alice's name in another tenant's row, her own promotions included.
		if hasTenant(table) || table == "client_secrets" {
			with["tenant_id"] = "initech"
			switch table {
			case "client_defs":
				with["name"], with["def_id"] = "app3", "app3"
			case "client_secrets":
				delete(with, "tenant_id")
				with["client_id"] = "app3"
			}
			elsewhere = append(elsewhere, censusRow{table, col, d, seedCensusRow(t, db, tables[table], table, col, "alice", with, 3*i+5)})
		}
	}
	if len(mine) < 45 {
		t.Fatalf("only %d columns are seeded", len(mine))
	}
	ctx := context.Background()
	s := &erasure.Service{Store: st}
	dry, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: true})
	if err != nil || len(dry.Errors) > 0 {
		t.Fatalf("dry run: %v %v", err, dry.Errors)
	}
	value := func(r censusRow) (string, bool) {
		var v sql.NullString
		switch err := db.QueryRow(`SELECT "`+r.column+`" FROM `+r.table+` WHERE rowid = ?`, r.rowid).Scan(&v); err {
		case nil:
			return v.String, true
		case sql.ErrNoRows:
			return "", false
		default:
			t.Fatalf("%s.%s: %v", r.table, r.column, err)
			return "", false
		}
	}
	for _, r := range mine {
		if v, ok := value(r); !ok || v != nameIn(r.column, "alice") {
			t.Fatalf("%s.%s after a dry run = %q, %v; want it unchanged", r.table, r.column, v, ok)
		}
	}
	res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"})
	if err != nil || len(res.Errors) > 0 {
		t.Fatalf("erasure: %v %v", err, res.Errors)
	}
	for _, r := range mine {
		v, ok := value(r)
		name := r.table + "." + r.column
		switch r.d.fate {
		case erased:
			if ok {
				t.Errorf("%s: the subject's row survived the erasure", name)
			}
		case cleared:
			if !ok || strings.Contains(v, "alice") {
				t.Errorf("%s = %q, %v; want the row kept without the subject's name", name, v, ok)
			}
		case kept:
			if !ok || !strings.Contains(v, "alice") {
				t.Errorf("%s = %q, %v; the census says it is kept", name, v, ok)
			}
			if res.Retained[r.d.key] == "" {
				t.Errorf("%s is kept and Retained[%q] does not say so", name, r.d.key)
			}
		}
		if (r.d.fate == erased || r.d.fate == cleared) && res.Deleted[r.d.key] == 0 {
			t.Errorf("%s: Deleted[%q] = 0", name, r.d.key)
		}
	}
	for _, r := range others {
		if v, ok := value(r); !ok || v != nameIn(r.column, "bob") {
			t.Errorf("%s.%s of another person = %q, %v; want it untouched", r.table, r.column, v, ok)
		}
	}
	for _, r := range elsewhere {
		if v, ok := value(r); !ok || v != nameIn(r.column, "alice") {
			t.Errorf("%s.%s in another tenant = %q, %v; want it untouched", r.table, r.column, v, ok)
		}
	}
	for plane, n := range res.Deleted {
		if dry.Deleted[plane] != n {
			t.Errorf("%s: the dry run counts %d and the erasure did %d", plane, dry.Deleted[plane], n)
		}
	}
	for key := range res.Retained {
		if dry.Retained[key] == "" {
			t.Errorf("the dry run does not say %q is kept", key)
		}
	}
}
