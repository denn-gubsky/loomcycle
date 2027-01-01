// Package walkaccess decides what a caller may see of a run that somebody else
// started (RFC JQ).
//
// People read only the runs they started (auth.OwnedRowVisible). The one
// exception is a team walk that carries a label an operator's rule names:
// `allow read walk:project/p_81` shows a colleague the rows of the walks
// labelled project: p_81, and of the runs in them, without their content;
// `allow open` shows the content and the conversations too. Both are READS:
// nothing that acts on a run asks here.
//
// Every surface that serves such a row asks Of, so the exception is decided in
// one place; TestWalkRead_EveryRunReaderSaysHowItTreatsAColleaguesWalk holds
// the other readers to the ownership rule.
package walkaccess

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// View is how much of a run a caller may see.
type View int

const (
	// Hidden: nothing, and the run is answered as one that does not exist.
	Hidden View = iota
	// Row: where the run stands, without what was said in it.
	Row
	// Open: what was said in it too, by the reads that record it in the audit
	// log. A list or stream row is the same as Row's. Not the prompt the run was built with: that can hold the starter's
	// memory.
	Open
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
	return granted(ctx, p, ok, run)
}

// mayBeGranted: a principal a rule can show a colleague's walk to. An isolated
// one never is, whatever the rules say, nor one that names no person.
func mayBeGranted(p auth.Principal, ok bool) bool {
	return ok && p.Subject != "" && !auth.IsIsolated(p, ok) && (authz.GrantsSomewhere(p.Effective, "walk", "read") || authz.GrantsSomewhere(p.Effective, "walk", "open"))
}

// granted asks the rules about each label the run's walk carries: for either
// verb one allow is enough, and one deny on any label refuses it. open includes
// read, so a deny of read refuses both. Held only by an explicit allow, in
// every rollout mode.
func granted(ctx context.Context, p auth.Principal, ok bool, run store.Run) View {
	// The tenant is compared here: the engine reads an empty one as the
	// caller's own.
	if !mayBeGranted(p, ok) || run.TenantID != p.TenantID || !inWalk(run) {
		return Hidden
	}
	ask := func(verb string) authz.Outcome {
		out := authz.NoMatch
		for name, value := range run.ParentContext.Labels {
			switch p.Effective.Decide(authz.Request{
				Subject: p.Effective.Subject, Action: verb,
				Resource: authz.Resource{Type: "walk", Name: authz.WalkName(name, value), TenantID: run.TenantID, Owner: run.UserID},
				Context:  authz.ContextFrom(ctx),
			}).Outcome {
			case authz.Denied:
				return authz.Denied
			case authz.Allowed:
				out = authz.Allowed
			}
		}
		return out
	}
	read := ask("read")
	switch {
	case read == authz.Denied:
		return Hidden
	case ask("open") == authz.Allowed:
		return Open
	case read == authz.Allowed:
		return Row
	}
	return Hidden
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
	if p.Effective.HasConditionalRules("walk", "read") || p.Effective.HasConditionalRules("walk", "open") {
		f.OrLabels = anyLabel
		return
	}
	seen := map[store.WalkLabelMatch]bool{}
	for _, pattern := range append(p.Effective.AllowPatterns("walk", "read"), p.Effective.AllowPatterns("walk", "open")...) {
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

// Events keeps what an Open reader may see of a conversation: the events of the
// runs in may, without the prompts the runs were built with.
func Events(events []store.Event, may map[string]bool) []store.Event {
	out := make([]store.Event, 0, len(events))
	for _, e := range events {
		if may[e.RunID] && !HoldsPrompt(e.Type) {
			out = append(out, e)
		}
	}
	return out
}

// HoldsPrompt reports whether an event of this type records the prompt a run
// was built with, which can hold its starter's memory and documents.
func HoldsPrompt(eventType string) bool {
	return eventType == "system_prompt" || eventType == string(providers.EventPromptSnapshot)
}

// SessionRuns says which runs of a session, none of them the caller's, it may
// open. A session can hold more than a walk's member: its starter may have
// gone on talking in it, and that is not in the walk.
func SessionRuns(ctx context.Context, st store.Store, sessionID string) (runs []store.Run, may map[string]bool, err error) {
	p, ok := auth.PrincipalFromContext(ctx)
	if !mayBeGranted(p, ok) {
		return nil, nil, nil
	}
	all, err := st.RunsForSession(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	may = map[string]bool{}
	for _, r := range all {
		if Of(ctx, r) == Open {
			runs, may[r.ID] = append(runs, r), true
		}
	}
	return runs, may, nil
}
