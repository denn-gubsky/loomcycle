package http

// authgate_manager_groups.go — RFC HT P2: the groups a password gate's
// auth:manage credential may give and take (manager_groups, D4).
//
// A manager group must be INERT (D5): no binding names it, it nests in no
// group and holds none, and it has no external_id. Its only effect is then
// through an except_groups entry that names it, which D2 keeps to lifting
// denies an operator made liftable. The gate's config is what authorizes the
// routes below (D3 names them as the sanctioned way into an exempt group), so
// they do not ask retire def:acl/<list> as the ordinary group routes do;
// instead they hold every grant to the group being inert, and the writes that
// would break that are refused while the group is listed.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// managesGroup reports whether name is one of the gate's manager_groups: a
// join the gate's config authorizes (RFC HT D3, D5, D8), held to the group
// being inert instead of to the retire question an ordinary join into an
// exempt group asks.
func (g PasswordGateSettings) managesGroup(name string) bool {
	return slices.Contains(g.ManagerGroups, name)
}

// managerGroupsOf is the set of manager groups the floor tolerates (D7): the
// gate's own, or with no gate (the /v1/_users routes) every password gate's.
func (s *Server) managerGroupsOf(g *PasswordGateSettings) map[string]bool {
	out := map[string]bool{}
	if g != nil {
		for _, n := range g.ManagerGroups {
			out[n] = true
		}
		return out
	}
	if pg := s.pwGates.p.Load(); pg != nil {
		for _, gs := range pg.byName {
			for _, n := range gs.ManagerGroups {
				out[n] = true
			}
		}
	}
	return out
}

// managerGatesByGroup maps each manager group to the password gates that
// list it, sorted (RFC HT P3): the groups list and get report it so the Web
// UI can explain the refusals of aclManagerGroupWrite before an operator
// meets them. Keyed by name across every tenant, as those refusals are.
func (s *Server) managerGatesByGroup() map[string][]string {
	out := map[string][]string{}
	pg := s.pwGates.p.Load()
	if pg == nil {
		return out
	}
	for gate, gs := range pg.byName {
		for _, n := range gs.ManagerGroups {
			if !slices.Contains(out[n], gate) {
				out[n] = append(out[n], gate)
			}
		}
	}
	for _, gates := range out {
		sort.Strings(gates)
	}
	return out
}

// managerGroupViolation says why group is not inert in tenant ("" when it
// is), over the stored rows and the config-declared ones: a binding naming
// it as its subject, a member group, a parent group, or an external_id. A
// binding that only names it in except_groups is what a manager group is
// for, and is not a violation.
func (s *Server) managerGroupViolation(ctx context.Context, tenant, group string) (string, error) {
	rows, err := s.store.AclBindingList(ctx, tenant, false)
	if err != nil {
		return "", fmt.Errorf("bindings: %w", err)
	}
	for _, row := range rows {
		if row.SubjectKind == string(authz.SubjectGroup) && row.SubjectID == group {
			return "binding " + row.BindingID + " of list " + row.ACLName + " is bound to it", nil
		}
	}
	for _, b := range s.aclStatic().BindingsIn(tenant) {
		if b.SubjectKind == authz.SubjectGroup && b.SubjectID == group {
			return "a config binding of list " + b.ACL + " is bound to it", nil
		}
	}
	graph, err := s.store.GroupGraph(ctx, tenant)
	if err != nil {
		return "", fmt.Errorf("group graph: %w", err)
	}
	_, staticGraph := s.aclStatic().GroupsOf(tenant, "")
	merged := authz.MergeGraph(graph, staticGraph)
	if len(merged[group]) > 0 {
		return "it has member groups", nil
	}
	parents := make([]string, 0, len(merged))
	for parent, kids := range merged {
		if slices.Contains(kids, group) {
			parents = append(parents, parent)
		}
	}
	if len(parents) > 0 {
		sort.Strings(parents)
		return "it is a member of group " + parents[0], nil
	}
	row, err := s.store.GroupGet(ctx, tenant, group)
	switch {
	case err == nil && row.ExternalID != "":
		return "it is synced from an identity provider (external_id)", nil
	case err != nil && !isNotFound(err):
		return "", fmt.Errorf("group: %w", err)
	}
	if static := s.aclStatic(); static != nil {
		for _, sg := range static.Groups {
			if sg.Tenant == tenant && sg.Name == group && sg.ExternalID != "" {
				return "it is synced from an identity provider (external_id in config)", nil
			}
		}
	}
	return "", nil
}

// writeNotInert answers a grant of a manager group that is not inert (409
// manager_group_not_inert) and logs it for the operator.
func writeNotInert(w http.ResponseWriter, ctx context.Context, tenant, group, why string) {
	slog.WarnContext(ctx, "authgate: a manager group is not inert; refusing the grant", "tenant", tenant, "group", group, "why", why)
	writeJSONError(w, http.StatusConflict, "manager_group_not_inert", fmt.Sprintf(
		"group %q is a manager group but %s: a manager group may carry no binding, no nesting and no external_id", group, why))
}

// aclManagerGroupWrite refuses a write that would end a manager group's
// inertness (D5, 409 group_is_manager_group): a binding on it, nesting it
// either way, or handing it to an identity provider. what names the write.
func (s *Server) aclManagerGroupWrite(group, what string) *aclReply {
	if !s.managerGroupsOf(nil)[group] {
		return nil
	}
	r := aclFail(http.StatusConflict, "group_is_manager_group", fmt.Sprintf(
		"group %q is a password gate's manager group (manager_groups): it may not %s; remove it from manager_groups first", group, what))
	return &r
}

// ManagerGroupViolations lists, for the boot log, every stored or declared
// manager group that is not inert (D5): a stored violation fails no boot, but
// each grant of the group is refused until it is fixed. A read fault is
// returned as one entry.
func (s *Server) ManagerGroupViolations(ctx context.Context) []string {
	managed := s.managerGroupsOf(nil)
	if len(managed) == 0 || s.store == nil {
		return nil
	}
	seen := map[[2]string]bool{}
	var where [][2]string
	add := func(tenant, name string) {
		k := [2]string{tenant, name}
		if managed[name] && !seen[k] {
			seen[k] = true
			where = append(where, k)
		}
	}
	snap, err := s.store.SnapshotReadAcl(ctx)
	if err != nil {
		return []string{"the groups could not be read: " + err.Error()}
	}
	for _, g := range snap.Groups {
		add(g.TenantID, g.Name)
	}
	if static := s.aclStatic(); static != nil {
		for _, g := range static.Groups {
			add(g.Tenant, g.Name)
		}
	}
	var out []string
	for _, k := range where {
		why, err := s.managerGroupViolation(ctx, k[0], k[1])
		if err != nil {
			why = "it could not be checked: " + err.Error()
		}
		if why != "" {
			out = append(out, fmt.Sprintf("tenant %q group %q: %s", k[0], k[1], why))
		}
	}
	sort.Strings(out)
	return out
}

// managerGroupGrantable checks group as a grant of gate g in tenant: listed
// in g's manager_groups (403 beyond_floor), existing in the store (404
// group_not_found; a manager never creates a group) and inert (409
// manager_group_not_inert). It writes the refusal and returns false.
func (s *Server) managerGroupGrantable(w http.ResponseWriter, ctx context.Context, g PasswordGateSettings, tenant, group string) bool {
	if !g.managesGroup(group) {
		writeJSONError(w, http.StatusForbidden, "beyond_floor", fmt.Sprintf("group %q is not one of gate %s's manager_groups", group, g.Name))
		return false
	}
	if _, err := s.store.GroupGet(ctx, tenant, group); err != nil {
		if isNotFound(err) {
			writeJSONError(w, http.StatusNotFound, "group_not_found", "no group "+group+" in this tenant")
		} else {
			writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		}
		return false
	}
	why, err := s.managerGroupViolation(ctx, tenant, group)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return false
	}
	if why != "" {
		writeNotInert(w, ctx, tenant, group, why)
		return false
	}
	return true
}

// handleAuthgateUserGroupAdd serves PUT
// /v1/_authgate/{gate}/users/{subject}/groups/{group} (D6). Idempotent.
func (s *Server) handleAuthgateUserGroupAdd(w http.ResponseWriter, r *http.Request) {
	s.authgateUserGroupWrite(w, r, true)
}

// handleAuthgateUserGroupRemove serves DELETE
// /v1/_authgate/{gate}/users/{subject}/groups/{group} (D6). Idempotent.
func (s *Server) handleAuthgateUserGroupRemove(w http.ResponseWriter, r *http.Request) {
	s.authgateUserGroupWrite(w, r, false)
}

// authgateUserGroupWrite adds the user to, or removes it from, one of the
// gate's manager groups. Every caller is held to the group (listed, existing,
// inert) and to a user that exists and is not erased; an auth:manage caller
// also to a user at the gate's floor (target_beyond_floor), which a manager
// group does not lift (D7), so the website can always take back what it gave.
// The user need not have a login at this gate (D4: any user of the tenant at
// the gate's floor, whichever gate provisioned it).
func (s *Server) authgateUserGroupWrite(w http.ResponseWriter, r *http.Request, add bool) {
	g, _, ok := s.passwordGate(w, r)
	if !ok || !s.requireStore(w) {
		return
	}
	ctx := r.Context()
	tenant, caller, ok := s.manageTenant(w, ctx, r.URL.Query().Get("tenant"))
	if !ok {
		return
	}
	subject := strings.TrimSpace(r.PathValue("subject"))
	group := strings.TrimSpace(r.PathValue("group"))
	op, action := "group_remove", "auth_manage_group_removed"
	if add {
		op, action = "group_add", "auth_manage_group_added"
	}
	if !s.managerGroupGrantable(w, ctx, g, tenant, group) {
		return
	}
	u, err := s.store.UserGet(ctx, tenant, subject)
	if err != nil {
		if isNotFound(err) {
			writeJSONError(w, http.StatusNotFound, "user_not_found", "no such user in this tenant")
		} else {
			writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		}
		return
	}
	if !u.ErasedAt.IsZero() {
		writeUserErased(w)
		return
	}
	if _, ok := s.holdManagerToFloorTarget(w, ctx, caller, &g, tenant, subject, op, false); !ok {
		return
	}
	have, err := s.store.GroupsOfSubject(ctx, tenant, subject)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	reply := map[string]any{"tenant_id": tenant, "subject": subject, "gate": g.Name, "group": group, "member": add, "changed": false}
	if slices.Contains(have, group) == add {
		writeJSON(w, http.StatusOK, reply)
		return
	}
	// A membership in an exempt group lifts that list's denies for the user:
	// a grant, recorded ahead and refused when the record cannot be written.
	p, _ := auth.PrincipalFromContext(ctx)
	intent, ierr := s.recordIntent(ctx, audit.Event{Action: action, AuthGate: g.Name, TargetTenant: tenant, TargetSubject: subject,
		TargetName: group, ActorTenant: p.TenantID, ActorSubject: p.Subject, ActorTokenSuffix: p.TokenSuffix})
	if ierr != nil {
		writeAuditUnavailable(w)
		return
	}
	changed := false
	if add {
		err = s.store.GroupMemberAdd(ctx, store.GroupMemberRow{TenantID: tenant, GroupName: group,
			MemberKind: store.GroupMemberUser, MemberID: subject, AddedBy: principalSubject(ctx)})
		var conflict *store.ErrConflict
		switch {
		case err == nil:
			changed = true
		case errors.As(err, &conflict):
			err = nil // added by a concurrent request
		}
	} else {
		changed, err = s.store.GroupMemberRemove(ctx, tenant, group, store.GroupMemberUser, subject)
	}
	if err != nil || !changed {
		s.recordFailed(ctx, intent)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, reply)
		return
	}
	s.recordDone(ctx, intent)
	s.aclPublished(ctx, tenant, action, group+"/user:"+subject)
	reply["changed"] = true
	writeJSON(w, http.StatusOK, reply)
}

// handleAuthgateUserGroupsList serves GET
// /v1/_authgate/{gate}/users/{subject}/groups (D6): the user's memberships
// among the gate's manager groups, for a website reconciling its roles. It
// names no other group, so it is not held to the floor.
func (s *Server) handleAuthgateUserGroupsList(w http.ResponseWriter, r *http.Request) {
	g, _, ok := s.passwordGate(w, r)
	if !ok || !s.requireStore(w) {
		return
	}
	ctx := r.Context()
	tenant, _, ok := s.manageTenant(w, ctx, r.URL.Query().Get("tenant"))
	if !ok {
		return
	}
	subject := strings.TrimSpace(r.PathValue("subject"))
	if _, err := s.store.UserGet(ctx, tenant, subject); err != nil {
		if isNotFound(err) {
			writeJSONError(w, http.StatusNotFound, "user_not_found", "no such user in this tenant")
		} else {
			writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		}
		return
	}
	have, err := s.store.GroupsOfSubject(ctx, tenant, subject)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out := []string{}
	for _, gr := range have {
		if g.managesGroup(gr) {
			out = append(out, gr)
		}
	}
	sort.Strings(out)
	writeJSON(w, http.StatusOK, map[string]any{"tenant_id": tenant, "subject": subject, "gate": g.Name, "groups": out})
}

// managerInviteStillAllowed re-checks a website's (auth:manage) invite at
// redemption (D8): its target, when it names an existing user, through
// managerLinkStillAllowed; and each group it names beyond the gate's floor
// must still be one of the gate's manager groups, and inert. A refusal is
// audited as the floor re-check's is, and answered the same way by the
// caller (the invite is revoked and the link reads as invalid).
func (s *Server) managerInviteStillAllowed(ctx context.Context, g *PasswordGateSettings, inv store.AuthInviteRow) bool {
	if inv.Subject != "" && !s.managerLinkStillAllowed(ctx, g, inv.TenantID, inv.Subject, "redeem_invite") {
		return false
	}
	floor := floorOf(g).groups
	for _, gr := range inv.Groups {
		if slices.Contains(floor, gr) {
			continue
		}
		why := "group " + gr + " is no longer one of the gate's manager_groups"
		if g.managesGroup(gr) {
			v, err := s.managerGroupViolation(ctx, inv.TenantID, gr)
			switch {
			case err != nil:
				why = "group " + gr + " could not be checked: " + err.Error()
			case v == "":
				continue
			default:
				why = "group " + gr + " is not inert: " + v
			}
		}
		slog.WarnContext(ctx, "authgate: refusing an invite's redemption", "gate", g.Name, "tenant", inv.TenantID, "why", why)
		s.recordAuthAudit(audit.Event{Action: "auth_manage_refused", AuthGate: g.Name, AuthReason: "redeem_invite",
			TargetTenant: inv.TenantID, TargetSubject: inv.Subject, TargetName: gr})
		return false
	}
	return true
}
