package tools

import (
	"context"
	"slices"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools/appgrant"
)

// WorkspacePolicyValue is what a run may do with workspaces (RFC GW): the
// operations it may perform in one, whether it may open its own, and the
// least isolating engine it accepts. The zero value allows nothing, so a run
// whose agent never listed workspace, or whose entry point built no policy,
// reaches no workspace.
type WorkspacePolicyValue struct {
	Read, Write, Exec bool
	Open              bool
	// Share lets the run share a workspace it owns with another run of its
	// user (RFC GW §5.2), handing over no more than it holds itself.
	Share bool
	// Expose lets the run publish a port of a workspace it owns to its user
	// (RFC GW §5.3).
	Expose bool
	// Connect lets the run send HTTP requests to the ports a peer exposed
	// from a workspace it shared with connect (RFC GW §5.2, D20, §7).
	Connect bool
	// Durable lets the run open a durable workspace (RFC GW §4.2, P12).
	Durable bool
	// Templates lets the run save and delete workspace templates (RFC GW
	// §5.5).
	Templates bool
	// Roots lets the run open a workspace on its user's own folder, on
	// their personal worker (RFC GW §4.5, P13).
	Roots bool
	// Link lets the run declare channels on a workspace it opens (RFC HL
	// §2, §6).
	Link bool
	// Surface lets the run open a FluidUI surface on a workspace it owns
	// (RFC HM).
	Surface bool
	// SurfaceShare lets the run add and remove the members of a surface it
	// opened (RFC IH §6.2).
	SurfaceShare bool
	// SurfacePersist lets the run keep a surface past its end on a durable
	// workspace, and adopt the one its agent left parked (RFC IH §6.13).
	SurfacePersist bool
	// SurfaceJoin lets the run act as an agent member of a surface another
	// run opened (RFC IH §6.10). It needs no workspace, so it is kept even
	// on a policy that Grants nothing else.
	SurfaceJoin bool
	// Egress names the routes a workspace the run opens may reach the
	// network through (RFC GW §6.3). It bounds what open records; alone it
	// grants nothing, so Grants does not count it. Never aliased with a
	// definition's list.
	Egress []string
	// Engine is the least isolating engine the run accepts: "" (any),
	// config.WorkspaceEngineHost or config.WorkspaceEngineContainer.
	Engine string
	// Toolchains are required on every workspace the run opens (RFC HH §4,
	// D6). A requirement, not a grant: Grants does not count it. Never
	// aliased with a definition's list.
	Toolchains []string
	// FeedTools names the MCP tools a surface of the run may poll as feeds
	// (RFC HR §3.5, D16), exactly. It bounds what op=feeds accepts; alone it
	// grants nothing, so Grants does not count it. Never aliased with a
	// definition's list.
	FeedTools []string
	// App is the grant a program in one of the run's workspaces calls
	// loomcycle under (RFC IO §5), or nil for none. It rides the policy so
	// a spawned child gets no more than both it and its parent hold; only
	// a policy that Grants a workspace carries one. Never aliased with a
	// definition's.
	App *config.AgentWorkspaceApp
}

// workspaceEngineRank orders the engine requirements from none to the most
// isolating. An unknown value ranks highest, so a value that reached here
// without validation (a row stored before a check) can only narrow.
func workspaceEngineRank(engine string) int {
	switch engine {
	case "":
		return 0
	case config.WorkspaceEngineHost:
		return 1
	case config.WorkspaceEngineContainer:
		return 2
	}
	return 3
}

// WorkspaceFor is the policy an agent definition's workspace declares. nil
// grants nothing. Unknown operations are ignored here because
// config.ValidateAgentWorkspace refuses them wherever a definition is written.
func WorkspaceFor(w *config.AgentWorkspace) WorkspacePolicyValue {
	if !w.Grants() {
		// surface_join alone needs no workspace (RFC IH §6.10).
		return WorkspacePolicyValue{SurfaceJoin: w != nil && w.SurfaceJoin}
	}
	v := WorkspacePolicyValue{Open: w.Open, Share: w.Share, Expose: w.Expose, Connect: w.Connect, Durable: w.Durable, Templates: w.Templates, Roots: w.Roots, Link: w.Link, Surface: w.Surface, SurfaceShare: w.SurfaceShare, SurfacePersist: w.SurfacePersist, SurfaceJoin: w.SurfaceJoin, Engine: w.Engine, Egress: slices.Clone(w.Egress), Toolchains: slices.Clone(w.Toolchains), FeedTools: slices.Clone(w.FeedTools), App: w.App.Clone()}
	for _, op := range w.Ops {
		switch op {
		case config.WorkspaceOpRead:
			v.Read = true
		case config.WorkspaceOpWrite:
			v.Write = true
		case config.WorkspaceOpExec:
			v.Exec = true
		}
	}
	return v
}

// Grants reports whether the policy allows anything at all.
func (v WorkspacePolicyValue) Grants() bool {
	return v.Read || v.Write || v.Exec || v.Open
}

// Allows reports whether the run may perform op ("read", "write" or "exec")
// in a workspace. Any other op is refused.
func (v WorkspacePolicyValue) Allows(op string) bool {
	switch op {
	case config.WorkspaceOpRead:
		return v.Read
	case config.WorkspaceOpWrite:
		return v.Write
	case config.WorkspaceOpExec:
		return v.Exec
	}
	return false
}

// AcceptsEngine reports whether a workspace on engine meets the run's
// requirement: an engine at least as isolating as the one it names.
func (v WorkspacePolicyValue) AcceptsEngine(engine string) bool {
	if engine != config.WorkspaceEngineHost && engine != config.WorkspaceEngineContainer {
		return false
	}
	return workspaceEngineRank(engine) >= workspaceEngineRank(v.Engine)
}

// AcceptsEngineRequirement reports whether requirement (an agent
// definition's workspace.engine) is at least as strict as the run's own, so a
// definition the run authors with it accepts no engine the run does not.
func (v WorkspacePolicyValue) AcceptsEngineRequirement(requirement string) bool {
	return workspaceEngineRank(requirement) >= workspaceEngineRank(v.Engine)
}

// NarrowWorkspace is a spawned child's policy: each operation only when both
// its parent run and its own definition allow it, open and share only when
// both may, the routes and the feed tools both list (in the order of the
// child's list), the
// stricter of the two engine requirements, and the toolchains either
// requires (the child's, then the parent's others: RFC HH D6). A side that
// grants nothing leaves the child nothing.
func NarrowWorkspace(parent, own WorkspacePolicyValue) WorkspacePolicyValue {
	out := WorkspacePolicyValue{
		Read:   parent.Read && own.Read,
		Write:  parent.Write && own.Write,
		Exec:   parent.Exec && own.Exec,
		Open:   parent.Open && own.Open,
		Share:  parent.Share && own.Share,
		Expose: parent.Expose && own.Expose,
		// Connect: only when both may (RFC GW §7).
		Connect: parent.Connect && own.Connect,
		// Durable: only when both may.
		Durable: parent.Durable && own.Durable,
		// Templates: only when both may (RFC GW §7).
		Templates: parent.Templates && own.Templates,
		// Roots: only when both may, so no child reaches its user's
		// folder on a grant only its parent holds (RFC GW P13).
		Roots: parent.Roots && own.Roots,
		// Link: only when both may, so no child declares channels that
		// let an application wake it on a grant only its parent holds.
		Link: parent.Link && own.Link,
		// Surface: only when both may, so no child puts a surface in front
		// of its user on a grant only its parent holds.
		Surface: parent.Surface && own.Surface,
		// SurfaceShare: only when both may, so no child lets other people
		// into a page on a grant only its parent holds (RFC IH §7).
		SurfaceShare: parent.SurfaceShare && own.SurfaceShare,
		// SurfacePersist: only when both may, so no child keeps a page past
		// its run on a grant only its parent holds (RFC IH §6.13.7).
		SurfacePersist: parent.SurfacePersist && own.SurfacePersist,
		// SurfaceJoin: only when both may, so no child acts on another's
		// surface on a grant only its parent holds (RFC IH §7).
		SurfaceJoin: parent.SurfaceJoin && own.SurfaceJoin,
	}
	if !out.Grants() {
		return WorkspacePolicyValue{SurfaceJoin: out.SurfaceJoin}
	}
	for _, r := range own.Egress {
		if slices.Contains(parent.Egress, r) {
			out.Egress = append(out.Egress, r)
		}
	}
	out.Engine = parent.Engine
	if workspaceEngineRank(own.Engine) > workspaceEngineRank(parent.Engine) {
		out.Engine = own.Engine
	}
	// Feed tools: only the ones both list, as routes, so no child polls a
	// tool on an author's word only its parent's definition gave.
	for _, t := range own.FeedTools {
		if slices.Contains(parent.FeedTools, t) {
			out.FeedTools = append(out.FeedTools, t)
		}
	}
	for _, t := range slices.Concat(own.Toolchains, parent.Toolchains) {
		if !slices.Contains(out.Toolchains, t) {
			out.Toolchains = append(out.Toolchains, t)
		}
	}
	// App: only what both grant, so no child's program reaches a tool, op
	// or scope on a grant only its parent holds (RFC IO §5).
	out.App = narrowApp(parent.App, own.App)
	return out
}

// narrowApp is the app grant both a and b give: each tool's names both list
// (in b's order), the scopes both list, the lower rate (an unset rate is
// the default) and the lower budget. A model name needs a budget, so with
// one side lacking a budget the model names go. nil when either side is nil
// or no name survives.
func narrowApp(a, b *config.AgentWorkspaceApp) *config.AgentWorkspaceApp {
	if a == nil || b == nil {
		return nil
	}
	out := &config.AgentWorkspaceApp{RatePerS: min(appRate(a.RatePerS), appRate(b.RatePerS))}
	if a.ModelBudget != nil && b.ModelBudget != nil {
		out.ModelBudget = &config.AppModelBudget{Tokens: min(a.ModelBudget.Tokens, b.ModelBudget.Tokens), USD: minCap(a.ModelBudget.USD, b.ModelBudget.USD)}
	}
	for tool, names := range b.Tools {
		var keep []string
		for _, name := range names {
			if !slices.Contains(a.Tools[tool], name) {
				continue
			}
			if n, err := appgrant.ValidateName(tool, name); err != nil || (n.Model && out.ModelBudget == nil) {
				continue
			}
			keep = append(keep, name)
		}
		if len(keep) > 0 {
			if out.Tools == nil {
				out.Tools = map[string][]string{}
			}
			out.Tools[tool] = keep
		}
	}
	if len(out.Tools) == 0 {
		return nil
	}
	for _, s := range b.Scopes {
		if slices.Contains(a.Scopes, s) {
			out.Scopes = append(out.Scopes, s)
		}
	}
	return out
}

// appRate is a grant's rate_per_s as it applies: unset is the default.
func appRate(r int) int {
	if r <= 0 {
		return config.DefaultAppRatePerS
	}
	return r
}

// minCap is the lower of two dollar caps, where 0 is no cap.
func minCap(a, b float64) float64 {
	switch {
	case a == 0:
		return b
	case b == 0:
		return a
	}
	return min(a, b)
}

// Ops is the policy's operations as a workspace.ops list. Never nil, so a
// report of "nothing" reads as an empty list rather than as an absent field.
func (v WorkspacePolicyValue) Ops() []string {
	out := []string{}
	if v.Read {
		out = append(out, config.WorkspaceOpRead)
	}
	if v.Write {
		out = append(out, config.WorkspaceOpWrite)
	}
	if v.Exec {
		out = append(out, config.WorkspaceOpExec)
	}
	return out
}

// Grant is the policy as a workspace block, for the spawn record a resume
// narrows against. nil when it grants nothing, so a record of "nothing" and
// a record written before the field read the same.
func (v WorkspacePolicyValue) Grant() *config.AgentWorkspace {
	if !v.Grants() {
		if v.SurfaceJoin {
			return &config.AgentWorkspace{SurfaceJoin: true}
		}
		return nil
	}
	return &config.AgentWorkspace{Ops: v.Ops(), Open: v.Open, Share: v.Share, Expose: v.Expose, Connect: v.Connect, Durable: v.Durable, Templates: v.Templates, Roots: v.Roots, Link: v.Link, Surface: v.Surface, SurfaceShare: v.SurfaceShare, SurfacePersist: v.SurfacePersist, SurfaceJoin: v.SurfaceJoin, Egress: slices.Clone(v.Egress), Engine: v.Engine, Toolchains: slices.Clone(v.Toolchains), FeedTools: slices.Clone(v.FeedTools), App: v.App.Clone()}
}

// Report is the policy for Context op=self. Always present: ops [] and open
// false is the answer "no workspace access", and egress [] no routes.
func (v WorkspacePolicyValue) Report() map[string]any {
	egress := append([]string{}, v.Egress...)
	return map[string]any{"ops": v.Ops(), "open": v.Open, "share": v.Share, "expose": v.Expose, "connect": v.Connect, "durable": v.Durable, "templates": v.Templates, "roots": v.Roots, "link": v.Link, "surface": v.Surface, "surface_share": v.SurfaceShare, "surface_persist": v.SurfacePersist, "surface_join": v.SurfaceJoin, "egress": egress, "engine": v.Engine,
		"toolchains": append([]string{}, v.Toolchains...), "feed_tools": append([]string{}, v.FeedTools...)}
}

// SpawnWorkspace is one of a spawn's `workspaces`: a workspace of the parent
// run to share with the child before its first turn (RFC GW §5.2), or, with
// Fork, to fork for the child, which owns the copy (§5.4).
type SpawnWorkspace struct {
	// Name is the parent's workspace.
	Name string
	// Access is a share's access; "" for a fork.
	Access string
	// Connect is a share's connect (RFC GW §5.2).
	Connect bool
	// Fork makes a copy of Name for the child, named As there ("" = Name).
	Fork bool
	As   string
}

type ctxKeySpawnWorkspaces struct{}

// WithSpawnWorkspaces carries a spawn's workspace shares and forks from the
// Agent tool to the sub-run that makes them. It ALWAYS sets the value, an
// empty one too, and the sub-run clears it: the sub-run's ctx is the root
// of everything its child does, so a value left in place would be made
// again for a grandchild the child spawns.
func WithSpawnWorkspaces(ctx context.Context, in []SpawnWorkspace) context.Context {
	return context.WithValue(ctx, ctxKeySpawnWorkspaces{}, in)
}

// SpawnWorkspaces returns the workspace shares and forks of the spawn ctx
// belongs to.
func SpawnWorkspaces(ctx context.Context) []SpawnWorkspace {
	in, _ := ctx.Value(ctxKeySpawnWorkspaces{}).([]SpawnWorkspace)
	return in
}
