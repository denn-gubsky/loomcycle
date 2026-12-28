// Package storetest is the shared behavioural test suite every Store adapter
// runs against. It exists so the SQLite and Postgres adapters can't drift
// silently — every contract here is asserted against both backends in CI.
//
// Adapter packages call Run(t, factory) from their own *_test.go file:
//
//	func TestStoreContract(t *testing.T) {
//	    storetest.Run(t, func(t *testing.T) (store.Store, func()) {
//	        s := newTestStore(t)
//	        return s, func() { _ = s.Close() }
//	    })
//	}
//
// The factory must return a FRESH, empty store on each call. Tests assume
// they own the schema and that no rows exist at start. Cleanup runs after
// the individual test (not the parent t.Run) so each subtest is isolated.
//
// Adapter-specific tests (idempotent re-migration, NULL column verification
// via direct SQL, advisory-lock contention, etc.) stay in the adapter's own
// _test.go file. The contract here is the abstract Store surface only.
package storetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Factory builds a fresh Store and a cleanup function. The store must be
// empty (no sessions/runs/events) and isolated from any other concurrent
// store instances the test suite might create. Cleanup releases the
// backend resources (drops temp tables, closes connection pools, etc.).
type Factory func(t *testing.T) (store.Store, func())

// Run executes the full Store contract against the factory. Call this from
// the adapter's own test file. Each subtest gets a fresh Store via the
// factory; one adapter bug surfaces as one failed subtest, not a cascade.
// jsonEqual reports whether a stored Definition (raw JSON) is semantically
// equal to want, independent of whitespace AND object key order. Postgres
// stores Definition as jsonb and re-serializes it ({"v":"A"} -> {"v": "A"},
// keys reordered), so a byte-compare against a compact literal spuriously
// fails on the PG backend while SQLite (TEXT, verbatim) passes — the
// brittleness that kept the PG contract suite from running green in CI (and
// hid the operator-token NULL-scan bug, BUG-2). Compare decoded values.
func jsonEqual(got []byte, want string) bool {
	var a, b any
	if err := json.Unmarshal(got, &a); err != nil {
		return false
	}
	if err := json.Unmarshal([]byte(want), &b); err != nil {
		return false
	}
	return reflect.DeepEqual(a, b)
}

func Run(t *testing.T, factory Factory) {
	t.Helper()
	tests := []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"CreateAndGetSession", testCreateAndGetSession},
		{"GetSessionNotFound", testGetSessionNotFound},
		{"RunLifecycle", testRunLifecycle},
		{"AppendEventOnUnknownRun", testAppendEventOnUnknownRun},
		{"CreateRunOnUnknownSession", testCreateRunOnUnknownSession},
		{"FinishRunIdempotent", testFinishRunIdempotent},
		{"GetTranscriptEmpty", testGetTranscriptEmpty},
		{"GetRunEventsSince", testGetRunEventsSince},
		{"GetLastEventOfTypesBefore", testGetLastEventOfTypesBefore},
		// RFC CD Part C — the memory/document change-data-capture feed
		// (append / tenant-scoped since-cursor / prune). sqlite always;
		// Postgres when a DSN is set.
		{"MemoryChangesFeed", testMemoryChangesFeed},
		{"MemoryListReturnsTemporalColumns", testMemoryListReturnsTemporalColumns},
		{"MemoryGetReturnsTemporalColumns", testMemoryGetReturnsTemporalColumns},
		{"CreateSessionUserIDRoundTrip", testCreateSessionUserIDRoundTrip},
		{"CreateRunIdentityRoundTrip", testCreateRunIdentityRoundTrip},
		{"CreateRunParentContextRoundTrip", testCreateRunParentContextRoundTrip},
		{"CreateRunIdempotencyKeyRoundTrip", testCreateRunIdempotencyKeyRoundTrip},
		{"CreateRunDuplicateIdempotencyKeyRefused", testCreateRunDuplicateIdempotencyKeyRefused},
		{"RunByIdempotencyKeyHitAndMiss", testRunByIdempotencyKeyHitAndMiss},
		{"CreateRunDeliveryAltKeyRoundTrip", testCreateRunDeliveryAltKeyRoundTrip},
		{"CreateRunDuplicateDeliveryAltKeyRefused", testCreateRunDuplicateDeliveryAltKeyRefused},
		{"RunByDeliveryKeysMatchesEitherColumn", testRunByDeliveryKeysMatchesEitherColumn},
		{"CreateRunModelVisibleMidFlight", testCreateRunModelVisibleMidFlight},
		{"CreateRunModelEmptyStaysEmpty", testCreateRunModelEmptyStaysEmpty},
		{"GetRunByAgentIDNotFound", testGetRunByAgentIDNotFound},
		{"GetRunByAgentIDReturnsMostRecent", testGetRunByAgentIDReturnsMostRecent},
		{"ListActiveRunsByUser", testListActiveRunsByUser},
		{"ListActiveRunsByUserTenantFilterBeforeLimit", testListActiveRunsByUserTenantFilterBeforeLimit},
		{"ListActiveRunsByUserMatchesAnyListedStatus", testListActiveRunsByUserMatchesAnyListedStatus},
		{"ListRunsByUserPagesEveryRunOnceNewestFirst", testListRunsByUserPagesEveryRunOnceNewestFirst},
		{"ListRunsByWalkPagesEveryMemberOnceInOrder", testListRunsByWalkPagesEveryMemberOnceInOrder},
		{"ListRunsByWalkTenantFilter", testListRunsByWalkTenantFilter},
		{"ListRunsByWalkEveryWriterStampsTheColumn", testListRunsByWalkEveryWriterStampsTheColumn},
		{"ListRunsByWalkRefusesForeignCursor", testListRunsByWalkRefusesForeignCursor},
		{"ListChildRunsPagesEveryChildOnceInOrder", testListChildRunsPagesEveryChildOnceInOrder},
		{"ListChildRunsTenantFilterAndCursor", testListChildRunsTenantFilterAndCursor},
		{"DeleteRunSetRemovesExactlyTheSetsRows", testDeleteRunSetRemovesExactlyTheSetsRows},
		{"DeleteRunSetRefusesALiveSet", testDeleteRunSetRefusesALiveSet},
		{"DeleteRunSetRemovesANamedSessionOnlyWhenEmpty", testDeleteRunSetRemovesANamedSessionOnlyWhenEmpty},
		{"ListSessions", testListSessions},
		{"ListSessionsTagEscaping", testListSessionsTagEscaping},
		{"ListSessionsTenantIsolation", testListSessionsTenantIsolation},
		{"SetSessionMeta", testSetSessionMeta},
		// RFC BE op=related — the per-session embedding index. Unlike
		// memory_embeddings this needs no vector extension (ranks in Go), so both
		// backends run the REAL round-trip — no SupportsVectors() fork.
		{"SessionEmbedUpsertSearch", testSessionEmbedUpsertSearch},
		{"SessionEmbedSearchTenantFold", testSessionEmbedSearchTenantFold},
		{"ListUsers", testListUsers},
		// RFC BX P2a: the tenant-owned first-class users table (create / get /
		// list / update / delete + enum validation, and (tenant, subject) PK
		// isolation). sqlite always; Postgres when a DSN is set.
		{"UserCRUD", testUserCRUD},
		{"UserTenantIsolation", testUserTenantIsolation},
		{"ListRunsByParentAgentID", testListRunsByParentAgentID},
		{"ListRunsByParentRunID", testListRunsByParentRunID},
		{"UpdateHeartbeat", testUpdateHeartbeat},
		{"FinishRunCancelledTerminal", testFinishRunCancelledTerminal},
		{"TranscriptOrderedAcrossRuns", testTranscriptOrderedAcrossRuns},
		{"SweepStaleRuns", testSweepStaleRuns},
		// F42 / RFC X Phase 2: a paused run is intentionally parked, not crashed —
		// the stale-run sweeper must skip it (else a restored paused run dies
		// before resume re-dispatches it). Plus runs.interactive round-trips.
		{"SweepStaleRunsSkipsPaused", testSweepStaleRunsSkipsPaused},
		{"CreateRunInteractiveRoundTrip", testCreateRunInteractiveRoundTrip},
		{"CreateRunUnderAMintedID", testCreateRunUnderAMintedID},
		{"CreateRunOperatorKeyRestrictedRoundTrip", testCreateRunOperatorKeyRestrictedRoundTrip},
		{"RetentionModeRoundTrip", testRetentionModeRoundTrip},
		{"FailLostNoTraceRuns", testFailLostNoTraceRuns},
		{"RetentionOverrides", testRetentionOverrides},
		{"CreateRunIsolatedRoundTrip", testCreateRunIsolatedRoundTrip},
		{"CreateRunCredentialsNoUserScopeRoundTrip", testCreateRunCredentialsNoUserScopeRoundTrip},
		{"WithholdRunUserScope", testWithholdRunUserScope},
		{"StartRunCarriesTheNoUserScopeOneWay", testStartRunCarriesTheNoUserScopeOneWay},
		{"CreateRunConfigRoundTrip", testCreateRunConfigRoundTrip},
		{"SetRunConfigCASRefusesAStalePrev", testSetRunConfigCASRefusesAStalePrev},
		{"SetRunConfigCASConcurrentWritersAllSurvive", testSetRunConfigCASConcurrentWritersAllSurvive},
		{"FinishRunPersistsResult", testFinishRunPersistsResult},
		// RFC DI D5: configured (created, not started) runs.
		{"ConfiguredRunLifecycle", testConfiguredRunLifecycle},
		{"ConfiguredRunStartIsGuarded", testConfiguredRunStartIsGuarded},
		{"ConfiguredRunDeleteTakesItsSession", testConfiguredRunDeleteTakesItsSession},
		{"ConfiguredRunCountAndExpiry", testConfiguredRunCountAndExpiry},
		{"ConfiguredRunHiddenFromChatListings", testConfiguredRunHiddenFromChatListings},
		{"ConfiguredRunListedWhenIncluded", testConfiguredRunListedWhenIncluded},
		{"RunJSONColumnsAcceptNUL", testRunJSONColumnsAcceptNUL},
		{"ConfiguredRunStartIsConditionalOnTheDraft", testConfiguredRunStartIsConditionalOnTheDraft},
		{"ConfiguredRunNotReapedAsStale", testConfiguredRunNotReapedAsStale},
		// RFC EI P3: queued runs, waiting for a run slot.
		{"QueuedRunLifecycle", testQueuedRunLifecycle},
		{"SessionHasLiveRun", testSessionHasLiveRun},
		{"QueuedRunCancelledBeforeStart", testQueuedRunCancelledBeforeStart},
		{"ConfiguredRunQueuesThenStarts", testConfiguredRunQueuesThenStarts},
		{"QueuedRunFailedOnRestartNotSwept", testQueuedRunFailedOnRestartNotSwept},
		{"QueuedRunEndedBeforeStart", testQueuedRunEndedBeforeStart},
		{"QueuedRunsListedWithTheirInput", testQueuedRunsListedWithTheirInput},
		{"SetRunPauseStateRoundTrip", testSetRunPauseStateRoundTrip},
		{"SetRunPauseStateUnknownStateRefused", testSetRunPauseStateUnknownStateRefused},
		{"SetRunPauseStateMissingRunReturnsNotFound", testSetRunPauseStateMissingRunReturnsNotFound},
		{"ListPausedRunsEmpty", testListPausedRunsEmpty},
		{"ListPausedRunsExcludesPausingAndRunning", testListPausedRunsExcludesPausingAndRunning},
		{"ListPausedRunsOrderedByStartedAtAsc", testListPausedRunsOrderedByStartedAtAsc},
		{"FinishRunClearsThePause", testFinishRunClearsThePause},
		{"ClaimPausedRunSucceedsOnce", testClaimPausedRunSucceedsOnce},
		{"UnclaimPausedRunLeavesAnEndedRunEnded", testUnclaimPausedRunLeavesAnEndedRunEnded},
		{"TakeRunUserSlotReportsEachSlotOnce", testTakeRunUserSlotReportsEachSlotOnce},
		{"SetRunTraceIDReadsBackOnEveryRunRead", testSetRunTraceIDReadsBackOnEveryRunRead},
		{"FindLiveAgentRunReadsPastNewerRuns", testFindLiveAgentRunReadsPastNewerRuns},
		{"SnapshotRestoreRunKeepsItsTenant", testSnapshotRestoreRunKeepsItsTenant},
		{"SnapshotRestoreRunKeepsItsParentRun", testSnapshotRestoreRunKeepsItsParentRun},
		{"SnapshotRestoreRunKeepsItsDedupKeys", testSnapshotRestoreRunKeepsItsDedupKeys},
		{"SnapshotRestoreRunKeepsItsReplica", testSnapshotRestoreRunKeepsItsReplica},
		{"SnapshotRestoreRunEventsSortAfterTheTargetsHistory", testSnapshotRestoreRunEventsSortAfterTheTargetsHistory},
		{"SnapshotRestoreRunEventsWritesARunsTranscriptOnce", testSnapshotRestoreRunEventsWritesARunsTranscriptOnce},
		{"SnapshotRestoreRunEventsKeepTheSequenceAheadOfThem", testSnapshotRestoreRunEventsKeepTheSequenceAheadOfThem},
		{"SnapshotCreateRoundTrip", testSnapshotCreateRoundTrip},
		{"SnapshotCreateConflictOnDuplicateID", testSnapshotCreateConflictOnDuplicateID},
		{"SnapshotCreateRejectsEmptyFields", testSnapshotCreateRejectsEmptyFields},
		{"SnapshotGetNotFound", testSnapshotGetNotFound},
		{"SnapshotListOrderedByCreatedAtDesc", testSnapshotListOrderedByCreatedAtDesc},
		{"SnapshotListLabelSubstringFilter", testSnapshotListLabelSubstringFilter},
		{"SnapshotListLimitBounds", testSnapshotListLimitBounds},
		{"SnapshotListExcludesJSONPayload", testSnapshotListExcludesJSONPayload},
		{"SnapshotDeleteIdempotent", testSnapshotDeleteIdempotent},
		{"SnapshotReadAgentDefsEmpty", testSnapshotReadAgentDefsEmpty},
		{"SnapshotReadAgentDefActiveEmpty", testSnapshotReadAgentDefActiveEmpty},
		{"SnapshotReadMemoryEmpty", testSnapshotReadMemoryEmpty},
		{"SnapshotReadMemoryFiltersExpired", testSnapshotReadMemoryFiltersExpired},
		{"SnapshotReadMemoryOrdered", testSnapshotReadMemoryOrdered},
		{"SnapshotMemoryTemporalRoundTrip", testSnapshotMemoryTemporalRoundTrip},
		{"SnapshotReadChannelMessagesEmpty", testSnapshotReadChannelMessagesEmpty},
		{"SnapshotReadChannelCursorsEmpty", testSnapshotReadChannelCursorsEmpty},
		{"SnapshotRestoreChannelCursorKeysOnTenant", testSnapshotRestoreChannelCursorKeysOnTenant},
		{"SnapshotReadEvaluationsEmpty", testSnapshotReadEvaluationsEmpty},
		{"SnapshotReadEvaluationsOrderedByCreatedAt", testSnapshotReadEvaluationsOrderedByCreatedAt},
		{"MemorySetGetRoundTrip", testMemorySetGetRoundTrip},
		{"MemoryGetNotFound", testMemoryGetNotFound},
		{"MemoryOverwriteUpdatesValue", testMemoryOverwriteUpdatesValue},
		{"MemoryDelete", testMemoryDelete},
		{"MemoryDeleteScope", testMemoryDeleteScope},
		{"MemoryListAfterPagesEveryLiveRow", testMemoryListAfterPagesEveryLiveRow},
		{"MemoryCountScopeMatchesTheDelete", testMemoryCountScopeMatchesTheDelete},
		{"MemoryListPrefix", testMemoryListPrefix},
		{"MemoryListTruncation", testMemoryListTruncation},
		{"MemoryTTLExpiry", testMemoryTTLExpiry},
		{"MemorySweepReapsExpired", testMemorySweepReapsExpired},
		{"MemoryIncrementOnNewKey", testMemoryIncrementOnNewKey},
		{"MemoryIncrementOnExistingNumber", testMemoryIncrementOnExistingNumber},
		{"MemoryIncrementOnNonNumberFails", testMemoryIncrementOnNonNumberFails},
		{"MemoryIncrementOnExpiredKey", testMemoryIncrementOnExpiredKey},
		{"MemoryScopeIsolation", testMemoryScopeIsolation},
		{"MemoryListScopeIDs", testMemoryListScopeIDs},
		{"MemoryListTenantsForScope", testMemoryListTenantsForScope},
		{"MemoryListBySourceSessions", testMemoryListBySourceSessions},
		{"InterruptDeleteAllByUser", testInterruptDeleteAllByUser},
		{"ListTenants", testListTenants},
		{"TeamWebhookArmLiveIsTheEarliestArmedLease", testTeamWebhookArmLiveIsTheEarliestArmedLease},
		{"TeamWebhookArmLapsedLeaseIsAbsentUntilRenewed", testTeamWebhookArmLapsedLeaseIsAbsentUntilRenewed},
		{"TeamWebhookArmLeaseOfAnEndedWalkIsAbsent", testTeamWebhookArmLeaseOfAnEndedWalkIsAbsent},
		{"TeamWebhookArmDeleteRemovesOnlyThatWalksLeases", testTeamWebhookArmDeleteRemovesOnlyThatWalksLeases},
		{"TeamWebhookArmPutSweepsTheTeamsLapsedLeases", testTeamWebhookArmPutSweepsTheTeamsLapsedLeases},
		{"TeamWebhookArmPutRefusesAnIncompleteLease", testTeamWebhookArmPutRefusesAnIncompleteLease},
		{"WebhookDeliveryClaimIsAllOrNoneUntilReleasedOrExpired", testWebhookDeliveryClaimIsAllOrNoneUntilReleasedOrExpired},
		{"WebhookDeliveryClaimRaceGrantsOne", testWebhookDeliveryClaimRaceGrantsOne},
		{"WebhookDeliveryClaimRunRetakesOnlyAFailedRunsKeys", testWebhookDeliveryClaimRunRetakesOnlyAFailedRunsKeys},
		{"WebhookDeliveryClaimRunRetakeRaceGrantsOne", testWebhookDeliveryClaimRunRetakeRaceGrantsOne},
		{"WebhookDeliveryHeldByLiveRunAgreesWithTheClaim", testWebhookDeliveryHeldByLiveRunAgreesWithTheClaim},
		{"WebhookDeliveryClaimRunFencesOutASetupThatOutlivesTheGrace", testWebhookDeliveryClaimRunFencesOutASetupThatOutlivesTheGrace},
		{"WebhookDeliveryClaimRunAdoptsTheRunItsClaimStarted", testWebhookDeliveryClaimRunAdoptsTheRunItsClaimStarted},
		{"WebhookDeliveryClaimRunNeverTakesOverAKeyWithoutAClaimID", testWebhookDeliveryClaimRunNeverTakesOverAKeyWithoutAClaimID},
		{"WebhookDeliveryClaimRunStaleTakeoverRaceGrantsOne", testWebhookDeliveryClaimRunStaleTakeoverRaceGrantsOne},
		{"RunReleaseFailedDeliveryKeysClearsOnlyAFailedRuns", testRunReleaseFailedDeliveryKeysClearsOnlyAFailedRuns},
		{"WebhookDeliveryClaimRunSparesASetupFromItsExpiry", testWebhookDeliveryClaimRunSparesASetupFromItsExpiry},
		{"WebhookDeliveryClaimRunLinkAndTakeoverNeverBothWin", testWebhookDeliveryClaimRunLinkAndTakeoverNeverBothWin},
		{"WebhookCountsAddSumsPerOutcome", testWebhookCountsAddSumsPerOutcome},
		{"WebhookCountsAreKeptPerDefinition", testWebhookCountsAreKeptPerDefinition},
		{"WebhookCountsConcurrentAddsLoseNothing", testWebhookCountsConcurrentAddsLoseNothing},
		{"MemoryEmbedCascadesOnDelete", testMemoryEmbedCascadesOnDelete},
		{"MemoryEmbedListMissing", testMemoryEmbedListMissing},
		{"MemoryEmbedListVectors", testMemoryEmbedListVectors},
		{"MemorySearchFilterExcludesPrefix", testMemorySearchFilterExcludesPrefix},
		{"MemorySearchImportOriginIsDocumentClass", testMemorySearchImportOriginIsDocumentClass},
		{"MemoryEmbedDelete", testMemoryEmbedDelete},
		// RFC BL P2: the background-consolidation substrate.
		{"MemorySupersedeHidesFromReads", testMemorySupersedeHidesFromReads},
		{"MemorySupersedeIsIdempotent", testMemorySupersedeIsIdempotent},
		{"MemorySupersedeRevivedByWrite", testMemorySupersedeRevivedByWrite},
		{"MemoryPendingEnqueueDrainAck", testMemoryPendingEnqueueDrainAck},
		{"MemoryPendingOriginRoundTripsAndIsScoped", testMemoryPendingOriginRoundTripsAndIsScoped},
		{"MemoryScopeUsageExcludesNamespace", testMemoryScopeUsageExcludesNamespace},
		{"MemoryScopeUsageExcludesSeveralNamespaces", testMemoryScopeUsageExcludesSeveralNamespaces},
		{"MemorySearchFilterExcludesUnits", testMemorySearchFilterExcludesUnits},
		{"MemoryCursorGetDefault", testMemoryCursorGetDefault},
		{"MemoryCursorLeaseCAS", testMemoryCursorLeaseCAS},
		{"MemoryCursorAdvanceMonotonicAndOwner", testMemoryCursorAdvanceMonotonicAndOwner},
		{"MemoryCursorReleaseByOwner", testMemoryCursorReleaseByOwner},
		{"MemoryDeleteScopeCleansConsolidationRows", testMemoryDeleteScopeCleansConsolidationRows},
		{"MemoryOrphanScanSkipsGlobal", testMemoryOrphanScanSkipsGlobal},
		{"MemoryOrphanRepairMovesAndIsIdempotent", testMemoryOrphanRepairMovesAndIsIdempotent},
		{"MemoryOrphanRepairSkipsCollision", testMemoryOrphanRepairSkipsCollision},
		{"MemoryOrphanRepairScopeIDFilter", testMemoryOrphanRepairScopeIDFilter},
		{"MemoryOrphanEmptyTargetRefused", testMemoryOrphanEmptyTargetRefused},
		{"MemoryLegacyTenantStatsOnlyMixed", testMemoryLegacyTenantStatsOnlyMixed},
		{"MigrateTenantDocumentRows_IdempotentAndReportsStrays", testMigrateTenantDocumentRowsIdempotentAndReportsStrays},
		{"MemoryIncrementIsAtomicUnderConcurrency", testMemoryIncrementIsAtomicUnderConcurrency},
		// v0.12.x — MemoryAtomicUpdate primitive backing the new
		// reducer ops (Memory.merge / append_dedupe / bounded_list).
		{"MemoryAtomicUpdateOnNewKey", testMemoryAtomicUpdateOnNewKey},
		{"MemoryAtomicUpdateOnExistingKey", testMemoryAtomicUpdateOnExistingKey},
		{"MemoryAtomicUpdateOnExpiredKey", testMemoryAtomicUpdateOnExpiredKey},
		{"MemoryAtomicUpdateReducerErrorRollsBack", testMemoryAtomicUpdateReducerErrorRollsBack},
		{"MemoryAtomicUpdateInvalidJSONRejected", testMemoryAtomicUpdateInvalidJSONRejected},
		{"MemoryAtomicUpdateIsAtomicUnderConcurrency", testMemoryAtomicUpdateIsAtomicUnderConcurrency},
		// v0.9.0 Vector Memory (commit 1 of PR 1).
		// Each test forks at the top on SupportsVectors() and asserts
		// either the refusal path (SQLite, or Postgres without
		// pgvector) or the real round-trip (Postgres + pgvector).
		// Both backends run the same test cases.
		{"MemoryEmbedSetRoundTrip", testMemoryEmbedSetRoundTrip},
		{"MemoryEmbedSearchTopK", testMemoryEmbedSearchTopK},
		{"MemoryEmbedSearchScopeIsolation", testMemoryEmbedSearchScopeIsolation},
		{"MemoryEmbedSearchDimensionMismatch", testMemoryEmbedSearchDimensionMismatch},
		{"MemoryEmbedSearchMixedDimensions", testMemoryEmbedSearchMixedDimensions},
		{"MemoryEmbedSearchEmptyScope", testMemoryEmbedSearchEmptyScope},
		{"MemoryEmbedSearchReturnsVectors", testMemoryEmbedSearchReturnsVectors}, {"MemoryEmbedSearchKeys", testMemoryEmbedSearchKeys},
		{"MemoryDeleteCascadesEmbedding", testMemoryDeleteCascadesEmbedding},
		{"MemoryEmbedListByModelFiltersCurrent", testMemoryEmbedListByModelFiltersCurrent},
		{"MemoryEmbedListByModelReturnsTemporalColumns", testMemoryEmbedListByModelReturnsTemporalColumns},
		{"MemoryEmbedStatsReportsPerModelCount", testMemoryEmbedStatsReportsPerModelCount},
		{"ChannelPublishSubscribeRoundTrip", testChannelPublishSubscribeRoundTrip},
		{"ChannelSubscribeEmptyChannel", testChannelSubscribeEmptyChannel},
		{"ChannelCursorAdvancesAcrossSubscribes", testChannelCursorAdvancesAcrossSubscribes},
		{"ChannelAckIsIdempotent", testChannelAckIsIdempotent},
		{"ChannelAckRejectsCursorRegression", testChannelAckRejectsCursorRegression},
		{"ChannelListCursorsForScopeReturnsOnlyMatchingTuple", testChannelListCursorsForScope},
		{"ChannelTTLFilteredAtRead", testChannelTTLFilteredAtRead},
		{"ChannelSweepReapsExpired", testChannelSweepReapsExpired},
		{"ChannelMaxMessagesTrimsOldest", testChannelMaxMessagesTrimsOldest},
		{"ChannelScopeIsolation", testChannelScopeIsolation},
		{"ChannelTenantIsolation", testChannelTenantIsolation},
		{"ChannelGlobalTenantLayers", testChannelGlobalTenantLayers},
		{"ChannelsDeleteSparesTenantsOwnSameNamedChannel", testChannelsDeleteSparesTenantsOwnSameNamedChannel},
		{"ChannelPurge", testChannelPurge},
		{"ChannelPeekDoesNotConsume", testChannelPeekDoesNotConsume},
		{"ChannelReplayFromCursorZero", testChannelReplayFromCursorZero},
		{"ChannelStatsAggregatesNonExpired", testChannelStatsAggregatesNonExpired},
		{"ChannelStatsEmptyOnNoMessages", testChannelStatsEmptyOnNoMessages},
		{"ChannelGlobalFallbackCursorKeepsTenantsOwnMessages", testChannelGlobalFallbackCursorKeepsTenantsOwnMessages},
		{"ChannelGetPointLookup", testChannelGetPointLookup},
		{"ChannelsCreateConflictsOnTenantAndName", testChannelsCreateConflictsOnTenantAndName},
		// RFC CY hold breakpoint
		{"ChannelHoldRoundTripsOnTheDefinition", testChannelHoldRoundTripsOnTheDefinition},
		{"ChannelReleaseHandsOverOldestFirst", testChannelReleaseHandsOverOldestFirst},
		{"ChannelReleaseSkipsExpiredHeld", testChannelReleaseSkipsExpiredHeld},
		{"ChannelHoldSurvivesASnapshotRoundTrip", testChannelHoldSurvivesASnapshotRoundTrip},
		// Channel hooks: messages awaiting their channel's hooks
		{"ChannelHookHeldIsInvisibleToReads", testChannelHookHeldIsInvisibleToReads},
		{"ChannelReleaseNeverTouchesHookHeld", testChannelReleaseNeverTouchesHookHeld},
		{"ChannelReleaseHookHeldLandsAfterAProgressedCursor", testChannelReleaseHookHeldLandsAfterAProgressedCursor},
		{"ChannelReleaseHookHeldIsCompareAndSet", testChannelReleaseHookHeldIsCompareAndSet},
		{"ChannelReleaseHookHeldRewritesThePayload", testChannelReleaseHookHeldRewritesThePayload},
		{"ChannelReleaseHookHeldToTheHoldInstant", testChannelReleaseHookHeldToTheHoldInstant},
		{"ChannelReleaseHookHeldSkipsExpired", testChannelReleaseHookHeldSkipsExpired},
		{"ChannelDropHookHeldOnlyDropsUndecided", testChannelDropHookHeldOnlyDropsUndecided},
		{"ChannelHookClaimLeasesEachMessageOnce", testChannelHookClaimLeasesEachMessageOnce},
		{"ChannelHookClaimIsExclusiveUnderConcurrency", testChannelHookClaimIsExclusiveUnderConcurrency},
		{"ChannelHookProgressIsOwnerChecked", testChannelHookProgressIsOwnerChecked},
		{"ChannelHookClaimHonoursTheNextAttempt", testChannelHookClaimHonoursTheNextAttempt},
		{"ChannelHookClaimSkipsExpired", testChannelHookClaimSkipsExpired},
		{"ChannelHookContextRoundTrips", testChannelHookContextRoundTrips},
		{"ChannelPurgeCascadesHookState", testChannelPurgeCascadesHookState},
		{"ChannelsDeleteCascadesHookState", testChannelsDeleteCascadesHookState},
		{"ChannelHookGCRemovesOrphans", testChannelHookGCRemovesOrphans},
		{"ChannelTrimTakesDeliveredBeforeAwaiting", testChannelTrimTakesDeliveredBeforeAwaiting},
		{"ChannelsHooksRoundTrip", testChannelsHooksRoundTrip},
		{"ChannelSettleNeedsTheLease", testChannelSettleNeedsTheLease},
		{"ChannelHookReclaimBySameOwnerSupersedesTheLease", testChannelHookReclaimBySameOwnerSupersedesTheLease},
		{"ChannelStatsCountHeldAndAwaitingSeparately", testChannelStatsCountHeldAndAwaitingSeparately},
		// v0.8.6 deferred publish (PR 1)
		{"ChannelDeferredHiddenUntilVisible", testChannelDeferredHiddenUntilVisible},
		{"ChannelDeferredDeliversAfterProgressedCursor", testChannelDeferredDeliversAfterProgressedCursor},
		{"ChannelDeferredTTLCountsFromPublished", testChannelDeferredTTLCountsFromPublished},
		{"ChannelDeferredPastDeliverAtTreatedAsNow", testChannelDeferredPastDeliverAtTreatedAsNow},
		{"ChannelDeferredAckCommitsTupleCursor", testChannelDeferredAckCommitsTupleCursor},
		{"ChannelPublishedByUserIDRoundTrip", testChannelPublishedByUserIDRoundTrip},
		// PR 1 review-fix: trim must preserve deferred messages
		// (regression test for the CRITICAL trim-by-id-DESC bug).
		{"ChannelMaxMessagesTrimPreservesDeferred", testChannelMaxMessagesTrimPreservesDeferred},
		{"AgentDefCreateAndGet", testAgentDefCreateAndGet},
		{"AgentDefVersionMonotonicUnderContention", testAgentDefVersionMonotonicUnderContention},
		{"AgentDefParallelForksDistinctVersions", testAgentDefParallelForksDistinctVersions},
		{"AgentDefAppendOnlyDefinition", testAgentDefAppendOnlyDefinition},
		{"AgentDefActivePointerIdempotent", testAgentDefActivePointerIdempotent},
		{"AgentDefRetireReversible", testAgentDefRetireReversible},
		// Soft-reclaim: retiring the ACTIVE def clears its pointer (name
		// reclaimable); retiring a non-active version leaves it; list surfaces
		// live-vs-total counts. Fail-before: retire was a bare flag flip.
		{"AgentDefRetireActiveClearsPointer", testAgentDefRetireActiveClearsPointer},
		{"AgentDefRetireNonActiveLeavesPointer", testAgentDefRetireNonActiveLeavesPointer},
		{"AgentDefListNamesLiveCount", testAgentDefListNamesLiveCount},
		{"AgentDefStaticFallback", testAgentDefStaticFallback},
		// RFC N — agent definition plane tenant isolation. Fails on the
		// pre-migration single-`name`-PK schema (clobber); passes after.
		{"AgentDefTenantIsolation", testAgentDefTenantIsolation},
		{"AgentDefContentSHA256RoundTrip", testAgentDefContentSHA256RoundTrip},
		{"BackfillAgentDefContentSHA256", testBackfillAgentDefContentSHA256},
		{"BackfillAgentDefSystemPromptBaseFillsLegacyRows", testBackfillAgentDefSystemPromptBase},
		// RFC BM data retention: list + delete purgeable retired def versions.
		// Asserts the retired / non-active / keep-last-N exclusions are each
		// load-bearing, and DeleteDefVersions removes exactly the listed rows.
		{"RetentionPurgeDefVersions", testRetentionPurgeDefVersions},
		{"RetentionPurgesRetiredHookDefVersionsKeepsActive", testRetentionPurgesRetiredHookDefVersionsKeepsActive},
		// A HookDef version a paused or running run pinned in its run_config
		// is not purged: resume fires exactly the pinned versions and fails
		// closed on a missing one. Fail-before: the purge never read runs.
		{"RetentionKeepsHookDefVersionsPinnedByLiveRuns", testRetentionKeepsHookDefVersionsPinnedByLiveRuns},
		// v0.8.22 SkillDef substrate — mirror of the AgentDef tests.
		{"SkillDefCreateAndGet", testSkillDefCreateAndGet},
		{"SkillDefVersionMonotonicUnderContention", testSkillDefVersionMonotonicUnderContention},
		{"SkillDefParallelForksDistinctVersions", testSkillDefParallelForksDistinctVersions},
		{"SkillDefAppendOnlyDefinition", testSkillDefAppendOnlyDefinition},
		{"SkillDefActivePointerIdempotent", testSkillDefActivePointerIdempotent},
		{"SkillDefRetireReversible", testSkillDefRetireReversible},
		{"SkillDefListNamesLiveCount", testSkillDefListNamesLiveCount},
		{"SkillDefStaticFallback", testSkillDefStaticFallback},
		// RFC N — skill definition plane tenant isolation. Fails on the
		// pre-migration single-`name`-PK schema (clobber); passes after.
		{"SkillDefTenantIsolation", testSkillDefTenantIsolation},
		{"SkillDefContentSHA256RoundTrip", testSkillDefContentSHA256RoundTrip},
		{"BackfillSkillDefContentSHA256", testBackfillSkillDefContentSHA256},
		{"SkillDefSnapshotReadEmpty", testSkillDefSnapshotReadEmpty},
		// TeamDef substrate — mirror of the SkillDef tests.
		{"TeamDefCreateAndGet", testTeamDefCreateAndGet},
		{"TeamDefVersionMonotonicUnderContention", testTeamDefVersionMonotonicUnderContention},
		{"TeamDefActivePointerIdempotent", testTeamDefActivePointerIdempotent},
		{"TeamDefActivePointerCarriesItsPromoter", testTeamDefActivePointerCarriesItsPromoter},
		{"TeamDefActivePointerRecordsItsACLOwner", testTeamDefActivePointerRecordsItsACLOwner},
		{"TeamDefRetireReversible", testTeamDefRetireReversible},
		{"TeamDefDelete", testTeamDefDelete},
		{"TeamDefDeleteDropsItsOwnChannels", testTeamDefDeleteDropsItsOwnChannels},
		{"TeamDefDeletePurgesOnlyAnExistingTeamsOwnChannels", testTeamDefDeletePurgesOnlyAnExistingTeamsOwnChannels},
		{"TeamDefDeletePurgesEveryScopeAndTableItsWritersFill", testTeamDefDeletePurgesEveryScopeAndTableItsWritersFill},
		{"TeamDefListNames", testTeamDefListNames},
		{"TeamDefStaticFallback", testTeamDefStaticFallback},
		// RFC N — team definition plane tenant isolation. Fails on the
		// pre-migration single-`name`-PK schema (clobber); passes after.
		{"TeamDefTenantIsolation", testTeamDefTenantIsolation},
		{"TeamDefContentSHA256RoundTrip", testTeamDefContentSHA256RoundTrip},
		{"TeamDefOperatorAuthoredRoundTrip", testTeamDefOperatorAuthoredRoundTrip},
		// HookDef substrate — mirror of the TeamDef tests, plus the two
		// tenant-scoped lookups TeamDef lacks (GetByNameVersion, Delete).
		{"HookDefCreateAssignsPerTenantVersions", testHookDefCreateAssignsPerTenantVersions},
		{"HookDefVersionMonotonicUnderContention", testHookDefVersionMonotonicUnderContention},
		{"HookDefGetByNameVersionIsTenantScoped", testHookDefGetByNameVersionIsTenantScoped},
		{"HookDefListByNameNewestFirst", testHookDefListByNameNewestFirst},
		{"HookDefListNamesGroupedPerTenant", testHookDefListNamesGroupedPerTenant},
		{"HookDefActivePointerPerTenant", testHookDefActivePointerPerTenant},
		{"HookDefRetireReversible", testHookDefRetireReversible},
		{"HookDefDeleteRemovesOnlyCallerTenant", testHookDefDeleteRemovesOnlyCallerTenant},
		{"HookDefCreateUnknownParentRefused", testHookDefCreateUnknownParentRefused},
		{"HookDefSnapshotRoundTrip", testHookDefSnapshotRoundTrip},
		{"AgentDefOperatorAuthoredRoundTrip", testAgentDefOperatorAuthoredRoundTrip},
		// v0.9.x MCPServerDef substrate — mirror of the AgentDef + SkillDef tests.
		{"MCPServerDefCreateAndGet", testMCPServerDefCreateAndGet},
		{"MCPServerDefVersionMonotonic", testMCPServerDefVersionMonotonic},
		{"MCPServerDefActivePointerIdempotent", testMCPServerDefActivePointerIdempotent},
		{"MCPServerDefRetireReversible", testMCPServerDefRetireReversible},
		{"MCPServerDefListNamesLiveCount", testMCPServerDefListNamesLiveCount},
		// RFC N — MCP server definition plane tenant isolation. Fails on the
		// pre-migration single-`name`-PK schema (clobber); passes after.
		{"MCPServerDefTenantIsolation", testMCPServerDefTenantIsolation},
		{"MCPServerDefContentSHA256RoundTrip", testMCPServerDefContentSHA256RoundTrip},
		{"BackfillMCPServerDefContentSHA256", testBackfillMCPServerDefContentSHA256},
		// v1.x RFC E ScheduleDef substrate — same shape minus content_sha256.
		{"ScheduleDefCreateAndGet", testScheduleDefCreateAndGet},
		{"ScheduleDefVersionMonotonic", testScheduleDefVersionMonotonic},
		{"ScheduleDefActivePointerIdempotent", testScheduleDefActivePointerIdempotent},
		{"ScheduleDefTenantIsolation", testScheduleDefTenantIsolation},
		{"ScheduleDefRetireReversible", testScheduleDefRetireReversible},
		{"ScheduleDefParentNotFound", testScheduleDefParentNotFound},
		{"ScheduleDefListByName", testScheduleDefListByName},
		{"ScheduleDefListChildren", testScheduleDefListChildren},
		// v1.x RFC G A2A substrate — same shape as ScheduleDef, two Defs.
		{"A2AServerCardDefCreateAndGet", testA2AServerCardDefCreateAndGet},
		{"A2AServerCardDefVersionMonotonic", testA2AServerCardDefVersionMonotonic},
		{"A2AServerCardDefActivePointerIdempotent", testA2AServerCardDefActivePointerIdempotent},
		{"A2AServerCardDefTenantIsolation", testA2AServerCardDefTenantIsolation},
		{"A2AServerCardDefRetireReversible", testA2AServerCardDefRetireReversible},
		{"A2AServerCardDefParentNotFound", testA2AServerCardDefParentNotFound},
		{"A2AServerCardDefListByName", testA2AServerCardDefListByName},
		{"A2AServerCardDefListChildren", testA2AServerCardDefListChildren},
		{"A2AAgentDefCreateAndGet", testA2AAgentDefCreateAndGet},
		{"A2AAgentDefVersionMonotonic", testA2AAgentDefVersionMonotonic},
		{"A2AAgentDefActivePointerIdempotent", testA2AAgentDefActivePointerIdempotent},
		{"A2AAgentDefTenantIsolation", testA2AAgentDefTenantIsolation},
		{"A2AAgentDefRetireReversible", testA2AAgentDefRetireReversible},
		{"A2AAgentDefParentNotFound", testA2AAgentDefParentNotFound},
		{"A2AAgentDefListByName", testA2AAgentDefListByName},
		{"A2AAgentDefListChildren", testA2AAgentDefListChildren},
		{"WebhookDefCreateAndGet", testWebhookDefCreateAndGet},
		{"WebhookDefVersionMonotonic", testWebhookDefVersionMonotonic},
		{"WebhookDefActivePointerIdempotent", testWebhookDefActivePointerIdempotent},
		{"WebhookDefTenantIsolation", testWebhookDefTenantIsolation},
		{"WebhookDefRetireReversible", testWebhookDefRetireReversible},
		{"WebhookDefParentNotFound", testWebhookDefParentNotFound},
		{"WebhookDefListByName", testWebhookDefListByName},
		{"WebhookDefListChildren", testWebhookDefListChildren},
		{"MemoryBackendDefCreateAndGet", testMemoryBackendDefCreateAndGet},
		{"MemoryBackendDefVersionMonotonic", testMemoryBackendDefVersionMonotonic},
		{"MemoryBackendDefActivePointerIdempotent", testMemoryBackendDefActivePointerIdempotent},
		{"MemoryBackendDefTenantIsolation", testMemoryBackendDefTenantIsolation},
		{"MemoryBackendDefRetireReversible", testMemoryBackendDefRetireReversible},
		{"MemoryBackendDefParentNotFound", testMemoryBackendDefParentNotFound},
		{"MemoryBackendDefListByName", testMemoryBackendDefListByName},
		{"MemoryBackendDefListChildren", testMemoryBackendDefListChildren},
		{"DocumentSourceDefCreateAndGet", testDocumentSourceDefCreateAndGet},
		{"DocumentSourceDefVersionMonotonic", testDocumentSourceDefVersionMonotonic},
		{"DocumentSourceDefActivePointerIdempotent", testDocumentSourceDefActivePointerIdempotent},
		{"DocumentSourceDefTenantIsolation", testDocumentSourceDefTenantIsolation},
		{"DocumentSourceDefRetireReversible", testDocumentSourceDefRetireReversible},
		{"DocumentSourceDefParentNotFound", testDocumentSourceDefParentNotFound},
		{"DocumentSourceDefListByName", testDocumentSourceDefListByName},
		{"DocumentSourceDefListChildren", testDocumentSourceDefListChildren},
		// RFC AH Phase 2a VolumeDef substrate — flat (tenant, name) table.
		{"VolumeDefCreateAndGet", testVolumeDefCreateAndGet},
		{"VolumeDefTenantIsolation", testVolumeDefTenantIsolation},
		{"CredentialDefScopeIsolation", testCredentialDefScopeIsolation},
		{"CredentialDefPutIfWritesOnlyWhenDefinitionUnchanged", testCredentialDefPutIfWritesOnlyWhenDefinitionUnchanged},
		{"CredentialDefPutIfMissingRowIsNotFound", testCredentialDefPutIfMissingRowIsNotFound},
		{"CredentialDefListAllSpansTenantsAndScopes", testCredentialDefListAllSpansTenantsAndScopes},
		{"VolumeDefDelete", testVolumeDefDelete},
		{"VolumeDefList", testVolumeDefList},
		{"VolumeDefCreateUpdatesDefinition", testVolumeDefCreateUpdatesDefinition},
		{"VolumeDefCreatorIsKept", testVolumeDefCreatorIsKept},
		// RFC EY access control — ACL rule lists, groups, bindings, version.
		{"AclDefPutGetVersionAndRetire", testAclDefPutGetVersionAndRetire},
		{"AclDefRefusesInvalidRulesAndBuiltinNames", testAclDefRefusesInvalidRulesAndBuiltinNames},
		{"AclDefTenantIsolation", testAclDefTenantIsolation},
		{"GroupPutGetListDelete", testGroupPutGetListDelete},
		{"GroupMembersNestingAndCycleRefusal", testGroupMembersNestingAndCycleRefusal},
		{"GroupDeleteRemovesEdgesBothWays", testGroupDeleteRemovesEdgesBothWays},
		{"AclBindingPutListRetireAndFor", testAclBindingPutListRetireAndFor},
		{"AclVersionBumpsOnEveryWrite", testAclVersionBumpsOnEveryWrite},
		{"AclEraseSubjectRemovesOnlyThatSubjectsRows", testAclEraseSubjectRemovesOnlyThatSubjectsRows},
		{"AclEraseTokenBindingsRemovesOnlyThoseTokensRows", testAclEraseTokenBindingsRemovesOnlyThoseTokensRows},
		{"AclSnapshotReadsEveryTenantAndRestoresEveryField", testAclSnapshotReadsEveryTenantAndRestoresEveryField},
		{"AclSnapshotRestoreLeavesHeldRowsAlone", testAclSnapshotRestoreLeavesHeldRowsAlone},
		{"AclSnapshotRestoreRefusesWhatNoAuthorCouldWrite", testAclSnapshotRestoreRefusesWhatNoAuthorCouldWrite},
		// RFC FA Web UI login sessions.
		{"UISessionCreateGetRoundTrip", testUISessionCreateGetRoundTrip},
		{"UISessionRevokeIsOnceAndTouchSkipsRevoked", testUISessionRevokeIsOnceAndTouchSkipsRevoked},
		{"UISessionDeleteExpiredKeepsOnlyLiveRows", testUISessionDeleteExpiredKeepsOnlyLiveRows},
		// RFC FA P2 password gate.
		{"UserIdentityCreateGetListRenameRoundTrip", testUserIdentityCreateGetListRenameRoundTrip},
		// RFC FA P1 (oidc_gate.go).
		{"AuthLoginStateConsumesOnceAndRoundTrips", testAuthLoginStateConsumesOnceAndRoundTrips},
		{"AuthLoginStateExpiredIsRefusedAndSwept", testAuthLoginStateExpiredIsRefusedAndSwept},
		{"AuthLoginStateConcurrentConsumeHasOneWinner", testAuthLoginStateConcurrentConsumeHasOneWinner},
		{"UserIdentityDeleteRemovesOnlyThatGate", testUserIdentityDeleteRemovesOnlyThatGate},
		{"GroupCreateNeverOverwrites", testGroupCreateNeverOverwrites},
		{"UISessionAuthTimeRoundTrips", testUISessionAuthTimeRoundTrips},
		{"OperatorTokenIssuedByGateRoundTrips", testOperatorTokenIssuedByGateRoundTrips},
		{"OperatorTokenAuthorityRoundTripsAndDefaultsFrozen", testOperatorTokenAuthorityRoundTripsAndDefaultsFrozen},
		// RFC FL app sign-ins (oauth.go).
		{"OAuthCodeConsumesOnceAndKeepsTheFirstFamily", testOAuthCodeConsumesOnceAndKeepsTheFirstFamily},
		{"OAuthCodeConcurrentConsumeHasOneWinner", testOAuthCodeConcurrentConsumeHasOneWinner},
		{"OAuthCodeInvalidateClientTouchesOnlyItsUnusedCodes", testOAuthCodeInvalidateClientTouchesOnlyItsUnusedCodes},
		{"OAuthFamilyRoundTripsTouchesAndRevokesOnce", testOAuthFamilyRoundTripsTouchesAndRevokesOnce},
		{"OAuthFamilyRevokedBeforeCreateCannotBeCreated", testOAuthFamilyRevokedBeforeCreateCannotBeCreated},
		{"OAuthFamilyRevokeForReuseReportsTheFirstReuseOnce", testOAuthFamilyRevokeForReuseReportsTheFirstReuseOnce},
		{"OAuthFamilyRevokeClientRevokesOnlyItsLiveFamilies", testOAuthFamilyRevokeClientRevokesOnlyItsLiveFamilies},
		{"OAuthRefreshUseIsOnceAndReportsReuse", testOAuthRefreshUseIsOnceAndReportsReuse},
		{"OAuthTokenRetireRetiresOnlyThatSignIn", testOAuthTokenRetireRetiresOnlyThatSignIn},
		{"OAuthDeleteExpiredKeepsWhatCanStillAuthenticate", testOAuthDeleteExpiredKeepsWhatCanStillAuthenticate},
		{"OAuthSubjectDeleteRemovesItsSignIns", testOAuthSubjectDeleteRemovesItsSignIns},
		// RFC FL P0b runtime app clients (client_defs.go).
		{"ClientDefVersionsAndTheNewestLiveIsActive", testClientDefVersionsAndTheNewestLiveIsActive},
		{"ClientDefNameBelongsToOneTenant", testClientDefNameBelongsToOneTenant},
		{"ClientDefRetireTakesEveryVersionOutOfForce", testClientDefRetireTakesEveryVersionOutOfForce},
		{"ClientDefConcurrentCreatesHaveOneOwner", testClientDefConcurrentCreatesHaveOneOwner},
		{"UserStatusPendingIsStored", testUserStatusPendingIsStored},
		{"UserIdentityTakenLoginAndSecondIdentityAtGateConflict", testUserIdentityTakenLoginAndSecondIdentityAtGateConflict},
		{"UserIdentityRenameToTakenNameConflictsAndKeepsOldName", testUserIdentityRenameToTakenNameConflictsAndKeepsOldName},
		{"UserCredentialSetGetRehashIsACompareAndSet", testUserCredentialSetGetRehashIsACompareAndSet},
		{"UserCredentialRecordFailureLocksPerCallbackNeverEarlier", testUserCredentialRecordFailureLocksPerCallbackNeverEarlier},
		{"UserCredentialRecordFailureCountsConcurrentFailuresOnce", testUserCredentialRecordFailureCountsConcurrentFailuresOnce},
		{"UserTOTPUseStepRefusesReplayAndConfirmsOnce", testUserTOTPUseStepRefusesReplayAndConfirmsOnce},
		{"UserRecoveryCodeConsumesExactlyOnce", testUserRecoveryCodeConsumesExactlyOnce},
		{"AuthInviteCreateGetListAndRevokeOnce", testAuthInviteCreateGetListAndRevokeOnce},
		{"AuthInviteRedeemWritesUserIdentityCredentialAndSecondFactor", testAuthInviteRedeemWritesUserIdentityCredentialAndSecondFactor},
		{"AuthInviteRedeemWritesTheBudgetWithTheUser", testAuthInviteRedeemWritesTheBudgetWithTheUser},
		{"UserCreateBudgetedWritesTheBudgetWithTheUser", testUserCreateBudgetedWritesTheBudgetWithTheUser},
		{"AuthInviteRedeemOfDeadInviteIsNotFoundAndWritesNothing", testAuthInviteRedeemOfDeadInviteIsNotFoundAndWritesNothing},
		{"AuthInviteRedeemTakenLoginConflictsAndLeavesInviteLive", testAuthInviteRedeemTakenLoginConflictsAndLeavesInviteLive},
		{"AuthInviteRedeemBootstrapRefusedOnceTenantHasUser", testAuthInviteRedeemBootstrapRefusedOnceTenantHasUser},
		{"AuthInviteRedeemConcurrentBootstrapsAdmitOne", testAuthInviteRedeemConcurrentBootstrapsAdmitOne},
		{"TenantBootstrappedSurvivesDeletingEveryUser", testTenantBootstrappedSurvivesDeletingEveryUser},
		{"AuthInviteRedeemAttachToMissingSubjectIsNotFound", testAuthInviteRedeemAttachToMissingSubjectIsNotFound},
		{"UserCreateOwnerWritesUserBindingAndMarkerOrNothing", testUserCreateOwnerWritesUserBindingAndMarkerOrNothing},
		{"AuthInviteRedeemWritesTheOwnerBindingOrNothing", testAuthInviteRedeemWritesTheOwnerBindingOrNothing},
		{"UserDeleteRetiresTheUsersBindingsAndMemberships", testUserDeleteRetiresTheUsersBindingsAndMemberships},
		{"AuthInviteLiveBootstrapReportsOnlyLiveBootstrap", testAuthInviteLiveBootstrapReportsOnlyLiveBootstrap},
		{"AuthResetCreateSupersedesEarlierLiveReset", testAuthResetCreateSupersedesEarlierLiveReset},
		{"AuthResetCompleteConsumesOnceAndReplacesCredential", testAuthResetCompleteConsumesOnceAndReplacesCredential},
		{"AuthThrottleWindowBlockAndExpiry", testAuthThrottleWindowBlockAndExpiry},
		{"AuthInviteAndResetDeleteExpiredKeepLiveRows", testAuthInviteAndResetDeleteExpiredKeepLiveRows},
		{"AuthSubjectDeleteRemovesOnlyThatSubjectsRows", testAuthSubjectDeleteRemovesOnlyThatSubjectsRows},
		// RFC FY Part F: an erasure ends the account.
		{"UserEraseEndsTheAccountAndOnlyThatSubjects", testUserEraseEndsTheAccountAndOnlyThatSubjects},
		{"UserEraseWithoutAUserRowRemovesTheRest", testUserEraseWithoutAUserRowRemovesTheRest},
		{"UserErasedTombstoneRefusesEveryWayBack", testUserErasedTombstoneRefusesEveryWayBack},
		{"UserCreateWithErasedAtIsATombstone", testUserCreateWithErasedAtIsATombstone},
		{"OAuthFamilyRevokeSubjectRevokesOnlyItsLiveFamilies", testOAuthFamilyRevokeSubjectRevokesOnlyItsLiveFamilies},
		{"OAuthFamilyListReturnsOnlyTheSubjectsLiveSignIns", testOAuthFamilyListReturnsOnlyTheSubjectsLiveSignIns},
		{"OAuthTokenRetireEndedSignInsFinishesAPartialDisable", testOAuthTokenRetireEndedSignInsFinishesAPartialDisable},
		// RFC FA P5 device login + per-tenant gate policy.
		{"DeviceAuthCreateGetRoundTripAndConflict", testDeviceAuthCreateGetRoundTripAndConflict},
		{"DeviceAuthPollSlowsDownEarlyPollsOnly", testDeviceAuthPollSlowsDownEarlyPollsOnly},
		{"DeviceAuthDecideOnceAndRedeemOnce", testDeviceAuthDecideOnceAndRedeemOnce},
		{"DeviceAuthExpiredOrDeniedCannotBeDecidedOrRedeemed", testDeviceAuthExpiredOrDeniedCannotBeDecidedOrRedeemed},
		{"TenantAuthPolicyPutGetListDeleteAndRevokeSessions", testTenantAuthPolicyPutGetListDeleteAndRevokeSessions},
		{"TenantAuthPolicyIssuedTokensListsOnlyTheTenantsGateIssuedRows", testTenantAuthPolicyIssuedTokensListsOnlyTheTenantsGateIssuedRows},
		{"AuthInviteAndResetRoundTripIssuedByManager", testAuthInviteAndResetRoundTripIssuedByManager},
		{"AuthRevokeManagerIssuedClosesOnlyThatSubjectsManagerLinks", testAuthRevokeManagerIssuedClosesOnlyThatSubjectsManagerLinks},
		{"AuthorityRaisingWritesRevokeManagerIssuedLinks", testAuthorityRaisingWritesRevokeManagerIssuedLinks},
		// RFC FA P6: passkeys, WebAuthn ceremonies, SCIM resources.
		{"UserPasskeyRoundTripAndConflict", testUserPasskeyRoundTripAndConflict},
		{"UserPasskeyRecordUseOnlyMovesForward", testUserPasskeyRecordUseOnlyMovesForward},
		{"UserPasskeyDeleteIsConfinedToItsSubject", testUserPasskeyDeleteIsConfinedToItsSubject},
		{"WebAuthnCeremonyIsTakenOnce", testWebAuthnCeremonyIsTakenOnce},
		{"SCIMUserLifecycleIsTenantConfined", testSCIMUserLifecycleIsTenantConfined},
		{"SCIMGroupLifecycle", testSCIMGroupLifecycle},
		{"SCIMRemoveUserHoldsTheCeilingUnderConcurrency", testSCIMRemoveUserHoldsTheCeilingUnderConcurrency},
		{"SCIMRemoveAndReactivateKeepOwnership", testSCIMRemoveAndReactivateKeepOwnership},
		{"AuthSubjectDeleteRemovesPasskeysAndSCIMRows", testAuthSubjectDeleteRemovesPasskeysAndSCIMRows},
		{"OperatorDisableTakesOnlySCIMRows", testOperatorDisableTakesOnlySCIMRows},
		{"AuthRemovalStartDisablesAndRemembersPending", testAuthRemovalStartDisablesAndRemembersPending},
		{"AuthRemovalStageClaimExcludesReEnables", testAuthRemovalStageClaimExcludesReEnables},
		{"SCIMReactivateClaimIsHeldToTheCeiling", testSCIMReactivateClaimIsHeldToTheCeiling},
		{"SCIMRemovalWritesNeverDeadlock", testSCIMRemovalWritesNeverDeadlock},
		{"AuthRemovalReactivateOnlyOverTheRowItRead", testAuthRemovalReactivateOnlyOverTheRowItRead},
		{"SCIMRemovalBaseAndCreatesCountTheWindow", testSCIMRemovalBaseAndCreatesCountTheWindow},
		{"UserPasskeyDeleteKeepingNeverTakesTheLastUsable", testUserPasskeyDeleteKeepingNeverTakesTheLastUsable},
		{"NonRaisingWritesKeepManagerIssuedLinks", testNonRaisingWritesKeepManagerIssuedLinks},
		{"TenantBootstrapMarkIsInsertOrIgnoreAndListsByTenant", testTenantBootstrapMarkIsInsertOrIgnoreAndListsByTenant},
		// RFC FA P4 external gates and the removal policy.
		{"AuthAssertionUseOnceIsOncePerGateAndAtomic", testAuthAssertionUseOnceIsOncePerGateAndAtomic},
		{"AuthRemovalStagesNeverSkip", testAuthRemovalStagesNeverSkip},
		{"AuthDormantCandidatesUseTheNewestLoginOfAnyGate", testAuthDormantCandidatesUseTheNewestLoginOfAnyGate},
		{"UISessionRevokeSubjectEndsOnlyThatSubjectsSessions", testUISessionRevokeSubjectEndsOnlyThatSubjectsSessions},
		{"UISessionRevokeCredentialEndsOnlyThatCredentialsSessions", testUISessionRevokeCredentialEndsOnlyThatCredentialsSessions},
		// RFC AL Path primitive — the dirent (path tree) substrate.
		{"DirentCreateAndGet", testDirentCreateAndGet},
		{"DirentListOneLevel", testDirentListOneLevel},
		{"DirentListUnderRecursive", testDirentListUnderRecursive},
		{"DirentListByDocumentsIsTheReverseLookup", testDirentListByDocumentsIsTheReverseLookup},
		{"DirentUnderTreatsUnderscoreLiterally", testDirentUnderTreatsUnderscoreLiterally},
		{"DirentUnderIsCaseSensitive", testDirentUnderIsCaseSensitive},
		{"DirentDeleteAndDeleteUnder", testDirentDeleteAndDeleteUnder},
		{"DirentMoveCascade", testDirentMoveCascade},
		{"DirentScopeIsolation", testDirentScopeIsolation},
		{"DirentTenantIsolation", testDirentTenantIsolation},
		// RFC AH Phase 2b ephemeral (run-tree-scoped) volumes.
		{"EphemeralVolumeCreateListDelete", testEphemeralVolumeCreateListDelete},
		{"EphemeralVolumeSetReadOnlyIsOneRowAndKeepsThePath", testEphemeralVolumeSetReadOnlyIsOneRowAndKeepsThePath},
		{"EphemeralVolumeSweepCandidatesTerminalOnly", testEphemeralVolumeSweepCandidatesTerminalOnly},
		{"EphemeralVolumeSweepCandidatesSkipsPaused", testEphemeralVolumeSweepCandidatesSkipsPaused},
		{"EphemeralVolumeSweepCandidatesWaitForRunsBeneathRoot", testEphemeralVolumeSweepCandidatesWaitForRunsBeneathRoot},
		{"EphemeralVolumeListByTenantIsolation", testEphemeralVolumeListByTenantIsolation},
		// RFC L OSS multi-tenant authorization — OperatorTokenDef.
		{"OperatorTokenDefCreateAndLookup", testOperatorTokenDefCreateAndLookup},
		{"OperatorTokenDefCurrentByName", testOperatorTokenDefCurrentByName},
		{"OperatorTokenDefRetireAndCountAdmin", testOperatorTokenDefRetireAndCountAdmin},
		{"OperatorTokenDefListNames", testOperatorTokenDefListNames},
		{"OperatorTokenDefListNamesPerTenant", testOperatorTokenDefListNamesPerTenant},
		{"OperatorTokenDefListBySubject", testOperatorTokenDefListBySubject},
		{"OperatorTokenRehashIsACompareAndSet", testOperatorTokenRehashIsACompareAndSet},
		{"OperatorTokenRehashAllIsAllOrNothing", testOperatorTokenRehashAllIsAllOrNothing},
		{"OperatorTokenDefCountActiveAdminMatching", testOperatorTokenDefCountActiveAdminMatching},
		{"OperatorTokenDefExpiry", testOperatorTokenDefExpiry},
		{"OperatorTokenDefDeleteExpired", testOperatorTokenDefDeleteExpired},
		{"OperatorTokenDefDeleteExpiredKeepsEachTenant", testOperatorTokenDefDeleteExpiredKeepsEachTenant},
		// v1.x RFC E ScheduleDef runtime — sweeper-side state.
		{"ScheduleRunStateSeedAndGet", testScheduleRunStateSeedAndGet},
		{"ScheduleRunStateListDueRespectsRetiredAndPaused", testScheduleRunStateListDueRespectsRetiredAndPaused},
		{"ScheduleRunStateListDueCarriesOwnerAndProvenance", testScheduleRunStateListDueCarriesOwnerAndProvenance},
		{"ScheduleRunStateRecordResult", testScheduleRunStateRecordResult},
		{"ScheduleRunStateClaimTakesASlotOnce", testScheduleRunStateClaimTakesASlotOnce},
		{"ScheduleActiveRunFinishesOnce", testScheduleActiveRunFinishesOnce},
		{"ScheduleRunStateClaimCarriesTheBacklog", testScheduleRunStateClaimCarriesTheBacklog},
		{"ScheduleActiveRunsListEndedFindsOnlyEndedRuns", testScheduleActiveRunsListEndedFindsOnlyEndedRuns},
		{"ScheduleRunStatePauseResume", testScheduleRunStatePauseResume},
		{"EvaluationSubmitAndAggregate", testEvaluationSubmitAndAggregate},
		{"EvaluationAggregateWithLineage", testEvaluationAggregateWithLineage},
		{"EvaluationTenantFilterKeepsOnlyThatTenantsRuns", testEvaluationTenantFilterKeepsOnlyThatTenantsRuns},
		// v0.8.x Process-resource metrics sampler
		{"MetricsWriteAndQuery", testMetricsWriteAndQuery},
		{"MetricsSweep", testMetricsSweep},
		{"MetricsRunSummaryEmpty", testMetricsRunSummaryEmpty},
		{"MetricsRunSummaryWithSamples", testMetricsRunSummaryWithSamples},
		{"MetricsRunSummaryInFlight", testMetricsRunSummaryInFlight},
		{"MetricsRunSummaryNotFound", testMetricsRunSummaryNotFound},
		// v0.8.16 Interruption tool storage layer
		{"InterruptCreateAndGet", testInterruptCreateAndGet},
		{"InterruptGetNotFound", testInterruptGetNotFound},
		{"InterruptResolveSetsStatusAndFields", testInterruptResolveSetsStatusAndFields},
		{"InterruptResolveRejectsAlreadyTerminal", testInterruptResolveRejectsAlreadyTerminal},
		{"InterruptResolveRoundTripsAnswerMeta", testInterruptResolveRoundTripsAnswerMeta},
		{"InterruptFinishSetsTimedOut", testInterruptFinishSetsTimedOut},
		{"InterruptFinishSetsDeclined", testInterruptFinishSetsDeclined},
		{"InterruptFinishRejectsAlreadyTerminal", testInterruptFinishRejectsAlreadyTerminal},
		{"InterruptListByRunFiltersByStatus", testInterruptListByRunFiltersByStatus},
		{"InterruptListByUserFiltersByStatus", testInterruptListByUserFiltersByStatus},
		{"InterruptListByUserFiltersByTenant", testInterruptListByUserFiltersByTenant},
		{"InterruptCountPendingByRunIsAccurateUnderConcurrency", testInterruptCountPendingByRunIsAccurateUnderConcurrency},
		{"InterruptSweepExpiredMarksOnlyExpiredPending", testInterruptSweepExpiredMarksOnlyExpiredPending},
		{"InterruptIDIsMonotonicByTime", testInterruptIDIsMonotonicByTime},
		// v0.8.21 audit-view cross-session event listing.
		{"ListEventsFilterByTypeAndRange", testListEventsFilterByTypeAndRange},
		{"ListEventsFilterByTenant", testListEventsFilterByTenant},
		{"ListEventsFilterByUser", testListEventsFilterByUser},
		{"ListEventsPaginationAndTotal", testListEventsPaginationAndTotal},
		// v0.8.21 awaited-state derivation needs last-event-per-run.
		{"GetLastEventForRunEmpty", testGetLastEventForRunEmpty},
		{"GetLastEventForRunReturnsHighestSeq", testGetLastEventForRunReturnsHighestSeq},
		{"GetLastEventOfTypesSkipsOtherTypes", testGetLastEventOfTypesSkipsOtherTypes},
		// v0.12.7 provider telemetry — FinishRun must persist the
		// final-iteration provider so post-run analysis can count
		// fallback-routed runs.
		{"FinishRunPersistsProvider", testFinishRunPersistsProvider},
		{"FinishRunPersistsProviderEmpty", testFinishRunPersistsProviderEmpty},
		// RFC AV — per-call usage ledger + per-run cost/source summary.
		{"TokenUsageLedger", testTokenUsageLedger},
		// RFC DT — per-call timing columns + the boot-seed read.
		{"TokenUsageCallTiming", testTokenUsageCallTiming},
		{"FinishRunPersistsCostAndSource", testFinishRunPersistsCostAndSource},
		{"RunCostSummary", testRunCostSummary},
		{"UsageReport", testUsageReport},
		{"UsageReportPerCurrency", testUsageReportPerCurrency},
		{"UsageRollupAndPrune", testUsageRollupAndPrune},
		{"UsageReportArchiveWindowBoundary", testUsageReportArchiveWindowBoundary},
		{"UsageRowsWithNoRun", testUsageRowsWithNoRun},
		// Transcription ledger columns: purpose + audio seconds.
		{"TokenUsagePurposeRoundTrip", testTokenUsagePurposeRoundTrip},
		{"UsageRollupAcrossPurposes", testUsageRollupAcrossPurposes},
		{"UsageReportByPurpose", testUsageReportByPurpose},
		// Text-to-speech ledger rows: purpose tts + input characters.
		{"TokenUsageTTSRoundTrip", testTokenUsageTTSRoundTrip},
		{"UsageReportTTSPurpose", testUsageReportTTSPurpose},
		// Tier columns and the wider purpose list.
		{"TokenUsageTierRoundTrip", testTokenUsageTierRoundTrip},
		{"UsageRollupAcrossTiers", testUsageRollupAcrossTiers},
		// Report buckets, filters, the new dimensions and top-N.
		{"UsageReportBuckets", testUsageReportBuckets},
		{"UsageReportFiltersAndNewDims", testUsageReportFiltersAndNewDims},
		{"UsageReportTopFoldsTheRest", testUsageReportTopFoldsTheRest},
		{"UsageCallTimings", testUsageCallTimings},
		// RFC AW — per-scope token budgets: upsert / get-all / delete round-trip
		// incl. nullable tiers.
		{"TokenLimits", testTokenLimits},
		// Snapshot restore of a budget row: insert-or-ignore, so a live budget
		// on the same key stands.
		{"SnapshotRestoreTokenLimitKeepsLiveRow", testSnapshotRestoreTokenLimitKeepsLiveRow},
		// Snapshot restore of a dynamic volume row: every tenant's rows read
		// back in order, timestamps kept, and a live volume on the same key
		// stands (VolumeDefCreate is an upsert and would overwrite it).
		{"SnapshotRestoreVolumeDefKeepsLiveRow", testSnapshotRestoreVolumeDefKeepsLiveRow},
		// Snapshot read/restore of the consolidation queue: only un-drained rows
		// are read, a restored row lands un-drained with its identity intact and
		// is drainable, and a row already on the id stands (drained or not).
		{"SnapshotMemoryPendingRestoreKeepsLiveRow", testSnapshotMemoryPendingRestoreKeepsLiveRow},
		// Snapshot read/restore of the Path tree: every tree's entries read
		// back in order, both timestamps kept, and an entry already on the
		// coordinate stands (DirentCreate is an upsert and would re-point it).
		{"SnapshotRestoreDirentKeepsLiveRow", testSnapshotRestoreDirentKeepsLiveRow},
		// The targets holding queued work: exact tenant + scope, undrained
		// only, one id per target, longest-waiting first, bounded.
		{"MemoryPendingTargets", testMemoryPendingTargets},
		// The drained-row prune: only rows acked before the cutoff go, an
		// undrained row survives however old, every tenant is swept, and a
		// batch is bounded by its limit.
		{"MemoryPendingPruneDrained_RemovesOnlyOldDrainedRows", testMemoryPendingPruneDrainedRemovesOnlyOldDrainedRows},
		// The month-to-date usage a snapshot restore carries in: max-not-add,
		// per month, per subject, and deletable for erasure.
		{"UsageCarryKeepsTheMaximum", testUsageCarryKeepsTheMaximum},
		{"UsageEstimateAddsUp", testUsageEstimateAddsUp},
		// Snapshot restore of schedules: every column lands, the live rows
		// stand, and a re-restore never resets a fire count.
		{"SnapshotScheduleRestoreKeepsLiveRows", testSnapshotScheduleRestoreKeepsLiveRows},
		// The seed a re-enabling fork uses carries a fire count, never lowered.
		{"ScheduleRunStateSeedWithFireCount", testScheduleRunStateSeedWithFireCount},
		// Snapshot restore of webhook, A2A, memory-backend and document-source
		// defs: every column lands, the live rows stand, and a clash on
		// (tenant, name, version) is an error.
		{"SnapshotTriggerDefRestoreKeepsLiveRows", testSnapshotTriggerDefRestoreKeepsLiveRows},
		// The same clash rule for the def tables snapshots carried first:
		// agent, skill, team, hook and MCP server defs.
		{"SnapshotExistingDefRestoreRefusesAVersionClash", testSnapshotExistingDefRestoreRefusesAVersionClash},
		{"SessionArchiver", testSessionArchiver},
		// RFC BM Phase 2: a PINNED session is exempt from PrunableAgedSessions
		// (all automated retention). Fails on the pre-fix query (no exclusion).
		{"PrunableAgedSessionsExcludesPinned", testPrunableAgedSessionsExcludesPinned},
		// The authoring-agent dimension: only-these / all-but-these, with the two
		// empty-set senses pinned apart. Two names + a non-zero cutoff, the
		// combination that catches a mis-advanced Postgres placeholder ordinal.
		{"PrunableAgedSessionsAgentFilter", testPrunableAgedSessionsAgentFilter},
		// RFC BL P2: the consolidator's watermark query — all-terminal only,
		// strictly-after the composite (completed_at, session_id), ascending.
		{"ConsolidatableSessionsWatermarkOrder", testConsolidatableSessionsWatermarkOrder},
		// RFC BL P2: the watermark-authenticity lookup — tenant-confined, and
		// "exists but unsettled" distinguishable from "no such session".
		{"SessionSettledAt", testSessionSettledAt},
		// RFC AF (v1.0.1): the cluster hook registry persists the
		// authoritative tenant_id. Exercises the new column's INSERT/SELECT
		// ordinals on a REAL backend (the go-postgres CI job) — SQLite skips
		// (hook DB methods are Postgres-only). Guards the BUG-2 class:
		// a shifted placeholder/scan that the SQLite path can't catch.
	}
	// The subtests run in parallel. Each builds its own store, and on
	// Postgres that is a freshly migrated schema: run one after another the
	// thousand-odd migrations were the whole cost of the CI job (~800s).
	// sem caps how many stores exist at once, because each holds a connection
	// pool of its own and Postgres refuses past max_connections (100 by
	// default), whatever -parallel a machine with many cores picks.
	sem := make(chan struct{}, contractParallelism)
	for _, tc := range append(append(append(append(append(append(append(append(append(append(append(append(append(append(append(append(tests, channelSubscriberTests()...), agentDefRetireOthersTests()...), batchReadTests()...), gateSignInTests()...), functionKeyUsageTests()...), memoryPreviousTests()...), channelWebhookTests()...), credentialPlacedTests()...), credentialLendTests()...), clientSecretTests()...), oidcTests()...), deploymentIdentityTests()...), cacheWriteLongTests()...), originUsageTests()...), append(append(guestTests(), gateInvitationTests()...), authGuardTests()...)...), generationUsageTests()...) {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sem <- struct{}{}
			defer func() { <-sem }()
			s, cleanup := factory(t)
			defer cleanup()
			tc.fn(t, s)
		})
	}
}

// contractParallelism bounds the contract subtests running at once. A
// Postgres store opens up to 8 connections plus 2 to create its schema, so 6
// stay under the default max_connections of 100 alongside the other
// top-level tests of the package.
const contractParallelism = 6

func testCreateAndGetSession(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, err := s.CreateSession(ctx, "tenant-a", "default", "")
	if err != nil {
		t.Fatal(err)
	}
	if sess.ID == "" || sess.TenantID != "tenant-a" || sess.Agent != "default" {
		t.Errorf("session: %+v", sess)
	}
	if sess.CreatedAt.IsZero() {
		t.Error("CreatedAt is zero")
	}

	got, err := s.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != sess.ID || got.TenantID != "tenant-a" || got.Agent != "default" {
		t.Errorf("got: %+v, want: %+v", got, sess)
	}
}

func testGetSessionNotFound(t *testing.T, s store.Store) {
	_, err := s.GetSession(context.Background(), "s_nope")
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("got %v (%T), want *store.ErrNotFound", err, err)
	}
	if nf != nil && nf.Kind != "session" {
		t.Errorf("Kind = %q", nf.Kind)
	}
}

func testRunLifecycle(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "default", "")

	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	if run.SessionID != sess.ID || run.Status != store.RunRunning {
		t.Errorf("run: %+v", run)
	}

	for i, payload := range [][]byte{
		[]byte(`{"type":"started"}`),
		[]byte(`{"type":"text","text":"hi"}`),
		[]byte(`{"type":"done","stop_reason":"end_turn"}`),
	} {
		typ := []string{"started", "text", "done"}[i]
		if err := s.AppendEvent(ctx, run.ID, typ, payload); err != nil {
			t.Fatalf("AppendEvent[%d]: %v", i, err)
		}
	}

	if err := s.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn",
		store.Usage{InputTokens: 10, OutputTokens: 5, Model: "fake-model"}, ""); err != nil {
		t.Fatal(err)
	}

	transcript, err := s.GetTranscript(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(transcript) != 3 {
		t.Fatalf("transcript len = %d, want 3", len(transcript))
	}
	wantTypes := []string{"started", "text", "done"}
	for i, want := range wantTypes {
		if transcript[i].Type != want {
			t.Errorf("event %d type = %q, want %q", i, transcript[i].Type, want)
		}
		if transcript[i].SessionID != sess.ID {
			t.Errorf("event %d session_id = %q", i, transcript[i].SessionID)
		}
		if transcript[i].RunID != run.ID {
			t.Errorf("event %d run_id = %q", i, transcript[i].RunID)
		}
	}
	for i := 1; i < len(transcript); i++ {
		if transcript[i].Seq <= transcript[i-1].Seq {
			t.Errorf("seq not ascending at %d: %d -> %d", i, transcript[i-1].Seq, transcript[i].Seq)
		}
	}
}

func testGetRunEventsSince(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "default", "")
	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	for i, typ := range []string{"started", "text", "tool_call", "tool_result", "done"} {
		if err := s.AppendEvent(ctx, run.ID, typ, []byte(`{"type":"`+typ+`"}`)); err != nil {
			t.Fatalf("AppendEvent[%d]: %v", i, err)
		}
	}

	// from 0 → all events, ascending by seq.
	all, err := s.GetRunEventsSince(ctx, run.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 5 {
		t.Fatalf("GetRunEventsSince(0) len = %d, want 5", len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i].Seq <= all[i-1].Seq {
			t.Errorf("seq not ascending at %d: %d -> %d", i, all[i-1].Seq, all[i].Seq)
		}
		if all[i].RunID != run.ID {
			t.Errorf("event %d run_id = %q, want %q", i, all[i].RunID, run.ID)
		}
	}

	// from a mid cursor → only newer events (the tail's incremental read).
	cursor := all[1].Seq
	tail, err := s.GetRunEventsSince(ctx, run.ID, cursor, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(tail) != 3 {
		t.Fatalf("GetRunEventsSince(seq=%d) len = %d, want 3", cursor, len(tail))
	}
	if tail[0].Seq <= cursor {
		t.Errorf("first tail seq %d not > cursor %d", tail[0].Seq, cursor)
	}

	// limit caps the page.
	capped, err := s.GetRunEventsSince(ctx, run.ID, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(capped) != 2 {
		t.Errorf("GetRunEventsSince(limit=2) len = %d, want 2", len(capped))
	}

	// caught up → empty (not error).
	none, err := s.GetRunEventsSince(ctx, run.ID, all[len(all)-1].Seq, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Errorf("GetRunEventsSince past tail len = %d, want 0", len(none))
	}
}

// The latest of the given types strictly older than a seq, run-scoped: the
// newest tool_result before a turn's newest tool_call is where that turn's calls
// begin, and must not be a result of the same turn or another run's.
func testGetLastEventOfTypesBefore(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "default", "")
	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	for i, typ := range []string{"tool_call", "tool_result", "text", "tool_call", "tool_result"} {
		if err := s.AppendEvent(ctx, run.ID, typ, []byte(`{"type":"`+typ+`"}`)); err != nil {
			t.Fatalf("AppendEvent[%d]: %v", i, err)
		}
		if err := s.AppendEvent(ctx, other.ID, "tool_result", []byte(`{}`)); err != nil {
			t.Fatalf("AppendEvent(other)[%d]: %v", i, err)
		}
	}
	all, err := s.GetRunEventsSince(ctx, run.ID, 0, 100)
	if err != nil || len(all) != 5 {
		t.Fatalf("GetRunEventsSince = %d events, %v; want 5", len(all), err)
	}

	got, err := s.GetLastEventOfTypesBefore(ctx, run.ID, []string{"tool_result"}, all[3].Seq)
	if err != nil {
		t.Fatalf("GetLastEventOfTypesBefore: %v", err)
	}
	if got.Seq != all[1].Seq || got.RunID != run.ID || got.Type != "tool_result" {
		t.Errorf("got seq %d run %s type %s, want the first tool_result (seq %d)", got.Seq, got.RunID, got.Type, all[1].Seq)
	}
	// Strictly before: the bound itself is not returned.
	if got, err := s.GetLastEventOfTypesBefore(ctx, run.ID, []string{"tool_result"}, all[4].Seq); err != nil || got.Seq != all[1].Seq {
		t.Errorf("before the second tool_result = seq %d, %v; want seq %d", got.Seq, err, all[1].Seq)
	}
	var nf *store.ErrNotFound
	if _, err := s.GetLastEventOfTypesBefore(ctx, run.ID, []string{"tool_result"}, all[1].Seq); !errors.As(err, &nf) {
		t.Errorf("none older = %v, want ErrNotFound", err)
	}
	if _, err := s.GetLastEventOfTypesBefore(ctx, run.ID, nil, all[4].Seq); !errors.As(err, &nf) {
		t.Errorf("no types = %v, want ErrNotFound", err)
	}
}

func testAppendEventOnUnknownRun(t *testing.T, s store.Store) {
	err := s.AppendEvent(context.Background(), "r_nope", "text", []byte(`{}`))
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("got %v (%T), want *store.ErrNotFound", err, err)
	}
	if nf != nil && nf.Kind != "run" {
		t.Errorf("Kind = %q", nf.Kind)
	}
}

func testCreateRunOnUnknownSession(t *testing.T, s store.Store) {
	_, err := s.CreateRun(context.Background(), "s_nope", store.RunIdentity{})
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("got %v (%T), want *store.ErrNotFound", err, err)
	}
}

// testFinishRunPersistsProvider verifies that FinishRun writes the
// Usage.Provider field to storage and GetRun reads it back. Distinct
// from Model — the v0.8.2 runtime fallback path lands a row whose
// Model is the original config target but whose Provider is whatever
// driver actually served the final iteration. The x1000 load test
// needs both to be queryable to characterize fallback frequency.
func testFinishRunPersistsProvider(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "default", "")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_provider_roundtrip"})

	usage := store.Usage{
		InputTokens:  100,
		OutputTokens: 50,
		Model:        "claude-haiku-4-5-20251001",
		Provider:     "anthropic-oauth-dev",
	}
	if err := s.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", usage, ""); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetRunByAgentID(ctx, "a_provider_roundtrip")
	if err != nil {
		t.Fatal(err)
	}
	if got.Model != "claude-haiku-4-5-20251001" {
		t.Errorf("Model = %q, want claude-haiku-4-5-20251001", got.Model)
	}
	if got.Provider != "anthropic-oauth-dev" {
		t.Errorf("Provider = %q, want anthropic-oauth-dev", got.Provider)
	}
}

// testFinishRunPersistsProviderEmpty confirms an empty Usage.Provider
// round-trips as empty string (NULL in the underlying column). Pre-
// migration rows + pre-call failures hit this path; consumers must
// not see "" surface as some sentinel like "unknown".
func testFinishRunPersistsProviderEmpty(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "default", "")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_provider_empty"})

	if err := s.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn",
		store.Usage{Model: "m", Provider: ""}, ""); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetRunByAgentID(ctx, "a_provider_empty")
	if err != nil {
		t.Fatal(err)
	}
	if got.Provider != "" {
		t.Errorf("Provider = %q, want empty string", got.Provider)
	}
}

// testTokenUsageLedger exercises the RFC AV per-call ledger: RecordCallUsage
// inserts + TokenUsageForRun reads back, credential_source distinguishes
// operator vs tenant, cost is NULL when unpriced (empty currency) vs a genuine
// zero, and the per-run summary (Σ token_usage) matches the FinishRun rollup.
func testTokenUsageLedger(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "tenant-x", "default", "")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_usage_ledger", TenantID: "tenant-x", UserID: "u1"})

	// Call 0: operator key paid, priced (USD). Call 1: a tenant override paid,
	// left unpriced (unknown model) → NULL cost.
	rows := []store.TokenUsageRow{
		{RunID: run.ID, TenantID: "tenant-x", UserID: "u1", AgentID: "a_usage_ledger", Iteration: 0,
			Provider: "anthropic", Model: "claude-opus-4-8", CredentialSource: "operator",
			InputTokens: 100, OutputTokens: 50, Cost: 0.0564, CostCurrency: "USD"},
		{RunID: run.ID, TenantID: "tenant-x", UserID: "u1", AgentID: "a_usage_ledger", Iteration: 1,
			Provider: "deepseek", Model: "deepseek-v4-flash", CredentialSource: "tenant", CredentialScopeID: "tenant-x",
			InputTokens: 200, OutputTokens: 80, Cost: 0, CostCurrency: ""}, // unpriced → NULL
	}
	for _, r := range rows {
		if err := s.RecordCallUsage(ctx, r); err != nil {
			t.Fatalf("RecordCallUsage: %v", err)
		}
	}

	got, err := s.TokenUsageForRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("TokenUsageForRun: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("rows = %d, want 2", len(got))
	}
	if got[0].CredentialSource != "operator" || got[1].CredentialSource != "tenant" {
		t.Errorf("sources = %q,%q want operator,tenant", got[0].CredentialSource, got[1].CredentialSource)
	}
	if got[1].CredentialScopeID != "tenant-x" {
		t.Errorf("scope_id = %q, want tenant-x", got[1].CredentialScopeID)
	}
	if got[0].CostCurrency != "USD" || got[0].Cost == 0 {
		t.Errorf("row0 cost = (%v,%q), want (0.0564,USD)", got[0].Cost, got[0].CostCurrency)
	}
	// Unpriced row: empty currency round-trips (NULL cost); Cost stays 0.
	if got[1].CostCurrency != "" || got[1].Cost != 0 {
		t.Errorf("row1 (unpriced) = (%v,%q), want (0,\"\")", got[1].Cost, got[1].CostCurrency)
	}

	// Rollup invariant: the per-run summary the loop would write (Σ of the calls)
	// must equal the sum of the ledger rows. Simulate FinishRun with those sums.
	var inSum, outSum int
	for _, r := range got {
		inSum += r.InputTokens
		outSum += r.OutputTokens
	}
	if err := s.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn",
		store.Usage{InputTokens: inSum, OutputTokens: outSum, Model: "claude-opus-4-8", Provider: "anthropic"}, ""); err != nil {
		t.Fatal(err)
	}
	fin, _ := s.GetRunByAgentID(ctx, "a_usage_ledger")
	if fin.InputTokens != inSum || fin.OutputTokens != outSum {
		t.Errorf("rollup mismatch: runs=(%d,%d) Σledger=(%d,%d)", fin.InputTokens, fin.OutputTokens, inSum, outSum)
	}
}

// testTokenUsageCallTiming: the timing columns round-trip (an unmeasured field
// reads back 0, from NULL), and RecentCallTimings returns only TIMED rows since
// the cutoff, the latest perModel of each (provider, model), oldest first —
// the shape the throughput estimate's boot seed replays.
func testTokenUsageCallTiming(t *testing.T, s store.Store) {
	ctx := context.Background()
	base := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	rec := func(run, provider, model string, at time.Duration, durMs int64) {
		t.Helper()
		row := store.TokenUsageRow{RunID: run, TenantID: "t", Provider: provider, Model: model,
			CredentialSource: "operator", InputTokens: 800, OutputTokens: 120, CacheReadTokens: 5,
			TS: base.Add(at), DurationMs: durMs}
		if durMs != 0 {
			row.TTFTMs, row.LoadMs, row.PrefillMs, row.DecodeMs, row.QueueMs = 400, 2, 350, durMs-450, 50
		}
		if err := s.RecordCallUsage(ctx, row); err != nil {
			t.Fatalf("RecordCallUsage: %v", err)
		}
	}
	// One run: a timed call, then an untimed one (a pre-timing row's shape).
	rec("rt-timed", "tp-local", "tm-slow", 0, 6000)
	rec("rt-timed", "tp-local", "tm-slow", time.Second, 0)
	got, err := s.TokenUsageForRun(ctx, "rt-timed")
	if err != nil || len(got) != 2 {
		t.Fatalf("TokenUsageForRun = %d rows, %v", len(got), err)
	}
	if g := got[0]; g.DurationMs != 6000 || g.TTFTMs != 400 || g.LoadMs != 2 || g.PrefillMs != 350 || g.DecodeMs != 5550 || g.QueueMs != 50 {
		t.Errorf("timed row = %+v", g)
	}
	if g := got[1]; g.DurationMs != 0 || g.TTFTMs != 0 || g.QueueMs != 0 {
		t.Errorf("untimed row reads back timing %+v, want zeros", g)
	}

	// Four more timed calls for tm-slow, two for tm-fast, one tm-fast call
	// before the cutoff.
	for i := 2; i <= 5; i++ {
		rec("rt-seed", "tp-local", "tm-slow", time.Duration(i)*time.Second, int64(1000*i))
	}
	rec("rt-seed", "tp-cloud", "tm-fast", -2*time.Hour, 900) // before since
	rec("rt-seed", "tp-cloud", "tm-fast", 3*time.Second, 700)
	rec("rt-seed", "tp-cloud", "tm-fast", 4*time.Second, 800)

	rows, err := s.RecentCallTimings(ctx, base.Add(-time.Minute), 3)
	if err != nil {
		t.Fatalf("RecentCallTimings: %v", err)
	}
	var slow, fast []int64
	var lastTS time.Time
	for _, r := range rows {
		if r.Provider != "tp-local" && r.Provider != "tp-cloud" {
			continue // a row another contract test wrote
		}
		if r.TS.Before(lastTS) {
			t.Errorf("rows not oldest first: %v after %v", r.TS, lastTS)
		}
		lastTS = r.TS
		if r.DurationMs == 0 {
			t.Errorf("an untimed row was returned: %+v", r)
		}
		switch r.Model {
		case "tm-slow":
			slow = append(slow, r.DurationMs)
		case "tm-fast":
			fast = append(fast, r.DurationMs)
		}
		if r.RunID != "rt-seed" && r.RunID != "rt-timed" || r.InputTokens != 800 || r.OutputTokens != 120 || r.CacheReadTokens != 5 {
			t.Errorf("seed row missing fields: %+v", r)
		}
	}
	if fmt.Sprint(slow) != "[3000 4000 5000]" {
		t.Errorf("tm-slow durations = %v, want the latest three [3000 4000 5000]", slow)
	}
	if fmt.Sprint(fast) != "[700 800]" {
		t.Errorf("tm-fast durations = %v, want [700 800] (the pre-cutoff call excluded)", fast)
	}
}

// testFinishRunPersistsCostAndSource verifies the per-run cost + credential
// source summary round-trips, and that an UNPRICED run (empty currency) stores a
// NULL cost (GetRun.Cost == nil), distinct from a priced zero.
func testFinishRunPersistsCostAndSource(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "default", "")

	// Priced + tenant-sourced run.
	run1, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_cost_priced"})
	if err := s.FinishRun(ctx, run1.ID, store.RunCompleted, "end_turn",
		store.Usage{InputTokens: 10, Model: "m", Provider: "anthropic",
			Cost: 1.25, CostCurrency: "USD", CredentialSource: "tenant", CredentialScopeID: "tenant-x"}, ""); err != nil {
		t.Fatal(err)
	}
	got1, _ := s.GetRunByAgentID(ctx, "a_cost_priced")
	if got1.Cost == nil || *got1.Cost != 1.25 || got1.CostCurrency != "USD" {
		t.Errorf("priced cost = %v %q, want 1.25 USD", got1.Cost, got1.CostCurrency)
	}
	if got1.CredentialSource != "tenant" || got1.CredentialScopeID != "tenant-x" {
		t.Errorf("source = %q/%q, want tenant/tenant-x", got1.CredentialSource, got1.CredentialScopeID)
	}

	// Unpriced run (empty currency) → NULL cost.
	run2, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_cost_unpriced"})
	if err := s.FinishRun(ctx, run2.ID, store.RunCompleted, "end_turn",
		store.Usage{InputTokens: 10, Model: "m", Provider: "openai", CredentialSource: "operator"}, ""); err != nil {
		t.Fatal(err)
	}
	got2, _ := s.GetRunByAgentID(ctx, "a_cost_unpriced")
	if got2.Cost != nil {
		t.Errorf("unpriced cost = %v, want nil (NULL)", *got2.Cost)
	}
	if got2.CredentialSource != "operator" {
		t.Errorf("source = %q, want operator", got2.CredentialSource)
	}
}

// testRunCostSummary is the fix-9 store-contract check: RunCostSummary sums the
// per-call ledger, reports the priced currency, and distinguishes a priced run
// from an unpriced one (currency "" ⇒ the FinishRun caller stores a NULL cost).
// Runs on both backends (the sqlite unit + the postgres CI job).
func testRunCostSummary(t *testing.T, s store.Store) {
	ctx := context.Background()

	// Priced run: two calls at different costs → summed, currency reported, priced.
	if err := s.RecordCallUsage(ctx, store.TokenUsageRow{RunID: "rcs1", TenantID: "t", Provider: "p", Model: "m",
		CredentialSource: "operator", InputTokens: 10, Cost: 0.25, CostCurrency: "USD"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordCallUsage(ctx, store.TokenUsageRow{RunID: "rcs1", TenantID: "t", Provider: "p", Model: "m2",
		Iteration: 1, CredentialSource: "operator", InputTokens: 20, Cost: 0.75, CostCurrency: "USD"}); err != nil {
		t.Fatal(err)
	}
	cost, currency, priced, err := s.RunCostSummary(ctx, "rcs1")
	if err != nil {
		t.Fatalf("RunCostSummary(priced): %v", err)
	}
	if !priced || currency != "USD" || cost < 0.999 || cost > 1.001 {
		t.Errorf("priced run = (cost=%v currency=%q priced=%v), want (1.0,USD,true)", cost, currency, priced)
	}

	// Unpriced run: a row with no currency (NULL cost) → priced=false, currency "".
	if err := s.RecordCallUsage(ctx, store.TokenUsageRow{RunID: "rcs2", TenantID: "t", Provider: "p", Model: "x",
		CredentialSource: "operator", InputTokens: 5, CostCurrency: ""}); err != nil {
		t.Fatal(err)
	}
	cost2, currency2, priced2, err := s.RunCostSummary(ctx, "rcs2")
	if err != nil {
		t.Fatalf("RunCostSummary(unpriced): %v", err)
	}
	if priced2 || currency2 != "" || cost2 != 0 {
		t.Errorf("unpriced run = (cost=%v currency=%q priced=%v), want (0,\"\",false)", cost2, currency2, priced2)
	}

	// A run with no ledger rows at all → unpriced (never priced).
	_, cur3, priced3, err := s.RunCostSummary(ctx, "rcs-none")
	if err != nil {
		t.Fatalf("RunCostSummary(empty): %v", err)
	}
	if priced3 || cur3 != "" {
		t.Errorf("no-ledger run = (currency=%q priced=%v), want (\"\",false)", cur3, priced3)
	}
}

// testUsageReport exercises the RFC AV Phase 2 aggregation: grouping,
// tenant/window scoping, the operator-vs-tenant split, and the unpriced-call
// count. Rows are inserted directly (no run needed — token_usage has no FK).
func testUsageReport(t *testing.T, s store.Store) {
	ctx := context.Background()
	mk := func(tenant, source string, in int, cost float64, cur string) store.TokenUsageRow {
		return store.TokenUsageRow{
			RunID: "r_" + tenant + source, TenantID: tenant, Provider: "anthropic", Model: "m",
			CredentialSource: source, InputTokens: in, Cost: cost, CostCurrency: cur,
		}
	}
	rows := []store.TokenUsageRow{
		mk("A", "operator", 100, 1.0, "USD"),
		mk("A", "tenant", 200, 2.0, "USD"),
		mk("B", "operator", 400, 4.0, "USD"),
		// tenant A, operator, UNPRICED (empty currency) — counts tokens, no cost.
		{RunID: "r_unpriced", TenantID: "A", Provider: "openai", Model: "x",
			CredentialSource: "operator", InputTokens: 50, CostCurrency: ""},
	}
	for _, r := range rows {
		if err := s.RecordCallUsage(ctx, r); err != nil {
			t.Fatalf("RecordCallUsage: %v", err)
		}
	}

	sum := func(aggs []store.UsageAggregate, tenant, source, currency string) (in int64, cost float64, unpriced int64, found bool) {
		for _, a := range aggs {
			if a.TenantID == tenant && a.CredentialSource == source && a.Currency == currency {
				return a.InputTokens, a.Cost, a.UnpricedCalls, true
			}
		}
		return 0, 0, 0, false
	}

	// Group by (tenant, source), all tenants.
	all, err := s.UsageReport(ctx, store.UsageQuery{GroupBy: []store.UsageDimension{store.UsageByTenant, store.UsageBySource}})
	if err != nil {
		t.Fatalf("UsageReport: %v", err)
	}
	// A/operator splits by currency (fix-10 — never sum across currencies): the
	// priced USD row (100 tok, 1.0) and the unpriced '' row (50 tok, 1 unpriced) do
	// NOT merge into one 150-token row.
	if in, cost, unpriced, ok := sum(all, "A", "operator", "USD"); !ok || in != 100 || cost != 1.0 || unpriced != 0 {
		t.Errorf("A/operator/USD = (in=%d cost=%v unpriced=%d ok=%v), want (100,1,0,true)", in, cost, unpriced, ok)
	}
	if in, cost, unpriced, ok := sum(all, "A", "operator", ""); !ok || in != 50 || cost != 0 || unpriced != 1 {
		t.Errorf("A/operator/unpriced = (in=%d cost=%v unpriced=%d ok=%v), want (50,0,1,true)", in, cost, unpriced, ok)
	}
	if in, cost, _, ok := sum(all, "A", "tenant", "USD"); !ok || in != 200 || cost != 2.0 {
		t.Errorf("A/tenant = (%d,%v,%v), want (200,2,true)", in, cost, ok)
	}
	if in, cost, _, ok := sum(all, "B", "operator", "USD"); !ok || in != 400 || cost != 4.0 {
		t.Errorf("B/operator = (%d,%v,%v), want (400,4,true)", in, cost, ok)
	}

	// Tenant-scoped to A → no B rows.
	onlyA, _ := s.UsageReport(ctx, store.UsageQuery{TenantID: "A", GroupBy: []store.UsageDimension{store.UsageByTenant, store.UsageBySource}})
	for _, a := range onlyA {
		if a.TenantID == "B" {
			t.Errorf("tenant-scoped report leaked tenant B: %+v", a)
		}
	}

	// Operator bill = group by source, filter source=operator across all tenants:
	// cost 1.0 (A) + 4.0 (B) = 5.0. Sum across the operator's currency rows (only
	// the USD row carries cost; the '' unpriced row is 0).
	bySource, _ := s.UsageReport(ctx, store.UsageQuery{GroupBy: []store.UsageDimension{store.UsageBySource}})
	var opCost float64
	for _, a := range bySource {
		if a.CredentialSource == "operator" {
			opCost += a.Cost
		}
	}
	if opCost != 5.0 {
		t.Errorf("operator bill = %v, want 5.0", opCost)
	}
}

// testUsageReportPerCurrency is the fix-10 regression: UsageReport must never sum
// across currencies. Two priced calls in the SAME (tenant, source) bucket but with
// different currencies (USD + EUR) must yield TWO rows — one per currency, each
// with its own cost — not one row summing 1.5+2.5 under an arbitrary MAX label.
func testUsageReportPerCurrency(t *testing.T, s store.Store) {
	ctx := context.Background()
	rows := []store.TokenUsageRow{
		{RunID: "r_usd", TenantID: "MC", Provider: "anthropic", Model: "m",
			CredentialSource: "operator", InputTokens: 100, Cost: 1.5, CostCurrency: "USD"},
		{RunID: "r_eur", TenantID: "MC", Provider: "anthropic", Model: "m",
			CredentialSource: "operator", InputTokens: 200, Cost: 2.5, CostCurrency: "EUR"},
	}
	for _, r := range rows {
		if err := s.RecordCallUsage(ctx, r); err != nil {
			t.Fatalf("RecordCallUsage: %v", err)
		}
	}
	rep, err := s.UsageReport(ctx, store.UsageQuery{GroupBy: []store.UsageDimension{store.UsageByTenant, store.UsageBySource}})
	if err != nil {
		t.Fatalf("UsageReport: %v", err)
	}
	byCurrency := map[string]store.UsageAggregate{}
	for _, a := range rep {
		if a.TenantID == "MC" && a.CredentialSource == "operator" {
			byCurrency[a.Currency] = a
		}
	}
	if len(byCurrency) != 2 {
		t.Fatalf("MC/operator rows = %d, want 2 (one per currency): %+v", len(byCurrency), rep)
	}
	if a := byCurrency["USD"]; a.Cost != 1.5 || a.InputTokens != 100 {
		t.Errorf("USD row = (cost=%v in=%d), want (1.5,100)", a.Cost, a.InputTokens)
	}
	if a := byCurrency["EUR"]; a.Cost != 2.5 || a.InputTokens != 200 {
		t.Errorf("EUR row = (cost=%v in=%d), want (2.5,200)", a.Cost, a.InputTokens)
	}
}

// testUsageRollupAndPrune exercises RFC AV Phase 2b retention: old token_usage
// rows fold into usage_archive (same day+dims merge) and are deleted, the report
// unions archive + recent, and a re-run is a no-op (idempotent).
func testUsageRollupAndPrune(t *testing.T, s store.Store) {
	ctx := context.Background()
	old := time.Now().Add(-10 * 24 * time.Hour)
	recent := time.Now()
	mk := func(in int, cost float64, ts time.Time) store.TokenUsageRow {
		return store.TokenUsageRow{
			RunID: "r", TenantID: "A", Provider: "anthropic", Model: "m",
			CredentialSource: "operator", InputTokens: in, Cost: cost, CostCurrency: "USD", TS: ts,
		}
	}
	// Two OLD rows (same day + dims → merge in archive) + one RECENT row.
	for _, r := range []store.TokenUsageRow{mk(100, 1.0, old), mk(200, 2.0, old), mk(50, 0.5, recent)} {
		if err := s.RecordCallUsage(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	cutoff := time.Now().Add(-5 * 24 * time.Hour)
	pruned, err := s.RollupAndPruneUsage(ctx, cutoff)
	if err != nil {
		t.Fatalf("RollupAndPruneUsage: %v", err)
	}
	if pruned != 2 {
		t.Errorf("pruned = %d, want 2 (the two old rows)", pruned)
	}
	// Recent detail survives; old detail is gone.
	if rows, _ := s.TokenUsageForRun(ctx, "r"); len(rows) != 1 || rows[0].InputTokens != 50 {
		t.Errorf("token_usage after prune = %+v, want the single recent row", rows)
	}
	// Report unions archive (300 tok / 3.0 cost, 2 calls) + recent (50 / 0.5, 1):
	// 350 tokens, 3.5 cost, 3 calls.
	rep, _ := s.UsageReport(ctx, store.UsageQuery{GroupBy: []store.UsageDimension{store.UsageByTenant, store.UsageBySource}})
	if len(rep) != 1 {
		t.Fatalf("report rows = %d, want 1: %+v", len(rep), rep)
	}
	a := rep[0]
	if a.InputTokens != 350 || a.Cost != 3.5 || a.CallCount != 3 {
		t.Errorf("unioned report = (in=%d cost=%v calls=%d), want (350,3.5,3)", a.InputTokens, a.Cost, a.CallCount)
	}

	// Idempotent: a second prune of the same window moves nothing (old rows gone).
	if pruned2, _ := s.RollupAndPruneUsage(ctx, cutoff); pruned2 != 0 {
		t.Errorf("second prune = %d, want 0 (idempotent)", pruned2)
	}
	// And the archive didn't double-count.
	rep2, _ := s.UsageReport(ctx, store.UsageQuery{GroupBy: []store.UsageDimension{store.UsageByTenant, store.UsageBySource}})
	if len(rep2) != 1 || rep2[0].InputTokens != 350 {
		t.Errorf("report after idempotent re-run = %+v, want unchanged 350", rep2)
	}
}

// testUsageRowsWithNoRun holds every reader of the usage ledger to a row that
// names no run: a model call made outside one (a decision asked over the API),
// charged to a tenant and user with an empty run, session and agent. Each
// reader must count such a row exactly once under its tenant and user, never
// attach it to a run, and treat it like any other row when rolling up, pruning
// and seeding a budget.
func testUsageRowsWithNoRun(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, err := s.CreateSession(ctx, "acme", "router", "alice")
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_norun", UserID: "alice", TenantID: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	old := now.Add(-10 * 24 * time.Hour)
	rows := []store.TokenUsageRow{
		// A decision asked outside a run by acme/alice, priced and timed.
		{TenantID: "acme", UserID: "alice", Provider: "ollama", Model: "nimble", CredentialSource: "operator",
			InputTokens: 1116, OutputTokens: 4, Cost: 0.25, CostCurrency: "USD", TS: now, DurationMs: 900},
		// The same, by a caller with no user (no authentication), on a tenant's own key, unpriced.
		{TenantID: "acme", Provider: "ollama", Model: "nimble", CredentialSource: "tenant", InputTokens: 10, OutputTokens: 1, TS: now},
		// Another tenant's.
		{TenantID: "globex", UserID: "bob", Provider: "ollama", Model: "nimble", CredentialSource: "operator", InputTokens: 7, TS: now},
		// An old one, for the rollup.
		{TenantID: "acme", UserID: "alice", Provider: "ollama", Model: "nimble", CredentialSource: "operator",
			InputTokens: 50, Cost: 0.5, CostCurrency: "USD", TS: old},
		// A call inside a run, by the same user.
		{RunID: run.ID, SessionID: sess.ID, TenantID: "acme", UserID: "alice", AgentID: "a_norun", Provider: "anthropic", Model: "m",
			CredentialSource: "operator", InputTokens: 100, Cost: 1, CostCurrency: "USD", TS: now},
	}
	for _, r := range rows {
		if err := s.RecordCallUsage(ctx, r); err != nil {
			t.Fatalf("RecordCallUsage(%+v): %v", r, err)
		}
	}

	// The run's own rows: only the call made inside it.
	inRun, err := s.TokenUsageForRun(ctx, run.ID)
	if err != nil || len(inRun) != 1 || inRun[0].InputTokens != 100 {
		t.Errorf("the run's rows = %+v, %v; want only its own call", inRun, err)
	}
	// The rows with no run read back with every id empty.
	noRun, err := s.TokenUsageForRun(ctx, "")
	if err != nil || len(noRun) != 4 {
		t.Fatalf("rows with no run = %d, %v; want 4: %+v", len(noRun), err, noRun)
	}
	var noUser int
	for _, r := range noRun {
		if r.RunID != "" || r.SessionID != "" || r.AgentID != "" || r.ParentRunID != "" {
			t.Errorf("a row with no run reads back naming one: %+v", r)
		}
		if r.UserID == "" {
			noUser++
		}
	}
	if noUser != 1 {
		t.Errorf("%d rows read back with no user, want the 1 written without one", noUser)
	}

	// A run's cost is its own calls'. An empty id names no run, so it must not
	// sum every call made outside one.
	if cost, cur, priced, err := s.RunCostSummary(ctx, run.ID); err != nil || cost != 1 || cur != "USD" || !priced {
		t.Errorf("the run's cost = (%v, %q, %v), %v; want (1, USD, true)", cost, cur, priced, err)
	}
	if cost, cur, priced, err := s.RunCostSummary(ctx, ""); err != nil || cost != 0 || cur != "" || priced {
		t.Errorf("the cost of no run = (%v, %q, %v), %v; want (0, \"\", false)", cost, cur, priced, err)
	}

	// The report, by every dimension: each row counted once under its own
	// tenant and user.
	type key struct{ tenant, user, provider, model, source string }
	report := func(q store.UsageQuery) map[key]store.UsageAggregate {
		t.Helper()
		aggs, err := s.UsageReport(ctx, q)
		if err != nil {
			t.Fatalf("UsageReport(%+v): %v", q, err)
		}
		out := map[key]store.UsageAggregate{}
		for _, a := range aggs {
			k := key{a.TenantID, a.UserID, a.Provider, a.Model, a.CredentialSource}
			prev := out[k] // a group is split per currency; fold it back
			a.InputTokens += prev.InputTokens
			a.CallCount += prev.CallCount
			a.UnpricedCalls += prev.UnpricedCalls
			a.Cost += prev.Cost
			out[k] = a
		}
		return out
	}
	checkReport := func(when string) {
		t.Helper()
		byTenant := report(store.UsageQuery{GroupBy: []store.UsageDimension{store.UsageByTenant}})
		if a := byTenant[key{tenant: "acme"}]; a.InputTokens != 1116+10+50+100 || a.CallCount != 4 {
			t.Errorf("%s: acme = %d input tokens over %d calls, want 1276 over 4", when, a.InputTokens, a.CallCount)
		}
		if a := byTenant[key{tenant: "globex"}]; a.InputTokens != 7 || a.CallCount != 1 {
			t.Errorf("%s: globex = %d input tokens over %d calls, want 7 over 1", when, a.InputTokens, a.CallCount)
		}
		byUser := report(store.UsageQuery{TenantID: "acme", GroupBy: []store.UsageDimension{store.UsageByUser}})
		if a := byUser[key{user: "alice"}]; a.InputTokens != 1116+50+100 || a.CallCount != 3 {
			t.Errorf("%s: acme/alice = %d input tokens over %d calls, want 1266 over 3", when, a.InputTokens, a.CallCount)
		}
		if a := byUser[key{}]; a.InputTokens != 10 || a.CallCount != 1 || a.UnpricedCalls != 1 {
			t.Errorf("%s: acme with no user = %+v, want the one unpriced 10-token call", when, a)
		}
		if len(byUser) != 2 {
			t.Errorf("%s: acme's report by user has %d groups, want 2 (another tenant's rows leaked in?): %+v", when, len(byUser), byUser)
		}
		all := report(store.UsageQuery{GroupBy: []store.UsageDimension{
			store.UsageByTenant, store.UsageByUser, store.UsageByProvider, store.UsageByModel, store.UsageBySource}})
		if a := all[key{"acme", "alice", "ollama", "nimble", "operator"}]; a.InputTokens != 1116+50 || a.CallCount != 2 || a.Cost != 0.75 {
			t.Errorf("%s: acme/alice/ollama/nimble/operator = %d tokens, %d calls, cost %v; want 1166, 2, 0.75", when, a.InputTokens, a.CallCount, a.Cost)
		}
		if a := all[key{"acme", "", "ollama", "nimble", "tenant"}]; a.InputTokens != 10 || a.CallCount != 1 {
			t.Errorf("%s: the tenant-paid call = %+v, want 10 tokens over 1 call", when, a)
		}
		bySource := report(store.UsageQuery{GroupBy: []store.UsageDimension{store.UsageBySource}})
		if a := bySource[key{source: "tenant"}]; a.InputTokens != 10 {
			t.Errorf("%s: tenant-paid input tokens = %d, want 10", when, a.InputTokens)
		}
		if a := bySource[key{source: "operator"}]; a.InputTokens != 1116+7+50+100 {
			t.Errorf("%s: operator-paid input tokens = %d, want 1273", when, a.InputTokens)
		}
	}
	checkReport("before the rollup")

	// What seeds a budget counter at boot, and what a snapshot carries as
	// month-to-date: the same totals per (tenant, user). These are the two
	// reads the budget's month-to-date is computed from (limits.MonthToDate,
	// whose arithmetic over them is unit-tested in its own package): the ledger
	// since the month start by tenant and user, every token bucket counted, and
	// the month's carry — none, as nothing was restored into this store.
	month := old.Add(-24 * time.Hour)
	byPair, err := s.UsageReport(ctx, store.UsageQuery{From: month,
		GroupBy: []store.UsageDimension{store.UsageByTenant, store.UsageByUser}})
	if err != nil {
		t.Fatalf("UsageReport since the month start: %v", err)
	}
	mtd := map[key]int64{}
	for _, a := range byPair {
		mtd[key{tenant: a.TenantID, user: a.UserID}] += a.InputTokens + a.OutputTokens + a.CacheCreationTokens + a.CacheReadTokens
	}
	if carried, err := s.UsageCarryForMonth(ctx, month); err != nil || len(carried) != 0 {
		t.Errorf("the month's carry = %+v, %v; want none", carried, err)
	}
	for k, want := range map[key]int64{
		{tenant: "acme", user: "alice"}: 1116 + 4 + 50 + 100,
		{tenant: "acme"}:                11,
		{tenant: "globex", user: "bob"}: 7,
	} {
		if mtd[k] != want {
			t.Errorf("month-to-date for %+v = %d, want %d", k, mtd[k], want)
		}
	}

	// The boot seed of the throughput estimate reads timed rows whatever run
	// they name.
	timed, err := s.RecentCallTimings(ctx, now.Add(-time.Minute), 10)
	if err != nil {
		t.Fatalf("RecentCallTimings: %v", err)
	}
	var seen bool
	for _, r := range timed {
		if r.RunID == "" && r.Provider == "ollama" && r.Model == "nimble" && r.DurationMs == 900 && r.InputTokens == 1116 {
			seen = true
		}
	}
	if !seen {
		t.Errorf("the timed call with no run is missing from the recent timings: %+v", timed)
	}

	// The rollup folds the old row into the archive and prunes it; the report
	// still counts it, once.
	pruned, err := s.RollupAndPruneUsage(ctx, now.Add(-5*24*time.Hour))
	if err != nil || pruned != 1 {
		t.Fatalf("RollupAndPruneUsage = %d, %v; want the 1 old row", pruned, err)
	}
	if left, _ := s.TokenUsageForRun(ctx, ""); len(left) != 3 {
		t.Errorf("rows with no run after the prune = %d, want 3", len(left))
	}
	checkReport("after the rollup")

	// Deleting the run's session takes no ledger row with it, and certainly not
	// the rows that name no session.
	if err := s.DeleteSessionCascade(ctx, sess.ID); err != nil {
		t.Fatalf("DeleteSessionCascade: %v", err)
	}
	checkReport("after the session is deleted")
}

// testUsageReportArchiveWindowBoundary is the fix-3 regression: an intra-day
// `from` must still include the from-day's archived (day-bucketed) bucket. The
// archive stores period_start at UTC midnight, so comparing an intra-day `from`
// (e.g. 12:00) EXACTLY dropped the whole from-day bucket (period_start 00:00 <
// 12:00). The report floors the archive `from` bound to its UTC day. A row on an
// EARLIER day stays excluded — the floor extends only to the from-day, never
// under. Fails on the pre-fix code (from-day bucket dropped → 0 rows).
func testUsageReportArchiveWindowBoundary(t *testing.T, s store.Store) {
	ctx := context.Background()
	day := func(y int, m time.Month, d, h int) time.Time {
		return time.Date(y, m, d, h, 0, 0, 0, time.UTC)
	}
	// fromDay row (08:00, same UTC day as the intra-day `from` at 12:00) → its
	// bucket must be INCLUDED. priorDay row (the day before) → EXCLUDED.
	rows := []store.TokenUsageRow{
		{RunID: "r_fromday", TenantID: "WB", Provider: "p", Model: "m",
			CredentialSource: "operator", InputTokens: 100, Cost: 1.0, CostCurrency: "USD", TS: day(2026, 3, 15, 8)},
		{RunID: "r_priorday", TenantID: "WB", Provider: "p", Model: "m",
			CredentialSource: "operator", InputTokens: 999, Cost: 9.0, CostCurrency: "USD", TS: day(2026, 3, 14, 8)},
	}
	for _, r := range rows {
		if err := s.RecordCallUsage(ctx, r); err != nil {
			t.Fatalf("RecordCallUsage: %v", err)
		}
	}
	// Roll both rows into the day-bucketed archive (cutoff after both).
	if _, err := s.RollupAndPruneUsage(ctx, day(2026, 3, 16, 0)); err != nil {
		t.Fatalf("RollupAndPruneUsage: %v", err)
	}

	// Query with an intra-day `from` (12:00 on the from-day) — the from-day
	// bucket must survive; the prior day must not.
	rep, err := s.UsageReport(ctx, store.UsageQuery{
		From:    day(2026, 3, 15, 12),
		GroupBy: []store.UsageDimension{store.UsageByTenant},
	})
	if err != nil {
		t.Fatalf("UsageReport: %v", err)
	}
	if len(rep) != 1 {
		t.Fatalf("report rows = %d, want 1 (the from-day bucket): %+v", len(rep), rep)
	}
	if rep[0].InputTokens != 100 {
		t.Errorf("windowed archive report = %d tokens, want 100 (from-day bucket included, prior day excluded)", rep[0].InputTokens)
	}
}

// testTokenLimits exercises the RFC AW token_limits store: upsert (both tiers,
// then a re-upsert overwrite), get-all across scopes with nullable tiers, and
// delete. It also proves the NULL-vs-zero distinction survives the round-trip (a
// nil tier reads back nil, a zero tier reads back a real 0).
func testTokenLimits(t *testing.T, s store.Store) {
	ctx := context.Background()
	i64 := func(v int64) *int64 { return &v }

	all, err := s.TokenLimitsAll(ctx)
	if err != nil {
		t.Fatalf("TokenLimitsAll (empty): %v", err)
	}
	if len(all) != 0 {
		t.Fatalf("fresh store has %d limit rows, want 0", len(all))
	}

	// Operator-global: hard only (soft unset). Tenant: both. User: soft=0 (a
	// real zero, distinct from unset) + hard nil.
	rows := []store.TokenLimitRow{
		{TenantID: "", Scope: "operator", ScopeID: "", HardLimit: i64(1_000_000), UpdatedBy: "admin"},
		{TenantID: "acme", Scope: "tenant", ScopeID: "", SoftLimit: i64(500), HardLimit: i64(800), UpdatedBy: "admin"},
		{TenantID: "acme", Scope: "user", ScopeID: "u1", SoftLimit: i64(0), UpdatedBy: "op@acme"},
	}
	for _, r := range rows {
		if err := s.TokenLimitPut(ctx, r); err != nil {
			t.Fatalf("TokenLimitPut(%s/%s): %v", r.Scope, r.ScopeID, err)
		}
	}

	byKey := func() map[string]store.TokenLimitRow {
		got, err := s.TokenLimitsAll(ctx)
		if err != nil {
			t.Fatalf("TokenLimitsAll: %v", err)
		}
		m := make(map[string]store.TokenLimitRow, len(got))
		for _, r := range got {
			m[r.TenantID+"|"+r.Scope+"|"+r.ScopeID] = r
		}
		return m
	}

	m := byKey()
	if len(m) != 3 {
		t.Fatalf("got %d rows, want 3", len(m))
	}
	op := m["|operator|"]
	if op.SoftLimit != nil {
		t.Errorf("operator soft = %v, want nil (unset)", *op.SoftLimit)
	}
	if op.HardLimit == nil || *op.HardLimit != 1_000_000 {
		t.Errorf("operator hard = %v, want 1000000", op.HardLimit)
	}
	usr := m["acme|user|u1"]
	if usr.SoftLimit == nil || *usr.SoftLimit != 0 {
		t.Errorf("user soft = %v, want a real 0 (not nil)", usr.SoftLimit)
	}
	if usr.HardLimit != nil {
		t.Errorf("user hard = %v, want nil", *usr.HardLimit)
	}

	// Upsert overwrite: raise the tenant hard tier + clear its soft tier.
	if err := s.TokenLimitPut(ctx, store.TokenLimitRow{
		TenantID: "acme", Scope: "tenant", ScopeID: "", HardLimit: i64(2000), UpdatedBy: "admin2",
	}); err != nil {
		t.Fatalf("TokenLimitPut (overwrite): %v", err)
	}
	m = byKey()
	if len(m) != 3 {
		t.Fatalf("after overwrite got %d rows, want 3 (upsert must not insert a dup)", len(m))
	}
	tn := m["acme|tenant|"]
	if tn.SoftLimit != nil {
		t.Errorf("tenant soft after overwrite = %v, want nil (cleared)", *tn.SoftLimit)
	}
	if tn.HardLimit == nil || *tn.HardLimit != 2000 {
		t.Errorf("tenant hard after overwrite = %v, want 2000", tn.HardLimit)
	}
	if tn.UpdatedBy != "admin2" {
		t.Errorf("tenant updated_by = %q, want admin2", tn.UpdatedBy)
	}

	// Delete the user row → unlimited again. Deleting a missing row is a no-op.
	if err := s.TokenLimitDelete(ctx, "acme", "user", "u1"); err != nil {
		t.Fatalf("TokenLimitDelete: %v", err)
	}
	if err := s.TokenLimitDelete(ctx, "acme", "user", "nope"); err != nil {
		t.Fatalf("TokenLimitDelete (absent) should be a no-op: %v", err)
	}
	m = byKey()
	if _, ok := m["acme|user|u1"]; ok {
		t.Error("user row still present after delete")
	}
	if len(m) != 2 {
		t.Fatalf("after delete got %d rows, want 2", len(m))
	}
}

// testSnapshotRestoreVolumeDefKeepsLiveRow: restored volume rows land under
// their own tenant with both timestamps, SnapshotReadVolumeDefs returns every
// tenant's in (tenant_id, name) order, and a restore onto a (tenant, name)
// the target already holds leaves the live row's path and mode alone.
func testSnapshotRestoreVolumeDefKeepsLiveRow(t *testing.T, s store.Store) {
	ctx := context.Background()
	created := time.Date(2026, 9, 1, 2, 3, 4, 0, time.UTC)
	updated := created.Add(time.Hour)
	body := func(path, mode string) json.RawMessage {
		return json.RawMessage(`{"path":"` + path + `","mode":"` + mode + `"}`)
	}
	for _, r := range []store.VolumeDefRow{
		{TenantID: "beta", Name: "data", Definition: body("/root/beta/data", "ro"), CreatedAt: created, UpdatedAt: updated},
		{TenantID: "", Name: "shared", Definition: body("/root/_shared/shared", "rw"), CreatedAt: created, UpdatedAt: updated},
		{TenantID: "acme", Name: "data", Definition: body("/root/acme/data", "rw"), CreatedAt: created, UpdatedAt: updated},
	} {
		inserted, err := s.SnapshotRestoreVolumeDef(ctx, r)
		if err != nil || !inserted {
			t.Fatalf("restore %s/%s: inserted=%v err=%v, want inserted", r.TenantID, r.Name, inserted, err)
		}
	}
	if _, err := s.VolumeDefCreate(ctx, store.VolumeDefRow{TenantID: "live", Name: "data", Definition: body("/root/live/data", "rw")}); err != nil {
		t.Fatalf("VolumeDefCreate: %v", err)
	}
	inserted, err := s.SnapshotRestoreVolumeDef(ctx, store.VolumeDefRow{TenantID: "live", Name: "data",
		Definition: body("/elsewhere", "ro"), CreatedAt: created, UpdatedAt: updated})
	if err != nil || inserted {
		t.Fatalf("restore onto a live volume: inserted=%v err=%v, want not inserted", inserted, err)
	}

	rows, err := s.SnapshotReadVolumeDefs(ctx)
	if err != nil {
		t.Fatalf("SnapshotReadVolumeDefs: %v", err)
	}
	var order []string
	for _, r := range rows {
		order = append(order, r.TenantID+"/"+r.Name)
	}
	if got, want := strings.Join(order, ","), "/shared,acme/data,beta/data,live/data"; got != want {
		t.Fatalf("read order = %s, want %s", got, want)
	}
	var b struct{ Path, Mode string }
	if err := json.Unmarshal(rows[2].Definition, &b); err != nil || b.Path != "/root/beta/data" || b.Mode != "ro" {
		t.Errorf("beta's body = %+v (err %v), want its own path and ro", b, err)
	}
	if !rows[2].CreatedAt.Equal(created) || !rows[2].UpdatedAt.Equal(updated) {
		t.Errorf("beta's timestamps = %v/%v, want %v/%v", rows[2].CreatedAt, rows[2].UpdatedAt, created, updated)
	}
	live, err := s.VolumeDefGetByName(ctx, "live", "data")
	if err != nil {
		t.Fatalf("VolumeDefGetByName: %v", err)
	}
	if err := json.Unmarshal(live.Definition, &b); err != nil || b.Path != "/root/live/data" || b.Mode != "rw" {
		t.Errorf("live volume = %+v (err %v), want its own path and rw: the live row stands", b, err)
	}
}

// testSnapshotMemoryPendingRestoreKeepsLiveRow: the snapshot read returns only
// UN-DRAINED queue rows, every tenant's and target's in drain order; a
// restored row lands un-drained with every identity column kept and is what
// the target's drain hands out; and a row already on the id is left alone —
// in particular one the target has already drained stays drained, so a
// re-restore never queues the same work twice.
func testSnapshotMemoryPendingRestoreKeepsLiveRow(t *testing.T, s store.Store) {
	ctx := context.Background()
	base := time.Date(2026, 9, 1, 2, 3, 4, 0, time.UTC)
	restored := []store.MemoryPendingRow{
		{ID: "mp_beta_user", TenantID: "beta", Scope: store.MemoryScopeUser, ScopeID: "alice",
			Payload: json.RawMessage(`{"messages":[{"role":"user","content":"beta alice"}]}`),
			Origin:  store.PendingOriginCompaction, SourceSessionID: "sess-b", SourceRunID: "run-b", CreatedAt: base},
		{ID: "mp_op_agent", TenantID: "", Scope: store.MemoryScopeAgent, ScopeID: "helper",
			Payload: json.RawMessage(`{"messages":[{"role":"user","content":"operator agent"}]}`), CreatedAt: base.Add(time.Second)},
		{ID: "mp_acme_user_2", TenantID: "acme", Scope: store.MemoryScopeUser, ScopeID: "alice",
			Payload: json.RawMessage(`{"messages":[{"role":"user","content":"acme second"}]}`),
			Origin:  store.PendingOriginAgentExplicit, CreatedAt: base.Add(2 * time.Second)},
		{ID: "mp_acme_user_1", TenantID: "acme", Scope: store.MemoryScopeUser, ScopeID: "alice",
			Payload: json.RawMessage(`{"messages":[{"role":"user","content":"acme first"}]}`),
			Origin:  store.PendingOriginAgentExplicit, SourceSessionID: "sess-a", SourceRunID: "run-a", CreatedAt: base.Add(time.Second)},
	}
	for _, r := range restored {
		// DrainedAt on input must be ignored: a restored row is work to do.
		r.DrainedAt = base
		inserted, err := s.SnapshotRestoreMemoryPending(ctx, r)
		if err != nil || !inserted {
			t.Fatalf("restore %s: inserted=%v err=%v, want inserted", r.ID, inserted, err)
		}
	}
	if inserted, err := s.SnapshotRestoreMemoryPending(ctx, restored[0]); err != nil || inserted {
		t.Fatalf("re-restore %s: inserted=%v err=%v, want not inserted", restored[0].ID, inserted, err)
	}

	// A live row the target already DRAINED, on an id the snapshot also holds.
	live := store.MemoryPendingRow{ID: "mp_live", TenantID: "acme", Scope: store.MemoryScopeUser, ScopeID: "bob",
		Payload: json.RawMessage(`{"messages":[{"role":"user","content":"live"}]}`)}
	if err := s.MemoryPendingEnqueue(ctx, live); err != nil {
		t.Fatalf("enqueue live: %v", err)
	}
	if err := s.MemoryPendingAck(ctx, "acme", store.MemoryScopeUser, "bob", []string{"mp_live"}); err != nil {
		t.Fatalf("ack live: %v", err)
	}
	inserted, err := s.SnapshotRestoreMemoryPending(ctx, store.MemoryPendingRow{ID: "mp_live", TenantID: "acme",
		Scope: store.MemoryScopeUser, ScopeID: "bob", Payload: json.RawMessage(`{"messages":[{"role":"user","content":"snapshot"}]}`), CreatedAt: base})
	if err != nil || inserted {
		t.Fatalf("restore onto a live drained row: inserted=%v err=%v, want not inserted", inserted, err)
	}
	got, err := s.MemoryPendingGet(ctx, "acme", store.MemoryScopeUser, "bob", "mp_live")
	if err != nil {
		t.Fatalf("MemoryPendingGet live: %v", err)
	}
	if got.DrainedAt.IsZero() || !jsonEqual(got.Payload, `{"messages":[{"role":"user","content":"live"}]}`) {
		t.Errorf("live row after restore = drained %v payload %s; want still drained with its own payload", got.DrainedAt, got.Payload)
	}

	rows, err := s.SnapshotReadMemoryPending(ctx)
	if err != nil {
		t.Fatalf("SnapshotReadMemoryPending: %v", err)
	}
	var order []string
	for _, r := range rows {
		order = append(order, r.ID)
		if !r.DrainedAt.IsZero() {
			t.Errorf("%s read with drained_at %v; the snapshot read returns un-drained rows only", r.ID, r.DrainedAt)
		}
	}
	// (tenant, scope, scope_id, created_at, id): "" < acme < beta; the drained
	// live row is absent.
	if got, want := strings.Join(order, ","), "mp_op_agent,mp_acme_user_1,mp_acme_user_2,mp_beta_user"; got != want {
		t.Fatalf("read order = %s, want %s", got, want)
	}
	byID := map[string]store.MemoryPendingRow{}
	for _, r := range rows {
		byID[r.ID] = r
	}
	for _, want := range restored {
		r := byID[want.ID]
		if r.TenantID != want.TenantID || r.Scope != want.Scope || r.ScopeID != want.ScopeID ||
			r.Origin != want.Origin || r.SourceSessionID != want.SourceSessionID || r.SourceRunID != want.SourceRunID ||
			!r.CreatedAt.Equal(want.CreatedAt) || !jsonEqual(r.Payload, string(want.Payload)) {
			t.Errorf("%s read back as %+v, want %+v", want.ID, r, want)
		}
	}

	// The target's own drain hands the restored rows out, oldest-first.
	drained, err := s.MemoryPendingDrain(ctx, "acme", store.MemoryScopeUser, "alice", 10)
	if err != nil {
		t.Fatalf("MemoryPendingDrain: %v", err)
	}
	if len(drained) != 2 || drained[0].ID != "mp_acme_user_1" || drained[1].ID != "mp_acme_user_2" {
		t.Errorf("drain of acme/alice = %+v, want the two restored rows oldest-first", drained)
	}
}

// testSnapshotRestoreDirentKeepsLiveRow: a restored Path-tree entry lands at
// its full coordinate with its kind, ref and BOTH timestamps; the snapshot read
// returns every tenant's and tree's entries in (tenant, scope, scope_id,
// parent_path, name) order; and an entry already on the coordinate — even one
// naming something else — is left exactly as it was.
func testSnapshotRestoreDirentKeepsLiveRow(t *testing.T, s store.Store) {
	ctx := context.Background()
	created := time.Date(2026, 8, 1, 2, 3, 4, 0, time.UTC)
	updated := created.Add(90 * time.Minute)
	restored := []store.DirentRow{
		{TenantID: "beta", Scope: "user", ScopeID: "alice", ParentPath: "/docs/", Name: "plan", Kind: "document",
			ResourceRef: json.RawMessage(`{"document_id":"doc-beta"}`), CreatedAt: created, UpdatedAt: updated},
		{TenantID: "", Scope: "agent", ScopeID: "helper", ParentPath: "/", Name: "notes", Kind: "memory_entry",
			ResourceRef: json.RawMessage(`{"scope":"agent","scope_id":"helper","key":"k1","facet":"kv"}`), CreatedAt: created, UpdatedAt: updated},
		{TenantID: "acme", Scope: "tenant", ScopeID: "", ParentPath: "/vol/", Name: "data", Kind: "volume_mount",
			ResourceRef: json.RawMessage(`{"volume_name":"data","mode":"rw"}`), CreatedAt: created, UpdatedAt: updated},
		{TenantID: "acme", Scope: "user", ScopeID: "alice", ParentPath: "/", Name: "empty", Kind: "directory",
			CreatedAt: created, UpdatedAt: updated},
	}
	for _, r := range restored {
		inserted, err := s.SnapshotRestoreDirent(ctx, r)
		if err != nil || !inserted {
			t.Fatalf("restore %s%s: inserted=%v err=%v, want inserted", r.ParentPath, r.Name, inserted, err)
		}
	}
	if inserted, err := s.SnapshotRestoreDirent(ctx, restored[0]); err != nil || inserted {
		t.Fatalf("re-restore: inserted=%v err=%v, want not inserted", inserted, err)
	}

	// A live name on a coordinate the snapshot also holds, naming a different
	// document: it stands, ref and updated_at untouched.
	live, err := s.DirentCreate(ctx, store.DirentRow{TenantID: "acme", Scope: "user", ScopeID: "alice",
		ParentPath: "/docs/", Name: "plan", Kind: "document", ResourceRef: json.RawMessage(`{"document_id":"doc-live"}`)})
	if err != nil {
		t.Fatalf("DirentCreate live: %v", err)
	}
	inserted, err := s.SnapshotRestoreDirent(ctx, store.DirentRow{TenantID: "acme", Scope: "user", ScopeID: "alice",
		ParentPath: "/docs/", Name: "plan", Kind: "document", ResourceRef: json.RawMessage(`{"document_id":"doc-snapshot"}`),
		CreatedAt: created, UpdatedAt: updated})
	if err != nil || inserted {
		t.Fatalf("restore onto a live name: inserted=%v err=%v, want not inserted", inserted, err)
	}
	got, err := s.DirentGet(ctx, "acme", "user", "alice", "/docs/", "plan")
	if err != nil {
		t.Fatalf("DirentGet live: %v", err)
	}
	if !jsonEqual(got.ResourceRef, `{"document_id":"doc-live"}`) || !got.UpdatedAt.Equal(live.UpdatedAt) {
		t.Errorf("live name after restore = %s updated %v; want doc-live, updated %v", got.ResourceRef, got.UpdatedAt, live.UpdatedAt)
	}

	rows, err := s.SnapshotReadDirents(ctx)
	if err != nil {
		t.Fatalf("SnapshotReadDirents: %v", err)
	}
	var order []string
	for _, r := range rows {
		order = append(order, r.TenantID+"|"+r.Scope+"|"+r.ScopeID+"|"+r.ParentPath+r.Name)
	}
	want := "|agent|helper|/notes," +
		"acme|tenant||/vol/data," +
		"acme|user|alice|/empty," + // parent "/" sorts before "/docs/"
		"acme|user|alice|/docs/plan," +
		"beta|user|alice|/docs/plan"
	if got := strings.Join(order, ","); got != want {
		t.Fatalf("read order = %s\nwant           %s", got, want)
	}
	for _, w := range restored {
		r, err := s.DirentGet(ctx, w.TenantID, w.Scope, w.ScopeID, w.ParentPath, w.Name)
		if err != nil {
			t.Fatalf("DirentGet %s%s: %v", w.ParentPath, w.Name, err)
		}
		wantRef := string(w.ResourceRef)
		if wantRef == "" {
			wantRef = "{}"
		}
		if r.Kind != w.Kind || !jsonEqual(r.ResourceRef, wantRef) || !r.CreatedAt.Equal(w.CreatedAt) || !r.UpdatedAt.Equal(w.UpdatedAt) {
			t.Errorf("%s%s read back as %+v, want %+v", w.ParentPath, w.Name, r, w)
		}
	}
}

// testMemoryPendingPruneDrainedRemovesOnlyOldDrainedRows: three queued rows in
// two tenants; one acked before the cutoff, one acked after it, one never acked.
// The prune removes exactly the first. The undrained row is enqueued with the
// OLDEST created_at, so a prune that keyed on created_at instead of drained_at
// would take it.
func testMemoryPendingPruneDrainedRemovesOnlyOldDrainedRows(t *testing.T, s store.Store) {
	ctx := context.Background()
	old := time.Now().UTC().Add(-30 * 24 * time.Hour)
	enqueue := func(id, tenant, scopeID string, createdAt time.Time) {
		t.Helper()
		if err := s.MemoryPendingEnqueue(ctx, store.MemoryPendingRow{ID: id, TenantID: tenant,
			Scope: store.MemoryScopeUser, ScopeID: scopeID, Payload: json.RawMessage(`{"m":"hi"}`),
			CreatedAt: createdAt}); err != nil {
			t.Fatalf("MemoryPendingEnqueue %s: %v", id, err)
		}
	}
	enqueue("mp_undrained", "acme", "alice", old)
	enqueue("mp_drained_early", "acme", "alice", old.Add(time.Minute))
	enqueue("mp_drained_late", "globex", "bob", old.Add(2*time.Minute))

	// drained_at is stamped by the ack from the clock, so the cutoff is taken
	// between the two acks. The sleeps keep both stamps clear of the cutoff even
	// after Postgres rounds them to microseconds.
	if err := s.MemoryPendingAck(ctx, "acme", store.MemoryScopeUser, "alice", []string{"mp_drained_early"}); err != nil {
		t.Fatalf("ack early: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	cutoff := time.Now()
	time.Sleep(20 * time.Millisecond)
	if err := s.MemoryPendingAck(ctx, "globex", store.MemoryScopeUser, "bob", []string{"mp_drained_late"}); err != nil {
		t.Fatalf("ack late: %v", err)
	}

	n, err := s.MemoryPendingPruneDrained(ctx, cutoff, 100)
	if err != nil {
		t.Fatalf("MemoryPendingPruneDrained: %v", err)
	}
	if n != 1 {
		t.Errorf("pruned %d rows, want 1 (only the row drained before the cutoff)", n)
	}
	exists := func(tenant, scopeID, id string) bool {
		t.Helper()
		_, err := s.MemoryPendingGet(ctx, tenant, store.MemoryScopeUser, scopeID, id)
		if err == nil {
			return true
		}
		var nf *store.ErrNotFound
		if !errors.As(err, &nf) {
			t.Fatalf("MemoryPendingGet %s: %v", id, err)
		}
		return false
	}
	if exists("acme", "alice", "mp_drained_early") {
		t.Error("mp_drained_early survived: a row drained before the cutoff must be pruned")
	}
	if !exists("globex", "bob", "mp_drained_late") {
		t.Error("mp_drained_late was pruned: a row drained after the cutoff must stay")
	}
	if !exists("acme", "alice", "mp_undrained") {
		t.Error("mp_undrained was pruned: an undrained row must never be pruned")
	}

	// A cutoff in the future takes the remaining drained row (in another
	// tenant, so the prune is not tenant-confined) and still spares the
	// undrained one. limit bounds the batch.
	enqueue("mp_drained_extra", "acme", "alice", old.Add(3*time.Minute))
	if err := s.MemoryPendingAck(ctx, "acme", store.MemoryScopeUser, "alice", []string{"mp_drained_extra"}); err != nil {
		t.Fatalf("ack extra: %v", err)
	}
	future := time.Now().Add(time.Hour)
	if n, err := s.MemoryPendingPruneDrained(ctx, future, 1); err != nil || n != 1 {
		t.Fatalf("prune(limit=1) = (%d, %v), want (1, nil): limit must bound the batch", n, err)
	}
	if n, err := s.MemoryPendingPruneDrained(ctx, future, 100); err != nil || n != 1 {
		t.Fatalf("second prune = (%d, %v), want (1, nil)", n, err)
	}
	if n, err := s.MemoryPendingPruneDrained(ctx, future, 100); err != nil || n != 0 {
		t.Fatalf("prune of an already-pruned queue = (%d, %v), want (0, nil)", n, err)
	}
	if !exists("acme", "alice", "mp_undrained") {
		t.Error("mp_undrained was pruned by a future cutoff: an undrained row must never be pruned")
	}
	drain, err := s.MemoryPendingDrain(ctx, "acme", store.MemoryScopeUser, "alice", 10)
	if err != nil {
		t.Fatalf("MemoryPendingDrain: %v", err)
	}
	if len(drain) != 1 || drain[0].ID != "mp_undrained" {
		t.Errorf("drain after prune = %v, want only mp_undrained", drain)
	}
}

// testMemoryPendingTargets: the scope ids with undrained work under one exact
// (tenant, scope) — another tenant's, another scope's and a drained row's
// targets are not listed — each once, longest-waiting first, capped.
func testMemoryPendingTargets(t *testing.T, s store.Store) {
	ctx := context.Background()
	base := time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC)
	enqueue := func(id, tenant string, scope store.MemoryScope, scopeID string, at time.Time) {
		t.Helper()
		if err := s.MemoryPendingEnqueue(ctx, store.MemoryPendingRow{ID: id, TenantID: tenant, Scope: scope, ScopeID: scopeID,
			Payload: json.RawMessage(`{}`), CreatedAt: at}); err != nil {
			t.Fatalf("enqueue %s: %v", id, err)
		}
	}
	enqueue("t_bob_new", "acme", store.MemoryScopeUser, "bob", base.Add(3*time.Minute))
	enqueue("t_carol", "acme", store.MemoryScopeUser, "carol", base.Add(2*time.Minute))
	enqueue("t_bob_old", "acme", store.MemoryScopeUser, "bob", base.Add(time.Minute))
	enqueue("t_dave_drained", "acme", store.MemoryScopeUser, "dave", base)
	enqueue("t_other_tenant", "beta", store.MemoryScopeUser, "erin", base)
	enqueue("t_operator", "", store.MemoryScopeUser, "frank", base)
	enqueue("t_agent_scope", "acme", store.MemoryScopeAgent, "helper", base)
	if err := s.MemoryPendingAck(ctx, "acme", store.MemoryScopeUser, "dave", []string{"t_dave_drained"}); err != nil {
		t.Fatalf("ack: %v", err)
	}

	got, err := s.MemoryPendingTargets(ctx, "acme", store.MemoryScopeUser, 10)
	if err != nil {
		t.Fatalf("MemoryPendingTargets: %v", err)
	}
	if strings.Join(got, ",") != "bob,carol" {
		t.Errorf("acme/user targets = %v, want [bob carol] (bob waiting since his oldest row)", got)
	}
	got, err = s.MemoryPendingTargets(ctx, "", store.MemoryScopeUser, 10)
	if err != nil || strings.Join(got, ",") != "frank" {
		t.Errorf("operator-layer targets = %v (err %v), want [frank] only: the tenant match is exact", got, err)
	}
	got, err = s.MemoryPendingTargets(ctx, "acme", store.MemoryScopeUser, 1)
	if err != nil || strings.Join(got, ",") != "bob" {
		t.Errorf("capped targets = %v (err %v), want [bob]", got, err)
	}

	// Across tenants: every tenant's targets (the operator layer's included),
	// each (tenant, scope_id) once, longest-waiting first with ties broken by
	// tenant then scope_id; still no drained row and no other scope.
	enqueue("t_beta_bob", "beta", store.MemoryScopeUser, "bob", base.Add(4*time.Minute))
	all, err := s.MemoryPendingTargetsAllTenants(ctx, store.MemoryScopeUser, 10)
	if err != nil {
		t.Fatalf("MemoryPendingTargetsAllTenants: %v", err)
	}
	render := func(ts []store.MemoryPendingTarget) string {
		parts := make([]string, 0, len(ts))
		for _, tgt := range ts {
			parts = append(parts, tgt.TenantID+"/"+tgt.ScopeID)
		}
		return strings.Join(parts, ",")
	}
	if want := "/frank,beta/erin,acme/bob,acme/carol,beta/bob"; render(all) != want {
		t.Errorf("all-tenant targets = %s, want %s", render(all), want)
	}
	all, err = s.MemoryPendingTargetsAllTenants(ctx, store.MemoryScopeUser, 2)
	if err != nil || render(all) != "/frank,beta/erin" {
		t.Errorf("capped all-tenant targets = %s (err %v), want /frank,beta/erin", render(all), err)
	}
}

// testSnapshotRestoreTokenLimitKeepsLiveRow: a restored budget lands with its
// own updated_at and nullable tiers intact, and a second restore onto a key
// that already holds a (newer) budget leaves that budget alone.
func testSnapshotRestoreTokenLimitKeepsLiveRow(t *testing.T, s store.Store) {
	ctx := context.Background()
	i64 := func(v int64) *int64 { return &v }
	at := time.Date(2026, 9, 3, 4, 5, 6, 0, time.UTC)

	inserted, err := s.SnapshotRestoreTokenLimit(ctx, store.TokenLimitRow{
		TenantID: "acme", Scope: "user", ScopeID: "u1", SoftLimit: i64(0), UpdatedAt: at, UpdatedBy: "src-admin",
	})
	if err != nil || !inserted {
		t.Fatalf("first restore: inserted=%v err=%v, want inserted", inserted, err)
	}
	if err := s.TokenLimitPut(ctx, store.TokenLimitRow{
		TenantID: "acme", Scope: "tenant", HardLimit: i64(900), UpdatedBy: "live-admin",
	}); err != nil {
		t.Fatalf("TokenLimitPut: %v", err)
	}
	inserted, err = s.SnapshotRestoreTokenLimit(ctx, store.TokenLimitRow{
		TenantID: "acme", Scope: "tenant", HardLimit: i64(5), UpdatedAt: at, UpdatedBy: "src-admin",
	})
	if err != nil || inserted {
		t.Fatalf("restore onto a live budget: inserted=%v err=%v, want not inserted", inserted, err)
	}

	all, err := s.TokenLimitsAll(ctx)
	if err != nil {
		t.Fatalf("TokenLimitsAll: %v", err)
	}
	got := map[string]store.TokenLimitRow{}
	for _, r := range all {
		got[r.TenantID+"|"+r.Scope+"|"+r.ScopeID] = r
	}
	u := got["acme|user|u1"]
	if u.SoftLimit == nil || *u.SoftLimit != 0 || u.HardLimit != nil {
		t.Errorf("restored user tiers = soft %v hard %v, want a real 0 and unset", u.SoftLimit, u.HardLimit)
	}
	if !u.UpdatedAt.Equal(at) || u.UpdatedBy != "src-admin" {
		t.Errorf("restored user row updated %v by %q, want %v by src-admin", u.UpdatedAt, u.UpdatedBy, at)
	}
	tn := got["acme|tenant|"]
	if tn.HardLimit == nil || *tn.HardLimit != 900 || tn.UpdatedBy != "live-admin" {
		t.Errorf("live tenant budget = hard %v by %q, want 900 by live-admin (the live row stands)", tn.HardLimit, tn.UpdatedBy)
	}
}

// testUsageCarryKeepsTheMaximum: a carry raise stores max(stored, incoming)
// and reports the growth, so a re-restore adds nothing and a later, larger
// snapshot raises the value by the difference; rows are per month; the
// subject delete removes every month of one subject and nobody else's.
func testUsageCarryKeepsTheMaximum(t *testing.T, s store.Store) {
	ctx := context.Background()
	sep := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	aug := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	raise := func(tenant, user string, month time.Time, tokens int64) int64 {
		t.Helper()
		grew, err := s.UsageCarryRaise(ctx, store.UsageCarryRow{TenantID: tenant, UserID: user, Month: month, Tokens: tokens})
		if err != nil {
			t.Fatalf("UsageCarryRaise(%s/%s %s %d): %v", tenant, user, month.Format("2006-01"), tokens, err)
		}
		return grew
	}

	if grew := raise("acme", "u1", sep, 900); grew != 900 {
		t.Errorf("first raise grew %d, want 900", grew)
	}
	if grew := raise("acme", "u1", sep, 900); grew != 0 {
		t.Errorf("the same raise again grew %d, want 0 (idempotent)", grew)
	}
	if grew := raise("acme", "u1", sep, 400); grew != 0 {
		t.Errorf("a smaller raise grew %d, want 0 (the maximum stands)", grew)
	}
	if grew := raise("acme", "u1", sep, 1000); grew != 100 {
		t.Errorf("a larger raise grew %d, want 100 (raised to, not added)", grew)
	}
	raise("acme", "", sep, 7) // a run with no user
	raise("acme", "u1", aug, 50)
	raise("other", "u1", sep, 3)
	if grew, err := s.UsageCarryRaise(ctx, store.UsageCarryRow{TenantID: "acme", UserID: "u2", Month: sep}); err != nil || grew != 0 {
		t.Errorf("a zero raise: grew=%d err=%v, want a no-op", grew, err)
	}
	if _, err := s.UsageCarryRaise(ctx, store.UsageCarryRow{TenantID: "acme", UserID: "u2", Month: sep, Tokens: -1}); err == nil {
		t.Error("a negative raise was accepted")
	}

	rows, err := s.UsageCarryForMonth(ctx, sep)
	if err != nil {
		t.Fatalf("UsageCarryForMonth: %v", err)
	}
	got := map[string]int64{}
	for _, r := range rows {
		if !r.Month.Equal(sep) {
			t.Errorf("row %s/%s month %v, want %v", r.TenantID, r.UserID, r.Month, sep)
		}
		got[r.TenantID+"|"+r.UserID] = r.Tokens
	}
	want := map[string]int64{"acme|u1": 1000, "acme|": 7, "other|u1": 3}
	if len(got) != len(want) {
		t.Errorf("September rows = %v, want %v (August must not appear, a zero raise must not insert)", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("September %s = %d, want %d", k, got[k], v)
		}
	}

	if n, err := s.UsageCarryCountSubject(ctx, "acme", "u1"); err != nil || n != 2 {
		t.Errorf("count acme/u1 = %d (err %v), want 2 (both months)", n, err)
	}
	if n, err := s.UsageCarryDeleteSubject(ctx, "acme", "u1"); err != nil || n != 2 {
		t.Errorf("delete acme/u1 removed %d (err %v), want 2", n, err)
	}
	if n, err := s.UsageCarryCountSubject(ctx, "acme", "u1"); err != nil || n != 0 {
		t.Errorf("count acme/u1 after delete = %d (err %v), want 0", n, err)
	}
	if n, err := s.UsageCarryCountSubject(ctx, "other", "u1"); err != nil || n != 1 {
		t.Errorf("another tenant's same subject = %d (err %v), want 1 (untouched)", n, err)
	}
}

// testSnapshotScheduleRestoreKeepsLiveRows: a restored schedule def, active
// pointer and run state land with every column as given; a second restore
// onto the same keys leaves the live rows alone (a re-restore never resets a
// fire count); a different def on a live (tenant, name, version) is an error,
// not a silent skip; and run state for a def the target does not have is
// refused rather than orphaned.
func testSnapshotScheduleRestoreKeepsLiveRows(t *testing.T, s store.Store) {
	ctx := context.Background()
	created := time.Date(2026, 9, 3, 4, 5, 6, 0, time.UTC)
	parent := store.ScheduleDefRow{
		DefID: "sd_parent", TenantID: "acme", Name: "digest", Version: 1, CreatedAt: created,
		Definition:  json.RawMessage(`{"agent":"a","schedule":"@hourly","max_fires":5}`),
		Description: "p", CreatedByAgentID: "ag", CreatedByRunID: "run1", BootstrappedFromStatic: true,
	}
	child := store.ScheduleDefRow{
		DefID: "sd_child", TenantID: "acme", Name: "digest", Version: 2, ParentDefID: "sd_parent",
		CreatedAt: created.Add(time.Minute), Retired: true,
		Definition: json.RawMessage(`{"agent":"a","schedule":"@daily"}`),
	}
	for _, r := range []store.ScheduleDefRow{parent, child} {
		inserted, err := s.SnapshotRestoreScheduleDef(ctx, r)
		if err != nil || !inserted {
			t.Fatalf("restore %s: inserted=%v err=%v, want inserted", r.DefID, inserted, err)
		}
	}
	if inserted, err := s.SnapshotRestoreScheduleDef(ctx, parent); err != nil || inserted {
		t.Errorf("re-restore of the same def: inserted=%v err=%v, want a silent no-op", inserted, err)
	}
	clash := parent
	clash.DefID = "sd_clash"
	if inserted, err := s.SnapshotRestoreScheduleDef(ctx, clash); err == nil || inserted {
		t.Errorf("a different def on a live (tenant, name, version): inserted=%v err=%v, want an error", inserted, err)
	}

	got, err := s.ScheduleDefGet(ctx, "sd_child")
	if err != nil {
		t.Fatalf("ScheduleDefGet: %v", err)
	}
	if got.ParentDefID != "sd_parent" || !got.Retired || got.Version != 2 || !got.CreatedAt.Equal(child.CreatedAt) {
		t.Errorf("restored child = parent %q retired %v version %d created %v; want sd_parent, true, 2, %v",
			got.ParentDefID, got.Retired, got.Version, got.CreatedAt, child.CreatedAt)
	}
	defs, err := s.SnapshotReadScheduleDefs(ctx)
	if err != nil {
		t.Fatalf("SnapshotReadScheduleDefs: %v", err)
	}
	if len(defs) != 2 || defs[0].DefID != "sd_parent" || defs[1].DefID != "sd_child" {
		t.Fatalf("SnapshotReadScheduleDefs = %+v, want parent then child", defs)
	}
	p := defs[0]
	if !p.BootstrappedFromStatic || p.Description != "p" || p.CreatedByAgentID != "ag" || p.CreatedByRunID != "run1" ||
		p.TenantID != "acme" || !p.CreatedAt.Equal(created) {
		t.Errorf("read-back parent lost a column: %+v", p)
	}

	// Active pointer: inserted once; a second pointer on the same name stands down.
	promoted := created.Add(2 * time.Minute)
	if inserted, err := s.SnapshotRestoreScheduleDefActive(ctx, store.ScheduleDefActiveEntry{
		TenantID: "acme", Name: "digest", DefID: "sd_parent", PromotedAt: promoted, PromotedByAgentID: "ag",
	}); err != nil || !inserted {
		t.Fatalf("restore active: inserted=%v err=%v", inserted, err)
	}
	if inserted, err := s.SnapshotRestoreScheduleDefActive(ctx, store.ScheduleDefActiveEntry{
		TenantID: "acme", Name: "digest", DefID: "sd_child", PromotedAt: promoted,
	}); err != nil || inserted {
		t.Errorf("restore onto a live pointer: inserted=%v err=%v, want not inserted", inserted, err)
	}
	actives, err := s.SnapshotReadScheduleDefActive(ctx)
	if err != nil {
		t.Fatalf("SnapshotReadScheduleDefActive: %v", err)
	}
	if len(actives) != 1 || actives[0].DefID != "sd_parent" || !actives[0].PromotedAt.Equal(promoted) || actives[0].PromotedByAgentID != "ag" {
		t.Errorf("active pointers = %+v, want the first one only, promoted_at and promoter kept", actives)
	}

	// Run state: every column lands; a re-restore with a zero count does not reset it.
	state := store.ScheduleRunStateRow{
		DefID: "sd_parent", LastRunAt: created.Add(3 * time.Minute), LastRunID: "run9", LastStatus: "completed",
		LastError: "e", NextRunAt: created.Add(time.Hour), PausedUntil: created.Add(2 * time.Hour), FireCount: 3,
	}
	if inserted, err := s.SnapshotRestoreScheduleRunState(ctx, state); err != nil || !inserted {
		t.Fatalf("restore run state: inserted=%v err=%v", inserted, err)
	}
	reset := store.ScheduleRunStateRow{DefID: "sd_parent", NextRunAt: created}
	if inserted, err := s.SnapshotRestoreScheduleRunState(ctx, reset); err != nil || inserted {
		t.Errorf("re-restore of run state: inserted=%v err=%v, want not inserted", inserted, err)
	}
	st, err := s.ScheduleRunStateGet(ctx, "sd_parent")
	if err != nil {
		t.Fatalf("ScheduleRunStateGet: %v", err)
	}
	if st.FireCount != 3 || st.LastRunID != "run9" || st.LastStatus != "completed" || st.LastError != "e" ||
		!st.LastRunAt.Equal(state.LastRunAt) || !st.NextRunAt.Equal(state.NextRunAt) || !st.PausedUntil.Equal(state.PausedUntil) {
		t.Errorf("run state = %+v, want %+v", st, state)
	}
	all, err := s.SnapshotReadScheduleRunState(ctx)
	if err != nil {
		t.Fatalf("SnapshotReadScheduleRunState: %v", err)
	}
	if len(all) != 1 || all[0].FireCount != 3 || !all[0].PausedUntil.Equal(state.PausedUntil) {
		t.Errorf("SnapshotReadScheduleRunState = %+v, want the one row with its count and pause", all)
	}
	if inserted, err := s.SnapshotRestoreScheduleRunState(ctx, store.ScheduleRunStateRow{DefID: "sd_missing", NextRunAt: created}); err == nil || inserted {
		t.Errorf("run state for a def the target lacks: inserted=%v err=%v, want an error", inserted, err)
	}
}

// testScheduleRunStateSeedWithFireCount: a count-carrying seed starts a new
// def at the given count, and on an existing row raises the count but never
// lowers it.
// snapshotDefOps adapts one def table's snapshot methods to a common shape so
// the tables that share a column set share one contract test.
type snapshotDefOps struct {
	table         string
	restoreDef    func(ctx context.Context, s store.Store, c snapshotDefCase) (bool, error)
	readDefs      func(ctx context.Context, s store.Store) ([]snapshotDefCase, error)
	restoreActive func(ctx context.Context, s store.Store, tenant, name, defID string, at time.Time, by string) (bool, error)
	readActive    func(ctx context.Context, s store.Store) ([][4]string, error) // tenant, name, def_id, promoter
}

type snapshotDefCase struct {
	DefID, TenantID, Name, ParentDefID, Description, AgentID, RunID string
	Version                                                         int
	Definition                                                      json.RawMessage
	CreatedAt                                                       time.Time
	Retired, Bootstrapped                                           bool
}

func snapshotDefOpsAll() []snapshotDefOps {
	return []snapshotDefOps{
		{
			table: "webhook_defs",
			restoreDef: func(ctx context.Context, s store.Store, c snapshotDefCase) (bool, error) {
				return s.SnapshotRestoreWebhookDef(ctx, store.WebhookDefRow{DefID: c.DefID, TenantID: c.TenantID, Name: c.Name, Version: c.Version,
					ParentDefID: c.ParentDefID, Definition: c.Definition, Description: c.Description, CreatedAt: c.CreatedAt,
					CreatedByAgentID: c.AgentID, CreatedByRunID: c.RunID, Retired: c.Retired, BootstrappedFromStatic: c.Bootstrapped})
			},
			readDefs: func(ctx context.Context, s store.Store) ([]snapshotDefCase, error) {
				rows, err := s.SnapshotReadWebhookDefs(ctx)
				var out []snapshotDefCase
				for _, r := range rows {
					out = append(out, snapshotDefCase{r.DefID, r.TenantID, r.Name, r.ParentDefID, r.Description, r.CreatedByAgentID, r.CreatedByRunID,
						r.Version, r.Definition, r.CreatedAt, r.Retired, r.BootstrappedFromStatic})
				}
				return out, err
			},
			restoreActive: func(ctx context.Context, s store.Store, tenant, name, defID string, at time.Time, by string) (bool, error) {
				return s.SnapshotRestoreWebhookDefActive(ctx, store.WebhookDefActiveEntry{TenantID: tenant, Name: name, DefID: defID, PromotedAt: at, PromotedByAgentID: by})
			},
			readActive: func(ctx context.Context, s store.Store) ([][4]string, error) {
				rows, err := s.SnapshotReadWebhookDefActive(ctx)
				var out [][4]string
				for _, r := range rows {
					out = append(out, [4]string{r.TenantID, r.Name, r.DefID, r.PromotedByAgentID})
				}
				return out, err
			},
		},
		{
			table: "a2a_agent_defs",
			restoreDef: func(ctx context.Context, s store.Store, c snapshotDefCase) (bool, error) {
				return s.SnapshotRestoreA2AAgentDef(ctx, store.A2AAgentDefRow{DefID: c.DefID, TenantID: c.TenantID, Name: c.Name, Version: c.Version,
					ParentDefID: c.ParentDefID, Definition: c.Definition, Description: c.Description, CreatedAt: c.CreatedAt,
					CreatedByAgentID: c.AgentID, CreatedByRunID: c.RunID, Retired: c.Retired, BootstrappedFromStatic: c.Bootstrapped})
			},
			readDefs: func(ctx context.Context, s store.Store) ([]snapshotDefCase, error) {
				rows, err := s.SnapshotReadA2AAgentDefs(ctx)
				var out []snapshotDefCase
				for _, r := range rows {
					out = append(out, snapshotDefCase{r.DefID, r.TenantID, r.Name, r.ParentDefID, r.Description, r.CreatedByAgentID, r.CreatedByRunID,
						r.Version, r.Definition, r.CreatedAt, r.Retired, r.BootstrappedFromStatic})
				}
				return out, err
			},
			restoreActive: func(ctx context.Context, s store.Store, tenant, name, defID string, at time.Time, by string) (bool, error) {
				return s.SnapshotRestoreA2AAgentDefActive(ctx, store.A2AAgentDefActiveEntry{TenantID: tenant, Name: name, DefID: defID, PromotedAt: at, PromotedByAgentID: by})
			},
			readActive: func(ctx context.Context, s store.Store) ([][4]string, error) {
				rows, err := s.SnapshotReadA2AAgentDefActive(ctx)
				var out [][4]string
				for _, r := range rows {
					out = append(out, [4]string{r.TenantID, r.Name, r.DefID, r.PromotedByAgentID})
				}
				return out, err
			},
		},
		{
			table: "a2a_server_card_defs",
			restoreDef: func(ctx context.Context, s store.Store, c snapshotDefCase) (bool, error) {
				return s.SnapshotRestoreA2AServerCardDef(ctx, store.A2AServerCardDefRow{DefID: c.DefID, TenantID: c.TenantID, Name: c.Name, Version: c.Version,
					ParentDefID: c.ParentDefID, Definition: c.Definition, Description: c.Description, CreatedAt: c.CreatedAt,
					CreatedByAgentID: c.AgentID, CreatedByRunID: c.RunID, Retired: c.Retired, BootstrappedFromStatic: c.Bootstrapped})
			},
			readDefs: func(ctx context.Context, s store.Store) ([]snapshotDefCase, error) {
				rows, err := s.SnapshotReadA2AServerCardDefs(ctx)
				var out []snapshotDefCase
				for _, r := range rows {
					out = append(out, snapshotDefCase{r.DefID, r.TenantID, r.Name, r.ParentDefID, r.Description, r.CreatedByAgentID, r.CreatedByRunID,
						r.Version, r.Definition, r.CreatedAt, r.Retired, r.BootstrappedFromStatic})
				}
				return out, err
			},
			restoreActive: func(ctx context.Context, s store.Store, tenant, name, defID string, at time.Time, by string) (bool, error) {
				return s.SnapshotRestoreA2AServerCardDefActive(ctx, store.A2AServerCardDefActiveEntry{TenantID: tenant, Name: name, DefID: defID, PromotedAt: at, PromotedByAgentID: by})
			},
			readActive: func(ctx context.Context, s store.Store) ([][4]string, error) {
				rows, err := s.SnapshotReadA2AServerCardDefActive(ctx)
				var out [][4]string
				for _, r := range rows {
					out = append(out, [4]string{r.TenantID, r.Name, r.DefID, r.PromotedByAgentID})
				}
				return out, err
			},
		},
		{
			table: "memory_backend_defs",
			restoreDef: func(ctx context.Context, s store.Store, c snapshotDefCase) (bool, error) {
				return s.SnapshotRestoreMemoryBackendDef(ctx, store.MemoryBackendDefRow{DefID: c.DefID, TenantID: c.TenantID, Name: c.Name, Version: c.Version,
					ParentDefID: c.ParentDefID, Definition: c.Definition, Description: c.Description, CreatedAt: c.CreatedAt,
					CreatedByAgentID: c.AgentID, CreatedByRunID: c.RunID, Retired: c.Retired, BootstrappedFromStatic: c.Bootstrapped})
			},
			readDefs: func(ctx context.Context, s store.Store) ([]snapshotDefCase, error) {
				rows, err := s.SnapshotReadMemoryBackendDefs(ctx)
				var out []snapshotDefCase
				for _, r := range rows {
					out = append(out, snapshotDefCase{r.DefID, r.TenantID, r.Name, r.ParentDefID, r.Description, r.CreatedByAgentID, r.CreatedByRunID,
						r.Version, r.Definition, r.CreatedAt, r.Retired, r.BootstrappedFromStatic})
				}
				return out, err
			},
			restoreActive: func(ctx context.Context, s store.Store, tenant, name, defID string, at time.Time, by string) (bool, error) {
				return s.SnapshotRestoreMemoryBackendDefActive(ctx, store.MemoryBackendDefActiveEntry{TenantID: tenant, Name: name, DefID: defID, PromotedAt: at, PromotedByAgentID: by})
			},
			readActive: func(ctx context.Context, s store.Store) ([][4]string, error) {
				rows, err := s.SnapshotReadMemoryBackendDefActive(ctx)
				var out [][4]string
				for _, r := range rows {
					out = append(out, [4]string{r.TenantID, r.Name, r.DefID, r.PromotedByAgentID})
				}
				return out, err
			},
		},
		{
			table: "document_source_defs",
			restoreDef: func(ctx context.Context, s store.Store, c snapshotDefCase) (bool, error) {
				return s.SnapshotRestoreDocumentSourceDef(ctx, store.DocumentSourceDefRow{DefID: c.DefID, TenantID: c.TenantID, Name: c.Name, Version: c.Version,
					ParentDefID: c.ParentDefID, Definition: c.Definition, Description: c.Description, CreatedAt: c.CreatedAt,
					CreatedByAgentID: c.AgentID, CreatedByRunID: c.RunID, Retired: c.Retired, BootstrappedFromStatic: c.Bootstrapped})
			},
			readDefs: func(ctx context.Context, s store.Store) ([]snapshotDefCase, error) {
				rows, err := s.SnapshotReadDocumentSourceDefs(ctx)
				var out []snapshotDefCase
				for _, r := range rows {
					out = append(out, snapshotDefCase{r.DefID, r.TenantID, r.Name, r.ParentDefID, r.Description, r.CreatedByAgentID, r.CreatedByRunID,
						r.Version, r.Definition, r.CreatedAt, r.Retired, r.BootstrappedFromStatic})
				}
				return out, err
			},
			restoreActive: func(ctx context.Context, s store.Store, tenant, name, defID string, at time.Time, by string) (bool, error) {
				return s.SnapshotRestoreDocumentSourceDefActive(ctx, store.DocumentSourceDefActiveEntry{TenantID: tenant, Name: name, DefID: defID, PromotedAt: at, PromotedByAgentID: by})
			},
			readActive: func(ctx context.Context, s store.Store) ([][4]string, error) {
				rows, err := s.SnapshotReadDocumentSourceDefActive(ctx)
				var out [][4]string
				for _, r := range rows {
					out = append(out, [4]string{r.TenantID, r.Name, r.DefID, r.PromotedByAgentID})
				}
				return out, err
			},
		},
	}
}

// testSnapshotTriggerDefRestoreKeepsLiveRows: for each of the webhook, A2A,
// memory-backend and document-source def tables, a restored def and active pointer land with every column as
// given; a re-restore onto the same keys is a silent no-op; a DIFFERENT def on
// a live (tenant, name, version) — the target's own yaml bootstrap — is an
// error, not a silent skip; and the snapshot read returns lineage order.
func testSnapshotTriggerDefRestoreKeepsLiveRows(t *testing.T, s store.Store) {
	ctx := context.Background()
	created := time.Date(2026, 9, 3, 4, 5, 6, 0, time.UTC)
	for _, ops := range snapshotDefOpsAll() {
		t.Run(ops.table, func(t *testing.T) {
			parent := snapshotDefCase{
				DefID: ops.table + "_p", TenantID: "acme", Name: "n", Version: 1, CreatedAt: created,
				Definition: json.RawMessage(`{"agent":"a"}`), Description: "p", AgentID: "ag", RunID: "run1", Bootstrapped: true,
			}
			child := snapshotDefCase{
				DefID: ops.table + "_c", TenantID: "acme", Name: "n", Version: 2, ParentDefID: parent.DefID,
				CreatedAt: created.Add(time.Minute), Definition: json.RawMessage(`{"agent":"b"}`), Retired: true,
			}
			shared := snapshotDefCase{DefID: ops.table + "_s", Name: "n", Version: 1, CreatedAt: created, Definition: json.RawMessage(`{}`)}
			for _, c := range []snapshotDefCase{parent, child, shared} {
				if inserted, err := ops.restoreDef(ctx, s, c); err != nil || !inserted {
					t.Fatalf("restore %s: inserted=%v err=%v, want inserted", c.DefID, inserted, err)
				}
			}
			if inserted, err := ops.restoreDef(ctx, s, parent); err != nil || inserted {
				t.Errorf("re-restore of the same def: inserted=%v err=%v, want a silent no-op", inserted, err)
			}
			clash := parent
			clash.DefID = ops.table + "_clash"
			if inserted, err := ops.restoreDef(ctx, s, clash); err == nil || inserted {
				t.Errorf("a different def on a live (tenant, name, version): inserted=%v err=%v, want an error", inserted, err)
			}

			defs, err := ops.readDefs(ctx, s)
			if err != nil {
				t.Fatalf("read defs: %v", err)
			}
			if len(defs) != 3 || defs[0].DefID != shared.DefID || defs[1].DefID != parent.DefID || defs[2].DefID != child.DefID {
				t.Fatalf("read defs = %+v, want shared (tenant \"\") then parent then child", defs)
			}
			p, c := defs[1], defs[2]
			if !p.Bootstrapped || p.Description != "p" || p.AgentID != "ag" || p.RunID != "run1" || p.TenantID != "acme" ||
				!p.CreatedAt.Equal(created) || p.Version != 1 {
				t.Errorf("read-back parent lost a column: %+v", p)
			}
			if c.ParentDefID != parent.DefID || !c.Retired || c.Version != 2 || !c.CreatedAt.Equal(child.CreatedAt) ||
				!strings.Contains(string(c.Definition), `"b"`) {
				t.Errorf("read-back child lost a column: %+v", c)
			}

			promoted := created.Add(2 * time.Minute)
			if inserted, err := ops.restoreActive(ctx, s, "acme", "n", parent.DefID, promoted, "ag"); err != nil || !inserted {
				t.Fatalf("restore active: inserted=%v err=%v", inserted, err)
			}
			if inserted, err := ops.restoreActive(ctx, s, "acme", "n", child.DefID, promoted, ""); err != nil || inserted {
				t.Errorf("restore onto a live pointer: inserted=%v err=%v, want not inserted", inserted, err)
			}
			if inserted, err := ops.restoreActive(ctx, s, "", "n", shared.DefID, promoted, ""); err != nil || !inserted {
				t.Errorf("a pointer on the same name in another tenant: inserted=%v err=%v, want inserted", inserted, err)
			}
			actives, err := ops.readActive(ctx, s)
			if err != nil {
				t.Fatalf("read active: %v", err)
			}
			want := [][4]string{{"", "n", shared.DefID, ""}, {"acme", "n", parent.DefID, "ag"}}
			if !reflect.DeepEqual(actives, want) {
				t.Errorf("active pointers = %v, want %v", actives, want)
			}
		})
	}
}

// testSnapshotExistingDefRestoreRefusesAVersionClash: for each def table a
// snapshot has carried since before the newer sections, a restore of a def is
// idempotent on its def_id, and a DIFFERENT def on a live (tenant, name,
// version) is an error — on sqlite as on postgres. An error is what the
// restore turns into a warning; a silent "not inserted" reads as "already
// here" and the operator never learns their definition was not restored.
func testSnapshotExistingDefRestoreRefusesAVersionClash(t *testing.T, s store.Store) {
	ctx := context.Background()
	created := time.Date(2026, 9, 30, 1, 2, 3, 0, time.UTC)
	body := json.RawMessage(`{}`)
	for _, tc := range []struct {
		table   string
		restore func(defID string) (bool, error)
	}{
		{"agent_defs", func(id string) (bool, error) {
			return s.SnapshotRestoreAgentDef(ctx, store.AgentDefRow{DefID: id, TenantID: "acme", Name: "n", Version: 1, Definition: body, CreatedAt: created})
		}},
		{"skill_defs", func(id string) (bool, error) {
			return s.SnapshotRestoreSkillDef(ctx, store.SkillDefRow{DefID: id, TenantID: "acme", Name: "n", Version: 1, Definition: body, CreatedAt: created})
		}},
		{"teamdefs", func(id string) (bool, error) {
			return s.SnapshotRestoreTeamDef(ctx, store.TeamDefRow{DefID: id, TenantID: "acme", Name: "n", Version: 1, Definition: body, CreatedAt: created})
		}},
		{"hook_defs", func(id string) (bool, error) {
			return s.SnapshotRestoreHookDef(ctx, store.HookDefRow{DefID: id, TenantID: "acme", Name: "n", Version: 1, Definition: body, CreatedAt: created})
		}},
		{"mcp_server_defs", func(id string) (bool, error) {
			return s.SnapshotRestoreMCPServerDef(ctx, store.MCPServerDefRow{DefID: id, TenantID: "acme", Name: "n", Version: 1, Definition: body, CreatedAt: created})
		}},
	} {
		t.Run(tc.table, func(t *testing.T) {
			live := tc.table + "_live"
			if inserted, err := tc.restore(live); err != nil || !inserted {
				t.Fatalf("restore: inserted=%v err=%v, want inserted", inserted, err)
			}
			if inserted, err := tc.restore(live); err != nil || inserted {
				t.Errorf("re-restore of the same def: inserted=%v err=%v, want a silent no-op", inserted, err)
			}
			if inserted, err := tc.restore(tc.table + "_clash"); err == nil || inserted {
				t.Errorf("a different def on a live (tenant, name, version): inserted=%v err=%v, want an error", inserted, err)
			}
		})
	}
}

func testScheduleRunStateSeedWithFireCount(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, id := range []string{"sd_a", "sd_b"} {
		if _, err := s.ScheduleDefCreate(ctx, store.ScheduleDefRow{DefID: id, Name: id, Definition: json.RawMessage(`{"agent":"a"}`)}); err != nil {
			t.Fatalf("ScheduleDefCreate(%s): %v", id, err)
		}
	}
	next := time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC)
	count := func(id string) int {
		t.Helper()
		st, err := s.ScheduleRunStateGet(ctx, id)
		if err != nil {
			t.Fatalf("ScheduleRunStateGet(%s): %v", id, err)
		}
		return st.FireCount
	}
	if err := s.ScheduleRunStateSeedWithFireCount(ctx, "sd_a", next, 3); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if got := count("sd_a"); got != 3 {
		t.Errorf("new row fire_count = %d, want 3", got)
	}
	if err := s.ScheduleRunStateSeedWithFireCount(ctx, "sd_a", next.Add(time.Hour), 1); err != nil {
		t.Fatalf("reseed lower: %v", err)
	}
	if got := count("sd_a"); got != 3 {
		t.Errorf("a lower reseed left fire_count = %d, want 3 (never lowered)", got)
	}
	if err := s.ScheduleRunStateSeed(ctx, "sd_b", next); err != nil {
		t.Fatalf("plain seed: %v", err)
	}
	if err := s.ScheduleRunStateSeedWithFireCount(ctx, "sd_b", next, 4); err != nil {
		t.Fatalf("reseed higher: %v", err)
	}
	if got := count("sd_b"); got != 4 {
		t.Errorf("a higher reseed left fire_count = %d, want 4", got)
	}
	if err := s.ScheduleRunStateSeedWithFireCount(ctx, "sd_a", next, -1); err == nil {
		t.Error("a negative count was accepted")
	}
}

// testSessionArchiver is the fix-4 regression: the aged-run archiver prunes by
// SESSION, not by run — a session is prunable only when EVERY run in it is
// terminal and old, and DeleteSessionCascade removes the whole session (runs +
// events + session row) while leaving token_usage (independent retention)
// intact. Pruning one aged run inside a still-active session would corrupt the
// continuation replay (GetTranscript reads the whole session), so a session with
// any running run is never prunable.
func testSessionArchiver(t *testing.T, s store.Store) {
	ctx := context.Background()

	// Session A: two completed runs, all terminal + old → prunable wholesale.
	sessA, _ := s.CreateSession(ctx, "t", "default", "")
	runA1, _ := s.CreateRun(ctx, sessA.ID, store.RunIdentity{AgentID: "arch-a1"})
	runA2, _ := s.CreateRun(ctx, sessA.ID, store.RunIdentity{AgentID: "arch-a2"})
	for _, e := range []string{"text", "done"} {
		if err := s.AppendEvent(ctx, runA1.ID, e, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RecordCallUsage(ctx, store.TokenUsageRow{RunID: runA1.ID, SessionID: sessA.ID, TenantID: "t", Provider: "p", Model: "m", CredentialSource: "operator", InputTokens: 10}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{runA1.ID, runA2.ID} {
		if err := s.FinishRun(ctx, id, store.RunCompleted, "end_turn", store.Usage{Model: "m", Provider: "p"}, ""); err != nil {
			t.Fatal(err)
		}
	}

	// Session B: one completed run + one still-running run → NOT prunable (the
	// running run would lose its session's transcript).
	sessB, _ := s.CreateSession(ctx, "t", "default", "")
	runB1, _ := s.CreateRun(ctx, sessB.ID, store.RunIdentity{AgentID: "arch-b1"})
	runB2, _ := s.CreateRun(ctx, sessB.ID, store.RunIdentity{AgentID: "arch-b2"}) // stays running
	if err := s.FinishRun(ctx, runB1.ID, store.RunCompleted, "end_turn", store.Usage{Model: "m", Provider: "p"}, ""); err != nil {
		t.Fatal(err)
	}
	_ = runB2

	// A future cutoff → session A qualifies (all terminal); session B does not.
	got, err := s.PrunableAgedSessions(ctx, time.Now().Add(time.Hour), store.SessionAgentsAny, nil, 100)
	if err != nil {
		t.Fatalf("PrunableAgedSessions: %v", err)
	}
	ids := map[string]bool{}
	for _, id := range got {
		ids[id] = true
	}
	if !ids[sessA.ID] {
		t.Errorf("prunable set missing the all-terminal session A: %v", got)
	}
	if ids[sessB.ID] {
		t.Errorf("prunable set included session B, which has a RUNNING run: %v", got)
	}
	// A past cutoff → nothing (session A's runs completed just now).
	if old, _ := s.PrunableAgedSessions(ctx, time.Now().Add(-time.Hour), store.SessionAgentsAny, nil, 100); len(old) != 0 {
		t.Errorf("past-cutoff prunable = %d, want 0", len(old))
	}

	// RunsForSession returns every run in the session (for export).
	runs, err := s.RunsForSession(ctx, sessA.ID)
	if err != nil {
		t.Fatalf("RunsForSession: %v", err)
	}
	if len(runs) != 2 {
		t.Errorf("RunsForSession(A) = %d runs, want 2", len(runs))
	}

	// DeleteSessionCascade: runs + events + session row gone, token_usage kept.
	if err := s.DeleteSessionCascade(ctx, sessA.ID); err != nil {
		t.Fatalf("DeleteSessionCascade: %v", err)
	}
	if _, err := s.GetRun(ctx, runA1.ID); err == nil {
		t.Errorf("runA1 still present after cascade delete")
	}
	if _, err := s.GetRun(ctx, runA2.ID); err == nil {
		t.Errorf("runA2 still present after cascade delete")
	}
	if _, err := s.GetSession(ctx, sessA.ID); err == nil {
		t.Errorf("session A row survived cascade delete")
	}
	if evs, _ := s.GetRunEventsSince(ctx, runA1.ID, 0, 100); len(evs) != 0 {
		t.Errorf("session A events survived cascade delete: %d", len(evs))
	}
	if usage, _ := s.TokenUsageForRun(ctx, runA1.ID); len(usage) != 1 {
		t.Errorf("token_usage for deleted session = %d, want 1 (usage retention is independent)", len(usage))
	}
	// Session B untouched.
	if _, err := s.GetRun(ctx, runB2.ID); err != nil {
		t.Errorf("session B run was affected: %v", err)
	}
}

// testPrunableAgedSessionsExcludesPinned is the RFC BM Phase 2 pinned-exemption
// regression: a PINNED session, even when all its runs are terminal + old, must
// NEVER be returned by PrunableAgedSessions — pinning is the operator's explicit
// "keep this" and exempts the chat from ALL automated retention (the chats
// sweeper consumes this list). An identical
// UNpinned session in the same state IS returned. Fails on the pre-fix query
// (no pinned exclusion) — the pinned session would appear in the prunable set.
func testPrunableAgedSessionsExcludesPinned(t *testing.T, s store.Store) {
	ctx := context.Background()

	// Two sessions, each with one completed run — identical except one is pinned.
	mkAged := func(agentID string) string {
		sess, err := s.CreateSession(ctx, "t", "default", "")
		if err != nil {
			t.Fatal(err)
		}
		run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: agentID})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{Model: "m", Provider: "p"}, ""); err != nil {
			t.Fatal(err)
		}
		return sess.ID
	}
	pinnedID := mkAged("pinned-a")
	unpinnedID := mkAged("unpinned-a")
	if err := s.SetSessionMeta(ctx, pinnedID, store.SessionMetaPatch{Pinned: boolPtr(true)}); err != nil {
		t.Fatalf("SetSessionMeta pin: %v", err)
	}

	// A future cutoff → both sessions are all-terminal and old enough to qualify;
	// only the pinned exemption should keep the pinned one out.
	got, err := s.PrunableAgedSessions(ctx, time.Now().Add(time.Hour), store.SessionAgentsAny, nil, 100)
	if err != nil {
		t.Fatalf("PrunableAgedSessions: %v", err)
	}
	ids := map[string]bool{}
	for _, id := range got {
		ids[id] = true
	}
	if ids[pinnedID] {
		t.Errorf("pinned session %s returned as prunable; pinning must exempt it from all retention: %v", pinnedID, got)
	}
	if !ids[unpinnedID] {
		t.Errorf("unpinned aged session %s missing from prunable set: %v", unpinnedID, got)
	}
}

// testPrunableAgedSessionsAgentFilter is the authoring-agent dimension on
// PrunableAgedSessions: the chats retention sweep runs the same query twice with
// opposite senses (a short cutoff over the internal agents, the configured
// cutoff over everything else), so both senses have to agree on the same rows.
//
// Deliberately built with TWO names in the set and a non-zero cutoff. That is
// the combination the Postgres adapter gets wrong when the hand-numbered
// placeholder counter does not advance by exactly len(agents): the trailing
// LIMIT then binds an agent name and the query fails outright. One name would
// still shift the ordinal but is easier to get accidentally right; a zero cutoff
// would not bind $4 to a real value.
//
// Also pins the two empty-set cases, which must NOT behave alike:
// SessionAgentsExcept over an empty set is a no-op filter, while
// SessionAgentsOnly over an empty set matches NOTHING. Getting the second one
// wrong (skipping the clause, as `NOT IN ()` forces you to for the first) turns
// "no internal agents configured" into "delete every aged chat".
func testPrunableAgedSessionsAgentFilter(t *testing.T, s store.Store) {
	ctx := context.Background()

	// One aged, all-terminal session per agent. Same shape as the pinned arm —
	// only the session's authoring agent differs.
	mkAged := func(agent string) string {
		sess, err := s.CreateSession(ctx, "t", agent, "u1")
		if err != nil {
			t.Fatal(err)
		}
		run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: agent})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{Model: "m", Provider: "p"}, ""); err != nil {
			t.Fatal(err)
		}
		return sess.ID
	}
	extractorID := mkAged("memory/extractor")
	consolidatorID := mkAged("memory/consolidator")
	chatID := mkAged("chat")
	pinnedInternalID := mkAged("memory/extractor")
	if err := s.SetSessionMeta(ctx, pinnedInternalID, store.SessionMetaPatch{Pinned: boolPtr(true)}); err != nil {
		t.Fatalf("SetSessionMeta pin: %v", err)
	}

	internal := []string{"memory/consolidator", "memory/extractor"}
	// A future cutoff: every session above is old enough, so only the agent
	// dimension (and the pinned exemption) decides what comes back.
	cutoff := time.Now().Add(time.Hour)
	list := func(match store.SessionAgentMatch, agents []string, limit int) map[string]bool {
		t.Helper()
		got, err := s.PrunableAgedSessions(ctx, cutoff, match, agents, limit)
		if err != nil {
			t.Fatalf("PrunableAgedSessions(%q, %v): %v", match, agents, err)
		}
		ids := map[string]bool{}
		for _, id := range got {
			ids[id] = true
		}
		return ids
	}

	// Only: the two named agents' sessions, and nothing else.
	only := list(store.SessionAgentsOnly, internal, 100)
	if !only[extractorID] || !only[consolidatorID] {
		t.Errorf("only-internal missing an internal session: %v", only)
	}
	if only[chatID] {
		t.Errorf("only-internal returned the normal chat session %s: %v", chatID, only)
	}
	// Pinning outranks the agent dimension — it exempts a chat from every
	// automated retention path, and that is the operator's escape hatch for an
	// internal chat they are still reading.
	if only[pinnedInternalID] {
		t.Errorf("only-internal returned the PINNED internal session %s: %v", pinnedInternalID, only)
	}

	// Except: the complement. The same two names, opposite sense.
	except := list(store.SessionAgentsExcept, internal, 100)
	if !except[chatID] {
		t.Errorf("except-internal missing the normal chat session: %v", except)
	}
	if except[extractorID] || except[consolidatorID] {
		t.Errorf("except-internal returned an internal session: %v", except)
	}

	// The two empty-set cases, which are NOT symmetric.
	if got := list(store.SessionAgentsOnly, nil, 100); len(got) != 0 {
		t.Errorf("only-with-empty-set returned %d session(s); it must match NOTHING, not everything: %v", len(got), got)
	}
	unfiltered := list(store.SessionAgentsAny, nil, 100)
	if emptyExcept := list(store.SessionAgentsExcept, nil, 100); len(emptyExcept) != len(unfiltered) {
		t.Errorf("except-with-empty-set returned %d session(s), want the unfiltered %d — an empty exclusion is a no-op", len(emptyExcept), len(unfiltered))
	}

	// LIMIT still applies UNDER a two-name filter. On Postgres this is where a
	// mis-advanced ordinal counter shows up: LIMIT would bind an agent name.
	if got := list(store.SessionAgentsOnly, internal, 1); len(got) != 1 {
		t.Errorf("only-internal with limit 1 returned %d session(s), want 1: %v", len(got), got)
	}

	// An unrecognised mode fails closed rather than falling through to an
	// unfiltered list — this feeds a cascade delete.
	if _, err := s.PrunableAgedSessions(ctx, cutoff, store.SessionAgentMatch("bogus"), internal, 100); err == nil {
		t.Error("PrunableAgedSessions accepted an unknown agent match; it must fail closed")
	}
}

// testConsolidatableSessionsWatermarkOrder is the RFC BL P2 consolidation-
// watermark contract. Four properties, each of which a naive query gets wrong:
//
//  1. A session with ANY non-terminal run is EXCLUDED — consolidating a live
//     chat would fold in half a conversation and then never revisit it (the
//     watermark would have moved past it).
//  2. Rows come back ascending by (max_completed_at, session_id) — the exact
//     order the cursor advances in, so "advance to the last row I processed"
//     can never skip a session.
//  3. The watermark is STRICTLY after: a session sitting exactly ON the
//     watermark is excluded (it was the previous batch's last row), so a
//     re-run consolidates nothing twice.
//  4. The tie-break arm fires on equal completed_at: same timestamp, greater
//     session_id ⇒ included; same timestamp, smaller session_id ⇒ excluded.
//     Without the OR-branch, sessions that settled in the same instant are
//     silently dropped forever.
func testConsolidatableSessionsWatermarkOrder(t *testing.T, s store.Store) {
	ctx := context.Background()

	// mkTerminal creates a session whose single run reaches a terminal state.
	mkTerminal := func(agent, userID string, status store.RunStatus) string {
		sess, err := s.CreateSession(ctx, "tc", agent, userID)
		if err != nil {
			t.Fatal(err)
		}
		run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: agent + "-" + sess.ID})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FinishRun(ctx, run.ID, status, "end_turn", store.Usage{Model: "m", Provider: "p"}, ""); err != nil {
			t.Fatal(err)
		}
		return sess.ID
	}

	// A then B, in that order, so A's completed_at precedes B's.
	sessA := mkTerminal("consol-agent", "u1", store.RunCompleted)
	sessB := mkTerminal("consol-agent", "u1", store.RunFailed) // failed is terminal too

	// C mixes a finished run with a still-running one → never consolidatable.
	sessC, err := s.CreateSession(ctx, "tc", "consol-agent", "u1")
	if err != nil {
		t.Fatal(err)
	}
	doneRun, err := s.CreateRun(ctx, sessC.ID, store.RunIdentity{AgentID: "consol-c-done"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRun(ctx, sessC.ID, store.RunIdentity{AgentID: "consol-c-live"}); err != nil {
		t.Fatal(err) // stays running
	}
	if err := s.FinishRun(ctx, doneRun.ID, store.RunCompleted, "end_turn", store.Usage{Model: "m", Provider: "p"}, ""); err != nil {
		t.Fatal(err)
	}

	// A different user's session must not appear under u1's target.
	otherUser := mkTerminal("consol-agent", "u2", store.RunCompleted)

	ids := func(rows []store.ConsolidatableSession) []string {
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.SessionID)
		}
		return out
	}

	// (1)+(2): from the beginning → A then B, ascending; C excluded (live run).
	all, err := s.ConsolidatableSessions(ctx, "tc", "u1", "", nil, time.Time{}, "", 100)
	if err != nil {
		t.Fatalf("ConsolidatableSessions (zero watermark): %v", err)
	}
	if got := ids(all); len(got) != 2 || got[0] != sessA || got[1] != sessB {
		t.Fatalf("zero-watermark set = %v, want [A=%s B=%s] in that order (C=%s has a running run and must be excluded)",
			got, sessA, sessB, sessC.ID)
	}
	for i := 1; i < len(all); i++ {
		if all[i].MaxCompletedAt.Before(all[i-1].MaxCompletedAt) {
			t.Errorf("rows not ascending by max_completed_at: %v then %v", all[i-1].MaxCompletedAt, all[i].MaxCompletedAt)
		}
	}
	if all[0].UserID != "u1" || all[0].AgentName != "consol-agent" {
		t.Errorf("row owner = (user %q, agent %q), want (u1, consol-agent)", all[0].UserID, all[0].AgentName)
	}
	// The other user's session is filtered out by the target selector.
	for _, id := range ids(all) {
		if id == otherUser {
			t.Errorf("u1's target returned u2's session %s — the userID filter leaked", otherUser)
		}
	}

	watermarkA := all[0].MaxCompletedAt

	// (3) strictly-after: the watermark sitting exactly on A excludes A, keeps B.
	after, err := s.ConsolidatableSessions(ctx, "tc", "u1", "", nil, watermarkA, sessA, 100)
	if err != nil {
		t.Fatalf("ConsolidatableSessions (watermark at A): %v", err)
	}
	if got := ids(after); len(got) != 1 || got[0] != sessB {
		t.Errorf("watermark at (A.completed_at, A.id) = %v, want just [B=%s] — a session ON the watermark must not be re-consolidated", got, sessB)
	}

	// (4a) tie-break INCLUDES: same completed_at, session_id greater than "".
	tieIn, err := s.ConsolidatableSessions(ctx, "tc", "u1", "", nil, watermarkA, "", 100)
	if err != nil {
		t.Fatalf("ConsolidatableSessions (tie-break include): %v", err)
	}
	if !hasSessionID(ids(tieIn), sessA) {
		t.Errorf("equal completed_at with a GREATER session_id must be included; got %v, want %s present", ids(tieIn), sessA)
	}

	// (4b) tie-break EXCLUDES: same completed_at, session_id below the cursor's.
	//
	// The cursor id is DERIVED from the row's own id (a prefix extension), not a
	// hand-picked "high" sentinel. sessA+"z" is greater than sessA under every
	// collation, because a string always sorts before its own extension. The
	// earlier U+FFFF sentinel only worked on SQLite's byte comparison: Postgres
	// resolves the same `>` under the database collation, where a non-character
	// does not sort above ASCII, so the row came back and this assertion fired —
	// which is how the backends' disagreement was found. Keep this derived.
	tieOut, err := s.ConsolidatableSessions(ctx, "tc", "u1", "", nil, watermarkA, sessA+"z", 100)
	if err != nil {
		t.Fatalf("ConsolidatableSessions (tie-break exclude): %v", err)
	}
	if hasSessionID(ids(tieOut), sessA) {
		t.Errorf("equal completed_at with a SMALLER session_id must be excluded; got %v, want %s absent", ids(tieOut), sessA)
	}

	// limit caps the batch (and keeps the ascending order, so the cap always
	// trims the NEWEST rows — the next tick picks them up).
	one, err := s.ConsolidatableSessions(ctx, "tc", "u1", "", nil, time.Time{}, "", 1)
	if err != nil {
		t.Fatalf("ConsolidatableSessions (limit 1): %v", err)
	}
	if got := ids(one); len(got) != 1 || got[0] != sessA {
		t.Errorf("limit=1 = %v, want [A=%s] (the oldest)", got, sessA)
	}

	// Tenant confinement: another tenant sees none of these.
	if rows, err := s.ConsolidatableSessions(ctx, "other-tenant", "u1", "", nil, time.Time{}, "", 100); err != nil {
		t.Fatalf("ConsolidatableSessions (other tenant): %v", err)
	} else if len(rows) != 0 {
		t.Errorf("other tenant returned %d rows, want 0 — the tenant filter leaked", len(rows))
	}

	// excludeAgents omits those agents' sessions. The consolidator passes its own
	// name here: each of its passes creates a settled session under the target's
	// user id, and a pass never consolidates itself, so those sessions sit past
	// the watermark forever. Without the exclusion a caught-up target reports new
	// work on every tick — a perpetual pass consuming its own output.
	selfSess := mkTerminal("consol-self", "u1", store.RunCompleted)
	included, err := s.ConsolidatableSessions(ctx, "tc", "u1", "", nil, time.Time{}, "", 100)
	if err != nil {
		t.Fatalf("ConsolidatableSessions (no exclusion): %v", err)
	}
	if !hasSessionID(ids(included), selfSess) {
		t.Fatalf("the self-authored session %s should be present without an exclusion; got %v", selfSess, ids(included))
	}
	excluded, err := s.ConsolidatableSessions(ctx, "tc", "u1", "", []string{"consol-self"}, time.Time{}, "", 100)
	if err != nil {
		t.Fatalf("ConsolidatableSessions (excluded): %v", err)
	}
	if hasSessionID(ids(excluded), selfSess) {
		t.Errorf("excludeAgents=%q still returned that agent's own session %s: %v", "consol-self", selfSess, ids(excluded))
	}
	// The exclusion must not swallow anything else.
	if !hasSessionID(ids(excluded), sessA) || !hasSessionID(ids(excluded), sessB) {
		t.Errorf("excludeAgents dropped other agents' sessions: %v, want A=%s and B=%s present", ids(excluded), sessA, sessB)
	}

	// MULTIPLE exclusions in one call. One name was never enough: the
	// consolidator excluded only itself while its extractor children — one
	// session per chat read, each transcript CONTAINING the chat it extracted —
	// stayed candidates, so every pass re-consolidated the previous pass's
	// output. This arm is what makes the parameter a set rather than a name, and
	// on Postgres it is also where the placeholder run must advance by exactly
	// len(names): a NOT IN that consumes one ordinal for two values misnumbers
	// every clause after it.
	helperSess := mkTerminal("consol-helper", "u1", store.RunCompleted)
	multi, err := s.ConsolidatableSessions(ctx, "tc", "u1", "", []string{"consol-self", "consol-helper"}, time.Time{}, "", 100)
	if err != nil {
		t.Fatalf("ConsolidatableSessions (two exclusions): %v", err)
	}
	if hasSessionID(ids(multi), selfSess) || hasSessionID(ids(multi), helperSess) {
		t.Errorf("a two-name exclusion still returned %s / %s: %v — only the first name was applied",
			selfSess, helperSess, ids(multi))
	}
	if !hasSessionID(ids(multi), sessA) || !hasSessionID(ids(multi), sessB) {
		t.Errorf("a two-name exclusion dropped unrelated sessions: %v, want A=%s and B=%s present", ids(multi), sessA, sessB)
	}

	// The exclusion COMBINED with a non-zero watermark. This is the arm the
	// Postgres implementation gets wrong most easily: excludeAgents consumes a
	// placeholder ordinal per name, and the watermark's HAVING predicate plus the
	// LIMIT are numbered AFTER it — so a mis-counted $N silently compares the
	// timestamp against an agent name (or the limit against a session id) and the
	// query either errors or returns the wrong window. Every other assertion above
	// uses one feature or the other, never both, so nothing else covers this.
	// Deliberately TWO names, so the ordinal run has to be walked, not assumed.
	combined, err := s.ConsolidatableSessions(ctx, "tc", "u1", "", []string{"consol-self", "consol-helper"}, watermarkA, sessA, 100)
	if err != nil {
		t.Fatalf("ConsolidatableSessions (exclusion + watermark): %v", err)
	}
	if hasSessionID(ids(combined), selfSess) {
		t.Errorf("exclusion + watermark returned the excluded agent's session %s: %v", selfSess, ids(combined))
	}
	if hasSessionID(ids(combined), sessA) {
		t.Errorf("exclusion + watermark returned the session ON the watermark (%s): %v — the composite predicate is misnumbered", sessA, ids(combined))
	}
	if !hasSessionID(ids(combined), sessB) {
		t.Errorf("exclusion + watermark dropped B=%s, the one session that qualifies: %v", sessB, ids(combined))
	}
}

// testSessionSettledAt is the RFC BL P2 watermark-authenticity contract. The
// consolidation cursor is monotonic with no reset op, so an advance is only safe
// if the (session_id, completed_at) pair can be proven to name a REAL settled
// session in the caller's own tenant. Four properties:
//
//  1. A settled session reports max(completed_at) across its runs, plus its
//     owning user id — the two facts the advance guard checks.
//  2. A session with no finished run reports the ZERO time and NO error. This
//     has to be distinguishable from "no such session": the guard refuses an
//     unsettled session, but for a different reason than a forged id.
//  3. An unknown session id is *ErrNotFound.
//  4. A REAL session id read under a DIFFERENT tenant is *ErrNotFound — the
//     lookup must not confirm that an id exists somewhere else.
func testSessionSettledAt(t *testing.T, s store.Store) {
	ctx := context.Background()

	sess, err := s.CreateSession(ctx, "settle-tn", "chat", "owner-1")
	if err != nil {
		t.Fatal(err)
	}
	// Two runs: the settled instant must be the MAX, not the first or last
	// inserted, so a query that picks an arbitrary row fails here.
	var last time.Time
	for i := 0; i < 2; i++ {
		run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: fmt.Sprintf("settle-%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{Model: "m", Provider: "p"}, ""); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetRun(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.CompletedAt.After(last) {
			last = got.CompletedAt
		}
	}

	settledAt, userID, err := s.SessionSettledAt(ctx, "settle-tn", sess.ID)
	if err != nil {
		t.Fatalf("SessionSettledAt(settled): %v", err)
	}
	if userID != "owner-1" {
		t.Errorf("user_id = %q, want owner-1 — the advance guard needs the owner to refuse another user's session", userID)
	}
	if !settledAt.Equal(last.UTC()) {
		t.Errorf("settled_at = %v, want the max completed_at %v", settledAt, last.UTC())
	}

	// (2) exists, nothing finished → zero time, no error.
	live, err := s.CreateSession(ctx, "settle-tn", "chat", "owner-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRun(ctx, live.ID, store.RunIdentity{AgentID: "settle-live"}); err != nil {
		t.Fatal(err)
	}
	zero, _, err := s.SessionSettledAt(ctx, "settle-tn", live.ID)
	if err != nil {
		t.Fatalf("SessionSettledAt(unsettled) returned an error, want the zero time: %v", err)
	}
	if !zero.IsZero() {
		t.Errorf("settled_at = %v for a session with no finished run, want the zero time", zero)
	}

	// (3) unknown id.
	var nf *store.ErrNotFound
	if _, _, err := s.SessionSettledAt(ctx, "settle-tn", "s_does_not_exist"); !errors.As(err, &nf) {
		t.Errorf("SessionSettledAt(unknown) error = %v, want *ErrNotFound", err)
	}
	// (4) real id, wrong tenant — must be opaque, not a cross-tenant confirmation.
	if _, _, err := s.SessionSettledAt(ctx, "other-tn", sess.ID); !errors.As(err, &nf) {
		t.Errorf("SessionSettledAt(real id, other tenant) error = %v, want *ErrNotFound — the tenant filter leaked", err)
	}
}

// hasSessionID reports whether the id list contains needle.
func hasSessionID(haystack []string, needle string) bool {
	for _, h := range haystack {
		if h == needle {
			return true
		}
	}
	return false
}

func testFinishRunIdempotent(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "default", "")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_idem"})

	if err := s.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(ctx, run.ID, store.RunCancelled, "cancelled", store.Usage{}, ""); err != nil {
		t.Fatalf("idempotent FinishRun should not error: %v", err)
	}
	got, err := s.GetRunByAgentID(ctx, "a_idem")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.RunCompleted {
		t.Errorf("status clobbered: got %q, want completed", got.Status)
	}
}

func testGetTranscriptEmpty(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "default", "")
	transcript, err := s.GetTranscript(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(transcript) != 0 {
		t.Errorf("len = %d, want 0", len(transcript))
	}
}

// Empty userID round-trips as empty-string from GetSession (NULL in the
// underlying column; verified per-adapter via direct SQL).
func testCreateSessionUserIDRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, err := s.CreateSession(ctx, "tenant-x", "agent-x", "user-42")
	if err != nil {
		t.Fatal(err)
	}
	if sess.UserID != "user-42" {
		t.Errorf("CreateSession returned UserID %q, want user-42", sess.UserID)
	}
	got, err := s.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.UserID != "user-42" {
		t.Errorf("GetSession UserID = %q, want user-42", got.UserID)
	}

	emptySess, _ := s.CreateSession(ctx, "t", "a", "")
	gotEmpty, err := s.GetSession(ctx, emptySess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotEmpty.UserID != "" {
		t.Errorf("empty UserID round-trip: got %q, want \"\"", gotEmpty.UserID)
	}
}

func testCreateRunIdentityRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "agent-x", "user-1")

	identity := store.RunIdentity{
		AgentID:       "a_top",
		ParentAgentID: "a_grandparent",
		ParentRunID:   "r_grandparent",
		UserID:        "user-1",
	}
	run, err := s.CreateRun(ctx, sess.ID, identity)
	if err != nil {
		t.Fatal(err)
	}
	if run.AgentID != "a_top" || run.UserID != "user-1" || run.ParentAgentID != "a_grandparent" || run.ParentRunID != "r_grandparent" {
		t.Errorf("CreateRun did not return the supplied identity: %+v", run)
	}

	got, err := s.GetRunByAgentID(ctx, "a_top")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != run.ID {
		t.Errorf("GetRunByAgentID returned wrong run: got %s, want %s", got.ID, run.ID)
	}
	if got.AgentID != "a_top" || got.UserID != "user-1" {
		t.Errorf("identity not preserved through GetRunByAgentID: %+v", got)
	}
}

// testCreateRunParentContextRoundTrip pins the v0.12.x contract: the
// opaque parent_context (JSON column) round-trips through CreateRun →
// GetRun for both backends, and a run created without it reads back nil
// (back-compat with pre-migration rows + runs with no tracking context).
func testCreateRunParentContextRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "agent-x", "user-1")

	pc := &store.ParentContext{RootAgentRunID: "run_root", FunctionKey: "cv-batch", TierAtRun: "pro"}
	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_pc", UserID: "user-1", ParentContext: pc})
	if err != nil {
		t.Fatal(err)
	}
	if run.ParentContext == nil || !reflect.DeepEqual(run.ParentContext, pc) {
		t.Errorf("CreateRun did not return ParentContext: %+v", run.ParentContext)
	}
	got, err := s.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ParentContext == nil || !reflect.DeepEqual(got.ParentContext, pc) {
		t.Errorf("ParentContext not preserved through GetRun: got %+v want %+v", got.ParentContext, pc)
	}

	// No context → nil round-trip (back-compat).
	bare, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_nopc", UserID: "user-1"})
	if err != nil {
		t.Fatal(err)
	}
	gotBare, err := s.GetRun(ctx, bare.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotBare.ParentContext != nil {
		t.Errorf("run without context should read back nil ParentContext, got %+v", gotBare.ParentContext)
	}
}

// testCreateRunIdempotencyKeyRoundTrip pins the RFC H Decision 10 "Layer
// 2" contract: a run created with an idempotency_key persists it and
// reads it back through CreateRun → GetRun. A run created without one
// reads back empty (back-compat with pre-migration rows + the common
// keyless case).
func testCreateRunIdempotencyKeyRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "agent-x", "user-1")

	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_idem", UserID: "user-1", IdempotencyKey: "delivery-123"})
	if err != nil {
		t.Fatal(err)
	}
	if run.IdempotencyKey != "delivery-123" {
		t.Errorf("CreateRun did not return IdempotencyKey: got %q", run.IdempotencyKey)
	}
	got, err := s.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.IdempotencyKey != "delivery-123" {
		t.Errorf("IdempotencyKey not preserved through GetRun: got %q want %q", got.IdempotencyKey, "delivery-123")
	}

	// No key → empty round-trip (back-compat).
	bare, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_noidem", UserID: "user-1"})
	if err != nil {
		t.Fatal(err)
	}
	gotBare, err := s.GetRun(ctx, bare.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotBare.IdempotencyKey != "" {
		t.Errorf("run without key should read back empty IdempotencyKey, got %q", gotBare.IdempotencyKey)
	}
}

// testCreateRunDuplicateIdempotencyKeyRefused pins the RFC H Decision 10
// durable-dedup invariant: a second CreateRun carrying a key already
// claimed returns store.ErrDuplicateIdempotencyKey (not a generic error)
// and does NOT insert a second row. Two DIFFERENT keys, and a keyless run
// alongside a keyed one, are both unaffected — the constraint is scoped
// to the key, never the keyless majority.
func testCreateRunDuplicateIdempotencyKeyRefused(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "agent-x", "user-1")

	first, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a1", UserID: "user-1", IdempotencyKey: "dup-key"})
	if err != nil {
		t.Fatalf("first CreateRun: %v", err)
	}

	_, err = s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a2", UserID: "user-1", IdempotencyKey: "dup-key"})
	if !errors.Is(err, store.ErrDuplicateIdempotencyKey) {
		t.Fatalf("second CreateRun with same key: got err %v, want ErrDuplicateIdempotencyKey", err)
	}

	// The existing run is still the only one carrying the key.
	got, ok, err := s.RunByIdempotencyKey(ctx, "dup-key")
	if err != nil || !ok {
		t.Fatalf("RunByIdempotencyKey after dup: ok=%v err=%v", ok, err)
	}
	if got.ID != first.ID {
		t.Errorf("dup key resolved to wrong run: got %s want %s", got.ID, first.ID)
	}

	// A DIFFERENT key is unaffected.
	if _, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a3", UserID: "user-1", IdempotencyKey: "other-key"}); err != nil {
		t.Errorf("CreateRun with a distinct key should succeed, got %v", err)
	}

	// Two keyless runs coexist — the partial unique index never fires on
	// NULL. (This is the regression guard against accidentally
	// constraining the keyless majority.)
	if _, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a4", UserID: "user-1"}); err != nil {
		t.Errorf("first keyless CreateRun: %v", err)
	}
	if _, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a5", UserID: "user-1"}); err != nil {
		t.Errorf("second keyless CreateRun should not collide on NULL key: %v", err)
	}
}

// testRunByIdempotencyKeyHitAndMiss pins the lookup contract: a known key
// returns (run, true, nil); an unknown key and an empty key both return
// (zero, false, nil) — no error on miss.
func testRunByIdempotencyKeyHitAndMiss(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "agent-x", "user-1")

	want, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_hit", UserID: "user-1", IdempotencyKey: "key-hit"})
	if err != nil {
		t.Fatal(err)
	}

	got, ok, err := s.RunByIdempotencyKey(ctx, "key-hit")
	if err != nil {
		t.Fatalf("RunByIdempotencyKey hit: %v", err)
	}
	if !ok || got.ID != want.ID {
		t.Errorf("hit: got (ok=%v id=%s), want (ok=true id=%s)", ok, got.ID, want.ID)
	}
	if got.AgentID != "a_hit" {
		t.Errorf("hit: identity not preserved: %+v", got)
	}

	_, ok, err = s.RunByIdempotencyKey(ctx, "key-absent")
	if err != nil || ok {
		t.Errorf("miss: got (ok=%v err=%v), want (false, nil)", ok, err)
	}

	_, ok, err = s.RunByIdempotencyKey(ctx, "")
	if err != nil || ok {
		t.Errorf("empty key: got (ok=%v err=%v), want (false, nil)", ok, err)
	}
}

// testCreateRunDeliveryAltKeyRoundTrip: a run created with a second
// durable dedup key persists it beside idempotency_key and reads both back;
// a run created without one reads back empty.
func testCreateRunDeliveryAltKeyRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "agent-x", "user-1")

	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_alt", UserID: "user-1", IdempotencyKey: "key-1", DeliveryAltKey: "alt-1"})
	if err != nil {
		t.Fatal(err)
	}
	if run.DeliveryAltKey != "alt-1" {
		t.Errorf("CreateRun did not return DeliveryAltKey: got %q", run.DeliveryAltKey)
	}
	got, err := s.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.IdempotencyKey != "key-1" || got.DeliveryAltKey != "alt-1" {
		t.Errorf("keys not preserved through GetRun: got (%q, %q) want (key-1, alt-1)", got.IdempotencyKey, got.DeliveryAltKey)
	}

	bare, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_noalt", UserID: "user-1", IdempotencyKey: "key-2"})
	if err != nil {
		t.Fatal(err)
	}
	gotBare, err := s.GetRun(ctx, bare.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotBare.DeliveryAltKey != "" {
		t.Errorf("run without an alt key should read back empty DeliveryAltKey, got %q", gotBare.DeliveryAltKey)
	}
}

// testCreateRunDuplicateDeliveryAltKeyRefused: delivery_alt_key is unique
// like idempotency_key, so two replicas racing on one delivery cannot both
// insert. A collision returns ErrDuplicateIdempotencyKey; distinct alt keys
// and runs with none coexist.
func testCreateRunDuplicateDeliveryAltKeyRefused(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "agent-x", "user-1")

	if _, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a1", UserID: "user-1", IdempotencyKey: "k1", DeliveryAltKey: "dup-alt"}); err != nil {
		t.Fatalf("first CreateRun: %v", err)
	}
	_, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a2", UserID: "user-1", IdempotencyKey: "k2", DeliveryAltKey: "dup-alt"})
	if !errors.Is(err, store.ErrDuplicateIdempotencyKey) {
		t.Fatalf("second CreateRun with the same alt key: got err %v, want ErrDuplicateIdempotencyKey", err)
	}
	if _, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a3", UserID: "user-1", IdempotencyKey: "k3", DeliveryAltKey: "other-alt"}); err != nil {
		t.Errorf("CreateRun with a distinct alt key should succeed, got %v", err)
	}
	for _, id := range []string{"a4", "a5"} {
		if _, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: id, UserID: "user-1", IdempotencyKey: "k-" + id}); err != nil {
			t.Errorf("CreateRun without an alt key (%s) should not collide on NULL: %v", id, err)
		}
	}
}

// testRunByDeliveryKeysMatchesEitherColumn: a key matches a run under
// idempotency_key OR delivery_alt_key; the earliest-started match wins;
// unknown, empty and no keys are a miss without an error.
func testRunByDeliveryKeysMatchesEitherColumn(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "agent-x", "user-1")

	first, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_first", UserID: "user-1", IdempotencyKey: "k-first", DeliveryAltKey: "alt-first"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_second", UserID: "user-1", IdempotencyKey: "k-second", DeliveryAltKey: "alt-second"})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		keys []string
		want string
	}{
		{[]string{"k-first"}, first.ID},
		{[]string{"alt-first"}, first.ID},
		{[]string{"absent", "alt-second"}, second.ID},
		{[]string{"", "k-second"}, second.ID},
		{[]string{"alt-second", "k-first"}, first.ID}, // both match: the earlier run
	} {
		got, ok, err := s.RunByDeliveryKeys(ctx, tc.keys)
		if err != nil || !ok || got.ID != tc.want {
			t.Errorf("RunByDeliveryKeys(%q) = (%s, %v, %v), want %s", tc.keys, got.ID, ok, err, tc.want)
		}
	}
	for _, keys := range [][]string{{"absent"}, {""}, nil} {
		if _, ok, err := s.RunByDeliveryKeys(ctx, keys); err != nil || ok {
			t.Errorf("RunByDeliveryKeys(%q) = (ok=%v, err=%v), want a miss", keys, ok, err)
		}
	}
}

// testCreateRunModelVisibleMidFlight pins the v0.8.x contract added
// after the Web UI started showing "—" for the model column on every
// running run: CreateRun must persist RunIdentity.Model so a SELECT
// against the row returns the resolved model BEFORE FinishRun. The
// previous shape (model written only at FinishRun) made the running
// UI useless for diagnosing tier resolution mid-flight.
func testCreateRunModelVisibleMidFlight(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "agent-x", "user-1")

	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{
		AgentID: "a_midflight",
		UserID:  "user-1",
		Model:   "claude-sonnet-4-6",
	})
	if err != nil {
		t.Fatal(err)
	}
	if run.Model != "claude-sonnet-4-6" {
		t.Errorf("CreateRun returned Model=%q; want claude-sonnet-4-6", run.Model)
	}

	// Critical: read back BEFORE FinishRun. The bug shape this guards
	// against is a backend that accepts Model on the struct but doesn't
	// write it to the row until FinishRun.
	got, err := s.GetRunByAgentID(ctx, "a_midflight")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.RunRunning {
		t.Fatalf("expected status=running before FinishRun, got %q", got.Status)
	}
	if got.Model != "claude-sonnet-4-6" {
		t.Errorf("GetRunByAgentID returned Model=%q on a still-running row; want claude-sonnet-4-6", got.Model)
	}
}

// testCreateRunModelEmptyStaysEmpty: a CreateRun without Model must
// leave the column unset (NULL / empty). Back-compat with older
// callers and with sub-agent paths where the model is filled in later.
func testCreateRunModelEmptyStaysEmpty(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "agent-x", "user-1")

	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{
		AgentID: "a_nomodel",
		UserID:  "user-1",
		// Model deliberately empty
	})
	if err != nil {
		t.Fatal(err)
	}
	if run.Model != "" {
		t.Errorf("CreateRun returned Model=%q on empty input; want empty", run.Model)
	}
	got, _ := s.GetRunByAgentID(ctx, "a_nomodel")
	if got.Model != "" {
		t.Errorf("read-back Model=%q on empty input; want empty", got.Model)
	}
}

func testGetRunByAgentIDNotFound(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, id := range []string{"a_does_not_exist", ""} {
		_, err := s.GetRunByAgentID(ctx, id)
		var nf *store.ErrNotFound
		if !errors.As(err, &nf) {
			t.Errorf("agent_id %q: got %v (%T), want *store.ErrNotFound", id, err, err)
		}
	}
}

func testGetRunByAgentIDReturnsMostRecent(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")

	older, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_reused", UserID: "u"})
	_ = s.FinishRun(ctx, older.ID, store.RunCompleted, "end_turn", store.Usage{}, "")

	time.Sleep(2 * time.Millisecond)
	newer, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_reused", UserID: "u"})

	got, err := s.GetRunByAgentID(ctx, "a_reused")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != newer.ID {
		t.Errorf("got run %s, want most-recent %s (older was %s)", got.ID, newer.ID, older.ID)
	}
}

func testListActiveRunsByUser(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "alice")

	r1, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_1", UserID: "alice"})
	r2, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_2", UserID: "alice"})
	_, _ = s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_other", UserID: "bob"})
	_ = s.FinishRun(ctx, r1.ID, store.RunCompleted, "end_turn", store.Usage{}, "")

	active, err := s.ListActiveRunsByUser(ctx, "", "alice", store.RunRunning)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].ID != r2.ID {
		ids := make([]string, len(active))
		for i, r := range active {
			ids[i] = r.ID
		}
		t.Errorf("running for alice: got %v, want [%s]", ids, r2.ID)
	}

	all, _ := s.ListActiveRunsByUser(ctx, "", "alice", "")
	if len(all) != 2 {
		t.Errorf("all for alice: got %d, want 2", len(all))
	}
	for _, r := range all {
		if r.UserID == "bob" {
			t.Errorf("bob's run leaked into alice's list: %s", r.ID)
		}
	}

	if got, _ := s.ListActiveRunsByUser(ctx, "", "", store.RunRunning); len(got) != 0 {
		t.Errorf("empty userID should return no rows, got %d", len(got))
	}
}

// User ids are unique only within a tenant. Another tenant's NEWER runs for a
// colliding user id must not use up the row bound before the tenant filter
// applies: tenant A's 5 older runs all come back even though tenant B has 150
// newer ones for the same "alice".
func testListActiveRunsByUserTenantFilterBeforeLimit(t *testing.T, s store.Store) {
	ctx := context.Background()
	seed := func(tenant string, n int) {
		sess, err := s.CreateSession(ctx, tenant, "a", "alice")
		if err != nil {
			t.Fatalf("CreateSession(%s): %v", tenant, err)
		}
		for i := 0; i < n; i++ {
			if _, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{
				AgentID: fmt.Sprintf("a_%s_%d", tenant, i), UserID: "alice", TenantID: tenant,
			}); err != nil {
				t.Fatalf("CreateRun(%s,%d): %v", tenant, i, err)
			}
		}
	}
	seed("tenant-a", 5)
	seed("tenant-b", 150)

	got, err := s.ListActiveRunsByUser(ctx, "tenant-a", "alice", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Errorf("tenant-a listed %d runs, want all 5", len(got))
	}
	for _, r := range got {
		if r.TenantID != "tenant-a" {
			t.Errorf("tenant-a listing returned a %q run: %s", r.TenantID, r.AgentID)
		}
	}
	if running, _ := s.ListActiveRunsByUser(ctx, "tenant-a", "alice", store.RunRunning); len(running) != 5 {
		t.Errorf("tenant-a running listed %d runs, want all 5", len(running))
	}
	if all, _ := s.ListActiveRunsByUser(ctx, "", "alice", ""); len(all) != 100 {
		t.Errorf("all-tenants listed %d runs, want the 100-row bound", len(all))
	}
}

// --- RFC BE: ListSessions + SetSessionMeta ---

func strPtr(s string) *string      { return &s }
func boolPtr(b bool) *bool         { return &b }
func tagsPtr(t []string) *[]string { return &t }

func summaryIDs(list []store.SessionSummary) []string {
	out := make([]string, len(list))
	for i, x := range list {
		out[i] = x.SessionID
	}
	return out
}

// testListSessions exercises the RFC BE browse/search surface: every filter axis
// independently, archived exclude-by-default, pinned-first ordering, the
// token/cost/run_count aggregation, and offset pagination — across two tenants,
// two users, and two agents.
// testListSessionsTagEscaping is the RFC BE review regression: a tag containing
// a JSON-special character (a double-quote) must still be matched by the tag
// filter. Before the fix the filter searched for the raw `"tag"` needle while
// EncodeTags stored the tag JSON-escaped, so such a tag could never match its
// own chat. Runs on both backends (the fix is shared store.EncodeTagMatch).
func testListSessionsTagEscaping(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, err := s.CreateSession(ctx, "t1", "agentA", "alice")
	if err != nil {
		t.Fatal(err)
	}
	const quoted = `he said "hi"`
	if err := s.SetSessionMeta(ctx, sess.ID, store.SessionMetaPatch{
		Tags: tagsPtr([]string{quoted, "plain"}),
	}); err != nil {
		t.Fatal(err)
	}
	// The quote-bearing tag matches its chat.
	list, _, err := s.ListSessions(ctx, store.SessionFilter{TenantID: "t1", Tag: quoted}, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].SessionID != sess.ID {
		t.Fatalf("tag=%q = %v, want [%s]", quoted, summaryIDs(list), sess.ID)
	}
	// A different quoted tag does NOT match (no accidental widening).
	list, _, _ = s.ListSessions(ctx, store.SessionFilter{TenantID: "t1", Tag: `she said "bye"`}, 50, 0)
	if len(list) != 0 {
		t.Fatalf("tag=%q = %v, want []", `she said "bye"`, summaryIDs(list))
	}
}

func testListSessions(t *testing.T, s store.Store) {
	ctx := context.Background()

	// t1 / alice / agentA — 2 completed runs (tokens + cost aggregate).
	s1, _ := s.CreateSession(ctx, "t1", "agentA", "alice")
	r11, _ := s.CreateRun(ctx, s1.ID, store.RunIdentity{UserID: "alice", TenantID: "t1"})
	r12, _ := s.CreateRun(ctx, s1.ID, store.RunIdentity{UserID: "alice", TenantID: "t1"})
	if err := s.FinishRun(ctx, r11.ID, store.RunCompleted, "end_turn", store.Usage{InputTokens: 100, OutputTokens: 50, Cost: 0.5, CostCurrency: "USD", Model: "m", Provider: "p"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(ctx, r12.ID, store.RunCompleted, "end_turn", store.Usage{InputTokens: 10, OutputTokens: 5, Cost: 0.25, CostCurrency: "USD", Model: "m", Provider: "p"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSessionMeta(ctx, s1.ID, store.SessionMetaPatch{
		Title: strPtr("Quarterly Review"),
		Tags:  tagsPtr([]string{"urgent", "q3"}),
	}); err != nil {
		t.Fatal(err)
	}

	// t1 / bob / agentB — 1 still-running run.
	s2, _ := s.CreateSession(ctx, "t1", "agentB", "bob")
	if _, err := s.CreateRun(ctx, s2.ID, store.RunIdentity{UserID: "bob", TenantID: "t1"}); err != nil {
		t.Fatal(err)
	}

	// t2 / carol / agentA — 1 completed run (different tenant).
	s3, _ := s.CreateSession(ctx, "t2", "agentA", "carol")
	r31, _ := s.CreateRun(ctx, s3.ID, store.RunIdentity{UserID: "carol", TenantID: "t2"})
	_ = s.FinishRun(ctx, r31.ID, store.RunCompleted, "end_turn", store.Usage{InputTokens: 20, OutputTokens: 10, Cost: 0.2, CostCurrency: "USD", Model: "m", Provider: "p"}, "")

	// t1 / alice / agentA — pinned; tag "q3-plan" (quote-boundary check vs "q3").
	s4, _ := s.CreateSession(ctx, "t1", "agentA", "alice")
	r41, _ := s.CreateRun(ctx, s4.ID, store.RunIdentity{UserID: "alice", TenantID: "t1"})
	_ = s.FinishRun(ctx, r41.ID, store.RunCompleted, "end_turn", store.Usage{Model: "m", Provider: "p"}, "")
	if err := s.SetSessionMeta(ctx, s4.ID, store.SessionMetaPatch{Pinned: boolPtr(true), Tags: tagsPtr([]string{"q3-plan"})}); err != nil {
		t.Fatal(err)
	}

	// t1 / alice — archived (excluded by default).
	s5, _ := s.CreateSession(ctx, "t1", "agentA", "alice")
	if err := s.SetSessionMeta(ctx, s5.ID, store.SessionMetaPatch{Archived: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}

	byID := func(list []store.SessionSummary) map[string]store.SessionSummary {
		m := map[string]store.SessionSummary{}
		for _, x := range list {
			m[x.SessionID] = x
		}
		return m
	}

	// 1. Tenant t1, default (archived excluded): S1, S2, S4.
	list, total, err := s.ListSessions(ctx, store.SessionFilter{TenantID: "t1"}, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 {
		t.Errorf("t1 total = %d, want 3 (%v)", total, summaryIDs(list))
	}
	m := byID(list)
	if _, ok := m[s1.ID]; !ok {
		t.Errorf("t1 list missing s1")
	}
	if _, ok := m[s3.ID]; ok {
		t.Errorf("t1 list leaked t2's s3 (tenant isolation)")
	}
	if _, ok := m[s5.ID]; ok {
		t.Errorf("t1 list included archived s5 by default")
	}
	// Pinned-first ordering.
	if len(list) == 0 || list[0].SessionID != s4.ID {
		t.Errorf("pinned session should sort first; got %v", summaryIDs(list))
	}
	// Aggregation on S1.
	agg := m[s1.ID]
	if agg.RunCount != 2 || agg.InputTokens != 110 || agg.OutputTokens != 55 {
		t.Errorf("s1 aggregate = run_count %d in %d out %d, want 2/110/55", agg.RunCount, agg.InputTokens, agg.OutputTokens)
	}
	if agg.Cost < 0.75-1e-9 || agg.Cost > 0.75+1e-9 {
		t.Errorf("s1 cost = %v, want 0.75", agg.Cost)
	}
	if agg.Status != store.RunCompleted {
		t.Errorf("s1 status = %q, want completed", agg.Status)
	}
	if agg.Title != "Quarterly Review" {
		t.Errorf("s1 title = %q, want Quarterly Review", agg.Title)
	}
	if len(agg.Tags) != 2 {
		t.Errorf("s1 tags = %v, want [urgent q3]", agg.Tags)
	}
	// S2 (running) reports a "running" derived status.
	if m[s2.ID].Status != store.RunRunning {
		t.Errorf("s2 status = %q, want running", m[s2.ID].Status)
	}

	// 2. Tenant + user filter → S1, S4 (both alice); not S2 (bob).
	list, _, _ = s.ListSessions(ctx, store.SessionFilter{TenantID: "t1", UserID: "alice"}, 50, 0)
	m = byID(list)
	if len(list) != 2 || m[s1.ID].SessionID == "" || m[s4.ID].SessionID == "" {
		t.Errorf("t1/alice = %v, want [s1 s4]", summaryIDs(list))
	}

	// 3. Agent filter.
	list, _, _ = s.ListSessions(ctx, store.SessionFilter{TenantID: "t1", AgentName: "agentB"}, 50, 0)
	if len(list) != 1 || list[0].SessionID != s2.ID {
		t.Errorf("t1/agentB = %v, want [s2]", summaryIDs(list))
	}

	// 4. Status filter.
	list, _, _ = s.ListSessions(ctx, store.SessionFilter{TenantID: "t1", Status: store.RunRunning}, 50, 0)
	if len(list) != 1 || list[0].SessionID != s2.ID {
		t.Errorf("t1/running = %v, want [s2]", summaryIDs(list))
	}
	list, _, _ = s.ListSessions(ctx, store.SessionFilter{TenantID: "t1", Status: store.RunCompleted}, 50, 0)
	if m = byID(list); len(list) != 2 || m[s1.ID].SessionID == "" || m[s4.ID].SessionID == "" {
		t.Errorf("t1/completed = %v, want [s1 s4]", summaryIDs(list))
	}

	// 5. Archived inclusion → 4 (adds S5).
	_, total, _ = s.ListSessions(ctx, store.SessionFilter{TenantID: "t1", IncludeArchived: true}, 50, 0)
	if total != 4 {
		t.Errorf("t1 include-archived total = %d, want 4", total)
	}

	// 6. Pinned-only filter.
	list, _, _ = s.ListSessions(ctx, store.SessionFilter{TenantID: "t1", IncludePinned: true}, 50, 0)
	if len(list) != 1 || list[0].SessionID != s4.ID {
		t.Errorf("t1/pinned-only = %v, want [s4]", summaryIDs(list))
	}

	// 7. Tag filter — exact-token, quote-boundary safe ("q3" must NOT match "q3-plan").
	list, _, _ = s.ListSessions(ctx, store.SessionFilter{TenantID: "t1", Tag: "q3"}, 50, 0)
	if len(list) != 1 || list[0].SessionID != s1.ID {
		t.Errorf("t1/tag=q3 = %v, want [s1] (must not match s4's \"q3-plan\")", summaryIDs(list))
	}

	// 8. Title-contains (case-insensitive).
	list, _, _ = s.ListSessions(ctx, store.SessionFilter{TenantID: "t1", TitleContains: "quarterly"}, 50, 0)
	if len(list) != 1 || list[0].SessionID != s1.ID {
		t.Errorf("t1/title~quarterly = %v, want [s1]", summaryIDs(list))
	}

	// 9. Pagination (limit/offset + stable total).
	page1, total, _ := s.ListSessions(ctx, store.SessionFilter{TenantID: "t1"}, 2, 0)
	if len(page1) != 2 || total != 3 {
		t.Errorf("page1 = %d rows total %d, want 2/3", len(page1), total)
	}
	page2, total2, _ := s.ListSessions(ctx, store.SessionFilter{TenantID: "t1"}, 2, 2)
	if len(page2) != 1 || total2 != 3 {
		t.Errorf("page2 = %d rows total %d, want 1/3", len(page2), total2)
	}

	// 10. All-tenants (empty TenantID) spans t1 + t2 non-archived: S1,S2,S4,S3 = 4.
	_, total, _ = s.ListSessions(ctx, store.SessionFilter{}, 50, 0)
	if total != 4 {
		t.Errorf("all-tenants total = %d, want 4", total)
	}

	// 11. ExcludeAgents drops those agents' sessions from BOTH the page and the
	// total. This is what hides loomcycle's own maintenance agents from History:
	// a consolidation pass spawns a dozen-plus extractor children per run and each
	// is a session, so without it a user's chat list is mostly runtime bookkeeping.
	// Asserted with TWO names because one is the shape that silently works when
	// only the first element is bound.
	excl, exclTotal, err := s.ListSessions(ctx, store.SessionFilter{
		TenantID:      "t1",
		ExcludeAgents: []string{"agentB", "no-such-agent"},
	}, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if exclTotal != 2 {
		t.Errorf("ExcludeAgents total = %d, want 2 (s1 + s4; agentB's s2 excluded): %v", exclTotal, summaryIDs(excl))
	}
	if _, ok := byID(excl)[s2.ID]; ok {
		t.Errorf("ExcludeAgents still returned agentB's session s2: %v", summaryIDs(excl))
	}
	if _, ok := byID(excl)[s1.ID]; !ok {
		t.Errorf("ExcludeAgents dropped an unrelated session s1: %v", summaryIDs(excl))
	}
	// An empty set must be a no-op, not an empty page — `NOT IN ()` is a syntax
	// error, so a backend that emits the clause unconditionally fails here.
	_, noopTotal, err := s.ListSessions(ctx, store.SessionFilter{TenantID: "t1", ExcludeAgents: nil}, 50, 0)
	if err != nil {
		t.Fatalf("ExcludeAgents nil: %v", err)
	}
	if noopTotal != 3 {
		t.Errorf("ExcludeAgents nil total = %d, want 3 — an empty exclusion must not filter", noopTotal)
	}
}

// testListSessionsTenantIsolation asserts a tenant-scoped ListSessions never
// returns another tenant's chats (RFC BE — the load-bearing isolation contract).
func testListSessionsTenantIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	a, _ := s.CreateSession(ctx, "A", "agentA", "u1")
	if _, err := s.CreateRun(ctx, a.ID, store.RunIdentity{UserID: "u1", TenantID: "A"}); err != nil {
		t.Fatal(err)
	}
	b, _ := s.CreateSession(ctx, "B", "agentB", "u2")
	if _, err := s.CreateRun(ctx, b.ID, store.RunIdentity{UserID: "u2", TenantID: "B"}); err != nil {
		t.Fatal(err)
	}

	list, total, err := s.ListSessions(ctx, store.SessionFilter{TenantID: "A"}, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(list) != 1 || list[0].SessionID != a.ID {
		t.Fatalf("tenant A list = %v (total %d), want only [%s]", summaryIDs(list), total, a.ID)
	}
	for _, x := range list {
		if x.SessionID == b.ID || x.TenantID == "B" {
			t.Errorf("tenant B's session %s leaked into tenant A's list", b.ID)
		}
	}
}

// testSetSessionMeta round-trips every metadata field, asserts a partial patch
// leaves the rest unchanged, archive sets/clears archived_at, a summary write
// stamps summary_updated_at, and a missing id returns ErrNotFound (RFC BE).
func testSetSessionMeta(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "agentA", "alice")

	// Round-trip each field.
	if err := s.SetSessionMeta(ctx, sess.ID, store.SessionMetaPatch{
		Title:       strPtr("My Chat"),
		Description: strPtr("a description"),
		Summary:     strPtr("a recap"),
		Tags:        tagsPtr([]string{"a", "b"}),
		Pinned:      boolPtr(true),
		Archived:    boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "My Chat" || got.Description != "a description" || got.Summary != "a recap" {
		t.Errorf("meta round-trip: title=%q desc=%q summary=%q", got.Title, got.Description, got.Summary)
	}
	if len(got.Tags) != 2 || got.Tags[0] != "a" || got.Tags[1] != "b" {
		t.Errorf("tags round-trip = %v, want [a b]", got.Tags)
	}
	if !got.Pinned {
		t.Errorf("pinned not set")
	}
	if got.ArchivedAt.IsZero() {
		t.Errorf("archived_at not stamped on archive")
	}
	if got.SummaryUpdatedAt.IsZero() {
		t.Errorf("summary_updated_at not stamped on summary write")
	}
	firstSummaryStamp := got.SummaryUpdatedAt

	// Partial patch: only description changes; the rest survive untouched.
	if err := s.SetSessionMeta(ctx, sess.ID, store.SessionMetaPatch{Description: strPtr("changed")}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetSession(ctx, sess.ID)
	if got.Description != "changed" {
		t.Errorf("partial patch description = %q, want changed", got.Description)
	}
	if got.Title != "My Chat" || !got.Pinned || len(got.Tags) != 2 || got.Summary != "a recap" {
		t.Errorf("partial patch clobbered other fields: title=%q pinned=%v tags=%v summary=%q",
			got.Title, got.Pinned, got.Tags, got.Summary)
	}

	// Un-archive clears archived_at.
	if err := s.SetSessionMeta(ctx, sess.ID, store.SessionMetaPatch{Archived: boolPtr(false)}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetSession(ctx, sess.ID)
	if !got.ArchivedAt.IsZero() {
		t.Errorf("archived_at not cleared on un-archive: %v", got.ArchivedAt)
	}

	// A fresh summary write refreshes summary_updated_at (idempotent recap).
	if err := s.SetSessionMeta(ctx, sess.ID, store.SessionMetaPatch{Summary: strPtr("newer recap")}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetSession(ctx, sess.ID)
	if got.Summary != "newer recap" {
		t.Errorf("summary re-write = %q, want 'newer recap'", got.Summary)
	}
	if got.SummaryUpdatedAt.Before(firstSummaryStamp) {
		t.Errorf("summary_updated_at went backwards on re-write: %v < %v", got.SummaryUpdatedAt, firstSummaryStamp)
	}

	// Tags can be cleared to an explicit empty set (reads back as no tags).
	if err := s.SetSessionMeta(ctx, sess.ID, store.SessionMetaPatch{Tags: tagsPtr([]string{})}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetSession(ctx, sess.ID)
	if len(got.Tags) != 0 {
		t.Errorf("cleared tags = %v, want empty", got.Tags)
	}

	// ErrNotFound on a missing id (patch present).
	var nf *store.ErrNotFound
	if err := s.SetSessionMeta(ctx, "s_does_not_exist", store.SessionMetaPatch{Title: strPtr("x")}); !errors.As(err, &nf) {
		t.Errorf("SetSessionMeta on missing id: got %v (%T), want *store.ErrNotFound", err, err)
	}
	// ErrNotFound on a missing id (empty patch).
	if err := s.SetSessionMeta(ctx, "s_missing2", store.SessionMetaPatch{}); !errors.As(err, &nf) {
		t.Errorf("empty patch on missing id: got %v, want *store.ErrNotFound", err)
	}
	// Empty patch on an existing id is a no-op (nil error).
	if err := s.SetSessionMeta(ctx, sess.ID, store.SessionMetaPatch{}); err != nil {
		t.Errorf("empty patch on existing id: got %v, want nil", err)
	}
}

// simIDs / containsSim are the []SessionSimilar analogues of summaryIDs /
// contains for the RFC BE op=related contract tests.
func simIDs(list []store.SessionSimilar) []string {
	out := make([]string, len(list))
	for i, x := range list {
		out[i] = x.SessionID
	}
	return out
}

func containsSim(list []store.SessionSimilar, id string) bool {
	for _, x := range list {
		if x.SessionID == id {
			return true
		}
	}
	return false
}

// testSessionEmbedUpsertSearch round-trips the RFC BE per-session embedding
// index: an upsert on a missing session is an opaque not-found; a cosine search
// ranks chats by similarity to the query (monotone-DESC scores); limit caps the
// page; an upsert REPLACES the vector; and archived chats are excluded by
// default. Hand-built 4-D unit vectors make the ordering hand-verifiable (the
// same style as the memory-embed contract). Unlike memory_embeddings this runs
// on BOTH backends — the session index ranks in Go and needs no vector extension.
func testSessionEmbedUpsertSearch(t *testing.T, s store.Store) {
	ctx := context.Background()

	// Upsert on a missing session is an opaque not-found (no row invented).
	var nf *store.ErrNotFound
	if err := s.SessionEmbedUpsert(ctx, "s_nope", store.SessionEmbedding{
		Provider: "eval", Model: "m", Dimension: 4, Vector: floats32(1, 0, 0, 0),
	}); !errors.As(err, &nf) {
		t.Fatalf("SessionEmbedUpsert on missing session: got %v (%T), want *store.ErrNotFound", err, err)
	}

	// Three chats in one tenant, embedded in different 4-D directions.
	aligned, _ := s.CreateSession(ctx, "t1", "agentA", "alice")
	off45, _ := s.CreateSession(ctx, "t1", "agentA", "alice")
	ortho, _ := s.CreateSession(ctx, "t1", "agentA", "alice")
	seed := []struct {
		id  string
		vec []float32
	}{
		{aligned.ID, floats32(1, 0, 0, 0)},         // aligned with the query
		{off45.ID, floats32(0.7071, 0.7071, 0, 0)}, // 45° off
		{ortho.ID, floats32(0, 1, 0, 0)},           // orthogonal
	}
	for _, e := range seed {
		if err := s.SessionEmbedUpsert(ctx, e.id, store.SessionEmbedding{
			Provider: "eval", Model: "m", Dimension: 4, Vector: e.vec,
		}); err != nil {
			t.Fatalf("SessionEmbedUpsert %s: %v", e.id, err)
		}
	}

	res, err := s.SessionEmbedSearch(ctx, store.SessionFilter{TenantID: "t1"}, floats32(1, 0, 0, 0), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 3 {
		t.Fatalf("got %d results, want 3 (%v)", len(res), simIDs(res))
	}
	if res[0].SessionID != aligned.ID || res[1].SessionID != off45.ID || res[2].SessionID != ortho.ID {
		t.Errorf("ranking = %v, want [aligned off45 ortho]", simIDs(res))
	}
	if !(res[0].Score >= res[1].Score && res[1].Score >= res[2].Score) {
		t.Errorf("scores not monotone-DESC: %v", []float64{res[0].Score, res[1].Score, res[2].Score})
	}

	// limit caps the returned rows.
	top1, err := s.SessionEmbedSearch(ctx, store.SessionFilter{TenantID: "t1"}, floats32(1, 0, 0, 0), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(top1) != 1 || top1[0].SessionID != aligned.ID {
		t.Errorf("limit=1 = %v, want [aligned]", simIDs(top1))
	}

	// An upsert REPLACES the vector: re-point `ortho` at the query and it now wins.
	if err := s.SessionEmbedUpsert(ctx, ortho.ID, store.SessionEmbedding{
		Provider: "eval", Model: "m", Dimension: 4, Vector: floats32(1, 0, 0, 0),
	}); err != nil {
		t.Fatal(err)
	}
	re, _ := s.SessionEmbedSearch(ctx, store.SessionFilter{TenantID: "t1"}, floats32(1, 0, 0, 0), 1)
	if len(re) != 1 || re[0].SessionID != ortho.ID {
		t.Errorf("after re-embed, top = %v, want [ortho]", simIDs(re))
	}

	// Archived chats are excluded by default, included with IncludeArchived.
	if err := s.SetSessionMeta(ctx, aligned.ID, store.SessionMetaPatch{Archived: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	def, _ := s.SessionEmbedSearch(ctx, store.SessionFilter{TenantID: "t1"}, floats32(1, 0, 0, 0), 10)
	if containsSim(def, aligned.ID) {
		t.Errorf("archived chat must be excluded by default; got %v", simIDs(def))
	}
	inc, _ := s.SessionEmbedSearch(ctx, store.SessionFilter{TenantID: "t1", IncludeArchived: true}, floats32(1, 0, 0, 0), 10)
	if !containsSim(inc, aligned.ID) {
		t.Errorf("IncludeArchived should surface the archived chat; got %v", simIDs(inc))
	}
}

// testSessionEmbedSearchTenantFold is the load-bearing isolation contract for
// op=related: the SAME (closest-possible) vector stored in two tenants — a
// tenant-A similarity search must NEVER surface tenant B's chat, and a
// user-scoped search must not surface another user's chat within the tenant.
func testSessionEmbedSearchTenantFold(t *testing.T, s store.Store) {
	ctx := context.Background()
	a, _ := s.CreateSession(ctx, "A", "agentA", "alice")
	b, _ := s.CreateSession(ctx, "B", "agentB", "bob")
	for _, id := range []string{a.ID, b.ID} {
		if err := s.SessionEmbedUpsert(ctx, id, store.SessionEmbedding{
			Provider: "eval", Model: "m", Dimension: 4, Vector: floats32(1, 0, 0, 0),
		}); err != nil {
			t.Fatal(err)
		}
	}
	res, err := s.SessionEmbedSearch(ctx, store.SessionFilter{TenantID: "A"}, floats32(1, 0, 0, 0), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].SessionID != a.ID {
		t.Fatalf("tenant A similarity search = %v, want only [%s]", simIDs(res), a.ID)
	}
	for _, r := range res {
		if r.SessionID == b.ID || r.TenantID == "B" {
			t.Errorf("tenant B chat %s leaked into tenant A similarity search", b.ID)
		}
	}

	// user-scope fold within a tenant: another user's identical-vector chat is
	// excluded when the filter carries UserID.
	carol, _ := s.CreateSession(ctx, "A", "agentA", "carol")
	if err := s.SessionEmbedUpsert(ctx, carol.ID, store.SessionEmbedding{
		Provider: "eval", Model: "m", Dimension: 4, Vector: floats32(1, 0, 0, 0),
	}); err != nil {
		t.Fatal(err)
	}
	byUser, _ := s.SessionEmbedSearch(ctx, store.SessionFilter{TenantID: "A", UserID: "alice"}, floats32(1, 0, 0, 0), 10)
	if len(byUser) != 1 || byUser[0].SessionID != a.ID {
		t.Errorf("user-scope similarity fold = %v, want only alice's [%s]", simIDs(byUser), a.ID)
	}
}

func testListUsers(t *testing.T, s store.Store) {
	ctx := context.Background()
	sessAlice, _ := s.CreateSession(ctx, "t", "a", "alice")
	sessBob, _ := s.CreateSession(ctx, "t", "a", "bob")

	// alice: 2 runs, 1 still running. Tenant "t" on every run so the
	// tenant-scoped ListUsers filter has something to match.
	rA1, _ := s.CreateRun(ctx, sessAlice.ID, store.RunIdentity{AgentID: "a_alice1", UserID: "alice", TenantID: "t"})
	_, _ = s.CreateRun(ctx, sessAlice.ID, store.RunIdentity{AgentID: "a_alice2", UserID: "alice", TenantID: "t"})
	_ = s.FinishRun(ctx, rA1.ID, store.RunCompleted, "end_turn", store.Usage{}, "")

	// bob: 1 run, completed.
	rB1, _ := s.CreateRun(ctx, sessBob.ID, store.RunIdentity{AgentID: "a_bob1", UserID: "bob", TenantID: "t"})
	_ = s.FinishRun(ctx, rB1.ID, store.RunCompleted, "end_turn", store.Usage{}, "")

	// carol lives in a different tenant — must be invisible when the
	// listing is scoped to tenant "t".
	sessCarol, _ := s.CreateSession(ctx, "other", "a", "carol")
	_, _ = s.CreateRun(ctx, sessCarol.ID, store.RunIdentity{AgentID: "a_carol1", UserID: "carol", TenantID: "other"})

	// Empty-userID run should NOT show up in the listing — filtered
	// by the WHERE user_id != '' clause.
	sessAnon, _ := s.CreateSession(ctx, "t", "a", "")
	_, _ = s.CreateRun(ctx, sessAnon.ID, store.RunIdentity{AgentID: "a_anon", UserID: "", TenantID: "t"})

	// Tenant-scoped listing: only tenant "t"'s users (alice + bob), carol
	// excluded.
	users, err := s.ListUsers(ctx, "t")
	if err != nil {
		t.Fatal(err)
	}
	// Order: most-recent activity first. Last run was bob's
	// (CreateRun ordering), then alice's. But CreateRun timestamps
	// are nanosecond-resolution and assigned in order — bob is later
	// than alice.
	wantIDs := map[string]struct {
		running int
		total   int
	}{
		"alice": {running: 1, total: 2},
		"bob":   {running: 0, total: 1},
	}
	if len(users) != len(wantIDs) {
		ids := make([]string, len(users))
		for i, u := range users {
			ids[i] = u.UserID
		}
		t.Fatalf("ListUsers returned %d users, want %d (got %v)", len(users), len(wantIDs), ids)
	}
	for _, u := range users {
		want, ok := wantIDs[u.UserID]
		if !ok {
			t.Errorf("unexpected user_id in result: %q", u.UserID)
			continue
		}
		if u.RunningCount != want.running {
			t.Errorf("%s.running = %d, want %d", u.UserID, u.RunningCount, want.running)
		}
		if u.TotalCount != want.total {
			t.Errorf("%s.total = %d, want %d", u.UserID, u.TotalCount, want.total)
		}
		if u.LastStartedAt.IsZero() {
			t.Errorf("%s.last_started_at is zero; should reflect a real timestamp", u.UserID)
		}
	}

	// All-tenants listing (tenantID "") includes carol from "other".
	all, err := s.ListUsers(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	allIDs := map[string]bool{}
	for _, u := range all {
		allIDs[u.UserID] = true
	}
	for _, want := range []string{"alice", "bob", "carol"} {
		if !allIDs[want] {
			t.Errorf("all-tenants ListUsers missing %q (got %v)", want, allIDs)
		}
	}

	// Focusing a tenant with no users returns an empty list, not an error.
	none, err := s.ListUsers(ctx, "nonexistent")
	if err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Errorf("ListUsers(nonexistent) = %d users, want 0", len(none))
	}
}

// testUserCRUD pins the RFC BX P2a first-class users-table contract:
// create→get→list→update→delete, ErrConflict on a duplicate, ErrNotFound on
// a missing row, created_at stamped when left zero, and access_mode/status
// enum validation on both create and update.
func testUserCRUD(t *testing.T, s store.Store) {
	ctx := context.Background()
	var nf *store.ErrNotFound
	var conflict *store.ErrConflict

	// Get / list on an empty table.
	if _, err := s.UserGet(ctx, "t", "alice"); !errors.As(err, &nf) {
		t.Fatalf("UserGet(absent) err = %v, want *store.ErrNotFound", err)
	}
	if rows, err := s.UserList(ctx, "t"); err != nil || rows == nil || len(rows) != 0 {
		t.Fatalf("UserList(empty) = %v, %v; want empty NON-nil slice", rows, err)
	}

	// Create with CreatedAt left zero — the store must stamp it.
	row := store.UserRow{TenantID: "t", Subject: "alice", DisplayName: "Alice", AccessMode: "tenant", Status: "active", CreatedBy: "ops"}
	if err := s.UserCreate(ctx, row); err != nil {
		t.Fatalf("UserCreate: %v", err)
	}
	got, err := s.UserGet(ctx, "t", "alice")
	if err != nil {
		t.Fatalf("UserGet: %v", err)
	}
	if got.Subject != "alice" || got.DisplayName != "Alice" || got.AccessMode != "tenant" || got.Status != "active" || got.CreatedBy != "ops" {
		t.Errorf("UserGet = %+v, want the created row", got)
	}
	if got.CreatedAt.IsZero() {
		t.Errorf("UserCreate left created_at zero; the store must stamp it")
	}

	// Duplicate (tenant, subject) → ErrConflict.
	if err := s.UserCreate(ctx, row); !errors.As(err, &conflict) {
		t.Fatalf("UserCreate(dup) err = %v, want *store.ErrConflict", err)
	}

	// Enum validation on create — both fields, rejected before insert.
	if err := s.UserCreate(ctx, store.UserRow{TenantID: "t", Subject: "bad", AccessMode: "wat", Status: "active"}); err == nil {
		t.Errorf("UserCreate(bad access_mode) err = nil, want rejection")
	}
	if err := s.UserCreate(ctx, store.UserRow{TenantID: "t", Subject: "bad", AccessMode: "tenant", Status: "wat"}); err == nil {
		t.Errorf("UserCreate(bad status) err = nil, want rejection")
	}

	// List returns the one committed row.
	rows, err := s.UserList(ctx, "t")
	if err != nil || len(rows) != 1 || rows[0].Subject != "alice" {
		t.Fatalf("UserList = %+v, %v; want exactly [alice]", rows, err)
	}

	// Update: change display_name + status; leave access_mode untouched.
	newName, newStatus := "Alice A.", "disabled"
	if err := s.UserUpdate(ctx, "t", "alice", store.UserPatch{DisplayName: &newName, Status: &newStatus}); err != nil {
		t.Fatalf("UserUpdate: %v", err)
	}
	got, _ = s.UserGet(ctx, "t", "alice")
	if got.DisplayName != "Alice A." || got.Status != "disabled" || got.AccessMode != "tenant" {
		t.Errorf("after update = %+v, want name+status changed, access_mode preserved", got)
	}

	// Enum validation on update.
	badMode := "nope"
	if err := s.UserUpdate(ctx, "t", "alice", store.UserPatch{AccessMode: &badMode}); err == nil {
		t.Errorf("UserUpdate(bad access_mode) err = nil, want rejection")
	}
	badStatus := "nope"
	if err := s.UserUpdate(ctx, "t", "alice", store.UserPatch{Status: &badStatus}); err == nil {
		t.Errorf("UserUpdate(bad status) err = nil, want rejection")
	}

	// Update a missing row → ErrNotFound.
	if err := s.UserUpdate(ctx, "t", "ghost", store.UserPatch{DisplayName: &newName}); !errors.As(err, &nf) {
		t.Errorf("UserUpdate(absent) err = %v, want *store.ErrNotFound", err)
	}

	// Delete returns whether a row went; the second delete reports false.
	removed, err := s.UserDelete(ctx, "t", "alice")
	if err != nil || !removed {
		t.Fatalf("UserDelete = %v, %v; want true, nil", removed, err)
	}
	if again, _ := s.UserDelete(ctx, "t", "alice"); again {
		t.Errorf("UserDelete(second) = true, want false (already gone)")
	}
	if _, err := s.UserGet(ctx, "t", "alice"); !errors.As(err, &nf) {
		t.Errorf("UserGet after delete err = %v, want *store.ErrNotFound", err)
	}
}

// testUserTenantIsolation pins that the users table is keyed on
// (tenant_id, subject): two tenants own a same-named subject independently, a
// third tenant sees neither, a list is confined to its tenant, and deleting
// one tenant's row leaves the other's intact. tenantID "" reads all tenants.
func testUserTenantIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	var nf *store.ErrNotFound

	if err := s.UserCreate(ctx, store.UserRow{TenantID: "t1", Subject: "alice", DisplayName: "T1 Alice", AccessMode: "tenant", Status: "active"}); err != nil {
		t.Fatalf("create t1/alice: %v", err)
	}
	if err := s.UserCreate(ctx, store.UserRow{TenantID: "t2", Subject: "alice", DisplayName: "T2 Alice", AccessMode: "isolated", Status: "active"}); err != nil {
		t.Fatalf("create t2/alice (same subject, different tenant must be allowed): %v", err)
	}

	// A third tenant sees neither — an opaque miss, no existence oracle.
	if _, err := s.UserGet(ctx, "t3", "alice"); !errors.As(err, &nf) {
		t.Errorf("UserGet(t3,alice) err = %v, want *store.ErrNotFound (cross-tenant invisible)", err)
	}

	// Each tenant's list contains only its own row.
	t1rows, _ := s.UserList(ctx, "t1")
	if len(t1rows) != 1 || t1rows[0].DisplayName != "T1 Alice" {
		t.Errorf("UserList(t1) = %+v, want only t1's alice", t1rows)
	}
	t2rows, _ := s.UserList(ctx, "t2")
	if len(t2rows) != 1 || t2rows[0].AccessMode != "isolated" {
		t.Errorf("UserList(t2) = %+v, want only t2's alice (isolated)", t2rows)
	}

	// Deleting t1's alice leaves t2's alice intact (delete is tenant-scoped).
	if removed, err := s.UserDelete(ctx, "t1", "alice"); err != nil || !removed {
		t.Fatalf("UserDelete(t1,alice) = %v, %v; want true", removed, err)
	}
	if _, err := s.UserGet(ctx, "t2", "alice"); err != nil {
		t.Errorf("t2's alice gone after deleting t1's alice: %v (delete must be tenant-scoped)", err)
	}
	if _, err := s.UserGet(ctx, "t1", "alice"); !errors.As(err, &nf) {
		t.Errorf("t1's alice still present after its own delete: %v", err)
	}

	// tenantID "" reads across all tenants, ordered by (tenant_id, subject).
	if err := s.UserCreate(ctx, store.UserRow{TenantID: "t1", Subject: "alice", AccessMode: "tenant", Status: "active"}); err != nil {
		t.Fatalf("recreate t1/alice: %v", err)
	}
	all, err := s.UserList(ctx, "")
	if err != nil {
		t.Fatalf("UserList(all): %v", err)
	}
	if len(all) != 2 || all[0].TenantID != "t1" || all[1].TenantID != "t2" {
		t.Fatalf("UserList(\"\") = %+v, want [t1/alice, t2/alice] in tenant order", all)
	}
}

func testListRunsByParentAgentID(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")

	c1, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_child1", ParentAgentID: "a_parent", UserID: "u"})
	c2, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_child2", ParentAgentID: "a_parent", UserID: "u"})
	_, _ = s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_gc", ParentAgentID: "a_child1", UserID: "u"})

	got, err := s.ListRunsByParentAgentID(ctx, "a_parent")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d, want 2 (direct children only)", len(got))
	}
	ids := map[string]bool{got[0].ID: true, got[1].ID: true}
	if !ids[c1.ID] || !ids[c2.ID] {
		t.Errorf("expected children %s and %s, got %+v", c1.ID, c2.ID, got)
	}
}

// A run's children are listed by its run id whatever agent id they name as
// parent: a team walk's member names the walk's starter there, and is still
// the walk's child. Direct children only, oldest first; "" lists nothing.
func testListRunsByParentRunID(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")

	walk, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "team:rev", UserID: "u"})
	if err != nil {
		t.Fatal(err)
	}
	m1, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_m1", ParentAgentID: "a_starter", ParentRunID: walk.ID, UserID: "u", TenantID: "t"})
	time.Sleep(2 * time.Millisecond) // started_at orders the list
	m2, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_m2", ParentAgentID: "team:rev", ParentRunID: walk.ID, UserID: "u", TenantID: "t"})
	_, _ = s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_below", ParentAgentID: "a_m1", ParentRunID: m1.ID, UserID: "u"})
	_, _ = s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_sibling", ParentAgentID: "a_starter", UserID: "u"})

	got, err := s.ListRunsByParentRunID(ctx, walk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != m1.ID || got[1].ID != m2.ID {
		t.Fatalf("children of %s = %+v, want [%s %s]: its direct children only, oldest first", walk.ID, got, m1.ID, m2.ID)
	}
	if got[0].ParentRunID != walk.ID || got[0].ParentAgentID != "a_starter" || got[0].AgentID != "a_m1" || got[0].TenantID != "t" {
		t.Errorf("child row = %+v, want its lineage and identity as written", got[0])
	}
	if none, err := s.ListRunsByParentRunID(ctx, ""); err != nil || len(none) != 0 {
		t.Errorf(`children of "" = %+v, %v; want none (not every top-level run)`, none, err)
	}
	if none, err := s.ListRunsByParentRunID(ctx, "r_no_such_run"); err != nil || len(none) != 0 {
		t.Errorf("children of an unknown run = %+v, %v; want none", none, err)
	}
}

func testUpdateHeartbeat(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_hb", UserID: "u"})

	if err := s.UpdateHeartbeat(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	first, _ := s.GetRunByAgentID(ctx, "a_hb")
	if first.LastHeartbeatAt.IsZero() {
		t.Fatal("first heartbeat should be non-zero")
	}

	time.Sleep(2 * time.Millisecond)
	_ = s.UpdateHeartbeat(ctx, run.ID)
	second, _ := s.GetRunByAgentID(ctx, "a_hb")
	if !second.LastHeartbeatAt.After(first.LastHeartbeatAt) {
		t.Errorf("heartbeat not monotonic: first=%v second=%v", first.LastHeartbeatAt, second.LastHeartbeatAt)
	}

	// Finish the run, then try another heartbeat — must be a no-op.
	_ = s.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{}, "")
	final, _ := s.GetRunByAgentID(ctx, "a_hb")
	time.Sleep(2 * time.Millisecond)
	_ = s.UpdateHeartbeat(ctx, run.ID)
	afterFinish, _ := s.GetRunByAgentID(ctx, "a_hb")
	if !afterFinish.LastHeartbeatAt.Equal(final.LastHeartbeatAt) {
		t.Errorf("heartbeat advanced after run terminal: %v vs %v",
			afterFinish.LastHeartbeatAt, final.LastHeartbeatAt)
	}
}

func testFinishRunCancelledTerminal(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_x", UserID: "u"})

	if err := s.FinishRun(ctx, run.ID, store.RunCancelled, "user_clicked_stop", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetRunByAgentID(ctx, "a_x")
	if got.Status != store.RunCancelled {
		t.Errorf("status = %q, want cancelled", got.Status)
	}
	if got.StopReason != "user_clicked_stop" {
		t.Errorf("stop_reason = %q", got.StopReason)
	}

	_ = s.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{}, "")
	again, _ := s.GetRunByAgentID(ctx, "a_x")
	if again.Status != store.RunCancelled {
		t.Errorf("late completed should not overwrite cancelled, got %q", again.Status)
	}
}

// SweepStaleRuns flips runs whose heartbeats are older than the cutoff
// (or that never heartbeated and whose started_at is older than the
// cutoff) to status="failed" with error="heartbeat timeout". Already-
// terminal runs are not touched. Fresh runs that have heartbeated
// recently aren't touched either.
func testSweepStaleRuns(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")

	// 1) A stale run that heartbeated long ago.
	stale, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_stale"})
	_ = s.UpdateHeartbeat(ctx, stale.ID)

	// 2) A run that never heartbeated AND was created before the cutoff
	//    we'll pass below — must also be swept.
	_, _ = s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_no_hb"})

	// Sleep enough that "now" is after both rows' (last_heartbeat_at
	// or started_at). We previously ran with 60ms sleep + 30ms cutoff
	// (= 30ms margin), but PR #232's CI race-detector run flaked: the
	// fresh row's heartbeat write landed before the cutoff because
	// `-race`'s 2-5× scheduling slowdown collapsed the 30ms margin.
	// Bumped to 200ms sleep + 100ms cutoff offset = 100ms margin in
	// either direction. Test runtime up by 140ms but no longer
	// timing-sensitive to scheduler load. Same shape as the
	// heartbeat-sweeper fix in PR #224.
	time.Sleep(200 * time.Millisecond)

	// 3) A fresh run that heartbeated AFTER the cutoff — must NOT be
	//    swept.
	fresh, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_fresh"})
	_ = s.UpdateHeartbeat(ctx, fresh.ID)

	// 4) An already-terminal run — must NOT be touched.
	terminalRun, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_terminal"})
	_ = s.FinishRun(ctx, terminalRun.ID, store.RunCompleted, "end_turn", store.Usage{}, "")

	// Cutoff: derived from the rows' RECORDED timestamps, not from the wall
	// clock.
	//
	// This is the third time this assertion has flaked (PR #224, PR #232, and a
	// -race run on PR #897), and the first two answers were to widen the margin —
	// 30ms, then 100ms. That treats the symptom. The cause is that a
	// `time.Now()`-relative cutoff measures the gap between the fresh row's
	// heartbeat and THE MOMENT THIS LINE RUNS, so any scheduling stall in between
	// (creating and finishing the terminal row, under -race, on a loaded runner)
	// ages the fresh row past the cutoff and it gets swept. No constant fixes
	// that: a big enough stall beats any margin, and a bigger margin just makes
	// the flake rarer and slower to diagnose.
	//
	// The gap the test actually needs is between the rows themselves, and both
	// endpoints are already persisted. Reading them back and splitting the
	// difference makes the cutoff exact whatever the scheduler did — the sleep
	// above still creates the gap, but nothing after the fresh heartbeat can
	// close it.
	staleRow, err := s.GetRunByAgentID(ctx, "a_stale")
	if err != nil {
		t.Fatalf("read back the stale row: %v", err)
	}
	noHBRow, err := s.GetRunByAgentID(ctx, "a_no_hb")
	if err != nil {
		t.Fatalf("read back the no-heartbeat row: %v", err)
	}
	freshRow, err := s.GetRunByAgentID(ctx, "a_fresh")
	if err != nil {
		t.Fatalf("read back the fresh row: %v", err)
	}
	// The sweeper compares last_heartbeat_at when a row has one and started_at
	// when it does not, so the cutoff must clear BOTH of the doomed rows' clocks.
	doomed := staleRow.LastHeartbeatAt
	if noHBRow.StartedAt.After(doomed) {
		doomed = noHBRow.StartedAt
	}
	if !freshRow.LastHeartbeatAt.After(doomed) {
		t.Fatalf("fixture: the fresh row (%v) must be strictly newer than the doomed rows (%v) — the sleep above did not create a gap",
			freshRow.LastHeartbeatAt, doomed)
	}
	cutoff := doomed.Add(freshRow.LastHeartbeatAt.Sub(doomed) / 2)

	swept, err := s.SweepStaleRuns(ctx, cutoff)
	if err != nil {
		t.Fatal(err)
	}
	if swept != 2 {
		t.Errorf("SweepStaleRuns returned %d, want 2 (stale + noHB)", swept)
	}

	// Verify per-row outcomes.
	staleAfter, _ := s.GetRunByAgentID(ctx, "a_stale")
	if staleAfter.Status != store.RunFailed {
		t.Errorf("stale row: status=%q, want failed", staleAfter.Status)
	}
	if staleAfter.ErrorMsg != "heartbeat timeout" {
		t.Errorf("stale row: error=%q, want \"heartbeat timeout\"", staleAfter.ErrorMsg)
	}
	noHBAfter, _ := s.GetRunByAgentID(ctx, "a_no_hb")
	if noHBAfter.Status != store.RunFailed {
		t.Errorf("no-heartbeat row: status=%q, want failed", noHBAfter.Status)
	}
	freshAfter, _ := s.GetRunByAgentID(ctx, "a_fresh")
	if freshAfter.Status != store.RunRunning {
		t.Errorf("fresh row was swept: status=%q, want running", freshAfter.Status)
	}
	terminalAfter, _ := s.GetRunByAgentID(ctx, "a_terminal")
	if terminalAfter.Status != store.RunCompleted {
		t.Errorf("terminal row was clobbered: status=%q, want completed", terminalAfter.Status)
	}

	// Idempotent: a second sweep with the same cutoff is a no-op (the
	// runs are no longer status='running').
	swept2, err := s.SweepStaleRuns(ctx, cutoff)
	if err != nil {
		t.Fatal(err)
	}
	if swept2 != 0 {
		t.Errorf("second sweep returned %d, want 0", swept2)
	}
}

// testSweepStaleRunsSkipsPaused pins the F42 / RFC X Phase 2 sweeper guard:
// a run that's intentionally parked (pause_state='paused') is NEVER swept
// stale even when it has no heartbeat and an old started_at — otherwise a
// snapshotted+restored paused run would be marked failed before resume
// re-dispatches it. A stale pause_state='running' run is still swept.
//
// FAIL-BEFORE: the sweeper UPDATE had no pause_state guard, so the paused row
// (no heartbeat, old started_at) matched and was marked failed.
func testSweepStaleRunsSkipsPaused(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")

	// A paused run with no heartbeat — represents a restored mid-run snapshot.
	paused, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_paused_skip"})
	if err := s.SetRunPauseState(ctx, paused.ID, store.PauseStatePaused); err != nil {
		t.Fatal(err)
	}
	// A normal running run with no heartbeat — must still be swept.
	_, _ = s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_running_sweep"})

	// Both created before this cutoff (no heartbeat → started_at branch).
	time.Sleep(50 * time.Millisecond)
	cutoff := time.Now()

	swept, err := s.SweepStaleRuns(ctx, cutoff)
	if err != nil {
		t.Fatal(err)
	}
	if swept != 1 {
		t.Errorf("SweepStaleRuns swept %d, want 1 (only the running run; the paused one is skipped)", swept)
	}
	pausedAfter, _ := s.GetRunByAgentID(ctx, "a_paused_skip")
	if pausedAfter.Status != store.RunRunning {
		t.Errorf("paused run was swept: status=%q, want running (paused runs are intentionally parked)", pausedAfter.Status)
	}
	runningAfter, _ := s.GetRunByAgentID(ctx, "a_running_sweep")
	if runningAfter.Status != store.RunFailed {
		t.Errorf("stale running run not swept: status=%q, want failed", runningAfter.Status)
	}
}

// testCreateRunInteractiveRoundTrip pins that runs.interactive (F42 / RFC X
// Phase 2) is persisted at CreateRun and round-trips on read — needed so a
// restored paused run re-dispatches with the correct park-vs-complete
// semantics. Default is false.
func testCreateRunInteractiveRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")

	batch, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_batch"})
	if got, _ := s.GetRun(ctx, batch.ID); got.Interactive {
		t.Errorf("batch run Interactive = true, want false (default)")
	}

	inter, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_inter", Interactive: true})
	if !inter.Interactive {
		t.Errorf("CreateRun returned Interactive=false for an interactive run")
	}
	got, _ := s.GetRun(ctx, inter.ID)
	if !got.Interactive {
		t.Errorf("interactive run Interactive=false on read-back (did not persist)")
	}
}

// A run created with a caller-minted id is stored, and read back, under that
// id; without one the store mints its own.
func testCreateRunUnderAMintedID(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")
	id := store.NewRunID()
	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{ID: id, AgentID: "a_minted"})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if run.ID != id {
		t.Errorf("CreateRun returned id %q, want the minted %q", run.ID, id)
	}
	if got, err := s.GetRun(ctx, id); err != nil || got.AgentID != "a_minted" {
		t.Errorf("GetRun(%q) = %+v, %v; want the run created under it", id, got, err)
	}
	other, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_store"})
	if err != nil || other.ID == "" || other.ID == id {
		t.Errorf("a run with no minted id got id %q (err %v), want one the store minted", other.ID, err)
	}
}

// RFC AX: the operator_key_restricted column round-trips on both backends —
// false by default (fail-open), true when stamped, and it survives a fresh read
// (so a resumed / snapshot-restored run reconstructs its restriction).
func testCreateRunOperatorKeyRestrictedRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")

	allowed, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_ok_default"})
	if allowed.OperatorKeyRestricted {
		t.Errorf("default OperatorKeyRestricted = true, want false (fail-open)")
	}
	if got, _ := s.GetRun(ctx, allowed.ID); got.OperatorKeyRestricted {
		t.Errorf("default run OperatorKeyRestricted = true on read-back, want false")
	}

	restricted, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_ok_restricted", OperatorKeyRestricted: true})
	if !restricted.OperatorKeyRestricted {
		t.Errorf("CreateRun returned OperatorKeyRestricted=false for a restricted run")
	}
	got, _ := s.GetRun(ctx, restricted.ID)
	if !got.OperatorKeyRestricted {
		t.Errorf("restricted run OperatorKeyRestricted=false on read-back (did not persist)")
	}
}

// RFC BX P2b: the isolated column round-trips on both backends — false by
// default (fail-open), true when stamped, and it survives a fresh read (so a
// resumed / snapshot-restored run reconstructs its data-scope confinement).
func testCreateRunIsolatedRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")

	unconfined, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_iso_default"})
	if unconfined.Isolated {
		t.Errorf("default Isolated = true, want false (fail-open)")
	}
	if got, _ := s.GetRun(ctx, unconfined.ID); got.Isolated {
		t.Errorf("default run Isolated = true on read-back, want false")
	}

	isolated, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_iso_confined", Isolated: true})
	if !isolated.Isolated {
		t.Errorf("CreateRun returned Isolated=false for an isolated run")
	}
	got, _ := s.GetRun(ctx, isolated.ID)
	if !got.Isolated {
		t.Errorf("isolated run Isolated=false on read-back (did not persist)")
	}
}

// The no-user-scope bit round-trips on both backends, on a run and a queued
// run, through every read a resume or a listing uses: false by default, true
// when stamped. Resume has no trigger to re-derive it from, so a run that
// lost it on its row came back resolving $cred: in its user's own scope.
// Withholding a live run's user scope persists on its row — the only record a
// resume has — leaves every other run alone, and refuses an unknown run.
func testWithholdRunUserScope(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")
	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_withhold"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_withhold_other"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // twice: setting a set bit is no error
		if err := s.WithholdRunUserScope(ctx, run.ID); err != nil {
			t.Fatalf("WithholdRunUserScope #%d: %v", i+1, err)
		}
	}
	if got, _ := s.GetRun(ctx, run.ID); !got.CredentialsNoUserScope {
		t.Error("the withheld run reads credentials_no_user_scope=false")
	}
	if got, _ := s.GetRun(ctx, other.ID); got.CredentialsNoUserScope {
		t.Error("another run of the session was withheld too")
	}
	var nf *store.ErrNotFound
	if err := s.WithholdRunUserScope(ctx, "r_no_such_run"); !errors.As(err, &nf) {
		t.Errorf("an unknown run: %v, want *ErrNotFound", err)
	}
}

// Starting a draft or a queued run writes the no-user-scope bit its start
// decided — a draft another user starts is withheld though its row was
// written without — and never clears one the row already holds.
func testStartRunCarriesTheNoUserScopeOneWay(t *testing.T, s store.Store) {
	ctx := context.Background()
	draft := newDraft(t, s, "t", "alice", "a_cnus_draft")
	if _, err := s.StartConfiguredRun(ctx, draft.ID, store.RunIdentity{CredentialsNoUserScope: true}, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetRun(ctx, draft.ID); !got.CredentialsNoUserScope {
		t.Error("a draft started with the bit reads credentials_no_user_scope=false")
	}
	sess, _ := s.CreateSession(ctx, "t", "a", "u")
	queued, err := s.CreateQueuedRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_cnus_q", CredentialsNoUserScope: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartQueuedRun(ctx, queued.ID, store.RunIdentity{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetRun(ctx, queued.ID); !got.CredentialsNoUserScope {
		t.Error("starting a queued run cleared the bit it was queued with")
	}
}

func testCreateRunCredentialsNoUserScopeRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")

	plain, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_cnus_default"})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetRun(ctx, plain.ID); plain.CredentialsNoUserScope || got.CredentialsNoUserScope {
		t.Errorf("default CredentialsNoUserScope = %v / %v on read-back, want false", plain.CredentialsNoUserScope, got.CredentialsNoUserScope)
	}

	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_cnus_set", CredentialsNoUserScope: true})
	if err != nil {
		t.Fatal(err)
	}
	if !run.CredentialsNoUserScope {
		t.Error("CreateRun returned CredentialsNoUserScope=false for a run stamped with it")
	}
	if got, _ := s.GetRun(ctx, run.ID); !got.CredentialsNoUserScope {
		t.Error("GetRun: CredentialsNoUserScope=false on read-back (did not persist)")
	}
	if got, _ := s.GetRunByAgentID(ctx, "a_cnus_set"); !got.CredentialsNoUserScope {
		t.Error("GetRunByAgentID: CredentialsNoUserScope=false on read-back")
	}
	if runs, _ := s.RunsForSession(ctx, sess.ID); len(runs) != 2 || runs[0].CredentialsNoUserScope == runs[1].CredentialsNoUserScope {
		t.Errorf("RunsForSession: %d runs, want one with the bit and one without", len(runs))
	}

	queued, err := s.CreateQueuedRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_cnus_queued", CredentialsNoUserScope: true})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetRun(ctx, queued.ID); !got.CredentialsNoUserScope {
		t.Error("a queued run: CredentialsNoUserScope=false on read-back")
	}
}

// RFC DD Gap 1: the run_config column round-trips on both backends, BYTE FOR
// BYTE. The store never interprets the record — internal/config imports
// internal/store, so it cannot name those types — which makes "the bytes come
// back unchanged" the store's entire contract here.
//
// The absent case matters as much as the present one: a run with no record must
// read back NULL, not an empty JSON object, because resume distinguishes "no
// record, fall back to the definition" from "a record that says nothing".
func testCreateRunConfigRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")

	bare, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_cfg_absent"})
	if err != nil {
		t.Fatalf("CreateRun(no config): %v", err)
	}
	if got, _ := s.GetRun(ctx, bare.ID); len(got.RunConfig) != 0 {
		t.Errorf("a run with no config read back %q, want empty — resume would "+
			"treat it as a record and stop falling back to the definition", got.RunConfig)
	}

	cfg := json.RawMessage(`{"sampling":{"temperature":0.11},"hosts":{"has_list":true}}`)
	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_cfg_present", RunConfig: cfg})
	if err != nil {
		t.Fatalf("CreateRun(with config): %v", err)
	}
	if string(run.RunConfig) != string(cfg) {
		t.Errorf("CreateRun returned config %q, want %q", run.RunConfig, cfg)
	}
	got, err := s.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	// Compare semantically: Postgres stores JSONB and may reorder keys or
	// normalise whitespace, so a byte compare would fail there for reasons that
	// have nothing to do with fidelity.
	var want, have map[string]any
	if err := json.Unmarshal(cfg, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(got.RunConfig, &have); err != nil {
		t.Fatalf("stored config is not valid JSON on read-back (%q): %v", got.RunConfig, err)
	}
	if !reflect.DeepEqual(want, have) {
		t.Errorf("run_config read back as %#v, want %#v", have, want)
	}

	// It must survive the listing reads too — ListPausedRuns is how the
	// snapshot and the boot-time resume sweep both find a paused run.
	if err := s.SetRunPauseState(ctx, run.ID, store.PauseStatePaused); err != nil {
		t.Fatalf("SetRunPauseState: %v", err)
	}
	paused, err := s.ListPausedRuns(ctx)
	if err != nil {
		t.Fatalf("ListPausedRuns: %v", err)
	}
	var seen bool
	for _, r := range paused {
		if r.ID != run.ID {
			continue
		}
		seen = true
		if len(r.RunConfig) == 0 {
			t.Error("ListPausedRuns dropped run_config — the snapshot would capture " +
				"a paused run with no configuration to restore")
		}
	}
	if !seen {
		t.Fatalf("run %s not returned by ListPausedRuns", run.ID)
	}
}

// SetRunPauseState writes the column; the value round-trips through a
// fresh GetRunByAgentID; same-value writes are idempotent.
func testSetRunPauseStateRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_pause_rt", UserID: "u"})

	// Default after create.
	got, _ := s.GetRunByAgentID(ctx, "a_pause_rt")
	if got.PauseState != store.PauseStateRunning {
		t.Errorf("default PauseState = %q, want %q", got.PauseState, store.PauseStateRunning)
	}

	// running → pausing → paused → running.
	for _, state := range []string{store.PauseStatePausing, store.PauseStatePaused, store.PauseStateRunning} {
		if err := s.SetRunPauseState(ctx, run.ID, state); err != nil {
			t.Fatalf("SetRunPauseState(%q): %v", state, err)
		}
		got, _ := s.GetRunByAgentID(ctx, "a_pause_rt")
		if got.PauseState != state {
			t.Errorf("after SetRunPauseState(%q): got %q", state, got.PauseState)
		}
	}

	// Idempotent: writing the current value succeeds with no side effect.
	if err := s.SetRunPauseState(ctx, run.ID, store.PauseStateRunning); err != nil {
		t.Errorf("idempotent write rejected: %v", err)
	}
}

// SetRunPauseState refuses unknown state strings — the boundary check
// catches a future caller bug before garbage lands in the column.
func testSetRunPauseStateUnknownStateRefused(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_pause_bad", UserID: "u"})

	for _, bad := range []string{"", "PAUSED", "stopped", "halt", " paused"} {
		err := s.SetRunPauseState(ctx, run.ID, bad)
		if err == nil {
			t.Errorf("SetRunPauseState(%q) accepted; want refusal", bad)
		}
	}
	// Confirm the column wasn't touched by any of the rejected writes.
	got, _ := s.GetRunByAgentID(ctx, "a_pause_bad")
	if got.PauseState != store.PauseStateRunning {
		t.Errorf("rejected writes leaked through: PauseState = %q", got.PauseState)
	}
}

// SetRunPauseState on a missing run_id returns *ErrNotFound — the
// pause manager relies on this to distinguish "row exists but stuck"
// from "row was deleted out from under us."
func testSetRunPauseStateMissingRunReturnsNotFound(t *testing.T, s store.Store) {
	ctx := context.Background()
	err := s.SetRunPauseState(ctx, "run_does_not_exist", store.PauseStatePaused)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("err = %v, want *ErrNotFound", err)
	}
}

// ListPausedRuns on a fresh store returns no rows. Establishes the
// baseline so the next test can prove non-paused rows don't leak in.
func testListPausedRunsEmpty(t *testing.T, s store.Store) {
	ctx := context.Background()
	got, err := s.ListPausedRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("ListPausedRuns on empty store returned %d rows", len(got))
	}
}

// ListPausedRuns filters strictly on pause_state = 'paused' (NOT
// 'pausing', NOT 'running'). The distinction matters: 'pausing' is
// the in-flight transition; the pause manager only resumes runs that
// reached the at-rest paused state.
func testListPausedRunsExcludesPausingAndRunning(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")

	running, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_running", UserID: "u"})
	pausing, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_pausing", UserID: "u"})
	paused, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_paused", UserID: "u"})

	_ = s.SetRunPauseState(ctx, pausing.ID, store.PauseStatePausing)
	_ = s.SetRunPauseState(ctx, paused.ID, store.PauseStatePaused)

	got, err := s.ListPausedRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("ListPausedRuns = %d rows, want 1; got %+v", len(got), got)
	}
	if got[0].ID != paused.ID {
		t.Errorf("ListPausedRuns returned run_id %q, want %q (the only paused row)",
			got[0].ID, paused.ID)
	}
	// Defensive check the other two weren't accidentally flipped.
	_ = running
	rGot, _ := s.GetRunByAgentID(ctx, "a_running")
	if rGot.PauseState != store.PauseStateRunning {
		t.Errorf("a_running PauseState = %q, want running", rGot.PauseState)
	}
}

// FinishRun ends a run's pause with it: an ended row is not resumable, and one
// left reading 'paused' is listed by every resume pass after — refused again,
// or re-dispatched once its agent resolves, while its row reads failed.
func testFinishRunClearsThePause(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")
	live, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_live_paused", UserID: "u"})
	ended, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_ended_paused", UserID: "u"})
	_ = s.SetRunPauseState(ctx, live.ID, store.PauseStatePaused)
	_ = s.SetRunPauseState(ctx, ended.ID, store.PauseStatePaused)
	if err := s.FinishRun(ctx, ended.ID, store.RunFailed, "", store.Usage{}, "resume failed"); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	if got, _ := s.GetRun(ctx, ended.ID); got.PauseState != store.PauseStateRunning {
		t.Errorf("ended run pause_state = %q, want running", got.PauseState)
	}
	// And an ended row still reading 'paused' — as a database from before
	// this, or a writer that ends runs without FinishRun, leaves one — is
	// neither listed nor claimable.
	_ = s.SetRunPauseState(ctx, ended.ID, store.PauseStatePaused)
	if ok, err := s.ClaimPausedRun(ctx, ended.ID); ok || err != nil {
		t.Errorf("ClaimPausedRun of an ended row still reading paused = %v, %v; want false", ok, err)
	}
	got, err := s.ListPausedRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != live.ID {
		ids := make([]string, len(got))
		for i, r := range got {
			ids[i] = r.ID
		}
		t.Errorf("ListPausedRuns = %v, want only the running paused row %s", ids, live.ID)
	}
}

// ClaimPausedRun moves a paused row to pause_state 'running' and reports true
// exactly once: two resume passes racing for the same row (a restore and
// another replica's periodic pass) must not both dispatch it. A row that is
// not paused — one that has ended among them — or does not exist is not
// claimed.
func testClaimPausedRunSucceedsOnce(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_claim", UserID: "u"})
	ended, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_claim_ended", UserID: "u"})
	_ = s.SetRunPauseState(ctx, run.ID, store.PauseStatePaused)
	_ = s.SetRunPauseState(ctx, ended.ID, store.PauseStatePaused)
	_ = s.FinishRun(ctx, ended.ID, store.RunFailed, "", store.Usage{}, "x")

	ok, err := s.ClaimPausedRun(ctx, run.ID)
	if err != nil || !ok {
		t.Fatalf("first ClaimPausedRun = %v, %v; want true", ok, err)
	}
	if got, _ := s.GetRun(ctx, run.ID); got.PauseState != store.PauseStateRunning {
		t.Errorf("claimed row pause_state = %q, want running", got.PauseState)
	}
	if ok, err := s.ClaimPausedRun(ctx, run.ID); err != nil || ok {
		t.Errorf("second ClaimPausedRun = %v, %v; want false", ok, err)
	}
	if ok, err := s.ClaimPausedRun(ctx, ended.ID); err != nil || ok {
		t.Errorf("ClaimPausedRun of an ended row = %v, %v; want false", ok, err)
	}
	if ok, err := s.ClaimPausedRun(ctx, "run_does_not_exist"); err != nil || ok {
		t.Errorf("ClaimPausedRun of a missing row = %v, %v; want false, nil", ok, err)
	}
}

// TakeRunUserSlot reports the shared per-user slot each start path recorded,
// to exactly one caller (RFC ES C4): a resume gives a stopped replica's slot
// back once, and never one its run did not take. A row written without the
// record (restored, or from before the column) is reported unrecorded, once.
func testTakeRunUserSlotReportsEachSlotOnce(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")
	take := func(id string) store.RunUserSlot {
		t.Helper()
		got, err := s.TakeRunUserSlot(ctx, id)
		if err != nil {
			t.Fatalf("TakeRunUserSlot(%s): %v", id, err)
		}
		return got
	}
	held, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_slot_held", UserID: "u", UserSlot: true})
	none, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_slot_none", UserID: "u"})
	queued, err := s.CreateQueuedRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_slot_queued", UserID: "u"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartQueuedRun(ctx, queued.ID, store.RunIdentity{UserSlot: true}); err != nil {
		t.Fatal(err)
	}
	draft, err := s.CreateConfiguredRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_slot_draft", UserID: "u"}, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartConfiguredRun(ctx, draft.ID, store.RunIdentity{UserSlot: true}, nil); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{held.ID, queued.ID, draft.ID} {
		if got := take(id); got != store.RunUserSlotHeld {
			t.Errorf("first take of %s = %v, want held", id, got)
		}
		if got := take(id); got != store.RunUserSlotNone {
			t.Errorf("second take of %s = %v, want none", id, got)
		}
	}
	if got := take(none.ID); got != store.RunUserSlotNone {
		t.Errorf("take of a run admitted with no slot = %v, want none", got)
	}

	// A resumed run its new process counted holds one again.
	if err := s.MarkRunUserSlot(ctx, held.ID); err != nil {
		t.Fatal(err)
	}
	if got := take(held.ID); got != store.RunUserSlotHeld {
		t.Errorf("take after MarkRunUserSlot = %v, want held", got)
	}

	// A restored row carries no record.
	if _, err := s.SnapshotRestoreRun(ctx, store.Run{ID: "run_slot_restored", SessionID: sess.ID, AgentID: "a_slot_restored", UserID: "u",
		Status: store.RunRunning, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if got := take("run_slot_restored"); got != store.RunUserSlotUnrecorded {
		t.Errorf("first take of a restored row = %v, want unrecorded", got)
	}
	if got := take("run_slot_restored"); got != store.RunUserSlotNone {
		t.Errorf("second take of a restored row = %v, want none", got)
	}
	if got := take("run_does_not_exist"); got != store.RunUserSlotNone {
		t.Errorf("take of a missing row = %v, want none", got)
	}
	if err := s.MarkRunUserSlot(ctx, "run_does_not_exist"); err != nil {
		t.Errorf("MarkRunUserSlot of a missing row: %v, want nil", err)
	}
}

// A run's trace id, written after the row exists, comes back on the single
// read and the listings; a run never given one reads empty, and a missing row
// is a no-op.
func testSetRunTraceIDReadsBackOnEveryRunRead(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, err := s.CreateSession(ctx, "t", "a", "u")
	if err != nil {
		t.Fatal(err)
	}
	traced, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_traced", UserID: "u"})
	plain, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_plain", UserID: "u"})
	const tid = "4bf92f3577b34da6a3ce929d0e0e4736"
	if err := s.SetRunTraceID(ctx, traced.ID, tid); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRunTraceID(ctx, "run_does_not_exist", tid); err != nil {
		t.Errorf("SetRunTraceID of a missing row: %v, want nil", err)
	}
	got, err := s.GetRun(ctx, traced.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.TraceID != tid {
		t.Errorf("GetRun trace_id = %q, want %q", got.TraceID, tid)
	}
	runs, err := s.RunsForSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, r := range runs {
		seen[r.ID] = r.TraceID
	}
	if seen[traced.ID] != tid || seen[plain.ID] != "" {
		t.Errorf("RunsForSession trace ids = %v, want %s on the traced run only", seen, tid)
	}
}

// FindLiveAgentRun finds a running top-level run of one agent for one user in
// one tenant, however many newer runs the user has: a resumed run keeps its
// old start. Sub-runs, ended runs and other tenants' runs are not it; a run
// not paused is preferred over a paused one.
func testFindLiveAgentRunReadsPastNewerRuns(t *testing.T, s store.Store) {
	ctx := context.Background()
	find := func(tenant string) (store.LiveAgentRun, bool) {
		t.Helper()
		got, ok, err := s.FindLiveAgentRun(ctx, tenant, "u", "cons")
		if err != nil {
			t.Fatalf("FindLiveAgentRun: %v", err)
		}
		return got, ok
	}
	if _, ok := find("t"); ok {
		t.Fatal("found a run in an empty store")
	}
	cons, _ := s.CreateSession(ctx, "t", "cons", "u")
	paused, _ := s.CreateRun(ctx, cons.ID, store.RunIdentity{AgentID: "a_live_paused", UserID: "u", TenantID: "t"})
	_ = s.SetRunPauseState(ctx, paused.ID, store.PauseStatePaused)
	chat, _ := s.CreateSession(ctx, "t", "chat", "u")
	for i := 0; i < 105; i++ {
		if _, err := s.CreateRun(ctx, chat.ID, store.RunIdentity{AgentID: fmt.Sprintf("a_live_chat_%d", i), UserID: "u", TenantID: "t"}); err != nil {
			t.Fatal(err)
		}
	}
	// A sub-run of the agent's, and the agent's run in another tenant.
	_, _ = s.CreateRun(ctx, cons.ID, store.RunIdentity{AgentID: "a_live_sub", UserID: "u", TenantID: "t", ParentRunID: paused.ID})
	other, _ := s.CreateSession(ctx, "o", "cons", "u")
	_, _ = s.CreateRun(ctx, other.ID, store.RunIdentity{AgentID: "a_live_other", UserID: "u", TenantID: "o"})

	got, ok := find("t")
	if !ok || got.ID != paused.ID || got.PauseState != store.PauseStatePaused || got.LastActiveAt.IsZero() {
		t.Fatalf("FindLiveAgentRun = %+v, %v; want the paused run %s, with its activity", got, ok, paused.ID)
	}
	running, _ := s.CreateRun(ctx, cons.ID, store.RunIdentity{AgentID: "a_live_running", UserID: "u", TenantID: "t"})
	if got, _ := find("t"); got.ID != running.ID {
		t.Errorf("FindLiveAgentRun = %s, want the run not paused (%s) first", got.ID, running.ID)
	}
	_ = s.FinishRun(ctx, running.ID, store.RunCompleted, "end_turn", store.Usage{}, "")
	_ = s.FinishRun(ctx, paused.ID, store.RunCompleted, "end_turn", store.Usage{}, "")
	if got, ok := find("t"); ok {
		t.Errorf("FindLiveAgentRun = %+v after the agent's runs ended; want none (a sub-run is not it)", got)
	}
	if got, ok := find(""); ok {
		t.Errorf("tenant \"\" found %+v; want an exact tenant match", got)
	}
}

// UnclaimPausedRun gives a claimed row back as paused only while it is still
// running and unpaused: a run cancelled between the claim and the unclaim
// stays cancelled and off the paused list, or a later pass would resurrect it.
func testUnclaimPausedRunLeavesAnEndedRunEnded(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_unclaim", UserID: "u"})
	cancelled, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_unclaim_cancelled", UserID: "u"})
	for _, id := range []string{run.ID, cancelled.ID} {
		_ = s.SetRunPauseState(ctx, id, store.PauseStatePaused)
		if ok, err := s.ClaimPausedRun(ctx, id); !ok || err != nil {
			t.Fatalf("claim %s: %v %v", id, ok, err)
		}
	}
	_ = s.FinishRun(ctx, cancelled.ID, store.RunCancelled, "operator stop", store.Usage{}, "")

	if ok, err := s.UnclaimPausedRun(ctx, run.ID); !ok || err != nil {
		t.Errorf("UnclaimPausedRun of a running claimed row = %v, %v; want true", ok, err)
	}
	if ok, err := s.UnclaimPausedRun(ctx, cancelled.ID); ok || err != nil {
		t.Errorf("UnclaimPausedRun of a cancelled row = %v, %v; want false", ok, err)
	}
	got, _ := s.GetRun(ctx, cancelled.ID)
	if got.Status != store.RunCancelled || got.PauseState == store.PauseStatePaused {
		t.Errorf("cancelled row = status %s pause_state %q, want cancelled and not paused", got.Status, got.PauseState)
	}
	listed, _ := s.ListPausedRuns(ctx)
	if len(listed) != 1 || listed[0].ID != run.ID {
		t.Errorf("ListPausedRuns lists %d row(s), want only the unclaimed running row", len(listed))
	}
}

// ListPausedRuns orders by started_at ASC so the resume sweep
// processes the oldest pauses first. Tests against three rows
// inserted with deliberate started_at gaps.
func testListPausedRunsOrderedByStartedAtAsc(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")

	first, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_first", UserID: "u"})
	time.Sleep(10 * time.Millisecond)
	second, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_second", UserID: "u"})
	time.Sleep(10 * time.Millisecond)
	third, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_third", UserID: "u"})

	// Flip them all to paused in REVERSE order of creation — making
	// sure the ordering reflects started_at, not the order of
	// SetRunPauseState calls or any insertion-position artefact.
	_ = s.SetRunPauseState(ctx, third.ID, store.PauseStatePaused)
	_ = s.SetRunPauseState(ctx, second.ID, store.PauseStatePaused)
	_ = s.SetRunPauseState(ctx, first.ID, store.PauseStatePaused)

	got, err := s.ListPausedRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("ListPausedRuns = %d, want 3", len(got))
	}
	want := []string{first.ID, second.ID, third.ID}
	for i, r := range got {
		if r.ID != want[i] {
			t.Errorf("ListPausedRuns[%d] = %q, want %q (oldest-first ordering)",
				i, r.ID, want[i])
		}
	}
}

// A run restored from a snapshot lands under the tenant it carries, so that
// tenant's filtered reads find it and another tenant's do not. The restore
// insert used to omit the column, putting every restored run in the shared ""
// tenant — hidden from its own tenant's callers.
func testSnapshotRestoreRunKeepsItsTenant(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess := store.Session{ID: "sess_restored_acme", TenantID: "acme", Agent: "a", UserID: "alice"}
	if ok, err := s.SnapshotRestoreSession(ctx, sess); err != nil || !ok {
		t.Fatalf("SnapshotRestoreSession = %v, %v", ok, err)
	}
	restored := store.Run{
		ID: "r_restored_acme", SessionID: sess.ID, TenantID: "acme", UserID: "alice",
		AgentID: "a_restored", Status: store.RunRunning, PauseState: store.PauseStatePaused,
	}
	if ok, err := s.SnapshotRestoreRun(ctx, restored); err != nil || !ok {
		t.Fatalf("SnapshotRestoreRun = %v, %v", ok, err)
	}

	got, err := s.GetRun(ctx, restored.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.TenantID != "acme" {
		t.Errorf("restored run's tenant = %q, want acme", got.TenantID)
	}
	own, err := s.ListActiveRunsByUser(ctx, "acme", "alice", store.RunRunning)
	if err != nil {
		t.Fatal(err)
	}
	if !containsAll(runIDs(own), restored.ID) {
		t.Errorf("acme's listing %v does not contain the restored run", runIDs(own))
	}
	other, err := s.ListActiveRunsByUser(ctx, "globex", "alice", store.RunRunning)
	if err != nil {
		t.Fatal(err)
	}
	if containsAll(runIDs(other), restored.ID) {
		t.Errorf("globex's listing %v contains acme's restored run", runIDs(other))
	}
}

// restoredPausedRun writes a session + paused run the way snapshot restore
// does, for the transcript contracts below.
func restoredPausedRun(t *testing.T, s store.Store, runID string) store.Run {
	t.Helper()
	ctx := context.Background()
	sess := store.Session{ID: "sess_" + runID, TenantID: "acme", Agent: "a", UserID: "alice"}
	if ok, err := s.SnapshotRestoreSession(ctx, sess); err != nil || !ok {
		t.Fatalf("SnapshotRestoreSession = %v, %v", ok, err)
	}
	r := store.Run{
		ID: runID, SessionID: sess.ID, TenantID: "acme", UserID: "alice",
		AgentID: "a_" + runID, Status: store.RunRunning, PauseState: store.PauseStatePaused,
	}
	if ok, err := s.SnapshotRestoreRun(ctx, r); err != nil || !ok {
		t.Fatalf("SnapshotRestoreRun = %v, %v", ok, err)
	}
	return r
}

// capturedEvents is a transcript as a snapshot carries it, under the SOURCE's
// seqs firstSeq, firstSeq+1, ...
func capturedEvents(firstSeq int64, n int) []store.Event {
	evs := make([]store.Event, n)
	for i := range evs {
		evs[i] = store.Event{Seq: firstSeq + int64(i), Timestamp: time.Now(), Type: "text", Payload: json.RawMessage(fmt.Sprintf(`{"restored":%d}`, i))}
	}
	return evs
}

// A restored transcript lands whole and in order on a target that already has
// history, and under seqs the target minted: events appended afterwards, for
// any run, succeed and sort after it, so a from_seq re-attach sees them.
// Keeping the source's seqs collided with the target's rows (they were
// dropped) and, on postgres, left the sequence behind the restored rows.
func testSnapshotRestoreRunEventsSortAfterTheTargetsHistory(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, err := s.CreateSession(ctx, "other", "a", "bob")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_other", UserID: "bob", TenantID: "other"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err := s.AppendEvent(ctx, other.ID, "text", json.RawMessage(`{"other":true}`)); err != nil {
			t.Fatal(err)
		}
	}
	r := restoredPausedRun(t, s, "r_restored_seq")
	written, err := s.SnapshotRestoreRunEvents(ctx, r.ID, r.SessionID, capturedEvents(1, 3)) // collides with the 5 above
	if err != nil || written != 3 {
		t.Fatalf("SnapshotRestoreRunEvents = %d, %v; want 3, nil", written, err)
	}
	evs, err := s.GetRunEventsSince(ctx, r.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 3 {
		t.Fatalf("restored run has %d events, want 3: %+v", len(evs), evs)
	}
	for i, e := range evs {
		if want := fmt.Sprintf(`{"restored":%d}`, i); !jsonEqual(e.Payload, want) {
			t.Errorf("restored event %d = %s, want %s (captured order lost)", i, e.Payload, want)
		}
		if e.SessionID != r.SessionID || e.RunID != r.ID {
			t.Errorf("restored event %d has session=%q run=%q, want %q/%q", i, e.SessionID, e.RunID, r.SessionID, r.ID)
		}
	}
	lastRestored := evs[len(evs)-1].Seq

	// Enough appends to walk a sequence left at the start through any
	// restored range.
	for i := 0; i < 6; i++ {
		if err := s.AppendEvent(ctx, other.ID, "text", json.RawMessage(`{"after":true}`)); err != nil {
			t.Fatalf("AppendEvent #%d after the restore: %v", i+1, err)
		}
	}
	if err := s.AppendEvent(ctx, r.ID, "text", json.RawMessage(`{"resumed":true}`)); err != nil {
		t.Fatalf("AppendEvent on the restored run: %v", err)
	}
	tail, err := s.GetRunEventsSince(ctx, r.ID, lastRestored, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(tail) != 1 || !jsonEqual(tail[0].Payload, `{"resumed":true}`) {
		t.Errorf("events after seq %d = %+v, want only the resumed run's new event", lastRestored, tail)
	}
	if full, _ := s.GetRunEventsSince(ctx, r.ID, 0, 100); len(full) != 4 || !jsonEqual(full[3].Payload, `{"resumed":true}`) {
		t.Errorf("the resumed run's transcript = %+v, want the 3 restored events then the new one", full)
	}
}

// Restored events on an empty target leave the store's own seq ahead of them:
// the resumed run's next events append cleanly and sort after its history.
// Written under the source's seqs 3..5, postgres' sequence stayed at 1, so the
// run's new events sorted first and the third append hit a duplicate key.
func testSnapshotRestoreRunEventsKeepTheSequenceAheadOfThem(t *testing.T, s store.Store) {
	ctx := context.Background()
	r := restoredPausedRun(t, s, "r_restored_ahead")
	if n, err := s.SnapshotRestoreRunEvents(ctx, r.ID, r.SessionID, capturedEvents(3, 3)); err != nil || n != 3 {
		t.Fatalf("SnapshotRestoreRunEvents = %d, %v; want 3, nil", n, err)
	}
	for i := 0; i < 6; i++ {
		if err := s.AppendEvent(ctx, r.ID, "text", json.RawMessage(`{"resumed":true}`)); err != nil {
			t.Fatalf("AppendEvent #%d after the restore: %v", i+1, err)
		}
	}
	evs, err := s.GetRunEventsSince(ctx, r.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 9 {
		t.Fatalf("the run has %d events, want 3 restored + 6 appended", len(evs))
	}
	for i, e := range evs {
		want := `{"resumed":true}`
		if i < 3 {
			want = fmt.Sprintf(`{"restored":%d}`, i)
		}
		if !jsonEqual(e.Payload, want) {
			t.Errorf("event %d (seq %d) = %s, want %s", i, e.Seq, e.Payload, want)
		}
	}
}

// A run's transcript is written once: restoring it again — or onto a target
// where the run already has events — writes nothing and reports 0.
func testSnapshotRestoreRunEventsWritesARunsTranscriptOnce(t *testing.T, s store.Store) {
	ctx := context.Background()
	r := restoredPausedRun(t, s, "r_restored_once")
	if n, err := s.SnapshotRestoreRunEvents(ctx, r.ID, r.SessionID, capturedEvents(1, 3)); err != nil || n != 3 {
		t.Fatalf("first SnapshotRestoreRunEvents = %d, %v; want 3, nil", n, err)
	}
	if n, err := s.SnapshotRestoreRunEvents(ctx, r.ID, r.SessionID, capturedEvents(1, 3)); err != nil || n != 0 {
		t.Fatalf("second SnapshotRestoreRunEvents = %d, %v; want 0, nil", n, err)
	}
	if evs, _ := s.GetRunEventsSince(ctx, r.ID, 0, 100); len(evs) != 3 {
		t.Errorf("after a re-restore the run has %d events, want 3", len(evs))
	}

	live := restoredPausedRun(t, s, "r_already_live")
	if err := s.AppendEvent(ctx, live.ID, "text", json.RawMessage(`{"live":true}`)); err != nil {
		t.Fatal(err)
	}
	if n, err := s.SnapshotRestoreRunEvents(ctx, live.ID, live.SessionID, capturedEvents(1, 2)); err != nil || n != 0 {
		t.Fatalf("SnapshotRestoreRunEvents onto a run with events = %d, %v; want 0, nil", n, err)
	}
	if evs, _ := s.GetRunEventsSince(ctx, live.ID, 0, 100); len(evs) != 1 {
		t.Errorf("a run that already had a transcript now has %d events, want 1", len(evs))
	}
}

// A run restored from a snapshot keeps the id of the run that spawned it, and
// the parent need not exist: parent_run_id is a bare id with no foreign key, so
// a restored sub-agent whose parent was not captured still inserts.
func testSnapshotRestoreRunKeepsItsParentRun(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess := store.Session{ID: "sess_restored_child", Agent: "a", UserID: "alice"}
	if ok, err := s.SnapshotRestoreSession(ctx, sess); err != nil || !ok {
		t.Fatalf("SnapshotRestoreSession = %v, %v", ok, err)
	}
	restored := store.Run{
		ID: "r_restored_child", SessionID: sess.ID, UserID: "alice",
		AgentID: "a_restored_child", ParentAgentID: "a_absent_parent", ParentRunID: "r_absent_parent",
		Status: store.RunRunning, PauseState: store.PauseStatePaused,
	}
	if ok, err := s.SnapshotRestoreRun(ctx, restored); err != nil || !ok {
		t.Fatalf("SnapshotRestoreRun = %v, %v", ok, err)
	}
	got, err := s.GetRun(ctx, restored.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ParentRunID != "r_absent_parent" {
		t.Errorf("restored run's parent run = %q, want r_absent_parent", got.ParentRunID)
	}
}

// A restored run still holds its dedup keys: a lookup by either finds it, and
// a new run cannot take them. Without the keys a retry after a restore
// started the same work a second time.
func testSnapshotRestoreRunKeepsItsDedupKeys(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess := store.Session{ID: "sess_restored_keyed", Agent: "a", UserID: "alice"}
	if ok, err := s.SnapshotRestoreSession(ctx, sess); err != nil || !ok {
		t.Fatalf("SnapshotRestoreSession = %v, %v", ok, err)
	}
	restored := store.Run{
		ID: "r_restored_keyed", SessionID: sess.ID, UserID: "alice", AgentID: "a_restored_keyed",
		Status: store.RunRunning, PauseState: store.PauseStatePaused,
		IdempotencyKey: "run::alice:restored-key", DeliveryAltKey: "webhook:t:h:restored-alt",
	}
	if ok, err := s.SnapshotRestoreRun(ctx, restored); err != nil || !ok {
		t.Fatalf("SnapshotRestoreRun = %v, %v", ok, err)
	}
	for _, key := range []string{restored.IdempotencyKey, restored.DeliveryAltKey} {
		got, found, err := s.RunByDeliveryKeys(ctx, []string{key})
		if err != nil || !found || got.ID != restored.ID {
			t.Errorf("RunByDeliveryKeys(%q) = %q, %v, %v; want the restored run", key, got.ID, found, err)
		}
	}
	if _, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_retry", UserID: "alice", IdempotencyKey: restored.IdempotencyKey}); !errors.Is(err, store.ErrDuplicateIdempotencyKey) {
		t.Errorf("a new run took the restored run's key: err = %v, want ErrDuplicateIdempotencyKey", err)
	}
	// A run with no keys restores with none, as before.
	bare := store.Run{ID: "r_restored_bare", SessionID: sess.ID, UserID: "alice", AgentID: "a_restored_bare",
		Status: store.RunRunning, PauseState: store.PauseStatePaused}
	if ok, err := s.SnapshotRestoreRun(ctx, bare); err != nil || !ok {
		t.Fatalf("SnapshotRestoreRun(bare) = %v, %v", ok, err)
	}
	if got, err := s.GetRun(ctx, bare.ID); err != nil || got.IdempotencyKey != "" || got.DeliveryAltKey != "" {
		t.Errorf("a keyless run restored with keys %q / %q (err %v)", got.IdempotencyKey, got.DeliveryAltKey, err)
	}
}

// SnapshotCreate writes one row; SnapshotGet retrieves it; the
// JSON payload, label, schema_version, and byte_size round-trip
// byte-equal.
func testSnapshotCreateRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	payload := []byte(`{"schema_version":1,"sections":{"memory":{"version":"1.0","entries":[]}}}`)
	row := store.SnapshotRow{
		ID:            "snap_test_1",
		Label:         "before-backup",
		SchemaVersion: 1,
		ByteSize:      int64(len(payload)),
		JSONContent:   payload,
	}
	if err := s.SnapshotCreate(ctx, row); err != nil {
		t.Fatalf("SnapshotCreate: %v", err)
	}
	got, err := s.SnapshotGet(ctx, "snap_test_1")
	if err != nil {
		t.Fatalf("SnapshotGet: %v", err)
	}
	if got.ID != row.ID || got.Label != row.Label || got.SchemaVersion != row.SchemaVersion || got.ByteSize != row.ByteSize {
		t.Errorf("metadata mismatch: got %+v want %+v", got, row)
	}
	// JSONContent round-trips SEMANTICALLY equivalent — Postgres JSONB
	// reorders keys canonically; SQLite TEXT preserves byte-for-byte.
	// The contract is that any consumer parsing the returned bytes as
	// JSON sees the same logical object as what was written.
	var wantAny, gotAny any
	if err := json.Unmarshal(payload, &wantAny); err != nil {
		t.Fatalf("test fixture is invalid JSON: %v", err)
	}
	if err := json.Unmarshal(got.JSONContent, &gotAny); err != nil {
		t.Fatalf("returned JSONContent is invalid JSON: %v", err)
	}
	if !reflect.DeepEqual(wantAny, gotAny) {
		t.Errorf("JSONContent round-trip differs semantically:\n got: %s\nwant: %s", got.JSONContent, payload)
	}
	if got.CreatedAt.IsZero() {
		t.Error("CreatedAt should default to now() when not supplied")
	}
}

// SnapshotCreate with a colliding id returns *store.ErrConflict —
// distinguishable from generic insert errors so callers doing
// captureOrSkip can branch cleanly.
func testSnapshotCreateConflictOnDuplicateID(t *testing.T, s store.Store) {
	ctx := context.Background()
	payload := []byte(`{"v":1}`)
	row := store.SnapshotRow{ID: "snap_dup_1", SchemaVersion: 1, ByteSize: 5, JSONContent: payload}
	if err := s.SnapshotCreate(ctx, row); err != nil {
		t.Fatalf("first SnapshotCreate: %v", err)
	}
	err := s.SnapshotCreate(ctx, row)
	if err == nil {
		t.Fatal("second SnapshotCreate accepted; expected ErrConflict")
	}
	var conflict *store.ErrConflict
	if !errors.As(err, &conflict) {
		t.Errorf("err = %v, want *ErrConflict", err)
	}
}

// Empty id or empty json_content is rejected at the store boundary
// rather than landing as a malformed row.
func testSnapshotCreateRejectsEmptyFields(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Empty ID.
	if err := s.SnapshotCreate(ctx, store.SnapshotRow{JSONContent: []byte(`{}`)}); err == nil {
		t.Error("empty id accepted; expected refusal")
	}
	// Empty JSON content.
	if err := s.SnapshotCreate(ctx, store.SnapshotRow{ID: "snap_empty"}); err == nil {
		t.Error("empty json_content accepted; expected refusal")
	}
}

// SnapshotGet on a missing id returns *store.ErrNotFound (typed,
// not a generic error).
func testSnapshotGetNotFound(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, err := s.SnapshotGet(ctx, "snap_no_such_id")
	if err == nil {
		t.Fatal("expected error on missing snapshot, got nil")
	}
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("err = %v, want *ErrNotFound", err)
	}
	if nf.Kind != "snapshot" {
		t.Errorf("err Kind = %q, want %q", nf.Kind, "snapshot")
	}
}

// SnapshotList returns rows newest-first (created_at DESC). Tests
// against three snapshots inserted with deliberate created_at gaps.
func testSnapshotListOrderedByCreatedAtDesc(t *testing.T, s store.Store) {
	ctx := context.Background()
	now := time.Now().UTC()
	for i, dt := range []time.Duration{0, 10 * time.Millisecond, 20 * time.Millisecond} {
		row := store.SnapshotRow{
			ID:            fmt.Sprintf("snap_ord_%d", i),
			CreatedAt:     now.Add(dt),
			SchemaVersion: 1,
			ByteSize:      4,
			JSONContent:   []byte(`{}`),
		}
		if err := s.SnapshotCreate(ctx, row); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	got, err := s.SnapshotList(ctx, "", 0)
	if err != nil {
		t.Fatalf("SnapshotList: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d entries, want 3", len(got))
	}
	// Newest first.
	wantIDs := []string{"snap_ord_2", "snap_ord_1", "snap_ord_0"}
	for i, e := range got {
		if e.ID != wantIDs[i] {
			t.Errorf("[%d] ID = %q, want %q (newest-first)", i, e.ID, wantIDs[i])
		}
	}
}

// SnapshotList(labelContains) filters case-insensitively and matches
// substrings. Operators search for label fragments without knowing
// exact case.
func testSnapshotListLabelSubstringFilter(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i, label := range []string{"Pre-Migration-A", "pre-migration-B", "morning-stop"} {
		row := store.SnapshotRow{
			ID:            fmt.Sprintf("snap_lab_%d", i),
			Label:         label,
			SchemaVersion: 1,
			ByteSize:      4,
			JSONContent:   []byte(`{}`),
		}
		if err := s.SnapshotCreate(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	// Lowercase substring — should match both Pre-Migration variants.
	got, err := s.SnapshotList(ctx, "migration", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Errorf("len = %d, want 2 (both labels containing 'migration' case-insensitive); got %+v", len(got), got)
	}
	// Filter that matches none.
	got, _ = s.SnapshotList(ctx, "evening", 0)
	if len(got) != 0 {
		t.Errorf("no-match filter returned %d rows", len(got))
	}
}

// SnapshotList(limit=N) caps the result count; limit=0 means no cap.
func testSnapshotListLimitBounds(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		_ = s.SnapshotCreate(ctx, store.SnapshotRow{
			ID:            fmt.Sprintf("snap_lim_%d", i),
			SchemaVersion: 1,
			ByteSize:      4,
			JSONContent:   []byte(`{}`),
		})
	}
	got, _ := s.SnapshotList(ctx, "", 2)
	if len(got) != 2 {
		t.Errorf("limit=2 returned %d rows", len(got))
	}
	got, _ = s.SnapshotList(ctx, "", 0)
	if len(got) != 5 {
		t.Errorf("limit=0 returned %d rows, want 5 (no cap)", len(got))
	}
	got, _ = s.SnapshotList(ctx, "", 100)
	if len(got) != 5 {
		t.Errorf("limit > rows returned %d, want 5", len(got))
	}
}

// SnapshotList projection MUST NOT include the JSON payload — that's
// the entire point of the metadata-only shape (cheap responses when
// operators have hundreds of snapshots). Implementations that
// accidentally select json_content into a list response are a real
// performance regression risk; this test pins the absence.
func testSnapshotListExcludesJSONPayload(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Build a valid JSON object with 1000 keys. The trailing-comma
	// trap means we must construct via json.Marshal rather than
	// string concatenation — SQLite stores TEXT and accepts garbage
	// but Postgres JSONB rejects with SQLSTATE 22P02.
	bigMap := make(map[string]string, 1000)
	for i := 0; i < 1000; i++ {
		bigMap[fmt.Sprintf("k%d", i)] = "v"
	}
	bigPayload, err := json.Marshal(bigMap)
	if err != nil {
		t.Fatalf("build fixture: %v", err)
	}
	row := store.SnapshotRow{
		ID:            "snap_big",
		SchemaVersion: 1,
		ByteSize:      int64(len(bigPayload)),
		JSONContent:   bigPayload,
	}
	if err := s.SnapshotCreate(ctx, row); err != nil {
		t.Fatal(err)
	}
	got, err := s.SnapshotList(ctx, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 {
		t.Fatal("list empty after create")
	}
	// Find OUR row in the list — other contract tests may have
	// inserted rows ahead of us in this shared fixture run.
	var found *store.SnapshotListEntry
	for i := range got {
		if got[i].ID == "snap_big" {
			found = &got[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("snap_big not in list (%d entries)", len(got))
	}
	// SnapshotListEntry has no JSONContent field — the type itself
	// enforces the exclusion. This test is a defensive
	// type-existence check + a byte_size round-trip confirmation
	// (operators rely on byte_size to know whether to download).
	if found.ByteSize != int64(len(bigPayload)) {
		t.Errorf("ByteSize = %d, want %d", found.ByteSize, len(bigPayload))
	}
}

// SnapshotDelete returns (true, nil) on a present row; (false, nil)
// on a missing row. Idempotent — operators scripting
// `loomcycle snapshot delete <id>` repeatedly never error.
func testSnapshotDeleteIdempotent(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := store.SnapshotRow{
		ID:            "snap_del_1",
		SchemaVersion: 1,
		ByteSize:      4,
		JSONContent:   []byte(`{}`),
	}
	if err := s.SnapshotCreate(ctx, row); err != nil {
		t.Fatal(err)
	}
	deleted, err := s.SnapshotDelete(ctx, "snap_del_1")
	if err != nil {
		t.Fatal(err)
	}
	if !deleted {
		t.Errorf("first Delete returned false; expected true (row was present)")
	}
	// Second delete: idempotent, no error, returns false.
	deleted, err = s.SnapshotDelete(ctx, "snap_del_1")
	if err != nil {
		t.Errorf("second Delete err = %v, want nil (idempotent)", err)
	}
	if deleted {
		t.Errorf("second Delete returned true; expected false (already gone)")
	}
	// Get after delete returns NotFound.
	_, err = s.SnapshotGet(ctx, "snap_del_1")
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("Get after Delete: err = %v, want *ErrNotFound", err)
	}
}

// SnapshotReadAgentDefs returns [] on a fresh store. Establishes the
// baseline contract — the bulk readers are non-nil-safe; empty result
// is an empty slice + nil error, NOT nil slice + nil error.
func testSnapshotReadAgentDefsEmpty(t *testing.T, s store.Store) {
	ctx := context.Background()
	got, err := s.SnapshotReadAgentDefs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		// Allow either nil or empty slice; the contract is "no error,
		// loop-safe result." Convert nil to empty for the length check.
		got = []store.AgentDefRow{}
	}
	if len(got) != 0 {
		t.Errorf("fresh store: got %d rows, want 0", len(got))
	}
}

// SnapshotReadAgentDefActive returns [] on a fresh store.
func testSnapshotReadAgentDefActiveEmpty(t *testing.T, s store.Store) {
	ctx := context.Background()
	got, err := s.SnapshotReadAgentDefActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("fresh store: got %d rows, want 0", len(got))
	}
}

// SnapshotReadMemory returns [] on a fresh store.
func testSnapshotReadMemoryEmpty(t *testing.T, s store.Store) {
	ctx := context.Background()
	got, err := s.SnapshotReadMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("fresh store: got %d rows, want 0", len(got))
	}
}

// SnapshotReadMemory filters out expired rows. Insert one row with
// a TTL that's already in the past; bulk read must NOT include it.
func testSnapshotReadMemoryFiltersExpired(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Live row.
	if err := s.MemorySet(ctx, "", store.MemoryScope("agent"), "agentA", "live", json.RawMessage(`"hello"`), 0); err != nil {
		t.Fatal(err)
	}
	// Expired row: TTL of 1ns; wait briefly so wall-clock advances past.
	if err := s.MemorySet(ctx, "", store.MemoryScope("agent"), "agentA", "expired", json.RawMessage(`"gone"`), time.Nanosecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)

	got, err := s.SnapshotReadMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Look for both keys — only "live" should be present.
	var liveSeen, expiredSeen bool
	for _, e := range got {
		switch e.Key {
		case "live":
			liveSeen = true
		case "expired":
			expiredSeen = true
		}
	}
	if !liveSeen {
		t.Error("live row missing from snapshot read")
	}
	if expiredSeen {
		t.Error("expired row appeared in snapshot read; expected filtered")
	}
}

// SnapshotReadMemory returns rows ordered by (scope, scope_id, key)
// for deterministic snapshot envelopes.
func testSnapshotReadMemoryOrdered(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Insert in deliberately scrambled order — must come back sorted.
	type seed struct {
		scope store.MemoryScope
		sid   string
		key   string
	}
	seeds := []seed{
		{store.MemoryScope("user"), "userX", "z_key"},
		{store.MemoryScope("agent"), "agentB", "key_b"},
		{store.MemoryScope("agent"), "agentA", "key_z"},
		{store.MemoryScope("agent"), "agentA", "key_a"},
	}
	for _, sd := range seeds {
		if err := s.MemorySet(ctx, "", sd.scope, sd.sid, sd.key, json.RawMessage(`"x"`), 0); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.SnapshotReadMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) < len(seeds) {
		t.Fatalf("got %d rows, expected at least %d (other tests may have inserted more — ordering check below)", len(got), len(seeds))
	}
	// Verify ascending order on (scope, scope_id, key) for the seeded
	// rows. We can't assume the result is *only* our seeds (Postgres
	// fixture is shared across contract tests), but the ordering
	// invariant applies globally.
	prev := got[0]
	for i := 1; i < len(got); i++ {
		cur := got[i]
		if string(cur.Scope) < string(prev.Scope) ||
			(string(cur.Scope) == string(prev.Scope) && cur.ScopeID < prev.ScopeID) ||
			(string(cur.Scope) == string(prev.Scope) && cur.ScopeID == prev.ScopeID && cur.Key < prev.Key) {
			t.Errorf("ordering violated at index %d: %s/%s/%s before %s/%s/%s",
				i, prev.Scope, prev.ScopeID, prev.Key, cur.Scope, cur.ScopeID, cur.Key)
		}
		prev = cur
	}
}

// SnapshotReadChannelMessages returns [] on a fresh store.
func testSnapshotReadChannelMessagesEmpty(t *testing.T, s store.Store) {
	ctx := context.Background()
	got, err := s.SnapshotReadChannelMessages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("fresh store: got %d rows, want 0", len(got))
	}
}

// SnapshotReadChannelCursors returns [] on a fresh store.
func testSnapshotReadChannelCursorsEmpty(t *testing.T, s store.Store) {
	ctx := context.Background()
	got, err := s.SnapshotReadChannelCursors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("fresh store: got %d rows, want 0", len(got))
	}
}

// SnapshotRestoreChannelCursor keys on the tenant: two tenants' cursors on one
// (channel, scope, scope_id) both land, each read back under its own tenant,
// and a second restore of either leaves the stored cursor alone.
func testSnapshotRestoreChannelCursorKeysOnTenant(t *testing.T, s store.Store) {
	ctx := context.Background()
	at := time.Unix(1_700_000_000, 0)
	want := map[string]string{
		"acme":   store.EncodeChannelCursor(at, "msg_acme"),
		"globex": store.EncodeChannelCursor(at.Add(time.Second), "msg_globex"),
	}
	for _, tenant := range []string{"acme", "globex"} {
		inserted, err := s.SnapshotRestoreChannelCursor(ctx, store.ChannelCursorEntry{
			Channel: "news", TenantID: tenant, Scope: store.MemoryScopeUser, ScopeID: "alice",
			Cursor: want[tenant], UpdatedAt: at,
		})
		if err != nil {
			t.Fatalf("restore %s cursor: %v", tenant, err)
		}
		if !inserted {
			t.Errorf("restore %s cursor: inserted = false, want true", tenant)
		}
	}
	for tenant, cursor := range want {
		got, err := s.ChannelCommittedCursor(ctx, tenant, "news", store.MemoryScopeUser, "alice")
		if err != nil {
			t.Fatal(err)
		}
		if got != cursor {
			t.Errorf("%s committed cursor = %q, want %q", tenant, got, cursor)
		}
	}
	inserted, err := s.SnapshotRestoreChannelCursor(ctx, store.ChannelCursorEntry{
		Channel: "news", TenantID: "acme", Scope: store.MemoryScopeUser, ScopeID: "alice",
		Cursor: want["globex"], UpdatedAt: at,
	})
	if err != nil {
		t.Fatal(err)
	}
	if inserted {
		t.Error("second restore of acme's cursor: inserted = true, want false")
	}
	if got, _ := s.ChannelCommittedCursor(ctx, "acme", "news", store.MemoryScopeUser, "alice"); got != want["acme"] {
		t.Errorf("acme committed cursor after a second restore = %q, want it unchanged %q", got, want["acme"])
	}
}

// SnapshotReadEvaluations returns [] on a fresh store.
func testSnapshotReadEvaluationsEmpty(t *testing.T, s store.Store) {
	ctx := context.Background()
	got, err := s.SnapshotReadEvaluations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("fresh store: got %d rows, want 0", len(got))
	}
}

// SnapshotReadEvaluations orders by created_at ASC. Submit three
// evaluations with deliberate wall-clock gaps; read order must match
// submission order.
func testSnapshotReadEvaluationsOrderedByCreatedAt(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_eval_ord", UserID: "u"})

	for i := 0; i < 3; i++ {
		_, err := s.EvaluationSubmit(ctx, store.EvaluationRow{
			EvalID:      fmt.Sprintf("eval_ord_%d", i),
			RunID:       run.ID,
			Score:       float64(i),
			EmitterRole: "self",
		})
		if err != nil {
			t.Fatalf("submit %d: %v", i, err)
		}
		time.Sleep(2 * time.Millisecond)
	}

	got, err := s.SnapshotReadEvaluations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) < 3 {
		t.Fatalf("got %d rows, want at least 3", len(got))
	}
	// Ordering invariant: monotonic non-decreasing on CreatedAt
	// across the WHOLE slice (the shared fixture may have rows from
	// other tests inserted before / after).
	prev := got[0]
	for i := 1; i < len(got); i++ {
		if got[i].CreatedAt.Before(prev.CreatedAt) {
			t.Errorf("ordering violated at %d: %v before %v", i, prev.CreatedAt, got[i].CreatedAt)
		}
		prev = got[i]
	}
}

// Transcript ordering across two runs in the same session — events from
// run B must come after run A's events, regardless of how the adapter
// generates seq values.
func testTranscriptOrderedAcrossRuns(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")

	runA, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{})
	if err := s.AppendEvent(ctx, runA.ID, "text", []byte(`{"i":0}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendEvent(ctx, runA.ID, "text", []byte(`{"i":1}`)); err != nil {
		t.Fatal(err)
	}
	_ = s.FinishRun(ctx, runA.ID, store.RunCompleted, "end_turn", store.Usage{}, "")

	runB, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{})
	if err := s.AppendEvent(ctx, runB.ID, "text", []byte(`{"i":2}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendEvent(ctx, runB.ID, "text", []byte(`{"i":3}`)); err != nil {
		t.Fatal(err)
	}

	transcript, err := s.GetTranscript(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(transcript) != 4 {
		t.Fatalf("len = %d, want 4", len(transcript))
	}
	for i := 1; i < len(transcript); i++ {
		if transcript[i].Seq <= transcript[i-1].Seq {
			t.Errorf("seq not ascending at %d: %d -> %d", i, transcript[i-1].Seq, transcript[i].Seq)
		}
	}
	// First two events belong to run A, second two to run B.
	if transcript[0].RunID != runA.ID || transcript[1].RunID != runA.ID {
		t.Errorf("first two events should belong to runA")
	}
	if transcript[2].RunID != runB.ID || transcript[3].RunID != runB.ID {
		t.Errorf("last two events should belong to runB")
	}
}

// ----- Memory contract -----
//
// These tests exercise the v0.8.0 Memory tool's storage surface.
// Both backends implement identical semantics, so the suite runs
// unchanged against SQLite (TEXT-as-JSON column) and Postgres (JSONB).

func testMemorySetGetRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	value := json.RawMessage(`{"style":"concise","tone":"friendly"}`)
	if err := s.MemorySet(ctx, "", store.MemoryScopeUser, "alice", "voice", value, 0); err != nil {
		t.Fatal(err)
	}
	got, err := s.MemoryGet(ctx, "", store.MemoryScopeUser, "alice", "voice")
	if err != nil {
		t.Fatal(err)
	}
	if got.Key != "voice" {
		t.Errorf("key = %q, want voice", got.Key)
	}
	// Compare by parsed shape — JSONB may reorder keys / drop whitespace.
	var a, b map[string]any
	if err := json.Unmarshal(value, &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(got.Value, &b); err != nil {
		t.Fatalf("stored value not valid JSON: %v", err)
	}
	if a["style"] != b["style"] || a["tone"] != b["tone"] {
		t.Errorf("value round-trip diverged: stored=%v got=%v", a, b)
	}
	if got.CreatedAt.IsZero() || got.UpdatedAt.IsZero() {
		t.Error("created_at / updated_at must be set on a fresh write")
	}
	if !got.ExpiresAt.IsZero() {
		t.Errorf("expires_at should be zero for ttl=0; got %v", got.ExpiresAt)
	}
}

func testMemoryGetNotFound(t *testing.T, s store.Store) {
	_, err := s.MemoryGet(context.Background(), "", store.MemoryScopeAgent, "qa-agent", "missing")
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("got %v (%T), want *store.ErrNotFound", err, err)
	}
}

func testMemoryOverwriteUpdatesValue(t *testing.T, s store.Store) {
	ctx := context.Background()
	if err := s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "summary", json.RawMessage(`"v1"`), 0); err != nil {
		t.Fatal(err)
	}
	first, _ := s.MemoryGet(ctx, "", store.MemoryScopeAgent, "qa", "summary")
	time.Sleep(2 * time.Millisecond)
	if err := s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "summary", json.RawMessage(`"v2"`), 0); err != nil {
		t.Fatal(err)
	}
	second, _ := s.MemoryGet(ctx, "", store.MemoryScopeAgent, "qa", "summary")
	if string(second.Value) == string(first.Value) {
		t.Error("overwrite did not change the stored value")
	}
	if !second.UpdatedAt.After(first.UpdatedAt) {
		t.Errorf("updated_at not advanced: first=%v second=%v", first.UpdatedAt, second.UpdatedAt)
	}
}

func testMemoryDelete(t *testing.T, s store.Store) {
	ctx := context.Background()
	_ = s.MemorySet(ctx, "", store.MemoryScopeUser, "u1", "k", json.RawMessage(`1`), 0)

	deleted, err := s.MemoryDelete(ctx, "", store.MemoryScopeUser, "u1", "k")
	if err != nil {
		t.Fatal(err)
	}
	if !deleted {
		t.Error("expected deleted=true on a present key")
	}
	deleted, err = s.MemoryDelete(ctx, "", store.MemoryScopeUser, "u1", "k")
	if err != nil {
		t.Fatal(err)
	}
	if deleted {
		t.Error("expected deleted=false on a missing key")
	}
}

// testMemoryListAfterPagesEveryLiveRow: MemoryListAfter walks every live row under a
// prefix exactly once, in key order, by cursor — and never an expired row, a superseded
// one, another prefix, another scope_id or another tenant.
func testMemoryListAfterPagesEveryLiveRow(t *testing.T, s store.Store) {
	ctx := context.Background()
	const tenant, sid = "t-after", "walker"
	want := map[string]bool{}
	for i := 0; i < 25; i++ {
		k := fmt.Sprintf("doc.chunk:%02d", i)
		want[k] = true
		if err := s.MemorySet(ctx, tenant, store.MemoryScopeUser, sid, k, json.RawMessage(`{"body":"x"}`), 0); err != nil {
			t.Fatal(err)
		}
	}
	// Rows the walk must never return.
	_ = s.MemorySet(ctx, tenant, store.MemoryScopeUser, sid, "doc.chunk:zz-old", json.RawMessage(`1`), 0)
	if err := s.MemorySupersede(ctx, tenant, store.MemoryScopeUser, sid, "doc.chunk:zz-old"); err != nil {
		t.Fatal(err)
	}
	_ = s.MemorySet(ctx, tenant, store.MemoryScopeUser, sid, "doc.chunk:zz-expired", json.RawMessage(`1`), time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	_ = s.MemorySet(ctx, tenant, store.MemoryScopeUser, sid, "memory/fact/x", json.RawMessage(`1`), 0)
	_ = s.MemorySet(ctx, tenant, store.MemoryScopeUser, "other", "doc.chunk:00", json.RawMessage(`1`), 0)
	_ = s.MemorySet(ctx, "t-else", store.MemoryScopeUser, sid, "doc.chunk:00", json.RawMessage(`1`), 0)

	seen := map[string]bool{}
	after, prev := "", ""
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("the walk did not terminate")
		}
		page, err := s.MemoryListAfter(ctx, tenant, store.MemoryScopeUser, sid, "doc.chunk:", after, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, e := range page {
			if e.Key <= prev {
				t.Errorf("keys out of order or repeated: %q after %q", e.Key, prev)
			}
			prev = e.Key
			if seen[e.Key] {
				t.Errorf("%s returned twice", e.Key)
			}
			seen[e.Key] = true
		}
		after = page[len(page)-1].Key
	}
	for k := range want {
		if !seen[k] {
			t.Errorf("the walk missed %s", k)
		}
	}
	for k := range seen {
		if !want[k] {
			t.Errorf("the walk returned %s, which is not a live row under the prefix", k)
		}
	}
}

// testMemoryDeleteScope is the RFC BM Phase 3 bulk-scope delete: it removes every
// key under one (scope, scopeID) and returns the count, without touching a
// sibling scope_id or a different scope.
func testMemoryDeleteScope(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Target scope: three keys under (agent, "reaped").
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "reaped", "k1", json.RawMessage(`1`), 0)
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "reaped", "k2", json.RawMessage(`2`), 0)
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "reaped", "k3", json.RawMessage(`3`), 0)
	// A sibling agent scope_id and a same-id user scope must survive.
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "kept", "k1", json.RawMessage(`9`), 0)
	_ = s.MemorySet(ctx, "", store.MemoryScopeUser, "reaped", "k1", json.RawMessage(`8`), 0)

	n, err := s.MemoryDeleteScope(ctx, "", store.MemoryScopeAgent, "reaped")
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Errorf("MemoryDeleteScope deleted %d, want 3", n)
	}
	if got, _, _ := s.MemoryList(ctx, "", store.MemoryScopeAgent, "reaped", "", 100); len(got) != 0 {
		t.Errorf("target scope still has %d keys after delete", len(got))
	}
	// Siblings untouched.
	if got, _, _ := s.MemoryList(ctx, "", store.MemoryScopeAgent, "kept", "", 100); len(got) != 1 {
		t.Errorf("sibling agent scope_id lost keys: have %d, want 1", len(got))
	}
	if got, _, _ := s.MemoryList(ctx, "", store.MemoryScopeUser, "reaped", "", 100); len(got) != 1 {
		t.Errorf("same-id user scope lost keys: have %d, want 1", len(got))
	}
	// Idempotent: a second delete removes nothing.
	n, err = s.MemoryDeleteScope(ctx, "", store.MemoryScopeAgent, "reaped")
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("second MemoryDeleteScope deleted %d, want 0", n)
	}
}

// testMemoryCountScopeMatchesTheDelete: MemoryCountScope previews MemoryDeleteScope, so
// on every backend it must count exactly what the delete then removes — past any listing
// cap, including a superseded row and an expired one, and not a sibling scope's rows.
func testMemoryCountScopeMatchesTheDelete(t *testing.T, s store.Store) {
	ctx := context.Background()
	const scopeID = "counted"
	for i := 0; i < 120; i++ {
		if err := s.MemorySet(ctx, "t-count", store.MemoryScopeUser, scopeID, fmt.Sprintf("k%03d", i), json.RawMessage(`1`), 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.MemorySet(ctx, "t-count", store.MemoryScopeUser, scopeID, "old", json.RawMessage(`1`), 0); err != nil {
		t.Fatal(err)
	}
	if err := s.MemorySupersede(ctx, "t-count", store.MemoryScopeUser, scopeID, "old"); err != nil {
		t.Fatal(err)
	}
	if err := s.MemorySet(ctx, "t-count", store.MemoryScopeUser, scopeID, "expired", json.RawMessage(`1`), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	// Siblings the count must not include: another scope_id, another tenant.
	_ = s.MemorySet(ctx, "t-count", store.MemoryScopeUser, "other", "k", json.RawMessage(`1`), 0)
	_ = s.MemorySet(ctx, "t-other", store.MemoryScopeUser, scopeID, "k", json.RawMessage(`1`), 0)

	n, err := s.MemoryCountScope(ctx, "t-count", store.MemoryScopeUser, scopeID)
	if err != nil {
		t.Fatal(err)
	}
	if n != 122 {
		t.Errorf("MemoryCountScope = %d, want 122 (120 live + superseded + expired)", n)
	}
	deleted, err := s.MemoryDeleteScope(ctx, "t-count", store.MemoryScopeUser, scopeID)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != n {
		t.Errorf("the count previewed %d rows but the delete removed %d", n, deleted)
	}
	if n, _ := s.MemoryCountScope(ctx, "t-count", store.MemoryScopeUser, scopeID); n != 0 {
		t.Errorf("count after delete = %d, want 0", n)
	}
}

// testMemoryDeleteScopeCleansConsolidationRows: reclaiming a scope must also
// remove its consolidation state. memory_pending + memory_cursors are NOT
// FK-linked to memory (no cascade), so a scope delete that touched only the
// memory table would orphan them. FAIL-BEFORE: without the two extra deletes
// the enqueued pending row is still drainable and the leased cursor row
// survives after MemoryDeleteScope.
func testMemoryDeleteScopeCleansConsolidationRows(t *testing.T, s store.Store) {
	ctx := context.Background()
	const scopeID = "reap-consol"

	// The target scope: a base k/v row, a queued consolidation row, a leased cursor.
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, scopeID, "k1", json.RawMessage(`1`), 0)
	if err := s.MemoryPendingEnqueue(ctx, store.MemoryPendingRow{
		Scope:     store.MemoryScopeAgent,
		ScopeID:   scopeID,
		Payload:   json.RawMessage(`{"n":1}`),
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("enqueue target pending: %v", err)
	}
	if _, ok, err := s.MemoryCursorLease(ctx, "", store.MemoryScopeAgent, scopeID, "owner", time.Now().UTC(), time.Hour); err != nil || !ok {
		t.Fatalf("seed cursor lease: ok=%v err=%v", ok, err)
	}

	// A sibling scope's consolidation row must survive the reclaim.
	if err := s.MemoryPendingEnqueue(ctx, store.MemoryPendingRow{
		Scope:     store.MemoryScopeAgent,
		ScopeID:   "sibling",
		Payload:   json.RawMessage(`{"n":9}`),
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("enqueue sibling pending: %v", err)
	}

	if _, err := s.MemoryDeleteScope(ctx, "", store.MemoryScopeAgent, scopeID); err != nil {
		t.Fatalf("MemoryDeleteScope: %v", err)
	}

	// The target's consolidation queue is empty.
	pend, err := s.MemoryPendingDrain(ctx, "", store.MemoryScopeAgent, scopeID, 10)
	if err != nil {
		t.Fatalf("MemoryPendingDrain(target): %v", err)
	}
	if len(pend) != 0 {
		t.Errorf("MemoryDeleteScope left %d pending rows; want 0 (consolidation queue must be reclaimed)", len(pend))
	}

	// The target's cursor is back to its zero-watermark, unleased default (row gone).
	cur, err := s.MemoryCursorGet(ctx, "", store.MemoryScopeAgent, scopeID)
	if err != nil {
		t.Fatalf("MemoryCursorGet(target): %v", err)
	}
	if cur.LeasedBy != "" || !cur.LeaseExpiresAt.IsZero() || !cur.WatermarkCompletedAt.IsZero() {
		t.Errorf("MemoryDeleteScope left a cursor row: %+v; want zero-default (cursor must be reclaimed)", cur)
	}

	// The sibling scope's pending row is untouched.
	sib, err := s.MemoryPendingDrain(ctx, "", store.MemoryScopeAgent, "sibling", 10)
	if err != nil {
		t.Fatalf("MemoryPendingDrain(sibling): %v", err)
	}
	if len(sib) != 1 {
		t.Errorf("sibling scope lost its pending rows: have %d, want 1", len(sib))
	}
}

// testMemorySupersedeHidesFromReads is the RFC BL P2 soft-archive: a superseded
// row disappears from get + list but is RETAINED (still counted by the operator
// scope-size summary, which does not filter superseded rows).
func testMemorySupersedeHidesFromReads(t *testing.T, s store.Store) {
	ctx := context.Background()
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "consol", "raw-1", json.RawMessage(`"one"`), 0)
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "consol", "raw-2", json.RawMessage(`"two"`), 0)

	if err := s.MemorySupersede(ctx, "", store.MemoryScopeAgent, "consol", "raw-1"); err != nil {
		t.Fatalf("MemorySupersede: %v", err)
	}

	// get: the superseded key is now invisible (surfaced as not-found).
	if _, err := s.MemoryGet(ctx, "", store.MemoryScopeAgent, "consol", "raw-1"); err == nil {
		t.Error("MemoryGet returned a superseded row; want not-found")
	} else {
		var nf *store.ErrNotFound
		if !errors.As(err, &nf) {
			t.Errorf("MemoryGet(superseded) err = %v (%T), want *store.ErrNotFound", err, err)
		}
	}
	// The non-superseded sibling is still readable.
	if _, err := s.MemoryGet(ctx, "", store.MemoryScopeAgent, "consol", "raw-2"); err != nil {
		t.Errorf("MemoryGet(live sibling): %v", err)
	}

	// list: only the live key.
	got, _, err := s.MemoryList(ctx, "", store.MemoryScopeAgent, "consol", "", 100)
	if err != nil {
		t.Fatalf("MemoryList: %v", err)
	}
	if len(got) != 1 || got[0].Key != "raw-2" {
		t.Errorf("MemoryList after supersede = %+v, want only raw-2", got)
	}

	// Retention: the row is kept — the operator scope-size summary (which does
	// NOT filter superseded rows) still counts both keys.
	sums, err := s.MemoryListScopeIDs(ctx, "", store.MemoryScopeAgent)
	if err != nil {
		t.Fatalf("MemoryListScopeIDs: %v", err)
	}
	var count int
	for _, sum := range sums {
		if sum.ScopeID == "consol" {
			count = sum.KeyCount
		}
	}
	if count != 2 {
		t.Errorf("scope key_count = %d after superseding 1 of 2; want 2 (row retained)", count)
	}
}

// testMemorySupersedeIsIdempotent: re-superseding an already-superseded row and
// superseding a missing key are both clean no-ops.
func testMemorySupersedeIsIdempotent(t *testing.T, s store.Store) {
	ctx := context.Background()
	_ = s.MemorySet(ctx, "", store.MemoryScopeUser, "u-consol", "k", json.RawMessage(`1`), 0)
	if err := s.MemorySupersede(ctx, "", store.MemoryScopeUser, "u-consol", "k"); err != nil {
		t.Fatalf("first supersede: %v", err)
	}
	if err := s.MemorySupersede(ctx, "", store.MemoryScopeUser, "u-consol", "k"); err != nil {
		t.Fatalf("second supersede (idempotent) should not error: %v", err)
	}
	if err := s.MemorySupersede(ctx, "", store.MemoryScopeUser, "u-consol", "missing"); err != nil {
		t.Fatalf("supersede of a missing key should be a no-op: %v", err)
	}
}

// testMemorySupersedeRevivedByWrite: a fresh write to a superseded key REVIVES
// it (clears superseded_at). set, incr, and the atomic-update ops must never
// black-hole a live write behind a stale supersede marker — a new explicit
// write is live data. Fail-before: without superseded_at=NULL on the upsert the
// value lands but stays hidden, so the post-write MemoryGet returns not-found.
func testMemorySupersedeRevivedByWrite(t *testing.T, s store.Store) {
	ctx := context.Background()
	const scopeID = "revive"

	// set → supersede → set: the row comes back with the NEW value.
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, scopeID, "k", json.RawMessage(`"old"`), 0)
	if err := s.MemorySupersede(ctx, "", store.MemoryScopeAgent, scopeID, "k"); err != nil {
		t.Fatalf("supersede: %v", err)
	}
	if err := s.MemorySet(ctx, "", store.MemoryScopeAgent, scopeID, "k", json.RawMessage(`"new"`), 0); err != nil {
		t.Fatalf("re-set: %v", err)
	}
	got, err := s.MemoryGet(ctx, "", store.MemoryScopeAgent, scopeID, "k")
	if err != nil {
		t.Fatalf("MemoryGet after re-set must find the revived row: %v", err)
	}
	if string(got.Value) != `"new"` {
		t.Errorf("revived value = %s, want \"new\"", got.Value)
	}

	// incr also revives: supersede a counter, then incr — the row must be visible
	// again and continue from the archived value.
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, scopeID, "c", json.RawMessage(`5`), 0)
	if err := s.MemorySupersede(ctx, "", store.MemoryScopeAgent, scopeID, "c"); err != nil {
		t.Fatalf("supersede counter: %v", err)
	}
	n, err := s.MemoryIncrement(ctx, "", store.MemoryScopeAgent, scopeID, "c", 1, 0)
	if err != nil {
		t.Fatalf("incr after supersede: %v", err)
	}
	if n != 6 {
		t.Errorf("incr revived counter = %d, want 6 (continue from archived 5)", n)
	}
	if _, err := s.MemoryGet(ctx, "", store.MemoryScopeAgent, scopeID, "c"); err != nil {
		t.Errorf("incr did not revive the row (still hidden): %v", err)
	}
}

// testMemoryPendingEnqueueDrainAck exercises the durable consolidation queue:
// enqueue oldest-first, drain (capped, does NOT mark drained), ack (idempotent),
// and re-drain (acked rows excluded).
func testMemoryPendingEnqueueDrainAck(t *testing.T, s store.Store) {
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Second)
	mk := func(id string, ageSecs int, body string) store.MemoryPendingRow {
		return store.MemoryPendingRow{
			ID:        id,
			Scope:     store.MemoryScopeAgent,
			ScopeID:   "pending-agent",
			Payload:   json.RawMessage(body),
			CreatedAt: base.Add(time.Duration(ageSecs) * time.Second),
		}
	}
	// Enqueue out of order; drain must return oldest-first by created_at.
	if err := s.MemoryPendingEnqueue(ctx, mk("mp_c", 2, `{"n":3}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.MemoryPendingEnqueue(ctx, mk("mp_a", 0, `{"n":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.MemoryPendingEnqueue(ctx, mk("mp_b", 1, `{"n":2}`)); err != nil {
		t.Fatal(err)
	}

	// Drain capped at 2 → the two oldest, in order.
	batch, err := s.MemoryPendingDrain(ctx, "", store.MemoryScopeAgent, "pending-agent", 2)
	if err != nil {
		t.Fatalf("MemoryPendingDrain: %v", err)
	}
	if len(batch) != 2 {
		t.Fatalf("drain(limit=2) returned %d rows, want 2", len(batch))
	}
	if batch[0].ID != "mp_a" || batch[1].ID != "mp_b" {
		t.Errorf("drain order = [%s, %s], want [mp_a, mp_b] (oldest-first)", batch[0].ID, batch[1].ID)
	}
	if string(batch[0].Payload) == "" || !strings.Contains(string(batch[0].Payload), `"n"`) {
		t.Errorf("payload not round-tripped: %q", batch[0].Payload)
	}

	// Drain does NOT mark rows drained (at-least-once): re-draining returns them.
	again, err := s.MemoryPendingDrain(ctx, "", store.MemoryScopeAgent, "pending-agent", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 2 {
		t.Fatalf("re-drain before ack returned %d, want 2 (drain must not mark drained)", len(again))
	}

	// An ack under a DIFFERENT scope/scope_id must NOT touch these rows — the ack
	// is confined to (tenant, scope, scope_id) symmetric with drain, so a leaked
	// id can't be acked cross-scope. mp_a must survive this wrong-scope ack.
	if err := s.MemoryPendingAck(ctx, "", store.MemoryScopeUser, "someone-else", []string{"mp_a", "mp_b"}); err != nil {
		t.Fatalf("wrong-scope ack should be a no-op, not an error: %v", err)
	}
	stillThere, err := s.MemoryPendingDrain(ctx, "", store.MemoryScopeAgent, "pending-agent", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(stillThere) != 3 {
		t.Fatalf("wrong-scope ack drained rows it shouldn't: drain returned %d, want 3", len(stillThere))
	}

	// Ack the two oldest (correct scope); the third remains.
	if err := s.MemoryPendingAck(ctx, "", store.MemoryScopeAgent, "pending-agent", []string{"mp_a", "mp_b"}); err != nil {
		t.Fatalf("MemoryPendingAck: %v", err)
	}
	rest, err := s.MemoryPendingDrain(ctx, "", store.MemoryScopeAgent, "pending-agent", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rest) != 1 || rest[0].ID != "mp_c" {
		t.Errorf("drain after ack = %+v, want only mp_c", rest)
	}

	// Ack idempotency: re-acking already-drained ids is a clean no-op and does
	// not resurrect or re-drain anything.
	if err := s.MemoryPendingAck(ctx, "", store.MemoryScopeAgent, "pending-agent", []string{"mp_a", "mp_b"}); err != nil {
		t.Fatalf("re-ack should be a no-op: %v", err)
	}
	if err := s.MemoryPendingAck(ctx, "", store.MemoryScopeAgent, "pending-agent", nil); err != nil {
		t.Fatalf("empty ack should be a no-op: %v", err)
	}
	rest2, _ := s.MemoryPendingDrain(ctx, "", store.MemoryScopeAgent, "pending-agent", 10)
	if len(rest2) != 1 || rest2[0].ID != "mp_c" {
		t.Errorf("drain after re-ack = %+v, want still only mp_c", rest2)
	}
}

// testMemoryCursorGetDefault: an unseen target returns a zero-watermark,
// unleased row — not an error.
func testMemoryCursorGetDefault(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, err := s.MemoryCursorGet(ctx, "", store.MemoryScopeAgent, "never-consolidated")
	if err != nil {
		t.Fatalf("MemoryCursorGet(default): %v", err)
	}
	if !row.WatermarkCompletedAt.IsZero() || row.WatermarkSessionID != "" {
		t.Errorf("default watermark not zero: %+v", row)
	}
	if row.LeasedBy != "" || !row.LeaseExpiresAt.IsZero() {
		t.Errorf("default lease not empty: %+v", row)
	}
	if row.ScopeID != "never-consolidated" || row.Scope != store.MemoryScopeAgent {
		t.Errorf("default row target fields not populated: %+v", row)
	}
}

// testMemoryCursorLeaseCAS: the lease is a real compare-and-set — a second
// owner fails while the lease is held, and succeeds once it has expired.
func testMemoryCursorLeaseCAS(t *testing.T, s store.Store) {
	ctx := context.Background()
	const scopeID = "lease-agent"
	now := time.Now().UTC()

	// A acquires an unleased target.
	row, ok, err := s.MemoryCursorLease(ctx, "", store.MemoryScopeAgent, scopeID, "owner-A", now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || row.LeasedBy != "owner-A" {
		t.Fatalf("A first lease: acquired=%v leasedBy=%q, want true/owner-A", ok, row.LeasedBy)
	}

	// B cannot acquire while A holds a live lease.
	row, ok, err = s.MemoryCursorLease(ctx, "", store.MemoryScopeAgent, scopeID, "owner-B", now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Error("B acquired a lease A still holds")
	}
	if row.LeasedBy != "owner-A" {
		t.Errorf("held lease owner = %q, want owner-A", row.LeasedBy)
	}

	// A re-acquires re-entrantly.
	if _, ok, err = s.MemoryCursorLease(ctx, "", store.MemoryScopeAgent, scopeID, "owner-A", now, time.Hour); err != nil || !ok {
		t.Fatalf("A re-entrant lease: acquired=%v err=%v, want true/nil", ok, err)
	}

	// A force-expires its own lease (negative ttl → lease_expires_at in the past).
	if _, ok, err = s.MemoryCursorLease(ctx, "", store.MemoryScopeAgent, scopeID, "owner-A", now, -time.Hour); err != nil || !ok {
		t.Fatalf("A expire-own lease: acquired=%v err=%v", ok, err)
	}

	// B now acquires the expired lease.
	row, ok, err = s.MemoryCursorLease(ctx, "", store.MemoryScopeAgent, scopeID, "owner-B", time.Now().UTC(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || row.LeasedBy != "owner-B" {
		t.Errorf("B acquire-after-expiry: acquired=%v leasedBy=%q, want true/owner-B", ok, row.LeasedBy)
	}

	// Release by A (not the holder) is a no-op; release by B clears it.
	if err := s.MemoryCursorRelease(ctx, "", store.MemoryScopeAgent, scopeID, "owner-A"); err != nil {
		t.Fatalf("release by non-holder should be a no-op: %v", err)
	}
	if r, _ := s.MemoryCursorGet(ctx, "", store.MemoryScopeAgent, scopeID); r.LeasedBy != "owner-B" {
		t.Errorf("non-holder release cleared the lease: %+v", r)
	}
	if err := s.MemoryCursorRelease(ctx, "", store.MemoryScopeAgent, scopeID, "owner-B"); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.MemoryCursorGet(ctx, "", store.MemoryScopeAgent, scopeID); r.LeasedBy != "" {
		t.Errorf("lease not cleared after holder release: %+v", r)
	}
}

// testMemoryCursorAdvanceMonotonicAndOwner: advance requires the lease and
// never moves the composite watermark backward.
func testMemoryCursorAdvanceMonotonicAndOwner(t *testing.T, s store.Store) {
	ctx := context.Background()
	const scopeID = "advance-agent"
	t1 := time.Now().UTC().Truncate(time.Second)
	t2 := t1.Add(time.Minute)

	// No lease yet → advance refused.
	if err := s.MemoryCursorAdvance(ctx, "", store.MemoryScopeAgent, scopeID, "owner-A", t2, "s2"); err == nil ||
		!strings.Contains(err.Error(), "not lease owner") {
		t.Errorf("advance without a lease err = %v, want 'not lease owner'", err)
	}

	// A leases the target.
	if _, ok, err := s.MemoryCursorLease(ctx, "", store.MemoryScopeAgent, scopeID, "owner-A", time.Now().UTC(), time.Hour); err != nil || !ok {
		t.Fatalf("A lease: acquired=%v err=%v", ok, err)
	}

	// B (not the lease owner) cannot advance.
	if err := s.MemoryCursorAdvance(ctx, "", store.MemoryScopeAgent, scopeID, "owner-B", t2, "s2"); err == nil ||
		!strings.Contains(err.Error(), "not lease owner") {
		t.Errorf("advance by non-owner err = %v, want 'not lease owner'", err)
	}

	// A advances to (t2, s2).
	if err := s.MemoryCursorAdvance(ctx, "", store.MemoryScopeAgent, scopeID, "owner-A", t2, "s2"); err != nil {
		t.Fatalf("A advance to t2: %v", err)
	}
	row, _ := s.MemoryCursorGet(ctx, "", store.MemoryScopeAgent, scopeID)
	if !row.WatermarkCompletedAt.Equal(t2) || row.WatermarkSessionID != "s2" {
		t.Fatalf("watermark = (%v, %q), want (t2, s2)", row.WatermarkCompletedAt, row.WatermarkSessionID)
	}

	// A backward advance (t1 < t2) is a monotonic no-op, not an error.
	if err := s.MemoryCursorAdvance(ctx, "", store.MemoryScopeAgent, scopeID, "owner-A", t1, "s1"); err != nil {
		t.Fatalf("backward advance should be a no-op, got err: %v", err)
	}
	row, _ = s.MemoryCursorGet(ctx, "", store.MemoryScopeAgent, scopeID)
	if !row.WatermarkCompletedAt.Equal(t2) || row.WatermarkSessionID != "s2" {
		t.Errorf("watermark moved backward: (%v, %q), want (t2, s2)", row.WatermarkCompletedAt, row.WatermarkSessionID)
	}

	// Same timestamp, higher session id → advances on the composite tie-break.
	if err := s.MemoryCursorAdvance(ctx, "", store.MemoryScopeAgent, scopeID, "owner-A", t2, "s3"); err != nil {
		t.Fatal(err)
	}
	row, _ = s.MemoryCursorGet(ctx, "", store.MemoryScopeAgent, scopeID)
	if row.WatermarkSessionID != "s3" {
		t.Errorf("composite advance session = %q, want s3", row.WatermarkSessionID)
	}

	// Same timestamp, lower session id → no-op.
	if err := s.MemoryCursorAdvance(ctx, "", store.MemoryScopeAgent, scopeID, "owner-A", t2, "s0"); err != nil {
		t.Fatal(err)
	}
	row, _ = s.MemoryCursorGet(ctx, "", store.MemoryScopeAgent, scopeID)
	if row.WatermarkSessionID != "s3" {
		t.Errorf("watermark session moved backward to %q, want s3", row.WatermarkSessionID)
	}
}

func testMemoryListPrefix(t *testing.T, s store.Store) {
	ctx := context.Background()
	for k, v := range map[string]string{
		"events/2026-05-09T10:00": `"a"`,
		"events/2026-05-09T11:00": `"b"`,
		"events/2026-05-10T09:00": `"c"`,
		"prefs/voice":             `"d"`,
		"prefs/timezone":          `"e"`,
	} {
		if err := s.MemorySet(ctx, "", store.MemoryScopeUser, "alice", k, json.RawMessage(v), 0); err != nil {
			t.Fatal(err)
		}
	}
	got, truncated, err := s.MemoryList(ctx, "", store.MemoryScopeUser, "alice", "events/", 50)
	if err != nil {
		t.Fatal(err)
	}
	if truncated {
		t.Errorf("truncated unexpectedly")
	}
	if len(got) != 3 {
		t.Errorf("len = %d, want 3 (events/* only)", len(got))
	}
	for _, e := range got {
		if len(e.Key) < len("events/") || e.Key[:len("events/")] != "events/" {
			t.Errorf("non-prefix-matching key in result: %q", e.Key)
		}
	}
	// Empty prefix returns everything in the scope.
	all, _, err := s.MemoryList(ctx, "", store.MemoryScopeUser, "alice", "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 5 {
		t.Errorf("empty prefix len = %d, want 5", len(all))
	}
}

func testMemoryListTruncation(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "key/"+intToKey(i), json.RawMessage(`1`), 0)
	}
	got, truncated, err := s.MemoryList(ctx, "", store.MemoryScopeAgent, "qa", "key/", 3)
	if err != nil {
		t.Fatal(err)
	}
	if !truncated {
		t.Error("truncated should be true when more rows exist than limit")
	}
	if len(got) != 3 {
		t.Errorf("len = %d, want 3", len(got))
	}
}

func testMemoryTTLExpiry(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Part 1 — expires_at is recorded when ttl > 0. Use a LONG ttl so the
	// confirming Get can never race the expiry: a short-ttl key read on a slow CI
	// runner could already be gone before the first Get (a MemorySet that itself
	// takes >ttl under load), which used to flake this test.
	if err := s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "longlived", json.RawMessage(`"hi"`), time.Hour); err != nil {
		t.Fatal(err)
	}
	got, err := s.MemoryGet(ctx, "", store.MemoryScopeAgent, "qa", "longlived")
	if err != nil {
		t.Fatal(err)
	}
	if got.ExpiresAt.IsZero() {
		t.Error("expires_at should be set when ttl > 0")
	}

	// Part 2 — a short-ttl key is gone after a sleep well past its ttl. There is
	// NO Get between the set and the sleep, so runner slowness only makes the key
	// MORE certainly expired (more wall-clock elapses); this direction can't flake.
	if err := s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "warning", json.RawMessage(`"hi"`), 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)

	_, err = s.MemoryGet(ctx, "", store.MemoryScopeAgent, "qa", "warning")
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("expired key should return ErrNotFound, got %v", err)
	}

	// MemoryList must filter expired entries even before the sweeper runs.
	listed, _, err := s.MemoryList(ctx, "", store.MemoryScopeAgent, "qa", "warning", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 0 {
		t.Errorf("MemoryList returned expired row(s): %d", len(listed))
	}
}

func testMemorySweepReapsExpired(t *testing.T, s store.Store) {
	ctx := context.Background()
	_ = s.MemorySet(ctx, "", store.MemoryScopeUser, "u", "transient", json.RawMessage(`1`), 30*time.Millisecond)
	_ = s.MemorySet(ctx, "", store.MemoryScopeUser, "u", "permanent", json.RawMessage(`1`), 0)

	time.Sleep(60 * time.Millisecond)
	deleted, err := s.MemorySweep(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if deleted < 1 {
		t.Errorf("MemorySweep reaped %d, want >=1", deleted)
	}
	// Idempotent: second sweep right after is a no-op.
	deleted2, err := s.MemorySweep(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if deleted2 != 0 {
		t.Errorf("second sweep reaped %d, want 0", deleted2)
	}
	// Permanent row must survive.
	if _, err := s.MemoryGet(ctx, "", store.MemoryScopeUser, "u", "permanent"); err != nil {
		t.Errorf("permanent row was reaped: %v", err)
	}
}

func testMemoryIncrementOnNewKey(t *testing.T, s store.Store) {
	ctx := context.Background()
	got, err := s.MemoryIncrement(ctx, "", store.MemoryScopeAgent, "qa", "warnings", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got != 1 {
		t.Errorf("incr on new key = %d, want 1", got)
	}
	got, err = s.MemoryIncrement(ctx, "", store.MemoryScopeAgent, "qa", "warnings", 5, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got != 6 {
		t.Errorf("incr by 5 on existing 1 = %d, want 6", got)
	}
}

func testMemoryIncrementOnExistingNumber(t *testing.T, s store.Store) {
	ctx := context.Background()
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "n", json.RawMessage(`42`), 0)
	got, err := s.MemoryIncrement(ctx, "", store.MemoryScopeAgent, "qa", "n", -10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got != 32 {
		t.Errorf("incr by -10 on 42 = %d, want 32", got)
	}
}

func testMemoryIncrementOnNonNumberFails(t *testing.T, s store.Store) {
	ctx := context.Background()
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "obj", json.RawMessage(`{"hello":"world"}`), 0)
	_, err := s.MemoryIncrement(ctx, "", store.MemoryScopeAgent, "qa", "obj", 1, 0)
	if !errors.Is(err, store.ErrMemoryWrongType) {
		t.Errorf("got %v, want ErrMemoryWrongType", err)
	}
}

func testMemoryIncrementOnExpiredKey(t *testing.T, s store.Store) {
	ctx := context.Background()
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "k", json.RawMessage(`100`), 30*time.Millisecond)
	time.Sleep(60 * time.Millisecond)
	got, err := s.MemoryIncrement(ctx, "", store.MemoryScopeAgent, "qa", "k", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got != 1 {
		t.Errorf("incr on expired key should restart from 0; got %d, want 1", got)
	}
}

func testMemoryScopeIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	_ = s.MemorySet(ctx, "", store.MemoryScopeUser, "alice", "secret", json.RawMessage(`"alice-secret"`), 0)
	_ = s.MemorySet(ctx, "", store.MemoryScopeUser, "bob", "secret", json.RawMessage(`"bob-secret"`), 0)
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "secret", json.RawMessage(`"qa-secret"`), 0)

	a, err := s.MemoryGet(ctx, "", store.MemoryScopeUser, "alice", "secret")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.MemoryGet(ctx, "", store.MemoryScopeUser, "bob", "secret")
	if err != nil {
		t.Fatal(err)
	}
	q, err := s.MemoryGet(ctx, "", store.MemoryScopeAgent, "qa", "secret")
	if err != nil {
		t.Fatal(err)
	}
	if string(a.Value) == string(b.Value) || string(a.Value) == string(q.Value) {
		t.Errorf("scope isolation broken: alice=%s bob=%s qa=%s", a.Value, b.Value, q.Value)
	}

	// Listing one (scope, scopeID) must not surface another's keys.
	list, _, _ := s.MemoryList(ctx, "", store.MemoryScopeUser, "alice", "", 100)
	if len(list) != 1 {
		t.Errorf("alice-scope list returned %d rows, want 1", len(list))
	}
}

func testMemoryListScopeIDs(t *testing.T, s store.Store) {
	ctx := context.Background()
	// alice: 2 keys; bob: 1 key; qa-agent: 1 key.
	_ = s.MemorySet(ctx, "", store.MemoryScopeUser, "alice", "voice", json.RawMessage(`"a1"`), 0)
	_ = s.MemorySet(ctx, "", store.MemoryScopeUser, "alice", "tone", json.RawMessage(`"a2"`), 0)
	_ = s.MemorySet(ctx, "", store.MemoryScopeUser, "bob", "voice", json.RawMessage(`"b1"`), 0)
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa-agent", "warnings", json.RawMessage(`5`), 0)

	users, err := s.MemoryListScopeIDs(ctx, "", store.MemoryScopeUser)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, u := range users {
		got[u.ScopeID] = u.KeyCount
		if u.UpdatedAt.IsZero() {
			t.Errorf("%s.UpdatedAt is zero", u.ScopeID)
		}
		if u.Bytes <= 0 {
			t.Errorf("%s.Bytes = %d, want > 0", u.ScopeID, u.Bytes)
		}
	}
	if got["alice"] != 2 || got["bob"] != 1 {
		t.Errorf("user-scope summary: %v, want alice=2 bob=1", got)
	}
	if _, ok := got["qa-agent"]; ok {
		t.Errorf("user-scope listing should not include agent-scope rows: %v", got)
	}

	agents, err := s.MemoryListScopeIDs(ctx, "", store.MemoryScopeAgent)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 || agents[0].ScopeID != "qa-agent" {
		t.Errorf("agent-scope summary: %+v", agents)
	}

	// Expired rows must not surface in the summary.
	_ = s.MemorySet(ctx, "", store.MemoryScopeUser, "transient", "k", json.RawMessage(`1`), 30*time.Millisecond)
	time.Sleep(60 * time.Millisecond)
	users2, _ := s.MemoryListScopeIDs(ctx, "", store.MemoryScopeUser)
	for _, u := range users2 {
		if u.ScopeID == "transient" {
			t.Errorf("expired-only scope_id %q should not appear", u.ScopeID)
		}
	}
}

// testMemoryListTenantsForScope pins the RFC BL enumeration primitive (backing
// the retention sweeper's per-tenant base-memory fan-out): DISTINCT tenants that
// hold a row under (scope, scopeID), including the legacy "" partition, scoped
// to the given scope_id, and an empty slice (not an error) for an absent name.
func testMemoryListTenantsForScope(t *testing.T, s store.Store) {
	ctx := context.Background()
	const name = "shared-agent"
	for _, tenant := range []string{"", "t-a", "t-b"} {
		if err := s.MemorySet(ctx, tenant, store.MemoryScopeAgent, name, "k", json.RawMessage(`1`), 0); err != nil {
			t.Fatalf("MemorySet(%q): %v", tenant, err)
		}
	}
	// A different scope_id must not leak into the result.
	_ = s.MemorySet(ctx, "t-c", store.MemoryScopeAgent, "other-agent", "k", json.RawMessage(`1`), 0)

	got, err := s.MemoryListTenantsForScope(ctx, store.MemoryScopeAgent, name)
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]bool{}
	for _, tn := range got {
		set[tn] = true
	}
	if len(got) != 3 || !set[""] || !set["t-a"] || !set["t-b"] {
		t.Errorf("tenants = %v, want exactly {\"\",t-a,t-b}", got)
	}

	empty, err := s.MemoryListTenantsForScope(ctx, store.MemoryScopeAgent, "never-written")
	if err != nil || len(empty) != 0 {
		t.Errorf("absent scope = %v err=%v, want [] nil", empty, err)
	}
}

// testMemoryIncrementIsAtomicUnderConcurrency is a regression test
// for two adapter-level bugs caught in v0.8.0 review:
//
//   - SQLite's BeginTx(nil) gives a DEFERRED transaction, not the
//     IMMEDIATE the increment loop assumes. Two concurrent increments
//     on the same key both see the old value and both write the same
//     "next" value, losing one update.
//   - Postgres's SELECT FOR UPDATE on a non-existent row does NOT
//     block the second transaction (there's no row to lock). Both
//     transactions see ErrNoRows, both INSERT (one wins outright,
//     the second's ON CONFLICT DO UPDATE overwrites the first's
//     value with delta — losing the first's contribution).
//
// 100 concurrent +1 increments must produce exactly 100. A failing
// adapter shows a final value < 100 (number of lost updates).
func testMemoryIncrementIsAtomicUnderConcurrency(t *testing.T, s store.Store) {
	ctx := context.Background()
	const N = 100
	var wg sync.WaitGroup
	wg.Add(N)
	for i := 0; i < N; i++ {
		go func() {
			defer wg.Done()
			_, _ = s.MemoryIncrement(ctx, "", store.MemoryScopeAgent, "qa", "counter", 1, 0)
		}()
	}
	wg.Wait()

	got, err := s.MemoryGet(ctx, "", store.MemoryScopeAgent, "qa", "counter")
	if err != nil {
		t.Fatal(err)
	}
	want := strconv.Itoa(N)
	if string(got.Value) != want {
		t.Errorf("concurrent increments: counter = %s, want %s (%d lost updates)",
			got.Value, want, N-mustParseInt(string(got.Value)))
	}
}

func mustParseInt(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return n
}

// ---- v0.12.x MemoryAtomicUpdate contract ----

func testMemoryAtomicUpdateOnNewKey(t *testing.T, s store.Store) {
	ctx := context.Background()
	got, err := s.MemoryAtomicUpdate(ctx, "", store.MemoryScopeAgent, "qa", "k1", 0,
		func(existing json.RawMessage) (json.RawMessage, error) {
			if len(existing) != 0 {
				t.Errorf("reducer existing should be empty on new key, got %q", existing)
			}
			return json.RawMessage(`{"v":1}`), nil
		})
	if err != nil {
		t.Fatal(err)
	}
	// The store may normalise JSON whitespace (Postgres JSONB adds
	// a space after the colon; SQLite preserves byte-for-byte).
	// Compare semantically.
	if v := jsonField(got, "v"); v != float64(1) {
		t.Errorf("returned value's v = %v, want 1 (raw=%q)", v, got)
	}
	entry, err := s.MemoryGet(ctx, "", store.MemoryScopeAgent, "qa", "k1")
	if err != nil {
		t.Fatal(err)
	}
	if v := jsonField(entry.Value, "v"); v != float64(1) {
		t.Errorf("stored value's v = %v, want 1 (raw=%q)", v, entry.Value)
	}
}

// jsonField returns the top-level field's value from a JSON object,
// or nil when absent/malformed. Used by MemoryAtomicUpdate contract
// tests to compare semantically across the SQLite/Postgres JSON
// representation difference.
func jsonField(raw json.RawMessage, field string) any {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m[field]
}

func testMemoryAtomicUpdateOnExistingKey(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Seed an existing row via MemorySet, then read-modify-write.
	if err := s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "k2",
		json.RawMessage(`{"x":1}`), 0); err != nil {
		t.Fatal(err)
	}
	got, err := s.MemoryAtomicUpdate(ctx, "", store.MemoryScopeAgent, "qa", "k2", 0,
		func(existing json.RawMessage) (json.RawMessage, error) {
			if string(existing) != `{"x": 1}` && string(existing) != `{"x":1}` {
				// Postgres JSONB round-trip adds a space; SQLite preserves
				// the original bytes. Accept either.
				t.Errorf("reducer existing = %q, want {x:1}-shape", existing)
			}
			return json.RawMessage(`{"x":1,"y":2}`), nil
		})
	if err != nil {
		t.Fatal(err)
	}
	// Postgres normalises JSONB on write; check via MemoryGet which
	// goes through the same path the production caller would.
	entry, err := s.MemoryGet(ctx, "", store.MemoryScopeAgent, "qa", "k2")
	if err != nil {
		t.Fatal(err)
	}
	// JSONB may reorder/space-pad on Postgres; parse and compare
	// semantically.
	var parsed map[string]any
	if err := json.Unmarshal(entry.Value, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["x"] != float64(1) || parsed["y"] != float64(2) {
		t.Errorf("stored value parsed = %v; returned bytes = %q", parsed, got)
	}
}

func testMemoryAtomicUpdateOnExpiredKey(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Seed with a short-TTL row that expires before the update runs.
	if err := s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "k3",
		json.RawMessage(`{"old":true}`), 10*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	_, err := s.MemoryAtomicUpdate(ctx, "", store.MemoryScopeAgent, "qa", "k3", 0,
		func(existing json.RawMessage) (json.RawMessage, error) {
			// Expired row → reducer sees empty (treated as missing).
			if len(existing) != 0 {
				t.Errorf("expired row should surface as empty to reducer, got %q", existing)
			}
			return json.RawMessage(`{"fresh":true}`), nil
		})
	if err != nil {
		t.Fatal(err)
	}
}

func testMemoryAtomicUpdateReducerErrorRollsBack(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Seed a row so we can verify it's unchanged after a failed update.
	if err := s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "k4",
		json.RawMessage(`{"untouched":true}`), 0); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("reducer-said-no")
	_, err := s.MemoryAtomicUpdate(ctx, "", store.MemoryScopeAgent, "qa", "k4", 0,
		func(existing json.RawMessage) (json.RawMessage, error) {
			return nil, sentinel
		})
	if !errors.Is(err, sentinel) {
		t.Errorf("err = %v, want sentinel propagation", err)
	}
	entry, err := s.MemoryGet(ctx, "", store.MemoryScopeAgent, "qa", "k4")
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	_ = json.Unmarshal(entry.Value, &parsed)
	if parsed["untouched"] != true {
		t.Errorf("row was modified despite reducer error: %v", parsed)
	}
}

func testMemoryAtomicUpdateInvalidJSONRejected(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, err := s.MemoryAtomicUpdate(ctx, "", store.MemoryScopeAgent, "qa", "k5", 0,
		func(existing json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`not json {{{`), nil
		})
	if err == nil {
		t.Fatal("expected error for invalid JSON, got nil")
	}
	if !strings.Contains(err.Error(), "invalid JSON") {
		t.Errorf("err = %v, want 'invalid JSON' mention", err)
	}
}

// testMemoryAtomicUpdateIsAtomicUnderConcurrency — N goroutines each
// append a unique element to a JSON array under the same key. With
// proper atomicity all N elements land; without it, lost-updates
// produce a final array smaller than N.
func testMemoryAtomicUpdateIsAtomicUnderConcurrency(t *testing.T, s store.Store) {
	ctx := context.Background()
	const N = 100
	var wg sync.WaitGroup
	wg.Add(N)
	for i := 0; i < N; i++ {
		i := i
		go func() {
			defer wg.Done()
			_, _ = s.MemoryAtomicUpdate(ctx, "", store.MemoryScopeAgent, "qa", "list", 0,
				func(existing json.RawMessage) (json.RawMessage, error) {
					var arr []int
					if len(existing) > 0 {
						_ = json.Unmarshal(existing, &arr)
					}
					arr = append(arr, i)
					return json.Marshal(arr)
				})
		}()
	}
	wg.Wait()

	entry, err := s.MemoryGet(ctx, "", store.MemoryScopeAgent, "qa", "list")
	if err != nil {
		t.Fatal(err)
	}
	var arr []int
	if err := json.Unmarshal(entry.Value, &arr); err != nil {
		t.Fatal(err)
	}
	if len(arr) != N {
		t.Errorf("concurrent atomic appends: array len = %d, want %d (%d lost updates)",
			len(arr), N, N-len(arr))
	}
}

// intToKey is a tiny helper for testMemoryListTruncation — keeps the
// keys lex-sortable so the prefix LIKE behaves predictably.
func intToKey(i int) string {
	const digits = "0123456789"
	if i < 10 {
		return string(digits[i])
	}
	return string(digits[i/10]) + string(digits[i%10])
}

// ---- v0.9.0 Vector Memory contract ----
//
// These tests fork at the top on store.SupportsVectors() and assert
// either the refusal path (every method returns ErrVectorUnsupported,
// SupportsVectors == false) or the round-trip path (vector index
// loaded; cosine-similarity ranking; FK CASCADE on base-row delete).
//
// In v0.9.0 only Postgres + pgvector takes the round-trip path; SQLite
// + Postgres-without-pgvector both run the refusal path. Commit 1 of
// PR 1 leaves Postgres at false too — it flips to true in commit 2
// when the real backend lands.

// floats32 is a tiny helper for building test vectors. The contract
// tests use 4-dim vectors so the search ordering is hand-verifiable;
// the wire path doesn't care about dimension (the schema's `vector`
// column is dim-agnostic). Production embedders return 1536+ dim.
func floats32(xs ...float32) []float32 { return xs }

// vectorRefusalCheck is the pre-amble every refusal-path test runs.
// Returns true when the backend declares vector support — caller
// continues to the real test body. Returns false when the backend
// refuses — caller has already asserted the refusal shape and should
// return immediately. Centralises the assertions so the per-test
// bodies don't repeat boilerplate.
func vectorRefusalCheck(t *testing.T, s store.Store) bool {
	t.Helper()
	if s.SupportsVectors() {
		return true
	}
	ctx := context.Background()
	err := s.MemoryEmbedSet(ctx, "", store.MemoryScopeAgent, "qa", "k", store.MemoryEmbedding{
		Provider: "openai", Model: "text-embedding-3-small", Dimension: 4,
		Vector: floats32(1, 0, 0, 0), EmbedText: "x", CreatedAt: time.Now(),
	})
	if !errors.Is(err, store.ErrVectorUnsupported) {
		t.Errorf("MemoryEmbedSet on backend without vectors: got %v, want ErrVectorUnsupported", err)
	}
	_, err = s.MemoryEmbedGet(ctx, "", store.MemoryScopeAgent, "qa", "k")
	if !errors.Is(err, store.ErrVectorUnsupported) {
		t.Errorf("MemoryEmbedGet on backend without vectors: got %v, want ErrVectorUnsupported", err)
	}
	_, err = s.MemoryEmbedSearch(ctx, "", store.MemoryScopeAgent, "qa", store.MemorySearchFilter{}, floats32(1, 0, 0, 0), 5)
	if !errors.Is(err, store.ErrVectorUnsupported) {
		t.Errorf("MemoryEmbedSearch on backend without vectors: got %v, want ErrVectorUnsupported", err)
	}
	_, err = s.MemoryEmbedListByModel(ctx, "", store.MemoryScopeAgent, "qa", "openai", "text-embedding-3-large", 10)
	if !errors.Is(err, store.ErrVectorUnsupported) {
		t.Errorf("MemoryEmbedListByModel on backend without vectors: got %v, want ErrVectorUnsupported", err)
	}
	_, err = s.MemoryEmbedStats(ctx, "", store.MemoryScopeAgent)
	if !errors.Is(err, store.ErrVectorUnsupported) {
		t.Errorf("MemoryEmbedStats on backend without vectors: got %v, want ErrVectorUnsupported", err)
	}
	return false
}

func testMemoryEmbedSetRoundTrip(t *testing.T, s store.Store) {
	if !vectorRefusalCheck(t, s) {
		return
	}
	ctx := context.Background()
	// Base memory row must exist (FK CASCADE in the embeddings schema).
	if err := s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "rec1", json.RawMessage(`"hello"`), 0); err != nil {
		t.Fatal(err)
	}
	want := store.MemoryEmbedding{
		Provider:  "openai",
		Model:     "text-embedding-3-small",
		Dimension: 4,
		Vector:    floats32(0.5, 0.5, 0.5, 0.5),
		EmbedText: "hello in agent qa",
		CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
	if err := s.MemoryEmbedSet(ctx, "", store.MemoryScopeAgent, "qa", "rec1", want); err != nil {
		t.Fatal(err)
	}
	got, err := s.MemoryEmbedGet(ctx, "", store.MemoryScopeAgent, "qa", "rec1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Provider != want.Provider || got.Model != want.Model || got.Dimension != want.Dimension {
		t.Errorf("metadata round-trip: got %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(got.Vector, want.Vector) {
		t.Errorf("vector bytes mismatch: got %v, want %v", got.Vector, want.Vector)
	}
	if got.EmbedText != want.EmbedText {
		t.Errorf("embed_text: got %q, want %q", got.EmbedText, want.EmbedText)
	}
}

func testMemoryEmbedSearchTopK(t *testing.T, s store.Store) {
	if !vectorRefusalCheck(t, s) {
		return
	}
	ctx := context.Background()
	// Three rows pointing in different 4-D unit directions. A query
	// aligned with row1 must rank row1 first, then row2 (45° off),
	// then row3 (orthogonal).
	rows := []struct {
		key string
		vec []float32
	}{
		{"row1", floats32(1, 0, 0, 0)},           // aligned with query
		{"row2", floats32(0.7071, 0.7071, 0, 0)}, // 45° off
		{"row3", floats32(0, 1, 0, 0)},           // 90° off
	}
	for _, r := range rows {
		if err := s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", r.key, json.RawMessage(`"x"`), 0); err != nil {
			t.Fatal(err)
		}
		if err := s.MemoryEmbedSet(ctx, "", store.MemoryScopeAgent, "qa", r.key, store.MemoryEmbedding{
			Provider: "openai", Model: "text-embedding-3-small", Dimension: 4,
			Vector: r.vec, EmbedText: r.key, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	results, err := s.MemoryEmbedSearch(ctx, "", store.MemoryScopeAgent, "qa", store.MemorySearchFilter{}, floats32(1, 0, 0, 0), 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 3 {
		t.Fatalf("got %d results, want 3", len(results))
	}
	if results[0].Key != "row1" || results[1].Key != "row2" || results[2].Key != "row3" {
		t.Errorf("ordering: got [%s, %s, %s], want [row1, row2, row3]",
			results[0].Key, results[1].Key, results[2].Key)
	}
	// Score must be monotonically decreasing.
	if !(results[0].Score >= results[1].Score && results[1].Score >= results[2].Score) {
		t.Errorf("scores not monotone-DESC: %v", []float64{results[0].Score, results[1].Score, results[2].Score})
	}
}

func testMemoryEmbedSearchScopeIsolation(t *testing.T, s store.Store) {
	if !vectorRefusalCheck(t, s) {
		return
	}
	ctx := context.Background()
	// Write the embedding under agent scope.
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "rec", json.RawMessage(`"x"`), 0)
	_ = s.MemoryEmbedSet(ctx, "", store.MemoryScopeAgent, "qa", "rec", store.MemoryEmbedding{
		Provider: "openai", Model: "text-embedding-3-small", Dimension: 4,
		Vector: floats32(1, 0, 0, 0), EmbedText: "x", CreatedAt: time.Now(),
	})
	// Search the same key from user scope — must return empty.
	results, err := s.MemoryEmbedSearch(ctx, "", store.MemoryScopeUser, "qa", store.MemorySearchFilter{}, floats32(1, 0, 0, 0), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 0 {
		t.Errorf("cross-scope leak: user scope returned %d results, want 0", len(results))
	}
}

func testMemoryEmbedSearchDimensionMismatch(t *testing.T, s store.Store) {
	if !vectorRefusalCheck(t, s) {
		return
	}
	ctx := context.Background()
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "rec", json.RawMessage(`"x"`), 0)
	_ = s.MemoryEmbedSet(ctx, "", store.MemoryScopeAgent, "qa", "rec", store.MemoryEmbedding{
		Provider: "openai", Model: "text-embedding-3-small", Dimension: 4,
		Vector: floats32(1, 0, 0, 0), EmbedText: "x", CreatedAt: time.Now(),
	})
	// Query with dimension 8 against stored dimension 4.
	_, err := s.MemoryEmbedSearch(ctx, "", store.MemoryScopeAgent, "qa", store.MemorySearchFilter{}, floats32(1, 0, 0, 0, 1, 0, 0, 0), 5)
	if !errors.Is(err, store.ErrDimensionMismatch) {
		t.Errorf("dim mismatch: got %v, want ErrDimensionMismatch", err)
	}
}

func testMemoryEmbedSearchEmptyScope(t *testing.T, s store.Store) {
	if !vectorRefusalCheck(t, s) {
		return
	}
	ctx := context.Background()
	results, err := s.MemoryEmbedSearch(ctx, "", store.MemoryScopeAgent, "empty", store.MemorySearchFilter{}, floats32(1, 0, 0, 0), 10)
	if err != nil {
		t.Errorf("empty scope search: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("empty scope: got %d results, want 0", len(results))
	}
}

// testMemoryEmbedSearchReturnsVectors pins the RFC I MR-5 / Decision 2
// store change: MemoryEmbedSearch must populate MemorySearchEntry.Vector
// with each row's stored embedding so the in-process backend's search-time
// dedup pass has per-entry vectors to compare. The vector is internal-only
// (json:"-") and never reaches the agent, but the store MUST hand it back.
//
// Gated like every other vector test on SupportsVectors(): runs against a
// live Postgres+pgvector store, skips (after asserting the refusal shape)
// on SQLite, which has no real vector search in any build.
func testMemoryEmbedSearchReturnsVectors(t *testing.T, s store.Store) {
	if !vectorRefusalCheck(t, s) {
		return
	}
	ctx := context.Background()
	want := map[string][]float32{
		"east":  floats32(1, 0, 0, 0),
		"north": floats32(0, 1, 0, 0),
	}
	for key, vec := range want {
		if err := s.MemorySet(ctx, "", store.MemoryScopeAgent, "vecret", key, json.RawMessage(`"x"`), 0); err != nil {
			t.Fatal(err)
		}
		if err := s.MemoryEmbedSet(ctx, "", store.MemoryScopeAgent, "vecret", key, store.MemoryEmbedding{
			Provider: "openai", Model: "text-embedding-3-small", Dimension: 4,
			Vector: vec, EmbedText: key, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	results, err := s.MemoryEmbedSearch(ctx, "", store.MemoryScopeAgent, "vecret", store.MemorySearchFilter{}, floats32(1, 0, 0, 0), 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2", len(results))
	}
	for _, r := range results {
		w, ok := want[r.Key]
		if !ok {
			t.Fatalf("unexpected key %q", r.Key)
		}
		if !reflect.DeepEqual(r.Vector, w) {
			t.Errorf("key %q: Vector = %v, want %v (search must return the stored vector for dedup)", r.Key, r.Vector, w)
		}
	}
}

// testMemoryEmbedSearchKeys pins the keys-only window: the refusal on a backend
// without vectors; otherwise MemoryEmbedSearch's order, its scope confinement,
// the limit, and Exact on a store with no approximate index (the contract
// schema creates none).
func testMemoryEmbedSearchKeys(t *testing.T, s store.Store) {
	ctx := context.Background()
	if !s.SupportsVectors() {
		if _, err := s.MemoryEmbedSearchKeys(ctx, "", store.MemoryScopeAgent, "qa", store.MemorySearchFilter{}, floats32(1, 0, 0, 0), 5); !errors.Is(err, store.ErrVectorUnsupported) {
			t.Errorf("MemoryEmbedSearchKeys on backend without vectors: got %v, want ErrVectorUnsupported", err)
		}
		return
	}
	seed := func(scopeID, key string, vec []float32) {
		t.Helper()
		if err := s.MemorySet(ctx, "", store.MemoryScopeAgent, scopeID, key, json.RawMessage(`"x"`), 0); err != nil {
			t.Fatal(err)
		}
		if err := s.MemoryEmbedSet(ctx, "", store.MemoryScopeAgent, scopeID, key, store.MemoryEmbedding{
			Provider: "openai", Model: "text-embedding-3-small", Dimension: 4,
			Vector: vec, EmbedText: key, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed("keys", "row1", floats32(1, 0, 0, 0))
	seed("keys", "row2", floats32(0.7071, 0.7071, 0, 0))
	seed("keys", "row3", floats32(0, 1, 0, 0))
	seed("other", "elsewhere", floats32(1, 0, 0, 0))

	win, err := s.MemoryEmbedSearchKeys(ctx, "", store.MemoryScopeAgent, "keys", store.MemorySearchFilter{}, floats32(1, 0, 0, 0), 10)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(win.Keys, []string{"row1", "row2", "row3"}) {
		t.Errorf("keys = %v, want [row1 row2 row3], closest first and only this scope", win.Keys)
	}
	if !win.Exact {
		t.Error("a store with no approximate index reported an inexact window")
	}
	win, err = s.MemoryEmbedSearchKeys(ctx, "", store.MemoryScopeAgent, "keys", store.MemorySearchFilter{}, floats32(1, 0, 0, 0), 2)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(win.Keys, []string{"row1", "row2"}) {
		t.Errorf("limit 2: keys = %v, want [row1 row2]", win.Keys)
	}
}

func testMemoryDeleteCascadesEmbedding(t *testing.T, s store.Store) {
	if !vectorRefusalCheck(t, s) {
		return
	}
	ctx := context.Background()
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "doomed", json.RawMessage(`"x"`), 0)
	_ = s.MemoryEmbedSet(ctx, "", store.MemoryScopeAgent, "qa", "doomed", store.MemoryEmbedding{
		Provider: "openai", Model: "text-embedding-3-small", Dimension: 4,
		Vector: floats32(1, 0, 0, 0), EmbedText: "x", CreatedAt: time.Now(),
	})
	// Delete the base row — embedding row must vanish via FK CASCADE.
	if _, err := s.MemoryDelete(ctx, "", store.MemoryScopeAgent, "qa", "doomed"); err != nil {
		t.Fatal(err)
	}
	_, err := s.MemoryEmbedGet(ctx, "", store.MemoryScopeAgent, "qa", "doomed")
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("after base-row delete: got %v (%T), want *store.ErrNotFound (CASCADE failed)", err, err)
	}
}

func testMemoryEmbedListByModelFiltersCurrent(t *testing.T, s store.Store) {
	if !vectorRefusalCheck(t, s) {
		return
	}
	ctx := context.Background()
	// Two rows under the OLD model.
	for _, k := range []string{"old1", "old2"} {
		_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", k, json.RawMessage(`"x"`), 0)
		_ = s.MemoryEmbedSet(ctx, "", store.MemoryScopeAgent, "qa", k, store.MemoryEmbedding{
			Provider: "openai", Model: "text-embedding-3-small", Dimension: 4,
			Vector: floats32(1, 0, 0, 0), EmbedText: k, CreatedAt: time.Now(),
		})
	}
	// One row under the NEW model.
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "new1", json.RawMessage(`"x"`), 0)
	_ = s.MemoryEmbedSet(ctx, "", store.MemoryScopeAgent, "qa", "new1", store.MemoryEmbedding{
		Provider: "openai", Model: "text-embedding-3-large", Dimension: 8,
		Vector: floats32(1, 0, 0, 0, 0, 0, 0, 0), EmbedText: "new1", CreatedAt: time.Now(),
	})
	// Ask "which rows are NOT on text-embedding-3-large?" — expect old1 + old2.
	got, err := s.MemoryEmbedListByModel(ctx, "", store.MemoryScopeAgent, "qa", "openai", "text-embedding-3-large", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Errorf("got %d rows-needing-reembed, want 2 (rows: %+v)", len(got), got)
	}
	for _, r := range got {
		if r.Key == "new1" {
			t.Errorf("ListByModel returned the current-model row %q", r.Key)
		}
	}
}

// testMemoryEmbedListByModelReturnsTemporalColumns — the reembed listing is a
// MemoryEntry-returning read path, so it owes the same columns.
//
// No caller reads them today (the reembed endpoint needs key+value and writes
// only to memory_embeddings), so this pins a projection rather than fixing an
// observable bug. It is worth pinning anyway: the identical omission in
// MemoryList was used as an INSTRUMENT a dozen times before anyone checked it
// against the table, and it read as "undated" — plausible, and wrong. Any
// MemoryEntry a backend hands back should be safe to read as evidence.
func testMemoryEmbedListByModelReturnsTemporalColumns(t *testing.T, s store.Store) {
	if !vectorRefusalCheck(t, s) {
		return
	}
	ctx := context.Background()
	const scopeID = "temporal-reembed"
	observed := time.Date(2023, 7, 7, 19, 56, 0, 0, time.UTC)
	validAt := time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC)

	// One dated row and one undated row, both on the OLD model so both come
	// back from the "not on the current model" query.
	if err := s.MemorySetTimed(ctx, "", store.MemoryScopeAgent, scopeID, "dated",
		json.RawMessage(`"x"`), 0, store.MemoryProvenance{},
		store.MemoryTimes{ObservedAt: observed, ValidAt: validAt}); err != nil {
		t.Fatalf("MemorySetTimed dated: %v", err)
	}
	if err := s.MemorySetTimed(ctx, "", store.MemoryScopeAgent, scopeID, "undated",
		json.RawMessage(`"x"`), 0, store.MemoryProvenance{}, store.MemoryTimes{}); err != nil {
		t.Fatalf("MemorySetTimed undated: %v", err)
	}
	for _, k := range []string{"dated", "undated"} {
		if err := s.MemoryEmbedSet(ctx, "", store.MemoryScopeAgent, scopeID, k, store.MemoryEmbedding{
			Provider: "openai", Model: "text-embedding-3-small", Dimension: 4,
			Vector: floats32(1, 0, 0, 0), EmbedText: k, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("MemoryEmbedSet %s: %v", k, err)
		}
	}

	rows, err := s.MemoryEmbedListByModel(ctx, "", store.MemoryScopeAgent, scopeID,
		"openai", "text-embedding-3-large", 100)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]store.MemoryEntry{}
	for _, r := range rows {
		got[r.Key] = r
	}
	dated, ok := got["dated"]
	if !ok {
		t.Fatalf("dated row missing from reembed listing (%d rows)", len(rows))
	}
	if !dated.ObservedAt.UTC().Equal(observed) {
		t.Errorf("ObservedAt = %v, want %v", dated.ObservedAt.UTC(), observed)
	}
	if !dated.ValidAt.UTC().Equal(validAt) {
		t.Errorf("ValidAt = %v, want %v", dated.ValidAt.UTC(), validAt)
	}
	undated, ok := got["undated"]
	if !ok {
		t.Fatalf("undated row missing from reembed listing")
	}
	if !undated.ObservedAt.IsZero() || !undated.ValidAt.IsZero() || !undated.InvalidAt.IsZero() {
		t.Errorf("undated row reports observed=%v valid=%v invalid=%v, want all ZERO",
			undated.ObservedAt, undated.ValidAt, undated.InvalidAt)
	}
}

func testMemoryEmbedStatsReportsPerModelCount(t *testing.T, s store.Store) {
	if !vectorRefusalCheck(t, s) {
		return
	}
	ctx := context.Background()
	// Two rows on model A (dim 4), one row on model B (dim 8).
	for _, k := range []string{"a1", "a2"} {
		_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", k, json.RawMessage(`"x"`), 0)
		_ = s.MemoryEmbedSet(ctx, "", store.MemoryScopeAgent, "qa", k, store.MemoryEmbedding{
			Provider: "openai", Model: "text-embedding-3-small", Dimension: 4,
			Vector: floats32(1, 0, 0, 0), EmbedText: k, CreatedAt: time.Now(),
		})
	}
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, "qa", "b1", json.RawMessage(`"x"`), 0)
	_ = s.MemoryEmbedSet(ctx, "", store.MemoryScopeAgent, "qa", "b1", store.MemoryEmbedding{
		Provider: "openai", Model: "text-embedding-3-large", Dimension: 8,
		Vector: floats32(1, 0, 0, 0, 0, 0, 0, 0), EmbedText: "b1", CreatedAt: time.Now(),
	})
	stats, err := s.MemoryEmbedStats(ctx, "", store.MemoryScopeAgent)
	if err != nil {
		t.Fatal(err)
	}
	// Build a (provider,model) → row_count lookup off the slice.
	counts := map[string]int{}
	for _, m := range stats.Models {
		counts[m.Provider+"/"+m.Model] = m.RowCount
	}
	if counts["openai/text-embedding-3-small"] != 2 {
		t.Errorf("small-model row_count: %d, want 2", counts["openai/text-embedding-3-small"])
	}
	if counts["openai/text-embedding-3-large"] != 1 {
		t.Errorf("large-model row_count: %d, want 1", counts["openai/text-embedding-3-large"])
	}
}

// ---- v0.8.4 Channel tool contract ----
//
// These tests run unchanged against both backends. They pin the
// invariants the tool layer relies on: ordering by publish time,
// cursor monotonicity, TTL filtering at read, lossy-on-overflow
// trim, scope isolation, replay via cur_0.

func testChannelPublishSubscribeRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
			Channel: "findings", Scope: store.MemoryScopeAgent, ScopeID: "researcher",
			Payload: json.RawMessage(`{"i":` + strconv.Itoa(i) + `}`),
		}, 0)
		if err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
		// MintChannelMessageID derives the prefix from t.UnixNano().
		// Sleep one nanosecond between writes so ids stay strictly
		// monotonic even on platforms with coarse time resolution.
		time.Sleep(time.Microsecond)
	}
	msgs, next, err := s.ChannelSubscribe(ctx, "", "findings", store.MemoryScopeAgent, "researcher", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 {
		t.Fatalf("got %d messages, want 3", len(msgs))
	}
	if next == "" {
		t.Error("nextCursor empty after non-empty batch")
	}
	// v0.8.6: nextCursor is the tuple-encoded (visible_at, msg_id)
	// of the last delivered message, not the raw msg_id.
	wantNext := store.EncodeChannelCursor(msgs[len(msgs)-1].VisibleAt, msgs[len(msgs)-1].ID)
	if next != wantNext {
		t.Errorf("nextCursor = %q, want %q", next, wantNext)
	}
	// Order is publish-time ascending.
	for i := 1; i < len(msgs); i++ {
		if msgs[i].ID <= msgs[i-1].ID {
			t.Errorf("ids not strictly increasing at i=%d: %q vs %q", i, msgs[i-1].ID, msgs[i].ID)
		}
	}
}

func testChannelSubscribeEmptyChannel(t *testing.T, s store.Store) {
	ctx := context.Background()
	msgs, next, err := s.ChannelSubscribe(ctx, "", "unused", store.MemoryScopeAgent, "x", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 0 || next != "" {
		t.Errorf("empty channel: got msgs=%d next=%q, want 0/\"\"", len(msgs), next)
	}
}

func testChannelCursorAdvancesAcrossSubscribes(t *testing.T, s store.Store) {
	ctx := context.Background()
	var ids []string
	for i := 0; i < 5; i++ {
		id, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
			Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
			Payload: json.RawMessage(`{"i":` + strconv.Itoa(i) + `}`),
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		time.Sleep(time.Microsecond)
	}
	// First page of 2.
	msgs, next, err := s.ChannelSubscribe(ctx, "", "ch", store.MemoryScopeAgent, "x", "", 2)
	if err != nil {
		t.Fatal(err)
	}
	wantNext1 := store.EncodeChannelCursor(msgs[1].VisibleAt, ids[1])
	if len(msgs) != 2 || next != wantNext1 {
		t.Fatalf("page1: msgs=%d next=%q (want 2/%s)", len(msgs), next, wantNext1)
	}
	// Commit + read next page.
	if err := s.ChannelAck(ctx, "", "ch", store.MemoryScopeAgent, "x", next); err != nil {
		t.Fatal(err)
	}
	committed, err := s.ChannelCommittedCursor(ctx, "", "ch", store.MemoryScopeAgent, "x")
	if err != nil {
		t.Fatal(err)
	}
	if committed != wantNext1 {
		t.Errorf("committed = %q, want %q", committed, wantNext1)
	}
	// Read from committed cursor.
	msgs, next, err = s.ChannelSubscribe(ctx, "", "ch", store.MemoryScopeAgent, "x", committed, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 {
		t.Errorf("page2: got %d msgs, want 3", len(msgs))
	}
	wantNext2 := store.EncodeChannelCursor(msgs[len(msgs)-1].VisibleAt, ids[4])
	if next != wantNext2 {
		t.Errorf("page2 next = %q, want %q", next, wantNext2)
	}
}

func testChannelAckIsIdempotent(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`{}`),
	}, 0)
	// v0.8.6: ChannelAck takes the tuple cursor returned by Subscribe,
	// not a raw msg_id. Fetch the cursor through Subscribe.
	msgs, cursor, err := s.ChannelSubscribe(ctx, "", "ch", store.MemoryScopeAgent, "x", "", 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("setup subscribe: msgs=%d err=%v", len(msgs), err)
	}
	if err := s.ChannelAck(ctx, "", "ch", store.MemoryScopeAgent, "x", cursor); err != nil {
		t.Fatal(err)
	}
	if err := s.ChannelAck(ctx, "", "ch", store.MemoryScopeAgent, "x", cursor); err != nil {
		t.Errorf("second ack of same cursor: %v (want nil — idempotent)", err)
	}
}

func testChannelAckRejectsCursorRegression(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`{}`),
	}, 0)
	time.Sleep(time.Microsecond)
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`{}`),
	}, 0)
	// Get the two tuple cursors via Subscribe (one at a time, so each
	// `next` reflects the per-message cursor).
	msgs1, cur1, err := s.ChannelSubscribe(ctx, "", "ch", store.MemoryScopeAgent, "x", "", 1)
	if err != nil || len(msgs1) != 1 {
		t.Fatalf("page1: %v / %d", err, len(msgs1))
	}
	msgs2, cur2, err := s.ChannelSubscribe(ctx, "", "ch", store.MemoryScopeAgent, "x", cur1, 1)
	if err != nil || len(msgs2) != 1 {
		t.Fatalf("page2: %v / %d", err, len(msgs2))
	}
	if err := s.ChannelAck(ctx, "", "ch", store.MemoryScopeAgent, "x", cur2); err != nil {
		t.Fatal(err)
	}
	// Trying to commit cur1 (older) must fail with ErrChannelCursorRegression.
	err = s.ChannelAck(ctx, "", "ch", store.MemoryScopeAgent, "x", cur1)
	if !errors.Is(err, store.ErrChannelCursorRegression) {
		t.Errorf("got %v, want ErrChannelCursorRegression", err)
	}
}

// testChannelListCursorsForScope pins the v0.9.x introspection contract:
// the method returns every cursor row matching (scope, scope_id),
// ordered by channel ASC, and rows for a different scope_id MUST NOT
// leak.
func testChannelListCursorsForScope(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Seed two distinct (scope, scope_id) tuples with cursors on two
	// channels each. Then verify per-tuple isolation + ordering.
	for _, ch := range []string{"channel-a", "channel-b"} {
		_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
			Channel: ch, Scope: store.MemoryScopeAgent, ScopeID: "alice",
			Payload: json.RawMessage(`{}`),
		}, 0)
		time.Sleep(time.Microsecond)
		_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
			Channel: ch, Scope: store.MemoryScopeAgent, ScopeID: "bob",
			Payload: json.RawMessage(`{}`),
		}, 0)
	}
	// Alice acks both channels; bob acks only channel-a.
	for _, ch := range []string{"channel-a", "channel-b"} {
		_, next, _ := s.ChannelSubscribe(ctx, "", ch, store.MemoryScopeAgent, "alice", "", 1)
		if next != "" {
			_ = s.ChannelAck(ctx, "", ch, store.MemoryScopeAgent, "alice", next)
		}
	}
	_, next, _ := s.ChannelSubscribe(ctx, "", "channel-a", store.MemoryScopeAgent, "bob", "", 1)
	if next != "" {
		_ = s.ChannelAck(ctx, "", "channel-a", store.MemoryScopeAgent, "bob", next)
	}

	// Alice's view: two rows, ordered ASC.
	aliceRows, err := s.ChannelListCursorsForScope(ctx, "", store.MemoryScopeAgent, "alice")
	if err != nil {
		t.Fatalf("alice list: %v", err)
	}
	if len(aliceRows) != 2 {
		t.Fatalf("alice rows = %d, want 2: %+v", len(aliceRows), aliceRows)
	}
	if aliceRows[0].Channel != "channel-a" || aliceRows[1].Channel != "channel-b" {
		t.Errorf("alice ordering wrong: %+v", aliceRows)
	}
	for _, r := range aliceRows {
		if r.ScopeID != "alice" || r.Scope != store.MemoryScopeAgent {
			t.Errorf("alice row has wrong scope/scope_id: %+v", r)
		}
		if r.Cursor == "" {
			t.Errorf("alice row %q has empty cursor", r.Channel)
		}
		if r.UpdatedAt.IsZero() {
			t.Errorf("alice row %q has zero UpdatedAt", r.Channel)
		}
	}

	// Bob's view: one row (channel-a only).
	bobRows, err := s.ChannelListCursorsForScope(ctx, "", store.MemoryScopeAgent, "bob")
	if err != nil {
		t.Fatalf("bob list: %v", err)
	}
	if len(bobRows) != 1 || bobRows[0].Channel != "channel-a" {
		t.Errorf("bob rows = %+v, want one channel-a row", bobRows)
	}

	// Mismatched scope: scope=user, scope_id=alice. No rows.
	userRows, err := s.ChannelListCursorsForScope(ctx, "", store.MemoryScopeUser, "alice")
	if err != nil {
		t.Fatalf("user-scope list: %v", err)
	}
	if len(userRows) != 0 {
		t.Errorf("scope=user/alice rows = %+v, want 0 (must not leak agent-scope rows)", userRows)
	}
}

func testChannelTTLFilteredAtRead(t *testing.T, s store.Store) {
	ctx := context.Background()
	now := time.Now()
	// Publish a row with an already-expired TTL by setting ExpiresAt
	// in the past. The store should not return it on subscribe, even
	// without invoking the sweeper.
	_, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload:   json.RawMessage(`{"stale":true}`),
		ExpiresAt: now.Add(-time.Hour),
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// And one live row.
	_, _, err = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload:   json.RawMessage(`{"live":true}`),
		ExpiresAt: now.Add(time.Hour),
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	msgs, _, err := s.ChannelSubscribe(ctx, "", "ch", store.MemoryScopeAgent, "x", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d msgs, want 1 (the expired one must be filtered at read)", len(msgs))
	}
	if !jsonEqual(msgs[0].Payload, `{"live":true}`) {
		t.Errorf("got payload %s; want only the live row", msgs[0].Payload)
	}
}

func testChannelSweepReapsExpired(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
			Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
			Payload:   json.RawMessage(`{}`),
			ExpiresAt: time.Now().Add(-time.Hour),
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.ChannelSweepExpired(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Errorf("sweep returned %d, want 3", n)
	}
	// A second sweep should be a no-op.
	if n2, _ := s.ChannelSweepExpired(ctx); n2 != 0 {
		t.Errorf("second sweep returned %d, want 0", n2)
	}
}

func testChannelMaxMessagesTrimsOldest(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Cap of 3, publish 5 — the 2 oldest get trimmed. Each publish
	// after the 3rd should report dropped >= 1.
	var droppedTotal int
	for i := 0; i < 5; i++ {
		_, dropped, err := s.ChannelPublish(ctx, store.ChannelMessage{
			Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
			Payload: json.RawMessage(`{"i":` + strconv.Itoa(i) + `}`),
		}, 3)
		if err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
		droppedTotal += dropped
		time.Sleep(time.Microsecond)
	}
	if droppedTotal != 2 {
		t.Errorf("total trimmed = %d, want 2", droppedTotal)
	}
	msgs, _, _ := s.ChannelSubscribe(ctx, "", "ch", store.MemoryScopeAgent, "x", "", 10)
	if len(msgs) != 3 {
		t.Errorf("post-trim msgs = %d, want 3 (the cap)", len(msgs))
	}
}

func testChannelScopeIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Same channel name, different (scope, scope_id). Each subscriber
	// sees only its own slice.
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "shared", Scope: store.MemoryScopeAgent, ScopeID: "agent-a",
		Payload: json.RawMessage(`{"from":"a"}`),
	}, 0)
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "shared", Scope: store.MemoryScopeAgent, ScopeID: "agent-b",
		Payload: json.RawMessage(`{"from":"b"}`),
	}, 0)
	msgs, _, _ := s.ChannelSubscribe(ctx, "", "shared", store.MemoryScopeAgent, "agent-a", "", 10)
	if len(msgs) != 1 || !jsonEqual(msgs[0].Payload, `{"from":"a"}`) {
		t.Errorf("agent-a sees: %+v, want only its own message", msgs)
	}
	msgs, _, _ = s.ChannelSubscribe(ctx, "", "shared", store.MemoryScopeAgent, "agent-b", "", 10)
	if len(msgs) != 1 || !jsonEqual(msgs[0].Payload, `{"from":"b"}`) {
		t.Errorf("agent-b sees: %+v, want only its own message", msgs)
	}
}

// testChannelTenantIsolation pins the tenant axis (migration 0066): two
// tenants using the SAME (channel, scope, scope_id) never see each other's
// messages or cursors, the runtime def table is keyed per tenant, deleting
// one tenant's channel leaves another tenant's same-named channel intact,
// and the `global` scope stays a single cross-tenant keyspace. Fails on the
// pre-0066 tenant-blind store (every read would leak across tenants).
func testChannelTenantIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()

	// ---- message-plane isolation: same (channel, scope, scope_id), two tenants
	if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "t-iso", TenantID: "t1", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`{"t":"1"}`),
	}, 0); err != nil {
		t.Fatalf("publish t1: %v", err)
	}
	if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "t-iso", TenantID: "t2", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`{"t":"2"}`),
	}, 0); err != nil {
		t.Fatalf("publish t2: %v", err)
	}
	m1, _, _ := s.ChannelSubscribe(ctx, "t1", "t-iso", store.MemoryScopeAgent, "x", "", 10)
	if len(m1) != 1 || !jsonEqual(m1[0].Payload, `{"t":"1"}`) {
		t.Errorf("t1 sees %+v, want only its own message (no cross-tenant leak)", m1)
	}
	m2, next2, _ := s.ChannelSubscribe(ctx, "t2", "t-iso", store.MemoryScopeAgent, "x", "", 10)
	if len(m2) != 1 || !jsonEqual(m2[0].Payload, `{"t":"2"}`) {
		t.Errorf("t2 sees %+v, want only its own message (no cross-tenant leak)", m2)
	}

	// ---- cursor-plane isolation: t2 acks; t1's committed cursor is untouched
	if err := s.ChannelAck(ctx, "t2", "t-iso", store.MemoryScopeAgent, "x", next2); err != nil {
		t.Fatalf("ack t2: %v", err)
	}
	c1, _ := s.ChannelCommittedCursor(ctx, "t1", "t-iso", store.MemoryScopeAgent, "x")
	if c1 != "" {
		t.Errorf("t1 committed cursor = %q after t2 ack, want empty (cursors are per-tenant)", c1)
	}

	// ---- def-plane isolation: both tenants own a same-named channel independently
	if err := s.ChannelsCreate(ctx, store.ChannelRow{Name: "dup", TenantID: "t1", Scope: "agent", Semantic: "queue"}); err != nil {
		t.Fatalf("create dup t1: %v", err)
	}
	if err := s.ChannelsCreate(ctx, store.ChannelRow{Name: "dup", TenantID: "t2", Scope: "user", Semantic: "queue"}); err != nil {
		t.Fatalf("create dup t2 (same name, different tenant must be allowed): %v", err)
	}
	var nf *store.ErrNotFound
	if _, err := s.ChannelGet(ctx, "t3", "dup"); !errors.As(err, &nf) {
		t.Errorf("ChannelGet(t3,dup) err = %v, want *store.ErrNotFound (cross-tenant def must be invisible)", err)
	}
	rowT1, err := s.ChannelGet(ctx, "t1", "dup")
	if err != nil || rowT1.Scope != "agent" {
		t.Errorf("ChannelGet(t1,dup) = %+v err=%v, want t1's own row (scope=agent)", rowT1, err)
	}

	// ---- delete-cascade isolation: deleting t1's channel keeps t2's messages
	if err := s.ChannelsCreate(ctx, store.ChannelRow{Name: "del", TenantID: "t1", Scope: "agent", Semantic: "queue"}); err != nil {
		t.Fatalf("create del t1: %v", err)
	}
	if err := s.ChannelsCreate(ctx, store.ChannelRow{Name: "del", TenantID: "t2", Scope: "agent", Semantic: "queue"}); err != nil {
		t.Fatalf("create del t2: %v", err)
	}
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{Channel: "del", TenantID: "t1", Scope: store.MemoryScopeAgent, ScopeID: "y", Payload: json.RawMessage(`{}`)}, 0)
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{Channel: "del", TenantID: "t2", Scope: store.MemoryScopeAgent, ScopeID: "y", Payload: json.RawMessage(`{}`)}, 0)
	if err := s.ChannelsDelete(ctx, "t1", "del"); err != nil {
		t.Fatalf("delete del t1: %v", err)
	}
	survivors, _, _ := s.ChannelSubscribe(ctx, "t2", "del", store.MemoryScopeAgent, "y", "", 10)
	if len(survivors) != 1 {
		t.Errorf("t2 del messages after t1 delete = %d, want 1 (cascade must be tenant-scoped)", len(survivors))
	}
}

// testChannelGlobalFallbackCursorKeepsTenantsOwnMessages pins what the
// operator-layer cursor governs for a tenant that has never acked a global
// channel: the operator layer's rows only. The operator's subscribers advance
// that cursor over their own layer; the tenant's own messages behind it were
// never read by anyone, and a tenant resuming from it reads its own layer from
// the start. Its first ack is checked against its own cursor alone.
func testChannelGlobalFallbackCursorKeepsTenantsOwnMessages(t *testing.T, s store.Store) {
	ctx := context.Background()
	g := store.MemoryScopeGlobal
	pub := func(tenant, body string) {
		t.Helper()
		if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{Channel: "alerts", TenantID: tenant, Scope: g, Payload: json.RawMessage(body)}, 0); err != nil {
			t.Fatalf("publish %q: %v", tenant, err)
		}
		time.Sleep(2 * time.Millisecond) // distinct visible_at, so the merge order is the publish order
	}
	bodies := func(msgs []store.ChannelMessage) string {
		var b []string
		for _, m := range msgs {
			var c bytes.Buffer // a JSONB backend re-spaces the payload
			_ = json.Compact(&c, m.Payload)
			b = append(b, c.String()+"@"+m.TenantID)
		}
		return strings.Join(b, " ")
	}
	committed := func(tenant string) string {
		t.Helper()
		c, err := s.ChannelCommittedCursor(ctx, tenant, "alerts", g, "")
		if err != nil {
			t.Fatalf("committed cursor %q: %v", tenant, err)
		}
		return c
	}

	pub("acme", `"a1"`)
	pub("globex", `"g1"`)
	pub("hooli", `"h1"`)
	pub("hooli", `"h2"`)
	pub("", `"o1"`)
	// An operator-layer subscriber reads and acks through o1.
	opMsgs, opNext, err := s.ChannelSubscribe(ctx, "", "alerts", g, "", "", 10)
	if err != nil || bodies(opMsgs) != `"o1"@` {
		t.Fatalf("operator read = %s (err %v), want o1 only", bodies(opMsgs), err)
	}
	if err := s.ChannelAck(ctx, "", "alerts", g, "", opNext); err != nil {
		t.Fatalf("operator ack: %v", err)
	}
	pub("", `"o2"`)

	// acme has no cursor of its own: it resumes from the operator's, which
	// still skips o1 but no longer skips a1.
	from := committed("acme")
	if from != opNext {
		t.Fatalf("acme resumes from %q, want the operator's %q", from, opNext)
	}
	got, next, err := s.ChannelSubscribe(ctx, "acme", "alerts", g, "", from, 10)
	if err != nil || bodies(got) != `"a1"@acme "o2"@` {
		t.Fatalf("acme first read = %s (err %v), want its own a1 and the operator's o2", bodies(got), err)
	}
	if peek, _ := s.ChannelPeek(ctx, "acme", "alerts", g, "", from, 10); bodies(peek) != bodies(got) {
		t.Errorf("acme peek from the fallback = %s, want the subscribe's %s", bodies(peek), bodies(got))
	}
	if err := s.ChannelAck(ctx, "acme", "alerts", g, "", next); err != nil {
		t.Fatalf("acme ack: %v", err)
	}
	if c := committed("acme"); c != next {
		t.Errorf("acme cursor = %q, want its own %q", c, next)
	}
	if c := committed(""); c != opNext {
		t.Errorf("acme's ack moved the operator cursor to %q", c)
	}
	// With a cursor of its own, acme's reads are the plain merged stream.
	pub("acme", `"a2"`)
	if got, _, _ := s.ChannelSubscribe(ctx, "acme", "alerts", g, "", committed("acme"), 10); bodies(got) != `"a2"@acme` {
		t.Errorf("acme read from its own cursor = %s, want a2 only", bodies(got))
	}

	// globex's first read stops on its own message, before the operator's
	// cursor. That ack is not a regression: globex's own cursor is its only
	// bound. Its next read then includes o1, which globex has never received.
	got, next, _ = s.ChannelSubscribe(ctx, "globex", "alerts", g, "", committed("globex"), 1)
	if bodies(got) != `"g1"@globex` {
		t.Fatalf("globex first read = %s, want g1", bodies(got))
	}
	if err := s.ChannelAck(ctx, "globex", "alerts", g, "", next); err != nil {
		t.Fatalf("globex ack of its own g1 before the operator cursor: %v", err)
	}
	if got, _, _ := s.ChannelSubscribe(ctx, "globex", "alerts", g, "", committed("globex"), 10); bodies(got) != `"o1"@ "o2"@` {
		t.Errorf("globex read from its own cursor = %s, want o1 o2", bodies(got))
	}

	// hooli pages without acking. A cursor naming its own message is a
	// position in its own layer, so the next page moves on from it.
	page, pnext, _ := s.ChannelSubscribe(ctx, "hooli", "alerts", g, "", committed("hooli"), 1)
	if bodies(page) != `"h1"@hooli` {
		t.Fatalf("hooli page 1 = %s, want h1", bodies(page))
	}
	if page, _, _ = s.ChannelSubscribe(ctx, "hooli", "alerts", g, "", pnext, 1); bodies(page) != `"h2"@hooli` {
		t.Errorf("hooli page 2 = %s, want h2", bodies(page))
	}
	// A replay from the oldest message still covers both layers in full.
	all, _ := s.ChannelPeek(ctx, "hooli", "alerts", g, "", "cur_0", 10)
	if bodies(all) != `"h1"@hooli "h2"@hooli "o1"@ "o2"@` {
		t.Fatalf("hooli replay = %s, want h1 h2 o1 o2", bodies(all))
	}
	// A cursor past the operator's is a position the tenant read to, in
	// both layers: nothing before it comes back.
	if rest, _ := s.ChannelPeek(ctx, "hooli", "alerts", g, "", store.EncodeChannelCursor(all[3].VisibleAt, all[3].ID), 10); len(rest) != 0 {
		t.Errorf("hooli read past o2 = %s, want nothing", bodies(rest))
	}
}

// testChannelGlobalTenantLayers pins how a global channel is split: each
// tenant writes into its own layer, the operator (tenant "") into a shared
// one, and a tenant reads its own layer merged with the operator's — never
// another tenant's. Cursors are per tenant, falling back to the shared cursor
// every tenant used before the split.
func testChannelGlobalTenantLayers(t *testing.T, s store.Store) {
	ctx := context.Background()
	g := store.MemoryScopeGlobal
	pub := func(tenant, body string) {
		t.Helper()
		if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{Channel: "g", TenantID: tenant, Scope: g, Payload: json.RawMessage(body)}, 0); err != nil {
			t.Fatalf("publish %q: %v", tenant, err)
		}
		time.Sleep(2 * time.Millisecond) // distinct visible_at, so the merge order is the publish order
	}
	bodies := func(msgs []store.ChannelMessage) string {
		var b []string
		for _, m := range msgs {
			var c bytes.Buffer // a JSONB backend re-spaces the payload
			_ = json.Compact(&c, m.Payload)
			b = append(b, c.String()+"@"+m.TenantID)
		}
		return strings.Join(b, " ")
	}
	pub("", `{"n":1}`)
	pub("t1", `{"n":2}`)
	pub("t2", `{"n":3}`)
	pub("", `{"n":4}`)

	for reader, want := range map[string]string{
		"t1": `{"n":1}@ {"n":2}@t1 {"n":4}@`,
		"t2": `{"n":1}@ {"n":3}@t2 {"n":4}@`,
		"":   `{"n":1}@ {"n":4}@`,
	} {
		got, err := s.ChannelPeek(ctx, reader, "g", g, "", "", 10)
		if err != nil || bodies(got) != want {
			t.Errorf("reader %q sees %s (err %v), want %s", reader, bodies(got), err, want)
		}
	}

	// One cursor walks the merged stream.
	first, next, _ := s.ChannelSubscribe(ctx, "t1", "g", g, "", "", 2)
	rest, _, _ := s.ChannelSubscribe(ctx, "t1", "g", g, "", next, 10)
	if bodies(first)+" "+bodies(rest) != `{"n":1}@ {"n":2}@t1 {"n":4}@` {
		t.Errorf("paged merge = %s | %s", bodies(first), bodies(rest))
	}

	// Cursors: the shared cursor from before the split is a fallback; an ack
	// is the tenant's own and moves no one else's.
	if err := s.ChannelAck(ctx, "", "g", g, "", next); err != nil {
		t.Fatalf("operator ack: %v", err)
	}
	if c, _ := s.ChannelCommittedCursor(ctx, "t2", "g", g, ""); c != next {
		t.Errorf("t2 with no cursor of its own reads %q, want the shared %q", c, next)
	}
	_, last, _ := s.ChannelSubscribe(ctx, "t2", "g", g, "", "", 10)
	if err := s.ChannelAck(ctx, "t2", "g", g, "", last); err != nil {
		t.Fatalf("t2 ack: %v", err)
	}
	if c, _ := s.ChannelCommittedCursor(ctx, "t2", "g", g, ""); c != last {
		t.Errorf("t2 cursor = %q, want its own %q", c, last)
	}
	if c, _ := s.ChannelCommittedCursor(ctx, "", "g", g, ""); c != next {
		t.Errorf("t2's ack moved the shared cursor to %q", c)
	}
	if cs, _ := s.ChannelListCursorsForScope(ctx, "t2", g, ""); len(cs) != 1 || cs[0].Cursor != last {
		t.Errorf("t2's cursors = %+v, want its own only", cs)
	}

	// Purging one tenant's global layer leaves its same-named channel of
	// another scope.
	if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{Channel: "g", TenantID: "t1", Scope: store.MemoryScopeAgent, ScopeID: "a", Payload: json.RawMessage(`{}`)}, 0); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ChannelPurge(ctx, "t1", "g", g); err != nil || n != 1 {
		t.Errorf("purge t1's global layer = %d (err %v), want 1", n, err)
	}
	if left, _ := s.ChannelPeek(ctx, "t1", "g", store.MemoryScopeAgent, "a", "", 10); len(left) != 1 {
		t.Errorf("t1's agent-scope g = %d, want it kept", len(left))
	}

	// Deleting the global channel takes every tenant's layer of it, and no
	// tenant's own channel of another scope.
	if err := s.ChannelsCreate(ctx, store.ChannelRow{Name: "g", TenantID: "", Scope: "global", Semantic: "queue"}); err != nil {
		t.Fatal(err)
	}
	pub("t1", `{"n":5}`)
	if err := s.ChannelsDelete(ctx, "", "g"); err != nil {
		t.Fatal(err)
	}
	for _, reader := range []string{"", "t1", "t2"} {
		if left, _ := s.ChannelPeek(ctx, reader, "g", g, "", "", 10); len(left) != 0 {
			t.Errorf("reader %q still sees %s after the delete", reader, bodies(left))
		}
	}
	if left, _ := s.ChannelPeek(ctx, "t1", "g", store.MemoryScopeAgent, "a", "", 10); len(left) != 1 {
		t.Errorf("deleting the global channel took t1's agent-scope g")
	}
}

// testChannelsDeleteSparesTenantsOwnSameNamedChannel pins which layers a
// channel's delete takes. Channels are per (tenant, name), so two tenants may
// each own a global "jobs", and a tenant's non-global "jobs" can still hold
// global-scope rows (a wire publish names its scope). Deleting a tenant's
// channel takes that tenant's rows only. Deleting the operator's global
// channel takes the operator layer and the layer of every tenant with no
// "jobs" of its own — and spares a tenant that has one. Messages, cursors and
// hook progress alike.
func testChannelsDeleteSparesTenantsOwnSameNamedChannel(t *testing.T, s store.Store) {
	ctx := context.Background()
	const ch = "jobs"
	g := store.MemoryScopeGlobal
	// "" is the operator; acme and globex own a global jobs, hooli a
	// tenant-scope one; initech has none.
	for tenant, scope := range map[string]string{"": "global", "acme": "global", "globex": "global", "hooli": "tenant"} {
		if err := s.ChannelsCreate(ctx, store.ChannelRow{Name: ch, TenantID: tenant, Scope: scope, Semantic: "queue", CreatedAt: time.Now()}); err != nil {
			t.Fatalf("create %q: %v", tenant, err)
		}
	}
	// The operator publishes first, so each tenant's cursor (the end of its
	// own layer merged with the operator's) is its own message's and differs
	// from the operator's: a lost cursor shows as a different committed one.
	layers := []string{"", "acme", "globex", "hooli", "initech"}
	for _, tenant := range layers {
		if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{Channel: ch, TenantID: tenant, Scope: g, Payload: json.RawMessage(`{}`)}, 0); err != nil {
			t.Fatalf("publish %q: %v", tenant, err)
		}
		if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{Channel: ch, TenantID: tenant, Scope: g, Payload: json.RawMessage(`{}`), VisibleAt: store.ChannelHookHeldVisibleAt()}, 0); err != nil {
			t.Fatalf("publish awaiting hook %q: %v", tenant, err)
		}
		time.Sleep(2 * time.Millisecond) // distinct visible_at per layer
	}
	cursor := map[string]string{}
	for _, tenant := range layers {
		_, next, err := s.ChannelSubscribe(ctx, tenant, ch, g, "", "", 10)
		if err != nil {
			t.Fatalf("subscribe %q: %v", tenant, err)
		}
		if err := s.ChannelAck(ctx, tenant, ch, g, "", next); err != nil {
			t.Fatalf("ack %q: %v", tenant, err)
		}
		cursor[tenant] = next
	}
	now := time.Now()
	work, err := s.ChannelHookClaim(ctx, "w", now, now.Add(time.Hour), 100)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	claims := map[string]store.ChannelHookWork{}
	for _, w := range work {
		if w.Message.Channel == ch {
			claims[w.Message.TenantID] = w
		}
	}
	if len(claims) != len(layers) {
		t.Fatalf("claimed %d layer(s) of %s, want %d", len(claims), ch, len(layers))
	}

	// intact reports what is left of one tenant's layer: its own delivered
	// message, its own cursor, and its hook progress.
	intact := func(tenant string) (msgs int, ownCursor, progress bool) {
		t.Helper()
		got, err := s.ChannelPeek(ctx, tenant, ch, g, "", "", 10)
		if err != nil {
			t.Fatalf("peek %q: %v", tenant, err)
		}
		for _, m := range got {
			if m.TenantID == tenant {
				msgs++
			}
		}
		c, err := s.ChannelCommittedCursor(ctx, tenant, ch, g, "")
		if err != nil {
			t.Fatalf("cursor %q: %v", tenant, err)
		}
		ownCursor = c == cursor[tenant]
		w := claims[tenant]
		key := store.ChannelMessageKey{TenantID: w.Message.TenantID, Channel: ch, Scope: w.Message.Scope, ScopeID: w.Message.ScopeID, ID: w.Message.ID}
		progress, err = s.ChannelHookRenew(ctx, key, w.Lease, now.Add(time.Hour))
		if err != nil {
			t.Fatalf("renew %q: %v", tenant, err)
		}
		return msgs, ownCursor, progress
	}
	check := func(step string, wantGone map[string]bool) {
		t.Helper()
		for _, tenant := range layers {
			msgs, ownCursor, progress := intact(tenant)
			if wantGone[tenant] {
				if msgs != 0 || ownCursor || progress {
					t.Errorf("%s: %q's layer kept messages=%d cursor=%v progress=%v, want it gone", step, tenant, msgs, ownCursor, progress)
				}
				continue
			}
			if msgs != 1 || !ownCursor || !progress {
				t.Errorf("%s: %q's layer has messages=%d cursor=%v progress=%v, want it untouched", step, tenant, msgs, ownCursor, progress)
			}
		}
	}

	if err := s.ChannelsDelete(ctx, "acme", ch); err != nil {
		t.Fatalf("delete acme's: %v", err)
	}
	check("acme deletes its jobs", map[string]bool{"acme": true})

	if err := s.ChannelsDelete(ctx, store.ChannelOperatorTenant, ch); err != nil {
		t.Fatalf("delete the operator's: %v", err)
	}
	// acme's own row is gone, so the operator's channel now owns its (empty)
	// layer; initech never had one. globex and hooli keep theirs.
	check("the operator deletes its jobs", map[string]bool{"acme": true, "": true, "initech": true})
	for _, tenant := range []string{"globex", "hooli"} {
		if _, err := s.ChannelGet(ctx, tenant, ch); err != nil {
			t.Errorf("%q's jobs definition: %v", tenant, err)
		}
	}
}

// testChannelPurge pins the ChannelPurge contract: it drains every buffered
// message for a channel name and returns the count, is idempotent on an
// empty/unknown channel (0, nil — NOT ErrNotFound), and leaves the channel
// usable for new publishes (it drains the queue, it does not tear the
// channel down).
func testChannelPurge(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
			Channel: "purge-ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
			Payload: json.RawMessage(`{"i":` + strconv.Itoa(i) + `}`),
		}, 0); err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
	}

	n, err := s.ChannelPurge(ctx, "", "purge-ch", "")
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if n != 3 {
		t.Errorf("purge returned %d, want 3", n)
	}
	if msgs, _, _ := s.ChannelSubscribe(ctx, "", "purge-ch", store.MemoryScopeAgent, "x", "", 10); len(msgs) != 0 {
		t.Errorf("post-purge msgs = %d, want 0 (queue drained)", len(msgs))
	}

	// Idempotent on an already-empty channel.
	n2, err := s.ChannelPurge(ctx, "", "purge-ch", "")
	if err != nil {
		t.Fatalf("purge empty: %v", err)
	}
	if n2 != 0 {
		t.Errorf("purge empty returned %d, want 0", n2)
	}
	// Idempotent on a never-seen channel (existence is the caller's concern).
	if n3, err := s.ChannelPurge(ctx, "", "never-existed", ""); err != nil || n3 != 0 {
		t.Errorf("purge unknown channel = (%d, %v), want (0, nil)", n3, err)
	}

	// The channel still accepts new messages — purge drained, didn't delete.
	if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "purge-ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`{"i":99}`),
	}, 0); err != nil {
		t.Fatalf("publish after purge: %v", err)
	}
	if msgs, _, _ := s.ChannelSubscribe(ctx, "", "purge-ch", store.MemoryScopeAgent, "x", "", 10); len(msgs) != 1 {
		t.Errorf("post-purge-republish msgs = %d, want 1", len(msgs))
	}
}

func testChannelPeekDoesNotConsume(t *testing.T, s store.Store) {
	ctx := context.Background()
	id, _, _ := s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`{}`),
	}, 0)
	// Peek does not modify the committed cursor.
	if msgs, err := s.ChannelPeek(ctx, "", "ch", store.MemoryScopeAgent, "x", "", 10); err != nil || len(msgs) != 1 || msgs[0].ID != id {
		t.Fatalf("peek: msgs=%+v err=%v want one msg with id %q", msgs, err, id)
	}
	committed, err := s.ChannelCommittedCursor(ctx, "", "ch", store.MemoryScopeAgent, "x")
	if err != nil {
		t.Fatal(err)
	}
	if committed != "" {
		t.Errorf("peek advanced committed cursor to %q (must stay empty)", committed)
	}
}

func testChannelStatsAggregatesNonExpired(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Publish 3 to "alpha", 1 to "beta".
	for i := 0; i < 3; i++ {
		_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
			Channel: "alpha", Scope: store.MemoryScopeAgent, ScopeID: "x",
			Payload: json.RawMessage(`{}`),
		}, 0)
		time.Sleep(time.Millisecond)
	}
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "beta", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`{}`),
	}, 0)

	stats, err := s.ChannelStats(ctx)
	if err != nil {
		t.Fatalf("ChannelStats: %v", err)
	}
	byName := map[string]store.ChannelStats{}
	for _, st := range stats {
		byName[st.Channel] = st
	}
	if byName["alpha"].MessageCount != 3 {
		t.Errorf("alpha count = %d, want 3", byName["alpha"].MessageCount)
	}
	if byName["beta"].MessageCount != 1 {
		t.Errorf("beta count = %d, want 1", byName["beta"].MessageCount)
	}
	if byName["alpha"].OldestVisibleAt.After(byName["alpha"].NewestVisibleAt) {
		t.Errorf("alpha oldest %v after newest %v", byName["alpha"].OldestVisibleAt, byName["alpha"].NewestVisibleAt)
	}
	if byName["alpha"].OldestVisibleAt.IsZero() {
		t.Error("alpha oldest_visible_at should be set")
	}
}

func testChannelStatsEmptyOnNoMessages(t *testing.T, s store.Store) {
	ctx := context.Background()
	stats, err := s.ChannelStats(ctx)
	if err != nil {
		t.Fatalf("ChannelStats: %v", err)
	}
	if len(stats) != 0 {
		t.Errorf("expected empty stats, got %d rows: %+v", len(stats), stats)
	}
}

// testChannelsCreateConflictsOnTenantAndName pins what a snapshot restore of
// channel definitions relies on: a create keeps the created_at it is given,
// and a create on a (tenant_id, name) already defined returns *ErrConflict
// and leaves the stored definition as it was — a restore never overwrites a
// live channel.
func testChannelsCreateConflictsOnTenantAndName(t *testing.T, s store.Store) {
	ctx := context.Background()
	created := time.Unix(1_700_000_000, 123_456_000).UTC() // microseconds: Postgres precision
	if err := s.ChannelsCreate(ctx, store.ChannelRow{
		Name: "cc-live", TenantID: "t1", Scope: "user", Semantic: "queue", MaxMessages: 99, CreatedAt: created,
	}); err != nil {
		t.Fatalf("ChannelsCreate: %v", err)
	}
	got, err := s.ChannelGet(ctx, "t1", "cc-live")
	if err != nil {
		t.Fatal(err)
	}
	if !got.CreatedAt.Equal(created) {
		t.Errorf("created_at = %v, want the given %v", got.CreatedAt, created)
	}

	err = s.ChannelsCreate(ctx, store.ChannelRow{
		Name: "cc-live", TenantID: "t1", Scope: "user", Semantic: "queue", MaxMessages: 7, Hold: true,
	})
	var conflict *store.ErrConflict
	if !errors.As(err, &conflict) {
		t.Fatalf("second create on (t1, cc-live): err = %v (%T), want *store.ErrConflict", err, err)
	}
	got, err = s.ChannelGet(ctx, "t1", "cc-live")
	if err != nil {
		t.Fatal(err)
	}
	if got.MaxMessages != 99 || got.Hold || !got.CreatedAt.Equal(created) {
		t.Errorf("stored definition after a conflicting create = %+v, want it unchanged", got)
	}
}

// testChannelGetPointLookup pins exp7 I5's new ChannelGet: an existing
// runtime-declared channel resolves by name with its persisted fields; a
// missing name returns a typed *store.ErrNotFound (so the connector can
// distinguish "not declared" from a real store fault).
func testChannelGetPointLookup(t *testing.T, s store.Store) {
	ctx := context.Background()
	if err := s.ChannelsCreate(ctx, store.ChannelRow{
		Name: "cg-point", Description: "d", Scope: "global", Semantic: "queue",
		DefaultTTL: 90, MaxMessages: 11, Publisher: "system", Period: "1m",
	}); err != nil {
		t.Fatalf("ChannelsCreate: %v", err)
	}

	got, err := s.ChannelGet(ctx, "", "cg-point")
	if err != nil {
		t.Fatalf("ChannelGet(existing): %v", err)
	}
	if got.Name != "cg-point" || got.MaxMessages != 11 || got.DefaultTTL != 90 ||
		got.Scope != "global" || got.Semantic != "queue" || got.Publisher != "system" || got.Period != "1m" {
		t.Errorf("ChannelGet round-trip mismatch: %+v", got)
	}

	_, err = s.ChannelGet(ctx, "", "cg-absent")
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("ChannelGet(missing): got %v (%T), want *store.ErrNotFound", err, err)
	}
}

// testChannelHoldRoundTripsOnTheDefinition pins hold as a persisted channel
// attribute: settable at create, readable back, and patchable both ways. A
// definition field that does not survive the round-trip is a setting the
// operator believes they made.
func testChannelHoldRoundTripsOnTheDefinition(t *testing.T, s store.Store) {
	ctx := context.Background()
	if err := s.ChannelsCreate(ctx, store.ChannelRow{
		Name: "ch-hold", Scope: "global", Semantic: "queue", Hold: true,
	}); err != nil {
		t.Fatalf("ChannelsCreate: %v", err)
	}
	got, err := s.ChannelGet(ctx, "", "ch-hold")
	if err != nil {
		t.Fatalf("ChannelGet: %v", err)
	}
	if !got.Hold {
		t.Errorf("hold did not survive create: %+v", got)
	}
	rows, err := s.ChannelsList(ctx)
	if err != nil {
		t.Fatalf("ChannelsList: %v", err)
	}
	var listed bool
	for _, r := range rows {
		if r.Name == "ch-hold" {
			listed = r.Hold
		}
	}
	if !listed {
		t.Errorf("hold missing from the listing")
	}

	off := false
	if err := s.ChannelsUpdate(ctx, "", "ch-hold", store.ChannelPatch{Hold: &off}); err != nil {
		t.Fatalf("ChannelsUpdate(hold=false): %v", err)
	}
	got, err = s.ChannelGet(ctx, "", "ch-hold")
	if err != nil {
		t.Fatalf("ChannelGet after patch: %v", err)
	}
	if got.Hold {
		t.Errorf("patch did not clear hold: %+v", got)
	}
	// A patch that does not mention hold must leave it alone (the nil-means-
	// unchanged contract every other field on ChannelPatch keeps).
	on := true
	if err := s.ChannelsUpdate(ctx, "", "ch-hold", store.ChannelPatch{Hold: &on}); err != nil {
		t.Fatalf("ChannelsUpdate(hold=true): %v", err)
	}
	desc := "unrelated"
	if err := s.ChannelsUpdate(ctx, "", "ch-hold", store.ChannelPatch{Description: &desc}); err != nil {
		t.Fatalf("ChannelsUpdate(description): %v", err)
	}
	got, _ = s.ChannelGet(ctx, "", "ch-hold")
	if !got.Hold {
		t.Errorf("an unrelated patch cleared hold: %+v", got)
	}
}

// testChannelReleaseHandsOverOldestFirst pins the release contract: a message
// stored at the reserved held instant is invisible to a read, becomes visible
// in publish order as it is released, and the report says how many are left.
func testChannelReleaseHandsOverOldestFirst(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, body := range []string{`"A"`, `"B"`, `"C"`} {
		if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
			Channel: "ch-rel", Scope: store.MemoryScopeAgent, ScopeID: "x",
			Payload:   json.RawMessage(body),
			VisibleAt: store.ChannelHeldVisibleAt(),
		}, 0); err != nil {
			t.Fatalf("publish held: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	msgs, _, err := s.ChannelSubscribe(ctx, "", "ch-rel", store.MemoryScopeAgent, "x", "", 10)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("held messages delivered: got %d, want 0", len(msgs))
	}

	released, stillHeld, err := s.ChannelRelease(ctx, "", "ch-rel", store.MemoryScopeAgent, "x", 2)
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if len(released) != 2 {
		t.Fatalf("released %d, want 2", len(released))
	}
	if stillHeld != 1 {
		t.Errorf("still held = %d, want 1", stillHeld)
	}
	msgs, _, err = s.ChannelSubscribe(ctx, "", "ch-rel", store.MemoryScopeAgent, "x", "", 10)
	if err != nil {
		t.Fatalf("subscribe after release: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("after releasing 2, delivered %d", len(msgs))
	}
	if string(msgs[0].Payload) != `"A"` || string(msgs[1].Payload) != `"B"` {
		t.Errorf("released out of publish order: %s, %s", msgs[0].Payload, msgs[1].Payload)
	}

	// Releasing more than remain releases what there is.
	released, stillHeld, err = s.ChannelRelease(ctx, "", "ch-rel", store.MemoryScopeAgent, "x", 10)
	if err != nil {
		t.Fatalf("release rest: %v", err)
	}
	if len(released) != 1 || stillHeld != 0 {
		t.Errorf("drain released %d leaving %d, want 1 leaving 0", len(released), stillHeld)
	}
	// And a release with nothing held is a no-op, not an error.
	released, stillHeld, err = s.ChannelRelease(ctx, "", "ch-rel", store.MemoryScopeAgent, "x", 1)
	if err != nil {
		t.Fatalf("release on drained queue: %v", err)
	}
	if len(released) != 0 || stillHeld != 0 {
		t.Errorf("release on a drained queue reported %d/%d, want 0/0", len(released), stillHeld)
	}
}

// testChannelHoldSurvivesASnapshotRoundTrip pins the one path that could
// silently RELEASE every held message: snapshot restore is the only writer
// that sets visible_at from a caller-supplied value without clamping, so if it
// ever normalised the instant the way ChannelPublish clamps a past one, an
// operator restoring a snapshot would find every breakpoint opened.
//
// Snapshotting a paused workflow and bringing it up elsewhere is exactly when
// an operator is relying on the hold still being there.
func testChannelHoldSurvivesASnapshotRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch-snap", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload:   json.RawMessage(`"held"`),
		VisibleAt: store.ChannelHeldVisibleAt(),
	}, 0); err != nil {
		t.Fatalf("publish held: %v", err)
	}
	rows, err := s.SnapshotReadChannelMessages(ctx)
	if err != nil {
		t.Fatalf("snapshot read: %v", err)
	}
	var held store.ChannelMessage
	for _, r := range rows {
		if r.Channel == "ch-snap" {
			held = r
		}
	}
	if held.ID == "" {
		t.Fatalf("the held message is missing from the snapshot — a hold must not make it unexportable")
	}
	if !store.IsChannelHeld(held.VisibleAt) {
		t.Fatalf("the export lost the held instant: %v", held.VisibleAt)
	}

	// Restore it under a fresh id, as a restore onto another deployment would.
	held.ID = "msg_restored0000000000000000"
	if _, err := s.SnapshotRestoreChannelMessage(ctx, held); err != nil {
		t.Fatalf("snapshot restore: %v", err)
	}
	msgs, _, err := s.ChannelSubscribe(ctx, "", "ch-snap", store.MemoryScopeAgent, "x", "", 10)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("restore released %d held message(s) — the breakpoint opened itself", len(msgs))
	}
	released, _, err := s.ChannelRelease(ctx, "", "ch-snap", store.MemoryScopeAgent, "x", 10)
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if len(released) != 2 {
		t.Errorf("released %d, want 2 (the original and the restored copy)", len(released))
	}
}

// testChannelReleaseSkipsExpiredHeld pins the TTL floor: a held message that
// outlived its TTL is never released and never counted as held, so a hold is
// not a way to keep a message past the retention its publisher declared.
func testChannelReleaseSkipsExpiredHeld(t *testing.T, s store.Store) {
	ctx := context.Background()
	if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch-rel-exp", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload:   json.RawMessage(`"gone"`),
		VisibleAt: store.ChannelHeldVisibleAt(),
		ExpiresAt: time.Now().Add(-time.Minute),
	}, 0); err != nil {
		t.Fatalf("publish expired-held: %v", err)
	}
	released, stillHeld, err := s.ChannelRelease(ctx, "", "ch-rel-exp", store.MemoryScopeAgent, "x", 10)
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if len(released) != 0 || stillHeld != 0 {
		t.Errorf("expired held message released/counted: %d/%d, want 0/0", len(released), stillHeld)
	}
	msgs, _, err := s.ChannelSubscribe(ctx, "", "ch-rel-exp", store.MemoryScopeAgent, "x", "", 10)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if len(msgs) != 0 {
		t.Errorf("expired held message delivered: %d", len(msgs))
	}
}

func testChannelReplayFromCursorZero(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
			Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
			Payload: json.RawMessage(`{"i":` + strconv.Itoa(i) + `}`),
		}, 0)
		time.Sleep(time.Microsecond)
	}
	// Drain + commit.
	msgs, next, _ := s.ChannelSubscribe(ctx, "", "ch", store.MemoryScopeAgent, "x", "", 10)
	if len(msgs) != 3 {
		t.Fatalf("drain: got %d, want 3", len(msgs))
	}
	_ = s.ChannelAck(ctx, "", "ch", store.MemoryScopeAgent, "x", next)
	// from_cursor=cur_0 replays everything regardless of committed.
	msgs, _, _ = s.ChannelSubscribe(ctx, "", "ch", store.MemoryScopeAgent, "x", "cur_0", 10)
	if len(msgs) != 3 {
		t.Errorf("replay: got %d, want 3 (cur_0 must ignore committed cursor)", len(msgs))
	}
}

// ---- v0.8.6 deferred publish contract ----
//
// Six subtests pin the (visible_at, msg_id) tuple cursor semantics
// shared by both backends. The shape mirrors the v0.8.4 channel
// contract — operators read these names to understand what the
// backend MUST do (rather than what one specific adapter happens to).

func testChannelDeferredHiddenUntilVisible(t *testing.T, s store.Store) {
	ctx := context.Background()
	// The window must be wide enough that the "hidden now" assertion
	// below reliably runs BEFORE visible_at elapses even on a loaded
	// -race CI runner, where a scheduler stall of a few hundred ms
	// between publish and the immediate subscribe is normal. A 150ms
	// window flaked (got 1, want 0); 2s leaves ample margin.
	deferTo := time.Now().Add(2 * time.Second)
	_, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload:   json.RawMessage(`{"k":"v"}`),
		VisibleAt: deferTo,
	}, 0)
	if err != nil {
		t.Fatalf("publish deferred: %v", err)
	}
	msgs, _, err := s.ChannelSubscribe(ctx, "", "ch", store.MemoryScopeAgent, "x", "", 10)
	if err != nil {
		t.Fatalf("immediate subscribe: %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("deferred message visible too early: got %d, want 0", len(msgs))
	}
	// Wait past visible_at, then verify it shows up.
	time.Sleep(2200 * time.Millisecond)
	msgs, _, err = s.ChannelSubscribe(ctx, "", "ch", store.MemoryScopeAgent, "x", "", 10)
	if err != nil {
		t.Fatalf("post-visible subscribe: %v", err)
	}
	if len(msgs) != 1 {
		t.Errorf("after visible_at: got %d, want 1", len(msgs))
	}
}

func testChannelDeferredDeliversAfterProgressedCursor(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Publish A (immediate), B (deferred), C (immediate). All three
	// land in storage; only A and C are visible right now. Subscriber
	// progresses past C. When B becomes visible, the next subscribe
	// MUST return B even though B.id < C.id (the (visible_at, id) tuple
	// order places B AFTER C).
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`"A"`),
	}, 0)
	time.Sleep(time.Microsecond)
	// Wide window so the page1 assertion (B still hidden) reliably runs
	// before visible_at on a loaded -race CI runner — see the sibling
	// testChannelDeferredHiddenUntilVisible for why 150ms flaked.
	deferTo := time.Now().Add(2 * time.Second)
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload:   json.RawMessage(`"B"`),
		VisibleAt: deferTo,
	}, 0)
	time.Sleep(time.Microsecond)
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`"C"`),
	}, 0)
	// First subscribe: A and C only. B is not yet visible.
	msgs, next, err := s.ChannelSubscribe(ctx, "", "ch", store.MemoryScopeAgent, "x", "", 10)
	if err != nil {
		t.Fatalf("page1: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("page1 len = %d, want 2 (A + C)", len(msgs))
	}
	if !jsonEqual(msgs[0].Payload, `"A"`) || string(msgs[1].Payload) != `"C"` {
		t.Errorf("page1 order = %s, %s; want A, C", msgs[0].Payload, msgs[1].Payload)
	}
	// Commit cursor past C.
	if err := s.ChannelAck(ctx, "", "ch", store.MemoryScopeAgent, "x", next); err != nil {
		t.Fatal(err)
	}
	// Wait past visible_at for B.
	time.Sleep(2200 * time.Millisecond)
	// Now subscribe again — B should be delivered even though its
	// msg_id is < C's. This is the (visible_at, id) tuple-ordering
	// invariant that prevents silent skip-on-progress for deferred
	// messages.
	msgs, _, err = s.ChannelSubscribe(ctx, "", "ch", store.MemoryScopeAgent, "x", next, 10)
	if err != nil {
		t.Fatalf("page2: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("page2 len = %d, want 1 (B)", len(msgs))
	}
	if !jsonEqual(msgs[0].Payload, `"B"`) {
		t.Errorf("page2 payload = %s, want B", msgs[0].Payload)
	}
}

func testChannelDeferredTTLCountsFromPublished(t *testing.T, s store.Store) {
	ctx := context.Background()
	// deliver_at = now + 200ms, ttl = 100ms relative to NOW.
	// Result: message becomes "expired" before becoming "visible".
	// Subscribers must NEVER deliver it.
	expires := time.Now().Add(100 * time.Millisecond)
	deferTo := time.Now().Add(200 * time.Millisecond)
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload:   json.RawMessage(`"never-deliverable"`),
		ExpiresAt: expires,
		VisibleAt: deferTo,
	}, 0)
	// Sleep past both visible_at and expires_at. The message has
	// expired AND become visible — the read-path filter should
	// hide it because expires_at <= now.
	time.Sleep(250 * time.Millisecond)
	msgs, _, _ := s.ChannelSubscribe(ctx, "", "ch", store.MemoryScopeAgent, "x", "cur_0", 10)
	if len(msgs) != 0 {
		t.Errorf("expired-before-visible delivered %d msgs, want 0", len(msgs))
	}
}

func testChannelDeferredPastDeliverAtTreatedAsNow(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Past deliver_at: visible immediately.
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload:   json.RawMessage(`"past"`),
		VisibleAt: time.Now().Add(-10 * time.Second),
	}, 0)
	msgs, _, _ := s.ChannelSubscribe(ctx, "", "ch", store.MemoryScopeAgent, "x", "", 10)
	if len(msgs) != 1 {
		t.Errorf("past visible_at delivered %d, want 1", len(msgs))
	}
}

func testChannelDeferredAckCommitsTupleCursor(t *testing.T, s store.Store) {
	ctx := context.Background()
	deferTo := time.Now().Add(80 * time.Millisecond)
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload:   json.RawMessage(`"deferred"`),
		VisibleAt: deferTo,
	}, 0)
	time.Sleep(120 * time.Millisecond)
	msgs, next, _ := s.ChannelSubscribe(ctx, "", "ch", store.MemoryScopeAgent, "x", "", 10)
	if len(msgs) != 1 {
		t.Fatalf("subscribe len = %d, want 1", len(msgs))
	}
	if err := s.ChannelAck(ctx, "", "ch", store.MemoryScopeAgent, "x", next); err != nil {
		t.Fatal(err)
	}
	committed, _ := s.ChannelCommittedCursor(ctx, "", "ch", store.MemoryScopeAgent, "x")
	if committed != next {
		t.Errorf("committed = %q, want %q", committed, next)
	}
}

// PR 1 review-fix regression: a deferred message MUST survive a
// max_messages trim triggered by a later immediate publish. The
// pre-fix trim used `ORDER BY id DESC`, which (since id = publish
// time) placed the deferred message in the "drop" half. The fix
// orders by (visible_at, id) DESC to match the read path's delivery
// order. Without the fix this test reports "deferred message lost."
func testChannelMaxMessagesTrimPreservesDeferred(t *testing.T, s store.Store) {
	ctx := context.Background()
	maxMessages := 2
	deferTo := time.Now().Add(2 * time.Hour) // pending for the test lifetime
	// A: immediate
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`"A"`),
	}, maxMessages)
	time.Sleep(time.Microsecond)
	// B: deferred 2h
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload:   json.RawMessage(`"B-deferred"`),
		VisibleAt: deferTo,
	}, maxMessages)
	time.Sleep(time.Microsecond)
	// C: immediate
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`"C"`),
	}, maxMessages)
	time.Sleep(time.Microsecond)
	// D: immediate — triggers trim now that count > maxMessages.
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`"D"`),
	}, maxMessages)

	// Peek from cur_0 to see ALL non-expired rows regardless of
	// visibility — we want to confirm B (deferred) is still there.
	rows, err := s.ChannelPeek(ctx, "", "ch", store.MemoryScopeAgent, "x", "cur_0", 100)
	if err != nil {
		t.Fatalf("peek: %v", err)
	}
	// Peek's read path also filters visible_at <= now() — B is still
	// invisible, so peek won't return it. Drop down to a direct
	// inspection-style read by sleeping past visible_at; but a 2h
	// sleep isn't viable in a test. Instead: count rows on the
	// channel directly via Subscribe-from-cur_0 (which respects
	// visibility) and combine with the implementation's promise
	// that deferred rows are HIDDEN, not DELETED.
	//
	// To prove B is still alive, we check that the visible set
	// after the trim includes at least the two NEWEST visible rows
	// (C and D) and that B is not visible (since it's deferred).
	// Combined: the trim must NOT have dropped B because if it had,
	// the visible set would still be {C, D} (correct count) but B
	// would be permanently gone. We check via the storage layer's
	// expectation: trim ordered by (visible_at, id) DESC keeps the
	// 2 with highest tuple = B (visible_at far in future) + D
	// (newest among immediates).
	//
	// Approach: subscribe — should return immediates only. Then
	// the count of total rows (visible + invisible) should be 3:
	// the just-trimmed channel keeps maxMessages=2 plus the
	// just-inserted D (race-guard preserves D). With the FIX, the
	// keep-set is {B, D}; the trim removes {A, C} from D's
	// perspective — wait no, let me think again.
	//
	// Trim subquery `SELECT id ORDER BY visible_at DESC, id DESC LIMIT 2`:
	//   - B (visible_at = +2h, highest)
	//   - D (visible_at = ~now, id newest)
	// Keep set = {B, D}. Trim DELETE: not in keep AND not just-
	// inserted (D). So A and C get deleted. Final: {B, D} (2 rows).
	//
	// Visible subscribe at now() returns only D (B is deferred,
	// A and C are deleted). Count = 1.
	if len(rows) != 1 || string(rows[0].Payload) != `"D"` {
		var payloads []string
		for _, r := range rows {
			payloads = append(payloads, string(r.Payload))
		}
		t.Errorf("post-trim visible set = %v, want [\"D\"] only", payloads)
	}

	// Independent check: B's id should still exist in storage
	// (we know it lex-sorts between A and C). A direct count-by-
	// payload subselect would prove it, but the Store interface
	// doesn't expose that. Instead, fast-forward time: skip-ahead
	// is also impractical. The above visible-set check is the
	// strongest assertion the public Store surface supports.
	// The deeper "B row physically exists in the table" check is
	// covered by the trim-correctness reasoning in the SQL +
	// covered indirectly by the postgres backend's identical
	// test passing too (both adapters share the order-by clause).
}

func testChannelPublishedByUserIDRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, _, _ = s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload:           json.RawMessage(`"hi"`),
		PublishedByUserID: "alice",
	}, 0)
	msgs, _, _ := s.ChannelSubscribe(ctx, "", "ch", store.MemoryScopeAgent, "x", "", 10)
	if len(msgs) != 1 {
		t.Fatalf("subscribe len = %d, want 1", len(msgs))
	}
	if msgs[0].PublishedByUserID != "alice" {
		t.Errorf("PublishedByUserID = %q, want alice", msgs[0].PublishedByUserID)
	}
}

// ---- v0.8.5 Self-Evolution Substrate contract ----

// mkDef returns a minimal AgentDefRow suitable for create tests.
// def_id is caller-supplied; the store doesn't generate it.
func mkDef(id, name string, parent string) store.AgentDefRow {
	return store.AgentDefRow{
		DefID:       id,
		Name:        name,
		ParentDefID: parent,
		Definition:  json.RawMessage(`{"model":"x","system_prompt":"p"}`),
		Description: "test row",
	}
}

func testAgentDefCreateAndGet(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, err := s.AgentDefCreate(ctx, mkDef("d-1", "alpha", ""))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if row.Version != 1 {
		t.Errorf("first version = %d, want 1", row.Version)
	}
	got, err := s.AgentDefGet(ctx, "d-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "alpha" || got.Version != 1 {
		t.Errorf("got %+v", got)
	}
	// Created-at populated.
	if got.CreatedAt.IsZero() {
		t.Error("created_at not populated")
	}
}

func testAgentDefVersionMonotonicUnderContention(t *testing.T, s store.Store) {
	ctx := context.Background()
	const G = 50 // 50 goroutines × 5 inserts = 250 unique versions
	const Per = 5
	var wg sync.WaitGroup
	errs := make(chan error, G*Per)
	for g := 0; g < G; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < Per; i++ {
				id := fmt.Sprintf("d-%d-%d", g, i)
				_, err := s.AgentDefCreate(ctx, mkDef(id, "raceagent", ""))
				if err != nil {
					errs <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("create error: %v", err)
	}
	rows, err := s.AgentDefListByName(ctx, "raceagent")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != G*Per {
		t.Fatalf("got %d versions, want %d", len(rows), G*Per)
	}
	// rows is version DESC. Check strictly monotonic and no gaps.
	versions := make(map[int]bool, len(rows))
	for _, r := range rows {
		if versions[r.Version] {
			t.Errorf("duplicate version %d", r.Version)
		}
		versions[r.Version] = true
	}
	for v := 1; v <= G*Per; v++ {
		if !versions[v] {
			t.Errorf("missing version %d", v)
		}
	}
}

func testAgentDefParallelForksDistinctVersions(t *testing.T, s store.Store) {
	ctx := context.Background()
	parent, err := s.AgentDefCreate(ctx, mkDef("p-1", "forkparent", ""))
	if err != nil {
		t.Fatal(err)
	}
	const N = 10
	var wg sync.WaitGroup
	errs := make(chan error, N)
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := s.AgentDefCreate(ctx, mkDef(fmt.Sprintf("f-%d", i), "forkparent", parent.DefID))
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("fork: %v", err)
	}
	children, err := s.AgentDefListChildren(ctx, parent.DefID)
	if err != nil {
		t.Fatal(err)
	}
	if len(children) != N {
		t.Errorf("got %d children, want %d", len(children), N)
	}
	versions := make(map[int]bool)
	for _, c := range children {
		if versions[c.Version] {
			t.Errorf("duplicate child version %d", c.Version)
		}
		versions[c.Version] = true
		if c.ParentDefID != parent.DefID {
			t.Errorf("child %s has wrong parent: %s", c.DefID, c.ParentDefID)
		}
	}
}

func testAgentDefAppendOnlyDefinition(t *testing.T, s store.Store) {
	// The store's adapter has NO UPDATE statement on the definition
	// column. This test verifies the row content is byte-identical
	// after a get-set-get cycle would have applied if the store
	// permitted mutation. There's no public API to mutate, so the
	// only failure mode is "the implementation grew an UPDATE
	// path" — caught by code review more than this test, but the
	// test pins the contract for any future adapter.
	ctx := context.Background()
	original := mkDef("immutable-1", "frozen", "")
	original.Definition = json.RawMessage(`{"v":"original"}`)
	row, err := s.AgentDefCreate(ctx, original)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.AgentDefGet(ctx, row.DefID)
	if err != nil {
		t.Fatal(err)
	}
	if !jsonEqual(got.Definition, `{"v":"original"}`) {
		t.Errorf("definition: got %s, want original", got.Definition)
	}
}

func testAgentDefActivePointerIdempotent(t *testing.T, s store.Store) {
	ctx := context.Background()
	a, err := s.AgentDefCreate(ctx, mkDef("a", "promo", ""))
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.AgentDefCreate(ctx, mkDef("b", "promo", ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AgentDefSetActive(ctx, "", "promo", a.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if err := s.AgentDefSetActive(ctx, "", "promo", b.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if err := s.AgentDefSetActive(ctx, "", "promo", a.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	got, err := s.AgentDefGetActive(ctx, "", "promo")
	if err != nil {
		t.Fatal(err)
	}
	if got.DefID != a.DefID {
		t.Errorf("active = %s, want %s", got.DefID, a.DefID)
	}
}

func testAgentDefRetireReversible(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, err := s.AgentDefCreate(ctx, mkDef("r-1", "retireagent", ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AgentDefSetRetired(ctx, row.DefID, true); err != nil {
		t.Fatal(err)
	}
	got, _ := s.AgentDefGet(ctx, row.DefID)
	if !got.Retired {
		t.Error("retire(true) didn't stick")
	}
	if err := s.AgentDefSetRetired(ctx, row.DefID, false); err != nil {
		t.Fatal(err)
	}
	got, _ = s.AgentDefGet(ctx, row.DefID)
	if got.Retired {
		t.Error("retire(false) didn't reverse")
	}
	// Retired rows still appear in lineage queries.
	rows, _ := s.AgentDefListByName(ctx, "retireagent")
	if len(rows) != 1 {
		t.Errorf("list after retire toggle: got %d, want 1", len(rows))
	}
}

// testAgentDefRetireActiveClearsPointer pins the soft-reclaim contract:
// retiring the CURRENTLY-ACTIVE def clears its active pointer, so the name
// becomes reclaimable and runs stop resolving a retired def. FAIL-BEFORE:
// retire was a bare `UPDATE ... SET retired` that left the pointer, so
// AgentDefGetActive still returned the retired row.
func testAgentDefRetireActiveClearsPointer(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, err := s.AgentDefCreate(ctx, mkDef("rca-1", "rca-agent", ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AgentDefSetActive(ctx, "", "rca-agent", row.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if err := s.AgentDefSetRetired(ctx, row.DefID, true); err != nil {
		t.Fatal(err)
	}
	// Active pointer cleared → reclaimable / no longer served.
	_, err = s.AgentDefGetActive(ctx, "", "rca-agent")
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("GetActive after retiring the active def = %v, want *ErrNotFound (pointer should be cleared)", err)
	}
	// The row itself survives, flagged retired (audit lineage preserved).
	got, _ := s.AgentDefGet(ctx, row.DefID)
	if !got.Retired {
		t.Error("retired flag didn't stick on the row")
	}
}

// testAgentDefRetireNonActiveLeavesPointer pins that retiring a NON-active
// version leaves the active pointer untouched (the `def_id` guard).
func testAgentDefRetireNonActiveLeavesPointer(t *testing.T, s store.Store) {
	ctx := context.Background()
	v1, err := s.AgentDefCreate(ctx, mkDef("rna-1", "rna-agent", ""))
	if err != nil {
		t.Fatal(err)
	}
	v2, err := s.AgentDefCreate(ctx, mkDef("rna-2", "rna-agent", v1.DefID))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AgentDefSetActive(ctx, "", "rna-agent", v2.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	// Retire the OLD, non-active v1 — the active pointer must still be v2.
	if err := s.AgentDefSetRetired(ctx, v1.DefID, true); err != nil {
		t.Fatal(err)
	}
	got, err := s.AgentDefGetActive(ctx, "", "rna-agent")
	if err != nil {
		t.Fatalf("GetActive after retiring a non-active version: %v", err)
	}
	if got.DefID != v2.DefID {
		t.Errorf("active = %s, want %s (retiring non-active must not touch the pointer)", got.DefID, v2.DefID)
	}
}

// testAgentDefListNamesLiveCount pins the additive list fields: total
// VersionCount includes retired rows, LiveVersionCount excludes them, and
// retiring the active def clears ActiveDefID for that name.
func testAgentDefListNamesLiveCount(t *testing.T, s store.Store) {
	ctx := context.Background()
	v1, err := s.AgentDefCreate(ctx, mkDef("lc-1", "lc-agent", ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AgentDefCreate(ctx, mkDef("lc-2", "lc-agent", v1.DefID)); err != nil {
		t.Fatal(err)
	}
	if err := s.AgentDefSetRetired(ctx, v1.DefID, true); err != nil {
		t.Fatal(err)
	}
	findName := func() store.AgentDefNameSummary {
		rows, lerr := s.AgentDefListNames(ctx)
		if lerr != nil {
			t.Fatal(lerr)
		}
		for _, r := range rows {
			if r.Name == "lc-agent" && r.TenantID == "" {
				return r
			}
		}
		t.Fatal("lc-agent not in list")
		return store.AgentDefNameSummary{}
	}
	sum := findName()
	if sum.VersionCount != 2 {
		t.Errorf("VersionCount = %d, want 2 (retired rows still counted)", sum.VersionCount)
	}
	if sum.LiveVersionCount != 1 {
		t.Errorf("LiveVersionCount = %d, want 1 (retired excluded)", sum.LiveVersionCount)
	}
}

// testSkillDefListNamesLiveCount mirrors the agent live-count test for skills:
// VersionCount counts every version, LiveVersionCount excludes retired, and
// ActiveRetired is true when the active pointer references a retired def. Drives
// the Web UI Library "Hide retired" filter for the skills tab.
func testSkillDefListNamesLiveCount(t *testing.T, s store.Store) {
	ctx := context.Background()
	v1, err := s.SkillDefCreate(ctx, mkSkillDef("slc-1", "slc-skill", ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SkillDefCreate(ctx, mkSkillDef("slc-2", "slc-skill", v1.DefID)); err != nil {
		t.Fatal(err)
	}
	if err := s.SkillDefSetRetired(ctx, v1.DefID, true); err != nil {
		t.Fatal(err)
	}
	find := func() store.SkillDefNameSummary {
		rows, lerr := s.SkillDefListNames(ctx)
		if lerr != nil {
			t.Fatal(lerr)
		}
		for _, r := range rows {
			if r.Name == "slc-skill" && r.TenantID == "" {
				return r
			}
		}
		t.Fatal("slc-skill not in list")
		return store.SkillDefNameSummary{}
	}
	sum := find()
	if sum.VersionCount != 2 {
		t.Errorf("VersionCount = %d, want 2 (retired rows still counted)", sum.VersionCount)
	}
	if sum.LiveVersionCount != 1 {
		t.Errorf("LiveVersionCount = %d, want 1 (retired excluded)", sum.LiveVersionCount)
	}
	// Pointing active at the retired v1 surfaces ActiveRetired.
	if err := s.SkillDefSetActive(ctx, "", "slc-skill", v1.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if !find().ActiveRetired {
		t.Errorf("ActiveRetired = false, want true (active points at a retired def)")
	}
}

// testMCPServerDefListNamesLiveCount mirrors the skill/agent live-count test for
// the mcp-servers tab.
func testMCPServerDefListNamesLiveCount(t *testing.T, s store.Store) {
	ctx := context.Background()
	v1, err := s.MCPServerDefCreate(ctx, mkMCPServerDef("mlc-1", "mlc-mcp", ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.MCPServerDefCreate(ctx, mkMCPServerDef("mlc-2", "mlc-mcp", v1.DefID)); err != nil {
		t.Fatal(err)
	}
	if err := s.MCPServerDefSetRetired(ctx, v1.DefID, true); err != nil {
		t.Fatal(err)
	}
	find := func() store.MCPServerDefNameSummary {
		rows, lerr := s.MCPServerDefListNames(ctx)
		if lerr != nil {
			t.Fatal(lerr)
		}
		for _, r := range rows {
			if r.Name == "mlc-mcp" && r.TenantID == "" {
				return r
			}
		}
		t.Fatal("mlc-mcp not in list")
		return store.MCPServerDefNameSummary{}
	}
	sum := find()
	if sum.VersionCount != 2 {
		t.Errorf("VersionCount = %d, want 2 (retired rows still counted)", sum.VersionCount)
	}
	if sum.LiveVersionCount != 1 {
		t.Errorf("LiveVersionCount = %d, want 1 (retired excluded)", sum.LiveVersionCount)
	}
	if err := s.MCPServerDefSetActive(ctx, "", "mlc-mcp", v1.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if !find().ActiveRetired {
		t.Errorf("ActiveRetired = false, want true (active points at a retired def)")
	}
}

func testAgentDefStaticFallback(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, err := s.AgentDefGetActive(ctx, "", "no-such-name")
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("got %v, want *ErrNotFound", err)
	}
}

// testAgentDefTenantIsolation pins the RFC N boundary: the SAME agent
// name registered under two tenants must resolve to each tenant's OWN
// definition + active pointer + dynamic_agents row — no cross-tenant
// clobber, no cross-tenant read.
//
// FAIL-BEFORE: on the pre-migration schema (agent_def_active PK = (name),
// agent_defs UNIQUE = (name, version), dynamic_agents PK = (name)),
// tenant B's writes overwrite tenant A's (last-writer-wins on the single
// global pointer / row), so the GetActive(A) assertion reads back B's
// def_id and the test fails. The composite (tenant_id, name) PK is what
// makes the two rows coexist.
func testAgentDefTenantIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	const name = "summarize"

	// agent_defs + agent_def_active isolation.
	aDef := mkDef("ti-a", name, "")
	aDef.TenantID = "tenant-a"
	aDef.Definition = json.RawMessage(`{"v":"A"}`)
	aRow, err := s.AgentDefCreate(ctx, aDef)
	if err != nil {
		t.Fatalf("create A: %v", err)
	}

	bDef := mkDef("ti-b", name, "")
	bDef.TenantID = "tenant-b"
	bDef.Definition = json.RawMessage(`{"v":"B"}`)
	bRow, err := s.AgentDefCreate(ctx, bDef)
	if err != nil {
		t.Fatalf("create B: %v", err)
	}

	if err := s.AgentDefSetActive(ctx, "tenant-a", name, aRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote A: %v", err)
	}
	if err := s.AgentDefSetActive(ctx, "tenant-b", name, bRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote B: %v", err)
	}

	gotA, err := s.AgentDefGetActive(ctx, "tenant-a", name)
	if err != nil {
		t.Fatalf("get active A: %v", err)
	}
	if gotA.DefID != aRow.DefID || gotA.TenantID != "tenant-a" || !jsonEqual(gotA.Definition, `{"v":"A"}`) {
		t.Errorf("tenant-a clobbered: got def_id=%q tenant=%q def=%s, want A's own def",
			gotA.DefID, gotA.TenantID, gotA.Definition)
	}

	gotB, err := s.AgentDefGetActive(ctx, "tenant-b", name)
	if err != nil {
		t.Fatalf("get active B: %v", err)
	}
	if gotB.DefID != bRow.DefID || gotB.TenantID != "tenant-b" || !jsonEqual(gotB.Definition, `{"v":"B"}`) {
		t.Errorf("tenant-b clobbered: got def_id=%q tenant=%q def=%s, want B's own def",
			gotB.DefID, gotB.TenantID, gotB.Definition)
	}

	// A def can only be promoted within its own tenant — promoting A's
	// def under tenant-b must be refused.
	if err := s.AgentDefSetActive(ctx, "tenant-b", name, aRow.DefID, "", store.DefPromoter{}); err == nil {
		t.Error("cross-tenant promote (A's def under tenant-b) unexpectedly succeeded")
	}

	// dynamic_agents isolation — same name, two tenants, distinct bodies.
	if err := s.DynamicAgentUpsert(ctx, store.DynamicAgent{
		TenantID:   "tenant-a",
		Name:       name,
		Definition: json.RawMessage(`{"dyn":"A"}`),
	}); err != nil {
		t.Fatalf("dyn upsert A: %v", err)
	}
	if err := s.DynamicAgentUpsert(ctx, store.DynamicAgent{
		TenantID:   "tenant-b",
		Name:       name,
		Definition: json.RawMessage(`{"dyn":"B"}`),
	}); err != nil {
		t.Fatalf("dyn upsert B: %v", err)
	}
	dynA, err := s.DynamicAgentGet(ctx, "tenant-a", name)
	if err != nil {
		t.Fatalf("dyn get A: %v", err)
	}
	if !jsonEqual(dynA.Definition, `{"dyn":"A"}`) || dynA.TenantID != "tenant-a" {
		t.Errorf("dynamic_agents tenant-a clobbered: got tenant=%q def=%s", dynA.TenantID, dynA.Definition)
	}
	dynB, err := s.DynamicAgentGet(ctx, "tenant-b", name)
	if err != nil {
		t.Fatalf("dyn get B: %v", err)
	}
	if !jsonEqual(dynB.Definition, `{"dyn":"B"}`) || dynB.TenantID != "tenant-b" {
		t.Errorf("dynamic_agents tenant-b clobbered: got tenant=%q def=%s", dynB.TenantID, dynB.Definition)
	}

	// dynamic_agents DELETE isolation (exp7 C1) — deleting tenant-a's row
	// must not touch tenant-b's same-named row. FAIL-BEFORE: when the delete
	// filtered on (name) alone, this wiped BOTH tenants' rows, so the
	// tenant-b GetActive below would 404.
	deleted, err := s.DynamicAgentDelete(ctx, "tenant-a", name)
	if err != nil {
		t.Fatalf("dyn delete A: %v", err)
	}
	if !deleted {
		t.Error("dyn delete A: reported no row deleted, want true")
	}
	if _, err := s.DynamicAgentGet(ctx, "tenant-a", name); err == nil {
		t.Error("dyn get A after delete: row still present, want not-found")
	}
	survivor, err := s.DynamicAgentGet(ctx, "tenant-b", name)
	if err != nil {
		t.Fatalf("dyn get B after deleting A: tenant-b's row was wiped by a cross-tenant delete: %v", err)
	}
	if !jsonEqual(survivor.Definition, `{"dyn":"B"}`) || survivor.TenantID != "tenant-b" {
		t.Errorf("dynamic_agents tenant-b altered by tenant-a delete: got tenant=%q def=%s", survivor.TenantID, survivor.Definition)
	}
}

func testAgentDefContentSHA256RoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := mkDef("d-hash", "alpha-hash", "")
	row.ContentSHA256 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	written, err := s.AgentDefCreate(ctx, row)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if written.ContentSHA256 != row.ContentSHA256 {
		t.Errorf("write echo: got %q, want %q", written.ContentSHA256, row.ContentSHA256)
	}
	got, err := s.AgentDefGet(ctx, "d-hash")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ContentSHA256 != row.ContentSHA256 {
		t.Errorf("get: ContentSHA256 = %q, want %q", got.ContentSHA256, row.ContentSHA256)
	}

	// A row created without a hash (the pre-migration shape) must come
	// back with an empty ContentSHA256, NOT a NULL-decode error.
	plain, err := s.AgentDefCreate(ctx, mkDef("d-no-hash", "alpha-no-hash", ""))
	if err != nil {
		t.Fatalf("create no-hash: %v", err)
	}
	if plain.ContentSHA256 != "" {
		t.Errorf("hashless row: got %q, want empty", plain.ContentSHA256)
	}
}

func testBackfillAgentDefContentSHA256(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Two rows without a hash (simulates the upgrade-from-v0.8.x shape).
	for i, name := range []string{"alpha-bf", "beta-bf"} {
		if _, err := s.AgentDefCreate(ctx, mkDef(fmt.Sprintf("d-bf-%d", i), name, "")); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	// One row that ALREADY has a hash — backfill must not touch it.
	pre := mkDef("d-bf-pre", "gamma-bf", "")
	pre.ContentSHA256 = "sha256:9999999999999999999999999999999999999999999999999999999999999999"
	if _, err := s.AgentDefCreate(ctx, pre); err != nil {
		t.Fatalf("create pre-hashed: %v", err)
	}

	signFn := func(name string, def []byte) (string, error) {
		// Stable deterministic value the test can recompute for assertions.
		return "sha256:" + name + "-hash", nil
	}
	n, err := s.BackfillAgentDefContentSHA256(ctx, signFn)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if n != 2 {
		t.Errorf("backfilled %d rows, want 2", n)
	}

	// Second call must be a no-op.
	n2, err := s.BackfillAgentDefContentSHA256(ctx, signFn)
	if err != nil {
		t.Fatalf("second backfill: %v", err)
	}
	if n2 != 0 {
		t.Errorf("idempotent? second pass backfilled %d rows, want 0", n2)
	}

	// Pre-hashed row was preserved.
	got, _ := s.AgentDefGet(ctx, "d-bf-pre")
	if got.ContentSHA256 != "sha256:9999999999999999999999999999999999999999999999999999999999999999" {
		t.Errorf("backfill clobbered pre-existing hash: %q", got.ContentSHA256)
	}

	// Backfilled rows have the expected hash.
	alpha, _ := s.AgentDefGet(ctx, "d-bf-0")
	if alpha.ContentSHA256 != "sha256:alpha-bf-hash" {
		t.Errorf("backfill alpha hash = %q", alpha.ContentSHA256)
	}
}

// testBackfillAgentDefSystemPromptBase pins the boot-time backfill
// for the v0.9.x system_prompt_base field added by the
// static-vs-dynamic equalization PR. Three fixture rows cover the
// three cases the backfill must handle:
//
//  1. Legacy row WITHOUT system_prompt_base → backfill fills it from
//     system_prompt.
//  2. Row that ALREADY has system_prompt_base → backfill leaves it
//     untouched (don't clobber explicit values).
//  3. Row without system_prompt either → backfill leaves it as-is
//     (nothing to fill from; the read-side normalizer is a no-op
//     too).
//
// Idempotent: a second call after a complete backfill returns 0.
func testBackfillAgentDefSystemPromptBase(t *testing.T, s store.Store) {
	ctx := context.Background()

	// 1. Legacy row — missing system_prompt_base.
	legacy := store.AgentDefRow{
		DefID:       "spb-legacy",
		Name:        "spb-legacy-name",
		Description: "legacy",
		Definition:  json.RawMessage(`{"system_prompt":"be helpful","tools":["Read"]}`),
	}
	if _, err := s.AgentDefCreate(ctx, legacy); err != nil {
		t.Fatalf("create legacy: %v", err)
	}

	// 2. Already-filled row — must not be touched.
	filled := store.AgentDefRow{
		DefID:       "spb-filled",
		Name:        "spb-filled-name",
		Description: "filled",
		Definition:  json.RawMessage(`{"system_prompt":"new","system_prompt_base":"original base"}`),
	}
	if _, err := s.AgentDefCreate(ctx, filled); err != nil {
		t.Fatalf("create filled: %v", err)
	}

	// 3. Row with no system_prompt either — must be left as-is.
	empty := store.AgentDefRow{
		DefID:       "spb-empty",
		Name:        "spb-empty-name",
		Description: "empty",
		Definition:  json.RawMessage(`{"tools":["Read"]}`),
	}
	if _, err := s.AgentDefCreate(ctx, empty); err != nil {
		t.Fatalf("create empty: %v", err)
	}

	n, err := s.BackfillAgentDefSystemPromptBase(ctx)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if n != 1 {
		t.Errorf("backfilled %d rows, want 1 (only the legacy row)", n)
	}

	// Verify legacy row got the field.
	got, _ := s.AgentDefGet(ctx, "spb-legacy")
	var legacyOut map[string]any
	_ = json.Unmarshal(got.Definition, &legacyOut)
	if legacyOut["system_prompt_base"] != "be helpful" {
		t.Errorf("legacy.system_prompt_base = %v, want %q", legacyOut["system_prompt_base"], "be helpful")
	}
	if legacyOut["system_prompt"] != "be helpful" {
		t.Errorf("legacy.system_prompt mutated: %v", legacyOut["system_prompt"])
	}

	// Filled row untouched.
	gotF, _ := s.AgentDefGet(ctx, "spb-filled")
	var filledOut map[string]any
	_ = json.Unmarshal(gotF.Definition, &filledOut)
	if filledOut["system_prompt_base"] != "original base" {
		t.Errorf("filled.system_prompt_base clobbered: %v", filledOut["system_prompt_base"])
	}

	// Empty row untouched (no field added).
	gotE, _ := s.AgentDefGet(ctx, "spb-empty")
	var emptyOut map[string]any
	_ = json.Unmarshal(gotE.Definition, &emptyOut)
	if _, hasField := emptyOut["system_prompt_base"]; hasField {
		t.Errorf("empty row spuriously got system_prompt_base: %v", emptyOut["system_prompt_base"])
	}

	// Idempotent: second call returns 0.
	n2, err := s.BackfillAgentDefSystemPromptBase(ctx)
	if err != nil {
		t.Fatalf("second backfill: %v", err)
	}
	if n2 != 0 {
		t.Errorf("idempotent? second pass backfilled %d rows, want 0", n2)
	}
}

// testRetentionPurgeDefVersions exercises the RFC BM retention store surface on
// the agent def-type (all 10 families share one uniform schema, so agent is
// representative). Setup: 5 versions under one (tenant, name); retire the 4
// oldest, then promote a RETIRED version as active. Each exclusion is made
// load-bearing:
//   - the ACTIVE version (rt-3, retired + active) must be excluded even though
//     it is retired + old — proving the NOT EXISTS active guard, not just the
//     retired filter, is what protects it;
//   - the keepLastN=1 newest qualifying version (rt-4) must survive;
//   - the LIVE version (rt-5) must never appear.
//
// Then DeleteDefVersions must remove exactly the listed rows and nothing else.
func testRetentionPurgeDefVersions(t *testing.T, s store.Store) {
	ctx := context.Background()
	const name = "retain-agent"
	ids := []string{"rt-1", "rt-2", "rt-3", "rt-4", "rt-5"}

	// 5 monotonic versions v1..v5 under one (tenant="", name).
	for _, id := range ids {
		if _, err := s.AgentDefCreate(ctx, mkDef(id, name, "")); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	// Retire the 4 oldest (rt-1..rt-4); rt-5 stays live.
	for _, id := range ids[:4] {
		if err := s.AgentDefSetRetired(ctx, id, true); err != nil {
			t.Fatalf("retire %s: %v", id, err)
		}
	}
	// Promote a RETIRED version (rt-3) as active — AFTER retiring, so the
	// retire-of-active clear-pointer path doesn't fire. This yields the
	// "ActiveRetired" corrupt-legacy state the active guard must survive.
	if err := s.AgentDefSetActive(ctx, "", name, "rt-3", "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote rt-3: %v", err)
	}

	future := time.Now().Add(time.Hour) // age cutoff in the future → all rows qualify by age
	got, err := s.ListPurgeableRetiredDefVersions(ctx, "agent", future, 1, 100)
	if err != nil {
		t.Fatalf("list purgeable: %v", err)
	}
	gotIDs := map[string]bool{}
	for _, r := range got {
		gotIDs[r.DefID] = true
		if r.DefType != "agent" {
			t.Errorf("ref.DefType = %q, want agent", r.DefType)
		}
		if r.Name != name {
			t.Errorf("ref.Name = %q, want %q", r.Name, name)
		}
		if len(r.Definition) == 0 {
			t.Errorf("ref %s: empty Definition (export would lose the body)", r.DefID)
		}
	}
	// Expected purgeable: rt-1, rt-2 only.
	want := map[string]bool{"rt-1": true, "rt-2": true}
	if !reflect.DeepEqual(gotIDs, want) {
		t.Fatalf("purgeable ids = %v, want %v (rt-3 active, rt-4 kept-by-N, rt-5 live)", gotIDs, want)
	}

	// DeleteDefVersions removes exactly those two.
	deleted, err := s.DeleteDefVersions(ctx, "agent", []string{"rt-1", "rt-2"})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if deleted != 2 {
		t.Errorf("deleted = %d, want 2", deleted)
	}
	// rt-1, rt-2 gone; rt-3, rt-4, rt-5 survive.
	for _, id := range []string{"rt-1", "rt-2"} {
		if _, err := s.AgentDefGet(ctx, id); err == nil {
			t.Errorf("%s still present after delete", id)
		}
	}
	for _, id := range []string{"rt-3", "rt-4", "rt-5"} {
		if _, err := s.AgentDefGet(ctx, id); err != nil {
			t.Errorf("%s wrongly deleted: %v", id, err)
		}
	}
	// A second list finds nothing new purgeable (rt-4 kept, rest gone/excluded).
	again, err := s.ListPurgeableRetiredDefVersions(ctx, "agent", future, 1, 100)
	if err != nil {
		t.Fatalf("list after delete: %v", err)
	}
	if len(again) != 0 {
		t.Errorf("after delete, still purgeable: %+v, want none", again)
	}

	// Empty id list is a no-op.
	if n, err := s.DeleteDefVersions(ctx, "agent", nil); err != nil || n != 0 {
		t.Errorf("delete empty = (%d, %v), want (0, nil)", n, err)
	}
	// Unknown def-type is rejected on BOTH methods (allowlist guard) — never a
	// silent no-op that would let a caller string reach SQL.
	if _, err := s.ListPurgeableRetiredDefVersions(ctx, "not_a_def_type", future, 1, 100); err == nil {
		t.Error("list with unknown def-type: want error, got nil")
	}
	if _, err := s.DeleteDefVersions(ctx, "not_a_def_type", []string{"x"}); err == nil {
		t.Error("delete with unknown def-type: want error, got nil")
	}

	// Parent-of-survivor exclusion (RFC BM leaf-only rule): a retired+old version
	// that is still the parent_def_id of a SURVIVING version must NOT be purgeable
	// — purging it would orphan the child's lineage and FK-violate on postgres
	// (parent_def_id REFERENCES <defs>(def_id)). Use a fresh name to isolate.
	const pname = "retain-lineage"
	if _, err := s.AgentDefCreate(ctx, mkDef("pa-1", pname, "")); err != nil {
		t.Fatalf("create pa-1: %v", err)
	}
	if _, err := s.AgentDefCreate(ctx, mkDef("pa-2", pname, "pa-1")); err != nil { // child of pa-1
		t.Fatalf("create pa-2: %v", err)
	}
	// Retire the PARENT (pa-1) only; pa-2 (child) stays live + becomes active.
	if err := s.AgentDefSetRetired(ctx, "pa-1", true); err != nil {
		t.Fatalf("retire pa-1: %v", err)
	}
	if err := s.AgentDefSetActive(ctx, "", pname, "pa-2", "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote pa-2: %v", err)
	}
	// keepLastN=0 so keep-N doesn't mask the parent-exclusion: pa-1 is retired,
	// old, non-active, beyond-N — purgeable ONLY the leaf rule protects it.
	pg, err := s.ListPurgeableRetiredDefVersions(ctx, "agent", future, 0, 100)
	if err != nil {
		t.Fatalf("list (lineage): %v", err)
	}
	for _, r := range pg {
		if r.DefID == "pa-1" {
			t.Errorf("pa-1 (retired parent of surviving pa-2) must NOT be purgeable — would orphan lineage / FK-violate")
		}
	}
}

// testRetentionPurgesRetiredHookDefVersionsKeepsActive: HookDefs were left off
// the retention allowlist, so a retired version was never purgeable and the
// def-type was an "unknown def type" error. hook_defs is a clone of teamdefs,
// so the shared query must apply unchanged on both backends: a retired, old,
// non-active version is listed and deleted; the active one survives.
func testRetentionPurgesRetiredHookDefVersionsKeepsActive(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Two versions with no lineage link, so only the retired/active rules decide.
	for _, id := range []string{"rh-1", "rh-2"} {
		if _, err := s.HookDefCreate(ctx, mkHookDef(id, "tenant-a", "guard", "")); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	if err := s.HookDefSetRetired(ctx, "rh-1", true); err != nil {
		t.Fatalf("retire rh-1: %v", err)
	}
	if err := s.HookDefSetActive(ctx, "tenant-a", "guard", "rh-2", "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote rh-2: %v", err)
	}

	future := time.Now().Add(time.Hour)
	got, err := s.ListPurgeableRetiredDefVersions(ctx, "hook", future, 0, 100)
	if err != nil {
		t.Fatalf("list purgeable hook: %v", err)
	}
	if len(got) != 1 || got[0].DefID != "rh-1" || got[0].DefType != "hook" ||
		got[0].TenantID != "tenant-a" || len(got[0].Definition) == 0 {
		t.Fatalf("purgeable hook refs = %+v, want exactly rh-1 (tenant-a, with its definition)", got)
	}
	n, err := s.DeleteDefVersions(ctx, "hook", []string{"rh-1"})
	if err != nil || n != 1 {
		t.Fatalf("delete hook = (%d, %v), want (1, nil)", n, err)
	}
	if _, err := s.HookDefGet(ctx, "rh-1"); err == nil {
		t.Error("rh-1 still present after delete")
	}
	if _, err := s.HookDefGetActive(ctx, "tenant-a", "guard"); err != nil {
		t.Errorf("active rh-2 lost: %v", err)
	}
}

// testRetentionKeepsHookDefVersionsPinnedByLiveRuns: a run records the HookDef
// versions it resolved in run_config.pinned_hooks.defs, and on resume after a
// pause fires exactly those — a version that no longer exists stops the run.
// So a retired, old, non-active, beyond-keep-N version that a paused (or still
// running) run pinned must not be purgeable, while the same kind of version
// pinned only by a finished run, or by nothing, still is. The runs table holds
// only HookDef pins, so an agent def with a colliding id is unaffected.
func testRetentionKeepsHookDefVersionsPinnedByLiveRuns(t *testing.T, s store.Store) {
	ctx := context.Background()
	const tenant, name = "tenant-p", "pinned-gate"
	// Five versions with no lineage link (each a fresh create, as when an
	// author replaces a hook rather than forking it), so only the retired,
	// active and pin rules decide. rp-5 is the active one.
	for _, id := range []string{"rp-1", "rp-2", "rp-3", "rp-4", "rp-5"} {
		if _, err := s.HookDefCreate(ctx, mkHookDef(id, tenant, name, "")); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	for _, id := range []string{"rp-1", "rp-2", "rp-3", "rp-4"} {
		if err := s.HookDefSetRetired(ctx, id, true); err != nil {
			t.Fatalf("retire %s: %v", id, err)
		}
	}
	if err := s.HookDefSetActive(ctx, tenant, name, "rp-5", "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote rp-5: %v", err)
	}
	// The same shape of retired, non-active agent def, under an id a live run
	// also names in its hook pins.
	for _, id := range []string{"rpa-1", "rpa-2"} {
		if _, err := s.AgentDefCreate(ctx, mkDef(id, "pinned-agent", "")); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	if err := s.AgentDefSetRetired(ctx, "rpa-1", true); err != nil {
		t.Fatalf("retire rpa-1: %v", err)
	}
	if err := s.AgentDefSetActive(ctx, "", "pinned-agent", "rpa-2", "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote rpa-2: %v", err)
	}

	pins := func(ids ...string) json.RawMessage {
		defs := map[string]string{}
		for i, id := range ids {
			defs[fmt.Sprintf("%s/%s@%d", tenant, name, i+1)] = id
		}
		b, _ := json.Marshal(map[string]any{"pinned_hooks": map[string]any{"agent": "fp", "defs": defs}})
		return b
	}
	sess, err := s.CreateSession(ctx, tenant, "a", "u")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	newRun := func(agentID string, cfg json.RawMessage) store.Run {
		run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: agentID, TenantID: tenant, RunConfig: cfg})
		if err != nil {
			t.Fatalf("create run %s: %v", agentID, err)
		}
		return run
	}
	// rp-1 (and the agent-def id rpa-1) pinned by a PAUSED run.
	paused := newRun("a_paused", pins("rp-1", "rpa-1"))
	if err := s.SetRunPauseState(ctx, paused.ID, store.PauseStatePaused); err != nil {
		t.Fatalf("pause: %v", err)
	}
	// rp-2 pinned by a run still RUNNING (it can be paused later).
	newRun("a_running", pins("rp-2"))
	// rp-3 pinned only by a FINISHED run: nothing can resume it.
	done := newRun("a_done", pins("rp-3"))
	if err := s.FinishRun(ctx, done.ID, store.RunCompleted, "end_turn", store.Usage{}, ""); err != nil {
		t.Fatalf("finish: %v", err)
	}
	// A live run whose pins are not the object shape resume reads names
	// nothing — and must not fail the sweep. rp-4 is otherwise unpinned.
	newRun("a_odd", json.RawMessage(`{"pinned_hooks":{"agent":"fp","defs":["rp-4"]}}`))

	future := time.Now().Add(time.Hour)
	got, err := s.ListPurgeableRetiredDefVersions(ctx, "hook", future, 0, 100)
	if err != nil {
		t.Fatalf("list purgeable hook: %v", err)
	}
	ids := map[string]bool{}
	for _, r := range got {
		ids[r.DefID] = true
	}
	if ids["rp-1"] {
		t.Error("rp-1 is purgeable while a paused run pins it — the run would fail closed on resume")
	}
	if ids["rp-2"] {
		t.Error("rp-2 is purgeable while a running run pins it")
	}
	if !ids["rp-3"] || !ids["rp-4"] || len(got) != 2 {
		t.Errorf("purgeable hook ids = %v, want exactly rp-3 (pinned only by a finished run) and rp-4 (unpinned)", ids)
	}

	agents, err := s.ListPurgeableRetiredDefVersions(ctx, "agent", future, 0, 100)
	if err != nil {
		t.Fatalf("list purgeable agent: %v", err)
	}
	if len(agents) != 1 || agents[0].DefID != "rpa-1" {
		t.Errorf("purgeable agent refs = %+v, want exactly rpa-1 — hook pins must not protect another def kind", agents)
	}

	// Once the paused run ends, its pin no longer protects the version.
	if err := s.SetRunPauseState(ctx, paused.ID, store.PauseStateRunning); err != nil {
		t.Fatalf("unpause: %v", err)
	}
	if err := s.FinishRun(ctx, paused.ID, store.RunCancelled, "cancelled", store.Usage{}, ""); err != nil {
		t.Fatalf("finish paused: %v", err)
	}
	got, err = s.ListPurgeableRetiredDefVersions(ctx, "hook", future, 0, 100)
	if err != nil {
		t.Fatalf("list purgeable hook (after finish): %v", err)
	}
	ids = map[string]bool{}
	for _, r := range got {
		ids[r.DefID] = true
	}
	if !ids["rp-1"] {
		t.Errorf("purgeable hook ids = %v after the pinning run finished, want rp-1 included", ids)
	}
}

// ---- v0.8.22 SkillDef contract tests ----
//
// Direct mirror of the AgentDef tests above. Same invariants:
// monotonic versioning under contention, append-only definition
// column, idempotent active pointer, reversible retire flag.

func mkSkillDef(id, name string, parent string) store.SkillDefRow {
	return store.SkillDefRow{
		DefID:       id,
		Name:        name,
		ParentDefID: parent,
		Definition:  json.RawMessage(`{"body":"## Skill body","description":"test row"}`),
		Description: "test row",
	}
}

func testSkillDefCreateAndGet(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, err := s.SkillDefCreate(ctx, mkSkillDef("sd-1", "skill-alpha", ""))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if row.Version != 1 {
		t.Errorf("first version = %d, want 1", row.Version)
	}
	got, err := s.SkillDefGet(ctx, "sd-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "skill-alpha" || got.Version != 1 {
		t.Errorf("got %+v", got)
	}
	if got.CreatedAt.IsZero() {
		t.Error("created_at not populated")
	}
}

func testSkillDefVersionMonotonicUnderContention(t *testing.T, s store.Store) {
	ctx := context.Background()
	const G = 50
	const Per = 5
	var wg sync.WaitGroup
	errs := make(chan error, G*Per)
	for g := 0; g < G; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < Per; i++ {
				id := fmt.Sprintf("sd-%d-%d", g, i)
				_, err := s.SkillDefCreate(ctx, mkSkillDef(id, "skill-race", ""))
				if err != nil {
					errs <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("create error: %v", err)
	}
	rows, err := s.SkillDefListByName(ctx, "skill-race")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != G*Per {
		t.Fatalf("got %d versions, want %d", len(rows), G*Per)
	}
	versions := make(map[int]bool, len(rows))
	for _, r := range rows {
		if versions[r.Version] {
			t.Errorf("duplicate version %d", r.Version)
		}
		versions[r.Version] = true
	}
	for v := 1; v <= G*Per; v++ {
		if !versions[v] {
			t.Errorf("missing version %d", v)
		}
	}
}

func testSkillDefParallelForksDistinctVersions(t *testing.T, s store.Store) {
	ctx := context.Background()
	parent, err := s.SkillDefCreate(ctx, mkSkillDef("sd-p-1", "skill-forkparent", ""))
	if err != nil {
		t.Fatal(err)
	}
	const N = 10
	var wg sync.WaitGroup
	errs := make(chan error, N)
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := s.SkillDefCreate(ctx, mkSkillDef(fmt.Sprintf("sd-f-%d", i), "skill-forkparent", parent.DefID))
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("fork: %v", err)
	}
	children, err := s.SkillDefListChildren(ctx, parent.DefID)
	if err != nil {
		t.Fatal(err)
	}
	if len(children) != N {
		t.Errorf("got %d children, want %d", len(children), N)
	}
	versions := make(map[int]bool)
	for _, c := range children {
		if versions[c.Version] {
			t.Errorf("duplicate child version %d", c.Version)
		}
		versions[c.Version] = true
		if c.ParentDefID != parent.DefID {
			t.Errorf("child %s has wrong parent: %s", c.DefID, c.ParentDefID)
		}
	}
}

func testSkillDefAppendOnlyDefinition(t *testing.T, s store.Store) {
	ctx := context.Background()
	original := mkSkillDef("sd-immutable-1", "skill-frozen", "")
	original.Definition = json.RawMessage(`{"body":"original"}`)
	row, err := s.SkillDefCreate(ctx, original)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.SkillDefGet(ctx, row.DefID)
	if err != nil {
		t.Fatal(err)
	}
	if !jsonEqual(got.Definition, `{"body":"original"}`) {
		t.Errorf("definition: got %s, want original", got.Definition)
	}
}

func testSkillDefActivePointerIdempotent(t *testing.T, s store.Store) {
	ctx := context.Background()
	a, err := s.SkillDefCreate(ctx, mkSkillDef("sd-a", "skill-promo", ""))
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.SkillDefCreate(ctx, mkSkillDef("sd-b", "skill-promo", ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SkillDefSetActive(ctx, "", "skill-promo", a.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if err := s.SkillDefSetActive(ctx, "", "skill-promo", b.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if err := s.SkillDefSetActive(ctx, "", "skill-promo", a.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	got, err := s.SkillDefGetActive(ctx, "", "skill-promo")
	if err != nil {
		t.Fatal(err)
	}
	if got.DefID != a.DefID {
		t.Errorf("active = %s, want %s", got.DefID, a.DefID)
	}
}

func testSkillDefRetireReversible(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, err := s.SkillDefCreate(ctx, mkSkillDef("sd-r-1", "skill-retireagent", ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SkillDefSetRetired(ctx, row.DefID, true); err != nil {
		t.Fatal(err)
	}
	got, _ := s.SkillDefGet(ctx, row.DefID)
	if !got.Retired {
		t.Error("retire(true) didn't stick")
	}
	if err := s.SkillDefSetRetired(ctx, row.DefID, false); err != nil {
		t.Fatal(err)
	}
	got, _ = s.SkillDefGet(ctx, row.DefID)
	if got.Retired {
		t.Error("retire(false) didn't reverse")
	}
	rows, _ := s.SkillDefListByName(ctx, "skill-retireagent")
	if len(rows) != 1 {
		t.Errorf("list after retire toggle: got %d, want 1", len(rows))
	}
}

func testSkillDefStaticFallback(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, err := s.SkillDefGetActive(ctx, "", "no-such-skill-name")
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("got %v, want *ErrNotFound", err)
	}
}

// testSkillDefTenantIsolation pins the RFC N boundary: the SAME skill
// name registered under two tenants must resolve to each tenant's OWN
// definition + active pointer — no cross-tenant clobber, no cross-tenant
// read. Skills have no dynamic tier (static skills.Set + the substrate
// only), so this covers skill_defs + skill_def_active + the cross-tenant
// promote refusal.
//
// FAIL-BEFORE: on the pre-migration schema (skill_def_active PK = (name),
// skill_defs UNIQUE = (name, version)), tenant B's writes overwrite
// tenant A's (last-writer-wins on the single global pointer), so the
// GetActive(A) assertion reads back B's def_id and the test fails. The
// composite (tenant_id, name) PK is what makes the two rows coexist.
func testSkillDefTenantIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	const name = "summarize-skill"

	aDef := mkSkillDef("sti-a", name, "")
	aDef.TenantID = "tenant-a"
	aDef.Definition = json.RawMessage(`{"body":"A"}`)
	aRow, err := s.SkillDefCreate(ctx, aDef)
	if err != nil {
		t.Fatalf("create A: %v", err)
	}

	bDef := mkSkillDef("sti-b", name, "")
	bDef.TenantID = "tenant-b"
	bDef.Definition = json.RawMessage(`{"body":"B"}`)
	bRow, err := s.SkillDefCreate(ctx, bDef)
	if err != nil {
		t.Fatalf("create B: %v", err)
	}

	if err := s.SkillDefSetActive(ctx, "tenant-a", name, aRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote A: %v", err)
	}
	if err := s.SkillDefSetActive(ctx, "tenant-b", name, bRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote B: %v", err)
	}

	gotA, err := s.SkillDefGetActive(ctx, "tenant-a", name)
	if err != nil {
		t.Fatalf("get active A: %v", err)
	}
	if gotA.DefID != aRow.DefID || gotA.TenantID != "tenant-a" || !jsonEqual(gotA.Definition, `{"body":"A"}`) {
		t.Errorf("tenant-a clobbered: got def_id=%q tenant=%q def=%s, want A's own def",
			gotA.DefID, gotA.TenantID, gotA.Definition)
	}

	gotB, err := s.SkillDefGetActive(ctx, "tenant-b", name)
	if err != nil {
		t.Fatalf("get active B: %v", err)
	}
	if gotB.DefID != bRow.DefID || gotB.TenantID != "tenant-b" || !jsonEqual(gotB.Definition, `{"body":"B"}`) {
		t.Errorf("tenant-b clobbered: got def_id=%q tenant=%q def=%s, want B's own def",
			gotB.DefID, gotB.TenantID, gotB.Definition)
	}

	// A def can only be promoted within its own tenant — promoting A's
	// def under tenant-b must be refused.
	if err := s.SkillDefSetActive(ctx, "tenant-b", name, aRow.DefID, "", store.DefPromoter{}); err == nil {
		t.Error("cross-tenant promote (A's def under tenant-b) unexpectedly succeeded")
	}
}

func testSkillDefContentSHA256RoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := mkSkillDef("sd-hash", "skill-alpha-hash", "")
	row.ContentSHA256 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	written, err := s.SkillDefCreate(ctx, row)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if written.ContentSHA256 != row.ContentSHA256 {
		t.Errorf("write echo: got %q, want %q", written.ContentSHA256, row.ContentSHA256)
	}
	got, err := s.SkillDefGet(ctx, "sd-hash")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ContentSHA256 != row.ContentSHA256 {
		t.Errorf("get: ContentSHA256 = %q, want %q", got.ContentSHA256, row.ContentSHA256)
	}

	plain, err := s.SkillDefCreate(ctx, mkSkillDef("sd-no-hash", "skill-alpha-no-hash", ""))
	if err != nil {
		t.Fatalf("create no-hash: %v", err)
	}
	if plain.ContentSHA256 != "" {
		t.Errorf("hashless row: got %q, want empty", plain.ContentSHA256)
	}
}

func testBackfillSkillDefContentSHA256(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i, name := range []string{"skill-bf-a", "skill-bf-b"} {
		if _, err := s.SkillDefCreate(ctx, mkSkillDef(fmt.Sprintf("sd-bf-%d", i), name, "")); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	signFn := func(name string, def []byte) (string, error) {
		return "sha256:" + name + "-hash", nil
	}
	n, err := s.BackfillSkillDefContentSHA256(ctx, signFn)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if n != 2 {
		t.Errorf("backfilled %d rows, want 2", n)
	}
	got, _ := s.SkillDefGet(ctx, "sd-bf-0")
	if got.ContentSHA256 != "sha256:skill-bf-a-hash" {
		t.Errorf("backfill hash = %q", got.ContentSHA256)
	}
}

// testSkillDefSnapshotReadEmpty verifies the two snapshot reads
// return empty (not error) on a store with no skill_defs rows.
// Mirrors the implicit behaviour the AgentDef snapshot reads rely
// on. Also smoke-checks the restore round-trip for one row.
func testSkillDefSnapshotReadEmpty(t *testing.T, s store.Store) {
	ctx := context.Background()
	rows, err := s.SnapshotReadSkillDefs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Errorf("expected empty, got %d rows", len(rows))
	}
	ptrs, err := s.SnapshotReadSkillDefActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ptrs) != 0 {
		t.Errorf("expected empty, got %d pointers", len(ptrs))
	}
	// Restore round-trip: write one row + active pointer, read back.
	row := mkSkillDef("snap-sd-1", "snap-skill", "")
	row.Version = 7
	row.CreatedAt = time.Now().UTC().Truncate(time.Second)
	inserted, err := s.SnapshotRestoreSkillDef(ctx, row)
	if err != nil {
		t.Fatal(err)
	}
	if !inserted {
		t.Error("first restore didn't insert")
	}
	// Idempotent — second restore is silent.
	inserted2, err := s.SnapshotRestoreSkillDef(ctx, row)
	if err != nil {
		t.Fatal(err)
	}
	if inserted2 {
		t.Error("second restore reported inserted; want idempotent")
	}
	_, err = s.SnapshotRestoreSkillDefActive(ctx, store.SkillDefActiveEntry{
		Name:       row.Name,
		DefID:      row.DefID,
		PromotedAt: time.Now().UTC().Truncate(time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, _ = s.SnapshotReadSkillDefs(ctx)
	if len(rows) != 1 {
		t.Errorf("after restore: %d rows", len(rows))
	}
	ptrs, _ = s.SnapshotReadSkillDefActive(ctx)
	if len(ptrs) != 1 {
		t.Errorf("after restore: %d pointers", len(ptrs))
	}
}

// ---- TeamDef contract tests ----
//
// Direct mirror of the SkillDef tests above. Same invariants:
// monotonic versioning under contention, idempotent active pointer,
// reversible retire flag, per-tenant isolation, content-hash
// round-trip. The Definition payload is an opaque workflow-graph blob.

func mkTeamDef(id, name string, parent string) store.TeamDefRow {
	return store.TeamDefRow{
		DefID:       id,
		Name:        name,
		ParentDefID: parent,
		Definition:  json.RawMessage(`{"graph":{"nodes":["a"]},"description":"test row"}`),
		Description: "test row",
	}
}

// testTeamDefListNamesLiveCount mirrors the skill live-count test for teams:
// VersionCount counts every version, LiveVersionCount excludes retired, and
// ActiveRetired is true when the active pointer references a retired def. Drives
// the Web UI Library "Hide retired" filter for the teams tab.
func testTeamDefListNamesLiveCount(t *testing.T, s store.Store) {
	ctx := context.Background()
	v1, err := s.TeamDefCreate(ctx, mkTeamDef("tlc-1", "tlc-team", ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.TeamDefCreate(ctx, mkTeamDef("tlc-2", "tlc-team", v1.DefID)); err != nil {
		t.Fatal(err)
	}
	if err := s.TeamDefSetRetired(ctx, v1.DefID, true); err != nil {
		t.Fatal(err)
	}
	find := func() store.TeamDefNameSummary {
		rows, lerr := s.TeamDefListNames(ctx)
		if lerr != nil {
			t.Fatal(lerr)
		}
		for _, r := range rows {
			if r.Name == "tlc-team" && r.TenantID == "" {
				return r
			}
		}
		t.Fatal("tlc-team not in list")
		return store.TeamDefNameSummary{}
	}
	sum := find()
	if sum.VersionCount != 2 {
		t.Errorf("VersionCount = %d, want 2 (retired rows still counted)", sum.VersionCount)
	}
	if sum.LiveVersionCount != 1 {
		t.Errorf("LiveVersionCount = %d, want 1 (retired excluded)", sum.LiveVersionCount)
	}
	// Pointing active at the retired v1 surfaces ActiveRetired.
	if err := s.TeamDefSetActive(ctx, "", "tlc-team", v1.DefID, "", store.TeamDefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if !find().ActiveRetired {
		t.Errorf("ActiveRetired = false, want true (active points at a retired def)")
	}
}

// testTeamDefListNames groups the team name-list contracts on one store: their
// team names do not overlap, and one table entry keeps Run's table in its
// length budget.
func testTeamDefListNames(t *testing.T, s store.Store) {
	t.Run("LiveCount", func(t *testing.T) { testTeamDefListNamesLiveCount(t, s) })
	t.Run("ActiveSource", func(t *testing.T) { testTeamDefListNamesActiveSource(t, s) })
}

// testTeamDefListNamesActiveSource: a name whose shared-tier active version the
// configuration wrote (bootstrapped_from_static, RFC GS) is listed with
// ActiveSource "config"; an API-made active version, a tenant's own version of
// the same flag, and a config version that is not active are not.
func testTeamDefListNamesActiveSource(t *testing.T, s store.Store) {
	ctx := context.Background()
	mk := func(id, name, tenant, parent string, fromConfig bool) store.TeamDefRow {
		r := mkTeamDef(id, name, parent)
		r.TenantID = tenant
		r.BootstrappedFromStatic = fromConfig
		row, err := s.TeamDefCreate(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	cfgV1 := mk("tas-cfg-1", "tas-config", "", "", true)
	if err := s.TeamDefSetActive(ctx, "", "tas-config", cfgV1.DefID, "", store.TeamDefPromoter{}); err != nil {
		t.Fatal(err)
	}
	api := mk("tas-api-1", "tas-api", "", "", false)
	if err := s.TeamDefSetActive(ctx, "", "tas-api", api.DefID, "", store.TeamDefPromoter{}); err != nil {
		t.Fatal(err)
	}
	// The configured version superseded by an API one: the active one decides.
	mk("tas-old-1", "tas-moved", "", "", true)
	moved := mk("tas-old-2", "tas-moved", "", "", false)
	if err := s.TeamDefSetActive(ctx, "", "tas-moved", moved.DefID, "", store.TeamDefPromoter{}); err != nil {
		t.Fatal(err)
	}
	acme := mk("tas-acme-1", "tas-config", "acme", "", true)
	if err := s.TeamDefSetActive(ctx, "acme", "tas-config", acme.DefID, "", store.TeamDefPromoter{}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.TeamDefListNames(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"/tas-config": store.TeamDefSourceConfig, "/tas-api": "", "/tas-moved": "", "acme/tas-config": ""}
	for _, r := range rows {
		key := r.TenantID + "/" + r.Name
		if w, ok := want[key]; ok {
			if r.ActiveSource != w {
				t.Errorf("%s: ActiveSource = %q, want %q", key, r.ActiveSource, w)
			}
			delete(want, key)
		}
	}
	if len(want) != 0 {
		t.Errorf("not listed: %v", want)
	}
}

func testTeamDefCreateAndGet(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, err := s.TeamDefCreate(ctx, mkTeamDef("td-1", "team-alpha", ""))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if row.Version != 1 {
		t.Errorf("first version = %d, want 1", row.Version)
	}
	got, err := s.TeamDefGet(ctx, "td-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "team-alpha" || got.Version != 1 {
		t.Errorf("got %+v", got)
	}
	if got.CreatedAt.IsZero() {
		t.Error("created_at not populated")
	}
}

func testTeamDefVersionMonotonicUnderContention(t *testing.T, s store.Store) {
	ctx := context.Background()
	const G = 50
	const Per = 5
	var wg sync.WaitGroup
	errs := make(chan error, G*Per)
	for g := 0; g < G; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < Per; i++ {
				id := fmt.Sprintf("td-%d-%d", g, i)
				_, err := s.TeamDefCreate(ctx, mkTeamDef(id, "team-race", ""))
				if err != nil {
					errs <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("create error: %v", err)
	}
	rows, err := s.TeamDefListByName(ctx, "team-race")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != G*Per {
		t.Fatalf("got %d versions, want %d", len(rows), G*Per)
	}
	versions := make(map[int]bool, len(rows))
	for _, r := range rows {
		if versions[r.Version] {
			t.Errorf("duplicate version %d", r.Version)
		}
		versions[r.Version] = true
	}
	for v := 1; v <= G*Per; v++ {
		if !versions[v] {
			t.Errorf("missing version %d", v)
		}
	}
}

func testTeamDefActivePointerIdempotent(t *testing.T, s store.Store) {
	ctx := context.Background()
	a, err := s.TeamDefCreate(ctx, mkTeamDef("td-a", "team-promo", ""))
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.TeamDefCreate(ctx, mkTeamDef("td-b", "team-promo", ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.TeamDefSetActive(ctx, "", "team-promo", a.DefID, "", store.TeamDefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if err := s.TeamDefSetActive(ctx, "", "team-promo", b.DefID, "", store.TeamDefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if err := s.TeamDefSetActive(ctx, "", "team-promo", a.DefID, "", store.TeamDefPromoter{}); err != nil {
		t.Fatal(err)
	}
	got, err := s.TeamDefGetActive(ctx, "", "team-promo")
	if err != nil {
		t.Fatal(err)
	}
	if got.DefID != a.DefID {
		t.Errorf("active = %s, want %s", got.DefID, a.DefID)
	}
}

// testTeamDefActivePointerCarriesItsPromoter: the promoter's confinement rides
// the active pointer — on the name listing the subscription sweep reads and on
// the snapshot read — every promote replaces it, and a pointer restored without
// one (promoted before the capture existed) reads back as NOT captured rather
// than as unrestricted. A NULL read as false would arm every pre-existing team
// unrestricted, which is the defect the capture closes.
func testTeamDefActivePointerCarriesItsPromoter(t *testing.T, s store.Store) {
	ctx := context.Background()
	confined := store.TeamDefPromoter{OperatorKeyRestricted: true, Isolated: true}
	activePromoter := func(name string) (*store.TeamDefPromoter, *store.TeamDefPromoter) {
		t.Helper()
		names, err := s.TeamDefListNames(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var listed *store.TeamDefPromoter
		found := false
		for _, n := range names {
			if n.Name == name {
				listed, found = n.ActivePromoter, true
			}
		}
		if !found {
			t.Fatalf("team %q not in the name listing", name)
		}
		entries, err := s.SnapshotReadTeamDefActive(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name == name {
				return listed, e.Promoter
			}
		}
		t.Fatalf("team %q has no active pointer on the snapshot read", name)
		return nil, nil
	}
	same := func(got *store.TeamDefPromoter, want store.TeamDefPromoter) bool {
		return got != nil && *got == want
	}

	row, err := s.TeamDefCreate(ctx, mkTeamDef("td-prom-1", "team-promoter", ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.TeamDefSetActive(ctx, "", "team-promoter", row.DefID, "a_promoter", confined); err != nil {
		t.Fatal(err)
	}
	if listed, snap := activePromoter("team-promoter"); !same(listed, confined) || !same(snap, confined) {
		t.Errorf("after a confined promote: listed %+v, snapshot %+v, want %+v on both", listed, snap, confined)
	}
	// A re-promote by an unconfined caller replaces the capture — it is the
	// latest promoter, not the first, who put the team in service.
	if err := s.TeamDefSetActive(ctx, "", "team-promoter", row.DefID, "a_admin", store.TeamDefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if listed, snap := activePromoter("team-promoter"); !same(listed, store.TeamDefPromoter{}) || !same(snap, store.TeamDefPromoter{}) {
		t.Errorf("after an unconfined re-promote: listed %+v, snapshot %+v, want a captured zero on both", listed, snap)
	}

	// A pointer with no capture — the shape of one promoted before it existed.
	legacy, err := s.TeamDefCreate(ctx, mkTeamDef("td-prom-legacy", "team-legacy-promoter", ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SnapshotRestoreTeamDefActive(ctx, store.TeamDefActiveEntry{
		Name: "team-legacy-promoter", DefID: legacy.DefID, PromotedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if listed, snap := activePromoter("team-legacy-promoter"); listed != nil || snap != nil {
		t.Errorf("an uncaptured pointer reads as listed %+v, snapshot %+v, want nil on both (not captured)", listed, snap)
	}
	// Restoring a captured entry keeps it.
	restored, err := s.TeamDefCreate(ctx, mkTeamDef("td-prom-restored", "team-restored-promoter", ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SnapshotRestoreTeamDefActive(ctx, store.TeamDefActiveEntry{
		Name: "team-restored-promoter", DefID: restored.DefID, PromotedAt: time.Now(), Promoter: &confined,
	}); err != nil {
		t.Fatal(err)
	}
	if listed, snap := activePromoter("team-restored-promoter"); !same(listed, confined) || !same(snap, confined) {
		t.Errorf("a restored capture reads as listed %+v, snapshot %+v, want %+v", listed, snap, confined)
	}
	// Promoting the uncaptured team again captures it.
	if err := s.TeamDefSetActive(ctx, "", "team-legacy-promoter", legacy.DefID, "a_admin", confined); err != nil {
		t.Fatal(err)
	}
	if listed, _ := activePromoter("team-legacy-promoter"); !same(listed, confined) {
		t.Errorf("after re-promoting an uncaptured pointer: listed %+v, want %+v", listed, confined)
	}
}

func testTeamDefRetireReversible(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, err := s.TeamDefCreate(ctx, mkTeamDef("td-r-1", "team-retireagent", ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.TeamDefSetRetired(ctx, row.DefID, true); err != nil {
		t.Fatal(err)
	}
	got, _ := s.TeamDefGet(ctx, row.DefID)
	if !got.Retired {
		t.Error("retire(true) didn't stick")
	}
	if err := s.TeamDefSetRetired(ctx, row.DefID, false); err != nil {
		t.Fatal(err)
	}
	got, _ = s.TeamDefGet(ctx, row.DefID)
	if got.Retired {
		t.Error("retire(false) didn't reverse")
	}
	rows, _ := s.TeamDefListByName(ctx, "team-retireagent")
	if len(rows) != 1 {
		t.Errorf("list after retire toggle: got %d, want 1", len(rows))
	}
}

// testTeamDefDelete: delete removes ALL versions of a name + its active pointer,
// scoped to the tenant, leaving other teams untouched; re-delete is a no-op.
func testTeamDefDelete(t *testing.T, s store.Store) {
	ctx := context.Background()
	v1, err := s.TeamDefCreate(ctx, mkTeamDef("tdel-1", "team-del", ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.TeamDefCreate(ctx, mkTeamDef("tdel-2", "team-del", v1.DefID)); err != nil {
		t.Fatal(err)
	}
	if err := s.TeamDefSetActive(ctx, "", "team-del", v1.DefID, "", store.TeamDefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TeamDefCreate(ctx, mkTeamDef("tkeep-1", "team-keep", "")); err != nil {
		t.Fatal(err)
	}

	deleted, err := s.TeamDefDelete(ctx, "", "team-del")
	if err != nil {
		t.Fatal(err)
	}
	if !deleted {
		t.Fatal("delete reported nothing removed")
	}
	if rows, _ := s.TeamDefListByName(ctx, "team-del"); len(rows) != 0 {
		t.Errorf("after delete: %d versions remain, want 0", len(rows))
	}
	if _, err := s.TeamDefGetActive(ctx, "", "team-del"); err == nil {
		t.Error("after delete: active pointer still resolves")
	}
	if rows, _ := s.TeamDefListByName(ctx, "team-keep"); len(rows) != 1 {
		t.Errorf("bystander team-keep: %d versions, want 1", len(rows))
	}
	// Re-deleting a now-missing team → (false, nil).
	if d, err := s.TeamDefDelete(ctx, "", "team-del"); err != nil || d {
		t.Errorf("re-delete: got (%v,%v), want (false,nil)", d, err)
	}
}

// testTeamDefDeleteDropsItsOwnChannels: deleting a team drops the messages and
// cursors of its own channels (stored under "_team/<team>/") in its tenant,
// in the same transaction — and nothing else: not another tenant's, not a team
// whose name extends this one's, not a name a LIKE wildcard would match.
func testTeamDefDeleteDropsItsOwnChannels(t *testing.T, s store.Store) {
	ctx := context.Background()
	if _, err := s.TeamDefCreate(ctx, store.TeamDefRow{DefID: "tdch-1", Name: "team-ch", TenantID: "acme",
		Definition: json.RawMessage(`{"entry":"a"}`)}); err != nil {
		t.Fatal(err)
	}
	own := store.TeamChannelName("team-ch", "events")
	type key struct{ tenant, channel string }
	seed := []key{
		{"acme", own},
		{"acme", store.TeamChannelName("team-ch", "verdicts")},
		{"other", own}, // another tenant's team of the same name
		{"acme", store.TeamChannelName("team-chx", "events")}, // a name that extends this one
		{"acme", "xteam/team-ch/events"},                      // "_" as a LIKE wildcard would match it
		{"acme", "events"},                                    // an ordinary channel
	}
	for _, k := range seed {
		if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{Channel: k.channel, TenantID: k.tenant,
			Scope: store.MemoryScopeTenant, Payload: json.RawMessage(`{}`)}, 0); err != nil {
			t.Fatalf("publish %v: %v", k, err)
		}
		msgs, err := s.ChannelPeek(ctx, k.tenant, k.channel, store.MemoryScopeTenant, "", "", 1)
		if err != nil || len(msgs) != 1 {
			t.Fatalf("peek %v: %v %v", k, msgs, err)
		}
		if err := s.ChannelAck(ctx, k.tenant, k.channel, store.MemoryScopeTenant, "",
			store.EncodeChannelCursor(msgs[0].VisibleAt, msgs[0].ID)); err != nil {
			t.Fatalf("ack %v: %v", k, err)
		}
	}
	if deleted, err := s.TeamDefDelete(ctx, "acme", "team-ch"); err != nil || !deleted {
		t.Fatalf("delete: %v %v", deleted, err)
	}
	for i, k := range seed {
		msgs, err := s.ChannelPeek(ctx, k.tenant, k.channel, store.MemoryScopeTenant, "", "", 10)
		if err != nil {
			t.Fatal(err)
		}
		cur, err := s.ChannelCommittedCursor(ctx, k.tenant, k.channel, store.MemoryScopeTenant, "")
		if err != nil {
			t.Fatal(err)
		}
		gone := i < 2
		if gone && (len(msgs) != 0 || cur != "") {
			t.Errorf("%v: the team's own channel kept %d message(s), cursor %q", k, len(msgs), cur)
		}
		if !gone && (len(msgs) != 1 || cur == "") {
			t.Errorf("%v: a bystander lost its message or cursor (%d, %q)", k, len(msgs), cur)
		}
	}
}

// testTeamDefDeletePurgesOnlyAnExistingTeamsOwnChannels: the purge runs only
// when the delete removed the team, and matches exactly that team's channels —
// "_team/<team>/<one segment>" — never a name that is not a team of the
// tenant, a team whose name extends it, or a legacy multi-segment team's
// prefix (which overlaps its first segment's team).
func testTeamDefDeletePurgesOnlyAnExistingTeamsOwnChannels(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i, name := range []string{"a", "a-x", "a/x"} {
		if _, err := s.TeamDefCreate(ctx, store.TeamDefRow{DefID: fmt.Sprintf("tdpx-%d", i), Name: name, TenantID: "acme",
			Definition: json.RawMessage(`{"entry":"a"}`)}); err != nil {
			t.Fatal(err)
		}
	}
	type key struct{ tenant, channel string }
	seed := []key{
		{"acme", "_team/a/events"},     // team a's own
		{"acme", "_team/a-x/events"},   // a team whose name extends "a"
		{"acme", "_team/a/x/events"},   // under legacy team "a/x"'s prefix
		{"acme", "_team/ghost/events"}, // no team "ghost" exists
		{"other", "_team/a/events"},    // tenant other has no team "a"
	}
	for _, k := range seed {
		if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{Channel: k.channel, TenantID: k.tenant,
			Scope: store.MemoryScopeTenant, Payload: json.RawMessage(`{}`)}, 0); err != nil {
			t.Fatalf("publish %v: %v", k, err)
		}
		msgs, err := s.ChannelPeek(ctx, k.tenant, k.channel, store.MemoryScopeTenant, "", "", 1)
		if err != nil || len(msgs) != 1 {
			t.Fatalf("peek %v: %v %v", k, msgs, err)
		}
		if err := s.ChannelAck(ctx, k.tenant, k.channel, store.MemoryScopeTenant, "",
			store.EncodeChannelCursor(msgs[0].VisibleAt, msgs[0].ID)); err != nil {
			t.Fatalf("ack %v: %v", k, err)
		}
	}
	kept := func(k key) bool {
		msgs, err := s.ChannelPeek(ctx, k.tenant, k.channel, store.MemoryScopeTenant, "", "", 10)
		if err != nil {
			t.Fatal(err)
		}
		cur, err := s.ChannelCommittedCursor(ctx, k.tenant, k.channel, store.MemoryScopeTenant, "")
		if err != nil {
			t.Fatal(err)
		}
		return len(msgs) == 1 && cur != ""
	}
	// Deletes that remove no team purge nothing.
	for _, d := range []key{{"acme", "ghost"}, {"other", "a"}} {
		if deleted, err := s.TeamDefDelete(ctx, d.tenant, d.channel); err != nil || deleted {
			t.Fatalf("delete %v of no team: (%v, %v), want (false, nil)", d, deleted, err)
		}
	}
	for _, k := range seed {
		if !kept(k) {
			t.Errorf("deleting no team purged %v", k)
		}
	}
	// A legacy multi-segment team purges nothing, not team a's channels.
	if deleted, err := s.TeamDefDelete(ctx, "acme", "a/x"); err != nil || !deleted {
		t.Fatalf("delete legacy a/x: (%v, %v)", deleted, err)
	}
	for _, k := range seed {
		if !kept(k) {
			t.Errorf("deleting legacy team a/x purged %v", k)
		}
	}
	// Team a's own channel, and nothing else.
	if deleted, err := s.TeamDefDelete(ctx, "acme", "a"); err != nil || !deleted {
		t.Fatalf("delete a: (%v, %v)", deleted, err)
	}
	for i, k := range seed {
		if want := i != 0; kept(k) != want {
			t.Errorf("after deleting team a: %v kept=%v, want %v", k, !want, want)
		}
	}
}

// testTeamDefDeletePurgesEveryScopeAndTableItsWritersFill writes a team's own
// channels the way the runtime does — in the shapes the channel writer stores
// (channels.StorePublisher; its own tests pin those shapes), in the team's
// tenant, under each scope such a channel may have (tenant: scope_id "";
// user: one per user), with cursors, and with hook progress (no team channel
// carries hooks today; the table is purged anyway) — then deletes the team and
// asserts no row of it is left in any table, and that another team's and
// another tenant's rows are untouched.
func testTeamDefDeletePurgesEveryScopeAndTableItsWritersFill(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, row := range []store.TeamDefRow{
		{DefID: "tdw-1", Name: "team-w", TenantID: "acme"},
		{DefID: "tdw-2", Name: "team-v", TenantID: "acme"},
		{DefID: "tdw-3", Name: "team-w", TenantID: "other"},
	} {
		row.Definition = json.RawMessage(`{"entry":"a"}`)
		if _, err := s.TeamDefCreate(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	gated := func(team string) string { return store.TeamChannelName(team, "gated") }
	// write stores a message as the channel writer does: delivered now, or —
	// on a channel whose hooks are on (gated) — held at the hook instant,
	// naming the tenant whose hooks decide it.
	write := func(m store.ChannelMessage) error {
		m.Payload, m.PublishedByUserID = json.RawMessage(`{}`), "w"
		if m.Channel == gated("team-w") || m.Channel == gated("team-v") {
			m.VisibleAt, m.HookTenant = store.ChannelHookHeldVisibleAt(), m.TenantID
		}
		_, _, err := s.ChannelPublish(ctx, m, 0)
		return err
	}
	type key struct {
		tenant, team, local string
		scope               store.MemoryScope
		scopeID             string
	}
	var keys []key
	for _, tt := range []struct{ tenant, team string }{{"acme", "team-w"}, {"acme", "team-v"}, {"other", "team-w"}} {
		keys = append(keys,
			key{tt.tenant, tt.team, "events", store.MemoryScopeTenant, ""},
			key{tt.tenant, tt.team, "verdicts", store.MemoryScopeUser, "alice"},
			key{tt.tenant, tt.team, "verdicts", store.MemoryScopeUser, "bob"},
		)
	}
	for _, k := range keys {
		name := store.TeamChannelName(k.team, k.local)
		if err := write(store.ChannelMessage{Channel: name, TenantID: k.tenant, Scope: k.scope, ScopeID: k.scopeID}); err != nil {
			t.Fatalf("write %v: %v", k, err)
		}
		msgs, err := s.ChannelPeek(ctx, k.tenant, name, k.scope, k.scopeID, "", 1)
		if err != nil || len(msgs) != 1 {
			t.Fatalf("peek %v: %v %v", k, msgs, err)
		}
		if err := s.ChannelAck(ctx, k.tenant, name, k.scope, k.scopeID, store.EncodeChannelCursor(msgs[0].VisibleAt, msgs[0].ID)); err != nil {
			t.Fatalf("ack %v: %v", k, err)
		}
	}
	for _, team := range []string{"team-w", "team-v"} {
		if err := write(store.ChannelMessage{Channel: gated(team), TenantID: "acme", Scope: store.MemoryScopeTenant}); err != nil {
			t.Fatalf("write gated: %v", err)
		}
	}
	now := time.Now()
	if work, err := s.ChannelHookClaim(ctx, "w", now, now.Add(time.Minute), 10); err != nil || len(work) != 2 {
		t.Fatalf("claim hooked messages: %d %v (want 2, giving each hook progress)", len(work), err)
	}

	if deleted, err := s.TeamDefDelete(ctx, "acme", "team-w"); err != nil || !deleted {
		t.Fatalf("delete: %v %v", deleted, err)
	}

	stats, err := s.ChannelStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	left := map[string]int64{}
	for _, st := range stats {
		left[st.TenantID+"|"+st.Channel] += st.MessageCount
	}
	for k, n := range left {
		if strings.HasPrefix(k, "acme|"+store.TeamChannelName("team-w", "")) && n > 0 {
			t.Errorf("%s: %d message(s) left after the team was deleted", k, n)
		}
	}
	for _, k := range keys {
		cur, err := s.ChannelCommittedCursor(ctx, k.tenant, store.TeamChannelName(k.team, k.local), k.scope, k.scopeID)
		if err != nil {
			t.Fatal(err)
		}
		deletedTeam := k.tenant == "acme" && k.team == "team-w"
		if deletedTeam && cur != "" {
			t.Errorf("%v: cursor left after the team was deleted", k)
		}
		if !deletedTeam && cur == "" {
			t.Errorf("%v: a bystander's cursor was purged", k)
		}
	}
	for _, want := range []string{"acme|" + store.TeamChannelName("team-v", "events"), "acme|" + store.TeamChannelName("team-v", "verdicts"),
		"acme|" + gated("team-v"), "other|" + store.TeamChannelName("team-w", "events"), "other|" + store.TeamChannelName("team-w", "verdicts")} {
		if left[want] == 0 {
			t.Errorf("%s: a bystander's messages were purged", want)
		}
	}
	// Hook progress whose message is gone would be GC's to collect: none may be.
	if n, err := s.ChannelHookGC(ctx, 100); err != nil || n != 0 {
		t.Errorf("hook progress left behind by the purge: GC collected %d (%v)", n, err)
	}
	// And the bystander's hook progress survived: its message is still claimable
	// once the lease lapses, which a purged state row would not change — so check
	// the message itself is still awaiting hooks.
	for _, st := range stats {
		if st.TenantID == "acme" && st.Channel == gated("team-v") && st.AwaitingHooks != 1 {
			t.Errorf("bystander's hooked message: awaiting_hooks = %d, want 1", st.AwaitingHooks)
		}
	}
}

func testTeamDefStaticFallback(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, err := s.TeamDefGetActive(ctx, "", "no-such-team-name")
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("got %v, want *ErrNotFound", err)
	}
}

// testTeamDefTenantIsolation pins the RFC N boundary: the SAME team
// name registered under two tenants must resolve to each tenant's OWN
// definition + active pointer — no cross-tenant clobber, no cross-tenant
// read. Covers teamdefs + teamdef_active + the cross-tenant promote refusal.
//
// FAIL-BEFORE: on a single-`name`-PK schema (teamdef_active PK = (name),
// teamdefs UNIQUE = (name, version)), tenant B's writes overwrite tenant
// A's (last-writer-wins on the single global pointer), so the GetActive(A)
// assertion reads back B's def_id and the test fails. The composite
// (tenant_id, name) PK is what makes the two rows coexist.
func testTeamDefTenantIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	const name = "summarize-team"

	aDef := mkTeamDef("tti-a", name, "")
	aDef.TenantID = "tenant-a"
	aDef.Definition = json.RawMessage(`{"body":"A"}`)
	aRow, err := s.TeamDefCreate(ctx, aDef)
	if err != nil {
		t.Fatalf("create A: %v", err)
	}

	bDef := mkTeamDef("tti-b", name, "")
	bDef.TenantID = "tenant-b"
	bDef.Definition = json.RawMessage(`{"body":"B"}`)
	bRow, err := s.TeamDefCreate(ctx, bDef)
	if err != nil {
		t.Fatalf("create B: %v", err)
	}

	if err := s.TeamDefSetActive(ctx, "tenant-a", name, aRow.DefID, "", store.TeamDefPromoter{}); err != nil {
		t.Fatalf("promote A: %v", err)
	}
	if err := s.TeamDefSetActive(ctx, "tenant-b", name, bRow.DefID, "", store.TeamDefPromoter{}); err != nil {
		t.Fatalf("promote B: %v", err)
	}

	gotA, err := s.TeamDefGetActive(ctx, "tenant-a", name)
	if err != nil {
		t.Fatalf("get active A: %v", err)
	}
	if gotA.DefID != aRow.DefID || gotA.TenantID != "tenant-a" || !jsonEqual(gotA.Definition, `{"body":"A"}`) {
		t.Errorf("tenant-a clobbered: got def_id=%q tenant=%q def=%s, want A's own def",
			gotA.DefID, gotA.TenantID, gotA.Definition)
	}

	gotB, err := s.TeamDefGetActive(ctx, "tenant-b", name)
	if err != nil {
		t.Fatalf("get active B: %v", err)
	}
	if gotB.DefID != bRow.DefID || gotB.TenantID != "tenant-b" || !jsonEqual(gotB.Definition, `{"body":"B"}`) {
		t.Errorf("tenant-b clobbered: got def_id=%q tenant=%q def=%s, want B's own def",
			gotB.DefID, gotB.TenantID, gotB.Definition)
	}

	// A def can only be promoted within its own tenant — promoting A's
	// def under tenant-b must be refused.
	if err := s.TeamDefSetActive(ctx, "tenant-b", name, aRow.DefID, "", store.TeamDefPromoter{}); err == nil {
		t.Error("cross-tenant promote (A's def under tenant-b) unexpectedly succeeded")
	}
}

func testTeamDefContentSHA256RoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := mkTeamDef("td-hash", "team-alpha-hash", "")
	row.ContentSHA256 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	written, err := s.TeamDefCreate(ctx, row)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if written.ContentSHA256 != row.ContentSHA256 {
		t.Errorf("write echo: got %q, want %q", written.ContentSHA256, row.ContentSHA256)
	}
	got, err := s.TeamDefGet(ctx, "td-hash")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ContentSHA256 != row.ContentSHA256 {
		t.Errorf("get: ContentSHA256 = %q, want %q", got.ContentSHA256, row.ContentSHA256)
	}

	plain, err := s.TeamDefCreate(ctx, mkTeamDef("td-no-hash", "team-alpha-no-hash", ""))
	if err != nil {
		t.Fatalf("create no-hash: %v", err)
	}
	if plain.ContentSHA256 != "" {
		t.Errorf("hashless row: got %q, want empty", plain.ContentSHA256)
	}

	// The snapshot read must preserve content_sha256 — it feeds capture→restore,
	// and dropping it here silently nulls the hash on every restore, breaking
	// verify-or-fork for every restored team (no boot backfill recovers it).
	snap, err := s.SnapshotReadTeamDefs(ctx)
	if err != nil {
		t.Fatalf("snapshot read: %v", err)
	}
	var found bool
	for _, r := range snap {
		if r.DefID == "td-hash" {
			found = true
			if r.ContentSHA256 != row.ContentSHA256 {
				t.Errorf("snapshot read dropped ContentSHA256: got %q, want %q", r.ContentSHA256, row.ContentSHA256)
			}
		}
	}
	if !found {
		t.Fatalf("snapshot read did not return td-hash")
	}
}

// ---- v0.9.x MCPServerDef contract tests ----

func mkMCPServerDef(id, name string, parent string) store.MCPServerDefRow {
	return store.MCPServerDefRow{
		DefID:       id,
		Name:        name,
		ParentDefID: parent,
		Definition:  json.RawMessage(`{"transport":"streamable-http","url":"https://example.com/mcp"}`),
		Description: "test row",
	}
}

func testMCPServerDefCreateAndGet(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, err := s.MCPServerDefCreate(ctx, mkMCPServerDef("md-1", "mcp-alpha", ""))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if row.Version != 1 {
		t.Errorf("first version = %d, want 1", row.Version)
	}
	got, err := s.MCPServerDefGet(ctx, "md-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "mcp-alpha" || got.Version != 1 {
		t.Errorf("got %+v", got)
	}
}

func testMCPServerDefVersionMonotonic(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		row := mkMCPServerDef(fmt.Sprintf("md-mono-%d", i), "mcp-mono", "")
		written, err := s.MCPServerDefCreate(ctx, row)
		if err != nil {
			t.Fatalf("create #%d: %v", i, err)
		}
		if want := i + 1; written.Version != want {
			t.Errorf("create #%d: version = %d, want %d", i, written.Version, want)
		}
	}
}

func testMCPServerDefActivePointerIdempotent(t *testing.T, s store.Store) {
	ctx := context.Background()
	r1, _ := s.MCPServerDefCreate(ctx, mkMCPServerDef("md-active-1", "mcp-active", ""))
	r2, _ := s.MCPServerDefCreate(ctx, mkMCPServerDef("md-active-2", "mcp-active", ""))

	if err := s.MCPServerDefSetActive(ctx, "", "mcp-active", r1.DefID, "test", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.MCPServerDefGetActive(ctx, "", "mcp-active")
	if got.DefID != r1.DefID {
		t.Errorf("active = %s, want %s", got.DefID, r1.DefID)
	}
	if err := s.MCPServerDefSetActive(ctx, "", "mcp-active", r2.DefID, "test", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.MCPServerDefGetActive(ctx, "", "mcp-active")
	if got.DefID != r2.DefID {
		t.Errorf("after re-promote: active = %s, want %s", got.DefID, r2.DefID)
	}
}

// testMCPServerDefTenantIsolation pins the RFC N boundary: the SAME MCP
// server name registered under two tenants must resolve to each tenant's
// OWN definition + active pointer — no cross-tenant clobber, no
// cross-tenant read, no cross-tenant promote.
//
// FAIL-BEFORE: on the pre-migration schema (mcp_server_def_active PK =
// (name), mcp_server_defs UNIQUE = (name, version)), tenant B's promote
// overwrites tenant A's single global pointer (last-writer-wins), so the
// GetActive(A) assertion reads back B's def_id and the test fails. The
// composite (tenant_id, name) PK is what makes the two rows coexist.
func testMCPServerDefTenantIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	const name = "n8n"

	aDef := mkMCPServerDef("mti-a", name, "")
	aDef.TenantID = "tenant-a"
	aDef.Definition = json.RawMessage(`{"transport":"http","url":"https://a.example.com/mcp"}`)
	aRow, err := s.MCPServerDefCreate(ctx, aDef)
	if err != nil {
		t.Fatalf("create A: %v", err)
	}

	bDef := mkMCPServerDef("mti-b", name, "")
	bDef.TenantID = "tenant-b"
	bDef.Definition = json.RawMessage(`{"transport":"http","url":"https://b.example.com/mcp"}`)
	bRow, err := s.MCPServerDefCreate(ctx, bDef)
	if err != nil {
		t.Fatalf("create B: %v", err)
	}

	if err := s.MCPServerDefSetActive(ctx, "tenant-a", name, aRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote A: %v", err)
	}
	if err := s.MCPServerDefSetActive(ctx, "tenant-b", name, bRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote B: %v", err)
	}

	gotA, err := s.MCPServerDefGetActive(ctx, "tenant-a", name)
	if err != nil {
		t.Fatalf("get active A: %v", err)
	}
	if gotA.DefID != aRow.DefID || gotA.TenantID != "tenant-a" || !jsonEqual(gotA.Definition, `{"transport":"http","url":"https://a.example.com/mcp"}`) {
		t.Errorf("tenant-a clobbered: got def_id=%q tenant=%q def=%s, want A's own def",
			gotA.DefID, gotA.TenantID, gotA.Definition)
	}

	gotB, err := s.MCPServerDefGetActive(ctx, "tenant-b", name)
	if err != nil {
		t.Fatalf("get active B: %v", err)
	}
	if gotB.DefID != bRow.DefID || gotB.TenantID != "tenant-b" || !jsonEqual(gotB.Definition, `{"transport":"http","url":"https://b.example.com/mcp"}`) {
		t.Errorf("tenant-b clobbered: got def_id=%q tenant=%q def=%s, want B's own def",
			gotB.DefID, gotB.TenantID, gotB.Definition)
	}

	// A def can only be promoted within its own tenant — promoting A's
	// def under tenant-b must be refused.
	if err := s.MCPServerDefSetActive(ctx, "tenant-b", name, aRow.DefID, "", store.DefPromoter{}); err == nil {
		t.Error("cross-tenant promote (A's def under tenant-b) unexpectedly succeeded")
	}
}

func testMCPServerDefRetireReversible(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, _ := s.MCPServerDefCreate(ctx, mkMCPServerDef("md-retire", "mcp-retire", ""))
	if row.Retired {
		t.Error("freshly created row should not be retired")
	}
	if err := s.MCPServerDefSetRetired(ctx, row.DefID, true); err != nil {
		t.Fatal(err)
	}
	got, _ := s.MCPServerDefGet(ctx, row.DefID)
	if !got.Retired {
		t.Error("after retire(true): row should be retired")
	}
	if err := s.MCPServerDefSetRetired(ctx, row.DefID, false); err != nil {
		t.Fatal(err)
	}
	got, _ = s.MCPServerDefGet(ctx, row.DefID)
	if got.Retired {
		t.Error("after retire(false): row should be un-retired")
	}
}

func testMCPServerDefContentSHA256RoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := mkMCPServerDef("md-hash", "mcp-alpha-hash", "")
	row.ContentSHA256 = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	written, err := s.MCPServerDefCreate(ctx, row)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if written.ContentSHA256 != row.ContentSHA256 {
		t.Errorf("write echo: got %q, want %q", written.ContentSHA256, row.ContentSHA256)
	}
	got, err := s.MCPServerDefGet(ctx, "md-hash")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ContentSHA256 != row.ContentSHA256 {
		t.Errorf("get: ContentSHA256 = %q, want %q", got.ContentSHA256, row.ContentSHA256)
	}

	plain, err := s.MCPServerDefCreate(ctx, mkMCPServerDef("md-no-hash", "mcp-alpha-no-hash", ""))
	if err != nil {
		t.Fatalf("create no-hash: %v", err)
	}
	if plain.ContentSHA256 != "" {
		t.Errorf("hashless row: got %q, want empty", plain.ContentSHA256)
	}
}

func testBackfillMCPServerDefContentSHA256(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i, name := range []string{"mcp-bf-a", "mcp-bf-b"} {
		if _, err := s.MCPServerDefCreate(ctx, mkMCPServerDef(fmt.Sprintf("md-bf-%d", i), name, "")); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	signFn := func(name string, def []byte) (string, error) {
		return "sha256:" + name + "-hash", nil
	}
	n, err := s.BackfillMCPServerDefContentSHA256(ctx, signFn)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if n != 2 {
		t.Errorf("backfilled %d rows, want 2", n)
	}
	got, _ := s.MCPServerDefGet(ctx, "md-bf-0")
	if got.ContentSHA256 != "sha256:mcp-bf-a-hash" {
		t.Errorf("backfill hash = %q", got.ContentSHA256)
	}
}

// ---- v1.x RFC E ScheduleDef substrate ----
//
// Mirror of the AgentDef / SkillDef / MCPServerDef contract tests.
// Pins versioning + active-pointer + retire semantics + parent-not-
// found error sentinel. Bootstraps + content-sha256 are out of
// scope for v1.x ScheduleDef (no signing surface yet).

func mkScheduleDef(id, name string, parent string) store.ScheduleDefRow {
	return store.ScheduleDefRow{
		DefID:       id,
		Name:        name,
		ParentDefID: parent,
		Definition:  json.RawMessage(`{"agent":"demo","schedule":"0 6 * * *","user_id":"alice"}`),
		Description: "test row",
	}
}

func testScheduleDefCreateAndGet(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, err := s.ScheduleDefCreate(ctx, mkScheduleDef("sd-1", "sched-alpha", ""))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if row.Version != 1 {
		t.Errorf("first version = %d, want 1", row.Version)
	}
	got, err := s.ScheduleDefGet(ctx, "sd-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "sched-alpha" || got.Version != 1 {
		t.Errorf("got %+v", got)
	}
}

func testScheduleDefVersionMonotonic(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		row := mkScheduleDef(fmt.Sprintf("sd-mono-%d", i), "sched-mono", "")
		written, err := s.ScheduleDefCreate(ctx, row)
		if err != nil {
			t.Fatalf("create #%d: %v", i, err)
		}
		if want := i + 1; written.Version != want {
			t.Errorf("create #%d: version = %d, want %d", i, written.Version, want)
		}
	}
}

func testScheduleDefActivePointerIdempotent(t *testing.T, s store.Store) {
	ctx := context.Background()
	r1, _ := s.ScheduleDefCreate(ctx, mkScheduleDef("sd-active-1", "sched-active", ""))
	r2, _ := s.ScheduleDefCreate(ctx, mkScheduleDef("sd-active-2", "sched-active", ""))

	if err := s.ScheduleDefSetActive(ctx, "", "sched-active", r1.DefID, "test", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.ScheduleDefGetActive(ctx, "", "sched-active")
	if got.DefID != r1.DefID {
		t.Errorf("active = %s, want %s", got.DefID, r1.DefID)
	}
	if err := s.ScheduleDefSetActive(ctx, "", "sched-active", r2.DefID, "test", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.ScheduleDefGetActive(ctx, "", "sched-active")
	if got.DefID != r2.DefID {
		t.Errorf("after re-promote: active = %s, want %s", got.DefID, r2.DefID)
	}
}

// testScheduleDefTenantIsolation mirrors testMemoryBackendDefTenantIsolation
// for the Schedule plane.
func testScheduleDefTenantIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	const name = "shared-sched"

	aDef := mkScheduleDef("sdti-a", name, "")
	aDef.TenantID = "tenant-a"
	aDef.Definition = json.RawMessage(`{"agent":"x","schedule":"0 0 * * *","v":"A"}`)
	aRow, err := s.ScheduleDefCreate(ctx, aDef)
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	bDef := mkScheduleDef("sdti-b", name, "")
	bDef.TenantID = "tenant-b"
	bDef.Definition = json.RawMessage(`{"agent":"x","schedule":"0 0 * * *","v":"B"}`)
	bRow, err := s.ScheduleDefCreate(ctx, bDef)
	if err != nil {
		t.Fatalf("create B: %v", err)
	}

	if err := s.ScheduleDefSetActive(ctx, "tenant-a", name, aRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote A: %v", err)
	}
	if err := s.ScheduleDefSetActive(ctx, "tenant-b", name, bRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote B: %v", err)
	}

	gotA, err := s.ScheduleDefGetActive(ctx, "tenant-a", name)
	if err != nil {
		t.Fatalf("get active A: %v", err)
	}
	if gotA.DefID != aRow.DefID || gotA.TenantID != "tenant-a" || !jsonEqual(gotA.Definition, `{"agent":"x","schedule":"0 0 * * *","v":"A"}`) {
		t.Errorf("tenant-a clobbered: got def_id=%q tenant=%q def=%s", gotA.DefID, gotA.TenantID, gotA.Definition)
	}
	gotB, err := s.ScheduleDefGetActive(ctx, "tenant-b", name)
	if err != nil {
		t.Fatalf("get active B: %v", err)
	}
	if gotB.DefID != bRow.DefID || gotB.TenantID != "tenant-b" || !jsonEqual(gotB.Definition, `{"agent":"x","schedule":"0 0 * * *","v":"B"}`) {
		t.Errorf("tenant-b clobbered: got def_id=%q tenant=%q def=%s", gotB.DefID, gotB.TenantID, gotB.Definition)
	}

	if err := s.ScheduleDefSetActive(ctx, "tenant-b", name, aRow.DefID, "", store.DefPromoter{}); err == nil {
		t.Error("cross-tenant promote (A's def under tenant-b) unexpectedly succeeded")
	}
}

func testScheduleDefRetireReversible(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, _ := s.ScheduleDefCreate(ctx, mkScheduleDef("sd-retire", "sched-retire", ""))
	if row.Retired {
		t.Error("freshly created row should not be retired")
	}
	if err := s.ScheduleDefSetRetired(ctx, row.DefID, true); err != nil {
		t.Fatal(err)
	}
	got, _ := s.ScheduleDefGet(ctx, row.DefID)
	if !got.Retired {
		t.Error("after retire(true): row should be retired")
	}
	if err := s.ScheduleDefSetRetired(ctx, row.DefID, false); err != nil {
		t.Fatal(err)
	}
	got, _ = s.ScheduleDefGet(ctx, row.DefID)
	if got.Retired {
		t.Error("after retire(false): row should NOT be retired")
	}
}

func testScheduleDefParentNotFound(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := mkScheduleDef("sd-orphan", "sched-orphan", "sd-nonexistent")
	_, err := s.ScheduleDefCreate(ctx, row)
	if err == nil {
		t.Fatal("expected ErrScheduleDefParentNotFound, got nil")
	}
	if !errors.Is(err, store.ErrScheduleDefParentNotFound) {
		t.Errorf("got %v, want ErrScheduleDefParentNotFound", err)
	}
}

func testScheduleDefListByName(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_, err := s.ScheduleDefCreate(ctx, mkScheduleDef(fmt.Sprintf("sd-list-%d", i), "sched-list", ""))
		if err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.ScheduleDefListByName(ctx, "sched-list")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Errorf("len = %d, want 3", len(rows))
	}
	// version DESC ordering
	if rows[0].Version != 3 || rows[1].Version != 2 || rows[2].Version != 1 {
		t.Errorf("ordering wrong; versions = %d/%d/%d, want 3/2/1",
			rows[0].Version, rows[1].Version, rows[2].Version)
	}
}

func testScheduleDefListChildren(t *testing.T, s store.Store) {
	ctx := context.Background()
	parent, _ := s.ScheduleDefCreate(ctx, mkScheduleDef("sd-parent", "sched-tree", ""))
	for i := 0; i < 2; i++ {
		_, err := s.ScheduleDefCreate(ctx, mkScheduleDef(fmt.Sprintf("sd-child-%d", i), fmt.Sprintf("sched-child-%d", i), parent.DefID))
		if err != nil {
			t.Fatal(err)
		}
	}
	children, err := s.ScheduleDefListChildren(ctx, parent.DefID)
	if err != nil {
		t.Fatal(err)
	}
	if len(children) != 2 {
		t.Errorf("children len = %d, want 2", len(children))
	}
}

// ---- v1.x RFC G A2A substrate ----
//
// Mirror of the ScheduleDef contract tests for both A2A Defs. Pins
// versioning + active-pointer + retire semantics + parent-not-found
// error sentinel. No runtime/sweeper state (A2A Defs have none).

func mkA2AServerCardDef(id, name string, parent string) store.A2AServerCardDefRow {
	return store.A2AServerCardDefRow{
		DefID:       id,
		Name:        name,
		ParentDefID: parent,
		Definition:  json.RawMessage(`{"exposed_agents":["demo"],"agent_card":{"name":"demo"}}`),
		Description: "test row",
	}
}

func testA2AServerCardDefCreateAndGet(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, err := s.A2AServerCardDefCreate(ctx, mkA2AServerCardDef("ascd-1", "card-alpha", ""))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if row.Version != 1 {
		t.Errorf("first version = %d, want 1", row.Version)
	}
	got, err := s.A2AServerCardDefGet(ctx, "ascd-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "card-alpha" || got.Version != 1 {
		t.Errorf("got %+v", got)
	}
}

func testA2AServerCardDefVersionMonotonic(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		row := mkA2AServerCardDef(fmt.Sprintf("ascd-mono-%d", i), "card-mono", "")
		written, err := s.A2AServerCardDefCreate(ctx, row)
		if err != nil {
			t.Fatalf("create #%d: %v", i, err)
		}
		if want := i + 1; written.Version != want {
			t.Errorf("create #%d: version = %d, want %d", i, written.Version, want)
		}
	}
}

func testA2AServerCardDefActivePointerIdempotent(t *testing.T, s store.Store) {
	ctx := context.Background()
	r1, _ := s.A2AServerCardDefCreate(ctx, mkA2AServerCardDef("ascd-active-1", "card-active", ""))
	r2, _ := s.A2AServerCardDefCreate(ctx, mkA2AServerCardDef("ascd-active-2", "card-active", ""))

	if err := s.A2AServerCardDefSetActive(ctx, "", "card-active", r1.DefID, "test", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.A2AServerCardDefGetActive(ctx, "", "card-active")
	if got.DefID != r1.DefID {
		t.Errorf("active = %s, want %s", got.DefID, r1.DefID)
	}
	if err := s.A2AServerCardDefSetActive(ctx, "", "card-active", r2.DefID, "test", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.A2AServerCardDefGetActive(ctx, "", "card-active")
	if got.DefID != r2.DefID {
		t.Errorf("after re-promote: active = %s, want %s", got.DefID, r2.DefID)
	}
}

// testA2AServerCardDefTenantIsolation mirrors the other isolation tests for
// the A2A server-card plane.
func testA2AServerCardDefTenantIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	const name = "shared-card"

	aDef := mkA2AServerCardDef("ascti-a", name, "")
	aDef.TenantID = "tenant-a"
	aDef.Definition = json.RawMessage(`{"v":"A"}`)
	aRow, err := s.A2AServerCardDefCreate(ctx, aDef)
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	bDef := mkA2AServerCardDef("ascti-b", name, "")
	bDef.TenantID = "tenant-b"
	bDef.Definition = json.RawMessage(`{"v":"B"}`)
	bRow, err := s.A2AServerCardDefCreate(ctx, bDef)
	if err != nil {
		t.Fatalf("create B: %v", err)
	}

	if err := s.A2AServerCardDefSetActive(ctx, "tenant-a", name, aRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote A: %v", err)
	}
	if err := s.A2AServerCardDefSetActive(ctx, "tenant-b", name, bRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote B: %v", err)
	}

	gotA, err := s.A2AServerCardDefGetActive(ctx, "tenant-a", name)
	if err != nil {
		t.Fatalf("get active A: %v", err)
	}
	if gotA.DefID != aRow.DefID || gotA.TenantID != "tenant-a" || !jsonEqual(gotA.Definition, `{"v":"A"}`) {
		t.Errorf("tenant-a clobbered: got def_id=%q tenant=%q def=%s", gotA.DefID, gotA.TenantID, gotA.Definition)
	}
	gotB, err := s.A2AServerCardDefGetActive(ctx, "tenant-b", name)
	if err != nil {
		t.Fatalf("get active B: %v", err)
	}
	if gotB.DefID != bRow.DefID || gotB.TenantID != "tenant-b" || !jsonEqual(gotB.Definition, `{"v":"B"}`) {
		t.Errorf("tenant-b clobbered: got def_id=%q tenant=%q def=%s", gotB.DefID, gotB.TenantID, gotB.Definition)
	}

	if err := s.A2AServerCardDefSetActive(ctx, "tenant-b", name, aRow.DefID, "", store.DefPromoter{}); err == nil {
		t.Error("cross-tenant promote (A's def under tenant-b) unexpectedly succeeded")
	}
}

func testA2AServerCardDefRetireReversible(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, _ := s.A2AServerCardDefCreate(ctx, mkA2AServerCardDef("ascd-retire", "card-retire", ""))
	if row.Retired {
		t.Error("freshly created row should not be retired")
	}
	if err := s.A2AServerCardDefSetRetired(ctx, row.DefID, true); err != nil {
		t.Fatal(err)
	}
	got, _ := s.A2AServerCardDefGet(ctx, row.DefID)
	if !got.Retired {
		t.Error("after retire(true): row should be retired")
	}
	if err := s.A2AServerCardDefSetRetired(ctx, row.DefID, false); err != nil {
		t.Fatal(err)
	}
	got, _ = s.A2AServerCardDefGet(ctx, row.DefID)
	if got.Retired {
		t.Error("after retire(false): row should NOT be retired")
	}
}

func testA2AServerCardDefParentNotFound(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := mkA2AServerCardDef("ascd-orphan", "card-orphan", "ascd-nonexistent")
	_, err := s.A2AServerCardDefCreate(ctx, row)
	if err == nil {
		t.Fatal("expected ErrA2AServerCardDefParentNotFound, got nil")
	}
	if !errors.Is(err, store.ErrA2AServerCardDefParentNotFound) {
		t.Errorf("got %v, want ErrA2AServerCardDefParentNotFound", err)
	}
}

func testA2AServerCardDefListByName(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_, err := s.A2AServerCardDefCreate(ctx, mkA2AServerCardDef(fmt.Sprintf("ascd-list-%d", i), "card-list", ""))
		if err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.A2AServerCardDefListByName(ctx, "card-list")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Errorf("len = %d, want 3", len(rows))
	}
	// version DESC ordering
	if rows[0].Version != 3 || rows[1].Version != 2 || rows[2].Version != 1 {
		t.Errorf("ordering wrong; versions = %d/%d/%d, want 3/2/1",
			rows[0].Version, rows[1].Version, rows[2].Version)
	}
}

func testA2AServerCardDefListChildren(t *testing.T, s store.Store) {
	ctx := context.Background()
	parent, _ := s.A2AServerCardDefCreate(ctx, mkA2AServerCardDef("ascd-parent", "card-tree", ""))
	for i := 0; i < 2; i++ {
		_, err := s.A2AServerCardDefCreate(ctx, mkA2AServerCardDef(fmt.Sprintf("ascd-child-%d", i), fmt.Sprintf("card-child-%d", i), parent.DefID))
		if err != nil {
			t.Fatal(err)
		}
	}
	children, err := s.A2AServerCardDefListChildren(ctx, parent.DefID)
	if err != nil {
		t.Fatal(err)
	}
	if len(children) != 2 {
		t.Errorf("children len = %d, want 2", len(children))
	}
}

func mkA2AAgentDef(id, name string, parent string) store.A2AAgentDefRow {
	return store.A2AAgentDefRow{
		DefID:       id,
		Name:        name,
		ParentDefID: parent,
		Definition:  json.RawMessage(`{"agent_card_url":"https://peer.example/.well-known/agent-card.json","auth":{"scheme":"bearer","credential_ref":"acme"}}`),
		Description: "test row",
	}
}

func testA2AAgentDefCreateAndGet(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, err := s.A2AAgentDefCreate(ctx, mkA2AAgentDef("aad-1", "peer-alpha", ""))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if row.Version != 1 {
		t.Errorf("first version = %d, want 1", row.Version)
	}
	got, err := s.A2AAgentDefGet(ctx, "aad-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "peer-alpha" || got.Version != 1 {
		t.Errorf("got %+v", got)
	}
}

func testA2AAgentDefVersionMonotonic(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		row := mkA2AAgentDef(fmt.Sprintf("aad-mono-%d", i), "peer-mono", "")
		written, err := s.A2AAgentDefCreate(ctx, row)
		if err != nil {
			t.Fatalf("create #%d: %v", i, err)
		}
		if want := i + 1; written.Version != want {
			t.Errorf("create #%d: version = %d, want %d", i, written.Version, want)
		}
	}
}

func testA2AAgentDefActivePointerIdempotent(t *testing.T, s store.Store) {
	ctx := context.Background()
	r1, _ := s.A2AAgentDefCreate(ctx, mkA2AAgentDef("aad-active-1", "peer-active", ""))
	r2, _ := s.A2AAgentDefCreate(ctx, mkA2AAgentDef("aad-active-2", "peer-active", ""))

	if err := s.A2AAgentDefSetActive(ctx, "", "peer-active", r1.DefID, "test", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.A2AAgentDefGetActive(ctx, "", "peer-active")
	if got.DefID != r1.DefID {
		t.Errorf("active = %s, want %s", got.DefID, r1.DefID)
	}
	if err := s.A2AAgentDefSetActive(ctx, "", "peer-active", r2.DefID, "test", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.A2AAgentDefGetActive(ctx, "", "peer-active")
	if got.DefID != r2.DefID {
		t.Errorf("after re-promote: active = %s, want %s", got.DefID, r2.DefID)
	}
}

// testA2AAgentDefTenantIsolation mirrors testMemoryBackendDefTenantIsolation
// for the A2A remote-peer plane.
func testA2AAgentDefTenantIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	const name = "shared-peer"

	aDef := mkA2AAgentDef("aadti-a", name, "")
	aDef.TenantID = "tenant-a"
	aDef.Definition = json.RawMessage(`{"agent_card_url":"https://a.example","v":"A"}`)
	aRow, err := s.A2AAgentDefCreate(ctx, aDef)
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	bDef := mkA2AAgentDef("aadti-b", name, "")
	bDef.TenantID = "tenant-b"
	bDef.Definition = json.RawMessage(`{"agent_card_url":"https://b.example","v":"B"}`)
	bRow, err := s.A2AAgentDefCreate(ctx, bDef)
	if err != nil {
		t.Fatalf("create B: %v", err)
	}

	if err := s.A2AAgentDefSetActive(ctx, "tenant-a", name, aRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote A: %v", err)
	}
	if err := s.A2AAgentDefSetActive(ctx, "tenant-b", name, bRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote B: %v", err)
	}

	gotA, err := s.A2AAgentDefGetActive(ctx, "tenant-a", name)
	if err != nil {
		t.Fatalf("get active A: %v", err)
	}
	if gotA.DefID != aRow.DefID || gotA.TenantID != "tenant-a" || !jsonEqual(gotA.Definition, `{"agent_card_url":"https://a.example","v":"A"}`) {
		t.Errorf("tenant-a clobbered: got def_id=%q tenant=%q def=%s", gotA.DefID, gotA.TenantID, gotA.Definition)
	}
	gotB, err := s.A2AAgentDefGetActive(ctx, "tenant-b", name)
	if err != nil {
		t.Fatalf("get active B: %v", err)
	}
	if gotB.DefID != bRow.DefID || gotB.TenantID != "tenant-b" || !jsonEqual(gotB.Definition, `{"agent_card_url":"https://b.example","v":"B"}`) {
		t.Errorf("tenant-b clobbered: got def_id=%q tenant=%q def=%s", gotB.DefID, gotB.TenantID, gotB.Definition)
	}

	if err := s.A2AAgentDefSetActive(ctx, "tenant-b", name, aRow.DefID, "", store.DefPromoter{}); err == nil {
		t.Error("cross-tenant promote (A's def under tenant-b) unexpectedly succeeded")
	}
}

func testA2AAgentDefRetireReversible(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, _ := s.A2AAgentDefCreate(ctx, mkA2AAgentDef("aad-retire", "peer-retire", ""))
	if row.Retired {
		t.Error("freshly created row should not be retired")
	}
	if err := s.A2AAgentDefSetRetired(ctx, row.DefID, true); err != nil {
		t.Fatal(err)
	}
	got, _ := s.A2AAgentDefGet(ctx, row.DefID)
	if !got.Retired {
		t.Error("after retire(true): row should be retired")
	}
	if err := s.A2AAgentDefSetRetired(ctx, row.DefID, false); err != nil {
		t.Fatal(err)
	}
	got, _ = s.A2AAgentDefGet(ctx, row.DefID)
	if got.Retired {
		t.Error("after retire(false): row should NOT be retired")
	}
}

func testA2AAgentDefParentNotFound(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := mkA2AAgentDef("aad-orphan", "peer-orphan", "aad-nonexistent")
	_, err := s.A2AAgentDefCreate(ctx, row)
	if err == nil {
		t.Fatal("expected ErrA2AAgentDefParentNotFound, got nil")
	}
	if !errors.Is(err, store.ErrA2AAgentDefParentNotFound) {
		t.Errorf("got %v, want ErrA2AAgentDefParentNotFound", err)
	}
}

func testA2AAgentDefListByName(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_, err := s.A2AAgentDefCreate(ctx, mkA2AAgentDef(fmt.Sprintf("aad-list-%d", i), "peer-list", ""))
		if err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.A2AAgentDefListByName(ctx, "peer-list")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Errorf("len = %d, want 3", len(rows))
	}
	// version DESC ordering
	if rows[0].Version != 3 || rows[1].Version != 2 || rows[2].Version != 1 {
		t.Errorf("ordering wrong; versions = %d/%d/%d, want 3/2/1",
			rows[0].Version, rows[1].Version, rows[2].Version)
	}
}

func testA2AAgentDefListChildren(t *testing.T, s store.Store) {
	ctx := context.Background()
	parent, _ := s.A2AAgentDefCreate(ctx, mkA2AAgentDef("aad-parent", "peer-tree", ""))
	for i := 0; i < 2; i++ {
		_, err := s.A2AAgentDefCreate(ctx, mkA2AAgentDef(fmt.Sprintf("aad-child-%d", i), fmt.Sprintf("peer-child-%d", i), parent.DefID))
		if err != nil {
			t.Fatal(err)
		}
	}
	children, err := s.A2AAgentDefListChildren(ctx, parent.DefID)
	if err != nil {
		t.Fatal(err)
	}
	if len(children) != 2 {
		t.Errorf("children len = %d, want 2", len(children))
	}
}

// ---- v1.x RFC H WebhookDef substrate ----
//
// Mirror of the A2AAgentDef round-trip contract tests.

func mkWebhookDef(id, name string, parent string) store.WebhookDefRow {
	return store.WebhookDefRow{
		DefID:       id,
		Name:        name,
		ParentDefID: parent,
		Definition:  json.RawMessage(`{"delivery":"spawn","agent":"intake","auth":{"kind":"hmac","algorithm":"sha256","header":"X-Hub-Signature-256","signing_secret_env":"LOOMCYCLE_WH_SECRET"}}`),
		Description: "test row",
	}
}

func testWebhookDefCreateAndGet(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, err := s.WebhookDefCreate(ctx, mkWebhookDef("wh-1", "hook-alpha", ""))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if row.Version != 1 {
		t.Errorf("first version = %d, want 1", row.Version)
	}
	got, err := s.WebhookDefGet(ctx, "wh-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "hook-alpha" || got.Version != 1 {
		t.Errorf("got %+v", got)
	}
}

func testWebhookDefVersionMonotonic(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		row := mkWebhookDef(fmt.Sprintf("wh-mono-%d", i), "hook-mono", "")
		written, err := s.WebhookDefCreate(ctx, row)
		if err != nil {
			t.Fatalf("create #%d: %v", i, err)
		}
		if want := i + 1; written.Version != want {
			t.Errorf("create #%d: version = %d, want %d", i, written.Version, want)
		}
	}
}

func testWebhookDefActivePointerIdempotent(t *testing.T, s store.Store) {
	ctx := context.Background()
	r1, _ := s.WebhookDefCreate(ctx, mkWebhookDef("wh-active-1", "hook-active", ""))
	r2, _ := s.WebhookDefCreate(ctx, mkWebhookDef("wh-active-2", "hook-active", ""))

	if err := s.WebhookDefSetActive(ctx, "", "hook-active", r1.DefID, "test", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.WebhookDefGetActive(ctx, "", "hook-active")
	if got.DefID != r1.DefID {
		t.Errorf("active = %s, want %s", got.DefID, r1.DefID)
	}
	if err := s.WebhookDefSetActive(ctx, "", "hook-active", r2.DefID, "test", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.WebhookDefGetActive(ctx, "", "hook-active")
	if got.DefID != r2.DefID {
		t.Errorf("after re-promote: active = %s, want %s", got.DefID, r2.DefID)
	}
}

// testWebhookDefTenantIsolation mirrors the other isolation tests for the
// Webhook plane.
func testWebhookDefTenantIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	const name = "shared-hook"

	aDef := mkWebhookDef("whti-a", name, "")
	aDef.TenantID = "tenant-a"
	aDef.Definition = json.RawMessage(`{"delivery":"spawn","agent":"x","v":"A"}`)
	aRow, err := s.WebhookDefCreate(ctx, aDef)
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	bDef := mkWebhookDef("whti-b", name, "")
	bDef.TenantID = "tenant-b"
	bDef.Definition = json.RawMessage(`{"delivery":"spawn","agent":"x","v":"B"}`)
	bRow, err := s.WebhookDefCreate(ctx, bDef)
	if err != nil {
		t.Fatalf("create B: %v", err)
	}

	if err := s.WebhookDefSetActive(ctx, "tenant-a", name, aRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote A: %v", err)
	}
	if err := s.WebhookDefSetActive(ctx, "tenant-b", name, bRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote B: %v", err)
	}

	gotA, err := s.WebhookDefGetActive(ctx, "tenant-a", name)
	if err != nil {
		t.Fatalf("get active A: %v", err)
	}
	if gotA.DefID != aRow.DefID || gotA.TenantID != "tenant-a" || !jsonEqual(gotA.Definition, `{"delivery":"spawn","agent":"x","v":"A"}`) {
		t.Errorf("tenant-a clobbered: got def_id=%q tenant=%q def=%s", gotA.DefID, gotA.TenantID, gotA.Definition)
	}
	gotB, err := s.WebhookDefGetActive(ctx, "tenant-b", name)
	if err != nil {
		t.Fatalf("get active B: %v", err)
	}
	if gotB.DefID != bRow.DefID || gotB.TenantID != "tenant-b" || !jsonEqual(gotB.Definition, `{"delivery":"spawn","agent":"x","v":"B"}`) {
		t.Errorf("tenant-b clobbered: got def_id=%q tenant=%q def=%s", gotB.DefID, gotB.TenantID, gotB.Definition)
	}

	if err := s.WebhookDefSetActive(ctx, "tenant-b", name, aRow.DefID, "", store.DefPromoter{}); err == nil {
		t.Error("cross-tenant promote (A's def under tenant-b) unexpectedly succeeded")
	}
}

func testWebhookDefRetireReversible(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, _ := s.WebhookDefCreate(ctx, mkWebhookDef("wh-retire", "hook-retire", ""))
	if row.Retired {
		t.Error("freshly created row should not be retired")
	}
	if err := s.WebhookDefSetRetired(ctx, row.DefID, true); err != nil {
		t.Fatal(err)
	}
	got, _ := s.WebhookDefGet(ctx, row.DefID)
	if !got.Retired {
		t.Error("after retire(true): row should be retired")
	}
	if err := s.WebhookDefSetRetired(ctx, row.DefID, false); err != nil {
		t.Fatal(err)
	}
	got, _ = s.WebhookDefGet(ctx, row.DefID)
	if got.Retired {
		t.Error("after retire(false): row should NOT be retired")
	}
}

func testWebhookDefParentNotFound(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := mkWebhookDef("wh-orphan", "hook-orphan", "wh-nonexistent")
	_, err := s.WebhookDefCreate(ctx, row)
	if err == nil {
		t.Fatal("expected ErrWebhookDefParentNotFound, got nil")
	}
	if !errors.Is(err, store.ErrWebhookDefParentNotFound) {
		t.Errorf("got %v, want ErrWebhookDefParentNotFound", err)
	}
}

func testWebhookDefListByName(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_, err := s.WebhookDefCreate(ctx, mkWebhookDef(fmt.Sprintf("wh-list-%d", i), "hook-list", ""))
		if err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.WebhookDefListByName(ctx, "hook-list")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Errorf("len = %d, want 3", len(rows))
	}
	// version DESC ordering
	if rows[0].Version != 3 || rows[1].Version != 2 || rows[2].Version != 1 {
		t.Errorf("ordering wrong; versions = %d/%d/%d, want 3/2/1",
			rows[0].Version, rows[1].Version, rows[2].Version)
	}
}

func testWebhookDefListChildren(t *testing.T, s store.Store) {
	ctx := context.Background()
	parent, _ := s.WebhookDefCreate(ctx, mkWebhookDef("wh-parent", "hook-tree", ""))
	for i := 0; i < 2; i++ {
		_, err := s.WebhookDefCreate(ctx, mkWebhookDef(fmt.Sprintf("wh-child-%d", i), fmt.Sprintf("hook-child-%d", i), parent.DefID))
		if err != nil {
			t.Fatal(err)
		}
	}
	children, err := s.WebhookDefListChildren(ctx, parent.DefID)
	if err != nil {
		t.Fatal(err)
	}
	if len(children) != 2 {
		t.Errorf("children len = %d, want 2", len(children))
	}
}

// ---- RFC I MR-3a MemoryBackendDef substrate ----
//
// Faithful mirror of the WebhookDef round-trip contract tests.

func mkMemoryBackendDef(id, name string, parent string) store.MemoryBackendDefRow {
	return store.MemoryBackendDefRow{
		DefID:       id,
		Name:        name,
		ParentDefID: parent,
		Definition:  json.RawMessage(`{"kind":"inprocess","config":{"base_url":"https://backend.example.com","api_version":"v1","api_key_env":"LOOMCYCLE_BACKEND_KEY"},"tenancy_strategy":{"kind":"shared_key_with_prefix","prefix_pattern":"tenant/{tenant_id}/"},"fallback_on_error":"inprocess"}`),
		Description: "test row",
	}
}

func testMemoryBackendDefCreateAndGet(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, err := s.MemoryBackendDefCreate(ctx, mkMemoryBackendDef("mb-1", "backend-alpha", ""))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if row.Version != 1 {
		t.Errorf("first version = %d, want 1", row.Version)
	}
	got, err := s.MemoryBackendDefGet(ctx, "mb-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "backend-alpha" || got.Version != 1 {
		t.Errorf("got %+v", got)
	}
}

func testMemoryBackendDefVersionMonotonic(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		row := mkMemoryBackendDef(fmt.Sprintf("mb-mono-%d", i), "backend-mono", "")
		written, err := s.MemoryBackendDefCreate(ctx, row)
		if err != nil {
			t.Fatalf("create #%d: %v", i, err)
		}
		if want := i + 1; written.Version != want {
			t.Errorf("create #%d: version = %d, want %d", i, written.Version, want)
		}
	}
}

func testMemoryBackendDefActivePointerIdempotent(t *testing.T, s store.Store) {
	ctx := context.Background()
	r1, _ := s.MemoryBackendDefCreate(ctx, mkMemoryBackendDef("mb-active-1", "backend-active", ""))
	r2, _ := s.MemoryBackendDefCreate(ctx, mkMemoryBackendDef("mb-active-2", "backend-active", ""))

	if err := s.MemoryBackendDefSetActive(ctx, "", "backend-active", r1.DefID, "test", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.MemoryBackendDefGetActive(ctx, "", "backend-active")
	if got.DefID != r1.DefID {
		t.Errorf("active = %s, want %s", got.DefID, r1.DefID)
	}
	if err := s.MemoryBackendDefSetActive(ctx, "", "backend-active", r2.DefID, "test", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.MemoryBackendDefGetActive(ctx, "", "backend-active")
	if got.DefID != r2.DefID {
		t.Errorf("after re-promote: active = %s, want %s", got.DefID, r2.DefID)
	}
}

// testMemoryBackendDefTenantIsolation mirrors testAgentDefTenantIsolation
// (minus the dynamic_* tier MemoryBackend doesn't have): two tenants own
// the same name with distinct bodies, each GetActive returns its own, and
// cross-tenant promote is refused. Fails before the 0040 migration /
// tenant-scoped store methods (a single global active pointer would have
// tenant-b's promote clobber tenant-a's).
func testMemoryBackendDefTenantIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	const name = "shared-backend"

	aDef := mkMemoryBackendDef("mbti-a", name, "")
	aDef.TenantID = "tenant-a"
	aDef.Definition = json.RawMessage(`{"kind":"inprocess","v":"A"}`)
	aRow, err := s.MemoryBackendDefCreate(ctx, aDef)
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	bDef := mkMemoryBackendDef("mbti-b", name, "")
	bDef.TenantID = "tenant-b"
	bDef.Definition = json.RawMessage(`{"kind":"inprocess","v":"B"}`)
	bRow, err := s.MemoryBackendDefCreate(ctx, bDef)
	if err != nil {
		t.Fatalf("create B: %v", err)
	}

	if err := s.MemoryBackendDefSetActive(ctx, "tenant-a", name, aRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote A: %v", err)
	}
	if err := s.MemoryBackendDefSetActive(ctx, "tenant-b", name, bRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote B: %v", err)
	}

	gotA, err := s.MemoryBackendDefGetActive(ctx, "tenant-a", name)
	if err != nil {
		t.Fatalf("get active A: %v", err)
	}
	if gotA.DefID != aRow.DefID || gotA.TenantID != "tenant-a" || !jsonEqual(gotA.Definition, `{"kind":"inprocess","v":"A"}`) {
		t.Errorf("tenant-a clobbered: got def_id=%q tenant=%q def=%s", gotA.DefID, gotA.TenantID, gotA.Definition)
	}
	gotB, err := s.MemoryBackendDefGetActive(ctx, "tenant-b", name)
	if err != nil {
		t.Fatalf("get active B: %v", err)
	}
	if gotB.DefID != bRow.DefID || gotB.TenantID != "tenant-b" || !jsonEqual(gotB.Definition, `{"kind":"inprocess","v":"B"}`) {
		t.Errorf("tenant-b clobbered: got def_id=%q tenant=%q def=%s", gotB.DefID, gotB.TenantID, gotB.Definition)
	}

	// A def can only be promoted within its own tenant.
	if err := s.MemoryBackendDefSetActive(ctx, "tenant-b", name, aRow.DefID, "", store.DefPromoter{}); err == nil {
		t.Error("cross-tenant promote (A's def under tenant-b) unexpectedly succeeded")
	}
}

func testMemoryBackendDefRetireReversible(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, _ := s.MemoryBackendDefCreate(ctx, mkMemoryBackendDef("mb-retire", "backend-retire", ""))
	if row.Retired {
		t.Error("freshly created row should not be retired")
	}
	if err := s.MemoryBackendDefSetRetired(ctx, row.DefID, true); err != nil {
		t.Fatal(err)
	}
	got, _ := s.MemoryBackendDefGet(ctx, row.DefID)
	if !got.Retired {
		t.Error("after retire(true): row should be retired")
	}
	if err := s.MemoryBackendDefSetRetired(ctx, row.DefID, false); err != nil {
		t.Fatal(err)
	}
	got, _ = s.MemoryBackendDefGet(ctx, row.DefID)
	if got.Retired {
		t.Error("after retire(false): row should NOT be retired")
	}
}

func testMemoryBackendDefParentNotFound(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := mkMemoryBackendDef("mb-orphan", "backend-orphan", "mb-nonexistent")
	_, err := s.MemoryBackendDefCreate(ctx, row)
	if err == nil {
		t.Fatal("expected ErrMemoryBackendDefParentNotFound, got nil")
	}
	if !errors.Is(err, store.ErrMemoryBackendDefParentNotFound) {
		t.Errorf("got %v, want ErrMemoryBackendDefParentNotFound", err)
	}
}

func testMemoryBackendDefListByName(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_, err := s.MemoryBackendDefCreate(ctx, mkMemoryBackendDef(fmt.Sprintf("mb-list-%d", i), "backend-list", ""))
		if err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.MemoryBackendDefListByName(ctx, "backend-list")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Errorf("len = %d, want 3", len(rows))
	}
	// version DESC ordering
	if rows[0].Version != 3 || rows[1].Version != 2 || rows[2].Version != 1 {
		t.Errorf("ordering wrong; versions = %d/%d/%d, want 3/2/1",
			rows[0].Version, rows[1].Version, rows[2].Version)
	}
}

func testMemoryBackendDefListChildren(t *testing.T, s store.Store) {
	ctx := context.Background()
	parent, _ := s.MemoryBackendDefCreate(ctx, mkMemoryBackendDef("mb-parent", "backend-tree", ""))
	for i := 0; i < 2; i++ {
		_, err := s.MemoryBackendDefCreate(ctx, mkMemoryBackendDef(fmt.Sprintf("mb-child-%d", i), fmt.Sprintf("backend-child-%d", i), parent.DefID))
		if err != nil {
			t.Fatal(err)
		}
	}
	children, err := s.MemoryBackendDefListChildren(ctx, parent.DefID)
	if err != nil {
		t.Fatal(err)
	}
	if len(children) != 2 {
		t.Errorf("children len = %d, want 2", len(children))
	}
}

// ---- DocumentSourceDef substrate ----
//
// Faithful structural mirror of the MemoryBackendDef round-trip contract
// tests.

func mkDocumentSourceDef(id, name string, parent string) store.DocumentSourceDefRow {
	return store.DocumentSourceDefRow{
		DefID:       id,
		Name:        name,
		ParentDefID: parent,
		Definition:  json.RawMessage(`{"kind":"inprocess","config":{"base_url":"https://source.example.com","api_version":"v1","api_key_env":"LOOMCYCLE_SOURCE_KEY"},"tenancy_strategy":{"kind":"shared_key_with_prefix","prefix_pattern":"tenant/{tenant_id}/"},"fallback_on_error":"inprocess"}`),
		Description: "test row",
	}
}

func testDocumentSourceDefCreateAndGet(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, err := s.DocumentSourceDefCreate(ctx, mkDocumentSourceDef("ds-1", "source-alpha", ""))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if row.Version != 1 {
		t.Errorf("first version = %d, want 1", row.Version)
	}
	got, err := s.DocumentSourceDefGet(ctx, "ds-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "source-alpha" || got.Version != 1 {
		t.Errorf("got %+v", got)
	}
}

func testDocumentSourceDefVersionMonotonic(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		row := mkDocumentSourceDef(fmt.Sprintf("ds-mono-%d", i), "source-mono", "")
		written, err := s.DocumentSourceDefCreate(ctx, row)
		if err != nil {
			t.Fatalf("create #%d: %v", i, err)
		}
		if want := i + 1; written.Version != want {
			t.Errorf("create #%d: version = %d, want %d", i, written.Version, want)
		}
	}
}

func testDocumentSourceDefActivePointerIdempotent(t *testing.T, s store.Store) {
	ctx := context.Background()
	r1, _ := s.DocumentSourceDefCreate(ctx, mkDocumentSourceDef("ds-active-1", "source-active", ""))
	r2, _ := s.DocumentSourceDefCreate(ctx, mkDocumentSourceDef("ds-active-2", "source-active", ""))

	if err := s.DocumentSourceDefSetActive(ctx, "", "source-active", r1.DefID, "test", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.DocumentSourceDefGetActive(ctx, "", "source-active")
	if got.DefID != r1.DefID {
		t.Errorf("active = %s, want %s", got.DefID, r1.DefID)
	}
	if err := s.DocumentSourceDefSetActive(ctx, "", "source-active", r2.DefID, "test", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.DocumentSourceDefGetActive(ctx, "", "source-active")
	if got.DefID != r2.DefID {
		t.Errorf("after re-promote: active = %s, want %s", got.DefID, r2.DefID)
	}
}

// testDocumentSourceDefTenantIsolation mirrors testMemoryBackendDefTenantIsolation:
// two tenants own the same name with distinct bodies, each GetActive returns
// its own, and cross-tenant promote is refused.
func testDocumentSourceDefTenantIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	const name = "shared-source"

	aDef := mkDocumentSourceDef("dsti-a", name, "")
	aDef.TenantID = "tenant-a"
	aDef.Definition = json.RawMessage(`{"kind":"inprocess","v":"A"}`)
	aRow, err := s.DocumentSourceDefCreate(ctx, aDef)
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	bDef := mkDocumentSourceDef("dsti-b", name, "")
	bDef.TenantID = "tenant-b"
	bDef.Definition = json.RawMessage(`{"kind":"inprocess","v":"B"}`)
	bRow, err := s.DocumentSourceDefCreate(ctx, bDef)
	if err != nil {
		t.Fatalf("create B: %v", err)
	}

	if err := s.DocumentSourceDefSetActive(ctx, "tenant-a", name, aRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote A: %v", err)
	}
	if err := s.DocumentSourceDefSetActive(ctx, "tenant-b", name, bRow.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote B: %v", err)
	}

	gotA, err := s.DocumentSourceDefGetActive(ctx, "tenant-a", name)
	if err != nil {
		t.Fatalf("get active A: %v", err)
	}
	if gotA.DefID != aRow.DefID || gotA.TenantID != "tenant-a" || !jsonEqual(gotA.Definition, `{"kind":"inprocess","v":"A"}`) {
		t.Errorf("tenant-a clobbered: got def_id=%q tenant=%q def=%s", gotA.DefID, gotA.TenantID, gotA.Definition)
	}
	gotB, err := s.DocumentSourceDefGetActive(ctx, "tenant-b", name)
	if err != nil {
		t.Fatalf("get active B: %v", err)
	}
	if gotB.DefID != bRow.DefID || gotB.TenantID != "tenant-b" || !jsonEqual(gotB.Definition, `{"kind":"inprocess","v":"B"}`) {
		t.Errorf("tenant-b clobbered: got def_id=%q tenant=%q def=%s", gotB.DefID, gotB.TenantID, gotB.Definition)
	}

	// A def can only be promoted within its own tenant.
	if err := s.DocumentSourceDefSetActive(ctx, "tenant-b", name, aRow.DefID, "", store.DefPromoter{}); err == nil {
		t.Error("cross-tenant promote (A's def under tenant-b) unexpectedly succeeded")
	}
}

func testDocumentSourceDefRetireReversible(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, _ := s.DocumentSourceDefCreate(ctx, mkDocumentSourceDef("ds-retire", "source-retire", ""))
	if row.Retired {
		t.Error("freshly created row should not be retired")
	}
	if err := s.DocumentSourceDefSetRetired(ctx, row.DefID, true); err != nil {
		t.Fatal(err)
	}
	got, _ := s.DocumentSourceDefGet(ctx, row.DefID)
	if !got.Retired {
		t.Error("after retire(true): row should be retired")
	}
	if err := s.DocumentSourceDefSetRetired(ctx, row.DefID, false); err != nil {
		t.Fatal(err)
	}
	got, _ = s.DocumentSourceDefGet(ctx, row.DefID)
	if got.Retired {
		t.Error("after retire(false): row should NOT be retired")
	}
}

func testDocumentSourceDefParentNotFound(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := mkDocumentSourceDef("ds-orphan", "source-orphan", "ds-nonexistent")
	_, err := s.DocumentSourceDefCreate(ctx, row)
	if err == nil {
		t.Fatal("expected ErrDocumentSourceDefParentNotFound, got nil")
	}
	if !errors.Is(err, store.ErrDocumentSourceDefParentNotFound) {
		t.Errorf("got %v, want ErrDocumentSourceDefParentNotFound", err)
	}
}

func testDocumentSourceDefListByName(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_, err := s.DocumentSourceDefCreate(ctx, mkDocumentSourceDef(fmt.Sprintf("ds-list-%d", i), "source-list", ""))
		if err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.DocumentSourceDefListByName(ctx, "source-list")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Errorf("len = %d, want 3", len(rows))
	}
	// version DESC ordering
	if rows[0].Version != 3 || rows[1].Version != 2 || rows[2].Version != 1 {
		t.Errorf("ordering wrong; versions = %d/%d/%d, want 3/2/1",
			rows[0].Version, rows[1].Version, rows[2].Version)
	}
}

func testDocumentSourceDefListChildren(t *testing.T, s store.Store) {
	ctx := context.Background()
	parent, _ := s.DocumentSourceDefCreate(ctx, mkDocumentSourceDef("ds-parent", "source-tree", ""))
	for i := 0; i < 2; i++ {
		_, err := s.DocumentSourceDefCreate(ctx, mkDocumentSourceDef(fmt.Sprintf("ds-child-%d", i), fmt.Sprintf("source-child-%d", i), parent.DefID))
		if err != nil {
			t.Fatal(err)
		}
	}
	children, err := s.DocumentSourceDefListChildren(ctx, parent.DefID)
	if err != nil {
		t.Fatal(err)
	}
	if len(children) != 2 {
		t.Errorf("children len = %d, want 2", len(children))
	}
}

// ---- v1.x RFC E ScheduleDef runtime — sweeper-side state ----

// scheduleRuntimeFixture seeds one active schedule and returns its
// def_id. Used by every runtime test to avoid repeating boilerplate.
func scheduleRuntimeFixture(t *testing.T, s store.Store, name string) string {
	t.Helper()
	ctx := context.Background()
	defID := "sd-" + name
	if _, err := s.ScheduleDefCreate(ctx, mkScheduleDef(defID, name, "")); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.ScheduleDefSetActive(ctx, "", name, defID, "test", store.DefPromoter{}); err != nil {
		t.Fatalf("set active: %v", err)
	}
	return defID
}

func testScheduleRunStateSeedAndGet(t *testing.T, s store.Store) {
	ctx := context.Background()
	defID := scheduleRuntimeFixture(t, s, "rt-seed")
	next := time.Now().Add(1 * time.Hour).Truncate(time.Microsecond)

	if err := s.ScheduleRunStateSeed(ctx, defID, next); err != nil {
		t.Fatalf("seed: %v", err)
	}
	got, err := s.ScheduleRunStateGet(ctx, defID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !got.NextRunAt.Equal(next) {
		t.Errorf("next_run_at = %v, want %v", got.NextRunAt, next)
	}
	if got.LastRunID != "" || got.LastStatus != "" {
		t.Errorf("seed should leave last_* empty: %+v", got)
	}

	// Re-seed with a different next: should update without resetting last_*.
	// (last_* are empty in this case anyway, but the idempotence is the
	// contract — re-promoting an active def shouldn't wipe its history.)
	updated := next.Add(2 * time.Hour)
	if err := s.ScheduleRunStateSeed(ctx, defID, updated); err != nil {
		t.Fatalf("re-seed: %v", err)
	}
	got2, _ := s.ScheduleRunStateGet(ctx, defID)
	if !got2.NextRunAt.Equal(updated) {
		t.Errorf("re-seed next_run_at = %v, want %v", got2.NextRunAt, updated)
	}
}

func testScheduleRunStateListDueRespectsRetiredAndPaused(t *testing.T, s store.Store) {
	ctx := context.Background()
	now := time.Now().Truncate(time.Microsecond)

	// Three schedules: due-and-fireable, due-but-retired, due-but-paused.
	dueID := scheduleRuntimeFixture(t, s, "rt-due-go")
	retiredID := scheduleRuntimeFixture(t, s, "rt-due-retired")
	pausedID := scheduleRuntimeFixture(t, s, "rt-due-paused")

	past := now.Add(-1 * time.Minute)
	for _, id := range []string{dueID, retiredID, pausedID} {
		if err := s.ScheduleRunStateSeed(ctx, id, past); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	if err := s.ScheduleDefSetRetired(ctx, retiredID, true); err != nil {
		t.Fatalf("retire: %v", err)
	}
	if err := s.ScheduleRunStatePause(ctx, pausedID, now.Add(1*time.Hour)); err != nil {
		t.Fatalf("pause: %v", err)
	}

	due, err := s.ScheduleRunStateListDue(ctx, now)
	if err != nil {
		t.Fatalf("list due: %v", err)
	}
	names := make(map[string]bool)
	for _, d := range due {
		names[d.DefID] = true
	}
	if !names[dueID] {
		t.Errorf("due-and-fireable schedule missing from due list")
	}
	if names[retiredID] {
		t.Errorf("retired schedule should not appear in due list")
	}
	if names[pausedID] {
		t.Errorf("paused schedule should not appear in due list")
	}
}

// testScheduleRunStateListDueCarriesOwnerAndProvenance: the sweeper decides
// where a due row executes, and whether a tenant-less consolidation fan-out may
// sweep every tenant, from the row's OWNING tenant and its
// bootstrapped_from_static flag — neither of which is in the definition body.
func testScheduleRunStateListDueCarriesOwnerAndProvenance(t *testing.T, s store.Store) {
	ctx := context.Background()
	now := time.Now().Truncate(time.Microsecond)
	for _, r := range []struct {
		id, name, owner string
		bootstrapped    bool
	}{
		{"sd-due-owned", "due-owned", "acme", false},
		{"sd-due-yaml", "due-yaml", "", true},
	} {
		row := mkScheduleDef(r.id, r.name, "")
		row.TenantID = r.owner
		row.BootstrappedFromStatic = r.bootstrapped
		if _, err := s.ScheduleDefCreate(ctx, row); err != nil {
			t.Fatalf("create %s: %v", r.id, err)
		}
		if err := s.ScheduleDefSetActive(ctx, r.owner, r.name, r.id, "test", store.DefPromoter{}); err != nil {
			t.Fatalf("set active %s: %v", r.id, err)
		}
		if err := s.ScheduleRunStateSeed(ctx, r.id, now.Add(-time.Minute)); err != nil {
			t.Fatalf("seed %s: %v", r.id, err)
		}
	}
	due, err := s.ScheduleRunStateListDue(ctx, now)
	if err != nil {
		t.Fatalf("list due: %v", err)
	}
	got := map[string]store.ScheduleDueRow{}
	for _, d := range due {
		got[d.DefID] = d
	}
	if d, ok := got["sd-due-owned"]; !ok || d.OwnerTenantID != "acme" || d.BootstrappedFromStatic {
		t.Errorf("tenant-owned row (listed %v): owner %q bootstrapped %v, want acme false", ok, d.OwnerTenantID, d.BootstrappedFromStatic)
	}
	if d, ok := got["sd-due-yaml"]; !ok || d.OwnerTenantID != "" || !d.BootstrappedFromStatic {
		t.Errorf("yaml row (listed %v): owner %q bootstrapped %v, want empty owner, bootstrapped", ok, d.OwnerTenantID, d.BootstrappedFromStatic)
	}
}

func testScheduleRunStateRecordResult(t *testing.T, s store.Store) {
	ctx := context.Background()
	defID := scheduleRuntimeFixture(t, s, "rt-result")
	start := time.Now().Truncate(time.Microsecond)
	if err := s.ScheduleRunStateSeed(ctx, defID, start); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := s.ScheduleRunStateRecordResult(ctx, store.ScheduleRunResult{
		DefID:      defID,
		LastRunID:  "r_abc",
		LastStatus: "completed",
		LastRunAt:  start,
	}); err != nil {
		t.Fatalf("record result: %v", err)
	}
	got, _ := s.ScheduleRunStateGet(ctx, defID)
	if got.LastRunID != "r_abc" || got.LastStatus != "completed" {
		t.Errorf("got %+v", got)
	}
	// RFC DZ: recording an outcome never moves next_run_at — the claim did,
	// before the fire. A late result must not rewind a slot another replica
	// has since claimed.
	if !got.NextRunAt.Equal(start) {
		t.Errorf("next_run_at moved by a result write: %v, want %v", got.NextRunAt, start)
	}
	if !got.LastRunAt.Equal(start) {
		t.Errorf("last_run_at = %v, want %v", got.LastRunAt, start)
	}
	// RFC S / F36: the first record had CountAsFire unset → fire_count
	// stays 0 (a non-fire advance must not consume a max_fires budget).
	if got.FireCount != 0 {
		t.Errorf("fire_count = %d after CountAsFire=false record, want 0", got.FireCount)
	}
	// CountAsFire=true increments by exactly one per call.
	for want := 1; want <= 2; want++ {
		if err := s.ScheduleRunStateRecordResult(ctx, store.ScheduleRunResult{
			DefID:       defID,
			LastRunID:   "r_fire",
			LastStatus:  "completed",
			LastRunAt:   start,
			CountAsFire: true,
		}); err != nil {
			t.Fatalf("record fire %d: %v", want, err)
		}
		got, _ = s.ScheduleRunStateGet(ctx, defID)
		if got.FireCount != want {
			t.Errorf("fire_count = %d after %d fires, want %d", got.FireCount, want, want)
		}
	}

	// Record on unknown def_id returns ErrNotFound.
	err := s.ScheduleRunStateRecordResult(ctx, store.ScheduleRunResult{
		DefID:     "unknown",
		LastRunID: "r_nope",
	})
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("record result on unknown def_id should return ErrNotFound; got %v", err)
	}
}

// RFC DZ: a slot is taken once. The claim moves next_run_at from the slot the
// caller listed to the next one, only if it is still that slot — so of two
// replicas that listed the same due row, exactly one fires it.
func testScheduleRunStateClaimTakesASlotOnce(t *testing.T, s store.Store) {
	ctx := context.Background()
	defID := scheduleRuntimeFixture(t, s, "rt-claim")
	slot := time.Now().Add(-time.Minute).Truncate(time.Microsecond)
	if err := s.ScheduleRunStateSeed(ctx, defID, slot); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// Read the slot back as a lister would: the claim compares against the
	// stored value, so it must survive the store's own precision.
	listed, err := s.ScheduleRunStateGet(ctx, defID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	next := slot.Add(time.Hour)
	at := time.Now().Truncate(time.Microsecond)
	claim := store.ScheduleSlotClaim{DefID: defID, Slot: listed.NextRunAt, NextRunAt: next, ClaimedBy: "replica-a", ClaimedAt: at}
	won, err := s.ScheduleRunStateClaim(ctx, claim)
	if err != nil || !won {
		t.Fatalf("first claim: won=%v err=%v, want true", won, err)
	}
	claim.ClaimedBy = "replica-b"
	if won, err := s.ScheduleRunStateClaim(ctx, claim); err != nil || won {
		t.Fatalf("second claim of the same slot: won=%v err=%v, want false", won, err)
	}
	got, _ := s.ScheduleRunStateGet(ctx, defID)
	if !got.NextRunAt.Equal(next) || !got.SlotAt.Equal(listed.NextRunAt) || got.ClaimedBy != "replica-a" || !got.ClaimedAt.Equal(at) {
		t.Errorf("after claim: next=%v slot=%v by=%q at=%v; want %v %v replica-a %v",
			got.NextRunAt, got.SlotAt, got.ClaimedBy, got.ClaimedAt, next, listed.NextRunAt, at)
	}

	// A paused schedule's slot is not taken, even when it matches.
	if err := s.ScheduleRunStatePause(ctx, defID, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("pause: %v", err)
	}
	paused := store.ScheduleSlotClaim{DefID: defID, Slot: next, NextRunAt: next.Add(time.Hour), ClaimedAt: time.Now()}
	if won, err := s.ScheduleRunStateClaim(ctx, paused); err != nil || won {
		t.Errorf("claim of a paused schedule: won=%v err=%v, want false", won, err)
	}

	// An unknown def is simply not taken.
	if won, err := s.ScheduleRunStateClaim(ctx, store.ScheduleSlotClaim{DefID: "unknown", Slot: slot, NextRunAt: next, ClaimedAt: at}); err != nil || won {
		t.Errorf("claim of an unknown def: won=%v err=%v, want false", won, err)
	}
}

// A started run is tracked and counted as a fire; finishing it records the
// outcome once — the second finisher (the reconciler racing the replica that
// ran it) gets false and must not dispatch hooks.
func testScheduleActiveRunFinishesOnce(t *testing.T, s store.Store) {
	ctx := context.Background()
	defID := scheduleRuntimeFixture(t, s, "rt-active")
	if err := s.ScheduleRunStateSeed(ctx, defID, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	slot := time.Now().Add(-time.Minute).Truncate(time.Microsecond)
	started := time.Now().Truncate(time.Microsecond)
	for i, runID := range []string{"run-a", "run-b"} {
		if err := s.ScheduleActiveRunStart(ctx, store.ScheduleActiveRun{
			DefID: defID, RunID: runID, SlotAt: slot.Add(time.Duration(i) * time.Second),
			CatchUp: i == 1, StartedAt: started.Add(time.Duration(i) * time.Second), ClaimedBy: "replica-a",
		}); err != nil {
			t.Fatalf("start %s: %v", runID, err)
		}
	}
	st, _ := s.ScheduleRunStateGet(ctx, defID)
	if st.LastStatus != "running" || st.LastRunID != "run-b" || st.FireCount != 2 {
		t.Errorf("after two starts: status=%q run=%q fire_count=%d, want running run-b 2", st.LastStatus, st.LastRunID, st.FireCount)
	}
	active, err := s.ScheduleActiveRunsList(ctx, defID)
	if err != nil || len(active) != 2 {
		t.Fatalf("active = %v err=%v, want 2 rows", active, err)
	}
	if a := active[0]; a.RunID != "run-a" || !a.SlotAt.Equal(slot) || a.CatchUp || a.ClaimedBy != "replica-a" || !a.StartedAt.Equal(started) {
		t.Errorf("first active row = %+v", a)
	}
	if !active[1].CatchUp {
		t.Errorf("second active row lost catch_up")
	}
	// A second start of the same run is refused: one row per run.
	if err := s.ScheduleActiveRunStart(ctx, store.ScheduleActiveRun{DefID: defID, RunID: "run-a", SlotAt: slot, StartedAt: started}); err == nil {
		t.Errorf("a second start of run-a was accepted")
	}

	finished := time.Now().Truncate(time.Microsecond)
	fin := store.ScheduleRunFinish{DefID: defID, RunID: "run-a", Status: "failed", Error: "boom", FinishedAt: finished}
	if won, err := s.ScheduleActiveRunFinish(ctx, fin); err != nil || !won {
		t.Fatalf("first finish: won=%v err=%v, want true", won, err)
	}
	if won, err := s.ScheduleActiveRunFinish(ctx, fin); err != nil || won {
		t.Fatalf("second finish of the same run: won=%v err=%v, want false", won, err)
	}
	st, _ = s.ScheduleRunStateGet(ctx, defID)
	if st.LastStatus != "failed" || st.LastError != "boom" || st.LastRunID != "run-a" || !st.FinishedAt.Equal(finished) || st.FireCount != 2 {
		t.Errorf("after finish: status=%q err=%q run=%q finished=%v fire_count=%d", st.LastStatus, st.LastError, st.LastRunID, st.FinishedAt, st.FireCount)
	}
	if active, _ := s.ScheduleActiveRunsList(ctx, defID); len(active) != 1 || active[0].RunID != "run-b" {
		t.Errorf("active after finishing run-a = %+v, want only run-b", active)
	}
	// A run whose def's state is gone still finishes.
	if won, err := s.ScheduleActiveRunFinish(ctx, store.ScheduleRunFinish{DefID: "gone", RunID: "run-b", Status: "completed", FinishedAt: finished}); err != nil || !won {
		t.Errorf("finish under a wrong def: won=%v err=%v, want true (the row is keyed by run)", won, err)
	}

	// Snapshot round trip.
	if ok, err := s.SnapshotRestoreScheduleActiveRun(ctx, store.ScheduleActiveRun{DefID: defID, RunID: "run-c", SlotAt: slot, StartedAt: started}); err != nil || !ok {
		t.Fatalf("restore: ok=%v err=%v", ok, err)
	}
	if ok, err := s.SnapshotRestoreScheduleActiveRun(ctx, store.ScheduleActiveRun{DefID: defID, RunID: "run-c", SlotAt: slot, StartedAt: started}); err != nil || ok {
		t.Errorf("restore over a live row: ok=%v err=%v, want false", ok, err)
	}
	all, err := s.SnapshotReadScheduleActiveRuns(ctx)
	if err != nil || len(all) != 1 || all[0].RunID != "run-c" {
		t.Errorf("snapshot read = %+v err=%v, want only run-c", all, err)
	}
}

// The reconciler's list holds a tracked run once its run is terminal or gone,
// never while it is still running.
func testScheduleActiveRunsListEndedFindsOnlyEndedRuns(t *testing.T, s store.Store) {
	ctx := context.Background()
	defID := scheduleRuntimeFixture(t, s, "rt-ended")
	if err := s.ScheduleRunStateSeed(ctx, defID, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	sess, err := s.CreateSession(ctx, "", "default", "")
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	running, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a-running"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	done, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a-done"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if err := s.FinishRun(ctx, done.ID, store.RunFailed, "error", store.Usage{}, "heartbeat_timeout"); err != nil {
		t.Fatalf("finish run: %v", err)
	}
	now := time.Now().Truncate(time.Microsecond)
	for i, runID := range []string{running.ID, done.ID, "run-purged"} {
		if err := s.ScheduleActiveRunStart(ctx, store.ScheduleActiveRun{DefID: defID, RunID: runID, SlotAt: now, StartedAt: now.Add(time.Duration(i) * time.Second)}); err != nil {
			t.Fatalf("start %s: %v", runID, err)
		}
	}
	ended, err := s.ScheduleActiveRunsListEnded(ctx, 10)
	if err != nil {
		t.Fatalf("list ended: %v", err)
	}
	if len(ended) != 2 {
		t.Fatalf("ended = %+v, want the failed run and the purged one", ended)
	}
	if e := ended[0]; e.RunID != done.ID || !e.RunFound || e.RunStatus != store.RunFailed || e.RunError != "heartbeat_timeout" || e.AgentID != "a-done" {
		t.Errorf("ended[0] = %+v, want the failed run with its error and agent", e)
	}
	if e := ended[1]; e.RunID != "run-purged" || e.RunFound {
		t.Errorf("ended[1] = %+v, want the purged run, not found", e)
	}
	if one, _ := s.ScheduleActiveRunsListEnded(ctx, 1); len(one) != 1 {
		t.Errorf("limit 1 returned %d rows", len(one))
	}
}

// A catch-up claim records the backlog it drains (catch_up_until), which the
// due list hands back so the next claim knows its slot is still catch-up; a
// live claim clears it. missed_slots keeps the last non-zero count.
func testScheduleRunStateClaimCarriesTheBacklog(t *testing.T, s store.Store) {
	ctx := context.Background()
	defID := scheduleRuntimeFixture(t, s, "rt-backlog")
	base := time.Now().Add(-3 * time.Hour).Truncate(time.Microsecond)
	if err := s.ScheduleRunStateSeed(ctx, defID, base); err != nil {
		t.Fatalf("seed: %v", err)
	}
	listed, _ := s.ScheduleRunStateGet(ctx, defID)
	until := base.Add(2 * time.Hour)
	if won, err := s.ScheduleRunStateClaim(ctx, store.ScheduleSlotClaim{
		DefID: defID, Slot: listed.NextRunAt, NextRunAt: base.Add(time.Hour), ClaimedAt: time.Now(),
		CatchUpUntil: until, MissedSlots: 7,
	}); err != nil || !won {
		t.Fatalf("catch-up claim: won=%v err=%v", won, err)
	}
	due, err := s.ScheduleRunStateListDue(ctx, time.Now())
	if err != nil {
		t.Fatalf("list due: %v", err)
	}
	var row *store.ScheduleDueRow
	for i := range due {
		if due[i].DefID == defID {
			row = &due[i]
		}
	}
	if row == nil || !row.CatchUpUntil.Equal(until) {
		t.Fatalf("due row = %+v, want catch_up_until %v", row, until)
	}
	if st, _ := s.ScheduleRunStateGet(ctx, defID); st.MissedSlots != 7 || !st.CatchUpUntil.Equal(until) {
		t.Errorf("state missed=%d until=%v, want 7 %v", st.MissedSlots, st.CatchUpUntil, until)
	}
	// A live claim clears the backlog and keeps the recorded count.
	if won, err := s.ScheduleRunStateClaim(ctx, store.ScheduleSlotClaim{
		DefID: defID, Slot: row.NextRunAt, NextRunAt: time.Now().Add(time.Hour).Truncate(time.Microsecond), ClaimedAt: time.Now(),
	}); err != nil || !won {
		t.Fatalf("live claim: won=%v err=%v", won, err)
	}
	if st, _ := s.ScheduleRunStateGet(ctx, defID); st.MissedSlots != 7 || !st.CatchUpUntil.IsZero() {
		t.Errorf("after a live claim: missed=%d until=%v, want 7 and none", st.MissedSlots, st.CatchUpUntil)
	}
}

func testScheduleRunStatePauseResume(t *testing.T, s store.Store) {
	ctx := context.Background()
	defID := scheduleRuntimeFixture(t, s, "rt-pause")
	now := time.Now().Truncate(time.Microsecond)
	if err := s.ScheduleRunStateSeed(ctx, defID, now); err != nil {
		t.Fatalf("seed: %v", err)
	}

	until := now.Add(2 * time.Hour)
	if err := s.ScheduleRunStatePause(ctx, defID, until); err != nil {
		t.Fatalf("pause: %v", err)
	}
	got, _ := s.ScheduleRunStateGet(ctx, defID)
	if !got.PausedUntil.Equal(until) {
		t.Errorf("paused_until = %v, want %v", got.PausedUntil, until)
	}

	// Resume = pause with zero time clears the field.
	if err := s.ScheduleRunStatePause(ctx, defID, time.Time{}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	got2, _ := s.ScheduleRunStateGet(ctx, defID)
	if !got2.PausedUntil.IsZero() {
		t.Errorf("resume should clear paused_until; got %v", got2.PausedUntil)
	}
}

func testEvaluationSubmitAndAggregate(t *testing.T, s store.Store) {
	ctx := context.Background()
	def, err := s.AgentDefCreate(ctx, mkDef("eval-d", "evalagent", ""))
	if err != nil {
		t.Fatal(err)
	}
	// Submit 5 evals with known scores.
	scores := []float64{0.1, 0.3, 0.5, 0.7, 0.9}
	for i, sc := range scores {
		_, err := s.EvaluationSubmit(ctx, store.EvaluationRow{
			EvalID:      fmt.Sprintf("ev-%d", i),
			RunID:       fmt.Sprintf("r-%d", i),
			DefID:       def.DefID,
			Score:       sc,
			EmitterRole: "self",
			Dimensions:  map[string]float64{"correctness": sc},
		})
		if err != nil {
			t.Fatalf("submit %d: %v", i, err)
		}
		time.Sleep(time.Microsecond) // ensure created_at ordering
	}
	agg, err := s.EvaluationAggregate(ctx, def.DefID, store.AggregateOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if agg.Count != 5 {
		t.Errorf("count = %d, want 5", agg.Count)
	}
	if agg.Score.Mean < 0.49 || agg.Score.Mean > 0.51 {
		t.Errorf("mean = %f, want ~0.5", agg.Score.Mean)
	}
	if agg.Score.Min != 0.1 {
		t.Errorf("min = %f", agg.Score.Min)
	}
	if agg.Score.Max != 0.9 {
		t.Errorf("max = %f", agg.Score.Max)
	}
	if agg.Score.Median != 0.5 {
		t.Errorf("median = %f, want 0.5", agg.Score.Median)
	}
	if agg.Score.Latest != 0.9 {
		t.Errorf("latest = %f, want 0.9 (newest)", agg.Score.Latest)
	}
	// Dimensions captured.
	corr, ok := agg.Dimensions["correctness"]
	if !ok {
		t.Fatal("no correctness dimension in aggregate")
	}
	if corr.Mean < 0.49 || corr.Mean > 0.51 {
		t.Errorf("correctness mean = %f", corr.Mean)
	}
}

func testEvaluationAggregateWithLineage(t *testing.T, s store.Store) {
	ctx := context.Background()
	root, err := s.AgentDefCreate(ctx, mkDef("ln-root", "lineageagent", ""))
	if err != nil {
		t.Fatal(err)
	}
	child, err := s.AgentDefCreate(ctx, mkDef("ln-child", "lineageagent", root.DefID))
	if err != nil {
		t.Fatal(err)
	}
	// 2 evals on root, 3 evals on child.
	for i := 0; i < 2; i++ {
		_, _ = s.EvaluationSubmit(ctx, store.EvaluationRow{
			EvalID: fmt.Sprintf("rt-%d", i), RunID: fmt.Sprintf("r-rt-%d", i),
			DefID: root.DefID, Score: 0.5, EmitterRole: "external",
		})
	}
	for i := 0; i < 3; i++ {
		_, _ = s.EvaluationSubmit(ctx, store.EvaluationRow{
			EvalID: fmt.Sprintf("ch-%d", i), RunID: fmt.Sprintf("r-ch-%d", i),
			DefID: child.DefID, Score: 1.0, EmitterRole: "external",
		})
	}
	// Without lineage: only child's 3.
	agg, err := s.EvaluationAggregate(ctx, child.DefID, store.AggregateOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if agg.Count != 3 {
		t.Errorf("no-lineage count = %d, want 3", agg.Count)
	}
	// With lineage: 3 + 2 = 5.
	agg, err = s.EvaluationAggregate(ctx, child.DefID, store.AggregateOpts{IncludeLineage: true})
	if err != nil {
		t.Fatal(err)
	}
	if agg.Count != 5 {
		t.Errorf("with-lineage count = %d, want 5", agg.Count)
	}
	if !agg.LineageIncluded {
		t.Error("LineageIncluded flag not set")
	}
}

// A shared def is scored from every tenant's runs. A confined read keeps only
// the named tenant's evaluations, filters BEFORE the limit (so a page is not
// short when the newest rows are another tenant's), treats a run without a
// tenant as the "" tenant, and drops an evaluation whose run row is gone.
func testEvaluationTenantFilterKeepsOnlyThatTenantsRuns(t *testing.T, s store.Store) {
	ctx := context.Background()
	def, err := s.AgentDefCreate(ctx, mkDef("tf-shared", "tfagent", ""))
	if err != nil {
		t.Fatal(err)
	}
	runIn := func(tenant string) string {
		t.Helper()
		sess, err := s.CreateSession(ctx, tenant, "tfagent", "u-"+tenant)
		if err != nil {
			t.Fatalf("CreateSession(%q): %v", tenant, err)
		}
		run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{TenantID: tenant, AgentDefID: def.DefID})
		if err != nil {
			t.Fatalf("CreateRun(%q): %v", tenant, err)
		}
		return run.ID
	}
	acme, globex, shared := runIn("acme"), runIn("globex"), runIn("")
	// Oldest first: acme's two, then the rows a post-limit filter would let
	// crowd acme's out of a two-row page.
	for i, ev := range []struct {
		runID string
		score float64
	}{
		{acme, 0.2}, {acme, 0.4}, {shared, 0.6}, {globex, 0.8}, {"r-tf-gone", 1.0},
	} {
		if _, err := s.EvaluationSubmit(ctx, store.EvaluationRow{
			EvalID: fmt.Sprintf("tf-%d", i), RunID: ev.runID, DefID: def.DefID,
			Score: ev.score, EmitterRole: "self",
		}); err != nil {
			t.Fatalf("submit %d: %v", i, err)
		}
		time.Sleep(time.Millisecond) // distinct created_at for the ordering
	}

	confined := func(tenant string) store.EvaluationTenantFilter {
		return store.EvaluationTenantFilter{Confined: true, TenantID: tenant}
	}
	all, err := s.EvaluationListForDef(ctx, def.DefID, 0, store.EvaluationTenantFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 5 {
		t.Errorf("unconfined list = %d rows, want 5", len(all))
	}
	page, err := s.EvaluationListForDef(ctx, def.DefID, 2, confined("acme"))
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 2 {
		t.Fatalf("acme page of 2 = %d rows, want 2 (the filter must apply before the limit)", len(page))
	}
	for _, r := range page {
		if r.RunID != acme {
			t.Errorf("acme page holds %s of run %s", r.EvalID, r.RunID)
		}
	}
	for _, tc := range []struct {
		tenant string
		count  int
		mean   float64
	}{
		{"acme", 2, 0.3},
		{"globex", 1, 0.8},
		{"", 1, 0.6},
		{"initech", 0, 0},
	} {
		agg, err := s.EvaluationAggregate(ctx, def.DefID, store.AggregateOpts{Tenant: confined(tc.tenant)})
		if err != nil {
			t.Fatal(err)
		}
		if agg.Count != tc.count || agg.Score.Mean < tc.mean-0.001 || agg.Score.Mean > tc.mean+0.001 {
			t.Errorf("aggregate confined to %q = count %d mean %f, want count %d mean %f",
				tc.tenant, agg.Count, agg.Score.Mean, tc.count, tc.mean)
		}
	}
	agg, err := s.EvaluationAggregate(ctx, def.DefID, store.AggregateOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if agg.Count != 5 {
		t.Errorf("unconfined aggregate count = %d, want 5", agg.Count)
	}
}

// ---- v0.8.x Process-resource metrics sampler ----

// metricsMakeSample builds a ProcessSample for tests. Caller may
// adjust fields before passing to MetricsWriteSample.
func metricsMakeSample(t *testing.T, sampledAt time.Time, active, queued int, rss int64) store.ProcessSample {
	t.Helper()
	return store.ProcessSample{
		SampleID:            store.MintSampleID(sampledAt),
		SampledAt:           sampledAt,
		ActiveRuns:          active,
		QueuedRuns:          queued,
		LoomcycleRSSBytes:   rss,
		LoomcycleHeapAlloc:  rss / 2,
		LoomcycleHeapInuse:  rss / 3,
		LoomcycleGoroutines: 50,
		LoomcycleCPUPctX100: 1234,
	}
}

func testMetricsWriteAndQuery(t *testing.T, s store.Store) {
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Microsecond)
	samples := []store.ProcessSample{
		metricsMakeSample(t, base.Add(-3*time.Second), 1, 0, 100<<20),
		metricsMakeSample(t, base.Add(-2*time.Second), 2, 1, 110<<20),
		metricsMakeSample(t, base.Add(-1*time.Second), 3, 0, 95<<20),
	}
	// Cluster mode stamps replica_id; single-replica leaves it empty.
	// Mix both shapes to assert the column round-trips and that an
	// empty value comes back empty (not a spurious NULL→"" mismatch).
	samples[1].ReplicaID = "replica-b"
	for _, sa := range samples {
		if err := s.MetricsWriteSample(ctx, sa); err != nil {
			t.Fatalf("MetricsWriteSample: %v", err)
		}
	}
	got, nextCursor, err := s.MetricsSampleWindow(ctx, base.Add(-10*time.Second), base, 0, "")
	if err != nil {
		t.Fatalf("MetricsSampleWindow: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d samples, want 3", len(got))
	}
	if nextCursor != "" {
		t.Errorf("nextCursor = %q, want empty (only 3 rows ≤ default limit 200)", nextCursor)
	}
	// Ordering: sampled_at ASC.
	for i := 1; i < len(got); i++ {
		if !got[i].SampledAt.After(got[i-1].SampledAt) && !got[i].SampledAt.Equal(got[i-1].SampledAt) {
			t.Errorf("sample %d at %v not >= sample %d at %v", i, got[i].SampledAt, i-1, got[i-1].SampledAt)
		}
	}
	// Field round-trip on the first sample.
	if got[0].ActiveRuns != 1 || got[0].QueuedRuns != 0 || got[0].LoomcycleRSSBytes != 100<<20 {
		t.Errorf("sample[0] round-trip failed: %+v", got[0])
	}
	// replica_id round-trip: middle sample carries one, the others don't.
	if got[0].ReplicaID != "" {
		t.Errorf("sample[0] replica_id = %q, want empty", got[0].ReplicaID)
	}
	if got[1].ReplicaID != "replica-b" {
		t.Errorf("sample[1] replica_id = %q, want %q", got[1].ReplicaID, "replica-b")
	}
}

func testMetricsSweep(t *testing.T, s store.Store) {
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Microsecond)
	// Two old samples, one fresh sample.
	old1 := metricsMakeSample(t, base.Add(-10*time.Minute), 1, 0, 50<<20)
	old2 := metricsMakeSample(t, base.Add(-5*time.Minute), 1, 0, 60<<20)
	fresh := metricsMakeSample(t, base.Add(-30*time.Second), 1, 0, 70<<20)
	for _, sa := range []store.ProcessSample{old1, old2, fresh} {
		if err := s.MetricsWriteSample(ctx, sa); err != nil {
			t.Fatalf("MetricsWriteSample: %v", err)
		}
	}
	// Cutoff = 2 minutes ago. Should delete the two older samples.
	deleted, err := s.MetricsSweep(ctx, base.Add(-2*time.Minute))
	if err != nil {
		t.Fatalf("MetricsSweep: %v", err)
	}
	if deleted != 2 {
		t.Errorf("deleted %d, want 2", deleted)
	}
	// The fresh sample survives.
	got, _, err := s.MetricsSampleWindow(ctx, base.Add(-1*time.Hour), base, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Errorf("post-sweep window len = %d, want 1", len(got))
	}
	// Second sweep with the same cutoff is idempotent (0 deleted).
	deleted2, err := s.MetricsSweep(ctx, base.Add(-2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if deleted2 != 0 {
		t.Errorf("second sweep deleted %d, want 0", deleted2)
	}
}

func testMetricsRunSummaryEmpty(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "default", "")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_metric_empty"})
	if err := s.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{Model: "x"}, ""); err != nil {
		t.Fatal(err)
	}
	// No samples written; summary should return zero-valued window
	// (not an error) with SampleCount=0.
	summary, err := s.MetricsRunSummary(ctx, run.ID)
	if err != nil {
		t.Fatalf("MetricsRunSummary on run with no samples: %v", err)
	}
	if summary.SampleCount != 0 {
		t.Errorf("SampleCount = %d, want 0", summary.SampleCount)
	}
	if summary.PeakRSSBytes != 0 || summary.MeanRSSBytes != 0 || summary.MaxCPUPctX100 != 0 {
		t.Errorf("expected zero-valued metrics, got %+v", summary)
	}
	if summary.RunID != run.ID {
		t.Errorf("RunID = %q, want %q", summary.RunID, run.ID)
	}
}

func testMetricsRunSummaryWithSamples(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "default", "")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_metric_with"})
	// Wait one ms so the samples fall strictly after started_at.
	// (Postgres TIMESTAMPTZ has microsecond resolution; sqlite is
	// nanosecond. Both are fine here.)
	time.Sleep(2 * time.Millisecond)
	now := time.Now().UTC().Truncate(time.Microsecond)
	// Three samples in this run's window, descending RSS.
	for i, rss := range []int64{120 << 20, 200 << 20, 150 << 20} {
		_ = i
		sa := metricsMakeSample(t, now.Add(time.Duration(i)*time.Millisecond), 1, 0, rss)
		sa.LoomcycleCPUPctX100 = 1000 + (i+1)*500 // 1500, 2000, 2500
		if err := s.MetricsWriteSample(ctx, sa); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(2 * time.Millisecond)
	// Finish the run AFTER the samples so the window covers them.
	if err := s.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{Model: "x"}, ""); err != nil {
		t.Fatal(err)
	}
	summary, err := s.MetricsRunSummary(ctx, run.ID)
	if err != nil {
		t.Fatalf("MetricsRunSummary: %v", err)
	}
	if summary.SampleCount != 3 {
		t.Errorf("SampleCount = %d, want 3", summary.SampleCount)
	}
	// Peak should match the largest of the three.
	if summary.PeakRSSBytes != 200<<20 {
		t.Errorf("PeakRSSBytes = %d, want %d", summary.PeakRSSBytes, int64(200<<20))
	}
	if summary.MaxCPUPctX100 != 2500 {
		t.Errorf("MaxCPUPctX100 = %d, want 2500", summary.MaxCPUPctX100)
	}
	// Mean is approximately (120+200+150)/3 = ~156 MB.
	if summary.MeanRSSBytes < 150<<20 || summary.MeanRSSBytes > 170<<20 {
		t.Errorf("MeanRSSBytes = %d, want ~157 MB", summary.MeanRSSBytes)
	}
}

func testMetricsRunSummaryInFlight(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "default", "")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_metric_inflight"})
	time.Sleep(2 * time.Millisecond)
	now := time.Now().UTC().Truncate(time.Microsecond)
	sa := metricsMakeSample(t, now, 1, 0, 80<<20)
	if err := s.MetricsWriteSample(ctx, sa); err != nil {
		t.Fatal(err)
	}
	// Run NOT finished — completed_at is NULL. Summary must still
	// pick up the sample by using COALESCE(completed_at, now) as
	// the upper bound.
	summary, err := s.MetricsRunSummary(ctx, run.ID)
	if err != nil {
		t.Fatalf("MetricsRunSummary on in-flight run: %v", err)
	}
	if summary.SampleCount != 1 {
		t.Errorf("SampleCount = %d, want 1", summary.SampleCount)
	}
	if summary.PeakRSSBytes != 80<<20 {
		t.Errorf("PeakRSSBytes = %d, want %d", summary.PeakRSSBytes, int64(80<<20))
	}
	// CompletedAt should be the zero value on in-flight runs.
	if !summary.CompletedAt.IsZero() {
		t.Errorf("CompletedAt = %v, want zero (run is in-flight)", summary.CompletedAt)
	}
}

func testMetricsRunSummaryNotFound(t *testing.T, s store.Store) {
	_, err := s.MetricsRunSummary(context.Background(), "r_does_not_exist")
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("got %v (%T), want *store.ErrNotFound", err, err)
	}
	if nf != nil && nf.Kind != "run" {
		t.Errorf("Kind = %q, want run", nf.Kind)
	}
}

// ---- Interruption (v0.8.16) ----------------------------------------

// makeRunForInterrupt creates a session + run with given identity
// fields. Returns the run_id. Helper so each interruption test
// doesn't repeat the boilerplate.
func makeRunForInterrupt(t *testing.T, s store.Store, userID, agentID, agentName string) (sessID, runID string) {
	t.Helper()
	ctx := context.Background()
	sess, err := s.CreateSession(ctx, "t", agentName, userID)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{
		AgentID: agentID,
		UserID:  userID,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	return sess.ID, run.ID
}

// makeRunForInterruptTenant is makeRunForInterrupt with an explicit tenant
// stamped onto the run row (CreateRun denormalises identity.TenantID — the
// column InterruptListByUser's tenant filter reads). Returns the run id.
func makeRunForInterruptTenant(t *testing.T, s store.Store, tenant, userID, agentID, agentName string) (runID string) {
	t.Helper()
	ctx := context.Background()
	sess, err := s.CreateSession(ctx, tenant, agentName, userID)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{
		AgentID:  agentID,
		UserID:   userID,
		TenantID: tenant,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	return run.ID
}

func testInterruptCreateAndGet(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, runID := makeRunForInterrupt(t, s, "u_alice", "a_intr_1", "batch-processor")

	id := store.MintInterruptID(time.Now())
	row := store.InterruptRow{
		InterruptID: id,
		RunID:       runID,
		Kind:        store.InterruptKindQuestion,
		Question:    "Proceed with delete?",
		Options:     json.RawMessage(`["Yes","No"]`),
		ContextData: "47 records pending",
		Priority:    store.InterruptPriorityNormal,
		UserID:      "u_alice",
		AgentID:     "a_intr_1",
		AgentName:   "batch-processor",
		CreatedAt:   time.Now(),
		ExpiresAt:   time.Now().Add(1 * time.Hour),
	}
	got, err := s.InterruptCreate(ctx, row)
	if err != nil {
		t.Fatalf("InterruptCreate: %v", err)
	}
	if got != id {
		t.Errorf("returned id = %q, want %q", got, id)
	}

	r, err := s.InterruptGet(ctx, id)
	if err != nil {
		t.Fatalf("InterruptGet: %v", err)
	}
	if r.Status != store.InterruptStatusPending {
		t.Errorf("Status = %q, want pending", r.Status)
	}
	if r.Question != "Proceed with delete?" {
		t.Errorf("Question = %q", r.Question)
	}
	if string(r.Options) == "" || string(r.Options) == "null" {
		t.Errorf("Options round-trip empty: %q", string(r.Options))
	}
	if r.UserID != "u_alice" {
		t.Errorf("UserID = %q, want u_alice (denormalised at create)", r.UserID)
	}
	if r.ExpiresAt.IsZero() {
		t.Error("ExpiresAt round-tripped zero; want non-zero")
	}
	// A subtest rather than a Run table entry: Run is held to its length
	// (scripts/ci/funclen).
	t.Run("AllowOtherRoundTripsEveryRead", func(t *testing.T) { testInterruptAllowOtherRoundTripsEveryRead(t, s) })
	t.Run("RecommendedRoundTripsEveryRead", func(t *testing.T) { testInterruptRecommendedRoundTripsEveryRead(t, s) })
	t.Run("WalkPauseRoundTripsEveryRead", func(t *testing.T) { testInterruptWalkPauseRoundTripsEveryRead(t, s) })
}

func testInterruptGetNotFound(t *testing.T, s store.Store) {
	_, err := s.InterruptGet(context.Background(), "intr_doesnotexist")
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("got %v (%T), want *store.ErrNotFound", err, err)
	}
	if nf != nil && nf.Kind != "interrupt" {
		t.Errorf("Kind = %q, want interrupt", nf.Kind)
	}
}

func testInterruptResolveSetsStatusAndFields(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, runID := makeRunForInterrupt(t, s, "u_alice", "a_intr_r", "batch")

	id := store.MintInterruptID(time.Now())
	if _, err := s.InterruptCreate(ctx, store.InterruptRow{
		InterruptID: id, RunID: runID, UserID: "u_alice",
		Question: "Q?", Priority: store.InterruptPriorityNormal,
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.InterruptResolve(ctx, id, "Yes", store.InterruptResolvedByWebUI, nil); err != nil {
		t.Fatalf("InterruptResolve: %v", err)
	}
	r, _ := s.InterruptGet(ctx, id)
	if r.Status != store.InterruptStatusResolved {
		t.Errorf("Status = %q, want resolved", r.Status)
	}
	if r.Answer != "Yes" {
		t.Errorf("Answer = %q, want Yes", r.Answer)
	}
	if r.ResolvedBy != store.InterruptResolvedByWebUI {
		t.Errorf("ResolvedBy = %q", r.ResolvedBy)
	}
	if r.ResolvedAt.IsZero() {
		t.Error("ResolvedAt is zero; want set")
	}
}

func testInterruptResolveRejectsAlreadyTerminal(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, runID := makeRunForInterrupt(t, s, "u_alice", "a_intr_dup", "batch")

	id := store.MintInterruptID(time.Now())
	_, _ = s.InterruptCreate(ctx, store.InterruptRow{
		InterruptID: id, RunID: runID, UserID: "u_alice",
		Question: "Q?", CreatedAt: time.Now(),
	})
	if err := s.InterruptResolve(ctx, id, "Yes", store.InterruptResolvedByWebUI, nil); err != nil {
		t.Fatal(err)
	}
	// Second resolve must fail with ErrInterruptAlreadyTerminal.
	err := s.InterruptResolve(ctx, id, "No", store.InterruptResolvedByWebUI, nil)
	if !errors.Is(err, store.ErrInterruptAlreadyTerminal) {
		t.Errorf("got %v, want ErrInterruptAlreadyTerminal", err)
	}
}

func testInterruptResolveRoundTripsAnswerMeta(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, runID := makeRunForInterrupt(t, s, "u_alice", "a_intr_meta", "approver")

	id := store.MintInterruptID(time.Now())
	_, _ = s.InterruptCreate(ctx, store.InterruptRow{
		InterruptID: id, RunID: runID, UserID: "u_alice",
		Question: "Approve delete?", CreatedAt: time.Now(),
	})
	meta := json.RawMessage(`{"approved":true,"reason":"verified manually"}`)
	if err := s.InterruptResolve(ctx, id, "Yes", store.InterruptResolvedByWebUI, meta); err != nil {
		t.Fatal(err)
	}
	r, _ := s.InterruptGet(ctx, id)
	if len(r.AnswerMeta) == 0 {
		t.Fatal("AnswerMeta round-tripped empty")
	}
	var decoded map[string]any
	if err := json.Unmarshal(r.AnswerMeta, &decoded); err != nil {
		t.Fatalf("AnswerMeta unmarshal: %v (raw %q)", err, string(r.AnswerMeta))
	}
	if decoded["approved"] != true || decoded["reason"] != "verified manually" {
		t.Errorf("AnswerMeta decoded = %+v", decoded)
	}
}

func testInterruptFinishSetsTimedOut(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, runID := makeRunForInterrupt(t, s, "u_alice", "a_intr_fin", "batch")

	id := store.MintInterruptID(time.Now())
	_, _ = s.InterruptCreate(ctx, store.InterruptRow{
		InterruptID: id, RunID: runID, UserID: "u_alice",
		Question: "Q?", CreatedAt: time.Now(),
	})
	if err := s.InterruptFinish(ctx, id, store.InterruptStatusTimedOut, store.InterruptResolvedByTimeout); err != nil {
		t.Fatalf("InterruptFinish: %v", err)
	}
	r, _ := s.InterruptGet(ctx, id)
	if r.Status != store.InterruptStatusTimedOut {
		t.Errorf("Status = %q, want timed_out", r.Status)
	}
	if r.Answer != "" {
		t.Errorf("Answer = %q on timeout path; want empty", r.Answer)
	}
}

// testInterruptFinishSetsDeclined pins RFC BH P2: InterruptFinish accepts the
// new "declined" terminal status (it was previously whitelist-rejected as an
// invalid terminal status) and records it answer-less with the resolver source.
func testInterruptFinishSetsDeclined(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, runID := makeRunForInterrupt(t, s, "u_alice", "a_intr_dec", "batch")

	id := store.MintInterruptID(time.Now())
	_, _ = s.InterruptCreate(ctx, store.InterruptRow{
		InterruptID: id, RunID: runID, UserID: "u_alice",
		Question: "Q?", CreatedAt: time.Now(),
	})
	if err := s.InterruptFinish(ctx, id, store.InterruptStatusDeclined, store.InterruptResolvedByWebUI); err != nil {
		t.Fatalf("InterruptFinish(declined): %v", err)
	}
	r, _ := s.InterruptGet(ctx, id)
	if r.Status != store.InterruptStatusDeclined {
		t.Errorf("Status = %q, want declined", r.Status)
	}
	if r.Answer != "" {
		t.Errorf("Answer = %q on decline path; want empty", r.Answer)
	}
	if r.ResolvedBy != store.InterruptResolvedByWebUI {
		t.Errorf("ResolvedBy = %q, want webui", r.ResolvedBy)
	}
}

func testInterruptFinishRejectsAlreadyTerminal(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, runID := makeRunForInterrupt(t, s, "u_alice", "a_intr_fin_dup", "batch")

	id := store.MintInterruptID(time.Now())
	_, _ = s.InterruptCreate(ctx, store.InterruptRow{
		InterruptID: id, RunID: runID, UserID: "u_alice",
		Question: "Q?", CreatedAt: time.Now(),
	})
	_ = s.InterruptResolve(ctx, id, "Yes", store.InterruptResolvedByWebUI, nil)
	err := s.InterruptFinish(ctx, id, store.InterruptStatusCancelled, store.InterruptResolvedByAgentCancel)
	if !errors.Is(err, store.ErrInterruptAlreadyTerminal) {
		t.Errorf("got %v, want ErrInterruptAlreadyTerminal", err)
	}
}

func testInterruptListByRunFiltersByStatus(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, runID := makeRunForInterrupt(t, s, "u_alice", "a_intr_list", "batch")

	// Three interrupts: one pending, one resolved, one cancelled.
	id1 := store.MintInterruptID(time.Now())
	_, _ = s.InterruptCreate(ctx, store.InterruptRow{InterruptID: id1, RunID: runID, UserID: "u_alice", Question: "Q1", CreatedAt: time.Now()})
	id2 := store.MintInterruptID(time.Now().Add(time.Millisecond))
	_, _ = s.InterruptCreate(ctx, store.InterruptRow{InterruptID: id2, RunID: runID, UserID: "u_alice", Question: "Q2", CreatedAt: time.Now().Add(time.Millisecond)})
	_ = s.InterruptResolve(ctx, id2, "ok", store.InterruptResolvedByWebUI, nil)
	id3 := store.MintInterruptID(time.Now().Add(2 * time.Millisecond))
	_, _ = s.InterruptCreate(ctx, store.InterruptRow{InterruptID: id3, RunID: runID, UserID: "u_alice", Question: "Q3", CreatedAt: time.Now().Add(2 * time.Millisecond)})
	_ = s.InterruptFinish(ctx, id3, store.InterruptStatusCancelled, store.InterruptResolvedByAgentCancel)

	all, err := s.InterruptListByRun(ctx, runID, "")
	if err != nil {
		t.Fatalf("List all: %v", err)
	}
	if len(all) != 3 {
		t.Errorf("list-all returned %d rows, want 3", len(all))
	}

	pending, _ := s.InterruptListByRun(ctx, runID, store.InterruptStatusPending)
	if len(pending) != 1 || pending[0].InterruptID != id1 {
		t.Errorf("pending filter returned %d rows; want 1 (id=%s)", len(pending), id1)
	}
}

func testInterruptListByUserFiltersByStatus(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, runA := makeRunForInterrupt(t, s, "u_bob", "a_intr_ub_1", "agent-a")
	_, runB := makeRunForInterrupt(t, s, "u_bob", "a_intr_ub_2", "agent-b")
	_, runC := makeRunForInterrupt(t, s, "u_other", "a_intr_uo_1", "agent-c")

	id1 := store.MintInterruptID(time.Now())
	_, _ = s.InterruptCreate(ctx, store.InterruptRow{InterruptID: id1, RunID: runA, UserID: "u_bob", Question: "Q from A", CreatedAt: time.Now()})
	id2 := store.MintInterruptID(time.Now().Add(time.Millisecond))
	_, _ = s.InterruptCreate(ctx, store.InterruptRow{InterruptID: id2, RunID: runB, UserID: "u_bob", Question: "Q from B", CreatedAt: time.Now().Add(time.Millisecond)})
	// Unrelated user — must not appear in u_bob's listing.
	id3 := store.MintInterruptID(time.Now().Add(2 * time.Millisecond))
	_, _ = s.InterruptCreate(ctx, store.InterruptRow{InterruptID: id3, RunID: runC, UserID: "u_other", Question: "Q from C", CreatedAt: time.Now().Add(2 * time.Millisecond)})

	// tenantID "" = all tenants (this test exercises the user filter, not the
	// tenant filter — see testInterruptListByUserFiltersByTenant for that).
	rows, err := s.InterruptListByUser(ctx, "u_bob", "", store.InterruptStatusPending)
	if err != nil {
		t.Fatalf("ListByUser: %v", err)
	}
	if len(rows) != 2 {
		t.Errorf("got %d rows for u_bob, want 2", len(rows))
	}
	for _, r := range rows {
		if r.UserID != "u_bob" {
			t.Errorf("listing leaked row from %q", r.UserID)
		}
	}
}

// testInterruptListByUserFiltersByTenant locks RFC L/N whole-tenant isolation
// on the user-scoped interrupt inbox: when a tenant is passed, interrupts on
// another tenant's runs are excluded even for the SAME user_id (user_ids are
// not secret). "" = all tenants. Fails on the pre-tenant signature where the
// listing keyed on user_id alone and leaked across tenants.
func testInterruptListByUserFiltersByTenant(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Same user_id "u_shared" in two tenants — the cross-tenant leak surface.
	runAcme := makeRunForInterruptTenant(t, s, "acme", "u_shared", "a_acme_intr", "agent-acme")
	runEvil := makeRunForInterruptTenant(t, s, "evil", "u_shared", "a_evil_intr", "agent-evil")

	idA := store.MintInterruptID(time.Now())
	_, _ = s.InterruptCreate(ctx, store.InterruptRow{InterruptID: idA, RunID: runAcme, UserID: "u_shared", Question: "acme Q", CreatedAt: time.Now()})
	idE := store.MintInterruptID(time.Now().Add(time.Millisecond))
	_, _ = s.InterruptCreate(ctx, store.InterruptRow{InterruptID: idE, RunID: runEvil, UserID: "u_shared", Question: "evil Q", CreatedAt: time.Now().Add(time.Millisecond)})

	// Scoped to acme: only the acme interrupt, never evil's.
	acme, err := s.InterruptListByUser(ctx, "u_shared", "acme", "")
	if err != nil {
		t.Fatalf("ListByUser(acme): %v", err)
	}
	if len(acme) != 1 || acme[0].InterruptID != idA {
		t.Fatalf("acme-scoped listing = %d rows (want 1, id=%s) — tenant filter leaked", len(acme), idA)
	}

	// Scoped to evil: only evil's.
	evil, err := s.InterruptListByUser(ctx, "u_shared", "evil", "")
	if err != nil {
		t.Fatalf("ListByUser(evil): %v", err)
	}
	if len(evil) != 1 || evil[0].InterruptID != idE {
		t.Fatalf("evil-scoped listing = %d rows (want 1, id=%s)", len(evil), idE)
	}

	// "" = all tenants (super-admin) → both.
	all, err := s.InterruptListByUser(ctx, "u_shared", "", "")
	if err != nil {
		t.Fatalf("ListByUser(all): %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("all-tenants listing = %d rows, want 2", len(all))
	}
}

func testInterruptCountPendingByRunIsAccurateUnderConcurrency(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, runID := makeRunForInterrupt(t, s, "u_alice", "a_intr_count", "batch")

	const N = 20
	var wg sync.WaitGroup
	wg.Add(N)
	for i := 0; i < N; i++ {
		go func(i int) {
			defer wg.Done()
			id := store.MintInterruptID(time.Now())
			_, _ = s.InterruptCreate(ctx, store.InterruptRow{
				InterruptID: id, RunID: runID, UserID: "u_alice",
				Question: "Q?", CreatedAt: time.Now(),
			})
		}(i)
	}
	wg.Wait()
	n, err := s.InterruptCountPendingByRun(ctx, runID)
	if err != nil {
		t.Fatalf("InterruptCountPendingByRun: %v", err)
	}
	if n != N {
		t.Errorf("count = %d, want %d under parallel inserts", n, N)
	}
}

func testInterruptSweepExpiredMarksOnlyExpiredPending(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, runID := makeRunForInterrupt(t, s, "u_alice", "a_intr_sweep", "batch")

	// Row 1: expired pending — should be swept.
	id1 := store.MintInterruptID(time.Now())
	_, _ = s.InterruptCreate(ctx, store.InterruptRow{
		InterruptID: id1, RunID: runID, UserID: "u_alice", Question: "Q1",
		CreatedAt: time.Now().Add(-2 * time.Hour),
		ExpiresAt: time.Now().Add(-1 * time.Hour),
	})
	// Row 2: future expiry — must NOT be swept.
	id2 := store.MintInterruptID(time.Now())
	_, _ = s.InterruptCreate(ctx, store.InterruptRow{
		InterruptID: id2, RunID: runID, UserID: "u_alice", Question: "Q2",
		CreatedAt: time.Now(),
		ExpiresAt: time.Now().Add(1 * time.Hour),
	})
	// Row 3: no expiry — must NOT be swept.
	id3 := store.MintInterruptID(time.Now())
	_, _ = s.InterruptCreate(ctx, store.InterruptRow{
		InterruptID: id3, RunID: runID, UserID: "u_alice", Question: "Q3",
		CreatedAt: time.Now(),
		// ExpiresAt zero → no expiry
	})
	// Row 4: future-expiry + already resolved — must NOT change
	// status. (Resolved at within the validity window; the sweeper
	// should never touch a non-pending row regardless of expiry.)
	id4 := store.MintInterruptID(time.Now())
	_, _ = s.InterruptCreate(ctx, store.InterruptRow{
		InterruptID: id4, RunID: runID, UserID: "u_alice", Question: "Q4",
		CreatedAt: time.Now(),
		ExpiresAt: time.Now().Add(1 * time.Hour),
	})
	_ = s.InterruptResolve(ctx, id4, "answered within window", store.InterruptResolvedByWebUI, nil)

	n, err := s.InterruptSweepExpired(ctx)
	if err != nil {
		t.Fatalf("InterruptSweepExpired: %v", err)
	}
	if n != 1 {
		t.Errorf("swept %d rows, want 1", n)
	}
	r1, _ := s.InterruptGet(ctx, id1)
	if r1.Status != store.InterruptStatusTimedOut {
		t.Errorf("Row1 status = %q, want timed_out", r1.Status)
	}
	if r1.ResolvedBy != store.InterruptResolvedByTimeout {
		t.Errorf("Row1 ResolvedBy = %q, want timeout", r1.ResolvedBy)
	}
	r2, _ := s.InterruptGet(ctx, id2)
	if r2.Status != store.InterruptStatusPending {
		t.Errorf("Row2 status = %q, want pending (future expiry)", r2.Status)
	}
	r3, _ := s.InterruptGet(ctx, id3)
	if r3.Status != store.InterruptStatusPending {
		t.Errorf("Row3 status = %q, want pending (no expiry)", r3.Status)
	}
	r4, _ := s.InterruptGet(ctx, id4)
	if r4.Status != store.InterruptStatusResolved {
		t.Errorf("Row4 status = %q, want resolved (must not re-finalise)", r4.Status)
	}
}

func testInterruptIDIsMonotonicByTime(t *testing.T, s store.Store) {
	// Pure unit-style check on the MintInterruptID format — IDs minted
	// later in time must lex-compare greater than earlier IDs. The
	// `interrupts_by_run_status` index orders by created_at internally,
	// but ID monotonicity is the operator-debugging-eyeball property
	// described on MintInterruptID's docstring.
	t1 := time.Date(2026, 5, 16, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Microsecond)
	id1 := store.MintInterruptID(t1)
	id2 := store.MintInterruptID(t2)
	if !(id1 < id2) {
		t.Errorf("MintInterruptID not monotonic by time: %s ≥ %s (t1=%v t2=%v)", id1, id2, t1, t2)
	}
	const wantLen = len("intr_") + 16 + 8
	if len(id1) != wantLen {
		t.Errorf("id length = %d, want %d", len(id1), wantLen)
	}
}

// testListEventsFilterByTypeAndRange confirms the audit query honors
// both the type and from/to dimensions: only the union of matching
// rows is returned, and total reflects that union (not the table).
func testListEventsFilterByTypeAndRange(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "default", "u")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_audit"})

	// Append a known sequence across multiple event types.
	for _, p := range []struct{ typ, body string }{
		{"text", `{"text":"hello"}`},
		{"tool_call", `{"tool":"Read"}`},
		{"text", `{"text":"world"}`},
		{"tool_result", `{"tool_use_id":"tu_1"}`},
		{"text", `{"text":"again"}`},
	} {
		if err := s.AppendEvent(ctx, run.ID, p.typ, []byte(p.body)); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
	}

	// Filter by type only.
	got, total, err := s.ListEvents(ctx, store.EventFilter{Type: "text"}, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 {
		t.Errorf("type=text total = %d, want 3", total)
	}
	if len(got) != 3 {
		t.Errorf("type=text len(got) = %d, want 3", len(got))
	}
	for _, ev := range got {
		if ev.Type != "text" {
			t.Errorf("filter leaked non-text event: %q", ev.Type)
		}
		if ev.SessionID != sess.ID || ev.RunID != run.ID {
			t.Errorf("event missing session/run id: %+v", ev)
		}
	}

	// Order is ts DESC (newest first) — "again" was appended last.
	if got[0].Type != "text" {
		t.Fatalf("expected newest text first")
	}

	// Date range that excludes everything → empty + total=0.
	farFuture := time.Now().Add(24 * time.Hour)
	_, total2, err := s.ListEvents(ctx, store.EventFilter{From: farFuture}, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total2 != 0 {
		t.Errorf("future-only filter total = %d, want 0", total2)
	}

	// Combined type + to in the future → all matching texts.
	got3, total3, err := s.ListEvents(ctx, store.EventFilter{
		Type: "tool_call",
		To:   farFuture,
	}, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total3 != 1 || len(got3) != 1 || got3[0].Type != "tool_call" {
		t.Errorf("type+to mismatch: total=%d got=%v", total3, got3)
	}
}

// testListEventsFilterByTenant pins the RFC AS tenant-scoped audit: EventFilter
// .TenantID restricts the result to events whose owning session belongs to that
// tenant (events carry no tenant column — the filter JOINs sessions). Empty
// TenantID returns every tenant's events.
func testListEventsFilterByTenant(t *testing.T, s store.Store) {
	ctx := context.Background()
	acme, _ := s.CreateSession(ctx, "acme", "default", "alice")
	acmeRun, _ := s.CreateRun(ctx, acme.ID, store.RunIdentity{AgentID: "a_acme"})
	globex, _ := s.CreateSession(ctx, "globex", "default", "bob")
	globexRun, _ := s.CreateRun(ctx, globex.ID, store.RunIdentity{AgentID: "a_globex"})
	for i := 0; i < 3; i++ {
		if err := s.AppendEvent(ctx, acmeRun.ID, "text", []byte(`{"t":"acme"}`)); err != nil {
			t.Fatalf("AppendEvent acme: %v", err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := s.AppendEvent(ctx, globexRun.ID, "text", []byte(`{"t":"globex"}`)); err != nil {
			t.Fatalf("AppendEvent globex: %v", err)
		}
	}

	// Tenant filter → only that tenant's events (via the owning session).
	got, total, err := s.ListEvents(ctx, store.EventFilter{TenantID: "acme"}, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 || len(got) != 3 {
		t.Fatalf("tenant=acme total=%d len=%d, want 3/3", total, len(got))
	}
	for _, ev := range got {
		if ev.SessionID != acme.ID {
			t.Errorf("tenant=acme leaked event from session %q (want %q)", ev.SessionID, acme.ID)
		}
	}
	// No tenant filter → both tenants (5 total).
	if _, totalAll, err := s.ListEvents(ctx, store.EventFilter{}, 50, 0); err != nil {
		t.Fatal(err)
	} else if totalAll != 5 {
		t.Errorf("no tenant filter total = %d, want 5 (both tenants)", totalAll)
	}
	// Tenant + type compose (still tenant-scoped).
	if _, totalCombo, err := s.ListEvents(ctx, store.EventFilter{TenantID: "globex", Type: "text"}, 50, 0); err != nil {
		t.Fatal(err)
	} else if totalCombo != 2 {
		t.Errorf("tenant=globex type=text total = %d, want 2", totalCombo)
	}
}

// testListEventsFilterByUser pins a member's audit view: EventFilter.UserID
// restricts the result to events whose owning session belongs to that user, on
// its own and combined with the tenant filter; a session with no user is
// nobody's.
func testListEventsFilterByUser(t *testing.T, s store.Store) {
	ctx := context.Background()
	alice, _ := s.CreateSession(ctx, "acme", "default", "alice")
	aliceRun, _ := s.CreateRun(ctx, alice.ID, store.RunIdentity{AgentID: "a_alice"})
	bob, _ := s.CreateSession(ctx, "acme", "default", "bob")
	bobRun, _ := s.CreateRun(ctx, bob.ID, store.RunIdentity{AgentID: "a_bob"})
	tenantLevel, _ := s.CreateSession(ctx, "acme", "default", "")
	tenantRun, _ := s.CreateRun(ctx, tenantLevel.ID, store.RunIdentity{AgentID: "a_tenant"})
	otherAlice, _ := s.CreateSession(ctx, "globex", "default", "alice")
	otherAliceRun, _ := s.CreateRun(ctx, otherAlice.ID, store.RunIdentity{AgentID: "a_other_alice"})
	for runID, n := range map[string]int{aliceRun.ID: 3, bobRun.ID: 2, tenantRun.ID: 1, otherAliceRun.ID: 4} {
		for i := 0; i < n; i++ {
			if err := s.AppendEvent(ctx, runID, "text", []byte(`{"t":"x"}`)); err != nil {
				t.Fatalf("AppendEvent: %v", err)
			}
		}
	}

	got, total, err := s.ListEvents(ctx, store.EventFilter{TenantID: "acme", UserID: "alice"}, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 || len(got) != 3 {
		t.Fatalf("tenant=acme user=alice total=%d len=%d, want 3/3", total, len(got))
	}
	for _, ev := range got {
		if ev.SessionID != alice.ID {
			t.Errorf("tenant=acme user=alice leaked event from session %q (want %q)", ev.SessionID, alice.ID)
		}
	}
	// The user filter alone spans tenants: alice in acme and in globex.
	if _, totalUser, err := s.ListEvents(ctx, store.EventFilter{UserID: "alice"}, 50, 0); err != nil {
		t.Fatal(err)
	} else if totalUser != 7 {
		t.Errorf("user=alice total = %d, want 7", totalUser)
	}
	if _, totalTenant, err := s.ListEvents(ctx, store.EventFilter{TenantID: "acme"}, 50, 0); err != nil {
		t.Fatal(err)
	} else if totalTenant != 6 {
		t.Errorf("tenant=acme total = %d, want 6 (every user's and the tenant-level session's)", totalTenant)
	}
}

// testGetLastEventForRunEmpty confirms a freshly-created run with no
// events yet yields ErrNotFound{Kind:"event"}. The list-agents
// handler treats this as "no awaited state" — common immediately
// after a run is registered.
func testGetLastEventForRunEmpty(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "default", "u")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_empty"})

	_, err := s.GetLastEventForRun(ctx, run.ID)
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Fatalf("got %v (%T), want *ErrNotFound", err, err)
	}
	if nf.Kind != "event" {
		t.Errorf("Kind = %q, want event", nf.Kind)
	}
}

// testGetLastEventForRunReturnsHighestSeq writes a sequence of
// events and asserts the lookup returns the LATEST one (highest
// seq), with the correct session/run/type/payload round-tripped.
func testGetLastEventForRunReturnsHighestSeq(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "default", "u")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_last"})

	for _, p := range []struct{ typ, body string }{
		{"text", `{"text":"hi"}`},
		{"tool_call", `{"tool_use":{"id":"tu_1","name":"Read"}}`},
		{"tool_call", `{"tool_use":{"id":"tu_2","name":"Channel","input":{"op":"subscribe","channel":"findings"}}}`},
	} {
		if err := s.AppendEvent(ctx, run.ID, p.typ, []byte(p.body)); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
	}

	ev, err := s.GetLastEventForRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Type != "tool_call" {
		t.Errorf("Type = %q, want tool_call (latest)", ev.Type)
	}
	if ev.SessionID != sess.ID || ev.RunID != run.ID {
		t.Errorf("session/run id mismatch: %+v", ev)
	}
	if !contains(string(ev.Payload), "Channel") {
		t.Errorf("payload should be the Channel.subscribe row, got %s", string(ev.Payload))
	}

	// Adding an event on a DIFFERENT run must not leak into this one.
	other, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_other"})
	if err := s.AppendEvent(ctx, other.ID, "text", []byte(`{"text":"other"}`)); err != nil {
		t.Fatal(err)
	}
	ev2, err := s.GetLastEventForRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ev2.RunID != run.ID || ev2.Type != "tool_call" {
		t.Errorf("scope leak: got %+v", ev2)
	}
}

// testGetLastEventOfTypesSkipsOtherTypes: the latest event among the named
// types, past later events of other types, never another run's — and not
// found when the run has none of them.
func testGetLastEventOfTypesSkipsOtherTypes(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "default", "u")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_types"})
	other, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_types_other"})
	for _, p := range []struct{ run, typ, body string }{
		{run.ID, "user_input", `{"n":1}`},
		{run.ID, "awaiting_review", `{"n":2}`},
		{run.ID, "override", `{"n":3}`},
		{run.ID, "limit", `{"n":4}`},
		{other.ID, "user_input", `{"n":5}`},
	} {
		if err := s.AppendEvent(ctx, p.run, p.typ, []byte(p.body)); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
	}
	ev, err := s.GetLastEventOfTypes(ctx, run.ID, []string{"awaiting_review", "user_input", "done"})
	if err != nil {
		t.Fatal(err)
	}
	if ev.Type != "awaiting_review" || !contains(string(ev.Payload), `"n":2`) || ev.RunID != run.ID {
		t.Errorf("got %s %s on %s, want this run's awaiting_review", ev.Type, ev.Payload, ev.RunID)
	}
	var nf *store.ErrNotFound
	if _, err := s.GetLastEventOfTypes(ctx, run.ID, []string{"done"}); !errors.As(err, &nf) {
		t.Errorf("none of the types: err = %v, want *ErrNotFound", err)
	}
	if _, err := s.GetLastEventOfTypes(ctx, run.ID, nil); !errors.As(err, &nf) {
		t.Errorf("no types: err = %v, want *ErrNotFound", err)
	}
}

// contains is a local helper to avoid pulling strings.Contains in
// a test-only file — keeps the contract package import-light.
func contains(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

// testListEventsPaginationAndTotal confirms limit + offset slice the
// matching window correctly and total is the unbounded match count
// regardless of pagination.
func testListEventsPaginationAndTotal(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "default", "u")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_page"})

	const N = 7
	for i := 0; i < N; i++ {
		if err := s.AppendEvent(ctx, run.ID, "text", []byte(`{}`)); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	page1, total, err := s.ListEvents(ctx, store.EventFilter{Type: "text"}, 3, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != N {
		t.Errorf("total = %d, want %d", total, N)
	}
	if len(page1) != 3 {
		t.Errorf("page1 len = %d, want 3", len(page1))
	}

	page2, _, err := s.ListEvents(ctx, store.EventFilter{Type: "text"}, 3, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(page2) != 3 {
		t.Errorf("page2 len = %d, want 3", len(page2))
	}

	page3, _, err := s.ListEvents(ctx, store.EventFilter{Type: "text"}, 3, 6)
	if err != nil {
		t.Fatal(err)
	}
	if len(page3) != 1 {
		t.Errorf("page3 len = %d, want 1", len(page3))
	}

	// Pages must not overlap on seq.
	seen := map[int64]bool{}
	for _, ev := range append(append(page1, page2...), page3...) {
		if seen[ev.Seq] {
			t.Errorf("seq %d appeared in two pages", ev.Seq)
		}
		seen[ev.Seq] = true
	}
}

// ---- RFC L OperatorTokenDef contract tests ----

func mkOperatorTokenDef(defID, name, tenant, subject, hash string, scopes []string) store.OperatorTokenDefRow {
	return store.OperatorTokenDefRow{
		DefID:         defID,
		Name:          name,
		TenantID:      tenant,
		Subject:       subject,
		TokenHash:     hash,
		AllowedScopes: scopes,
	}
}

func testOperatorTokenDefCreateAndLookup(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, err := s.OperatorTokenDefCreate(ctx, mkOperatorTokenDef("ot-1", "alice", "acme", "alice", "hash-aaa", []string{"runs:create", "runs:read"}))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// Hot-path lookup by hash.
	got, err := s.OperatorTokenDefGetByTokenHash(ctx, "hash-aaa")
	if err != nil {
		t.Fatalf("get-by-hash: %v", err)
	}
	if got.DefID != "ot-1" || got.TenantID != "acme" || got.Subject != "alice" {
		t.Errorf("got %+v", got)
	}
	if len(got.AllowedScopes) != 2 || got.AllowedScopes[0] != "runs:create" {
		t.Errorf("scopes round-trip wrong: %v", got.AllowedScopes)
	}
	// Lookup by def_id.
	if _, err := s.OperatorTokenDefGet(ctx, "ot-1"); err != nil {
		t.Errorf("get by def_id: %v", err)
	}
	// Miss → ErrNotFound.
	_, err = s.OperatorTokenDefGetByTokenHash(ctx, "no-such-hash")
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("missing hash should be ErrNotFound, got %v", err)
	}
}

// OperatorTokenRehash moves a row to a new hash only while it still carries
// the old one, and touches nothing else on the row (RFC ES D2: a legacy row is
// rehashed at its first login; a second replica doing the same must lose the
// race harmlessly, not overwrite).
func testOperatorTokenRehashIsACompareAndSet(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := mkOperatorTokenDef("ot-rh", "rh", "acme", "rh", "hash-old", []string{"runs:create"})
	row.RestrictionsJSON = `{"agents":["a"]}`
	if _, err := s.OperatorTokenDefCreate(ctx, row); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.OperatorTokenDefCreate(ctx, mkOperatorTokenDef("ot-rh-other", "rh2", "acme", "rh2", "hash-other", nil)); err != nil {
		t.Fatalf("create other: %v", err)
	}

	// Wrong old hash → no change.
	if ok, err := s.OperatorTokenRehash(ctx, "ot-rh", "hash-stale", "hash-new"); err != nil || ok {
		t.Fatalf("rehash with a stale old hash = (%v, %v), want (false, nil)", ok, err)
	}
	// Unknown row → no change, no error.
	if ok, err := s.OperatorTokenRehash(ctx, "ot-none", "hash-old", "hash-new"); err != nil || ok {
		t.Fatalf("rehash of an unknown row = (%v, %v), want (false, nil)", ok, err)
	}
	// Right old hash → changed; the row is found under the new hash only.
	if ok, err := s.OperatorTokenRehash(ctx, "ot-rh", "hash-old", "hash-new"); err != nil || !ok {
		t.Fatalf("rehash = (%v, %v), want (true, nil)", ok, err)
	}
	got, err := s.OperatorTokenDefGetByTokenHash(ctx, "hash-new")
	if err != nil {
		t.Fatalf("get by new hash: %v", err)
	}
	if got.DefID != "ot-rh" || got.TenantID != "acme" || len(got.AllowedScopes) != 1 || !strings.Contains(got.RestrictionsJSON, `"agents"`) {
		t.Errorf("rehash changed more than the hash: %+v", got)
	}
	var nf *store.ErrNotFound
	if _, err := s.OperatorTokenDefGetByTokenHash(ctx, "hash-old"); !errors.As(err, &nf) {
		t.Errorf("old hash still resolves after rehash: %v", err)
	}
	// A second rehash from the same old hash loses the race.
	if ok, err := s.OperatorTokenRehash(ctx, "ot-rh", "hash-old", "hash-newer"); err != nil || ok {
		t.Errorf("second rehash = (%v, %v), want (false, nil)", ok, err)
	}
	// The other row is untouched.
	if other, err := s.OperatorTokenDefGetByTokenHash(ctx, "hash-other"); err != nil || other.DefID != "ot-rh-other" {
		t.Errorf("unrelated row disturbed: %+v %v", other, err)
	}
}

// OperatorTokenRehashAll applies its compare-and-sets in one transaction (RFC
// ES F3/C2: `loomcycle tokens rewrap`). A batch that fails part-way changes
// nothing, so the operator is never left guessing which rows moved; an op
// whose row moved on is a no-op, so a second run of the same batch changes
// nothing either; and the result says, per op, whether its row changed.
func testOperatorTokenRehashAllIsAllOrNothing(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, r := range []store.OperatorTokenDefRow{
		mkOperatorTokenDef("ot-ra-1", "ra1", "acme", "ra1", "ra-old-1", nil),
		mkOperatorTokenDef("ot-ra-2", "ra2", "acme", "ra2", "ra-old-2", nil),
		mkOperatorTokenDef("ot-ra-3", "ra3", "acme", "ra3", "ra-taken", nil),
	} {
		if _, err := s.OperatorTokenDefCreate(ctx, r); err != nil {
			t.Fatalf("create %s: %v", r.DefID, err)
		}
	}
	hashOf := func(id string) string {
		t.Helper()
		r, err := s.OperatorTokenDefGet(ctx, id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		return r.TokenHash
	}

	// The second op collides with another row's hash (token_hash is unique):
	// the first must not land either.
	if _, err := s.OperatorTokenRehashAll(ctx, []store.OperatorTokenRehashOp{
		{DefID: "ot-ra-1", OldHash: "ra-old-1", NewHash: "ra-new-1"},
		{DefID: "ot-ra-2", OldHash: "ra-old-2", NewHash: "ra-taken"},
	}); err == nil {
		t.Fatal("a batch with a colliding hash succeeded")
	}
	if got := hashOf("ot-ra-1"); got != "ra-old-1" {
		t.Fatalf("a failed batch changed ot-ra-1 to %q", got)
	}

	ops := []store.OperatorTokenRehashOp{
		{DefID: "ot-ra-1", OldHash: "ra-old-1", NewHash: "ra-new-1"},
		{DefID: "ot-ra-2", OldHash: "ra-stale", NewHash: "ra-new-2"},
		{DefID: "ot-ra-none", OldHash: "ra-old-1", NewHash: "ra-new-x"},
	}
	if got, err := s.OperatorTokenRehashAll(ctx, ops); err != nil || len(got) != 3 || !got[0] || got[1] || got[2] {
		t.Fatalf("batch = (%v, %v), want ([true false false], nil): only the op whose old hash matches lands", got, err)
	}
	if got := hashOf("ot-ra-1"); got != "ra-new-1" {
		t.Errorf("ot-ra-1 = %q, want ra-new-1", got)
	}
	if got := hashOf("ot-ra-2"); got != "ra-old-2" {
		t.Errorf("a stale op changed ot-ra-2 to %q", got)
	}
	// The same batch again (another replica): nothing left to change.
	if got, err := s.OperatorTokenRehashAll(ctx, ops); err != nil || len(got) != 3 || got[0] || got[1] || got[2] {
		t.Errorf("repeated batch = (%v, %v), want all false", got, err)
	}
	if got, err := s.OperatorTokenRehashAll(ctx, nil); err != nil || len(got) != 0 {
		t.Errorf("empty batch = (%v, %v), want none", got, err)
	}
}

// The admin count can be narrowed to the hash forms that still authenticate
// (RFC ES F3): an include list of prefixes, an exclude list, matched
// literally (a prefix holding a LIKE wildcard must not widen the match).
func testOperatorTokenDefCountActiveAdminMatching(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, r := range []store.OperatorTokenDefRow{
		mkOperatorTokenDef("ot-m-p1", "m1", "acme", "m1", "p1:aaaa:111", []string{"substrate:admin"}),
		mkOperatorTokenDef("ot-m-w1", "m2", "acme", "m2", "w1:aaaa:222", []string{"substrate:admin"}),
		mkOperatorTokenDef("ot-m-other", "m3", "acme", "m3", "p1:bbbb:333", []string{"substrate:admin"}),
		mkOperatorTokenDef("ot-m-bare", "m4", "acme", "m4", "c0ffee", []string{"substrate:admin"}),
		mkOperatorTokenDef("ot-m-pct", "m5", "acme", "m5", "p1Xaaaa:444", []string{"substrate:admin"}),
		mkOperatorTokenDef("ot-m-narrow", "m6", "acme", "m6", "p1:aaaa:555", []string{"runs:create"}),
	} {
		if _, err := s.OperatorTokenDefCreate(ctx, r); err != nil {
			t.Fatalf("create %s: %v", r.DefID, err)
		}
	}
	if err := s.OperatorTokenDefSetRetiredAt(ctx, "ot-m-w1", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		m    store.TokenHashMatch
		want int
	}{
		{"everything", store.TokenHashMatch{}, 5},
		{"current key's forms", store.TokenHashMatch{Prefixes: []string{"p1:aaaa:", "w1:aaaa:"}}, 2},
		{"untagged only", store.TokenHashMatch{ExcludePrefixes: []string{"p1:", "w1:"}}, 2},
		{"literal, not a pattern", store.TokenHashMatch{Prefixes: []string{"p1_aaaa:"}}, 0},
	} {
		if n, err := s.OperatorTokenDefCountActiveAdminMatching(ctx, tc.m); err != nil || n != tc.want {
			t.Errorf("%s: count = (%d, %v), want %d", tc.name, n, err, tc.want)
		}
	}
	if err := s.OperatorTokenDefSetRetiredAt(ctx, "ot-m-p1", time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.OperatorTokenDefCountActiveAdminMatching(ctx, store.TokenHashMatch{Prefixes: []string{"p1:aaaa:"}}); n != 0 {
		t.Errorf("a retired admin row counted: %d", n)
	}
}

func testOperatorTokenDefCurrentByName(t *testing.T, s store.Store) {
	ctx := context.Background()
	if _, err := s.OperatorTokenDefCreate(ctx, mkOperatorTokenDef("ot-cur-1", "svc", "acme", "svc", "hash-cur-1", []string{"runs:create"})); err != nil {
		t.Fatalf("create 1: %v", err)
	}
	cur, err := s.OperatorTokenDefGetCurrentByName(ctx, "svc")
	if err != nil || cur.DefID != "ot-cur-1" {
		t.Fatalf("current should be ot-cur-1 (err=%v)", err)
	}
	// Retire it (immediate, past) → no current.
	if err := s.OperatorTokenDefSetRetiredAt(ctx, "ot-cur-1", time.Now().Add(-time.Minute)); err != nil {
		t.Fatalf("retire: %v", err)
	}
	_, err = s.OperatorTokenDefGetCurrentByName(ctx, "svc")
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("after retire, current-by-name should be ErrNotFound, got %v", err)
	}
}

func testOperatorTokenDefRetireAndCountAdmin(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, _ = s.OperatorTokenDefCreate(ctx, mkOperatorTokenDef("ot-adm", "root", "acme", "ops", "hash-adm", []string{"substrate:admin"}))
	_, _ = s.OperatorTokenDefCreate(ctx, mkOperatorTokenDef("ot-narrow", "app", "acme", "app", "hash-narrow", []string{"runs:create"}))
	n, err := s.OperatorTokenDefCountActiveAdmin(ctx)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Errorf("active admin count = %d, want 1 (only the substrate:admin token)", n)
	}
	// A FUTURE retired_at (rotation grace) must still count as active.
	if err := s.OperatorTokenDefSetRetiredAt(ctx, "ot-adm", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("grace retire: %v", err)
	}
	if n, _ := s.OperatorTokenDefCountActiveAdmin(ctx); n != 1 {
		t.Errorf("admin token in grace window must still count active; got %d", n)
	}
	// A PAST retired_at must drop it.
	if err := s.OperatorTokenDefSetRetiredAt(ctx, "ot-adm", time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("past retire: %v", err)
	}
	if n, _ := s.OperatorTokenDefCountActiveAdmin(ctx); n != 0 {
		t.Errorf("retired admin token must not count; got %d", n)
	}
}

// testOperatorTokenDefWorkerShared: a shared workspace-worker token (RFC GW
// Q2) keeps its marker through the store, and a tenant-bound one keeps none,
// so the principal the bearer resolves to says which tenants the worker
// serves. The marker lives in the restrictions record, so no column carries
// it.
func testOperatorTokenDefWorkerShared(t *testing.T, s store.Store) {
	ctx := context.Background()
	shared := mkOperatorTokenDef("ot-wk-shared", "wk-shared", "ops", "pool", "h-wk-shared", []string{auth.ScopeWorkersAttach})
	rec, err := auth.MarshalRestrictions(auth.Restrictions{WorkerShared: true})
	if err != nil {
		t.Fatal(err)
	}
	shared.RestrictionsJSON = rec
	bound := mkOperatorTokenDef("ot-wk-bound", "wk-bound", "acme", "worker-1", "h-wk-bound", []string{auth.ScopeWorkersAttach})
	for _, r := range []store.OperatorTokenDefRow{shared, bound} {
		if _, err := s.OperatorTokenDefCreate(ctx, r); err != nil {
			t.Fatalf("create %s: %v", r.DefID, err)
		}
	}
	for hash, want := range map[string]bool{"h-wk-shared": true, "h-wk-bound": false} {
		got, err := s.OperatorTokenDefGetByTokenHash(ctx, hash)
		if err != nil {
			t.Fatalf("%s: %v", hash, err)
		}
		r, err := auth.ParseRestrictions(got.RestrictionsJSON)
		if err != nil {
			t.Fatalf("%s: restrictions %q: %v", hash, got.RestrictionsJSON, err)
		}
		if r.WorkerShared != want || len(got.AllowedScopes) != 1 || got.AllowedScopes[0] != auth.ScopeWorkersAttach {
			t.Errorf("%s: worker_shared=%v scopes=%v, want %v [%s]", hash, r.WorkerShared, got.AllowedScopes, want, auth.ScopeWorkersAttach)
		}
	}
}

// testOperatorTokenDefExpiry: expires_at round-trips, an absent one stays
// absent, and every "is this token alive" query treats an expired row as dead.
func testOperatorTokenDefExpiry(t *testing.T, s store.Store) {
	ctx := context.Background()
	live := mkOperatorTokenDef("ot-exp-live", "exp-live", "acme", "a", "h-exp-live", []string{"substrate:admin"})
	live.ExpiresAt = time.Now().Add(time.Hour)
	dead := mkOperatorTokenDef("ot-exp-dead", "exp-dead", "acme", "b", "h-exp-dead", []string{"substrate:admin"})
	dead.ExpiresAt = time.Now().Add(-time.Hour)
	none := mkOperatorTokenDef("ot-exp-none", "exp-none", "acme", "c", "h-exp-none", []string{"runs:read"})
	for _, r := range []store.OperatorTokenDefRow{live, dead, none} {
		if _, err := s.OperatorTokenDefCreate(ctx, r); err != nil {
			t.Fatalf("create %s: %v", r.DefID, err)
		}
	}
	got, err := s.OperatorTokenDefGetByTokenHash(ctx, "h-exp-live")
	if err != nil {
		t.Fatal(err)
	}
	if d := got.ExpiresAt.Sub(live.ExpiresAt); d < -time.Millisecond || d > time.Millisecond {
		t.Errorf("expires_at round-trip: got %v, want %v", got.ExpiresAt, live.ExpiresAt)
	}
	if !got.ValidAt(time.Now()) {
		t.Error("a token inside its lifetime reads as not valid")
	}
	// The restrictions record is opaque to the store: what goes in comes out,
	// and a row written without one reads back empty (not "null", not "{}").
	withRec := mkOperatorTokenDef("ot-exp-restr", "exp-restr", "acme", "d", "h-exp-restr", []string{"runs:read"})
	withRec.RestrictionsJSON = `{"agents":["score"]}`
	if _, err := s.OperatorTokenDefCreate(ctx, withRec); err != nil {
		t.Fatalf("create with restrictions: %v", err)
	}
	if got, _ := s.OperatorTokenDefGetByTokenHash(ctx, "h-exp-restr"); !strings.Contains(got.RestrictionsJSON, `"agents"`) || !strings.Contains(got.RestrictionsJSON, `"score"`) {
		t.Errorf("restrictions round-trip: got %q", got.RestrictionsJSON)
	}
	// A record carrying a marker this build knows reads back as written. Run
	// from here rather than its own table row: Run is at its length cap.
	testOperatorTokenDefWorkerShared(t, s)
	if got, _ := s.OperatorTokenDefGet(ctx, "ot-exp-none"); got.RestrictionsJSON != "" {
		t.Errorf("a token created without restrictions came back with %q", got.RestrictionsJSON)
	}
	if got, _ := s.OperatorTokenDefGet(ctx, "ot-exp-none"); !got.ExpiresAt.IsZero() {
		t.Errorf("a token created without an expiry came back with %v", got.ExpiresAt)
	}
	if got, _ := s.OperatorTokenDefGet(ctx, "ot-exp-dead"); got.ValidAt(time.Now()) {
		t.Error("an expired token reads as valid")
	}

	// The expired admin token must not count: counting it would keep the
	// legacy login disabled while no admin token can authenticate.
	if n, err := s.OperatorTokenDefCountActiveAdmin(ctx); err != nil || n != 1 {
		t.Errorf("active admin count = %d (err=%v), want 1: the expired one must not count", n, err)
	}
	if _, err := s.OperatorTokenDefGetCurrentByName(ctx, "exp-live"); err != nil {
		t.Errorf("current-by-name of a live expiring token: %v", err)
	}
	var nf *store.ErrNotFound
	if _, err := s.OperatorTokenDefGetCurrentByName(ctx, "exp-dead"); !errors.As(err, &nf) {
		t.Errorf("current-by-name of an expired token = %v, want ErrNotFound", err)
	}
	names, err := s.OperatorTokenDefListNames(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if want := n.Name != "exp-dead"; n.HasCurrent != want {
			t.Errorf("names: %s has_current = %v, want %v", n.Name, n.HasCurrent, want)
		}
	}
}

// testOperatorTokenDefDeleteExpired: the sweep removes rows whose expiry is
// before the cutoff and nothing else — not a row that expires later, and never
// a row without an expiry, however long ago it was retired. A rotation link to
// a deleted row does not block the delete.
func testOperatorTokenDefDeleteExpired(t *testing.T, s store.Store) {
	ctx := context.Background()
	now := time.Now()
	old := mkOperatorTokenDef("ot-sw-old", "sw-old", "acme", "a", "h-sw-old", []string{"runs:read"})
	old.ExpiresAt = now.Add(-10 * 24 * time.Hour)
	// Rotated from the old row; expired later than the cutoff, so it stays
	// and has to lose its link.
	recent := mkOperatorTokenDef("ot-sw-recent", "sw-recent", "acme", "a", "h-sw-recent", []string{"runs:read"})
	recent.ExpiresAt = now.Add(-time.Hour)
	recent.RotatedFrom = "ot-sw-old"
	future := mkOperatorTokenDef("ot-sw-future", "sw-future", "acme", "a", "h-sw-future", []string{"runs:read"})
	future.ExpiresAt = now.Add(time.Hour)
	retired := mkOperatorTokenDef("ot-sw-retired", "sw-retired", "acme", "a", "h-sw-retired", []string{"runs:read"})
	retired.RetiredAt = now.Add(-365 * 24 * time.Hour)
	for _, r := range []store.OperatorTokenDefRow{old, recent, future, retired} {
		if _, err := s.OperatorTokenDefCreate(ctx, r); err != nil {
			t.Fatalf("create %s: %v", r.DefID, err)
		}
	}
	n, err := s.OperatorTokenDefDeleteExpired(ctx, now.Add(-7*24*time.Hour))
	if err != nil {
		t.Fatalf("delete expired: %v", err)
	}
	if n != 1 {
		t.Errorf("deleted %d row(s), want 1", n)
	}
	var nf *store.ErrNotFound
	if _, err := s.OperatorTokenDefGet(ctx, "ot-sw-old"); !errors.As(err, &nf) {
		t.Errorf("the long-expired row is still there (err=%v)", err)
	}
	for _, id := range []string{"ot-sw-recent", "ot-sw-future", "ot-sw-retired"} {
		if _, err := s.OperatorTokenDefGet(ctx, id); err != nil {
			t.Errorf("%s was deleted: %v", id, err)
		}
	}
	if got, _ := s.OperatorTokenDefGet(ctx, "ot-sw-recent"); got.RotatedFrom != "" {
		t.Errorf("the surviving row still names the deleted one: rotated_from=%q", got.RotatedFrom)
	}
	if n, err := s.OperatorTokenDefDeleteExpired(ctx, now.Add(-7*24*time.Hour)); err != nil || n != 0 {
		t.Errorf("a second sweep deleted %d (err=%v), want 0", n, err)
	}
}

// testOperatorTokenDefDeleteExpiredKeepsEachTenant: the token rows are the
// registry of tenant spellings a new tenant is checked against for a case-fold
// collision, so the sweep never deletes the last row naming a tenant. A tenant
// whose every token expired keeps one row — dead, it authenticates nothing —
// and loses the rest; a tenant with a live row loses all of its expired ones.
func testOperatorTokenDefDeleteExpiredKeepsEachTenant(t *testing.T, s store.Store) {
	ctx := context.Background()
	now := time.Now()
	gone := now.Add(-10 * 24 * time.Hour)
	var rows []store.OperatorTokenDefRow
	for i, tenant := range []string{"lonely", "lonely", "lonely", "busy", "busy"} {
		r := mkOperatorTokenDef(fmt.Sprintf("ot-kt-%d", i), fmt.Sprintf("kt-%d", i), tenant, "a", fmt.Sprintf("h-kt-%d", i), []string{"runs:read"})
		r.ExpiresAt = gone
		rows = append(rows, r)
	}
	live := mkOperatorTokenDef("ot-kt-live", "kt-live", "busy", "a", "h-kt-live", []string{"runs:read"})
	live.ExpiresAt = now.Add(time.Hour)
	rows = append(rows, live)
	for _, r := range rows {
		if _, err := s.OperatorTokenDefCreate(ctx, r); err != nil {
			t.Fatalf("create %s: %v", r.DefID, err)
		}
	}
	n, err := s.OperatorTokenDefDeleteExpired(ctx, now.Add(-7*24*time.Hour))
	if err != nil {
		t.Fatalf("delete expired: %v", err)
	}
	if n != 4 {
		t.Errorf("deleted %d row(s), want 4 (two of lonely's three, both of busy's expired)", n)
	}
	names, err := s.OperatorTokenDefListNames(ctx)
	if err != nil {
		t.Fatal(err)
	}
	perTenant := map[string]int{}
	for _, nm := range names {
		perTenant[nm.TenantID]++
	}
	if perTenant["lonely"] != 1 {
		t.Errorf("tenant lonely has %d row(s) left, want 1: the sweep dropped it from the tenant registry", perTenant["lonely"])
	}
	if perTenant["busy"] != 1 {
		t.Errorf("tenant busy has %d row(s) left, want only its live one", perTenant["busy"])
	}
	if n, err := s.OperatorTokenDefDeleteExpired(ctx, now.Add(-7*24*time.Hour)); err != nil || n != 0 {
		t.Errorf("a second sweep deleted %d (err=%v), want 0: the kept row must stay kept", n, err)
	}
}

func testOperatorTokenDefListNames(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, _ = s.OperatorTokenDefCreate(ctx, mkOperatorTokenDef("ot-n1", "alice", "acme", "alice", "h-n1", []string{"runs:read"}))
	_, _ = s.OperatorTokenDefCreate(ctx, mkOperatorTokenDef("ot-n2", "bob", "acme", "bob", "h-n2", []string{"runs:read"}))
	names, err := s.OperatorTokenDefListNames(ctx)
	if err != nil {
		t.Fatalf("list names: %v", err)
	}
	if len(names) != 2 {
		t.Fatalf("got %d names, want 2", len(names))
	}
	for _, n := range names {
		if n.TenantID != "acme" || n.Subject == "" || !n.HasCurrent || n.TokenCount != 1 {
			t.Errorf("summary wrong: %+v", n)
		}
	}
}

// testOperatorTokenDefListNamesPerTenant: a name repeated in two tenants (the
// per-user "u-" namespace allows it) is two summaries, one per tenant, each
// with its own counts and the def_id of its own newest live token. Merged by
// name, one tenant's token vanished from the listing and the Web UI could only
// act on the name, which the server refuses for a per-user name.
func testOperatorTokenDefListNamesPerTenant(t *testing.T, s store.Store) {
	ctx := context.Background()
	base := time.Now().Add(-time.Hour)
	mk := func(defID, tenant string, age time.Duration, retired bool) {
		t.Helper()
		r := mkOperatorTokenDef(defID, "u-alice", tenant, "alice", "h-"+defID, []string{"runs:read"})
		r.CreatedAt = base.Add(age)
		if retired {
			r.RetiredAt = base.Add(age + time.Second)
		}
		if _, err := s.OperatorTokenDefCreate(ctx, r); err != nil {
			t.Fatalf("create %s: %v", defID, err)
		}
	}
	// t1: an older live token, a newer live one, and a newest retired one.
	mk("ot-pt-t1-old", "t1", 1*time.Minute, false)
	mk("ot-pt-t1-new", "t1", 2*time.Minute, false)
	mk("ot-pt-t1-ret", "t1", 3*time.Minute, true)
	// t2: one live token, minted after all of t1's.
	mk("ot-pt-t2", "t2", 4*time.Minute, false)
	// t3: only a retired token.
	mk("ot-pt-t3", "t3", 5*time.Minute, true)

	names, err := s.OperatorTokenDefListNames(ctx)
	if err != nil {
		t.Fatalf("list names: %v", err)
	}
	got := map[string]store.OperatorTokenDefNameSummary{}
	for _, n := range names {
		if n.Name != "u-alice" {
			continue
		}
		if _, dup := got[n.TenantID]; dup {
			t.Errorf("tenant %q listed twice for u-alice", n.TenantID)
		}
		got[n.TenantID] = n
	}
	if len(got) != 3 {
		t.Fatalf("u-alice summaries by tenant = %v, want one each for t1, t2, t3", got)
	}
	want := map[string]struct {
		count   int
		current bool
		defID   string
	}{
		"t1": {3, true, "ot-pt-t1-new"},
		"t2": {1, true, "ot-pt-t2"},
		"t3": {1, false, ""},
	}
	for tenant, w := range want {
		n := got[tenant]
		if n.TokenCount != w.count || n.HasCurrent != w.current || n.CurrentDefID != w.defID || n.Subject != "alice" {
			t.Errorf("tenant %s: count=%d has_current=%v current_def_id=%q subject=%q, want %d %v %q alice",
				tenant, n.TokenCount, n.HasCurrent, n.CurrentDefID, n.Subject, w.count, w.current, w.defID)
		}
	}
}

// testOperatorTokenDefListBySubject asserts the RFC BX P2c tenant-safe per-user
// listing: it returns exactly (tenantID, subject)'s rows, and the SAME subject
// in another tenant is isolated — the property the delegated-mint surface relies
// on so a tenant operator can never see a sibling tenant's user tokens.
func testOperatorTokenDefListBySubject(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Same subject "alice" in two tenants; plus a different subject in t1.
	_, _ = s.OperatorTokenDefCreate(ctx, mkOperatorTokenDef("ot-t1a-1", "u-alice", "t1", "alice", "h-t1a-1", []string{"runs:create"}))
	_, _ = s.OperatorTokenDefCreate(ctx, mkOperatorTokenDef("ot-t1a-2", "u-alice", "t1", "alice", "h-t1a-2", []string{"runs:read"}))
	_, _ = s.OperatorTokenDefCreate(ctx, mkOperatorTokenDef("ot-t2a-1", "u-alice", "t2", "alice", "h-t2a-1", []string{"substrate:user"}))
	_, _ = s.OperatorTokenDefCreate(ctx, mkOperatorTokenDef("ot-t1b-1", "u-bob", "t1", "bob", "h-t1b-1", []string{"runs:read"}))

	// (t1, alice) → exactly the two t1/alice rows; never t2/alice, never t1/bob.
	got, err := s.OperatorTokenDefListBySubject(ctx, "t1", "alice")
	if err != nil {
		t.Fatalf("list by subject: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("(t1,alice) → %d rows, want 2: %+v", len(got), got)
	}
	ids := map[string]bool{}
	for _, r := range got {
		ids[r.DefID] = true
		if r.TenantID != "t1" || r.Subject != "alice" {
			t.Errorf("leaked cross-key row: %+v", r)
		}
	}
	if !ids["ot-t1a-1"] || !ids["ot-t1a-2"] {
		t.Errorf("missing expected rows, got ids %v", ids)
	}

	// The SAME subject in another tenant is isolated (the core tenant-safety
	// property — this must NOT see t1's alice rows).
	other, err := s.OperatorTokenDefListBySubject(ctx, "t2", "alice")
	if err != nil {
		t.Fatalf("list (t2,alice): %v", err)
	}
	if len(other) != 1 || other[0].DefID != "ot-t2a-1" {
		t.Errorf("(t2,alice) → %+v, want just ot-t2a-1", other)
	}

	// No match → empty (not an error, not nil-as-error).
	none, err := s.OperatorTokenDefListBySubject(ctx, "t1", "nobody")
	if err != nil {
		t.Fatalf("list (t1,nobody): %v", err)
	}
	if len(none) != 0 {
		t.Errorf("(t1,nobody) → %+v, want empty", none)
	}
}

// ---- RFC AH Phase 2a VolumeDef contract tests ----

func mkVolumeDef(tenantID, name, path, mode string) store.VolumeDefRow {
	return store.VolumeDefRow{
		TenantID:   tenantID,
		Name:       name,
		Definition: json.RawMessage(fmt.Sprintf(`{"path":%q,"mode":%q}`, path, mode)),
	}
}

// testVolumeDefCreatorIsKept: a volume keeps the creator its first create
// recorded, whoever re-creates it, on every read and through a snapshot
// restore; one never recorded reads back unrecorded, not as nobody's.
func testVolumeDefCreatorIsKept(t *testing.T, s store.Store) {
	ctx := context.Background()
	dev := store.DefPromoter{Subject: &authz.SubjectRef{TenantID: "acme", Subject: "dev", Class: "member"}, Class: store.DefPromoterMember}
	other := store.DefPromoter{Subject: &authz.SubjectRef{TenantID: "acme", Subject: "carol", Class: "member"}, Class: store.DefPromoterMember}
	made := mkVolumeDef("acme", "a", "/pool/acme/a", "rw")
	made.Creator = dev
	unknown := mkVolumeDef("acme", "b", "/pool/acme/b", "rw")
	restored := mkVolumeDef("acme", "c", "/pool/acme/c", "rw")
	restored.Creator = store.DefPromoter{Class: store.DefPromoterRun}
	for _, r := range []store.VolumeDefRow{made, unknown} {
		if _, err := s.VolumeDefCreate(ctx, r); err != nil {
			t.Fatal(err)
		}
		r.Creator = other
		if _, err := s.VolumeDefCreate(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := s.SnapshotRestoreVolumeDef(ctx, restored); err != nil || !ok {
		t.Fatalf("restore: %v %v", ok, err)
	}
	want := []store.DefPromoter{dev, {}, restored.Creator}
	check := func(what string, rows []store.VolumeDefRow, err error) {
		t.Helper()
		if err != nil || len(rows) != len(want) {
			t.Fatalf("%s: %d rows, %v", what, len(rows), err)
		}
		for i, r := range rows {
			if !reflect.DeepEqual(r.Creator, want[i]) {
				t.Errorf("%s: %s creator %+v, want %+v", what, r.Name, r.Creator, want[i])
			}
		}
	}
	rows, err := s.VolumeDefList(ctx, "acme")
	check("list", rows, err)
	rows, err = s.SnapshotReadVolumeDefs(ctx)
	check("snapshot read", rows, err)

	// A delete keeps the creator as the name's leftover until it is forgotten,
	// and each delete records its own.
	leftover := func(what, name string, want store.DefPromoter) {
		t.Helper()
		if got, err := s.VolumeDefLeftoverCreator(ctx, "acme", name); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: leftover of %s = %+v (%v), want %+v", what, name, got, err, want)
		}
	}
	leftover("live", "a", store.DefPromoter{})
	for _, name := range []string{"a", "b"} {
		if found, err := s.VolumeDefDelete(ctx, "acme", name); err != nil || !found {
			t.Fatalf("delete %s: %v %v", name, found, err)
		}
	}
	leftover("deleted", "a", dev)
	leftover("deleted", "b", store.DefPromoter{})
	made.Creator = other
	if _, err := s.VolumeDefCreate(ctx, made); err != nil {
		t.Fatal(err)
	}
	if _, err := s.VolumeDefDelete(ctx, "acme", "a"); err != nil {
		t.Fatal(err)
	}
	leftover("deleted again", "a", other)
	if found, err := s.VolumeDefDelete(ctx, "acme", "a"); err != nil || found {
		t.Fatalf("a second delete: %v %v", found, err)
	}
	leftover("a delete of nothing", "a", other)
	if err := s.VolumeDefForgetLeftover(ctx, "acme", "a"); err != nil {
		t.Fatal(err)
	}
	leftover("forgotten", "a", store.DefPromoter{})
}

func testVolumeDefCreateAndGet(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, err := s.VolumeDefCreate(ctx, mkVolumeDef("", "repo-a", "/pool/_shared/repo-a", "rw"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := s.VolumeDefGetByName(ctx, "", "repo-a")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "repo-a" || !jsonEqual(got.Definition, `{"path":"/pool/_shared/repo-a","mode":"rw"}`) {
		t.Errorf("got %+v", got)
	}
	if got.CreatedAt.IsZero() || got.UpdatedAt.IsZero() {
		t.Errorf("timestamps not stamped: %+v", got)
	}
	// A miss returns *ErrNotFound.
	_, err = s.VolumeDefGetByName(ctx, "", "nope")
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("miss err = %v, want *ErrNotFound", err)
	}
}

// testVolumeDefTenantIsolation pins the RFC N boundary: the SAME volume
// name created under two tenants resolves to each tenant's OWN row with no
// clobber. The (tenant_id, name) PK is what makes the two coexist.
func testVolumeDefTenantIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	if _, err := s.VolumeDefCreate(ctx, mkVolumeDef("tenant-a", "work", "/pool/tenant-a/work", "rw")); err != nil {
		t.Fatalf("create A: %v", err)
	}
	if _, err := s.VolumeDefCreate(ctx, mkVolumeDef("tenant-b", "work", "/pool/tenant-b/work", "ro")); err != nil {
		t.Fatalf("create B: %v", err)
	}
	gotA, err := s.VolumeDefGetByName(ctx, "tenant-a", "work")
	if err != nil {
		t.Fatalf("get A: %v", err)
	}
	if !jsonEqual(gotA.Definition, `{"path":"/pool/tenant-a/work","mode":"rw"}`) {
		t.Errorf("tenant A clobbered: %s", gotA.Definition)
	}
	gotB, err := s.VolumeDefGetByName(ctx, "tenant-b", "work")
	if err != nil {
		t.Fatalf("get B: %v", err)
	}
	if !jsonEqual(gotB.Definition, `{"path":"/pool/tenant-b/work","mode":"ro"}`) {
		t.Errorf("tenant B clobbered: %s", gotB.Definition)
	}
	// Deleting A's row leaves B's untouched.
	found, err := s.VolumeDefDelete(ctx, "tenant-a", "work")
	if err != nil || !found {
		t.Fatalf("delete A: found=%v err=%v", found, err)
	}
	if _, err := s.VolumeDefGetByName(ctx, "tenant-b", "work"); err != nil {
		t.Errorf("tenant B's row vanished after A's delete: %v", err)
	}
}

func mkCredentialDef(tenant, scope, scopeID, name, value string) credentialdef.Row {
	return credentialdef.Row{
		TenantID: tenant, Scope: scope, ScopeID: scopeID, Name: name,
		Backend:    "inline",
		Definition: json.RawMessage(fmt.Sprintf(`{"value":%q}`, value)),
	}
}

// testCredentialDefScopeIsolation pins the RFC AR isolation boundary across both
// the tenant axis AND the user/agent scope axis: user A's per-user token must
// never collide with user B's, a per-user override coexists with a tenant
// default of the same name, and list is scoped to a single bucket.
func testCredentialDefScopeIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()

	// Tenant isolation: the same (scope, name) in two tenants don't clobber.
	if _, err := s.CredentialDefPut(ctx, mkCredentialDef("tenant-a", "tenant", "", "serper", "sealed-a")); err != nil {
		t.Fatalf("put tenant-a serper: %v", err)
	}
	if _, err := s.CredentialDefPut(ctx, mkCredentialDef("tenant-b", "tenant", "", "serper", "sealed-b")); err != nil {
		t.Fatalf("put tenant-b serper: %v", err)
	}
	gotA, err := s.CredentialDefGet(ctx, "tenant-a", "tenant", "", "serper")
	if err != nil || !jsonEqual(gotA.Definition, `{"value":"sealed-a"}`) {
		t.Errorf("tenant A serper = (%s, %v), want sealed-a", gotA.Definition, err)
	}

	// User-scope isolation: two users in the SAME tenant, SAME name → distinct.
	if _, err := s.CredentialDefPut(ctx, mkCredentialDef("tenant-a", "user", "userA", "telegram", "tokA")); err != nil {
		t.Fatalf("put userA telegram: %v", err)
	}
	if _, err := s.CredentialDefPut(ctx, mkCredentialDef("tenant-a", "user", "userB", "telegram", "tokB")); err != nil {
		t.Fatalf("put userB telegram: %v", err)
	}
	uA, err := s.CredentialDefGet(ctx, "tenant-a", "user", "userA", "telegram")
	if err != nil || !jsonEqual(uA.Definition, `{"value":"tokA"}`) {
		t.Errorf("userA telegram = (%s, %v), want tokA", uA.Definition, err)
	}
	uB, err := s.CredentialDefGet(ctx, "tenant-a", "user", "userB", "telegram")
	if err != nil || !jsonEqual(uB.Definition, `{"value":"tokB"}`) {
		t.Errorf("userB telegram = (%s, %v), want tokB (user A's token leaked to B)", uB.Definition, err)
	}

	// Scope shadowing: a tenant default of the same name coexists with the
	// per-user overrides (distinct rows, no clobber).
	if _, err := s.CredentialDefPut(ctx, mkCredentialDef("tenant-a", "tenant", "", "telegram", "teamTok")); err != nil {
		t.Fatalf("put tenant telegram default: %v", err)
	}
	if uA2, _ := s.CredentialDefGet(ctx, "tenant-a", "user", "userA", "telegram"); !jsonEqual(uA2.Definition, `{"value":"tokA"}`) {
		t.Errorf("userA telegram override clobbered by the tenant default: %s", uA2.Definition)
	}

	// List is scoped to a single (tenant, scope, scope_id) bucket.
	listUA, err := s.CredentialDefList(ctx, "tenant-a", "user", "userA")
	if err != nil {
		t.Fatalf("list userA: %v", err)
	}
	if len(listUA) != 1 || listUA[0].Name != "telegram" {
		t.Errorf("list userA = %d rows %v, want exactly [telegram] (leaked another bucket)", len(listUA), listUA)
	}

	// Delete A's tenant serper leaves tenant B's untouched.
	found, err := s.CredentialDefDelete(ctx, "tenant-a", "tenant", "", "serper")
	if err != nil || !found {
		t.Fatalf("delete tenant-a serper: found=%v err=%v", found, err)
	}
	if _, err := s.CredentialDefGet(ctx, "tenant-b", "tenant", "", "serper"); err != nil {
		t.Errorf("tenant B's serper vanished after A's delete: %v", err)
	}

	// A miss is *ErrNotFound.
	_, err = s.CredentialDefGet(ctx, "tenant-a", "user", "userA", "nope")
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Errorf("get of a missing credential = %v, want *ErrNotFound", err)
	}
}

func testVolumeDefDelete(t *testing.T, s store.Store) {
	ctx := context.Background()
	if _, err := s.VolumeDefCreate(ctx, mkVolumeDef("", "scratch", "/pool/_shared/scratch", "rw")); err != nil {
		t.Fatalf("create: %v", err)
	}
	found, err := s.VolumeDefDelete(ctx, "", "scratch")
	if err != nil || !found {
		t.Fatalf("delete: found=%v err=%v", found, err)
	}
	if _, err := s.VolumeDefGetByName(ctx, "", "scratch"); err == nil {
		t.Error("row still present after delete")
	}
	// Idempotent: deleting a missing row returns (false, nil).
	found, err = s.VolumeDefDelete(ctx, "", "scratch")
	if err != nil || found {
		t.Errorf("second delete: found=%v err=%v, want (false, nil)", found, err)
	}
}

func testVolumeDefList(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, n := range []string{"beta", "alpha", "gamma"} {
		if _, err := s.VolumeDefCreate(ctx, mkVolumeDef("t1", n, "/pool/t1/"+n, "rw")); err != nil {
			t.Fatalf("create %s: %v", n, err)
		}
	}
	// A different tenant's row must NOT appear in t1's list.
	if _, err := s.VolumeDefCreate(ctx, mkVolumeDef("t2", "other", "/pool/t2/other", "rw")); err != nil {
		t.Fatalf("create t2: %v", err)
	}
	rows, err := s.VolumeDefList(ctx, "t1")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("list returned %d rows, want 3", len(rows))
	}
	// Ordered by name.
	if rows[0].Name != "alpha" || rows[1].Name != "beta" || rows[2].Name != "gamma" {
		t.Errorf("list order = %s,%s,%s want alpha,beta,gamma", rows[0].Name, rows[1].Name, rows[2].Name)
	}
}

// testVolumeDefCreateUpdatesDefinition pins the tool's "re-create with a
// different mode updates the existing row" semantics (idempotent repoint).
func testVolumeDefCreateUpdatesDefinition(t *testing.T, s store.Store) {
	ctx := context.Background()
	first, err := s.VolumeDefCreate(ctx, mkVolumeDef("", "data", "/pool/_shared/data", "rw"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	second, err := s.VolumeDefCreate(ctx, mkVolumeDef("", "data", "/pool/_shared/data", "ro"))
	if err != nil {
		t.Fatalf("re-create: %v", err)
	}
	if !jsonEqual(second.Definition, `{"path":"/pool/_shared/data","mode":"ro"}`) {
		t.Errorf("definition not updated: %s", second.Definition)
	}
	// created_at preserved across the update; only one row exists.
	if !second.CreatedAt.Equal(first.CreatedAt) {
		t.Errorf("created_at changed on update: %v -> %v", first.CreatedAt, second.CreatedAt)
	}
	rows, _ := s.VolumeDefList(ctx, "")
	if len(rows) != 1 {
		t.Errorf("update minted a new row: %d rows", len(rows))
	}
}

// ---- RFC AH Phase 2b ephemeral volume contract tests ----

func mkEphemeralVolume(rootRunID, name, tenantID, path, mode string) store.EphemeralVolumeDefRow {
	return store.EphemeralVolumeDefRow{
		RootRunID:  rootRunID,
		Name:       name,
		TenantID:   tenantID,
		Definition: json.RawMessage(fmt.Sprintf(`{"path":%q,"mode":%q}`, path, mode)),
	}
}

// testEphemeralVolumeSetReadOnlyIsOneRowAndKeepsThePath pins that the update
// changes the mode of exactly the named row of the named run, leaves the path
// (which resume reads back) as it was, and reports a row that is not there.
func testEphemeralVolumeSetReadOnlyIsOneRowAndKeepsThePath(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, v := range []store.EphemeralVolumeDefRow{
		mkEphemeralVolume("ro-run-1", "repo", "", "/pool/_ephemeral/ro-run-1/repo", "rw"),
		mkEphemeralVolume("ro-run-1", "scratch", "", "/pool/_ephemeral/ro-run-1/scratch", "rw"),
		mkEphemeralVolume("ro-run-2", "repo", "", "/pool/_ephemeral/ro-run-2/repo", "rw"),
	} {
		if _, err := s.EphemeralVolumeCreate(ctx, v); err != nil {
			t.Fatalf("create %s/%s: %v", v.RootRunID, v.Name, err)
		}
	}
	body := func(run, name string) string {
		t.Helper()
		rows, err := s.EphemeralVolumeListByRun(ctx, run)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.Name == name {
				return string(r.Definition)
			}
		}
		t.Fatalf("no row %s/%s", run, name)
		return ""
	}

	for i := 0; i < 2; i++ { // the second call finds it read-only already
		found, err := s.EphemeralVolumeSetReadOnly(ctx, "ro-run-1", "repo")
		if err != nil || !found {
			t.Fatalf("call %d: found=%v err=%v, want (true, nil)", i+1, found, err)
		}
	}
	if got := body("ro-run-1", "repo"); !jsonEqual([]byte(got), `{"path":"/pool/_ephemeral/ro-run-1/repo","mode":"ro"}`) {
		t.Errorf("the row = %s, want mode ro and the path unchanged", got)
	}
	if got := body("ro-run-1", "scratch"); !jsonEqual([]byte(got), `{"path":"/pool/_ephemeral/ro-run-1/scratch","mode":"rw"}`) {
		t.Errorf("another volume of the run changed: %s", got)
	}
	if got := body("ro-run-2", "repo"); !jsonEqual([]byte(got), `{"path":"/pool/_ephemeral/ro-run-2/repo","mode":"rw"}`) {
		t.Errorf("the same name in another run changed: %s", got)
	}
	if found, err := s.EphemeralVolumeSetReadOnly(ctx, "ro-run-1", "absent"); err != nil || found {
		t.Errorf("a missing row: found=%v err=%v, want (false, nil)", found, err)
	}

	// Writing the row again cannot hand write access back: the create is the
	// only other writer of the row, and it keeps a read-only mode. The rest
	// of the new definition is taken, and the returned row says what is stored.
	row, err := s.EphemeralVolumeCreate(ctx, mkEphemeralVolume("ro-run-1", "repo", "", "/pool/_ephemeral/ro-run-1/repo", "rw"))
	if err != nil {
		t.Fatal(err)
	}
	if !jsonEqual(row.Definition, `{"path":"/pool/_ephemeral/ro-run-1/repo","mode":"ro"}`) {
		t.Errorf("a create over a read-only volume returned %s, want mode ro", row.Definition)
	}
	if got := body("ro-run-1", "repo"); !jsonEqual([]byte(got), `{"path":"/pool/_ephemeral/ro-run-1/repo","mode":"ro"}`) {
		t.Errorf("a create over a read-only volume stored %s, want mode ro", got)
	}
	// A writable volume is still replaced as before.
	if _, err := s.EphemeralVolumeCreate(ctx, mkEphemeralVolume("ro-run-1", "scratch", "", "/pool/_ephemeral/ro-run-1/scratch", "ro")); err != nil {
		t.Fatal(err)
	}
	if got := body("ro-run-1", "scratch"); !jsonEqual([]byte(got), `{"path":"/pool/_ephemeral/ro-run-1/scratch","mode":"ro"}`) {
		t.Errorf("a create over a writable volume stored %s, want the new definition", got)
	}
}

// testEphemeralVolumeCreateListDelete pins the create/list/delete-by-run
// round-trip AND the load-bearing isolation property: the SAME name under
// two DIFFERENT root runs coexists (the (root_run_id, name) PK), so two
// concurrent runs never clobber each other's `work`.
func testEphemeralVolumeCreateListDelete(t *testing.T, s store.Store) {
	ctx := context.Background()

	// Two distinct root runs each own a `work` volume — no clobber.
	if _, err := s.EphemeralVolumeCreate(ctx, mkEphemeralVolume("run-1", "work", "", "/pool/_ephemeral/run-1/work", "rw")); err != nil {
		t.Fatalf("create run-1/work: %v", err)
	}
	if _, err := s.EphemeralVolumeCreate(ctx, mkEphemeralVolume("run-1", "scratch", "", "/pool/_ephemeral/run-1/scratch", "ro")); err != nil {
		t.Fatalf("create run-1/scratch: %v", err)
	}
	if _, err := s.EphemeralVolumeCreate(ctx, mkEphemeralVolume("run-2", "work", "", "/pool/_ephemeral/run-2/work", "rw")); err != nil {
		t.Fatalf("create run-2/work: %v", err)
	}

	// List is scoped to one root run, ordered by name.
	rows, err := s.EphemeralVolumeListByRun(ctx, "run-1")
	if err != nil {
		t.Fatalf("list run-1: %v", err)
	}
	if len(rows) != 2 || rows[0].Name != "scratch" || rows[1].Name != "work" {
		t.Fatalf("list run-1 = %+v, want [scratch, work]", rows)
	}
	if !jsonEqual(rows[1].Definition, `{"path":"/pool/_ephemeral/run-1/work","mode":"rw"}`) {
		t.Errorf("run-1/work body = %s", rows[1].Definition)
	}
	if rows[1].CreatedAt.IsZero() {
		t.Errorf("created_at not stamped: %+v", rows[1])
	}

	// Delete-by-run removes ALL of run-1's rows, returns the count, and
	// leaves run-2's row untouched.
	n, err := s.EphemeralVolumeDeleteByRun(ctx, "run-1")
	if err != nil || n != 2 {
		t.Fatalf("delete run-1: n=%d err=%v, want (2, nil)", n, err)
	}
	if rows, _ := s.EphemeralVolumeListByRun(ctx, "run-1"); len(rows) != 0 {
		t.Errorf("run-1 rows survived delete: %+v", rows)
	}
	if rows, _ := s.EphemeralVolumeListByRun(ctx, "run-2"); len(rows) != 1 {
		t.Errorf("run-2's row vanished after run-1's delete: %+v", rows)
	}

	// Idempotent: deleting a run that owns nothing returns (0, nil).
	if n, err := s.EphemeralVolumeDeleteByRun(ctx, "run-1"); err != nil || n != 0 {
		t.Errorf("second delete run-1: n=%d err=%v, want (0, nil)", n, err)
	}
}

// testEphemeralVolumeSweepCandidatesTerminalOnly verifies the sweeper's work
// list contains a run whose owning row is TERMINAL but EXCLUDES one that is
// still running.
func testEphemeralVolumeSweepCandidatesTerminalOnly(t *testing.T, s store.Store) {
	ctx := context.Background()

	// A terminal (completed) run with an ephemeral volume → a candidate.
	doneSess, _ := s.CreateSession(ctx, "tnt-done", "a", "u")
	doneRun, _ := s.CreateRun(ctx, doneSess.ID, store.RunIdentity{AgentID: "a_ev_done", TenantID: "tnt-done"})
	if _, err := s.EphemeralVolumeCreate(ctx, mkEphemeralVolume(doneRun.ID, "work", "tnt-done", "/pool/_ephemeral/"+doneRun.ID+"/work", "rw")); err != nil {
		t.Fatalf("create done ephemeral: %v", err)
	}
	if err := s.FinishRun(ctx, doneRun.ID, store.RunCompleted, "end_turn", store.Usage{}, ""); err != nil {
		t.Fatalf("finish done run: %v", err)
	}

	// A still-running run with an ephemeral volume → NOT a candidate.
	liveSess, _ := s.CreateSession(ctx, "tnt-live", "a", "u")
	liveRun, _ := s.CreateRun(ctx, liveSess.ID, store.RunIdentity{AgentID: "a_ev_live", TenantID: "tnt-live"})
	if _, err := s.EphemeralVolumeCreate(ctx, mkEphemeralVolume(liveRun.ID, "work", "tnt-live", "/pool/_ephemeral/"+liveRun.ID+"/work", "rw")); err != nil {
		t.Fatalf("create live ephemeral: %v", err)
	}

	cands, err := s.EphemeralVolumeSweepCandidates(ctx)
	if err != nil {
		t.Fatalf("sweep candidates: %v", err)
	}
	got := map[string]string{}
	for _, c := range cands {
		got[c.RootRunID] = c.TenantID
	}
	if tnt, ok := got[doneRun.ID]; !ok || tnt != "tnt-done" {
		t.Errorf("terminal run not a candidate (or wrong tenant): got=%v", got)
	}
	if _, ok := got[liveRun.ID]; ok {
		t.Errorf("still-running run wrongly appeared as a sweep candidate")
	}
}

// testEphemeralVolumeSweepCandidatesSkipsPaused is the fail-before guard for
// the paused-skip: a PAUSED run is parked (it will resume + keep using its
// volumes), so it must NEVER be a sweep candidate even though it is not
// "running". Dropping the COALESCE(pause_state) NOT IN (paused,pausing)
// clause makes this run appear → the test fails.
func testEphemeralVolumeSweepCandidatesSkipsPaused(t *testing.T, s store.Store) {
	ctx := context.Background()

	sess, _ := s.CreateSession(ctx, "tnt-paused", "a", "u")
	run, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_ev_paused", TenantID: "tnt-paused"})
	if _, err := s.EphemeralVolumeCreate(ctx, mkEphemeralVolume(run.ID, "work", "tnt-paused", "/pool/_ephemeral/"+run.ID+"/work", "rw")); err != nil {
		t.Fatalf("create paused ephemeral: %v", err)
	}
	// A snapshotted+restored paused run is TERMINAL-status'd... no — a paused
	// run stays status=running with pause_state=paused. Mark it failed too to
	// prove the pause_state guard (not just the status filter) is what keeps
	// it out: a terminal status with pause_state=paused must STILL be skipped.
	if err := s.FinishRun(ctx, run.ID, store.RunFailed, "", store.Usage{}, "stale-style terminal"); err != nil {
		t.Fatalf("finish paused run: %v", err)
	}
	if err := s.SetRunPauseState(ctx, run.ID, store.PauseStatePaused); err != nil {
		t.Fatalf("set paused: %v", err)
	}

	cands, err := s.EphemeralVolumeSweepCandidates(ctx)
	if err != nil {
		t.Fatalf("sweep candidates: %v", err)
	}
	for _, c := range cands {
		if c.RootRunID == run.ID {
			t.Fatalf("PAUSED run appeared as a sweep candidate — its volumes would be wrongly purged before resume")
		}
	}
}

// testEphemeralVolumeSweepCandidatesWaitForRunsBeneathRoot: a tree whose root
// has ended is not swept while any run beneath it still runs — a detached team
// walk keeps its starter's root run id and outlives it, so its members use the
// tree's volumes after the root ends. The run beneath is reached through every
// level of parent_run_id (root → child → walk → member), and the tree is swept
// once nothing beneath it runs. A running run in ANOTHER tree holds nothing.
func testEphemeralVolumeSweepCandidatesWaitForRunsBeneathRoot(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "tnt-tree", "a", "u")
	mk := func(agent, parent string) store.Run {
		t.Helper()
		run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: agent, TenantID: "tnt-tree", ParentRunID: parent})
		if err != nil {
			t.Fatalf("create run %s: %v", agent, err)
		}
		return run
	}
	finish := func(run store.Run) {
		t.Helper()
		if err := s.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{}, ""); err != nil {
			t.Fatalf("finish %s: %v", run.AgentID, err)
		}
	}
	isCandidate := func(root string) bool {
		t.Helper()
		cands, err := s.EphemeralVolumeSweepCandidates(ctx)
		if err != nil {
			t.Fatalf("sweep candidates: %v", err)
		}
		for _, c := range cands {
			if c.RootRunID == root {
				return true
			}
		}
		return false
	}

	root := mk("a_tree_root", "")
	child := mk("a_tree_child", root.ID)
	walk := mk("team:tree", child.ID)
	member := mk("a_tree_member", walk.ID)
	if _, err := s.EphemeralVolumeCreate(ctx, mkEphemeralVolume(root.ID, "work", "tnt-tree", "/pool/_ephemeral/"+root.ID+"/work", "rw")); err != nil {
		t.Fatalf("create ephemeral: %v", err)
	}
	finish(child)
	finish(root)
	// A live run elsewhere: its own tree, nothing to do with root's.
	other := mk("a_other_root", "")
	mk("a_other_child", other.ID)

	if isCandidate(root.ID) {
		t.Fatal("tree swept while a walk and its member beneath its root still run")
	}
	finish(member)
	if isCandidate(root.ID) {
		t.Fatal("tree swept while the walk beneath its root still runs")
	}
	finish(walk)
	if !isCandidate(root.ID) {
		t.Error("tree not swept once nothing beneath its root runs")
	}
}

// testEphemeralVolumeListByTenantIsolation pins the RFC AH Phase 4 read path:
// EphemeralVolumeListByTenant returns ONLY the asked-for tenant's live
// ephemeral rows (across all of that tenant's runs), never another tenant's.
// This is the store-boundary guarantee the Web UI's ephemeral view relies on.
func testEphemeralVolumeListByTenantIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()

	// Tenant A owns two runs, each with an ephemeral volume.
	if _, err := s.EphemeralVolumeCreate(ctx, mkEphemeralVolume("run-a1", "work", "tnt-a", "/pool/_ephemeral/run-a1/work", "rw")); err != nil {
		t.Fatalf("create a1: %v", err)
	}
	if _, err := s.EphemeralVolumeCreate(ctx, mkEphemeralVolume("run-a2", "scratch", "tnt-a", "/pool/_ephemeral/run-a2/scratch", "ro")); err != nil {
		t.Fatalf("create a2: %v", err)
	}
	// Tenant B owns one — must NOT appear in A's list.
	if _, err := s.EphemeralVolumeCreate(ctx, mkEphemeralVolume("run-b1", "work", "tnt-b", "/pool/_ephemeral/run-b1/work", "rw")); err != nil {
		t.Fatalf("create b1: %v", err)
	}

	rowsA, err := s.EphemeralVolumeListByTenant(ctx, "tnt-a")
	if err != nil {
		t.Fatalf("list tnt-a: %v", err)
	}
	if len(rowsA) != 2 {
		t.Fatalf("tnt-a list = %d rows, want 2: %+v", len(rowsA), rowsA)
	}
	for _, r := range rowsA {
		if r.TenantID != "tnt-a" {
			t.Errorf("tnt-a list leaked a %q row: %+v", r.TenantID, r)
		}
	}
	// Ordered by (root_run_id, name): run-a1/work then run-a2/scratch.
	if rowsA[0].RootRunID != "run-a1" || rowsA[0].Name != "work" {
		t.Errorf("tnt-a[0] = %s/%s, want run-a1/work", rowsA[0].RootRunID, rowsA[0].Name)
	}
	if !jsonEqual(rowsA[0].Definition, `{"path":"/pool/_ephemeral/run-a1/work","mode":"rw"}`) {
		t.Errorf("tnt-a[0] body = %s", rowsA[0].Definition)
	}

	rowsB, err := s.EphemeralVolumeListByTenant(ctx, "tnt-b")
	if err != nil {
		t.Fatalf("list tnt-b: %v", err)
	}
	if len(rowsB) != 1 || rowsB[0].RootRunID != "run-b1" {
		t.Fatalf("tnt-b list = %+v, want one run-b1 row", rowsB)
	}
}

// ── RFC AL Path primitive — dirent (path tree) substrate ────────────────────

func mkDirent(tenantID, scope, scopeID, parentPath, name, kind, ref string) store.DirentRow {
	return store.DirentRow{
		TenantID: tenantID, Scope: scope, ScopeID: scopeID,
		ParentPath: parentPath, Name: name, Kind: kind,
		ResourceRef: json.RawMessage(ref),
	}
}

func testDirentCreateAndGet(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, err := s.DirentCreate(ctx, mkDirent("", "user", "u1", "/", "docs", "directory", `{}`))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := s.DirentGet(ctx, "", "user", "u1", "/", "docs")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "docs" || got.Kind != "directory" {
		t.Errorf("got %+v", got)
	}
	if got.CreatedAt.IsZero() || got.UpdatedAt.IsZero() {
		t.Errorf("timestamps not stamped: %+v", got)
	}
	var nf *store.ErrNotFound
	if _, err := s.DirentGet(ctx, "", "user", "u1", "/", "nope"); !errors.As(err, &nf) {
		t.Errorf("miss err = %v, want *ErrNotFound", err)
	}
	// An empty resource_ref must round-trip as valid JSON on BOTH backends
	// (sqlite TEXT accepts ""; postgres jsonb rejects "" — DirentCreate
	// defaults empty to "{}"). Review finding #2 / backend-parity guard.
	got2, err := s.DirentCreate(ctx, store.DirentRow{Scope: "user", ScopeID: "u1", ParentPath: "/", Name: "noref", Kind: "directory"})
	if err != nil {
		t.Fatalf("create with empty ref: %v", err)
	}
	if !jsonEqual(got2.ResourceRef, `{}`) {
		t.Errorf("empty ref = %s, want {}", got2.ResourceRef)
	}
	// A subtest, not a Run table entry: Run is held at its length (scripts/ci/funclen).
	t.Run("IfAbsentClaimsOnce", func(t *testing.T) { testDirentCreateIfAbsentClaimsOnce(t, s) })
}

// testDirentCreateIfAbsentClaimsOnce: a taken coordinate is never re-pointed, and
// of many concurrent claims on one free name exactly one wins.
func testDirentCreateIfAbsentClaimsOnce(t *testing.T, s store.Store) {
	ctx := context.Background()
	got, created, err := s.DirentCreateIfAbsent(ctx, mkDirent("t1", "tenant", "", "/drafts/", "a", "document", `{"document_id":"d1"}`))
	if err != nil || !created {
		t.Fatalf("first claim: created=%v err=%v", created, err)
	}
	if !jsonEqual(got.ResourceRef, `{"document_id":"d1"}`) {
		t.Errorf("first claim row = %s", got.ResourceRef)
	}
	got, created, err = s.DirentCreateIfAbsent(ctx, mkDirent("t1", "tenant", "", "/drafts/", "a", "document", `{"document_id":"d2"}`))
	if err != nil || created {
		t.Fatalf("second claim: created=%v err=%v, want false, nil", created, err)
	}
	if !jsonEqual(got.ResourceRef, `{"document_id":"d1"}`) {
		t.Errorf("second claim returned %s, want the holder's d1", got.ResourceRef)
	}
	if row, _ := s.DirentGet(ctx, "t1", "tenant", "", "/drafts/", "a"); !jsonEqual(row.ResourceRef, `{"document_id":"d1"}`) {
		t.Errorf("name re-pointed to %s", row.ResourceRef)
	}
	// Another tree is another coordinate.
	if _, created, err := s.DirentCreateIfAbsent(ctx, mkDirent("t2", "tenant", "", "/drafts/", "a", "document", `{}`)); err != nil || !created {
		t.Errorf("other tenant's claim: created=%v err=%v", created, err)
	}

	const n = 8
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, created, err := s.DirentCreateIfAbsent(ctx, mkDirent("t1", "tenant", "", "/drafts/", "race", "document",
				fmt.Sprintf(`{"document_id":"r%d"}`, i)))
			if err != nil {
				t.Errorf("claim %d: %v", i, err)
			}
			if created {
				wins.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if w := wins.Load(); w != 1 {
		t.Errorf("%d concurrent claims won, want exactly 1", w)
	}
}

func testDirentListOneLevel(t *testing.T, s store.Store) {
	ctx := context.Background()
	mustCreate := func(parent, name string) {
		if _, err := s.DirentCreate(ctx, mkDirent("", "user", "u1", parent, name, "directory", `{}`)); err != nil {
			t.Fatalf("create %s%s: %v", parent, name, err)
		}
	}
	mustCreate("/", "docs")
	mustCreate("/docs/", "a")
	mustCreate("/docs/", "b")
	mustCreate("/docs/a/", "deep") // must NOT show in a one-level listing of /docs/
	got, err := s.DirentList(ctx, "", "user", "u1", "/docs/")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 2 || got[0].Name != "a" || got[1].Name != "b" {
		t.Errorf("one-level list of /docs/ = %+v, want [a b]", names(got))
	}
}

func testDirentListUnderRecursive(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, d := range [][2]string{{"/", "docs"}, {"/docs/", "a"}, {"/docs/a/", "b"}, {"/", "other"}} {
		if _, err := s.DirentCreate(ctx, mkDirent("", "user", "u1", d[0], d[1], "directory", `{}`)); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	got, err := s.DirentListUnder(ctx, "", "user", "u1", "/docs/")
	if err != nil {
		t.Fatalf("list under: %v", err)
	}
	// a (parent /docs/) + b (parent /docs/a/); NOT docs itself (parent /), NOT other.
	if len(got) != 2 {
		t.Fatalf("recursive list of /docs/ = %+v, want 2 (a, b)", names(got))
	}
}

// testDirentListByDocumentsIsTheReverseLookup: a document's names come back
// from its id — every name, however many — and only the names of the asked
// documents in the asked tree: not another document's, not a directory whose
// ref happens to carry a document_id, not the same id in another tenant or
// subject's tree, and they follow a move. More ids than one IN batch exercises
// the batching.
func testDirentListByDocumentsIsTheReverseLookup(t *testing.T, s store.Store) {
	ctx := context.Background()
	mk := func(tenant, scopeID, parent, name, kind, docID string) {
		t.Helper()
		if _, err := s.DirentCreate(ctx, mkDirent(tenant, "user", scopeID, parent, name, kind, `{"document_id":"`+docID+`"}`)); err != nil {
			t.Fatalf("create %s%s: %v", parent, name, err)
		}
	}
	mk("acme", "u1", "/docs/", "plan", "document", "D1")
	mk("acme", "u1", "/archive/", "plan-old", "document", "D1")
	mk("acme", "u1", "/docs/", "notes", "document", "D2")
	mk("acme", "u1", "/docs/", "other", "document", "D3")
	mk("acme", "u1", "/", "decoy", "directory", "D1")
	mk("acme", "u2", "/docs/", "plan", "document", "D1")
	mk("other", "u1", "/docs/", "plan", "document", "D1")

	got, err := s.DirentListByDocuments(ctx, "acme", "user", "u1", []string{"D1", "D2", "missing"})
	if err != nil {
		t.Fatalf("by documents: %v", err)
	}
	var full []string
	for _, r := range got {
		full = append(full, r.ParentPath+r.Name)
	}
	want := []string{"/archive/plan-old", "/docs/notes", "/docs/plan"}
	if fmt.Sprint(full) != fmt.Sprint(want) {
		t.Fatalf("names of D1, D2 = %v, want %v", full, want)
	}

	if _, err := s.DirentMove(ctx, "acme", "user", "u1", "/docs/", "plan", "/kb/", "plan"); err != nil {
		t.Fatalf("move: %v", err)
	}
	got, err = s.DirentListByDocuments(ctx, "acme", "user", "u1", []string{"D1"})
	if err != nil || len(got) != 2 || got[1].ParentPath != "/kb/" {
		t.Fatalf("after move = %+v, %v; want /archive/plan-old and /kb/plan", got, err)
	}

	var many []string
	for i := 0; i < 1203; i++ {
		many = append(many, fmt.Sprintf("X%04d", i))
	}
	many = append(many, "D3")
	got, err = s.DirentListByDocuments(ctx, "acme", "user", "u1", many)
	if err != nil || len(got) != 1 || got[0].Name != "other" {
		t.Fatalf("D3 among 1204 ids = %+v, %v; want /docs/other", got, err)
	}
	if got, err := s.DirentListByDocuments(ctx, "acme", "user", "u1", nil); err != nil || len(got) != 0 {
		t.Fatalf("no ids = %+v, %v; want none", got, err)
	}
}

// testDirentUnderTreatsUnderscoreLiterally pins the LIKE escaping behind the
// recursive ops: "_" is a valid name character and a LIKE wildcard, so an
// unescaped "/a_b/" prefix would also reach "/axb/"'s children.
func testDirentUnderTreatsUnderscoreLiterally(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, d := range [][2]string{{"/", "a_b"}, {"/a_b/", "x"}, {"/", "axb"}, {"/axb/", "y"}} {
		if _, err := s.DirentCreate(ctx, mkDirent("", "user", "u1", d[0], d[1], "directory", `{}`)); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	got, err := s.DirentListUnder(ctx, "", "user", "u1", "/a_b/")
	if err != nil {
		t.Fatalf("list under: %v", err)
	}
	if len(got) != 1 || got[0].Name != "x" {
		t.Errorf("list under /a_b/ = %v, want [x]", names(got))
	}
	moved, err := s.DirentMove(ctx, "", "user", "u1", "/", "a_b", "/", "c_d")
	if err != nil || !moved {
		t.Fatalf("move: moved=%v err=%v", moved, err)
	}
	if _, err := s.DirentGet(ctx, "", "user", "u1", "/axb/", "y"); err != nil {
		t.Errorf("/axb/y must not move with /a_b: %v", err)
	}
	n, err := s.DirentDeleteUnder(ctx, "", "user", "u1", "/c_d/")
	if err != nil || n != 1 {
		t.Errorf("delete under /c_d/ = %d err=%v, want 1 (only x)", n, err)
	}
	if _, err := s.DirentGet(ctx, "", "user", "u1", "/axb/", "y"); err != nil {
		t.Errorf("/axb/y must survive delete under /c_d/: %v", err)
	}
}

// testDirentUnderIsCaseSensitive: Path names are case-sensitive, and the tools decide
// what a subtree op may touch with case-sensitive prefixes. SQLite's LIKE folds ASCII
// case, so a prefix match done by LIKE alone let rm/mv of /MEMORY reach /memory/... —
// past a guard that reserves names under /memory (RFC FY Part C).
func testDirentUnderIsCaseSensitive(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, d := range [][3]string{
		{"/", "memory", "directory"}, {"/memory/", "ontology", "document"}, {"/", "MEMORY", "directory"},
	} {
		if _, err := s.DirentCreate(ctx, mkDirent("", "tenant", "", d[0], d[1], d[2], `{}`)); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	if got, err := s.DirentListUnder(ctx, "", "tenant", "", "/MEMORY/"); err != nil || len(got) != 0 {
		t.Errorf("list under /MEMORY/ = %v err=%v, want nothing (/memory/ontology differs in case)", names(got), err)
	}
	if n, err := s.DirentDeleteUnder(ctx, "", "tenant", "", "/MEMORY/"); err != nil || n != 0 {
		t.Errorf("delete under /MEMORY/ = %d err=%v, want 0", n, err)
	}
	if _, err := s.DirentGet(ctx, "", "tenant", "", "/memory/", "ontology"); err != nil {
		t.Fatalf("/memory/ontology must survive delete under /MEMORY/: %v", err)
	}
	if moved, err := s.DirentMove(ctx, "", "tenant", "", "/", "MEMORY", "/", "elsewhere"); err != nil || !moved {
		t.Fatalf("move /MEMORY: moved=%v err=%v", moved, err)
	}
	if _, err := s.DirentGet(ctx, "", "tenant", "", "/memory/", "ontology"); err != nil {
		t.Errorf("/memory/ontology must not move with /MEMORY: %v", err)
	}
}

func testDirentDeleteAndDeleteUnder(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, d := range [][2]string{{"/", "docs"}, {"/docs/", "a"}, {"/docs/a/", "b"}} {
		if _, err := s.DirentCreate(ctx, mkDirent("", "user", "u1", d[0], d[1], "directory", `{}`)); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	n, err := s.DirentDeleteUnder(ctx, "", "user", "u1", "/docs/")
	if err != nil {
		t.Fatalf("delete under: %v", err)
	}
	if n != 2 { // a + b; the /docs entry (parent /) is NOT a descendant
		t.Errorf("deleteUnder count = %d, want 2", n)
	}
	if _, err := s.DirentGet(ctx, "", "user", "u1", "/", "docs"); err != nil {
		t.Errorf("the /docs entry should survive deleteUnder: %v", err)
	}
	found, err := s.DirentDelete(ctx, "", "user", "u1", "/", "docs")
	if err != nil || !found {
		t.Fatalf("delete /docs: found=%v err=%v", found, err)
	}
	found, _ = s.DirentDelete(ctx, "", "user", "u1", "/", "docs")
	if found {
		t.Error("second delete should be idempotent (found=false)")
	}
}

func testDirentMoveCascade(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, d := range [][2]string{{"/", "docs"}, {"/docs/", "a"}, {"/docs/a/", "b"}} {
		if _, err := s.DirentCreate(ctx, mkDirent("", "user", "u1", d[0], d[1], "directory", `{}`)); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	// mv /docs -> /archive (a dir with descendants → cascade).
	moved, err := s.DirentMove(ctx, "", "user", "u1", "/", "docs", "/", "archive")
	if err != nil || !moved {
		t.Fatalf("move: moved=%v err=%v", moved, err)
	}
	// The entry itself + every descendant must live under /archive now.
	if _, err := s.DirentGet(ctx, "", "user", "u1", "/", "archive"); err != nil {
		t.Errorf("moved entry /archive missing: %v", err)
	}
	if _, err := s.DirentGet(ctx, "", "user", "u1", "/archive/", "a"); err != nil {
		t.Errorf("cascade: /archive/a missing: %v", err)
	}
	if _, err := s.DirentGet(ctx, "", "user", "u1", "/archive/a/", "b"); err != nil {
		t.Errorf("cascade: /archive/a/b missing: %v", err)
	}
	// Old coordinates must be gone.
	var nf *store.ErrNotFound
	if _, err := s.DirentGet(ctx, "", "user", "u1", "/", "docs"); !errors.As(err, &nf) {
		t.Errorf("old /docs still present after move: %v", err)
	}
	if _, err := s.DirentGet(ctx, "", "user", "u1", "/docs/", "a"); !errors.As(err, &nf) {
		t.Errorf("old /docs/a still present after move: %v", err)
	}
	// Moving an absent source returns found=false.
	moved, err = s.DirentMove(ctx, "", "user", "u1", "/", "ghost", "/", "x")
	if err != nil || moved {
		t.Errorf("move of absent source: moved=%v err=%v, want false/nil", moved, err)
	}
}

func testDirentScopeIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Same path /notes in agent scope vs tenant scope → distinct dirents.
	if _, err := s.DirentCreate(ctx, mkDirent("", "agent", "a1", "/", "notes", "memory_entry", `{"k":"agent"}`)); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	if _, err := s.DirentCreate(ctx, mkDirent("", "tenant", "", "/", "notes", "memory_entry", `{"k":"tenant"}`)); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	gotA, err := s.DirentGet(ctx, "", "agent", "a1", "/", "notes")
	if err != nil || !jsonEqual(gotA.ResourceRef, `{"k":"agent"}`) {
		t.Errorf("agent /notes = %+v err=%v", gotA, err)
	}
	// The agent-scope listing must not see the tenant-scope dirent.
	list, err := s.DirentList(ctx, "", "agent", "a1", "/")
	if err != nil {
		t.Fatalf("list agent: %v", err)
	}
	if len(list) != 1 {
		t.Errorf("agent / listing leaked across scope: %+v", names(list))
	}
}

func testDirentTenantIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	if _, err := s.DirentCreate(ctx, mkDirent("tnt-a", "user", "u1", "/", "x", "directory", `{"t":"a"}`)); err != nil {
		t.Fatalf("create A: %v", err)
	}
	if _, err := s.DirentCreate(ctx, mkDirent("tnt-b", "user", "u1", "/", "x", "directory", `{"t":"b"}`)); err != nil {
		t.Fatalf("create B: %v", err)
	}
	gotB, err := s.DirentGet(ctx, "tnt-b", "user", "u1", "/", "x")
	if err != nil || !jsonEqual(gotB.ResourceRef, `{"t":"b"}`) {
		t.Errorf("tenant B /x = %+v err=%v", gotB, err)
	}
	// Deleting A's dirent leaves B's untouched.
	if _, err := s.DirentDelete(ctx, "tnt-a", "user", "u1", "/", "x"); err != nil {
		t.Fatalf("delete A: %v", err)
	}
	if _, err := s.DirentGet(ctx, "tnt-b", "user", "u1", "/", "x"); err != nil {
		t.Errorf("tenant B vanished after A delete: %v", err)
	}
}

func names(rows []store.DirentRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Name
	}
	return out
}

// ─── Legacy-tenant memory orphans ────────────────────────────────────────────

// seedLegacyMemory writes into the legacy "" tenant partition — where every row
// written before RFC BL added tenant_id still sits.
func seedLegacyMemory(t *testing.T, s store.Store, scope store.MemoryScope, scopeID, key, val string) {
	t.Helper()
	if err := s.MemorySet(context.Background(), "", scope, scopeID, key, json.RawMessage(`"`+val+`"`), 0); err != nil {
		t.Fatalf("seed legacy %s/%s: %v", scopeID, key, err)
	}
}

// testMemoryOrphanScanSkipsGlobal: the scan reports non-global legacy rows as
// orphans and counts scope='global' separately — that partition is shared by
// design (the Context op=help index lives there) and "" is its correct home, so
// a repair that moved it would break help for every other tenant.
func testMemoryOrphanScanSkipsGlobal(t *testing.T, s store.Store) {
	ctx := context.Background()
	seedLegacyMemory(t, s, store.MemoryScopeUser, "u1", "doc.chunk:a", "A")
	seedLegacyMemory(t, s, store.MemoryScopeUser, "u1", "doc.chunk:b", "B")
	seedLegacyMemory(t, s, store.MemoryScopeAgent, "ag1", "k", "C")
	seedLegacyMemory(t, s, store.MemoryScopeGlobal, "__help__", "topic#x", "H")

	rep, err := s.MemoryOrphanScan(ctx, "tnt")
	if err != nil {
		t.Fatalf("MemoryOrphanScan: %v", err)
	}
	if rep.Orphaned != 3 || rep.SkippedGlobal != 1 || rep.Collisions != 0 {
		t.Errorf("scan = orphaned %d / global %d / collisions %d, want 3/1/0",
			rep.Orphaned, rep.SkippedGlobal, rep.Collisions)
	}
	if rep.Applied {
		t.Error("Applied = true on a read-only scan")
	}
	// Grouping is what lets an operator tell a single-tenant deployment from a
	// multi-tenant one before moving anything; "" records no owner.
	if len(rep.Groups) != 2 {
		t.Fatalf("Groups = %d, want 2 (user/u1 + agent/ag1): %+v", len(rep.Groups), rep.Groups)
	}
	if rep.Groups[0].ScopeID != "u1" || rep.Groups[0].Rows != 2 {
		t.Errorf("largest group = %+v, want user/u1 with 2 rows", rep.Groups[0])
	}
}

// testMemoryOrphanRepairMovesAndIsIdempotent: the repair re-stamps orphans onto
// the target, leaves global at "", and a second call moves nothing.
func testMemoryOrphanRepairMovesAndIsIdempotent(t *testing.T, s store.Store) {
	ctx := context.Background()
	seedLegacyMemory(t, s, store.MemoryScopeUser, "u1", "doc.chunk:a", "A")
	seedLegacyMemory(t, s, store.MemoryScopeGlobal, "__help__", "topic#x", "H")

	rep, err := s.MemoryOrphanRepair(ctx, "tnt", nil)
	if err != nil {
		t.Fatalf("MemoryOrphanRepair: %v", err)
	}
	if !rep.Applied || rep.Moved != 1 {
		t.Errorf("Applied=%v Moved=%d, want true/1", rep.Applied, rep.Moved)
	}
	if _, err := s.MemoryGet(ctx, "tnt", store.MemoryScopeUser, "u1", "doc.chunk:a"); err != nil {
		t.Errorf("row not readable at the target tenant after repair: %v", err)
	}
	if _, err := s.MemoryGet(ctx, "", store.MemoryScopeUser, "u1", "doc.chunk:a"); err == nil {
		t.Error("row still present at the legacy tenant after repair")
	}
	if _, err := s.MemoryGet(ctx, "", store.MemoryScopeGlobal, "__help__", "topic#x"); err != nil {
		t.Errorf("global row was moved off the legacy partition: %v", err)
	}

	rep2, err := s.MemoryOrphanRepair(ctx, "tnt", nil)
	if err != nil {
		t.Fatalf("second repair: %v", err)
	}
	if rep2.Moved != 0 || rep2.Orphaned != 0 {
		t.Errorf("second repair moved %d of %d orphans, want 0 of 0", rep2.Moved, rep2.Orphaned)
	}
}

// testMemoryOrphanRepairSkipsCollision: when the target already holds a row for
// the same (scope, scope_id, key) — the PK — the legacy row is left in place
// rather than merged. Which side should win depends on content the store cannot
// adjudicate, and overwriting would destroy live data.
func testMemoryOrphanRepairSkipsCollision(t *testing.T, s store.Store) {
	ctx := context.Background()
	seedLegacyMemory(t, s, store.MemoryScopeUser, "u1", "doc.chunk:a", "LEGACY")
	seedLegacyMemory(t, s, store.MemoryScopeUser, "u1", "doc.chunk:free", "MOVES")
	if err := s.MemorySet(ctx, "tnt", store.MemoryScopeUser, "u1", "doc.chunk:a", json.RawMessage(`"TARGET"`), 0); err != nil {
		t.Fatalf("seed target: %v", err)
	}

	rep, err := s.MemoryOrphanRepair(ctx, "tnt", nil)
	if err != nil {
		t.Fatalf("MemoryOrphanRepair: %v", err)
	}
	if rep.Collisions != 1 || rep.Moved != 1 {
		t.Errorf("collisions=%d moved=%d, want 1/1 (the non-colliding row only)", rep.Collisions, rep.Moved)
	}
	got, err := s.MemoryGet(ctx, "tnt", store.MemoryScopeUser, "u1", "doc.chunk:a")
	if err != nil {
		t.Fatalf("target get: %v", err)
	}
	if string(got.Value) != `"TARGET"` {
		t.Errorf("target value = %s, want \"TARGET\" (the legacy row overwrote live data)", got.Value)
	}
	// Nothing lost: the skipped legacy row is still there to inspect.
	if _, err := s.MemoryGet(ctx, "", store.MemoryScopeUser, "u1", "doc.chunk:a"); err != nil {
		t.Errorf("colliding legacy row was deleted instead of skipped: %v", err)
	}
}

// testMemoryOrphanRepairScopeIDFilter: a multi-tenant deployment's orphans may
// belong to different tenants and "" records no owner, so the filter must move
// only the named scope_ids. Also exercises the bound-only-when-present filter
// argument, which differs per tier.
func testMemoryOrphanRepairScopeIDFilter(t *testing.T, s store.Store) {
	ctx := context.Background()
	seedLegacyMemory(t, s, store.MemoryScopeUser, "mine", "k", "A")
	seedLegacyMemory(t, s, store.MemoryScopeUser, "someone-else", "k", "B")

	rep, err := s.MemoryOrphanRepair(ctx, "tnt", []string{"mine"})
	if err != nil {
		t.Fatalf("MemoryOrphanRepair: %v", err)
	}
	if rep.Moved != 1 {
		t.Errorf("Moved = %d, want 1", rep.Moved)
	}
	if _, err := s.MemoryGet(ctx, "tnt", store.MemoryScopeUser, "mine", "k"); err != nil {
		t.Errorf("filtered-in row did not move: %v", err)
	}
	if _, err := s.MemoryGet(ctx, "", store.MemoryScopeUser, "someone-else", "k"); err != nil {
		t.Errorf("filtered-out row was moved: %v", err)
	}
}

// testMemoryOrphanEmptyTargetRefused: "" IS the legacy partition, so a repair
// targeting it is a no-op that would otherwise report success.
func testMemoryOrphanEmptyTargetRefused(t *testing.T, s store.Store) {
	ctx := context.Background()
	if _, err := s.MemoryOrphanScan(ctx, ""); err == nil {
		t.Error("MemoryOrphanScan(\"\") succeeded; want a refusal")
	}
	if _, err := s.MemoryOrphanRepair(ctx, "", nil); err == nil {
		t.Error("MemoryOrphanRepair(\"\") succeeded; want a refusal")
	}
}

// testMemoryLegacyTenantStatsOnlyMixed pins the boot warning's gating input. The
// first case is the important one: a deployment holding NOTHING but "" rows is
// not broken — its reads go to "" as well — so reporting no tenants there is
// what keeps the warning off every legacy/open-mode install.
func testMemoryLegacyTenantStatsOnlyMixed(t *testing.T, s store.Store) {
	ctx := context.Background()
	seedLegacyMemory(t, s, store.MemoryScopeUser, "u1", "k", "A")
	legacy, tenants, err := s.MemoryLegacyTenantStats(ctx)
	if err != nil {
		t.Fatalf("MemoryLegacyTenantStats: %v", err)
	}
	if legacy != 1 {
		t.Errorf("legacyRows = %d, want 1", legacy)
	}
	if len(tenants) != 0 {
		t.Errorf("tenants = %v, want none (no real tenant → nothing is stranded)", tenants)
	}

	// Add a real tenant → now it IS the mixed state that strands data.
	if err := s.MemorySet(ctx, "tnt", store.MemoryScopeUser, "u1", "other", json.RawMessage(`"B"`), 0); err != nil {
		t.Fatal(err)
	}
	legacy, tenants, err = s.MemoryLegacyTenantStats(ctx)
	if err != nil {
		t.Fatalf("MemoryLegacyTenantStats: %v", err)
	}
	if legacy != 1 || len(tenants) != 1 || tenants[0] != "tnt" {
		t.Errorf("got legacy=%d tenants=%v, want 1 / [tnt]", legacy, tenants)
	}

	// scope='global' at "" is not stranded — it belongs there.
	seedLegacyMemory(t, s, store.MemoryScopeGlobal, "__help__", "topic#x", "H")
	legacy2, _, err := s.MemoryLegacyTenantStats(ctx)
	if err != nil {
		t.Fatalf("MemoryLegacyTenantStats: %v", err)
	}
	if legacy2 != legacy {
		t.Errorf("legacyRows went %d → %d after adding a global row; global must not count", legacy, legacy2)
	}
}

// ─── Pending-queue origin (RFC BL P3) ────────────────────────────────────────

// testMemoryPendingOriginRoundTripsAndIsScoped: the producer attribution has to
// survive enqueue→drain→get on BOTH tiers, and the point lookup's
// (tenant, scope, scope_id) tuple has to BE the authorization check.
//
// The lookup deliberately does not filter drained_at, because the only caller —
// a consolidator resolving provenance for facts it distilled — asks about a row
// it has already drained. A drained-row filter would make it useless exactly
// when it is used, which is the kind of thing that passes a naive test.
func testMemoryPendingOriginRoundTripsAndIsScoped(t *testing.T, s store.Store) {
	ctx := context.Background()
	const (
		tenant  = "acme"
		scopeID = "u1"
	)
	scope := store.MemoryScopeUser

	if err := s.MemoryPendingEnqueue(ctx, store.MemoryPendingRow{
		ID: "mp_compaction", TenantID: tenant, Scope: scope, ScopeID: scopeID,
		Payload: json.RawMessage(`{"messages":[]}`),
		Origin:  store.PendingOriginCompaction, SourceRunID: "run_1",
	}); err != nil {
		t.Fatalf("enqueue compaction row: %v", err)
	}
	if err := s.MemoryPendingEnqueue(ctx, store.MemoryPendingRow{
		ID: "mp_explicit", TenantID: tenant, Scope: scope, ScopeID: scopeID,
		Payload: json.RawMessage(`{"messages":[]}`),
		Origin:  store.PendingOriginAgentExplicit,
	}); err != nil {
		t.Fatalf("enqueue explicit row: %v", err)
	}
	// A row with NO origin: legacy rows predate the column and must stay readable
	// rather than being coerced to a guess.
	if err := s.MemoryPendingEnqueue(ctx, store.MemoryPendingRow{
		ID: "mp_legacy", TenantID: tenant, Scope: scope, ScopeID: scopeID,
		Payload: json.RawMessage(`{"messages":[]}`),
	}); err != nil {
		t.Fatalf("enqueue legacy row: %v", err)
	}

	// Drain surfaces origin, so the consolidator can see what produced each item.
	drained, err := s.MemoryPendingDrain(ctx, tenant, scope, scopeID, 10)
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	got := map[string]string{}
	for _, r := range drained {
		got[r.ID] = r.Origin
	}
	if got["mp_compaction"] != store.PendingOriginCompaction {
		t.Errorf("drained origin = %q, want %q", got["mp_compaction"], store.PendingOriginCompaction)
	}
	if got["mp_explicit"] != store.PendingOriginAgentExplicit {
		t.Errorf("drained origin = %q, want %q", got["mp_explicit"], store.PendingOriginAgentExplicit)
	}
	if got["mp_legacy"] != "" {
		t.Errorf("legacy row origin = %q, want empty (not backfilled to a guess)", got["mp_legacy"])
	}

	// Get resolves it by id within the target.
	row, err := s.MemoryPendingGet(ctx, tenant, scope, scopeID, "mp_compaction")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if row.Origin != store.PendingOriginCompaction || row.SourceRunID != "run_1" {
		t.Errorf("get returned origin=%q run=%q, want %q/run_1", row.Origin, row.SourceRunID, store.PendingOriginCompaction)
	}

	// ...and STILL resolves it after the row is acked/drained, which is the only
	// state the real caller ever sees it in.
	if err := s.MemoryPendingAck(ctx, tenant, scope, scopeID, []string{"mp_compaction"}); err != nil {
		t.Fatalf("ack: %v", err)
	}
	if row, err = s.MemoryPendingGet(ctx, tenant, scope, scopeID, "mp_compaction"); err != nil {
		t.Fatalf("get after ack: %v — a drained_at filter would break the only real use", err)
	}
	if row.DrainedAt.IsZero() {
		t.Error("get after ack reports DrainedAt zero; the ack did not land or is not returned")
	}

	// The scoping tuple IS the authorization check: each axis alone hides the row.
	for _, bad := range []struct {
		name                string
		tenant, scopeID, id string
		scope               store.MemoryScope
	}{
		{"foreign tenant", "evil", scopeID, "mp_compaction", scope},
		{"foreign scope_id", tenant, "someone-else", "mp_compaction", scope},
		{"foreign scope", tenant, scopeID, "mp_compaction", store.MemoryScopeAgent},
		{"unknown id", tenant, scopeID, "mp_does-not-exist", scope},
	} {
		_, err := s.MemoryPendingGet(ctx, bad.tenant, bad.scope, bad.scopeID, bad.id)
		var nf *store.ErrNotFound
		if !errors.As(err, &nf) {
			t.Errorf("%s: got err %v, want *ErrNotFound — the lookup tuple must be the authz check", bad.name, err)
		}
	}
}

// testMemoryScopeUsageExcludesNamespace: the quota's accounting primitive. It must
// sum in SQL (no list cap — the whole reason it exists) and honour the exclusion,
// with the same live-row predicate MemoryList uses so the quota measures what a
// read would surface.
func testMemoryScopeUsageExcludesNamespace(t *testing.T, s store.Store) {
	ctx := context.Background()
	const (
		tenant  = "acme"
		scopeID = "u1"
	)
	scope := store.MemoryScopeUser

	// Two real memory rows...
	for _, k := range []string{"memory/fact/a", "memory/fact/b"} {
		if err := s.MemorySet(ctx, tenant, scope, scopeID, k, json.RawMessage(`"vv"`), 0); err != nil {
			t.Fatal(err)
		}
	}
	// ...and MORE than the old 1000-key list cap of excluded rows, which is the
	// case that broke: listing truncated before the memory rows were reached.
	for i := 0; i < 1100; i++ {
		k := "doc.chunk:" + strconv.Itoa(i)
		if err := s.MemorySet(ctx, tenant, scope, scopeID, k, json.RawMessage(`"body"`), 0); err != nil {
			t.Fatal(err)
		}
	}

	keys, bytes, err := s.MemoryScopeUsage(ctx, tenant, scope, scopeID, "doc.chunk:")
	if err != nil {
		t.Fatalf("MemoryScopeUsage: %v", err)
	}
	if keys != 2 {
		t.Errorf("keys = %d, want 2 — the excluded namespace leaked into the count (or the sum is list-capped)", keys)
	}
	if bytes <= 0 {
		t.Errorf("bytes = %d, want the two memory rows' footprint", bytes)
	}
	// Sanity: the exclusion is doing work, not returning everything.
	allKeys, allBytes, err := s.MemoryScopeUsage(ctx, tenant, scope, scopeID, "")
	if err != nil {
		t.Fatalf("MemoryScopeUsage(no exclusion): %v", err)
	}
	if allKeys != 1102 {
		t.Errorf("unfiltered keys = %d, want 1102 — an empty prefix must exclude NOTHING (a `%%` sentinel would zero this)", allKeys)
	}
	if allBytes <= bytes {
		t.Errorf("unfiltered bytes %d should exceed filtered %d", allBytes, bytes)
	}

	// A superseded row drops out, matching MemoryList's live predicate.
	if err := s.MemorySupersede(ctx, tenant, scope, scopeID, "memory/fact/a"); err != nil {
		t.Fatalf("supersede: %v", err)
	}
	keys, _, err = s.MemoryScopeUsage(ctx, tenant, scope, scopeID, "doc.chunk:")
	if err != nil {
		t.Fatal(err)
	}
	if keys != 1 {
		t.Errorf("keys = %d after superseding one of two, want 1 — a soft-archived row must not hold quota", keys)
	}
}

// testMemoryListBySourceSessions pins the provenance lookup — the direction that
// makes erasure enumerable.
//
// A fact ABOUT a subject written into an AGENT or TENANT scope is not keyed to that
// subject, so no subject-keyed delete can reach it. Their chats are keyed to them,
// and a consolidated fact records which chat it came from, which makes this the only
// join that reaches the rest. It is asserted as a contract because both backends
// must agree: an erasure that enumerated differently per tier would be a compliance
// answer that depends on which database you happen to run.
func testMemoryListBySourceSessions(t *testing.T, s store.Store) {
	ctx := context.Background()
	const tenant = "acme"
	set := func(scope store.MemoryScope, scopeID, key, session string) {
		t.Helper()
		v, _ := json.Marshal("v")
		if session == "" {
			if err := s.MemorySet(ctx, tenant, scope, scopeID, key, v, 0); err != nil {
				t.Fatalf("seed %s: %v", key, err)
			}
			return
		}
		if err := s.MemorySetProvenance(ctx, tenant, scope, scopeID, key, v, 0,
			store.MemoryProvenance{SourceSessionID: session}); err != nil {
			t.Fatalf("seed %s: %v", key, err)
		}
	}

	// The subject's own scope, plus facts about them that a shared agent and the
	// tenant recorded — the rows a subject-keyed delete cannot see.
	set(store.MemoryScopeUser, "alice", "memory/fact/alice-likes-go", "s_1")
	set(store.MemoryScopeAgent, "curator", "memory/fact/alice-leads-platform", "s_1")
	set(store.MemoryScopeTenant, "", "memory/fact/alice-owns-ledger", "s_2")
	// Someone else's chat, and a row with no provenance at all.
	set(store.MemoryScopeUser, "bob", "memory/fact/bob-likes-rust", "s_9")
	set(store.MemoryScopeUser, "alice", "memory/fact/unattributed", "")

	got, err := s.MemoryListBySourceSessions(ctx, tenant, []string{"s_1", "s_2"}, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	keys := map[string]store.MemoryScope{}
	for _, r := range got {
		keys[r.Key] = r.Scope
	}
	if len(got) != 3 {
		t.Fatalf("want 3 rows across three scopes, got %d: %v", len(got), keys)
	}
	// The point of the whole mechanism: scopes the subject does not own.
	if keys["memory/fact/alice-leads-platform"] != store.MemoryScopeAgent {
		t.Error("a fact about the subject in an AGENT scope was not reached — this is what subject-keyed deletion misses")
	}
	if keys["memory/fact/alice-owns-ledger"] != store.MemoryScopeTenant {
		t.Error("a fact about the subject in the TENANT scope was not reached")
	}
	if _, leaked := keys["memory/fact/bob-likes-rust"]; leaked {
		t.Error("another subject's chat was included — an erasure report must not over-claim")
	}
	if _, leaked := keys["memory/fact/unattributed"]; leaked {
		t.Error("a row with no provenance was included; it cannot be attributed to any chat")
	}

	// An empty request must return NOTHING, never everything. The caller is an
	// erasure report, so a permissive default would attribute the whole store to a
	// subject who happens to have no chats.
	if rows, err := s.MemoryListBySourceSessions(ctx, tenant, nil, 0); err != nil || len(rows) != 0 {
		t.Errorf("empty sessionIDs must match nothing, got %d rows (err %v)", len(rows), err)
	}
	// Tenant isolation: another tenant's identical session id must not match.
	if rows, _ := s.MemoryListBySourceSessions(ctx, "other-tenant", []string{"s_1", "s_2"}, 0); len(rows) != 0 {
		t.Errorf("cross-tenant leak: %d rows", len(rows))
	}
	// And the source chat is reported, so a caller can say WHICH conversation a
	// fact came from rather than only that it came from one of several.
	for _, r := range got {
		if r.SourceSessionID != "s_1" && r.SourceSessionID != "s_2" {
			t.Errorf("row %s reports source %q, which was not requested", r.Key, r.SourceSessionID)
		}
	}
}

// testInterruptDeleteAllByUser pins the erasure delete: it must remove EVERY
// interrupt for the subject regardless of status, and must not cross a tenant
// boundary while doing it.
//
// The status dimension is the point. The lister's callers care about pending
// work, so it is tempting to reuse their filtering here — but a resolved
// interrupt still holds the question AND the user's free-text answer, which is
// exactly the content an erasure exists to remove. Deleting only the pending
// ones would report success having left the conversation behind.
func testInterruptDeleteAllByUser(t *testing.T, s store.Store) {
	ctx := context.Background()
	const subject = "u_erase_me"

	mk := func(tenant, user, status string) string {
		t.Helper()
		runID := makeRunForInterruptTenant(t, s, tenant, user, "a_erase", "batch")
		id := store.MintInterruptID(time.Now())
		if _, err := s.InterruptCreate(ctx, store.InterruptRow{
			InterruptID: id, RunID: runID, UserID: user,
			Question: "what is your address?", Priority: store.InterruptPriorityNormal,
			CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("seed %s/%s: %v", tenant, user, err)
		}
		if status != "pending" {
			if err := s.InterruptResolve(ctx, id, "12 Elm St", "u_erase_me", nil); err != nil {
				t.Fatalf("resolve %s: %v", id, err)
			}
		}
		return id
	}

	mk("acme", subject, "pending")
	resolved := mk("acme", subject, "resolved") // the one a status filter would miss
	otherTenant := mk("globex", subject, "pending")
	otherUser := mk("acme", "u_keep", "pending")

	n, err := s.InterruptDeleteAllByUser(ctx, subject, "acme")
	if err != nil {
		t.Fatalf("InterruptDeleteAllByUser: %v", err)
	}
	if n != 2 {
		t.Errorf("deleted %d, want 2 (pending AND resolved) — a resolved interrupt still "+
			"holds the question and the user's answer", n)
	}
	if _, err := s.InterruptGet(ctx, resolved); err == nil {
		t.Errorf("the RESOLVED interrupt survived; erasure must not filter by status")
	}

	// Tenant isolation: same subject id, different tenant, untouched.
	if _, err := s.InterruptGet(ctx, otherTenant); err != nil {
		t.Errorf("another tenant's interrupt for the same user id was deleted: %v", err)
	}
	// And another user in the SAME tenant is untouched.
	if _, err := s.InterruptGet(ctx, otherUser); err != nil {
		t.Errorf("another user's interrupt was deleted: %v", err)
	}

	// Idempotent: erasure is re-runnable, and a second pass must be a clean no-op
	// rather than an error an operator has to interpret.
	if n, err := s.InterruptDeleteAllByUser(ctx, subject, "acme"); err != nil || n != 0 {
		t.Errorf("second pass: n=%d err=%v, want 0/nil", n, err)
	}
}

// testMemoryEmbedSearchMixedDimensions pins search behaviour in a scope holding
// rows at MORE THAN ONE dimension — which migration 0017 calls the typical steady
// state ("migrating from text-embedding-3-small to large; not everything
// re-embedded yet").
//
// The dimension pre-check read ONE arbitrary row (LIMIT 1, no ORDER BY) and
// compared it to the query, so this state was broken in both directions. If that
// row matched, the check passed and the <=> operator then met a row of the other
// dimension, aborting the whole statement with a raw `different vector dimensions
// 8 and 4` (SQLSTATE 22000) — recall entirely dead for the scope, reported as a
// driver error rather than the typed refusal. If it did not match, the search was
// refused although searchable rows existed. Which one occurred depended on
// physical row order, so the same call could succeed or fail run to run.
func testMemoryEmbedSearchMixedDimensions(t *testing.T, s store.Store) {
	if !vectorRefusalCheck(t, s) {
		return
	}
	ctx := context.Background()
	const sid = "mixdim"
	seed := func(key string, dim int, vec []float32) {
		t.Helper()
		if err := s.MemorySet(ctx, "", store.MemoryScopeAgent, sid, key, json.RawMessage(`"v"`), 0); err != nil {
			t.Fatalf("MemorySet %s: %v", key, err)
		}
		if err := s.MemoryEmbedSet(ctx, "", store.MemoryScopeAgent, sid, key, store.MemoryEmbedding{
			Provider: "openai", Model: "m", Dimension: dim,
			Vector: vec, EmbedText: key, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("MemoryEmbedSet %s (dim %d): %v", key, dim, err)
		}
	}
	seed("small", 4, floats32(1, 0, 0, 0))
	seed("large", 8, floats32(1, 0, 0, 0, 0, 0, 0, 0))

	// A dim-4 query must return the dim-4 row and SKIP the dim-8 one, rather than
	// failing the statement. Repeated because the old bug was order-dependent: one
	// pass could pass by luck.
	for i := 1; i <= 4; i++ {
		res, err := s.MemoryEmbedSearch(ctx, "", store.MemoryScopeAgent, sid, store.MemorySearchFilter{}, floats32(1, 0, 0, 0), 10)
		if err != nil {
			t.Fatalf("attempt %d: mixed-dimension search failed instead of degrading: %v", i, err)
		}
		if len(res) != 1 {
			t.Fatalf("attempt %d: got %d results, want 1 (only the dim-4 row is comparable)", i, len(res))
		}
		if res[0].Key != "small" {
			t.Errorf("attempt %d: returned %q, want the dim-4 row", i, res[0].Key)
		}
	}

	// And when NO row matches the query's dimension, the typed refusal still fires:
	// returning empty would read as "this scope knows nothing" rather than "this
	// scope needs re-embedding".
	_, err := s.MemoryEmbedSearch(ctx, "", store.MemoryScopeAgent, sid, store.MemorySearchFilter{}, floats32(1, 0), 10)
	if !errors.Is(err, store.ErrDimensionMismatch) {
		t.Errorf("no-matching-dimension search: got %v, want ErrDimensionMismatch", err)
	}
}

// testListTenants pins the derived tenant enumeration.
//
// There is no tenants table — this is a GROUP BY over runs.tenant_id — so the
// contract is about what DERIVATION means: a tenant appears once it has run
// something, its user count is DISTINCT subjects rather than rows, and a tenant
// with no activity is absent (an empty result means no activity, not no tenants).
func testListTenants(t *testing.T, s store.Store) {
	ctx := context.Background()
	mk := func(tenant, user string) {
		t.Helper()
		sess, err := s.CreateSession(ctx, tenant, "chat", user)
		if err != nil {
			t.Fatalf("CreateSession %s/%s: %v", tenant, user, err)
		}
		if _, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{
			AgentID: "a_tn", UserID: user, TenantID: tenant,
		}); err != nil {
			t.Fatalf("CreateRun %s/%s: %v", tenant, user, err)
		}
	}
	// acme: two runs for ONE subject + one for another => 2 distinct users, 3 runs.
	mk("tn_acme", "u_a")
	mk("tn_acme", "u_a")
	mk("tn_acme", "u_b")
	mk("tn_globex", "u_c")
	// The shared tenant's runs (open mode) store no tenant; they are listed
	// under "" rather than failing the whole list.
	mk("", "u_d")
	mk("", "u_e")

	rows, err := s.ListTenants(ctx)
	if err != nil {
		t.Fatalf("ListTenants: %v", err)
	}
	got := map[string]store.TenantSummary{}
	for _, r := range rows {
		got[r.TenantID] = r
	}
	acme, ok := got["tn_acme"]
	if !ok {
		t.Fatalf("tn_acme absent from %d tenant(s): %+v", len(rows), rows)
	}
	if acme.UserCount != 2 {
		t.Errorf("tn_acme user_count = %d, want 2 — DISTINCT subjects, not run rows", acme.UserCount)
	}
	if acme.TotalCount != 3 {
		t.Errorf("tn_acme total_count = %d, want 3", acme.TotalCount)
	}
	if g, ok := got["tn_globex"]; !ok || g.UserCount != 1 {
		t.Errorf("tn_globex = %+v, want 1 user", g)
	}
	if shared, ok := got[""]; !ok || shared.UserCount != 2 || shared.TotalCount != 2 {
		t.Errorf("the shared tenant = %+v (present=%v), want 2 users and 2 runs", shared, ok)
	}
	// A tenant with no runs must NOT appear — the enumeration is derived.
	if _, present := got["tn_never_ran"]; present {
		t.Error("a tenant with no runs appeared; the list is derived from runs")
	}
}

// testMemoryEmbedCascadesOnDelete proves the claim RFC BU relies on rather than
// assuming it: deleting an embedded memory row leaves no embedding behind.
//
// memory_embeddings has ON DELETE CASCADE to memory on postgres, and the
// vec-enabled sqlite driver sets _foreign_keys=on in its DSN — so the cascade is
// enforced wherever an embedding can exist. That makes embedding CLEANUP free for
// document chunk bodies: delete_chunk, delete_document, the retention prune and
// the dead-link GC all delete the body, and the vector goes with it.
//
// Free, but untested — and a documented invariant with no test is precisely how
// the scope-key separator rule and the postgres-tier -run filter both drifted in
// this codebase. If this ever fails it is a latent orphan-vector bug, not a
// documentation problem.
func testMemoryEmbedCascadesOnDelete(t *testing.T, s store.Store) {
	if !vectorRefusalCheck(t, s) {
		return
	}
	ctx := context.Background()
	const sid, key = "cascade", "doc.chunk:abc123"
	v, _ := json.Marshal(map[string]string{"body": "prose"})
	if err := s.MemorySet(ctx, "", store.MemoryScopeUser, sid, key, v, 0); err != nil {
		t.Fatalf("MemorySet: %v", err)
	}
	if err := s.MemoryEmbedSet(ctx, "", store.MemoryScopeUser, sid, key, store.MemoryEmbedding{
		Provider: "test", Model: "m", Dimension: 4,
		Vector: floats32(1, 0, 0, 0), EmbedText: "prose", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("MemoryEmbedSet: %v", err)
	}
	// Precondition: the embedding is really there, so a later absence means the
	// cascade fired rather than the write having silently no-opped.
	if _, err := s.MemoryEmbedGet(ctx, "", store.MemoryScopeUser, sid, key); err != nil {
		t.Fatalf("precondition: embedding not readable after set: %v", err)
	}

	if _, err := s.MemoryDelete(ctx, "", store.MemoryScopeUser, sid, key); err != nil {
		t.Fatalf("MemoryDelete: %v", err)
	}
	if _, err := s.MemoryEmbedGet(ctx, "", store.MemoryScopeUser, sid, key); err == nil {
		t.Error("the embedding SURVIVED its memory row — every document body delete " +
			"would leave an orphan vector, searchable and pointing at nothing")
	}

	// And the scope-wide delete path, which is what an erasure uses.
	if err := s.MemorySet(ctx, "", store.MemoryScopeUser, sid, key, v, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.MemoryEmbedSet(ctx, "", store.MemoryScopeUser, sid, key, store.MemoryEmbedding{
		Provider: "test", Model: "m", Dimension: 4,
		Vector: floats32(1, 0, 0, 0), EmbedText: "prose", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MemoryDeleteScope(ctx, "", store.MemoryScopeUser, sid); err != nil {
		t.Fatalf("MemoryDeleteScope: %v", err)
	}
	if _, err := s.MemoryEmbedGet(ctx, "", store.MemoryScopeUser, sid, key); err == nil {
		t.Error("the embedding survived a scope-wide delete — an erasure would leave " +
			"the subject's vectors behind")
	}
}

// testMemoryEmbedListMissing pins the backfill candidate query (RFC BU phase 2).
//
// MemoryEmbedListByModel cannot serve a backfill: it starts FROM
// memory_embeddings and INNER JOINs memory, so a row with NO embedding is
// invisible to it. This is the inverse direction, and the test asserts the three
// properties the backfill depends on: it finds unembedded rows, it EXCLUDES
// already-embedded ones (which is what makes re-running safe), and the prefix
// targets document bodies without touching a scope's ordinary key/value rows an
// operator may have deliberately left unembedded.
// testMemorySearchFilterExcludesPrefix pins RFC BW's core mechanism ON THE REAL
// TIERS: the exclusion has to be in the SQL, because the caller cannot fix this
// afterwards.
//
// The in-process backend caps its candidate pool at 51 rows. On a scope holding ~2,900
// document chunks and ~42 facts — the measured reference deployment — a pool drawn
// before filtering may contain almost no facts, so a caller asking for ten would get
// two. That is why this is a store contract and not a backend unit test: the LIMIT has
// to apply AFTER the predicate.
// testMemoryEmbedDelete pins the operation that had no equivalent: un-indexing a row
// without deleting it.
//
// The row must SURVIVE. That is the whole distinction from a cascade — a chunk whose
// body is markdown scaffolding is legitimate document structure that simply should not
// be a search result, so removing the document to fix the index would be the wrong
// trade.
func testMemoryEmbedDelete(t *testing.T, s store.Store) {
	if !vectorRefusalCheck(t, s) {
		return
	}
	ctx := context.Background()
	const sid = "embdel"
	v, _ := json.Marshal("a body worth keeping")
	if err := s.MemorySet(ctx, "", store.MemoryScopeUser, sid, "k1", v, 0); err != nil {
		t.Fatalf("MemorySet: %v", err)
	}
	if err := s.MemoryEmbedSet(ctx, "", store.MemoryScopeUser, sid, "k1", store.MemoryEmbedding{
		Provider: "test", Model: "m", Dimension: 4,
		Vector: floats32(1, 0, 0, 0), EmbedText: "k1", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("MemoryEmbedSet: %v", err)
	}
	if _, err := s.MemoryEmbedGet(ctx, "", store.MemoryScopeUser, sid, "k1"); err != nil {
		t.Fatalf("precondition: the embedding should exist: %v", err)
	}

	if err := s.MemoryEmbedDelete(ctx, "", store.MemoryScopeUser, sid, "k1"); err != nil {
		t.Fatalf("MemoryEmbedDelete: %v", err)
	}
	var nf *store.ErrNotFound
	if _, err := s.MemoryEmbedGet(ctx, "", store.MemoryScopeUser, sid, "k1"); !errors.As(err, &nf) {
		t.Errorf("the embedding survived the delete (err=%v)", err)
	}
	// THE ROW SURVIVES — the point of having this at all.
	if got, err := s.MemoryGet(ctx, "", store.MemoryScopeUser, sid, "k1"); err != nil {
		t.Errorf("the base row was removed too: %v — a caller wanting that already has "+
			"MemoryDelete and its cascade", err)
	} else if len(got.Value) == 0 {
		t.Error("the base row came back empty")
	}
	// Searchable no more: the row exists but cannot be retrieved semantically.
	if rows, err := s.MemoryEmbedSearch(ctx, "", store.MemoryScopeUser, sid,
		store.MemorySearchFilter{}, floats32(1, 0, 0, 0), 10); err != nil {
		t.Fatalf("search after delete: %v", err)
	} else {
		for _, r := range rows {
			if r.Key == "k1" {
				t.Error("the purged row is still returned by vector search")
			}
		}
	}

	// IDEMPOTENT: a purge sweep walks rows without knowing which carry an embedding, so
	// deleting an absent one must be a no-op rather than an error it has to special-case.
	if err := s.MemoryEmbedDelete(ctx, "", store.MemoryScopeUser, sid, "k1"); err != nil {
		t.Errorf("second delete errored: %v — a sweep would have to probe first", err)
	}
	if err := s.MemoryEmbedDelete(ctx, "", store.MemoryScopeUser, sid, "never-existed"); err != nil {
		t.Errorf("deleting an unknown key errored: %v", err)
	}
}

func testMemorySearchFilterExcludesPrefix(t *testing.T, s store.Store) {
	if !vectorRefusalCheck(t, s) {
		return
	}
	ctx := context.Background()
	const sid = "bwfilter"
	v, _ := json.Marshal("shared text about the same topic")
	write := func(key string) {
		t.Helper()
		if err := s.MemorySet(ctx, "", store.MemoryScopeUser, sid, key, v, 0); err != nil {
			t.Fatalf("MemorySet %s: %v", key, err)
		}
		if err := s.MemoryEmbedSet(ctx, "", store.MemoryScopeUser, sid, key, store.MemoryEmbedding{
			Provider: "test", Model: "m", Dimension: 4,
			Vector: floats32(1, 0, 0, 0), EmbedText: key, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("MemoryEmbedSet %s: %v", key, err)
		}
	}
	// Identical vectors, so ONLY the filter can decide what comes back — a ranking
	// difference cannot mask a filter that does nothing.
	write("memory/fact/a")
	write("doc.chunk:zzz1")
	write("doc.chunk:zzz2")

	keysOf := func(rows []store.MemorySearchEntry) []string {
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.Key)
		}
		sort.Strings(out)
		return out
	}
	q := floats32(1, 0, 0, 0)

	all, err := s.MemoryEmbedSearch(ctx, "", store.MemoryScopeUser, sid, store.MemorySearchFilter{}, q, 10)
	if err != nil {
		t.Fatalf("unfiltered: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("precondition: unfiltered search returned %v, want all 3", keysOf(all))
	}

	facts, err := s.MemoryEmbedSearch(ctx, "", store.MemoryScopeUser, sid,
		store.MemorySearchFilter{ExcludeKeyPrefix: "doc.chunk:"}, q, 10)
	if err != nil {
		t.Fatalf("excluded: %v", err)
	}
	if !reflect.DeepEqual(keysOf(facts), []string{"memory/fact/a"}) {
		t.Errorf("ExcludeKeyPrefix returned %v, want only the fact — document bodies share "+
			"the memory keyspace, so without this they outrank real facts in recall",
			keysOf(facts))
	}

	docs, err := s.MemoryEmbedSearch(ctx, "", store.MemoryScopeUser, sid,
		store.MemorySearchFilter{KeyPrefix: "doc.chunk:"}, q, 10)
	if err != nil {
		t.Fatalf("prefixed: %v", err)
	}
	if !reflect.DeepEqual(keysOf(docs), []string{"doc.chunk:zzz1", "doc.chunk:zzz2"}) {
		t.Errorf("KeyPrefix returned %v, want both document rows", keysOf(docs))
	}

	// Composition: both set is an AND, and here selects nothing.
	none, err := s.MemoryEmbedSearch(ctx, "", store.MemoryScopeUser, sid,
		store.MemorySearchFilter{KeyPrefix: "doc.chunk:", ExcludeKeyPrefix: "doc.chunk:"}, q, 10)
	if err != nil {
		t.Fatalf("contradictory: %v", err)
	}
	if len(none) != 0 {
		t.Errorf("require AND exclude the same prefix returned %v, want none — the two "+
			"fields must compose as an AND rather than one silently winning", keysOf(none))
	}

	// RFC BW phase 2: the provenance split. `origin` is the discriminator because it is
	// server-stamped (§9 Q1) — keying off the model-supplied `class` would let an agent
	// promote its own note to a fact by labelling it.
	if err := s.MemorySetProvenance(ctx, "", store.MemoryScopeUser, sid, "memory/fact/distilled", v, 0,
		store.MemoryProvenance{Origin: "consolidator", Class: "preference"}); err != nil {
		t.Fatalf("MemorySetProvenance: %v", err)
	}
	if err := s.MemoryEmbedSet(ctx, "", store.MemoryScopeUser, sid, "memory/fact/distilled", store.MemoryEmbedding{
		Provider: "test", Model: "m", Dimension: 4,
		Vector: floats32(1, 0, 0, 0), EmbedText: "distilled", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("MemoryEmbedSet: %v", err)
	}

	onlyFacts, err := s.MemoryEmbedSearch(ctx, "", store.MemoryScopeUser, sid,
		store.MemorySearchFilter{
			ExcludeKeyPrefix: "doc.chunk:",
			Provenance:       store.ProvenanceRequired,
		}, q, 10)
	if err != nil {
		t.Fatalf("facts only: %v", err)
	}
	if !reflect.DeepEqual(keysOf(onlyFacts), []string{"memory/fact/distilled"}) {
		t.Errorf("ProvenanceRequired returned %v, want only the consolidated row", keysOf(onlyFacts))
	}
	// The row must also CARRY its origin, or a result cannot be labelled `fact` and the
	// selector and the label would disagree.
	for _, r := range onlyFacts {
		if r.Origin == "" {
			t.Errorf("%s came back with no Origin — the label `kind` is derived from it, so "+
				"without it a caller cannot tell a distilled fact from a note", r.Key)
		}
	}

	onlyNotes, err := s.MemoryEmbedSearch(ctx, "", store.MemoryScopeUser, sid,
		store.MemorySearchFilter{
			ExcludeKeyPrefix: "doc.chunk:",
			Provenance:       store.ProvenanceAbsent,
		}, q, 10)
	if err != nil {
		t.Fatalf("notes only: %v", err)
	}
	if !reflect.DeepEqual(keysOf(onlyNotes), []string{"memory/fact/a"}) {
		t.Errorf("ProvenanceAbsent returned %v, want only the un-stamped row — a LEGACY row "+
			"predating the origin column must count as a note rather than vanishing from "+
			"both halves of the split", keysOf(onlyNotes))
	}

	// The LEXICAL leg must apply the same exclusion: the backend fuses both by RRF, so
	// a document row admitted by either one still reaches the caller.
	if s.SupportsFullText() {
		lex, err := s.MemoryFullTextSearch(ctx, "", store.MemoryScopeUser, sid,
			store.MemorySearchFilter{ExcludeKeyPrefix: "doc.chunk:"}, "shared topic", 10)
		if err != nil {
			t.Fatalf("fulltext excluded: %v", err)
		}
		for _, r := range lex {
			if strings.HasPrefix(r.Key, "doc.chunk:") {
				t.Errorf("the full-text leg ignored ExcludeKeyPrefix and returned %s — RRF "+
					"fuses both legs, so filtering only the vector leg filters nothing", r.Key)
			}
		}
	}

	// ExcludeDocumentPrefix drops the document CLASS rather than the namespace, which
	// is what "everything except prose" has to mean once facts are homed in chunks.
	// The distinguishing row is a chunk body WITH provenance: excluding the namespace
	// would drop it, and this must keep it.
	if err := s.MemorySetProvenance(ctx, "", store.MemoryScopeUser, sid, "doc.chunk:factbody", v, 0,
		store.MemoryProvenance{Origin: "consolidator"}); err != nil {
		t.Fatalf("MemorySetProvenance chunk-homed fact: %v", err)
	}
	if err := s.MemoryEmbedSet(ctx, "", store.MemoryScopeUser, sid, "doc.chunk:factbody", store.MemoryEmbedding{
		Provider: "test", Model: "m", Dimension: 4,
		Vector: floats32(1, 0, 0, 0), EmbedText: "distilled", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("MemoryEmbedSet chunk-homed fact: %v", err)
	}

	notProse, err := s.MemoryEmbedSearch(ctx, "", store.MemoryScopeUser, sid,
		store.MemorySearchFilter{ExcludeDocumentPrefix: "doc.chunk:"}, q, 10)
	if err != nil {
		t.Fatalf("exclude document class: %v", err)
	}
	var sawFactBody, sawProse bool
	for _, r := range notProse {
		if r.Key == "doc.chunk:factbody" {
			sawFactBody = true
		}
		if strings.HasPrefix(r.Key, "doc.chunk:") && r.Origin == "" {
			sawProse = true
		}
	}
	if !sawFactBody {
		t.Errorf("ExcludeDocumentPrefix dropped a chunk body that HAS provenance (%v) — it "+
			"must exclude the class, not the namespace, or a collapsed fact becomes "+
			"unreachable by the recall default", keysOf(notProse))
	}
	if sawProse {
		t.Errorf("ExcludeDocumentPrefix returned un-stamped chunk prose (%v) — the whole "+
			"point of the field is that prose stays out", keysOf(notProse))
	}

	// Same on the lexical leg, for the RRF reason above.
	if s.SupportsFullText() {
		lex, err := s.MemoryFullTextSearch(ctx, "", store.MemoryScopeUser, sid,
			store.MemorySearchFilter{ExcludeDocumentPrefix: "doc.chunk:"}, "distilled", 10)
		if err != nil {
			t.Fatalf("fulltext exclude document class: %v", err)
		}
		for _, r := range lex {
			if strings.HasPrefix(r.Key, "doc.chunk:") && r.Origin == "" {
				t.Errorf("the full-text leg ignored ExcludeDocumentPrefix and returned prose %s", r.Key)
			}
		}
	}
}

// testMemorySearchImportOriginIsDocumentClass pins where an IMPORTED chunk body
// falls. Its origin says who wrote it (an import of a file or an email), so the
// column is not empty — but it is document text, not a distilled fact. Every
// predicate that splits facts from prose must put it with the prose: the fact
// selector must not return it, the documents selector must, and the document-class
// exclusion and the id lists must treat it as a document row. Both legs, for the
// RRF reason testMemorySearchFilterExcludesPrefix gives.
func testMemorySearchImportOriginIsDocumentClass(t *testing.T, s store.Store) {
	if !vectorRefusalCheck(t, s) {
		return
	}
	ctx := context.Background()
	const sid = "importclass"
	v, _ := json.Marshal("imported minutes of the board meeting")
	write := func(key, origin string) {
		t.Helper()
		if err := s.MemorySetProvenance(ctx, "", store.MemoryScopeUser, sid, key, v, 0,
			store.MemoryProvenance{Origin: origin}); err != nil {
			t.Fatalf("MemorySetProvenance %s: %v", key, err)
		}
		if err := s.MemoryEmbedSet(ctx, "", store.MemoryScopeUser, sid, key, store.MemoryEmbedding{
			Provider: "test", Model: "m", Dimension: 4,
			Vector: floats32(1, 0, 0, 0), EmbedText: "imported minutes", CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("MemoryEmbedSet %s: %v", key, err)
		}
	}
	write("doc.chunk:imp1", store.OriginImport)
	write("doc.chunk:prose1", "")
	write("doc.chunk:fact1", "consolidator")
	write("memory/note", "")

	keysOf := func(rows []store.MemorySearchEntry) []string {
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.Key)
		}
		sort.Strings(out)
		return out
	}
	q := floats32(1, 0, 0, 0)
	search := func(name string, f store.MemorySearchFilter) []string {
		t.Helper()
		rows, err := s.MemoryEmbedSearch(ctx, "", store.MemoryScopeUser, sid, f, q, 10)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return keysOf(rows)
	}

	if got := search("facts", store.MemorySearchFilter{Provenance: store.ProvenanceRequired}); !reflect.DeepEqual(got, []string{"doc.chunk:fact1"}) {
		t.Errorf("ProvenanceRequired returned %v, want only the distilled fact — an imported body is not a fact", got)
	}
	if got := search("documents", store.MemorySearchFilter{KeyPrefix: "doc.chunk:", Provenance: store.ProvenanceAbsent}); !reflect.DeepEqual(got, []string{"doc.chunk:imp1", "doc.chunk:prose1"}) {
		t.Errorf("the documents selector returned %v, want the imported body beside the prose", got)
	}
	if got := search("not prose", store.MemorySearchFilter{ExcludeDocumentPrefix: "doc.chunk:"}); !reflect.DeepEqual(got, []string{"doc.chunk:fact1", "memory/note"}) {
		t.Errorf("ExcludeDocumentPrefix returned %v, want the imported body excluded with the prose", got)
	}
	// The id lists hold every DOCUMENT row to them; an imported body is one, so a
	// list that does not name it drops it, as it drops unlisted prose.
	if got := search("ids", store.MemorySearchFilter{IDs: []string{"prose1"}, IDsPrefixes: []string{"doc.chunk:"}}); !reflect.DeepEqual(got, []string{"doc.chunk:fact1", "doc.chunk:prose1", "memory/note"}) {
		t.Errorf("IDs with IDsPrefixes returned %v, want the unlisted imported body held to the list", got)
	}
	if got := search("exclude ids", store.MemorySearchFilter{ExcludeIDs: []string{"imp1"}, IDsPrefixes: []string{"doc.chunk:"}}); slices.Contains(got, "doc.chunk:imp1") {
		t.Errorf("ExcludeIDs with IDsPrefixes returned %v, want the excluded imported body gone", got)
	}

	if s.SupportsFullText() {
		for _, tc := range []struct {
			name string
			f    store.MemorySearchFilter
		}{
			{"fulltext facts", store.MemorySearchFilter{Provenance: store.ProvenanceRequired}},
			{"fulltext not prose", store.MemorySearchFilter{ExcludeDocumentPrefix: "doc.chunk:"}},
		} {
			rows, err := s.MemoryFullTextSearch(ctx, "", store.MemoryScopeUser, sid, tc.f, "imported minutes", 10)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if got := keysOf(rows); slices.Contains(got, "doc.chunk:imp1") {
				t.Errorf("%s returned the imported body (%v)", tc.name, got)
			}
		}
	}
}

func testMemoryEmbedListMissing(t *testing.T, s store.Store) {
	if !vectorRefusalCheck(t, s) {
		return
	}
	ctx := context.Background()
	const sid = "backfill"
	v, _ := json.Marshal("prose")
	set := func(key string, embed bool) {
		t.Helper()
		if err := s.MemorySet(ctx, "", store.MemoryScopeUser, sid, key, v, 0); err != nil {
			t.Fatalf("MemorySet %s: %v", key, err)
		}
		if !embed {
			return
		}
		if err := s.MemoryEmbedSet(ctx, "", store.MemoryScopeUser, sid, key, store.MemoryEmbedding{
			Provider: "test", Model: "m", Dimension: 4,
			Vector: floats32(1, 0, 0, 0), EmbedText: key, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("MemoryEmbedSet %s: %v", key, err)
		}
	}
	set("doc.chunk:a", false)   // needs backfill
	set("doc.chunk:b", false)   // needs backfill
	set("doc.chunk:c", true)    // already embedded
	set("memory/fact/x", false) // an ordinary row — must NOT be swept by a prefixed run

	keysOf := func(rows []store.MemoryEntry) []string {
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.Key)
		}
		sort.Strings(out)
		return out
	}

	got, err := s.MemoryEmbedListMissing(ctx, "", store.MemoryScopeUser, sid, "doc.chunk:", "", 100)
	if err != nil {
		t.Fatalf("MemoryEmbedListMissing: %v", err)
	}
	want := []string{"doc.chunk:a", "doc.chunk:b"}
	if !reflect.DeepEqual(keysOf(got), want) {
		t.Errorf("prefixed candidates = %v, want %v (c is embedded; the fact row is "+
			"outside the prefix)", keysOf(got), want)
	}

	// Embedding one candidate must REMOVE it from the set — this is the whole
	// resumability story: no cursor, the candidate set shrinks as work completes,
	// so a sweep that dies mid-way resumes by simply asking again.
	set("doc.chunk:a", true)
	got2, err := s.MemoryEmbedListMissing(ctx, "", store.MemoryScopeUser, sid, "doc.chunk:", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(keysOf(got2), []string{"doc.chunk:b"}) {
		t.Errorf("after embedding one, candidates = %v, want just doc.chunk:b — an "+
			"embedded row that stays a candidate would be re-embedded forever", keysOf(got2))
	}

	// No prefix sweeps the whole scope, including the ordinary row.
	all, err := s.MemoryEmbedListMissing(ctx, "", store.MemoryScopeUser, sid, "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(keysOf(all), []string{"doc.chunk:b", "memory/fact/x"}) {
		t.Errorf("unprefixed candidates = %v, want both remaining rows", keysOf(all))
	}

	// The afterKey CURSOR is what lets a sweep step past a row it cannot embed.
	// Without it, an unembeddable row (no body text) stays at the front of the key
	// order, accumulates, and eventually fills the whole limit window — the sweep then
	// makes no progress with rows still unembedded. Observed live before the cursor
	// existed: throughput decayed 189/179/169/160/147 per 200-row window.
	//
	// Uses a FRESH key rather than un-embedding an existing one: set(key, false) only
	// writes the row and returns, so it does not remove an embedding already there.
	set("doc.chunk:d", false)
	pre, err := s.MemoryEmbedListMissing(ctx, "", store.MemoryScopeUser, sid, "doc.chunk:", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(keysOf(pre), []string{"doc.chunk:b", "doc.chunk:d"}) {
		t.Fatalf("cursor precondition: candidates = %v, want b and d", keysOf(pre))
	}
	after, err := s.MemoryEmbedListMissing(ctx, "", store.MemoryScopeUser, sid, "doc.chunk:", "doc.chunk:b", 100)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(keysOf(after), []string{"doc.chunk:d"}) {
		t.Errorf("afterKey=doc.chunk:b returned %v, want just doc.chunk:d — the cursor is "+
			"EXCLUSIVE, so a caller that skipped a row can advance past it", keysOf(after))
	}
	// Past the end is empty, not an error: that is how a caller detects exhaustion.
	if past, err := s.MemoryEmbedListMissing(ctx, "", store.MemoryScopeUser, sid, "doc.chunk:", "doc.chunk:z", 100); err != nil {
		t.Fatal(err)
	} else if len(past) != 0 {
		t.Errorf("afterKey past the last row returned %v, want empty", keysOf(past))
	}
	// A limit ABOVE the backend cap must clamp, never fall back to a smaller default:
	// a caller widening the window to escape starvation must not get LESS than it
	// would have at the cap.
	if wide, err := s.MemoryEmbedListMissing(ctx, "", store.MemoryScopeUser, sid, "doc.chunk:", "", 5000); err != nil {
		t.Fatal(err)
	} else if len(wide) != 2 {
		t.Errorf("limit=5000 returned %d rows, want 2 — a limit over the cap must clamp "+
			"to the cap, not fall back to the default page size", len(wide))
	}
}

// testMemoryCursorReleaseByOwner: a run that dies without releasing its own lease
// must not strand the target for the rest of the TTL.
//
// The consolidation pass releases its lease in a `finally`, which covers every
// path its code can take — and none of the paths where the RUN is killed out from
// under it. Freeing by owner alone is what the terminal-run hook can do, because
// a dead run cannot say which target it had leased.
func testMemoryCursorReleaseByOwner(t *testing.T, s store.Store) {
	ctx := context.Background()
	now := time.Now().UTC()

	// One owner, TWO targets, plus a third target held by somebody else — so this
	// asserts both halves: everything the owner holds is freed, and nothing that
	// belongs to another owner is touched.
	for _, scopeID := range []string{"rbo-one", "rbo-two"} {
		if _, ok, err := s.MemoryCursorLease(ctx, "", store.MemoryScopeAgent, scopeID, "run-dead", now, time.Hour); err != nil || !ok {
			t.Fatalf("lease %s: acquired=%v err=%v", scopeID, ok, err)
		}
	}
	if _, ok, err := s.MemoryCursorLease(ctx, "", store.MemoryScopeAgent, "rbo-other", "run-alive", now, time.Hour); err != nil || !ok {
		t.Fatalf("lease rbo-other: acquired=%v err=%v", ok, err)
	}

	freed, err := s.MemoryCursorReleaseByOwner(ctx, "run-dead")
	if err != nil {
		t.Fatalf("MemoryCursorReleaseByOwner: %v", err)
	}
	if freed != 2 {
		t.Errorf("freed = %d, want 2 (both of the dead run's targets)", freed)
	}

	// Both of its targets are now acquirable by a fresh run, WITHOUT waiting out
	// the hour-long TTL. This is the property the fix exists for.
	for _, scopeID := range []string{"rbo-one", "rbo-two"} {
		row, ok, err := s.MemoryCursorLease(ctx, "", store.MemoryScopeAgent, scopeID, "run-next", time.Now().UTC(), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if !ok || row.LeasedBy != "run-next" {
			t.Errorf("%s after release: acquired=%v leasedBy=%q, want true/run-next", scopeID, ok, row.LeasedBy)
		}
	}

	// The other owner's lease survived untouched — releasing by owner must not be
	// a way to steal a live lease.
	if _, ok, err := s.MemoryCursorLease(ctx, "", store.MemoryScopeAgent, "rbo-other", "run-thief", time.Now().UTC(), time.Hour); err != nil {
		t.Fatal(err)
	} else if ok {
		t.Error("another owner's live lease was released too")
	}

	// Idempotent, and an empty owner is a no-op rather than a mass release: '' is
	// what an UNLEASED row stores in leased_by, so a naive WHERE would match all
	// of them.
	if freed, err := s.MemoryCursorReleaseByOwner(ctx, "run-dead"); err != nil || freed != 0 {
		t.Errorf("second release: freed=%d err=%v, want 0/nil", freed, err)
	}
	// For the empty-owner check to mean anything there must BE an unleased row for
	// a naive `WHERE leased_by = ''` to match — otherwise the assertion passes
	// against the unguarded query too. Plant one by leasing and releasing properly.
	if _, ok, err := s.MemoryCursorLease(ctx, "", store.MemoryScopeAgent, "rbo-idle", "run-tidy", time.Now().UTC(), time.Hour); err != nil || !ok {
		t.Fatalf("lease rbo-idle: acquired=%v err=%v", ok, err)
	}
	if err := s.MemoryCursorRelease(ctx, "", store.MemoryScopeAgent, "rbo-idle", "run-tidy"); err != nil {
		t.Fatalf("release rbo-idle: %v", err)
	}
	if freed, err := s.MemoryCursorReleaseByOwner(ctx, ""); err != nil || freed != 0 {
		t.Errorf("empty owner: freed=%d err=%v, want 0/nil — '' is what an UNLEASED row stores, so a naive WHERE matches every one of them", freed, err)
	}
	// And the empty-owner call did not disturb the live lease either.
	if _, ok, err := s.MemoryCursorLease(ctx, "", store.MemoryScopeAgent, "rbo-other", "run-thief2", time.Now().UTC(), time.Hour); err != nil {
		t.Fatal(err)
	} else if ok {
		t.Error("an empty-owner release freed a live lease")
	}
}

// testMemoryListReturnsTemporalColumns — a listing must report the times the row
// actually carries.
//
// WHY THIS IS A CONTRACT TEST AND NOT A BACKEND ONE. Both backends had the same
// defect independently: MemoryList selected key/value/expires/created/updated and
// nothing else, while MemoryEntry carries ObservedAt/ValidAt/InvalidAt. So every
// listed row serialised the ZERO instant regardless of what was stored. Zero is a
// MEANINGFUL value on these columns — "undated is the honest state for most rows"
// — so no caller could distinguish "this row has no observed time" from "the query
// forgot to ask". It went unnoticed through a whole benchmarking session and
// produced four wrong conclusions, including a written-up finding that the
// extractor never populated the fields while Postgres held real timestamps.
//
// The assertion is deliberately on a NON-ZERO round trip plus an undated row in
// the same listing: reading the columns is only half the contract, and a fix that
// mapped NULL onto Unix(0,0) — 1970, a wrong date — would pass a
// non-zero-only test while corrupting every undated row.
func testMemoryListReturnsTemporalColumns(t *testing.T, s store.Store) {
	ctx := context.Background()
	const scopeID = "temporal-list"
	observed := time.Date(2023, 7, 7, 19, 56, 0, 0, time.UTC)
	validAt := time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC)
	invalidAt := time.Date(2023, 8, 1, 0, 0, 0, 0, time.UTC)

	if err := s.MemorySetTimed(ctx, "", store.MemoryScopeUser, scopeID, "memory/fact/dated",
		json.RawMessage(`{"text":"dated"}`), 0, store.MemoryProvenance{},
		store.MemoryTimes{ObservedAt: observed, ValidAt: validAt, InvalidAt: invalidAt}); err != nil {
		t.Fatalf("MemorySetTimed dated: %v", err)
	}
	// An UNDATED row in the same listing — the other half of the contract.
	if err := s.MemorySetTimed(ctx, "", store.MemoryScopeUser, scopeID, "memory/fact/undated",
		json.RawMessage(`{"text":"undated"}`), 0, store.MemoryProvenance{},
		store.MemoryTimes{}); err != nil {
		t.Fatalf("MemorySetTimed undated: %v", err)
	}

	entries, _, err := s.MemoryList(ctx, "", store.MemoryScopeUser, scopeID, "memory/", 100)
	if err != nil {
		t.Fatalf("MemoryList: %v", err)
	}
	got := map[string]store.MemoryEntry{}
	for _, e := range entries {
		got[e.Key] = e
	}
	dated, ok := got["memory/fact/dated"]
	if !ok {
		t.Fatalf("dated row missing from listing (%d entries)", len(entries))
	}
	if !dated.ObservedAt.UTC().Equal(observed) {
		t.Errorf("ObservedAt = %v, want %v — a listing that drops the column reports every "+
			"row as undated, and zero is a meaningful value here so nothing downstream can tell",
			dated.ObservedAt.UTC(), observed)
	}
	if !dated.ValidAt.UTC().Equal(validAt) {
		t.Errorf("ValidAt = %v, want %v", dated.ValidAt.UTC(), validAt)
	}
	if !dated.InvalidAt.UTC().Equal(invalidAt) {
		t.Errorf("InvalidAt = %v, want %v", dated.InvalidAt.UTC(), invalidAt)
	}
	undated, ok := got["memory/fact/undated"]
	if !ok {
		t.Fatalf("undated row missing from listing")
	}
	if !undated.ObservedAt.IsZero() || !undated.ValidAt.IsZero() || !undated.InvalidAt.IsZero() {
		t.Errorf("undated row reports observed=%v valid=%v invalid=%v, want all ZERO — mapping "+
			"NULL onto Unix(0,0) would date every undated row to 1970, which is worse than "+
			"reporting nothing", undated.ObservedAt, undated.ValidAt, undated.InvalidAt)
	}
}

// testMemoryGetReturnsTemporalColumns — the single-key read must report the
// times too.
//
// Same defect class as the listing above, one backend behind: sqlite's
// MemoryGet has always selected the three columns, Postgres' never did. A
// pure backend divergence, so the same key read through the two tiers
// answered differently — and the Postgres answer ("undated") is the one that
// looks plausible, because most rows genuinely are.
//
// Asserted the same way for the same reason: a non-zero round trip AND an
// undated row, so a NULL-to-Unix(0,0) mapping cannot pass.
func testMemoryGetReturnsTemporalColumns(t *testing.T, s store.Store) {
	ctx := context.Background()
	const scopeID = "temporal-get"
	observed := time.Date(2023, 7, 7, 19, 56, 0, 0, time.UTC)
	validAt := time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC)
	invalidAt := time.Date(2023, 8, 1, 0, 0, 0, 0, time.UTC)

	if err := s.MemorySetTimed(ctx, "", store.MemoryScopeUser, scopeID, "memory/fact/dated",
		json.RawMessage(`{"text":"dated"}`), 0, store.MemoryProvenance{},
		store.MemoryTimes{ObservedAt: observed, ValidAt: validAt, InvalidAt: invalidAt}); err != nil {
		t.Fatalf("MemorySetTimed dated: %v", err)
	}
	if err := s.MemorySetTimed(ctx, "", store.MemoryScopeUser, scopeID, "memory/fact/undated",
		json.RawMessage(`{"text":"undated"}`), 0, store.MemoryProvenance{},
		store.MemoryTimes{}); err != nil {
		t.Fatalf("MemorySetTimed undated: %v", err)
	}

	dated, err := s.MemoryGet(ctx, "", store.MemoryScopeUser, scopeID, "memory/fact/dated")
	if err != nil {
		t.Fatalf("MemoryGet dated: %v", err)
	}
	if !dated.ObservedAt.UTC().Equal(observed) {
		t.Errorf("ObservedAt = %v, want %v — a point read that drops the column reports the "+
			"row as undated, and zero is a meaningful value here so nothing downstream can tell",
			dated.ObservedAt.UTC(), observed)
	}
	if !dated.ValidAt.UTC().Equal(validAt) {
		t.Errorf("ValidAt = %v, want %v", dated.ValidAt.UTC(), validAt)
	}
	if !dated.InvalidAt.UTC().Equal(invalidAt) {
		t.Errorf("InvalidAt = %v, want %v", dated.InvalidAt.UTC(), invalidAt)
	}

	undated, err := s.MemoryGet(ctx, "", store.MemoryScopeUser, scopeID, "memory/fact/undated")
	if err != nil {
		t.Fatalf("MemoryGet undated: %v", err)
	}
	if !undated.ObservedAt.IsZero() || !undated.ValidAt.IsZero() || !undated.InvalidAt.IsZero() {
		t.Errorf("undated row reports observed=%v valid=%v invalid=%v, want all ZERO — mapping "+
			"NULL onto Unix(0,0) would date every undated row to 1970, which is worse than "+
			"reporting nothing", undated.ObservedAt, undated.ValidAt, undated.InvalidAt)
	}
}

// testSnapshotMemoryTemporalRoundTrip — a snapshot capture-then-restore must
// preserve the times a row carries.
//
// WHY THIS ONE MATTERS MORE THAN THE READ PROJECTIONS. The misreporting bug in
// MemoryList/MemoryGet was recoverable: the columns were still in the table, so
// fixing the query recovered the truth. Here BOTH legs dropped them —
// SnapshotReadMemory did not select them and SnapshotRestoreMemory did not
// insert them — so a snapshot silently undated the whole corpus and a restore
// from that archive could not recover what was never written. Permanent loss,
// and invisible, because "undated" is the plausible state for most rows.
//
// Exercises both legs in one test: read the seeded rows out through the capture
// projection, then restore them under a FRESH scope_id (the restore is
// idempotent on the PK, so restoring onto the seeds would no-op and prove
// nothing) and read them back. An undated row rides along throughout: a fix
// that wrote the zero instant instead of NULL would date every undated row to
// year 1 (or 1970 on the nanosecond tiers) and still pass a dated-only test.
func testSnapshotMemoryTemporalRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	const srcScopeID = "snap-temporal-src"
	const dstScopeID = "snap-temporal-dst"
	observed := time.Date(2023, 7, 7, 19, 56, 0, 0, time.UTC)
	validAt := time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC)
	invalidAt := time.Date(2023, 8, 1, 0, 0, 0, 0, time.UTC)

	if err := s.MemorySetTimed(ctx, "", store.MemoryScopeUser, srcScopeID, "dated",
		json.RawMessage(`{"text":"dated"}`), 0, store.MemoryProvenance{},
		store.MemoryTimes{ObservedAt: observed, ValidAt: validAt, InvalidAt: invalidAt}); err != nil {
		t.Fatalf("MemorySetTimed dated: %v", err)
	}
	if err := s.MemorySetTimed(ctx, "", store.MemoryScopeUser, srcScopeID, "undated",
		json.RawMessage(`{"text":"undated"}`), 0, store.MemoryProvenance{},
		store.MemoryTimes{}); err != nil {
		t.Fatalf("MemorySetTimed undated: %v", err)
	}

	// --- capture leg ---
	rows, err := s.SnapshotReadMemory(ctx)
	if err != nil {
		t.Fatalf("SnapshotReadMemory: %v", err)
	}
	captured := map[string]store.MemorySnapshotEntry{}
	for _, r := range rows {
		if r.ScopeID == srcScopeID {
			captured[r.Key] = r
		}
	}
	dated, ok := captured["dated"]
	if !ok {
		t.Fatalf("dated row missing from capture (%d rows total)", len(rows))
	}
	if !dated.ObservedAt.UTC().Equal(observed) {
		t.Errorf("captured ObservedAt = %v, want %v — a capture that drops the column writes "+
			"an archive in which every fact is undated, and a restore cannot recover what was "+
			"never written", dated.ObservedAt.UTC(), observed)
	}
	if !dated.ValidAt.UTC().Equal(validAt) {
		t.Errorf("captured ValidAt = %v, want %v", dated.ValidAt.UTC(), validAt)
	}
	if !dated.InvalidAt.UTC().Equal(invalidAt) {
		t.Errorf("captured InvalidAt = %v, want %v", dated.InvalidAt.UTC(), invalidAt)
	}
	capturedUndated, ok := captured["undated"]
	if !ok {
		t.Fatalf("undated row missing from capture")
	}
	if !capturedUndated.ObservedAt.IsZero() || !capturedUndated.ValidAt.IsZero() || !capturedUndated.InvalidAt.IsZero() {
		t.Errorf("captured undated row reports observed=%v valid=%v invalid=%v, want all ZERO",
			capturedUndated.ObservedAt, capturedUndated.ValidAt, capturedUndated.InvalidAt)
	}

	// --- restore leg, into a fresh scope so the PK conflict cannot mask it ---
	for _, key := range []string{"dated", "undated"} {
		e := captured[key]
		e.ScopeID = dstScopeID
		inserted, err := s.SnapshotRestoreMemory(ctx, e)
		if err != nil {
			t.Fatalf("SnapshotRestoreMemory %s: %v", key, err)
		}
		if !inserted {
			t.Fatalf("SnapshotRestoreMemory %s reported no insert into a fresh scope", key)
		}
	}

	restored, err := s.MemoryGet(ctx, "", store.MemoryScopeUser, dstScopeID, "dated")
	if err != nil {
		t.Fatalf("MemoryGet restored dated: %v", err)
	}
	if !restored.ObservedAt.UTC().Equal(observed) {
		t.Errorf("restored ObservedAt = %v, want %v — the restore INSERT dropped the column, "+
			"so the archive's dates died at the write leg", restored.ObservedAt.UTC(), observed)
	}
	if !restored.ValidAt.UTC().Equal(validAt) {
		t.Errorf("restored ValidAt = %v, want %v", restored.ValidAt.UTC(), validAt)
	}
	if !restored.InvalidAt.UTC().Equal(invalidAt) {
		t.Errorf("restored InvalidAt = %v, want %v", restored.InvalidAt.UTC(), invalidAt)
	}

	restoredUndated, err := s.MemoryGet(ctx, "", store.MemoryScopeUser, dstScopeID, "undated")
	if err != nil {
		t.Fatalf("MemoryGet restored undated: %v", err)
	}
	if !restoredUndated.ObservedAt.IsZero() || !restoredUndated.ValidAt.IsZero() || !restoredUndated.InvalidAt.IsZero() {
		t.Errorf("restored undated row reports observed=%v valid=%v invalid=%v, want all ZERO — "+
			"binding the zero instant instead of NULL dates every undated row to year 1",
			restoredUndated.ObservedAt, restoredUndated.ValidAt, restoredUndated.InvalidAt)
	}
}

// testTeamDefOperatorAuthoredRoundTrip pins the authorship flag at the STORE
// contract, so both tiers must carry it rather than one.
//
// It is a column that is easy to add to a CREATE TABLE and forget in a scanner
// or an insert: the write succeeds, the read returns the zero value, and the
// only visible symptom is a team whose node prompts quietly stop resolving
// their bindings. Asserting both values matters — always-false passes a test
// that only checks the operator case from the wrong direction.
func testTeamDefOperatorAuthoredRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, tc := range []struct {
		id   string
		want bool
	}{{"toa-op", true}, {"toa-ag", false}} {
		row := mkTeamDef(tc.id, "toa-"+tc.id, "")
		row.OperatorAuthored = tc.want
		created, err := s.TeamDefCreate(ctx, row)
		if err != nil {
			t.Fatalf("create %s: %v", tc.id, err)
		}
		got, err := s.TeamDefGet(ctx, created.DefID)
		if err != nil {
			t.Fatalf("get %s: %v", tc.id, err)
		}
		if got.OperatorAuthored != tc.want {
			t.Errorf("%s: operator_authored = %v, want %v", tc.id, got.OperatorAuthored, tc.want)
		}
		// Through the LIST scanner too — a separate scan site, and the one a
		// single-read test leaves uncovered.
		rows, err := s.TeamDefListByName(ctx, row.Name)
		if err != nil || len(rows) == 0 {
			t.Fatalf("list %s: %v (%d rows)", tc.id, err, len(rows))
		}
		if rows[0].OperatorAuthored != tc.want {
			t.Errorf("%s via list: operator_authored = %v, want %v", tc.id, rows[0].OperatorAuthored, tc.want)
		}
	}
}

// testAgentDefOperatorAuthoredRoundTrip is the same contract on the agent
// plane. It existed only as a sqlite-specific upgrade test, so the Postgres
// tier had no assertion that its scanner reads the column at all.
func testAgentDefOperatorAuthoredRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, tc := range []struct {
		id   string
		want bool
	}{{"aoa-op", true}, {"aoa-ag", false}} {
		row := mkDef(tc.id, "aoa-"+tc.id, "")
		row.OperatorAuthored = tc.want
		created, err := s.AgentDefCreate(ctx, row)
		if err != nil {
			t.Fatalf("create %s: %v", tc.id, err)
		}
		got, err := s.AgentDefGet(ctx, created.DefID)
		if err != nil {
			t.Fatalf("get %s: %v", tc.id, err)
		}
		if got.OperatorAuthored != tc.want {
			t.Errorf("%s: operator_authored = %v, want %v", tc.id, got.OperatorAuthored, tc.want)
		}
		rows, err := s.AgentDefListByName(ctx, row.Name)
		if err != nil || len(rows) == 0 {
			t.Fatalf("list %s: %v (%d rows)", tc.id, err, len(rows))
		}
		if rows[0].OperatorAuthored != tc.want {
			t.Errorf("%s via list: operator_authored = %v, want %v", tc.id, rows[0].OperatorAuthored, tc.want)
		}
	}
}

// testFinishRunPersistsResult pins RFC DI's runs.result: written by FinishRun in
// the same statement as the terminal status, read back by every run read, and
// absent (not an empty object) when the finish had nothing to report.
func testFinishRunPersistsResult(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")

	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_result", UserID: "u"})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if got, _ := s.GetRun(ctx, run.ID); len(got.Result) != 0 {
		t.Errorf("a running run already has a result %q", got.Result)
	}

	result := json.RawMessage(`{"stop_reason":"end_turn","final_text":"the answer","state":{"k":1}}`)
	if err := s.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{Model: "m", Result: result}, ""); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	var want map[string]any
	if err := json.Unmarshal(result, &want); err != nil {
		t.Fatal(err)
	}
	// Every read path the run can come back through, not only GetRun: a
	// scanner that forgot the column in one SELECT list reads back nil there.
	byID, _ := s.GetRun(ctx, run.ID)
	byAgent, _ := s.GetRunByAgentID(ctx, "a_result")
	listed, _ := s.ListActiveRunsByUser(ctx, "", "u", store.RunCompleted)
	reads := map[string]store.Run{"GetRun": byID, "GetRunByAgentID": byAgent}
	for _, r := range listed {
		if r.ID == run.ID {
			reads["ListActiveRunsByUser"] = r
		}
	}
	if len(reads) != 3 {
		t.Fatalf("the finished run was not listed by ListActiveRunsByUser(completed)")
	}
	for name, r := range reads {
		var have map[string]any
		if err := json.Unmarshal(r.Result, &have); err != nil {
			t.Errorf("%s: result is not valid JSON (%q): %v", name, r.Result, err)
			continue
		}
		// Semantic compare: Postgres JSONB may reorder keys.
		if !reflect.DeepEqual(want, have) {
			t.Errorf("%s: result = %#v, want %#v", name, have, want)
		}
	}

	// A finish with nothing to report writes NULL, and a second FinishRun on a
	// terminal run changes nothing (the status guard), result included.
	bare, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_result_none"})
	if err := s.FinishRun(ctx, bare.ID, store.RunFailed, "", store.Usage{}, "owner gone"); err != nil {
		t.Fatalf("FinishRun(no result): %v", err)
	}
	if got, _ := s.GetRun(ctx, bare.ID); len(got.Result) != 0 {
		t.Errorf("a finish with no result read back %q, want absent", got.Result)
	}
	if err := s.FinishRun(ctx, run.ID, store.RunFailed, "", store.Usage{Result: json.RawMessage(`{"final_text":"late"}`)}, "late"); err != nil {
		t.Fatalf("second FinishRun: %v", err)
	}
	if got, _ := s.GetRun(ctx, run.ID); !strings.Contains(string(got.Result), "the answer") {
		t.Errorf("a second FinishRun overwrote a terminal run's result: %q", got.Result)
	}
}

// ---- HookDef contract tests ----
//
// Mirror of the TeamDef tests. HookDef adds two tenant-scoped surfaces TeamDef
// does not have — GetByNameVersion and a Delete whose scope is asserted with a
// same-named bystander in ANOTHER tenant — so those tests always seed both
// tenants: a single-tenant fixture passes with the tenant filter deleted.

func mkHookDef(id, tenant, name, parent string) store.HookDefRow {
	return store.HookDefRow{
		DefID:       id,
		TenantID:    tenant,
		Name:        name,
		ParentDefID: parent,
		Definition:  json.RawMessage(`{"event":"PreToolUse","match":{"tool":"Bash"},"body":{"code":"return {decision:'allow'}"}}`),
		Description: "test hook",
	}
}

func testHookDefCreateAssignsPerTenantVersions(t *testing.T, s store.Store) {
	ctx := context.Background()
	v1row := mkHookDef("hd-1", "tenant-a", "guard", "")
	v1row.CreatedByAgentID = "agent-x"
	v1row.CreatedByRunID = "run-x"
	v1row.ContentSHA256 = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	v1, err := s.HookDefCreate(ctx, v1row)
	if err != nil {
		t.Fatalf("create v1: %v", err)
	}
	if v1.Version != 1 {
		t.Errorf("first version = %d, want 1", v1.Version)
	}
	v2, err := s.HookDefCreate(ctx, mkHookDef("hd-2", "tenant-a", "guard", v1.DefID))
	if err != nil {
		t.Fatalf("create v2: %v", err)
	}
	if v2.Version != 2 {
		t.Errorf("second version = %d, want 2", v2.Version)
	}
	// Versions are allocated per tenant: another tenant's first "guard" is v1.
	other, err := s.HookDefCreate(ctx, mkHookDef("hd-b1", "tenant-b", "guard", ""))
	if err != nil {
		t.Fatalf("create tenant-b v1: %v", err)
	}
	if other.Version != 1 {
		t.Errorf("tenant-b first version = %d, want 1 (versions are per tenant)", other.Version)
	}

	got, err := s.HookDefGet(ctx, "hd-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "guard" || got.Version != 1 || got.TenantID != "tenant-a" ||
		got.Description != "test hook" || got.CreatedByAgentID != "agent-x" ||
		got.CreatedByRunID != "run-x" || got.ContentSHA256 != v1row.ContentSHA256 ||
		got.ParentDefID != "" || got.Retired {
		t.Errorf("get round-trip: %+v", got)
	}
	if !jsonEqual(got.Definition, string(v1row.Definition)) {
		t.Errorf("definition round-trip: got %s", got.Definition)
	}
	if got.CreatedAt.IsZero() {
		t.Error("created_at not populated")
	}
	if g2, err := s.HookDefGet(ctx, "hd-2"); err != nil || g2.ParentDefID != v1.DefID {
		t.Errorf("v2 parent: got %q err %v, want %q", g2.ParentDefID, err, v1.DefID)
	}

	var nf *store.ErrNotFound
	if _, err := s.HookDefGet(ctx, "no-such-hook"); !errors.As(err, &nf) {
		t.Errorf("get unknown: got %v, want *ErrNotFound", err)
	}
}

func testHookDefVersionMonotonicUnderContention(t *testing.T, s store.Store) {
	ctx := context.Background()
	const G = 20
	const Per = 5
	var wg sync.WaitGroup
	errs := make(chan error, G*Per)
	for g := 0; g < G; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < Per; i++ {
				if _, err := s.HookDefCreate(ctx, mkHookDef(fmt.Sprintf("hd-race-%d-%d", g, i), "", "hook-race", "")); err != nil {
					errs <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("create error: %v", err)
	}
	rows, err := s.HookDefListByName(ctx, "hook-race")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != G*Per {
		t.Fatalf("got %d versions, want %d", len(rows), G*Per)
	}
	seen := make(map[int]bool, len(rows))
	for _, r := range rows {
		if seen[r.Version] {
			t.Errorf("duplicate version %d", r.Version)
		}
		seen[r.Version] = true
	}
	for v := 1; v <= G*Per; v++ {
		if !seen[v] {
			t.Errorf("missing version %d", v)
		}
	}
}

// testHookDefGetByNameVersionIsTenantScoped: tenant-b must not read tenant-a's
// v1 by (name, version). FAIL-BEFORE: with the tenant_id predicate removed the
// lookup under tenant-b returns tenant-a's row.
func testHookDefGetByNameVersionIsTenantScoped(t *testing.T, s store.Store) {
	ctx := context.Background()
	a, err := s.HookDefCreate(ctx, mkHookDef("hd-nv-a", "tenant-a", "audit", ""))
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.HookDefGetByNameVersion(ctx, "tenant-a", "audit", 1)
	if err != nil {
		t.Fatalf("own-tenant lookup: %v", err)
	}
	if got.DefID != a.DefID {
		t.Errorf("own-tenant lookup = %q, want %q", got.DefID, a.DefID)
	}

	var nf *store.ErrNotFound
	leaked, err := s.HookDefGetByNameVersion(ctx, "tenant-b", "audit", 1)
	if !errors.As(err, &nf) {
		t.Errorf("tenant-b read tenant-a's audit@v1: got def_id=%q err=%v, want *ErrNotFound", leaked.DefID, err)
	}
	if _, err := s.HookDefGetByNameVersion(ctx, "", "audit", 1); !errors.As(err, &nf) {
		t.Errorf("shared tenant read tenant-a's audit@v1: err=%v, want *ErrNotFound", err)
	}

	// Once tenant-b owns its own v1, each tenant resolves to its own row.
	b, err := s.HookDefCreate(ctx, mkHookDef("hd-nv-b", "tenant-b", "audit", ""))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.HookDefGetByNameVersion(ctx, "tenant-b", "audit", 1); err != nil || got.DefID != b.DefID {
		t.Errorf("tenant-b lookup = %q err %v, want %q", got.DefID, err, b.DefID)
	}
	if got, err := s.HookDefGetByNameVersion(ctx, "tenant-a", "audit", 1); err != nil || got.DefID != a.DefID {
		t.Errorf("tenant-a lookup after tenant-b create = %q err %v, want %q", got.DefID, err, a.DefID)
	}
	if _, err := s.HookDefGetByNameVersion(ctx, "tenant-a", "audit", 2); !errors.As(err, &nf) {
		t.Errorf("missing version: err=%v, want *ErrNotFound", err)
	}
}

func testHookDefListByNameNewestFirst(t *testing.T, s store.Store) {
	ctx := context.Background()
	v1, err := s.HookDefCreate(ctx, mkHookDef("hd-l1", "", "lister", ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.HookDefCreate(ctx, mkHookDef("hd-l2", "", "lister", v1.DefID)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HookDefCreate(ctx, mkHookDef("hd-other", "", "other", "")); err != nil {
		t.Fatal(err)
	}
	rows, err := s.HookDefListByName(ctx, "lister")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Version != 2 || rows[1].Version != 1 {
		t.Fatalf("list = %+v, want [v2, v1]", rows)
	}
	if rows[0].DefID != "hd-l2" || !jsonEqual(rows[0].Definition, string(mkHookDef("", "", "", "").Definition)) {
		t.Errorf("list row round-trip: %+v", rows[0])
	}
	if rows, err := s.HookDefListByName(ctx, "absent"); err != nil || len(rows) != 0 {
		t.Errorf("list absent: %d rows err %v, want 0", len(rows), err)
	}
}

func testHookDefListNamesGroupedPerTenant(t *testing.T, s store.Store) {
	ctx := context.Background()
	a1, err := s.HookDefCreate(ctx, mkHookDef("hd-ln-a1", "tenant-a", "shared-name", ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.HookDefCreate(ctx, mkHookDef("hd-ln-a2", "tenant-a", "shared-name", a1.DefID)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HookDefCreate(ctx, mkHookDef("hd-ln-b1", "tenant-b", "shared-name", "")); err != nil {
		t.Fatal(err)
	}
	if err := s.HookDefSetRetired(ctx, a1.DefID, true); err != nil {
		t.Fatal(err)
	}
	if err := s.HookDefSetActive(ctx, "tenant-a", "shared-name", a1.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}

	rows, err := s.HookDefListNames(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byTenant := map[string]store.HookDefNameSummary{}
	for _, r := range rows {
		if r.Name == "shared-name" {
			byTenant[r.TenantID] = r
		}
	}
	if len(byTenant) != 2 {
		t.Fatalf("summaries for shared-name = %d, want one per tenant (2): %+v", len(byTenant), rows)
	}
	a := byTenant["tenant-a"]
	if a.VersionCount != 2 || a.LiveVersionCount != 1 || a.LatestVersion != 2 ||
		a.ActiveDefID != a1.DefID || !a.ActiveRetired || a.LastUpdated.IsZero() {
		t.Errorf("tenant-a summary = %+v, want 2 versions / 1 live / latest 2 / active retired %s", a, a1.DefID)
	}
	b := byTenant["tenant-b"]
	if b.VersionCount != 1 || b.LiveVersionCount != 1 || b.LatestVersion != 1 ||
		b.ActiveDefID != "" || b.ActiveRetired {
		t.Errorf("tenant-b summary = %+v, want 1 version / 1 live / no active", b)
	}
}

func testHookDefActivePointerPerTenant(t *testing.T, s store.Store) {
	ctx := context.Background()
	const name = "promoted"
	a1, err := s.HookDefCreate(ctx, mkHookDef("hd-ap-a1", "tenant-a", name, ""))
	if err != nil {
		t.Fatal(err)
	}
	a2, err := s.HookDefCreate(ctx, mkHookDef("hd-ap-a2", "tenant-a", name, a1.DefID))
	if err != nil {
		t.Fatal(err)
	}
	b1, err := s.HookDefCreate(ctx, mkHookDef("hd-ap-b1", "tenant-b", name, ""))
	if err != nil {
		t.Fatal(err)
	}

	var nf *store.ErrNotFound
	if _, err := s.HookDefGetActive(ctx, "tenant-a", name); !errors.As(err, &nf) {
		t.Errorf("no pointer yet: err=%v, want *ErrNotFound", err)
	}
	// Re-pointing is an idempotent UPSERT.
	for _, id := range []string{a1.DefID, a2.DefID, a1.DefID} {
		if err := s.HookDefSetActive(ctx, "tenant-a", name, id, "agent-p", store.DefPromoter{}); err != nil {
			t.Fatalf("set active %s: %v", id, err)
		}
	}
	got, err := s.HookDefGetActive(ctx, "tenant-a", name)
	if err != nil {
		t.Fatal(err)
	}
	if got.DefID != a1.DefID {
		t.Errorf("active = %s, want %s", got.DefID, a1.DefID)
	}
	// tenant-a's pointer is invisible to tenant-b until tenant-b sets its own.
	if _, err := s.HookDefGetActive(ctx, "tenant-b", name); !errors.As(err, &nf) {
		t.Errorf("tenant-b sees tenant-a's pointer: err=%v, want *ErrNotFound", err)
	}
	// A def is only promotable within its own tenant, and under its own name.
	if err := s.HookDefSetActive(ctx, "tenant-b", name, a2.DefID, "", store.DefPromoter{}); err == nil {
		t.Error("cross-tenant promote (tenant-a's def under tenant-b) unexpectedly succeeded")
	}
	if err := s.HookDefSetActive(ctx, "tenant-a", "some-other-name", a2.DefID, "", store.DefPromoter{}); err == nil {
		t.Error("promote under a different name unexpectedly succeeded")
	}
	if err := s.HookDefSetActive(ctx, "tenant-a", name, "no-such-def", "", store.DefPromoter{}); !errors.As(err, &nf) {
		t.Errorf("promote unknown def: err=%v, want *ErrNotFound", err)
	}
	if err := s.HookDefSetActive(ctx, "tenant-b", name, b1.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.HookDefGetActive(ctx, "tenant-b", name); err != nil || got.DefID != b1.DefID {
		t.Errorf("tenant-b active = %q err %v, want %q", got.DefID, err, b1.DefID)
	}
	if got, err := s.HookDefGetActive(ctx, "tenant-a", name); err != nil || got.DefID != a1.DefID {
		t.Errorf("tenant-a active after tenant-b promote = %q err %v, want %q", got.DefID, err, a1.DefID)
	}
}

func testHookDefRetireReversible(t *testing.T, s store.Store) {
	ctx := context.Background()
	row, err := s.HookDefCreate(ctx, mkHookDef("hd-r1", "", "retiree", ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.HookDefSetRetired(ctx, row.DefID, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.HookDefGet(ctx, row.DefID); !got.Retired {
		t.Error("retire(true) didn't stick")
	}
	if err := s.HookDefSetRetired(ctx, row.DefID, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.HookDefGet(ctx, row.DefID); got.Retired {
		t.Error("retire(false) didn't reverse")
	}
	var nf *store.ErrNotFound
	if err := s.HookDefSetRetired(ctx, "no-such-def", true); !errors.As(err, &nf) {
		t.Errorf("retire unknown: err=%v, want *ErrNotFound", err)
	}
}

// testHookDefDeleteRemovesOnlyCallerTenant: deleting a name removes every
// version plus the active pointer in the caller's tenant and nothing else.
// FAIL-BEFORE: with the tenant_id predicate removed from either DELETE,
// tenant-a's same-named rows or pointer go too.
func testHookDefDeleteRemovesOnlyCallerTenant(t *testing.T, s store.Store) {
	ctx := context.Background()
	// Unpinned first: tenant-a's row has NO active pointer here, so nothing
	// but the row DELETE's own tenant predicate protects it. (In the pinned
	// case below, the pointer's foreign key would also refuse an unscoped
	// delete, and that is not what this test is about.)
	if _, err := s.HookDefCreate(ctx, mkHookDef("hd-u-a1", "tenant-a", "unpinned", "")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HookDefCreate(ctx, mkHookDef("hd-u-b1", "tenant-b", "unpinned", "")); err != nil {
		t.Fatal(err)
	}
	if d, err := s.HookDefDelete(ctx, "tenant-b", "unpinned"); err != nil || !d {
		t.Fatalf("delete unpinned: got (%v,%v), want (true,nil)", d, err)
	}
	if _, err := s.HookDefGet(ctx, "hd-u-a1"); err != nil {
		t.Errorf("tenant-a's unpinned def removed by tenant-b's delete: %v", err)
	}

	const name = "doomed"
	a1, err := s.HookDefCreate(ctx, mkHookDef("hd-d-a1", "tenant-a", name, ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.HookDefSetActive(ctx, "tenant-a", name, a1.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	b1, err := s.HookDefCreate(ctx, mkHookDef("hd-d-b1", "tenant-b", name, ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.HookDefCreate(ctx, mkHookDef("hd-d-b2", "tenant-b", name, b1.DefID)); err != nil {
		t.Fatal(err)
	}
	if err := s.HookDefSetActive(ctx, "tenant-b", name, b1.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HookDefCreate(ctx, mkHookDef("hd-d-keep", "tenant-b", "keeper", "")); err != nil {
		t.Fatal(err)
	}

	deleted, err := s.HookDefDelete(ctx, "tenant-b", name)
	if err != nil {
		t.Fatal(err)
	}
	if !deleted {
		t.Fatal("delete reported nothing removed")
	}

	var nf *store.ErrNotFound
	for _, id := range []string{"hd-d-b1", "hd-d-b2"} {
		if _, err := s.HookDefGet(ctx, id); !errors.As(err, &nf) {
			t.Errorf("tenant-b %s survived delete: err=%v", id, err)
		}
	}
	if _, err := s.HookDefGetActive(ctx, "tenant-b", name); !errors.As(err, &nf) {
		t.Errorf("tenant-b active pointer survived delete: err=%v", err)
	}
	// tenant-a's same-named def and pointer are untouched.
	if _, err := s.HookDefGet(ctx, a1.DefID); err != nil {
		t.Errorf("tenant-a's def removed by tenant-b's delete: %v", err)
	}
	if got, err := s.HookDefGetActive(ctx, "tenant-a", name); err != nil || got.DefID != a1.DefID {
		t.Errorf("tenant-a's pointer after tenant-b's delete = %q err %v, want %q", got.DefID, err, a1.DefID)
	}
	if _, err := s.HookDefGet(ctx, "hd-d-keep"); err != nil {
		t.Errorf("bystander name removed: %v", err)
	}

	if d, err := s.HookDefDelete(ctx, "tenant-b", name); err != nil || d {
		t.Errorf("re-delete: got (%v,%v), want (false,nil)", d, err)
	}
	// A tenant with no such name deletes nothing, even though tenant-a has it.
	if d, err := s.HookDefDelete(ctx, "tenant-c", name); err != nil || d {
		t.Errorf("delete in empty tenant: got (%v,%v), want (false,nil)", d, err)
	}
	if _, err := s.HookDefGet(ctx, a1.DefID); err != nil {
		t.Errorf("tenant-a's def removed by tenant-c's delete: %v", err)
	}
}

func testHookDefCreateUnknownParentRefused(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, err := s.HookDefCreate(ctx, mkHookDef("hd-orphan", "", "orphan", "no-such-parent"))
	if !errors.Is(err, store.ErrHookDefParentNotFound) {
		t.Fatalf("got %v, want ErrHookDefParentNotFound", err)
	}
	if rows, _ := s.HookDefListByName(ctx, "orphan"); len(rows) != 0 {
		t.Errorf("refused create left %d rows", len(rows))
	}
}

func testHookDefSnapshotRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	if rows, err := s.SnapshotReadHookDefs(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("empty read: %d rows err %v", len(rows), err)
	}
	if ptrs, err := s.SnapshotReadHookDefActive(ctx); err != nil || len(ptrs) != 0 {
		t.Fatalf("empty active read: %d rows err %v", len(ptrs), err)
	}

	// Insertion order deliberately differs from the (tenant, name, version)
	// order the read must return.
	for _, r := range []store.HookDefRow{
		mkHookDef("hd-s-tb-a", "tb", "a", ""),
		mkHookDef("hd-s-ta-z", "ta", "z", ""),
		mkHookDef("hd-s-ta-b1", "ta", "b", ""),
		mkHookDef("hd-s-ta-b2", "ta", "b", "hd-s-ta-b1"),
	} {
		if _, err := s.HookDefCreate(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.HookDefSetActive(ctx, "tb", "a", "hd-s-tb-a", "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if err := s.HookDefSetActive(ctx, "ta", "z", "hd-s-ta-z", "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}

	rows, err := s.SnapshotReadHookDefs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, r := range rows {
		order = append(order, r.DefID)
	}
	if want := []string{"hd-s-ta-b1", "hd-s-ta-b2", "hd-s-ta-z", "hd-s-tb-a"}; !reflect.DeepEqual(order, want) {
		t.Errorf("snapshot order = %v, want %v", order, want)
	}
	ptrs, err := s.SnapshotReadHookDefActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ptrs) != 2 || ptrs[0].TenantID != "ta" || ptrs[1].TenantID != "tb" {
		t.Errorf("active snapshot order = %+v, want [ta/z, tb/a]", ptrs)
	}

	// Re-restoring what was read is a no-op (idempotent on def_id / pointer PK).
	for _, r := range rows {
		if ins, err := s.SnapshotRestoreHookDef(ctx, r); err != nil || ins {
			t.Errorf("re-restore %s: inserted=%v err=%v, want (false,nil)", r.DefID, ins, err)
		}
	}
	for _, p := range ptrs {
		if ins, err := s.SnapshotRestoreHookDefActive(ctx, p); err != nil || ins {
			t.Errorf("re-restore pointer %s/%s: inserted=%v err=%v, want (false,nil)", p.TenantID, p.Name, ins, err)
		}
	}

	// A restored row keeps every field, including its captured version.
	restored := mkHookDef("hd-s-new", "tc", "restored", "hd-s-ta-b1")
	restored.Version = 7
	restored.Retired = true
	restored.CreatedByAgentID = "agent-r"
	restored.CreatedByRunID = "run-r"
	restored.ContentSHA256 = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
	restored.CreatedAt = time.Now().UTC().Truncate(time.Second)
	if ins, err := s.SnapshotRestoreHookDef(ctx, restored); err != nil || !ins {
		t.Fatalf("restore new: inserted=%v err=%v", ins, err)
	}
	if ins, err := s.SnapshotRestoreHookDef(ctx, restored); err != nil || ins {
		t.Errorf("second restore: inserted=%v err=%v, want (false,nil)", ins, err)
	}
	ptr := store.HookDefActiveEntry{
		TenantID: "tc", Name: "restored", DefID: "hd-s-new",
		PromotedAt: time.Now().UTC().Truncate(time.Second), PromotedByAgentID: "agent-r",
	}
	if ins, err := s.SnapshotRestoreHookDefActive(ctx, ptr); err != nil || !ins {
		t.Fatalf("restore pointer: inserted=%v err=%v", ins, err)
	}
	if ins, err := s.SnapshotRestoreHookDefActive(ctx, ptr); err != nil || ins {
		t.Errorf("second pointer restore: inserted=%v err=%v, want (false,nil)", ins, err)
	}

	got, err := s.HookDefGetByNameVersion(ctx, "tc", "restored", 7)
	if err != nil {
		t.Fatalf("read restored: %v", err)
	}
	if got.DefID != restored.DefID || got.ParentDefID != restored.ParentDefID || !got.Retired ||
		got.CreatedByAgentID != "agent-r" || got.CreatedByRunID != "run-r" ||
		got.ContentSHA256 != restored.ContentSHA256 || got.Description != restored.Description ||
		!got.CreatedAt.Equal(restored.CreatedAt) || !jsonEqual(got.Definition, string(restored.Definition)) {
		t.Errorf("restored row = %+v, want %+v", got, restored)
	}
	all, err := s.SnapshotReadHookDefActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, p := range all {
		if p.TenantID == "tc" && p.Name == "restored" {
			found = true
			if p.DefID != "hd-s-new" || p.PromotedByAgentID != "agent-r" || !p.PromotedAt.Equal(ptr.PromotedAt) {
				t.Errorf("restored pointer = %+v, want %+v", p, ptr)
			}
		}
	}
	if !found {
		t.Error("restored pointer missing from snapshot read")
	}
}

// testMemoryScopeUsageExcludesSeveralNamespaces: Document chunk bodies AND their
// derived search units are left out of an agent's memory quota at once — units
// are written by an operator pass, often a dozen per chunk, and must not lock an
// agent out of its own memory.
func testMemoryScopeUsageExcludesSeveralNamespaces(t *testing.T, s store.Store) {
	ctx := context.Background()
	const tenant, scopeID = "t-usage2", "u-usage2"
	scope := store.MemoryScopeUser
	for _, k := range []string{"memory/fact/a", "doc.chunk:c1", "doc.unit:c1:claim:0", "doc.unit:c1:question:0"} {
		if err := s.MemorySet(ctx, tenant, scope, scopeID, k, json.RawMessage(`"v"`), 0); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		excl []string
		want int
	}{
		{nil, 4},
		{[]string{"doc.chunk:"}, 3},
		{[]string{"doc.chunk:", "doc.unit:"}, 1},
		{[]string{"", "doc.unit:"}, 2}, // an empty prefix excludes nothing
	} {
		keys, _, err := s.MemoryScopeUsage(ctx, tenant, scope, scopeID, c.excl...)
		if err != nil {
			t.Fatalf("MemoryScopeUsage(%q): %v", c.excl, err)
		}
		if keys != c.want {
			t.Errorf("MemoryScopeUsage(%q) keys = %d, want %d", c.excl, keys, c.want)
		}
	}
}

// testMemorySearchFilterExcludesUnits: ExcludeUnitPrefix drops derived search
// units from BOTH retrieval legs and nothing else — a unit that reached a notes
// or facts search would surface an index row as if it were a remembered thing.
func testMemorySearchFilterExcludesUnits(t *testing.T, s store.Store) {
	if !vectorRefusalCheck(t, s) {
		return
	}
	ctx := context.Background()
	const sid = "unitfilter"
	write := func(key string) {
		t.Helper()
		v, _ := json.Marshal("shared units topic")
		if err := s.MemorySet(ctx, "", store.MemoryScopeUser, sid, key, v, 0); err != nil {
			t.Fatalf("MemorySet %s: %v", key, err)
		}
		if err := s.MemoryEmbedSet(ctx, "", store.MemoryScopeUser, sid, key, store.MemoryEmbedding{
			Provider: "test", Model: "m", Dimension: 4,
			Vector: floats32(1, 0, 0, 0), EmbedText: "shared units topic", CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("MemoryEmbedSet %s: %v", key, err)
		}
	}
	write("memory/note/a")
	write("doc.chunk:u1")
	write("doc.unit:u1:claim:0")
	f := store.MemorySearchFilter{ExcludeUnitPrefix: "doc.unit:"}
	if f.IsZero() {
		t.Error("a filter excluding units must not report that it constrains nothing")
	}
	rows, err := s.MemoryEmbedSearch(ctx, "", store.MemoryScopeUser, sid, f, floats32(1, 0, 0, 0), 10)
	if err != nil {
		t.Fatalf("vector leg: %v", err)
	}
	if len(rows) != 2 {
		t.Errorf("vector leg returned %d rows, want 2 (the unit dropped, the note and chunk kept)", len(rows))
	}
	for _, r := range rows {
		if strings.HasPrefix(r.Key, "doc.unit:") {
			t.Errorf("vector leg returned unit %s", r.Key)
		}
	}
	if s.SupportsFullText() {
		lex, err := s.MemoryFullTextSearch(ctx, "", store.MemoryScopeUser, sid, f, "units topic", 10)
		if err != nil {
			t.Fatalf("full-text leg: %v", err)
		}
		for _, r := range lex {
			if strings.HasPrefix(r.Key, "doc.unit:") {
				t.Errorf("full-text leg returned unit %s", r.Key)
			}
		}
		if len(lex) != 2 {
			t.Errorf("full-text leg returned %d rows, want 2", len(lex))
		}
	}
}

// testUsageEstimateAddsUp: an estimate is ADDED to, call by call, where a
// carry is raised to a maximum; the two share a row and neither changes the
// other; the subject delete removes both.
func testUsageEstimateAddsUp(t *testing.T, s store.Store) {
	ctx := context.Background()
	sep := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	aug := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	add := func(tenant, user string, month time.Time, tokens int64) {
		t.Helper()
		if err := s.UsageEstimateAdd(ctx, tenant, user, month, tokens); err != nil {
			t.Fatalf("UsageEstimateAdd(%s/%s %d): %v", tenant, user, tokens, err)
		}
	}
	read := func(month time.Time) map[string][2]int64 {
		t.Helper()
		rows, err := s.UsageCarryForMonth(ctx, month)
		if err != nil {
			t.Fatalf("UsageCarryForMonth: %v", err)
		}
		out := map[string][2]int64{}
		for _, r := range rows {
			out[r.TenantID+"|"+r.UserID] = [2]int64{r.Tokens, r.Estimated}
		}
		return out
	}

	add("est", "u1", sep, 40)
	add("est", "u1", sep, 2) // added, not raised to
	add("est", "u1", aug, 9)
	add("est", "u2", sep, 5)
	add("est", "u3", sep, 0) // a no-op: no row
	if err := s.UsageEstimateAdd(ctx, "est", "u3", sep, -1); err == nil {
		t.Error("a negative estimate was accepted")
	}
	if err := s.UsageEstimateAdd(ctx, "est", "u3", time.Time{}, 1); err == nil {
		t.Error("an estimate with no month was accepted")
	}
	// A carry on the same row, before and after: each keeps its own column.
	if _, err := s.UsageCarryRaise(ctx, store.UsageCarryRow{TenantID: "est", UserID: "u1", Month: sep, Tokens: 300}); err != nil {
		t.Fatal(err)
	}
	add("est", "u1", sep, 1)
	// A raise that does not grow the carry leaves the row, and its estimate.
	if _, err := s.UsageCarryRaise(ctx, store.UsageCarryRow{TenantID: "est", UserID: "u2", Month: sep, Tokens: 0}); err != nil {
		t.Fatal(err)
	}

	got := read(sep)
	want := map[string][2]int64{"est|u1": {300, 43}, "est|u2": {0, 5}}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("September %s = %v (carried, estimated), want %v", k, got[k], v)
		}
	}
	if _, ok := got["est|u3"]; ok {
		t.Error("a zero or refused estimate inserted a row")
	}
	if got := read(aug)["est|u1"]; got != [2]int64{0, 9} {
		t.Errorf("August est|u1 = %v, want {0 9}: an estimate belongs to its month", got)
	}

	if n, err := s.UsageCarryDeleteSubject(ctx, "est", "u1"); err != nil || n != 2 {
		t.Errorf("delete est/u1 removed %d (err %v), want 2 (both months)", n, err)
	}
	if _, ok := read(sep)["est|u1"]; ok {
		t.Error("an erased subject's estimate is still there")
	}
	if got := read(sep)["est|u2"]; got != [2]int64{0, 5} {
		t.Errorf("another subject's estimate after the delete = %v, want {0 5}", got)
	}
}

// testRetentionModeRoundTrip: a run's retention mode is written at creation
// and read back by every reader of the row; a session's is set once and read
// by GetSession. The default is the empty string on both.
func testRetentionModeRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, err := s.CreateSession(ctx, "acme", "agent", "u1")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_ret_plain"})
	if err != nil {
		t.Fatal(err)
	}
	if plain.Retention != "" {
		t.Errorf("default run retention = %q, want empty", plain.Retention)
	}
	if got, _ := s.GetSession(ctx, sess.ID); got.Retention != "" {
		t.Errorf("default session retention = %q, want empty", got.Retention)
	}

	quiet, err := s.CreateSession(ctx, "acme", "agent", "u1")
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.CreateRun(ctx, quiet.ID, store.RunIdentity{AgentID: "a_ret_none", Retention: retentionmode.None})
	if err != nil {
		t.Fatal(err)
	}
	if run.Retention != retentionmode.None {
		t.Errorf("CreateRun returned retention %q, want %q", run.Retention, retentionmode.None)
	}
	if got, err := s.GetRun(ctx, run.ID); err != nil || got.Retention != retentionmode.None {
		t.Errorf("GetRun retention = %q (err %v), want %q", got.Retention, err, retentionmode.None)
	}
	if got, err := s.GetRunByAgentID(ctx, "a_ret_none"); err != nil || got.Retention != retentionmode.None {
		t.Errorf("GetRunByAgentID retention = %q (err %v), want %q", got.Retention, err, retentionmode.None)
	}
	if got, _ := s.GetRun(ctx, plain.ID); got.Retention != "" {
		t.Errorf("another run's retention = %q, want empty", got.Retention)
	}

	// The run's mode is on its session too, written with the run row.
	if got, err := s.GetSession(ctx, quiet.ID); err != nil || got.Retention != retentionmode.None {
		t.Errorf("session retention = %q (err %v), want %q", got.Retention, err, retentionmode.None)
	}
	if got, _ := s.GetSession(ctx, sess.ID); got.Retention != "" {
		t.Errorf("another session's retention = %q, want empty", got.Retention)
	}
	// A run that could not be created leaves its session as it was.
	other, err := s.CreateSession(ctx, "acme", "agent", "u1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRun(ctx, other.ID, store.RunIdentity{AgentID: "a_ret_dup", IdempotencyKey: "ret-dup"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRun(ctx, other.ID, store.RunIdentity{AgentID: "a_ret_dup2", IdempotencyKey: "ret-dup", Retention: retentionmode.None}); err == nil {
		t.Fatal("a duplicate idempotency key was accepted")
	}
	if got, _ := s.GetSession(ctx, other.ID); got.Retention != "" {
		t.Errorf("a refused run changed its session's retention to %q", got.Retention)
	}
}

// testFailLostNoTraceRuns: at boot, the no-trace runs a restart lost are
// failed as not resumable and give up their idempotency keys, so a retry
// starts a new run. Ordinary runs, runs started after the boot, and (where
// runs carry a replica) another replica's runs are left alone. The heartbeat
// sweep never releases a key: a run it fails may still be alive.
func testFailLostNoTraceRuns(t *testing.T, s store.Store) {
	ctx := context.Background()
	mk := func(agentID, key, retention, replica string) store.Run {
		t.Helper()
		sess, err := s.CreateSession(ctx, "t", "a", "u")
		if err != nil {
			t.Fatal(err)
		}
		run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: agentID, IdempotencyKey: key, Retention: retention, ReplicaID: replica})
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	lost := mk("a_lost", "k-lost", retentionmode.None, "r1")
	plain := mk("a_lost_plain", "k-plain", "", "r1")
	other := mk("a_lost_other", "k-other", retentionmode.None, "r2")
	time.Sleep(20 * time.Millisecond)
	boot := time.Now()
	time.Sleep(20 * time.Millisecond)
	fresh := mk("a_lost_fresh", "k-fresh", retentionmode.None, "r1")

	n, err := s.FailLostNoTraceRuns(ctx, "r1", boot)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetRun(ctx, lost.ID)
	if got.Status != store.RunFailed || got.StopReason != "not_resumable" || got.ErrorMsg != "error class: not_resumable" || got.IdempotencyKey != "" {
		t.Errorf("lost run: status=%q stop=%q error=%q key=%q", got.Status, got.StopReason, got.ErrorMsg, got.IdempotencyKey)
	}
	for what, id := range map[string]string{"an ordinary run": plain.ID, "a run started after the boot": fresh.ID} {
		if got, _ := s.GetRun(ctx, id); got.Status != store.RunRunning || got.IdempotencyKey == "" {
			t.Errorf("%s was touched: status=%q key=%q", what, got.Status, got.IdempotencyKey)
		}
	}
	// A backend whose runs carry a replica leaves another replica's alone;
	// one that is a single process owns them all.
	otherRun, _ := s.GetRun(ctx, other.ID)
	switch {
	case otherRun.ReplicaID == "r2" && otherRun.Status != store.RunRunning:
		t.Errorf("another replica's run was failed: status=%q", otherRun.Status)
	case otherRun.ReplicaID == "" && otherRun.Status != store.RunFailed:
		t.Errorf("a single-process store left a lost run running: status=%q", otherRun.Status)
	}
	if want := 1 + btoi(otherRun.ReplicaID == ""); n != want {
		t.Errorf("FailLostNoTraceRuns = %d, want %d", n, want)
	}

	// The released key starts a new run.
	if _, err := s.CreateRun(ctx, lost.SessionID, store.RunIdentity{AgentID: "a_lost_retry", IdempotencyKey: "k-lost"}); err != nil {
		t.Errorf("a retry with a lost no-trace run's key was refused: %v", err)
	}

	// The heartbeat sweep fails a stale no-trace run like any other and keeps
	// its key.
	if _, err := s.SweepStaleRuns(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetRun(ctx, fresh.ID); got.Status != store.RunFailed || got.StopReason != "heartbeat_timeout" || got.IdempotencyKey != "k-fresh" {
		t.Errorf("a no-trace run failed by the heartbeat sweep: status=%q stop=%q key=%q, want its key kept", got.Status, got.StopReason, got.IdempotencyKey)
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// testRetentionOverrides: one override per (tenant, agent), replaced by a
// later put; live only until its time; listed and checked by that time; a
// delete ends it and says whether there was one; a put clears what expired.
func testRetentionOverrides(t *testing.T, s store.Store) {
	ctx := context.Background()
	now := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	put := func(tenant, agent string, until time.Time, by string) {
		t.Helper()
		if err := s.RetentionOverridePut(ctx, store.RetentionOverrideRow{TenantID: tenant, Agent: agent, Until: until, SetBy: by}, now); err != nil {
			t.Fatalf("put %s/%s: %v", tenant, agent, err)
		}
	}
	active := func(tenant, agent string, at time.Time) bool {
		t.Helper()
		ok, err := s.RetentionOverrideActive(ctx, tenant, agent, at)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	put("acme", "judge", now.Add(time.Hour), "ops")
	put("acme", "judge", now.Add(2*time.Hour), "ops2") // replaces
	put("other", "judge", now.Add(time.Hour), "ops")
	put("acme", "gone", now.Add(time.Minute), "ops")

	if !active("acme", "judge", now.Add(90*time.Minute)) {
		t.Error("the later put did not replace the earlier one")
	}
	if active("acme", "judge", now.Add(2*time.Hour)) || active("acme", "judge", now.Add(3*time.Hour)) {
		t.Error("an override is live at or after its time")
	}
	if active("acme", "scorer", now) || active("", "judge", now) {
		t.Error("an override applies to another agent or another tenant")
	}
	rows, err := s.RetentionOverridesActive(ctx, now.Add(30*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].TenantID != "acme" || rows[0].Agent != "judge" || rows[0].SetBy != "ops2" || !rows[0].Until.Equal(now.Add(2*time.Hour)) || rows[1].TenantID != "other" {
		t.Errorf("live overrides at +30m = %+v, want acme/judge (ops2, +2h) and other/judge", rows)
	}
	if err := s.RetentionOverridePut(ctx, store.RetentionOverrideRow{TenantID: "acme", Until: now.Add(time.Hour)}, now); err == nil {
		t.Error("an override with no agent was accepted")
	}
	if err := s.RetentionOverridePut(ctx, store.RetentionOverrideRow{TenantID: "acme", Agent: "x"}, now); err == nil {
		t.Error("an override with no time was accepted")
	}

	if had, err := s.RetentionOverrideDelete(ctx, "acme", "judge"); err != nil || !had {
		t.Errorf("delete = %v, %v; want true", had, err)
	}
	if had, err := s.RetentionOverrideDelete(ctx, "acme", "judge"); err != nil || had {
		t.Errorf("a second delete = %v, %v; want false", had, err)
	}
	if active("acme", "judge", now) || !active("other", "judge", now) {
		t.Error("a delete did not end its own override, or ended another tenant's")
	}
	// A put removes what has run out: acme/gone expired a minute after now.
	later := now.Add(10 * time.Minute)
	if err := s.RetentionOverridePut(ctx, store.RetentionOverrideRow{TenantID: "acme", Agent: "new", Until: later.Add(time.Hour)}, later); err != nil {
		t.Fatal(err)
	}
	if had, _ := s.RetentionOverrideDelete(ctx, "acme", "gone"); had {
		t.Error("an expired override was still stored after a later put")
	}
}

// testMigrateTenantDocumentRowsIdempotentAndReportsStrays: tenant document rows an
// older binary keyed by the SQL Memory scope id (the tenant, "default" for the
// empty tenant) move to scope_id "" with their embeddings; a conflict keeps the
// later write; a row at any other scope id is a stray, left and reported; nothing
// that is not a tenant document row moves; a second call moves nothing.
//
// "default" is sqlmem.ScopeTenant(""), restated because the store cannot import
// SQL Memory; the Document tool's migration test seeds it through that function.
func testMigrateTenantDocumentRowsIdempotentAndReportsStrays(t *testing.T, s store.Store) {
	ctx := context.Background()
	const ts = store.MemoryScopeTenant
	set := func(tenant string, scope store.MemoryScope, scopeID, key, val string) {
		t.Helper()
		if err := s.MemorySet(ctx, tenant, scope, scopeID, key, json.RawMessage(`"`+val+`"`), 0); err != nil {
			t.Fatalf("seed %s/%s/%s/%s: %v", tenant, scope, scopeID, key, err)
		}
		// updated_at decides a conflict; keep successive writes apart on every tier.
		time.Sleep(3 * time.Millisecond)
	}
	embed := func(tenant, scopeID, key string) {
		t.Helper()
		if !s.SupportsVectors() {
			return
		}
		if err := s.MemoryEmbedSet(ctx, tenant, ts, scopeID, key, store.MemoryEmbedding{
			Provider: "p", Model: "m", Dimension: 4, Vector: floats32(1, 0, 0, 0), EmbedText: key, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("seed embedding %s: %v", key, err)
		}
	}
	get := func(tenant string, scope store.MemoryScope, scopeID, key string) (string, bool) {
		t.Helper()
		e, err := s.MemoryGet(ctx, tenant, scope, scopeID, key)
		if err != nil {
			return "", false
		}
		return strings.Trim(string(e.Value), `"`), true
	}

	set("tnt", ts, "tnt", "doc.chunk:a", "A")
	embed("tnt", "tnt", "doc.chunk:a")
	set("tnt", ts, "tnt", "doc.unit:a:summary:0", "UNIT")
	set("", ts, "default", "doc.chunk:d", "DEFAULT")
	// Conflict, destination newer: the destination stays.
	set("tnt", ts, "tnt", "doc.chunk:c", "OLD-c")
	set("tnt", ts, "", "doc.chunk:c", "NEW-c")
	embed("tnt", "", "doc.chunk:c")
	// Conflict, old row newer: it replaces the destination.
	set("tnt", ts, "", "doc.chunk:c2", "OLD-dest-c2")
	set("tnt", ts, "tnt", "doc.chunk:c2", "NEW-legacy-c2")
	embed("tnt", "tnt", "doc.chunk:c2")
	// Conflict, old row newer but its body BLANK — what an old replica writes back
	// after reading a moved body as empty: the destination stays. Fields alone do
	// not make a body non-empty.
	if err := s.MemorySet(ctx, "tnt", ts, "", "doc.chunk:blank", json.RawMessage(`{"body":"the real text"}`), 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Millisecond)
	if err := s.MemorySet(ctx, "tnt", ts, "tnt", "doc.chunk:blank", json.RawMessage(`{"body":"","fields":{"k":"v"}}`), 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Millisecond)
	// Not moved: a stray scope id, a non-document key, another scope.
	set("tnt", ts, "other", "doc.chunk:s", "STRAY")
	set("tnt", ts, "tnt", "notes/x", "NOTE")
	set("tnt", store.MemoryScopeUser, "tnt", "doc.chunk:u", "USER")

	rep, err := s.MigrateTenantDocumentRows(ctx)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if rep.Moved != 4 {
		t.Errorf("moved %d rows, want 4 (a, its unit, the default tenant's, c2): %+v", rep.Moved, rep)
	}
	if rep.Conflicts != 3 || len(rep.ConflictSample) != 3 {
		t.Fatalf("conflicts = %d %+v, want c, c2 and blank", rep.Conflicts, rep.ConflictSample)
	}
	kept := map[string]bool{}
	for _, c := range rep.ConflictSample {
		kept[c.Key] = c.KeptOld
	}
	if kept["doc.chunk:c"] || !kept["doc.chunk:c2"] || kept["doc.chunk:blank"] {
		t.Errorf("conflict outcomes = %v, want c and blank kept at the destination and c2 taken from the old row", kept)
	}
	if e, err := s.MemoryGet(ctx, "tnt", ts, "", "doc.chunk:blank"); err != nil || !strings.Contains(string(e.Value), "the real text") {
		t.Errorf("a newer BLANK old-keyspace body replaced the destination: %s (%v)", e.Value, err)
	}
	if _, ok := get("tnt", ts, "tnt", "doc.chunk:blank"); ok {
		t.Error("the blank old-keyspace row was left behind")
	}
	if rep.Strays != 1 || len(rep.StraySample) != 1 ||
		rep.StraySample[0] != (store.TenantDocumentRowRef{TenantID: "tnt", ScopeID: "other", Key: "doc.chunk:s"}) {
		t.Errorf("strays = %d %+v, want the one at scope_id other", rep.Strays, rep.StraySample)
	}

	for _, w := range []struct{ tenant, key, val string }{
		{"tnt", "doc.chunk:a", "A"}, {"tnt", "doc.unit:a:summary:0", "UNIT"}, {"", "doc.chunk:d", "DEFAULT"},
		{"tnt", "doc.chunk:c", "NEW-c"}, {"tnt", "doc.chunk:c2", "NEW-legacy-c2"},
	} {
		if v, ok := get(w.tenant, ts, "", w.key); !ok || v != w.val {
			t.Errorf("%q/%s at \"\" = %q (present %v), want %q", w.tenant, w.key, v, ok, w.val)
		}
	}
	for _, g := range []struct{ tenant, scopeID, key string }{
		{"tnt", "tnt", "doc.chunk:a"}, {"tnt", "tnt", "doc.unit:a:summary:0"}, {"", "default", "doc.chunk:d"},
		{"tnt", "tnt", "doc.chunk:c"}, {"tnt", "tnt", "doc.chunk:c2"},
	} {
		if _, ok := get(g.tenant, ts, g.scopeID, g.key); ok {
			t.Errorf("%q/%s still at the old scope id %q", g.tenant, g.key, g.scopeID)
		}
	}
	if _, ok := get("tnt", ts, "other", "doc.chunk:s"); !ok {
		t.Error("the stray moved; it must stay where it is")
	}
	if _, ok := get("tnt", ts, "tnt", "notes/x"); !ok {
		t.Error("a non-document key moved")
	}
	if _, ok := get("tnt", store.MemoryScopeUser, "tnt", "doc.chunk:u"); !ok {
		t.Error("a user-scope row moved")
	}
	if s.SupportsVectors() {
		for _, k := range []string{"doc.chunk:a", "doc.chunk:c", "doc.chunk:c2"} {
			if _, err := s.MemoryEmbedGet(ctx, "tnt", ts, "", k); err != nil {
				t.Errorf("embedding of %s not at \"\": %v", k, err)
			}
		}
	}

	again, err := s.MigrateTenantDocumentRows(ctx)
	if err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if again.Moved != 0 || again.Conflicts != 0 || again.Strays != 1 {
		t.Errorf("second call = %+v, want nothing moved and the stray reported again", again)
	}
}

// testMemoryEmbedListVectors pins the bulk vector read the document projection
// pass (RFC FQ P2) fits and places from: prefixed, keyset-paged on key, live rows
// only, tenant- and scope-confined, each row carrying its producer and vector.
func testMemoryEmbedListVectors(t *testing.T, s store.Store) {
	ctx := context.Background()
	if !s.SupportsVectors() {
		if _, err := s.MemoryEmbedListVectors(ctx, "", store.MemoryScopeUser, "vecs", "doc.chunk:", "", 10); !errors.Is(err, store.ErrVectorUnsupported) {
			t.Errorf("MemoryEmbedListVectors on a backend without vectors: got %v, want ErrVectorUnsupported", err)
		}
		return
	}
	const sid = "vecs"
	v, _ := json.Marshal("prose")
	put := func(tenant, scopeID, key string, vec []float32, model string) {
		t.Helper()
		if err := s.MemorySet(ctx, tenant, store.MemoryScopeUser, scopeID, key, v, 0); err != nil {
			t.Fatalf("MemorySet %s: %v", key, err)
		}
		if err := s.MemoryEmbedSet(ctx, tenant, store.MemoryScopeUser, scopeID, key, store.MemoryEmbedding{
			Provider: "test", Model: model, Dimension: len(vec), Vector: vec, EmbedText: key, CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("MemoryEmbedSet %s: %v", key, err)
		}
	}
	put("t1", sid, "doc.chunk:a", floats32(1, 0, 0, 0), "m1")
	put("t1", sid, "doc.chunk:b", floats32(0, 1, 0, 0), "m2")
	put("t1", sid, "doc.chunk:c", floats32(0, 0, 1, 0), "m1")
	put("t1", sid, "memory/fact/x", floats32(0, 0, 0, 1), "m1") // outside the prefix
	put("t2", sid, "doc.chunk:z", floats32(1, 1, 0, 0), "m1")   // another tenant
	put("t1", "other", "doc.chunk:y", floats32(1, 1, 1, 0), "m1")
	put("t1", sid, "doc.chunk:d", floats32(0.5, 0.5, 0, 0), "m1")
	if err := s.MemorySupersede(ctx, "t1", store.MemoryScopeUser, sid, "doc.chunk:d"); err != nil {
		t.Fatalf("MemorySupersede: %v", err)
	}

	keys := func(rows []store.MemoryEmbedRow) []string {
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.Key)
		}
		return out
	}
	got, err := s.MemoryEmbedListVectors(ctx, "t1", store.MemoryScopeUser, sid, "doc.chunk:", "", 100)
	if err != nil {
		t.Fatalf("MemoryEmbedListVectors: %v", err)
	}
	if want := []string{"doc.chunk:a", "doc.chunk:b", "doc.chunk:c"}; !reflect.DeepEqual(keys(got), want) {
		t.Fatalf("rows = %v, want %v in key order (the fact row is outside the prefix, the "+
			"superseded row is not live, the others are another tenant's or scope's)", keys(got), want)
	}
	if r := got[1]; r.Provider != "test" || r.Model != "m2" || r.Dimension != 4 ||
		!reflect.DeepEqual(r.Vector, floats32(0, 1, 0, 0)) || r.CreatedAt.IsZero() {
		t.Errorf("row b = %+v, want provider test, model m2, the stored vector and its write time", r)
	}
	page, err := s.MemoryEmbedListVectors(ctx, "t1", store.MemoryScopeUser, sid, "doc.chunk:", "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(keys(page), []string{"doc.chunk:a", "doc.chunk:b"}) {
		t.Errorf("limit 2 = %v", keys(page))
	}
	rest, err := s.MemoryEmbedListVectors(ctx, "t1", store.MemoryScopeUser, sid, "doc.chunk:", "doc.chunk:b", 2)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(keys(rest), []string{"doc.chunk:c"}) {
		t.Errorf("after doc.chunk:b = %v, want just c — the cursor is exclusive", keys(rest))
	}
	if wide, err := s.MemoryEmbedListVectors(ctx, "t1", store.MemoryScopeUser, sid, "doc.chunk:", "", 5000); err != nil {
		t.Fatal(err)
	} else if len(wide) != 3 {
		t.Errorf("limit 5000 returned %d rows, want 3 (clamped, not reset)", len(wide))
	}
}

// testInterruptAllowOtherRoundTripsEveryRead locks RFC HG P1: allow_other is
// written by InterruptCreate and read back by every read — Get, the by-run
// listing, and the by-user listing with and without its tenant JOIN — so a
// resolve path reading the row through any of them applies the same check.
// A row created without it reads back false.
func testInterruptAllowOtherRoundTripsEveryRead(t *testing.T, s store.Store) {
	ctx := context.Background()
	runID := makeRunForInterruptTenant(t, s, "t_hg", "u_hg", "a_intr_hg", "asker")

	other := store.MintInterruptID(time.Now())
	if _, err := s.InterruptCreate(ctx, store.InterruptRow{
		InterruptID: other, RunID: runID, UserID: "u_hg", Question: "Which?",
		Options: json.RawMessage(`["A","B"]`), AllowOther: true, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("InterruptCreate allow_other: %v", err)
	}
	plain := store.MintInterruptID(time.Now().Add(time.Millisecond))
	if _, err := s.InterruptCreate(ctx, store.InterruptRow{
		InterruptID: plain, RunID: runID, UserID: "u_hg", Question: "Which?",
		Options: json.RawMessage(`["A","B"]`), CreatedAt: time.Now().Add(time.Millisecond),
	}); err != nil {
		t.Fatalf("InterruptCreate plain: %v", err)
	}
	want := map[string]bool{other: true, plain: false}

	check := func(read string, rows []store.InterruptRow) {
		t.Helper()
		if len(rows) != 2 {
			t.Fatalf("%s: got %d rows, want 2", read, len(rows))
		}
		for _, r := range rows {
			if r.AllowOther != want[r.InterruptID] {
				t.Errorf("%s: %s AllowOther = %v, want %v", read, r.InterruptID, r.AllowOther, want[r.InterruptID])
			}
		}
	}
	var got []store.InterruptRow
	for _, id := range []string{other, plain} {
		r, err := s.InterruptGet(ctx, id)
		if err != nil {
			t.Fatalf("InterruptGet: %v", err)
		}
		got = append(got, r)
	}
	check("Get", got)
	byRun, err := s.InterruptListByRun(ctx, runID, "")
	if err != nil {
		t.Fatalf("ListByRun: %v", err)
	}
	check("ListByRun", byRun)
	byUser, err := s.InterruptListByUser(ctx, "u_hg", "", "")
	if err != nil {
		t.Fatalf("ListByUser: %v", err)
	}
	check("ListByUser", byUser)
	byTenant, err := s.InterruptListByUser(ctx, "u_hg", "t_hg", "")
	if err != nil {
		t.Fatalf("ListByUser tenant: %v", err)
	}
	check("ListByUser tenant", byTenant)
}

// testInterruptWalkPauseRoundTripsEveryRead: what a team walk's pause is about
// is read back by every read, a prompt with a NUL in it included, and a row
// created without one reads back none.
func testInterruptWalkPauseRoundTripsEveryRead(t *testing.T, s store.Store) {
	ctx := context.Background()
	runID := makeRunForInterruptTenant(t, s, "t_wp", "u_wp", "a_intr_wp", "team:x")
	pause := &store.WalkPause{Type: store.WalkPauseBreakpoint, Team: "x", State: "wave", StateVisit: 2,
		WaveID: "wv_1", WaveSize: 3, Pending: 1,
		Prompts: []store.WalkPausePrompt{{Index: 2, Agent: "writer", Message: "a\x00b", Truncated: true}},
		Answers: []string{store.WalkAnswerContinue, store.WalkAnswerAbort}}
	paused, plain := store.MintInterruptID(time.Now()), store.MintInterruptID(time.Now().Add(time.Millisecond))
	for id, p := range map[string]*store.WalkPause{paused: pause, plain: nil} {
		if _, err := s.InterruptCreate(ctx, store.InterruptRow{InterruptID: id, RunID: runID, UserID: "u_wp",
			Question: "Go on?", WalkPause: p, CreatedAt: time.Now()}); err != nil {
			t.Fatalf("InterruptCreate: %v", err)
		}
	}
	want := map[string]*store.WalkPause{paused: pause, plain: nil}
	check := func(read string, rows []store.InterruptRow, err error) {
		t.Helper()
		if err != nil || len(rows) != 2 {
			t.Fatalf("%s: %d rows, err %v; want 2", read, len(rows), err)
		}
		for _, r := range rows {
			if !reflect.DeepEqual(r.WalkPause, want[r.InterruptID]) {
				t.Errorf("%s: %s WalkPause = %+v, want %+v", read, r.InterruptID, r.WalkPause, want[r.InterruptID])
			}
		}
	}
	a, err := s.InterruptGet(ctx, paused)
	if err != nil {
		t.Fatalf("InterruptGet: %v", err)
	}
	b, err := s.InterruptGet(ctx, plain)
	check("Get", []store.InterruptRow{a, b}, err)
	rows, err := s.InterruptListByRun(ctx, runID, "")
	check("ListByRun", rows, err)
	rows, err = s.InterruptListByUser(ctx, "u_wp", "", "")
	check("ListByUser", rows, err)
	rows, err = s.InterruptListByUser(ctx, "u_wp", "t_wp", "")
	check("ListByUser tenant", rows, err)
}

// testInterruptRecommendedRoundTripsEveryRead locks RFC IQ P1: the levels an
// ask gives its options are read back by every read, and a row created
// without them reads back none.
func testInterruptRecommendedRoundTripsEveryRead(t *testing.T, s store.Store) {
	ctx := context.Background()
	runID := makeRunForInterruptTenant(t, s, "t_iq", "u_iq", "a_intr_iq", "asker")

	levels := map[string]float64{"A": 1, "B": 0.7}
	marked := store.MintInterruptID(time.Now())
	if _, err := s.InterruptCreate(ctx, store.InterruptRow{
		InterruptID: marked, RunID: runID, UserID: "u_iq", Question: "Which?",
		Options: json.RawMessage(`["A","B"]`), Recommended: levels, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("InterruptCreate recommended: %v", err)
	}
	plain := store.MintInterruptID(time.Now().Add(time.Millisecond))
	if _, err := s.InterruptCreate(ctx, store.InterruptRow{
		InterruptID: plain, RunID: runID, UserID: "u_iq", Question: "Which?",
		Options: json.RawMessage(`["A","B"]`), CreatedAt: time.Now().Add(time.Millisecond),
	}); err != nil {
		t.Fatalf("InterruptCreate plain: %v", err)
	}
	want := map[string]map[string]float64{marked: levels, plain: nil}

	check := func(read string, rows []store.InterruptRow) {
		t.Helper()
		if len(rows) != 2 {
			t.Fatalf("%s: got %d rows, want 2", read, len(rows))
		}
		for _, r := range rows {
			if !maps.Equal(r.Recommended, want[r.InterruptID]) {
				t.Errorf("%s: %s Recommended = %v, want %v", read, r.InterruptID, r.Recommended, want[r.InterruptID])
			}
		}
	}
	var got []store.InterruptRow
	for _, id := range []string{marked, plain} {
		r, err := s.InterruptGet(ctx, id)
		if err != nil {
			t.Fatalf("InterruptGet: %v", err)
		}
		got = append(got, r)
	}
	check("Get", got)
	byRun, err := s.InterruptListByRun(ctx, runID, "")
	if err != nil {
		t.Fatalf("ListByRun: %v", err)
	}
	check("ListByRun", byRun)
	byUser, err := s.InterruptListByUser(ctx, "u_iq", "", "")
	if err != nil {
		t.Fatalf("ListByUser: %v", err)
	}
	check("ListByUser", byUser)
	byTenant, err := s.InterruptListByUser(ctx, "u_iq", "t_iq", "")
	if err != nil {
		t.Fatalf("ListByUser tenant: %v", err)
	}
	check("ListByUser tenant", byTenant)
}
