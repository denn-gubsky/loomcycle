package builtin

import (
	"context"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IK — set_lend_to changes which child agents an agent-scope credential
// is lent to, without its value, with exactly the authority that writes the
// row: the agent for a credential it wrote (from its own run, scope agent),
// the placer for one an operator placed for the agent (outside a run, with
// scope_id). The engine checks the row's placed_by against placer and writes
// only over the row it checked, so an agent can never change the lend of a
// credential an operator placed for it, and nothing but lend_to, and who set
// it, is ever touched.

// execSetLendTo is set_lend_to on id. placer is "" for the agent's own call,
// the placer's name for a placement.
func (c *CredentialDef) execSetLendTo(ctx context.Context, id credential.Identity, in credentialDefInput, placer string) (tools.Result, error) {
	if id.Scope != "agent" {
		return errValidation("set_lend_to: lend_to is taken only by an agent-scope credential",
			"Pass scope \"agent\"."), nil
	}
	if id.Name == "" {
		return errValidation("set_lend_to: name is required", ""), nil
	}
	if in.LendTo == nil {
		return errValidation("set_lend_to: lend_to is required",
			"Pass the child agents (names or /-globs) it is lent to, or [] to lend it to no one."), nil
	}
	lendTo, err := credential.NormalizeLendTo(id.Scope, in.LendTo)
	if err != nil {
		return errValidation("set_lend_to: "+err.Error(), ""), nil
	}
	// Whom the lend ends with: a member who may set it only as the holder.
	var lender *credential.Writer
	if c.heldToAgent(ctx, id.Scope) {
		lender = agentWriter(ctx, id)
	}
	// placed_by is the placer, "" for the agent's own credential; the agent
	// travels in credential_agent.
	row, err := c.recorded(ctx, func(credential.Meta) audit.Event {
		return credentialEvent(ctx, "credential_lend_set", id, placer, "lend_to_changed")
	}, nil, func(ctx context.Context) (credential.Meta, error) {
		return c.Engine.SetLendTo(ctx, id, *lendTo, placer, lender)
	})
	var nf *store.ErrNotFound
	switch {
	case errors.As(err, &nf):
		return errNotFound(fmt.Sprintf("set_lend_to: no credential %q in that agent scope", id.Name),
			"Create it first; set_lend_to changes an existing credential."), nil
	case errors.Is(err, credential.ErrLendToNotOwner) && placer == "":
		return errPermission(fmt.Sprintf("set_lend_to: %q was placed for this agent by an operator; only its placer may change its lend_to, from outside a run", id.Name),
			"Ask the operator who placed it."), nil
	case errors.Is(err, credential.ErrLendToNotOwner):
		return errBusiness(fmt.Sprintf("set_lend_to: conflict: %q in that agent scope was not placed by you", id.Name),
			"It is the agent's own credential, or another operator's placement; ask whoever wrote it."), nil
	case errors.Is(err, credential.ErrLendToKind):
		return errValidation("set_lend_to: "+err.Error(), "Only a secret is lent."), nil
	case err != nil:
		return credentialWriteFailure("set_lend_to", err), nil
	}
	out := credentialMeta(row, "lend_to_set")
	if _, ok := out["lend_to"]; !ok {
		out["lend_to"] = []string{}
	}
	return jsonResult(out)
}
