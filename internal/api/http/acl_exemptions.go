package http

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authgate/identity"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HT P1 — exemptions on deny bindings. A tenant or group binding may name
// groups it does not apply to (except_groups, D1). The checks here keep an
// exemption to what an operator made liftable:
//
//   - D2: a binding with an exemption names a list that only denies, and such
//     a list never gains an allow. Both sides are checked at their writes; a
//     yaml list edited later, or a restored row, can still pair them, and the
//     engine then voids the exemption (authz.Compile), which keeps every deny.
//   - D3: joining a group an exemption names lifts that list for the member as
//     surely as retiring it, so it asks `retire def:acl/<list>` like leaving a
//     group that carries the list does (aclGroupLock), on the same callers.
//     An invite names groups too: its issue asks the same, and its redemption,
//     which no operator stands behind, keeps the user out of such a group when
//     the list is locked, as an identity provider's sync does.
//   - An exemption names groups that exist (stored or config-declared), and an
//     identity provider's sync never provisions a group under a name one
//     lists: otherwise whoever makes the group first decides who is exempt.

// aclResolveList is the list a binding in tenant to name reaches, read the
// way the engine reads it (config first, then the tenant's live row, then
// the shared tenant's). found is false when no layer has it.
func (s *Server) aclResolveList(ctx context.Context, tenant, name string) (authz.ACL, bool, error) {
	if s.aclResolver != nil {
		return s.aclResolver.LookupACL(ctx, tenant, name)
	}
	if static := s.aclStatic(); static != nil {
		if a, ok := static.ACLs[name]; ok {
			return a, true, nil
		}
	}
	return aclres.New(s.store, authz.ModeCompat, 0).LookupACL(ctx, tenant, name)
}

// aclExemptionOnAllowList refuses a binding with except_groups whose list
// holds an allow rule (D2, 400 exemption_on_allow_list). A list no layer has
// is left to aclBindingTargetCheck, which refuses it when a resolver is wired.
func (s *Server) aclExemptionOnAllowList(ctx context.Context, tenant string, req bindingRequest) *aclReply {
	if len(req.ExceptGroups) == 0 {
		return nil
	}
	name := strings.TrimSpace(req.ACL)
	a, found, err := s.aclResolveList(ctx, tenant, name)
	if err != nil {
		r := aclFail(http.StatusServiceUnavailable, "acl_unavailable", "the list could not be looked up; retry")
		return &r
	}
	if found && a.HasAllow() {
		r := aclFail(http.StatusBadRequest, "exemption_on_allow_list", fmt.Sprintf(
			"list %q holds an allow rule: except_groups is allowed only on a binding of a list that only denies", name))
		return &r
	}
	return nil
}

// aclListExemptions names the live bindings (stored, by id, and
// config-declared, as "config") that exempt groups from the list name of
// tenant: those a write giving the list an allow rule would void. A
// shared-tenant list is reached by every tenant's bindings, so its writer
// reads all of them (an admin's write, and rare).
func (s *Server) aclListExemptions(ctx context.Context, tenant, name string) ([]string, error) {
	var rows []store.AclBindingRow
	if tenant == "" {
		snap, err := s.store.SnapshotReadAcl(ctx)
		if err != nil {
			return nil, err
		}
		rows = snap.Bindings
	} else {
		var err error
		if rows, err = s.store.AclBindingList(ctx, tenant, false); err != nil {
			return nil, err
		}
	}
	var out []string
	for _, row := range rows {
		if row.ACLName == name && row.RetiredAt.IsZero() && len(row.ExceptGroups) > 0 {
			out = append(out, row.BindingID)
		}
	}
	if static := s.aclStatic(); static != nil {
		for _, b := range static.Bindings {
			if b.Binding.ACL == name && len(b.Binding.ExceptGroups) > 0 && (tenant == "" || b.Tenant == tenant) {
				out = append(out, "config")
			}
		}
	}
	return out, nil
}

// aclListGainsAllowCheck refuses a list write that would give name an allow
// rule while a live binding of it exempts a group (D2, 409
// list_has_exemptions). Rules that do not parse are left to the store.
func (s *Server) aclListGainsAllowCheck(ctx context.Context, tenant, name string, raw []byte) *aclReply {
	rules, err := authz.ParseRules(raw)
	if err != nil || !(authz.ACL{Rules: rules}).HasAllow() {
		return nil
	}
	ids, err := s.aclListExemptions(ctx, tenant, name)
	if err != nil {
		return aclListLookupFault(ctx, tenant, name, err)
	}
	if len(ids) == 0 {
		return nil
	}
	r := aclFail(http.StatusConflict, "list_has_exemptions", fmt.Sprintf(
		"list %q is bound with except_groups (%s): it may hold only deny rules; retire those bindings first", name, strings.Join(ids, ", ")))
	return &r
}

// aclSimulateExemptionCheck holds a simulation's draft to D2 as the writes
// are held: a draft binding with an exemption on a list holding an allow, and
// a draft list with an allow under an exempting binding, are refused as their
// writes would be. in is the subject's input with the draft merged.
func aclSimulateExemptionCheck(in authz.Input, draftACLs map[string]bool, draftBindings int) *aclReply {
	first := len(in.Bindings) - draftBindings
	for i, b := range in.Bindings {
		if len(b.ExceptGroups) == 0 {
			continue
		}
		av, ok := in.ACLs[b.ACL]
		if !ok || !av.ACL.HasAllow() {
			continue
		}
		if i >= first {
			r := aclFail(http.StatusBadRequest, "exemption_on_allow_list", fmt.Sprintf(
				"draft binding of %q: the list holds an allow rule, so it takes no except_groups", b.ACL))
			return &r
		}
		if draftACLs[b.ACL] {
			r := aclFail(http.StatusConflict, "list_has_exemptions", fmt.Sprintf(
				"draft list %q holds an allow rule, and a binding of it has except_groups", b.ACL))
			return &r
		}
	}
	return nil
}

// aclGroupHolders is group and every group that contains it, at any depth,
// over the stored and config-declared nesting: the groups a member of group
// is in through it.
func (s *Server) aclGroupHolders(ctx context.Context, tenant, group string) (map[string]bool, error) {
	graph, err := s.store.GroupGraph(ctx, tenant)
	if err != nil {
		return nil, fmt.Errorf("group graph: %w", err)
	}
	_, staticGraph := s.aclStatic().GroupsOf(tenant, "")
	holders := map[string]bool{group: true}
	for _, g := range authz.Closure(authz.MergeGraph(graph, staticGraph), []string{group}) {
		holders[g] = true
	}
	return holders, nil
}

// aclGroupExemptionLists names, sorted, the lists whose live bindings
// (stored and config-declared) exempt group or any group containing it: a
// member that joins group is exempt from each of them (D3).
func (s *Server) aclGroupExemptionLists(ctx context.Context, tenant, group string) ([]string, error) {
	holders, err := s.aclGroupHolders(ctx, tenant, group)
	if err != nil {
		return nil, err
	}
	rows, err := s.store.AclBindingList(ctx, tenant, false)
	if err != nil {
		return nil, fmt.Errorf("bindings: %w", err)
	}
	bindings := make([]authz.Binding, 0, len(rows))
	for _, row := range rows {
		bindings = append(bindings, aclres.BindingOf(row))
	}
	bindings = append(bindings, s.aclStatic().BindingsIn(tenant)...)
	var names []string
	for _, b := range bindings {
		if slices.ContainsFunc(b.ExceptGroups, func(g string) bool { return holders[g] }) && !slices.Contains(names, b.ACL) {
			names = append(names, b.ACL)
		}
	}
	sort.Strings(names)
	return names, nil
}

// aclGroupJoinLock asks the retire question of every list an exemption on
// group (or a group containing it) lifts, or returns the refusal; a store
// fault refuses (fail closed). It is aclGroupLock's mirror for a join.
func (s *Server) aclGroupJoinLock(ctx context.Context, tenant, group string) *aclReply {
	names, err := s.aclGroupExemptionLists(ctx, tenant, group)
	if err != nil {
		r := aclFail(http.StatusInternalServerError, "group_lists_failed", err.Error())
		return &r
	}
	return s.aclRetireLists(ctx, names)
}

// keepsOut is unattendedLocks.keeps for a join (D3): the first of names, the
// lists an exemption on the group lifts, that is locked against retiring. A
// step no operator stands behind (an identity provider's group sync) then
// leaves the subject out of the group, as the same lock keeps a removal's
// membership in.
func (l *unattendedLocks) keepsOut(ctx context.Context, names []string) (string, bool) {
	if l == nil {
		return "", false
	}
	for _, name := range names {
		if l.locked(ctx, name) {
			return name, true
		}
	}
	return "", false
}

// recordJoinKeptOut audits a join an unattended step left out because it
// would lift a locked list (auth_join_kept_out_locked).
func (s *Server) recordJoinKeptOut(ctx context.Context, tenant, subject, by, group, list string) {
	reason := "membership of group " + group + " not added: an exemption from list " + list + " names it, and the list is locked against retiring"
	slog.WarnContext(ctx, "auth: an unattended join left a user out of a group exempt from a locked list", "tenant", tenant, "subject", subject,
		"group", group, "list", list, "by", by)
	if s.tokenAudit == nil {
		return
	}
	if err := s.tokenAudit.Record(audit.Event{
		Action: "auth_join_kept_out_locked", ActorSubject: by, TargetTenant: tenant, TargetSubject: subject,
		TargetName: "def:acl/" + list, AuthReason: reason,
	}); err != nil {
		slog.ErrorContext(ctx, "auth: audit write failed", "err", err)
	}
}

// aclDanglingExemptions names, per binding, the except_groups entries no
// group has in tenant (stored or config-declared): they exempt nobody, which
// is what an operator who mistyped one would want to learn from explain.
func (s *Server) aclDanglingExemptions(ctx context.Context, tenant string, bindings []authz.Binding) ([]map[string]any, error) {
	var out []map[string]any
	var known map[string]bool
	for _, b := range bindings {
		for _, g := range b.ExceptGroups {
			if known == nil {
				var err error
				if known, err = s.aclKnownGroups(ctx, tenant); err != nil {
					return nil, err
				}
			}
			if !known[g] {
				out = append(out, map[string]any{"binding_id": b.ID, "acl": b.ACL, "group": g})
			}
		}
	}
	return out, nil
}

// aclSimulateLists adds to a simulation's input the stored or config list of
// each draft binding with an exemption that the subject's own bindings did
// not already bring, so the D2 check (and the engine's void rule) sees the
// list such a binding would reach.
func (s *Server) aclSimulateLists(ctx context.Context, tenant string, in *authz.Input, draft []authz.Binding) *aclReply {
	for _, b := range draft {
		if len(b.ExceptGroups) == 0 {
			continue
		}
		if _, ok := in.ACLs[b.ACL]; ok {
			continue
		}
		a, found, err := s.aclResolveList(ctx, tenant, b.ACL)
		if err != nil {
			r := aclFail(http.StatusServiceUnavailable, "acl_unavailable", "the draft binding's list could not be read; retry")
			return &r
		}
		if found {
			in.ACLs[b.ACL] = authz.ACLVersion{ACL: a}
		}
	}
	return nil
}

// explainDanglingExemptions adds "dangling_exemptions" to an explain answer:
// the except_groups entries of the bindings that named the subject which no
// group of the tenant has. Best-effort, like explainLocks.
func (s *Server) explainDanglingExemptions(ctx context.Context, tenant string, ex authz.Explanation, out map[string]any) {
	bindings := append([]authz.Binding(nil), ex.Applied...)
	for _, e := range ex.Exempted {
		bindings = append(bindings, e.Binding)
	}
	dangling, err := s.aclDanglingExemptions(ctx, tenant, bindings)
	if err != nil {
		slog.WarnContext(ctx, "authz: explain could not read the groups an exemption names", "tenant", tenant, "err", err)
		return
	}
	if len(dangling) > 0 {
		out["dangling_exemptions"] = dangling
	}
}

// aclKnownGroups is every group name tenant has, stored or config-declared.
func (s *Server) aclKnownGroups(ctx context.Context, tenant string) (map[string]bool, error) {
	graph, err := s.store.GroupGraph(ctx, tenant)
	if err != nil {
		return nil, err
	}
	known := make(map[string]bool, len(graph))
	for name := range graph {
		known[name] = true
	}
	if static := s.aclStatic(); static != nil {
		for _, sg := range static.Groups {
			if sg.Tenant == tenant {
				known[sg.Name] = true
			}
		}
	}
	return known, nil
}

// aclExemptGroupsExist refuses a binding whose except_groups names a group
// tenant does not have (400 except_group_not_found). Such a name exempts
// nobody today, and whoever creates the group first would decide who is
// exempt; the operator creates the group, then the exemption. A group deleted
// later leaves a dangling name, which explain flags and which an identity
// provider's sync will not provision (aclDropExemptGroupClaims).
func (s *Server) aclExemptGroupsExist(ctx context.Context, tenant string, names []string) *aclReply {
	if len(names) == 0 {
		return nil
	}
	known, err := s.aclKnownGroups(ctx, tenant)
	if err != nil {
		slog.ErrorContext(ctx, "authz: the groups an exemption names could not be read", "tenant", tenant, "err", err)
		r := aclFail(http.StatusServiceUnavailable, "acl_unavailable", "the groups could not be looked up; retry")
		return &r
	}
	var missing []string
	for _, g := range names {
		if !known[strings.TrimSpace(g)] {
			missing = append(missing, g)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	r := aclFail(http.StatusBadRequest, "except_group_not_found", fmt.Sprintf(
		"except_groups names %s, which no group of the tenant has: create the group first", strings.Join(missing, ", ")))
	return &r
}

// aclAuditFloorExemption records a stored binding that exempts a group every
// new user joins: it then exempts every user a gate provisions, which an
// operator rarely means. The write stands (a deployment may mean it); this is
// the stored twin of the load warning (config floorExemptionWarnings).
func (s *Server) aclAuditFloorExemption(ctx context.Context, tenant string, row store.AclBindingRow) {
	floor := s.cfg().ResolvedAuth.FloorGroups()
	for _, g := range row.ExceptGroups {
		where, ok := floor[g]
		if !ok {
			continue
		}
		reason := fmt.Sprintf("binding %s exempts %q, a group new users join (%s): every user those provision is exempt from %q",
			row.BindingID, g, strings.Join(where, ", "), row.ACLName)
		slog.WarnContext(ctx, "authz: a binding exempts a group every new user joins", "tenant", tenant, "binding", row.BindingID,
			"acl", row.ACLName, "group", g)
		if s.tokenAudit == nil {
			continue
		}
		p, _ := auth.PrincipalFromContext(ctx)
		if err := s.tokenAudit.Record(audit.Event{Action: "binding_exempts_floor_group", ActorTenant: p.TenantID, ActorSubject: p.Subject,
			ActorTokenSuffix: p.TokenSuffix, TargetTenant: tenant, TargetName: "def:acl/" + row.ACLName, AuthReason: reason}); err != nil {
			slog.ErrorContext(ctx, "authz: audit write failed", "err", err)
		}
	}
}

// aclInviteJoinLock holds an invite's groups to D3 where the caller is known,
// at issue: each group outside the gate's floor asks what adding the member
// on the group route asks (aclGroupJoinLock), and the first refusal is
// written. A floor group is not asked, as on every other path, and neither is
// one of the gate's manager groups in a website's (auth:manage) invite: that
// join is authorized by the gate's config, as the manager route's is (D3, D8).
func (s *Server) aclInviteJoinLock(w http.ResponseWriter, ctx context.Context, g PasswordGateSettings, byManager bool, tenant string, groups []string) bool {
	floor := floorOf(&g).groups
	for _, name := range groups {
		if slices.Contains(floor, name) || (byManager && g.managesGroup(name)) {
			continue
		}
		if r := s.aclGroupJoinLock(ctx, tenant, name); r != nil {
			writeACLReply(w, *r)
			return false
		}
	}
	return true
}

// inviteJoinKeptOut reports whether a redemption leaves subject out of group
// (D3). An exemption, or the lock on its list, may have appeared since the
// invite was issued, and no operator stands behind the redemption: it treats
// the join as an identity provider's sync does (unattendedLocks.keepsOut,
// audited). A floor group is not checked, and neither is a manager group in
// a website's invite, which managerInviteStillAllowed has just re-checked
// against the gate's config (D8). A fault keeps the user out: the redemption
// then grants less than the invite named, never more.
func (s *Server) inviteJoinKeptOut(ctx context.Context, g PasswordGateSettings, inv store.AuthInviteRow, subject, group string) bool {
	if slices.Contains(floorOf(&g).groups, group) || (inv.IssuedByManager && g.managesGroup(group)) {
		return false
	}
	lists, err := s.aclGroupExemptionLists(ctx, inv.TenantID, group)
	if err == nil && len(lists) == 0 {
		return false
	}
	var locks *unattendedLocks
	if err == nil {
		locks, err = s.unattendedLocks(ctx, inv.TenantID, subject)
	}
	if err != nil {
		slog.WarnContext(ctx, "auth: an invite's exemption check failed; the user is left out of the group", "tenant", inv.TenantID,
			"subject", subject, "group", group, "err", err)
		return true
	}
	list, ok := locks.keepsOut(ctx, lists)
	if ok {
		s.recordJoinKeptOut(ctx, inv.TenantID, subject, "invite:"+inv.InviteID, group, list)
	}
	return ok
}

// aclExemptGroupNames is every group name a live binding of tenant (stored or
// config-declared) exempts.
func (s *Server) aclExemptGroupNames(ctx context.Context, tenant string) (map[string]bool, error) {
	rows, err := s.store.AclBindingList(ctx, tenant, false)
	if err != nil {
		return nil, fmt.Errorf("bindings: %w", err)
	}
	names := map[string]bool{}
	for _, row := range rows {
		for _, g := range row.ExceptGroups {
			names[g] = true
		}
	}
	for _, b := range s.aclStatic().BindingsIn(tenant) {
		for _, g := range b.ExceptGroups {
			names[g] = true
		}
	}
	return names, nil
}

// aclDropExemptGroupClaims takes out of a sync plan every group it would
// provision under a name an exemption lists, and the join to it. The name
// comes from the provider, which a user may sway: provisioning it would let
// that user claim a dangling exemption (a mistyped name, one written before
// its group, or a deleted group's). Whether the list is locked does not
// matter here: a group no one made is no operator's choice. Audited
// auth_exempt_group_not_provisioned. Joins to groups that exist are left to
// the keep-out (unattendedLocks.keepsOut).
func (s *Server) aclDropExemptGroupClaims(ctx context.Context, gate, tenant, subject string, plan identity.Plan) (identity.Plan, error) {
	if len(plan.Create) == 0 {
		return plan, nil
	}
	exempt, err := s.aclExemptGroupNames(ctx, tenant)
	if err != nil {
		return plan, err
	}
	kept := make([]identity.Group, 0, len(plan.Create))
	for _, c := range plan.Create {
		if !exempt[c.Name] {
			kept = append(kept, c)
			continue
		}
		plan.Add = slices.DeleteFunc(plan.Add, func(n string) bool { return n == c.Name })
		s.recordExemptGroupNotProvisioned(ctx, gate, tenant, subject, c.Name)
	}
	plan.Create = kept
	return plan, nil
}

func (s *Server) recordExemptGroupNotProvisioned(ctx context.Context, gate, tenant, subject, group string) {
	reason := "group " + group + " not provisioned and not joined: an exemption names it, and a sync does not make a group under such a name"
	slog.WarnContext(ctx, "auth: a sync did not provision a group an exemption names", "gate", gate, "tenant", tenant,
		"subject", subject, "group", group)
	if s.tokenAudit == nil {
		return
	}
	if err := s.tokenAudit.Record(audit.Event{
		Action: "auth_exempt_group_not_provisioned", AuthGate: gate, ActorSubject: "gate:" + gate, TargetTenant: tenant,
		TargetSubject: subject, TargetName: "group:" + group, AuthReason: reason,
	}); err != nil {
		slog.ErrorContext(ctx, "auth: audit write failed", "err", err)
	}
}

// explainApplied is the applied bindings an explain answer carries. A caller
// the list-read gate does not admit gets them without except_groups: those
// name the groups that may pass a deny, which the caller could not otherwise
// learn (the decision itself is unchanged).
func explainApplied(applied []authz.Binding, mayReadLists bool) []authz.Binding {
	if mayReadLists || applied == nil {
		return applied
	}
	out := make([]authz.Binding, len(applied))
	for i, b := range applied {
		b.ExceptGroups = nil
		out[i] = b
	}
	return out
}
