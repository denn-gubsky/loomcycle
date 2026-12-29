package store

import (
	"context"
	"encoding/json"
)

// CodeAuthorStore answers what the code authoring rule (RFC JF) asks of the
// whole deployment: how many principals there are, whether there were ever
// several, and which definitions in force hold code.
type CodeAuthorStore interface {
	// OperatorTokenDefCountPrincipals counts the principals live stored tokens
	// stand for: one per (tenant, name), so a rotation's grace period does not
	// count twice. A token whose only scopes are "workers:attach" and
	// "metrics:read" (at least one of them) is a machine, not a principal.
	// The default of LOOMCYCLE_CODEJS_AUTHORING reads it (RFC JF 4.4).
	OperatorTokenDefCountPrincipals(ctx context.Context) (int, error)
	// SetCodeAuthoringRule tells the store when stored principals and live
	// admin tokens, counted with what the configuration adds, make more than
	// one principal. OperatorTokenDefCreate asks it inside the insert's own
	// transaction and closes there, so no token that makes a second principal
	// can exist without the mark. Set once at start; unset, a create closes
	// nothing.
	SetCodeAuthoringRule(several func(storedPrincipals, activeAdmins int) bool)
	// CodeAuthoringClosed reports whether the deployment ever had more than
	// one principal, or a sign-in gate, so the default stays closed however
	// few are left. One row every replica shares.
	CodeAuthoringClosed(ctx context.Context) (bool, error)
	// CodeAuthoringClose records it, keeping the first time. Nothing takes it
	// back: the operator reopens code authoring with the setting.
	CodeAuthoringClose(ctx context.Context) error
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
	// CodeAuthorUnknown: the version carries code on from a row nobody recorded
	// an author for. A row older than the column has "", which means the same.
	// Its other marks do not answer for the code: operator_authored may be the
	// tenant's operator, and says who saved the version, not whose code it is.
	CodeAuthorUnknown = "unknown"
)

// ActiveCodeDef is one definition EachActiveCodeDef found.
type ActiveCodeDef struct {
	// Family is "agent", "team" or "hook".
	Family, TenantID, Name, DefID string
	Version                       int
	Definition                    json.RawMessage
	// Author is the row's CodeAuthorClass; "" for one older than the column.
	Author string
}
