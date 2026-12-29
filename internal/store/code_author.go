package store

import (
	"context"
	"encoding/json"
)

// CodeAuthorStore answers the two questions the code authoring rule (RFC JF)
// asks of the whole deployment: how many principals there are, and which
// definitions in force hold code.
type CodeAuthorStore interface {
	// OperatorTokenDefCountPrincipals counts the principals live stored tokens
	// stand for: one per (tenant, name), so a rotation's grace period does not
	// count twice. A token whose only scopes are "workers:attach" and
	// "metrics:read" (at least one of them) is a machine, not a principal.
	// The default of LOOMCYCLE_CODEJS_AUTHORING reads it (RFC JF 4.4).
	OperatorTokenDefCountPrincipals(ctx context.Context) (int, error)
	// EachActiveCodeDef calls fn for the version each tenant's active pointer
	// names, retired ones left out, on the agent, team and hook planes, of
	// every tenant, whose definition may hold code: the filter is textual, so
	// the caller decides. fn must not call the store: on SQLite the read holds
	// the connection. An error from fn stops the walk and is returned.
	EachActiveCodeDef(ctx context.Context, fn func(ActiveCodeDef) error) error
}

// The classes CodeAuthorClass takes: who stored a definition's code. An
// administrator is trusted with it wherever it is read; the rest are named so
// an operator can find code written by someone who could not write it now.
const (
	CodeAuthorAdmin          = "admin"
	CodeAuthorTenantOperator = "tenant_operator"
	CodeAuthorMember         = "member"
	CodeAuthorRun            = "run"
	// CodeAuthorOperator is what a row older than the column says at most: an
	// operator wrote it, the deployment's or the tenant's. A later version that
	// carries the same code keeps it.
	CodeAuthorOperator = "operator"
	// CodeAuthorUnknown: the version carries code on from a row nobody recorded
	// an author for. Written out, never left empty: an empty class reads as a
	// row older than the column, and then the row's other marks, which say who
	// saved this version and not whose code it is, would answer for the code.
	CodeAuthorUnknown = "unknown"
)

// EffectiveCodeAuthor reads a row's class, and for a row older than the column
// what the row's other marks say: byOperator is that it was operator-authored
// or copied from the operator's files. "" = not known.
func EffectiveCodeAuthor(class string, byOperator bool) string {
	if class == "" && byOperator {
		return CodeAuthorOperator
	}
	return class
}

// ActiveCodeDef is one definition EachActiveCodeDef found.
type ActiveCodeDef struct {
	// Family is "agent", "team" or "hook".
	Family, TenantID, Name, DefID string
	Version                       int
	Definition                    json.RawMessage
	// Author is EffectiveCodeAuthor of the row. A hook row has no
	// operator_authored; its promoter's class stands in, since a hook is
	// promoted by whoever wrote it unless somebody else promoted it later.
	Author string
}
