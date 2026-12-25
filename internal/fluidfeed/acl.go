package fluidfeed

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
)

// RulesResolver compiles a caller's access-control set as it stands now:
// aclres.Resolver.ResolveSubject.
type RulesResolver func(ctx context.Context, subj authz.Subject) (*authz.Effective, error)

// MayCall holds an mcp feed's call to the access-control rules of the
// caller its run was held to, read again for this call (RFC HR §3.5): a
// feed runs on long after it was declared, so a deny bound since stops it
// as it would stop the run's own next call. mode is the surface's tenant's. A
// feed declared by a run held to no rules is judged as such a run would be:
// allowed, unless the deployment now enforces rules. A set that cannot be
// read refuses this call; the next interval tries again. The error is one
// line, safe for the feed's status.
func MayCall(ctx context.Context, resolve RulesResolver, mode authz.Mode, f fluid.StoredFeed) error {
	_, _, err := Authority(ctx, resolve, mode, f)
	return err
}

// Authority is MayCall for a caller that goes on to hold more than the tool
// to the rules: the caller's set as read for this call, nil for a run held
// to none, and ctx as each further question is to be asked, with the mode
// and what a condition reads of the declaring run.
func Authority(ctx context.Context, resolve RulesResolver, mode authz.Mode, f fluid.StoredFeed) (context.Context, *authz.Effective, error) {
	ctx = withOrigin(authz.WithMode(ctx, mode), f.Source)
	var eff *authz.Effective
	if s := f.Source.ACL; s != nil {
		if resolve == nil {
			return ctx, nil, errors.New("the caller's access-control rules cannot be read on this server")
		}
		var err error
		eff, err = authz.ResolveHeld(ctx, resolve, authz.Subject{TenantID: s.TenantID, ID: s.ID, Groups: s.Groups, TokenDefID: s.TokenDefID, Class: s.Class}, heldTo(f))
		if err != nil {
			return ctx, nil, errors.New("the caller's access-control rules could not be read; tried again at the next interval")
		}
	}
	r := authz.Evaluate(ctx, eff, "invoke", authz.ResourceForTool(f.Source.Tool), true)
	switch {
	case r.Unavailable:
		return ctx, nil, errors.New("the caller's access-control rules could not be read; tried again at the next interval")
	case !r.Allowed:
		return ctx, nil, fmt.Errorf("the caller's access-control rules no longer let it call %s", f.Source.Tool)
	}
	return ctx, eff, nil
}

// heldTo is the other subjects whose rules bind f's calls.
func heldTo(f fluid.StoredFeed) []authz.SubjectRef {
	if f.Source.ACL == nil {
		return nil
	}
	var out []authz.SubjectRef
	for _, h := range f.Source.ACL.HeldTo {
		out = append(out, authz.SubjectRef{TenantID: h.TenantID, Subject: h.ID, TokenDefID: h.TokenDefID, Class: h.Class})
	}
	return out
}

// ModeOf is the rollout mode f's calls are judged in on a surface of tenant:
// the strictest of that tenant's and those of the subjects f is held to.
func ModeOf(modeFor func(tenant string) authz.Mode, tenant string, f fluid.StoredFeed) authz.Mode {
	return authz.StrictestMode(modeFor, tenant, heldTo(f))
}

// withOrigin stamps ctx with the declaring run as a condition reads it. Of a
// feed stored without its origin only the agent is known: the transport and
// the address stay unknown, which holds a deny and never an allow.
func withOrigin(ctx context.Context, s fluid.FeedSource) context.Context {
	facts := authz.RunFacts{Agent: s.Agent}
	if o := s.Origin; o != nil {
		facts.Depth, facts.Interactive = o.Depth, o.Interactive
		if o.Transport != "" {
			ctx = authz.WithTransport(ctx, o.Transport)
		}
		if ip := net.ParseIP(o.SourceIP); ip != nil {
			ctx = authz.WithSourceIP(ctx, ip)
		} else if o.NoClient {
			ctx = authz.WithNoClient(ctx)
		}
	}
	return authz.WithRunFacts(ctx, facts)
}
