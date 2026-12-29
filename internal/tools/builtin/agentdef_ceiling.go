package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/skillmatch"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// agentdef_ceiling.go — the capability ceiling for a new agent definition.
//
// The tools ceiling alone left a hole: a definition's other fields are
// authority too. A run builds a spawned child's memory, SQL, history, channel,
// interruption, evaluation, crypto, skill, volume and def-authoring policies from the
// CHILD's own definition, so an agent able to create an agent with fields it
// does not itself hold could mint authority and then spawn it. Every capability
// field is therefore held to the same rule as tools: within what the author
// holds, read from the author's own policies on ctx.
//
// An explicit value is always judged. A field left UNSET is judged at the
// value it resolves to (its EFFECTIVE value), except:
//
//   - memory_scopes and sql_scopes, the two memory facets: unset is the
//     ordinary memory fallback every agent gets (the caller's own data), and
//     an author is not made to spell it out;
//   - evaluation_scopes: unset is submit_self, which reaches only the new
//     agent's own run.
//
// Every other default is reach the author may not hold: unset volumes binds
// the operator's `default` host directory, unset history_scope reads the
// user's chats, unset interruption kinds is `question`, and unset skills is
// every skill.
//
// Entries naming a team's own resources ("./<name>" channels and skills, a
// single well-formed segment) are not judged here: they reach only what the
// team declares, the author holds those by authoring the team, and teamgraph
// refuses one the team does not declare. On a global agent such an entry
// names nothing. Any other "./" spelling is judged like any entry.
//
// Deliberately NOT judged, because they grant no reach over anyone's data:
// resource budgets (max_iterations, unbounded_iterations,
// max_concurrent_children, max_tokens, run_timeout_seconds, the memory/SQL
// quotas, interruption.max_pending — bounded by the token budgets and the
// runtime's own ceilings), routing and tuning (provider, model, tier, effort,
// sampling, providers, models, search_providers, memory_backend, memory_rerank,
// memory_units, decision — which can only narrow the operator's own list —
// compaction, context), prompt shape (system_prompt,
// inject_tool_guide, memory_protocol, memory_roots), and `internal`, which
// nothing reads off a runtime-authored definition (Config.InternalAgentNames
// is static-only). Hooks have their own gate (checkHooks); code_body runs only
// through the agent's own tools, which the tools ceiling bounds, and a fork
// that changes it keeps none of the forked version's grants (forkChangesCode).

// checkCapabilityCeiling refuses a definition granting a capability its author
// does not hold. base is the stored version a fork is made from (nil at
// create): what it already holds a fork may keep, so a fork can narrow a
// lineage but never widen it beyond what its author or the version it forks
// held.
//
// The operator plane is the root of authority and is not narrowed. A member
// on a plane is narrowed by what it may do itself (memberCeilingCtx, and the
// classification beside it); a run by its own policies, where a policy that
// is absent grants nothing, so a non-empty capability field fails closed
// exactly as the tools ceiling does.
func (a *AgentDef) checkCapabilityCeiling(ctx context.Context, name string, def mergedDef, base *mergedDef) error {
	switch {
	case tools.IsOperatorPlane(ctx):
		return nil
	case tools.IsOffRunPlane(ctx):
		if err := memberToolsCeiling(ctx, def); err != nil {
			return err
		}
		ctx = a.memberCeilingCtx(ctx, def)
		// No base: the forked version's grants were its author's, and a
		// member's fork holds only what the member could grant itself.
		base = nil
	}
	held := "this agent's own"
	if base != nil {
		held = "this agent's own, or the forked version's"
	}
	checks := []func() error{
		func() error { return a.ceilVolumes(ctx, def, base, held) },
		func() error { return ceilMemory(ctx, def, base, held) },
		func() error { return ceilSQL(ctx, def, base, held) },
		func() error { return ceilHistory(ctx, def, base, held) },
		func() error { return ceilChannels(ctx, def, base, held) },
		func() error { return ceilInterruption(ctx, def, base, held) },
		func() error { return ceilEvaluation(ctx, def, base, held) },
		func() error { return ceilCrypto(ctx, def, base, held) },
		func() error { return ceilRestore(ctx, def, base, held) },
		func() error { return ceilRelease(ctx, def, base, held) },
		func() error { return ceilToolModes(ctx, def, base, held) },
		func() error { return ceilGitRemote(ctx, def, base, held) },
		func() error { return ceilDocumentSync(ctx, def, base, held) },
		func() error { return ceilWorkspace(ctx, def, base, held) },
		func() error { return ceilWebhooks(ctx, def, base, held) },
		func() error { return ceilStatementMethods(ctx, def, base) },
		func() error { return ceilSpawn(ctx, def, base, held) },
		func() error { return ceilSkills(ctx, def, base, held) },
		func() error { return ceilDefScopes(ctx, name, def, base, held) },
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	return nil
}

// refuseCapability is the refusal for one value outside the ceiling. defaulted
// says the field was left unset, so the value came from its default — the
// author has to set the field to narrow it, not remove something it wrote.
func refuseCapability(field, value string, defaulted bool, held string, ceiling []string) error {
	if defaulted {
		none := ""
		if field == "history_scope" {
			none = ` (or ["` + tools.DenyAllScopes + `"] for none)`
		}
		return fmt.Errorf("%s: left unset, the new agent would hold the default %q, which is not within %s %s %s. "+
			"A new agent can only be granted authority its author holds: set %s explicitly to what it needs from that list%s, "+
			"or ask an operator to author this agent",
			field, value, held, field, listOrNone(ceiling), field, none)
	}
	return fmt.Errorf("%s: %q is not within %s %s %s. A new agent can only be granted authority its author holds: "+
		"remove it, or ask an operator to author this agent",
		field, value, held, field, listOrNone(ceiling))
}

func listOrNone(l []string) string {
	if len(l) == 0 {
		return "(none)"
	}
	return fmt.Sprintf("%v", l)
}

// firstUncovered returns the first entry of child that covered rejects.
func firstUncovered(child []string, covered func(string) bool) (string, bool) {
	for _, c := range child {
		if !covered(c) {
			return c, true
		}
	}
	return "", false
}

// scopeUnion is a then the entries of b it lacks. Entries compare as the
// policy checks compare them (contains: trimmed, exact).
func scopeUnion(a, b []string) []string {
	out := append([]string(nil), a...)
	for _, s := range b {
		if !contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// subsetCeiling judges a scope list compared entry by entry (memory, SQL,
// history): every effective entry must be one the ceiling lists.
func subsetCeiling(field string, effective []string, defaulted bool, held string, ceiling []string) error {
	if v, bad := firstUncovered(effective, func(c string) bool { return contains(ceiling, c) }); bad {
		return refuseCapability(field, v, defaulted, held, ceiling)
	}
	return nil
}

// ---- volumes ----

// effectiveVolumes is the volume set an agent binds: its declared names, or
// the operator's `default` volume when it declares none (volumePolicyForAgent).
func (a *AgentDef) effectiveVolumes(d mergedDef) []string {
	if len(d.Volumes) > 0 {
		return d.Volumes
	}
	if _, ok := a.Cfg.Volumes["default"]; ok {
		return []string{"default"}
	}
	return nil
}

func (a *AgentDef) ceilVolumes(ctx context.Context, def mergedDef, base *mergedDef, held string) error {
	// Unset binds the operator's `default` volume — a host directory — so it
	// is judged as that name.
	child, defaulted := a.effectiveVolumes(def), len(def.Volumes) == 0
	if len(child) == 0 {
		return nil
	}
	pol := tools.PolicyOf(ctx).Volumes
	bound := map[string]tools.VolumeBinding{}
	var ceiling []string
	if pol.Active {
		for _, b := range pol.Bindings {
			bound[b.Name] = b
			ceiling = append(ceiling, b.Name)
		}
	}
	var fromBase []string
	if base != nil {
		fromBase = a.effectiveVolumes(*base)
		ceiling = scopeUnion(ceiling, fromBase)
	}
	for _, v := range child {
		if contains(fromBase, v) {
			continue
		}
		b, ok := bound[v]
		if !ok {
			return refuseCapability("volumes", v, defaulted, held, ceiling)
		}
		// A binding narrowed to read-only (a sub-agent of a read-only parent)
		// does not make the volume read-only: a new agent naming it binds the
		// volume as it is declared, which may be read-write. A volume that no
		// longer resolves binds nothing, so it is no widening.
		if b.ReadOnly {
			// A volume that cannot be read is not one that binds nothing:
			// refuse, or a failed read would let the widening through.
			spec, found, err := lookup.VolumeDef(ctx, a.Cfg, a.Store, tools.RunIdentity(ctx).TenantID, v)
			if err != nil {
				return fmt.Errorf("volumes: %w", err)
			}
			if found && spec.Mode != "ro" {
				return fmt.Errorf("volumes: %q is read-only for this agent, and a new agent bound to it could write to it. "+
					"A new agent can only be granted authority its author holds: remove it, or ask an operator to author this agent", v)
			}
		}
	}
	return nil
}

// ---- memory / SQL / history ----

func ceilMemory(ctx context.Context, def mergedDef, base *mergedDef, held string) error {
	pol := tools.PolicyOf(ctx).Memory
	// memory_scopes grants write, so a scope the author holds read-only (its
	// caller may not write it) is outside the ceiling, as a read-only volume
	// is. A core block only reads its scope, so blocks keep the read reach.
	ceiling := pol.WritableScopes()
	readReach := pol.AllowedScopes
	consolidation, includeTurns, attachTraces := pol.Consolidation, pol.RecallIncludeTurns, pol.RecallAttachTraces
	if base != nil {
		ceiling = scopeUnion(ceiling, tools.EffectiveMemoryScopes(ctx, base.MemoryScopes))
		readReach = scopeUnion(readReach, tools.EffectiveMemoryScopes(ctx, base.MemoryScopes))
		consolidation = consolidation || base.MemoryConsolidation
		includeTurns = includeTurns || base.RecallIncludeTurns
		attachTraces = attachTraces || base.RecallAttachTraces
	}
	// Unset falls back to the ordinary default (EffectiveMemoryScopes), as for
	// any agent. An explicit deny-all is within every ceiling.
	if len(def.MemoryScopes) > 0 {
		if err := subsetCeiling("memory_scopes", tools.EffectiveMemoryScopes(ctx, def.MemoryScopes), false, held, ceiling); err != nil {
			return err
		}
	}
	// A core block is read into the prompt at its own scope whatever the
	// memory_scopes say, so its scope is reach like a memory scope — and the
	// forked version's blocks are its own, memory_scopes or not.
	blockCeiling := readReach
	if base != nil {
		for _, b := range base.CoreBlocks {
			blockCeiling = scopeUnion(blockCeiling, []string{b.Scope})
		}
	}
	for _, b := range def.CoreBlocks {
		if !contains(blockCeiling, b.Scope) {
			return fmt.Errorf("core_blocks: block %q reads the %q memory scope, which is not within %s memory_scopes %s. "+
				"A new agent can only be granted authority its author holds: remove the block, or ask an operator to author this agent",
				b.Label, b.Scope, held, listOrNone(blockCeiling))
		}
	}
	for _, g := range []struct {
		field     string
		want, has bool
	}{
		{"memory_consolidation", def.MemoryConsolidation, consolidation},
		{"recall_include_turns", def.RecallIncludeTurns, includeTurns},
		{"recall_attach_traces", def.RecallAttachTraces, attachTraces},
	} {
		if g.want && !g.has {
			return fmt.Errorf("%s: this agent does not hold the %s grant itself. "+
				"A new agent can only be granted authority its author holds: remove it, or ask an operator to author this agent",
				g.field, g.field)
		}
	}
	return nil
}

func ceilSQL(ctx context.Context, def mergedDef, base *mergedDef, held string) error {
	// sql_scopes grants write: a scope held read-only is outside the ceiling.
	ceiling := tools.PolicyOf(ctx).SqlMem.WritableScopes()
	if base != nil {
		ceiling = scopeUnion(ceiling, tools.EffectiveSqlScopes(ctx, base.SqlScopes))
	}
	if len(def.SqlScopes) == 0 {
		return nil // the ordinary default, as for any agent
	}
	return subsetCeiling("sql_scopes", tools.EffectiveSqlScopes(ctx, def.SqlScopes), false, held, ceiling)
}

// historyScopes is a history_scope list as a run resolves it, with the legacy
// "any" read as the "global" it stands for. Whether "global" survives is the
// run's to decide (it is stripped for a non-admin principal); here it is only
// compared, and an author without it cannot grant it.
func historyScopes(ctx context.Context, declared []string) []string {
	eff := tools.EffectiveHistoryScopes(ctx, declared)
	out := make([]string, 0, len(eff))
	for _, s := range eff {
		if s == "any" {
			s = "global"
		}
		out = append(out, s)
	}
	return out
}

func ceilHistory(ctx context.Context, def mergedDef, base *mergedDef, held string) error {
	ceiling := tools.PolicyOf(ctx).History.Scopes
	if base != nil {
		ceiling = scopeUnion(ceiling, historyScopes(ctx, base.HistoryScope))
	}
	return subsetCeiling("history_scope", historyScopes(ctx, def.HistoryScope), len(def.HistoryScope) == 0, held, ceiling)
}

// ---- channels ----

// isTeamLocalRef reports whether an ACL or skills entry names one of a team's
// own resources: "./" and ONE well-formed local name. Anything else spelled
// with "./" — "./*", "./a/b", "./../x", "./" — is not a name a team can
// declare, so it is judged like any other entry rather than waved through.
func isTeamLocalRef(entry string) bool {
	name, ok := teamgraph.LocalRef(strings.TrimSpace(entry))
	return ok && teamgraph.ValidateLocalName(name) == nil
}

func ceilChannels(ctx context.Context, def mergedDef, base *mergedDef, held string) error {
	pol := tools.PolicyOf(ctx).Channel
	var basePub, baseSub, baseListen []string
	if base != nil {
		basePub, baseSub, baseListen = base.Channels.Publish, base.Channels.Subscribe, base.Channels.Listen
	}
	for _, side := range []struct {
		name        string
		child, base []string
	}{
		{"publish", def.Channels.Publish, basePub},
		{"subscribe", def.Channels.Subscribe, baseSub},
		// No plane holds every listen (there is no AllListen), so a member
		// may set none and a run only what it may listen to itself.
		{"listen", def.Channels.Listen, baseListen},
	} {
		all, allow := pol.GrantsFor(side.name)
		if all {
			continue
		}
		ceiling := scopeUnion(allow, side.base)
		// channelAllowed is the Channel tool's own matcher. Fed an allowlist
		// entry as the name, it is also a sound coverage test: an entry is
		// either exact or a trailing "/*" prefix, so "team/x/*" passes against
		// "team/*" (every name it matches, "team/*" matches) and "team/*"
		// fails against "team/x".
		if v, bad := firstUncovered(side.child, func(c string) bool {
			return isTeamLocalRef(c) || channelAllowed(c, ceiling)
		}); bad {
			return refuseCapability("channels."+side.name, v, false, held, ceiling)
		}
	}
	return nil
}

// ---- interruption ----

// interruptionKinds is a kinds list with its default, as the Interruption tool
// reads it.
func interruptionKinds(kinds []string) []string {
	if len(kinds) == 0 {
		return []string{"question"}
	}
	return kinds
}

func ceilInterruption(ctx context.Context, def mergedDef, base *mergedDef, held string) error {
	if !def.Interruption.Enabled && len(def.Interruption.Kinds) == 0 {
		return nil
	}
	pol := tools.PolicyOf(ctx).Interruption.Load()
	var ceiling []string
	if pol.Enabled {
		ceiling = interruptionKinds(pol.Kinds)
	}
	if base != nil && (base.Interruption.Enabled || len(base.Interruption.Kinds) > 0) {
		ceiling = scopeUnion(ceiling, interruptionKinds(base.Interruption.Kinds))
	}
	if len(ceiling) == 0 {
		return fmt.Errorf("interruption: this agent may not raise interruptions itself, so it cannot grant that to a new agent. " +
			"Remove the interruption block, or ask an operator to author this agent")
	}
	return subsetCeiling("interruption.kinds", interruptionKinds(def.Interruption.Kinds), len(def.Interruption.Kinds) == 0, held, ceiling)
}

// ---- evaluation ----

// evaluationCovered reports whether the ceiling grants scope c. submit_any is
// the Evaluation tool's short-circuit for every submit, so it covers each
// narrower submit_* scope; every other scope needs itself.
func evaluationCovered(c string, ceiling []string) bool {
	return contains(ceiling, c) || (strings.HasPrefix(c, "submit_") && contains(ceiling, "submit_any"))
}

func ceilEvaluation(ctx context.Context, def mergedDef, base *mergedDef, held string) error {
	// Unset is submit_self, which reaches only the new agent's own run.
	if len(def.EvaluationScopes) == 0 {
		return nil
	}
	// The run's policy is already effective (submit_self when its definition
	// declared none).
	ceiling := tools.PolicyOf(ctx).Evaluation.Scopes
	if base != nil {
		ceiling = scopeUnion(ceiling, tools.EffectiveEvaluationScopes(base.EvaluationScopes))
	}
	eff := tools.EffectiveEvaluationScopes(def.EvaluationScopes)
	if v, bad := firstUncovered(eff, func(c string) bool { return evaluationCovered(c, ceiling) }); bad {
		return refuseCapability("evaluation_scopes", v, false, held, ceiling)
	}
	return nil
}

// ---- crypto ----

// ceilCrypto holds crypto_scopes to the author's own key scopes. There is no
// default to wave through — unset grants no key scope — so an unset or deny-all
// list is within every ceiling, and any scope named must be one the author's
// run holds (or the forked version already had).
func ceilCrypto(ctx context.Context, def mergedDef, base *mergedDef, held string) error {
	eff := tools.EffectiveCryptoScopes(def.CryptoScopes)
	if len(eff) == 0 {
		return nil
	}
	// The run's policy is already effective (and, for a sub-agent, already
	// narrowed by its parent's).
	ceiling := tools.PolicyOf(ctx).Crypto.Scopes
	if base != nil {
		ceiling = scopeUnion(ceiling, tools.EffectiveCryptoScopes(base.CryptoScopes))
	}
	return subsetCeiling("crypto_scopes", eff, false, held, ceiling)
}

// ---- restore ----

// ceilRestore holds restore_scopes to the author's own restore grant (RFC HW
// §3.3). No default, as for crypto: unset or deny-all is within every ceiling,
// and any scope named must be one the author's run holds (or the forked version
// already had). A team's own agents pass through here too (gateNewDef).
func ceilRestore(ctx context.Context, def mergedDef, base *mergedDef, held string) error {
	eff := tools.EffectiveRestoreScopes(def.RestoreScopes)
	if len(eff) == 0 {
		return nil
	}
	ceiling := tools.PolicyOf(ctx).Restore.Scopes
	if base != nil {
		ceiling = scopeUnion(ceiling, tools.EffectiveRestoreScopes(base.RestoreScopes))
	}
	return subsetCeiling("restore_scopes", eff, false, held, ceiling)
}

// ---- release ----

// ceilRelease holds release_scopes to the author's own release grant (RFC IB
// Q7), as ceilRestore holds restore_scopes: unset or deny-all is within every
// ceiling, and any scope named must be one the author's run holds (or the
// forked version already had). A team's own agents pass through here too.
func ceilRelease(ctx context.Context, def mergedDef, base *mergedDef, held string) error {
	eff := tools.EffectiveReleaseScopes(def.ReleaseScopes)
	if len(eff) == 0 {
		return nil
	}
	ceiling := tools.PolicyOf(ctx).Release.Scopes
	if base != nil {
		ceiling = scopeUnion(ceiling, tools.EffectiveReleaseScopes(base.ReleaseScopes))
	}
	return subsetCeiling("release_scopes", eff, false, held, ceiling)
}

// ---- git remote ----

// ceilGitRemote holds git_remote to the Git network operations the author's
// own run may perform (RFC FB). Unset and [] grant nothing, so like crypto
// there is no default to wave through: an empty list is within every
// ceiling, and each operation listed must be one the author's run may
// perform (already narrowed by its parent's, for a sub-agent) or the forked
// version already had. The ceiling is that union, as for crypto_scopes (RFC
// EW D7). An author that cannot fetch may list
// nothing; one that can fetch but not push may not list push.
func ceilGitRemote(ctx context.Context, def mergedDef, base *mergedDef, held string) error {
	if len(def.GitRemote) == 0 {
		return nil
	}
	ceiling := tools.PolicyOf(ctx).GitRemote.Ops()
	if base != nil {
		ceiling = scopeUnion(ceiling, tools.GitRemoteFor(base.GitRemote).Ops())
	}
	return subsetCeiling("git_remote", def.GitRemote, false, held, ceiling)
}

// ---- document sync ----

// ceilDocumentSync holds document_sync to the directions the author's own run
// may bind and sync in (RFC IC Q8), as ceilGitRemote holds git_remote: unset
// and [] are within every ceiling, and each direction listed must be one the
// author's run holds or the forked version already had.
func ceilDocumentSync(ctx context.Context, def mergedDef, base *mergedDef, held string) error {
	if len(def.DocumentSync) == 0 {
		return nil
	}
	ceiling := tools.PolicyOf(ctx).DocumentSync.Directions()
	if base != nil {
		ceiling = scopeUnion(ceiling, tools.DocumentSyncFor(base.DocumentSync).Directions())
	}
	return subsetCeiling("document_sync", def.DocumentSync, false, held, ceiling)
}

// ---- webhooks ----

// ceilWebhooks holds webhooks to the outbound webhooks the author's own run
// may call (RFC HX D7). Unset and [] grant nothing, so as for git_remote there
// is no default to wave through: an empty list is within every ceiling, and
// each name listed must be one the author's run holds (already narrowed by
// its parent's, for a sub-agent) or the forked version already had — the
// union rule of crypto_scopes and git_remote (RFC EW D7).
func ceilWebhooks(ctx context.Context, def mergedDef, base *mergedDef, held string) error {
	if len(def.Webhooks) == 0 {
		return nil
	}
	ceiling := tools.PolicyOf(ctx).Webhooks.Names
	if base != nil {
		ceiling = scopeUnion(ceiling, base.Webhooks)
	}
	return subsetCeiling("webhooks", def.Webhooks, false, held, ceiling)
}

// ---- workspace ----

// ceilWorkspace holds workspace to the author's own run's grant (RFC GW). A
// block that grants nothing is within every ceiling, except for its routes.
// Otherwise each operation, open, share and route must be held by the
// author's run (already narrowed by its parent, for a sub-agent) or by the
// forked version, and the engine requirement may be no weaker than the
// weakest of theirs. The ceiling is that union, as for git_remote; a side
// that grants nothing adds nothing to it, so a forked version without the
// grant cannot loosen the author's engine requirement or lend its routes.
//
// Routes are held even on a block that grants nothing: stored, they would
// otherwise be kept by a later fork that adds ops, judged against a union
// with this version, by an author that never held them.
func ceilWorkspace(ctx context.Context, def mergedDef, base *mergedDef, held string) error {
	if def.Workspace == nil {
		return nil
	}
	ceiling := tools.PolicyOf(ctx).Workspace
	if base != nil {
		ceiling = unionWorkspace(ceiling, tools.WorkspaceFor(base.Workspace))
	}
	if err := subsetCeiling("workspace.egress", def.Workspace.Egress, false, held, ceiling.Egress); err != nil {
		return err
	}
	if err := subsetCeiling("workspace.feed_tools", def.Workspace.FeedTools, false, held, ceiling.FeedTools); err != nil {
		return err
	}
	// The app grant is held before the Grants() return below: a block
	// granting no workspace may still carry one, and a member (ceilinged by
	// a workspace grant of nothing) must not store it.
	if err := ceilApp(def.Workspace.App, ceiling.App, held); err != nil {
		return err
	}
	// surface_join grants something with no workspace of its own (RFC IH
	// §6.10), so it is held to the author's before the block's other keys,
	// which a block granting no workspace leaves inert.
	if def.Workspace != nil && def.Workspace.SurfaceJoin && !ceiling.SurfaceJoin {
		return fmt.Errorf("workspace.surface_join: true is not within %s workspace grant, which may not act on FluidUI surfaces other runs opened. "+
			"A new agent can only be granted authority its author holds: remove it, or ask an operator to author this agent", held)
	}
	if !def.Workspace.Grants() {
		return nil
	}
	if err := subsetCeiling("workspace.ops", def.Workspace.Ops, false, held, ceiling.Ops()); err != nil {
		return err
	}
	if def.Workspace.Open && !ceiling.Open {
		return fmt.Errorf("workspace.open: true is not within %s workspace grant, which may not open workspaces. "+
			"A new agent can only be granted authority its author holds: remove it, or ask an operator to author this agent", held)
	}
	if def.Workspace.Share && !ceiling.Share {
		return fmt.Errorf("workspace.share: true is not within %s workspace grant, which may not share workspaces. "+
			"A new agent can only be granted authority its author holds: remove it, or ask an operator to author this agent", held)
	}
	if def.Workspace.Expose && !ceiling.Expose {
		return fmt.Errorf("workspace.expose: true is not within %s workspace grant, which may not expose workspace ports. "+
			"A new agent can only be granted authority its author holds: remove it, or ask an operator to author this agent", held)
	}
	if def.Workspace.Durable && !ceiling.Durable {
		return fmt.Errorf("workspace.durable: true is not within %s workspace grant, which may not open durable workspaces. "+
			"A new agent can only be granted authority its author holds: remove it, or ask an operator to author this agent", held)
	}
	if def.Workspace.Connect && !ceiling.Connect {
		return fmt.Errorf("workspace.connect: true is not within %s workspace grant, which may not connect to workspace ports. "+
			"A new agent can only be granted authority its author holds: remove it, or ask an operator to author this agent", held)
	}
	if def.Workspace.Templates && !ceiling.Templates {
		return fmt.Errorf("workspace.templates: true is not within %s workspace grant, which may not save or delete templates. "+
			"A new agent can only be granted authority its author holds: remove it, or ask an operator to author this agent", held)
	}
	if def.Workspace.Roots && !ceiling.Roots {
		return fmt.Errorf("workspace.roots: true is not within %s workspace grant, which may not open a user's own folder (a root). "+
			"A new agent can only be granted authority its author holds: remove it, or ask an operator to author this agent", held)
	}
	if def.Workspace.Link && !ceiling.Link {
		return fmt.Errorf("workspace.link: true is not within %s workspace grant, which may not declare workspace channels. "+
			"A new agent can only be granted authority its author holds: remove it, or ask an operator to author this agent", held)
	}
	if def.Workspace.Surface && !ceiling.Surface {
		return fmt.Errorf("workspace.surface: true is not within %s workspace grant, which may not open FluidUI surfaces. "+
			"A new agent can only be granted authority its author holds: remove it, or ask an operator to author this agent", held)
	}
	if def.Workspace.SurfaceShare && !ceiling.SurfaceShare {
		return fmt.Errorf("workspace.surface_share: true is not within %s workspace grant, which may not share FluidUI surfaces with other people. "+
			"A new agent can only be granted authority its author holds: remove it, or ask an operator to author this agent", held)
	}
	if def.Workspace.SurfacePersist && !ceiling.SurfacePersist {
		return fmt.Errorf("workspace.surface_persist: true is not within %s workspace grant, which may not keep FluidUI surfaces past their runs. "+
			"A new agent can only be granted authority its author holds: remove it, or ask an operator to author this agent", held)
	}
	if !ceiling.Grants() || !ceiling.AcceptsEngineRequirement(def.Workspace.Engine) {
		return fmt.Errorf("workspace.engine: %q accepts a less isolating engine than %s workspace.engine %q. "+
			"A new agent can only be granted authority its author holds: require that engine or a stricter one, or ask an operator to author this agent",
			def.Workspace.Engine, held, ceiling.Engine)
	}
	return nil
}

// unionWorkspace is the wider of two grants, for a ceiling: the operations,
// open, share, templates, routes and feed tools either holds, and the weaker engine requirement — of
// the sides that grant anything, since a side granting nothing names no
// requirement. Toolchains are left out: they only narrow where a workspace
// goes and isolate nothing (RFC HH §4), so ceilWorkspace does not hold them
// and a spawned child is held to its parent's anyway (NarrowWorkspace).
func unionWorkspace(a, b tools.WorkspacePolicyValue) tools.WorkspacePolicyValue {
	switch {
	case !a.Grants():
		// surface_join needs no workspace (RFC IH §6.10): a side granting
		// nothing else may still hold it.
		b.SurfaceJoin = b.SurfaceJoin || a.SurfaceJoin
		return b
	case !b.Grants():
		a.SurfaceJoin = a.SurfaceJoin || b.SurfaceJoin
		return a
	}
	out := tools.WorkspacePolicyValue{
		Read: a.Read || b.Read, Write: a.Write || b.Write, Exec: a.Exec || b.Exec,
		Open: a.Open || b.Open, Share: a.Share || b.Share, Expose: a.Expose || b.Expose, Connect: a.Connect || b.Connect, Durable: a.Durable || b.Durable, Templates: a.Templates || b.Templates, Roots: a.Roots || b.Roots, Link: a.Link || b.Link, Surface: a.Surface || b.Surface, SurfaceShare: a.SurfaceShare || b.SurfaceShare, SurfacePersist: a.SurfacePersist || b.SurfacePersist, SurfaceJoin: a.SurfaceJoin || b.SurfaceJoin, Engine: b.Engine,
		Egress: slices.Clone(a.Egress),
	}
	for _, r := range b.Egress {
		if !slices.Contains(out.Egress, r) {
			out.Egress = append(out.Egress, r)
		}
	}
	out.FeedTools = slices.Clone(a.FeedTools)
	for _, t := range b.FeedTools {
		if !slices.Contains(out.FeedTools, t) {
			out.FeedTools = append(out.FeedTools, t)
		}
	}
	if a.AcceptsEngineRequirement(b.Engine) {
		out.Engine = a.Engine
	}
	out.App = unionApp(a.App, b.App)
	return out
}

// ceilApp holds an authored workspace.app grant within the author's own
// (RFC IO §5): each tool and exact name, each scope, a rate and a budget no
// larger. An author with no app grant may give none.
func ceilApp(def, ceiling *config.AgentWorkspaceApp, held string) error {
	if def == nil {
		return nil
	}
	refuse := func(what string, args ...any) error {
		return fmt.Errorf("workspace.app: "+what+" is not within %s workspace grant. "+
			"A new agent can only be granted authority its author holds: remove it, or ask an operator to author this agent", append(args, held)...)
	}
	if ceiling == nil {
		return refuse("an app grant (programs in its workspaces calling loomcycle)")
	}
	for _, tool := range slices.Sorted(maps.Keys(def.Tools)) {
		for _, name := range def.Tools[tool] {
			if !slices.Contains(ceiling.Tools[tool], name) {
				return refuse("tools.%s %q", tool, name)
			}
		}
	}
	for _, s := range def.Scopes {
		if !slices.Contains(ceiling.Scopes, s) {
			return refuse("scope %q", s)
		}
	}
	if def.Rate() > ceiling.Rate() {
		return refuse("rate_per_s %d (unset is %d)", def.Rate(), config.DefaultAppRatePerS)
	}
	if def.Shared && !ceiling.Shared {
		return refuse("workspace.app.shared (programs called while a surface is shared with other people)")
	}
	if b := def.ModelBudget; b != nil {
		c := ceiling.ModelBudget
		if c == nil || b.Tokens > c.Tokens {
			return refuse("model_budget.tokens %d", b.Tokens)
		}
		// 0 is no dollar cap, so under a capped author it is the wider.
		if c.USD > 0 && (b.USD == 0 || b.USD > c.USD) {
			return refuse("model_budget.usd %v (0 is no cap)", b.USD)
		}
	}
	return nil
}

// unionApp is the wider of two app grants, for a ceiling: the names and
// scopes either lists, the higher rate and the larger budget.
func unionApp(a, b *config.AgentWorkspaceApp) *config.AgentWorkspaceApp {
	switch {
	case a == nil:
		return b.Clone()
	case b == nil:
		return a.Clone()
	}
	out := a.Clone()
	for tool, names := range b.Tools {
		for _, n := range names {
			if !slices.Contains(out.Tools[tool], n) {
				out.Tools[tool] = append(out.Tools[tool], n)
			}
		}
	}
	for _, s := range b.Scopes {
		if !slices.Contains(out.Scopes, s) {
			out.Scopes = append(out.Scopes, s)
		}
	}
	out.RatePerS = max(a.Rate(), b.Rate())
	out.Shared = a.Shared || b.Shared
	switch {
	case out.ModelBudget == nil:
		out.ModelBudget = b.Clone().ModelBudget
	case b.ModelBudget != nil:
		out.ModelBudget.Tokens = max(out.ModelBudget.Tokens, b.ModelBudget.Tokens)
		if out.ModelBudget.USD != 0 && (b.ModelBudget.USD == 0 || b.ModelBudget.USD > out.ModelBudget.USD) {
			out.ModelBudget.USD = b.ModelBudget.USD
		}
	}
	return out
}

// ---- statement methods ----

// ceilStatementMethods holds statement_methods for a definition authored from
// inside a run. A new one may list only methods the author's own run may
// stamp; a fork only methods the version it forks already held — narrowing a
// lineage, never widening it, even with methods the author itself holds,
// because the grant is what lets a body's writes skip review (auto-assert)
// and the lineage's operator chose which bodies get it. Unset and [] grant
// nothing, so there is no default to wave through.
func ceilStatementMethods(ctx context.Context, def mergedDef, base *mergedDef) error {
	if len(def.StatementMethods) == 0 {
		return nil
	}
	ceiling, held := tools.PolicyOf(ctx).StatementMethods, "this agent's own"
	if base != nil {
		ceiling, held = base.StatementMethods, "the forked version's"
	}
	return subsetCeiling("statement_methods", def.StatementMethods, false, held, ceiling)
}

// ---- skills ----

// skillEntry splits a `skills:` entry into its sign and pattern, the syntax
// skillmatch reads. ok is false for an empty entry.
func skillEntry(entry string) (neg bool, pat string, ok bool) {
	entry = strings.TrimSpace(entry)
	switch {
	case entry == "":
		return false, "", false
	case entry[0] == '-':
		neg, pat = true, entry[1:]
	case entry[0] == '+':
		pat = entry[1:]
	default:
		pat = entry
	}
	return neg, pat, pat != ""
}

func skillMatchAll(pat string) bool { return pat == "*" || pat == "**" }

// skillPatternCovered reports whether every skill name the positive pattern p
// matches, q matches too. It is deliberately conservative — it may refuse a
// narrowing a cleverer test would prove, never pass a widening: q matches
// everything; or they are the same pattern; or p names one skill and q (by the
// skill matcher itself) matches it; or q is "X/**" and p sits under "X/".
func skillPatternCovered(p, q string) bool {
	switch {
	case skillMatchAll(q), p == q:
		return true
	case !strings.ContainsAny(p, "*?["):
		return skillmatch.Allowed([]string{q}, p)
	case strings.HasSuffix(q, "/**"):
		return strings.HasPrefix(p, strings.TrimSuffix(q, "**"))
	}
	return false
}

// skillsWithin reports whether every skill the allowlist child permits, the
// allowlist ceiling permits too (skillmatch semantics: a negative always wins;
// with any positive the list is a whitelist; empty allows all).
func skillsWithin(child, ceiling []string) bool {
	if len(ceiling) == 0 || skillmatch.DeniesAll(child) {
		return true
	}
	if skillmatch.DeniesAll(ceiling) {
		return false
	}
	var childNeg, childPos []string
	for _, e := range child {
		if neg, pat, ok := skillEntry(e); ok {
			if neg {
				childNeg = append(childNeg, pat)
			} else {
				childPos = append(childPos, pat)
			}
		}
	}
	// A whitelist of only the team's own skills permits no skill outside the
	// team, whatever the ceiling denies.
	onlyLocal := len(childPos) > 0
	for _, p := range childPos {
		if !isTeamLocalRef(p) {
			onlyLocal = false
		}
	}
	if onlyLocal {
		return true
	}
	var ceilPos []string
	for _, e := range ceiling {
		neg, pat, ok := skillEntry(e)
		if !ok {
			continue
		}
		// Every skill the ceiling denies, the child must deny too.
		if neg && !contains(childNeg, pat) {
			return false
		}
		if !neg {
			ceilPos = append(ceilPos, pat)
		}
	}
	if len(ceilPos) == 0 {
		return true // the ceiling only denies, and the child denies all of it
	}
	for _, q := range ceilPos {
		if skillMatchAll(q) {
			return true
		}
	}
	// A whitelist ceiling needs a whitelist child, each entry within it.
	if len(childPos) == 0 {
		return false
	}
	for _, p := range childPos {
		// A team's own skill ("./<name>") is judged as a new skill of its own,
		// under this same allowlist, when the team is authored; it names no
		// skill outside the team.
		if isTeamLocalRef(p) {
			continue
		}
		covered := false
		for _, q := range ceilPos {
			if skillPatternCovered(p, q) {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

func ceilSkills(ctx context.Context, def mergedDef, base *mergedDef, held string) error {
	author := tools.PolicyOf(ctx).Skill.Effective()
	if skillsWithin(def.Skills, author) || (base != nil && skillsWithin(def.Skills, base.Skills)) {
		return nil
	}
	if len(def.Skills) == 0 {
		return fmt.Errorf("skills: left unset, the new agent would be allowed every skill, which is not within %s skills %s. "+
			"A new agent can only be granted authority its author holds: set skills explicitly to patterns within that list, "+
			"or ask an operator to author this agent", held, listOrNone(author))
	}
	return fmt.Errorf("skills: %v allows skills that %s skills %s does not. "+
		"A new agent can only be granted authority its author holds: keep every deny entry of that list and narrow the "+
		"allow entries to patterns within it, or ask an operator to author this agent", def.Skills, held, listOrNone(author))
}

// ---- the *_def_scopes grants ----

// defScopeCovered reports whether a def-authoring grant c, held by a new agent
// named childName, is within the grants ceiling held by an author named
// ceilingSelf. The vocabulary is the def families' own: "any", "self" and
// "named:<pattern>" ("descendants" is refused at write and grants nothing).
// "self" is relative to who holds it, so both sides are read as the name they
// stand for. A value outside the vocabulary is covered only by
// the same value: it grants nothing today, and a future one must not pass
// because nothing here knew it.
func defScopeCovered(c, childName string, ceiling []string, ceilingSelf string) bool {
	grantsAll := contains(ceiling, "any")
	p, isNamed := strings.CutPrefix(c, "named:")
	if c == "self" && childName != "" {
		p, isNamed = childName, true
	}
	switch {
	case c == "any":
		return grantsAll
	case !isNamed:
		return contains(ceiling, c)
	case grantsAll:
		return true
	}
	for _, q := range ceiling {
		qp, ok := strings.CutPrefix(q, "named:")
		if q == "self" && ceilingSelf != "" {
			qp, ok = ceilingSelf, true
		}
		if !ok {
			continue
		}
		switch {
		case qp == p:
			return true
		case !strings.Contains(p, "*"):
			if matchNamedScope(qp, p) {
				return true
			}
		case strings.HasSuffix(qp, "/**"):
			if strings.HasPrefix(p, strings.TrimSuffix(qp, "**")) {
				return true
			}
		}
	}
	return false
}

func ceilDefScopes(ctx context.Context, name string, def mergedDef, base *mergedDef, held string) error {
	ad, sd := tools.PolicyOf(ctx).AgentDef, tools.ScheduleDefPolicy(ctx)
	sc, aa := tools.A2AServerCardDefPolicy(ctx), tools.A2AAgentDefPolicy(ctx)
	var b mergedDef
	if base != nil {
		b = *base
	}
	for _, g := range []struct {
		field                string
		child, ceil, baseVal []string
		selfName             string
	}{
		{field: "agent_def_scopes", child: def.AgentDefScopes, ceil: ad.Scopes, selfName: ad.SelfName, baseVal: b.AgentDefScopes},
		{field: "schedule_def_scopes", child: def.ScheduleDefScopes, ceil: sd.Scopes, selfName: sd.SelfName, baseVal: b.ScheduleDefScopes},
		{field: "a2a_server_card_def_scopes", child: def.A2AServerCardDefScopes, ceil: sc.Scopes, selfName: sc.SelfName, baseVal: b.A2AServerCardDefScopes},
		{field: "a2a_agent_def_scopes", child: def.A2AAgentDefScopes, ceil: aa.Scopes, selfName: aa.SelfName, baseVal: b.A2AAgentDefScopes},
		// Volume grants have no "self": a volume has no agent identity.
		{field: "volume_def_scopes", child: def.VolumeDefScopes, ceil: tools.PolicyOf(ctx).VolumeDef.Scopes, baseVal: b.VolumeDefScopes},
		// Nor a design grant (RFC HM A4 §A4.9): a design is not an agent.
		{field: "design_def_scopes", child: def.DesignDefScopes, ceil: tools.PolicyOf(ctx).DesignDef.Scopes, baseVal: b.DesignDefScopes},
	} {
		childName := name
		if g.field == "volume_def_scopes" || g.field == "design_def_scopes" {
			childName = ""
		}
		v, bad := firstUncovered(g.child, func(c string) bool {
			// The forked version's own grants were held by that same name, so
			// its "self" means the same agent.
			return defScopeCovered(c, childName, g.ceil, g.selfName) ||
				defScopeCovered(c, childName, g.baseVal, childName)
		})
		if bad {
			return refuseCapability(g.field, v, false, held, scopeUnion(g.ceil, g.baseVal))
		}
	}
	return nil
}

// forkChangesCode reports whether a fork changes the code that runs: any
// byte change of code_body, whatever the provider (fail closed: a body the
// route does not run today may run under a later one), or a switch into or
// out of code-js (out of it, the author's prompt runs where the code did).
// Code-js is decided on the provider the run resolves, not the raw field. A
// model agent's rewritten prompt is not judged here: keeping the lineage's
// grants is the documented fork contract.
func (a *AgentDef) forkChangesCode(ctx context.Context, def, base mergedDef) bool {
	if def.Code != base.Code {
		return true
	}
	cfg := a.Cfg
	if a.TenantConfig != nil {
		var err error
		if cfg, err = a.TenantConfig(ctx, tools.RunIdentity(ctx).TenantID); err != nil {
			return true // which provider either runs on is unknown
		}
	}
	if a.routeChangesCode(cfg, def, base) {
		return true
	}
	// A run may be started on another tier than the definition's own.
	for t := range namedTiers(cfg, def, base) {
		d, b := def, base
		d.Tier, d.Provider, d.Model = t, "", ""
		b.Tier, b.Provider, b.Model = t, "", ""
		if a.routeChangesCode(cfg, d, b) {
			return true
		}
	}
	return false
}

// namedTiers is every tier c or one of defs has a list for.
func namedTiers(c *config.Config, defs ...mergedDef) map[string]bool {
	tiers := map[string]bool{}
	for _, d := range defs {
		for t := range d.Models {
			tiers[t] = true
		}
	}
	if c == nil {
		return tiers
	}
	for t := range c.Tiers {
		tiers[t] = true
	}
	for _, ut := range c.UserTiers {
		for t := range ut.Tiers {
			tiers[t] = true
		}
	}
	return tiers
}

// routeChangesCode reports whether the route of def and that of base differ in
// what can run on them: a code body, a model or either. Where either may, which
// one does is the same only if everything that chooses it is.
func (a *AgentDef) routeChangesCode(c *config.Config, def, base mergedDef) bool {
	code, model := a.codeRoutes(c, def)
	baseCode, baseModel := a.codeRoutes(c, base)
	if code != baseCode || model != baseModel {
		return true
	}
	return code && model && (def.Tier != base.Tier || !reflect.DeepEqual(def.Models[def.Tier], base.Models[base.Tier]) ||
		!slices.Equal(def.Providers, base.Providers) || !reflect.DeepEqual(def.Routing, base.Routing))
}

// codeRoutes reports whether a run of d can execute a code body, and whether it
// can run on a model. A definition routed by its tier can reach every candidate
// of the list it uses that is on one of its providers, so both may be true.
func (a *AgentDef) codeRoutes(c *config.Config, d mergedDef) (code, model bool) {
	if c == nil || d.Tier == "" || d.Provider != "" || d.Model != "" {
		code = a.isCodeJS(resolvedProvider(c, d))
		return code, !code
	}
	list := d.Models[d.Tier]
	if len(list) == 0 {
		list = slices.Clone(c.Tiers[d.Tier])
		for _, ut := range c.UserTiers {
			list = append(list, ut.Tiers[d.Tier]...)
		}
	}
	for _, cand := range list {
		provider, _, _ := config.ExpandModelAlias(c.Models, cand.Provider, cand.Model)
		switch {
		case len(d.Providers) > 0 && !slices.Contains(d.Providers, provider):
		case a.isCodeJS(provider):
			code = true
		default:
			model = true
		}
	}
	// A tier with nothing to run executes no code.
	return code, model || !code
}

// resolvedProvider is the provider a run of d resolves to, the way
// config.ResolveAgentDefModel resolves it: the def's own, else the one its
// `models:` alias names, else the defaults.
func resolvedProvider(c *config.Config, d mergedDef) string {
	if c == nil {
		return d.Provider
	}
	provider, _, _ := config.ExpandModelAlias(c.Models, d.Provider, d.Model)
	if provider == "" {
		provider = c.Defaults.Provider
	}
	return provider
}

// isCodeJS reports whether provider executes a code body: the code-js
// provider itself, or a configured provider served by its driver.
func (a *AgentDef) isCodeJS(provider string) bool {
	if provider == config.CodeJSProvider {
		return true
	}
	if a.Cfg == nil || provider == "" {
		return false
	}
	p, ok := a.Cfg.Providers[provider]
	return ok && p.Driver == config.CodeJSProvider
}

// forkerToolsCeiling holds a fork that changes the code to the forker's own
// tools, as create holds a new agent; the lineage root no longer bounds it.
// Inside a run only: the operator plane is not narrowed, and a member's call
// is held to its own tools by checkCapabilityCeiling (memberToolsCeiling).
func forkerToolsCeiling(ctx context.Context, def mergedDef) error {
	if tools.IsOffRunPlane(ctx) || len(def.Tools) == 0 {
		return nil
	}
	callerTools := tools.PolicyOf(ctx).Tools
	if callerTools == nil {
		return fmt.Errorf("caller's effective tools not on ctx (runtime misconfiguration); refuse rather than risk silent widening")
	}
	if err := assertToolsSubset(toolGrants(def.Tools), callerTools); err != nil {
		return fmt.Errorf("%w; a fork that changes the code is held to this agent's own tools — narrow tools, or ask an operator to author this agent", err)
	}
	return nil
}

// decodeBase reads the stored definition a fork is made from. A definition
// that does not decode contributes nothing, which can only refuse more.
func decodeBase(raw json.RawMessage) *mergedDef {
	var d mergedDef
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &d)
	}
	return &d
}

// descendantsRefusal is a def-scope check's refusal when the caller's grant
// names "descendants" and nothing else in it authorised the name. The value
// never walked the lineage it promised and granted every name, as "any" does;
// it is refused at load and at write, and a definition stored before that is
// denied by it rather than widened. Logged, so an operator learns which gate
// a stored definition lost.
func descendantsRefusal(tool, field string, scopes []string) error {
	if !contains(scopes, "descendants") {
		return nil
	}
	slog.Warn("defscope: a stored grant names descendants, which authorises nothing", "tool", tool, "field", field)
	return fmt.Errorf("%s tool: %s: %s", tool, field, config.DescendantsUnsupported)
}

// refuseDescendantsGrant refuses an AgentDef create or fork overlay granting
// "descendants" in any *_def_scopes gate.
func refuseDescendantsGrant(ov mergedDef) error {
	for _, g := range []struct {
		field  string
		scopes []string
	}{
		{"agent_def_scopes", ov.AgentDefScopes},
		{"schedule_def_scopes", ov.ScheduleDefScopes},
		{"a2a_server_card_def_scopes", ov.A2AServerCardDefScopes},
		{"a2a_agent_def_scopes", ov.A2AAgentDefScopes},
	} {
		if contains(g.scopes, "descendants") {
			return fmt.Errorf("AgentDef tool: %s: %s", g.field, config.DescendantsUnsupported)
		}
	}
	return nil
}

// ceilSpawn holds `spawn:` for a definition authored from inside a run (RFC HV
// §4 as ruled on 2026-12-11). An author whose own run is unbounded (its
// definition sets no spawn) may write any list, or none, and a fork keeps the
// lineage's. An author bound by a list may produce only a definition whose
// list is within its own, create and fork alike, and may not leave the field
// unset: unset is unbounded.
//
// base is deliberately not a second ceiling here, unlike the other grants: a
// fork that keeps a base list wider than its author's, even one that only
// rewrites the prompt, would let a bounded author steer an agent that reaches
// more than it may. Such a fork is refused, never narrowed behind the author's
// back; the author sends a spawn list within its own.
func ceilSpawn(ctx context.Context, def mergedDef, base *mergedDef, held string) error {
	author := tools.PolicyOf(ctx).Spawn
	if spawnWithin(def.Spawn, author) {
		return nil
	}
	own := listOrNone([]string(*author))
	if base != nil {
		got := "unset (any agent)"
		if def.Spawn != nil {
			got = fmt.Sprintf("%v", []string(*def.Spawn))
		}
		return fmt.Errorf("spawn: this fork would hold %s, which is not within this agent's own spawn %s. "+
			"An agent bound by a spawn list may fork only to a list within it, whatever the forked version holds: "+
			"send spawn explicitly with entries within that list ([] for none), or ask an operator to fork this agent", got, own)
	}
	if def.Spawn == nil {
		return fmt.Errorf("spawn: left unset, the new agent could start any agent, which is not within %s spawn %s. "+
			"A new agent can only be granted authority its author holds: set spawn explicitly to entries within that list "+
			"([] for none), or ask an operator to author this agent", held, own)
	}
	return fmt.Errorf("spawn: %v allows agents that %s spawn %s does not. "+
		"A new agent can only be granted authority its author holds: keep every deny entry of that list and narrow the "+
		"allow entries to names or patterns within it, or ask an operator to author this agent", []string(*def.Spawn), held, own)
}

// spawnWithin reports whether every agent the spawn list child allows, the
// list ceiling allows too. nil is unbounded on either side. Unlike skills:, a
// list with no allow entry allows nothing (config.SpawnAllows).
func spawnWithin(child, ceiling *config.SpawnList) bool {
	if ceiling == nil {
		return true
	}
	if child == nil {
		return false
	}
	var childNeg, childPos []string
	for _, e := range *child {
		if neg, pat, ok := skillEntry(e); ok {
			if neg {
				childNeg = append(childNeg, pat)
			} else {
				childPos = append(childPos, pat)
			}
		}
	}
	if len(childPos) == 0 {
		return true // allows nothing
	}
	var ceilPos []string
	for _, e := range *ceiling {
		neg, pat, ok := skillEntry(e)
		if !ok {
			continue
		}
		// Every agent the ceiling denies, the child must deny too.
		if neg && !contains(childNeg, pat) {
			return false
		}
		if !neg {
			ceilPos = append(ceilPos, pat)
		}
	}
	for _, p := range childPos {
		covered := false
		for _, q := range ceilPos {
			if skillPatternCovered(p, q) {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}
