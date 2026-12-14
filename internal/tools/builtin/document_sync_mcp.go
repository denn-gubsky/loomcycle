package builtin

// document_sync_mcp.go — RFC IC 3.6: the core's MCP caller for a sync binding
// whose remote is reached through a mounted MCP server (kind skybits, P5).
//
// A sync runs outside a run, or inside a run on someone else's behalf, so it
// cannot call MCP tools the way a run does. Each call:
//
//   - acts as the binding's subject: the tenant and subject the binding
//     records, no agent (syncActor.context), so the server's $oauth: or $cred:
//     credential resolves for that subject, user over tenant;
//   - reaches only a server the subject's tenant or the operator configured,
//     and only a tool the operator's tools filter shows (mcp.SyncTools);
//   - may call only the tools the adapter declares (skybitsSyncTools); any
//     other is refused before the server is reached, so a remote reference or
//     a document's text can never steer a sync to another tool;
//   - is asked of the subject's access-control rules as a run's call of that
//     tool would be (invoke on mcp:<server>/<tool>), read again for every
//     sync with the rest of the binding subject's rights (Q11);
//   - is bounded: at most syncMCPMaxResultBytes of its answer is read;
//   - writes one audit line (document_sync_mcp), refused calls included,
//     naming the server, the tool and how it went, never the arguments or the
//     answer.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// SyncMCP calls a mounted MCP server's tool as the identity on ctx
// (mcp.SyncTools).
type SyncMCP interface {
	Call(ctx context.Context, server, tool string, args json.RawMessage, maxBytes int) (mcp.SyncResult, error)
}

// syncMCPMaxResultBytes bounds what one call's answer may hold: a Skybits doc's
// HTML is read whole (skybits.MaxHTMLBytes) inside a JSON envelope.
const syncMCPMaxResultBytes = 9 << 20

// Outcomes of an MCP call, as the audit line records them.
const (
	syncMCPOutcomeOK        = "ok"
	syncMCPOutcomeToolError = "tool_error"
	syncMCPOutcomeRefused   = "refused"
	syncMCPOutcomeFailed    = "failed"
)

// errSyncMCPRefused is a call the caller refused before reaching the server:
// a tool the adapter does not declare, or one the subject's rules do not let
// it invoke.
var errSyncMCPRefused = errors.New("the sync may not call this MCP tool")

// errSyncMCPUnavailable is a binding whose server has no MCP caller here.
var errSyncMCPUnavailable = errors.New("MCP-backed document sync is not set up on this server")

// syncMCPCaller is one sync's caller: the binding, the server its source
// names, the tools its adapter declares and the subject's rules.
type syncMCPCaller struct {
	d        *Document
	b        syncBinding
	server   string
	declared map[string]bool
	// acl is the binding subject's rule set (bindingSubjectACL); nil when no
	// access-control set is in force.
	acl *authz.Effective
	// target names the document on the audit line: document:<scope>:<id>.
	target string
}

// call calls tool with args. A tool error comes back as a result with IsError,
// not as an error: what it means is the adapter's to read.
func (c *syncMCPCaller) call(ctx context.Context, tool string, args any) (mcp.SyncResult, error) {
	if !c.declared[tool] {
		c.audit(ctx, tool, syncMCPOutcomeRefused)
		return mcp.SyncResult{}, fmt.Errorf("%w: %s is not one of the tools this kind of binding calls", errSyncMCPRefused, tool)
	}
	if !c.mayInvoke(ctx, tool) {
		c.audit(ctx, tool, syncMCPOutcomeRefused)
		return mcp.SyncResult{}, fmt.Errorf("%w: the binding's subject may not invoke mcp:%s/%s", errSyncMCPRefused, c.server, tool)
	}
	if c.d.SyncMCP == nil {
		c.audit(ctx, tool, syncMCPOutcomeFailed)
		return mcp.SyncResult{}, errSyncMCPUnavailable
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return mcp.SyncResult{}, fmt.Errorf("encode the %s call: %w", tool, err)
	}
	res, err := c.d.SyncMCP.Call(c.b.actor().context(ctx), c.server, tool, raw, syncMCPMaxResultBytes)
	switch {
	case err != nil:
		c.audit(ctx, tool, syncMCPOutcomeFailed)
		return mcp.SyncResult{}, err
	case res.IsError:
		c.audit(ctx, tool, syncMCPOutcomeToolError)
	default:
		c.audit(ctx, tool, syncMCPOutcomeOK)
	}
	return res, nil
}

// mayInvoke asks the subject's rules for invoke on the tool, as a run's call
// of mcp__<server>__<tool> is asked. With no rule set in force the call is
// allowed unless the deployment enforces rules, as for a run held to none.
func (c *syncMCPCaller) mayInvoke(ctx context.Context, tool string) bool {
	if c.acl == nil && authz.ModeFrom(ctx) != authz.ModeEnforce {
		return true
	}
	r := authz.Evaluate(ctx, c.acl, "invoke", authz.ResourceForTool("mcp__"+c.server+"__"+tool), true)
	return r.Allowed && !r.Unavailable
}

// audit records one call. A sink failure is logged, never fatal: the call
// already happened.
func (c *syncMCPCaller) audit(ctx context.Context, tool, outcome string) {
	if c.d.Audit == nil {
		return
	}
	ev := audit.Event{
		TS: time.Now().UTC(), Action: "document_sync_mcp", ActorTenant: c.b.TenantID, ActorSubject: c.b.Subject,
		TargetTenant: c.b.TenantID, TargetName: c.target, DocSyncKind: c.b.Kind,
		DocSyncMCPServer: c.server, DocSyncMCPTool: tool, DocSyncMCPOutcome: outcome,
	}
	if err := c.d.Audit.Record(ev); err != nil {
		slog.ErrorContext(ctx, "document sync: MCP call audit record failed", "err", err)
	}
}
