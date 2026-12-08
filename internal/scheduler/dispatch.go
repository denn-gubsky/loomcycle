package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/hookresult"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// MCPCaller is the narrow interface the scheduler uses to fire
// `mcp.call` hooks. Implemented by the real MCP pool (configured in
// main.go) and by a no-op stub the unit tests inject. Kept as a
// separate interface to avoid a scheduler → internal/tools/mcp
// dependency, which would cycle since the MCP pool itself depends
// on the connector / runtime.
type MCPCaller interface {
	// Call invokes a tool on the named MCP server. Returns the raw
	// JSON result the MCP server emits, or an error. Implementations
	// are responsible for routing — the scheduler doesn't see which
	// MCP server is local vs HTTP.
	Call(ctx context.Context, serverName, toolName string, args map[string]any) (json.RawMessage, error)
}

// dispatchHooks fires each on_complete hook in order. Hooks are
// best-effort: a failed hook is logged and the next one runs.
// Returning an error from this function would block sweeper progress
// for other due schedules, so we collect + log instead.
//
// runID + agentID are stamped into channel messages + memory writes
// for traceability so operators can correlate `last_run_id` on a
// failed schedule to the hook delivery that follow-on consumed.
//
// withResult says runID names THE run whose answer a channel.publish hook's
// include_result reports. A caller that reports no single run (the
// consolidation fan-out) passes false, and those hooks publish no result.
func (s *Scheduler) dispatchHooks(ctx context.Context, scheduleName string, def scheduleDef, runID, agentID string, withResult bool) {
	for i, h := range def.OnComplete {
		if !withResult {
			h.IncludeResult = false
		}
		if err := s.dispatchOneHook(ctx, scheduleName, def.UserID, def.Agent, def.TenantID, h, runID, agentID); err != nil {
			s.logger.Warn("scheduler: schedule on_complete hook failed",
				"schedule", scheduleName, "hook", i, "hook_kind", h.Kind, "err", err)
		}
	}
}

func (s *Scheduler) dispatchOneHook(ctx context.Context, scheduleName, userID, agentName, tenantID string, h scheduleHook, runID, agentID string) error {
	switch h.Kind {
	case "channel.publish":
		return s.dispatchChannelPublish(ctx, scheduleName, userID, agentName, tenantID, h, runID, agentID)
	case "memory.set":
		return s.dispatchMemorySet(ctx, scheduleName, userID, tenantID, h)
	case "mcp.call":
		return s.dispatchMCPCall(ctx, h)
	case "":
		return fmt.Errorf("hook missing required `kind`")
	default:
		return fmt.Errorf("unknown hook kind %q (must be one of: channel.publish, mcp.call, memory.set)", h.Kind)
	}
}

func (s *Scheduler) dispatchChannelPublish(ctx context.Context, scheduleName, userID, agentName, tenantID string, h scheduleHook, runID, agentID string) error {
	if h.Channel == "" {
		return fmt.Errorf("channel.publish missing `channel`")
	}
	msg := map[string]any{
		"schedule_name": scheduleName,
		"run_id":        runID,
		"agent_id":      agentID,
		"payload":       h.Payload,
	}
	if h.IncludeResult && runID != "" {
		// Read only when asked: a hook without include_result publishes
		// exactly what it did before, and costs no run read.
		text, err := hookresult.FinalText(ctx, s.store, runID)
		if err != nil {
			// The message still goes out (result null): its consumers wait for
			// the tick, and a missing answer is better told than withheld.
			s.logger.Warn("scheduler: on_complete include_result: read the run's answer failed", "schedule", scheduleName, "run_id", runID, "err", err)
		}
		hookresult.Add(msg, text)
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	target, err := s.resolvePublishTarget(ctx, tenantID, h.Channel, userID, agentName)
	if err != nil {
		return err
	}
	req := channels.WriteRequest{
		Channel: h.Channel,
		// RFC N: the owning tenant comes from the schedule def (def.TenantID),
		// threaded down from dispatchHooks — never from the hook payload.
		TenantID:    tenantID,
		Scope:       target.Scope,
		ScopeID:     target.ScopeID,
		Payload:     payload,
		PublishedBy: userID,
		MaxMessages: target.MaxMessages,
	}
	// The channel's DECLARED retention applies. This used to pass 0/0 with a
	// note that per-channel sizing was an operator concern the publish path
	// could not see — it can see it now that the resolver carries it, and
	// "the operator configured a cap that never reached the writer" is not a
	// division of concerns, it is a leak. A hold is the writer's decision.
	if target.DefaultTTL > 0 {
		req.ExpiresAt = time.Now().Add(time.Duration(target.DefaultTTL) * time.Second)
	}
	return s.writeChannel(ctx, req)
}

// resolvePublishTarget returns where a scheduler channel write lands — the
// (scope, scopeID) an on_complete: channel.publish hook or an RFC CY channel
// tick should write under, plus the channel's declared retention.
//
// With a resolver wired (the normal path), it honors the channel's DECLARED
// scope (F37 / RFC T): a `scope: global` channel publishes at global/"" so a
// global reader (admin peek, Channel.await/subscribe resolving global) can
// see it — not under the run's user scope where it would be invisible. The
// run's userID / agentName fill scope_id for user / agent channels. An
// undeclared channel is an operator error and fails the hook loudly (logged
// by dispatchHooks) rather than silently mis-scoping.
//
// With no resolver (nil — small embeds / tests that don't wire one), it
// falls back to the legacy behavior: user scope when the schedule has a
// user_id, else global.
func (s *Scheduler) resolvePublishTarget(ctx context.Context, tenantID, channel, userID, agentName string) (publishTarget, error) {
	// A workspace's own channel (RFC HL §2) is refused at authoring; a row
	// written before that check, or a resolver that is not wired (which
	// would publish to any name), must not reach it either.
	if wsspec.IsReservedChannelName(channel) {
		return publishTarget{}, fmt.Errorf("channel.publish: channel %q is a workspace's own channel, which a schedule may not publish on", channel)
	}
	if s.chScope == nil {
		if userID != "" {
			return publishTarget{Scope: store.MemoryScopeUser, ScopeID: userID}, nil
		}
		return publishTarget{Scope: store.MemoryScopeGlobal}, nil
	}
	declared, ok := s.chScope(ctx, tenantID, channel)
	if !ok {
		return publishTarget{}, fmt.Errorf("channel.publish: channel %q is not declared (static yaml or runtime substrate)", channel)
	}
	out := publishTarget{DefaultTTL: declared.DefaultTTL, MaxMessages: declared.MaxMessages}
	switch declared.Scope {
	case "global":
		out.Scope = store.MemoryScopeGlobal
	case "tenant":
		// Shared across the tenant (scope_id ""), isolated from other tenants
		// by the message's tenant — the same keying the Channel tool uses.
		out.Scope = store.MemoryScopeTenant
	case "user":
		if userID == "" {
			return publishTarget{}, fmt.Errorf("channel.publish: channel %q has scope=user but schedule has no user_id", channel)
		}
		out.Scope, out.ScopeID = store.MemoryScopeUser, userID
	case "agent":
		if agentName == "" {
			return publishTarget{}, fmt.Errorf("channel.publish: channel %q has scope=agent but schedule has no agent", channel)
		}
		out.Scope, out.ScopeID = store.MemoryScopeAgent, agentName
	default:
		return publishTarget{}, fmt.Errorf("channel.publish: channel %q has unknown scope %q", channel, declared.Scope)
	}
	return out, nil
}

// publishTarget is where one scheduler channel write lands and how long it may
// stay — the resolved form of the channel's declaration.
//
// Retention travels WITH the address because the two are answered by the same
// lookup and forgetting the second half is invisible: the write succeeds, the
// operator's declared `default_ttl` and `max_messages` simply never apply, and
// the table grows at cron cadence until someone goes looking.
type publishTarget struct {
	Scope       store.MemoryScope
	ScopeID     string
	DefaultTTL  int
	MaxMessages int
}

func (s *Scheduler) dispatchMemorySet(ctx context.Context, scheduleName, userID, tenantID string, h scheduleHook) error {
	if h.Scope == "" || h.Key == "" {
		return fmt.Errorf("memory.set missing `scope` or `key`")
	}
	var scope store.MemoryScope
	scopeID := ""
	// RFC BL: agent/user-scoped memory is partitioned by the schedule def's
	// tenant (the run fires as this tenant — sourced from the def row via
	// migration 0042, NOT a run ctx there is none). global scope is the
	// cross-tenant shared partition and stays "".
	memTenant := tenantID
	switch h.Scope {
	case "agent":
		// Agent-scoped memory uses the agent name as scope_id, but
		// scheduler-driven hooks don't run "as an agent" the way an
		// in-loop tool call does. Using scheduleName here gives a
		// stable, operator-recognisable key. Operators wanting strict
		// agent-scope can use `user` scope with the run's user_id
		// instead.
		scope = store.MemoryScopeAgent
		scopeID = scheduleName
	case "user":
		if userID == "" {
			return fmt.Errorf("memory.set scope=user but schedule has no user_id")
		}
		scope = store.MemoryScopeUser
		scopeID = userID
	case "global":
		scope = store.MemoryScopeGlobal
		memTenant = ""
	default:
		return fmt.Errorf("memory.set: unknown scope %q (must be agent|user|global)", h.Scope)
	}
	value, err := json.Marshal(h.Payload)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	return s.store.MemorySet(ctx, memTenant, scope, scopeID, h.Key, value, 0)
}

func (s *Scheduler) dispatchMCPCall(ctx context.Context, h scheduleHook) error {
	if h.Server == "" || h.Tool == "" {
		return fmt.Errorf("mcp.call missing `server` or `tool`")
	}
	if s.mcp == nil {
		return fmt.Errorf("mcp.call hook fired but no MCPCaller wired (operator must enable MCP pool)")
	}
	_, err := s.mcp.Call(ctx, h.Server, h.Tool, h.Args)
	return err
}
