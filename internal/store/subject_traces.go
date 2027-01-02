package store

import "context"

// SubjectTraceStore is a subject erasure's reach into the tables that hold a
// person's rows, or their name, and that no other erasure method covers. One
// list of tables (internal/store/sqlshared/subject_traces.go) serves the count
// and the erase, so a dry run says exactly what the erasure does.
//
// Results are keyed by family (the SubjectTrace constants); every family is
// always present, zero included. Everything is confined to the tenant but
// SubjectTraceCountDeployment.
type SubjectTraceStore interface {
	// SubjectTraceCount counts, per family, the rows an erasure would delete
	// or clear, and the rows it keeps.
	SubjectTraceCount(ctx context.Context, tenantID, subject string) (map[string]int, error)
	// SubjectTraceCountDeployment counts the kept rows of tables that belong
	// to the whole deployment (SubjectTraceDeploymentFamilies). They say
	// something about every tenant: give them to an admin only.
	SubjectTraceCountDeployment(ctx context.Context, subject string) (map[string]int, error)
	// SubjectTraceErase deletes the rows of the erased families and clears the
	// subject's name from the rows of the cleared ones, and returns how many
	// it changed. Each table is a transaction of its own, so no one of them
	// holds the store for all; a table that fails does not stop the others.
	// The counts are then returned with the error, and a second call finishes
	// what is left. The kept families are left alone and
	// are not in the result. It reads the subject's runs and sessions, so it
	// must run before those are deleted, and they must stay when it fails.
	SubjectTraceErase(ctx context.Context, tenantID, subject string) (map[string]int, error)
}

// The families whose rows an erasure deletes.
const (
	SubjectTraceChannelMessages  = "channel_messages"
	SubjectTraceChannelCursors   = "channel_cursors"
	SubjectTraceChannelHookState = "channel_hook_state"
	SubjectTraceEvaluations      = "evaluations"
	SubjectTraceChatIndex        = "chat_search_index"
	SubjectTraceMemoryQueue      = "memory_queue_from_chats"
	SubjectTraceWebhookArms      = "team_webhook_arms"
	SubjectTraceOutboundWebhooks = "outbound_webhooks"
)

// The families whose rows stay and lose the subject's name.
const (
	SubjectTraceChannelPublisher  = "channel_publisher_names"
	SubjectTraceDefinitionHolders = "definition_holder_names"
	SubjectTraceConfigAuthors     = "config_author_names"
	SubjectTraceCredentialWriters = "credential_writer_names"
	SubjectTraceReviewVerdicts    = "review_verdict_names"
)

// The families whose rows stay as they are: an erasure reports them.
const (
	SubjectTraceKeptTeamOwners    = "team_subscription_owners"
	SubjectTraceKeptDefinitions   = "definitions_naming_subject"
	SubjectTraceKeptPlacedBy      = "credentials_placed_for_others"
	SubjectTraceKeptMemoryChanges = "memory_change_log"
	SubjectTraceKeptRunsElsewhere = "runs_in_other_chats"
	SubjectTraceKeptSurfacePages  = "workspace_pages_closed"
	SubjectTraceKeptRunWorkspaces = "run_workspaces"

	// The deployment-wide ones (SubjectTraceDeploymentFamilies).
	SubjectTraceKeptAlarmReaders    = "auth_alarm_readers"
	SubjectTraceKeptStoredSnapshots = "stored_snapshots"
)

// SubjectTraceErasedFamilies lists the families an erasure deletes or clears.
func SubjectTraceErasedFamilies() []string {
	return []string{
		SubjectTraceChannelMessages, SubjectTraceChannelCursors, SubjectTraceChannelHookState,
		SubjectTraceEvaluations, SubjectTraceChatIndex, SubjectTraceMemoryQueue,
		SubjectTraceWebhookArms, SubjectTraceOutboundWebhooks,
		SubjectTraceChannelPublisher, SubjectTraceDefinitionHolders, SubjectTraceConfigAuthors,
		SubjectTraceCredentialWriters, SubjectTraceReviewVerdicts,
	}
}

// SubjectTraceKeptFamilies lists the families of the tenant an erasure only
// reports.
func SubjectTraceKeptFamilies() []string {
	return []string{
		SubjectTraceKeptTeamOwners, SubjectTraceKeptDefinitions, SubjectTraceKeptPlacedBy,
		SubjectTraceKeptMemoryChanges, SubjectTraceKeptRunsElsewhere,
		SubjectTraceKeptSurfacePages, SubjectTraceKeptRunWorkspaces,
	}
}

// SubjectTraceDeploymentFamilies lists the kept families whose tables have no
// tenant.
func SubjectTraceDeploymentFamilies() []string {
	return []string{SubjectTraceKeptAlarmReaders, SubjectTraceKeptStoredSnapshots}
}
