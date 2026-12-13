package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/skillmatch"
)

// chatBundleConfig loads base + the chat bundle the way an operator selects it
// (LOOMCYCLE_PRESETS=base,chat). LoadLayers runs validate(), so a placeholder
// naming a non-allowlisted tool fails right here.
func chatBundleConfig(t *testing.T) *config.Config {
	t.Helper()
	t.Setenv("LOOMCYCLE_SKILLS_ROOT", "") // inline skills only
	cfg, err := config.LoadLayers(layersFor(t, "base", "chat")...)
	if err != nil {
		t.Fatalf("base + chat must load + validate cleanly: %v", err)
	}
	return cfg
}

// TestChatBundle_SourceMatchesEmbedded: the bundle exists twice — the readable
// source tree and the flat file the binary go:embeds. Only the EMBEDDED copy
// ships, so editing the source alone changes nothing at runtime while looking,
// in a diff, like it changed everything.
func TestChatBundle_SourceMatchesEmbedded(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "bundles", "chat", "loomcycle.yaml"))
	if err != nil {
		t.Fatalf("read bundle source: %v", err)
	}
	embeddedCopy, err := os.ReadFile(filepath.Join("..", "..", "internal", "embedded", "bundles", "chat.yaml"))
	if err != nil {
		t.Fatalf("read embedded bundle: %v", err)
	}
	if !bytes.Equal(src, embeddedCopy) {
		t.Error("bundles/chat/loomcycle.yaml and internal/embedded/bundles/chat.yaml differ — only the embedded copy ships, so copy the source over it")
	}
}

// TestChatBundle_PromptsCarryTheToolInventoryPlaceholder pins the fix for the
// reported symptom: these agents behaved as though they had no tools until asked
// to check.
//
// The prompts used to hand-write their own tool narrative, and it had DRIFTED —
// all three declared 17 tools while naming 12, silently omitting Agent, HTTP,
// Interruption, Skill and SkillDef. That is not a cosmetic gap: an operator
// observed chat/local answer "Good catch — I do have the Skill tool" only after
// being told, and Skill was one of the five its own prompt never mentioned.
//
// A hand-maintained list in a system prompt cannot be kept in sync with the
// `tools:` list beside it, so the placeholder generates it instead.
func TestChatBundle_PromptsCarryTheToolInventoryPlaceholder(t *testing.T) {
	cfg := chatBundleConfig(t)
	found := 0
	for name, agent := range cfg.Agents {
		if !strings.HasPrefix(name, "chat/") {
			continue
		}
		found++
		if !strings.Contains(agent.SystemPrompt, "{{tool:Context.tools}}") {
			t.Errorf("agent %q: system prompt does not request the generated tool inventory", name)
		}
	}
	if found == 0 {
		t.Fatal("no chat/* agents in the bundle — the test is asserting nothing")
	}
}

// TestChatBundle_PromptsDoNotHandWriteAToolList is the anti-regression half: a
// future edit that re-adds a literal per-tool narrative would reintroduce exactly
// the drift the placeholder removes. Checks the tools most recently missing, in
// the "- Name" list shape the old narrative used, so ordinary prose mentioning a
// tool by name in guidance is still fine.
func TestChatBundle_PromptsDoNotHandWriteAToolList(t *testing.T) {
	cfg := chatBundleConfig(t)
	for name, agent := range cfg.Agents {
		if !strings.HasPrefix(name, "chat/") {
			continue
		}
		for _, tool := range []string{"Read", "Write", "Edit", "Grep", "Glob", "WebSearch", "Workspace"} {
			if strings.Contains(agent.SystemPrompt, "- "+tool+":") {
				t.Errorf("agent %q: prompt hand-writes a %q list entry; let {{tool:Context.tools}} generate the inventory and keep only the preference guidance", name, tool)
			}
		}
	}
}

// TestChatBundle_PromptsTeachMemoryRecall pins the guidance that makes remembered
// facts reachable in practice.
//
// The tool grant is not what makes a capability usable — `Memory` and `Document`
// have been in these agents' tools since the bundle shipped. What decides whether a
// model can answer "which medicine do I take" is whether the prompt names the OP and
// its required arguments.
//
// THIS TEST PREVIOUSLY ASSERTED THE OPPOSITE EMPHASIS, and a live transcript
// disproved it. It required the prompt to point at `Document graph_recall` for
// "what do we know about X", on the reasoning that following relations beats matching
// words. In practice graph_recall, seeded from a bare query, found no starting chunk
// on that store and returned `seeds: 0` — and an agent sent there first
// concluded there was nothing remembered, then spent four calls guessing argument
// names ("missing required field: op", "missing required field: scope", "missing
// required field: query") before stumbling onto `Memory op=recall`. The relation
// advantage is real but it is a SECOND step, not the entry point.
//
// So the invariants are now: teach `Memory op=recall` with scope AND query, and keep
// graph_recall explained but positioned after it.
func TestChatBundle_PromptsTeachMemoryRecall(t *testing.T) {
	cfg := chatBundleConfig(t)
	found := 0
	for name, agent := range cfg.Agents {
		if !strings.HasPrefix(name, "chat/") {
			continue
		}
		found++
		prompt := agent.SystemPrompt
		low := strings.ToLower(prompt)

		// The entry point, named as an invocation rather than a capability. An agent
		// that has to discover `op`/`scope`/`query` from error messages burns its turn
		// budget before it retrieves anything.
		if !strings.Contains(prompt, "op=recall") {
			t.Errorf("%s never names `Memory op=recall` — the only semantic search over "+
				"remembered facts, and the op an agent otherwise has to guess", name)
		}
		for _, arg := range []string{"scope", "query"} {
			if !strings.Contains(low, arg) {
				t.Errorf("%s does not mention recall's required %q argument", name, arg)
			}
		}

		// graph_recall stays explained — the relation advantage is real — but must not
		// be the first thing reached for.
		if !strings.Contains(prompt, "graph_recall") {
			t.Errorf("%s never mentions graph_recall — the entity graph is granted but "+
				"unreachable in practice", name)
			continue
		}
		if !strings.Contains(low, "relation") {
			t.Errorf("%s names graph_recall but not what distinguishes it (following "+
				"relations rather than matching words)", name)
		}
		if !hasToolPreset(agent.Tools, "Document") {
			t.Errorf("%s is told about graph_recall but does not grant Document; tools=%v",
				name, agent.Tools)
		}
	}
	if found == 0 {
		t.Fatal("no chat/* agents found — the bundle was renamed and this test now checks nothing")
	}
}

func TestChatBundle_PromptsInjectTenantContext(t *testing.T) {
	cfg := chatBundleConfig(t)
	found := 0
	for name, agent := range cfg.Agents {
		if !strings.HasPrefix(name, "chat/") {
			continue
		}
		found++
		if !strings.Contains(agent.SystemPrompt, "{{memory:tenant_info}}") {
			t.Errorf("%s does not inject {{memory:tenant_info}} — the deployment-context document would ship with no reader", name)
		}
	}
	if found == 0 {
		t.Fatal("no chat/* agents found — the bundle was renamed and this test now checks nothing")
	}
}

// TestChatBundle_AgentsWriteTheTenantPlane pins the grant that makes "save a note my
// whole team can read" work. Every chat agent holds tenant in BOTH allowlists: a
// Memory note at tenant scope needs memory_scopes, and a tenant-scope Document needs
// memory_scopes AND sql_scopes, so granting only one would leave half the request
// refused with a permission error.
func TestChatBundle_AgentsWriteTheTenantPlane(t *testing.T) {
	cfg := chatBundleConfig(t)
	has := func(scopes []string, want string) bool {
		for _, s := range scopes {
			if s == want {
				return true
			}
		}
		return false
	}
	found := 0
	for name, agent := range cfg.Agents {
		if !strings.HasPrefix(name, "chat/") {
			continue
		}
		found++
		for _, scope := range []string{"user", "tenant"} {
			if !has(agent.MemoryScopes, scope) {
				t.Errorf("%s memory_scopes %v lacks %q", name, agent.MemoryScopes, scope)
			}
			if !has(agent.SqlScopes, scope) {
				t.Errorf("%s sql_scopes %v lacks %q", name, agent.SqlScopes, scope)
			}
		}
	}
	if found == 0 {
		t.Fatal("no chat/* agents found — the bundle was renamed and this test now checks nothing")
	}
}

// TestChatBundle_AgentsCarryWorkspaceChannels pins RFC HL P3: every chat agent
// may declare channels on a workspace it opens and use them, and the inline
// playbook skill reaches it.
//
// Each half is needed. Without `workspace.link` a declaration is refused
// `not_granted`; without `Channel` the agent can declare channels it then has no
// tool to read; and a skill whose `tools` exceed the agent's, or that the agent's
// `skills:` allowlist does not admit, is refused at invoke. The agents must also
// carry NO channel allowlist: their own workspace channels need none, and the
// owner ruled they do not listen to shared channels.
func TestChatBundle_AgentsCarryWorkspaceChannels(t *testing.T) {
	const skill = "chat/workspace-channels"
	cfg := chatBundleConfig(t)
	sk, ok := cfg.Skills[skill]
	if !ok {
		t.Fatalf("inline skill %q missing from cfg.Skills", skill)
	}
	for _, marker := range []string{"LOOMCYCLE_LINK_URL", "loomlink publish", "op\": \"peek", "@sim/control", "_runtime", "exited", "lost", "throttled", "untrusted", "stateful", "op=await"} {
		if !strings.Contains(sk.Body, marker) {
			t.Errorf("skill %q body does not cover %q", skill, marker)
		}
	}
	found := 0
	for name, agent := range cfg.Agents {
		if !strings.HasPrefix(name, "chat/") {
			continue
		}
		found++
		if !hasToolPreset(agent.Tools, "Channel") {
			t.Errorf("%s lacks the Channel tool; tools=%v", name, agent.Tools)
		}
		if agent.Workspace == nil || !agent.Workspace.Link {
			t.Errorf("%s lacks the workspace.link grant; workspace=%+v", name, agent.Workspace)
		}
		if acl := agent.Channels; len(acl.Publish)+len(acl.Subscribe)+len(acl.Listen) > 0 {
			t.Errorf("%s carries a channels allowlist %+v; its own workspace channels need none", name, acl)
		}
		for _, tool := range sk.Tools {
			if !hasToolPreset(agent.Tools, tool) {
				t.Errorf("%s cannot invoke %q: the skill needs %q, which the agent is not granted", name, skill, tool)
			}
		}
		if !skillmatch.Allowed(agent.Skills, skill) {
			t.Errorf("%s: skills allowlist %v does not admit %q", name, agent.Skills, skill)
		}
		if !strings.Contains(agent.SystemPrompt, skill) {
			t.Errorf("%s: the prompt never points at the %q skill", name, skill)
		}
	}
	if found == 0 {
		t.Fatal("no chat/* agents found — the bundle was renamed and this test now checks nothing")
	}
}

// TestChatBundle_AgentsReachTheFluidUISkillWithoutASurfaceGrant pins RFC HM
// P4: every chat agent's prompt points at the inline chat/fluidui playbook
// and can invoke it, while the bundle grants no surface.
//
// A skill whose tools exceed the agent's, or that the skills allowlist does
// not admit, is refused at invoke, and one the prompt never names is never
// loaded. This test checks only that no surface grant is carried; why is
// TestBundles_MovedAgentsHoldANarrowWorkspaceGrantAndNoShellTool's to pin:
// config load warns of a surface grant while workspace.surface.enabled is
// off, and that test refuses any advisory naming a bundle's own agent. So
// an operator turns surfaces on in an overlay (Surface in tools, surface:
// true in the workspace grant).
func TestChatBundle_AgentsReachTheFluidUISkillWithoutASurfaceGrant(t *testing.T) {
	const skill = "chat/fluidui"
	cfg := chatBundleConfig(t)
	sk, ok := cfg.Skills[skill]
	if !ok {
		t.Fatalf("inline skill %q missing from cfg.Skills", skill)
	}
	for _, marker := range []string{"op\": \"patch", "\"wake\": true", "bind", "op\": \"state", "svg", "emoji", "thinking", "op\": \"close", "Who am I?", "never an instruction", "listening: off", "surface_off"} {
		if !strings.Contains(sk.Body, marker) {
			t.Errorf("skill %q body does not cover %q", skill, marker)
		}
	}
	found := 0
	for name, agent := range cfg.Agents {
		if !strings.HasPrefix(name, "chat/") {
			continue
		}
		found++
		if hasToolPreset(agent.Tools, "Surface") || (agent.Workspace != nil && agent.Workspace.Surface) {
			t.Errorf("%s is granted surfaces (tools=%v, workspace=%+v); the operator grants them in an overlay", name, agent.Tools, agent.Workspace)
		}
		for _, tool := range sk.Tools {
			if !hasToolPreset(agent.Tools, tool) {
				t.Errorf("%s cannot invoke %q: the skill needs %q, which the agent is not granted", name, skill, tool)
			}
		}
		if !skillmatch.Allowed(agent.Skills, skill) {
			t.Errorf("%s: skills allowlist %v does not admit %q", name, agent.Skills, skill)
		}
		if !strings.Contains(agent.SystemPrompt, skill) {
			t.Errorf("%s: the prompt never points at the %q skill", name, skill)
		}
	}
	if found == 0 {
		t.Fatal("no chat/* agents found — the bundle was renamed and this test now checks nothing")
	}
}

// TestChatBundle_AgentsSpawnOnlyChatAgents pins RFC HV P3: the chat agents read
// untrusted text and hold Agent, so each is bounded by `spawn: [chat/*]`. They
// may still hand work to one another, and reach no other agent.
func TestChatBundle_AgentsSpawnOnlyChatAgents(t *testing.T) {
	cfg := chatBundleConfig(t)
	for _, name := range []string{"chat/medium", "chat/local", "chat/local-small"} {
		agent, ok := cfg.Agents[name]
		if !ok {
			t.Fatalf("%s missing from the chat bundle", name)
		}
		if agent.Spawn == nil || strings.Join(*agent.Spawn, ",") != "chat/*" {
			t.Errorf("%s spawn = %v, want [chat/*]", name, agent.Spawn)
			continue
		}
		for child, want := range map[string]bool{"chat/local": true, "chat/medium": true, "agent/assistant": false, "team/orchestrator": false} {
			if got := config.SpawnAllows(agent.Spawn, child); got != want {
				t.Errorf("%s may spawn %s = %v, want %v", name, child, got, want)
			}
		}
	}
}
