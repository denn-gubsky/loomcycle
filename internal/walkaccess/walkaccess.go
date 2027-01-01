// Package walkaccess decides what a caller may see of a run that somebody else
// started (RFC JQ).
//
// People read only the runs they started (auth.OwnedRowVisible). The one
// exception is a team walk that carries a label an operator's rule names:
// `allow read walk:project/p_81` shows a colleague the rows of the walks
// labelled project: p_81, and of the runs in them, without their content. It
// is a READ: nothing that acts on a run asks here.
//
// Every surface that serves such a row asks Of, so the exception is decided in
// one place; TestWalkRead_EveryRunReaderSaysHowItTreatsAColleaguesWalk holds
// the other readers to the ownership rule.
package walkaccess

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// View is how much of a run a caller may see.
type View int

const (
	// Hidden: nothing, and the run is answered as one that does not exist.
	Hidden View = iota
	// Row: where the run stands, without what was said in it.
	Row
	// Full: everything, by the ownership rule.
	Full
)

// Withheld is what a row's `content` says when its content was left out.
const Withheld = "withheld"

// Of says what the principal on ctx may see of run. The caller still applies
// its token's agent allowlist (auth.RunTree) on top.
func Of(ctx context.Context, run store.Run) View {
	p, ok := auth.PrincipalFromContext(ctx)
	if auth.OwnedRowVisible(p, ok, run.TenantID, run.UserID) {
		return Full
	}
	if grants(ctx, p, ok, run) {
		return Row
	}
	return Hidden
}

// mayBeGranted: a principal a rule can show a colleague's walk to. An isolated
// one never is, whatever the rules say, nor one that names no person.
func mayBeGranted(p auth.Principal, ok bool) bool {
	return ok && p.Subject != "" && !auth.IsIsolated(p, ok) && authz.GrantsSomewhere(p.Effective, "walk", "read")
}

// grants asks the rules about each label the run's walk carries: one allow is
// enough, and one deny on any of them refuses. Held only by an explicit allow,
// in every rollout mode.
func grants(ctx context.Context, p auth.Principal, ok bool, run store.Run) bool {
	// The tenant is compared here: the engine reads an empty one as the
	// caller's own.
	if !mayBeGranted(p, ok) || run.TenantID != p.TenantID || !inWalk(run) {
		return false
	}
	allowed := false
	for name, value := range run.ParentContext.Labels {
		switch p.Effective.Decide(authz.Request{
			Subject: p.Effective.Subject, Action: "read",
			Resource: authz.Resource{Type: "walk", Name: authz.WalkName(name, value), TenantID: run.TenantID, Owner: run.UserID},
			Context:  authz.ContextFrom(ctx),
		}).Outcome {
		case authz.Denied:
			return false
		case authz.Allowed:
			allowed = true
		}
	}
	return allowed
}

// inWalk reports whether the run is a team walk's own or one inside a walk.
// Only the runtime writes either mark, so an ordinary run stays closed
// whatever its parent_context says.
func inWalk(run store.Run) bool {
	return run.ParentContext != nil && (store.WalkTeam(run.AgentID) != "" || run.ParentContext.WalkID != "")
}

// maxLabelMatches bounds what Widen asks the store for by name. A caller with
// more rules reads every labelled walk of the tenant and keeps its own.
const maxLabelMatches = 64

// Widen makes a listing narrowed to the caller's own walks (f.UserID) read the
// walks a rule may show it too. The store returns a superset: the caller asks
// Of about every row.
func Widen(ctx context.Context, f *store.WalkFilter) {
	p, ok := auth.PrincipalFromContext(ctx)
	if f.UserID == "" || !mayBeGranted(p, ok) {
		return
	}
	anyLabel := []store.WalkLabelMatch{{}}
	if p.Effective.HasConditionalRules("walk", "read") {
		f.OrLabels = anyLabel
		return
	}
	seen := map[store.WalkLabelMatch]bool{}
	for _, pattern := range p.Effective.AllowPatterns("walk", "read") {
		m, exact := authz.WalkPattern(pattern)
		if !exact {
			f.OrLabels = anyLabel
			return
		}
		if match := (store.WalkLabelMatch{Name: m.Label, Value: m.Value}); !seen[match] {
			seen[match] = true
			f.OrLabels = append(f.OrLabels, match)
		}
		if len(f.OrLabels) > maxLabelMatches {
			f.OrLabels = anyLabel
			return
		}
	}
}
