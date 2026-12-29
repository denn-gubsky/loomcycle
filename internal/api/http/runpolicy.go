package http

import (
	"context"
	"slices"
	"sync"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// runPolicySource is what an entry point resolved for a run beyond its
// definition — the inputs that differ between a fresh run, a resumed one and
// a spawned child's own grant. Everything else in the run's policy is read off
// the definition by agentRunPolicy.
type runPolicySource struct {
	// Tools is the run's tool set after every narrowing (definition, caller,
	// hosts).
	Tools []tools.Tool
	// Hosts is the caller's host narrowing the run was started (or resumed)
	// with.
	Hosts tools.HostPolicyValue
	// Volumes is the run's resolved volume confinement.
	Volumes tools.VolumePolicyValue
	// EphemeralReadOnly is a read-only setting the run carries in from
	// outside its definition (a resumed run's record). The definition's own
	// `ephemeral_volumes: ro` is added by agentRunPolicy.
	EphemeralReadOnly bool
	// CoreBlocks is the run's effective core-block set (its own + inherited),
	// as applyMemoryInjection resolved it.
	CoreBlocks []config.CoreBlock
	// Crypto is the run's key-scope grant.
	Crypto tools.CryptoPolicyValue
	// Restore is the run's restore grant (RFC HW).
	Restore tools.RestorePolicyValue
	// Release is the run's document release grant (RFC IB).
	Release tools.ReleasePolicyValue
	// DocumentSync is the run's Document sync grant (RFC IC).
	DocumentSync tools.DocumentSyncPolicyValue
	// GitRemote, when set, is the run's Git network grant from outside its
	// definition (a resumed sub-run's, narrowed again against its recorded
	// parent). nil: its definition's git_remote (RFC FB).
	GitRemote *tools.GitRemotePolicyValue
	// Workspace, when set, is the run's workspace grant from outside its
	// definition (a resumed sub-run's, narrowed again against its recorded
	// parent). nil: its definition's workspace (RFC GW).
	Workspace *tools.WorkspacePolicyValue
	// Webhooks, when set, is the run's outbound webhook grant from outside its
	// definition (a resumed sub-run's, narrowed again against its recorded
	// parent). nil: its definition's webhooks (RFC HX).
	Webhooks *tools.WebhookGrant
	// Compaction and Context are the run's resolved compaction and
	// layered-context settings.
	Compaction *config.Compaction
	Context    *config.Context
	// PromptCache is the run's resolved prompt_cache block (RFC IL).
	PromptCache *config.PromptCache
	// FanoutCap is the run's own parallel_spawn width (0 = its definition's,
	// by name, at spawn time).
	FanoutCap int
	// Overrides is the override record the run offers its children.
	Overrides tools.RunOverridesValue
	// ACL is the originating principal's compiled set (RFC EY): a
	// top-level run's caller, a sub-agent's parent policy. nil: none.
	ACL *authz.Effective
	// ACLRemovedTools names what the ACL removed from the definition's tool
	// grant at this entry point, for Context op=self.
	ACLRemovedTools []string
	// Interruption is the run's own interruption block (its record's), which
	// narrows the definition's.
	Interruption *config.AgentInterruptionACL
	// ToolModes is read modes beyond the definition's own (RFC GL): a resumed
	// sub-run's parent modes (resumedToolModes). Added to the definition's,
	// never in place of them, so a caller that leaves it unset loses no
	// narrowing the definition holds.
	ToolModes map[string]string
}

// agentRunPolicy builds a run's whole policy from its resolved definition and
// what its entry point resolved beyond it. It is the one constructor every run
// entry point uses — RunOnce, resumePausedRun, and a spawned child's own grant
// in prepareSubRunValues — so a grant read off the definition is read the same
// way everywhere.
//
// ctx must already carry the run's identity and principal: the memory, SQL and
// history defaults resolve from the user id, the tenant and isolation, and the
// channel set from the tenant and team scope.
//
// The returned runInterruption is the run's live interruption policy, which an
// operator turn re-derives after a retune (adoptRunInterruption); its holder is
// the policy's Interruption.
func (s *Server) agentRunPolicy(ctx context.Context, def config.AgentDef, name string, src runPolicySource) (tools.RunPolicy, *runInterruption) {
	adPolicy, evPolicy := s.substratePoliciesForAgent(def, name)
	live := &runInterruption{holder: tools.NewInterruptionPolicyHolder(s.interruptionPolicyForRun(def, src.Interruption))}
	// RFC EY §3.7: the definition's grants, intersected with the originating
	// principal's ACL. Each keyspace, the volumes and the skills are narrowed
	// here, after the definition's own defaults resolved; the tool set was
	// narrowed by the entry point that built src.Tools.
	acl := src.ACL
	memScopes := tools.NarrowScopesByACL(ctx, acl, "memory", tools.EffectiveMemoryScopes(ctx, def.MemoryScopes))
	sqlScopes := tools.NarrowScopesByACL(ctx, acl, "sqlmem", tools.EffectiveSqlScopes(ctx, def.SqlScopes))
	return tools.RunPolicy{
		Tools: toolNames(src.Tools),
		// Raw globs for the Skill subset check, with the resolution-time default
		// tools filterTools adds, so a skill needing Calc does not widen.
		ToolPatterns:      config.EffectiveTools(def.Tools),
		ToolModes:         tools.NarrowToolModes(src.ToolModes, def.ToolModes),
		Hosts:             src.Hosts,
		Volumes:           tools.NarrowVolumesByACL(ctx, acl, src.Volumes),
		EphemeralWritable: !src.EphemeralReadOnly && def.EphemeralVolumes != config.EphemeralVolumesReadOnly,
		VolumeDef:         s.volumeDefPolicyForAgent(def),
		DesignDef:         s.designDefPolicyForAgent(def),
		Memory: tools.MemoryPolicyValue{
			AllowedScopes:      memScopes,
			ReadOnlyScopes:     tools.ReadOnlyScopesByACL(ctx, acl, "memory", memScopes),
			QuotaBytes:         def.MemoryQuotaBytes,
			Backend:            def.MemoryBackend,
			Consolidation:      def.MemoryConsolidation,
			RecallIncludeTurns: def.RecallIncludeTurns,
			RecallAttachTraces: def.RecallAttachTraces,
			Rerank:             def.MemoryRerank,
			Units:              def.MemoryUnits,
		},
		// RFC AA: the agent's SQL Memory ACL. Empty sql_scopes → default-deny.
		SqlMem: tools.SqlMemPolicyValue{
			AllowedScopes:      sqlScopes,
			ReadOnlyScopes:     tools.ReadOnlyScopesByACL(ctx, acl, "sqlmem", sqlScopes),
			DefineDeniedScopes: s.runDefineDeniedScopes(ctx, acl, sqlScopes),
			QuotaBytes:         def.SqlQuotaBytes,
		},
		// RFC BL P1: read by the Memory tool to enforce read_only/limit_bytes,
		// and the parent blocks an inherit_core_blocks child picks up.
		CoreBlocks:       tools.CoreBlocksPolicyValue{Blocks: src.CoreBlocks},
		Decision:         def.Decision,
		Media:            def.Media,
		Transcription:    def.Transcription,
		History:          narrowHistoryByACL(ctx, acl, s.historyPolicyForAgent(ctx, def)),
		Channel:          s.channelPolicyForAgent(ctx, def),
		Interruption:     live.holder,
		AgentDef:         adPolicy,
		Skill:            tools.NarrowSkillsByACL(ctx, acl, s.skillPolicyForAgent(def)),
		Evaluation:       evPolicy,
		Crypto:           src.Crypto,
		Restore:          src.Restore,
		Release:          src.Release,
		DocumentSync:     src.DocumentSync,
		GitRemote:        gitRemoteOf(def, src.GitRemote),
		Workspace:        workspaceOf(def, src.Workspace),
		Webhooks:         webhooksOf(def, src.Webhooks),
		StatementMethods: statementMethodsOf(def),
		Spawn:            config.CloneSpawn(def.Spawn),
		OperatorAuthored: def.OperatorAuthored,
		ACL:              acl,
		ACLRemovedTools:  src.ACLRemovedTools,
		Removed:          removedNames(def),
		LiveACL:          s.liveACLFor(acl),
		FanoutCap:        max(src.FanoutCap, 0),
		Overrides:        overridesOffer(src.Overrides),
		// A setting with no field set is no setting: nil, as the per-value
		// setters left it, so what a child inherits and what op=self reports
		// do not depend on whether a caller sent an empty object.
		Compaction:  nilIfZeroCompaction(src.Compaction),
		Context:     nilIfZeroContext(src.Context),
		PromptCache: nilIfZeroPromptCache(src.PromptCache),
		Declared: tools.DeclaredGrants{
			Workspace: tools.WorkspaceFor(def.Workspace),
			GitRemote: tools.GitRemoteFor(def.GitRemote),
		},
	}, live
}

// liveACLFor is a run's live view of its caller's set acl (RFC EY §3.7,
// Q-B): built when the caller's rules are followed live (aclLiveOn), for a
// run that has a set and a resolver to read it again from. Every run gets its own — a child's from
// the set its parent held when it was spawned — so a narrowing is reported
// on the transcript of each run it reaches.
func (s *Server) liveACLFor(acl *authz.Effective) *tools.LiveACL {
	if acl == nil || s.aclResolver == nil {
		return nil
	}
	held := acl.HeldTo()
	live := s.aclLiveOn(acl.Subject.TenantID)
	for _, h := range held {
		live = live || s.aclLiveOn(h.TenantID)
	}
	if !live {
		return nil
	}
	if len(held) == 0 {
		return tools.NewLiveACL(acl, s.aclResolver.ResolveSubject)
	}
	return tools.NewLiveACL(acl, s.liveHeld(held))
}

// liveHeld reads a subject's current set held to those of held, for a run that
// several subjects' rules bind. An unchanged reading is the same pointer, as
// the resolver's is: the live view reports a change by it.
func (s *Server) liveHeld(held []authz.SubjectRef) tools.LiveResolveFunc {
	var mu sync.Mutex
	var parts []*authz.Effective
	var last *authz.Effective
	return func(ctx context.Context, subject authz.Subject) (*authz.Effective, error) {
		now := make([]*authz.Effective, 0, len(held)+1)
		eff, err := s.aclResolver.ResolveSubject(ctx, subject)
		if err != nil {
			return nil, err
		}
		now = append(now, eff)
		for _, h := range held {
			ceiling, err := s.aclResolver.ResolveSubject(ctx, h.AsSubject())
			if err != nil {
				return nil, err
			}
			now, eff = append(now, ceiling), eff.Within(ceiling)
		}
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(now, parts) {
			parts, last = now, eff
		}
		return last, nil
	}
}

// aclLiveOn reports whether a run of tenant follows its caller's rules as they
// change. LOOMCYCLE_ACL_LIVE decides when set; unset, it is on exactly when
// the tenant runs under enforce (review 2026-11-29 B11, ruling R11): a frozen
// set made revocation wait for the run to end, which a persistent interactive
// run never does.
func (s *Server) aclLiveOn(tenant string) bool {
	env := s.cfg().Env
	if env.ACLLiveSet {
		return env.ACLLive
	}
	return s.ACLModeFor(tenant) == authz.ModeEnforce
}

// overridesOffer is an offer with no record as no offer at all.
func overridesOffer(v tools.RunOverridesValue) tools.RunOverridesValue {
	if len(v.Record) == 0 {
		return tools.RunOverridesValue{}
	}
	return v
}

func nilIfZeroCompaction(c *config.Compaction) *config.Compaction {
	if c.IsZero() {
		return nil
	}
	return c
}

func nilIfZeroPromptCache(p *config.PromptCache) *config.PromptCache {
	if p.IsZero() {
		return nil
	}
	return p
}

func nilIfZeroContext(c *config.Context) *config.Context {
	if c.IsZero() {
		return nil
	}
	return c
}

// statementMethodsOf is the run's statement_methods grant: its definition's,
// with the code-only values (config.StatementMethodCodeOnly) kept only when the
// definition runs code. Load and AgentDef create/fork refuse them on any other
// provider; this keeps a definition that reached a run some other way from
// claiming a rule: stamp for a model's writes.
func statementMethodsOf(def config.AgentDef) []string {
	if def.Provider == config.CodeJSProvider {
		return def.StatementMethods
	}
	var out []string
	for _, m := range def.StatementMethods {
		if !config.StatementMethodCodeOnly(m) {
			out = append(out, m)
		}
	}
	return out
}

// removedNames names what v1.172.0 removed that def still names (RFC GW P15),
// in table order; nil for none.
func removedNames(def config.AgentDef) []string {
	var out []string
	for _, r := range config.RemovedItemsOf(def) {
		out = append(out, r.Name)
	}
	return out
}

// narrowHistoryByACL drops the history scopes the principal may not read.
func narrowHistoryByACL(ctx context.Context, acl *authz.Effective, h tools.HistoryPolicyValue) tools.HistoryPolicyValue {
	h.Scopes = tools.NarrowScopesByACL(ctx, acl, "history", h.Scopes)
	return h
}

// gitRemoteOf is a run's Git network grant: the one given from outside its
// definition when there is one, else its definition's own.
func gitRemoteOf(def config.AgentDef, given *tools.GitRemotePolicyValue) tools.GitRemotePolicyValue {
	if given != nil {
		return *given
	}
	return tools.GitRemoteFor(def.GitRemote)
}

// workspaceOf is a run's workspace grant: the one given from outside its
// definition when there is one, else its definition's own.
func workspaceOf(def config.AgentDef, given *tools.WorkspacePolicyValue) tools.WorkspacePolicyValue {
	if given != nil {
		return *given
	}
	return tools.WorkspaceFor(def.Workspace)
}

// webhooksOf is a run's outbound webhook grant (RFC HX D7): the one given
// from outside its definition when there is one, else its definition's own.
func webhooksOf(def config.AgentDef, given *tools.WebhookGrant) tools.WebhookGrant {
	if given != nil {
		return *given
	}
	return tools.WebhookGrant{Names: def.Webhooks}
}

// runDefineDeniedScopes is a run's sqlmem define narrowing (RFC HN D4): none
// unless LOOMCYCLE_SQLMEM_DEFINE_IN_RUNS is on, else the scopes where the
// principal that started the run may not CREATE, ALTER or DROP. A run with no
// principal (a schedule, open mode) is the operator's.
func (s *Server) runDefineDeniedScopes(ctx context.Context, acl *authz.Effective, scopes []string) []string {
	if !s.cfg().Storage.SqlMemDefineInRuns {
		return nil
	}
	p, ok := auth.PrincipalFromContext(ctx)
	return tools.DefineDeniedScopesByACL(ctx, acl, scopes, tools.TierForPrincipal(p, ok, p.TenantID) == tools.TierOperatorPlane)
}
