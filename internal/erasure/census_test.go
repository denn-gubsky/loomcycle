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
	"github.com/denn-gubsky/loomcycle/internal/store/sqlite"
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
	usage     = decision{kept, "usage_ledger", nil}
	audit     = decision{kept, "audit_chain", nil}
	kind      = decision{noName, "a kind, a class or a state", nil}
	replica   = decision{noName, "a replica or a worker", nil}
	guard     = decision{noName, "a keyed hash, an address hash or a gate name", nil}
)

var storeCensus = map[string]decision{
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

	"retention_overrides.set_by":           author,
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
	"snapshots.json_content":   {kept, store.SubjectTraceKeptStoredSnapshots, nil},
	"schedule_defs.definition": {kept, store.SubjectTraceKeptDefinitions, nil},
	"webhook_defs.definition":  {kept, store.SubjectTraceKeptDefinitions, nil},
	"memory_pending.payload":   {erased, store.SubjectTraceMemoryQueue, nil},
	"events.payload":           {erased, "chats", nil},
}

// personColumn is a column name that can hold a person's id or name. Names
// ending in _agent_id and _run_id are an agent's and a run's.
var personColumn = regexp.MustCompile(`subject|user|account|login|email|author|actor|principal|holder|owner|publisher|_by$|^set_by$|^scope_id$|^member_id$|credential_scope_id|^display_name$|^source$|^target$`)

var notPersonColumn = regexp.MustCompile(`_agent_id$|_run_id$|_run$|_authored$|authority`)

func namesAPerson(column string) bool {
	return personColumn.MatchString(column) && !notPersonColumn.MatchString(column)
}

type column struct {
	name, typ string
	notNull   bool
	hasDef    bool
}

// openCensusStore opens a store on a file and a second handle on that file.
func openCensusStore(t *testing.T) (*sqlite.Store, *sql.DB, map[string][]column) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "census.db")
	st, err := sqlite.Open(path)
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

// documentCensus is the document plane's part, by the source file that declares
// the column and its name: the plane is created by internal/tools/builtin, one
// database per scope.
var documentCensus = map[string]decision{
	"document.go actor":                         {cleared, "document_actor_names", nil},
	"document.go judged_by":                     {noName, "operator or an agent's name", nil},
	"document.go subject":                       {noName, "what a fact is about, by its key in the knowledge base; a principal's binding is in subject_bindings", nil},
	"document_annotations.go written_by":        {cleared, "document_actor_names", nil},
	"document_deleted.go deleted_by":            {cleared, "document_actor_names", nil},
	"document_lease.go owner":                   {cleared, "document_actor_names", nil},
	"document_ontology_release.go actor":        {cleared, "document_actor_names", nil},
	"document_release.go actor":                 {cleared, "document_actor_names", nil},
	"document_render.go actor":                  {cleared, "document_render_actors", nil},
	"document_review.go actor":                  {cleared, "document_actor_names", nil},
	"document_review.go ruled_by":               {cleared, "document_actor_names", nil},
	"document_review.go reverted_by":            {noName, "the id of the ruling that reverted it", nil},
	"document_statements.go actor":              {cleared, "document_actor_names", nil},
	"document_statements.go ruled_by":           {cleared, "document_actor_names", nil},
	"document_statements.go judged_by":          {noName, "operator or an agent's name", nil},
	"document_sync_binding.go subject":          {cleared, "document_sync_binding_subjects", nil},
	"document_sync_binding.go subject_class":    {cleared, "document_sync_binding_subjects", nil},
	"document_sync_binding.go subject_token":    {cleared, "document_sync_binding_subjects", nil},
	"document_sync_git_folder.go subject":       {cleared, "document_sync_binding_subjects", nil},
	"document_sync_git_folder.go subject_class": {cleared, "document_sync_binding_subjects", nil},
	"document_sync_git_folder.go subject_token": {cleared, "document_sync_binding_subjects", nil},
	"document_measure.go subject_id":            {noName, "the chunk a measure is of", nil},
	"document_measure_declared.go subject_id":   {noName, "the chunk a measure is of", nil},
}

// documentColumn is a column in a CREATE or ALTER statement, or in a Go list of
// columns to add ("deleted_by", "TEXT"). It does not see a column whose type is
// written apart from its name, as chunk_assets.generated_by is
// (picture_requests.go clears that one).
var documentColumn = regexp.MustCompile("\\b([a-z_]+)(?:\",\\s*\"|\\s+)(?:TEXT|JSONB)\\b")

func TestCensus_EveryDocumentColumnThatNamesAPersonHasADecision(t *testing.T) {
	files, err := filepath.Glob("../tools/builtin/*.go")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range documentColumn.FindAllStringSubmatch(string(b), -1) {
			if !namesAPerson(m[1]) || m[1] == "source" {
				continue
			}
			key := filepath.Base(f) + " " + m[1]
			seen[key] = true
			if _, ok := documentCensus[key]; !ok {
				t.Errorf("%s: this document column can name a person and has no decision: say in documentCensus whether an erasure "+
					"clears it or reports it, and make the erasure do so", key)
			}
		}
	}
	if len(seen) < 15 {
		t.Errorf("the scan found %d document columns that can name a person; it has stopped looking", len(seen))
	}
	for key := range documentCensus {
		if !seen[key] {
			t.Errorf("%s has a decision and no such column is declared there", key)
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
	if column == "promoter_subject" || column == "promoter_acl_owner" {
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
