package builtin

import (
	"context"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// defFamily names a definition family whose active version a member may try
// to make the one every run of the name in the tenant gets (RFC HP §1). The
// value is the word the refusal uses.
type defFamily string

const (
	defFamilyAgent     defFamily = "agent"
	defFamilyTeam      defFamily = "team"
	defFamilySkill     defFamily = "skill"
	defFamilyHook      defFamily = "hook"
	defFamilyMCPServer defFamily = "MCP server"
)

// nameHolder is who holds a name: whose version a run of it resolves to.
type nameHolder int

const (
	holderNobody nameHolder = iota
	holderCaller
	holderMember
	holderOperator
	holderUnknown
)

// refusalWords is how the refusal names a holder: its class only, never its
// subject, so a refusal does not tell one member who another is.
func (h nameHolder) refusalWords() string {
	switch h {
	case holderMember:
		return "another member"
	case holderOperator:
		return "an operator"
	}
	return "an unknown holder"
}

// memberPromoteGuard is the one guard over every family's promote path (RFC
// HP §1, §3): on the member plane (an off-run member or isolated member; the
// operator plane and runs are not narrowed here), making a version of name the
// active one is allowed only when the name's holder is the caller or nobody.
// Any other holder refuses — another member (D3), an operator, a static or
// bundled definition or a shared-tier active (D4), a promoter that was never
// recorded (D1) or one recorded as nobody. A fork without promote stays open,
// so the member may still propose a version for the holder to promote.
//
// static reports a static or bundled definition of the name (nil: the family
// has none). A store fault refuses: the guard does not pass on a check that
// did not run.
func memberPromoteGuard(ctx context.Context, st store.Store, fam defFamily, static func(string) bool, op, tenantID, name string) error {
	if tools.IsOperatorPlane(ctx) || !tools.IsOffRunPlane(ctx) {
		return nil
	}
	h, err := nameHolderOf(ctx, st, fam, static, tenantID, name)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	switch h {
	case holderNobody, holderCaller:
		return nil
	}
	return fmt.Errorf("%s: %s %q is held by %s; you may fork it without promote, and its holder or an operator makes a version active", op, fam, name, h.refusalWords())
}

// nameHolderOf reads who holds name in tenantID, in the order a run of the
// name resolves it: the tenant's active version (by its recorded promoter),
// else a static or bundled definition, else the shared tier's active version.
// The last two are operator-held. Nothing at all is nobody's.
func nameHolderOf(ctx context.Context, st store.Store, fam defFamily, static func(string) bool, tenantID, name string) (nameHolder, error) {
	if st == nil {
		return holderUnknown, fmt.Errorf("no definition store to read the holder of %q", name)
	}
	if tenantID != "" {
		p, found, err := activeDefPromoter(ctx, st, fam, tenantID, name)
		if err != nil {
			return holderUnknown, err
		}
		if found {
			return classifyHolder(p, tools.AuthorACLOwner(ctx)), nil
		}
	}
	if static != nil && static(name) {
		return holderOperator, nil
	}
	_, found, err := activeDefPromoter(ctx, st, fam, "", name)
	switch {
	case err != nil:
		return holderUnknown, err
	case found:
		return holderOperator, nil
	}
	return holderNobody, nil
}

// activeDefPromoter reads the promoter of the family's active pointer for
// (tenantID, name); found is false when there is no pointer. A pointer read
// back with no promoter at all is unrecorded (the zero DefPromoter).
func activeDefPromoter(ctx context.Context, st store.Store, fam defFamily, tenantID, name string) (store.DefPromoter, bool, error) {
	var (
		p   *store.DefPromoter
		err error
	)
	switch fam {
	case defFamilyAgent:
		var r store.AgentDefRow
		r, err = st.AgentDefGetActive(ctx, tenantID, name)
		p = r.ActivePromoter
	case defFamilySkill:
		var r store.SkillDefRow
		r, err = st.SkillDefGetActive(ctx, tenantID, name)
		p = r.ActivePromoter
	case defFamilyHook:
		var r store.HookDefRow
		r, err = st.HookDefGetActive(ctx, tenantID, name)
		p = r.ActivePromoter
	case defFamilyMCPServer:
		var r store.MCPServerDefRow
		r, err = st.MCPServerDefGetActive(ctx, tenantID, name)
		p = r.ActivePromoter
	case defFamilyTeam:
		var r store.TeamDefRow
		r, err = st.TeamDefGetActive(ctx, tenantID, name)
		h := r.ActivePromoter.Holder()
		p = &h
	default:
		return store.DefPromoter{}, false, fmt.Errorf("no holder read for family %q", fam)
	}
	switch {
	case isNotFound(err):
		return store.DefPromoter{}, false, nil
	case err != nil:
		return store.DefPromoter{}, false, err
	case p == nil:
		return store.DefPromoter{}, true, nil
	}
	return *p, true, nil
}

// classifyHolder reads a recorded promoter against the caller. The same
// subject is the same tenant and subject id — not the same token: a member who
// rotated its token still holds what it promoted. Unrecorded and nobody are
// both unknown to a member (D1; RFC HP P1: nobody is held).
func classifyHolder(p store.DefPromoter, caller *authz.SubjectRef) nameHolder {
	switch p.Class {
	case store.DefPromoterOperator:
		return holderOperator
	case store.DefPromoterMember:
		if caller != nil && p.Subject != nil && caller.TenantID == p.Subject.TenantID && caller.Subject == p.Subject.Subject {
			return holderCaller
		}
		return holderMember
	}
	return holderUnknown
}
