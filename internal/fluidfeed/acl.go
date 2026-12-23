package fluidfeed

import (
	"context"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
)

// RulesResolver compiles a caller's access-control set as it stands now:
// aclres.Resolver.ResolveSubject.
type RulesResolver func(ctx context.Context, subj authz.Subject) (*authz.Effective, error)

// MayCall holds an mcp feed's call to the access-control rules of the
// caller its run was held to, read again for this call (RFC HR §3.5): a
// feed runs on long after it was declared, so a deny bound since stops it
// as it would stop the run's own next call. mode is the deployment's. A
// feed declared by a run held to no rules is judged as such a run would be:
// allowed, unless the deployment now enforces rules. A set that cannot be
// read refuses this call; the next interval tries again. The error is one
// line, safe for the feed's status.
func MayCall(ctx context.Context, resolve RulesResolver, mode authz.Mode, f fluid.StoredFeed) error {
	_, err := Rules(ctx, resolve, mode, f)
	return err
}

// Rules is MayCall for a caller that goes on to hold more than the tool to
// the rules: the caller's set as read for this call, nil for a run held to
// none.
func Rules(ctx context.Context, resolve RulesResolver, mode authz.Mode, f fluid.StoredFeed) (*authz.Effective, error) {
	ctx = authz.WithMode(ctx, mode)
	var eff *authz.Effective
	if s := f.Source.ACL; s != nil {
		if resolve == nil {
			return nil, errors.New("the caller's access-control rules cannot be read on this server")
		}
		var err error
		eff, err = resolve(ctx, authz.Subject{TenantID: s.TenantID, ID: s.ID, Groups: s.Groups, TokenDefID: s.TokenDefID, Class: s.Class})
		if err != nil {
			return nil, errors.New("the caller's access-control rules could not be read; tried again at the next interval")
		}
	}
	r := authz.Evaluate(ctx, eff, "invoke", authz.ResourceForTool(f.Source.Tool), true)
	switch {
	case r.Unavailable:
		return nil, errors.New("the caller's access-control rules could not be read; tried again at the next interval")
	case !r.Allowed:
		return nil, fmt.Errorf("the caller's access-control rules no longer let it call %s", f.Source.Tool)
	}
	return eff, nil
}
