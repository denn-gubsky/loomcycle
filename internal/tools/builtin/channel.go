package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
	"github.com/denn-gubsky/loomcycle/internal/teamspec"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// ChannelMaxValueBytes is the cap the server puts on one channel message, on
// every surface that publishes. 64 KiB: a message is a notification or a
// work item, and a larger payload belongs in a document or a file it names.
const ChannelMaxValueBytes = 64 << 10

// Channel is the v0.8.4 built-in tool — persistent inter-agent
// message bus. Five operations dispatched off the `op` field:
//
//	publish        — append a message; ACL gated by yaml channels.publish
//	subscribe      — drain up to N new messages; auto-commits the previous batch's cursor
//	ack            — explicitly commit a cursor (crash-safety: commit BEFORE next read)
//	peek           — non-consuming read; never advances cursor
//	release        — hand the oldest N HELD messages to subscribers (hold: channels)
//	list_channels  — informational; reports the agent's publish/subscribe allowlists
//
// scope_id is RESOLVED SERVER-SIDE based on the agent's run context
// (same shape as Memory's scope resolution — model picks the SCOPE,
// loomcycle picks the SCOPE_ID):
//
//   - scope=agent → yaml agent name from tools.AgentName(ctx)
//   - scope=user  → user_id from tools.RunIdentity(ctx)
//   - scope=global→ fixed "" (one shared cursor for the channel)
//
// The scope comes from the per-channel operator declaration
// (cfg.Channels[name].Scope) — agents do NOT pick scope at publish/
// subscribe time. This is what makes ACLs enforceable: an agent that
// can subscribe to channel X always reads it under the same
// (scope, scope_id) tuple regardless of how it phrases the call.
type Channel struct {
	// Store is the persistence backend. Required.
	Store store.Store

	// Bus is the in-process notification bus. Required when
	// long-poll subscribe is desired; nil disables the long-poll
	// path (subscribe returns immediately with whatever's in
	// storage).
	Bus *channels.Bus

	// Scheduler arms timers for deferred publishes (v0.8.6). When
	// the model passes `deliver_at` in the future, the tool stores
	// the message immediately + asks the scheduler to fire
	// Bus.Notify(channel) at visible_at. Nil scheduler = deferred
	// publishes still land in storage but long-poll subscribers
	// wake only on their periodic budget (no in-process latency
	// optimisation).
	Scheduler *channels.Scheduler

	// MaxValueBytes caps a single publish's payload size (the server sets
	// ChannelMaxValueBytes). 0 = no cap.
	MaxValueBytes int

	// LongPollCapMS caps the operator-allowed long-poll budget in
	// milliseconds (i.e., the largest wait_ms an agent may request).
	// 0 disables long-poll entirely (subscribe always returns
	// immediately). Sourced from LOOMCYCLE_CHANNELS_LONGPOLL_CAP_MS.
	LongPollCapMS int

	// PoolStatsFn, when non-nil, returns the current pgxpool
	// connection stats (total, acquired, idle). Captured by
	// readWithRetry just before the post-notify re-read so the
	// subscribe-empty race diagnostic log can correlate retry fires
	// with pool exhaustion or connection-reuse anomalies.
	//
	// Wired by main.go when the configured store is a Postgres store
	// (via type assertion on store.Store). SQLite + test builds leave
	// it nil; the diagnostic log path then reports zeros for the pool
	// fields and the retry behavior is unchanged.
	PoolStatsFn func() (total, acquired, idle int32)

	// Writer writes each message and decides, from the channel's definition
	// as it stands at the write, whether it is delivered, held or deferred.
	// Wired to the server's channel writer; without one (a tool built for a
	// unit test), writes go to Store directly under the run's channel policy.
	Writer channels.Writer

	// Catalog returns the declared channels, for a caller whose ctx policy
	// carries none. A run's policy always carries its catalog; the planes
	// that call this tool on an operator's behalf (the MCP `channel` tool)
	// stamp publish / subscribe grants with no catalog, and every channel
	// then read as "not declared". Wired by the server; it resolves in the
	// ctx principal's tenant, and the grants and the `publisher: system`
	// refusal apply exactly as for a run.
	Catalog func(ctx context.Context) map[string]tools.ChannelDef

	// truncWarned dedupes the F22 wait_ms-truncation advisory to once per
	// channel name (per process). A subscriber whose wait_ms exceeds
	// LongPollCapMS re-subscribes every cap interval, so logging on every
	// subscribe would spam. Keyed by channel name; zero-value ready (the
	// Channel tool is always used by pointer, so the sync.Map is never copied).
	truncWarned sync.Map
}

// shouldWarnTruncation reports whether a wait_ms truncation on `channel` should
// be logged now — true only the FIRST time per channel (per process), so the
// F22 advisory does not spam on every re-subscribe. Concurrency-safe.
func (c *Channel) shouldWarnTruncation(channel string) bool {
	_, dup := c.truncWarned.LoadOrStore(channel, struct{}{})
	return !dup
}

const channelDescription = `Persistent inter-agent message bus. ` +
	`Publish JSON payloads to a named channel; subscribe to drain new messages — subscribe moves your committed cursor past what it returns (at-most-once); to commit only after processing, see the Channel help. ` +
	`Operations: publish, subscribe, ack, peek, release, list_channels, await, broadcast. ` +
	`Channel ACLs are operator-configured; the tool refuses ops on channels not in this agent's publish/subscribe allowlists. ` +
	`Scope (agent / user / global) is set by the operator per channel; cursor isolation matches that scope. ` +
	`await is a fan-in barrier across MULTIPLE channels (wait for any / all / at_least N messages, or a timeout) — the complement to ` +
	`Agent.parallel_spawn (which joins sub-agents); use await to join independent producers (scheduler / webhook / separately-spawned agents). ` +
	`await is non-committing (detection only) — it never advances cursors, so subscribe/ack exactly what you process. ` +
	`broadcast is the symmetric fan-OUT: publish one payload to MULTIPLE channels in a single call (e.g. ping N workers to start). ` +
	`Both await and broadcast cap at 32 channels and refuse the whole op if any channel fails its ACL (no partial broadcast). ` +
	`A channel the operator declared hold: stores publishes without delivering them; release hands over the oldest count (default 1) ` +
	`so a workflow wired through that channel can be single-stepped. release needs the PUBLISH allowlist — it completes a publish. ` +
	`A channel that carries hooks has each publish checked before any reader sees it (publish returns awaiting_hooks): ` +
	`the operator's hooks may deliver it, rewrite it, or drop it, and delivery order may differ from publish order. ` +
	`A team's own agent (one declared inside the team) names a channel the team declares for itself as ./<name>, once ./<name> is in its publish / subscribe allowlist; ` +
	`no other agent can reach such a channel. ` +
	`listen asks the runtime to read a channel for this run: its messages arrive as a turn of their own, marked as data from their publisher, not instructions; ` +
	`with wake, a message also starts a turn while the run waits for its operator; without it, messages come with the next turn. ` +
	`listen needs the channel in this agent's channels.listen allowlist and the operator's channel_listen switch, and only a top-level run listens. ` +
	`Do not also subscribe to a channel you listen to: you would read each message twice. unlisten stops.`

const channelInputSchema = `{
  "type": "object",
  "properties": {
    "op":           {"type": "string", "enum": ["publish","subscribe","ack","peek","release","list_channels","await","broadcast","listen","unlisten"], "description": "Which operation to perform."},
    "channel":      {"type": "string", "description": "The channel name (required for publish/subscribe/ack/peek/listen/unlisten)."},
    "channels":     {"type": "array", "items": {"type": "string"}, "description": "await + broadcast (max 32 channels). await resolves each under the SUBSCRIBE allowlist (fan-in); broadcast under the PUBLISH allowlist (fan-out)."},
    "mode":         {"type": "string", "enum": ["any","all","at_least"], "description": "Await only: any = ≥1 channel has a message; all = every channel has ≥1; at_least = total messages across channels ≥ n. Default any."},
    "n":            {"type": "integer", "description": "Await only: the threshold for mode=at_least (required, >0 for that mode)."},
    "value":        {"description": "publish / broadcast: the JSON payload to append (broadcast sends the same payload to every named channel)."},
    "ttl":          {"type": "integer", "description": "publish / broadcast: per-message TTL in seconds. Absent = channel default."},
    "deliver_at":   {"type": "string", "description": "publish / broadcast (optional): RFC3339 timestamp at which the message becomes deliverable. Absent or in the past = immediate. TTL counts from publish time, NOT deliver_at — size the TTL to cover both the deferral window AND the desired visibility window."},
    "from_cursor":  {"type": "string", "description": "Subscribe/peek only: read starting after this cursor. Absent = subscribe: after the last committed cursor; peek: from the oldest message. \"cur_0\" = replay from oldest."},
    "max_messages": {"type": "integer", "description": "Subscribe/peek only: max messages to return (default 10, cap 100)."},
    "wait_ms":      {"type": "integer", "description": "Subscribe / await: how long to wait in ms — subscribe for a message to arrive, await for its condition to hold. 0 = return immediately. Capped by operator config."},
    "cursor":       {"type": "string", "description": "Ack only: the cursor to commit (must be >= currently committed)."},
    "count":        {"type": "integer", "description": "Release only: how many held messages to hand over, oldest first. Default 1."},
    "wake":         {"type": "boolean", "description": "Listen only: a message on the channel starts a turn while the run waits for its operator. Without it, messages come with the run's next turn. Listening again changes only this."},
    "from":         {"type": "string", "enum": ["now","oldest"], "description": "Listen only: start after the newest message the channel holds now (default), or from the oldest it still holds."}
  },
  "required": ["op"],
  "additionalProperties": false
}`

type channelInput struct {
	Op          string          `json:"op"`
	Channel     string          `json:"channel,omitempty"`
	Channels    []string        `json:"channels,omitempty"` // await: fan-in set
	Mode        string          `json:"mode,omitempty"`     // await: any|all|at_least
	N           int             `json:"n,omitempty"`        // await: threshold for at_least
	Value       json.RawMessage `json:"value,omitempty"`
	TTL         int64           `json:"ttl,omitempty"`
	DeliverAt   string          `json:"deliver_at,omitempty"`
	FromCursor  string          `json:"from_cursor,omitempty"`
	MaxMessages int             `json:"max_messages,omitempty"`
	WaitMS      int             `json:"wait_ms,omitempty"`
	Cursor      string          `json:"cursor,omitempty"`
	Count       int             `json:"count,omitempty"` // release: how many held messages to hand over
	Wake        bool            `json:"wake,omitempty"`  // listen: a message may start a turn of the parked run
	From        string          `json:"from,omitempty"`  // listen: now (default) | oldest
}

// Name implements tools.Tool.
func (c *Channel) Name() string { return "Channel" }

// UsageHint implements tools.HintedTool — surfaced by Context op=guide.
func (c *Channel) UsageHint() string {
	return "Address a channel by name — its scope is fixed by the channel definition, not chosen per call. publish sends; subscribe reads AND commits; peek reads without committing. A channel must be declared and ACL-granted before use."
}

// Description implements tools.Tool.
func (c *Channel) Description() string { return channelDescription }

// InputSchema implements tools.Tool.
func (c *Channel) InputSchema() json.RawMessage { return json.RawMessage(channelInputSchema) }

// Execute implements tools.Tool. Dispatches off `op`; ACL + scope
// resolution shared across publish/subscribe/peek/ack.
func (c *Channel) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	if c.Store == nil {
		return errBusiness("Channel tool: not configured (no Store backend)", "This deployment has no channel store; do not retry."), nil
	}
	var in channelInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return errValidation(fmt.Sprintf("invalid input JSON: %s", err), "Send the input as a JSON object matching the tool schema."), nil
	}
	policy := tools.PolicyOf(ctx).Channel
	if policy.Channels == nil && c.Catalog != nil {
		policy.Channels = c.Catalog(ctx)
	}

	switch in.Op {
	case "publish":
		return c.execPublish(ctx, policy, in)
	case "subscribe":
		return c.execSubscribe(ctx, policy, in)
	case "ack":
		return c.execAck(ctx, policy, in)
	case "peek":
		return c.execPeek(ctx, policy, in)
	case "release":
		return c.execRelease(ctx, policy, in)
	case "list_channels":
		return c.execListChannels(ctx, policy)
	case "await":
		return c.execAwait(ctx, policy, in)
	case "broadcast":
		return c.execBroadcast(ctx, policy, in)
	case "listen":
		return c.execListen(ctx, policy, in)
	case "unlisten":
		return c.execUnlisten(ctx, in)
	case "":
		return errValidation("missing required field: op", "Pass `op`: one of publish, subscribe, ack, peek, release, list_channels, await, broadcast, listen, unlisten."), nil
	default:
		return errValidation(fmt.Sprintf("unknown op %q (must be one of: publish, subscribe, ack, peek, release, list_channels, await, broadcast, listen, unlisten)", in.Op), ""), nil
	}
}

// channelRefusal is a resolveChannel / checkPublishACL refusal that carries
// its category, decided where the reason is known — a missing argument, an
// undeclared channel, this agent's own allowlist, the run's scope — so every
// op reports the same kind whatever prefix it puts on the text.
type channelRefusal struct {
	msg  string
	kind func(msg, next string) tools.Result
	next string
}

func (e *channelRefusal) Error() string { return e.msg }

func refuseChannel(kind func(msg, next string) tools.Result, next, format string, args ...any) error {
	return &channelRefusal{msg: fmt.Sprintf(format, args...), kind: kind, next: next}
}

// channelFailure renders a channel refusal as a tool result, its text
// prefixed; an error of any other type is classified by errFrom.
func channelFailure(prefix string, err error) tools.Result {
	var r *channelRefusal
	if errors.As(err, &r) {
		return r.kind(prefix+r.msg, r.next)
	}
	return errFrom(prefix+err.Error(), err)
}

// resolveChannel returns the operator-declared channel def + the
// effective (scope, scope_id) tuple for THIS agent's run. side is
// "publish" or "subscribe" — used both to check the allowlist and
// to phrase refusal messages. The def's Name is the name the channel is
// stored under — for a team's own channel not the name the caller wrote —
// and is what every store and bus call uses.
func (c *Channel) resolveChannel(ctx context.Context, policy tools.ChannelPolicyValue, side, name string) (tools.ChannelDef, store.MemoryScope, string, error) {
	if name == "" {
		return tools.ChannelDef{}, "", "", refuseChannel(errValidation, "Pass `channel`: a name from op=list_channels.", "missing required field: channel")
	}
	// The spelling a team's own channels are stored under is never an address:
	// a team's own agent names one as "./<name>", and nobody else can.
	if teamspec.IsChannelName(name) {
		return tools.ChannelDef{}, "", "", refuseChannel(errPermission, "A team's own channel is named \"./<name>\", and only that team's own agents may use one.",
			"Channel tool: channel names under %q are reserved", teamspec.ChannelPrefix)
	}
	// A workspace's own channel (RFC HL §2, B3): "@<workspace>/<name>",
	// resolved on every call from the calling run's workspace row. A name in
	// the policy's catalog is never one (the reserved names are refused
	// wherever a channel is defined), so the catalog is not read.
	if strings.HasPrefix(name, wsspec.RefPrefix) {
		def, _, err := c.resolveWorkspaceChannel(ctx, side, name)
		if err != nil {
			return tools.ChannelDef{}, "", "", err
		}
		return def, store.MemoryScopeTenant, "", nil
	}
	// The spelling those channels are stored under, "_ws/", is never an
	// address: the run that opened the workspace names them by "@".
	if wsspec.IsReservedChannelName(name) {
		return tools.ChannelDef{}, "", "", refuseChannel(errPermission, "Name a workspace's own channel as \"@<workspace>/<name>\", from the run that opened the workspace.",
			"Channel tool: channel names under %q or starting %q are reserved for a workspace's own channels", wsspec.ChannelPrefix, wsspec.RefPrefix)
	}
	def, ok := policy.Channels[name]
	if !ok {
		return tools.ChannelDef{}, "", "", refuseChannel(errNotFound, "Use a channel from op=list_channels.", "Channel tool: channel %q is not declared (neither in operator config nor created at runtime)", name)
	}
	all, allowed := policy.GrantsFor(side)
	if !all && !channelAllowed(name, allowed) {
		if len(allowed) == 0 {
			return tools.ChannelDef{}, "", "", refuseChannel(errPermission, "Ask an operator to grant this agent the channel.", "Channel tool: this agent has no %s allowlist — add `channels.%s: [%s]` to the agent yaml", side, side, name)
		}
		return tools.ChannelDef{}, "", "", refuseChannel(errPermission, "Use a channel on the allowlist, or ask an operator to grant this one.", "Channel tool: %s not allowed on channel %q (agent allowlist: %v)", side, name, allowed)
	}

	// The catalog lists a team's own channel under the "./<name>" its agents
	// write, and its entry carries the reserved name its messages are stored
	// under; every op reads and writes def.Name, never the spelling.
	if _, isLocal := teamgraph.LocalRef(name); isLocal {
		if !teamspec.IsChannelName(def.Name) {
			return tools.ChannelDef{}, "", "", refuseChannel(errBusiness, "Use another channel.", "Channel tool: channel %q has no stored name (runtime bug)", name)
		}
	} else {
		def.Name = name
	}

	// RFC BX P2b: an isolated member (substrate:user) may use only its own
	// user/agent-scoped channels — refuse a tenant-shared or cross-tenant global
	// channel even when the agent's channel allowlist permits it. Server-derived
	// from the run's Isolated bit; a non-isolated run is unaffected.
	if err := tools.ConfineIsolatedScope(ctx, store.MemoryScope(def.Scope)); err != nil {
		return tools.ChannelDef{}, "", "", &channelRefusal{msg: err.Error(), kind: errPermission,
			next: "Use a user- or agent-scoped channel; this run may not use shared channels."}
	}

	switch def.Scope {
	case "agent":
		agentName := tools.AgentName(ctx)
		if agentName == "" {
			return tools.ChannelDef{}, "", "", refuseChannel(errBusiness, "This run cannot use agent-scoped channels; use another channel.", "Channel tool: channel %q has scope=agent but the run has no agent name", name)
		}
		return def, store.MemoryScopeAgent, agentName, nil
	case "user":
		ident := tools.RunIdentity(ctx)
		if ident.UserID == "" {
			return tools.ChannelDef{}, "", "", refuseChannel(errBusiness, "This run cannot use user-scoped channels; use another channel.", "Channel tool: channel %q has scope=user but the run has no user_id", name)
		}
		return def, store.MemoryScopeUser, ident.UserID, nil
	case "global":
		// Single shared cursor for the channel — empty scope_id.
		return def, store.MemoryScopeGlobal, "", nil
	case "tenant":
		// Tenant-scoped: shared across the whole tenant (scope_id ""),
		// isolated from other tenants by the store's tenant_id column.
		return def, store.MemoryScopeTenant, "", nil
	default:
		return tools.ChannelDef{}, "", "", refuseChannel(errBusiness, "Ask an operator to fix this channel's scope; use another channel meanwhile.", "Channel tool: channel %q has unknown scope %q (operator config bug)", name, def.Scope)
	}
}

// channelAllowed checks `name` against the allowlist, supporting a
// trailing "/*" prefix wildcard. `findings/*` matches `findings/alpha`
// and `findings/beta` but NOT `findings` itself.
//
// Defense-in-depth: rejects names containing path-traversal patterns
// (`..` or `//`) before the wildcard match. The closed-set check at
// resolveChannel's call site already filters undeclared names — this
// guard ensures that if a future refactor relaxes that check, the
// wildcard can't accidentally grant `findings/*` access to
// `findings/../secret` or `findings//bypass`.
// ChannelAllowed is channelAllowed, exported for the TEAM ACL — a Starter
// resolves its source and sink against `Definition.Channels` and must apply the
// identical rule an agent's allowlist gets, including the trailing `/*` prefix
// wildcard and the path-traversal guard. One matcher, so "allowed" cannot come
// to mean two things.
func ChannelAllowed(name string, allowlist []string) bool { return channelAllowed(name, allowlist) }

func channelAllowed(name string, allowlist []string) bool {
	name = strings.TrimSpace(name)
	if strings.Contains(name, "..") || strings.Contains(name, "//") {
		return false
	}
	for _, pat := range allowlist {
		pat = strings.TrimSpace(pat)
		if pat == name {
			return true
		}
		if strings.HasSuffix(pat, "/*") {
			prefix := strings.TrimSuffix(pat, "*") // keeps the trailing "/"
			if strings.HasPrefix(name, prefix) && len(name) > len(prefix) {
				return true
			}
		}
	}
	return false
}

func (c *Channel) execPublish(ctx context.Context, policy tools.ChannelPolicyValue, in channelInput) (tools.Result, error) {
	def, scope, scopeID, refusal := c.checkPublishACL(ctx, policy, in.Channel, in.Value, in.TTL)
	if refusal != nil {
		return channelFailure("", refusal), nil
	}
	if verr := validatePublishValue(in.Value, c.MaxValueBytes); verr != "" {
		return errValidation("publish: "+verr, "Pass `value` as valid JSON within the size limit."), nil
	}
	now := time.Now()
	visibleAt, deferred, derr := parsePublishDeliverAt(in.DeliverAt, now)
	if derr != "" {
		return errValidation("publish: "+derr, "Pass deliver_at as an RFC3339 time, e.g. 2026-01-02T15:04:05Z, or omit it."), nil
	}
	result, err := c.storeAndNotify(ctx, in.Channel, def, scope, scopeID, in.Value, in.TTL, visibleAt, deferred, now)
	if err != nil {
		return errFrom(fmt.Sprintf("publish: %s", err), err), nil
	}
	return okJSON(result)
}

// checkPublishACL resolves a channel for publishing + applies the v0.8.6
// system-channel refusals (publisher:system + the reserved _system/
// prefix). Returns a non-nil refusal when publishing is denied (a
// *channelRefusal; render it with channelFailure).
// Side-effect-free — shared by publish + broadcast so both enforce the
// identical pre-write gate.
//
// value and ttl are the message: a workspace's from: agent channel checks
// it against its declaration (RFC HL §2). A nil value checks only the
// channel.
func (c *Channel) checkPublishACL(ctx context.Context, policy tools.ChannelPolicyValue, channel string, value json.RawMessage, ttl int64) (tools.ChannelDef, store.MemoryScope, string, error) {
	if strings.HasPrefix(channel, wsspec.RefPrefix) {
		def, ch, err := c.resolveWorkspaceChannel(ctx, "publish", channel)
		if err == nil && value != nil {
			err = checkWorkspacePublish(channel, ch, value, ttl)
		}
		if err != nil {
			return tools.ChannelDef{}, "", "", err
		}
		return def, store.MemoryScopeTenant, "", nil
	}
	def, scope, scopeID, err := c.resolveChannel(ctx, policy, "publish", channel)
	if err != nil {
		return def, scope, scopeID, err
	}
	// The admin endpoint and internal Go publisher bypass these by going
	// through SystemPublisher / Store.ChannelPublish directly, not this
	// tool layer.
	if def.Publisher == "system" {
		return def, scope, scopeID, refuseChannel(errBusiness, "Agents cannot publish here; subscribe to it or publish to another channel.", "channel %q is `publisher: system` — agents may not publish (use admin endpoint POST /v1/_channels/_system/%s/publish or wait for internal publisher)", channel, channel)
	}
	if strings.HasPrefix(channel, "_system/") {
		return def, scope, scopeID, refuseChannel(errBusiness, "Publish to a channel outside `_system/`.", "channel %q starts with `_system/` (reserved prefix) — agents may not publish to system channels", channel)
	}
	return def, scope, scopeID, nil
}

// validatePublishValue checks the payload is present, valid JSON, and
// within the operator byte cap. Returns "" when OK. Shared by publish +
// broadcast (broadcast validates the single shared payload once).
func validatePublishValue(value json.RawMessage, maxBytes int) string {
	if len(value) == 0 {
		return "missing required field: value"
	}
	if !json.Valid(value) {
		return "value is not valid JSON"
	}
	if maxBytes > 0 && len(value) > maxBytes {
		return fmt.Sprintf("payload (%d bytes) exceeds max %d bytes", len(value), maxBytes)
	}
	return ""
}

// parsePublishDeliverAt interprets the optional deliver_at (v0.8.6). Empty
// or parseable-as-past = visible immediately (deferred=false). Future-dated
// = deferred publish at that instant. Returns a non-empty refusal on a
// malformed RFC3339 string.
func parsePublishDeliverAt(deliverAt string, now time.Time) (visibleAt time.Time, deferred bool, refusal string) {
	if deliverAt == "" {
		return time.Time{}, false, ""
	}
	parsed, err := time.Parse(time.RFC3339, deliverAt)
	if err != nil {
		return time.Time{}, false, fmt.Sprintf("invalid deliver_at %q: %s (expected RFC3339)", deliverAt, err)
	}
	if parsed.After(now) {
		return parsed, true, ""
	}
	return time.Time{}, false, ""
}

// storeAndNotify writes one message to an already-resolved channel, wakes
// subscribers (or arms the deferred-visibility timer), and emits the typed
// audit event — the side-effecting half of a publish, shared by publish +
// broadcast. Returns the per-channel result map (message_id / channel /
// dropped_oldest, + visible_at when deferred, + held when the channel holds,
// + awaiting_hooks when its hooks decide). channel is the name as the caller
// wrote it, which the result reports; the write goes to def.Name.
func (c *Channel) storeAndNotify(ctx context.Context, channel string, def tools.ChannelDef, scope store.MemoryScope, scopeID string, value json.RawMessage, ttl int64, visibleAt time.Time, deferred bool, now time.Time) (map[string]any, error) {
	// TTL precedence: per-message > channel default > none. TTL counts
	// from publish time, not deliver_at — a deferred message never
	// survives beyond its declared TTL.
	ttlSecs := ttl
	if ttlSecs == 0 {
		ttlSecs = int64(def.DefaultTTL)
	}
	var expiresAt time.Time
	if ttlSecs > 0 {
		expiresAt = now.Add(time.Duration(ttlSecs) * time.Second)
	}

	// Hold, deferral and waking subscribers are the writer's: it resolves
	// the channel's definition as it stands now. TTL counts from publish time
	// even when the channel holds — holding is not a way to outlive the
	// retention the publisher declared.
	var deliverAt time.Time
	if deferred {
		deliverAt = visibleAt
	}
	ident := tools.RunIdentity(ctx)
	res, err := c.writer(def).Write(ctx, channels.WriteRequest{
		Channel:     def.Name,
		TenantID:    ident.TenantID, // RFC N: authoritative run tenant
		Scope:       scope,
		ScopeID:     scopeID,
		Payload:     value,
		DeliverAt:   deliverAt,
		ExpiresAt:   expiresAt,
		PublishedBy: ident.UserID,
		MaxMessages: def.MaxMessages,
	})
	if err != nil {
		return nil, err
	}
	id, dropped := res.Message.ID, res.Dropped
	// Typed audit event (v0.8.4 polish): a separate event type so SSE
	// consumers building channel dashboards can filter without parsing
	// every tool_result. PayloadPreview truncated at 200 chars.
	tools.EventEmitter(ctx)(providers.Event{
		Type: providers.EventChannelPublish,
		Channel: &providers.ChannelEventInfo{
			Channel:        store.TeamChannelDisplayName(def.Name),
			MessageID:      id,
			Scope:          string(scope),
			ScopeID:        scopeID,
			PayloadBytes:   len(value),
			PayloadPreview: truncateForEvent(string(value), 200),
			DroppedOldest:  dropped,
		},
	})
	result := map[string]any{
		"message_id":     id,
		"channel":        channel,
		"dropped_oldest": dropped, // > 0 indicates max_messages overflow
	}
	if res.Deferred {
		result["visible_at"] = res.Message.VisibleAt.UTC().Format(time.RFC3339Nano)
	}
	if res.Held {
		// Say so in the result: a publisher that gets back a message_id and
		// no further word would reasonably assume the message was delivered.
		result["held"] = true
	}
	if res.AwaitingHooks {
		// Likewise: the channel's hooks decide whether it is delivered.
		result["awaiting_hooks"] = true
	}
	return result, nil
}

// writer returns the injected channel writer, or — for a tool with none, as in
// a unit test — a local one that holds by the run's own view of the channel.
func (c *Channel) writer(def tools.ChannelDef) channels.Writer {
	if c.Writer != nil {
		return c.Writer
	}
	return &channels.StorePublisher{
		Store: c.Store, Bus: c.Bus, Scheduler: c.Scheduler,
		Defs: func(context.Context, string, string) (channels.WriteDef, error) {
			return channels.WriteDef{Hold: def.Hold}, nil
		},
	}
}

// maxReleaseCount bounds one release. A release is a breakpoint step, not a
// drain — an operator asking for a million is asking for something the hold
// was there to prevent, and the bound keeps one call's transaction small.
const maxReleaseCount = 1000

// MaxReleaseCountForDrift exports the cap for the wire-surface drift test in
// internal/api/http — the two caps are one rule, and a test is the only thing
// that keeps them one.
const MaxReleaseCountForDrift = maxReleaseCount

// execRelease hands the oldest `count` HELD messages on a channel to its
// subscribers (RFC CY). Default 1: a release is a single step unless the
// caller says otherwise.
//
// Gated by the PUBLISH allowlist, not subscribe: releasing is the act of
// making a message deliverable — the second half of a publish that the hold
// deferred — so the right question is "may this agent put messages on this
// channel", not "may it read them". The system-channel refusals apply for the
// same reason (a held _system channel is released through the admin endpoint,
// as with every other write to one).
//
// Releasing on a channel with nothing held is a no-op reporting zero, not an
// error: "advance the queue" is a reasonable request even when the queue is
// empty, and a workflow driver should not have to poll before stepping.
func (c *Channel) execRelease(ctx context.Context, policy tools.ChannelPolicyValue, in channelInput) (tools.Result, error) {
	if strings.HasPrefix(in.Channel, wsspec.RefPrefix) {
		// A workspace's channel is never declared hold:, so nothing on it is
		// ever held for a release to hand over.
		return errBusiness("Channel tool: release refused: a workspace's channel holds nothing", "Publish on it instead."), nil
	}
	def, scope, scopeID, refusal := c.checkPublishACL(ctx, policy, in.Channel, nil, 0)
	if refusal != nil {
		return channelFailure("", refusal), nil
	}
	count := in.Count
	if count <= 0 {
		count = 1
	}
	if count > maxReleaseCount {
		return errValidation(fmt.Sprintf("release: count %d exceeds max %d", count, maxReleaseCount), "Pass a smaller count, and release the rest in further calls."), nil
	}
	released, stillHeld, err := c.Store.ChannelRelease(ctx, tools.RunIdentity(ctx).TenantID, def.Name, scope, scopeID, count)
	if err != nil {
		return errFrom(fmt.Sprintf("release: %s", err), err), nil
	}
	// Wake long-poll subscribers exactly as a publish would — from their side
	// a release IS the publish arriving.
	if len(released) > 0 && c.Bus != nil {
		c.Bus.Notify(def.Name)
	}
	if released == nil {
		released = []string{} // JSON [] not null — a consumer indexes this
	}
	out := map[string]any{
		"channel":        in.Channel,
		"released":       released,
		"released_count": len(released),
		"still_held":     stillHeld,
	}
	if !def.Hold {
		// The channel is not declared hold:, so nothing new will be held.
		// Say it rather than let a zero look like a timing problem.
		out["note"] = "channel is not declared hold: — nothing new is held on it"
	}
	return okJSON(out)
}

// execBroadcast is the symmetric fan-OUT to await's fan-in (RFC S shape):
// publish ONE payload to a SET of channels in a single call — e.g. ping N
// workers to start, the producer-side bookend of an await consolidator. A
// dedicated op (not an overload of publish), mirroring how await is its own
// op rather than an overload of subscribe.
//
// Atomic ACL pre-flight: every channel is resolved + system-refusal-checked
// (under the PUBLISH allowlist) BEFORE any write, so one denied channel
// refuses the WHOLE op — no partial broadcast. The shared payload + the
// shared deliver_at are validated once. Writes are then applied per channel;
// a per-channel storage error (rare) is reported in that channel's result
// while the already-published ones stand (there is no cross-channel
// transaction), and the op itself does not error — symmetric with await's
// "timeout returns partials, never an error" posture.
func (c *Channel) execBroadcast(ctx context.Context, policy tools.ChannelPolicyValue, in channelInput) (tools.Result, error) {
	if len(in.Channels) == 0 {
		return errValidation("broadcast: missing required field: channels (non-empty list)", "Pass `channels`: the channel names to publish to."), nil
	}
	if len(in.Channels) > maxFanChannels {
		return errValidation(fmt.Sprintf("broadcast: too many channels (%d > max %d)", len(in.Channels), maxFanChannels), "Split the channels across several calls."), nil
	}
	if verr := validatePublishValue(in.Value, c.MaxValueBytes); verr != "" {
		return errValidation("broadcast: "+verr, "Pass `value` as valid JSON within the size limit."), nil
	}
	now := time.Now()
	visibleAt, deferred, derr := parsePublishDeliverAt(in.DeliverAt, now)
	if derr != "" {
		return errValidation("broadcast: "+derr, "Pass deliver_at as an RFC3339 time, e.g. 2026-01-02T15:04:05Z, or omit it."), nil
	}

	// Pre-flight: resolve + ACL-check every (deduped) channel BEFORE any
	// write. Any denial refuses the whole op so a broadcast is never partial
	// because of ACLs.
	type target struct {
		name    string
		def     tools.ChannelDef
		scope   store.MemoryScope
		scopeID string
	}
	seen := make(map[string]bool, len(in.Channels))
	targets := make([]target, 0, len(in.Channels))
	for _, name := range in.Channels {
		if seen[name] {
			continue
		}
		seen[name] = true
		def, scope, scopeID, refusal := c.checkPublishACL(ctx, policy, name, in.Value, in.TTL)
		if refusal != nil {
			return channelFailure("broadcast: ", refusal), nil
		}
		targets = append(targets, target{name, def, scope, scopeID})
	}

	// Write to each resolved channel. Per-channel storage errors are
	// reported in results (the successful publishes stand).
	results := make([]map[string]any, 0, len(targets))
	published := 0
	for _, t := range targets {
		res, err := c.storeAndNotify(ctx, t.name, t.def, t.scope, t.scopeID, in.Value, in.TTL, visibleAt, deferred, now)
		if err != nil {
			results = append(results, map[string]any{"channel": t.name, "error": err.Error()})
			continue
		}
		published++
		results = append(results, res)
	}
	return okJSON(map[string]any{
		"published": published,
		"failed":    len(targets) - published,
		"results":   results,
	})
}

func (c *Channel) execSubscribe(ctx context.Context, policy tools.ChannelPolicyValue, in channelInput) (tools.Result, error) {
	def, scope, scopeID, err := c.resolveChannel(ctx, policy, "subscribe", in.Channel)
	if err != nil {
		return channelFailure("", err), nil
	}
	// RFC N: the authoritative run tenant, captured once so the long-poll
	// read closure below uses the same value across retries.
	tenantID := tools.RunIdentity(ctx).TenantID
	limit := in.MaxMessages
	if limit <= 0 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}

	// from_cursor precedence: explicit > committed.
	from := in.FromCursor
	if from == "" {
		committed, err := c.Store.ChannelCommittedCursor(ctx, tenantID, def.Name, scope, scopeID)
		if err != nil {
			return errFrom(fmt.Sprintf("subscribe: read committed cursor: %s", err), err), nil
		}
		from = committed
	}

	read := func() ([]store.ChannelMessage, string, error) {
		return c.Store.ChannelSubscribe(ctx, tenantID, def.Name, scope, scopeID, from, limit)
	}

	// Long-poll pattern: when long-poll is enabled, register the
	// waker BEFORE the initial read so a publish that commits between
	// our check and our wait isn't lost. See Bus.Register doc for
	// the race-free invariant.
	//
	// Without this pre-registration, a concurrent publish in the
	// window between read() returning empty and Bus.Wait() registering
	// its waker fires Notify against an empty waiter slice — the
	// notification vanishes, the subscriber waits the full wait_ms,
	// and the just-published row is silently missed. At x10 circuit
	// scale this races at ~50% (cf. PR #231 analysis); at x1 it's
	// invisible because there's no concurrent publisher.
	longPollEnabled := c.Bus != nil && in.WaitMS > 0 && c.LongPollCapMS > 0
	var waker chan struct{}
	if longPollEnabled {
		waker = c.Bus.Register(def.Name)
		defer c.Bus.Unregister(def.Name, waker)
	}

	msgs, next, err := read()
	if err != nil {
		return errFrom(fmt.Sprintf("subscribe: %s", err), err), nil
	}

	// Long-poll if empty AND caller requested it AND operator allows.
	if len(msgs) == 0 && longPollEnabled {
		wait := in.WaitMS
		if wait > c.LongPollCapMS {
			// F22: the requested wait_ms is silently truncated to the operator
			// cap. Surface it once per channel so an operator notices the
			// long-poll budget being clipped — a subscriber that keeps
			// requesting longer waits re-subscribes every cap interval, burning
			// the agent's max_iterations.
			if c.shouldWarnTruncation(def.Name) {
				slog.WarnContext(ctx, "channel: subscribe wait_ms truncated to the operator cap (LOOMCYCLE_CHANNELS_LONGPOLL_CAP_MS) — repeated truncation re-subscribes every cap interval and burns the agent's max_iterations; raise the cap if longer waits are intended",
					"channel", store.TeamChannelDisplayName(def.Name), "wait_ms", in.WaitMS, "cap_ms", c.LongPollCapMS)
			}
			wait = c.LongPollCapMS
		}
		t := time.NewTimer(time.Duration(wait) * time.Millisecond)
		defer t.Stop()
		endWait := providers.BeginWait(ctx) // the long-poll parks the caller's run
		defer endWait()
		select {
		case <-waker:
			// New publish landed. The publish's Bus.Notify is called
			// AFTER ChannelPublish commits, so by Postgres MVCC the
			// row IS visible to any new transaction. In theory one
			// re-read suffices.
			//
			// In practice, the v0.12.x circuit-stress x50 load test
			// surfaced a small residual rate (~2%) where the re-read
			// immediately after waker fires returns empty despite a
			// confirmed publish committed ~15-20ms earlier. The exact
			// mechanism is unclear — most likely pgxpool / connection-
			// level timing under high concurrency (50+ parallel
			// queries against the same channel_messages partition).
			//
			// Defensive fix: bounded retry. If the re-read sees the
			// row, return immediately (no extra cost). If empty,
			// brief backoff and retry — up to 3 attempts adds at
			// most 30ms in the worst case. The retry pattern also
			// covers any future visibility window we haven't yet
			// characterised at higher scale.
			//
			// Diagnostic capture: stamp the waker-receipt time, the
			// cursor used for the read, and the pool stats. Fed into
			// readWithRetry so the structured log when retry fires
			// carries the data needed to characterise the race (see
			// doc-internal/channel-race-investigation.md for the
			// hypothesis table).
			diag := retryDiagnostics{
				notifyAt:   time.Now(),
				fromCursor: from,
			}
			if c.PoolStatsFn != nil {
				diag.poolTotal, diag.poolAcquired, diag.poolIdle = c.PoolStatsFn()
			}
			msgs, next, err = readWithRetry(read, store.TeamChannelDisplayName(def.Name), diag)
			if err != nil {
				return errFrom(fmt.Sprintf("subscribe (after wait): %s", err), err), nil
			}
		case <-t.C:
			// Timeout — caller gets empty messages and decides.
		case <-ctx.Done():
			// Cancelled — same as timeout from the wire shape.
		}
		endWait()
	}

	// Emit BEFORE the auto-commit ack. Audit-event ordering
	// invariant: "if the cursor committed, the events were
	// emitted." Without this ordering, a transient ack failure
	// could leave messages marked consumed in storage while the
	// audit event was already written — but a transient ack
	// SUCCESS combined with an SSE flush failure could leave
	// messages consumed-but-not-audited, which is the worse gap
	// (operator using events for compliance/billing sees silent
	// holes). Emit first; commit second.
	out := make([]map[string]any, 0, len(msgs))
	emit := tools.EventEmitter(ctx)
	for _, m := range msgs {
		out = append(out, map[string]any{
			"id":           m.ID,
			"value":        m.Payload,
			"published_at": m.PublishedAt.UTC().Format(time.RFC3339Nano),
		})
		// One typed delivery event per message in the returned
		// batch, in delivery order. For replays via cur_0 these
		// fire each time — delivery events count consumption,
		// distinct from EventChannelPublish which counts
		// production.
		emit(providers.Event{
			Type: providers.EventChannelDelivery,
			Channel: &providers.ChannelEventInfo{
				Channel:        store.TeamChannelDisplayName(def.Name),
				MessageID:      m.ID,
				Scope:          string(scope),
				ScopeID:        scopeID,
				PayloadBytes:   len(m.Payload),
				PayloadPreview: truncateForEvent(string(m.Payload), 200),
				Cursor:         m.ID,
			},
		})
	}

	// Commit-on-return: when the read returned messages, advance
	// the committed cursor to next (= last message in batch) BEFORE
	// returning. This is the simple at-most-once shape — agents
	// that just call subscribe in a loop march forward without
	// having to track cursors themselves.
	//
	// Agents that want at-least-once (crash safety between
	// "loomcycle returned the batch" and "agent finished
	// processing"): use `peek` to read without advancing, then
	// explicit `ack` once processing is durable. The two-step
	// pattern is documented in docs/TOOLS.md.
	if next != "" {
		if err := c.Store.ChannelAck(ctx, tenantID, def.Name, scope, scopeID, next); err != nil {
			// Cursor regression on auto-commit is impossible by
			// construction (we just read this cursor in the same
			// txn, so it's always >= the previous committed value).
			// Any error here is a transient storage problem
			// (Postgres connection drop, sqlite lock contention).
			// We still return the batch to the agent — but log so
			// operators can detect the silent double-delivery that
			// will happen on the next subscribe call: the agent
			// will re-receive this batch because the committed
			// cursor didn't advance.
			if !errors.Is(err, store.ErrChannelCursorRegression) {
				slog.WarnContext(ctx, "channel: subscribe auto-ack failed (next double-delivery expected)",
					"channel", store.TeamChannelDisplayName(def.Name), "err", err)
			}
		}
	}
	return okJSON(map[string]any{
		"channel":     in.Channel,
		"messages":    out,
		"next_cursor": next,
	})
}

// retryDiagnostics carries the per-call telemetry consumed by
// readWithRetry's structured log lines. Populated by execSubscribe at
// the case <-waker: arm so we can correlate retry fires with the
// publish that woke us:
//
//   - notifyAt: when Bus.Wait returned via the waker. retry_lag_ms in
//     the log = time.Since(notifyAt) at the attempt that found rows.
//     Tests Hypothesis 5 (notify before commit propagates).
//
//   - fromCursor: the cursor used for the initial read. Tests
//     Hypothesis 4 (cursor advanced past the new message) — if the
//     just-published msg_id is at or below this cursor, the empty
//     read is correct, not a race.
//
//   - poolTotal/poolAcquired/poolIdle: pgxpool.Stat() snapshot just
//     before the first re-read attempt. Tests Hypothesis 2 (different
//     pool connection sees an older snapshot) — if AcquiredConns ≈
//     TotalConns and retries are spiking, connection reuse is the
//     likely vector.
//
// Zero-valued fields are safe: nil PoolStatsFn leaves them at 0 and
// the diagnostic log reports them as such. The retry behavior itself
// is unchanged when no PoolStatsFn is wired.
type retryDiagnostics struct {
	notifyAt     time.Time
	fromCursor   string
	poolTotal    int32
	poolAcquired int32
	poolIdle     int32
}

// readWithRetry is the bounded retry wrapper used by execSubscribe
// after Bus.Wait returns via the waker (notify). The publish path
// is commit-then-notify, so MVCC says the row IS visible to any
// subsequent transaction; one read should suffice.
//
// Under heavy concurrency on Postgres (observed at x50 load test in
// 2026-05-26's circuit-stress), an immediate re-read after a confirmed
// publish has occasionally returned empty. The exact mechanism is
// unclear (suspected: pgxpool connection-level state or a Postgres
// snapshot edge case under contention). Until we can characterise it,
// this retry covers it pragmatically: max 3 attempts, 10ms backoff,
// so worst-case 30ms latency added when the retry fires.
//
// When the retry actually saves a circuit it logs a structured line
// carrying the retryDiagnostics fields so operators can correlate the
// signal with publish-side timing in `~/work/loomcycle-internal/
// doc-internal/channel-race-investigation.md`. When even the 3rd
// attempt returns empty, we accept the empty result and let the
// caller decide (current behaviour) — but we log a stronger warning
// with the same fields so the operator notices.
func readWithRetry(read func() ([]store.ChannelMessage, string, error), channel string, diag retryDiagnostics) ([]store.ChannelMessage, string, error) {
	const maxAttempts = 3
	const backoff = 10 * time.Millisecond

	// firstEmptyAt records when attempt 1 returned no rows. Used to
	// compute first_read_lag_us — the time from waker-receipt to the
	// race-affected empty read — which is the diagnostic field that
	// distinguishes H5 (notify before commit propagates) from H2
	// (different pool connection sees older snapshot). H5 produces
	// first_read_lag_us < 1000 (commit window still open at first
	// read); H2 produces first_read_lag_us > 100 (snapshot acquired
	// well after commit but pool reused a stale-snapshot connection).
	var firstEmptyAt time.Time
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		msgs, next, err := read()
		if err != nil {
			return nil, "", err
		}
		if len(msgs) > 0 {
			if attempt > 1 {
				// The retry saved this subscriber from a silent miss.
				// Surface at scale so we can measure the residual rate.
				// recovery_lag_ms = waker → eventually-non-empty read.
				// first_read_lag_us = waker → the empty first read.
				slog.Info("channel subscribe-race-recovered",
					"channel", channel, "attempt", attempt, "msgs", len(msgs),
					"recovery_lag_ms", time.Since(diag.notifyAt).Milliseconds(),
					"first_read_lag_us", firstEmptyAt.Sub(diag.notifyAt).Microseconds(),
					"from_cursor", diag.fromCursor,
					"pool_total", diag.poolTotal, "pool_acquired", diag.poolAcquired, "pool_idle", diag.poolIdle)
			}
			return msgs, next, nil
		}
		if attempt == 1 {
			firstEmptyAt = time.Now()
		}
		if attempt < maxAttempts {
			time.Sleep(backoff)
		}
	}
	// All retries exhausted. The publish-then-notify ordering says the
	// row SHOULD have been visible by now. Either the notify was for
	// a publish we shouldn't have seen (cursor-past it), or there's
	// a more pathological timing window we haven't yet diagnosed.
	// Return empty and let the caller decide.
	slog.Warn("channel subscribe-race-exhausted — silent miss; investigate",
		"channel", channel, "attempts", maxAttempts,
		"recovery_lag_ms", time.Since(diag.notifyAt).Milliseconds(),
		"first_read_lag_us", firstEmptyAt.Sub(diag.notifyAt).Microseconds(),
		"from_cursor", diag.fromCursor,
		"pool_total", diag.poolTotal, "pool_acquired", diag.poolAcquired, "pool_idle", diag.poolIdle)
	return nil, "", nil
}

// maxFanChannels caps the fan-in (await) / fan-out (broadcast) width so a
// single op can't register an unbounded number of Bus wakers / hold an
// unbounded select, or fan one publish out to an unbounded write set.
const maxFanChannels = 32

// execAwait is the RFC S / F35 fan-in barrier: wait until any / all /
// at_least-N messages are visible across a SET of channels, or a timeout.
// It is the complement to Agent.parallel_spawn (which joins sub-agents) —
// await joins INDEPENDENT producers (scheduler / webhook / separately-
// spawned agents) that parallel_spawn can't reach.
//
// A dedicated op — deliberately NOT an overload of subscribe. subscribe's
// single-channel committed-cursor + auto-commit-on-return is the most
// concurrency-sensitive path in the tool; forking it behind multi-channel
// conditionals would risk regressing it. await keeps subscribe byte-for-
// byte and gives fan-in its own clean contract.
//
// NON-COMMITTING (peek-style): await is detection, not drain. It returns
// each fired channel's next_cursor but NEVER advances the committed
// cursor — auto-committing across N channels on a partial / any / timeout
// result would silently consume messages on channels the agent didn't
// act on. The agent then subscribe/acks exactly what it processes.
//
// Timeout is NOT an error: returns {satisfied:false, timed_out:true} with
// whatever partials accumulated, mirroring subscribe's timeout-returns-empty.
func (c *Channel) execAwait(ctx context.Context, policy tools.ChannelPolicyValue, in channelInput) (tools.Result, error) {
	if len(in.Channels) == 0 {
		return errValidation("await: missing required field: channels (non-empty list)", "Pass `channels`: the channel names to wait on."), nil
	}
	if len(in.Channels) > maxFanChannels {
		return errValidation(fmt.Sprintf("await: too many channels (%d > max %d)", len(in.Channels), maxFanChannels), "Wait on fewer channels per call."), nil
	}
	mode := in.Mode
	if mode == "" {
		mode = "any"
	}
	switch mode {
	case "any", "all", "at_least":
	default:
		return errValidation(fmt.Sprintf("await: unknown mode %q (must be one of: any, all, at_least)", mode), ""), nil
	}
	if mode == "at_least" && in.N <= 0 {
		return errValidation("await: mode=at_least requires n > 0", "Pass `n`: how many channels must fire."), nil
	}
	limit := in.MaxMessages
	if limit <= 0 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}

	// RFC N: capture the run tenant ONCE here so the read closures below
	// (and the long-poll re-read) all use the same authoritative value —
	// never re-derive tenant inside a closure from a possibly-different ctx.
	tenantID := tools.RunIdentity(ctx).TenantID

	// Resolve + dedup every channel up front. Each goes through the
	// SUBSCRIBE ACL + scope resolution (resolveChannel side="subscribe"),
	// so await can't read a channel the agent can't subscribe to, and
	// RFC N tenancy is honoured per channel (resolveChannel reads the
	// run's tenant scope).
	type chanState struct {
		name    string // as the caller wrote it: what the result is keyed by
		key     string // as it is stored
		scope   store.MemoryScope
		scopeID string
		from    string // committed/explicit cursor; NON-advancing
		msgs    []store.ChannelMessage
		next    string
	}
	seen := make(map[string]bool, len(in.Channels))
	states := make([]*chanState, 0, len(in.Channels))
	for _, name := range in.Channels {
		if seen[name] {
			continue
		}
		seen[name] = true
		def, scope, scopeID, err := c.resolveChannel(ctx, policy, "subscribe", name)
		if err != nil {
			return channelFailure("", err), nil
		}
		from := in.FromCursor
		if from == "" {
			committed, err := c.Store.ChannelCommittedCursor(ctx, tenantID, def.Name, scope, scopeID)
			if err != nil {
				return errFrom(fmt.Sprintf("await: read committed cursor for %q: %s", name, err), err), nil
			}
			from = committed
		}
		states = append(states, &chanState{name: name, key: def.Name, scope: scope, scopeID: scopeID, from: from})
	}

	readChan := func(st *chanState) error {
		msgs, next, err := c.Store.ChannelSubscribe(ctx, tenantID, st.key, st.scope, st.scopeID, st.from, limit)
		if err != nil {
			return err
		}
		st.msgs = msgs
		st.next = next
		return nil
	}

	satisfied := func() bool {
		nonEmpty, total := 0, 0
		for _, st := range states {
			if len(st.msgs) > 0 {
				nonEmpty++
			}
			total += len(st.msgs)
		}
		switch mode {
		case "any":
			return nonEmpty >= 1
		case "all":
			return nonEmpty == len(states)
		case "at_least":
			return total >= in.N
		}
		return false
	}

	longPoll := c.Bus != nil && in.WaitMS > 0 && c.LongPollCapMS > 0
	wait := in.WaitMS
	if longPoll && wait > c.LongPollCapMS {
		// F22: surface the cap once per channel-set so an operator notices
		// the long-poll budget being clipped.
		if c.shouldWarnTruncation("await:" + strings.Join(in.Channels, ",")) {
			slog.WarnContext(ctx, "channel await: wait_ms truncated to the operator cap (LOOMCYCLE_CHANNELS_LONGPOLL_CAP_MS)",
				"wait_ms", in.WaitMS, "cap_ms", c.LongPollCapMS)
		}
		wait = c.LongPollCapMS
	}

	// Register one waker per channel BEFORE the initial read — the same
	// race-free invariant subscribe uses (Bus.Register doc): a publish
	// that commits between our read and our wait can't be lost. Wakers
	// are one-shot (Notify drains the slice), so the woken channel's
	// waker is re-registered after each wake. Final wakers are cleaned by
	// the defer (Unregister is idempotent).
	wakers := make([]chan struct{}, len(states))
	if longPoll {
		for i, st := range states {
			wakers[i] = c.Bus.Register(st.key)
		}
		defer func() {
			for i, w := range wakers {
				if w != nil {
					c.Bus.Unregister(states[i].key, w)
				}
			}
		}()
	}

	// Initial synchronous multi-read. Empty is the EXPECTED state here
	// (no producer has fired yet) — plain read, no readWithRetry (its
	// 3×10ms backoff is for the post-notify MVCC-visibility window, not
	// a legitimately-empty channel).
	for _, st := range states {
		if err := readChan(st); err != nil {
			return errFrom(fmt.Sprintf("await: read %q: %s", st.name, err), err), nil
		}
	}

	timedOut := false
	if !satisfied() && longPoll {
		timer := time.NewTimer(time.Duration(wait) * time.Millisecond)
		defer timer.Stop()
		endWait := providers.BeginWait(ctx) // the long-poll parks the caller's run
		defer endWait()
	loop:
		for {
			// Dynamic-N select over the wakers + timer + ctx. reflect.Select
			// is the idiomatic stdlib dynamic select — no merge goroutines,
			// so nothing can leak.
			cases := make([]reflect.SelectCase, 0, len(wakers)+2)
			for _, w := range wakers {
				cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(w)})
			}
			timerIdx := len(cases)
			cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(timer.C)})
			ctxIdx := len(cases)
			cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())})

			chosen, _, _ := reflect.Select(cases)
			if chosen == timerIdx || chosen == ctxIdx {
				timedOut = true
				break loop
			}
			// A channel waker fired (one-shot — Notify drained it). Re-arm a
			// FRESH waker BEFORE re-reading, preserving subscribe's race-free
			// register-before-read invariant (Bus.Register doc): a publish
			// that lands in the window is then guaranteed to either be caught
			// by the read below (it committed first) or fire the fresh waker
			// (caught next iteration). Re-arming AFTER the read would drop a
			// Notify that fires in the gap between the read and the Register,
			// leaving the loop blocked on a waker that already missed its
			// signal until the timer expires.
			st := states[chosen]
			c.Bus.Unregister(st.key, wakers[chosen])
			wakers[chosen] = c.Bus.Register(st.key)
			// Re-read that channel with the same bounded MVCC-visibility retry
			// subscribe uses (the row committed before Notify, so it IS
			// visible — the retry covers the rare pgxpool snapshot window).
			// `from` is non-advancing, so this returns the full window.
			diag := retryDiagnostics{notifyAt: time.Now(), fromCursor: st.from}
			if c.PoolStatsFn != nil {
				diag.poolTotal, diag.poolAcquired, diag.poolIdle = c.PoolStatsFn()
			}
			msgs, next, err := readWithRetry(func() ([]store.ChannelMessage, string, error) {
				return c.Store.ChannelSubscribe(ctx, tenantID, st.key, st.scope, st.scopeID, st.from, limit)
			}, store.TeamChannelDisplayName(st.key), diag)
			if err != nil {
				return errFrom(fmt.Sprintf("await: read %q (after wake): %s", st.name, err), err), nil
			}
			st.msgs = msgs
			st.next = next
			if satisfied() {
				break loop
			}
		}
		endWait()
	} else if !satisfied() {
		// No long-poll budget (Bus nil / wait<=0): the single synchronous
		// multi-read above is the whole answer; unmet ⇒ timed out.
		timedOut = true
	}

	sat := satisfied()
	fired := make([]string, 0, len(states))
	results := make(map[string]any, len(states))
	total := 0
	for _, st := range states {
		out := make([]map[string]any, 0, len(st.msgs))
		for _, m := range st.msgs {
			out = append(out, map[string]any{
				"id":           m.ID,
				"value":        m.Payload,
				"published_at": m.PublishedAt.UTC().Format(time.RFC3339Nano),
			})
		}
		if len(st.msgs) > 0 {
			fired = append(fired, st.name)
		}
		results[st.name] = map[string]any{
			"messages":    out,
			"next_cursor": st.next,
		}
		total += len(st.msgs)
	}

	return okJSON(map[string]any{
		"satisfied":      sat,
		"timed_out":      timedOut && !sat,
		"mode":           mode,
		"fired":          fired,
		"results":        results,
		"total_messages": total,
	})
}

func (c *Channel) execAck(ctx context.Context, policy tools.ChannelPolicyValue, in channelInput) (tools.Result, error) {
	def, scope, scopeID, err := c.resolveChannel(ctx, policy, "subscribe", in.Channel)
	if err != nil {
		return channelFailure("", err), nil
	}
	if in.Cursor == "" {
		return errValidation("ack: missing required field: cursor", "Pass `cursor`: the next_cursor op=subscribe returned."), nil
	}
	tenantID := tools.RunIdentity(ctx).TenantID // RFC N: authoritative run tenant
	if err := c.Store.ChannelAck(ctx, tenantID, def.Name, scope, scopeID, in.Cursor); err != nil {
		if errors.Is(err, store.ErrChannelCursorRegression) {
			return errBusiness(fmt.Sprintf("ack: %s", err), "Nothing to do: a later cursor is already acknowledged. Ack the newest next_cursor from op=subscribe."), nil
		}
		return errFrom(fmt.Sprintf("ack: %s", err), err), nil
	}
	return okJSON(map[string]any{"ok": true})
}

func (c *Channel) execPeek(ctx context.Context, policy tools.ChannelPolicyValue, in channelInput) (tools.Result, error) {
	def, scope, scopeID, err := c.resolveChannel(ctx, policy, "subscribe", in.Channel)
	if err != nil {
		return channelFailure("", err), nil
	}
	limit := in.MaxMessages
	if limit <= 0 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}
	from := in.FromCursor                       // peek defaults to cur_0 (replay) when caller omits.
	tenantID := tools.RunIdentity(ctx).TenantID // RFC N: authoritative run tenant
	msgs, err := c.Store.ChannelPeek(ctx, tenantID, def.Name, scope, scopeID, from, limit)
	if err != nil {
		return errFrom(fmt.Sprintf("peek: %s", err), err), nil
	}
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, map[string]any{
			"id":           m.ID,
			"value":        m.Payload,
			"published_at": m.PublishedAt.UTC().Format(time.RFC3339Nano),
		})
	}
	return okJSON(map[string]any{
		"channel":     in.Channel,
		"messages":    out,
		"next_cursor": store.ChannelPeekNextCursor(msgs, from),
	})
}

func (c *Channel) execListChannels(ctx context.Context, policy tools.ChannelPolicyValue) (tools.Result, error) {
	out := map[string]any{
		"publish":   policy.Publish,
		"subscribe": policy.Subscribe,
	}
	// Reported only when set, so a per-agent policy's response shape is
	// unchanged. An unrestricted plane would otherwise report two empty lists
	// and read as "no access" — the same confusion the discriminator exists to
	// end, one layer up.
	if policy.AllPublish {
		out["publish_unrestricted"] = true
	}
	if policy.AllSubscribe {
		out["subscribe_unrestricted"] = true
	}
	// RFC HL: reported only when set, like the two above.
	if len(policy.Listen) > 0 {
		out["listen"] = policy.Listen
	}
	// The channels this agent may use that carry hooks: a publish there is
	// checked before anyone sees it, and may be rewritten or dropped.
	var hooked []string
	for name, def := range policy.Channels {
		if !def.Hooked {
			continue
		}
		if policy.AllPublish || policy.AllSubscribe || ChannelAllowed(name, policy.Publish) || ChannelAllowed(name, policy.Subscribe) {
			hooked = append(hooked, name)
		}
	}
	if len(hooked) > 0 {
		sort.Strings(hooked)
		out["hooked"] = hooked
	}
	// RFC HL §2: the channels of the workspaces this run opened, which no
	// allowlist names. Reported only when there are some.
	if ws := c.workspaceChannelsOf(ctx); len(ws) > 0 {
		out["workspace"] = ws
	}
	return okJSON(out)
}

// truncateForEvent caps payload-preview strings at the configured
// byte budget. Adds an ellipsis when truncated so consumers can
// tell the preview is partial. Empty input returns empty (no
// ellipsis on the zero case — keeps the wire shape tidy).
//
// UTF-8 safety: walks runes and stops at the last rune boundary
// that fits within `max` bytes. Naive `s[:max]` byte-slicing
// would split a multi-byte rune that straddles the cut, producing
// invalid UTF-8 — JSON consumers (TS adapter's TextDecoder,
// strict json.Unmarshal) would reject the resulting preview.
// Since ChannelEventInfo is wire-stable from v0.8.4+, byte-slicing
// is not an option.
func truncateForEvent(s string, max int) string {
	if max <= 0 || s == "" {
		return s
	}
	if len(s) <= max {
		return s
	}
	n := 0
	for _, r := range s {
		size := utf8.RuneLen(r)
		if n+size > max {
			break
		}
		n += size
	}
	return s[:n] + "…"
}
