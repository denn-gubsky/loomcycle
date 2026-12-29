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
	defFamilyAgent          defFamily = "agent"
	defFamilyTeam           defFamily = "team"
	defFamilySkill          defFamily = "skill"
	defFamilyHook           defFamily = "hook"
	defFamilyMCPServer      defFamily = "MCP server"
	defFamilySchedule       defFamily = "schedule"
	defFamilyWebhook        defFamily = "webhook"
	defFamilyA2AAgent       defFamily = "A2A agent"
	defFamilyA2AServerCard  defFamily = "A2A server card"
	defFamilyMemoryBackend  defFamily = "memory backend"
	defFamilyDocumentSource defFamily = "document source"
)

// nameHolder is who holds a name: whose version a run of it resolves to.
type nameHolder int

const (
	holderNobody nameHolder = iota
	holderCaller
	holderMember
	holderOperator
	holderUnknown
	// holderRun is a version promoted inside a run (store.DefPromoterRun):
	// free for that subject's own calls and runs (classifyHolder), held for
	// anybody else but an operator's (runPromoteHolder).
	holderRun
	// holderAMember is a member's promote as a run reads it: the run may be
	// that member's own, so the refusal does not say "another".
	holderAMember
)

// refusalWords is how the refusal names a holder: its class only, never its
// subject, so a refusal does not tell one member who another is.
func (h nameHolder) refusalWords() string {
	switch h {
	case holderMember:
		return "another member"
	case holderOperator:
		return "an operator"
	case holderRun:
		return "a run"
	case holderAMember:
		return "a member"
	}
	return "an unknown holder"
}

// memberPromoteGuard is the one guard over every family's promote path (RFC
// HP §1, §3). The operator's own off-run call is not narrowed. Everyone else
// may make a version of name the active one only over a name it may take:
//
//   - on the member plane (an off-run member or isolated member), a name whose
//     holder is the caller or nobody. Any other holder refuses — another
//     member (D3), an operator, a static or bundled definition or a
//     shared-tier active (D4), a promoter that was never recorded (D1) or one
//     recorded as nobody.
//   - inside a run, whatever principal started it (RFC HP addendum
//     2026-12-10), a name nobody holds or one whose tenant active version was
//     itself promoted inside a run of the same subject (runPromoteHolder). A
//     run reads the web, so one injected turn must not replace a bundled or
//     operator-held definition that later sessions load.
//
// An agent's name is also held while register_agent has it
// (registrationHolder). Retiring puts no version in service, so it is not asked
// that.
//
// A fork without promote stays open, so the caller may still propose a
// version for the holder to promote. An unstamped ctx is a run (TierRun is the
// zero value), so a path that forgot to stamp is narrowed, not trusted.
//
// static reports a static or bundled definition of the name (nil: the family
// has none). A store fault refuses: the guard does not pass on a check that
// did not run.
//
// For a create or a fork the guard and the pointer write are not one
// transaction, as for guardRetireOfActiveDef: a promote that lands between
// them is overwritten by a caller the guard passed on the earlier holder.
// Closing that takes a compare-and-set on the pointer in the store.
func memberPromoteGuard(ctx context.Context, st store.Store, fam defFamily, static func(string) bool, op, tenantID, name string) error {
	if tools.IsOperatorPlane(ctx) {
		return nil
	}
	var (
		h   nameHolder
		err error
	)
	if tools.IsOffRunPlane(ctx) {
		h, err = nameHolderOf(ctx, st, fam, static, tenantID, name)
	} else {
		h, err = runPromoteHolder(ctx, st, fam, static, tenantID, name)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	if fam == defFamilyAgent && op != "retire" && (h == holderNobody || h == holderCaller) {
		if h, err = registrationHolder(ctx, st, h, tenantID, name); err != nil {
			return fmt.Errorf("%s: %w", op, err)
		}
	}
	switch h {
	case holderNobody, holderCaller:
		return nil
	}
	return fmt.Errorf("%s: %s %q is held by %s; you may fork it without promote, and its holder or an operator makes a version active", op, fam, name, h.refusalWords())
}

// runPromoteHolder reads who holds name for a promote inside a run. A static
// or bundled definition is operator-held whatever the pointer says, so a name
// the operator ships later is not left to a run's earlier version. Else the
// tenant's active pointer decides (heldFromCaller): promoted inside a run of
// the caller's subject, or by a run that records nobody when this one does not
// either, it is the caller's; any other promoter's is held. Were another
// member's run free to take, the member behind this one could then promote the
// version outside a run and hold a name it did not make (RFC HP amendment
// 2026-12-29). A run an operator started is not narrowed by that. With no
// tenant pointer, a shared-tier active is operator-held (D4), and nothing at
// all is nobody's. For the default tenant "" its pointer is the tenant's own
// and is read first.
func runPromoteHolder(ctx context.Context, st store.Store, fam defFamily, static func(string) bool, tenantID, name string) (nameHolder, error) {
	if st == nil {
		return holderUnknown, fmt.Errorf("no definition store to read the holder of %q", name)
	}
	if static != nil && static(name) {
		return holderOperator, nil
	}
	p, found, err := activeDefPromoter(ctx, st, fam, tenantID, name)
	if err != nil {
		return holderUnknown, err
	}
	if found {
		if p.Class == store.DefPromoterRun && operatorStarted(ctx) {
			return holderCaller, nil
		}
		return heldFromCaller(ctx, p), nil
	}
	if tenantID != "" {
		_, found, err := activeDefPromoter(ctx, st, fam, "", name)
		switch {
		case err != nil:
			return holderUnknown, err
		case found:
			return holderOperator, nil
		}
	}
	return holderNobody, nil
}

// registrationHolder is h, who holds the agent name by its definitions, unless a
// live register_agent row holds it instead. A run resolves the tenant's row
// before any version, and it records nobody who registered it, so the holder is
// unknown (as for an agent's credentials, CredentialDef.agentHolder). A
// shared-tier row, an operator's as a shared version is (D4), counts only when
// nobody holds the name: a tenant's own version is resolved before it.
//
// A run that records nobody is not narrowed: it is open mode, or a trigger the
// operator's yaml declares.
func registrationHolder(ctx context.Context, st store.Store, h nameHolder, tenantID, name string) (nameHolder, error) {
	if !tools.IsOffRunPlane(ctx) && (operatorStarted(ctx) || tools.AuthorACLOwner(ctx) == nil && !tools.AuthorIsolated(ctx)) {
		return h, nil
	}
	if registered, err := registeredAgent(ctx, st, tenantID, name); err != nil || registered {
		return holderUnknown, err
	}
	if h != holderNobody || tenantID == "" {
		return h, nil
	}
	registered, err := registeredAgent(ctx, st, "", name)
	switch {
	case err != nil:
		return holderUnknown, err
	case registered:
		return holderOperator, nil
	}
	return h, nil
}

// registeredAgent reports a live register_agent row of name in tenantID.
func registeredAgent(ctx context.Context, st store.Store, tenantID, name string) (bool, error) {
	_, err := st.DynamicAgentGet(ctx, tenantID, name)
	switch {
	case err == nil:
		return true, nil
	case isNotFound(err):
		return false, nil
	}
	return false, fmt.Errorf("read whether agent %q is registered: %w", name, err)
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
	case defFamilySchedule:
		var r store.ScheduleDefRow
		r, err = st.ScheduleDefGetActive(ctx, tenantID, name)
		p = r.ActivePromoter
	case defFamilyWebhook:
		var r store.WebhookDefRow
		r, err = st.WebhookDefGetActive(ctx, tenantID, name)
		p = r.ActivePromoter
	case defFamilyA2AAgent:
		var r store.A2AAgentDefRow
		r, err = st.A2AAgentDefGetActive(ctx, tenantID, name)
		p = r.ActivePromoter
	case defFamilyA2AServerCard:
		var r store.A2AServerCardDefRow
		r, err = st.A2AServerCardDefGetActive(ctx, tenantID, name)
		p = r.ActivePromoter
	case defFamilyMemoryBackend:
		var r store.MemoryBackendDefRow
		r, err = st.MemoryBackendDefGetActive(ctx, tenantID, name)
		p = r.ActivePromoter
	case defFamilyDocumentSource:
		var r store.DocumentSourceDefRow
		r, err = st.DocumentSourceDefGetActive(ctx, tenantID, name)
		p = r.ActivePromoter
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
// both unknown to a member (D1; RFC HP P1: nobody is held). A version the
// member's own run promoted is the member's; any other run's is held.
func classifyHolder(p store.DefPromoter, caller *authz.SubjectRef) nameHolder {
	sameSubject := caller != nil && p.Subject != nil && caller.TenantID == p.Subject.TenantID && caller.Subject == p.Subject.Subject
	switch p.Class {
	case store.DefPromoterOperator:
		return holderOperator
	case store.DefPromoterMember:
		if sameSubject {
			return holderCaller
		}
		return holderMember
	case store.DefPromoterRun:
		if sameSubject {
			return holderCaller
		}
		return holderRun
	}
	return holderUnknown
}

// guardRetireOfActiveDef holds retiring, or restoring, the tenant's ACTIVE
// version of name to the promote guard, for the families whose retire keeps
// the pointer (all but AgentDef). The pointer stays on a retired
// version, so retiring it disables the name for every run in the tenant, and
// restoring it brings that version back: both change what the name resolves
// to, as a promote does, so a member may do neither over a name another holds
// (RFC HP §1). A version that is not the active one moves nothing and is not
// narrowed. AgentDef clears the pointer on retire and has its own
// guardRetireOfActive.
//
// The read and the write are not one transaction: a promote between them
// moves the pointer, as for guardRetireOfActive, and the guard then judges the
// version that was active when it was asked.
func guardRetireOfActiveDef(ctx context.Context, st store.Store, fam defFamily, static func(string) bool, defID, tenantID, name string) error {
	activeID, found, err := activeDefID(ctx, st, fam, tenantID, name)
	switch {
	case err != nil:
		return fmt.Errorf("retire: %w", err)
	case !found || activeID != defID:
		return nil
	}
	return memberPromoteGuard(ctx, st, fam, static, "retire", tenantID, name)
}

// activeDefID reads the def id the family's active pointer for (tenantID,
// name) names; found is false when there is no pointer.
func activeDefID(ctx context.Context, st store.Store, fam defFamily, tenantID, name string) (string, bool, error) {
	var (
		id  string
		err error
	)
	switch fam {
	case defFamilySkill:
		var r store.SkillDefRow
		r, err = st.SkillDefGetActive(ctx, tenantID, name)
		id = r.DefID
	case defFamilyHook:
		var r store.HookDefRow
		r, err = st.HookDefGetActive(ctx, tenantID, name)
		id = r.DefID
	case defFamilyMCPServer:
		var r store.MCPServerDefRow
		r, err = st.MCPServerDefGetActive(ctx, tenantID, name)
		id = r.DefID
	case defFamilyTeam:
		var r store.TeamDefRow
		r, err = st.TeamDefGetActive(ctx, tenantID, name)
		id = r.DefID
	case defFamilySchedule:
		var r store.ScheduleDefRow
		r, err = st.ScheduleDefGetActive(ctx, tenantID, name)
		id = r.DefID
	case defFamilyWebhook:
		var r store.WebhookDefRow
		r, err = st.WebhookDefGetActive(ctx, tenantID, name)
		id = r.DefID
	case defFamilyA2AAgent:
		var r store.A2AAgentDefRow
		r, err = st.A2AAgentDefGetActive(ctx, tenantID, name)
		id = r.DefID
	case defFamilyA2AServerCard:
		var r store.A2AServerCardDefRow
		r, err = st.A2AServerCardDefGetActive(ctx, tenantID, name)
		id = r.DefID
	case defFamilyMemoryBackend:
		var r store.MemoryBackendDefRow
		r, err = st.MemoryBackendDefGetActive(ctx, tenantID, name)
		id = r.DefID
	case defFamilyDocumentSource:
		var r store.DocumentSourceDefRow
		r, err = st.DocumentSourceDefGetActive(ctx, tenantID, name)
		id = r.DefID
	default:
		return "", false, fmt.Errorf("no active read for family %q", fam)
	}
	switch {
	case isNotFound(err):
		return "", false, nil
	case err != nil:
		return "", false, err
	}
	return id, true, nil
}
