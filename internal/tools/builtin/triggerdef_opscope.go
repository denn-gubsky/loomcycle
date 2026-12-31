package builtin

import (
	"context"
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/auth"
)

// TriggerDefMissingScope reports the scope the principal on ctx lacks for the
// op in a ScheduleDef or WebhookDef input, and that op; scope is "" when the
// call may proceed.
//
// A trigger is a stored start of runs: it fires later, with no token in hand.
// So an op that writes a version or puts one back in service needs the scope
// POST /v1/runs needs, or a token refused there could start the same run
// through a schedule or a webhook. Every delivery kind is held alike: a fork
// can turn one into another. Reading and retiring start nothing.
//
// Like TeamDefMissingScope it is for the OPERATOR surfaces only, and must
// never be called from Execute: inside a run the agent's own grants decide.
// No principal (no authentication configured, or the stdio launcher) is the
// operator and lacks nothing. An input that does not parse is left for Execute
// to report.
func TriggerDefMissingScope(ctx context.Context, raw json.RawMessage) (op, scope string) {
	p, ok := auth.PrincipalFromContext(ctx)
	if !ok || auth.HasScope(p.Scopes, auth.ScopeRunsCreate) {
		return "", ""
	}
	// The two fields both tools' input types declare alike, so the op judged
	// here is the op Execute will run.
	var in struct {
		Op      string `json:"op"`
		Retired *bool  `json:"retired"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", ""
	}
	switch in.Op {
	case "create", "fork", "add_hook", "remove_hook":
		return in.Op, auth.ScopeRunsCreate
	case "retire":
		// retired: false is the un-retire.
		if in.Retired != nil && !*in.Retired {
			return in.Op, auth.ScopeRunsCreate
		}
	}
	return "", ""
}
