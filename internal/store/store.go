// Package store defines the persistence interface for sessions, runs, and
// the event transcript. v0.3 ships a SQLite implementation as the default.
//
// Three concepts:
//
//   - Session: a logical conversation thread the consumer addresses by ID.
//     Persists across HTTP calls so a chat-style consumer can continue
//     where it left off.
//   - Run:     one POST /v1/runs invocation. May iterate through multiple
//     model→tool→model cycles inside the same run.
//   - Event:   one streamed datum from the loop (text, tool_call,
//     tool_result, usage, ...). Append-only.
//
// Sessions have many runs. Runs have many events. The full transcript of
// a session is its events in seq order across all its runs.
package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/teamspec"
)

// MintChannelMessageID returns a fresh channel-message id that's
// monotonic-by-publish-time AND globally unique. Format:
// "msg_<16-hex unixNanos><8-hex rand>" — 24 hex chars after the
// prefix. Sortable lexicographically by publish time within the
// resolution of a single nanosecond; the 4-byte random suffix
// collision-protects same-nanosecond publishes.
//
// The lex-order-matches-publish-time invariant holds while
// uint64(UnixNano) fits in 16 hex digits — true through year 2262
// (then the value overflows 17 hex digits and the %016x padding
// breaks the lex ordering). The cursor regression check in
// ChannelAck relies on this; any future format change must preserve
// the property or update the comparison.
//
// Why not ULID: adding an external dep for one purpose is bigger
// than the ~10 lines we save. The format is intentionally
// inspect-friendly — operators can eyeball "this message was
// published before that one" from the hex prefix.
func MintChannelMessageID(t time.Time) string {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	return fmt.Sprintf("msg_%016x%s", uint64(t.UnixNano()), hex.EncodeToString(buf[:]))
}

// NewRunID mints a run id for RunIdentity.ID: "r_" and 16 random bytes in
// hex, the shape the postgres store mints (the sqlite store's are shorter;
// both read any).
func NewRunID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "r_" + hex.EncodeToString(b[:])
}

// ChannelHeldVisibleAt is the reserved `visible_at` instant a message on a
// HELD channel carries — the storage marker for "stored, but not deliverable
// until someone releases it".
//
// WHY A RESERVED INSTANT RATHER THAN A `held` COLUMN. Every channel read
// already filters `visible_at <= now`, so a held row is withheld by machinery
// that exists — subscribe, peek, await and any read path added later, without
// each one having to remember. A boolean column would need its own predicate
// on every one of those queries, and a query that FORGETS it delivers a
// message that was supposed to be stopped. The two designs fail in opposite
// directions and only one of them is safe: a missed sentinel keeps a message
// hidden, a missed column releases it.
//
// The instant is far enough out that no real deferred publish reaches it, and
// short of 2262 so UnixNano does not overflow int64 (the same bound
// MintChannelMessageID's lex-order invariant depends on). It is RESERVED: a
// caller that names this exact instant as a deliver_at gets hold semantics,
// which is the documented behaviour, not an accident.
func ChannelHeldVisibleAt() time.Time {
	return time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC)
}

// IsChannelHeld reports whether a visible_at marks a held message. Exact
// equality on the reserved instant — a deferred publish one nanosecond off is
// an ordinary deferred publish and delivers on its own.
func IsChannelHeld(visibleAt time.Time) bool {
	return visibleAt.Equal(ChannelHeldVisibleAt())
}

// ChannelHookHeldVisibleAt is the reserved `visible_at` of a message awaiting
// its channel's hooks: stored, invisible to every read, until the hook chain
// releases or drops it. A second instant rather than the Hold one, for two
// reasons. The operator's release (ChannelRelease) takes messages at the Hold
// instant, so sharing it would let an operator release a message no hook had
// decided. And the hook worker must tell "awaiting a hook" from "held for an
// operator" without a predicate a query could forget. A message on a channel
// with both hooks and a hold waits here first, and goes to the Hold instant
// when its hooks release it.
func ChannelHookHeldVisibleAt() time.Time {
	return time.Date(2200, 1, 2, 0, 0, 0, 0, time.UTC)
}

// IsChannelHookHeld reports whether a visible_at marks a message awaiting its
// channel's hooks.
func IsChannelHookHeld(visibleAt time.Time) bool {
	return visibleAt.Equal(ChannelHookHeldVisibleAt())
}

// IsChannelReservedVisibleAt reports whether a visible_at is either reserved
// instant: a marker, not a delivery time.
func IsChannelReservedVisibleAt(visibleAt time.Time) bool {
	return IsChannelHeld(visibleAt) || IsChannelHookHeld(visibleAt)
}

// EncodeChannelCursor renders a (visible_at, msg_id) tuple as the
// opaque cursor token agents receive. Format:
//
//	cur_<16hex-visible_at-unixNanos>_<msg_id>
//
// Lex-sortable by visible_at (16 hex digits cover unixNanos through
// year 2262) and then by msg_id within the same nanosecond. The
// `cur_0` sentinel (for replay-from-oldest) is the one input that
// never round-trips through this function — callers check it
// upstream.
//
// v0.8.6: this format REPLACES the v0.8.4 `msg_<hex>` cursor shape.
// Legacy cursors are wiped by the 0005_channel_visible_at migration;
// agents that stored cursors externally will see a one-shot
// replay-from-oldest on first subscribe after the upgrade.
func EncodeChannelCursor(visibleAt time.Time, msgID string) string {
	if msgID == "" {
		return ""
	}
	return fmt.Sprintf("cur_%016x_%s", uint64(visibleAt.UnixNano()), msgID)
}

// ChannelPeekNextCursor is where the peek after one that read msgs from
// fromCursor starts: past the last message, or the same place when nothing was
// there. Never empty, so a reader can keep it and ask again. It is only
// returned; nothing is committed.
func ChannelPeekNextCursor(msgs []ChannelMessage, fromCursor string) string {
	if n := len(msgs); n > 0 {
		return EncodeChannelCursor(msgs[n-1].VisibleAt, msgs[n-1].ID)
	}
	if fromCursor == "" {
		return "cur_0"
	}
	return fromCursor
}

// DecodeChannelCursor parses a cursor token into its (visible_at,
// msg_id) tuple. Returns (zero-time, "", true) for "cur_0" and the
// empty string (both interpreted as "from oldest non-expired"); the
// last return reports the "from-oldest" sentinel form so callers can
// skip the WHERE-tuple clause entirely.
//
// Malformed cursors return an error so the tool layer surfaces a
// clear "invalid cursor" rejection rather than treating garbage as
// "from oldest". Every such error wraps ErrChannelCursorInvalid.
func DecodeChannelCursor(token string) (visibleAt time.Time, msgID string, fromOldest bool, err error) {
	if token == "" || token == "cur_0" {
		return time.Time{}, "", true, nil
	}
	const prefix = "cur_"
	if len(token) < len(prefix)+16+1 || token[:len(prefix)] != prefix {
		return time.Time{}, "", false, fmt.Errorf("%w %q: expected `cur_<16hex>_<msg_id>` or `cur_0`", ErrChannelCursorInvalid, token)
	}
	hex16 := token[len(prefix) : len(prefix)+16]
	if token[len(prefix)+16] != '_' {
		return time.Time{}, "", false, fmt.Errorf("%w %q: missing `_` after timestamp", ErrChannelCursorInvalid, token)
	}
	msgID = token[len(prefix)+16+1:]
	if msgID == "" {
		return time.Time{}, "", false, fmt.Errorf("%w %q: empty msg_id", ErrChannelCursorInvalid, token)
	}
	// msg_id format check: MintChannelMessageID produces exactly
	// `msg_<16hex-unixNanos><8hex-rand>` = 4 + 24 = 28 chars. Without
	// this guard, a cursor like `cur_<vh>_msg_<hex>_junk` would pass
	// the prefix check and then be stored verbatim via ChannelAck —
	// later read queries comparing tuple (visible_at, msg_id) against
	// the bogus suffix would find no rows and the subscriber would
	// silently stall forever. Accept only the well-formed shape.
	const msgIDLen = 4 + 16 + 8 // "msg_" + nanos-hex + rand-hex
	if len(msgID) != msgIDLen || msgID[:4] != "msg_" {
		return time.Time{}, "", false, fmt.Errorf("%w %q: malformed msg_id %q (want `msg_<24hex>`)", ErrChannelCursorInvalid, token, msgID)
	}
	for i := 4; i < len(msgID); i++ {
		c := msgID[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return time.Time{}, "", false, fmt.Errorf("%w %q: msg_id contains non-hex char", ErrChannelCursorInvalid, token)
		}
	}
	var nanos uint64
	if _, err := fmt.Sscanf(hex16, "%016x", &nanos); err != nil {
		return time.Time{}, "", false, fmt.Errorf("%w %q: timestamp parse: %w", ErrChannelCursorInvalid, token, err)
	}
	return time.Unix(0, int64(nanos)), msgID, false, nil
}

// Session is a logical conversation thread.
type Session struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenant_id"`
	Agent     string    `json:"agent"`
	CreatedAt time.Time `json:"created_at"`
	// UserID binds the session to a user (v0.4+). Empty for legacy
	// rows that pre-date the column. Caller-supplied at session
	// creation; sub-agent sessions inherit the parent's value.
	UserID string `json:"user_id,omitempty"`

	// Retention is the session's retention mode: "" or retentionmode.None. A
	// retentionmode.None session holds one no-trace run and is never continued.
	// Written by CreateRun, with the run row, when the run has a mode; read
	// by GetSession only.
	Retention string `json:"retention,omitempty"`

	// --- RFC BE: human/organizational chat metadata. ---
	// A "chat" is a session; these give it a human handle for the History
	// tool's browse/search/annotate surface. All additive + nullable — legacy
	// rows read the zero value. Never a secret.

	// Title / Description are the human-authored labels (History op=rename /
	// annotate). Empty = never set.
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	// Tags is a free-form label set, stored as a JSON array in sessions.tags.
	// nil = the column is NULL (never set); a non-nil empty slice round-trips
	// as an explicit empty set. Encoded via EncodeTags / DecodeTags.
	Tags []string `json:"tags,omitempty"`
	// Pinned floats the chat to the top of a listing (pinned-first ordering).
	Pinned bool `json:"pinned,omitempty"`
	// ArchivedAt marks a reversible soft-hide (History op=archive) — excluded
	// from listings by default. Zero time = not archived. Distinct from the
	// RFC AV retention pruner, which hard-deletes.
	ArchivedAt time.Time `json:"archived_at,omitempty"`
	// Summary is the cached recap of the chat (History op=recap), refreshed
	// idempotently; SummaryUpdatedAt stamps when it was last written. Zero
	// time = no recap yet.
	Summary          string    `json:"summary,omitempty"`
	SummaryUpdatedAt time.Time `json:"summary_updated_at,omitempty"`
}

// RunStatus is the terminal state of a run, "running" while it's still in
// flight, "queued" while it waits for a run slot (RFC EI P3), or "configured"
// for a created-but-not-started draft (RFC DI D5).
// Transitions: configured → running (StartConfiguredRun) or the row is
// deleted (DeleteConfiguredRun, the expiry sweep); configured → queued
// (QueueConfiguredRun) when its start has to wait; queued → running
// (StartQueuedRun); running or queued → (completed | failed | cancelled |
// rejected). FinishRun moves only running and queued rows, so it cannot end a
// draft by accident.
type RunStatus string

const (
	RunConfigured RunStatus = "configured"
	// RunQueued: accepted, waiting for a run slot. It has no loop and no
	// heartbeat yet, which is why it is not "running": the stale-run sweeper
	// fails a running row that stops heartbeating.
	RunQueued    RunStatus = "queued"
	RunRunning   RunStatus = "running"
	RunCompleted RunStatus = "completed"
	RunFailed    RunStatus = "failed"
	RunCancelled RunStatus = "cancelled"
	// RunRejected: a run held for review whose reviewer rejected it without
	// feedback (RFC DJ). Terminal, like cancelled — the work was done and
	// refused, not failed.
	RunRejected RunStatus = "rejected"
)

// RunStatuses is every status a run row can hold — what a run listing's
// status filter is validated against, so an unknown value is refused rather
// than read as a filter that matches nothing.
var RunStatuses = []RunStatus{RunConfigured, RunQueued, RunRunning, RunCompleted, RunFailed, RunCancelled, RunRejected}

// IsRunStatus reports whether s is one of RunStatuses.
func IsRunStatus(s RunStatus) bool {
	for _, k := range RunStatuses {
		if s == k {
			return true
		}
	}
	return false
}

// RunStatusFilter is a run listing's status filter as the distinct, non-empty
// values a store matches with IN (…). Empty entries are dropped, so a filter
// of only "" — what a caller passing no status sends — is no filter.
func RunStatusFilter(statuses []RunStatus) []string {
	var out []string
	for _, st := range statuses {
		if st != "" && !slices.Contains(out, string(st)) {
			out = append(out, string(st))
		}
	}
	return out
}

// WebhookRetakeRunStatuses are the statuses of a run whose held webhook
// delivery keys the next delivery of the same event takes over: the run did
// not handle the event. A run that completed, was cancelled or was rejected
// by its reviewer (work done and refused), or whose row is gone, keeps its
// keys held.
var WebhookRetakeRunStatuses = []RunStatus{RunFailed}

// WebhookUnregisteredClaimGrace is how long a dedup_key claim whose run has
// not been linked to it (WebhookDeliveryLinkRun) is left to its delivery's
// setup before the event's next delivery may look at it again
// (WebhookDeliveryClaimRun). A run links itself as it registers — queued
// runs included, at queue time — which takes seconds; the grace is far past
// that. Past it the claim is adopted by the run that carries its linked keys,
// if one does, and taken over otherwise.
const WebhookUnregisteredClaimGrace = 15 * time.Minute

// WebhookRunClaim is one delivery's claim of the store keys of a webhook event
// (WebhookDeliveryClaimRun).
type WebhookRunClaim struct {
	// Keys are claimed all or none, the event's key first.
	Keys []string
	// Now is the claim's time; it is held until ExpiresAt.
	Now, ExpiresAt time.Time
	// RunKey and RunAltKey are the idempotency_key and delivery_alt_key the
	// delivery's run will carry ("" for none): what links the claim to a run
	// that registered but was never linked to it.
	RunKey, RunAltKey string
}

// WebhookRunClaimResult is a claim's outcome.
type WebhookRunClaimResult struct {
	// Claimed: every key is this claim's, under ClaimID — the fencing token
	// WebhookDeliveryLinkRun and WebhookDeliveryReleaseClaim take.
	Claimed bool
	ClaimID string
	// Holder is, on a refusal, the run linked to the key that refused it,
	// "" when that claim's run is not linked yet.
	Holder string
}

// TerminalRunStatuses are the statuses a run ends in. Every reader that asks
// "has this run finished?" — the retention and consolidation queries, the
// ephemeral-volume sweep, the stream tail, the webhook and A2A maps — reads
// THIS list, so a new terminal status is one edit, not a census. (Adding
// `rejected` found eleven hand-written copies.)
var TerminalRunStatuses = []RunStatus{RunCompleted, RunFailed, RunCancelled, RunRejected}

// IsTerminalRunStatus reports whether s is one of TerminalRunStatuses.
func IsTerminalRunStatus(s RunStatus) bool {
	for _, t := range TerminalRunStatuses {
		if s == t {
			return true
		}
	}
	return false
}

// TerminalRunStatusArgs is TerminalRunStatuses as query arguments.
func TerminalRunStatusArgs() []any {
	out := make([]any, len(TerminalRunStatuses))
	for i, s := range TerminalRunStatuses {
		out[i] = string(s)
	}
	return out
}

// SessionFilter narrows a ListSessions query (RFC BE — the History tool's
// browse/search surface). Zero values mean "no filter on that axis":
//   - TenantID == "" → all tenants (mirrors EventFilter.TenantID; the HTTP
//     layer enforces admin-only for the cross-tenant view). Non-empty →
//     restrict to that tenant.
//   - UserID / AgentName == "" → no filter on that axis.
//   - Status == "" → any status; non-empty → only sessions whose derived
//     status (see SessionSummary.Status) matches.
//   - From / To zero-value → unbounded on that side. Both bound the session's
//     LastActivity (not created_at) so the window means "chats active in it".
//   - Tag == "" → no tag filter; non-empty → sessions carrying that exact tag.
//   - TitleContains == "" → no title filter; non-empty → case-insensitive
//     substring match on the title.
//   - ExcludeAgents empty/nil → no exclusion; non-empty → drop sessions served
//     by any of those agents.
type SessionFilter struct {
	TenantID      string
	UserID        string
	AgentName     string
	Status        RunStatus
	From, To      time.Time
	Tag           string
	TitleContains string
	// ExcludeAgents drops sessions whose serving agent is in the set — the
	// inverse of AgentName, and a SET rather than one name because the callers
	// that need it (History hiding loomcycle's maintenance agents; the
	// consolidation candidate scan) always have several. Empty = no exclusion.
	//
	// A caller passing both AgentName and ExcludeAgents containing it gets an
	// empty page; that is the honest answer to a contradictory filter, not a
	// case worth special-handling.
	ExcludeAgents []string
	// IncludePinned, when true, RESTRICTS the result to pinned sessions only
	// (the "pinned chats" view). false = no pinned filter — every session,
	// still ordered pinned-first. (Named for the view it powers; it is a
	// narrowing filter, not an additive one.)
	IncludePinned bool
	// IncludeArchived, when false (the default), EXCLUDES archived sessions;
	// true includes them alongside the rest.
	IncludeArchived bool
	// IncludeConfigured, when true, also returns sessions that hold a
	// configured (draft) run. They are left out by default because a draft's
	// session is not a chat until the draft starts — but a caller accounting for
	// everything a subject owns (erasure, the directory's count) must see them:
	// a draft holds the subject's prompt.
	IncludeConfigured bool
	ListPage
}

// SessionSummary is one row of ListSessions: a chat's metadata plus aggregates
// rolled up from its runs (RFC BE). Token/cost/run-count come from the runs
// table (RFC AV columns); Status is the session's derived status — "running" if
// any run is active, else the most recent run's terminal status ("" for a
// session with no runs yet).
type SessionSummary struct {
	SessionID    string    `json:"session_id"`
	TenantID     string    `json:"tenant_id"`
	Agent        string    `json:"agent"`
	UserID       string    `json:"user_id,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	LastActivity time.Time `json:"last_activity"`
	RunCount     int       `json:"run_count"`

	Title       string   `json:"title,omitempty"`
	Description string   `json:"description,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Pinned      bool     `json:"pinned,omitempty"`
	Archived    bool     `json:"archived,omitempty"`
	Summary     string   `json:"summary,omitempty"`

	InputTokens  int64     `json:"input_tokens"`
	OutputTokens int64     `json:"output_tokens"`
	Cost         float64   `json:"cost"`
	Status       RunStatus `json:"status,omitempty"`
}

// ConsolidatableSession is one row of ConsolidatableSessions: a session whose
// runs have all reached a terminal state, plus the composite-watermark key the
// consolidator advances its cursor to. MaxCompletedAt is the max completed_at
// over the session's runs (the session's "settled at" instant); UserID /
// AgentName are the session's owner, carried so a fan-out dispatcher can group
// sessions into per-target batches without a second query.
type ConsolidatableSession struct {
	SessionID      string    `json:"session_id"`
	MaxCompletedAt time.Time `json:"max_completed_at"`
	UserID         string    `json:"user_id,omitempty"`
	AgentName      string    `json:"agent_name,omitempty"`
}

// SessionAgentMatch selects which side of an agent-name set a session query
// operates on. It exists because one caller — the chats retention sweep — needs
// to run the SAME query twice with opposite senses: once over a named set of
// agents on one schedule, once over everything else on another.
//
// It is an explicit discriminator rather than a pair of "empty means no filter"
// slices because the two empty cases must NOT behave alike, and the difference
// is destructive. Under Except an empty set is a no-op (SQL has no `NOT IN ()`,
// so the clause is skipped and every session qualifies). Under Only an empty set
// matches NOTHING: the Only arm drives a short-cutoff delete, so "the caller
// resolved no agent names" has to mean "sweep nothing", never "sweep every
// chat". A nil-vs-empty slice cannot carry that distinction — len() is 0 either
// way — so the caller states its intent in the mode.
type SessionAgentMatch string

const (
	// SessionAgentsAny ignores the name set entirely: every session qualifies.
	// This is the zero value, so a caller that does not care about the agent
	// axis gets the pre-existing unfiltered behaviour by passing nothing.
	SessionAgentsAny SessionAgentMatch = ""
	// SessionAgentsOnly returns ONLY sessions authored by one of the named
	// agents. An EMPTY name set matches nothing (see above).
	SessionAgentsOnly SessionAgentMatch = "only"
	// SessionAgentsExcept returns every qualifying session EXCEPT those authored
	// by one of the named agents. An EMPTY name set is a no-op filter.
	SessionAgentsExcept SessionAgentMatch = "except"
)

// SessionMetaPatch is a partial update to a session's RFC BE metadata. A nil
// pointer leaves that field unchanged; a non-nil pointer writes it (an empty
// string / empty slice is a legitimate "clear it" value). Archived==true stamps
// archived_at=now; false clears it. A non-nil Summary also stamps
// summary_updated_at=now.
type SessionMetaPatch struct {
	Title       *string
	Description *string
	Summary     *string
	Tags        *[]string
	Pinned      *bool
	Archived    *bool
}

// Run is one execution within a session.
type Run struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
	// Agent is the YAML-declared agent name (e.g. "qa-agent",
	// "company-researcher"). Read from the parent session via SQL JOIN
	// at read time — NOT a column on the runs table. Empty when the
	// JOIN can't resolve (e.g. a session row was manually pruned).
	Agent               string    `json:"agent,omitempty"`
	Status              RunStatus `json:"status"`
	StartedAt           time.Time `json:"started_at"`
	CompletedAt         time.Time `json:"completed_at,omitempty"`
	StopReason          string    `json:"stop_reason,omitempty"`
	InputTokens         int       `json:"input_tokens"`
	OutputTokens        int       `json:"output_tokens"`
	CacheCreationTokens int       `json:"cache_creation_input_tokens,omitempty"`
	CacheReadTokens     int       `json:"cache_read_input_tokens,omitempty"`
	// CacheWriteLongTokens is the long-TTL part of CacheCreationTokens
	// (RFC IL), priced at cache_write_long.
	CacheWriteLongTokens int    `json:"cache_write_long_tokens,omitempty"`
	Model                string `json:"model,omitempty"`
	// Provider is the provider ID that ACTUALLY served the final
	// successful iteration of this run. Distinct from the
	// yaml-configured provider when v0.8.2 runtime fallback engaged
	// mid-run (e.g., anthropic-oauth-dev → ollama after a 429).
	// Empty for pre-v0.12.7-telemetry runs and for runs that never
	// completed an iteration.
	Provider string `json:"provider,omitempty"`
	ErrorMsg string `json:"error,omitempty"`

	// v0.4 tracking + cancel fields. All optional/nullable for
	// back-compat with rows created before the columns landed.

	// AgentID is the caller-supplied (or loomcycle-generated)
	// tracking handle. Distinct from SessionID — agent_id is
	// per-run, session_id is per-conversation-thread. Used as the
	// addressable identifier for the cancel/get/list endpoints.
	AgentID string `json:"agent_id,omitempty"`
	// ParentAgentID is set on sub-agent runs to the spawning
	// agent's AgentID. Drives cascade-cancel.
	ParentAgentID string `json:"parent_agent_id,omitempty"`
	// ParentRunID is the direct parent run for sub-agent runs.
	// Useful for transcript stitching.
	ParentRunID string `json:"parent_run_id,omitempty"`
	// UserID is denormalised from the session for fast cancel/list
	// lookups without a session join. Set at run creation; never
	// mutated.
	UserID string `json:"user_id,omitempty"`
	// TenantID is the authoritative tenant (RFC L), denormalised at run
	// creation so tenant-scoped reads filter without a sessions JOIN.
	// Empty/"default" on legacy single-tenant rows.
	TenantID string `json:"tenant_id,omitempty"`
	// LastHeartbeatAt is updated by the loop at each iteration so
	// a future sweeper can detect crashed runs (no heartbeat for
	// > N minutes → presumed dead). Zero-time means no heartbeat
	// yet (run never reached its first iteration).
	LastHeartbeatAt time.Time `json:"last_heartbeat_at,omitempty"`

	// UserTier is the v0.8.2 user-facing-tier marker — the name of
	// the user_tier policy applied to this run for resolver overlay
	// + (PR 2) runtime fallback. Empty when the run was created
	// without a user_tier field on the request body (back-compat
	// with v0.7.x clients) OR when the operator's yaml doesn't
	// define a user_tiers block at all. Lets compliance / cost
	// retrospective queries facet by tier without grepping logs.
	UserTier string `json:"user_tier,omitempty"`

	// AgentDefID is the v0.8.5 substrate audit column — populated
	// when the parent's Agent tool call pinned a specific def_id, or
	// when an admin path resolves through agent_def_active. Empty =
	// the run resolved through static cfg.Agents only. The
	// Evaluation tool's submit op reads this to denormalise def_id
	// onto each evaluation row at write time.
	AgentDefID string `json:"agent_def_id,omitempty"`

	// PauseState is the v0.8.17 substrate marker for a run's
	// participation in the runtime-wide quiesce protocol. One of
	// PauseStateRunning (default, never paused or already resumed),
	// PauseStatePausing (operator issued POST /v1/runtime/pause; the
	// loop has not yet reached its next iteration boundary — a model or
	// tool call it is in is still finishing), or PauseStatePaused (the loop has reached an
	// iteration boundary and persisted the pause).
	//
	// The column default is "running" so existing rows back-fill
	// without surprise. The loop reads this column on resume to
	// distinguish runs that need to re-enter from runs that finished
	// during pause (status terminal already).
	PauseState string `json:"pause_state,omitempty"`

	// ReplicaID is the replica that created this run and owns its
	// live cancel handle (v0.12.2 Phase 3). NULL/empty on rows
	// created before v0.12.2 or in single-replica mode. Cross-replica
	// cancel routes via this column.
	ReplicaID string `json:"replica_id,omitempty"`

	// ParentContext is the opaque caller-tracking lineage (v0.12.x),
	// set on the root run and copied onto every sub-agent. Persisted as
	// the runs.parent_context JSON column; nil for rows created before
	// the column landed or for runs with no context. Echoed on the
	// per-agent report surfaces so a consumer can attribute a child
	// sub-agent's usage to the user-initiated request.
	ParentContext *ParentContext `json:"parent_context,omitempty"`

	// IdempotencyKey is the RFC H Decision 10 "Layer 2" durable dedup
	// key the run was created with (runs.idempotency_key). Empty on rows
	// created without one (the common case) and on pre-migration rows.
	// Round-trips on read so a deduped caller can look up the winning run
	// and confirm the key. Not a secret.
	IdempotencyKey string `json:"idempotency_key,omitempty"`

	// DeliveryAltKey is the run's second durable dedup key
	// (runs.delivery_alt_key): a webhook delivery that has two identities
	// persists the one not in IdempotencyKey here. Empty on runs created
	// without one and on pre-migration rows. Not a secret.
	DeliveryAltKey string `json:"delivery_alt_key,omitempty"`

	// Interactive marks a persistent interactive run (F42 / RFC X Phase 2):
	// it parks at end_turn (awaiting_input) instead of terminating. Stamped
	// at CreateRun from the run request's `interactive` flag and persisted
	// (runs.interactive) so a snapshotted + restored paused run can be
	// re-dispatched on another instance with the correct park-vs-complete
	// semantics. false on legacy rows + batch runs.
	Interactive bool `json:"interactive,omitempty"`

	// OperatorKeyRestricted is the RFC AX negative permission bit (RFC AX §2):
	// true = this run may NOT use the operator's host provider key. Persisted to
	// runs.operator_key_restricted and restored on resume. false = allowed (the
	// zero value), so legacy rows + every unstamped path fail OPEN.
	OperatorKeyRestricted bool `json:"operator_key_restricted,omitempty"`

	// Isolated is the RFC BX P2b confinement bit: true = this run belongs to an
	// isolated member (a substrate:user principal). Persisted to runs.isolated and
	// restored on resume so a snapshotted / crash-recovered run keeps its data-
	// scope confinement without the original principal on ctx (the same reason
	// operator_key_restricted rides the row). false on legacy rows + every
	// unstamped path (fail-open).
	Isolated bool `json:"isolated,omitempty"`

	// CredentialsNoUserScope: a $cred: reference this run resolves is looked
	// up for its agent and tenant only, never in UserID's own scope — a run a
	// trigger started without the right to act as its user. Persisted to
	// runs.credentials_no_user_scope and restored on resume, which has no
	// trigger to re-derive it from. false on legacy rows.
	CredentialsNoUserScope bool `json:"credentials_no_user_scope,omitempty"`

	// CredentialLend is what this sub-run was lent by its parent at its start
	// (RFC IK): the parent agent, the child agent and the credential names.
	// Persisted to runs.credential_lend and restored on resume and snapshot
	// restore. nil for none, as on every legacy row.
	CredentialLend *runident.CredentialLend `json:"credential_lend,omitempty"`
	// LendEligible: the run tree was started by a trigger with no person behind
	// it (RFC IK; runident.Identity.LendEligible). Persisted to
	// runs.lend_eligible; false on legacy rows.
	LendEligible bool `json:"lend_eligible,omitempty"`

	// Retention is the run's retention mode: "" (everything is stored) or
	// retentionmode.None (content is delivered and stored nowhere). Persisted to
	// runs.retention at creation and never changed.
	Retention string `json:"retention,omitempty"`

	// --- RFC AV: per-run cost + credential-source summary. ---
	// Cost is nil when the run was never priced (legacy rows, or an unknown
	// model absent from the pricing table). CredentialSource is the primary key
	// source ("operator"|"tenant"|"user"); the exact per-call split lives in
	// token_usage. All optional/nullable for back-compat with pre-RFC-AV rows.
	Cost              *float64 `json:"cost,omitempty"`
	CostCurrency      string   `json:"cost_currency,omitempty"`
	CredentialSource  string   `json:"credential_source,omitempty"`
	CredentialScopeID string   `json:"credential_scope_id,omitempty"`

	// TraceID is the OpenTelemetry trace the run's span recorded, so an
	// operator can go from a run to its trace. Empty when tracing was off or
	// the trace was not sampled (nothing was exported to link to).
	TraceID string `json:"trace_id,omitempty"`

	// RunConfig is the run's own configuration record (RFC DD): the values this
	// run was started with, as opposed to what its definition says today.
	// Opaque to the store on purpose — internal/config imports internal/store,
	// so the shape cannot live here, and the store's job is to persist it, not
	// to interpret it. nil on legacy rows and on runs that overrode nothing.
	//
	// Tagged like every sibling for consistency; no wire surface marshals a
	// store.Run directly — HTTP, gRPC and the connector each convert to their
	// own shape — so this is not an API addition.
	RunConfig json.RawMessage `json:"run_config,omitempty"`

	// Result is the run's answer (RFC DI): what the model finished with —
	// stop reason, final text, the stateful Σ, and the error when it failed.
	// Written once, in the same UPDATE that makes the run terminal, so a
	// reader never sees a finished run without it. Opaque JSON for the same
	// reason RunConfig is. nil while running, on legacy rows, and on the
	// paths that end a run with nothing to report (an owner replica declared
	// dead). It lives and dies with the session's transcript: retention and
	// subject erasure remove the run row with its events.
	Result json.RawMessage `json:"result,omitempty"`
}

// PauseState constants — the wire string values stored in runs.pause_state.
// Validation lives at the Store boundary (SetRunPauseState refuses unknown
// values) so the loop and HTTP handlers can rely on these being the only
// possible reads.
const (
	PauseStateRunning = "running" // default; the run is executing or already finished
	PauseStatePausing = "pausing" // pause requested; loop is winding down to an iteration boundary
	PauseStatePaused  = "paused"  // loop reached the boundary and persisted; awaiting resume
)

// EventFilter narrows a ListEvents query. Zero values mean "no
// filter on this dimension":
//   - Type == ""  → all event types
//   - From / To zero-value time.Time → unbounded on that side
//
// Use From + To together for a window; either alone is supported.
type EventFilter struct {
	Type string
	From time.Time
	To   time.Time
	// TenantID, when non-empty, restricts the result to events whose owning
	// session belongs to that tenant (RFC AS — tenant-scoped audit). The events
	// table carries no tenant column, but events.session_id is NOT NULL and
	// sessions.tenant_id is the event's tenant, so ListEvents JOINs sessions
	// when this is set. Empty = no tenant filter (every tenant — the admin view).
	TenantID string
	// UserID, when non-empty, further restricts the result to events whose
	// owning session belongs to that user: a member's audit view holds only its
	// own conversations. Same JOIN as TenantID. Empty = every user.
	UserID string
	ListPage
}

// Event is one streamed datum, persisted append-only. Payload is the JSON
// representation of the loop's providers.Event so we never lose typed
// fields when reading back; the API package re-decodes it on replay.
type Event struct {
	Seq       int64     `json:"seq"`
	SessionID string    `json:"session_id"`
	RunID     string    `json:"run_id"`
	Timestamp time.Time `json:"ts"`
	Type      string    `json:"type"`
	Payload   []byte    `json:"-"` // raw JSON; emit via custom marshalling at the API edge
}

// MemoryChangeType names a kind of change in the CDC feed (RFC CD Part C).
type MemoryChangeType string

const (
	MemoryChangeSet          MemoryChangeType = "memory.set"
	MemoryChangeDelete       MemoryChangeType = "memory.delete"
	MemoryChangeScopeDeleted MemoryChangeType = "memory.scope_deleted"
	DocumentChangeUpdated    MemoryChangeType = "document.chunk.updated"
	DocumentChangeDeleted    MemoryChangeType = "document.chunk.deleted"
	// DocumentEdgesChanged is a statement (a chunk_edges row in SQL Memory)
	// written, ruled on or removed (RFC FV §2). Links are not memory keys, so the
	// CDC decorator never sees them: the Document tool appends this row itself,
	// one per endpoint document, and only through a store that captures changes.
	DocumentEdgesChanged MemoryChangeType = "document.edges.changed"
)

// MemoryChange is one row in the change-data-capture feed (RFC CD Part C),
// emitted by the CDC store decorator after a successful memory/document write
// when LOOMCYCLE_MEMORY_CHANGES_ENABLED. It is VALUE-FREE: it names WHAT
// changed (the coordinate), not the value — a subscriber pulls the current
// value via the data API. Seq is a per-store monotonic cursor (the same model
// as run events / GetRunEventsSince). ChunkID is set for document.* changes
// (derived from the reserved doc.chunk:<id> key); Key is set for plain memory
// changes.
//
// DocumentID is the document a document.* change belongs to, stamped when the
// write happened (RFC FV §1) — never resolved when the row is read, because by
// then a deleted chunk's row is gone, and a deletion is the change a reader
// most needs placed. "" when the writer did not say (a non-document caller, an
// orphan body, every row written before the column existed).
type MemoryChange struct {
	Seq        int64            `json:"seq"`
	TenantID   string           `json:"tenant,omitempty"`
	Type       MemoryChangeType `json:"type"`
	Scope      MemoryScope      `json:"scope"`
	ScopeID    string           `json:"scope_id"`
	Key        string           `json:"key,omitempty"`
	ChunkID    string           `json:"chunk_id,omitempty"`
	DocumentID string           `json:"document_id,omitempty"`
	At         time.Time        `json:"at"`
}

// changeDocumentKey carries the document a write belongs to (RFC FV §1).
type changeDocumentKey struct{}

// WithChangeDocument returns ctx naming docID as the document the chunk-body
// write made under it belongs to. The CDC decorator copies it onto the change
// row; nothing else reads it, and a plain store ignores it. Stamp it AT the
// write, not around a whole operation: a ctx that reaches a write to another
// document would file that change under the wrong one.
func WithChangeDocument(ctx context.Context, docID string) context.Context {
	return context.WithValue(ctx, changeDocumentKey{}, docID)
}

// ChangeDocumentFrom returns the document WithChangeDocument put on ctx, or "".
func ChangeDocumentFrom(ctx context.Context) string {
	id, _ := ctx.Value(changeDocumentKey{}).(string)
	return id
}

// Usage is one run's aggregated token accounting, computed by the loop and
// passed to FinishRun.
type Usage struct {
	InputTokens         int
	OutputTokens        int
	CacheCreationTokens int
	CacheReadTokens     int
	// CacheWriteLongTokens is the long-TTL part of CacheCreationTokens.
	CacheWriteLongTokens int
	Model                string
	// Provider is the resolver-active provider ID at the final
	// successful iteration. Carried alongside Model so downstream
	// consumers see "actually served by" rather than guess from
	// model-name conventions. Differs from agent yaml when v0.8.2
	// fallback engaged.
	Provider string

	// --- RFC AV: per-run cost + credential-source summary ---
	// Cost is the run's computed money cost; CostCurrency names its unit
	// (e.g. "USD"). An empty CostCurrency ⇒ the run was not priced (unknown
	// model in the pricing table) and Cost is persisted as NULL, distinct
	// from a genuine zero cost (mock / code-js, which carry a currency).
	Cost         float64
	CostCurrency string
	// CredentialSource is the run's primary key source: "operator" (host key)
	// or "tenant"/"user" when an RFC AR override paid. CredentialScopeID is the
	// override owner. Best-effort per-run summary; the exact per-call split
	// lives in token_usage.
	CredentialSource  string
	CredentialScopeID string

	// Result is written to runs.result by FinishRun (RFC DI). It rides the
	// terminal summary FinishRun already takes, rather than a second write,
	// so the row becomes terminal and gains its answer in ONE statement. nil
	// writes NULL — the deliberate value for a finish with nothing to report.
	Result json.RawMessage
}

// TokenUsageRow is one LLM call's usage + cost, the append-only per-call ledger
// beneath the runs summary (RFC AV). One row is written per EventUsage. It holds
// no secrets — token counts, provider/model, the owning credential scope id
// (already non-secret, like user_id), and the computed/provider-reported cost.
type TokenUsageRow struct {
	// RunID, SessionID, AgentID and ParentRunID are all empty for a call made
	// outside any run (a decision asked over the API): the row is charged to
	// TenantID and UserID alone. Every reader must handle that row.
	RunID       string
	SessionID   string
	TenantID    string
	UserID      string
	AgentID     string
	ParentRunID string
	// Iteration is the 0-based call index within the run (ordering + dedup).
	Iteration int

	Provider string
	Model    string
	// CredentialSource is "operator" | "tenant" | "user"; CredentialScopeID is
	// the override owner ("" for operator / tenant scope).
	CredentialSource  string
	CredentialScopeID string

	InputTokens         int
	OutputTokens        int
	CacheCreationTokens int
	CacheReadTokens     int
	// CacheWriteLongTokens is the long-TTL part of CacheCreationTokens
	// (RFC IL), priced at cache_write_long.
	CacheWriteLongTokens int

	// Cost is the call's money cost; CostCurrency its unit. An empty currency
	// ⇒ unpriced (unknown model) → Cost stored NULL, distinct from a zero cost.
	Cost         float64
	CostCurrency string

	TS time.Time

	// How long the call took, in milliseconds (RFC DT): wall time, time to the
	// first event, and the phases a driver reported (model load, prompt eval,
	// generation, unaccounted queue time). 0 = not measured, stored NULL — a
	// row from before timing existed reads back as all zeros.
	DurationMs int64
	TTFTMs     int64
	LoadMs     int64
	PrefillMs  int64
	DecodeMs   int64
	QueueMs    int64

	// Purpose is what the call was for: UsagePurposeChat (a model call made by
	// the loop or a side call — every row before transcription existed),
	// UsagePurposeOCR, UsagePurposeSTT or UsagePurposeTTS. "" is written as
	// chat. A row of any purpose counts its tokens against the budgets the
	// same way; an STT or TTS row carries seconds (and TTS characters)
	// instead of tokens.
	Purpose string
	// AudioSeconds is the length of the audio an STT call transcribed or a
	// TTS, sound or music generation call produced, the unit a per-minute
	// price is computed from. 0 on every other row.
	AudioSeconds float64
	// InputChars is the characters a TTS call sent to the speech engine, the
	// unit a per-million-characters price is computed from. 0 on every other
	// row, and on every row written before it existed.
	InputChars int64
	// Pieces is how many pictures, sounds or songs a generation call made
	// (RFC IT), the unit a per-piece price is computed from. 0 on every other
	// row, and on every row written before it existed.
	Pieces int64

	// Tier is the model tier the call was resolved through ("low", "middle",
	// "high", …), UsageTierPinned for an agent that names its model, "" when
	// unknown (a row from before tiers were recorded, or a call with no agent
	// behind it). UserTier is the run's user tier, "" when it has none. Both
	// are kept by the archive, so a tier report reaches past the detail window.
	Tier     string
	UserTier string

	// FunctionKey is the parent_context.function_key of the run the call was
	// charged to (RFC HZ): the caller's own name for the piece of work, set on
	// the root run and inherited by its sub-agents. "" for a call charged to no
	// run, a run that set none, and every row from before it was recorded. The
	// archive keeps it, so a report by it reaches past the detail window.
	FunctionKey string

	// Origin is where the call came from: UsageOriginApp for a call a
	// workspace program made through its run (RFC IO §5.1), "" for every
	// other call and every row from before it was recorded. The archive
	// keeps it apart, as it does the function key.
	Origin string
}

// UsageOriginApp is TokenUsageRow.Origin for a call a workspace program made
// through its run (RFC IO): an embedding, a rerank, a model call.
const UsageOriginApp = "app"

// UsageTierPinned is TokenUsageRow.Tier for a call whose agent names its
// provider and model instead of a tier, and for a gateway call that names a
// model.
const UsageTierPinned = "pinned"

// The values TokenUsageRow.Purpose takes. A new purpose is added, never a
// renamed one: the value is stored on every row and is a usage-report
// dimension clients group by.
const (
	UsagePurposeChat = "chat"
	UsagePurposeOCR  = "ocr"
	UsagePurposeSTT  = "stt"
	UsagePurposeTTS  = "tts"

	// A raw model call through the LLM gateway, made with no run.
	UsagePurposeGateway = "gateway"
	// The model calls of a run of an `internal:` agent — today the memory
	// consolidation pass and the extractor runs it spawns.
	UsagePurposeConsolidation = "consolidation"
	// The rerank a Memory or Document search runs over its candidates.
	UsagePurposeRerank = "rerank"
	// A Decision tool call or a POST /v1/_decide.
	UsagePurposeDecision = "decision"
	// A compaction summary (manual, automatic or an agent's own request).
	UsagePurposeCompaction = "compaction"
	// A recap: a chat's short summary, or a run's reasoning recap.
	UsagePurposeRecap = "recap"
	// A suggested next message: one call at an interactive run's park that
	// predicts what the operator will type (RFC IS).
	UsagePurposeSuggest = "suggest"
	// Document unit generation (memory.unit_generator).
	UsagePurposeUnitGeneration = "unit_generation"
	// Describing a Document's image with a vision model.
	UsagePurposeImageDescription = "image_description"
	// Document op=classify's model step (memory.classifier).
	UsagePurposeClassify = "classify"
	// An embedder call: memory and document writes, search queries, re-embeds
	// and the /v1/embeddings gateway. Carries the characters sent, and the
	// tokens when the provider reported them.
	UsagePurposeEmbedding = "embedding"
	// A Media tool call that made pictures or vector pictures, sounds, or
	// music (RFC IT). Carries the pieces made, the tokens when the engine
	// reported them, and for the last two the seconds of audio.
	UsagePurposeImageGeneration = "image_generation"
	UsagePurposeSoundGeneration = "sound_generation"
	UsagePurposeMusicGeneration = "music_generation"
)

// The two classes a purpose belongs to. Foreground is what a person or a
// caller asked a model for; background is what the runtime asked a model for
// in order to serve it.
const (
	UsageClassForeground = "foreground"
	UsageClassBackground = "background"
)

// usagePurposeClass is every purpose a ledger row may carry, with its class.
// It is the only list of them: NormalizeUsageRow refuses a purpose missing
// here, and a report's class is read from it rather than stored, so the two
// cannot disagree.
var usagePurposeClass = map[string]string{
	UsagePurposeChat:             UsageClassForeground,
	UsagePurposeGateway:          UsageClassForeground,
	UsagePurposeOCR:              UsageClassBackground,
	UsagePurposeSTT:              UsageClassBackground,
	UsagePurposeTTS:              UsageClassBackground,
	UsagePurposeConsolidation:    UsageClassBackground,
	UsagePurposeRerank:           UsageClassBackground,
	UsagePurposeDecision:         UsageClassBackground,
	UsagePurposeCompaction:       UsageClassBackground,
	UsagePurposeRecap:            UsageClassBackground,
	UsagePurposeSuggest:          UsageClassBackground,
	UsagePurposeUnitGeneration:   UsageClassBackground,
	UsagePurposeImageDescription: UsageClassBackground,
	UsagePurposeClassify:         UsageClassBackground,
	UsagePurposeEmbedding:        UsageClassBackground,
	UsagePurposeImageGeneration:  UsageClassBackground,
	UsagePurposeSoundGeneration:  UsageClassBackground,
	UsagePurposeMusicGeneration:  UsageClassBackground,
}

// usageAudioPurposes are the purposes whose rows carry audio seconds, and
// usagePiecePurposes those whose rows carry pieces.
var (
	usageAudioPurposes = map[string]bool{UsagePurposeSTT: true, UsagePurposeTTS: true,
		UsagePurposeSoundGeneration: true, UsagePurposeMusicGeneration: true}
	usagePiecePurposes = map[string]bool{UsagePurposeImageGeneration: true,
		UsagePurposeSoundGeneration: true, UsagePurposeMusicGeneration: true}
)

// UsagePurposeClass returns the class of a purpose, and false for a purpose no
// ledger row may carry.
func UsagePurposeClass(purpose string) (string, bool) {
	c, ok := usagePurposeClass[purpose]
	return c, ok
}

// NormalizeUsageRow returns the purpose and audio seconds a ledger insert
// writes for row: an empty purpose is chat, and an unknown purpose, a
// negative or non-finite second count, a negative character or piece count,
// seconds on a purpose that has no audio (chat, ocr), characters on any
// purpose but tts and embedding or pieces on one that generates nothing is
// refused. InputChars and Pieces, once accepted, are written as given. Both
// backends call it, so a row neither of them could read back, or one whose
// units contradict its purpose, never reaches either table.
func NormalizeUsageRow(row TokenUsageRow) (purpose string, audioSeconds float64, err error) {
	purpose = row.Purpose
	switch purpose {
	case "":
		purpose = UsagePurposeChat
	default:
		if _, ok := usagePurposeClass[purpose]; !ok {
			return "", 0, fmt.Errorf("usage row: unknown purpose %q", row.Purpose)
		}
	}
	s := row.AudioSeconds
	if s < 0 || math.IsNaN(s) || math.IsInf(s, 0) {
		return "", 0, fmt.Errorf("usage row: audio seconds %v is not a duration", s)
	}
	if s != 0 && !usageAudioPurposes[purpose] {
		return "", 0, fmt.Errorf("usage row: a %s row carries no audio seconds", purpose)
	}
	if row.InputChars < 0 {
		return "", 0, fmt.Errorf("usage row: input characters %d is negative", row.InputChars)
	}
	if row.InputChars != 0 && purpose != UsagePurposeTTS && purpose != UsagePurposeEmbedding {
		return "", 0, fmt.Errorf("usage row: a %s row carries no input characters", purpose)
	}
	if row.Pieces < 0 {
		return "", 0, fmt.Errorf("usage row: pieces %d is negative", row.Pieces)
	}
	if row.Pieces != 0 && !usagePiecePurposes[purpose] {
		return "", 0, fmt.Errorf("usage row: a %s row carries no pieces", purpose)
	}
	if row.Origin != "" && row.Origin != UsageOriginApp {
		return "", 0, fmt.Errorf("usage row: unknown origin %q", row.Origin)
	}
	return purpose, s, nil
}

// TokenLimitRow is one per-scope token budget (RFC AW). Scope is
// "operator" | "tenant" | "user"; ScopeID is the tenant/subject id ("" for
// operator/tenant scope, the user subject for scope=user). SoftLimit/HardLimit
// are nullable (*int64): nil = that tier unset (the enforcement treats an unset
// tier as "no ceiling on this axis"). No secrets — scope ids are already
// non-secret (like user_id) and the amounts are integers.
type TokenLimitRow struct {
	TenantID  string
	Scope     string
	ScopeID   string
	SoftLimit *int64
	HardLimit *int64
	UpdatedAt time.Time
	UpdatedBy string
}

// RetentionOverrideRow is a timed override of an agent's no-trace mode: until
// Until, runs of Agent in TenantID are ordinary stored runs even though the
// agent's definition or the request says "none". It never lifts a mode a
// caller's token requires.
type RetentionOverrideRow struct {
	TenantID  string    `json:"tenant_id"`
	Agent     string    `json:"agent"`
	Until     time.Time `json:"until"`
	SetBy     string    `json:"set_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// UsageCounterTotal is one (tenant, user)'s tokens in a month, from the
// counters a shared ledger's writers keep.
type UsageCounterTotal struct {
	TenantID string
	UserID   string
	Tokens   int64
}

// UsageCarryRow is month-to-date token usage a snapshot restore carried in
// from another instance, one row per (tenant, user, month). Month is the UTC
// month start the tokens belong to; UserID is "" for runs with no user.
//
// It seeds the budget counters (limits.MonthToDate) and nothing else: it is not
// a ledger row, never appears in a usage report, and is never billed.
type UsageCarryRow struct {
	TenantID string
	UserID   string
	Month    time.Time
	Tokens   int64
	// Estimated is usage this instance counted against the budget without a
	// provider's report of it (a raw model call that ended before its usage
	// arrived). Added to call by call, never max-merged, and added to Tokens
	// by whatever seeds a budget counter.
	Estimated int64
	UpdatedAt time.Time
}

// UsageDimension is a whitelisted grouping axis for a usage report (RFC AV
// Phase 2). The string value maps to a token_usage column; the whitelist is the
// injection guard — a caller-supplied group_by is validated against these.
type UsageDimension string

const (
	UsageByTenant   UsageDimension = "tenant"
	UsageByUser     UsageDimension = "user"
	UsageByProvider UsageDimension = "provider"
	UsageByModel    UsageDimension = "model"
	UsageBySource   UsageDimension = "source"    // credential_source (operator|tenant|user)
	UsageByPurpose  UsageDimension = "purpose"   // what the call was for (UsagePurpose*)
	UsageByTier     UsageDimension = "tier"      // the model tier the call was resolved through
	UsageByUserTier UsageDimension = "user_tier" // the run's user tier
	// UsageByAgent is the agent that made the call. The archive keeps no agent,
	// so a report grouped or filtered by it reads the detail window only.
	UsageByAgent UsageDimension = "agent"
	// UsageByClass is foreground or background, derived from the purpose
	// (UsagePurposeClass) rather than stored.
	UsageByClass UsageDimension = "class"
	// UsageByFunctionKey is the caller's parent_context.function_key on the run
	// the call was charged to (RFC HZ). The archive keeps it.
	UsageByFunctionKey UsageDimension = "function_key"
)

// UsageFunctionKeyMaxLen bounds a function_key filter value: the field itself
// is capped at this length where a parent_context enters (connector's
// parentContextMaxFieldLen), so a longer value can match no row.
const UsageFunctionKeyMaxLen = 256

// UsageQuery filters + groups a usage report.
type UsageQuery struct {
	// TenantID scopes to one tenant; "" = all tenants (admin only — the handler
	// enforces this via principalTenantScope).
	TenantID string
	// From/To bound the window on ts (inclusive); zero = unbounded on that end.
	// The recent (token_usage) rows are bounded EXACTLY. The archived (day-
	// bucketed usage_archive) rows are bounded at DAY GRANULARITY: the `from`
	// bound is floored to its UTC day so an intra-day `from` still includes that
	// whole day's bucket (over-inclusive on the boundary day, never under). `to`
	// naturally includes the to-day (a day-start period_start <= to).
	From, To time.Time
	// GroupBy is the ordered set of dimensions to group by (validated against the
	// UsageBy* whitelist). Empty ⇒ a single grand-total row.
	GroupBy []UsageDimension
	// Bucket splits the window into UTC periods ("" = one total per group);
	// each row then carries the period's start.
	Bucket UsageBucket
	// Filters keeps only rows whose dimension holds one of the values (an
	// equality filter per dimension, values OR'd, dimensions AND'd). Keys are
	// whitelisted dimensions; values are bound parameters.
	Filters map[UsageDimension][]string
	// Top, when > 0, keeps the Top largest values of GroupBy[0] over the whole
	// window, ranked by TopBy (cost | tokens | calls; "" = cost), and folds the
	// rest into rows marked Other.
	Top   int
	TopBy string
}

// UsageAggregate is one grouped row of a usage report. Only the dimensions named
// in the query's GroupBy are populated; the rest are "".
type UsageAggregate struct {
	TenantID         string `json:"tenant_id,omitempty"`
	UserID           string `json:"user_id,omitempty"`
	Provider         string `json:"provider,omitempty"`
	Model            string `json:"model,omitempty"`
	CredentialSource string `json:"credential_source,omitempty"`
	Purpose          string `json:"purpose,omitempty"`
	Tier             string `json:"tier,omitempty"`
	UserTier         string `json:"user_tier,omitempty"`
	AgentID          string `json:"agent,omitempty"`
	Class            string `json:"class,omitempty"`
	FunctionKey      string `json:"function_key,omitempty"`

	// Period is the start of the UTC bucket the row sums, when the query asked
	// for buckets; zero (and absent from JSON) otherwise.
	Period time.Time `json:"period,omitzero"`
	// Other marks a row that folds every value of the first dimension outside
	// the query's Top; that dimension is empty on it.
	Other bool `json:"other,omitempty"`
	// InputChars is the summed characters text-to-speech and embedding calls
	// sent, the unit those calls are priced by when no token count exists.
	InputChars int64 `json:"input_chars,omitempty"`
	// Pieces is the summed pictures, sounds and songs generation calls made.
	Pieces int64 `json:"pieces,omitempty"`

	InputTokens         int64 `json:"input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_tokens"`
	CacheReadTokens     int64 `json:"cache_read_tokens"`
	// CacheWriteLongTokens is the long-TTL part of CacheCreationTokens.
	CacheWriteLongTokens int64 `json:"cache_write_long_tokens,omitempty"`

	// Cost is the summed money cost of the PRICED calls in the group; Currency is
	// the group's exact currency — UsageReport groups by cost_currency so a row is
	// never summed across currencies (mixing them would be meaningless). A group
	// with a real cost is one-per-currency; unpriced rows (currency "") group
	// together. UnpricedCalls counts calls with no cost (model absent from the
	// pricing table) so a report can surface a "pricing incomplete" signal instead
	// of silently undercounting.
	Cost          float64 `json:"cost"`
	Currency      string  `json:"currency,omitempty"`
	CallCount     int64   `json:"call_count"`
	UnpricedCalls int64   `json:"unpriced_calls"`

	// AudioSeconds is the summed audio the group's speech calls handled —
	// transcribed by speech-to-text, produced by text-to-speech — the unit
	// their per-minute price is computed from, which the token counts cannot
	// show. Group by purpose to tell the two apart. omitempty: a group with no
	// speech call sends no key, so a report over chat-only usage is
	// byte-identical to one from before transcription.
	AudioSeconds float64 `json:"audio_seconds,omitempty"`
}

// RunIdentity carries the v0.4 tracking fields a CreateRun caller can
// supply. Zero-value fields mean "no value" — implementations must
// store them as NULL (or empty string for TEXT columns) so historical
// rows remain queryable.
type RunIdentity struct {
	// ID, when set, is the new run's id, minted by the caller with NewRunID.
	// A background child is handed to its parent by id before its run starts —
	// it may wait for a concurrency slot first — so the id has to exist before
	// the row does. Empty (every other caller) = the store mints one.
	ID string
	// AgentID is the caller-supplied tracking handle, or
	// loomcycle-generated for top-level runs without a caller value
	// and for sub-agent runs (which always get a fresh ID).
	AgentID string
	// ParentAgentID is set only on sub-agent runs (the spawning
	// agent's AgentID).
	ParentAgentID string
	// ParentRunID is the direct parent run row's ID. Set with
	// ParentAgentID on sub-agent runs.
	ParentRunID string
	// UserID is denormalised from the session at run creation for
	// fast lookups without a session join. Callers SHOULD pass the
	// session's user_id here; the implementation does not enforce
	// consistency (cheaper to trust the caller than to JOIN on
	// every CreateRun).
	UserID string
	// TenantID is the authoritative tenant (RFC L), denormalised onto
	// the run row so tenant-scoped list/read queries (the Web UI's
	// per-tenant workspace) filter without a sessions JOIN. Set from the
	// run's effective tenant at creation; "" / "default" on legacy
	// single-tenant rows. The tenant-authz boundary keys on this.
	TenantID string
	// UserTier is the v0.8.2 user-tier marker captured at run
	// creation. Empty when the request didn't carry user_tier (back-
	// compat) or the operator's yaml has no user_tiers block.
	UserTier string
	// AgentDefID pins this run to a specific agent_defs row (v0.8.5).
	// Empty = the run resolved through static cfg.Agents only; non-
	// empty = parent called Agent tool with a def_id. Persisted as
	// runs.agent_def_id so the Evaluation tool can denormalise it
	// into evaluations.def_id at submit time.
	AgentDefID string
	// Model is the resolved (provider, model) decision applied at
	// run creation — written to runs.model immediately so the row is
	// queryable mid-flight, not just after FinishRun. Empty = unknown
	// at creation time (back-compat with callers that haven't been
	// updated yet). FinishRun overwrites this with the final model
	// recorded by the loop, which may differ if cross-provider
	// fallback fired mid-run.
	Model string
	// ReplicaID stamps this run with the replica that owns its live
	// cancel handle (v0.12.2 Phase 3). Empty in single-replica mode
	// (LOOMCYCLE_REPLICA_ID unset); the column stays NULL. In cluster
	// mode it routes cross-replica cancel requests to the owning
	// replica via backplane broadcast. Postgres-only; SQLite ignores.
	ReplicaID string
	// ParentContext is opaque caller-tracking lineage (v0.12.x). Set on
	// the root run and copied verbatim onto every sub-agent the Agent
	// tool spawns; persisted as runs.parent_context (JSON). nil = no
	// context (back-compat; old rows decode to nil). See ParentContext.
	ParentContext *ParentContext

	// IdempotencyKey is the optional RFC H Decision 10 "Layer 2"
	// durable dedup key. Empty (the default) = no dedup; the run is
	// created unconditionally. Non-empty = persisted to
	// runs.idempotency_key (a partial unique index); a second CreateRun
	// with the same key returns ErrDuplicateIdempotencyKey instead of
	// inserting a duplicate row. The webhook spawn path sets this to the
	// delivery id so a redelivery that survives past the in-memory
	// Layer-1 TTL — or lands on a different replica — still dedups.
	// Not a secret (safe to persist + echo).
	IdempotencyKey string

	// DeliveryAltKey is an optional second durable dedup key, persisted to
	// runs.delivery_alt_key (its own partial unique index): a second
	// CreateRun with the same value also returns ErrDuplicateIdempotencyKey.
	// The webhook receiver sets it when a delivery has two identities (its
	// delivery id and what its signature covers), so a duplicate under
	// EITHER is found by RunByDeliveryKeys on any replica. Not a secret.
	DeliveryAltKey string

	// Interactive marks a persistent interactive run (F42 / RFC X Phase 2).
	// Persisted to runs.interactive so a snapshotted + restored paused run
	// re-dispatches with the correct park-at-end_turn (vs run-to-completion)
	// semantics. false = batch run (the default).
	Interactive bool

	// OperatorKeyRestricted is the RFC AX negative permission bit captured on
	// the run at creation and persisted to runs.operator_key_restricted, so a
	// resumed / snapshot-restored run reconstructs its restriction without the
	// original principal on ctx. Additive; false on legacy rows + every path
	// that doesn't stamp it (fail-open, matching the scope's default-off gate).
	OperatorKeyRestricted bool

	// Isolated is the RFC BX P2b confinement bit captured on the run at creation
	// and persisted to runs.isolated, so a resumed / snapshot-restored run
	// reconstructs its data-scope confinement (tenant/global refused) without the
	// original substrate:user principal on ctx. Additive; false on legacy rows +
	// every unstamped path (fail-open).
	Isolated bool
	// CredentialsNoUserScope is Run.CredentialsNoUserScope, captured at
	// creation from the run identity that starts it.
	CredentialsNoUserScope bool
	// CredentialLend is Run.CredentialLend, captured at creation (RFC IK).
	CredentialLend *runident.CredentialLend
	// LendEligible is Run.LendEligible, captured at creation (RFC IK).
	LendEligible bool
	// Retention is the run's retention mode, persisted to runs.retention: ""
	// or retentionmode.None. Decided before the row is written; nothing sets it
	// afterwards. A run with a mode stamps it on its session in the same
	// write.
	Retention string
	// RunConfig is the run's configuration record, stamped at CreateRun and
	// restored verbatim on resume (RFC DD). Opaque JSON: the store persists it,
	// the caller owns its shape. nil when the run overrode nothing.
	RunConfig json.RawMessage
	// UserSlot: the run's admission counted it against its user in the
	// cluster's shared per-user counter (user_quotas). Persisted to
	// runs.user_slot by CreateRun, StartQueuedRun and StartConfiguredRun, so
	// the resume of a run whose replica stopped gives back exactly the slot it
	// took (TakeRunUserSlot). false for a sub-run, a run admitted while the
	// per-user cap was off, and every single-replica run.
	UserSlot bool
}

// RunUserSlot is what TakeRunUserSlot found on a run's row.
type RunUserSlot int

const (
	// RunUserSlotNone: the run holds no shared per-user slot — its admission
	// took none, the slot was already taken back, or there is no such row.
	RunUserSlotNone RunUserSlot = iota
	// RunUserSlotHeld: the run held one, and this call is the one that took
	// it: give it back once.
	RunUserSlotHeld
	// RunUserSlotUnrecorded: the row says nothing (written before
	// runs.user_slot existed, or restored from a snapshot); the caller decides
	// from the row's other fields. Reported once too.
	RunUserSlotUnrecorded
)

// ParentContext is the typed caller-tracking lineage attached to a run and
// propagated to all its sub-agents. It is an ALIAS for runident.ParentContext,
// not a copy: the type lives in that leaf package so the run identity carried
// on a context can hold it without importing store. Store keeps its encoding
// (EncodeParentContext / DecodeParentContext). See runident.ParentContext for
// the fields and for who owns which of them.
type ParentContext = runident.ParentContext

// WaveTask is the Starter wave a spawned run belongs to, carried on ctx from
// the walk to the run-creation seam — the same shape and the same propagation
// BoardTask uses, because it answers the same kind of question ("which larger
// thing is this run part of") and is stamped at the same place.
type WaveTask struct {
	WalkID string
	WaveID string
	Index  int
}

type waveTaskCtxKey struct{}

// WithWaveTask attaches the wave a spawn belongs to. The Starter sets it per
// spawned run; internal/api/http stamps it onto that run's ParentContext.
func WithWaveTask(ctx context.Context, w WaveTask) context.Context {
	return context.WithValue(ctx, waveTaskCtxKey{}, w)
}

// WaveTaskFromContext returns the wave on ctx. ok=false for a missing or
// cleared task, so a plain agent run is untouched.
func WaveTaskFromContext(ctx context.Context) (WaveTask, bool) {
	w, _ := ctx.Value(waveTaskCtxKey{}).(WaveTask)
	if w.WaveID == "" {
		return WaveTask{}, false
	}
	return w, true
}

// WalkTask is the walk state a spawned run belongs to, carried on ctx from the
// walk to the run-creation seam — the sibling of WaveTask, set for EVERY
// member a state spawns rather than only for a Starter's.
type WalkTask struct {
	WalkID string
	State  string
	Visit  int
}

type walkTaskCtxKey struct{}

// WithWalkTask attaches the walk state a spawn belongs to. The walk sets it per
// state visit; internal/api/http stamps it onto each member run's
// ParentContext. A zero task CLEARS it.
func WithWalkTask(ctx context.Context, w WalkTask) context.Context {
	return context.WithValue(ctx, walkTaskCtxKey{}, w)
}

// WalkTaskFromContext returns the walk state on ctx. ok=false for a missing or
// cleared task, so a plain agent run is untouched.
func WalkTaskFromContext(ctx context.Context) (WalkTask, bool) {
	w, _ := ctx.Value(walkTaskCtxKey{}).(WalkTask)
	if w.WalkID == "" {
		return WalkTask{}, false
	}
	return w, true
}

// TeamScope is the team a run belongs to: set by a walk, and inherited by
// every run in the spawn tree below it — the walk's members, their sub-agents,
// and theirs, global agents included. Inside it an agent name may resolve to
// one of the team's OWN agents, which exist nowhere else.
//
// DefID names the team VERSION, not just the team: a team's own agents are
// part of its definition, so a run keeps reading them from the version it
// started under however the team is forked or promoted since.
//
// Unlike WalkTask and WaveTask it is NOT cleared for a member's sub-agents:
// those say which state started a run, this says whose agents it may name.
type TeamScope struct {
	// Tenant is the tenant that owns the team definition ("" = shared), which
	// differs from the run's own when an admin runs another tenant's team.
	Tenant string
	Team   string
	DefID  string
}

type teamScopeCtxKey struct{}

// WithTeamScope attaches the team a run belongs to. A zero scope CLEARS it,
// which is how a run that starts outside every team says so.
func WithTeamScope(ctx context.Context, sc TeamScope) context.Context {
	return context.WithValue(ctx, teamScopeCtxKey{}, sc)
}

// TeamChannelName is the name local channel `local` of team `team` is stored
// under.
func TeamChannelName(team, local string) string {
	return teamspec.ChannelPrefix + team + "/" + local
}

// SplitTeamChannelName is TeamChannelName's inverse: "_team/T/n" → (T, n).
// ok=false for any other name, including one with an empty or extra segment.
func SplitTeamChannelName(name string) (team, local string, ok bool) {
	rest, found := strings.CutPrefix(name, teamspec.ChannelPrefix)
	if !found {
		return "", "", false
	}
	team, local, found = strings.Cut(rest, "/")
	if !found || team == "" || local == "" || strings.Contains(local, "/") {
		return "", "", false
	}
	return team, local, true
}

// TeamChannelDisplayName is how events and logs show a stored channel name:
// "_team/T/n" as "T/n", any other name unchanged.
func TeamChannelDisplayName(name string) string {
	if rest, ok := strings.CutPrefix(name, teamspec.ChannelPrefix); ok {
		return rest
	}
	return name
}

// TeamScopeFromContext returns the team scope on ctx. ok=false for a missing
// or cleared scope.
func TeamScopeFromContext(ctx context.Context) (TeamScope, bool) {
	sc, _ := ctx.Value(teamScopeCtxKey{}).(TeamScope)
	if sc.DefID == "" || sc.Team == "" {
		return TeamScope{}, false
	}
	return sc, true
}

// WalkLineage is the walk state a run descends from, carried on that run's own
// execution ctx to the runs it starts. It is what makes a member's sub-agents,
// at any depth, part of the walk's listing and stream.
//
// It is kept apart from WalkTask on purpose. WalkTask says "the run created
// here IS this state's member" and is set by the walk for one spawn; a run
// carrying the walk fields with a parent that is not the walk is a descendant.
// Only the walk, the state and the visit travel: a wave is the runs a Starter
// dispatched and a board card is pinned to the direct handler, so neither is
// inherited.
type walkLineageCtxKey struct{}

// WithWalkLineage sets the walk state the runs started under ctx descend
// from. A zero task CLEARS it.
func WithWalkLineage(ctx context.Context, w WalkTask) context.Context {
	return context.WithValue(ctx, walkLineageCtxKey{}, w)
}

// WalkLineageFromContext returns the walk state runs started under ctx
// descend from. ok=false when there is none.
func WalkLineageFromContext(ctx context.Context) (WalkTask, bool) {
	w, _ := ctx.Value(walkLineageCtxKey{}).(WalkTask)
	if w.WalkID == "" {
		return WalkTask{}, false
	}
	return w, true
}

// StampWalkLineage puts the walk state on ctx onto a run's parent context:
// the run is a descendant of that state's member. nil-safe on pc; it returns
// pc unchanged when ctx carries none.
func StampWalkLineage(ctx context.Context, pc *ParentContext) *ParentContext {
	ln, ok := WalkLineageFromContext(ctx)
	if !ok {
		return pc
	}
	if pc == nil {
		pc = &ParentContext{}
	}
	pc.WalkID, pc.State, pc.StateVisit = ln.WalkID, ln.State, ln.Visit
	return pc
}

// IsWalkMember reports whether the run was started by a walk's own state: it
// carries the walk, and the walk's run is its parent. A run that carries the
// walk under any other parent is a member's sub-agent.
func (r Run) IsWalkMember() bool {
	return r.ParentContext != nil && r.ParentContext.WalkID != "" && r.ParentContext.WalkID == r.ParentRunID
}

// BoardTask identifies the workflow-board task (a Document chunk) a board-bound
// `TeamDef op=run` is driving. It rides the walk context so each handler spawn
// stamps it onto the child run's ParentContext (see the sub-agent spawn path).
type BoardTask struct {
	Scope      string
	ChunkID    string
	DocumentID string
}

type boardTaskCtxKey struct{}

// WithBoardTask returns a context carrying the board task. A zero task (empty
// ChunkID) CLEARS it — used to stop propagation past the direct handler run so
// a handler's own sub-agents aren't also pinned onto the card.
func WithBoardTask(ctx context.Context, t BoardTask) context.Context {
	return context.WithValue(ctx, boardTaskCtxKey{}, t)
}

// BoardTaskFromContext returns the board task on ctx. ok=false for a missing or
// cleared (zero) task.
func BoardTaskFromContext(ctx context.Context) (BoardTask, bool) {
	t, _ := ctx.Value(boardTaskCtxKey{}).(BoardTask)
	if t.ChunkID == "" {
		return BoardTask{}, false
	}
	return t, true
}

// EncodeParentContext returns the JSON to persist in the runs.parent_context
// column. ok=false means there's nothing to store (nil or all-empty) — the
// backend writes SQL NULL in that case. Backends share this so the SQLite
// and Postgres column formats can't drift.
func EncodeParentContext(p *ParentContext) (encoded string, ok bool, err error) {
	if p.IsZero() {
		return "", false, nil
	}
	b, mErr := json.Marshal(p)
	if mErr != nil {
		return "", false, mErr
	}
	return string(b), true, nil
}

// RunWalkID is the value both backends write to runs.walk_id: the walk a run
// is a member of, read from the same ParentContext that becomes
// runs.parent_context in the same INSERT, so the column cannot say something
// the lineage does not. "" (written NULL) for every run that is not a walk
// member — including the walk's own run.
func RunWalkID(p *ParentContext) string {
	if p == nil {
		return ""
	}
	return p.WalkID
}

// TeamWalkAgentPrefix begins the agent id of a team walk's own run
// ("team:<name>"). No caller can claim it: an agent id sent over the wire may
// not contain a colon.
const TeamWalkAgentPrefix = "team:"

// WalkTeam is the value both backends write to runs.walk_team: the team whose
// walk a run IS. "" (written NULL) for every other run, a walk's members
// included. Read from the agent id, so a run restored from a snapshot and one
// backfilled by the migration get what a new one gets.
func WalkTeam(agentID string) string {
	team, ok := strings.CutPrefix(agentID, TeamWalkAgentPrefix)
	if !ok {
		return ""
	}
	return team
}

// EncodeWalkLabels is the value both backends write to runs.walk_labels: the
// labels of a walk's own run as a JSON object, "" (written NULL) for a walk
// without any and for every other run. Members carry the labels in their
// parent_context only: the column exists to filter a listing of walks.
func EncodeWalkLabels(agentID string, p *ParentContext) (string, error) {
	if p == nil || len(p.Labels) == 0 || WalkTeam(agentID) == "" {
		return "", nil
	}
	b, err := json.Marshal(p.Labels)
	return string(b), err
}

// WalkFilter narrows ListWalks. A zero field does not filter.
type WalkFilter struct {
	TenantID string
	UserID   string
	Team     string
	Statuses []RunStatus
	// Labels must all be on the walk, each with exactly this value.
	Labels map[string]string
	// BoardChunkID is the Document chunk the walk was bound to at its start;
	// BoardScope narrows it to that chunk's scope. Both are read from the
	// walk's own run_config (team.board), which only the runtime writes, so
	// unlike a label a walk's starter cannot claim another task's chunk. No
	// index backs them: a read looks at the tenant's (or team's) walks.
	BoardChunkID string
	BoardScope   string
	// OrLabels widens UserID, and is not read without it: another user's walk
	// that carries one of these labels is listed too.
	OrLabels []WalkLabelMatch
}

// WalkLabelMatch is a label a walk carries: with this Value, with any value
// when Value is "", or any label at all when Name is "" too.
type WalkLabelMatch struct{ Name, Value string }

// ErrInvalidRunCursor is returned for a ListRunsByWalk cursor this build did
// not issue. Transports map it to a 400 / InvalidArgument.
var ErrInvalidRunCursor = errors.New("invalid run cursor")

// ErrRunNotRunning is UpdateHeartbeat's answer for a run whose row is not
// running.
var ErrRunNotRunning = errors.New("store: the run is not running")

// EncodeRunCursor renders the position of the last run on a page as the opaque
// token the next page starts after. Format:
//
//	run_<16hex-started_at-unixNanos>_<run_id>
//
// The channel cursor's shape, keyed on (started_at, id) — the listing's order
// — rather than on a message id, whose format that decoder enforces. Both
// halves are needed: runs that start in the same instant are told apart by id.
func EncodeRunCursor(startedAt time.Time, runID string) string {
	return fmt.Sprintf("run_%016x_%s", uint64(startedAt.UnixNano()), runID)
}

// DecodeRunCursor parses a token from EncodeRunCursor. Anything else wraps
// ErrInvalidRunCursor, so garbage is refused rather than read as "from the
// start".
func DecodeRunCursor(token string) (startedAt time.Time, runID string, err error) {
	const prefix = "run_"
	if len(token) < len(prefix)+16+2 || token[:len(prefix)] != prefix || token[len(prefix)+16] != '_' {
		return time.Time{}, "", fmt.Errorf("%w %q", ErrInvalidRunCursor, token)
	}
	nanos, perr := strconv.ParseUint(token[len(prefix):len(prefix)+16], 16, 64)
	// EncodeRunCursor never writes a time past int64; a larger value is not a
	// token this build issued, and converting it would wrap to before 1970.
	if perr != nil || nanos > math.MaxInt64 {
		return time.Time{}, "", fmt.Errorf("%w %q", ErrInvalidRunCursor, token)
	}
	runID = token[len(prefix)+16+1:]
	if len(runID) > 128 {
		return time.Time{}, "", fmt.Errorf("%w %q", ErrInvalidRunCursor, token)
	}
	for i := 0; i < len(runID); i++ {
		c := runID[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return time.Time{}, "", fmt.Errorf("%w %q", ErrInvalidRunCursor, token)
		}
	}
	return time.Unix(0, int64(nanos)), runID, nil
}

// DecodeParentContext parses a stored runs.parent_context value. An empty
// string (NULL column / old row) decodes to nil.
func DecodeParentContext(s string) (*ParentContext, error) {
	if s == "" {
		return nil, nil
	}
	var p ParentContext
	if err := json.Unmarshal([]byte(s), &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// EncodeTags marshals a session-tag slice into the JSON stored in
// sessions.tags (RFC BE). A nil slice encodes to "[]" (an explicit empty set),
// so callers that mean "leave the column unchanged" must skip the column
// entirely rather than passing nil here. Shared by both backends so the SQLite
// and Postgres column formats can't drift.
func EncodeTags(tags []string) (string, error) {
	if tags == nil {
		tags = []string{}
	}
	b, err := json.Marshal(tags)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// EncodeTagMatch returns the JSON-encoded form of a SINGLE tag — i.e. exactly
// how that tag appears as an element inside an EncodeTags array, including its
// surrounding quotes and any escaping (a `"`/`\`/`<` etc. is escaped identically
// to how it was stored). The tag filter uses this as a substring needle so a tag
// containing an escaped character still matches its stored form; the surrounding
// quotes also keep `"q3"` from matching inside `"q3-plan"`. It shares
// json.Marshal with EncodeTags so the needle can never drift from the storage
// encoding.
func EncodeTagMatch(tag string) (string, error) {
	b, err := json.Marshal(tag)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// DecodeTags parses a stored sessions.tags value. An empty string (NULL column
// / legacy row) and an empty JSON array both decode to nil, so the round-tripped
// SessionSummary.Tags stays clean for JSON omitempty.
func DecodeTags(s string) ([]string, error) {
	if s == "" {
		return nil, nil
	}
	var out []string
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// EncodeVector serialises an embedding vector as the pgvector text shape
// "[1,2,3]" (RFC BE session-similarity index). It is byte-identical to the
// Postgres pgvector codec (strconv.FormatFloat with 'g'/-1/32) so a vector
// stored by either backend round-trips the same; keeping it in the store
// package lets the SQLite session_embeddings table share one codec instead of
// re-deriving pgvector's format. The column is a plain TEXT — the session index
// ranks in Go (small per-chat set), so it needs no pgvector extension.
func EncodeVector(v []float32) string {
	if len(v) == 0 {
		return "[]"
	}
	var b strings.Builder
	b.Grow(len(v) * 12)
	b.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(f), 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// DecodeVector parses EncodeVector's output back to []float32. Tolerates
// whitespace between elements. An empty "[]" decodes to an empty slice.
func DecodeVector(s string) ([]float32, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "[") || !strings.HasSuffix(s, "]") {
		return nil, fmt.Errorf("DecodeVector: missing brackets in %q", s)
	}
	body := strings.TrimSpace(s[1 : len(s)-1])
	if body == "" {
		return []float32{}, nil
	}
	parts := strings.Split(body, ",")
	out := make([]float32, len(parts))
	for i, p := range parts {
		f, err := strconv.ParseFloat(strings.TrimSpace(p), 32)
		if err != nil {
			return nil, fmt.Errorf("DecodeVector: parse %q: %w", p, err)
		}
		out[i] = float32(f)
	}
	return out, nil
}

// CosineSimilarity returns the cosine similarity of two equal-length vectors in
// [-1, 1] (higher = closer). Used by the session-similarity index's in-Go
// ranking. Returns 0 (not an error) when the lengths differ or either vector is
// zero-magnitude — a mismatched-dimension or empty candidate simply ranks last
// rather than aborting the whole search (embeddings from a different model
// coexist harmlessly).
func CosineSimilarity(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		av, bv := float64(a[i]), float64(b[i])
		dot += av * bv
		na += av * av
		nb += bv * bv
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// SessionEmbedding is the input to SessionEmbedUpsert (RFC BE semantic "related
// chats"). The caller supplies only the embedder identity + the vector; the
// store copies the owning (tenant_id, user_id, agent) straight from the
// authoritative sessions row so the denormalised owner columns can never drift
// from — or be spoofed apart from — the session they index.
type SessionEmbedding struct {
	Provider  string
	Model     string
	Dimension int
	Vector    []float32
}

// SessionSimilar is one ranked result of SessionEmbedSearch: a chat's full
// SessionSummary plus its cosine similarity to the query vector (Score, higher =
// closer). Rows are already scope- and tenant-folded at the SQL layer, so a
// caller renders them directly.
type SessionSimilar struct {
	SessionSummary
	Score float64 `json:"score"`
}

// UserSummary is one row of ListUsers' output: distinct user_id with
// summary stats. Drives the Web UI's user picker so operators can see
// who has active runs and pick from a list rather than typing a UUID.
//
// `LastStartedAt` is the most recent run start (any status) — useful
// for sorting by activity. `RunningCount` is the in-flight count
// (status=="running"); `TotalCount` includes everything ever.
type UserSummary struct {
	UserID        string    `json:"user_id"`
	RunningCount  int       `json:"running_count"`
	TotalCount    int       `json:"total_count"`
	LastStartedAt time.Time `json:"last_started_at"`
}

// UserRow is one row of the tenant-owned `users` table (RFC BX Phase 2 /
// P2a). Unlike UserSummary — which is DERIVED from runs.user_id — this is a
// first-class identity record a tenant operator explicitly manages.
//
// AccessMode is the RFC BX collaboration dial: "tenant" (full whole-tenant
// collaboration, the default that preserves today's behaviour) or "isolated"
// (the subject is sandboxed to its own scope). Status is "active" |
// "disabled". TenantID "" is the shared/legacy tenant. CreatedBy is the
// principal subject that registered the row (non-secret; "" in open mode).
//
// ErasedAt is set when a subject erasure ended the account (UserErase): the
// row is then a tombstone, kept so the subject id is never registered again
// and audit records keep a referent. A tombstone is disabled, carries no
// display name, and no store write moves it out of that state.
type UserRow struct {
	TenantID    string
	Subject     string
	DisplayName string
	AccessMode  string
	Status      string
	CreatedAt   time.Time
	CreatedBy   string
	ErasedAt    time.Time
}

// AsTombstone is row as a tombstone keeps it when ErasedAt is set — no
// display name, disabled — and row unchanged otherwise. UserCreate applies
// it, so a row carried in with ErasedAt (a snapshot restore) can never bring
// a tombstone back to life or its name back.
func (row UserRow) AsTombstone() UserRow {
	if !row.ErasedAt.IsZero() {
		row.DisplayName, row.Status = "", "disabled"
	}
	return row
}

// ErrUserErased: the user is an erasure's tombstone, which no write may
// re-enable, rename or delete.
var ErrUserErased = errors.New("store: the user was erased")

// UserPatch carries the subset of fields UserUpdate can modify. Pointer
// fields so nil = "leave unchanged"; non-nil = set to the dereferenced value
// (including the empty string, e.g. clearing a display name).
type UserPatch struct {
	DisplayName *string
	AccessMode  *string
	Status      *string
}

// ValidUserAccessMode / ValidUserStatus are the shared enum checks both store
// backends AND the HTTP handler use, so the accepted set can't drift between
// the two backends or between the store and the wire layer (RFC BX P2a).
func ValidUserAccessMode(mode string) bool {
	return mode == "tenant" || mode == "isolated"
}

// "pending" (RFC FA §3.7a) is a user an auth gate provisioned that awaits an
// operator's approval: it can sign in, and its session answers every access
// question no until POST /v1/_users/{subject}/approve makes it active.
// Anything that admits only "active" treats it as not yet a user.
func ValidUserStatus(status string) bool {
	return status == "active" || status == "disabled" || status == UserStatusPending
}

// UserStatusPending is the awaiting-approval status.
const UserStatusPending = "pending"

// TenantSummary is one tenant's derived activity, from ListTenants.
type TenantSummary struct {
	TenantID      string    `json:"tenant_id"`
	UserCount     int       `json:"user_count"`
	RunningCount  int       `json:"running_count"`
	TotalCount    int       `json:"total_count"`
	LastStartedAt time.Time `json:"last_started_at"`
}

// Store is the persistence backend. SQLite is the default; Postgres / Redis
// adapters slot in behind this interface in v0.4.
//
// All methods take ctx. Implementations must honour ctx cancellation for
// long-running queries (transcript replay especially).
//
// Store is the union of the domain interfaces below; each method belongs to
// exactly one of them (TestStore_IsDisjointUnionOfDomainInterfaces). A
// consumer that needs one domain should take that interface, not Store. A new
// method goes into its domain interface, never into this list directly.
//
// Close (io.Closer) releases backend resources. Idempotent.
type Store interface {
	HealthStore
	SessionStore
	RunStore
	PendingRunStore
	EventStore
	UsageStore
	TokenLimitStore
	WalkGroupStore
	TeamWalkLimitStore
	RunVerdictStore
	RetentionStore
	UserStore
	SubjectTraceStore
	AuthIdentityStore
	PasswordGateStore
	AuthGuardStore
	AuthLoginStateStore
	AuthLifecycleStore
	PasskeyStore
	SCIMStore
	SnapshotStore
	SnapshotReadStore
	SnapshotRestoreStore
	MemoryStore
	MemoryChangeStore
	MemoryConsolidationStore
	MemoryVectorStore
	ChannelStore
	AgentDefStore
	SkillDefStore
	DesignSystemDefStore
	FontDefStore
	SurfaceMediaStore
	OutboundWebhookDefStore
	OutboundDeliveryStore
	TeamDefStore
	WebhookDeliveryStore
	HookDefStore
	CodeAuthorStore
	MCPServerDefStore
	VolumeDefStore
	EgressRouteDefStore
	FileProvenanceStore
	CredentialDefStore
	AclStore
	DirentStore
	EphemeralVolumeStore
	WorkspaceStore
	WorkspaceTemplateStore
	WorkspaceExposureStore
	WorkspaceExposureMemberStore
	ScheduleDefStore
	ScheduleRunStateStore
	A2ADefStore
	WebhookDefStore
	MemoryBackendDefStore
	DocumentSourceDefStore
	OperatorTokenStore
	UISessionStore
	DeviceAuthStore
	TenantAuthPolicyStore
	TenantTelemetryPolicyStore
	ModelConfigStore
	DeploymentStore
	OAuthStore
	ClientDefStore
	GuestStore
	GateInvitationStore
	EvaluationStore
	MetricsStore
	DynamicAgentStore
	InterruptStore
	ChannelDefStore
	AuditStore
	KeyRotationStore
	io.Closer
}

// HealthStore says whether the backend can be reached.
type HealthStore interface {
	// Ping makes one round trip to the database, on a connection like any
	// other call's: with none free it waits, until ctx ends.
	Ping(ctx context.Context) error
}

// SessionStore persists sessions — the conversations runs belong to — their
// metadata, and the per-chat embedding index.
type SessionStore interface {
	// CreateSession creates a new session with a generated ID. userID
	// may be empty for v0.3 back-compat callers.
	CreateSession(ctx context.Context, tenantID, agent, userID string) (Session, error)

	// GetSession returns the session metadata. Returns ErrNotFound if
	// the ID doesn't exist.
	GetSession(ctx context.Context, sessionID string) (Session, error)

	// ConsolidatableSessions returns the sessions a background memory
	// consolidator has not folded in yet (RFC BL P2): every run in the session
	// is TERMINAL (completed/failed/cancelled, none running/paused/pausing —
	// the same predicate PrunableAgedSessions uses, so a live chat is never
	// consolidated mid-conversation) AND the session's max(completed_at) sorts
	// strictly AFTER the composite watermark (afterCompletedAt, afterSessionID):
	//
	//	max_completed_at > afterCompletedAt
	//	  OR (max_completed_at = afterCompletedAt AND session_id > afterSessionID)
	//
	// Rows come back ascending by (max_completed_at, session_id) — the exact
	// order the cursor advances in — so a caller can consolidate the batch and
	// advance the watermark to the LAST row it processed without ever skipping a
	// session. A zero afterCompletedAt means "from the beginning". limit <= 0
	// takes a sane default.
	//
	// tenantID always filters (a consolidation run is tenant-confined); userID
	// and agentName filter only when non-empty — they select the consolidation
	// TARGET (the user's chats, or one agent's). Unlike PrunableAgedSessions
	// this does NOT exclude pinned sessions: pinning exempts a chat from
	// automated DELETION, and consolidation only reads the transcript.
	//
	// excludeAgents omits sessions authored by any of those agents. It is a SET,
	// not one name, because one name was never enough: the consolidator passed
	// only ITS OWN, and its extractor children — one session per chat read, each
	// transcript CONTAINING the chat it extracted — became consolidation
	// candidates on the next pass. On the live store that was 7 of the last 8
	// chats and growing ~15 per pass, unbounded, with each pass re-extracting
	// nested copies of its own input. Callers now pass every agent declared
	// `internal:` alongside their own name.
	//
	// The exclusion has to be a QUERY filter rather than a post-filter: these
	// sessions accumulate PAST the watermark (a pass never consolidates them, so
	// it never advances over them), so a caller dropping them from a page would
	// still be handed a page full of them.
	//
	// Two known limits, both deferred:
	//   - limit has a floor (<=0 takes a default) but no CEILING, so a caller can
	//     ask for an unbounded page. Every in-tree caller clamps its own request
	//     (Memory op=cursor_scan caps at 50, the has-new-work probe asks for 1),
	//     so this is a robustness gap rather than a live one.
	//   - exclusion is by NAME. The names come from the caller's resolved config,
	//     which the store does not have — so a consolidator whose peers are not in
	//     that set (a second, differently-named consolidator, or an internal agent
	//     authored purely at runtime with no static declaration) still sees their
	//     sessions as fresh work.
	ConsolidatableSessions(ctx context.Context, tenantID, userID, agentName string, excludeAgents []string, afterCompletedAt time.Time, afterSessionID string, limit int) ([]ConsolidatableSession, error)

	// SessionSettledAt reports WHEN a session settled — max(completed_at) across
	// its runs — plus the session's owning user id, for a session inside
	// tenantID. It is the authenticity check behind a consolidation-watermark
	// advance (RFC BL P2).
	//
	// Returns *ErrNotFound when no session with that id exists IN THIS TENANT, so
	// a caller verifying an untrusted session id gets an opaque refusal instead of
	// confirming the id exists under someone else. A session that exists but whose
	// runs have not finished returns the ZERO time and a nil error — "known, not
	// settled yet" is a different answer from "no such session".
	//
	// Why it exists: the consolidation cursor is monotonic and has NO reset op, so
	// a single bogus far-future watermark would permanently and silently stop a
	// target's consolidation. Verifying the (session_id, completed_at) pair
	// against this makes the watermark unforgeable — it can only ever be moved to
	// a real, already-settled session inside the target's own tenant.
	SessionSettledAt(ctx context.Context, tenantID, sessionID string) (settledAt time.Time, userID string, err error)

	// ListSessions returns sessions matching the filter, each rolled up with
	// its runs' aggregates (RFC BE — the History tool's browse/search surface).
	// RunCount / InputTokens / OutputTokens / Cost sum the session's runs;
	// LastActivity is the max of the runs' started/completed times (falling
	// back to the session's created_at when it has no runs); Status is derived
	// (running if any run is active, else the latest run's status). Ordered
	// pinned-first then LastActivity DESC then id. Returns the page rows and the
	// match count, both as the filter's ListPage says. Empty TenantID = all
	// tenants (the HTTP layer gates the cross-tenant view to admins).
	ListSessions(ctx context.Context, filter SessionFilter, limit, offset int) ([]SessionSummary, int64, error)

	// SubjectSessionIDs walks every session of one user by id, drafts and
	// archived chats included: up to limit ids above after. A session keeps its
	// place in this order, so the walk misses none that becomes active meanwhile.
	SubjectSessionIDs(ctx context.Context, tenantID, userID, after string, limit int) ([]string, error)

	// SetSessionMeta applies a partial metadata update to a session (RFC BE).
	// Only the non-nil fields of the patch are written; the rest are left
	// unchanged. Returns *ErrNotFound when sessionID does not exist. See
	// SessionMetaPatch for the archived_at / summary_updated_at side effects.
	SetSessionMeta(ctx context.Context, sessionID string, patch SessionMetaPatch) error

	// SessionEmbedUpsert writes (or replaces) the embedding vector for one
	// session — the per-chat index backing History op=related (RFC BE semantic
	// "related chats"). The owning (tenant_id, user_id, agent) are copied from
	// the sessions row itself, NOT from the caller, so the denormalised owner
	// columns the similarity search folds on stay in lockstep with the session.
	// Returns *ErrNotFound when sessionID does not exist. Unlike MemoryEmbed*,
	// this needs no vector extension: the index is small (one row per chat) and
	// ranks in Go, so both backends implement it (no ErrVectorUnsupported).
	SessionEmbedUpsert(ctx context.Context, sessionID string, e SessionEmbedding) error

	// SessionEmbedSearch returns sessions ranked by cosine similarity of their
	// stored embedding to the query vector, applying the SAME owner/tenant/
	// archived constraints as ListSessions (SessionFilter) so results are already
	// scope- and tenant-safe at the SQL layer — a cross-tenant chat never leaves
	// the DB even when it is semantically closest. Only sessions carrying an
	// embedding are candidates (INNER JOIN). Ranking is in Go over the folded
	// candidate set; limit caps the returned rows.
	SessionEmbedSearch(ctx context.Context, filter SessionFilter, query []float32, limit int) ([]SessionSimilar, error)
}

// RunStore persists started runs: creation, reads and listings, liveness
// (heartbeat, stale sweep), and the mutable run columns (model, config, pause
// state, replica).
type RunStore interface {
	// CreateRun starts a new run within an existing session, in
	// status "running". Returns ErrNotFound if sessionID doesn't exist.
	// identity carries the v0.4 tracking fields; pass a zero value to
	// behave as v0.3.
	CreateRun(ctx context.Context, sessionID string, identity RunIdentity) (Run, error)

	// FinishRun marks the run terminal and stores the aggregated usage and
	// stop reason (or error message, when status is "failed"). Idempotent:
	// calling on an already-finished run is a no-op.
	FinishRun(ctx context.Context, runID string, status RunStatus, stopReason string, usage Usage, errMsg string) error

	// SessionHasLiveRun reports whether the session has a live run other than
	// excludeRunID ("" excludes none): queued, or running with a heartbeat —
	// or, for a run that never beat, a start — at or after staleBefore, or
	// running under a runtime pause (pause_state paused / pausing), which
	// beats no heartbeat on purpose. staleBefore is the heartbeat sweeper's
	// cutoff (SweepStaleRuns), so a row it would sweep is not live: a crashed
	// process's row stops blocking its session once its heartbeat is stale.
	// Reads at most one row.
	SessionHasLiveRun(ctx context.Context, sessionID, excludeRunID string, staleBefore time.Time) (bool, error)

	// RunsForSession returns every run in the session (any status), oldest first.
	// The archiver uses it to export a session's runs before cascade-deleting it.
	RunsForSession(ctx context.Context, sessionID string) ([]Run, error)

	// GetRunByAgentID returns the most recently started run carrying
	// the given agent_id. Returns *ErrNotFound when no such row.
	// Used by the GET /v1/agents/{agent_id} and cancel endpoints to
	// resolve the API-facing handle to a Run.
	GetRunByAgentID(ctx context.Context, agentID string) (Run, error)

	// RunByIdempotencyKey returns the run created with the given RFC H
	// Decision 10 idempotency key. ok=false (with a nil error) when no
	// run carries the key. An empty key short-circuits to (Run{}, false,
	// nil) — callers don't have to pre-check. Used by the webhook
	// receiver to resolve a deduped delivery to its already-spawned run.
	RunByIdempotencyKey(ctx context.Context, key string) (Run, bool, error)

	// RunByDeliveryKeys returns the earliest-started run whose
	// idempotency_key OR delivery_alt_key equals any of keys. Empty keys
	// are ignored; ok=false (with a nil error) when none is non-empty or
	// no run matches. The webhook receiver's Layer-2 lookup: a delivery is
	// a duplicate when any of its keys was persisted under either column.
	RunByDeliveryKeys(ctx context.Context, keys []string) (Run, bool, error)

	// GetRun returns one row by run_id (the primary key on runs).
	// Distinct from GetRunByAgentID which queries by the caller-
	// supplied tracking handle. v0.8.5 Evaluation tool uses this to
	// look up the target run's AgentID + ParentAgentID at submit
	// time so it can derive emitter_role (self / sibling / parent /
	// external / unrelated) server-side. Returns *ErrNotFound on miss.
	GetRun(ctx context.Context, runID string) (Run, error)

	// ListActiveRunsByUser returns runs for userID whose status is one of
	// statuses. No statuses (or only empty ones) returns ALL statuses
	// (caller can filter further); an empty entry is ignored, so a single
	// "" keeps meaning "no filter". Results are bounded — 100 rows max,
	// ordered by started_at DESC, id DESC: the first page of
	// ListRunsByUser.
	//
	// tenantID scopes the result to one tenant; "" returns all tenants
	// (mirrors ListUsers). The tenant is applied BEFORE the bound: user
	// ids are unique only within a tenant, so filtering after it let
	// another tenant's newer runs for a colliding user id crowd a
	// tenant's own runs out of the 100.
	ListActiveRunsByUser(ctx context.Context, tenantID, userID string, statuses ...RunStatus) ([]Run, error)

	// ListRunsByUser is ListActiveRunsByUser one keyset page at a time:
	// newest first by (started_at, id), at most limit per page (<= 0 → 100,
	// capped at 1000). cursor is "" for the first page, else a previous
	// call's nextCursor; nextCursor is "" on the last page. A cursor this
	// store did not issue wraps ErrInvalidRunCursor. statuses and tenantID
	// read as in ListActiveRunsByUser.
	//
	// A keyset rather than an offset because the runs it pages through are
	// live: a run that starts between two pages lands above the cursor and
	// shifts nothing, where with an offset it would push a row from one
	// page onto the next and that row would be read twice.
	ListRunsByUser(ctx context.Context, tenantID, userID string, statuses []RunStatus, limit int, cursor string) (runs []Run, nextCursor string, err error)

	// ListRunsByWalk returns one team walk's runs: the walk's own run (id ==
	// walkID) and every member it spawned (runs.walk_id == walkID), ordered by
	// started_at then id, at most limit per page (<= 0 → 100, capped at 1000).
	// cursor is "" for the first page, else a previous call's nextCursor;
	// nextCursor is "" on the last page. A cursor this store did not issue
	// wraps ErrInvalidRunCursor.
	//
	// tenantID scopes the result to one tenant; "" returns all tenants — the
	// ListActiveRunsByUser convention. The caller authorizes the walk itself.
	ListRunsByWalk(ctx context.Context, tenantID, walkID string, limit int, cursor string) (runs []Run, nextCursor string, err error)

	// ListWalks returns team walks' own runs (never their members) that pass
	// the filter, in (started_at, id) DESC order, one keyset page at a time.
	// limit, cursor and nextCursor are ListRunsByUser's.
	ListWalks(ctx context.Context, f WalkFilter, limit int, cursor string) (runs []Run, nextCursor string, err error)

	// ListRunningRunsOfWalks returns the running runs of the given walks: each
	// walk's own run and every run in it, oldest first, at most limit. more
	// says some were left out. No tenant filter: the caller has cleared the
	// walks.
	ListRunningRunsOfWalks(ctx context.Context, walkIDs []string, limit int) (runs []Run, more bool, err error)

	// ListRunsByParentAgentID returns the runs whose parent_agent_id
	// matches the given value. Drives cascade-cancel discovery.
	ListRunsByParentAgentID(ctx context.Context, parentAgentID string) ([]Run, error)

	// ListRunsByParentRunID returns the runs whose parent_run_id is
	// parentRunID — a run's direct children, whoever's agent id they were
	// registered under. A team walk's members name the walk as their parent
	// run but the agent that started the walk as their parent agent, so
	// only this finds them from the walk. Ordered by started_at; "" lists
	// nothing.
	ListRunsByParentRunID(ctx context.Context, parentRunID string) ([]Run, error)

	// ListChildRuns is ListRunsByParentRunID one page at a time, for a caller
	// outside the runtime: a run's direct children (runs.parent_run_id ==
	// parentRunID, never the run itself), every status, ordered by started_at
	// then id, at most limit per page (<= 0 → 100, capped at 1000). cursor
	// and nextCursor are ListRunsByWalk's. tenantID scopes the result to one
	// tenant; "" returns all tenants. The caller authorizes the parent run.
	ListChildRuns(ctx context.Context, tenantID, parentRunID string, limit int, cursor string) (runs []Run, nextCursor string, err error)

	// UpdateHeartbeat sets last_heartbeat_at on a run to the current
	// time. Called by the loop at each iteration. ErrRunNotRunning, and
	// nothing written, when the run is not running (a terminal run accepts no
	// heartbeat) or has no row: something else ended it.
	UpdateHeartbeat(ctx context.Context, runID string) error

	// SweepStaleRuns marks every running row that hasn't heartbeated
	// since `cutoff` as failed with error="heartbeat timeout". Returns
	// the number of rows updated.
	//
	// "Hasn't heartbeated" includes runs that never set
	// last_heartbeat_at at all (crashed before the first iteration);
	// for those, started_at is the cutoff comparison. Implementations
	// MUST treat both cases consistently — without this, a process that
	// crashes between CreateRun and the loop's first heartbeat tick
	// would never get cleaned up.
	//
	// The query is a single atomic UPDATE so concurrent sweepers race
	// correctly: whichever sweeper commits first wins; later sweepers
	// see WHERE status='running' fail-match and update zero rows.
	// Used by internal/heartbeat for the periodic sweep goroutine.
	SweepStaleRuns(ctx context.Context, cutoff time.Time) (int, error)

	// FailLostNoTraceRuns fails the retentionmode.None runs a restart lost: rows
	// still "running" that started before startedBefore — the moment this
	// process began — and that this process owned. replicaID is the
	// process's replica id; "" means it is the only one, and owns them all.
	//
	// Each is marked failed with stop_reason "not_resumable" and its
	// idempotency key is released (set NULL), so a retry with that key starts
	// a new run: the run has nothing stored to resume from, and its key
	// would otherwise answer every retry with a run that can never finish.
	//
	// Called once, at boot, and never by the heartbeat sweep: a run that has
	// only stopped heartbeating may still be alive, and releasing its key
	// would let a retry run the work a second time. Returns the rows changed.
	FailLostNoTraceRuns(ctx context.Context, replicaID string, startedBefore time.Time) (int, error)

	// SetRunPauseState writes runs.pause_state. The v0.8.17 PauseManager
	// uses this to transition runs through running → pausing → paused
	// (on pause), then back to running (on resume). Refuses unknown
	// state strings — callers must use the PauseState* constants.
	// Returns *ErrNotFound when no row matches runID.
	//
	// Idempotent: writing the current value is a no-op. Does NOT clear
	// pause_state for terminal runs (status in {completed, failed,
	// cancelled}) — the pause column is only meaningful while a run
	// could still be resumed; the column on terminal runs records what
	// state they were in when the loop exited.
	// SetRunModel records what the run is CURRENTLY resolved to.
	//
	// runs.model was write-once at CreateRun, which was fine while nothing could
	// change a run's routing after it started. RFC DC P3 can: an operator retunes
	// a parked chat. Leaving the row stale would make a restart silently undo the
	// retune, because resume restores the model the row names (RFC DD Gap 5).
	//
	// NOT wired to provider FALLBACK, which is the other thing that moves a run's
	// model mid-flight — that stays unrecorded, and RFC DD's V4 stays unmet. This
	// is the mechanism V4 would need, not V4.
	SetRunModel(ctx context.Context, runID, providerID, model string) error

	// SetRunConfigCAS replaces the run's configuration record only if it still
	// holds prev — the record as the caller read it, nil for none — and reports
	// whether it did. ErrNotFound when there is no such run.
	//
	// The record is written at CreateRun and was immutable until RFC DC P3 made a
	// PARKED run retunable: an operator changes the model on a waiting chat, and
	// the run must both act on it next turn and still have it after a restart.
	// Opaque here, like the column — the store persists it, the caller owns its
	// shape.
	//
	// Several writers read the record, change their own field and write it back
	// (a retune, the review arming, the hook pins). A plain replace let the last
	// of two such writers erase the other's field; comparing against what was
	// read turns that into a refusal the caller retries on a fresh read.
	// Postgres compares the documents (jsonb), SQLite the stored text, which is
	// the text a read returned.
	SetRunConfigCAS(ctx context.Context, runID string, prev, next json.RawMessage) (bool, error)

	SetRunPauseState(ctx context.Context, runID, state string) error

	// WithholdRunUserScope sets the run's credentials_no_user_scope: from now
	// on — and when it is resumed — the run resolves no stored credential in
	// its user's own scope. One way; nothing clears it. *ErrNotFound for an
	// unknown run.
	WithholdRunUserScope(ctx context.Context, runID string) error

	// SetRunReplica records the replica that now owns a run's live state. A
	// run is stamped at CreateRun; one RESUMED on another replica (a restart
	// under a new replica id, a snapshot restored elsewhere) is re-stamped, or
	// a cross-replica steer, verdict or cancel keeps routing to the replica
	// that no longer runs it. SQLite has no replica_id column (a single-file
	// store is a single-replica deployment) and treats this as a no-op;
	// Postgres returns *ErrNotFound when no row matches runID.
	SetRunReplica(ctx context.Context, runID, replicaID string) error

	// ListPausedRuns returns runs whose pause_state is "paused" (the
	// at-rest paused state, not the in-flight "pausing" transition) and
	// whose status is "running". An ended row is never listed, even one still
	// reading 'paused' — written by a database from before FinishRun cleared
	// the pause, or by a writer that ends runs some other way — or a resume
	// pass, periodic in a cluster, would re-run a run reported ended.
	// Used by the PauseManager on resume to find which runs need to
	// re-enter their loops, and by GET /v1/runtime/state for operator
	// visibility (the response payload's paused_run_count).
	//
	// Ordering: by started_at ASC so resume processes the oldest
	// pauses first (lower risk of stale state being overwritten by
	// fresher runs that paused later in the same window).
	ListPausedRuns(ctx context.Context) ([]Run, error)

	// ClaimPausedRun is the resume's compare-and-set: it moves a row that is
	// pause_state "paused" and status "running" to pause_state "running" and
	// reports whether it did. Exactly one of several resume passes racing for
	// the same row — a snapshot restore, another replica's periodic pass, an
	// operator resume — gets true; the others get false and must leave the
	// row alone. A missing row is (false, nil).
	ClaimPausedRun(ctx context.Context, runID string) (bool, error)

	// UnclaimPausedRun gives a claimed row back for a later pass: pause_state
	// "running" -> "paused", only while status is still "running". A run that
	// ended between the claim and the unclaim — an operator's cancel — stays
	// ended and unlisted, where an unconditional write would put it back on
	// the resume list. Reports whether it did.
	UnclaimPausedRun(ctx context.Context, runID string) (bool, error)

	// TakeRunUserSlot takes the record of the shared per-user slot a run
	// holds, so its resume gives that slot back exactly once (RFC ES C4). A
	// compare-and-set: a held slot (user_slot TRUE) or an unrecorded one
	// (NULL) is reported to exactly one caller and the row then reads FALSE;
	// every later call, and a run that took none, gets RunUserSlotNone. A
	// crash between the take and the release leaks the slot rather than
	// giving back another run's.
	TakeRunUserSlot(ctx context.Context, runID string) (RunUserSlot, error)

	// MarkRunUserSlot records that a run now holds a shared per-user slot:
	// a resumed run its new process counted against its user (user_slot
	// TRUE). A missing row is a no-op.
	MarkRunUserSlot(ctx context.Context, runID string) error

	// SetRunTraceID records the trace a run's span is recorded in. Written
	// once the span starts, which is after the row is created. A missing row
	// is a no-op.
	SetRunTraceID(ctx context.Context, runID, traceID string) error

	// FindLiveAgentRun returns a top-level run of agent for (tenantID, userID)
	// whose status is "running" — a row parked awaiting its resume included —
	// and reports whether there is one. The tenant match is exact ("" is the
	// shared tenant, not every tenant). Of several, one not paused comes
	// first, then the most recently active, so a caller that ignores a paused
	// row parked too long has seen every row it would ignore once it gets
	// that one. It reads by user and agent, so a user's many newer runs never
	// hide it, as they could in ListActiveRunsByUser's newest-100 page.
	FindLiveAgentRun(ctx context.Context, tenantID, userID, agent string) (LiveAgentRun, bool, error)
}

// LiveAgentRun is what FindLiveAgentRun reports of a running run.
type LiveAgentRun struct {
	ID         string
	PauseState string
	// LastActiveAt is its last heartbeat, or its start when it has none: for
	// a paused row, about when it parked.
	LastActiveAt time.Time
}

// PendingRunStore persists runs that exist but have not started:
// configured-run drafts and runs queued for a slot.
type PendingRunStore interface {
	// CreateConfiguredRun inserts a DRAFT (RFC DI D5): a run in status
	// "configured" that holds no slot and runs nothing until StartConfiguredRun.
	// draft is the raw request that will start it, minus secrets — opaque to
	// the store, like run_config. Returns ErrNotFound if sessionID doesn't
	// exist.
	CreateConfiguredRun(ctx context.Context, sessionID string, identity RunIdentity, draft json.RawMessage) (Run, error)

	// GetRunDraft returns a configured run's draft. ErrRunNotConfigured once the
	// run has started (the draft is cleared then); ErrNotFound for no such run.
	GetRunDraft(ctx context.Context, runID string) (json.RawMessage, error)

	// UpdateRunDraft replaces a configured run's draft, guarded on the status so
	// an edit racing a start cannot land on a running run. ErrRunNotConfigured
	// when the run is no longer configured; ErrNotFound for no such run.
	UpdateRunDraft(ctx context.Context, runID string, draft json.RawMessage) error

	// StartConfiguredRun moves a draft to "running" in one guarded UPDATE
	// (WHERE status = 'configured'), so of two concurrent starts exactly one
	// wins; the loser gets ErrRunNotConfigured. It re-stamps started_at and the
	// heartbeat to now — a draft's started_at is its creation time, and the
	// stale-run sweeper would otherwise reap a long-waiting draft as a run that
	// never heartbeated — and records what was resolved at start from identity:
	// agent_def_id, model, user_tier, interactive, the confinement bits,
	// run_config, and (Postgres) replica_id, so cross-replica cancel routes to
	// the replica actually running it. The draft is cleared. The identity
	// fields fixed at create (agent_id, user_id, tenant_id, parents) are not
	// changed.
	//
	// draft, when non-empty, is the draft the start was built from, and the
	// transition happens only while the stored draft is still that one: a start
	// reads the draft before it waits for admission, and an edit landing in
	// between must not be silently discarded. ErrDraftChanged when it moved.
	StartConfiguredRun(ctx context.Context, runID string, identity RunIdentity, draft json.RawMessage) (Run, error)

	// CreateQueuedRun inserts a run in status "queued" (RFC EI P3): accepted,
	// waiting for a run slot, with no loop yet. identity carries what is known
	// before the run starts; StartQueuedRun records the rest. The idempotency
	// key is claimed here, as CreateRun claims it. Returns ErrNotFound if
	// sessionID doesn't exist.
	CreateQueuedRun(ctx context.Context, sessionID string, identity RunIdentity) (Run, error)

	// QueueConfiguredRun moves a draft whose start has to wait for a run slot
	// to "queued", guarded like StartConfiguredRun on the draft it was read
	// as (ErrDraftChanged when it moved). The draft stays on the row until
	// StartQueuedRun; it can no longer be edited or deleted, only cancelled.
	QueueConfiguredRun(ctx context.Context, runID string, draft json.RawMessage) error

	// StartQueuedRun moves a queued run to "running", recording what was
	// resolved at start as StartConfiguredRun does (started_at and the
	// heartbeat re-stamped to now, the draft cleared). ErrRunNotQueued when
	// the run is no longer queued (a cancel won); ErrNotFound for none.
	StartQueuedRun(ctx context.Context, runID string, identity RunIdentity) (Run, error)

	// SetQueuedInput records the request a queued run will start from, so a
	// restart can start it (see QueuedRun). Only while the run is queued:
	// ErrRunNotQueued otherwise (it started, or a cancel ended it, meanwhile).
	// Cleared when the run starts or ends.
	SetQueuedInput(ctx context.Context, runID string, input json.RawMessage) error
	// ListQueuedRuns returns the runs whose waiter is gone: at boot, the queued
	// rows of replicaID (or, when replicaID is empty, every queued row — a
	// single-replica store) created before startedBefore, since a restart ends
	// every wait. Oldest first, the order they queued in. check is called for
	// each row as it is read, with the run's ID and its Input only; its error
	// ends the read and is returned.
	ListQueuedRuns(ctx context.Context, replicaID string, startedBefore time.Time, check ...func(QueuedRun) error) ([]QueuedRun, error)
	// GetQueuedRun returns one queued run with its stored request;
	// ErrRunNotQueued when it is no longer queued, *ErrNotFound for none.
	GetQueuedRun(ctx context.Context, runID string) (QueuedRun, error)
	// FailQueuedRun fails a queued run a restart cannot start again: reason is
	// the error recorded, stop_reason "restarted", and its idempotency keys
	// are released so a caller's retry runs the work. ErrRunNotQueued when the
	// run is no longer queued.
	FailQueuedRun(ctx context.Context, runID, reason string) error
	// EndQueuedRun ends a queued run that never started — its wait was
	// cancelled, or it was refused at its start — with status (RunCancelled
	// or RunFailed), stopReason and errMsg. Like FailQueuedRun it releases the
	// idempotency keys, since the work was never done, and clears the stored
	// request. ErrRunNotQueued when the run is no longer queued.
	EndQueuedRun(ctx context.Context, runID string, status RunStatus, stopReason, errMsg string) error

	// DeleteConfiguredRun discards a draft: its events, the run row, and its
	// session when nothing else is in it. ErrRunNotConfigured for a run that is
	// not a draft (cancel is the verb for a live run); ErrNotFound for none.
	DeleteConfiguredRun(ctx context.Context, runID string) error

	// CountConfiguredRuns counts the drafts one (tenant, user) holds — the
	// per-user draft cap. Empty tenant or user matches the empty value, not
	// "any".
	CountConfiguredRuns(ctx context.Context, tenantID, userID string) (int, error)

	// SweepExpiredConfiguredRuns discards every draft created before cutoff,
	// as DeleteConfiguredRun does, and returns how many. Without it a draft
	// would pin its session forever: retention prunes only sessions whose runs
	// are all terminal.
	SweepExpiredConfiguredRuns(ctx context.Context, cutoff time.Time) (int, error)
}

// EventStore persists the run event log: appends, transcripts and event reads.
type EventStore interface {
	// AppendEvent persists one event for a run. Implementations should be
	// safe to call from the loop's goroutine on the hot path; bulk-insert
	// is not required (a run typically emits 10–100 events).
	AppendEvent(ctx context.Context, runID string, eventType string, payload []byte) error

	// EventsEstimate returns about how many event rows there are, over every
	// tenant, without counting them: for a size warning, not for a report.
	EventsEstimate(ctx context.Context) (int64, error)

	// GetTranscript returns all events for a session, ordered by Seq.
	// Returns an empty slice (not error) for a session with no runs yet.
	GetTranscript(ctx context.Context, sessionID string) ([]Event, error)

	// TranscriptRows returns the events of a session q selects, ordered by Seq
	// ascending. Nothing selected, an unknown session included, is an empty
	// result, not an error.
	TranscriptRows(ctx context.Context, sessionID string, q TranscriptQuery) ([]Event, error)

	// GetRunEventsSince returns a run's events with Seq > afterSeq, ordered by
	// Seq ascending, capped at limit (<=0 means a sane default). Run-scoped
	// (not session-scoped) and incremental, so the interactive-run SSE tail
	// (GET /v1/runs/{run_id}/stream) can poll cheaply without re-reading the
	// whole session transcript each tick. Returns an empty slice (not error)
	// when nothing is newer than afterSeq.
	GetRunEventsSince(ctx context.Context, runID string, afterSeq int64, limit int) ([]Event, error)

	// ListEvents returns events across all sessions matching the
	// filter, ordered by ts DESC (newest first). Used by the v0.8.21
	// /v1/_events audit endpoint. Returns the rows AND the total
	// match count (for pagination UIs that show "page N of M");
	// total is an unbounded COUNT(*) over the same filter — bounded
	// by indexes events_by_ts / events_by_type_ts. Pagination is
	// offset-based for simplicity; cursor-based pagination is a
	// follow-up if scale demands.
	ListEvents(ctx context.Context, filter EventFilter, limit, offset int) ([]Event, int64, error)

	// GetLastEventForRun returns the highest-seq event recorded for
	// the given run. v0.8.21 introduces this so the list-agents
	// endpoint can derive "awaited state" (channel/interrupted/
	// running) cheaply from one row per running agent — without
	// pulling the full transcript. Returns *ErrNotFound{Kind:"event"}
	// when the run has no events yet (just-created, hasn't streamed
	// anything).
	GetLastEventForRun(ctx context.Context, runID string) (Event, error)

	// GetLastEventOfTypes returns the highest-seq event of the run whose type
	// is one of types — "the latest of these", which the latest event overall
	// cannot answer once other writers append to the run between them. Returns
	// *ErrNotFound{Kind:"event"} when the run has none of them.
	GetLastEventOfTypes(ctx context.Context, runID string, types []string) (Event, error)

	// GetLastEventOfTypesBefore is GetLastEventOfTypes over the run's events
	// with seq < beforeSeq: the latest of these older than a given event. The
	// run read uses it to find where the latest turn's tool calls begin (see
	// awaited.ForRun). Returns *ErrNotFound{Kind:"event"} when there is none.
	GetLastEventOfTypesBefore(ctx context.Context, runID string, types []string, beforeSeq int64) (Event, error)
}

// UsageStore persists the per-call token-usage ledger and its archive rollup.
type UsageStore interface {
	// RecordCallUsage appends one per-call usage row (RFC AV). Append-only; the
	// caller supplies a fully-formed row (identity + tokens + priced cost). It
	// is the granular ledger beneath the FinishRun per-run summary.
	RecordCallUsage(ctx context.Context, row TokenUsageRow) error

	// TokenUsageForRun returns all per-call usage rows for a run, oldest first.
	// Used by the rollup invariant test + (later) the archiver. An empty runID
	// returns the rows that name no run: model calls made outside one (a
	// decision asked over the API), charged to a tenant and user directly.
	TokenUsageForRun(ctx context.Context, runID string) ([]TokenUsageRow, error)

	// RecentCallTimings returns the latest TIMED per-call rows (duration_ms set)
	// recorded at or after since — at most perModel per (provider, model) —
	// oldest first, for seeding the throughput estimate at boot (RFC DT). Only
	// the fields the estimate reads are filled: run_id, provider, model, the
	// token buckets, the timing and ts.
	RecentCallTimings(ctx context.Context, since time.Time, perModel int) ([]TokenUsageRow, error)

	// UsageCallTimings returns the latest timed calls (at most perModel per
	// provider and model) in q's tenant, window and filters, from the
	// per-call ledger — what a usage speed summary reads (RFC FM D6). Only
	// Provider, Model, OutputTokens, DurationMs, TTFTMs and DecodeMs are set.
	UsageCallTimings(ctx context.Context, q UsageQuery, perModel int) ([]TokenUsageRow, error)

	// RunCostSummary sums a run's per-call token_usage ledger into its authoritative
	// per-run cost (RFC AV): cost = SUM(token_usage.cost), currency = MAX(cost_currency)
	// among priced rows, priced = at least one non-NULL cost row. FinishRun uses this
	// so runs.cost == Σ(ledger) BY CONSTRUCTION — it can't disagree with the ledger on
	// a mid-run fallback (where pricing the final model × cumulative tokens differs
	// from summing each call at its own model). An unpriced run (no priced rows) yields
	// currency="" so the caller stores a NULL cost, preserving the NULL-vs-zero
	// distinction (a genuine zero — mock/code-js — carries a currency). An empty
	// runID names no run and sums nothing: it must not collect the calls made
	// outside any run, which share the empty run_id.
	RunCostSummary(ctx context.Context, runID string) (cost float64, currency string, priced bool, err error)

	// UsageReport aggregates the token_usage ledger for a report (RFC AV Phase 2):
	// summed tokens + cost grouped by the requested dimensions, over an optional
	// tenant + time window. The operator bill (source=operator) and per-tenant
	// consumption fall out of the group-by + a source dimension. Reads recent
	// per-call rows UNION the compact usage_archive rollup, so old (pruned)
	// windows still report.
	UsageReport(ctx context.Context, q UsageQuery) ([]UsageAggregate, error)

	// RollupAndPruneUsage folds every token_usage row older than olderThan into
	// usage_archive (day-bucketed, summed per dimension tuple; ON CONFLICT adds)
	// and deletes the rolled-up raw rows. The rollup-and-prune sweeper calls this
	// on a timer (RFC AV Phase 2b).
	//
	// It works oldest first in batches of UsageRollupBatch rows, each its own
	// transaction. The invariant: the rows a batch adds to the archive are
	// exactly the rows it deletes, and both commit together. So a row is counted
	// once at every moment, in the detail or in the archive, and a call that
	// stops early (deadline, fault) keeps its finished batches; the next one
	// goes on from there. pruned counts the raw rows of the finished batches,
	// also when err is non-nil.
	RollupAndPruneUsage(ctx context.Context, olderThan time.Time) (pruned int, err error)
}

// UsageRollupBatch is how many ledger rows one RollupAndPruneUsage transaction
// moves. Far below what the sweeper's 30 s allows on a slow database, so a
// backlog of any size makes progress on every tick; on SQLite it also bounds
// how long the rollup holds the one write lock.
const UsageRollupBatch = 5000

// TokenLimitStore persists per-scope token budgets and the month-to-date
// usage they count beyond the ledger (restored carry, unmeasured estimates).
type TokenLimitStore interface {
	// TokenLimitPut upserts one per-scope token budget on its
	// (tenant_id, scope, scope_id) primary key (RFC AW). A nil SoftLimit/
	// HardLimit stores NULL for that tier (unset). Idempotent.
	TokenLimitPut(ctx context.Context, row TokenLimitRow) error

	// TokenLimitDelete removes the budget for a scope → the scope is unlimited
	// again. A no-op (no error) when the row does not exist.
	TokenLimitDelete(ctx context.Context, tenantID, scope, scopeID string) error

	// TokenLimitsAll returns every token-limit row (RFC AW). The in-memory limits
	// tracker caches these at boot + on CRUD; tenant filtering for the read API
	// happens at the HTTP layer, so this returns all rows unscoped.
	TokenLimitsAll(ctx context.Context) ([]TokenLimitRow, error)

	// TokenLimitGet returns one scope's budget; *ErrNotFound when it has
	// none.
	TokenLimitGet(ctx context.Context, tenantID, scope, scopeID string) (TokenLimitRow, error)

	// UsageCarryRaise stores the month-to-date usage a snapshot restore carried
	// in for (TenantID, UserID, Month), keeping the LARGER of the stored and the
	// incoming Tokens, and returns how much the stored value grew (0 when it
	// already held at least as much). Taking the maximum makes a re-restore of
	// the same snapshot a no-op, and a later snapshot of the same month raise
	// the carry rather than add to it. A zero Tokens is a no-op; a negative one
	// is refused.
	UsageCarryRaise(ctx context.Context, row UsageCarryRow) (grew int64, err error)

	// UsageEstimateAdd adds tokens to the estimated usage of (tenantID, userID)
	// for the UTC month starting at month. Unlike UsageCarryRaise it ADDS: each
	// call is one unmeasured model call. A zero is a no-op; a negative count is
	// refused.
	UsageEstimateAdd(ctx context.Context, tenantID, userID string, month time.Time, tokens int64) error

	// UsageCarryForMonth returns every carry row for one UTC month start.
	// limits.MonthToDate adds them to the ledger aggregate. They are never part
	// of UsageReport: the carry is budget state, not billing data.
	UsageCarryForMonth(ctx context.Context, month time.Time) ([]UsageCarryRow, error)

	// UsageCarryCountSubject / UsageCarryDeleteSubject count and delete one
	// subject's carry rows across every month, for subject erasure.
	UsageCarryCountSubject(ctx context.Context, tenantID, userID string) (int, error)
	UsageCarryDeleteSubject(ctx context.Context, tenantID, userID string) (int, error)
}

// RetentionStore holds the retention and deletion surface: timed retention
// overrides, aged-session discovery, cascade and run-tree deletes, and the
// retired-def purge.
type RetentionStore interface {
	// RetentionOverridePut sets the timed override for (TenantID, Agent),
	// replacing any there, and removes rows that expired before now.
	RetentionOverridePut(ctx context.Context, row RetentionOverrideRow, now time.Time) error
	// RetentionOverrideDelete ends the override for (tenantID, agent). It
	// reports whether there was one.
	RetentionOverrideDelete(ctx context.Context, tenantID, agent string) (bool, error)
	// RetentionOverrideActive reports whether (tenantID, agent) has an
	// override that has not run out at now.
	RetentionOverrideActive(ctx context.Context, tenantID, agent string, now time.Time) (bool, error)
	// RetentionOverridesActive lists every override that has not run out at
	// now, across tenants, ordered by tenant and agent.
	RetentionOverridesActive(ctx context.Context, now time.Time) ([]RetentionOverrideRow, error)

	// PrunableAgedSessions returns session ids where EVERY run is terminal
	// (completed/failed/cancelled) with no run running/paused/pausing, and the
	// session's most-recent completed_at is older than olderThan. Oldest first,
	// capped at limit. The archiver (RFC AV Phase 2b2) prunes by SESSION, not by
	// run — the continuation path replays GetTranscript(session_id) (all runs),
	// so pruning one aged run inside a still-continued session would corrupt the
	// transcript. A session with any non-terminal run is never returned. A PINNED
	// session (sessions.pinned) is likewise never returned — pinning exempts a
	// chat from ALL automated retention (the RFC BM chats sweeper + this legacy
	// RFC AV archiver both consume this list), and is the operator's escape hatch
	// for a chat any age-based sweep would otherwise take.
	//
	// match + agents narrow the result by the session's AUTHORING AGENT
	// (sessions.agent), so one caller can sweep a subset of agents on a different
	// schedule from the rest. See SessionAgentMatch for the three modes and for
	// why an empty name set means opposite things under Only and Except.
	PrunableAgedSessions(ctx context.Context, olderThan time.Time, match SessionAgentMatch, agents []string, limit int) ([]string, error)

	// DeleteSessionCascade deletes a session, all its runs and what is stored
	// about them in one transaction: the same tables DeleteRunSet clears (events,
	// interrupts, evaluations of the runs, memory_pending, session_embeddings).
	// An unknown session is a no-op. It does not check that the runs are finished.
	// An erasure uses it; chat retention uses DeleteAgedSession.
	// token_usage rows are LEFT INTACT — usage has its own retention
	// (RollupAndPruneUsage), and the usage report does not join runs/sessions.
	// RFC AV Phase 2b2.
	DeleteSessionCascade(ctx context.Context, sessionID string) error

	// DeleteAgedSession is DeleteSessionCascade for chat retention, which deletes
	// a chat for its age and not because anyone asked. The rule: nothing an
	// erasure can reach only through a run or a session outlives it. So one kind
	// of row stays: a memory_pending row not yet consolidated, queued into the
	// memory of the chat's own user, which an erasure of that user finds by its
	// scope.
	//
	// The caller listed the session some time ago, so the delete asks
	// PrunableAgedSessions' question again (every run finished before olderThan,
	// none paused, not pinned), inside its transaction and with the session
	// locked against a new run or a pin. false with no error is a session that
	// no longer meets it, or is gone: nothing was deleted.
	DeleteAgedSession(ctx context.Context, sessionID string, olderThan time.Time) (bool, error)

	// MemoryPendingOfAgedSession lists the memory_pending rows DeleteAgedSession
	// would delete with this session, drained or not, so an export can hold them.
	MemoryPendingOfAgedSession(ctx context.Context, sessionID string) ([]MemoryPendingRow, error)

	// DeleteRunSet deletes the named runs and what is stored about them, in one
	// transaction: their events, interrupts, evaluations (by the run they
	// judge) and memory_pending rows, then the run rows. A session is removed —
	// with its session_embeddings row and any memory_pending row naming it —
	// only when none of its runs is left afterwards; sessionIDs names further
	// sessions to remove on the same condition (a session that holds no run at
	// all). The usage ledger (token_usage, usage_archive) is LEFT INTACT.
	//
	// The caller collects the set (a run tree) and authorizes it; the store
	// re-checks, inside the transaction, the two things that can change between
	// that walk and the delete, and deletes nothing when either fails:
	//
	//   - every named run is finished or a never-started draft, and not paused
	//     or pausing (*ErrRunLive names one that is not);
	//   - no run outside the set names a run inside it as its parent, i.e. the
	//     set is still a whole tree (*ErrRunLive names the outside child).
	//
	// Ids that match no row are ignored, so a repeated call returns zero counts.
	DeleteRunSet(ctx context.Context, runIDs, sessionIDs []string) (RunSetDeletion, error)

	// ListPurgeableRetiredDefVersions returns retired-and-old substrate def
	// versions eligible for the RFC BM data-retention purge, for one def-type
	// (agent / skill / team / hook / mcp_server / schedule / a2a_server_card /
	// a2a_agent / webhook / memory_backend — see RetentionDefTables). A row
	// qualifies when ALL of:
	//   - retired = true,
	//   - created_at < olderThan (the age cutoff),
	//   - it is NOT the current active pointer (defence-in-depth: even a
	//     retired-but-active "ActiveRetired" corrupt-legacy row is protected),
	//   - it is not the parent_def_id of a surviving version (leaf-first),
	//   - for "hook" only: no non-terminal run (by status, or pause_state
	//     paused/pausing) names it in run_config.pinned_hooks.defs — resume
	//     fires exactly the pinned versions and fails closed on a missing one,
	//   - and it is beyond the keepLastN most-recent qualifying versions per
	//     (tenant_id, name) — so the N newest retired versions survive as
	//     lineage history. keepLastN=0 keeps none (purge every qualifying row).
	// Ordered (tenant, name, version DESC), capped at limit (<=0 → a sane
	// default). An unknown defType is an error (the def-type is looked up in a
	// hardcoded table allowlist and NEVER interpolated raw). Read-only.
	ListPurgeableRetiredDefVersions(ctx context.Context, defType string, olderThan time.Time, keepLastN, limit int) ([]RetiredDefRef, error)

	// DeleteDefVersions hard-deletes the given def_ids from one def-type's defs
	// table (RFC BM purge). Empty defIDs → (0, nil). Returns the rows-affected
	// count. An unknown defType is an error (allowlist-checked, never
	// interpolated raw). The caller (the retention sweeper) supplies only ids
	// that ListPurgeableRetiredDefVersions returned.
	DeleteDefVersions(ctx context.Context, defType string, defIDs []string) (int, error)
}

// UserStore persists first-class user identities and the derived user and
// tenant activity listings.
type UserStore interface {
	// ListUsers returns the distinct user_ids that have runs in the
	// store, with summary stats per user (run counts by status, last
	// activity). Drives the v0.7.3 Web UI's user picker so operators
	// don't have to type a UUID. Excludes runs with empty user_id
	// (the default for callers that don't supply identity).
	//
	// Capped at 200 users ordered by last_started_at DESC. A bigger
	// list would be a UX problem anyway — the UI then needs filtering
	// rather than dropdown.
	//
	// tenantID scopes the result to one tenant (the Web UI's per-tenant
	// workspace + the super-admin tenant-focus), filtering on the
	// denormalised runs.tenant_id; "" returns all tenants.
	ListUsers(ctx context.Context, tenantID string) ([]UserSummary, error)

	// UserCreate inserts a first-class user identity row (RFC BX P2a).
	// Returns *ErrConflict{Kind:"user", ID:subject} on a (tenant, subject)
	// PK collision. Stamps CreatedAt to now if the caller left it zero.
	// Rejects an AccessMode / Status outside the shared enum (so a direct
	// store caller can't persist a value the wire layer would refuse).
	// A row with ErasedAt set is written as a tombstone (UserRow.AsTombstone).
	UserCreate(ctx context.Context, row UserRow) error
	// UserCreateBudgeted is UserCreate — or, with owner set, UserCreateOwner —
	// that also writes budget as the user's token limit (scope user) in the
	// same transaction, unless a limit for the subject is already there. A
	// create the store refuses writes no budget, and a user it makes never
	// exists without one.
	UserCreateBudgeted(ctx context.Context, row UserRow, owner *AclBindingRow, budget TokenLimitRow) error

	// UserGet returns one identity row by (tenantID, subject). Returns
	// *ErrNotFound{Kind:"user", ID:subject} when the row is absent — so a
	// cross-tenant probe is an opaque miss, never an existence oracle.
	UserGet(ctx context.Context, tenantID, subject string) (UserRow, error)

	// UserList returns every identity row for tenantID ordered by
	// (tenant_id, subject); tenantID "" returns ALL tenants' rows (the
	// super-admin path — mirrors ListUsers' "" = all-tenants convention).
	// Empty slice (not nil) when none match.
	UserList(ctx context.Context, tenantID string) ([]UserRow, error)

	// UserUpdate patches mutable fields on one identity row. Nil patch
	// fields leave the corresponding column unchanged. Returns
	// *ErrNotFound{Kind:"user"} when the (tenant, subject) row is absent,
	// ErrUserErased for an erasure's tombstone (which no patch changes), and
	// rejects an AccessMode / Status outside the shared enum.
	UserUpdate(ctx context.Context, tenantID, subject string, patch UserPatch) error

	// UserDelete hard-deletes one identity row and, in the same transaction,
	// unbinds the subject: its live user-kind ACL bindings are retired and its
	// user-kind group memberships removed (acl_version bumped), so a later
	// user of the same subject inherits nothing. It reports whether a row
	// was removed (false = the row did not exist). The subject's OWNED data
	// (runs / sessions / memory) has no FK to this table and is left intact
	// — deleting the identity record is not the erasure surface. An
	// erasure's tombstone is never deleted: ErrUserErased.
	UserDelete(ctx context.Context, tenantID, subject string) (bool, error)

	// UserLastDeletedAt is when (tenantID, subject)'s user row was last
	// deleted, and whether it ever was: UserDelete marks each deletion in
	// its own transaction (RFC IH §6.13.5), and the mark is never removed,
	// so a missing row of a deleted user is told apart from a deployment
	// that keeps no user rows.
	UserLastDeletedAt(ctx context.Context, tenantID, subject string) (time.Time, bool, error)
	// UserDeletionMarks counts (tenantID, subject)'s deletion marks: what
	// an erasure reports as retained.
	UserDeletionMarks(ctx context.Context, tenantID, subject string) (int, error)

	// ListTenants enumerates tenants that have RUN something, with derived
	// per-tenant counts. A GROUP BY over runs.tenant_id, mirroring ListUsers —
	// there is no tenants table, and this deliberately does not create one.
	//
	// Consequence stated rather than hidden: a tenant that exists (has a minted
	// token, or defs) but has never started a run does NOT appear. An empty result
	// means "no activity", not "no tenants".
	//
	// ADMIN-ONLY at every transport. Not because the counts are sensitive but
	// because the LIST ITSELF is: which tenants exist is precisely what a
	// tenant-confined principal must not learn, which is why every other
	// cross-tenant read here is an opaque not-found rather than a filtered list.
	ListTenants(ctx context.Context) ([]TenantSummary, error)
}

// SnapshotStore persists snapshot rows themselves.
type SnapshotStore interface {
	// ---- v0.8.17 Pause/Resume/Snapshot — Snapshot storage (PR 2) ----

	// SnapshotCreate inserts one row into the snapshots table.
	// Caller computes byte_size + JSON content; store records
	// created_at if zero. Returns *ErrConflict if the id already
	// exists (idempotent caller can detect the collision and skip).
	SnapshotCreate(ctx context.Context, row SnapshotRow) error

	// SnapshotGet returns one row by id, INCLUDING the JSON content
	// (export endpoints need the full payload). Returns *ErrNotFound
	// when no row matches.
	SnapshotGet(ctx context.Context, id string) (SnapshotRow, error)

	// SnapshotList returns snapshot metadata (no JSON content — the
	// list endpoint shows id/created_at/label/byte_size only, keeping
	// the response cheap when there are hundreds of snapshots). The
	// optional labelContains parameter narrows by case-insensitive
	// substring match; empty string returns all. limit caps the
	// result count (0 = no cap; recommend 200 default at the handler
	// layer to bound payload size).
	SnapshotList(ctx context.Context, labelContains string, limit int) ([]SnapshotListEntry, error)

	// SnapshotDelete removes one snapshot. Returns true when a row
	// was removed (existed pre-call); false when no match. Never
	// returns an error for the "doesn't exist" case — idempotent
	// delete is the operator-friendly default.
	SnapshotDelete(ctx context.Context, id string) (bool, error)
}

// TranscriptQuery selects part of a session's transcript. The zero value
// selects all of it.
type TranscriptQuery struct {
	// After and Before bound Seq, both exclusive; 0 is no bound.
	After, Before int64
	// Types keeps only events of these types; empty keeps every type.
	Types []string
	// Limit caps the rows; 0 is no cap. The oldest ones are returned, or with
	// Newest the newest.
	Limit  int
	Newest bool
}

// SnapshotReadStore holds the bulk readers a snapshot capture uses.
type SnapshotReadStore interface {
	// ---- v0.8.17 Snapshot capture — bulk readers (PR 2.3a) ----
	//
	// The methods below return ALL rows in their tables. They power
	// the snapshot package's Capture(), which reads every section
	// into a single in-memory JSON envelope. Cost profile is
	// O(rows-in-table). NOT for hot-path queries.
	//
	// The readers of the tables that grow with use (memory, its previous
	// values and queue, dirents, channel messages, evaluations) take optional
	// checks. Each is called with every row as it is read; its first error
	// ends the read and is returned, so a capture over its size cap stops
	// before the whole table is in memory. A check must not use the store: the
	// read holds its connection.

	// SnapshotReadAgentDefs returns every row in agent_defs across
	// all names + versions. Ordered by (name ASC, version ASC) so
	// the snapshot envelope's section is deterministic across
	// repeated captures of an unchanged store (round-trip tests
	// depend on this).
	SnapshotReadAgentDefs(ctx context.Context) ([]AgentDefRow, error)

	// SnapshotReadAgentDefActive returns every row in
	// agent_def_active. Ordered by name ASC for determinism.
	SnapshotReadAgentDefActive(ctx context.Context) ([]AgentDefActiveEntry, error)

	// SnapshotReadSkillDefs returns every row in skill_defs across
	// all names + versions. Ordered by (name ASC, version ASC) for
	// snapshot determinism. Mirrors SnapshotReadAgentDefs.
	SnapshotReadSkillDefs(ctx context.Context) ([]SkillDefRow, error)

	// SnapshotReadSkillDefActive returns every row in
	// skill_def_active. Ordered by name ASC for determinism.
	SnapshotReadSkillDefActive(ctx context.Context) ([]SkillDefActiveEntry, error)

	// SnapshotReadTeamDefs returns every row in teamdefs across
	// all names + versions. Ordered by (name ASC, version ASC) for
	// snapshot determinism. Mirrors SnapshotReadSkillDefs.
	SnapshotReadTeamDefs(ctx context.Context) ([]TeamDefRow, error)

	// SnapshotReadTeamDefActive returns every row in
	// teamdef_active. Ordered by name ASC for determinism.
	SnapshotReadTeamDefActive(ctx context.Context) ([]TeamDefActiveEntry, error)

	// SnapshotReadHookDefs returns every row in hook_defs, ordered by
	// (tenant_id ASC, name ASC, version ASC) for snapshot determinism.
	SnapshotReadHookDefs(ctx context.Context) ([]HookDefRow, error)

	// SnapshotReadHookDefActive returns every row in hook_def_active,
	// ordered by (tenant_id ASC, name ASC).
	SnapshotReadHookDefActive(ctx context.Context) ([]HookDefActiveEntry, error)

	// SnapshotReadMCPServerDefs — v0.9.x mirror of SnapshotReadSkillDefs.
	SnapshotReadMCPServerDefs(ctx context.Context) ([]MCPServerDefRow, error)

	// SnapshotReadMCPServerDefActive — v0.9.x mirror.
	SnapshotReadMCPServerDefActive(ctx context.Context) ([]MCPServerDefActiveEntry, error)

	// SnapshotReadScheduleDefs returns every schedule_defs row, every
	// tenant's, ordered by (tenant_id, name, version) — lineage-safe for a
	// restore that inserts in the same order.
	SnapshotReadScheduleDefs(ctx context.Context) ([]ScheduleDefRow, error)

	// SnapshotReadScheduleDefActive returns every schedule_def_active row,
	// ordered by (tenant_id, name).
	SnapshotReadScheduleDefActive(ctx context.Context) ([]ScheduleDefActiveEntry, error)

	// SnapshotReadScheduleRunState returns every schedule_run_state row,
	// ordered by def_id.
	SnapshotReadScheduleRunState(ctx context.Context) ([]ScheduleRunStateRow, error)
	// SnapshotReadScheduleActiveRuns returns every schedule_active_runs row.
	SnapshotReadScheduleActiveRuns(ctx context.Context) ([]ScheduleActiveRun, error)

	// SnapshotReadWebhookDefs / SnapshotReadA2AAgentDefs /
	// SnapshotReadA2AServerCardDefs return every row of the def table, every
	// tenant's, ordered by (tenant_id, name, version) — lineage-safe for a
	// restore that inserts in the same order.
	SnapshotReadWebhookDefs(ctx context.Context) ([]WebhookDefRow, error)
	SnapshotReadA2AAgentDefs(ctx context.Context) ([]A2AAgentDefRow, error)
	SnapshotReadA2AServerCardDefs(ctx context.Context) ([]A2AServerCardDefRow, error)

	// SnapshotReadWebhookDefActive / SnapshotReadA2AAgentDefActive /
	// SnapshotReadA2AServerCardDefActive return every active pointer,
	// ordered by (tenant_id, name).
	SnapshotReadWebhookDefActive(ctx context.Context) ([]WebhookDefActiveEntry, error)
	SnapshotReadA2AAgentDefActive(ctx context.Context) ([]A2AAgentDefActiveEntry, error)
	SnapshotReadA2AServerCardDefActive(ctx context.Context) ([]A2AServerCardDefActiveEntry, error)

	// SnapshotReadMemoryBackendDefs / SnapshotReadDocumentSourceDefs return
	// every row of the def table, every tenant's, ordered by (tenant_id,
	// name, version); their *Active twins return every active pointer,
	// ordered by (tenant_id, name). Same shape as the webhook and A2A reads.
	SnapshotReadMemoryBackendDefs(ctx context.Context) ([]MemoryBackendDefRow, error)
	SnapshotReadDocumentSourceDefs(ctx context.Context) ([]DocumentSourceDefRow, error)
	SnapshotReadMemoryBackendDefActive(ctx context.Context) ([]MemoryBackendDefActiveEntry, error)
	SnapshotReadDocumentSourceDefActive(ctx context.Context) ([]DocumentSourceDefActiveEntry, error)

	// SnapshotReadVolumeDefs returns every persistent dynamic volume row,
	// every tenant's, ordered by (tenant_id, name). The capture reads only
	// the mode from each definition; the stored path never travels.
	SnapshotReadVolumeDefs(ctx context.Context) ([]VolumeDefRow, error)

	// SnapshotReadWorkspaces returns every workspace row, every tenant's,
	// ordered by (tenant_id, id). The capture keeps the run-owned and
	// parked rows that are ready or lost (RFC GW P12); files never travel.
	SnapshotReadWorkspaces(ctx context.Context) ([]WorkspaceRow, error)

	// SnapshotReadMemory returns every memory row across all scopes and
	// tenants, tagged with tenant_id + scope + scope_id. Ordered by
	// (scope ASC, scope_id ASC, key ASC). Filters out expired rows
	// (consistent with MemoryGet's behaviour) so the snapshot doesn't
	// carry already-stale entries.
	SnapshotReadMemory(ctx context.Context, check ...func(MemorySnapshotEntry) error) ([]MemorySnapshotEntry, error)

	// SnapshotReadMemoryPrevious returns every unexpired memory_prev row, every
	// tenant's (RFC HW §3.7), as SnapshotReadMemory leaves expired rows out. A
	// restore keeps the times, and the sweep on the target removes what has
	// run past the window since.
	SnapshotReadMemoryPrevious(ctx context.Context, check ...func(MemoryPreviousSnapshotEntry) error) ([]MemoryPreviousSnapshotEntry, error)

	// SnapshotReadMemoryPending returns every UN-DRAINED consolidation-queue
	// row (drained_at IS NULL), every tenant's and every target's, ordered by
	// (tenant_id, scope, scope_id, created_at, id) — each target's rows in the
	// order its consolidator would drain them. A drained row is history, not
	// work, so it is never returned; DrainedAt is always zero.
	SnapshotReadMemoryPending(ctx context.Context, check ...func(MemoryPendingRow) error) ([]MemoryPendingRow, error)

	// SnapshotReadDirents returns every Path-tree entry, every tenant's and
	// every (scope, scope_id) tree's, ordered by (tenant_id, scope, scope_id,
	// parent_path, name). DirentList and DirentListUnder are per-tree.
	SnapshotReadDirents(ctx context.Context, check ...func(DirentRow) error) ([]DirentRow, error)

	// SnapshotReadAcl returns every tenant's RFC EY rows — lists, groups,
	// memberships and bindings, retired ones too — each ordered by tenant
	// then its key, for snapshot determinism. AclDefList and friends are
	// per-tenant.
	SnapshotReadAcl(ctx context.Context) (AclSnapshot, error)

	// SnapshotReadChannelMessages returns every channel_messages row.
	// Filters out expired rows. Ordered by (channel ASC, scope ASC,
	// scope_id ASC, visible_at ASC, id ASC) — matches the natural
	// delivery order so restore replays messages in their original
	// sequence.
	SnapshotReadChannelMessages(ctx context.Context, check ...func(ChannelMessage) error) ([]ChannelMessage, error)

	// SnapshotReadChannelCursors returns every channel_cursors row, the
	// subscribers' own included. Ordered by (tenant_id, channel, scope,
	// scope_id, subscriber) for determinism.
	SnapshotReadChannelCursors(ctx context.Context) ([]ChannelCursorEntry, error)

	// SnapshotReadEvaluations returns every evaluations row, ordered
	// by created_at ASC. The snapshot envelope's evaluations section
	// preserves submission order so post-restore Evaluation.aggregate
	// queries see the same time series.
	SnapshotReadEvaluations(ctx context.Context, check ...func(EvaluationRow) error) ([]EvaluationRow, error)
}

// CheckRow runs a bulk reader's row checks; see SnapshotReadStore.
func CheckRow[R any](row R, checks []func(R) error) error {
	for _, check := range checks {
		if err := check(row); err != nil {
			return err
		}
	}
	return nil
}

// SnapshotRestoreStore holds the idempotent raw inserts a snapshot restore
// uses.
type SnapshotRestoreStore interface {
	// ---- v0.8.17 Snapshot restore — idempotent raw inserts (PR 3.2a) ----
	//
	// The methods below INSERT rows with caller-supplied IDs +
	// timestamps + values, using ON CONFLICT DO NOTHING (Postgres) /
	// INSERT OR IGNORE (SQLite) semantics so a second restore of the
	// same envelope is a clean no-op. Distinct from the "live" insert
	// methods (CreateSession, AppendEvent, etc.) which mint their own
	// IDs and assume an empty starting state.
	//
	// All SnapshotRestore* methods are best-effort idempotent — if a
	// row with the same PK exists, the call silently succeeds. The
	// snapshot.Restore function relies on this to support partial
	// re-runs after a failed restore.
	//
	// Each method returns (inserted bool, err error). `inserted` is
	// true when a new row was actually written; false when the
	// underlying ON CONFLICT DO NOTHING / INSERT OR IGNORE swallowed
	// the row (or the equivalent UPSERT path observed an existing
	// row). Callers in internal/snapshot use this to increment
	// per-section counters only on real inserts so the
	// snapshotRestoreResponse a second (idempotent) restore returns
	// reads as "0 inserted" rather than misleadingly repeating the
	// first call's counts.

	// SnapshotRestoreSession inserts a session row preserving the
	// caller-supplied ID + CreatedAt. Idempotent.
	SnapshotRestoreSession(ctx context.Context, sess Session) (bool, error)

	// SnapshotRestoreRun inserts a run row preserving every field
	// including PauseState. Idempotent.
	SnapshotRestoreRun(ctx context.Context, r Run) (bool, error)

	// SnapshotRestoreRunEvents writes one restored run's transcript in a
	// single transaction and returns how many events it wrote. Each event
	// gets a seq minted by THIS store, in slice order; the Seq, RunID and
	// SessionID on the elements are ignored. A captured seq is the source
	// instance's key in a table-global sequence, so keeping it collides
	// with this store's own history and, on postgres, leaves the sequence
	// behind the restored rows.
	//
	// Idempotent per run: when the run already holds any event here (a
	// re-restore, or a restore onto the instance the run lives on) nothing
	// is written and 0 is returned. The check is in the same transaction
	// as the writes, so an interrupted restore leaves no partial transcript
	// to be mistaken for a finished one.
	SnapshotRestoreRunEvents(ctx context.Context, runID, sessionID string, events []Event) (int, error)

	// SnapshotRestoreAgentDef inserts one agent_defs row preserving
	// the supplied DefID + Version + parent linkage. Idempotent.
	SnapshotRestoreAgentDef(ctx context.Context, r AgentDefRow) (bool, error)

	// SnapshotRestoreAgentDefActive inserts one agent_def_active
	// pointer. ON CONFLICT (tenant_id, name) DO NOTHING — preserves the
	// snapshot's promoted_at + promoted_by_agent_id on first restore;
	// subsequent restores leave the row alone. `inserted` is true only
	// on the first write (no prior row for the (tenant_id, name)).
	SnapshotRestoreAgentDefActive(ctx context.Context, entry AgentDefActiveEntry) (bool, error)

	// SnapshotRestoreSkillDef mirrors SnapshotRestoreAgentDef for
	// skill_defs. Idempotent on def_id.
	SnapshotRestoreSkillDef(ctx context.Context, r SkillDefRow) (bool, error)

	// SnapshotRestoreSkillDefActive mirrors SnapshotRestoreAgentDefActive
	// for skill_def_active. ON CONFLICT (tenant_id, name) DO NOTHING.
	SnapshotRestoreSkillDefActive(ctx context.Context, entry SkillDefActiveEntry) (bool, error)

	// SnapshotRestoreTeamDef mirrors SnapshotRestoreSkillDef for
	// teamdefs. Idempotent on def_id.
	SnapshotRestoreTeamDef(ctx context.Context, r TeamDefRow) (bool, error)

	// SnapshotRestoreTeamDefActive mirrors SnapshotRestoreSkillDefActive
	// for teamdef_active. ON CONFLICT (tenant_id, name) DO NOTHING.
	SnapshotRestoreTeamDefActive(ctx context.Context, entry TeamDefActiveEntry) (bool, error)

	// SnapshotRestoreHookDef mirrors SnapshotRestoreTeamDef for hook_defs.
	// Idempotent on def_id.
	SnapshotRestoreHookDef(ctx context.Context, r HookDefRow) (bool, error)

	// SnapshotRestoreHookDefActive mirrors SnapshotRestoreTeamDefActive for
	// hook_def_active. ON CONFLICT (tenant_id, name) DO NOTHING.
	SnapshotRestoreHookDefActive(ctx context.Context, entry HookDefActiveEntry) (bool, error)

	// SnapshotRestoreMCPServerDef — v0.9.x mirror.
	SnapshotRestoreMCPServerDef(ctx context.Context, r MCPServerDefRow) (bool, error)

	// SnapshotRestoreMCPServerDefActive — v0.9.x mirror.
	SnapshotRestoreMCPServerDefActive(ctx context.Context, entry MCPServerDefActiveEntry) (bool, error)

	// SnapshotRestoreScheduleDef inserts one schedule_defs row keeping every
	// column. A row already on def_id is left alone (inserted=false); a
	// different row already on (tenant_id, name, version) is an error, so
	// the caller can say which live row stood.
	SnapshotRestoreScheduleDef(ctx context.Context, r ScheduleDefRow) (bool, error)

	// SnapshotRestoreScheduleDefActive inserts one schedule_def_active row.
	// ON CONFLICT (tenant_id, name) DO NOTHING: the live pointer stands.
	SnapshotRestoreScheduleDefActive(ctx context.Context, entry ScheduleDefActiveEntry) (bool, error)

	// SnapshotRestoreScheduleRunState inserts one schedule_run_state row
	// writing EVERY column, fire_count included. ON CONFLICT (def_id) DO
	// NOTHING, so a re-restore never resets the target's count.
	// ScheduleRunStateSeed must not be used for this: its conflict branch
	// resets next_run_at and its insert zeroes fire_count.
	SnapshotRestoreScheduleRunState(ctx context.Context, r ScheduleRunStateRow) (bool, error)
	// SnapshotRestoreScheduleActiveRun inserts one schedule_active_runs row; a
	// live row on run_id stands. Reports whether it inserted.
	SnapshotRestoreScheduleActiveRun(ctx context.Context, r ScheduleActiveRun) (bool, error)

	// SnapshotRestoreWebhookDef / SnapshotRestoreA2AAgentDef /
	// SnapshotRestoreA2AServerCardDef insert one def row keeping every
	// column. As for schedules, the conflict target is def_id ONLY: a row
	// already on def_id is left alone (inserted=false), and a different row
	// already on (tenant_id, name, version) — the target's own yaml
	// bootstrap, say — is an error the caller reports, not a silent skip.
	SnapshotRestoreWebhookDef(ctx context.Context, r WebhookDefRow) (bool, error)
	SnapshotRestoreA2AAgentDef(ctx context.Context, r A2AAgentDefRow) (bool, error)
	SnapshotRestoreA2AServerCardDef(ctx context.Context, r A2AServerCardDefRow) (bool, error)

	// SnapshotRestoreWebhookDefActive / SnapshotRestoreA2AAgentDefActive /
	// SnapshotRestoreA2AServerCardDefActive insert one active pointer. ON
	// CONFLICT (tenant_id, name) DO NOTHING: the live pointer stands.
	SnapshotRestoreWebhookDefActive(ctx context.Context, entry WebhookDefActiveEntry) (bool, error)
	SnapshotRestoreA2AAgentDefActive(ctx context.Context, entry A2AAgentDefActiveEntry) (bool, error)
	SnapshotRestoreA2AServerCardDefActive(ctx context.Context, entry A2AServerCardDefActiveEntry) (bool, error)

	// SnapshotRestoreMemoryBackendDef / SnapshotRestoreDocumentSourceDef
	// insert one def row keeping every column, with the webhook and A2A
	// rule: conflict target def_id ONLY, so a different live row on
	// (tenant_id, name, version) is an error the caller reports. Their
	// *Active twins insert one pointer; the live pointer stands.
	SnapshotRestoreMemoryBackendDef(ctx context.Context, r MemoryBackendDefRow) (bool, error)
	SnapshotRestoreDocumentSourceDef(ctx context.Context, r DocumentSourceDefRow) (bool, error)
	SnapshotRestoreMemoryBackendDefActive(ctx context.Context, entry MemoryBackendDefActiveEntry) (bool, error)
	SnapshotRestoreDocumentSourceDefActive(ctx context.Context, entry DocumentSourceDefActiveEntry) (bool, error)

	// SnapshotRestoreVolumeDef inserts one volume_defs row keeping its
	// created_at and updated_at. A volume already on (tenant_id, name) is
	// left alone, so `inserted` is true only on the first write. left is as for
	// VolumeDefCreate, with the same ErrVolumeDefChanged. The caller
	// derives Definition's path on this host; the store never checks it.
	SnapshotRestoreVolumeDef(ctx context.Context, row VolumeDefRow, left DefPromoter) (bool, error)

	// SnapshotRestoreMemory inserts one memory row preserving
	// TenantID + CreatedAt + UpdatedAt + ExpiresAt + Value. Idempotent
	// on (tenant_id, scope, scope_id, key). An entry with no TenantID
	// (an older snapshot) restores under the legacy tenant "".
	SnapshotRestoreMemory(ctx context.Context, entry MemorySnapshotEntry) (bool, error)

	// SnapshotRestoreMemoryPrevious inserts one memory_prev row keeping its
	// times. A key that already has a previous value on the target is left
	// alone, so a restore never replaces a newer one; `inserted` is true only
	// on the first write.
	SnapshotRestoreMemoryPrevious(ctx context.Context, entry MemoryPreviousSnapshotEntry) (bool, error)

	// SnapshotRestoreMemoryPending inserts one consolidation-queue row as
	// UN-DRAINED, keeping its id, target (tenant, scope, scope_id), payload,
	// origin, source ids and created_at. row.DrainedAt is ignored: a restored
	// row is work the target's consolidator still has to do. A row already on
	// the id is left alone — including one the target has since drained, so a
	// re-restore never queues it a second time — and `inserted` is true only
	// on the first write. MemoryPendingEnqueue cannot serve: it is a plain
	// insert that errors on an existing id and stamps its own created_at.
	SnapshotRestoreMemoryPending(ctx context.Context, row MemoryPendingRow) (bool, error)

	// SnapshotRestoreDirent inserts one Path-tree entry at its full coordinate
	// (tenant_id, scope, scope_id, parent_path, name), keeping kind,
	// resource_ref, created_at and updated_at. An entry already on the
	// coordinate is left alone and `inserted` is false: DirentCreate is an
	// upsert that would re-point a live name and reset its updated_at, which a
	// restore must never do. The caller validates the row; the store does not.
	SnapshotRestoreDirent(ctx context.Context, row DirentRow) (bool, error)

	// SnapshotRestoreChannelMessage inserts one channel_messages row
	// preserving the ID + timestamps. Idempotent on id (PK).
	SnapshotRestoreChannelMessage(ctx context.Context, msg ChannelMessage) (bool, error)

	// SnapshotRestoreChannelCursor inserts one channel_cursors row under
	// entry.TenantID, preserving the snapshot's cursor + updated_at. A row
	// already on (tenant_id, channel, scope, scope_id, subscriber) is left alone, so a
	// re-restore never rewinds a live cursor; `inserted` is true only on
	// the first write.
	SnapshotRestoreChannelCursor(ctx context.Context, entry ChannelCursorEntry) (bool, error)

	// SnapshotRestoreEvaluation inserts one evaluation row
	// preserving EvalID + CreatedAt + emitter fields. Idempotent
	// on eval_id.
	SnapshotRestoreEvaluation(ctx context.Context, r EvaluationRow) (bool, error)

	// SnapshotRestoreTokenLimit inserts one token_limits row, keeping its
	// updated_at. A budget already set on (tenant_id, scope, scope_id) is left
	// alone — TokenLimitPut is an upsert and would overwrite it — so a restore
	// never rolls back a newer target budget; `inserted` is true only on the
	// first write.
	SnapshotRestoreTokenLimit(ctx context.Context, row TokenLimitRow) (bool, error)

	// SnapshotRestoreAclDef / SnapshotRestoreGroup / SnapshotRestoreGroupMember
	// / SnapshotRestoreAclBinding insert one RFC EY row keeping its version,
	// timestamps and author. Each re-runs the write surface's validation
	// (names, the rule list against THIS build's catalog, membership
	// existence and the nesting cap, the binding's shape), so an envelope
	// cannot store a row no author here could have. A row already on its key
	// — (tenant_id, name) for a list or group, the full edge for a
	// membership, binding_id for a binding — is left alone and `inserted` is
	// false: the live row stands, as in every other section. A real insert
	// bumps the tenant's acl_version in the same transaction, so a cached set
	// on any replica sees it on its next version check. A user membership or
	// a live user/token binding first revokes that user's manager-issued
	// links (AuthRevokeManagerIssued), as GroupMemberAdd and AclBindingPut do.
	SnapshotRestoreAclDef(ctx context.Context, row AclDefRow) (bool, error)
	SnapshotRestoreGroup(ctx context.Context, row GroupRow) (bool, error)
	SnapshotRestoreGroupMember(ctx context.Context, row GroupMemberRow) (bool, error)
	SnapshotRestoreAclBinding(ctx context.Context, row AclBindingRow) (bool, error)
}

// MemoryStore persists key/value Memory rows and their provenance.
type MemoryStore interface {
	// tenantID is the leading isolation axis on every Memory* method
	// below (RFC BL). It is server-supplied (from RunIdentity / the def
	// row / the authenticated principal) — NEVER model- or wire-derived
	// — and is filtered `WHERE tenant_id = $N` with the row's PK widened
	// to lead with it, mirroring the definition-plane idiom (migration
	// 0037). "" is the shared/legacy tenant; a freshly-migrated
	// single-tenant DB is entirely "" and reads byte-identical to the
	// pre-RFC-BL behaviour. `global` scope always uses "".
	//
	// MemorySet writes a Memory entry. ttl > 0 sets an expiry; ttl <= 0
	// stores with no expiry (the row's expires_at column is NULL). The
	// row is upserted on the (tenantID, scope, scopeID, key) primary key —
	// re-writes overwrite the value and bump updated_at. Implementations
	// are responsible for surfacing wire-level constraints (max value
	// bytes, scope quota) as ErrMemoryQuotaExceeded — the tool layer
	// trusts the store's verdict.
	MemorySet(ctx context.Context, tenantID string, scope MemoryScope, scopeID, key string, value json.RawMessage, ttl time.Duration) error
	// MemorySetTimed is the single write implementation behind MemorySet and
	// MemorySetProvenance, which delegate to it with the extra arguments zeroed
	// (RFC CL). Every time's ZERO VALUE writes NULL — an undated row — so the two
	// older entry points keep their exact prior behaviour.
	MemorySetTimed(ctx context.Context, tenantID string, scope MemoryScope, scopeID, key string, value json.RawMessage, ttl time.Duration, prov MemoryProvenance, times MemoryTimes) error

	// MemorySetProvenance is MemorySet plus the RFC BL provenance columns —
	// WHERE this fact came from and what kind of fact it is. Identical upsert
	// semantics (including reviving a superseded row); the provenance fields
	// are overwritten wholesale on every write, so a re-derived fact carries
	// the CURRENT source rather than the first one. A zero MemoryProvenance
	// writes NULLs and is then equivalent to MemorySet.
	//
	// Split from MemorySet rather than widening it so every existing caller
	// (and every hot read path) stays byte-identical: only a consolidation
	// write pays for the extra columns.
	MemorySetProvenance(ctx context.Context, tenantID string, scope MemoryScope, scopeID, key string, value json.RawMessage, ttl time.Duration, prov MemoryProvenance) error

	// MemoryProvenanceGet reads back one row's provenance. Returns
	// *ErrNotFound when the key does not exist (or is superseded/expired —
	// the same visibility rule MemoryGet applies). Lets an operator (and the
	// consolidator itself) see which run distilled a fact without widening
	// MemoryGet's SELECT for every reader.
	MemoryProvenanceGet(ctx context.Context, tenantID string, scope MemoryScope, scopeID, key string) (MemoryProvenance, error)

	// MemoryGet reads one entry. Returns *ErrNotFound for both "key
	// missing" and "key expired" — callers don't need to distinguish.
	// Implementations MUST treat an entry whose expires_at is in the
	// past as missing (returns ErrNotFound) regardless of whether the
	// sweeper has reaped it yet — the sweeper is best-effort.
	MemoryGet(ctx context.Context, tenantID string, scope MemoryScope, scopeID, key string) (MemoryEntry, error)

	// MemoryDelete removes an entry. Returns true when a row was
	// actually deleted, false when the key didn't exist (or had
	// already expired). Both are non-error paths.
	MemoryDelete(ctx context.Context, tenantID string, scope MemoryScope, scopeID, key string) (bool, error)

	// MemoryDeleteScope removes EVERY entry under (tenantID, scope, scopeID) and
	// returns the memory-table row count deleted (memory_embeddings rows cascade
	// via their FK). It ALSO clears the scope's consolidation state in the same
	// transaction — memory_pending (the enqueue queue) and memory_cursors (the
	// watermark + lease), neither FK-linked to memory, so a memory-only delete
	// would orphan them. Used by the RFC BM retention sweeper to reclaim a
	// fully-retired agent's accumulated base-memory k/v. It scopes by tenantID,
	// so a caller reclaiming an agent name that is dead across multiple tenants
	// must fan out one call per tenant (or use "" for the legacy/shared tenant) —
	// a single call touches only the given tenant's rows.
	MemoryDeleteScope(ctx context.Context, tenantID string, scope MemoryScope, scopeID string) (int, error)

	// MemoryCountScope counts EXACTLY the memory-table rows MemoryDeleteScope would
	// delete for (tenantID, scope, scopeID): the same predicate, with no expiry or
	// superseded filter, because the delete removes those rows too. It is how an
	// erasure's report and dry run preview a scope delete. Counting by listing was
	// wrong twice over: a list is capped, and it hides the rows a delete still takes.
	MemoryCountScope(ctx context.Context, tenantID string, scope MemoryScope, scopeID string) (int, error)

	// MemoryList returns entries for the (scope, scopeID) tuple whose
	// key starts with prefix. An empty prefix returns every key in the
	// scope. Capped at limit rows; if more rows would match, callers
	// see truncated == true. Expired rows are filtered out — callers
	// never see them.
	MemoryList(ctx context.Context, tenantID string, scope MemoryScope, scopeID, prefix string, limit int) (entries []MemoryEntry, truncated bool, err error)

	// MemoryIncrement is an atomic add over the JSON-number value at
	// (scope, scopeID, key). If the key doesn't exist, it's created
	// with the delta as the value. If the existing value isn't a
	// JSON number, returns ErrMemoryWrongType. Optional ttl sets (or
	// resets, on a re-incr) the expiry; ttl <= 0 keeps the existing
	// expiry untouched (or no expiry on a fresh row).
	MemoryIncrement(ctx context.Context, tenantID string, scope MemoryScope, scopeID, key string, delta int64, ttl time.Duration) (int64, error)

	// MemoryAtomicUpdate runs `reducer` as an atomic read-modify-write
	// against (scope, scopeID, key). The reducer receives the current
	// value (empty json.RawMessage when the row doesn't exist) and
	// returns the new value. The store wraps the call in a per-row
	// lock + transaction so concurrent updates serialize cleanly.
	//
	// Used by the Memory tool's reducer ops (merge / append_dedupe /
	// bounded_list) in v0.12.x — each op constructs a different
	// reducer closure but reuses this single atomic primitive.
	//
	// ttl > 0 sets (or resets) the expiry; ttl <= 0 keeps the
	// existing expiry on update / no expiry on a fresh row.
	//
	// Returns the value written. When the reducer returns an error,
	// the transaction rolls back and that error propagates verbatim
	// — the tool layer wraps it for the agent-visible message.
	MemoryAtomicUpdate(
		ctx context.Context,
		tenantID string,
		scope MemoryScope,
		scopeID, key string,
		ttl time.Duration,
		reducer func(existing json.RawMessage) (next json.RawMessage, err error),
	) (json.RawMessage, error)

	// MemorySweep deletes every Memory row whose expires_at has passed.
	// Returns the row count deleted. Safe to run from a periodic
	// goroutine; idempotent under concurrent sweepers (single atomic
	// DELETE).
	MemorySweep(ctx context.Context) (int, error)

	// MemoryListScopeIDs returns one row per distinct scope_id under
	// the given scope, with summary stats (key count, total bytes,
	// most recent updated_at). Drives the v0.8.0 Web UI's Memory
	// page picker. Expired rows are excluded — operators see live
	// state only. Capped at 200 rows ordered by updated_at DESC.
	MemoryListScopeIDs(ctx context.Context, tenantID string, scope MemoryScope) ([]MemoryScopeIDSummary, error)

	// MemoryListTenantsForScope returns the DISTINCT tenant_ids that hold at
	// least one row under (scope, scopeID), across every tenant partition. RFC
	// BL partitioned base memory by tenant, so the retention sweeper — reclaiming
	// a globally-dead agent's cross-tenant base memory — enumerates the partitions
	// to delete per tenant instead of issuing one tenant-blind DELETE (which now
	// touches only "" and would strand every other tenant's rows). "" (the
	// shared/legacy tenant) is a valid element; order is unspecified; a scope with
	// no rows returns an empty slice, not an error.
	MemoryListTenantsForScope(ctx context.Context, scope MemoryScope, scopeID string) ([]string, error)

	// MemoryListBySourceSessions returns the live memory rows DERIVED FROM the
	// given chats, across every scope in the tenant.
	//
	// This is the missing half of a decision the memory RFC locked as "provenance
	// MANDATORY for user scope, so erasure is enumerable". The provenance was
	// delivered — every consolidated fact records source_session_id and
	// source_run_id, and a single-row read returns them — but nothing could ever
	// search BY it. The column was written on every write and read back one row at
	// a time, so the enumeration it existed for was impossible.
	//
	// It matters because subject-keyed deletion cannot reach a fact ABOUT someone
	// that was written into an AGENT or TENANT scope: that row is not keyed to them.
	// Their chats are, and a consolidated fact records which chat it came from — so
	// walking sessions→facts is the only way to find it. A fact a model wrote
	// without provenance stays unreachable, which no mechanism can fix and which the
	// caller must therefore say out loud rather than imply completeness.
	//
	// Live rows only (unexpired, not superseded): a superseded row is already
	// invisible to every read, and reporting it would overstate what is actually
	// held. Ordered by scope then key so two calls agree. An empty sessionIDs
	// returns no rows rather than every row — the dangerous default, given the one
	// caller is an erasure report.
	MemoryListBySourceSessions(ctx context.Context, tenantID string, sessionIDs []string, limit int) ([]MemoryProvenanceRow, error)

	// MemoryOrphanScan reports memory rows stranded at the legacy "" tenant —
	// rows a tenant-scoped session cannot reach. Read-only.
	//
	// RFC BL added tenant_id to this table without backfilling the rows already
	// in it, so every pre-upgrade row stayed at "". Document chunk BODIES live
	// here while their STRUCTURE lives in SQL Memory, which is not partitioned
	// the same way — so an affected document lists and exports as a complete
	// heading tree with empty sections, rather than failing outright.
	//
	// scope="global" rows are counted in SkippedGlobal and never reported as
	// orphans: that partition is shared by design (the Context op=help index
	// lives there) and "" is its correct home.
	MemoryOrphanScan(ctx context.Context, targetTenant string) (MemoryOrphanReport, error)

	// MemoryOrphanRepair re-stamps legacy-tenant rows onto targetTenant,
	// transactionally, and returns the same report shape with Applied set.
	//
	// A row whose (scope, scope_id, key) ALREADY exists at targetTenant is
	// skipped, not merged: the PK is (tenant_id, scope, scope_id, key), so
	// moving it would either violate the constraint or silently overwrite a live
	// row. Which side should win depends on content the store layer cannot
	// adjudicate — the report counts collisions so an operator can inspect them.
	//
	// Idempotent: a second call moves nothing. Pass scopeIDs to narrow the move
	// to specific scope_ids (a multi-tenant deployment whose orphans belong to
	// several tenants must narrow, since "" records no owner); nil moves every
	// non-global orphan.
	MemoryOrphanRepair(ctx context.Context, targetTenant string, scopeIDs []string) (MemoryOrphanReport, error)

	// MigrateTenantDocumentRows moves tenant-scope document rows (doc.chunk: and
	// doc.unit: keys, with their embeddings) from the scope_id an older binary
	// wrote them at — the SQL Memory scope id, which is tenant_id, or "default"
	// for the empty tenant — to scope_id "", where a tenant-scope Memory read
	// looks. Mirrors postgres migration 0114; the boot sweep calls it again so the
	// rows a replica on the old binary writes during a rolling upgrade move too.
	//
	// A row at any other non-empty scope_id is a stray: left where it is and
	// reported. A row whose destination is already occupied is a conflict: the
	// one updated later is kept, the other deleted, and the pair reported — never
	// a failure — except that an old-keyspace chunk body whose `body` is empty
	// never replaces the destination (an old replica writes one back after
	// reading a moved body as empty). Idempotent: a second call moves nothing.
	MigrateTenantDocumentRows(ctx context.Context) (TenantDocumentKeyspaceReport, error)

	// MemoryLegacyTenantStats reports the two numbers that decide whether a
	// deployment is actually affected by the missing RFC BL backfill, for the
	// boot warning.
	//
	// legacyRows counts non-global rows at "". tenants lists the distinct
	// non-"" tenants holding at least one row, capped — its presence is what
	// makes legacyRows a problem. A deployment with ONLY "" rows is not broken:
	// its reads go to "" as well, which is the legacy/open-mode posture that
	// still works. Only the MIXED state strands data, so warning on legacyRows
	// alone would be noise on every single-tenant install.
	MemoryLegacyTenantStats(ctx context.Context) (legacyRows int, tenants []string, err error)

	// MemoryBumpAccessBatch applies a batch of access-count deltas to the
	// base memory table (RFC BL hybrid retrieval, OQ #4). For each bump it
	// runs, per row, an ADDITIVE update:
	//
	//	access_count = access_count + delta
	//	last_accessed_at = GREATEST(last_accessed_at, ts)
	//
	// so two replicas' (or two concurrent flushers') deltas SUM and the
	// timestamp takes the max. Rows are matched on the full
	// (tenant_id, scope, scope_id, key) key; a bump whose row no longer
	// exists is a silent no-op (0 rows affected — a row can expire or be
	// deleted between a search hit and the deferred flush). An empty slice
	// is a no-op. Backends that don't track access simply update the two
	// columns PR1 added to the memory table (both sqlite + postgres do).
	MemoryBumpAccessBatch(ctx context.Context, bumps []MemoryAccessBump) error

	// --- RFC BL P2: background memory consolidation substrate ---
	//
	// MemorySupersede soft-archives one base-memory row: it sets
	// superseded_at = now() for (tenantID, scope, scopeID, key). A superseded
	// row is RETAINED (audit/rollback) but INVISIBLE to every recall path
	// (MemoryGet / MemoryList / MemoryEmbedSearch / MemoryFullTextSearch all
	// filter superseded_at IS NULL). Idempotent: re-superseding an already-
	// superseded row is a no-op (superseded_at is not re-stamped). A missing
	// key is a clean no-op (no error) — the consolidator may race a delete.
	MemorySupersede(ctx context.Context, tenantID string, scope MemoryScope, scopeID, key string) error

	// MemoryScopeUsage sums a scope's live key count and byte footprint
	// (len(key)+len(value)) server-side, EXCLUDING keys under excludeKeyPrefix.
	//
	// It exists because the quota check cannot be done by listing. Listing is
	// capped, and a scope holding thousands of Document chunk bodies truncates
	// before the agent's own memory rows are reached — so the check refused every
	// write with "more than N keys" while the actual memory footprint was a few
	// kilobytes. Summing in SQL has no cap and needs one round trip, which also
	// retires the "if we ever need to scale this" note on the old path.
	//
	// excludeKeyPrefixes are caller-supplied namespaces left out of the count (the
	// Document chunk-body and derived-unit prefixes in practice); none, or only
	// empty ones, counts everything. Expired and superseded rows are excluded,
	// matching what a read would actually surface.
	MemoryScopeUsage(ctx context.Context, tenantID string, scope MemoryScope, scopeID string, excludeKeyPrefixes ...string) (keys int, bytes int, err error)

	// MemoryListAfter pages EVERY live row under keyPrefix in the keys' byte order: only rows with
	// key > afterKey ("" = from the start), at most limit (clamped to 1..1000). Live
	// means what MemoryList returns — not expired, not superseded.
	//
	// It exists for sweeps that must visit each row exactly once whatever state its
	// embedding is in — the document re-index compares every chunk's stored index text
	// with what it should be. MemoryList has no cursor, and MemoryEmbedListMissing sees
	// only rows WITHOUT an embedding. Only key, value and the create/update times are
	// populated.
	MemoryListAfter(ctx context.Context, tenantID string, scope MemoryScope, scopeID, keyPrefix, afterKey string, limit int) ([]MemoryEntry, error)

	// RFC HW §3.5: one previous value per key, in memory_prev. A MemorySetTimed
	// or MemoryDelete whose ctx carries WithKeepPrevious first moves the key's
	// live value there, in the same transaction, replacing what was there; a
	// set that writes the value already stored moves nothing. Without the mark
	// nothing is kept, so the runtime's own writes (document bodies, indexes)
	// never fill the table. A previous value lives until the sweep removes it
	// (MemoryPreviousSweep) or its own expires_at passes; MemoryScopeUsage,
	// MemoryCountScope and MemoryDeleteScope count and remove it with the scope.

	// MemoryPreviousGet reads a key's previous value. *ErrNotFound when there
	// is none or it has expired.
	MemoryPreviousGet(ctx context.Context, tenantID string, scope MemoryScope, scopeID, key string) (MemoryPrevious, error)

	// MemorySameValue reports whether a set of b over a stored a writes the
	// value already stored, and so moves nothing: by JSON value where the
	// backend keeps JSONB, by text where it keeps text.
	MemorySameValue(ctx context.Context, a, b json.RawMessage) (bool, error)

	// MemoryRestorePrevious swaps a key's previous value back in, in one
	// transaction: the previous value becomes the live row with its own expiry,
	// provenance and dates, and the live value, when there is one, becomes the
	// previous value (so a restore can itself be undone). *ErrNotFound when
	// there is no previous value. Returns the restored entry.
	MemoryRestorePrevious(ctx context.Context, tenantID string, scope MemoryScope, scopeID, key string) (MemoryEntry, error)

	// MemoryPreviousSweep removes previous values set aside before cutoff, and
	// those whose expires_at has passed, at most limit (all when limit <= 0).
	MemoryPreviousSweep(ctx context.Context, cutoff time.Time, limit int) (int, error)
}

// MemoryChangeStore persists the memory change-data-capture feed and its
// subscription cursors.
type MemoryChangeStore interface {
	// AppendMemoryChange records one change-data-capture row (RFC CD Part C),
	// emitted by the CDC store decorator after a successful memory/document
	// write when LOOMCYCLE_MEMORY_CHANGES_ENABLED. Best-effort: a failure must
	// NOT fail the originating write (the decorator logs and continues). Seq is
	// store-assigned (monotonic); At is store-stamped.
	AppendMemoryChange(ctx context.Context, c MemoryChange) error

	// GetMemoryChangesSince returns a tenant's change rows with Seq > afterSeq,
	// oldest first, capped at limit — the SSE cursor read. Tenant-scoped: a
	// caller only ever sees its OWN tenant's changes.
	GetMemoryChangesSince(ctx context.Context, tenantID string, afterSeq int64, limit int) ([]MemoryChange, error)

	// MemoryChangesHead returns the highest Seq among a tenant's change rows, 0
	// when it has none: where a stream that starts NOW begins (RFC FV §3),
	// without reading the rows before it.
	MemoryChangesHead(ctx context.Context, tenantID string) (int64, error)

	// GetMemoryChangesSinceAllTenants is GetMemoryChangesSince across EVERY
	// tenant, the operator layer included, in one seq order. Each row carries
	// its tenant.
	//
	// Only an operator-declared change subscription with no tenant_id calls it
	// — subscriptions are declared in the operator's yaml and nowhere else. A
	// caller acting for a principal must use GetMemoryChangesSince.
	GetMemoryChangesSinceAllTenants(ctx context.Context, afterSeq int64, limit int) ([]MemoryChange, error)

	// PruneMemoryChanges deletes change rows recorded before olderThan and
	// returns the count removed — keeps the opt-in feed table bounded.
	PruneMemoryChanges(ctx context.Context, olderThan time.Time) (int, error)

	// GetChangeSubscriptionCursor returns the last seq delivered to a
	// change-subscription (RFC CD Part C push), or 0 if it has never delivered.
	// The persisted cursor makes push delivery resume at-least-once across a
	// restart (the subscriber dedupes on the monotonic seq).
	GetChangeSubscriptionCursor(ctx context.Context, name string) (int64, error)

	// SetChangeSubscriptionCursor upserts the last delivered seq for a
	// change-subscription.
	SetChangeSubscriptionCursor(ctx context.Context, name string, seq int64) error
}

// MemoryConsolidationStore persists the background-consolidation queue and the
// per-target consolidation cursors and leases.
type MemoryConsolidationStore interface {
	// MemoryPendingEnqueue appends one durable consolidation-queue row. The
	// consolidator drains these oldest-first (MemoryPendingDrain) and acks them
	// after a successful consolidation (MemoryPendingAck). Row.ID is generated
	// when empty; CreatedAt is set to now() when zero. DrainedAt is ignored on
	// input (a fresh row is always un-drained).
	MemoryPendingEnqueue(ctx context.Context, row MemoryPendingRow) error

	// MemoryPendingDrain returns up to limit UN-DRAINED rows for the target
	// (tenantID, scope, scopeID), oldest-first (created_at ASC, id ASC as a
	// stable tie-break). It does NOT mark them drained — the ack is a separate
	// step (MemoryPendingAck) so a crash between drain and consolidation
	// re-delivers the batch (at-least-once). limit <= 0 is treated as a small
	// default. An empty queue returns (nil, nil).
	MemoryPendingDrain(ctx context.Context, tenantID string, scope MemoryScope, scopeID string, limit int) ([]MemoryPendingRow, error)

	// MemoryPendingAck marks the given pending rows drained (drained_at =
	// now()), so a subsequent MemoryPendingDrain never re-returns them. The ack
	// is confined to (tenantID, scope, scopeID) — symmetric with the scoped
	// Drain that produced the ids — so an id from another tenant/scope can never
	// be acked even if it leaked. Idempotent: acking an already-drained id does
	// not move drained_at; an unknown or out-of-scope id is silently skipped. An
	// empty slice is a no-op.
	MemoryPendingAck(ctx context.Context, tenantID string, scope MemoryScope, scopeID string, ids []string) error

	// MemoryPendingPruneDrained deletes up to limit queue rows that were acked
	// (drained_at set) strictly before `before`, across every tenant and target,
	// and returns how many it deleted (limit <= 0 is a default batch). An
	// undrained row is never touched, however old. The caller loops until a
	// batch comes back short.
	//
	// A drained row still holds its raw payload (chat messages), so keeping it
	// forever is a retention cost as well as a scan cost. Nothing reads a drained
	// row after its own consolidation pass: MemoryPendingGet resolves provenance
	// in the pass that drained it, and a snapshot carries only undrained rows.
	MemoryPendingPruneDrained(ctx context.Context, before time.Time, limit int) (int, error)

	// MemoryPendingGet is a point lookup by id, scoped to (tenant, scope,
	// scopeID) — which IS the authorization check: a row belonging to another
	// tenant or another target simply is not found, so a caller cannot resolve
	// provenance it does not own (RFC BL P3).
	//
	// UNLIKE Drain it deliberately does NOT filter on drained_at. The consolidator
	// resolves provenance while writing the facts it distilled from a row it has
	// already drained, so excluding drained rows would make the lookup useless in
	// the only case that uses it.
	//
	// Returns *ErrNotFound when no such row is visible to the caller.
	MemoryPendingGet(ctx context.Context, tenantID string, scope MemoryScope, scopeID, id string) (MemoryPendingRow, error)

	// MemoryPendingTargets returns the scope ids under (tenantID, scope) that
	// hold at least one UN-DRAINED queue row, the target waiting longest first
	// (oldest undrained created_at, then scope_id), at most limit of them
	// (limit <= 0 is a small default). The tenant match is exact: "" is the
	// operator layer, not "every tenant".
	//
	// It is how the consolidation fan-out finds queued work whose target has
	// no recent session — a queue restored from a snapshot (sessions do not
	// travel), or a row banked for a user whose chats have aged out of the
	// session scan. Without it such a queue is never drained.
	MemoryPendingTargets(ctx context.Context, tenantID string, scope MemoryScope, limit int) ([]string, error)

	// MemoryPendingTargetsAllTenants is MemoryPendingTargets across EVERY
	// tenant, the operator layer included: each (tenant, scope_id) under scope
	// with at least one undrained row, the target waiting longest first (then
	// tenant, then scope_id), at most limit of them (limit <= 0 is a small
	// default).
	//
	// Only the operator-layer consolidation fan-out calls it — a schedule the
	// operator authored, which dispatches each target's pass in that target's
	// own tenant. A tenant-owned caller must use MemoryPendingTargets.
	MemoryPendingTargetsAllTenants(ctx context.Context, scope MemoryScope, limit int) ([]MemoryPendingTarget, error)

	// MemoryCursorGet returns the consolidation cursor for a target. It is a
	// GET-OR-DEFAULT: a target with no row yet returns a zero-watermark,
	// unleased MemoryCursorRow (TenantID/Scope/ScopeID populated, everything
	// else zero) — never ErrNotFound.
	MemoryCursorGet(ctx context.Context, tenantID string, scope MemoryScope, scopeID string) (MemoryCursorRow, error)

	// MemoryCursorLease atomically acquires (or re-acquires) the consolidation
	// lease for a target. It succeeds — as a SINGLE conditional upsert, so two
	// replicas can't both acquire — iff the target is currently unleased, its
	// lease has expired (lease_expires_at <= now), or it is already held by
	// owner (re-entrant refresh). On success it sets leased_by = owner,
	// lease_expires_at = now + ttl and returns (row, true, nil). On failure
	// (a live lease held by someone else) it returns the current row with
	// acquired = false and no error.
	MemoryCursorLease(ctx context.Context, tenantID string, scope MemoryScope, scopeID, owner string, now time.Time, ttl time.Duration) (MemoryCursorRow, bool, error)

	// MemoryCursorAdvance advances the target's composite watermark to
	// (completedAt, sessionID) IFF owner currently holds a non-expired lease;
	// otherwise it returns an error whose message contains "not lease owner".
	// The watermark is monotonic non-decreasing on the composite key
	// (completed_at, then session_id) — a backward or equal advance while the
	// lease is held is a clean no-op (not an error), so the watermark never
	// moves back.
	MemoryCursorAdvance(ctx context.Context, tenantID string, scope MemoryScope, scopeID, owner string, completedAt time.Time, sessionID string) error

	// MemoryCursorRelease clears the lease (leased_by = '', lease_expires_at =
	// NULL) IFF it is currently held by owner. Idempotent: releasing a lease
	// not held by owner (already released, expired, or held by another) is a
	// clean no-op. The watermark is untouched.
	MemoryCursorRelease(ctx context.Context, tenantID string, scope MemoryScope, scopeID, owner string) error

	// MemoryCursorReleaseByOwner clears every lease held by owner, whatever
	// target it is on, and reports how many it freed. Called when a run reaches
	// a terminal state, because the consolidation pass releases its own lease in
	// a `finally` that a KILLED run never reaches — a pass stopped by its
	// wall-clock budget, a cancel, or a crash therefore stranded the target
	// until the lease TTL elapsed, and every pass in between refused to start.
	//
	// Owner-only, with no tenant argument, deliberately: a lease owner is a run
	// id, which is globally unique, so it can match nothing but that run's own
	// lease. Requiring the tenant would mean the caller had to know which target
	// the run had leased, which is exactly the thing a dead run cannot tell it.
	//
	// Idempotent, and 0 is the ordinary answer: almost no run holds a lease.
	MemoryCursorReleaseByOwner(ctx context.Context, owner string) (int, error)
}

// MemoryVectorStore persists memory embeddings and serves vector and full-text
// search, where the backend supports them.
type MemoryVectorStore interface {
	// SupportsVectors reports whether this backend instance can serve
	// the MemoryEmbed* family. Backends without a vector index loaded
	// return false; the Memory tool's `search` op + `embed: true`
	// field check this before calling and surface ErrVectorUnsupported
	// to the agent. v0.9.0: Postgres returns true iff
	// LOOMCYCLE_PGVECTOR_ENABLED=1 AND the pgvector extension is
	// installed; SQLite returns false unconditionally (sqlite-vec
	// support deferred to v0.9.1).
	SupportsVectors() bool

	// SupportsFullText reports whether the backend can contribute a
	// keyword (full-text) retrieval leg via MemoryFullTextSearch. Today
	// only Postgres+pgvector can (migration 0060 adds the tsvector index
	// behind the pgvector guard); SQLite returns false regardless of build
	// tag (no tsvector index). It is a NARROWER capability than
	// SupportsVectors: a store may support vectors but have no full-text
	// index, in which case a pure-semantic search skips the wasted keyword
	// round-trip. The in-process backend gates its hybrid over-fetch on this.
	SupportsFullText() bool

	// MemoryEmbedSet writes the embedding vector for the (scope,
	// scopeID, key) tuple. Idempotent — re-writes overwrite the
	// existing embedding row. Returns ErrVectorUnsupported when the
	// backend doesn't have a vector index. The base memory row must
	// exist; backends MUST enforce this (the FK CASCADE in the
	// memory_embeddings schema covers the inverse — base-row delete
	// drops the embedding).
	//
	// Embedding bytes do NOT count toward the per-(scope, scopeID)
	// quota — quota math is k/v-only per the v0.9.0 RFC §8 decision.
	MemoryEmbedSet(ctx context.Context, tenantID string, scope MemoryScope, scopeID, key string, e MemoryEmbedding) error

	// MemoryEmbedGet returns the stored embedding for one key, or
	// *ErrNotFound if no embedding exists. Used by the snapshot
	// Capture path (v0.9.0 PR 5) and the admin reembed endpoint.
	// ErrVectorUnsupported on backends without a vector index.
	MemoryEmbedGet(ctx context.Context, tenantID string, scope MemoryScope, scopeID, key string) (MemoryEmbedding, error)

	// MemoryEmbedDelete removes a row's embedding while LEAVING the row itself.
	//
	// The gap it fills: nothing could un-index a row. Deleting the memory row cascades
	// the embedding away, and re-embedding overwrites one — but a row that should no
	// longer be searchable AT ALL had no path. That is not hypothetical: markdown
	// scaffolding ("```sh", "---") was embedded before the write path learned to reject
	// it, and those vectors sit near the centroid of everything, so they rank mid-high
	// for EVERY query. Stopping new ones does not remove the old, and re-embedding
	// faithfully reproduces the same junk text.
	//
	// IDEMPOTENT: deleting an absent embedding is a no-op, not an error. A purge sweep
	// walks rows without knowing which carry one, and making the common case an error
	// would force every caller to probe first.
	//
	// ErrVectorUnsupported on a backend with no vector plane — the same refusal shape
	// as its Set/Get siblings, so an operator sees one story rather than a silent
	// success on a store that never had an embedding to remove.
	MemoryEmbedDelete(ctx context.Context, tenantID string, scope MemoryScope, scopeID, key string) error

	// MemoryEmbedSearch runs a Top-K cosine-similarity search over
	// rows in (scope, scopeID). keyPrefix is optional — empty string
	// matches every key. The returned MemorySearchEntry slice is
	// sorted by score DESC (higher = closer); Score is in [0, 1]
	// where 1.0 means identical direction.
	//
	// Dimension mismatch (query vector dimension ≠ stored dimension)
	// returns ErrDimensionMismatch with a message that includes both
	// dimensions. topK <= 0 is treated as 10; topK > 51 is clamped.
	// (The 51 cap, vs the RFC's agent-facing 50, lets the Memory
	// tool layer request topK+1 for its truncation-detection probe
	// at the boundary.)
	// Empty results return (nil, nil) — not an error.
	//
	// Backends MUST honour the base table's expires_at filter — a
	// matching vector for an expired row MUST NOT appear in results.
	MemoryEmbedSearch(ctx context.Context, tenantID string, scope MemoryScope, scopeID string, filter MemorySearchFilter, query []float32, topK int) ([]MemorySearchEntry, error)

	// MemoryEmbedSearchKeys is MemoryEmbedSearch reduced to the matching keys, in
	// the same order (closest first), under the same filter, expiry and dimension
	// rules, with a wider cap: limit <= 0 is treated as 10 and a limit above
	// MemoryEmbedKeysMax is clamped to it.
	//
	// Keys only, because its use is a COUNT over a ranked window (the Document
	// tool's search facets), not a result: the rows MemoryEmbedSearch returns carry
	// the value and the stored vector, which over a window of hundreds is megabytes
	// read to be thrown away. An empty scope returns an empty window, Exact.
	MemoryEmbedSearchKeys(ctx context.Context, tenantID string, scope MemoryScope, scopeID string, filter MemorySearchFilter, query []float32, limit int) (MemoryKeyWindow, error)

	// MemoryFullTextSearch runs the keyword (lexical) retrieval leg of RFC
	// BL hybrid retrieval: a Top-K full-text match over the same embedded
	// entry population MemoryEmbedSearch ranks (memory_embeddings.embed_text
	// is the canonical searchable text). Same signature-shape and
	// MemorySearchEntry result as MemoryEmbedSearch, tenant-scoped, honouring
	// the base row's expires_at and the optional keyPrefix. Results are
	// ordered best-first by the backend's text relevance (Postgres: ts_rank);
	// the in-process backend fuses this ordering with the vector ordering via
	// Reciprocal Rank Fusion, so only the RANK POSITION is load-bearing (the
	// raw relevance magnitude is not comparable to cosine).
	//
	// Empty results return (nil, nil) — NOT an error — and a backend without a
	// full-text index degrades to (nil, nil) as well (sqlite has no tsvector),
	// so the caller cleanly falls back to pure-vector retrieval rather than
	// failing the whole search. Backends MUST populate MemorySearchEntry.Vector
	// (for the shared dedup pass) and AccessCount when they can.
	MemoryFullTextSearch(ctx context.Context, tenantID string, scope MemoryScope, scopeID string, filter MemorySearchFilter, queryText string, topK int) ([]MemorySearchEntry, error)

	// MemoryEmbedListByModel returns entries whose stored embedding
	// was produced by a DIFFERENT (provider, model) than the supplied
	// pair. Drives the v0.9.0 PR 4 admin endpoint `/v1/_memory/
	// reembed` — operators query "which rows need re-embedding under
	// my current embedder config." limit <= 0 is treated as 1000.
	//
	// Returns ErrVectorUnsupported on backends without vector ops.
	MemoryEmbedListByModel(ctx context.Context, tenantID string, scope MemoryScope, scopeID, currentProvider, currentModel string, limit int) ([]MemoryEntry, error)

	// MemoryEmbedListMissing returns live memory rows that have NO embedding at
	// all, optionally restricted to a key prefix.
	//
	// Distinct from MemoryEmbedListByModel, which cannot serve this: that query
	// starts FROM memory_embeddings and INNER JOINs memory, so it finds rows whose
	// embedder differs — a row with no embedding row is invisible to it. Backfill
	// needs the opposite direction, a LEFT JOIN with the embedding absent.
	//
	// The prefix is what makes a targeted backfill possible: "doc.chunk:" embeds
	// document bodies without touching a scope's ordinary key/value rows, which an
	// operator may deliberately have left unembedded.
	//
	// afterKey is a KEYSET cursor: only rows with key > afterKey are returned ("" =
	// from the start). It exists because "every embedded row drops out of this set"
	// is not enough on its own — a row the caller CANNOT embed (a document root or a
	// section heading has no body text) never drops out, accumulates at the front of
	// the key order, and eventually fills the whole limit window, at which point the
	// sweep makes no progress with thousands of rows still unembedded. Observed live:
	// throughput decayed 189/179/169/160/147 per 200-row window before stalling. The
	// cursor lets a caller step past what it skipped.
	//
	// Ordered by key so successive pages are stable while rows are embedded out from
	// under the query, and so the cursor is meaningful.
	MemoryEmbedListMissing(ctx context.Context, tenantID string, scope MemoryScope, scopeID, keyPrefix, afterKey string, limit int) ([]MemoryEntry, error)

	// MemoryEmbedListVectors returns the stored vectors of live rows under a key
	// prefix, keyset-paged on key (only key > afterKey; "" = from the start) and
	// ordered by key. limit <= 0 is 200; above 1000 it is clamped to 1000.
	//
	// It is the ONE reader of raw vectors in bulk, and it exists for the document
	// projection pass (RFC FQ P2), which fits a 3-component basis over a scope's
	// chunk vectors and places each chunk on it. No tool and no route reaches it:
	// the pass calls it in-process and lets only three coordinates per chunk out.
	//
	// ErrVectorUnsupported on a backend with no vector plane, like its siblings.
	MemoryEmbedListVectors(ctx context.Context, tenantID string, scope MemoryScope, scopeID, keyPrefix, afterKey string, limit int) ([]MemoryEmbedRow, error)

	// MemoryEmbedStats returns per-(provider, model) row counts and
	// total embedding bytes for the given scope. Drives the v0.9.0
	// PR 4 admin endpoint `/v1/_memory/embed_stats`. ErrVectorUnsupported
	// on backends without vector ops.
	MemoryEmbedStats(ctx context.Context, tenantID string, scope MemoryScope) (MemoryEmbedStats, error)
}

// ChannelStore persists channel messages, subscriber cursors and hook-held
// deliveries.
type ChannelStore interface {
	// ChannelPublish appends one message to a channel. The message's
	// ID is assigned by the store (ULID — sortable by publish time);
	// the returned id is the cursor agents pass back on subsequent
	// reads. msg.PublishedAt + msg.ExpiresAt are server-assigned and
	// may overwrite caller-supplied values for correctness; msg.ID
	// is ignored on input.
	//
	// Enforces the per-(channel, scope, scope_id) max_messages cap by
	// trimming the oldest entries inside the same txn — lossy-on-
	// overflow, per the v0.8.4 design (publisher never blocks).
	// Returns the count of messages trimmed (zero in steady state)
	// so the tool layer can emit EventChannelOverflow.
	ChannelPublish(ctx context.Context, msg ChannelMessage, maxMessages int) (id string, dropped int, err error)

	// ChannelSubscribe reads up to `limit` messages newer than
	// `fromCursor` (the empty string and the sentinel "cur_0" both
	// mean "from oldest non-expired"). Returns the batch + the
	// `nextCursor` ready for the next call. Expired rows are filtered
	// at read time so callers never see stale messages even if the
	// sweeper has lagged.
	//
	// nextCursor is the id of the LAST message in the returned batch
	// (empty when batch is empty); committing it via ChannelAck
	// advances the per-subscriber position.
	ChannelSubscribe(ctx context.Context, tenantID, channel string, scope MemoryScope, scopeID, fromCursor string, limit int) (msgs []ChannelMessage, nextCursor string, err error)

	// ChannelAck advances the committed cursor for one subscriber to
	// the supplied cursor value. Idempotent — re-acking the same
	// cursor is a no-op. Acking a cursor older than the subscriber's
	// own committed value (never the operator-layer fallback that
	// ChannelCommittedCursor may return) is rejected with
	// ErrChannelCursorRegression so out-of-order acks from buggy agents
	// can't rewind delivery. Of two acks in flight at once the later
	// cursor is what stays, in whichever order they commit; the older
	// one answers nil or ErrChannelCursorRegression.
	ChannelAck(ctx context.Context, tenantID, channel string, scope MemoryScope, scopeID, cursor string) error

	// ChannelCommittedCursor returns the most recent cursor a
	// subscriber acked, or empty string when no ack has happened
	// yet (= read from oldest non-expired). Used by ChannelSubscribe
	// when callers omit fromCursor — "pick up where I left off".
	ChannelCommittedCursor(ctx context.Context, tenantID, channel string, scope MemoryScope, scopeID string) (string, error)

	// ChannelListCursorsForScope returns every shared channel_cursors row
	// matching (scope, scope_id); a run's own listening cursors are not
	// listed. v0.9.x introspection — drives the
	// Web UI's "channels this agent has subscribed to" view via the
	// admin endpoint at GET /v1/agents/{name}/channels (scope=agent)
	// and the equivalent per-user path. Empty slice when the
	// (scope, scope_id) tuple has no cursors. Returns the full set so
	// the UI can render "all channels this agent has ack'd on"
	// without N+1 per-channel queries.
	ChannelListCursorsForScope(ctx context.Context, tenantID string, scope MemoryScope, scopeID string) ([]ChannelCursorEntry, error)

	// ChannelReadAs is ChannelSubscribe for one subscriber of a channel
	// (RFC HL §1.1). With the shared subscriber it is exactly
	// ChannelSubscribe. A named subscriber reads both layers of a global
	// channel as one stream after fromCursor: its cursor was taken by its
	// own reads (ChannelTailCursor or a batch it acked), never inherited
	// from the operator layer, so the shared cursor's fallback reasoning
	// does not apply to it.
	ChannelReadAs(ctx context.Context, key ChannelCursorKey, fromCursor string, limit int) (msgs []ChannelMessage, nextCursor string, err error)

	// ChannelAckAs is ChannelAck for one subscriber. Regression is judged
	// against that subscriber's own cursor only.
	ChannelAckAs(ctx context.Context, key ChannelCursorKey, cursor string) error

	// ChannelCommittedCursorAs is ChannelCommittedCursor for one
	// subscriber. A named subscriber with no cursor has "" (from the
	// oldest message): it never falls back to the operator layer's.
	ChannelCommittedCursorAs(ctx context.Context, key ChannelCursorKey) (string, error)

	// ChannelTailCursor returns the cursor of the newest message a read of
	// (channel, scope, scope_id) by tenantID would return now, or "" when
	// there is none. A subscriber that acks it starts after everything
	// already delivered: a message held, deferred or awaiting its hooks is
	// not yet visible, and when it becomes visible it sorts after this
	// cursor, so it is still delivered.
	ChannelTailCursor(ctx context.Context, tenantID, channel string, scope MemoryScope, scopeID string) (string, error)

	// ChannelActiveScopeIDs returns, in scope_id order, up to limit
	// distinct non-empty scope ids of (tenantID, channel, scope) above
	// afterScopeID that hold a message visible now with visible_at after
	// `after`, unexpired: the streams with something new since a watermark.
	// Held messages and messages awaiting hooks (a reserved future
	// visible_at) are not visible, so they do not name a stream until
	// released. One tenant's keyspace only, whatever the scope. Backed by an
	// index on (tenant_id, channel, scope, visible_at, scope_id), so it reads
	// only the messages after the watermark (RFC HX P4b).
	ChannelActiveScopeIDs(ctx context.Context, tenantID, channel string, scope MemoryScope, after time.Time, afterScopeID string, limit int) ([]string, error)

	// ChannelDeleteSubscriber removes every cursor a named subscriber
	// holds, on every channel and in every tenant, and returns how many.
	// The shared subscriber is refused: it is every reader's.
	ChannelDeleteSubscriber(ctx context.Context, subscriber string) (int, error)

	// ChannelSweepRunCursors removes the cursors of listening runs
	// (subscriber ChannelRunSubscriber) whose run has ended or no longer
	// exists, and returns how many. A run deletes its own when it ends; this
	// catches one that ended without doing so (a crash, a lost replica).
	ChannelSweepRunCursors(ctx context.Context) (int, error)

	// ChannelSweepExpired deletes every channel_messages row whose
	// expires_at has passed. Returns the deleted row count for the
	// sweeper's log line. Safe under concurrent sweepers; mirrors
	// MemorySweep's shape. Also deletes the TeamWalkLimitStore counts whose
	// message is gone.
	ChannelSweepExpired(ctx context.Context) (int, error)

	// ChannelPeek is the non-consuming read. Same args as Subscribe
	// but never updates a cursor and never auto-advances. Powers
	// the tool's "peek" op for debugging — operators can replay
	// from cur_0 without disturbing the consumer's position.
	ChannelPeek(ctx context.Context, tenantID, channel string, scope MemoryScope, scopeID, fromCursor string, limit int) ([]ChannelMessage, error)

	// ChannelRelease makes the `count` oldest HELD messages on one
	// (channel, scope, scope_id) deliverable now — the read half of the
	// hold breakpoint (see ChannelHeldVisibleAt). Released messages take a
	// visible_at of the release instant, so they sort AFTER everything
	// already delivered and a subscriber's cursor never has to rewind.
	//
	// Returns the released ids in delivery order plus how many stay held.
	// Releasing more than are held releases what there is; releasing on a
	// channel with nothing held is a no-op, not an error — a release is a
	// request to advance, and "nothing to advance" is an answer.
	//
	// Expired rows are skipped: a held message still honours its TTL, so a
	// hold is not a way to keep a message past the retention its publisher
	// declared.
	ChannelRelease(ctx context.Context, tenantID, channel string, scope MemoryScope, scopeID string, count int) (released []string, stillHeld int, err error)

	// ChannelReleaseHookHeld delivers ONE message awaiting its channel's
	// hooks: it moves from the hook instant to `to` (the zero time = now, or
	// the Hold instant for a channel that also holds), optionally with a
	// rewritten payload (nil keeps the stored one), and its hook progress row
	// is deleted. A compare-and-set on the hook instant: false when the message
	// no longer awaits a decision (already decided, expired, trimmed or
	// purged), so a decision takes effect at most once whatever races it.
	// Only the holder of the message's lease — lease is the token its claim
	// returned (ChannelHookWork.Lease) — may settle it: false too when the
	// lease has passed to another claim, whose decision (on its own answers)
	// is the one that counts.
	ChannelReleaseHookHeld(ctx context.Context, key ChannelMessageKey, lease string, payload json.RawMessage, to time.Time) (bool, error)

	// ChannelDropHookHeld deletes ONE message awaiting its channel's hooks,
	// and its hook progress row. The same compare-and-set, and lease check,
	// as the release.
	ChannelDropHookHeld(ctx context.Context, key ChannelMessageKey, lease string) (bool, error)

	// ChannelHookClaim leases up to `limit` messages awaiting hooks to owner
	// until leaseUntil, oldest first: messages not expired, with no live lease
	// and no retry scheduled after now. A message is leased to one claim at a
	// time, across replicas. Returns each with its progress so far and the
	// claim's lease token (NewChannelHookLease(owner), fresh on every call),
	// which every later call on the message takes in place of owner.
	//
	// With share set, the messages of a tenant or a channel at its bound are
	// passed over, whatever their number and age, and a tenant the claimer
	// holds nothing of gets its oldest message before any other tenant gets
	// one more.
	ChannelHookClaim(ctx context.Context, owner string, now, leaseUntil time.Time, limit int, share ChannelHookShare) ([]ChannelHookWork, error)

	// ChannelHookRenew extends a lease on one message. False when that lease
	// no longer holds it.
	ChannelHookRenew(ctx context.Context, key ChannelMessageKey, lease string, leaseUntil time.Time) (bool, error)

	// ChannelHookSaveProgress records a lease holder's progress on one
	// message and sets its lease to leaseUntil (a time already past gives the
	// lease up, as a retry's backoff does). False when that lease no longer
	// holds it.
	ChannelHookSaveProgress(ctx context.Context, key ChannelMessageKey, lease string, p ChannelHookProgress, leaseUntil time.Time) (bool, error)

	// ChannelHookGC deletes up to `limit` hook progress rows whose message is
	// gone or no longer awaits hooks. Returns how many it deleted.
	ChannelHookGC(ctx context.Context, limit int) (int, error)

	// ChannelStats returns one row per channel that has at least one
	// non-expired message, with the aggregate count + oldest/newest
	// visible_at timestamps. Channels declared in operator yaml but
	// holding no messages do NOT appear in this result — the caller
	// joins against the declared list to surface "declared but empty"
	// channels with zero counts.
	//
	// Used by the GET /v1/_channels admin listing (Phase 0 of the
	// n8n integration RFC).
	ChannelStats(ctx context.Context) ([]ChannelStats, error)

	// ChannelPurge deletes all buffered messages for a channel WITHOUT
	// removing the channel definition or subscriber cursors — the
	// "drain the queue" operation that ChannelsDelete's full teardown
	// is too blunt for. Works on ANY name: yaml-declared channels have
	// no runtime `channels` row, but their messages live in the same
	// channel_messages table. Idempotent — purging a channel with no
	// messages returns (0, nil) rather than ErrNotFound; existence is
	// the caller's concern. Returns the number of messages deleted. A
	// non-empty scope narrows the purge to that scope's messages (one
	// tenant's layer of a global channel, not its same-named channels).
	ChannelPurge(ctx context.Context, tenantID, name string, scope MemoryScope) (int, error)

	// ChannelDropPrefix deletes, in the tenant, every message and every
	// subscriber's cursor (and the hook progress of a message awaiting
	// hooks) of each channel whose name starts with prefix, in every scope
	// stored under the tenant (a global message is stored under the shared
	// tenant, so only a drop in that tenant reaches it): a workspace's
	// channels at its release (RFC HL P2, B15). It refuses
	// any prefix but one workspace's own, wsspec.IsWorkspaceChannelPrefix,
	// and matches it as text, never as a pattern, so neither a shorter
	// prefix nor a wildcard in the id reaches another workspace's channels.
	// Idempotent; returns the number of messages deleted.
	ChannelDropPrefix(ctx context.Context, tenantID, prefix string) (int, error)

	// ChannelDropWorkspaceChannel is ChannelDropPrefix for ONE workspace
	// channel, by its stored name _ws/<id>/<name>: its messages, every
	// subscriber's cursor and its hook progress, in every scope stored under
	// the tenant. A declaration that stops naming a channel drops it at once
	// (RFC HL P2, ruling 12); ChannelPurge keeps the cursors, so a channel
	// declared again later would resume past messages it never saw. It
	// refuses any name wsspec.Split does not take, and matches the name
	// exactly. Idempotent; returns the number of messages deleted.
	ChannelDropWorkspaceChannel(ctx context.Context, tenantID, name string) (int, error)

	// ChannelDropWorkspaceChannels is ChannelDropPrefix for a selection of
	// one workspace's channels (RFC IH P4a): under prefix (refused unless
	// wsspec.IsWorkspaceChannelPrefix), the channels names matches, or with
	// keep every channel it does not. Each name is relative to the prefix,
	// matched exactly, or as a prefix of its own when it ends in "/". A
	// persistent surface's park keeps its channels and drops the rest of
	// its workspace's; its close drops its own. Idempotent; returns the
	// number of messages deleted.
	ChannelDropWorkspaceChannels(ctx context.Context, tenantID, prefix string, names []string, keep bool) (int, error)

	// ChannelOrphanWorkspacePrefixes returns up to limit workspace channel
	// prefixes (_ws/<id>/) that still hold a message or a cursor while the
	// tenant they are stored under has no workspace row of that id: what a
	// release that failed to drop them left (RFC HL P2, B15). A workspace id
	// is never reused, so such a prefix is never reached again. Ordered by
	// tenant then prefix.
	ChannelOrphanWorkspacePrefixes(ctx context.Context, limit int) ([]ChannelPrefixRef, error)
}

// ChannelPrefixRef is one workspace's channel prefix in the tenant its
// channels are stored under.
type ChannelPrefixRef struct {
	TenantID string
	Prefix   string
}

// AgentDefStore persists the AgentDef substrate.
type AgentDefStore interface {
	// ---- v0.8.5 Self-Evolution Substrate ----
	//
	// `AgentDef` is the agent-authored agent-definition versioning
	// layer. Static `<name>.md` files remain the operator-blessed
	// root; the database holds the derived layer of agent-created
	// versions. Append-only. version is server-allocated under a
	// per-name lock so concurrent forks against the same parent each
	// get a distinct, monotonic version with no gaps.

	// AgentDefCreate inserts a fresh row. The caller passes the row
	// shape; the store allocates Version under the per-name lock,
	// sets CreatedAt server-side, validates the parent (if any), and
	// returns the persisted row. The DefID is caller-generated to
	// support deterministic-ID workflows (test fixtures, externally-
	// authored bootstrap rows).
	//
	// Errors:
	//   - parent_def_id supplied but not found → ErrAgentDefParentNotFound
	//   - name + version already exists (deterministic ID collision) → wraps the underlying constraint error
	AgentDefCreate(ctx context.Context, row AgentDefRow) (AgentDefRow, error)

	// AgentDefGet returns a single row by def_id. Returns *ErrNotFound
	// when the row doesn't exist.
	AgentDefGet(ctx context.Context, defID string) (AgentDefRow, error)

	// AgentDefGetByNameVersion returns one row by (name, version).
	// Useful for friendly lookups in the admin API. Returns
	// *ErrNotFound on miss.
	AgentDefGetByNameVersion(ctx context.Context, name string, version int) (AgentDefRow, error)

	// AgentDefListByName returns every row for one name, ordered by
	// version DESC. Empty slice (not nil) when the name has no rows.
	// Retired rows are included; the caller filters as needed.
	AgentDefListByName(ctx context.Context, name string) ([]AgentDefRow, error)

	// AgentDefListChildren returns the immediate-children rows
	// (parent_def_id == argument). One hop only — callers that need
	// the full descendant tree walk iteratively.
	AgentDefListChildren(ctx context.Context, parentDefID string) ([]AgentDefRow, error)

	// AgentDefListNames returns one summary row per distinct name.
	// Drives the admin API's name-list endpoint. count is the per-
	// name version count; active_def_id is the agent_def_active
	// pointer (empty when no row is promoted).
	AgentDefListNames(ctx context.Context) ([]AgentDefNameSummary, error)

	// AgentDefSetActive UPSERTs the agent_def_active pointer for
	// `(tenantID, name)` to `defID`. promotedByAgentID is the agent_id
	// that performed the promotion (may be empty for admin API calls).
	// Idempotent: promote A → promote B → promote A leaves the
	// pointer at A with the latest promoted_at. RFC N: the active
	// pointer is per-tenant, and a def can only be promoted within its
	// own tenant — implementations refuse if the def's tenant_id ≠
	// tenantID. tenantID "" = the shared/operator/legacy tenant.
	// promoter is who made the version active (RFC HP §2), recorded on
	// the pointer and replaced by every promote; a zero promoter records
	// nothing, so the holder reads back unknown. *DefGetActive returns it
	// on the row's ActivePromoter.
	//
	// seen, here and on the other agent, team and hook writes that take it,
	// makes the write conditional (DefSeen); without it the write is not.
	AgentDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter DefPromoter, seen ...DefSeen) error

	// DefSeenNow reads what name resolves to in tenantID now, for the
	// conditional writes. It is never "".
	DefSeenNow(ctx context.Context, kind DefKind, tenantID, name string) (DefSeen, error)

	// AgentDefGetActive returns the currently-active row for
	// `(tenantID, name)` — the (name, version) pointed at by
	// agent_def_active within the tenant. Returns *ErrNotFound when no
	// active pointer exists (the caller falls through to cfg.Agents —
	// the static fallback path). RFC N: tenantID "" = the shared/
	// operator/legacy tenant.
	AgentDefGetActive(ctx context.Context, tenantID, name string) (AgentDefRow, error)

	// AgentDefSetRetired flips the `retired` flag on one row, in a
	// transaction. The row stays visible in lineage queries with the flag
	// exposed. When retired=true AND this def is the CURRENT active pointer
	// for its (tenant, name), the active pointer is CLEARED in the same tx —
	// so the name becomes reclaimable (a fresh create allocates the next
	// version) and runs fall through to the static fallback / nothing
	// instead of resolving a retired def. retired=false never touches the
	// pointer (un-retire does NOT auto-promote — promotion is an explicit
	// op). Retiring a NON-active version leaves the pointer untouched.
	AgentDefSetRetired(ctx context.Context, defID string, retired bool, seen ...DefSeen) error

	// AgentDefSetActiveRetireOthers is AgentDefSetActive followed by the
	// retirement of every OTHER live version of (tenantID, name), in one
	// transaction, so no reader sees the pointer moved with the old
	// versions still live, or the versions retired with the pointer
	// unmoved (RFC HO D6). The same def/name/tenant checks as
	// AgentDefSetActive apply. Only rows of tenantID are touched: another
	// tenant's versions of the name, and the shared "" tenant's when
	// tenantID is not "", stay as they are.
	//
	// refuseOperatorAuthored: when true and one of the versions to retire
	// is operator-authored, nothing is written and the call fails — the
	// in-transaction backstop of the rule that a member may not retire an
	// operator's version (RFC FY Part B).
	//
	// Returns the def_ids it retired (empty when there were none).
	AgentDefSetActiveRetireOthers(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter DefPromoter, refuseOperatorAuthored bool, seen ...DefSeen) ([]string, error)

	// AgentDefRetireAllByName retires every live version of (tenantID, name)
	// and clears the name's active pointer in that tenant, in one
	// transaction, so the name is free for a fresh create and no reader sees
	// some versions retired with others still live. Only rows of tenantID are
	// touched: another tenant's versions of the name, and the shared ""
	// tenant's when tenantID is not "", stay as they are.
	//
	// refuseOperatorAuthored: when true and one of the live versions is
	// operator-authored, nothing is written and the call fails — the same
	// in-transaction backstop as AgentDefSetActiveRetireOthers.
	//
	// Returns the def_ids it retired, in version order. When the name has no
	// live version in tenantID, nothing is written and *ErrNotFound is
	// returned.
	AgentDefRetireAllByName(ctx context.Context, tenantID, name string, refuseOperatorAuthored bool, seen ...DefSeen) ([]string, error)

	// BackfillAgentDefContentSHA256 walks every agent_defs row with a
	// NULL or empty content_sha256, calls signFn with the row's
	// (name, definition) JSON to compute the canonical hash, and
	// writes it back. Returns the count of rows updated.
	//
	// Idempotent: a second call after a complete backfill finds zero
	// NULL rows and returns 0. Boot-time hook runs this once after
	// migrations; subsequent boots are O(0) once the column is
	// fully populated.
	//
	// signFn is injected so the store package stays free of any
	// agents/skills import — the v0.9.x hash algorithm lives in
	// internal/agents.Sign, and main.go assembles the closure that
	// calls it.
	//
	// Errors from signFn ABORT the backfill (return on first error)
	// rather than skipping the row, because a hash-compute failure on
	// any well-formed Definition JSONB indicates a code bug, not a
	// data problem.
	BackfillAgentDefContentSHA256(ctx context.Context, signFn func(name string, def []byte) (string, error)) (int, error)

	// BackfillAgentDefSystemPromptBase walks every agent_defs row,
	// decodes its definition, fills the `system_prompt_base` field
	// from `system_prompt` when the former is empty, and writes the
	// row back. Returns the count of rows updated.
	//
	// Idempotent: a second call after a complete backfill finds no
	// rows missing the field and returns 0. Boot-time hook runs this
	// once after migrations.
	//
	// Why: PR #186 fixed the runtime symptom (substrate-loaded agents
	// losing their instructions on skill-enabled runs) via a read-side
	// normalizer. This backfill closes the on-disk data gap so the
	// field is materialized for legacy rows too — useful when
	// snapshot/restore round-trips a substrate-only deployment to a
	// reader that strictly trusts the persisted shape.
	//
	// The transform happens at the JSON layer (the store doesn't
	// import mergedDef from internal/tools/builtin). Rows whose
	// definition JSON fails to decode are skipped with a log line
	// rather than aborting the backfill — a single hand-edited row
	// shouldn't block the rest.
	BackfillAgentDefSystemPromptBase(ctx context.Context) (int, error)
}

// SkillDefStore persists the SkillDef substrate.
type SkillDefStore interface {
	// ---- v0.8.22 SkillDef substrate ----
	//
	// Mirror of AgentDef* with the same invariants. Concurrency
	// posture is identical: a per-name lock makes version monotonic
	// across concurrent forks. The Definition payload is a skill
	// body + metadata instead of an agent body — the store stays
	// content-agnostic.

	SkillDefCreate(ctx context.Context, row SkillDefRow) (SkillDefRow, error)
	SkillDefGet(ctx context.Context, defID string) (SkillDefRow, error)
	SkillDefGetByNameVersion(ctx context.Context, name string, version int) (SkillDefRow, error)
	SkillDefListByName(ctx context.Context, name string) ([]SkillDefRow, error)
	SkillDefListChildren(ctx context.Context, parentDefID string) ([]SkillDefRow, error)
	SkillDefListNames(ctx context.Context) ([]SkillDefNameSummary, error)
	// SkillDefSetActive UPSERTs the skill_def_active pointer for
	// `(tenantID, name)`. RFC N: the active pointer is per-tenant, and a
	// def can only be promoted within its own tenant — implementations
	// refuse if the def's tenant_id ≠ tenantID. tenantID "" = the shared/
	// operator/legacy tenant.
	// promoter is who made the version active (RFC HP §2), recorded on
	// the pointer and replaced by every promote; a zero promoter records
	// nothing, so the holder reads back unknown. *DefGetActive returns it
	// on the row's ActivePromoter.
	SkillDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter DefPromoter) error
	// SkillDefGetActive returns the currently-active row for
	// `(tenantID, name)`. Returns *ErrNotFound when no active pointer
	// exists (the caller falls through to the static skills.Set). RFC N:
	// tenantID "" = the shared/operator/legacy tenant.
	SkillDefGetActive(ctx context.Context, tenantID, name string) (SkillDefRow, error)
	SkillDefSetRetired(ctx context.Context, defID string, retired bool) error

	// BackfillSkillDefContentSHA256 — mirror of the AgentDef backfill.
	BackfillSkillDefContentSHA256(ctx context.Context, signFn func(name string, def []byte) (string, error)) (int, error)
}

// TeamDefStore persists the TeamDef substrate.
type TeamDefStore interface {
	// ---- TeamDef substrate ----
	//
	// Mirror of SkillDef* with the same invariants. Concurrency
	// posture is identical: a per-name lock makes version monotonic
	// across concurrent forks. The Definition payload is an opaque
	// workflow-graph blob instead of a skill body — the store stays
	// content-agnostic.

	TeamDefCreate(ctx context.Context, row TeamDefRow) (TeamDefRow, error)
	TeamDefGet(ctx context.Context, defID string) (TeamDefRow, error)
	TeamDefGetByNameVersion(ctx context.Context, name string, version int) (TeamDefRow, error)
	TeamDefListByName(ctx context.Context, name string) ([]TeamDefRow, error)
	TeamDefListChildren(ctx context.Context, parentDefID string) ([]TeamDefRow, error)
	TeamDefListNames(ctx context.Context) ([]TeamDefNameSummary, error)
	// TeamDefSetActive UPSERTs the teamdef_active pointer for
	// `(tenantID, name)`. RFC N: the active pointer is per-tenant, and a
	// def can only be promoted within its own tenant — implementations
	// refuse if the def's tenant_id ≠ tenantID. tenantID "" = the shared/
	// operator/legacy tenant. promoter is the promoting caller's confinement,
	// recorded on the pointer and replaced by every promote; its ACLOwner
	// and Class are also the name's RFC HP holder (TeamDefPromoter.Holder).
	TeamDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter TeamDefPromoter, seen ...DefSeen) error
	// TeamDefGetActive returns the currently-active row for
	// `(tenantID, name)`. Returns *ErrNotFound when no active pointer
	// exists (the caller falls through to the static fallback). RFC N:
	// tenantID "" = the shared/operator/legacy tenant.
	TeamDefGetActive(ctx context.Context, tenantID, name string) (TeamDefRow, error)
	TeamDefSetRetired(ctx context.Context, defID string, retired bool, seen ...DefSeen) error
	// TeamDefDelete hard-deletes ALL versions of `name` in `tenantID` plus its
	// active pointer (mirrors DynamicAgentDelete — teams are runtime-only, so an
	// operator needs to remove a test/obsolete team, not just retire it). RFC N:
	// scoped to (tenant_id, name) so a principal can't delete another tenant's
	// same-named team. Returns whether anything was deleted. In the same
	// transaction it drops the team's own channels' messages, cursors and hook
	// progress in tenantID (every channel under TeamChannelName(name, "")), so a
	// team later created under the name starts with none of them.
	TeamDefDelete(ctx context.Context, tenantID, name string, seen ...DefSeen) (bool, error)
}

// WebhookDeliveryStore persists webhook runtime state: a team's armed
// webhooks, durable delivery dedup, and delivery counters.
type WebhookDeliveryStore interface {
	// ---- A team's own webhooks, armed by running walks ----
	//
	// One row per webhook a running walk of a team armed: the durable record
	// that lets ANY replica accept a delivery, not only the one running the
	// walk. A row is a lease: the walk renews it while it runs and deletes it
	// when it ends, and a row whose lease lapsed (a crashed walk's) or whose
	// walk run is no longer running is treated as absent. Runtime liveness,
	// not configuration: nothing else reads it and snapshots do not carry it.

	// TeamWebhookArmPut upserts each row on (tenant_id, team, name,
	// walk_run_id) — arming and renewing are the same write, so a renewal
	// also restores a row a lapse let go. In the same transaction it drops the
	// rows of each named team whose lease ended at or before that row's
	// ArmedAt, so a crashed walk leaves rows behind only until the team is
	// next armed.
	TeamWebhookArmPut(ctx context.Context, rows []TeamWebhookArm) error
	// TeamWebhookArmDelete removes every row one walk armed for a team.
	TeamWebhookArmDelete(ctx context.Context, tenantID, team, walkRunID string) error
	// TeamWebhookArmLive returns the earliest-armed row for (tenantID, team,
	// name) whose lease ends after now and whose walk run is running; false
	// when there is none. One indexed point lookup: it answers a request no
	// one has authenticated yet.
	TeamWebhookArmLive(ctx context.Context, tenantID, team, name string, now time.Time) (TeamWebhookArm, bool, error)

	// ---- Durable webhook delivery dedup ----
	//
	// The accepted deliveries of a webhook that starts no run — a team's own
	// webhook, or a WebhookDef with delivery=channel, publishes a channel
	// message, so no runs.idempotency_key can remember it — keyed by the
	// receiver's dedup keys (already scoped to the webhook), each held until
	// it expires. Shared by every replica and kept across restarts, so a
	// captured delivery replayed to another replica, or after a restart, is
	// still a duplicate.

	// WebhookDeliveryClaim records keys as accepted until expiresAt, all or
	// none: false (nothing written) when any of them is already held past
	// now. A claim is the insert itself, so of two replicas racing on one
	// delivery exactly one gets true. Keys held until at or before now are
	// dropped first.
	WebhookDeliveryClaim(ctx context.Context, keys []string, now, expiresAt time.Time) (bool, error)
	// WebhookDeliveryRelease drops keys a claim took for a delivery that was
	// then not accepted, so the sender's retry is not a duplicate.
	WebhookDeliveryRelease(ctx context.Context, keys []string) error
	// WebhookDeliveryClaimRun is WebhookDeliveryClaim for a delivery that
	// starts a run (a webhook with a dedup_key). Every key of a claim is
	// written under one new claim id, with the claim's time and the run keys
	// that link it to its run; the claim then records that run
	// (WebhookDeliveryLinkRun). In the same transaction, first:
	//   - A key linked to a run whose status is one of
	//     WebhookRetakeRunStatuses is taken over: every key of that run is
	//     dropped and the run's own idempotency_key and delivery_alt_key
	//     cleared, so the event is handled again.
	//   - A key of a claim with no run linked, made more than
	//     WebhookUnregisteredClaimGrace before c.Now, is looked at: when a run
	//     carries that claim's run keys, the claim is linked to it (adopted)
	//     — or, when that run failed, taken over as above; when none does,
	//     every key of that claim is dropped, so its setup, should it still
	//     link, finds its claim gone. A key written before claims had ids is
	//     never looked at.
	// Of claims racing on one key exactly one is granted.
	WebhookDeliveryClaimRun(ctx context.Context, c WebhookRunClaim) (WebhookRunClaimResult, error)
	// WebhookDeliveryLinkRun links the run a claim started to every key of
	// that claim — when the claim is still current (not dropped or taken over)
	// and has no other run linked. false, nothing written, otherwise. One
	// statement, so a takeover and a link cannot interleave.
	WebhookDeliveryLinkRun(ctx context.Context, claimID, runID string) (bool, error)
	// WebhookDeliveryReleaseClaim drops every key of a claim whose delivery
	// started nothing; a claim taken over meanwhile is not touched.
	WebhookDeliveryReleaseClaim(ctx context.Context, claimID string) error
	// RunReleaseFailedDeliveryKeys clears idempotency_key and delivery_alt_key
	// of a FAILED run carrying any of keys in either — a run that failed
	// before it registered, so the delivery's retry is not answered as a
	// duplicate of a run that never ran. A run in any other status keeps them.
	RunReleaseFailedDeliveryKeys(ctx context.Context, keys []string) error
	// WebhookDeliveryHeldByLiveRun is a read: the run holding key when
	// WebhookDeliveryClaimRun would refuse a claim of it for that run — the
	// key held past now, by a run whose row exists and whose status is not one
	// of WebhookRetakeRunStatuses. held is false otherwise (no such key, one
	// whose run has not registered, a failed run, a run row that is gone). It
	// lets the receiver answer a repeated duplicate without a write.
	WebhookDeliveryHeldByLiveRun(ctx context.Context, key string, now time.Time) (runID string, held bool, err error)

	// ---- Webhook delivery counters ----
	//
	// How a webhook's deliveries ended, by outcome, summed over every replica
	// and since the webhook was first counted. The receiver counts in memory
	// and adds what it counted here every half minute, so an unauthenticated
	// request never writes to the database (RFC EK §9).

	// WebhookCountsAdd adds each row's Count to the stored total of its
	// (TenantID, Name, Static, Outcome, Reason), creating the row at the first
	// add, and moves its LastAt forward to the row's when later. A row with
	// Count 0 is skipped. All or none: on an error nothing was added, so the
	// caller may add the same rows again.
	WebhookCountsAdd(ctx context.Context, rows []WebhookCount) error
	// WebhookCounts returns the counters of one webhook definition: the
	// tenant that owns it, its name, and whether it is the operator's static
	// one (a yaml webhook and a shared-tenant WebhookDef may share a name).
	WebhookCounts(ctx context.Context, tenantID, name string, static bool) ([]WebhookCount, error)
}

// HookDefStore persists the HookDef substrate.
type HookDefStore interface {
	// ---- HookDef substrate ----
	//
	// Mirror of TeamDef* with the same invariants: a per-name lock keeps the
	// version monotonic across concurrent forks, the active pointer is
	// per-tenant, and Delete removes every version of a name in one tenant.
	// The Definition payload is a hooks.Def (event, match, body, fail_mode,
	// timeout) — the store stays content-agnostic.

	HookDefCreate(ctx context.Context, row HookDefRow) (HookDefRow, error)
	HookDefGet(ctx context.Context, defID string) (HookDefRow, error)
	HookDefGetByNameVersion(ctx context.Context, tenantID, name string, version int) (HookDefRow, error)
	HookDefListByName(ctx context.Context, name string) ([]HookDefRow, error)
	HookDefListNames(ctx context.Context) ([]HookDefNameSummary, error)
	// HookDefSetActive UPSERTs the hook_def_active pointer for (tenantID,
	// name). Refused when the def's tenant_id ≠ tenantID.
	// promoter is who made the version active (RFC HP §2), recorded on
	// the pointer and replaced by every promote; a zero promoter records
	// nothing, so the holder reads back unknown. *DefGetActive returns it
	// on the row's ActivePromoter.
	HookDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter DefPromoter, seen ...DefSeen) error
	// HookDefGetActive returns the active row for (tenantID, name), or
	// *ErrNotFound when no pointer exists.
	HookDefGetActive(ctx context.Context, tenantID, name string) (HookDefRow, error)
	HookDefSetRetired(ctx context.Context, defID string, retired bool, seen ...DefSeen) error
	// HookDefDelete hard-deletes every version of name in tenantID plus its
	// active pointer. Returns whether anything was deleted.
	HookDefDelete(ctx context.Context, tenantID, name string, seen ...DefSeen) (bool, error)
}

// MCPServerDefStore persists the MCPServerDef substrate.
type MCPServerDefStore interface {
	// ---- v0.9.x MCPServerDef substrate ----
	//
	// Third substrate primitive after AgentDef + SkillDef. Same shape
	// (per-name lock, monotonic versioning, append-only definition,
	// active-pointer overlay, retire flag). The Definition payload
	// carries the MCP server's connection metadata + discovered tools
	// — see internal/tools/builtin/mcpserverdef.go for the schema.
	//
	// Coexists with the static yaml `mcp_servers:` block: yaml entries
	// stay boot-loaded with no row representation; dynamic registrations
	// have rows. Name collisions with yaml entries are refused at the
	// tool layer.

	MCPServerDefCreate(ctx context.Context, row MCPServerDefRow) (MCPServerDefRow, error)
	MCPServerDefGet(ctx context.Context, defID string) (MCPServerDefRow, error)
	MCPServerDefGetByNameVersion(ctx context.Context, name string, version int) (MCPServerDefRow, error)
	MCPServerDefListByName(ctx context.Context, name string) ([]MCPServerDefRow, error)
	MCPServerDefListChildren(ctx context.Context, parentDefID string) ([]MCPServerDefRow, error)
	// MCPServerDefListNames returns one summary per (tenant, name) pair,
	// each carrying its TenantID. RFC N: the boot rehydrator + the
	// advertising filter rely on the TenantID so each run only resolves
	// its own + shared servers.
	MCPServerDefListNames(ctx context.Context) ([]MCPServerDefNameSummary, error)
	// MCPServerDefSetActive UPSERTs the mcp_server_def_active pointer for
	// (tenantID, name). RFC N: the active pointer is per-tenant, and a
	// def can only be promoted within its own tenant — implementations
	// refuse if the def's tenant_id ≠ tenantID. tenantID "" = the
	// shared/operator/legacy tenant.
	// promoter is who made the version active (RFC HP §2), recorded on
	// the pointer and replaced by every promote; a zero promoter records
	// nothing, so the holder reads back unknown. *DefGetActive returns it
	// on the row's ActivePromoter.
	MCPServerDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter DefPromoter) error
	// MCPServerDefGetActive returns the active row for (tenantID, name).
	// Returns *ErrNotFound when no active pointer exists. RFC N: tenantID
	// "" = the shared/operator/legacy tenant.
	MCPServerDefGetActive(ctx context.Context, tenantID, name string) (MCPServerDefRow, error)
	MCPServerDefSetRetired(ctx context.Context, defID string, retired bool) error

	// BackfillMCPServerDefContentSHA256 — mirror of the AgentDef /
	// SkillDef backfills. Walks NULL/empty content_sha256 rows + calls
	// the injected signFn. Idempotent; boot-time-only.
	BackfillMCPServerDefContentSHA256(ctx context.Context, signFn func(name string, def []byte) (string, error)) (int, error)
}

// ErrVolumeDefChanged: a volume, its name or the record of whose files are left
// under it is not what the caller read, so nothing was written. Read again.
var ErrVolumeDefChanged = errors.New("the volume or the files under its name changed since they were read")

// VolumeDefStore persists filesystem VolumeDefs.
type VolumeDefStore interface {
	// ---- RFC AH Phase 2a VolumeDef substrate ----
	//
	// Deliberately NOT the content-addressed versioning lifecycle the
	// other Def families use. A Volume is a POINTER to mutable on-disk
	// state that lives outside the def, so "fork/promote/roll back" is
	// meaningless. Instead: a FLAT (tenant_id, name) table with a create /
	// delete / purge op set. No version column, no parent_def_id, no
	// content_sha256, no active-pointer table. The Definition payload is
	// the runtime-derived {"path":..,"mode":..} — never a caller-supplied
	// host path (the tool derives it; see internal/tools/builtin/volumedef.go).
	//
	// VolumeDefGetByName returns *ErrNotFound on a miss. tenantID "" = the
	// shared/operator/legacy tenant. All four methods scope by tenant_id —
	// tenant isolation is enforced at the store boundary AND re-checked at
	// the tool layer (opaque-404).
	//
	// VolumeDefCreate inserts a volume under a name that has none; left is the
	// VolumeDefLeftoverCreator the caller read before it decided. It writes
	// nothing and returns ErrVolumeDefChanged when the name has a volume or
	// another leftover by now.
	VolumeDefCreate(ctx context.Context, row VolumeDefRow, left DefPromoter) (VolumeDefRow, error)
	// VolumeDefUpdate writes a new definition on the volume the caller read
	// (its tenant, name, creation time and creator), ErrVolumeDefChanged when
	// that volume is gone or another has taken its name.
	VolumeDefUpdate(ctx context.Context, read VolumeDefRow, definition json.RawMessage) (VolumeDefRow, error)
	VolumeDefGetByName(ctx context.Context, tenantID, name string) (VolumeDefRow, error)
	VolumeDefList(ctx context.Context, tenantID string) ([]VolumeDefRow, error)
	// VolumeDefDelete removes the volume the caller read as row (its tenant,
	// name, creation time and creator). Returns (found, error): found=false
	// when it is gone, or when another volume has taken its name since.
	// It NEVER touches the on-disk directory — that is the tool's `purge`
	// op, which deletes the row AND the files behind a four-way fence. With
	// filesLeft the files outlive the row, so its creator is kept as the
	// name's leftover until a volume is created there again.
	VolumeDefDelete(ctx context.Context, row VolumeDefRow, filesLeft bool) (bool, error)
	// VolumeDefLeftoverCreator is who created the volume whose files are left
	// under a name no volume has; unrecorded when nobody is known.
	VolumeDefLeftoverCreator(ctx context.Context, tenantID, name string) (DefPromoter, error)
}

// EgressRouteDefStore persists the egress routes a tenant writes (RFC GW
// P4, §6.3): flat (tenant_id, name) rows like VolumeDef, with no version and
// no content hash. A route only names where a workspace may send requests and
// which stored credential the core adds; it never holds a secret.
type EgressRouteDefStore interface {
	// EgressRouteDefCreate inserts a route. A name the tenant already holds
	// is *ErrConflict: a route is replaced by delete then create, so a write
	// never silently moves an existing name to another URL.
	EgressRouteDefCreate(ctx context.Context, row EgressRouteDefRow) (EgressRouteDefRow, error)
	// EgressRouteDefGet returns *ErrNotFound on a miss.
	EgressRouteDefGet(ctx context.Context, tenantID, name string) (EgressRouteDefRow, error)
	// EgressRouteDefList returns the tenant's routes ordered by name.
	EgressRouteDefList(ctx context.Context, tenantID string) ([]EgressRouteDefRow, error)
	// EgressRouteDefDelete removes the row; found=false when none existed.
	EgressRouteDefDelete(ctx context.Context, tenantID, name string) (bool, error)
}

// CredentialDefStore persists encrypted per-tenant CredentialDefs.
type CredentialDefStore interface {
	// ---- RFC AR CredentialDef — secure per-tenant credential store ----
	//
	// A flat (tenant_id, scope, scope_id, name) table. The `definition` holds
	// ONLY sealed ciphertext (inline backend — see internal/credential) or an
	// external-backend pointer (vault/aws_sm/…) — NEVER a plaintext secret. All
	// four methods scope by (tenant_id, scope, scope_id): tenant isolation AND
	// user/agent-scope isolation are enforced at the store boundary and
	// re-checked at the tool layer (opaque-404). scope_id is "" for tenant
	// scope, the user subject for user scope, the agent name for agent scope.
	//
	// CredentialDefPut UPSERTs the (tenant_id, scope, scope_id, name) row
	// (create + update + rotate all map to it; rotation re-seals in place).
	// CredentialDefGet returns *ErrNotFound on a miss.
	CredentialDefPut(ctx context.Context, row credentialdef.Row) (credentialdef.Row, error)
	CredentialDefGet(ctx context.Context, tenantID, scope, scopeID, name string) (credentialdef.Row, error)
	CredentialDefList(ctx context.Context, tenantID, scope, scopeID string) ([]credentialdef.Row, error)
	CredentialDefDelete(ctx context.Context, tenantID, scope, scopeID, name string) (bool, error)
	// CredentialDefPutIf writes row's backend, definition and expires_at over
	// the (tenant_id, scope, scope_id, name) row ONLY while its stored
	// definition still equals prev — a compare-and-set, so replicas racing to
	// change one credential (an OAuth credential's refresh, RFC GB) cannot
	// lose each other's write. prev must be a definition this store returned
	// (Postgres compares jsonb, SQLite the exact text). (false, nil) when the
	// row holds something else; *ErrNotFound when there is no row. It never
	// creates one.
	//
	// It, Insert and Replace answer row with the created_at, updated_at and
	// expires_at the store kept, exactly as the next read gives them. They come
	// from the write itself: a read after it may find another writer's row.
	CredentialDefPutIf(ctx context.Context, row credentialdef.Row, prev json.RawMessage) (credentialdef.Row, bool, error)
	// CredentialDefInsert creates row, and reports false (writing nothing)
	// when its (tenant_id, scope, scope_id, name) key is already taken: a
	// create-only write, so of two replicas creating one name one is told.
	CredentialDefInsert(ctx context.Context, row credentialdef.Row) (credentialdef.Row, bool, error)
	// CredentialDefReplace writes every field of row (as CredentialDefPut
	// does over an existing row) ONLY while the stored row still has prev's
	// definition, placed_by and lend_to. Unlike CredentialDefPutIf it also
	// moves placed_by and lend_to, so it also compares them. false, and
	// nothing written, when the row changed or is gone.
	CredentialDefReplace(ctx context.Context, row, prev credentialdef.Row) (credentialdef.Row, bool, error)
	// CredentialDefDeleteIf deletes prev's row ONLY while its definition and
	// placed_by are still prev's. false when the row changed or is gone.
	CredentialDefDeleteIf(ctx context.Context, prev credentialdef.Row) (bool, error)
	// CredentialDefListAll returns every row of every tenant and scope,
	// ordered by (tenant_id, scope, scope_id, name). For the snapshot
	// capture only, which keeps an OAuth credential's config and drops
	// everything else — sealed definitions must not leave the caller.
	CredentialDefListAll(ctx context.Context) ([]credentialdef.Row, error)
	// CredentialDefAgentScopeHas reports whether the agent scope of ANY
	// agent of tenantID holds a row named name. It returns no row: it
	// tells a credential deleted from one placed for another agent, which
	// a run cannot see (RFC ID ruling Q9, amended).
	CredentialDefAgentScopeHas(ctx context.Context, tenantID, name string) (bool, error)
}

// DirentStore persists the Path VFS naming layer.
type DirentStore interface {
	// ---- RFC AL Path primitive — the dirent (path tree) substrate ----
	//
	// A dirent maps a (tenant_id, scope, scope_id, parent_path, name)
	// coordinate to a backing resource (a Document / Volume mount / Memory
	// entry), Linux inode/dirent style: the resource keeps its native id, the
	// dirent is just the name. tenantID "" = the shared/operator/legacy
	// tenant; every method scopes by (tenant_id, scope, scope_id) so tenant +
	// scope isolation is enforced at the store boundary (and re-checked at the
	// tool layer, opaque-404). All paths passed here are pre-normalized at the
	// tool layer (canonical, no "..").
	//
	// DirentCreate upserts by the full coordinate key (re-create updates
	// kind+resource_ref). DirentGet/DirentDelete return *ErrNotFound /
	// found=false on a miss. DirentList is a one-level listing (ls); the
	// *Under variants act on the whole subtree at/under a prefix (recursive ls
	// / rm). DirentMove relocates a dirent AND rewrites every descendant's
	// parent_path in one transaction (recursive rename); no-clobber is the
	// tool's job (DirentGet the destination first).
	DirentCreate(ctx context.Context, row DirentRow) (DirentRow, error)
	// DirentCreateIfAbsent is DirentCreate as a claim: it inserts the entry only
	// when the coordinate is free, and an entry already there is left alone and
	// `created` is false (the returned row is then the holder's). Two callers
	// racing for one name get exactly one true; a check-then-DirentCreate cannot
	// promise that, because the upsert re-points the name for the second caller.
	DirentCreateIfAbsent(ctx context.Context, row DirentRow) (got DirentRow, created bool, err error)
	DirentGet(ctx context.Context, tenantID, scope, scopeID, parentPath, name string) (DirentRow, error)
	DirentList(ctx context.Context, tenantID, scope, scopeID, parentPath string) ([]DirentRow, error)
	DirentListUnder(ctx context.Context, tenantID, scope, scopeID, prefix string) ([]DirentRow, error)
	// DirentListByDocuments is the reverse lookup: the `document` dirents that
	// name any of documentIDs in one tree (a document may have several names).
	// Backed by the dirents_document_id expression index.
	DirentListByDocuments(ctx context.Context, tenantID, scope, scopeID string, documentIDs []string) ([]DirentRow, error)
	DirentDelete(ctx context.Context, tenantID, scope, scopeID, parentPath, name string) (bool, error)
	DirentDeleteUnder(ctx context.Context, tenantID, scope, scopeID, prefix string) (int, error)
	DirentMove(ctx context.Context, tenantID, scope, scopeID, fromParent, fromName, toParent, toName string) (bool, error)
}

// EphemeralVolumeStore persists run-scoped ephemeral volumes.
type EphemeralVolumeStore interface {
	// ---- RFC AH Phase 2b ephemeral (run-tree-scoped) volumes ----
	//
	// A SEPARATE table from volume_defs: an ephemeral volume is scoped to
	// the creating run TREE, not to (tenant, name), so two concurrent runs
	// — even in one tenant — can each create a `work` volume with no clobber.
	// The PK is (root_run_id, name). The row carries root_run_id +
	// tenant_id + the runtime-derived {"path":..,"mode":..} body for durable
	// crash-cleanup; the in-memory EphemeralVolumeSet is the resolution
	// source (this table only backs the sweeper backstop + inline purge).
	//
	// definition.path is ALWAYS <dynamic_root>/_ephemeral/<root_run_id>/<name>,
	// derived by the tool — never caller-supplied. The purge paths re-derive
	// the path rather than trust this stored value (same posture as VolumeDef
	// purge), so a tampered row can't redirect an os.RemoveAll.
	//
	// Writing a row that already exists replaces its definition, with one
	// exception: a row whose mode is "ro" keeps that mode. The returned row
	// is what is stored, so a caller reads the mode from it.
	EphemeralVolumeCreate(ctx context.Context, row EphemeralVolumeDefRow) (EphemeralVolumeDefRow, error)
	// EphemeralVolumeListByRun returns all ephemeral rows for one root run,
	// ordered by name. Empty slice (not error) when the run owns none.
	EphemeralVolumeListByRun(ctx context.Context, rootRunID string) ([]EphemeralVolumeDefRow, error)
	// EphemeralVolumeSetReadOnly sets the mode in one row's definition to
	// "ro" and reports whether the row exists. It is one-way on purpose:
	// there is no call that sets "rw", so a volume made read-only stays so,
	// and a resumed run that rebuilds its volumes from these rows sees it.
	// Nothing else in the definition changes.
	EphemeralVolumeSetReadOnly(ctx context.Context, rootRunID, name string) (bool, error)
	// EphemeralVolumeListByTenant returns all LIVE ephemeral rows owned by one
	// tenant, ordered by (root_run_id, name). The persisted table is the
	// cross-replica source of truth — rows are deleted at run completion (inline
	// purge) or by the sweeper, so a tenant-scoped read returns exactly the
	// currently-active ephemeral volumes. tenantID "" = the shared/legacy
	// tenant. Drives the RFC AH Phase 4 Web UI ephemeral view; scoped here at
	// the store boundary so a tenant can never observe another tenant's rows.
	EphemeralVolumeListByTenant(ctx context.Context, tenantID string) ([]EphemeralVolumeDefRow, error)
	// EphemeralVolumeDeleteByRun deletes ALL ephemeral rows for one root run,
	// returning the count removed. Idempotent (0 when none existed). It NEVER
	// touches on-disk directories — the caller (inline purge / sweeper) does
	// the fenced RemoveAll first, then calls this to drop the rows.
	EphemeralVolumeDeleteByRun(ctx context.Context, rootRunID string) (int, error)
	// EphemeralVolumeSweepCandidates returns the DISTINCT (root_run_id,
	// tenant_id) pairs whose owning run is TERMINAL and NOT paused/pausing —
	// the crash-recovery backstop's work list. The terminal-and-not-paused
	// filter mirrors SweepStaleRuns exactly (a paused run is parked, not
	// crashed: its ephemeral volumes must survive to be reused on resume).
	EphemeralVolumeSweepCandidates(ctx context.Context) ([]EphemeralVolumeSweepRow, error)
}

// ScheduleDefStore persists the ScheduleDef substrate.
type ScheduleDefStore interface {
	// ---- v1.x RFC E ScheduleDef substrate ----
	//
	// Fourth substrate primitive after AgentDef + SkillDef + MCPServerDef.
	// Same shape (per-name lock, monotonic versioning, append-only
	// definition, active-pointer overlay, retire flag). The Definition
	// payload carries the schedule body (agent, cron, user_id,
	// user_credentials, on_complete, etc.) — see
	// internal/tools/builtin/scheduledef.go for the schema.
	//
	// Coexists with the static yaml `scheduled_runs:` block: yaml
	// entries stay boot-loaded as templates; per-user forks live in
	// the substrate with versioning + lineage. Name collisions with
	// yaml entries are refused at the tool layer (create), allowed
	// at the tool layer (fork against a yaml-defined template name).

	ScheduleDefCreate(ctx context.Context, row ScheduleDefRow) (ScheduleDefRow, error)
	ScheduleDefGet(ctx context.Context, defID string) (ScheduleDefRow, error)
	// ScheduleDefGetMany returns the rows of defIDs, any order; an id with no
	// row is left out. A listing reads many defs in a few queries this way.
	ScheduleDefGetMany(ctx context.Context, defIDs []string) ([]ScheduleDefRow, error)
	ScheduleDefGetByNameVersion(ctx context.Context, name string, version int) (ScheduleDefRow, error)
	ScheduleDefListByName(ctx context.Context, name string) ([]ScheduleDefRow, error)
	ScheduleDefListChildren(ctx context.Context, parentDefID string) ([]ScheduleDefRow, error)
	ScheduleDefListNames(ctx context.Context) ([]ScheduleDefNameSummary, error)
	// ScheduleDefSetActive UPSERTs the schedule_def_active pointer for
	// (tenantID, name). RFC N: per-tenant active pointer; a def can only be
	// promoted within its own tenant. tenantID "" = shared/operator/legacy.
	// promoter is who made the version active (RFC HP §2), as for
	// HookDefSetActive.
	ScheduleDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter DefPromoter) error
	// ScheduleDefGetActive returns the active row for (tenantID, name).
	// *ErrNotFound when no pointer exists. RFC N: tenantID "" = shared.
	ScheduleDefGetActive(ctx context.Context, tenantID, name string) (ScheduleDefRow, error)
	ScheduleDefSetRetired(ctx context.Context, defID string, retired bool) error
}

// ScheduleRunStateStore persists the scheduler's per-def runtime state and its
// active-run ledger.
type ScheduleRunStateStore interface {
	// ---- v1.x RFC E ScheduleDef runtime (sweeper-side) ----
	//
	// schedule_run_state tracks per-def runtime state (last_run_id,
	// last_status, next_run_at, pause-until). One row per active def;
	// the scheduler seeds it when a def first becomes active and
	// updates it after each fire. ON DELETE CASCADE on the FK to
	// schedule_defs means retiring a def via DELETE auto-cleans state;
	// retired-via-flag rows keep their state but are filtered out by
	// ScheduleRunStateListDue's JOIN against the active pointer.

	// ScheduleRunStateSeed creates the state row for a def_id with the
	// provided next_run_at. Idempotent: if the row already exists,
	// updates next_run_at only (preserves last_*). Used when a new
	// def is promoted to active.
	ScheduleRunStateSeed(ctx context.Context, defID string, nextRunAt time.Time) error

	// ScheduleRunStateSeedWithFireCount is ScheduleRunStateSeed for a def
	// that must start with a fire count already spent: a fork that re-enables
	// a schedule restored disabled for its stripped credentials inherits its
	// parent's count, so re-enabling never hands back a max_fires budget. On
	// an existing row it sets next_run_at and raises fire_count to the larger
	// of the two — it never lowers a count.
	ScheduleRunStateSeedWithFireCount(ctx context.Context, defID string, nextRunAt time.Time, fireCount int) error

	// ScheduleRunStateGet fetches one row. Returns ErrNotFound if no
	// state has been seeded for the def_id.
	ScheduleRunStateGet(ctx context.Context, defID string) (ScheduleRunStateRow, error)

	// ScheduleRunStateListDue returns the def_id + ScheduleDefRow of
	// every schedule whose next_run_at <= now AND def_id is the
	// active pointer for its name AND not retired AND not paused. The
	// JOIN happens store-side so the sweeper sees a single coherent
	// snapshot of "what should fire now." Empty slice = nothing due.
	ScheduleRunStateListDue(ctx context.Context, now time.Time) ([]ScheduleDueRow, error)

	// ScheduleRunStateClaim takes one due slot: it moves next_run_at from
	// in.Slot (the value the caller listed) to in.NextRunAt, and records the
	// slot and who took it — only if next_run_at is still in.Slot and the
	// schedule is not paused at in.ClaimedAt. It reports whether this caller
	// took the slot. false with a nil error means someone else did (another
	// replica, or an earlier tick), and the caller must not fire.
	//
	// It is the sweeper's only write to next_run_at, which is what makes a
	// slot fire once however many replicas list it.
	ScheduleRunStateClaim(ctx context.Context, in ScheduleSlotClaim) (bool, error)

	// ScheduleRunStateRecordResult writes the outcome of a single
	// firing: last_run_id, last_status, last_error, last_run_at, and
	// fire_count += 1 when CountAsFire. It never moves next_run_at — the
	// claim already did, before the fire. Atomic.
	ScheduleRunStateRecordResult(ctx context.Context, in ScheduleRunResult) error

	// ScheduleActiveRunStart records that a claimed slot started a run: it
	// inserts the run's schedule_active_runs row and, in the same
	// transaction, sets the schedule's last_status to "running" with
	// last_run_id / last_run_at, clears last_error, and adds one to
	// fire_count (a started run is a fire). The caller records it before the
	// run's loop starts, so a replica that dies from then on leaves a row the
	// reconciler finishes.
	ScheduleActiveRunStart(ctx context.Context, in ScheduleActiveRun) error

	// ScheduleActiveRunFinish finishes one tracked run: it deletes the run's
	// schedule_active_runs row and, only if that delete removed it, writes
	// the outcome to the schedule's state (last_status, last_error,
	// last_run_id, finished_at) in the same transaction. It reports whether
	// THIS caller removed the row. Only that caller may dispatch the run's
	// on_complete hooks and retire a max_fires schedule, which is what makes
	// both happen exactly once when the replica that ran the run and the
	// reconciler race.
	ScheduleActiveRunFinish(ctx context.Context, in ScheduleRunFinish) (bool, error)

	// ScheduleActiveRunsList returns the tracked runs of one schedule def,
	// oldest first. Empty = nothing running.
	ScheduleActiveRunsList(ctx context.Context, defID string) ([]ScheduleActiveRun, error)

	// ScheduleActiveRunsListEnded returns up to limit tracked runs that are no
	// longer running — their run row is terminal, or gone — oldest first,
	// with the run's final status. The reconciler finishes them.
	ScheduleActiveRunsListEnded(ctx context.Context, limit int) ([]ScheduleActiveRunEnded, error)

	// ScheduleRunStatePause sets paused_until = until (or NULL if
	// until.IsZero()). Resume = call with zero time.
	ScheduleRunStatePause(ctx context.Context, defID string, until time.Time) error
}

// A2ADefStore persists the A2A substrate: server cards and remote agents.
type A2ADefStore interface {
	// ---- v1.x RFC G A2A substrate (server + client sides) ----
	//
	// Two content-addressed Defs added for A2A protocol integration.
	// Both mirror ScheduleDef's store shape EXACTLY (per-name lock,
	// monotonic versioning, append-only definition, active-pointer
	// overlay, retire flag) — minus the sweeper-specific run_state
	// table, which is scheduler-only. The Definition payload schema is
	// owned by the tool layer (internal/tools/builtin); the store
	// treats it as opaque json.RawMessage.
	//
	// A2AServerCardDef declares which loomcycle agents are exposed via
	// A2A + the AgentCard metadata. A2AAgentDef declares a remote A2A
	// peer that loomcycle agents can call as a tool.

	A2AServerCardDefCreate(ctx context.Context, row A2AServerCardDefRow) (A2AServerCardDefRow, error)
	A2AServerCardDefGet(ctx context.Context, defID string) (A2AServerCardDefRow, error)
	A2AServerCardDefGetByNameVersion(ctx context.Context, name string, version int) (A2AServerCardDefRow, error)
	A2AServerCardDefListByName(ctx context.Context, name string) ([]A2AServerCardDefRow, error)
	A2AServerCardDefListChildren(ctx context.Context, parentDefID string) ([]A2AServerCardDefRow, error)
	A2AServerCardDefListNames(ctx context.Context) ([]A2AServerCardDefNameSummary, error)
	// A2AServerCardDefSetActive UPSERTs the a2a_server_card_def_active
	// pointer for (tenantID, name). RFC N: per-tenant active pointer; a def
	// can only be promoted within its own tenant. tenantID "" = shared/
	// operator/legacy (the tenant the operator-configured server surface
	// resolves under at boot).
	// promoter is who made the version active (RFC HP §2), as for
	// HookDefSetActive.
	A2AServerCardDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter DefPromoter) error
	// A2AServerCardDefGetActive returns the active row for (tenantID, name).
	// *ErrNotFound when no pointer exists. RFC N: tenantID "" = shared.
	A2AServerCardDefGetActive(ctx context.Context, tenantID, name string) (A2AServerCardDefRow, error)
	A2AServerCardDefSetRetired(ctx context.Context, defID string, retired bool) error

	A2AAgentDefCreate(ctx context.Context, row A2AAgentDefRow) (A2AAgentDefRow, error)
	A2AAgentDefGet(ctx context.Context, defID string) (A2AAgentDefRow, error)
	A2AAgentDefGetByNameVersion(ctx context.Context, name string, version int) (A2AAgentDefRow, error)
	A2AAgentDefListByName(ctx context.Context, name string) ([]A2AAgentDefRow, error)
	A2AAgentDefListChildren(ctx context.Context, parentDefID string) ([]A2AAgentDefRow, error)
	A2AAgentDefListNames(ctx context.Context) ([]A2AAgentDefNameSummary, error)
	// A2AAgentDefSetActive UPSERTs the a2a_agent_def_active pointer for
	// (tenantID, name). RFC N: per-tenant active pointer; a def can only be
	// promoted within its own tenant. tenantID "" = shared/operator/legacy.
	// promoter is who made the version active (RFC HP §2), as for
	// HookDefSetActive.
	A2AAgentDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter DefPromoter) error
	// A2AAgentDefGetActive returns the active row for (tenantID, name).
	// *ErrNotFound when no pointer exists. RFC N: tenantID "" = shared.
	A2AAgentDefGetActive(ctx context.Context, tenantID, name string) (A2AAgentDefRow, error)
	A2AAgentDefSetRetired(ctx context.Context, defID string, retired bool) error
}

// WebhookDefStore persists the WebhookDef substrate.
type WebhookDefStore interface {
	// WebhookDef is the v1.x RFC H Input Webhooks substrate — same
	// content-addressed identity + lineage + promotion shape as
	// A2AAgentDef, minus the sweeper run_state table. A WebhookDef
	// declares an inbound HTTP webhook endpoint (auth, rate limit,
	// delivery target, payload mapping, on_complete hooks); the
	// Definition payload schema is owned by the tool layer.
	WebhookDefCreate(ctx context.Context, row WebhookDefRow) (WebhookDefRow, error)
	WebhookDefGet(ctx context.Context, defID string) (WebhookDefRow, error)
	WebhookDefGetByNameVersion(ctx context.Context, name string, version int) (WebhookDefRow, error)
	WebhookDefListByName(ctx context.Context, name string) ([]WebhookDefRow, error)
	WebhookDefListChildren(ctx context.Context, parentDefID string) ([]WebhookDefRow, error)
	WebhookDefListNames(ctx context.Context) ([]WebhookDefNameSummary, error)
	// WebhookDefSetActive UPSERTs the webhook_def_active pointer for
	// (tenantID, name). RFC N: per-tenant active pointer; a def can only be
	// promoted within its own tenant. tenantID "" = shared/operator/legacy
	// (reachable via the bare-root inbound route POST /v1/_webhooks/{name};
	// per-tenant webhooks ride POST /v1/_webhooks/{tenant}/{name}).
	// promoter is who made the version active (RFC HP §2), as for
	// HookDefSetActive.
	WebhookDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter DefPromoter) error
	// WebhookDefGetActive returns the active row for (tenantID, name).
	// *ErrNotFound when no pointer exists. RFC N: tenantID "" = shared.
	WebhookDefGetActive(ctx context.Context, tenantID, name string) (WebhookDefRow, error)
	WebhookDefSetRetired(ctx context.Context, defID string, retired bool) error
}

// MemoryBackendDefStore persists the MemoryBackendDef substrate.
type MemoryBackendDefStore interface {
	// MemoryBackendDef is the v1.x RFC I MR-3a substrate — a faithful
	// mirror of WebhookDef (same content-addressed identity + lineage +
	// promotion shape, no sweeper run_state table). A MemoryBackendDef
	// declares a named memory backend (kind, connection
	// config, tenancy strategy, fallback); the Definition payload schema
	// is owned by the tool layer. Nothing consumes the Def yet — the
	// per-agent routing + factory land in MR-3b.
	MemoryBackendDefCreate(ctx context.Context, row MemoryBackendDefRow) (MemoryBackendDefRow, error)
	MemoryBackendDefGet(ctx context.Context, defID string) (MemoryBackendDefRow, error)
	MemoryBackendDefGetByNameVersion(ctx context.Context, name string, version int) (MemoryBackendDefRow, error)
	MemoryBackendDefListByName(ctx context.Context, name string) ([]MemoryBackendDefRow, error)
	MemoryBackendDefListChildren(ctx context.Context, parentDefID string) ([]MemoryBackendDefRow, error)
	MemoryBackendDefListNames(ctx context.Context) ([]MemoryBackendDefNameSummary, error)
	// MemoryBackendDefSetActive UPSERTs the memory_backend_def_active
	// pointer for (tenantID, name). RFC N: the active pointer is per-tenant,
	// and a def can only be promoted within its own tenant — implementations
	// refuse if the def's tenant_id ≠ tenantID. tenantID "" = the shared/
	// operator/legacy tenant.
	// promoter is who made the version active (RFC HP §2), as for
	// HookDefSetActive.
	MemoryBackendDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter DefPromoter) error
	// MemoryBackendDefGetActive returns the active row for (tenantID, name).
	// Returns *ErrNotFound when no active pointer exists. RFC N: tenantID
	// "" = the shared/operator/legacy tenant.
	MemoryBackendDefGetActive(ctx context.Context, tenantID, name string) (MemoryBackendDefRow, error)
	MemoryBackendDefSetRetired(ctx context.Context, defID string, retired bool) error
}

// DocumentSourceDefStore persists the DocumentSourceDef substrate.
type DocumentSourceDefStore interface {
	// DocumentSourceDef is a faithful structural mirror of MemoryBackendDef
	// (same content-addressed identity + lineage + promotion shape, no
	// sweeper run_state table). A DocumentSourceDef declares a named
	// external document source (kind, connection config, tenancy strategy,
	// fallback); the Definition payload schema is owned by the tool layer.
	DocumentSourceDefCreate(ctx context.Context, row DocumentSourceDefRow) (DocumentSourceDefRow, error)
	DocumentSourceDefGet(ctx context.Context, defID string) (DocumentSourceDefRow, error)
	DocumentSourceDefGetByNameVersion(ctx context.Context, name string, version int) (DocumentSourceDefRow, error)
	DocumentSourceDefListByName(ctx context.Context, name string) ([]DocumentSourceDefRow, error)
	DocumentSourceDefListChildren(ctx context.Context, parentDefID string) ([]DocumentSourceDefRow, error)
	DocumentSourceDefListNames(ctx context.Context) ([]DocumentSourceDefNameSummary, error)
	// DocumentSourceDefSetActive UPSERTs the document_source_def_active
	// pointer for (tenantID, name). RFC N: the active pointer is per-tenant,
	// and a def can only be promoted within its own tenant — implementations
	// refuse if the def's tenant_id ≠ tenantID. tenantID "" = the shared/
	// operator/legacy tenant.
	// promoter is who made the version active (RFC HP §2), as for
	// HookDefSetActive.
	DocumentSourceDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string, promoter DefPromoter) error
	// DocumentSourceDefGetActive returns the active row for (tenantID, name).
	// Returns *ErrNotFound when no active pointer exists. RFC N: tenantID
	// "" = the shared/operator/legacy tenant.
	DocumentSourceDefGetActive(ctx context.Context, tenantID, name string) (DocumentSourceDefRow, error)
	DocumentSourceDefSetRetired(ctx context.Context, defID string, retired bool) error
}

// OperatorTokenStore persists operator bearer-token rows.
type OperatorTokenStore interface {
	// ---- OperatorTokenDef (RFC L OSS multi-tenant authorization) ----
	//
	// Bearer tokens bound to an authoritative principal (tenant_id +
	// subject + allowed_scopes). NOT a versioned/forkable substrate Def:
	// no version, no active pointer, no parent — rotation is recorded via
	// rotated_from and validity via retired_at. The token plaintext is
	// never stored; only token_hash = SHA-256(pepper‖token).
	OperatorTokenDefCreate(ctx context.Context, row OperatorTokenDefRow) (OperatorTokenDefRow, error)
	OperatorTokenDefGet(ctx context.Context, defID string) (OperatorTokenDefRow, error)
	// OperatorTokenDefGetMany returns the rows of defIDs keyed by def_id; an id
	// with no row is absent. Not tenant-filtered: the caller holds ids it read
	// from rows it may see, and decides what of each token it may report.
	OperatorTokenDefGetMany(ctx context.Context, defIDs []string) (map[string]OperatorTokenDefRow, error)
	// OperatorTokenDefGetByTokenHash is the auth hot path: a single
	// indexed lookup. Returns ErrNotFound when no row matches. Validity
	// (retired_at vs now) is decided by the caller (the auth layer),
	// keeping the rotation-grace logic testable in one place.
	OperatorTokenDefGetByTokenHash(ctx context.Context, tokenHash string) (OperatorTokenDefRow, error)
	// OperatorTokenDefGetCurrentByName returns the name's current token
	// (retired_at IS NULL and not expired), or ErrNotFound. There is at most
	// one.
	OperatorTokenDefGetCurrentByName(ctx context.Context, name string) (OperatorTokenDefRow, error)
	OperatorTokenDefListByName(ctx context.Context, name string) ([]OperatorTokenDefRow, error)
	// OperatorTokenDefListBySubject returns every token row for
	// (tenantID, subject), newest-first. WHY it exists separately from
	// OperatorTokenDefListByName: the `name` key is NOT tenant-qualified (two
	// tenants may mint same-named tokens), so listing by name would leak a
	// sibling tenant's rows. This is the tenant-SAFE per-user listing the RFC BX
	// P2c delegated-mint surface needs — a tenant operator enumerating one of its
	// own users' minted tokens must see ONLY (its tenant, that subject). Empty
	// slice (not nil) when none match.
	OperatorTokenDefListBySubject(ctx context.Context, tenantID, subject string) ([]OperatorTokenDefRow, error)
	OperatorTokenDefListNames(ctx context.Context) ([]OperatorTokenDefNameSummary, error)
	// OperatorTokenDefSetRetiredAt sets retired_at. Used by both retire
	// (now → immediate) and rotate (now+grace on the prior row). An end only
	// moves earlier: on a row that already has an earlier one the call
	// succeeds and changes nothing, so a rotation cannot give a token revoked
	// meanwhile its grace window back. The zero time is the one way to clear
	// an end; no server path does.
	OperatorTokenDefSetRetiredAt(ctx context.Context, defID string, retiredAt time.Time) error
	// OperatorTokenRehash rewrites one row's token_hash from oldHash to
	// newHash, only if the row still carries oldHash (a compare-and-set:
	// UPDATE … WHERE def_id = ? AND token_hash = ?). Reports whether it
	// changed the row; (false, nil) when the row is gone or no longer
	// carries oldHash — another replica already rehashed it, or it was
	// edited. Used to move a token minted under a legacy pepper onto the
	// current one at its first login (RFC ES D2).
	OperatorTokenRehash(ctx context.Context, defID, oldHash, newHash string) (bool, error)
	// OperatorTokenRehashAll applies each op as OperatorTokenRehash does, all
	// in one transaction, and reports per op whether its row changed (index-
	// aligned with ops). An error rolls every op back. Used by the rewrap of
	// unpeppered token hashes (`loomcycle tokens rewrap`, RFC ES F3/C2),
	// which reports exactly which named rows moved.
	OperatorTokenRehashAll(ctx context.Context, ops []OperatorTokenRehashOp) ([]bool, error)
	// OperatorTokenDefCountActiveAdmin counts tokens that still authenticate
	// (not retired, not expired) whose allowed_scopes include
	// "substrate:admin" (the open-mode decision).
	OperatorTokenDefCountActiveAdmin(ctx context.Context) (int, error)
	// OperatorTokenDefAdminEverStored reports whether this deployment ever
	// stored a token holding "substrate:admin", whatever became of it. It
	// stays true when the row is retired, expires or is swept:
	// OperatorTokenDefCreate leaves a mark in the insert's own transaction,
	// and nothing deletes it. The boot check reads it to tell a deployment
	// that lost its last admin token from one that never had any; only the
	// second may start in open mode by itself.
	OperatorTokenDefAdminEverStored(ctx context.Context) (bool, error)
	// OperatorTokenDefCountActiveAdminMatching is OperatorTokenDefCountActiveAdmin
	// restricted to rows whose token_hash m matches: the admin tokens that can
	// still authenticate under the configured pepper. The shared-secret
	// fallback uses it, so a row no lookup can reach (a refused unpeppered
	// hash, a hash under a key no longer configured) does not switch
	// LOOMCYCLE_AUTH_TOKEN off (RFC ES F3).
	OperatorTokenDefCountActiveAdminMatching(ctx context.Context, m TokenHashMatch) (int, error)
	// OperatorTokenDefRetireKeepingAdmin sets defID's retired_at only while
	// ANOTHER admin token stands: a row other than defID holding
	// "substrate:admin", whose token_hash m matches, with no scheduled end at
	// all (retired_at and expires_at both NULL). A token in its rotation
	// grace or with a lifetime still authenticates, but not for good, so
	// unlike OperatorTokenDefCountActiveAdminMatching it does not count.
	// Reports whether it retired the row; (false, nil) means none stands and
	// nothing changed. The check and the write are one step against every
	// other call, so concurrent retires cannot take the last two tokens
	// between them. An earlier end stands, as in OperatorTokenDefSetRetiredAt.
	// *ErrNotFound when defID has no row.
	OperatorTokenDefRetireKeepingAdmin(ctx context.Context, defID string, retiredAt time.Time, m TokenHashMatch) (bool, error)
	// OperatorTokenDefDeleteExpired removes rows whose expires_at is before
	// `before`, and returns how many went. A row that never had an expiry is
	// never touched, however long ago it was retired, and the last row naming
	// a tenant is kept: the rows are the registry of tenant spellings a new
	// tenant is checked against for a case-fold collision.
	OperatorTokenDefDeleteExpired(ctx context.Context, before time.Time) (int, error)
}

// UISessionStore persists Web UI login sessions (RFC FA §5). The browser holds
// only an opaque id; the row is keyed by that id's SHA-256, so reading the table
// never yields a cookie that authenticates. Expiry and revocation are decided by
// the auth layer from the row's times; the store only records them.
type UISessionStore interface {
	// UISessionCreate inserts a new session. SessionHash, TenantID, Subject,
	// Gate and both expiry times are required.
	UISessionCreate(ctx context.Context, row UISessionRow) error
	// UISessionGet returns the session whose id hashes to sessionHash, revoked
	// or not. ErrNotFound when there is none.
	UISessionGet(ctx context.Context, sessionHash string) (UISessionRow, error)
	// UISessionTouch records activity on a live session: it moves last_seen_at
	// and idle_expires_at. A revoked or missing row is left alone (no error).
	UISessionTouch(ctx context.Context, sessionHash string, lastSeen, idleExpires time.Time) error
	// UISessionRevoke sets revoked_at on a live session and reports whether it
	// did; (false, nil) when the row is missing or already revoked, so a caller
	// that audits the end of a session records it once.
	UISessionRevoke(ctx context.Context, sessionHash string, at time.Time) (bool, error)
	// UISessionDeleteExpired removes every session that can no longer
	// authenticate at `before` — revoked, idle-expired or past its absolute
	// lifetime — and returns how many went.
	UISessionDeleteExpired(ctx context.Context, before time.Time) (int, error)
	// UISessionRevokeSubject ends every live session of (tenantID, subject)
	// at `at` and returns how many it ended. A user's removal calls it, so a
	// disabled user is signed out everywhere at once rather than at each
	// session's next request.
	UISessionRevokeSubject(ctx context.Context, tenantID, subject string, at time.Time) (int, error)
	// UISessionRevokeCredential ends every live session of (tenantID,
	// subject) bound to one credential — the session's CredKind and CredRef
	// (a passkey's sessions when the passkey is removed) — and returns how
	// many it ended. The subject's other sessions are left alone.
	UISessionRevokeCredential(ctx context.Context, tenantID, subject, credKind, credRef string, at time.Time) (int, error)
	// UISessionRevokeSubjectGate ends every live session of (tenantID,
	// subject) signed in through gate — the person's identity there ended
	// while another gate still vouches for them — and returns how many it
	// ended. The subject's sessions through other gates are left alone.
	UISessionRevokeSubjectGate(ctx context.Context, tenantID, subject, gate string, at time.Time) (int, error)
}

// OAuthStore persists app sign-ins (RFC FL): the authorization codes, the
// refresh-token families and their refresh tokens loomcycle issues as an
// OAuth 2.0 authorization server for its own apps. Codes and refresh tokens
// are stored by their SHA-256 only. What a code or a family allows, and
// when it ends, is the auth layer's decision; the store makes the single-use
// steps atomic so two concurrent presentations never both pass.
type OAuthStore interface {
	// OAuthCodeCreate inserts an authorization code. CodeHash, ClientID,
	// RedirectURI, CodeChallenge, TenantID, Subject, Gate and ExpiresAt are
	// required.
	OAuthCodeCreate(ctx context.Context, row OAuthCodeRow) error
	// OAuthCodeConsume marks the code used, stamping familyID on it, and
	// returns the row with first=true. A code already used returns its row
	// (carrying the family the first use stamped) with first=false, so the
	// caller can revoke what that use produced. ErrNotFound when no such
	// code exists. Expiry is the caller's to check.
	OAuthCodeConsume(ctx context.Context, codeHash, familyID string, now time.Time) (row OAuthCodeRow, first bool, err error)
	// OAuthCodeInvalidateClient marks every unused code of clientID used at
	// `at` (a retired client's codes stop working at once) and returns how
	// many it touched.
	OAuthCodeInvalidateClient(ctx context.Context, clientID string, at time.Time) (int, error)
	// OAuthFamilyCreate inserts a refresh-token family. ErrConflict when one
	// with that id exists — including the tombstone OAuthFamilyRevoke leaves
	// for a family revoked before it was created.
	OAuthFamilyCreate(ctx context.Context, row OAuthFamilyRow) error
	// OAuthFamilyGet returns a family, revoked or not. ErrNotFound when none.
	OAuthFamilyGet(ctx context.Context, familyID string) (OAuthFamilyRow, error)
	// OAuthFamilyTouch records a refresh on a live family.
	OAuthFamilyTouch(ctx context.Context, familyID string, lastUsed, idleExpires time.Time) error
	// OAuthFamilyRevoke revokes a family and reports whether this call did.
	// A family that does not exist yet is written as a revoked tombstone, so
	// its later create fails.
	OAuthFamilyRevoke(ctx context.Context, familyID, reason string, at time.Time) (bool, error)
	// OAuthFamilyRevokeForReuse revokes a family because one of its codes or
	// refresh tokens was replayed, and reports whether this is the first
	// reuse recorded on it: a family already ended for another reason keeps
	// that reason and gains ";"+reason, an unknown one gets a tombstone, and
	// one already marked with a reuse reports false.
	OAuthFamilyRevokeForReuse(ctx context.Context, familyID, reason string, at time.Time) (bool, error)
	// OAuthFamilyRevokeClient revokes every live family of clientID and
	// returns their ids.
	OAuthFamilyRevokeClient(ctx context.Context, clientID, reason string, at time.Time) ([]string, error)
	// OAuthFamilyRevokeSubject revokes every live family of (tenantID,
	// subject) — a disabled user's app sign-ins end with the disable — and
	// returns their ids. A revoked family stays revoked when the user is
	// re-enabled: the person signs in to the app again.
	OAuthFamilyRevokeSubject(ctx context.Context, tenantID, subject, reason string, at time.Time) ([]string, error)
	// OAuthFamilyRevokeSubjectGate revokes the live families of (tenantID,
	// subject) made through gate — the person's identity at that gate ended
	// while another gate still vouches for them — and returns their ids. One
	// whose IssuingGate is gate was made through it too.
	OAuthFamilyRevokeSubjectGate(ctx context.Context, tenantID, subject, gate, reason string, at time.Time) ([]string, error)
	// OAuthFamilyRevokeGate revokes every live family made through gate, in
	// every tenant — the gate left the config — and returns their ids. One
	// whose IssuingGate is gate was made through it too. The access tokens of
	// the gate's ended families are retired in the same transaction.
	OAuthFamilyRevokeGate(ctx context.Context, gate, reason string, at time.Time) ([]string, error)
	// OAuthFamilyList returns the live app sign-ins of (tenantID, subject) at
	// now — not revoked, and neither idle nor absolute expiry passed — most
	// recently used first, at most OAuthFamilyListMax. A family row holds no
	// token material (refresh tokens live in their own table, by hash), so the
	// rows are safe to show the person and their operator.
	OAuthFamilyList(ctx context.Context, tenantID, subject string, now time.Time) ([]OAuthFamilyRow, error)
	// OAuthTokenRetireEndedSignIns retires, at `at`, every live access token
	// of (tenantID, subject) issued through an app sign-in that is no longer
	// live — its family revoked, whatever the reason, or gone — and returns
	// how many. It reads the families rather than taking their ids, so a
	// disable or erasure retried after a partial failure (families revoked,
	// tokens not yet retired) still finishes.
	OAuthTokenRetireEndedSignIns(ctx context.Context, tenantID, subject string, at time.Time) (int, error)
	// OAuthRefreshCreate inserts a refresh token's hash into its family.
	OAuthRefreshCreate(ctx context.Context, row OAuthRefreshRow) error
	// OAuthRefreshUse marks a refresh token used and returns it with
	// first=true; an already-used one returns first=false (the reuse
	// signal). ErrNotFound when no such token exists.
	OAuthRefreshUse(ctx context.Context, tokenHash string, now time.Time) (row OAuthRefreshRow, first bool, err error)
	// OAuthRefreshGet returns a refresh token without using it (revocation
	// reads which family it names). ErrNotFound when none.
	OAuthRefreshGet(ctx context.Context, tokenHash string) (OAuthRefreshRow, error)
	// OAuthTokenRetire retires, at `at`, the live access tokens issued through
	// clientID — only those of familyID when it is set — and returns how many.
	OAuthTokenRetire(ctx context.Context, clientID, familyID string, at time.Time) (int, error)
	// OAuthDeleteExpired removes codes that expired before `before`, families
	// revoked or past their absolute lifetime before it, and those families'
	// refresh tokens. Nothing it deletes could still authenticate.
	OAuthDeleteExpired(ctx context.Context, before time.Time) (int, error)
	// OIDCSigningKeyCreate inserts an id_token signing key. ErrConflict when
	// the kid or the algorithm's generation exists.
	OIDCSigningKeyCreate(ctx context.Context, row OIDCSigningKeyRow) error
	// OIDCSigningKeyList returns the signing keys of alg, by ActiveAt then
	// kid. A deployment holds a handful: rotation deletes keys past their
	// overlap.
	OIDCSigningKeyList(ctx context.Context, alg string) ([]OIDCSigningKeyRow, error)
	// OIDCSigningKeyDelete removes a signing key of alg; an unknown kid is no
	// error.
	OIDCSigningKeyDelete(ctx context.Context, alg, kid string) error
}

// ClientDefStore persists runtime-registered app clients (RFC FL P0b). A
// client's name is its OAuth client_id, so a name belongs to one tenant across
// the deployment. Versions are append-only; the newest unretired version is
// the client in force.
type ClientDefStore interface {
	// ClientDefCreate appends a version of row.Name (version = newest + 1)
	// and returns the stored row. ErrConflict when any row of that name —
	// retired or not — belongs to another tenant. DefID, Name, Definition and
	// ContentSHA256 are required.
	ClientDefCreate(ctx context.Context, row ClientDefRow) (ClientDefRow, error)
	// ClientDefGet returns one version by def_id. ErrNotFound when none.
	ClientDefGet(ctx context.Context, defID string) (ClientDefRow, error)
	// ClientDefGetActive returns the version of name in force: the newest,
	// when it is not retired. ErrNotFound otherwise.
	ClientDefGetActive(ctx context.Context, name string) (ClientDefRow, error)
	// ClientDefList returns the version in force of every live client,
	// sorted by name.
	ClientDefList(ctx context.Context) ([]ClientDefRow, error)
	// ClientDefRetire retires every live version of name at `at` and reports
	// whether any was live.
	ClientDefRetire(ctx context.Context, name string, at time.Time) (bool, error)
	// ClientSecretRotate adds row as a live secret of row.ClientID and, in
	// the same transaction, sets the end of every other live secret of that
	// client to oldExpiresAt (an end already earlier is kept).
	ClientSecretRotate(ctx context.Context, row ClientSecretRow, oldExpiresAt time.Time) error
	// ClientSecretsLive returns the client's secrets live at now (no end, or
	// an end after now), newest first.
	ClientSecretsLive(ctx context.Context, clientID string, now time.Time) ([]ClientSecretRow, error)
	// ClientSecretsExpire ends every secret of the client live at `at`.
	ClientSecretsExpire(ctx context.Context, clientID string, at time.Time) (int64, error)
}

// EvaluationStore persists evaluation scores.
type EvaluationStore interface {
	// ---- Evaluation ----
	//
	// `Evaluation` is the score-attached-to-(run, def) primitive.
	// Pure-insert (no per-row mutation), so no concurrency lock is
	// needed. EvalID is caller-generated.

	// EvaluationSubmit inserts a row. The caller stamps EmitterRole
	// (derived server-side from ctx + run identity in the tool
	// layer; the store does not interpret). CreatedAt is set by the
	// store. Returns the persisted row.
	EvaluationSubmit(ctx context.Context, row EvaluationRow) (EvaluationRow, error)

	// EvaluationGet returns one row by eval_id. *ErrNotFound on miss.
	EvaluationGet(ctx context.Context, evalID string) (EvaluationRow, error)

	// EvaluationListForRun returns evaluations targeting a run,
	// newest first. limit ≤ 0 falls through to a sane default.
	EvaluationListForRun(ctx context.Context, runID string, limit int) ([]EvaluationRow, error)

	// EvaluationListForDef returns evaluations targeting one def
	// (denormalised def_id column). Same ordering + limit semantics
	// as ListForRun. tenant confines the rows before the limit applies,
	// so a confined page is never short.
	EvaluationListForDef(ctx context.Context, defID string, limit int, tenant EvaluationTenantFilter) ([]EvaluationRow, error)

	// EvaluationAggregate computes summary statistics for a def_id.
	// When opts.IncludeLineage is true, recursively walks parent_def_id
	// and includes evaluations of every ancestor (depth-first;
	// retired ancestors included). The returned LineageIncluded flag
	// echoes the option for caller-side assertion.
	EvaluationAggregate(ctx context.Context, defID string, opts AggregateOpts) (AggregateResult, error)
}

// MetricsStore persists process metric samples.
type MetricsStore interface {
	// ---- Metrics sampler (v0.8.x) -------------------------------------

	// MetricsWriteSample persists one process_samples row. The caller
	// pre-generates SampleID via MintSampleID. SampledAt must be set;
	// the store does not stamp time on its own (the sampler decides
	// when "now" is — important for unit tests with deterministic
	// clocks).
	MetricsWriteSample(ctx context.Context, s ProcessSample) error

	// MetricsSampleWindow returns samples whose sampled_at falls in
	// [since, until] (inclusive both ends). Returns up to `limit`
	// rows (≤ 0 → 200 default; cap 1000). Cursor is an opaque token
	// from a previous call's nextCursor (empty = from start of
	// window). Returns nextCursor empty when no more rows.
	MetricsSampleWindow(ctx context.Context, since, until time.Time, limit int, cursor string) (samples []ProcessSample, nextCursor string, err error)

	// MetricsRunSummary returns peak/mean RSS + max CPU% from
	// process_samples rows whose sampled_at overlaps the run's
	// [started_at, COALESCE(completed_at, now())] window. Returns
	// MetricsRunWindow with zero SampleCount + zero values when no
	// samples overlap (in-flight run with metrics disabled, or a
	// freshly-started run that hasn't ticked yet). *ErrNotFound when
	// the run_id itself doesn't exist.
	MetricsRunSummary(ctx context.Context, runID string) (MetricsRunWindow, error)

	// MetricsSweep deletes samples whose sampled_at < cutoff. Returns
	// the count deleted. Idempotent under concurrent sweepers.
	MetricsSweep(ctx context.Context, cutoff time.Time) (int, error)
}

// DynamicAgentStore persists dynamic (runtime-registered) agents.
type DynamicAgentStore interface {
	// DynamicAgentPut writes a dynamic agent row for a caller that judged the
	// live registration it is about to replace: seen is that row's CreatedAt
	// as read, zero for "none is live". It writes only while that is still
	// so, and returns false otherwise: somebody registered the name in
	// between, and the caller has not judged that registration. The key is
	// (tenant_id, name), so the same name in two tenants is two rows, and an
	// expired row is replaced whatever seen says.
	DynamicAgentPut(ctx context.Context, agent DynamicAgent, seen time.Time) (bool, error)

	// DynamicAgentGet reads one dynamic agent by (tenantID, name).
	// Returns *ErrNotFound for both "row missing" and "row expired" —
	// callers don't need to distinguish. Expired rows are filtered
	// server-side regardless of whether the sweeper has reaped them
	// yet. RFC N: tenantID "" = the shared/operator/legacy tenant.
	DynamicAgentGet(ctx context.Context, tenantID, name string) (DynamicAgent, error)

	// DynamicAgentList enumerates the non-expired dynamic agents tenantID's
	// runs resolve: its own and the shared tier's (""), or every tenant's
	// when all is set. Capped at 200 of those, ordered by created_at DESC.
	DynamicAgentList(ctx context.Context, tenantID string, all bool) ([]DynamicAgent, error)

	// DynamicAgentDelete removes the registration of (tenantID, name) whose
	// CreatedAt is seen, the one the caller judged. False: it is gone, or
	// another registration took its place. tenantID is part of the key, so
	// one tenant cannot remove another's same-named agent.
	DynamicAgentDelete(ctx context.Context, tenantID, name string, seen time.Time) (bool, error)

	// DynamicAgentSweep deletes every dynamic_agents row whose
	// expires_at has passed. Returns the row count deleted. Safe to
	// run from a periodic goroutine; idempotent under concurrent
	// sweepers (single atomic DELETE).
	DynamicAgentSweep(ctx context.Context) (int, error)
}

// InterruptStore persists interruptions.
type InterruptStore interface {
	// ---- Interruption (v0.8.16) -------------------------------------
	//
	// Durable row that survives process restart + drives the listing
	// APIs. The tool-layer waiter (channels.Bus key) carries the
	// in-process wake; the row carries the state.
	//
	// kind is a closed enum owned by loomcycle. v0.8.16 writes only
	// "question". Future kinds (pause / wait_until / approval) are
	// additive enum values on the same column; the schema does not
	// need to change. See doc-internal/rfcs/interruption-tool.md §8.

	// InterruptCreate inserts a fresh interrupt row in status=pending.
	// The caller pre-generates row.InterruptID via MintInterruptID.
	// CreatedAt is set by the store. Returns the persisted ID. On
	// row.ExpiresAt zero-value, no expiry is recorded (NULL column).
	InterruptCreate(ctx context.Context, row InterruptRow) (string, error)

	// InterruptGet returns one row by interrupt_id. *ErrNotFound on
	// miss (Kind: "interrupt").
	InterruptGet(ctx context.Context, interruptID string) (InterruptRow, error)

	// InterruptResolve transitions a pending interrupt to status=
	// resolved with the supplied answer + answer_meta. Sets
	// resolved_at = now() server-side. Returns ErrInterruptAlreadyTerminal
	// when the row was already in a terminal state (resolved /
	// timed_out / cancelled) — the UPDATE is gated by status='pending'.
	// answerMeta may be nil; the column then writes SQL NULL.
	InterruptResolve(ctx context.Context, interruptID, answer, resolvedBy string, answerMeta json.RawMessage) error

	// InterruptFinish transitions a pending interrupt to a terminal
	// status WITHOUT an answer (used for timeout sweeper + agent-side
	// cancel + operator decline). status must be one of: "timed_out" /
	// "cancelled" / "declined". resolvedBy is recorded for audit. Returns
	// ErrInterruptAlreadyTerminal on a non-pending row.
	InterruptFinish(ctx context.Context, interruptID, status, resolvedBy string) error

	// InterruptListByRun returns interrupts for the given run_id,
	// newest first. statusFilter is one of: ""="all",
	// "pending" / "resolved" / "timed_out" / "cancelled".
	// Capped at 200 rows.
	InterruptListByRun(ctx context.Context, runID, statusFilter string) ([]InterruptRow, error)

	// InterruptPageByRun reads every interrupt of a run in pages, oldest first
	// by (created_at, interrupt_id). after is the last row of the page before;
	// its zero value starts at the first. A page shorter than limit is the last.
	InterruptPageByRun(ctx context.Context, runID string, after InterruptRow, limit int) ([]InterruptRow, error)

	// InterruptListByUser returns interrupts owned by user_id, newest
	// first. statusFilter same shape as ListByRun. tenantID scopes the
	// result to the OWNING run's tenant (RFC L/N whole-tenant isolation):
	// when non-empty the query JOINs runs and filters runs.tenant_id, so a
	// caller can't read another tenant's interrupts by guessing a user_id;
	// "" = all tenants (super-admin / open mode — mirrors ListUsers). The
	// user_id column is indexed; the tenant JOIN is only added when scoped.
	// Capped at 200 rows.
	InterruptListByUser(ctx context.Context, userID, tenantID, statusFilter string) ([]InterruptRow, error)

	// InterruptDeleteAllByUser removes every interrupt raised for a user,
	// regardless of status, and returns how many rows went. Erasure (RFC BL P5):
	// an interrupt row carries the model's QUESTION and the user's free-text
	// ANSWER, which is some of the most directly personal content the runtime
	// stores — a subject-keyed delete that skipped it would leave the transcript
	// of a conversation behind while claiming the user's data was gone.
	//
	// Unlike the lister this is NOT capped: a partial delete would report success
	// while leaving rows, which is the one outcome an erasure must never produce.
	//
	// tenantID scopes via the owning run exactly as InterruptListByUser does, so
	// the delete can never reach across a tenant boundary; "" = all tenants
	// (open mode). Deletes rather than anonymizes because, unlike the usage
	// ledger, nothing downstream aggregates over interrupts.
	InterruptDeleteAllByUser(ctx context.Context, userID, tenantID string) (int, error)

	// InterruptCountPendingByRun returns the count of status=pending
	// interrupts for the given run_id. Drives max_pending enforcement
	// at the tool layer (the count check is a single round trip; the
	// subsequent InterruptCreate is a separate transaction — operators
	// SHOULD treat max_pending as advisory, not a hard concurrency
	// guard. See rfcs/interruption-tool.md §6).
	InterruptCountPendingByRun(ctx context.Context, runID string) (int, error)

	// InterruptSweepExpired marks every status=pending interrupt
	// whose expires_at < now as timed_out. Returns the count
	// transitioned. Safe to run from a periodic goroutine;
	// idempotent under concurrent sweepers (single atomic UPDATE).
	InterruptSweepExpired(ctx context.Context) (int, error)
}

// ChannelDefStore persists runtime-declared channels.
type ChannelDefStore interface {
	// ---- v0.11.5 runtime channel CRUD ----
	//
	// Runtime-declared channels live in the `channels` table; yaml-
	// declared channels stay in cfg.Channels (in-memory only). The
	// HTTP admin layer merges both at read time with a `source`
	// discriminator (mirrors v0.10.4's static-vs-dynamic posture
	// for agents/skills/mcp-servers). Mutations on yaml-declared
	// channel names are refused at the handler boundary BEFORE
	// reaching the store — so these methods only ever see runtime
	// names.

	// ChannelsList returns every runtime-declared channel. yaml-
	// declared channels are NOT returned; the merge with cfg.Channels
	// happens in the HTTP handler.
	ChannelsList(ctx context.Context) ([]ChannelRow, error)

	// ChannelGet returns one runtime-declared channel by name. Returns
	// *ErrNotFound{Kind:"channel"} when the name isn't in the runtime
	// table (yaml-declared channels are NOT here — the caller checks
	// cfg.Channels first). A point lookup so the hot publish/subscribe/
	// peek/ack declared-check doesn't scan the whole table per op, and
	// so a real store fault surfaces as an error instead of an empty
	// list that masquerades as "not declared" (exp7 I5).
	ChannelGet(ctx context.Context, tenantID, name string) (ChannelRow, error)

	// ChannelsCreate inserts a new runtime channel. Returns
	// *ErrConflict{Kind:"channel"} when a runtime row with the
	// same name already exists. yaml-name collisions are caught
	// upstream at the handler boundary.
	ChannelsCreate(ctx context.Context, row ChannelRow) error

	// ChannelsUpdate patches mutable fields on a runtime channel
	// (description, default_ttl, max_messages, semantic). Returns
	// ErrNotFound when the name isn't in the runtime table.
	ChannelsUpdate(ctx context.Context, tenantID, name string, patch ChannelPatch) error

	// ChannelsDelete removes a runtime channel + cascades deletion
	// of its persisted messages + cursors. Returns ErrNotFound when
	// the name isn't in the runtime table.
	ChannelsDelete(ctx context.Context, tenantID, name string) error
}

// ChannelRow is one runtime-declared channel persisted in the store.
// Mirrors the in-memory config.Channel struct field-for-field plus a
// CreatedAt timestamp for operator-visible audit. The `Source` field
// is set by the handler layer to "runtime" before returning to the
// caller; yaml-declared channels carry source="yaml" populated from
// cfg.Channels at merge time.
type ChannelRow struct {
	Name        string
	TenantID    string // RFC L/N owning tenant; "" = shared/legacy
	Description string
	Scope       string
	Semantic    string
	DefaultTTL  int
	MaxMessages int
	Publisher   string
	Period      string
	// Hold makes the channel a breakpoint: a publish is stored but never
	// delivered or notified until a release. See ChannelHeldVisibleAt.
	Hold bool
	// Hooks is the channel's hooks, as JSON ({"channel_publish": [...]});
	// nil for none. Kept as JSON so the store does not depend on the hooks
	// package; the server validates it before it is written.
	Hooks json.RawMessage
	// Webhooks are the outbound webhooks each message is delivered to (RFC
	// HX §5A), as JSON ([{"name": ..., "params": {...}}]); nil for none.
	// JSON for the same reason as Hooks: the server validates it (shape, and
	// that each name resolves in this tenant) before it is written.
	Webhooks  json.RawMessage
	CreatedAt time.Time
}

// NoChannelWebhooks reports whether a channel's stored webhooks are none:
// absent, JSON null, or an empty array.
func NoChannelWebhooks(w json.RawMessage) bool {
	t := bytes.TrimSpace(w)
	return len(t) == 0 || bytes.Equal(t, []byte("null")) || bytes.Equal(t, []byte("[]"))
}

// NoChannelHooks reports whether a channel's stored hooks are none: absent,
// JSON null, or an object with no entries.
func NoChannelHooks(h json.RawMessage) bool {
	t := bytes.TrimSpace(h)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return true
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(t, &m) != nil {
		return false
	}
	for _, v := range m {
		var list []json.RawMessage
		if json.Unmarshal(v, &list) != nil || len(list) > 0 {
			return false
		}
	}
	return true
}

// ChannelPatch carries the subset of fields ChannelsUpdate can
// modify. Pointer fields so nil = "leave unchanged"; non-nil = set
// to the dereferenced value (including the zero value, e.g. setting
// MaxMessages back to 0).
type ChannelPatch struct {
	Description *string
	DefaultTTL  *int
	MaxMessages *int
	Semantic    *string
	Hold        *bool
	// Hooks replaces the channel's hooks; an empty value clears them.
	Hooks *json.RawMessage
	// Webhooks replaces the channel's webhooks; an empty value clears them.
	Webhooks *json.RawMessage
}

// MemoryScope is the addressing axis for a Memory or Channel row.
// v0.8.0 shipped `agent` + `user`; v0.8.4 added `global` for the
// Channel tool's cross-tenant fan-out shape. The type is
// forward-compatible for adding `session` / `tenant` later — a new
// scope value is a yaml + adapter allowlist update, not a
// wire-protocol change.
type MemoryScope string

const (
	// MemoryScopeAgent — keyed by yaml agent name. Cross-run state for
	// one agent type (counters, summaries, learned facts).
	MemoryScopeAgent MemoryScope = "agent"
	// MemoryScopeUser — keyed by user_id. Per-end-user state shared
	// across every agent that's allowed to read the `user` scope.
	MemoryScopeUser MemoryScope = "user"
	// MemoryScopeGlobal — scope_id = "". Channel tool only — Memory does
	// not expose this scope (no per-agent memory_scopes value validates
	// it). A global channel is shared by every agent and user of a
	// tenant, and split between tenants over a shared operator layer
	// (see ChannelReadTenants): the operator fans out to every tenant, a
	// tenant only to itself.
	MemoryScopeGlobal MemoryScope = "global"
	// MemoryScopeTenant — one keyspace per TENANT, shared by every user
	// and agent inside it (scope_id = ""; the tenant_id column already
	// carries the identity, exactly as for global).
	//
	// Distinct from global in the axis it shares along: a global channel
	// also reaches every tenant through its operator layer, this never
	// leaves the tenant. A row here is (tenant_id='t1', scope='tenant',
	// scope_id=''), which cannot collide with a global row
	// (scope='global') under the (tenant_id, scope, scope_id, key)
	// primary key.
	//
	// It is SHARED-WRITE, which is the poisoning surface: anything an
	// agent stores here is read by every other agent and user in the
	// tenant. It is therefore default-deny and reachable only when the
	// operator lists `tenant` in an agent's memory_scopes — the same
	// per-agent allowlist that gates the other scopes, deliberately not a
	// second mechanism.
	//
	// No DDL was needed to add it: `scope` is a plain text column with no
	// CHECK constraint, and the tenant axis arrived with migration 0059.
	MemoryScopeTenant MemoryScope = "tenant"
)

// A global channel is split by tenant over a shared operator layer. Each
// tenant's writes land in its own keyspace (tenant_id = the writer's tenant);
// the operator's — heartbeats, an operator's schedules and webhooks, an
// admin's publish, all written as tenant "" — land in the shared one. A
// tenant reads its own keyspace merged with the operator's, never another
// tenant's: what one tenant publishes to a global channel cannot reach, or be
// mistaken for, what another reads, and the operator still reaches every
// tenant. Every other scope is the caller's tenant alone.
//
// Writes are keyed by the writer's tenant as given. Reads go through
// ChannelReadTenants; the (visible_at, id) cursor orders both keyspaces as
// one stream. A subscriber's cursor lives in its own tenant; the shared
// cursor every tenant used before the split is read as a fallback. The
// fallback is the operator layer's position only: a tenant that has never
// acked reads its own layer from the start, and its ack is checked against its
// own cursor alone.

// ChannelOperatorTenant is the global channels' shared operator layer.
const ChannelOperatorTenant = ""

// ChannelSharedSubscriber is the cursor every reader of a channel's scope
// identity shares: the one Subscribe, Await and Ack have always used, and
// the only one there was before RFC HL.
const ChannelSharedSubscriber = ""

// ChannelCursorKey names one subscriber's committed cursor on a channel
// (RFC HL §1.1). Subscriber is ChannelSharedSubscriber for the shared one;
// a run listening to the channel reads under ChannelRunSubscriber, so it
// takes no message from the agent's other readers, nor they from it.
type ChannelCursorKey struct {
	TenantID   string
	Channel    string
	Scope      MemoryScope
	ScopeID    string
	Subscriber string
}

// ChannelRunSubscriber is the subscriber a run listening to a channel reads
// under.
func ChannelRunSubscriber(runID string) string { return "run:" + runID }

// ErrChannelSharedSubscriber refuses an operation meant for one named
// subscriber when it is given the shared one.
var ErrChannelSharedSubscriber = errors.New("store: the shared channel subscriber cannot be named here")

// ChannelReadTenants returns the two keyspaces a channel read by tenantID
// covers — the same one twice when there is only one — so a query can bind
// `tenant_id IN (?, ?)` whatever the scope.
func ChannelReadTenants(tenantID string, scope MemoryScope) (string, string) {
	if scope == MemoryScopeGlobal {
		return tenantID, ChannelOperatorTenant
	}
	return tenantID, tenantID
}

// ChannelCursorFallback reports whether a subscriber with no cursor of its
// own falls back to the operator layer's: a tenant's cursor on a global
// channel, which lived in the shared keyspace before the split.
func ChannelCursorFallback(tenantID string, scope MemoryScope) bool {
	return scope == MemoryScopeGlobal && tenantID != ChannelOperatorTenant
}

// MemoryEmbedKeysMax caps MemoryEmbedSearchKeys. It bounds a window a caller
// counts over, not a page anyone reads: 500 keys is one short indexed query
// either way, and the Document tool's facet_window takes it as its maximum.
const MemoryEmbedKeysMax = 500

// MemoryKeyWindow is MemoryEmbedSearchKeys's answer: the keys, closest first,
// and whether the ranking was exact.
type MemoryKeyWindow struct {
	Keys []string
	// Exact reports an exhaustive ranking: every row the filter admits was
	// compared, so fewer keys than the limit means no further row matches. False
	// when an approximate index (an operator's HNSW or IVFFlat) served the query:
	// such an index hands the filter a bounded candidate list, and rows the filter
	// then drops are not replaced, so a short window proves nothing.
	Exact bool
}

// MemorySearchFilter narrows which memory rows a vector or full-text search may
// return. It replaces the bare keyPrefix argument both search methods used to take
// (RFC BW).
//
// A STRUCT, NOT MORE POSITIONAL ARGUMENTS: the parameter list was already six long,
// and RFC BW phase 2 adds provenance dimensions (facts vs notes) to the same seam. One
// struct is also one thing to thread through both backends, the refusal stubs, and the
// contract test.
//
// WHY THE FILTER IS IN THE QUERY RATHER THAN APPLIED AFTERWARDS. The in-process
// backend caps its candidate pool at 51 rows. On a scope holding ~2,900 document
// chunks and ~42 facts — the measured reference deployment — a 51-row pool drawn
// before filtering may contain almost no facts, so a caller asking for ten would get
// two. The LIMIT has to apply AFTER the predicate, which only SQL can do.
type MemorySearchFilter struct {
	// KeyPrefix keeps the previous argument's exact semantics: "" matches every key.
	KeyPrefix string

	// ExcludeKeyPrefix drops rows whose key starts with it. This is how "search my
	// memory, not the documents that happen to share its keyspace" is expressed —
	// Document chunk bodies live at DocumentChunkKeyPrefix in the same
	// (tenant, scope, scope_id) partition, so before this they were indistinguishable
	// from an agent's own facts once RFC BU embedded them.
	//
	// Composes with KeyPrefix as an AND. Both being set is unusual but well-defined.
	ExcludeKeyPrefix string

	// Provenance splits an agent's own memory into consolidated FACTS and plain
	// NOTES (RFC BW phase 2). Zero value constrains nothing, so every existing
	// caller is unaffected.
	Provenance MemoryProvenanceConstraint

	// ExcludeTracePrefix drops indexed conversation turns.
	//
	// A SEPARATE FIELD rather than a second use of ExcludeKeyPrefix, because the two
	// exclusions have to hold AT ONCE: "my notes" is neither prose nor raw turns, and
	// one string cannot say that. It is set on every selector that does not ASK for
	// traces, including the empty one — see the Filter comment on why the default has
	// to exclude rather than include.
	ExcludeTracePrefix string

	// ExcludeUnitPrefix drops Document derived search units (RFC DM Design C). A
	// unit is an index row that stands for its chunk: it never reaches a caller as
	// itself, so every selector that is not a document search — notes, facts,
	// traces — must not see one, and an agent that opted out of units must not
	// either. A SEPARATE FIELD for the reason ExcludeTracePrefix is: it has to hold
	// at the same time as the others.
	ExcludeUnitPrefix string

	// ExcludeDocumentPrefix drops rows that are chunk bodies WITHOUT fact
	// provenance (IsFactOrigin false: no origin, or an import's) — which is
	// exactly the document class, and nothing else.
	//
	// It exists because ExcludeKeyPrefix stopped being able to express "not prose".
	// That worked only while the chunk namespace held nothing but prose; a fact
	// homed in a chunk lives at the same prefix, so excluding the namespace now
	// excludes the facts too. The two fields are therefore not variants of one
	// idea: ExcludeKeyPrefix drops a NAMESPACE, this drops a CLASS.
	//
	// Kept as a prefix rather than a bool because the store owns no knowledge of
	// what the document namespace is called — the caller supplies it, as it already
	// does for the other two prefix fields.
	ExcludeDocumentPrefix string

	// ObservedFrom / ObservedTo bound the row's observed time (RFC CL). Zero on
	// either side is an open bound; both zero constrains nothing. The bounds are
	// ALREADY WIDENED by the caller's slack — the store applies what it is given and
	// owns no policy, so the window arithmetic lives in exactly one place.
	//
	// CONTRACT: the bounds constrain DATED rows only. A row with no observed time
	// PASSES a bounded query and is demoted by the ranker, unless RequireObserved
	// drops it. Every backend must implement it this way or `prefer` silently
	// becomes `require` on that backend — the single semantic this feature turns on.
	ObservedFrom time.Time
	ObservedTo   time.Time

	// RequireObserved drops rows with no observed time. It expresses ONLY the
	// `require` mode: `prefer` needs undated rows to come back so the ranker can
	// demote rather than discard them, and a store cannot rank.
	//
	// Dangerous on purpose and never the default. A tight window plus this flag is
	// how a scope that holds the answer returns nothing: measured on LoCoMo, an
	// exact-day window contains the ground-truth evidence in 1 case out of 8, because
	// people recount events AFTER they happen (median lag +1 day, up to +10).
	RequireObserved bool

	// AsOf selects rows whose VALIDITY INTERVAL contains this instant — valid_at <=
	// AsOf < invalid_at, with a NULL invalid_at meaning still true (RFC CL phase 2).
	// Zero constrains nothing.
	//
	// Distinct from the ObservedFrom/To window above and composable with it: one asks
	// when a thing was SAID, the other when it was TRUE, and a caller may reasonably
	// want both ("what did we know in November about October").
	AsOf time.Time

	// RequireValid drops rows with no validity interval, exactly as RequireObserved
	// does for observed time, and carries exactly the same warning: on a corpus where
	// nothing has been dated it returns nothing at all.
	RequireValid bool

	// IDs restricts to rows whose ID SEGMENT is in the set. The id segment is the
	// text after KeyPrefix up to the next ':' or the end of the key — so in the
	// chunk namespace `doc.chunk:<id>` it is the chunk id, and in the unit
	// namespace `doc.unit:<id>:<kind>:<n>` it is the same chunk id. One list
	// therefore restricts a chunk and every one of its derived search units alike,
	// without the store knowing what either namespace is.
	//
	// Meaningful only with KeyPrefix set; with an empty KeyPrefix the segment is
	// the key's first ':'-separated part. Empty constrains nothing — a caller
	// whose allow set is empty must not search at all, because an empty list here
	// means "everything", not "nothing".
	//
	// Applied in the query, before the LIMIT, for the reason the type comment
	// gives: a post-filter on a 51-row pool cannot fill a page from a small corpus
	// inside a large scope. Postgres only; sqlite has no vector or full-text leg
	// to apply it to (its MemoryEmbedSearch refuses and its MemoryFullTextSearch
	// returns nothing), so it ignores both id fields.
	IDs []string
	// ExcludeIDs drops rows whose id segment is in the set. Same shape as IDs;
	// composes with it as AND. Empty constrains nothing.
	ExcludeIDs []string
	// IDsPrefixes confines IDs / ExcludeIDs to the DOCUMENT CLASS of these
	// namespaces: a row is held to the lists only when its key begins with one of
	// them AND it carries no fact provenance (IsFactOrigin), and its id segment is then the text after
	// THAT prefix. Every other row — a note, a fact (provenance; a fact homed in a
	// chunk shares the chunk prefix, as ExcludeDocumentPrefix explains), a row in
	// any other namespace — passes the lists untouched.
	//
	// It exists for a search that spans more than documents: a Memory search with
	// no selector returns facts and notes beside chunk bodies and their derived
	// units, and a document filter on it must narrow the documents without
	// dropping everything else for not being a chunk id. Two prefixes rather than
	// one because such a search reaches chunks AND units in its main legs.
	//
	// Empty: the lists apply to every row, segment after KeyPrefix (the
	// single-namespace search, e.g. Document op=search). Meaningless without IDs
	// or ExcludeIDs. Postgres only, like the lists themselves.
	IDsPrefixes []string
}

// MemoryProvenanceConstraint selects rows by whether they carry provenance.
//
// The discriminator is `origin`, NOT `class` (RFC BW §9 Q1). Both are provenance
// columns, but origin is stamped by the server from the writer's identity while class
// is model-supplied on `op=set` — so keying "is this a consolidated fact" off class
// would let an agent promote its own note to a fact by labelling it. class remains
// useful as a filter dimension; it is not the class boundary.
type MemoryProvenanceConstraint uint8

const (
	// ProvenanceAny is the zero value: no constraint.
	ProvenanceAny MemoryProvenanceConstraint = iota
	// ProvenanceRequired matches rows whose origin makes them a fact
	// (IsFactOrigin) — distilled by a known writer (the consolidator).
	ProvenanceRequired
	// ProvenanceAbsent matches every other row: no origin (written directly by an
	// agent) or OriginImport (an imported document's text).
	ProvenanceAbsent
)

// OriginImport is the origin stamped on the body rows of an imported document: a
// file or an email turned into a Document. It names its writer like any origin,
// but what it labels is document text, not a distilled fact.
const OriginImport = "import"

// IsFactOrigin reports whether a row's origin makes it a FACT: a known writer
// distilled it. The one rule every fact/prose split shares — ClassifyMemoryRow,
// the provenance constraints both backends render, the memory backend's source
// filters — so the label and the filter cannot disagree.
//
// An empty origin is an agent's own note or authored prose. OriginImport is not
// empty, but the rows it labels are document text someone imported: a fact only
// ever comes from distillation, so an import's label can lower trust (keep text
// out of fact recall) and never raise it.
func IsFactOrigin(origin string) bool {
	o := strings.TrimSpace(origin)
	return o != "" && o != OriginImport
}

// MemoryRowClass labels what kind of remembered thing a row is, so a caller can tell
// "the user told me this" from "this is written down in a document" (RFC BW §4b).
type MemoryRowClass string

const (
	MemoryRowFact     MemoryRowClass = "fact"
	MemoryRowNote     MemoryRowClass = "note"
	MemoryRowDocument MemoryRowClass = "document"
	// MemoryRowTrace is a raw conversation turn, indexed so the evidence a fact was
	// distilled FROM is findable and not only the fact.
	MemoryRowTrace MemoryRowClass = "trace"
)

// TraceTurnKeyPrefix namespaces an indexed conversation turn:
// `trace.turn:<session_id>:<seq>`.
//
// SPELLED HERE, unlike the document prefix, which is passed in because that
// namespace belongs to the Document tool. This one is storage's own: the class
// decides whether a row is returned by an unfiltered search and whether erasure must
// reach it, so the classifier must not depend on a caller remembering to say which
// namespace means "raw turn". A class that can be mislabelled by an omission is a
// class that leaks.
const TraceTurnKeyPrefix = "trace.turn:"

// ClassifyMemoryRow derives a row's class. ONE definition, because the filter that
// selects a class and the label that reports it must agree — a search that returned
// rows labelled `note` when the caller asked for `facts` would make the label a lie
// rather than a refinement.
//
// documentKeyPrefix is passed rather than hardcoded: the namespace belongs to the
// Document tool, and storage should not know its spelling.
func ClassifyMemoryRow(key, origin, documentKeyPrefix string) MemoryRowClass {
	// PROVENANCE IS TESTED FIRST, and the order is the whole fix. The key prefix
	// says "this row is a chunk body"; it does not say what KIND of thing the chunk
	// is. Facts and document prose are both chunk bodies, so a prefix-first test
	// classified every fact that had a chunk as a document — which is why
	// `sources=documents` returned facts.
	//
	// origin is the right discriminator because it is server-stamped and
	// unforgeable: it is deliberately absent from the `Memory set` input schema
	// precisely because it names the writer. A distilled fact carries one; prose an
	// author typed does not.
	// TRACES ARE TESTED BEFORE PROVENANCE, which inverts the rule below for one
	// namespace only. The origin-first order exists because a chunk body can be
	// either a fact or prose and only provenance tells them apart. A trace is neither
	// — it is the raw material both were derived from — so no provenance a writer
	// could stamp should ever be able to relabel it as a fact and pull it into an
	// unfiltered search. The prefix is server-written and refused from the tool
	// surface, so it means what it says.
	if strings.HasPrefix(key, TraceTurnKeyPrefix) {
		return MemoryRowTrace
	}
	if IsFactOrigin(origin) {
		return MemoryRowFact
	}
	if documentKeyPrefix != "" && strings.HasPrefix(key, documentKeyPrefix) {
		return MemoryRowDocument
	}
	return MemoryRowNote
}

// IsZero reports whether the filter constrains nothing — the signal that a backend
// may take a query path with no predicate at all.
//
// EVERY predicate-bearing field has to be listed here, because of what the sentence
// above licenses: a backend that trusts this drops the predicates it does not see.
// It previously tested only the two prefix fields, so a provenance-constrained
// filter reported "constrains nothing" — latent, since no backend consumes it yet,
// but the contract invites exactly the path that would have silently returned notes
// alongside facts.
//
// The observed-time and as-of bounds are deliberately included on the same
// reasoning; they are predicates like any other.
func (f MemorySearchFilter) IsZero() bool {
	return f.KeyPrefix == "" && f.ExcludeKeyPrefix == "" && f.ExcludeDocumentPrefix == "" &&
		f.ExcludeTracePrefix == "" && f.ExcludeUnitPrefix == "" &&
		f.Provenance == ProvenanceAny &&
		f.ObservedFrom.IsZero() && f.ObservedTo.IsZero() && !f.RequireObserved &&
		f.AsOf.IsZero() && !f.RequireValid &&
		len(f.IDs) == 0 && len(f.ExcludeIDs) == 0 && len(f.IDsPrefixes) == 0
}

// MemoryEntry is one row in the memory table. ExpiresAt is zero when
// the row has no expiry. CreatedAt and UpdatedAt are the row's
// lifecycle timestamps; UpdatedAt advances on overwrite or
// MemoryIncrement.
type MemoryEntry struct {
	Key       string          `json:"key"`
	Value     json.RawMessage `json:"value"`
	ExpiresAt time.Time       `json:"expires_at,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`

	// ObservedAt is when the remembered thing was SAID or written (RFC CL) — a
	// different time from CreatedAt, which is when loomcycle stored the row and on a
	// bulk import is one clustered instant for the whole corpus.
	//
	// ZERO MEANS UNDATED, and undated is the honest state for most rows: it is
	// caller-supplied and never inferred. Deriving it from CreatedAt, or parsing a
	// date out of the value text, would produce a WRONG observed time, and a wrong one
	// is worse than none — it silently filters the right row out of a window it
	// belongs in, which is the failure the column exists to remove.
	ObservedAt time.Time `json:"observed_at,omitempty"`

	// ValidAt / InvalidAt are when the described thing was TRUE IN THE WORLD (RFC CL
	// phase 2), a third time distinct from both of the above. "Yesterday I met
	// artists in Boston", said on 4 October, is OBSERVED on the 4th and VALID on the
	// 3rd — and the 3rd is what a question about it asks.
	//
	// Half-open [ValidAt, InvalidAt): a zero InvalidAt means STILL TRUE, matching the
	// bi-temporal entity tier so both planes answer "what was true then" identically
	// rather than off by one row.
	ValidAt   time.Time `json:"valid_at,omitempty"`
	InvalidAt time.Time `json:"invalid_at,omitempty"`
	// AccessCount / LastAccessedAt are the RETRIEVAL counters (RFC BL hybrid
	// retrieval): access_count feeds the ranker's frequency term. They are
	// advisory and per-replica, so a listing is not their authority — they are
	// exposed here because a migration that MOVES a row has to carry them, and a
	// counter that cannot be read cannot be carried. Zero means "never accessed",
	// which is a real value and not an absence.
	AccessCount    int64     `json:"access_count,omitempty"`
	LastAccessedAt time.Time `json:"last_accessed_at,omitempty"`
}

// MemoryTimes carries the caller-supplied times on a memory write.
//
// A struct rather than three more parameters: the write already took eight, and an
// eleven-argument function is where positional mistakes start. Every field's zero
// value writes NULL, so a caller who sets none is byte-identical to a plain set.
type MemoryTimes struct {
	ObservedAt time.Time
	ValidAt    time.Time
	InvalidAt  time.Time
}

// IsZero reports that no time was supplied — the plain-write path.
func (t MemoryTimes) IsZero() bool {
	return t.ObservedAt.IsZero() && t.ValidAt.IsZero() && t.InvalidAt.IsZero()
}

// MemoryProvenanceRow is one memory row located by the chat it was derived from.
// It carries the coordinate rather than the value: the caller is deciding what to
// erase or report, not reading content, and a report that echoed the values would
// reproduce the very data it exists to account for.
type MemoryProvenanceRow struct {
	TenantID string      `json:"tenant_id"`
	Scope    MemoryScope `json:"scope"`
	ScopeID  string      `json:"scope_id"`
	Key      string      `json:"key"`
	// SourceSessionID is which of the requested chats this row came from.
	SourceSessionID string `json:"source_session_id"`
}

// MemoryScopeIDSummary is one row of MemoryListScopeIDs' output.
// KeyCount is the live key count (expired rows excluded). Bytes is
// the sum of key+value bytes — gives operators a quick "how full is
// this scope" view in the UI.
type MemoryScopeIDSummary struct {
	ScopeID   string    `json:"scope_id"`
	KeyCount  int       `json:"key_count"`
	Bytes     int       `json:"bytes"`
	UpdatedAt time.Time `json:"updated_at"`
}

// MemoryOrphanGroup counts legacy-tenant rows for one (scope, scope_id). The
// grouping is what lets an operator tell a single-tenant deployment (all
// orphans under one scope_id, safe to move wholesale) from a multi-tenant one
// (several scope_ids that may belong to different tenants, needing narrowing) —
// the "" partition records no owner, so the store cannot decide this alone.
type MemoryOrphanGroup struct {
	Scope      MemoryScope `json:"scope"`
	ScopeID    string      `json:"scope_id"`
	Rows       int         `json:"rows"`
	Collisions int         `json:"collisions"`
}

// MemoryOrphanReport summarizes rows stranded at the legacy "" tenant, for both
// the read-only scan and the applied repair.
// TenantDocumentKeyspaceReport is what MigrateTenantDocumentRows did. The
// samples are capped at TenantDocumentReportSampleCap; the counts are not.
type TenantDocumentKeyspaceReport struct {
	// Moved counts memory rows moved to scope_id "" (their embeddings move with
	// them).
	Moved int `json:"moved"`
	// Conflicts counts old-keyspace rows whose destination already existed.
	Conflicts      int                         `json:"conflicts"`
	ConflictSample []TenantDocumentRowConflict `json:"conflict_sample,omitempty"`
	// Strays counts tenant document rows at a scope_id that is neither "" nor
	// the old SQL Memory scope id. They are left in place.
	Strays      int                    `json:"strays"`
	StraySample []TenantDocumentRowRef `json:"stray_sample,omitempty"`
}

// TenantDocumentReportSampleCap bounds each sample list of a
// TenantDocumentKeyspaceReport.
const TenantDocumentReportSampleCap = 20

// TenantDocumentRowRef names one memory row.
type TenantDocumentRowRef struct {
	TenantID string `json:"tenant_id"`
	ScopeID  string `json:"scope_id"`
	Key      string `json:"key"`
}

// TenantDocumentRowConflict is one key present at both the old scope id and
// "". KeptOld reports which survived: true = the old-keyspace row was newer (and
// not a blank chunk body) and replaced the destination, false = the destination
// was kept.
type TenantDocumentRowConflict struct {
	TenantID string `json:"tenant_id"`
	Key      string `json:"key"`
	KeptOld  bool   `json:"kept_old"`
}

type MemoryOrphanReport struct {
	// Orphaned counts movable non-global rows at "" (collisions included).
	Orphaned int `json:"orphaned"`
	// Collisions counts orphans whose (scope, scope_id, key) already exists at
	// the target tenant. These are never moved — see MemoryOrphanRepair.
	Collisions int `json:"collisions"`
	// SkippedGlobal counts scope="global" rows, which belong at "" by design.
	SkippedGlobal int                 `json:"skipped_global"`
	Groups        []MemoryOrphanGroup `json:"groups,omitempty"`
	// Applied is false for a scan, true for a repair that committed.
	Applied bool `json:"applied"`
	// Moved is the rows actually re-stamped (Orphaned minus Collisions, minus
	// anything excluded by a scopeIDs filter).
	Moved int `json:"moved"`
}

// MemoryEmbedding is the vector + metadata stored alongside a memory
// row. The wire format for Vector is float32 little-endian on the
// SQLite side; pgvector accepts its native `[1.0,2.0,...]` text
// representation. Provider + Model + Dimension are stored explicitly
// so dimension-mismatch checks at search time are O(1) — we don't
// need to inspect the vector itself to know its shape.
//
// CreatedAt is the embedding's own write time, independent of the
// base memory row's created_at / updated_at. A row that's been
// re-embedded twice has memory.updated_at < embedding.created_at.
type MemoryEmbedding struct {
	Provider  string    `json:"provider"`
	Model     string    `json:"model"`
	Dimension int       `json:"dimension"`
	Vector    []float32 `json:"-"` // not JSON-serialised here; snapshot uses its own base64 path
	EmbedText string    `json:"embed_text"`
	CreatedAt time.Time `json:"created_at"`
}

// MemoryEmbedRow is one stored vector as MemoryEmbedListVectors returns it.
// CreatedAt is the embedding's own write time: a consumer that derived something
// from the vector compares it to tell a re-embedded row from an unchanged one.
type MemoryEmbedRow struct {
	Key       string
	Provider  string
	Model     string
	Dimension int
	Vector    []float32
	CreatedAt time.Time
}

// MemorySearchEntry is one result row of MemoryEmbedSearch. It
// embeds the base memory entry plus the similarity score and the
// (provider, model) that produced the stored embedding — the latter
// lets a caller spot rows embedded under an older model without a
// separate query.
//
// Score is cosine similarity in [0, 1] (higher = closer). Backends
// convert from their native distance function before returning.
//
// Vector is the entry's stored embedding, populated by MemoryEmbedSearch
// for client-side search-time dedup (RFC I MR-5 / Decision 2). It is
// json:"-" — never serialized to the agent, exactly like
// MemoryEmbedding.Vector; it exists only so the dedup pass can compute
// pairwise cosine distances without a second round-trip. It is EMPTY when
// the backend can't supply it (e.g. a remote REST backend, which embeds +
// scores server-side and returns no vectors); dedup then degrades to a
// no-op for that entry (an empty-Vector entry is never treated as a
// duplicate, so it is kept).
type MemorySearchEntry struct {
	MemoryEntry
	Score        float64 `json:"score"`
	EmbeddedWith struct {
		Provider string `json:"provider"`
		Model    string `json:"model"`
	} `json:"embedded_with"`
	Vector []float32 `json:"-"`
	// SemanticScore is the semantic signal the hybrid ranker scales
	// (SemanticWeight · SemanticScore) — SEPARATE from Score so ranking never
	// clobbers the raw-cosine Score the tool renders (RFC BL). For pure-vector
	// retrieval it equals the cosine; after RRF fusion it is the fused RRF
	// value (see memory.FuseRRF), while Score stays the raw vector-leg cosine.
	// Producers (the fusion step, the pure-vector fast path, a remote backend)
	// set it explicitly; json:"-": it feeds ranking, not the agent-facing row.
	SemanticScore float64 `json:"-"`
	// Origin is the base row's provenance writer (RFC BL), carried so a result can be
	// CLASSIFIED as a consolidated fact rather than an agent note. json:"-": callers
	// render the derived `kind`, not the raw column, so the taxonomy stays one thing.
	Origin string `json:"-"`
	// AccessCount is the base row's access_count (RFC BL). Populated by the
	// search legs so the hybrid ranker's frequency_weight term can reward
	// frequently-recalled entries. Zero when the backend doesn't track it
	// (e.g. a remote REST backend), which makes the frequency term a no-op
	// for that entry. json:"-": it feeds ranking, not the agent-facing row.
	AccessCount int64 `json:"-"`
}

// MemoryAccessBump is one row's pending access delta for
// Store.MemoryBumpAccessBatch (RFC BL hybrid retrieval, OQ #4). The
// in-process backend accumulates these per replica on a search hit and a
// flusher applies them in batches, so the hot search path never blocks on
// the access-count write. CountDelta is added to the row's access_count;
// LastAccess is max-merged into last_accessed_at.
type MemoryAccessBump struct {
	TenantID   string
	Scope      MemoryScope
	ScopeID    string
	Key        string
	CountDelta int64
	LastAccess time.Time
}

// MemoryProvenance is the RFC BL "where did this fact come from" record carried
// on a base-memory row. Every field is descriptive metadata — none of it is
// consulted for authorization, path construction, or routing, so a
// model-relayed SourceSessionID / SourceRunID cannot widen anything; the
// tenant/scope/scope_id that actually confine the row stay server-resolved.
//
//   - Origin is WHO wrote it ("consolidator" for a background consolidation
//     pass). Server-stamped at the tool boundary, never model-supplied, so it
//     stays a trustworthy filter for "facts a machine distilled".
//   - Class is a short label for the KIND of fact (e.g. preference, decision).
//   - SourceSessionID / SourceRunID name the chat/run the fact was distilled
//     from — the audit trail back to the transcript.
type MemoryProvenance struct {
	Origin          string `json:"origin,omitempty"`
	Class           string `json:"class,omitempty"`
	SourceSessionID string `json:"source_session_id,omitempty"`
	SourceRunID     string `json:"source_run_id,omitempty"`
}

// IsZero reports whether no provenance field is set — the signal to take the
// plain MemorySet path.
func (p MemoryProvenance) IsZero() bool {
	return p.Origin == "" && p.Class == "" && p.SourceSessionID == "" && p.SourceRunID == ""
}

// MemoryPendingRow is one durable consolidation-queue record (RFC BL P2). An
// Add enqueues the raw messages + metadata to consolidate; the consolidator
// drains oldest-first and acks after folding them into consolidated memory.
// DrainedAt is the zero time until MemoryPendingAck stamps it (soft-drain — the
// row is never re-drained; MemoryPendingPruneDrained deletes it once it has been
// drained longer than LOOMCYCLE_MEMORY_PENDING_DRAINED_TTL_MS). Payload is
// opaque to the store (JSONB on Postgres, TEXT-encoded JSON on sqlite).
type MemoryPendingRow struct {
	ID       string
	TenantID string
	Scope    MemoryScope
	ScopeID  string
	Payload  json.RawMessage
	// Origin names WHAT enqueued this row, server-set at enqueue and never
	// derived from a tool argument (RFC BL P3). It is the only way a fact
	// consolidated from this row can record that it came from a compaction flush
	// rather than a scheduled transcript pass — origin on the `memory` table is
	// stamped from the WRITER's identity, which is `consolidator` either way.
	//
	// Empty on rows enqueued before the column existed; they are deliberately not
	// backfilled to a guess, matching how `memory.origin` treats legacy rows.
	Origin          string
	SourceSessionID string
	SourceRunID     string
	CreatedAt       time.Time
	DrainedAt       time.Time // zero = not yet drained
}

// MemoryPendingTarget is one (tenant, scope_id) with queued undrained work, as
// MemoryPendingTargetsAllTenants reports it. The tenant travels with the scope
// id because the same scope id in two tenants is two different targets.
type MemoryPendingTarget struct {
	TenantID string
	ScopeID  string
}

// Pending-queue origins. The taxonomy matches `memory.origin`; these are the two
// values a producer can be, and both are set by the server at enqueue.
const (
	// PendingOriginAgentExplicit — an agent called `Memory op=add infer=true`.
	PendingOriginAgentExplicit = "agent_explicit"
	// PendingOriginCompaction — a compaction banked the span it was about to
	// discard (RFC BL P3).
	PendingOriginCompaction = "compaction"
)

// MemoryCursorRow is the per-target consolidation watermark + lease (RFC BL
// P2). The composite watermark (WatermarkCompletedAt, WatermarkSessionID)
// records how far consolidation has progressed and advances monotonically; the
// lease (LeasedBy, LeaseExpiresAt) lets one replica own a target's
// consolidation at a time. A zero WatermarkCompletedAt means "never advanced";
// an empty LeasedBy (or a zero LeaseExpiresAt) means "unleased".
type MemoryCursorRow struct {
	TenantID             string
	Scope                MemoryScope
	ScopeID              string
	WatermarkCompletedAt time.Time // zero = never advanced
	WatermarkSessionID   string
	LeasedBy             string
	LeaseExpiresAt       time.Time // zero = unleased
	UpdatedAt            time.Time
}

// MemoryEmbedStats summarises the embedded rows under one scope.
// Drives the v0.9.0 admin endpoint `/v1/_memory/embed_stats`. The
// per-model row_count + dimension lets operators see at a glance
// when they have rows under multiple embedders (the dimension-
// mismatch + reembed migration cue).
type MemoryEmbedStats struct {
	Scope               MemoryScope             `json:"scope"`
	Models              []MemoryEmbedModelStats `json:"models"`
	TotalEmbeddingBytes int64                   `json:"total_embedding_bytes"`
}

// MemoryEmbedModelStats is one row inside MemoryEmbedStats.Models.
type MemoryEmbedModelStats struct {
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Dimension int    `json:"dimension"`
	RowCount  int    `json:"row_count"`
}

// ErrMemoryWrongType is returned by MemoryIncrement when the existing
// value at the target key is not a JSON number. Callers (the Memory
// tool) surface this as a typed tool-result error.
var ErrMemoryWrongType = &MemoryError{Code: "wrong_type", Msg: "memory: existing value is not a JSON number"}

// ErrMemoryQuotaExceeded is returned by MemorySet / MemoryIncrement
// when the write would push the (scope, scopeID) tuple past its
// configured byte cap. The caller should drop or replace existing
// keys; loomcycle does not auto-evict.
var ErrMemoryQuotaExceeded = &MemoryError{Code: "quota_exceeded", Msg: "memory: scope quota exceeded"}

// ErrMemoryValueTooLarge is returned when a single value exceeds the
// per-write byte cap (64 KB).
var ErrMemoryValueTooLarge = &MemoryError{Code: "value_too_large", Msg: "memory: value exceeds max bytes"}

// ErrVectorUnsupported is returned by every MemoryEmbed* method when
// the backend was built or configured without vector index support.
// v0.9.0: SQLite returns this for every Memory.search call;
// Postgres returns this when LOOMCYCLE_PGVECTOR_ENABLED is unset.
// The Memory tool layer surfaces this as a tool-result error so
// agents see a clear "vectors not configured" message rather than
// a runtime exception.
var ErrVectorUnsupported = &MemoryError{Code: "vector_unsupported", Msg: "memory: vector index not configured (set LOOMCYCLE_PGVECTOR_ENABLED=1 on Postgres; SQLite vector backend ships in v0.9.1)"}

// ErrDimensionMismatch is returned by MemoryEmbedSearch when the
// query vector's dimension doesn't match the stored rows' dimension.
// The error's Msg includes both dimensions so the operator can spot
// the model swap that caused it; the admin reembed endpoint is the
// migration path.
var ErrDimensionMismatch = &MemoryError{Code: "dimension_mismatch", Msg: "memory: query embedding dimension does not match stored rows — run /v1/_memory/reembed to migrate"}

// ErrEmbedderNotConfigured is returned by the Memory tool's `search`
// op + `set` with `embed: true` when no `memory.embedder:` block was
// provided in the operator yaml. The Store itself doesn't raise this
// error — the tool layer does, since the Store doesn't know about
// the embedder. Defined here for code-locality with the rest of the
// MemoryError set so callers can switch on a single error family.
var ErrEmbedderNotConfigured = &MemoryError{Code: "embedder_not_configured", Msg: "memory: no embedder configured — set memory.embedder in operator yaml"}

// ErrCapabilityUnsupported is returned by the Memory tool's `add` / `recall`
// ops when the agent's resolved memory backend does not implement the
// MemoryLayer capability. The default in-process backend DOES implement it
// (add enqueues for background consolidation; recall is hybrid search), so this
// is now reached only for a backend that genuinely isn't a layer — e.g. a
// key/value backend a caller wired without the layer methods. Mirrors the
// vector_unsupported fail-closed posture: the agent sees a clear message rather
// than a silent no-op. The Store doesn't raise this — the tool layer does,
// after probing the backend's Capabilities.
var ErrCapabilityUnsupported = &MemoryError{Code: "capability_unsupported", Msg: "memory: add/recall require a memory-layer-capable backend; the resolved memory backend does not implement it"}

// ErrEmbedderNotImplemented is returned by an embedder driver that
// is registered but not functionally implemented. v0.9.0–v0.10.1
// shipped this for the Anthropic stub; v0.10.2 made the Anthropic
// slot a working Voyage AI proxy so this error is now reserved for
// any future placeholder drivers. Tool-layer error, like
// ErrEmbedderNotConfigured.
var ErrEmbedderNotImplemented = &MemoryError{Code: "embedder_not_implemented", Msg: "memory: this embedder is not implemented in this build"}

// MemoryError is a typed error so the Memory tool can surface a
// stable error code to the agent. The Code is wire-stable; the Msg
// is human-readable and may evolve.
type MemoryError struct {
	Code string
	Msg  string
}

func (e *MemoryError) Error() string { return e.Msg }

// Is implements errors.Is comparison by Code so backend
// implementations that construct a NEW *MemoryError with the same
// Code (e.g. the postgres adapter formatting a dimension-mismatch
// message with the concrete dims) still match the package-level
// sentinel via `errors.Is(err, ErrDimensionMismatch)`. Without this,
// errors.Is would only match by pointer identity — the sentinel
// would never be reached and callers would silently fall through.
func (e *MemoryError) Is(target error) bool {
	var t *MemoryError
	if !errors.As(target, &t) {
		return false
	}
	return e.Code == t.Code
}

// ChannelMessage is one row in the channel_messages table. ID is a
// ULID assigned by the store at publish time (sortable by publish
// instant — gives "oldest first" reads for free). ExpiresAt is zero
// when the publisher passed no TTL AND the channel had no default;
// the read path filters expired rows regardless of whether the
// sweeper has run.
//
// v0.8.6 fields:
//   - VisibleAt — when this message becomes deliverable. Equals
//     PublishedAt for immediate publishes; set to deliver_at for
//     deferred publishes. Subscribe/peek read paths filter
//     `visible_at <= now()`. Delivery order = (VisibleAt, ID)
//     tuple, NOT pure ID order, so deferred messages don't get
//     silently skipped by subscribers that already progressed past
//     their publish-time ID.
//   - PublishedByUserID — audit column. Agent publishes set this
//     from the run's UserID; system publishes use the "_system"
//     sentinel; admin-endpoint publishes use the bearer's user.
type ChannelMessage struct {
	ID      string `json:"id"`
	Channel string `json:"channel"`
	// TenantID is the server-derived owning tenant (RFC L authority model
	// — never caller-supplied). "" = the shared/legacy tenant; omitempty
	// keeps single-tenant wire + snapshot bytes unchanged.
	TenantID          string          `json:"tenant_id,omitempty"`
	Scope             MemoryScope     `json:"scope"` // re-uses MemoryScope so operators don't track two enums
	ScopeID           string          `json:"scope_id"`
	Payload           json.RawMessage `json:"payload"`
	PublishedAt       time.Time       `json:"published_at"`
	ExpiresAt         time.Time       `json:"expires_at,omitempty"`
	VisibleAt         time.Time       `json:"visible_at,omitempty"`
	PublishedByUserID string          `json:"published_by_user_id,omitempty"`
	// Origin names what wrote the message when that matters to a reader of the
	// store: "starter_sink" marks a Starter's per-run result, which a channel
	// hook must not make disappear. "" for everything else.
	Origin string `json:"origin,omitempty"`
	// HookTenant is the tenant whose channel definition governs a message
	// awaiting hooks. It differs from TenantID for a global-scope message,
	// which is stored under the shared tenant whatever its channel's owner.
	HookTenant string `json:"hook_tenant,omitempty"`
	// RequestedVisibleAt keeps a publisher's deliver_at while the message
	// waits at the hook instant, so a release delivers it no earlier.
	RequestedVisibleAt time.Time `json:"requested_visible_at,omitempty"`
}

// ChannelMessageKey addresses one stored message. TenantID is the tenant the
// row is stored under (ChannelScopeTenant: "" for a global scope).
type ChannelMessageKey struct {
	TenantID string
	Channel  string
	Scope    MemoryScope
	ScopeID  string
	ID       string
}

// ChannelHookProgress is a hook chain's durable progress on one message. It is
// advisory: the message's visible_at is what says whether it still awaits a
// decision, and a lost progress row only means the chain runs again.
type ChannelHookProgress struct {
	RunID         string          // the run that owns an ask, if one was needed
	ChainPos      int             // index of the next hook to run
	Body          json.RawMessage // the body as earlier hooks left it; nil = the stored payload
	Journal       json.RawMessage // recorded asks and answers, replayed after a restart
	Attempts      int             // failed attempts of the current hook
	NextAttemptAt time.Time       // not claimable before this (a retry's backoff)
	LastError     string
}

// ChannelHookWork is a claimed message and its progress so far.
type ChannelHookWork struct {
	Message  ChannelMessage
	Progress ChannelHookProgress
	// Lease is the claim's lease token, stored as the message's lease owner.
	Lease string
}

// ChannelHookShare bounds what one claimer takes of one tenant's messages and
// of one channel's. The zero value sets no bound: a claim is then oldest
// first, whoever's.
type ChannelHookShare struct {
	// PerTenant is the most messages of one tenant (the message's own, not the
	// one whose definition carries the hooks) the claimer may hold at once,
	// those of Tenants included. 0: no bound, and Tenants is not read.
	PerTenant int
	// PerChannel is the same for one channel. 0: no bound.
	PerChannel int
	// Tenants and Channels are how many the claimer holds already.
	Tenants  map[string]int
	Channels map[ChannelHookChannel]int
}

// ChannelHookChannel is a channel as its hooks know it: its name in the
// tenant whose definition carries them. An operator's channel is one channel,
// whichever tenants' messages are on it.
type ChannelHookChannel struct {
	HookTenant string
	Channel    string
}

// NewChannelHookLease returns a lease token for one claim by owner: owner
// plus a random claim id. A lease names the claim, not the claimer, because
// one replica's claims all share its owner: when a lease lapses under a job
// that is still alive (renewals failing through a database failover, a
// frozen process) and the same replica claims the message again, the old job
// must fail every compare-and-set the new one passes. Otherwise it can drop
// the message the new job is asking a person about, and the person's answer
// then finds nothing to release.
func NewChannelHookLease(owner string) string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return owner + ":" + hex.EncodeToString(buf[:])
}

// ChannelStats is one row in the result of ChannelStats — the
// aggregate over channel_messages for a single channel name. Expired
// rows are excluded from MessageCount + the visible_at bounds so the
// admin listing reflects what subscribers would actually receive.
type ChannelStats struct {
	Channel         string    `json:"channel"`
	TenantID        string    `json:"tenant_id,omitempty"` // owning tenant; stats are aggregated per (tenant, channel)
	MessageCount    int64     `json:"message_count"`
	OldestVisibleAt time.Time `json:"oldest_visible_at,omitempty"`
	NewestVisibleAt time.Time `json:"newest_visible_at,omitempty"`
	// Held counts the messages held for a release, AwaitingHooks those
	// waiting for the channel's hooks. Both are in MessageCount; neither is
	// in the visible_at range, which spans only messages with a delivery
	// time (a reserved instant is a marker, not one).
	Held          int64 `json:"held,omitempty"`
	AwaitingHooks int64 `json:"awaiting_hooks,omitempty"`
}

// ErrChannelCursorRegression is returned by ChannelAck when a caller
// tries to commit a cursor older than the currently committed one.
// Protects against buggy agents accidentally rewinding delivery —
// the cursor is monotonic by design.
var ErrChannelCursorRegression = &ChannelError{Code: "cursor_regression", Msg: "channel: ack cursor older than committed"}

// ErrChannelCursorInvalid is wrapped by every error for a cursor that is not
// one a read handed out (or cur_0): the caller's mistake, so a transport
// answers it as a bad request and not as its own failure.
var ErrChannelCursorInvalid = &ChannelError{Code: "cursor_invalid", Msg: "invalid channel cursor"}

// ErrVolumeUnavailable is a stored volume whose row could not be read
// (lookup.VolumeDef). The run is refused: which volume the name means is not
// known, and another volume of the same name must not stand in for it.
// Retrying may succeed.
var ErrVolumeUnavailable = errors.New("volume_unavailable")

// ErrVolumeCorrupt is a stored volume whose row was read and does not hold a
// usable volume: its definition or its recorded creator cannot be decoded.
// Reading it again gives the same row, so it is not worth a retry; an operator
// has to repair it. Its text is the reason code every transport
// answers with.
var ErrVolumeCorrupt = errors.New("volume_corrupt")

// ErrChannelBusy is returned by a channel read that could not take its
// place in the stream's order in time: a writer on the stream has been
// committing for longer than the read may wait. Nothing was read and no
// cursor moved; the same read can be made again later and loses nothing.
// Postgres only (see internal/store/postgres/channel_stream_lock.go).
var ErrChannelBusy = errors.New("channel: busy, a write on this channel is still committing; read again")

// ErrDynamicAgentBusy is a registration that other calls kept changing between
// the judging and the write. Nothing was written.
var ErrDynamicAgentBusy = errors.New("agent registration: other calls are changing it; try again")

// ErrDefChanged is a write of a definition whose DefSeen no longer holds:
// somebody else promoted, retired or deleted a version of the name after the
// caller read it. Nothing was written.
var ErrDefChanged = errors.New("the definition changed while this was being saved; read it and try again")

// DefKind names a definition kind whose writes take a DefSeen.
type DefKind string

const (
	DefKindAgent DefKind = "agent"
	DefKindTeam  DefKind = "team"
	DefKindHook  DefKind = "hook"
)

// DefSeen is what a name resolved to when DefSeenNow read it: the active
// version of the tenant (or that there was none), when it was promoted and
// whether it is retired; the same of the shared tier when the tenant has no
// live version of its own; and, for an agent, a live register_agent row. It is
// opaque: pass it to the write it guards, which applies only while all of that
// is unchanged and else returns ErrDefChanged and writes nothing. "" sets no
// condition.
//
// A caller whose right to write depends on what is in force, or on who holds
// the name, takes it BEFORE it reads either, so no change can fall between.
type DefSeen string

// ErrChannelValueTooLarge is returned by ChannelPublish when a
// payload exceeds the per-write byte cap (64 KB). Mirrors
// ErrMemoryValueTooLarge — same shape, separate type so tool-layer
// error mapping is unambiguous.
var ErrChannelValueTooLarge = &ChannelError{Code: "value_too_large", Msg: "channel: payload exceeds max bytes"}

// ChannelError is the typed-error envelope for channel-specific
// failures the tool layer surfaces to agents. The Code is wire-
// stable; Msg is human-readable and may evolve.
type ChannelError struct {
	Code string
	Msg  string
}

func (e *ChannelError) Error() string { return e.Msg }

// ---- v0.8.x Process-resource metrics sampler types ----

// MintSampleID returns a fresh process_samples row id. Format:
// "smp_<16-hex unixNanos><8-hex rand>" — sortable lexicographically
// by sample time within the resolution of a single nanosecond.
// Mirrors MintChannelMessageID; same trade-offs documented there.
func MintSampleID(t time.Time) string {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	return fmt.Sprintf("smp_%016x%s", uint64(t.UnixNano()), hex.EncodeToString(buf[:]))
}

// ProcessSample is one row in the process_samples table. Captured
// by the metrics sampler when at least one agent run is active.
// Linux-only fields (RSS, CPU%) are 0 on non-Linux platforms; the
// sampler's build-tag-split readers handle the gating.
//
// System-wide fields are pointer-typed because they may be NULL —
// they're only populated when metrics.collect_system is true
// AND the platform is Linux.
type ProcessSample struct {
	SampleID             string    `json:"sample_id"`  // "smp_<16hex><8hex>"
	ReplicaID            string    `json:"replica_id"` // "" in single-replica mode; set from LOOMCYCLE_REPLICA_ID so a shared process_samples table can be split per replica
	SampledAt            time.Time `json:"sampled_at"`
	ActiveRuns           int       `json:"active_runs"`
	QueuedRuns           int       `json:"queued_runs"`
	LoomcycleRSSBytes    int64     `json:"loomcycle_rss_bytes"` // 0 on non-Linux
	LoomcycleHeapAlloc   int64     `json:"loomcycle_heap_alloc_bytes"`
	LoomcycleHeapInuse   int64     `json:"loomcycle_heap_inuse_bytes"`
	LoomcycleGoroutines  int       `json:"loomcycle_num_goroutines"`
	LoomcycleCPUPctX100  int       `json:"loomcycle_cpu_pct_x100"` // 0 on non-Linux; %×100
	SystemCPUPctX100     *int      `json:"system_cpu_pct_x100,omitempty"`
	SystemMemUsedMB      *int      `json:"system_mem_used_mb,omitempty"`
	SystemMemAvailableMB *int      `json:"system_mem_available_mb,omitempty"`
}

// MetricsRunWindow is the result of MetricsRunSummary — peak/mean
// RSS + max CPU% from process_samples whose sampled_at overlaps the
// run's lifetime window. SampleCount=0 means no overlapping samples
// (in-flight run with no ticks yet, or metrics disabled when the
// run executed).
type MetricsRunWindow struct {
	RunID         string    `json:"run_id"`
	StartedAt     time.Time `json:"started_at"`
	CompletedAt   time.Time `json:"completed_at,omitempty"` // zero when in-flight
	SampleCount   int       `json:"sample_count"`
	PeakRSSBytes  int64     `json:"peak_rss_bytes"`
	MeanRSSBytes  int64     `json:"mean_rss_bytes"`
	MaxCPUPctX100 int       `json:"max_cpu_pct_x100"`
}

// DynamicAgent is one row in the dynamic_agents table. Holds the JSON-
// encoded AgentDef body verbatim (the store doesn't depend on
// internal/config — dep direction would invert; the v0.8.5 AgentDefRow
// uses the same pattern). v0.8.15 LoomCycle MCP adds runtime
// registration via `mcp__loomcycle__register_agent`.
//
// ExpiresAt is zero when the agent has no TTL (operator must
// explicitly unregister); non-zero rows are filtered by
// DynamicAgentGet / DynamicAgentList when expires_at < now().
type DynamicAgent struct {
	Name        string    `json:"name"`       // part of the PK; charset [A-Za-z0-9_-]{1,64}
	Definition  []byte    `json:"definition"` // JSON-encoded config.AgentDef body
	CreatedAt   time.Time `json:"created_at"`
	ExpiresAt   time.Time `json:"expires_at,omitempty"` // zero = no expiry
	Description string    `json:"description,omitempty"`
	// TenantID is the RFC N tenant-isolation axis. "" = the shared/
	// operator/legacy tenant. With (tenant_id, name) as the PK, two
	// tenants register the same name independently. Set from the
	// authoritative principal at the write site; never from the wire.
	TenantID string `json:"tenant_id,omitempty"`
	// Creator is who registered it: a member may remove or replace only its
	// own registration. Not recorded (no class) for one made before the
	// record existed, and for one whose record cannot be read, which would
	// otherwise stop every run of the agent: only an operator may then change it.
	Creator DefPromoter `json:"-"`
}

// ---- v0.8.5 Self-Evolution Substrate types ----

// AgentDefRow is one row in the agent_defs table. The Definition
// field carries the JSON-encoded AgentDef body verbatim — the store
// does NOT depend on internal/config (dep direction would invert),
// so callers at the tool / HTTP layer unmarshal into the concrete
// shape they need.
//
// Identity:
//   - DefID is the canonical handle (caller-generated UUID/ULID;
//     stable across renames). Use it for run pins and lineage edges.
//   - (Name, Version) is the human-friendly identifier. Version is
//     server-allocated, monotonic per Name with no gaps.
//
// Lineage:
//   - ParentDefID empty = no parent (top of a lineage, typically
//     bootstrapped from a static MD with BootstrappedFromStatic=true).
//   - Children query: AgentDefListChildren(parentDefID).
//
// Provenance:
//   - CreatedByAgentID + CreatedByRunID stamp the agent that called
//     AgentDef.create/fork at runtime. Empty for the static-bootstrap
//     row (its "creator" is the operator's MD file, not an agent).
type AgentDefRow struct {
	DefID                  string          `json:"def_id"`
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
	// ContentSHA256 is the v0.9.x deterministic content-hash of the
	// agent's content-bearing fields, computed by internal/agents.Sign.
	// "sha256:" + 64 hex chars; empty when the row pre-dates the
	// content-signature migration and hasn't been backfilled yet.
	ContentSHA256 string `json:"content_sha256,omitempty"`
	// TenantID is the RFC N tenant-isolation axis. "" = the shared/
	// operator/legacy tenant. The UNIQUE constraint is (tenant_id, name,
	// version), so two tenants own the same name+version independently.
	// Deliberately NOT part of the content hash — tenant is operational
	// identity, not content (same rule RetryAttempts/RunTimeoutSeconds
	// follow), so two tenants forking the same body get the same
	// content_sha256. Set from the authoritative principal at the write
	// site; never from the wire.
	TenantID string `json:"tenant_id,omitempty"`
	// OperatorAuthored records whether an OPERATOR wrote this definition —
	// their yaml, or an off-run call under an operator token — rather than an
	// agent writing it at runtime.
	//
	// Stamped from tools.IsOperatorPlane(ctx), NOT from CreatedByAgentID:
	// a run supplies its own agent id, so a def that claimed authorship by
	// naming an operator-looking agent would grant itself the authority this
	// gates.
	//
	// AUTHORITY, NOT CONTENT — absent from content_sha256 (the same treatment
	// *_def_scopes and the RFC AX restriction bit get), so an existing row
	// keeps its hash byte-for-byte and a fork still verifies across
	// deployments.
	//
	// A legacy row reads FALSE, which is the safe direction: nothing gains
	// authority by having predated the column.
	OperatorAuthored bool `json:"operator_authored,omitempty"`
	// CodeAuthorClass is who stored the code this version carries (RFC JF 5.3):
	// one of the CodeAuthor* classes; "" when it carries none, or it predates
	// the column. Authority, not content: never in content_sha256.
	CodeAuthorClass string `json:"code_author_class,omitempty"`
	// ActivePromoter is who made this version active (RFC HP §2), set only
	// on a row read through its active pointer (the *DefGetActive read); nil
	// on every other read. Authority, not content: never served, never in the
	// content hash.
	ActivePromoter *DefPromoter `json:"-"`
}

// AgentDefNameSummary is one entry of AgentDefListNames' output.
// count is the version count; ActiveDefID is the agent_def_active
// pointer (empty when no row is promoted under this name).
type AgentDefNameSummary struct {
	Name string `json:"name"`
	// TenantID is the RFC N owning tenant. A name owned by N tenants
	// yields N summary rows (one per tenant) — without grouping by tenant
	// the listing would merge distinct tenants' versions under one name.
	TenantID      string    `json:"tenant_id,omitempty"`
	VersionCount  int       `json:"version_count"`
	ActiveDefID   string    `json:"active_def_id,omitempty"`
	LatestVersion int       `json:"latest_version"`
	LastUpdated   time.Time `json:"last_updated"`
	// LiveVersionCount is VersionCount minus retired rows (additive; 0 for
	// pre-feature callers). A name whose LiveVersionCount is 0 (every
	// version retired) is "inactive" — the UI badges it and lets the
	// operator reclaim the name with a fresh create.
	LiveVersionCount int `json:"live_version_count"`
	// ActiveRetired is true when ActiveDefID points at a retired row — a
	// corrupt-legacy state (pre the retire-clears-active fix) the UI flags
	// until the next retire/promote heals it. Normally false: the
	// retire-of-active path now clears the pointer.
	ActiveRetired bool `json:"active_retired,omitempty"`
}

// RetiredDefRef identifies one purgeable retired substrate def version (RFC BM
// data retention). Definition carries the full JSON body so the sweeper can
// export it before deleting (export-then-delete). DefType is the retention
// def-type key (see RetentionDefTables), not a table name.
type RetiredDefRef struct {
	DefType    string          `json:"def_type"`
	DefID      string          `json:"def_id"`
	TenantID   string          `json:"tenant_id,omitempty"`
	Name       string          `json:"name"`
	Version    int             `json:"version"`
	Definition json.RawMessage `json:"definition"`
	CreatedAt  time.Time       `json:"created_at"`
}

// retentionDefTables is the hardcoded allowlist mapping an RFC BM retention
// def-type to its (defs, active) physical table pair. Both store backends
// (SQLite + Postgres) use the SAME physical table names for these 10 uniform
// versioned def families, so the allowlist is shared here — a single source of
// truth that can't drift between backends.
//
// SECURITY: the retention store methods parameterize the table name INTO SQL via
// fmt.Sprintf. The table name MUST come from this allowlist and NEVER from a
// caller-supplied string, or an attacker-influenced def-type would be a SQL
// injection sink. RetentionDefTables returns ok=false for anything not listed;
// the store methods turn that into an error before building any query.
var retentionDefTables = map[string][2]string{
	"agent":           {"agent_defs", "agent_def_active"},
	"skill":           {"skill_defs", "skill_def_active"},
	"team":            {"teamdefs", "teamdef_active"},
	"hook":            {"hook_defs", "hook_def_active"},
	"mcp_server":      {"mcp_server_defs", "mcp_server_def_active"},
	"schedule":        {"schedule_defs", "schedule_def_active"},
	"a2a_server_card": {"a2a_server_card_defs", "a2a_server_card_def_active"},
	"a2a_agent":       {"a2a_agent_defs", "a2a_agent_def_active"},
	"webhook":         {"webhook_defs", "webhook_def_active"},
	"memory_backend":  {"memory_backend_defs", "memory_backend_def_active"},
}

// RetentionDefTypes is the stable, ordered list of versioned substrate def-types
// the RFC BM retention sweeper purges. Ordered for deterministic sweeps + reports.
var RetentionDefTypes = []string{
	"agent", "skill", "team", "hook", "mcp_server", "schedule",
	"a2a_server_card", "a2a_agent", "webhook", "memory_backend",
}

// RetentionDefTables returns the (defsTable, activeTable) physical table pair for
// a retention def-type, or ok=false for an unknown type. Callers MUST reject
// ok=false before building SQL — the returned strings are the ONLY def-table
// names that may be interpolated into a retention query.
func RetentionDefTables(defType string) (defsTable, activeTable string, ok bool) {
	p, ok := retentionDefTables[defType]
	if !ok {
		return "", "", false
	}
	return p[0], p[1], true
}

// ---- v0.8.22 SkillDef substrate types ----
//
// Mirror of AgentDef* — same identity / lineage / provenance
// semantics, but the Definition payload is a skill body + metadata
// instead of an agent body. See internal/tools/builtin/skilldef.go
// for the JSON shape (body / description / tools).
//
// Identity, lineage, and provenance fields carry identical
// invariants to AgentDefRow. See the AgentDefRow doc for full
// detail — the comments below only call out skill-specific quirks.
type SkillDefRow struct {
	DefID                  string          `json:"def_id"`
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
	// ContentSHA256 — see AgentDefRow.ContentSHA256. Same semantics.
	ContentSHA256 string `json:"content_sha256,omitempty"`
	// TenantID is the RFC N tenant-isolation axis. "" = the shared/
	// operator/legacy tenant. The UNIQUE constraint is (tenant_id, name,
	// version), so two tenants own the same name+version independently.
	// Deliberately NOT part of the content hash — tenant is operational
	// identity, not content (same rule AgentDefRow follows), so two
	// tenants forking the same body get the same content_sha256. Set from
	// the authoritative principal at the write site; never from the wire.
	TenantID string `json:"tenant_id,omitempty"`
	// ActivePromoter is who made this version active (RFC HP §2), set only
	// on a row read through its active pointer (the *DefGetActive read); nil
	// on every other read. Authority, not content: never served, never in the
	// content hash.
	ActivePromoter *DefPromoter `json:"-"`
}

// SkillDefNameSummary mirrors AgentDefNameSummary.
type SkillDefNameSummary struct {
	Name string `json:"name"`
	// TenantID is the RFC N owning tenant. A name owned by N tenants
	// yields N summary rows (one per tenant) — without grouping by tenant
	// the listing would merge distinct tenants' versions under one name.
	TenantID      string    `json:"tenant_id,omitempty"`
	VersionCount  int       `json:"version_count"`
	ActiveDefID   string    `json:"active_def_id,omitempty"`
	LatestVersion int       `json:"latest_version"`
	LastUpdated   time.Time `json:"last_updated"`
	// LiveVersionCount / ActiveRetired mirror AgentDefNameSummary — the
	// soft-reclaim status the Web UI Library's "Hide retired" filter reads.
	// LiveVersionCount is VersionCount minus retired rows; ActiveRetired is
	// true when the active pointer references a retired row.
	LiveVersionCount int  `json:"live_version_count"`
	ActiveRetired    bool `json:"active_retired,omitempty"`
}

// SkillDefActiveEntry mirrors AgentDefActiveEntry. Pairs a skill
// name with the def_id currently promoted to active.
type SkillDefActiveEntry struct {
	Name              string    `json:"name"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// TenantID is the RFC N tenant-isolation axis (part of the
	// skill_def_active PK). "" = the shared/operator/legacy tenant.
	TenantID string `json:"tenant_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2); the zero value
	// is a pointer promoted before it was recorded.
	Promoter DefPromoter `json:"promoter"`
}

// ---- TeamDef substrate types ----
//
// Mirror of SkillDef* — same identity / lineage / provenance
// semantics, but the Definition payload is an opaque workflow-graph
// blob instead of a skill body. The store layer does NOT interpret
// it.
//
// Identity, lineage, and provenance fields carry identical
// invariants to SkillDefRow. See the AgentDefRow doc for full
// detail — the comments below only call out team-specific quirks.
type TeamDefRow struct {
	DefID                  string          `json:"def_id"`
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
	// ContentSHA256 — see AgentDefRow.ContentSHA256. Same semantics.
	ContentSHA256 string `json:"content_sha256,omitempty"`
	// TenantID is the RFC N tenant-isolation axis. "" = the shared/
	// operator/legacy tenant. The UNIQUE constraint is (tenant_id, name,
	// version), so two tenants own the same name+version independently.
	// Deliberately NOT part of the content hash — tenant is operational
	// identity, not content (same rule AgentDefRow follows), so two
	// tenants forking the same body get the same content_sha256. Set from
	// the authoritative principal at the write site; never from the wire.
	TenantID string `json:"tenant_id,omitempty"`
	// OperatorAuthored records whether an OPERATOR wrote this team — their own
	// off-run call under an operator token — rather than an agent authoring it
	// at runtime.
	//
	// It gates the widened prompt-expansion families inside a team node's
	// prompt. Those resolve under the RUNTIME's authority rather than the
	// spawned agent's, so a team a model wrote must not be able to aim one.
	// The AGENT's own flag cannot answer this: the node prompt is the TeamDef's
	// text, and the two authors are independent.
	//
	// Stamped from tools.IsOperatorPlane(ctx), NOT from CreatedByAgentID:
	// a run supplies that itself. Deliberately excluded from ContentSHA256 —
	// authority, not content — which teamgraph.Sign gets for free by hashing
	// the definition rather than the row.
	OperatorAuthored bool `json:"operator_authored,omitempty"`
	// CodeAuthorClass is who stored the code this version carries (RFC JF 5.3):
	// one of the CodeAuthor* classes; "" when it carries none, or it predates
	// the column. Authority, not content: never in content_sha256.
	CodeAuthorClass string `json:"code_author_class,omitempty"`
	// ActivePromoter is the promoter recorded on the active pointer, set
	// only on a row read through it (TeamDefGetActive); nil on every other
	// read, and on a pointer promoted before the capture existed. Never
	// served.
	ActivePromoter *TeamDefPromoter `json:"-"`
}

// WebhookCount is one counter of a webhook definition's deliveries (see
// WebhookCountsAdd). It holds no body text and no header value: only which
// definition, how its deliveries ended and how many.
type WebhookCount struct {
	TenantID string `json:"-"`
	Name     string `json:"-"`
	// Static marks the operator's yaml webhook of Name, as against a
	// WebhookDef of the same name in the shared tenant.
	Static bool `json:"-"`
	// Outcome is accepted, ping, ignored, filtered, duplicate or refused.
	Outcome string `json:"outcome"`
	// Reason is why a refused delivery was refused (signature, event, shape,
	// body, rate, …); "" for every other outcome.
	Reason string `json:"reason,omitempty"`
	Count  int64  `json:"count"`
	// LastAt is when a delivery counted here was last written: up to one
	// flush interval after the delivery itself.
	LastAt time.Time `json:"last_at"`
}

// The outcomes a webhook delivery is counted under. A refusal carries its
// reason; other covers a sync delivery that timed out or whose caller went
// away (the reason says which).
const (
	WebhookOutcomeAccepted  = "accepted"
	WebhookOutcomeDuplicate = "duplicate"
	WebhookOutcomePing      = "ping"
	WebhookOutcomeIgnored   = "ignored"
	WebhookOutcomeFiltered  = "filtered"
	WebhookOutcomeRefused   = "refused"
	WebhookOutcomeOther     = "other"
)

// WebhookCountSummary is how a definition's counters are shown: a total per
// outcome, the refusals by reason, and when a counted delivery was last
// written. Totals cover every replica and lag by up to one flush.
type WebhookCountSummary struct {
	Accepted  int64            `json:"accepted"`
	Duplicate int64            `json:"duplicate"`
	Ping      int64            `json:"ping"`
	Ignored   int64            `json:"ignored"`
	Filtered  int64            `json:"filtered"`
	Refused   map[string]int64 `json:"refused"`
	Other     map[string]int64 `json:"other,omitempty"`
	LastAt    *time.Time       `json:"last_at,omitempty"`
}

// SummarizeWebhookCounts folds one definition's counters into a summary.
func SummarizeWebhookCounts(rows []WebhookCount) WebhookCountSummary {
	s := WebhookCountSummary{Refused: map[string]int64{}}
	for _, r := range rows {
		switch r.Outcome {
		case WebhookOutcomeAccepted:
			s.Accepted += r.Count
		case WebhookOutcomeDuplicate:
			s.Duplicate += r.Count
		case WebhookOutcomePing:
			s.Ping += r.Count
		case WebhookOutcomeIgnored:
			s.Ignored += r.Count
		case WebhookOutcomeFiltered:
			s.Filtered += r.Count
		case WebhookOutcomeRefused:
			s.Refused[r.Reason] += r.Count
		default:
			if s.Other == nil {
				s.Other = map[string]int64{}
			}
			s.Other[r.Reason] += r.Count
		}
		if at := r.LastAt; s.LastAt == nil || at.After(*s.LastAt) {
			s.LastAt = &at
		}
	}
	return s
}

// TeamWebhookArm is one of a team's own webhooks, armed by one running walk
// of the team (see TeamWebhookArmPut). No secret: the webhook's auth is read
// from the team version DefID names, never stored here.
type TeamWebhookArm struct {
	TenantID  string
	Team      string
	Name      string
	WalkRunID string
	// DefID is the team version the walk runs, whose definition the
	// webhook's auth and channel are read from.
	DefID string
	// UserID is the walk's user: a delivery to a tenant-scoped channel that
	// names no user is attributed to it.
	UserID    string
	ArmedAt   time.Time
	ExpiresAt time.Time
}

// TeamDefSourceConfig is the `source` of a team version the server's
// configuration wrote (RFC GS): a shared-tier row marked
// bootstrapped_from_static.
const TeamDefSourceConfig = "config"

// TeamDefNameSummary mirrors SkillDefNameSummary.
type TeamDefNameSummary struct {
	Name string `json:"name"`
	// TenantID is the RFC N owning tenant. A name owned by N tenants
	// yields N summary rows (one per tenant) — without grouping by tenant
	// the listing would merge distinct tenants' versions under one name.
	TenantID      string    `json:"tenant_id,omitempty"`
	VersionCount  int       `json:"version_count"`
	ActiveDefID   string    `json:"active_def_id,omitempty"`
	LatestVersion int       `json:"latest_version"`
	LastUpdated   time.Time `json:"last_updated"`
	// LiveVersionCount / ActiveRetired mirror AgentDefNameSummary — the
	// soft-reclaim status the Web UI Library's "Hide retired" filter reads.
	// LiveVersionCount is VersionCount minus retired rows; ActiveRetired is
	// true when the active pointer references a retired row.
	LiveVersionCount int  `json:"live_version_count"`
	ActiveRetired    bool `json:"active_retired,omitempty"`
	// ActiveSource is TeamDefSourceConfig when the active version is one the
	// server's configuration wrote into the shared tier (RFC GS): it is
	// changed in the yaml, not over the API. "" otherwise.
	ActiveSource string `json:"active_source,omitempty"`
	// ActivePromoter is the confinement recorded with the active pointer; nil
	// when there is no pointer or it was promoted before the capture existed.
	// Read by the subscription sweep, which starts the team's walks itself.
	// Not served: the name listing is a catalog, not an authority report.
	ActivePromoter *TeamDefPromoter `json:"-"`
	// ActivePromotedAt is when that promote happened; zero with no pointer.
	ActivePromotedAt time.Time `json:"-"`
}

// DefPromoter class values (RFC HP §2): which plane made a version active.
// DefPromoterNobody is a promote with no subject on ctx at all (open mode, a
// server-internal write). It is its own state, never folded into operator:
// nothing may read "no principal" as operator authority. DefPromoterRun is a
// promote made inside a run, whoever started it (RFC HP addendum 2026-12-10):
// the one class a later run may promote over (a member's run, only its own
// subject's), so it is never folded into operator or member either. Its Subject is the run's subject, or nil for a
// run no subject reaches.
const (
	DefPromoterOperator = "operator"
	DefPromoterMember   = "member"
	DefPromoterNobody   = "nobody"
	DefPromoterRun      = "run"
)

// DefPromoter is who made a definition's active version active — the
// version every run of the name in the tenant gets (RFC HP §2). It lives on
// the active pointer of the agent, skill, hook, MCP server, schedule, webhook,
// A2A agent, A2A server card, memory backend and document source families (the
// team's is TeamDefPromoter.ACLOwner + Class): promoting is the act, and the
// same version can be promoted by different callers over time.
//
// Three states, which must never collapse into each other:
//
//   - recorded: Class DefPromoterOperator or DefPromoterMember, Subject the
//     promoter (tools.AuthorACLOwner); or Class DefPromoterRun, Subject the
//     run's subject when one reaches it.
//   - recorded as nobody: Class DefPromoterNobody, Subject nil — a promote
//     with no subject on ctx (open mode, a server-internal write, a run no
//     set binds). Not an operator promote; the guard reads it as held.
//   - unrecorded: Class "" — a pointer promoted before the record existed
//     (or restored from a snapshot that predates it). Nobody knows whose it
//     is, which is not "nobody's" (RFC HP D1).
//
// The zero value is unrecorded on purpose: a caller or a snapshot that says
// nothing records nothing, and reads back as unknown rather than as nobody.
// Authority, not content: kept off the def row and out of its content hash.
type DefPromoter struct {
	Subject *authz.SubjectRef `json:"subject,omitempty"`
	Class   string            `json:"class,omitempty"`
}

// Recorded reports whether the promoter was recorded at all (states one and
// two); false is a pointer whose holder is unknown.
func (p DefPromoter) Recorded() bool { return p.Class != "" }

// TeamDefPromoter is the confinement of whoever promoted a team's active
// version, captured at promote time.
//
// An armed subscription starts the team's walks with no caller on ctx, so the
// walk has nobody to be confined BY except the promoter — the one who put it
// in service. Without this every subscription walk ran unrestricted: a
// restricted run publishing to a subscribed channel set off a walk that spent
// the operator's provider key and read outside any isolation.
//
// It lives on the active pointer, not the def row: promoting is the act that
// arms, and the same version can be promoted by different callers over time.
// Keeping it off the def also keeps it out of the def's content hash —
// authority, not content.
type TeamDefPromoter struct {
	OperatorKeyRestricted bool `json:"operator_key_restricted,omitempty"`
	Isolated              bool `json:"isolated,omitempty"`
	// ACLOwner is whose access-control set (RFC EY) binds the subscription's
	// walks: the promoter, recorded as a schedule's or webhook's acl_owner is
	// (tools.AuthorACLOwner). Ids only — the walk compiles that subject's
	// CURRENT set at each start. nil: no subject's set bound the promoter
	// (open mode, a run no set binds), and the walks run as before.
	ACLOwner *authz.SubjectRef `json:"acl_owner,omitempty"`
	// ACLOwnerUnrecorded is set only on a pointer READ back that was promoted
	// before the owner was recorded (migration 0121): nobody knows whose set
	// binds it, which is not the same as "nobody's". Its walks run as before,
	// and the sweep says so until the team is promoted again. A promote
	// ignores it — a promote always records.
	ACLOwnerUnrecorded bool `json:"acl_owner_unrecorded,omitempty"`
	// Class is the promoter's class for RFC HP (DefPromoterOperator,
	// DefPromoterMember or DefPromoterNobody), read as DefPromoter.Class is,
	// and DefPromoterNobody exactly when ACLOwner is nil: "" is a pointer
	// promoted before the class was recorded, whose holder is unknown.
	Class string `json:"class,omitempty"`
}

// Holder is the team pointer's promoter as RFC HP reads it, in DefPromoter's
// three states. A pointer with no capture, with no recorded class, or with an
// unrecorded subject is unrecorded: any one unknown part makes the holder
// unknown, never nobody.
func (p *TeamDefPromoter) Holder() DefPromoter {
	if p == nil || p.Class == "" || p.ACLOwnerUnrecorded {
		return DefPromoter{}
	}
	return DefPromoter{Subject: p.ACLOwner, Class: p.Class}
}

// TeamDefActiveEntry mirrors SkillDefActiveEntry. Pairs a team
// name with the def_id currently promoted to active.
type TeamDefActiveEntry struct {
	Name              string    `json:"name"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// TenantID is the RFC N tenant-isolation axis (part of the
	// teamdef_active PK). "" = the shared/operator/legacy tenant.
	TenantID string `json:"tenant_id,omitempty"`
	// Promoter — see TeamDefPromoter. nil = a pointer promoted before the
	// capture existed; its subscription walks run fully confined.
	Promoter *TeamDefPromoter `json:"promoter,omitempty"`
}

// ---- HookDef substrate types ----
//
// A HookDef is one reusable hook: the event it answers, what it matches, its
// body (code-js or a webhook URL), and how it fails. Same identity / lineage /
// provenance semantics as TeamDefRow; the Definition payload is a hooks.Def the
// store does not interpret.
//
// There is no OperatorAuthored column. A HookDef is written off-run only (the
// tool is in no agent's tool list), but by a tenant's operators AND its
// non-isolated members, through the same surfaces as an AgentDef. Whose
// version a name runs is the active pointer's recorded promoter (DefPromoter,
// RFC HP), which the member promote guard reads; whether a hook may widen
// hosts is decided by the definition that names it, not by the HookDef.
type HookDefRow struct {
	DefID            string          `json:"def_id"`
	Name             string          `json:"name"`
	Version          int             `json:"version"`
	ParentDefID      string          `json:"parent_def_id,omitempty"`
	Definition       json.RawMessage `json:"definition"`
	Description      string          `json:"description,omitempty"`
	CreatedAt        time.Time       `json:"created_at"`
	CreatedByAgentID string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID   string          `json:"created_by_run_id,omitempty"`
	Retired          bool            `json:"retired"`
	// ContentSHA256 — see AgentDefRow.ContentSHA256. Same semantics.
	ContentSHA256 string `json:"content_sha256,omitempty"`
	// CodeAuthorClass is who stored the code this version carries (RFC JF 5.3):
	// one of the CodeAuthor* classes; "" when it carries none, or it predates
	// the column. Authority, not content: never in content_sha256.
	CodeAuthorClass string `json:"code_author_class,omitempty"`
	// TenantID is the owning tenant; "" = the shared/operator tenant. The
	// UNIQUE constraint is (tenant_id, name, version). Not part of the content
	// hash. Set from the authoritative principal at the write site, never from
	// the wire.
	TenantID string `json:"tenant_id,omitempty"`
	// ActivePromoter is who made this version active (RFC HP §2), set only
	// on a row read through its active pointer (the *DefGetActive read); nil
	// on every other read. Authority, not content: never served, never in the
	// content hash.
	ActivePromoter *DefPromoter `json:"-"`
}

// HookDefNameSummary mirrors TeamDefNameSummary.
type HookDefNameSummary struct {
	Name             string    `json:"name"`
	TenantID         string    `json:"tenant_id,omitempty"`
	VersionCount     int       `json:"version_count"`
	ActiveDefID      string    `json:"active_def_id,omitempty"`
	LatestVersion    int       `json:"latest_version"`
	LastUpdated      time.Time `json:"last_updated"`
	LiveVersionCount int       `json:"live_version_count"`
	ActiveRetired    bool      `json:"active_retired,omitempty"`
}

// HookDefActiveEntry mirrors TeamDefActiveEntry.
type HookDefActiveEntry struct {
	Name              string    `json:"name"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	TenantID          string    `json:"tenant_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2); the zero value
	// is a pointer promoted before it was recorded.
	Promoter DefPromoter `json:"promoter"`
}

// ---- v0.9.x MCPServerDef substrate types ----
//
// Mirror of AgentDef* / SkillDef* with the same identity / lineage /
// provenance semantics. The Definition payload is an MCP server's
// connection metadata + the cached discovered tools (see
// internal/tools/builtin/mcpserverdef.go for the JSON shape:
// transport / url / headers / discovered_tools).
type MCPServerDefRow struct {
	DefID                  string          `json:"def_id"`
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
	// ContentSHA256 — see AgentDefRow.ContentSHA256.
	ContentSHA256 string `json:"content_sha256,omitempty"`
	// TenantID is the RFC N tenant-isolation axis. "" = the shared/
	// operator/legacy tenant. The UNIQUE constraint is (tenant_id, name,
	// version), so two tenants own the same name+version independently.
	// Deliberately NOT part of the content hash — tenant is operational
	// identity, not content — so two tenants registering the same body
	// get the same content_sha256. Set from the authoritative principal
	// at the write site; never from the wire.
	TenantID string `json:"tenant_id,omitempty"`
	// ActivePromoter is who made this version active (RFC HP §2), set only
	// on a row read through its active pointer (the *DefGetActive read); nil
	// on every other read. Authority, not content: never served, never in the
	// content hash.
	ActivePromoter *DefPromoter `json:"-"`
}

// MCPServerDefNameSummary mirrors AgentDefNameSummary.
type MCPServerDefNameSummary struct {
	Name          string    `json:"name"`
	VersionCount  int       `json:"version_count"`
	ActiveDefID   string    `json:"active_def_id,omitempty"`
	LatestVersion int       `json:"latest_version"`
	LastUpdated   time.Time `json:"last_updated"`
	// TenantID is the RFC N tenant axis the name belongs to. "" = the
	// shared/operator/legacy tenant. The boot rehydrator + advertising
	// filter key the per-name GetActive call on this so a run only ever
	// sees its own + shared MCP servers.
	TenantID string `json:"tenant_id,omitempty"`
	// LiveVersionCount / ActiveRetired mirror AgentDefNameSummary — the
	// soft-reclaim status the Web UI Library's "Hide retired" filter reads.
	LiveVersionCount int  `json:"live_version_count"`
	ActiveRetired    bool `json:"active_retired,omitempty"`
}

// MCPServerDefActiveEntry mirrors AgentDefActiveEntry / SkillDefActiveEntry.
type MCPServerDefActiveEntry struct {
	Name              string    `json:"name"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// TenantID is the RFC N tenant-isolation axis (part of the
	// mcp_server_def_active PK). "" = the shared/operator/legacy tenant.
	TenantID string `json:"tenant_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2); the zero value
	// is a pointer promoted before it was recorded.
	Promoter DefPromoter `json:"promoter"`
}

// VolumeDefRow is one persistent dynamic volume (RFC AH Phase 2a). Flat
// shape — PK (tenant_id, name) — NOT the content-addressed/versioned Def
// shape: a Volume points at mutable on-disk state, so it has no version,
// no parent_def_id, no content_sha256.
//
// Definition holds the runtime-derived {"path":..,"mode":..} JSON. Path
// is ALWAYS `<dynamic_root>/<tenant-segment>/<name>` derived by the tool
// — never a caller-supplied host path. The purge op re-derives the path
// rather than trusting this stored value, so a tampered row can't redirect
// a delete (see internal/tools/builtin/volumedef.go).
type VolumeDefRow struct {
	// TenantID is the RFC N tenant-isolation axis. "" = the shared/
	// operator/legacy tenant. Set from the authoritative principal at the
	// write site, never from the wire.
	TenantID string `json:"tenant_id,omitempty"`
	// Name is the dynamic volume name (charset-validated at the tool
	// layer to `^[a-z0-9][a-z0-9_-]{0,63}$` so it can't inject path
	// components).
	Name string `json:"name"`
	// Definition is the {"path":..,"mode":..} body.
	Definition json.RawMessage `json:"definition"`
	CreatedAt  time.Time       `json:"created_at"`
	UpdatedAt  time.Time       `json:"updated_at"`
	// Creator is who created the volume, in the form and with the three
	// states of a definition's promoter. Written at create and never changed
	// after; unrecorded for a volume made before it was kept, which only an
	// operator may then change, delete or purge. Never serialised: it names
	// a person.
	Creator DefPromoter `json:"-"`
}

// EgressRouteDefRow is one tenant-written egress route (RFC GW P4). The
// fields are config.EgressRoute's, checked by the EgressRouteDef tool before
// they reach the store; Credential is a "$cred:<name>" reference, never a
// secret.
type EgressRouteDefRow struct {
	// TenantID is set from the authoritative principal, never the wire.
	TenantID   string    `json:"tenant_id,omitempty"`
	Name       string    `json:"name"`
	URL        string    `json:"url"`
	Methods    []string  `json:"methods"`
	Credential string    `json:"credential,omitempty"`
	Auth       string    `json:"auth,omitempty"`
	Header     string    `json:"header,omitempty"`
	CreatedBy  string    `json:"created_by,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// DirentRow is one entry in the RFC AL Path tree: it names a backing resource
// at a (tenant_id, scope, scope_id, parent_path, name) coordinate. The
// resource keeps its native id (Document UUID / Volume name / Memory key) —
// the dirent is just the name (Linux inode/dirent separation). Paths are
// canonical (slash-rooted, no "..", normalized at the tool layer).
type DirentRow struct {
	// TenantID is the RFC L/N tenant-isolation axis. "" = the shared/
	// operator/legacy tenant. Set from the authoritative principal at the
	// write site, never from the wire.
	TenantID string `json:"tenant_id,omitempty"`
	// Scope is the subtree: "agent" / "user" / "tenant" (validated at the
	// tool layer). ScopeID is the owning entity (agent name / user id; empty
	// for tenant scope). Each (tenant, scope, scope_id) tuple has its own
	// tree rooted at "/".
	Scope   string `json:"scope"`
	ScopeID string `json:"scope_id,omitempty"`
	// ParentPath is the canonical parent directory (e.g. "/docs/launches/",
	// always trailing-slashed; the root's children have parent_path "/").
	// Name is the leaf segment (charset-validated `[a-zA-Z0-9._-]{1,64}` at
	// the tool layer so it can't carry slashes or "..").
	ParentPath string `json:"parent_path"`
	Name       string `json:"name"`
	// Kind is "document" / "volume_mount" / "memory_entry" / "directory"
	// (implicit dirs are rarely stored; see RFC AL §4). ResourceRef is the
	// backing pointer, shape-by-kind ({document_id} / {volume_name,mode} /
	// {scope,scope_id,key,facet}).
	Kind        string          `json:"kind"`
	ResourceRef json.RawMessage `json:"resource_ref"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

// EphemeralVolumeDefRow is one run-tree-scoped ephemeral volume (RFC AH
// Phase 2b). Distinct from VolumeDefRow: the PK is (root_run_id, name),
// NOT (tenant_id, name) — two concurrent runs (any tenant) can each own a
// `work` volume with no collision. TenantID is carried for the sweeper's
// per-tenant fence (the purge derives <dynamic_root>/_ephemeral/<root>/<name>
// and re-checks containment).
type EphemeralVolumeDefRow struct {
	// RootRunID is the TOP-LEVEL run id the ephemeral volume is scoped to.
	// The whole spawn tree shares one root id, so a sub-agent's create lands
	// under the same root and the tree resolves it via the shared in-memory
	// set. Set from ctx's RunIdentity.RootRunID, never the wire.
	RootRunID string `json:"root_run_id"`
	// Name is the ephemeral volume name (charset-validated at the tool layer
	// to `^[a-z0-9][a-z0-9_-]{0,63}$` so it can't inject path components).
	Name string `json:"name"`
	// TenantID is the run's authoritative tenant (RFC N), carried for the
	// purge fence's tenant-prefix check. "" = the shared/operator tenant.
	TenantID string `json:"tenant_id,omitempty"`
	// Definition is the runtime-derived {"path":..,"mode":..} body.
	Definition json.RawMessage `json:"definition"`
	CreatedAt  time.Time       `json:"created_at"`
}

// EphemeralVolumeSweepRow is one (root_run_id, tenant_id) the sweeper must
// purge — the run is terminal and not paused, so its ephemeral subtree is
// safe to delete. Returned by EphemeralVolumeSweepCandidates.
type EphemeralVolumeSweepRow struct {
	RootRunID string
	TenantID  string
}

// ScheduleDefRow mirrors AgentDefRow / SkillDefRow / MCPServerDefRow
// — same identity + lineage + retire flag shape. The Definition
// payload carries the JSON-encoded schedule body (cron expression,
// agent name, user_id, user_credentials map, on_complete hooks).
// v1.x RFC E.
type ScheduleDefRow struct {
	DefID                  string          `json:"def_id"`
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
	// TenantID is the RFC N tenant-isolation axis. "" = the shared/
	// operator/legacy tenant. UNIQUE(tenant_id, name, version). This is the
	// def's OWNING tenant — distinct from the run-execution tenant carried
	// inside the schedule's `definition` JSON (the tenant the fired run
	// executes as). Set from the authoritative principal at the write site.
	TenantID string `json:"tenant_id,omitempty"`
	// ActivePromoter is who made this version active (RFC HP §2), set only
	// on a row read through its active pointer (the *DefGetActive read); nil
	// on every other read. Never served.
	ActivePromoter *DefPromoter `json:"-"`
}

// ScheduleDefNameSummary mirrors the AgentDef equivalent.
type ScheduleDefNameSummary struct {
	Name          string    `json:"name"`
	VersionCount  int       `json:"version_count"`
	ActiveDefID   string    `json:"active_def_id,omitempty"`
	LatestVersion int       `json:"latest_version"`
	LastUpdated   time.Time `json:"last_updated"`
	// TenantID is the RFC N owning tenant. "" = the shared/operator/legacy
	// tenant. A name owned by N tenants yields N summary rows.
	TenantID string `json:"tenant_id,omitempty"`
}

// ScheduleDefActiveEntry mirrors the AgentDef equivalent.
type ScheduleDefActiveEntry struct {
	Name              string    `json:"name"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// TenantID is the RFC N tenant-isolation axis (part of the
	// schedule_def_active PK). "" = the shared/operator/legacy tenant.
	TenantID string `json:"tenant_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2); the zero value
	// is a pointer promoted before it was recorded.
	Promoter DefPromoter `json:"promoter"`
}

// A2AServerCardDefRow mirrors ScheduleDefRow — same identity +
// lineage + retire flag shape. The Definition payload carries the
// JSON-encoded server-card body (exposed agents, AgentCard metadata,
// security schemes); the schema is owned by the tool layer. v1.x RFC G.
type A2AServerCardDefRow struct {
	DefID                  string          `json:"def_id"`
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
	// TenantID is the RFC N tenant-isolation axis. "" = the shared/
	// operator/legacy tenant. UNIQUE(tenant_id, name, version). Set from the
	// authoritative principal at the write site; never from the wire.
	TenantID string `json:"tenant_id,omitempty"`
	// ActivePromoter is who made this version active (RFC HP §2), set only
	// on a row read through its active pointer (the *DefGetActive read); nil
	// on every other read. Never served.
	ActivePromoter *DefPromoter `json:"-"`
}

// A2AServerCardDefNameSummary mirrors ScheduleDefNameSummary.
type A2AServerCardDefNameSummary struct {
	Name          string    `json:"name"`
	VersionCount  int       `json:"version_count"`
	ActiveDefID   string    `json:"active_def_id,omitempty"`
	LatestVersion int       `json:"latest_version"`
	LastUpdated   time.Time `json:"last_updated"`
	// TenantID is the RFC N owning tenant. "" = the shared/operator/legacy
	// tenant. A name owned by N tenants yields N summary rows.
	TenantID string `json:"tenant_id,omitempty"`
}

// A2AServerCardDefActiveEntry mirrors ScheduleDefActiveEntry.
type A2AServerCardDefActiveEntry struct {
	Name              string    `json:"name"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// TenantID is the RFC N tenant-isolation axis (part of the
	// a2a_server_card_def_active PK). "" = the shared/operator/legacy tenant.
	TenantID string `json:"tenant_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2); the zero value
	// is a pointer promoted before it was recorded.
	Promoter DefPromoter `json:"promoter"`
}

// A2AAgentDefRow mirrors ScheduleDefRow — same identity + lineage +
// retire flag shape. The Definition payload carries the JSON-encoded
// remote-peer body (agent_card_url or endpoint+binding, auth scheme +
// credential_ref, expected_skills manifest); the schema is owned by
// the tool layer. v1.x RFC G.
type A2AAgentDefRow struct {
	DefID                  string          `json:"def_id"`
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
	// TenantID is the RFC N tenant-isolation axis. "" = the shared/
	// operator/legacy tenant. UNIQUE(tenant_id, name, version). Set from
	// the authoritative principal at the write site; never from the wire.
	TenantID string `json:"tenant_id,omitempty"`
	// ActivePromoter is who made this version active (RFC HP §2), set only
	// on a row read through its active pointer (the *DefGetActive read); nil
	// on every other read. Never served.
	ActivePromoter *DefPromoter `json:"-"`
}

// A2AAgentDefNameSummary mirrors ScheduleDefNameSummary.
type A2AAgentDefNameSummary struct {
	Name          string    `json:"name"`
	VersionCount  int       `json:"version_count"`
	ActiveDefID   string    `json:"active_def_id,omitempty"`
	LatestVersion int       `json:"latest_version"`
	LastUpdated   time.Time `json:"last_updated"`
	// TenantID is the RFC N owning tenant. "" = the shared/operator/legacy
	// tenant. A name owned by N tenants yields N summary rows.
	TenantID string `json:"tenant_id,omitempty"`
}

// A2AAgentDefActiveEntry mirrors ScheduleDefActiveEntry.
type A2AAgentDefActiveEntry struct {
	Name              string    `json:"name"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// TenantID is the RFC N tenant-isolation axis (part of the
	// a2a_agent_def_active PK). "" = the shared/operator/legacy tenant.
	TenantID string `json:"tenant_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2); the zero value
	// is a pointer promoted before it was recorded.
	Promoter DefPromoter `json:"promoter"`
}

// WebhookDefRow mirrors A2AAgentDefRow — same identity + lineage +
// retire flag shape. The Definition payload carries the JSON-encoded
// inbound-webhook body (delivery target, auth scheme + signing-secret
// ref, rate limit, payload mapping, on_complete hooks); the schema is
// owned by the tool layer. v1.x RFC H.
type WebhookDefRow struct {
	DefID                  string          `json:"def_id"`
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
	// TenantID is the RFC N tenant-isolation axis. "" = the shared/
	// operator/legacy tenant. UNIQUE(tenant_id, name, version). Set from the
	// authoritative principal at the write site; never from the wire.
	TenantID string `json:"tenant_id,omitempty"`
	// ActivePromoter is who made this version active (RFC HP §2), set only
	// on a row read through its active pointer (the *DefGetActive read); nil
	// on every other read. Never served.
	ActivePromoter *DefPromoter `json:"-"`
}

// WebhookDefNameSummary mirrors A2AAgentDefNameSummary.
type WebhookDefNameSummary struct {
	Name          string    `json:"name"`
	VersionCount  int       `json:"version_count"`
	ActiveDefID   string    `json:"active_def_id,omitempty"`
	LatestVersion int       `json:"latest_version"`
	LastUpdated   time.Time `json:"last_updated"`
	// TenantID is the RFC N owning tenant. "" = the shared/operator/legacy
	// tenant. A name owned by N tenants yields N summary rows.
	TenantID string `json:"tenant_id,omitempty"`
}

// WebhookDefActiveEntry mirrors A2AAgentDefActiveEntry.
type WebhookDefActiveEntry struct {
	Name              string    `json:"name"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// TenantID is the RFC N tenant-isolation axis (part of the
	// webhook_def_active PK). "" = the shared/operator/legacy tenant.
	TenantID string `json:"tenant_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2); the zero value
	// is a pointer promoted before it was recorded.
	Promoter DefPromoter `json:"promoter"`
}

// MemoryBackendDefRow mirrors WebhookDefRow — same identity + lineage +
// retire flag shape. The Definition payload carries the JSON-encoded
// memory-backend body (kind, connection config, tenancy strategy,
// fallback); the schema is owned by the tool layer. RFC I MR-3a /
// mirrors WebhookDef.
type MemoryBackendDefRow struct {
	DefID                  string          `json:"def_id"`
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
	// TenantID is the RFC N tenant-isolation axis. "" = the shared/
	// operator/legacy tenant. The UNIQUE constraint is (tenant_id, name,
	// version), so two tenants own the same name+version independently. Set
	// from the authoritative principal at the write site; never from the
	// wire. (MemoryBackendDef has no content hash, so there is no
	// content-hash exclusion concern — unlike AgentDefRow.)
	TenantID string `json:"tenant_id,omitempty"`
	// ActivePromoter is who made this version active (RFC HP §2), set only
	// on a row read through its active pointer (the *DefGetActive read); nil
	// on every other read. Never served.
	ActivePromoter *DefPromoter `json:"-"`
}

// MemoryBackendDefNameSummary mirrors WebhookDefNameSummary.
type MemoryBackendDefNameSummary struct {
	Name          string    `json:"name"`
	VersionCount  int       `json:"version_count"`
	ActiveDefID   string    `json:"active_def_id,omitempty"`
	LatestVersion int       `json:"latest_version"`
	LastUpdated   time.Time `json:"last_updated"`
	// TenantID is the RFC N owning tenant. A name owned by N tenants yields
	// N summary rows (one per tenant). "" = the shared/operator/legacy tenant.
	TenantID string `json:"tenant_id,omitempty"`
}

// DocumentSourceDefRow is a faithful structural mirror of
// MemoryBackendDefRow — same identity + lineage + retire flag shape. The
// Definition payload carries the JSON-encoded document-source body (kind,
// connection config, tenancy strategy, fallback); the schema is owned by
// the tool layer.
type DocumentSourceDefRow struct {
	DefID                  string          `json:"def_id"`
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
	// TenantID is the RFC N tenant-isolation axis. "" = the shared/
	// operator/legacy tenant. The UNIQUE constraint is (tenant_id, name,
	// version), so two tenants own the same name+version independently. Set
	// from the authoritative principal at the write site; never from the
	// wire. (DocumentSourceDef has no content hash, so there is no
	// content-hash exclusion concern — unlike AgentDefRow.)
	TenantID string `json:"tenant_id,omitempty"`
	// ActivePromoter is who made this version active (RFC HP §2), set only
	// on a row read through its active pointer (the *DefGetActive read); nil
	// on every other read. Never served.
	ActivePromoter *DefPromoter `json:"-"`
}

// DocumentSourceDefNameSummary mirrors MemoryBackendDefNameSummary.
type DocumentSourceDefNameSummary struct {
	Name          string    `json:"name"`
	VersionCount  int       `json:"version_count"`
	ActiveDefID   string    `json:"active_def_id,omitempty"`
	LatestVersion int       `json:"latest_version"`
	LastUpdated   time.Time `json:"last_updated"`
	// TenantID is the RFC N owning tenant. A name owned by N tenants yields
	// N summary rows (one per tenant). "" = the shared/operator/legacy tenant.
	TenantID string `json:"tenant_id,omitempty"`
}

// OperatorTokenDefRow is one auth-token row (RFC L). The token plaintext
// is NEVER stored — only TokenHash = SHA-256(pepper‖token). AllowedScopes
// is persisted as a JSON array. RotatedFrom links a rotated token to its
// predecessor; RetiredAt (zero = never) gates validity (valid iff zero or
// now < RetiredAt).
type OperatorTokenDefRow struct {
	DefID            string    `json:"def_id"`
	Name             string    `json:"name"`
	TenantID         string    `json:"tenant_id"`
	Subject          string    `json:"subject"`
	TokenHash        string    `json:"-"` // never serialised to wire/log
	AllowedScopes    []string  `json:"allowed_scopes"`
	CreatedAt        time.Time `json:"created_at"`
	CreatedByAgentID string    `json:"created_by_agent_id,omitempty"`
	CreatedByRunID   string    `json:"created_by_run_id,omitempty"`
	RotatedFrom      string    `json:"rotated_from,omitempty"`
	RetiredAt        time.Time `json:"retired_at,omitempty"`
	// ExpiresAt (zero = never) is a lifetime fixed at mint. Unlike RetiredAt
	// it is never moved afterwards: a rotation copies it, so rotating cannot
	// extend a token's life.
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	// RestrictionsJSON is the token's restrictions record (auth.Restrictions)
	// as JSON, "" for none. The store keeps it opaque: what a restriction
	// means is the auth layer's business, and this package imports nothing of
	// the runtime. Like the expiry it is fixed at mint and copied by a
	// rotation.
	RestrictionsJSON string `json:"-"`
	// IssuedByGate names the auth gate that issued the token for a person it
	// verified (RFC FA §7); "" for a token an operator or tenant minted. Fixed
	// at mint, so strict mode can tell a gate-issued user token apart.
	IssuedByGate string `json:"issued_by_gate,omitempty"`
	// Authority is how the token's scopes are decided (RFC EY §8): "" for a
	// frozen token, whose AllowedScopes are its ceiling, or "inherit" for a
	// per-user token whose ceiling is re-derived from its user's CURRENT
	// access_mode on every request (AllowedScopes then records only what the
	// user held at mint). Fixed at mint and copied by a rotation. The store
	// keeps it opaque; the auth layer refuses a value it does not know.
	Authority string `json:"authority,omitempty"`
	// OAuthClient and OAuthFamily name the app sign-in an access token was
	// issued through (RFC FL): the OAuth client and the refresh-token family.
	// "" for every other token. Fixed at mint; a family revoke retires the
	// token, and the auth layer refuses it once the client is gone.
	OAuthClient string `json:"oauth_client,omitempty"`
	OAuthFamily string `json:"oauth_family,omitempty"`
}

// ValidAt reports whether the row authenticates at t: not retired (or still
// inside its rotation grace) and not expired. The one rule every reader of a
// token's validity uses.
func (r OperatorTokenDefRow) ValidAt(t time.Time) bool {
	return t.Before(r.ValidUntil())
}

// ValidUntil is the instant the row stops authenticating: the earlier of
// RetiredAt and ExpiresAt. A row with neither is valid until farFuture.
func (r OperatorTokenDefRow) ValidUntil() time.Time {
	until := tokenFarFuture
	if !r.RetiredAt.IsZero() && r.RetiredAt.Before(until) {
		until = r.RetiredAt
	}
	if !r.ExpiresAt.IsZero() && r.ExpiresAt.Before(until) {
		until = r.ExpiresAt
	}
	return until
}

// tokenFarFuture stands for "never" in ValidUntil. Year 9999 is the largest
// value both backends and JSON round-trip.
var tokenFarFuture = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// ClientDefRow is one version of a runtime-registered app client. TenantID ""
// is a client an admin registered for every tenant. Definition is the
// client's JSON (the auth.clients entry shape); the auth layer validates it.
type ClientDefRow struct {
	DefID           string
	Name            string
	TenantID        string
	Version         int
	Definition      string
	ContentSHA256   string
	Description     string
	CreatedAt       time.Time
	CreatedBy       string
	CreatedByTenant string
	RetiredAt       time.Time
}

// OAuthCodeRow is one authorization code (RFC FL §2): what it is bound to and
// whether it was used. CodeHash is the SHA-256 of the code; the code itself
// is never stored.
type OAuthCodeRow struct {
	CodeHash      string
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	TenantID      string
	Subject       string
	Gate          string
	AMR           []string
	// SessionHash is the Web UI session that approved the code.
	SessionHash string
	// ScopeCap and RestrictionsJSON are the approving session's scopes and
	// restrictions (with the client's restrictions folded in): no token the
	// sign-in mints may exceed them.
	ScopeCap         []string
	RestrictionsJSON string
	CreatedAt        time.Time
	ExpiresAt        time.Time
	ConsumedAt       time.Time
	// FamilyID is the refresh-token family the exchange created; "" until
	// the code is used.
	FamilyID string
	// OIDCScope is an OpenID Connect sign-in's granted scopes, space
	// separated ("openid email ..."), and Nonce the relying party's nonce
	// for the id_token (RFC ID part C). Both "" for a plain OAuth sign-in.
	OIDCScope string
	Nonce     string
	// IssuingGate: as OAuthFamilyRow.IssuingGate.
	IssuingGate string
}

// OAuthFamilyListMax bounds OAuthFamilyList: a person signs in to a handful
// of apps, and an expired family is deleted by OAuthDeleteExpired.
const OAuthFamilyListMax = 500

// OAuthFamilyRow is one app sign-in: a user signed in to a client, and every
// refresh token that sign-in rotated through.
type OAuthFamilyRow struct {
	FamilyID          string
	ClientID          string
	TenantID          string
	Subject           string
	Gate              string
	AMR               []string
	ScopeCap          []string
	RestrictionsJSON  string
	CreatedAt         time.Time
	LastUsedAt        time.Time
	IdleExpiresAt     time.Time
	AbsoluteExpiresAt time.Time
	RevokedAt         time.Time
	RevokeReason      string
	// ClientConfidential records that the sign-in was made by a confidential
	// client (RFC ID part C): its refresh needs a confidential client still,
	// never one later turned public.
	ClientConfidential bool
	// OIDCScope is the granted scopes of an OpenID Connect sign-in (RFC ID
	// part C), "" for a plain OAuth one. Recorded at the exchange, so the
	// sign-in never mints a loomcycle API bearer whatever its client's
	// setting becomes.
	OIDCScope string
	// IssuingGate is the gate that issued the token the approving session was
	// opened with, "" when it was opened another way, the token came from no
	// gate, or the row is older than the column. Gate is then the gate the
	// token was pasted at.
	IssuingGate string
}

// OIDCAlgES256 is the algorithm whose keys are in the store's first signing
// key table; every other one's share a second.
const OIDCAlgES256 = "ES256"

// OIDCSigningKeyRow is one id_token signing key (RFC ID part C), runtime-wide.
// Alg is its JOSE algorithm. PublicJWK is the public half as a JWK (what JWKS serves);
// PrivateSealed is the private half sealed under LOOMCYCLE_SECRET_KEY, as
// the JSON of a credential.Sealed. A key signs from ActiveAt until a newer
// key's ActiveAt, and is published before and after that window.
type OIDCSigningKeyRow struct {
	Alg           string
	KID           string
	PublicJWK     string
	PrivateSealed string
	CreatedAt     time.Time
	ActiveAt      time.Time
	// Generation numbers an algorithm's keys in the order they were made, unique: two
	// replicas rotating at once both try the next one and only one row is
	// written, so a rotation mints one key.
	Generation int64
}

// OAuthRefreshRow is one refresh token, by its SHA-256.
type OAuthRefreshRow struct {
	TokenHash string
	FamilyID  string
	CreatedAt time.Time
	UsedAt    time.Time
}

// UISessionRow is one Web UI login session (RFC FA §5).
//
// The credential the session was created from is never stored. CredKind and
// CredRef name where to find it again (a minted token's def id, a config
// principal's id, or the legacy secret), and CredMAC is an HMAC keyed by the
// session id itself over that credential's current hash — so the auth layer can
// tell on every request that the credential still exists and is the same one,
// while a reader of this table, who never sees a session id, learns nothing it
// could test a guess against.
type UISessionRow struct {
	SessionHash string
	TenantID    string
	Subject     string
	// Gate is the configured gate the person logged in through.
	Gate string
	// AMR lists the authentication methods the gate used (RFC 8176 style).
	AMR      []string
	CredKind string
	CredRef  string
	CredMAC  string
	// UAHash and IPHash are keyed by the session id as well: the first checks
	// that the browser presenting the cookie is the one that logged in, the
	// second is recorded only.
	UAHash            string
	IPHash            string
	CreatedAt         time.Time
	LastSeenAt        time.Time
	IdleExpiresAt     time.Time
	AbsoluteExpiresAt time.Time
	// RevokedAt is zero for a session that has not been ended.
	RevokedAt time.Time
	// AuthTime is when the person last authenticated as the gate reported
	// it (an OIDC auth_time); zero when the gate could not say, which no
	// re-authentication check counts as recent.
	AuthTime time.Time
}

// OperatorTokenDefNameSummary is one row of the names listing — no
// secret material, suitable for GET /v1/_operatortokendef/names.
//
// There is one summary per (tenant, name), not per name: a per-user ("u-")
// name repeats across tenants, and a retired operator name can be reused in
// another tenant. CurrentDefID is how a caller acts on the row — a per-user
// name cannot be rotated or retired by name.
type OperatorTokenDefNameSummary struct {
	Name         string    `json:"name"`
	TenantID     string    `json:"tenant_id"`
	Subject      string    `json:"subject"`                  // of the newest row
	TokenCount   int       `json:"token_count"`              // including rotated/retired history
	HasCurrent   bool      `json:"has_current"`              // a non-retired, unexpired token exists
	CurrentDefID string    `json:"current_def_id,omitempty"` // the newest such token; empty when none
	LastUpdated  time.Time `json:"last_updated"`             // newest created_at for the name
}

// TokenHashMatch selects stored token_hash values by prefix: a hash matches
// when it starts with one of Prefixes (any hash, when Prefixes is empty) and
// with none of ExcludePrefixes.
type TokenHashMatch struct {
	Prefixes        []string
	ExcludePrefixes []string
}

// OperatorTokenRehashOp is one compare-and-set of OperatorTokenRehashAll:
// move DefID's token_hash from OldHash to NewHash if it still carries OldHash.
type OperatorTokenRehashOp struct {
	DefID   string
	OldHash string
	NewHash string
}

// MemoryBackendDefActiveEntry mirrors WebhookDefActiveEntry.
type MemoryBackendDefActiveEntry struct {
	Name              string    `json:"name"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// TenantID is the RFC N tenant-isolation axis (part of the
	// memory_backend_def_active PK). "" = the shared/operator/legacy tenant.
	TenantID string `json:"tenant_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2); the zero value
	// is a pointer promoted before it was recorded.
	Promoter DefPromoter `json:"promoter"`
}

// DocumentSourceDefActiveEntry mirrors MemoryBackendDefActiveEntry.
type DocumentSourceDefActiveEntry struct {
	Name              string    `json:"name"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// TenantID is the RFC N tenant-isolation axis (part of the
	// document_source_def_active PK). "" = the shared/operator/legacy tenant.
	TenantID string `json:"tenant_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2); the zero value
	// is a pointer promoted before it was recorded.
	Promoter DefPromoter `json:"promoter"`
}

// ScheduleRunStateRow is one row in schedule_run_state — the
// sweeper's runtime view of a def. Seeded when a def becomes
// active; updated after each fire.
type ScheduleRunStateRow struct {
	DefID       string    `json:"def_id"`
	LastRunAt   time.Time `json:"last_run_at,omitempty"`
	LastRunID   string    `json:"last_run_id,omitempty"`
	LastStatus  string    `json:"last_status,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
	NextRunAt   time.Time `json:"next_run_at"`
	PausedUntil time.Time `json:"paused_until,omitempty"`
	// FireCount is the lifetime count of fires recorded for this def
	// (RFC S / F36). RecordResult increments it when CountAsFire is set
	// (every real fire; NOT the disabled-skip advance). The scheduler
	// reads it after a fire to enforce ScheduledRun.MaxFires.
	FireCount int `json:"fire_count,omitempty"`
	// SlotAt is the slot the last claim took (the next_run_at it moved
	// from), ClaimedBy the replica that took it ("" outside cluster mode)
	// and ClaimedAt when. Zero before the first claim.
	SlotAt    time.Time `json:"slot_at,omitempty"`
	ClaimedBy string    `json:"claimed_by,omitempty"`
	ClaimedAt time.Time `json:"claimed_at,omitempty"`
	// FinishedAt is when the last tracked run was finished
	// (ScheduleActiveRunFinish). Zero before the first.
	FinishedAt time.Time `json:"finished_at,omitempty"`
	// CatchUpUntil is the newest slot of the backlog being drained
	// (catch_up_max): a claimed slot at or before it is a catch-up slot.
	// Zero = no backlog.
	CatchUpUntil time.Time `json:"catch_up_until,omitempty"`
	// MissedSlots is how many slots the most recent claim that dropped any
	// dropped — the part of an outage that did not run.
	MissedSlots int `json:"missed_slots,omitempty"`
}

// ScheduleActiveRun is one run a schedule started and has not finished: a
// schedule_active_runs row. A schedule can have several (catch-up, or
// overlapping slots), each finished on its own.
type ScheduleActiveRun struct {
	DefID string `json:"def_id"`
	RunID string `json:"run_id"`
	// SlotAt is the slot the run was fired for.
	SlotAt time.Time `json:"slot_at"`
	// CatchUp marks a run fired for a missed slot rather than a live one.
	CatchUp   bool      `json:"catch_up,omitempty"`
	StartedAt time.Time `json:"started_at"`
	// ClaimedBy is the replica that claimed the slot ("" outside cluster
	// mode).
	ClaimedBy string `json:"claimed_by,omitempty"`
}

// ScheduleActiveRunEnded is a tracked run whose run is over, as the
// reconciler finds it.
type ScheduleActiveRunEnded struct {
	ScheduleActiveRun
	// RunFound is false when the run row is gone (purged, or never restored);
	// RunStatus and RunError are then empty.
	RunFound  bool
	RunStatus RunStatus
	RunError  string
	// AgentID is the run's agent id, for the on_complete hooks.
	AgentID string
}

// ScheduleRunFinish is the input to ScheduleActiveRunFinish.
type ScheduleRunFinish struct {
	DefID      string
	RunID      string
	Status     string
	Error      string
	FinishedAt time.Time
}

// ScheduleSlotClaim is the input to ScheduleRunStateClaim.
type ScheduleSlotClaim struct {
	DefID string
	// Slot is the next_run_at the caller listed — the slot it wants.
	Slot time.Time
	// NextRunAt is where next_run_at moves once the slot is taken.
	NextRunAt time.Time
	ClaimedBy string
	ClaimedAt time.Time
	// CatchUpUntil is written as given: the newest slot of the backlog this
	// claim drains, or zero (NULL) when the claimed slot is a live one.
	CatchUpUntil time.Time
	// MissedSlots, when > 0, records how many slots this claim dropped. 0
	// leaves the recorded count alone.
	MissedSlots int
}

// ScheduleDueRow is the JOIN result returned by ScheduleRunStateListDue.
// The sweeper iterates these to fire each due schedule. Definition is
// the raw JSON body — the scheduler unmarshals it into its own
// merged-def shape (avoiding a cross-package dep on internal/tools/
// builtin's mergedScheduleDef).
type ScheduleDueRow struct {
	DefID      string          `json:"def_id"`
	Name       string          `json:"name"`
	Definition json.RawMessage `json:"definition"`
	NextRunAt  time.Time       `json:"next_run_at"`
	// OwnerTenantID is the def row's OWNING tenant (schedule_defs.tenant_id),
	// which can differ from the body's execution tenant. The scheduler needs it
	// for a row whose body tenant is empty: that is the operator layer only when
	// the owner is empty too; a row a tenant wrote before create stamped the
	// author's tenant into the body executes in its owner's tenant.
	OwnerTenantID string `json:"owner_tenant_id,omitempty"`
	// BootstrappedFromStatic is schedule_defs.bootstrapped_from_static: the row
	// was materialised from the operator's yaml, so its body is the operator's.
	BootstrappedFromStatic bool `json:"bootstrapped_from_static,omitempty"`
	// CatchUpUntil is schedule_run_state.catch_up_until: the newest slot of a
	// backlog being drained. Zero = none.
	CatchUpUntil time.Time `json:"catch_up_until,omitempty"`
	// CreatedAt is schedule_defs.created_at: when this version, and so the
	// author recorded in it, was written.
	CreatedAt time.Time `json:"-"`
}

// ScheduleRunResult is the input to ScheduleRunStateRecordResult.
// Bundled into a struct so the contract stays stable as we add
// fields (e.g. duration_ms in v1.1).
type ScheduleRunResult struct {
	DefID      string
	LastRunID  string
	LastStatus string // "completed" | "failed" | "cancelled" | "skipped"
	LastError  string
	LastRunAt  time.Time
	// CountAsFire increments fire_count by one when true (RFC S / F36).
	// The scheduler sets it on every real fire (any status); the
	// disabled-skip advance (advanceOnly) leaves it false so a disabled
	// schedule doesn't consume its max_fires budget.
	CountAsFire bool
}

// EvaluationRow is one row in the evaluations table.
//
// DefID is denormalised from runs.agent_def_id at submit time —
// captures which version of the agent the run actually ran against.
// Empty for static-resolved runs (where the agent body came from
// cfg.Agents, not the database).
//
// Score is the required scalar (RL lingua franca). Dimensions are
// optional named axes for multi-fitness; nil = no dimensions.
// Judgement is a free-form structured payload; nil = absent.
// Rationale is natural-language reasoning for explainability + audit.
//
// EmitterRole is derived server-side from the emitter's ctx vs the
// target run's identity (parent / sibling / self / external /
// unrelated). The model NEVER supplies it.
type EvaluationRow struct {
	EvalID         string             `json:"eval_id"`
	RunID          string             `json:"run_id"`
	DefID          string             `json:"def_id,omitempty"`
	Score          float64            `json:"score"`
	Dimensions     map[string]float64 `json:"dimensions,omitempty"`
	Judgement      json.RawMessage    `json:"judgement,omitempty"`
	Rationale      string             `json:"rationale,omitempty"`
	EmitterRole    string             `json:"emitter_role"`
	EmitterAgentID string             `json:"emitter_agent_id,omitempty"`
	EmitterRunID   string             `json:"emitter_run_id,omitempty"`
	CreatedAt      time.Time          `json:"created_at"`
}

// AggregateOpts is the parameter struct for EvaluationAggregate.
type AggregateOpts struct {
	// IncludeLineage walks parent_def_id chain depth-first and
	// includes ancestors' evaluations in the aggregate. Retired
	// ancestors are included; the caller can filter post-hoc.
	IncludeLineage bool

	// Tenant confines the aggregate to evaluations of one tenant's runs.
	Tenant EvaluationTenantFilter
}

// EvaluationTenantFilter confines an evaluation read to the evaluations of
// one tenant's runs. An evaluation has no tenant column: it belongs to the
// tenant of the run it scores. A def_id does not confine on its own either,
// because a shared ("") def is run, and so scored, from every tenant.
//
// The zero value reads every tenant's evaluations (the operator view). A
// confined read skips an evaluation whose run row is gone: with no run there
// is no owner to check, so it fails closed.
type EvaluationTenantFilter struct {
	Confined bool
	TenantID string
}

// AggregateResult is the output of EvaluationAggregate.
//
// Count is the total evaluation row count contributing to the
// statistics (post-lineage-walk when IncludeLineage is true).
// Score aggregates the scalar field. Dimensions is keyed by the
// dimension name the evaluations supplied (only dimensions present
// in at least one row appear). ByEmitterRole breaks aggregates by
// role string. LineageIncluded echoes the option for caller-side
// assertion.
type AggregateResult struct {
	DefID           string                `json:"def_id"`
	Count           int                   `json:"count"`
	Score           ScoreStats            `json:"score"`
	Dimensions      map[string]ScoreStats `json:"dimensions,omitempty"`
	ByEmitterRole   map[string]ScoreStats `json:"by_emitter_role,omitempty"`
	LineageIncluded bool                  `json:"lineage_included"`
}

// ScoreStats is the summary-stats bundle used inside AggregateResult.
// All fields zero when Count is zero (an empty aggregate is a
// well-defined "no evaluations submitted yet" response, NOT an error).
type ScoreStats struct {
	Mean   float64 `json:"mean"`
	Median float64 `json:"median"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
	Latest float64 `json:"latest"`
	Count  int     `json:"count"`
}

// ErrAgentDefParentNotFound is returned by AgentDefCreate when the
// caller supplied a parent_def_id that doesn't exist. Distinct from
// ErrNotFound so the tool layer can surface "your fork parent
// vanished" with a clean code.
var ErrAgentDefParentNotFound = &SubstrateError{Code: "parent_not_found", Msg: "agent_def: parent_def_id does not exist"}

// ErrSkillDefParentNotFound mirrors ErrAgentDefParentNotFound for
// the SkillDef substrate.
var ErrSkillDefParentNotFound = &SubstrateError{Code: "parent_not_found", Msg: "skill_def: parent_def_id does not exist"}

// ErrTeamDefParentNotFound mirrors ErrSkillDefParentNotFound for
// the TeamDef substrate.
var ErrTeamDefParentNotFound = &SubstrateError{Code: "parent_not_found", Msg: "team_def: parent_def_id does not exist"}

// ErrHookDefParentNotFound mirrors ErrTeamDefParentNotFound for the HookDef
// substrate.
var ErrHookDefParentNotFound = &SubstrateError{Code: "parent_not_found", Msg: "hook_def: parent_def_id does not exist"}

// ErrMCPServerDefParentNotFound mirrors the AgentDef + SkillDef
// pattern for the v0.9.x MCPServerDef substrate.
var ErrMCPServerDefParentNotFound = &SubstrateError{Code: "parent_not_found", Msg: "mcp_server_def: parent_def_id does not exist"}

// ErrScheduleDefParentNotFound mirrors the AgentDef + SkillDef +
// MCPServerDef pattern for the v1.x RFC E ScheduleDef substrate.
var ErrScheduleDefParentNotFound = &SubstrateError{Code: "parent_not_found", Msg: "schedule_def: parent_def_id does not exist"}

// ErrA2AServerCardDefParentNotFound mirrors the ScheduleDef pattern
// for the v1.x RFC G A2AServerCardDef substrate.
var ErrA2AServerCardDefParentNotFound = &SubstrateError{Code: "parent_not_found", Msg: "a2a_server_card_def: parent_def_id does not exist"}

// ErrA2AAgentDefParentNotFound mirrors the ScheduleDef pattern for
// the v1.x RFC G A2AAgentDef substrate.
var ErrA2AAgentDefParentNotFound = &SubstrateError{Code: "parent_not_found", Msg: "a2a_agent_def: parent_def_id does not exist"}

// ErrWebhookDefParentNotFound mirrors the A2AAgentDef pattern for the
// v1.x RFC H WebhookDef substrate.
var ErrWebhookDefParentNotFound = &SubstrateError{Code: "parent_not_found", Msg: "webhook_def: parent_def_id does not exist"}

// ErrMemoryBackendDefParentNotFound mirrors the WebhookDef pattern for
// the v1.x RFC I MR-3a MemoryBackendDef substrate.
var ErrMemoryBackendDefParentNotFound = &SubstrateError{Code: "parent_not_found", Msg: "memory_backend_def: parent_def_id does not exist"}

// ErrDocumentSourceDefParentNotFound mirrors the MemoryBackendDef pattern
// for the DocumentSourceDef substrate.
var ErrDocumentSourceDefParentNotFound = &SubstrateError{Code: "parent_not_found", Msg: "document_source_def: parent_def_id does not exist"}

// ErrAgentDefImmutable is returned by store-layer assertions if
// someone tries to UPDATE an agent_defs row's definition column.
// Append-only invariant. The adapter's contract test pins this.
var ErrAgentDefImmutable = &SubstrateError{Code: "immutable", Msg: "agent_def: rows are append-only; create a new version"}

// ---- Interruption (v0.8.16) -----------------------------------------

// Interrupt kind / status / resolved-by enum values. v0.8.16 only
// uses kind=question; future values land here as additive enum
// extensions.
const (
	InterruptKindQuestion = "question"

	InterruptStatusPending   = "pending"
	InterruptStatusResolved  = "resolved"
	InterruptStatusTimedOut  = "timed_out"
	InterruptStatusCancelled = "cancelled"
	// InterruptStatusDeclined is terminal like cancelled, but semantically
	// distinct (RFC BH P2): the operator declined to answer a pending
	// question so the agent should PROCEED without input — not an error.
	// The waiting Question tool maps it to a NON-error tool_result, whereas
	// cancelled (run-cancel / timeout) maps to an error result.
	InterruptStatusDeclined = "declined"

	InterruptPriorityLow    = "low"
	InterruptPriorityNormal = "normal"
	InterruptPriorityHigh   = "high"

	// ResolvedBy attribution values. The set is open at the type
	// level (TEXT column) but semantically closed — these are the
	// values loomcycle itself writes. External admin tooling may
	// invent its own (e.g. "claude_code") and that's allowed.
	InterruptResolvedByWebUI       = "webui"
	InterruptResolvedByMCP         = "mcp"
	InterruptResolvedByCLI         = "cli"
	InterruptResolvedByAPI         = "api"
	InterruptResolvedByTimeout     = "timeout"
	InterruptResolvedByAgentCancel = "agent_cancel"
	// A channel hook's ask left pending by a worker that is gone, cancelled
	// when the message is claimed again (and asked afresh).
	InterruptResolvedByHookRestart = "hook_restart"
)

// MintInterruptID returns a fresh interrupt_id that's monotonic-by-
// create-time AND globally unique. Format:
// "intr_<16-hex unixNanos><8-hex rand>" — 24 hex chars after the
// prefix. Mirrors MintChannelMessageID / MintSampleID; same lex-
// sortable invariant through year 2262.
func MintInterruptID(t time.Time) string {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	return fmt.Sprintf("intr_%016x%s", uint64(t.UnixNano()), hex.EncodeToString(buf[:]))
}

// InterruptRow is one row in the `interrupts` table. Caller supplies
// InterruptID + RunID + Kind + (kind-specific fields); the store
// fills CreatedAt and (on resolve / finish) ResolvedAt + ResolvedBy.
//
// user_id / agent_id / agent_name are denormalised at create time
// from the run identity so listing queries don't need a JOIN. The
// caller MUST stamp them — the store never JOINs.
//
// Options and AnswerMeta are JSON-encoded blobs. For kind=question,
// Options is a JSON array of strings (NULL = free-text). AnswerMeta
// is kind-discriminated extra resolve data (NULL for v0.8.16
// question — the scalar Answer field carries everything).
type InterruptRow struct {
	InterruptID string          `json:"interrupt_id"`
	RunID       string          `json:"run_id"`
	Kind        string          `json:"kind"`
	Status      string          `json:"status"`
	Question    string          `json:"question,omitempty"`
	Options     json.RawMessage `json:"options,omitempty"`
	ContextData string          `json:"context_data,omitempty"`
	Priority    string          `json:"priority"`
	Answer      string          `json:"answer,omitempty"`
	AnswerMeta  json.RawMessage `json:"answer_meta,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
	ExpiresAt   time.Time       `json:"expires_at,omitempty"` // zero = no expiry
	ResolvedAt  time.Time       `json:"resolved_at,omitempty"`
	ResolvedBy  string          `json:"resolved_by,omitempty"`
	UserID      string          `json:"user_id,omitempty"`
	AgentID     string          `json:"agent_id,omitempty"`
	AgentName   string          `json:"agent_name,omitempty"`
	// AllowOther (RFC HG): with Options, the resolve paths also accept an
	// answer of the person's own. Meaningless without Options.
	AllowOther bool `json:"allow_other,omitempty"`
	// Recommended (RFC IQ): how much the agent recommends an option, by the
	// option's text, above 0.0 up to 1.0; an option not in it is unmarked.
	// Display only: nothing may read it as an answer or an approval.
	Recommended map[string]float64 `json:"recommended,omitempty"`
	// WalkPause is set on a question a team walk asks while it is paused.
	WalkPause *WalkPause `json:"walk_pause,omitempty"`
}

// OptionList decodes a question's options. Nil, with no error, for a
// free-text question (no options, or an empty list).
func (r InterruptRow) OptionList() ([]string, error) {
	if len(r.Options) == 0 || string(r.Options) == "null" {
		return nil, nil
	}
	var opts []string
	if err := json.Unmarshal(r.Options, &opts); err != nil {
		return nil, fmt.Errorf("interrupt %s: options: %w", r.InterruptID, err)
	}
	return opts, nil
}

// RecommendedJSON is Recommended as both stores keep it: a JSON object, or
// nil (a NULL column) for a question with no levels.
func (r InterruptRow) RecommendedJSON() (json.RawMessage, error) {
	if len(r.Recommended) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(r.Recommended)
	if err != nil {
		return nil, fmt.Errorf("interrupt %s: recommended: %w", r.InterruptID, err)
	}
	return b, nil
}

// SetRecommendedJSON reads Recommended back from its column; empty is none.
func (r *InterruptRow) SetRecommendedJSON(b json.RawMessage) error {
	if len(b) == 0 {
		return nil
	}
	if err := json.Unmarshal(b, &r.Recommended); err != nil {
		return fmt.Errorf("interrupt %s: recommended: %w", r.InterruptID, err)
	}
	return nil
}

// ErrInterruptAlreadyTerminal is returned by InterruptResolve /
// InterruptFinish when the row is already in a terminal status
// (resolved / timed_out / cancelled). Distinct from ErrNotFound:
// the row exists, but the resolve / finish race lost. The tool
// layer maps this to HTTP 409 Conflict.
var ErrInterruptAlreadyTerminal = &SubstrateError{Code: "already_terminal", Msg: "interrupt: already resolved, timed out, or cancelled"}

// SubstrateError envelopes substrate-specific errors so the tool
// layer can pattern-match on Code. Mirror of MemoryError /
// ChannelError shape.
type SubstrateError struct {
	Code string
	Msg  string
}

func (e *SubstrateError) Error() string { return e.Msg }

// ErrNotFound is returned when a session or run ID isn't in the store.
type ErrNotFound struct {
	Kind string // "session" | "run"
	ID   string
}

func (e *ErrNotFound) Error() string { return e.Kind + " not found: " + e.ID }

// NotFound reports that the error is a missing row. A package below the store
// (internal/credential) recognises a miss by this method, since it cannot
// import the store to name the type.
func (*ErrNotFound) NotFound() bool { return true }

// ErrRunLive is DeleteRunSet's refusal: RunID is a run the delete may not
// remove yet. Outside is false for a run in the set that is still running,
// awaiting input, paused or pausing; true for a run OUTSIDE the set whose
// parent is in it (the tree gained a child after it was collected).
type ErrRunLive struct {
	RunID   string
	Outside bool
}

func (e *ErrRunLive) Error() string {
	if e.Outside {
		return "run " + e.RunID + " was started under this tree while it was being deleted; retry"
	}
	return "run " + e.RunID + " is still live (running, awaiting input, or paused); cancel it first"
}

// RunSetDeletion is what DeleteRunSet removed, one count per table.
type RunSetDeletion struct {
	Runs              int
	Events            int
	Sessions          int
	SessionEmbeddings int
	Interrupts        int
	Evaluations       int
	MemoryPending     int
	ReviewVerdicts    int
	// RemovedSessionIDs are the sessions that went, sorted. The caller needs
	// them to clean up what is keyed by session outside these tables.
	RemovedSessionIDs []string
}

// RunDeletable reports whether DeleteRunSet may remove a run in this stored
// state: it is finished, or a draft that never started, AND its pause state
// is the resting one. Both backends decide with this one function, on the
// columns as read under the delete's own lock.
//
// It names what is deletable and refuses the rest, so it fails closed: a
// status this build does not know, a pause state it does not know, and a NULL
// in either column (passed as "") all read as live.
func RunDeletable(status, pauseState string) bool {
	if pauseState != PauseStateRunning {
		return false
	}
	return RunStatus(status) == RunConfigured || IsTerminalRunStatus(RunStatus(status))
}

// DedupIDs returns ids without empties and repeats, order kept.
func DedupIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// ErrConflict is returned by inserts that collide with an existing
// primary key. Used by SnapshotCreate so a caller doing
// captureOrSkip can distinguish "row already there" from a deeper
// DB error. Kind is "snapshot" for now; future tables that need
// the same shape can reuse this type with their own kind.
type ErrConflict struct {
	Kind string
	ID   string
}

func (e *ErrConflict) Error() string { return e.Kind + " already exists: " + e.ID }

// ErrDuplicateIdempotencyKey is returned by CreateRun when the supplied
// RunIdentity.IdempotencyKey collides with an existing run's key (RFC H
// Decision 10 "Layer 2" durable dedup), or its DeliveryAltKey with an
// existing run's delivery_alt_key. The caller is expected to look
// the existing run up via RunByIdempotencyKey and return it rather than
// treating this as a failure. It is a sentinel (errors.Is-comparable),
// distinct from *ErrConflict whose Kind/ID vary per call.
var ErrDuplicateIdempotencyKey = errors.New("duplicate idempotency_key")

// ErrRunNotConfigured is returned by the draft operations (RFC DI D5) when the
// run exists but is not in status "configured" — it has started, or it never
// was a draft. A sentinel (errors.Is-comparable), distinct from ErrNotFound.
var ErrRunNotConfigured = errors.New("run is not configured")

// ErrRunNotQueued is returned by StartQueuedRun when the run is no longer
// waiting for a slot: it was cancelled (or failed at a restart) meanwhile.
var ErrRunNotQueued = errors.New("run is not queued")

// QueuedRun is a queued row a restart found (ListQueuedRuns): the run and the
// request it was queued with. Input is nil when none was recorded — the run
// was queued by an older build, carried secrets with no key to seal them, or
// was a no-trace run — and the run cannot be started again.
type QueuedRun struct {
	Run   Run
	Input json.RawMessage
}

// ErrDraftChanged is returned by StartConfiguredRun when the run is still a
// draft but its draft is no longer the one the start was built from — it was
// edited while the start waited. The draft is left as edited.
var ErrDraftChanged = errors.New("the draft changed since this start read it")

// SnapshotRow is the persisted shape of one snapshots row, used by
// SnapshotCreate/Get. The JSONContent is the full envelope per the
// pause-resume-snapshot RFC § "Wire surface"; the store treats it
// as an opaque blob (validation happens at the snapshot package
// layer before insert).
type SnapshotRow struct {
	ID            string
	CreatedAt     time.Time
	Label         string
	SchemaVersion int
	ByteSize      int64
	JSONContent   []byte
}

// SnapshotListEntry is the metadata-only projection returned by
// SnapshotList. Excludes JSONContent so the list endpoint stays
// cheap when there are hundreds of snapshots in the table.
type SnapshotListEntry struct {
	ID            string
	CreatedAt     time.Time
	Label         string
	SchemaVersion int
	ByteSize      int64
}

// AgentDefActiveEntry is one row in the agent_def_active table —
// returned by SnapshotReadAgentDefActive for snapshot capture.
// Pairs an agent name with the def_id currently promoted to active.
type AgentDefActiveEntry struct {
	Name              string    `json:"name"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// TenantID is the RFC N tenant-isolation axis (part of the
	// agent_def_active PK). "" = the shared/operator/legacy tenant.
	TenantID string `json:"tenant_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2); the zero value
	// is a pointer promoted before it was recorded.
	Promoter DefPromoter `json:"promoter"`
}

// MemorySnapshotEntry is one memory row enriched with its scope +
// scope_id columns. Returned by SnapshotReadMemory so the snapshot
// envelope can serialise rows without an additional lookup per row.
type MemorySnapshotEntry struct {
	// TenantID is the row's isolation axis (RFC BL). "" is the
	// shared/legacy tenant; older snapshots that predate the column
	// carry no tenant and restore as "".
	TenantID string      `json:"tenant_id,omitempty"`
	Scope    MemoryScope `json:"scope"`
	ScopeID  string      `json:"scope_id"`
	MemoryEntry
}

// ChannelCursorEntry is one row in the channel_cursors table —
// returned by SnapshotReadChannelCursors for snapshot capture. The
// cursor field is the opaque string form ack'd by the subscriber.
type ChannelCursorEntry struct {
	Channel  string      `json:"channel"`
	TenantID string      `json:"tenant_id,omitempty"`
	Scope    MemoryScope `json:"scope"`
	ScopeID  string      `json:"scope_id"`
	// Subscriber is "" for the shared cursor (ChannelSharedSubscriber).
	// ChannelListCursorsForScope reports shared cursors only.
	Subscriber string    `json:"subscriber,omitempty"`
	Cursor     string    `json:"cursor"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// ClientSecretRow is one secret of a confidential ClientDef (RFC ID part C).
// SecretHash is the hex SHA-256 of the secret, which is 256 random bits and
// never stored. ExpiresAt zero is a secret with no end; a rotation sets the
// older ones' end to the overlap's.
type ClientSecretRow struct {
	ClientID   string
	SecretHash string
	CreatedAt  time.Time
	ExpiresAt  time.Time
	CreatedBy  string
}
