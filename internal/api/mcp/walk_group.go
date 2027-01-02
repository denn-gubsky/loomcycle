package mcp

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// handleWalkGroup serves the `walk_group` tool: op=list | set | delete,
// delegating to the shared connector so this transport cannot differ from HTTP
// or gRPC in who may write a group or what is refused.
func handleWalkGroup(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var p connector.WalkGroupRequest
	if len(args) > 0 {
		if err := json.Unmarshal(args, &p); err != nil {
			return toolErr("invalid walk_group arguments: " + err.Error()), nil
		}
	}
	if p.Op == "" {
		p.Op = "list"
	}
	res, err := env.connector.WalkGroup(ctx, p)
	if err != nil {
		return walkGroupToolErr(p.Op, err), nil
	}
	return toolResultJSON(res), nil
}

// walkGroupToolErr says which refusal it is in a form an agent can act on.
func walkGroupToolErr(op string, err error) *loommcp.CallToolResult {
	info := tools.ErrorInfo{Category: tools.CategoryBusiness}
	switch {
	case errors.Is(err, connector.ErrWalkGroupInvalid):
		info.Category, info.Description = tools.CategoryValidation, "pass a name of a-z, A-Z, 0-9, _, ., / and - (at most 128) and a max_running from 1 to 1000"
	case errors.Is(err, connector.ErrWalkGroupInUse):
		info.Description = "wait for the group's walks to end, or cancel them, then delete it"
	case errors.Is(err, connector.ErrWalkGroupNotFound):
		info.Description = "list the groups to see their names"
	default:
		return toolErrFrom("walk_group "+op, err)
	}
	res := toolErr("walk_group " + op + ": " + err.Error())
	res.StructuredContent = loommcp.StructuredErrorJSON(info)
	return res
}

// walkGroupMissingScope is toolOpMissingScope for walk_group: every member
// lists, and a write needs substrate:tenant. An op that cannot be read counts
// as a write.
func walkGroupMissingScope(ctx context.Context, args json.RawMessage) (op, scope string) {
	var head opTwinHead
	_ = json.Unmarshal(args, &head)
	if head.Op == "" || head.Op == "list" {
		return "", ""
	}
	if p, ok := auth.PrincipalFromContext(ctx); ok && !auth.HasScope(p.Scopes, auth.ScopeTenant) {
		return head.Op, auth.ScopeTenant
	}
	return "", ""
}

// walkGroupToolDescriptor is the `walk_group` tool.
func walkGroupToolDescriptor() loommcp.ToolDescriptor {
	return loommcp.ToolDescriptor{
		Name: "walk_group",
		Description: "Set how many team walks run at once. A walk group is a name and a number; a team counts its walks in one by naming it in its definition (walk_limit: {\"group\": \"dev\"}), and several teams may share one. " +
			"A walk over the number waits with status queued and starts by itself when one ends. " +
			"op=list (default) returns the tenant's groups, each with max_running and how many of its walks run and wait now (running, queued). " +
			"op=set with a name and a max_running creates the group or changes its number, which takes effect at once: a higher one starts waiting walks, a lower one stops none and starts no more until fewer run. " +
			"op=delete removes a group; it is refused while walks of it run or wait, and teams that still name it then cannot start. " +
			"Every member may list; set and delete are for an admin or a tenant operator. The tenant is your own unless you are an admin and pass another. " +
			"Do NOT use it to put a team in a group (edit the team with teamdef), to see which walks wait (list_walks with status queued) or to stop one (cancel_run). " +
			"Do NOT use it to limit ordinary agent runs or tokens.",
		InputSchema: rawJSON(`{
			"type": "object",
			"properties": {
				"op":          {"type": "string", "enum": ["list", "set", "delete"], "description": "list (default), set or delete."},
				"name":        {"type": "string", "description": "set, delete: the group, 1 to 128 characters of a-z, A-Z, 0-9, _, ., / and -."},
				"max_running": {"type": "integer", "minimum": 1, "maximum": 1000, "description": "set: how many of the group's walks run at once."},
				"tenant":      {"type": "string", "description": "Admin only: whose groups. Without it an admin lists every tenant's and writes its own. For anyone else naming another tenant in a write is refused."}
			}
		}`),
	}
}
