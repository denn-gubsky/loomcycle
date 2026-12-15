package http

// workspace_exposure_members_dir.go — who a FluidUI surface's member is
// (RFC IH §6.2, D4, D5): the lifecycle's MemberDirectory, read from the
// store and the access-control resolver in the surface's own tenant.

import (
	"context"
	"errors"
	"slices"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// surfaceMemberDirectory answers for one server.
type surfaceMemberDirectory struct{ s *Server }

// SurfaceMemberDirectory is the directory a surface's members are read in.
// Boot wiring hands it to the workspace bookkeeping.
func (s *Server) SurfaceMemberDirectory() lifecycle.MemberDirectory { return surfaceMemberDirectory{s} }

// Member reads subject as a user of tenantID: an enabled user row, its
// groups closed over nesting (stored and config-declared), and the ACL's
// answer for view and act on surface:<agent>, asked of the subject as its
// user row makes it (aclres.RowPrincipal), never as whoever asks. A
// question with no agent reads the groups only. A user with no row, or one
// whose status is not active, does not exist: the same answer as another
// tenant's.
func (d surfaceMemberDirectory) Member(ctx context.Context, tenantID, subject, agent string) (lifecycle.MemberFacts, error) {
	s := d.s
	if s.store == nil || tenantID == "" || subject == "" {
		return lifecycle.MemberFacts{}, nil
	}
	row, err := s.store.UserGet(ctx, tenantID, subject)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return lifecycle.MemberFacts{}, nil
	}
	if err != nil {
		return lifecycle.MemberFacts{}, err
	}
	// An allowlist: a status the directory does not know admits no one.
	if row.Status != "active" || row.TenantID != tenantID {
		return lifecycle.MemberFacts{}, nil
	}
	f := lifecycle.MemberFacts{Exists: true}
	// Baseline: a tenant-mode member may view and act, an isolated one
	// neither, which is what compat mode answers with no rule matching.
	legacy := row.AccessMode != "isolated"
	if s.aclResolver == nil {
		if f.Groups, err = d.closedGroups(ctx, tenantID, subject); err != nil {
			return lifecycle.MemberFacts{}, err
		}
		f.View, f.Act = legacy, legacy
		return f, nil
	}
	p, err := s.aclResolver.Resolve(ctx, aclres.RowPrincipal(tenantID, subject, row.AccessMode))
	if err != nil {
		return lifecycle.MemberFacts{}, err
	}
	if p.Effective == nil {
		return lifecycle.MemberFacts{}, errors.New("no access-control set compiled for the member")
	}
	f.Groups = slices.Clone(p.Effective.Subject.Groups)
	if agent != "" {
		res := authz.Resource{Type: "surface", Name: agent, TenantID: tenantID}
		f.View = authz.Evaluate(ctx, p.Effective, "view", res, legacy).Allowed
		f.Act = authz.Evaluate(ctx, p.Effective, "act", res, legacy).Allowed
	}
	return f, nil
}

// closedGroups is subject's groups in tenantID, stored and declared, closed
// over nesting: the resolver's answer when no resolver is wired.
func (d surfaceMemberDirectory) closedGroups(ctx context.Context, tenantID, subject string) ([]string, error) {
	direct, err := d.s.store.GroupsOfSubject(ctx, tenantID, subject)
	if err != nil {
		return nil, err
	}
	graph, err := d.s.store.GroupGraph(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	static := d.s.aclStatic()
	staticDirect, staticGraph := static.GroupsOf(tenantID, subject)
	direct = append(direct, staticDirect...)
	if len(direct) == 0 {
		return nil, nil
	}
	return authz.Closure(authz.MergeGraph(graph, staticGraph), direct), nil
}

// GroupExists reports whether group is a stored or config-declared group
// of tenantID.
func (d surfaceMemberDirectory) GroupExists(ctx context.Context, tenantID, group string) (bool, error) {
	if d.s.store == nil {
		return false, nil
	}
	if static := d.s.aclStatic(); static != nil {
		for _, g := range static.Groups {
			if g.Tenant == tenantID && g.Name == group {
				return true, nil
			}
		}
	}
	_, err := d.s.store.GroupGet(ctx, tenantID, group)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return false, nil
	}
	return err == nil, err
}

// FloorGroup reports whether every new user joins group: the deployment's
// new_user groups or a gate's (D4).
func (d surfaceMemberDirectory) FloorGroup(group string) bool {
	c := d.s.cfg()
	if c == nil {
		return false
	}
	_, ok := c.ResolvedAuth.FloorGroups()[group]
	return ok
}
