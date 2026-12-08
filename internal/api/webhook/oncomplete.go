package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/hookresult"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// dispatchOnComplete fires each of a WebhookDef's on_complete hooks after a
// spawned run has completed (WH-5b). It MIRRORS the scheduler's dispatch in
// internal/scheduler/dispatch.go rather than importing it — the receiver and
// the scheduler already duplicate the WebhookDef/ScheduleDef hook shape
// (config.ScheduledRunHook), so replicating the two wired arms here keeps the
// two surfaces decoupled and avoids a scheduler refactor.
//
// Hooks are best-effort: the run has ALREADY completed, so a hook failure is
// logged and the next hook runs. This function never returns an error, never
// panics, and never affects the accept/reject decision of the inbound request
// (which was made long before the run finished).
//
// runID + agentID are stamped into channel messages for traceability.
// userID selects the scope: when non-empty, channel.publish + memory.set
// land under the user keyspace; otherwise global (agent scope keys on the
// webhook NAME, matching the scheduler's stable-key choice).
func (rec *Receiver) dispatchOnComplete(ctx context.Context, name string, wd config.Webhook, runID, agentID, userID string) {
	for i, h := range wd.OnComplete {
		if err := rec.dispatchOneOnComplete(ctx, name, wd.TenantID, h, runID, agentID, userID); err != nil {
			rec.logger.Warn("webhook: on_complete hook failed", "webhook", name, "hook_index", i, "hook_kind", h.Kind, "err", err)
		}
	}
}

func (rec *Receiver) dispatchOneOnComplete(ctx context.Context, name, tenantID string, h config.ScheduledRunHook, runID, agentID, userID string) error {
	switch h.Kind {
	case "channel.publish":
		return rec.dispatchOnCompleteChannelPublish(ctx, name, tenantID, h, runID, agentID, userID)
	case "memory.set":
		return rec.dispatchOnCompleteMemorySet(ctx, name, tenantID, h, userID)
	case "mcp.call":
		// The receiver has no MCPCaller wired (exactly like the scheduler's
		// nil case). Log + skip — never fail the (already-completed) run.
		rec.logger.Warn("webhook: on_complete mcp.call not wired (no MCPCaller)", "webhook", name)
		return nil
	case "":
		// Defensive: validation (WH-1/WH-2) should have rejected a kind-less
		// hook at write time. Log + skip rather than fail.
		rec.logger.Warn("webhook: on_complete hook missing kind — skipping", "webhook", name)
		return nil
	default:
		rec.logger.Warn("webhook: on_complete unknown hook kind — skipping", "webhook", name, "hook_kind", h.Kind)
		return nil
	}
}

// dispatchOnCompleteChannelPublish mirrors scheduler.dispatchChannelPublish.
// The published payload carries the webhook name + run/agent ids alongside
// the operator-declared hook payload so a downstream consumer can correlate
// the delivery to the run that produced it.
func (rec *Receiver) dispatchOnCompleteChannelPublish(ctx context.Context, name, tenantID string, h config.ScheduledRunHook, runID, agentID, userID string) error {
	if h.Channel == "" {
		return fmt.Errorf("channel.publish missing `channel`")
	}
	if rec.publisher == nil {
		return fmt.Errorf("channel.publish hook fired but no channel writer wired")
	}
	msg := map[string]any{
		"webhook_name": name,
		"run_id":       runID,
		"agent_id":     agentID,
		"payload":      h.Payload,
	}
	if h.IncludeResult && runID != "" {
		// Read only when asked, so a hook without include_result publishes
		// exactly what it did before. The run row is read through an optional
		// interface: WebhookStore does not carry GetRun, and store.Store (what
		// is wired in production) has it.
		var text string
		if r, ok := rec.store.(hookresult.RunReader); ok {
			var rerr error
			if text, rerr = hookresult.FinalText(ctx, r, runID); rerr != nil {
				rec.logger.Warn("webhook: on_complete include_result: read the run's answer failed", "webhook", name, "run_id", runID, "err", rerr)
			}
		} else {
			rec.logger.Warn("webhook: on_complete include_result: no run reader wired — result is null", "webhook", name)
		}
		hookresult.Add(msg, text)
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	scope := store.MemoryScopeGlobal
	scopeID := ""
	if userID != "" {
		scope = store.MemoryScopeUser
		scopeID = userID
	}
	// Through the channel writer, which decides from the channel's definition
	// whether the message is delivered or held — like every other write to
	// that channel. The rest of the definition (max_messages, default_ttl, the
	// declared scope) is still not consulted here: this path has always passed
	// 0 and derived the scope from the user id, and widening that moves where
	// existing messages LAND, which is a separate change.
	//
	// RFC N: the owning tenant comes from the webhook def (wd.TenantID),
	// threaded down from dispatchOnComplete — never from the hook payload.
	_, err = rec.publisher.PublishNow(ctx, h.Channel, tenantID, scope, scopeID, payload, userID, 0, 0)
	return err
}

// dispatchOnCompleteMemorySet mirrors scheduler.dispatchMemorySet. agent
// scope keys on the webhook NAME (a stable, operator-recognisable key, since
// a webhook hook doesn't run "as an agent" the way an in-loop tool call
// does); user scope requires a userID; global has no scope id.
func (rec *Receiver) dispatchOnCompleteMemorySet(ctx context.Context, name, tenantID string, h config.ScheduledRunHook, userID string) error {
	if h.Scope == "" || h.Key == "" {
		return fmt.Errorf("memory.set missing `scope` or `key`")
	}
	if rec.store == nil {
		return fmt.Errorf("memory.set hook fired but no store wired")
	}
	var scope store.MemoryScope
	scopeID := ""
	// RFC BL: agent/user-scoped memory is partitioned by the webhook def's tenant
	// (the spawned run fires as this tenant — sourced from the def row via
	// migration 0044, NOT a run ctx there is none). global scope is the
	// cross-tenant shared partition and stays "".
	memTenant := tenantID
	switch h.Scope {
	case "agent":
		scope = store.MemoryScopeAgent
		scopeID = name
	case "user":
		if userID == "" {
			return fmt.Errorf("memory.set scope=user but delivery has no user_id")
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
	// ttl = 0 means no expiry, mirroring the scheduler's memory.set hook.
	return rec.store.MemorySet(ctx, memTenant, scope, scopeID, h.Key, value, time.Duration(0))
}
