package credential

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/skillmatch"
)

// RFC IK — a parent agent lends one of its agent-scope credentials to the
// children it starts.
//
// The grant is lend_to on the credential row: the child agents (names or
// `/`-globs, matched as a `spawn:` list is) that may use it. When a child
// starts in a run with no user scope, and its parent's spawn list allows it,
// the runtime records on the child's run the names whose lend_to named it
// then (runident.CredentialLend). For a recorded name the child resolves its
// own agent scope, its user scope (empty in such runs), then the PARENT's
// agent scope, and never the tenant's: a recorded lend that can no longer be
// used is refused. Every other name resolves as it always did.

// ErrLendUnavailable refuses a credential a child was lent at its start when
// the lend can no longer be used: the parent's credential is gone, its lend_to
// no longer names the child, or the member who set lend_to as the parent's
// holder holds it no more. Nothing stands in for it, not the
// tenant's credential of the same name: a lent name means the parent's.
var ErrLendUnavailable = errors.New("credential: this credential was lent to this agent by the agent that started it, and the lend can no longer be used")

// ErrLendToScope refuses lend_to on a credential outside an agent's scope.
var ErrLendToScope = errors.New("credential: lend_to is taken only on an agent-scope credential")

// ErrLendToKind refuses lend_to on a crypto key or an OAuth credential: only
// a secret is lent.
var ErrLendToKind = errors.New("credential: only a secret is lent; a crypto key or an OAuth credential takes no lend_to")

// maxLendTo bounds a lend_to list; maxLendToEntry one entry.
const (
	maxLendTo      = 64
	maxLendToEntry = 256
)

// NormalizeLendTo checks a lend_to list for a credential in scope. nil (the
// caller said nothing) stays nil; an empty list means "lent to no one". A
// non-empty list is refused outside the agent scope. Each entry is an agent
// name or a `/`-glob, optionally with a leading `-` that denies, as in a
// `spawn:` list. Duplicates are dropped; the order is kept.
func NormalizeLendTo(scope string, in *[]string) (*[]string, error) {
	if in == nil {
		return nil, nil
	}
	if len(*in) > 0 && scope != "agent" {
		return nil, fmt.Errorf("%w (this one is in %s scope)", ErrLendToScope, scope)
	}
	if len(*in) > maxLendTo {
		return nil, fmt.Errorf("credential: lend_to names %d entries; at most %d", len(*in), maxLendTo)
	}
	out := make([]string, 0, len(*in))
	seen := make(map[string]bool, len(*in))
	for i, raw := range *in {
		entry := strings.TrimSpace(raw)
		if err := validLendToEntry(entry); err != nil {
			return nil, fmt.Errorf("credential: lend_to[%d]: %w", i, err)
		}
		if seen[entry] {
			continue
		}
		seen[entry] = true
		out = append(out, entry)
	}
	return &out, nil
}

// validLendToEntry is config.ValidateSpawn's rule for one entry, kept here
// because the credential layer sits below config.
func validLendToEntry(entry string) error {
	if len(entry) > maxLendToEntry {
		return fmt.Errorf("entry is longer than %d characters", maxLendToEntry)
	}
	pat := entry
	if pat != "" && (pat[0] == '+' || pat[0] == '-') {
		pat = pat[1:]
	}
	if pat == "" {
		return fmt.Errorf("entry %q names no agent", entry)
	}
	for _, seg := range strings.Split(pat, "/") {
		if seg == "" {
			return fmt.Errorf("entry %q has an empty segment", entry)
		}
		if seg == "." || seg == ".." {
			return fmt.Errorf("entry %q has a %q segment; name the agent by its full name", entry, seg)
		}
		for i := 0; i < len(seg); i++ {
			if c := seg[i]; c < 0x21 || c == 0x7f {
				return fmt.Errorf("entry %q has a space or control character", entry)
			}
		}
	}
	return nil
}

// LendsTo reports whether a lend_to list names child. A list with no allow
// entry names no one.
func LendsTo(lendTo []string, child string) bool {
	return child != "" && len(lendTo) > 0 && skillmatch.HasPositive(lendTo) && skillmatch.Allowed(lendTo, child)
}

// LentTo returns the names of parent's agent-scope credentials in tenantID
// whose lend_to names child, sorted: what a child records when it starts
// (RFC IK). Names only; nothing is opened. A crypto key or an OAuth
// credential is never lent, whatever its row says.
func (e *Engine) LentTo(ctx context.Context, tenantID, parent, child string) ([]string, error) {
	if parent == "" || child == "" {
		return nil, nil
	}
	rows, err := e.store.CredentialDefList(ctx, tenantID, "agent", parent)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rows {
		if isCryptoDef(r.Definition) || isOAuthDef(r.Definition) {
			continue
		}
		if LendsTo(r.LendTo, child) {
			out = append(out, r.Name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// lendFor returns the run's lend when a lookup of name for agentName must go
// through it: the run on ctx was started with no user scope by its trigger
// (CredentialsNoUserScope, not a person's run whose scope was withheld
// later), the caller passed no user, and its record lends name to exactly this agent. A lookup for
// another agent name, or for no agent at all (a tenant-scope lookup), never
// uses it.
func lendFor(ctx context.Context, agentName, userID, name string) *runident.CredentialLend {
	if agentName == "" || userID != "" {
		return nil
	}
	ident := runident.From(ctx)
	if !ident.LendEligible || !ident.CredentialsNoUserScope || !ident.CredentialLend.Lends(agentName, name) {
		return nil
	}
	return ident.CredentialLend
}

// findLent finds name in the lending parent's agent scope, for a child the
// run's record says it was lent to. Every way the lend can fail is a refusal
// with found set, so no caller falls back to the tenant's credential.
func (e *Engine) findLent(ctx context.Context, tenantID string, lend *runident.CredentialLend, name string) (credentialdef.Row, bool, error) {
	row, err := e.store.CredentialDefGet(ctx, tenantID, "agent", lend.Parent, name)
	if err != nil {
		if isNotFound(err) {
			return credentialdef.Row{TenantID: tenantID, Scope: "agent", ScopeID: lend.Parent, Name: name}, true,
				fmt.Errorf("%w (%q from agent %q: it no longer exists)", ErrLendUnavailable, name, lend.Parent)
		}
		// A fault is not a miss: a caller that falls back on a miss (the
		// provider-key binding, to the operator's key) must not for a lent
		// name. The cause is a store error, which carries no stored value.
		return credentialdef.Row{TenantID: tenantID, Scope: "agent", ScopeID: lend.Parent, Name: name}, true,
			fmt.Errorf("%w (%q from agent %q: it could not be read: %v)", ErrLendUnavailable, name, lend.Parent, err)
	}
	// Read at each use: removing the child from lend_to takes effect at its
	// next lookup. A crypto key or an OAuth credential is never lent.
	if isCryptoDef(row.Definition) || isOAuthDef(row.Definition) || !LendsTo(row.LendTo, lend.Child) {
		return row, true, fmt.Errorf("%w (%q from agent %q: it no longer lends to %q)", ErrLendUnavailable, name, lend.Parent, lend.Child)
	}
	if err := e.usableErr(ctx, row, name); err != nil {
		return row, true, err
	}
	// The lend may be another member's than the value.
	former, err := e.noLongerHolds(ctx, row, lenderOf(row.Definition))
	switch {
	case err != nil:
		return row, true, fmt.Errorf("%w (%q from agent %q): %w", ErrLendUnavailable, name, lend.Parent, err)
	case former:
		return row, true, fmt.Errorf("%w (%q from agent %q: who set its lend_to no longer holds that agent; the agent's holder or an operator sets it again in a run)", ErrLendUnavailable, name, lend.Parent)
	}
	return row, true, nil
}

// lent reports whether row was found through a lend for agentName: it is
// another agent's credential.
func lent(row credentialdef.Row, agentName string) bool {
	return row.Scope == "agent" && row.ScopeID != "" && row.ScopeID != agentName
}

// SetAudit sets where a use of a lent credential is recorded (RFC IK §3.4).
// Called once at boot, before any run.
func (e *Engine) SetAudit(s audit.Sink) {
	e.auditMu.Lock()
	defer e.auditMu.Unlock()
	e.audit = s
}

// recordLendUse writes the audit record of one use of a lent credential, or
// of its refusal: whose credential (credential_agent) was used by whom
// (delegated_to). Never its value.
func (e *Engine) recordLendUse(ctx context.Context, tenantID string, row credentialdef.Row, child, name string, useErr error) {
	e.auditMu.Lock()
	sink := e.audit
	e.auditMu.Unlock()
	if sink == nil {
		return
	}
	outcome := "used"
	if useErr != nil {
		outcome = "refused"
	}
	ident := runident.From(ctx)
	_ = sink.Record(audit.Event{
		Action:      "credential_lent_use",
		ActorTenant: tenantID, ActorSubject: ident.UserID,
		TargetTenant: tenantID, TargetName: name,
		CredentialScope: "agent", CredentialAgent: row.ScopeID, CredentialDelegatedTo: child,
		CredentialReason: outcome,
		CredentialRunID:  runident.RunID(ctx),
	})
}

// ErrLendToNotOwner refuses a change of lend_to by a caller who may not write
// the row: a placed credential's lend is changed only by its placer, from
// outside a run; a credential the agent wrote, only by the agent.
var ErrLendToNotOwner = errors.New("credential: conflict: only whoever may write this credential may change its lend_to")

// SetLendTo changes the lend_to of an existing agent-scope credential,
// without its value (RFC IK §3.3). placedBy names the caller's authority: ""
// for the agent changing its own credential (one no operator placed), the
// placer's name for a placed one. A row whose placed_by differs is refused
// with ErrLendToNotOwner. lender, when not nil, is the member who may set it
// only by holding the agent: the lend then ends with the hold (findLent).
//
// The value, its expiry, allowed_urls and placed_by are never touched. The
// write lands only on the whole row the decision was made on, and the answer
// is what was written: another writer's value is never lent by a decision
// about the one before it. *ErrNotFound when there is no such credential.
func (e *Engine) SetLendTo(ctx context.Context, id Identity, lendTo []string, placedBy string, lender *Writer) (Meta, error) {
	if id.Scope != "agent" {
		return Meta{}, ErrLendToScope
	}
	if len(lendTo) == 0 {
		lender = nil // no lend, so nobody's
	}
	e.cryptoMu.Lock()
	defer e.cryptoMu.Unlock()
	return retryChanged(ctx, func() (Meta, error) {
		row, err := e.store.CredentialDefGet(ctx, id.TenantID, id.Scope, id.ScopeID, id.Name)
		if err != nil {
			return Meta{}, err
		}
		if isCryptoDef(row.Definition) || isOAuthDef(row.Definition) {
			return Meta{}, ErrLendToKind
		}
		if row.PlacedBy != placedBy {
			return Meta{}, ErrLendToNotOwner
		}
		next := row
		next.LendTo = lendTo
		if next.Definition, err = withLender(row.Definition, lender); err != nil {
			return Meta{}, unopenable(id.Name, id.Scope, err)
		}
		return e.replaceRow(ctx, next, row)
	})
}

// withLender is def with its lent_by set to lender, or removed for nil.
// Everything else in it stays, fields this release does not know included.
func withLender(def json.RawMessage, lender *Writer) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(def, &fields); err != nil || fields == nil {
		return nil, ErrDecrypt
	}
	delete(fields, "lent_by")
	if lender != nil {
		b, err := json.Marshal(lender)
		if err != nil {
			return nil, err
		}
		fields["lent_by"] = b
	}
	return json.Marshal(fields)
}
