// Package agents loads `<name>.md` files from a directory into a
// name→Agent registry that the config layer merges into the yaml
// `agents:` map at load time.
//
// Wire model:
//
//  1. Operator points LOOMCYCLE_AGENTS_ROOT at a directory of flat
//     `<name>.md` files. Each file's YAML frontmatter is the agent's
//     base config; the body (after the closing `---`) is the system
//     prompt.
//  2. The yaml `agents:` map remains an OPTIONAL override layer. When
//     a yaml entry exists with the same name, its non-zero fields
//     replace the discovered ones (per-field shallow merge).
//  3. The merged AgentDef goes through the existing
//     resolveSystemPromptFiles → resolveSkills → validate pipeline.
//     No special-case handling at the runtime layer.
//
// File format mirrors Claude Code's agent files so a single MD can
// drive both Claude Code and loomcycle. Standard Claude Code keys
// (name / description / tools / model) are honoured. Loomcycle-
// specific keys (tier / models / effort / max_tokens / skills /
// memory_scopes / memory_quota_bytes / providers /
// system_prompt_file / provider) sit alongside them at the top level.
// Claude Code ignores keys it doesn't know, so MDs stay forward-
// compatible across both consumers.
//
// Tool-list shape: the single `tools` key accepts BOTH Claude Code's
// comma-string (`tools: A, B, C`) and loomcycle's list (`tools: [A, B, C]`).
// One canonical key aligns natively with Claude Code frontmatter.
//
// SECURITY: this package only parses + exposes metadata. Validation
// (Pin XOR Tier, Effort domain, MemoryScopes domain, etc.) and
// skill-subset enforcement (skill.allowed-tools ⊆ agent.tools)
// happen at the config layer post-merge, against the existing rules.
package agents

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Agent is one parsed `<name>.md`.
//
// Field set is structurally a superset of config.AgentDef: every
// AgentDef field has a counterpart here, plus a Description field
// (Claude Code metadata; loomcycle currently ignores it at runtime
// but keeps it for a future agents-listing surface). The loader
// returns these instead of config.AgentDef directly so the
// dependency arrow stays config → agents (config converts on merge).
type Agent struct {
	Name        string
	Description string
	Provider    string
	Model       string
	// Code is the inline code-js orchestrator source (RFC J). Mirrors
	// config.AgentDef.Code; when set and Provider is "code-js", the runtime
	// runs this body instead of reading agent_code/<name>/index.js. Carried
	// here so a .md-discovered code agent and the `hash agent` CLI compute
	// the SAME content_sha256 as the substrate (FromYAMLAgent → AgentContent).
	Code      string
	Tier      string
	Effort    string
	MaxTokens int
	// MaxContextTokens is the per-agent context window (RFC CJ); content-identifying.
	MaxContextTokens int
	// MaxIterations caps the agent loop at this many provider calls
	// before terminating with stop_reason="max_iterations". 0 means
	// use the loop default (16). Set higher for discovery-style
	// agents (job-searcher, employer-profiler) whose workflow is
	// intrinsically iterative: search → enumerate → fetch → score
	// across many tool calls. Default 16 is too low for those; a
	// 1.09M-input run was observed in production hitting the cap
	// before reaching the final write (2026-05-21).
	MaxIterations int
	// MaxConcurrentChildren caps how many sub-agents this agent may
	// spawn in parallel via Agent.parallel_spawn (v0.11.8+). 0 = use
	// runtime default (builtin.DefaultMaxConcurrentChildren = 4).
	// Sequential Agent.spawn calls are unaffected.
	MaxConcurrentChildren int
	Tools                 []string
	Skills                []string
	SystemPrompt          string
	SystemPromptFile      string
	Providers             []string
	SearchProviders       []string
	Models                map[string][]TierCandidate
	MemoryScopes          []string
	MemoryQuotaBytes      int
	MemoryBackend         string
	// SqlScopes / SqlQuotaBytes / HistoryScope are content-identifying capability
	// gates (mirrors of config.AgentDef). Carried here so `loomcycle hash agent`
	// computes the same content_sha256 the deployed substrate does for an agent
	// that uses them — without this the CLI and the substrate silently disagree.
	SqlScopes     []string
	SqlQuotaBytes int
	HistoryScope  []string
	// CoreBlocks / InheritCoreBlocks / MemoryInjectMaxTokens / MemoryProtocol
	// mirror config.AgentDef (RFC BL P1). Carried here so an MD-declared agent
	// round-trips these to config at boot AND the `hash agent` CLI computes the
	// SAME content_sha256 as the substrate (which hashes them).
	CoreBlocks            []CoreBlock
	InheritCoreBlocks     bool
	MemoryInjectMaxTokens int
	InjectToolGuide       bool
	MemoryProtocol        bool
	MemoryConsolidation   bool
	RecallIncludeTurns    bool
	RecallAttachTraces    bool
	MemoryRerank          *MemoryRerank // opt-in listwise search rerank; nil = off
	MemoryUnits           *bool         // false = ignore derived search units; nil = use them
	Decision              *Decision     // narrows the operator's decision models; nil = all of them
	MemoryIndexMaxBytes   int
	MemoryRoots           string
	// Channels is the v0.8.4 Channel-tool ACL. Empty Publish /
	// Subscribe = no access on that side.
	Channels AgentChannelACL
	// AgentDefScopes is the v0.8.5 AgentDef-tool capability gate.
	// Closed set: "self" / "descendants" / "named:<name>" / "any".
	// Empty = default-deny.
	AgentDefScopes []string
	// (The SkillDef def-scope gate was removed in RFC BA — skill authoring is
	// governed by the unified `skills:` pattern allowlist, not a def-scope gate.)
	// VolumeDefScopes is the RFC AH Phase 2a VolumeDef-tool capability
	// gate. Closed set: "named:<volume-name>" / "any". Empty =
	// default-deny. No "self" (volumes have no agent identity).
	VolumeDefScopes []string
	// DesignDefScopes is the DesignSystemDef-tool capability gate (RFC HM
	// Amendment 4 §A4.9). Closed set: "named:<design-name>" / "any". Empty =
	// default-deny for writes.
	DesignDefScopes []string
	// AllowOverrides: false refuses every per-run override of this agent
	// (see config.AgentDef.AllowOverrides). nil = allowed.
	AllowOverrides *bool
	// EphemeralVolumes: "ro" makes the run's ephemeral volumes read-only for
	// this agent and its children (see config.AgentDef.EphemeralVolumes).
	EphemeralVolumes string
	// Retention: "none" makes the agent's runs no-trace (see
	// config.AgentDef.Retention). "" = stored as usual.
	Retention string
	// EvaluationScopes is the v0.8.5 Evaluation-tool capability gate.
	// Closed set: "submit_self" / "submit_siblings" /
	// "submit_descendants" / "submit_any" / "read_any". Empty =
	// default-deny.
	EvaluationScopes []string
	// CryptoScopes is the Crypto-tool key-scope gate (see
	// config.AgentDef.CryptoScopes). Authority, not content: like
	// AgentDefScopes it round-trips but is NOT part of content_sha256.
	CryptoScopes []string
	// RestoreScopes is the Document restore grant (see
	// config.AgentDef.RestoreScopes, RFC HW). Authority, not content.
	RestoreScopes []string
	// ReleaseScopes is the Document release grant (see
	// config.AgentDef.ReleaseScopes, RFC IB). Authority, not content.
	ReleaseScopes []string
	// ToolModes narrows a granted tool to its read operations (see
	// config.AgentDef.ToolModes, RFC GL). Authority, not content: not part of
	// the content hash, like CryptoScopes.
	ToolModes map[string]string
	// RemovedFields names the fields RFC GW P15 removed that the front matter
	// still sets (shell_credentials). The load refuses such an agent with
	// the line to change; nothing else reads it.
	RemovedFields []string
	// GitRemote is the Git tool's network grant (see
	// config.AgentDef.GitRemote, RFC FB). Authority, not content: not part
	// of the content hash.
	GitRemote []string
	// DocumentSync is the Document sync grant (see
	// config.AgentDef.DocumentSync, RFC IC). Authority, not content.
	DocumentSync []string
	// Workspace is the workspace grant (see config.AgentDef.Workspace, RFC
	// GW). nil grants nothing. Authority, not content: not part of the
	// content hash.
	Workspace *AgentWorkspace
	// Webhooks names the outbound webhooks the agent's Webhook tool may call
	// (see config.AgentDef.Webhooks, RFC HX). Authority, not content: not
	// part of the content hash.
	Webhooks []string
	// StatementMethods is which methods a code-js agent may stamp on the
	// relations it writes (see config.AgentDef.StatementMethods). Authority,
	// not content: not part of the content hash.
	StatementMethods []string
	// Interruption is the v0.8.16 Interruption-tool ACL (enabled / kinds /
	// max_pending). Mirrors config.AgentDef.Interruption. Carried here (F14)
	// so an MD-declared `interruption:` block round-trips to config at boot
	// AND the `hash agent` CLI computes the SAME content_sha256 as the
	// substrate (which hashes interruption). Zero value = disabled.
	Interruption AgentInterruptionACL
	// Path is the absolute path of the source MD, kept for diagnostic
	// logging (skills/loader.go follows the same convention).
	Path string
}

// AgentChannelACL mirrors config.AgentChannelACL locally so this
// package doesn't import config. The merger in config converts.
//
// json: tags are LOAD-BEARING for the content_sha256 (F14): the
// AgentContent hash includes channels, and the substrate read path
// (FromOverlay) unmarshals the persisted snake_case JSON into this type.
// Without the tags the hash would key on capitalized field names and
// diverge from the substrate write path.
type AgentChannelACL struct {
	Publish   []string `json:"publish,omitempty"   yaml:"publish"`
	Subscribe []string `json:"subscribe,omitempty" yaml:"subscribe"`
	Listen    []string `json:"listen,omitempty"    yaml:"listen"`
}

// AgentInterruptionACL mirrors config.AgentInterruptionACL locally so this
// package doesn't import config. json: tags mirror the snake_case the
// substrate persists (F14 — see AgentChannelACL for why they're
// load-bearing for the content hash).
type AgentInterruptionACL struct {
	Enabled    bool     `json:"enabled,omitempty"     yaml:"enabled"`
	Kinds      []string `json:"kinds,omitempty"       yaml:"kinds"`
	MaxPending int      `json:"max_pending,omitempty" yaml:"max_pending"`
}

// AgentWorkspace mirrors config.AgentWorkspace locally so this package does
// not import config. Its keys are checked strictly here, as config checks
// them in yaml, so a Markdown agent cannot carry a key a later phase adds
// (connect, templates, …) that would be dropped on the way to config.
type AgentWorkspace struct {
	Ops       []string `yaml:"ops"`
	Open      bool     `yaml:"open"`
	Share     bool     `yaml:"share"`
	Expose    bool     `yaml:"expose"`
	Templates bool     `yaml:"templates"`
	Connect   bool     `yaml:"connect"`
	Durable   bool     `yaml:"durable"`
	Roots     bool     `yaml:"roots"`
	Link      bool     `yaml:"link"`
	Surface   bool     `yaml:"surface"`
	// SurfaceShare: RFC IH §6.2.
	SurfaceShare bool `yaml:"surface_share"`
	// SurfacePersist: RFC IH §6.13.
	SurfacePersist bool `yaml:"surface_persist"`
	// SurfaceJoin: RFC IH §6.10.
	SurfaceJoin bool     `yaml:"surface_join"`
	Egress      []string `yaml:"egress"`
	Engine      string   `yaml:"engine"`
	// Toolchains: RFC HH §4; checked by config.ValidateAgentWorkspace.
	Toolchains []string `yaml:"toolchains"`
	// FeedTools: RFC HR §3.5; checked by config.ValidateAgentWorkspace.
	FeedTools []string `yaml:"feed_tools"`
	// App: RFC IO §5; checked by config.ValidateAgentWorkspace.
	App *AgentWorkspaceApp `yaml:"app"`
}

// AgentWorkspaceApp mirrors config.AgentWorkspaceApp, strict in the same
// way as AgentWorkspace.
type AgentWorkspaceApp struct {
	Tools       map[string][]string `yaml:"tools"`
	Scopes      []string            `yaml:"scopes"`
	RatePerS    int                 `yaml:"rate_per_s"`
	ModelBudget *AppModelBudget     `yaml:"model_budget"`
	// Shared: RFC IO Q8.
	Shared bool `yaml:"shared"`
}

// AppModelBudget mirrors config.AppModelBudget.
type AppModelBudget struct {
	Tokens int64   `yaml:"tokens"`
	USD    float64 `yaml:"usd"`
}

func (a *AgentWorkspaceApp) UnmarshalYAML(n *yaml.Node) error {
	if err := strictMapKeys(n, "workspace.app", "model_budget", "rate_per_s", "scopes", "shared", "tools"); err != nil {
		return err
	}
	for i := 0; n.Kind == yaml.MappingNode && i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == "model_budget" {
			if err := strictMapKeys(n.Content[i+1], "workspace.app.model_budget", "tokens", "usd"); err != nil {
				return err
			}
		}
	}
	type plain AgentWorkspaceApp
	return n.Decode((*plain)(a))
}

// strictMapKeys refuses a key of mapping node n outside known (sorted, as
// the refusal lists them).
func strictMapKeys(n *yaml.Node, place string, known ...string) error {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if k := n.Content[i].Value; !slices.Contains(known, k) {
			return fmt.Errorf("%s: unknown key %q (the block takes: %s)", place, k, strings.Join(known, ", "))
		}
	}
	return nil
}

func (w *AgentWorkspace) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			switch k := n.Content[i].Value; k {
			case "ops", "open", "share", "expose", "connect", "durable", "templates", "roots", "link", "surface", "surface_share", "surface_persist", "surface_join", "egress", "engine", "toolchains", "feed_tools", "app":
			default:
				return fmt.Errorf("workspace: unknown key %q (the block takes: app, connect, durable, egress, engine, expose, feed_tools, link, open, ops, roots, share, surface, surface_join, surface_persist, surface_share, templates, toolchains)", k)
			}
		}
	}
	type plain AgentWorkspace
	return n.Decode((*plain)(w))
}

// Sampling mirrors config.Sampling locally so the agents package stays
// config-free (config → agents would otherwise cycle). json: tags mirror the
// snake_case the substrate persists and are LOAD-BEARING for content_sha256
// (see AgentChannelACL). Pointers so an unset field omits — and so a meaningful
// temperature:0.0 is distinct from "unset".
type Sampling struct {
	Temperature      *float64 `json:"temperature,omitempty"`
	TopP             *float64 `json:"top_p,omitempty"`
	TopK             *int     `json:"top_k,omitempty"`
	FrequencyPenalty *float64 `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64 `json:"presence_penalty,omitempty"`
	Seed             *int     `json:"seed,omitempty"`
	Stop             []string `json:"stop,omitempty"`
}

// MemoryRerank mirrors config.MemoryRerank locally (the agents package stays
// config-free). json: tags are LOAD-BEARING for content_sha256.
type MemoryRerank struct {
	Enabled    *bool `json:"enabled,omitempty"    yaml:"enabled"`
	Candidates int   `json:"candidates,omitempty" yaml:"candidates"`
	MaxChars   int   `json:"max_chars,omitempty"  yaml:"max_chars"`
}

// Decision mirrors config.AgentDecision locally (the agents package stays
// config-free). json: tags are LOAD-BEARING for content_sha256.
type Decision struct {
	Default string   `json:"default,omitempty" yaml:"default"`
	Models  []string `json:"models,omitempty"  yaml:"models"`
}

// OutputFormat mirrors config.OutputFormat locally (the agents package stays
// config-free). Schema is an arbitrary tree; json.Marshal sorts its map keys,
// so it hashes canonically. json: tags are LOAD-BEARING for content_sha256.
type OutputFormat struct {
	Type   string         `json:"type,omitempty"`
	Name   string         `json:"name,omitempty"`
	Schema map[string]any `json:"schema,omitempty"`
}

// Routing mirrors config.AgentRouting locally (the agents package stays
// config-free). json: tags are LOAD-BEARING for content_sha256.
type Routing struct {
	QueueAware    bool `json:"queue_aware,omitempty"`
	SwitchAfterMS int  `json:"switch_after_ms,omitempty"`
}

// ToolChoice mirrors config.ToolChoice locally (the agents package stays
// config-free). json: tags are LOAD-BEARING for content_sha256.
type ToolChoice struct {
	Mode  string `json:"mode,omitempty"`
	Name  string `json:"name,omitempty"`
	Until string `json:"until,omitempty"`
}

// Transcription mirrors config.AgentTranscription locally (the agents package
// stays config-free). json: tags are LOAD-BEARING for content_sha256.
type Transcription struct {
	OCR              string `json:"ocr,omitempty"`
	OCRModel         string `json:"ocr_model,omitempty"`
	STT              string `json:"stt,omitempty"`
	MaxPagesPerRun   int    `json:"max_pages_per_run,omitempty"`
	MaxMinutesPerRun int    `json:"max_minutes_per_run,omitempty"`
}

// Media mirrors config.AgentMedia locally (the agents package stays
// config-free). json: tags are LOAD-BEARING for content_sha256; json.Marshal
// sorts the map's keys, so it hashes canonically.
type Media struct {
	Profiles              []string          `json:"profiles,omitempty"`
	Defaults              map[string]string `json:"defaults,omitempty"`
	MaxPicturesPerRun     int               `json:"max_pictures_per_run,omitempty"`
	MaxAudioSecondsPerRun int               `json:"max_audio_seconds_per_run,omitempty"`
	MaxCostPerRun         float64           `json:"max_cost_per_run,omitempty"`
}

// Speech mirrors config.AgentSpeech locally (the agents package stays
// config-free). json: tags are LOAD-BEARING for content_sha256. Enabled is a
// pointer so an explicit false hashes apart from unset.
type Speech struct {
	Enabled        *bool `json:"enabled,omitempty"`
	MaxCharsPerRun int   `json:"max_chars_per_run,omitempty"`
}

// Telemetry mirrors config.AgentTelemetry locally (the agents package stays
// config-free). json: tags are LOAD-BEARING for content_sha256.
type Telemetry struct {
	ContentCapture string `json:"content_capture,omitempty"`
}

// HistoryPreload mirrors config.HistoryPreload locally (the agents package
// stays config-free). json: tags are LOAD-BEARING for content_sha256.
type HistoryPreload struct {
	Sessions  int    `json:"sessions,omitempty"`
	Within    string `json:"within,omitempty"`
	Include   string `json:"include,omitempty"`
	TailTurns int    `json:"tail_turns,omitempty"`
	MaxTokens int    `json:"max_tokens,omitempty"`
}

// Compaction mirrors config.Compaction locally (the agents package stays
// config-free). json: tags mirror the persisted snake_case and are LOAD-BEARING
// for content_sha256. Pointers so an unset field omits.
type Compaction struct {
	Enabled          *bool   `json:"enabled,omitempty"`
	TargetPercentage *int    `json:"target_percentage,omitempty"`
	KeepLastN        *int    `json:"keep_last_n,omitempty"`
	KeepFirst        *bool   `json:"keep_first,omitempty"`
	AutoCompactAtPct *int    `json:"autocompact_at_pct,omitempty"`
	Model            *string `json:"model,omitempty"`
	// MemoryFlush is content-identifying: it changes what every run of the def
	// DOES — whether a compaction banks the discarded span into memory — which is
	// behaviour rather than authority, so it belongs in content_sha256. Same call
	// as `internal:`, and the opposite of the `*_def_scopes` gates. `omitempty` on
	// the nil default keeps every existing agent row byte-stable.
	MemoryFlush *bool `json:"memory_flush,omitempty"`
}

// Context mirrors config.Context locally (the agents package stays config-free).
// json: tags mirror the persisted snake_case and are LOAD-BEARING for
// content_sha256 — a fork that changes only a context field mints a distinct
// hash. Pointers so an unset field omits.
type Context struct {
	Mode            *string        `json:"mode,omitempty"`
	KeepLastN       *int           `json:"keep_last_n,omitempty"`
	Reasoning       *string        `json:"reasoning,omitempty"`
	RecapMaxChars   *int           `json:"recap_max_chars,omitempty"`
	Model           *string        `json:"model,omitempty"`
	AutoRecapAtPct  *int           `json:"autorecap_at_pct,omitempty"`
	StateSchema     map[string]any `json:"state_schema,omitempty"`
	OnInvalidPatch  *string        `json:"on_invalid_patch,omitempty"`
	MaxPatchRetries *int           `json:"max_patch_retries,omitempty"`
	Recall          *bool          `json:"recall,omitempty"`
	HarvestToMemory *bool          `json:"harvest_to_memory,omitempty"`
	Evict           *ContextEvict  `json:"evict,omitempty"`
}

// ContextEvict mirrors config.ContextEvict. A present but empty block hashes
// as `"evict":{}`, not as absent: its presence is the grant.
type ContextEvict struct {
	Apply             *string                  `json:"apply,omitempty"`
	ToolResults       *ContextEvictToolResults `json:"tool_results,omitempty"`
	Duplicates        *bool                    `json:"duplicates,omitempty"`
	DuplicatesChanged *bool                    `json:"duplicates_changed,omitempty"`
	DuplicatesTools   []string                 `json:"duplicates_tools,omitempty"`
}

// ContextEvictToolResults mirrors config.ContextEvictToolResults. Present but
// empty hashes as `"tool_results":{}`: its presence turns the policy on.
type ContextEvictToolResults struct {
	OlderThanCalls *int     `json:"older_than_calls,omitempty"`
	MinChars       *int     `json:"min_chars,omitempty"`
	KeepLast       *int     `json:"keep_last,omitempty"`
	ExcludeTools   []string `json:"exclude_tools,omitempty"`
}

// CoreBlock mirrors config.CoreBlock locally so the agents package stays
// config-free. json: tags mirror the persisted snake_case and are LOAD-BEARING
// for content_sha256 (RFC BL P1 — a fork that changes a core block's
// scope/limit mints a distinct hash). yaml tags parse the MD frontmatter.
type CoreBlock struct {
	Label      string `json:"label" yaml:"label"`
	Scope      string `json:"scope,omitempty" yaml:"scope"`
	LimitBytes int    `json:"limit_bytes,omitempty" yaml:"limit_bytes"`
	ReadOnly   bool   `json:"read_only,omitempty" yaml:"read_only"`
}

// TierCandidate mirrors config.TierCandidate's shape locally so this
// package doesn't import config (which would create a cycle:
// config → agents → config). The merger in config converts these to
// config.TierCandidate when populating AgentDef.Models.
//
// json: tags are LOAD-BEARING for the v0.9.x content_sha256: without
// them, encoding/json falls back to capitalized field names (`Provider`,
// `Model`) and downstream readers expecting lowercase break. Adding the
// tags later would silently invalidate every deployed agent's hash with
// a non-empty `models:` field — see sign_test.go's TierCandidate
// known-vector test for the pin.
type TierCandidate struct {
	Provider string `json:"provider" yaml:"provider"`
	Model    string `json:"model"    yaml:"model"`
}

// Set is a name→Agent registry.
type Set struct {
	agents map[string]*Agent
}

// Get returns the named agent, or (nil, false) if absent. Safe on a
// nil receiver so callers can do `set.Get(name)` without checking
// AgentsRoot first.
func (s *Set) Get(name string) (*Agent, bool) {
	if s == nil {
		return nil, false
	}
	a, ok := s.agents[name]
	return a, ok
}

// Names returns all loaded agent names sorted lexicographically.
// Used by the diagnostic startup log.
func (s *Set) Names() []string {
	if s == nil {
		return nil
	}
	out := make([]string, 0, len(s.agents))
	for n := range s.agents {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// LoadSet walks root, parses every `<name>.md`, and returns the
// populated registry. Empty root returns a non-nil empty Set so
// callers can always Get; a missing root directory is an error
// (almost certainly an operator misconfiguration of LOOMCYCLE_AGENTS_ROOT).
//
// Subdirectories under root are skipped silently — they may be
// auxiliary content (per-agent fixtures, prompt fragments operators
// stage alongside the MDs). Files not ending in `.md` are also
// skipped silently for the same reason.
func LoadSet(root string) (*Set, error) {
	set, _, err := loadSet(root, false)
	return set, err
}

// LoadSetFrontmatterOnly is LoadSet for a directory nobody named: one adopted
// by default because it sits beside the config. There a `.md` file with no
// frontmatter is far more likely a README or a prompt body than an agent, and
// loading it would register an agent the operator never wrote. Such files are
// left out and returned in skipped (full paths, in directory order) for the
// caller to report.
func LoadSetFrontmatterOnly(root string) (set *Set, skipped []string, err error) {
	return loadSet(root, true)
}

func loadSet(root string, frontmatterOnly bool) (*Set, []string, error) {
	set := &Set{agents: map[string]*Agent{}}
	var skipped []string
	if root == "" {
		return set, nil, nil
	}
	st, err := os.Stat(root)
	if err != nil {
		return nil, nil, fmt.Errorf("agents root %s: %w", root, err)
	}
	if !st.IsDir() {
		return nil, nil, fmt.Errorf("agents root %s: not a directory", root)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, nil, fmt.Errorf("read agents root %s: %w", root, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		fileName := e.Name()
		if !strings.HasSuffix(fileName, ".md") {
			continue
		}
		name := strings.TrimSuffix(fileName, ".md")
		// Reject names that could escape the root if a future caller
		// constructs a path from them. Belt-and-braces — ReadDir doesn't
		// return entries with "/" in the name, but nothing stops a
		// creative filename, so we sanity-check.
		if strings.ContainsAny(name, "/\\") || name == "" || name == "." || name == ".." {
			return nil, nil, fmt.Errorf("invalid agent file name %q under %s", fileName, root)
		}
		path := filepath.Join(root, fileName)
		// #nosec G304 -- an agent file found by listing the operator's agents directory; the name is checked above
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, nil, fmt.Errorf("read %s: %w", path, err)
		}
		if frontmatterOnly && !hasFrontmatter(raw) {
			skipped = append(skipped, path)
			continue
		}
		a, err := parseAgent(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("parse %s: %w", path, err)
		}
		a.Path = path
		// The filename (sans .md) is the canonical address. If the
		// frontmatter declares a different name, that's drift the
		// operator should notice and fix; refusing to load is loud
		// and unambiguous (mirrors the skills loader's check).
		if a.Name != "" && a.Name != name {
			return nil, nil, fmt.Errorf("agent %s: frontmatter name %q != filename %q", path, a.Name, name)
		}
		a.Name = name
		set.agents[name] = a
	}
	return set, skipped, nil
}

// hasFrontmatter reports whether raw opens with the frontmatter delimiter
// parseAgent looks for (CRLF or LF).
func hasFrontmatter(raw []byte) bool {
	return bytes.HasPrefix(raw, []byte("---\n")) || bytes.HasPrefix(raw, []byte("---\r\n"))
}

// frontmatter is the strict-ish set of YAML keys we read from an MD.
//
// Tools field accepts a string OR a list, modelled as `any` and
// post-processed in parseAgent via coerceToolsField. One canonical
// `tools` key serves both the Claude Code comma-string and the
// loomcycle list shape, so MDs stay portable across both consumers.
type frontmatter struct {
	Name                  string                     `yaml:"name"`
	Description           string                     `yaml:"description"`
	Tools                 any                        `yaml:"tools"` // string OR []string (CC comma-string or loomcycle list)
	Provider              string                     `yaml:"provider"`
	Model                 string                     `yaml:"model"`
	Code                  string                     `yaml:"code"` // inline code-js body (RFC J)
	Tier                  string                     `yaml:"tier"`
	Effort                string                     `yaml:"effort"`
	MaxTokens             int                        `yaml:"max_tokens"`
	MaxContextTokens      int                        `yaml:"max_context_tokens"` // RFC CJ
	MaxIterations         int                        `yaml:"max_iterations"`
	MaxConcurrentChildren int                        `yaml:"max_concurrent_children"`
	Skills                []string                   `yaml:"skills"`
	Providers             []string                   `yaml:"providers"`
	SearchProviders       []string                   `yaml:"search_providers"`
	Models                map[string][]TierCandidate `yaml:"models"`
	MemoryScopes          []string                   `yaml:"memory_scopes"`
	MemoryQuotaBytes      int                        `yaml:"memory_quota_bytes"`
	MemoryBackend         string                     `yaml:"memory_backend"`
	CoreBlocks            []CoreBlock                `yaml:"core_blocks"`              // RFC BL P1
	InheritCoreBlocks     bool                       `yaml:"inherit_core_blocks"`      // RFC BL P1
	MemoryInjectMaxTokens int                        `yaml:"memory_inject_max_tokens"` // RFC BL P1
	InjectToolGuide       bool                       `yaml:"inject_tool_guide"`        // auto tool-guide/capabilities injection
	MemoryProtocol        bool                       `yaml:"memory_protocol"`          // RFC BL P1
	MemoryConsolidation   bool                       `yaml:"memory_consolidation"`     // RFC BL P2
	RecallIncludeTurns    bool                       `yaml:"recall_include_turns"`     // RFC DF
	RecallAttachTraces    bool                       `yaml:"recall_attach_traces"`     // question-anchored turns
	MemoryRerank          *MemoryRerank              `yaml:"memory_rerank"`            // opt-in search rerank
	MemoryUnits           *bool                      `yaml:"memory_units"`             // derived search units
	Decision              *Decision                  `yaml:"decision"`                 // narrows the decision models
	MemoryIndexMaxBytes   int                        `yaml:"memory_index_max_bytes"`   // RFC BL P1
	MemoryRoots           string                     `yaml:"memory_roots"`             // RFC BL P1
	Channels              AgentChannelACL            `yaml:"channels"`
	AgentDefScopes        []string                   `yaml:"agent_def_scopes"`
	VolumeDefScopes       []string                   `yaml:"volume_def_scopes"`
	DesignDefScopes       []string                   `yaml:"design_def_scopes"`
	AllowOverrides        *bool                      `yaml:"allow_overrides"`
	EphemeralVolumes      string                     `yaml:"ephemeral_volumes"`
	Retention             string                     `yaml:"retention"`
	EvaluationScopes      []string                   `yaml:"evaluation_scopes"`
	CryptoScopes          []string                   `yaml:"crypto_scopes"`
	RestoreScopes         []string                   `yaml:"restore_scopes"`
	ReleaseScopes         []string                   `yaml:"release_scopes"`
	ToolModes             map[string]string          `yaml:"tool_modes"`
	ShellCredentials      yaml.Node                  `yaml:"shell_credentials"` // removed (RFC GW P15): presence only
	GitRemote             []string                   `yaml:"git_remote"`
	DocumentSync          []string                   `yaml:"document_sync"`
	Workspace             *AgentWorkspace            `yaml:"workspace"`
	Webhooks              []string                   `yaml:"webhooks"`
	StatementMethods      []string                   `yaml:"statement_methods"`
	Interruption          AgentInterruptionACL       `yaml:"interruption"` // F14: round-trips like channels
	SystemPromptFile      string                     `yaml:"system_prompt_file"`
	// SystemPrompt as an inline frontmatter field is intentionally
	// NOT supported. The body of the MD is the prompt; if you want a
	// pointer to a different file, use system_prompt_file.
}

// parseAgent splits raw bytes into frontmatter + body. The frontmatter
// is delimited by leading "---\n" and a closing "---" line; everything
// after the closing line is the body and becomes Agent.SystemPrompt.
//
// An MD without a leading "---\n" is treated as body-only: name will
// fall back to the filename at the LoadSet layer, and Tools /
// model / etc. all stay zero. This tolerates ad-hoc MD files that
// haven't been written with frontmatter yet.
func parseAgent(raw []byte) (*Agent, error) {
	a := &Agent{}
	text := string(raw)
	// Normalise CRLF to LF for the line-based delimiter scan.
	text = strings.ReplaceAll(text, "\r\n", "\n")

	if !strings.HasPrefix(text, "---\n") {
		a.SystemPrompt = text
		return a, nil
	}
	rest := text[len("---\n"):]
	// Closing delimiter is a line that is exactly "---". We accept
	// either "\n---\n..." or a trailing "\n---" with no body.
	endIdx := strings.Index(rest, "\n---\n")
	bodyOffset := -1
	if endIdx >= 0 {
		bodyOffset = endIdx + len("\n---\n")
	} else if strings.HasSuffix(rest, "\n---") {
		endIdx = len(rest) - len("\n---")
		bodyOffset = len(rest)
	} else {
		return nil, fmt.Errorf("frontmatter has no closing ---")
	}
	fmYAML := rest[:endIdx]
	body := ""
	if bodyOffset < len(rest) {
		body = rest[bodyOffset:]
	}
	var fm frontmatter
	if err := yaml.Unmarshal([]byte(fmYAML), &fm); err != nil {
		return nil, fmt.Errorf("parse frontmatter: %w", err)
	}

	a.Name = fm.Name
	a.Description = fm.Description
	a.Provider = fm.Provider
	a.Model = fm.Model
	a.Code = fm.Code
	a.Tier = fm.Tier
	a.Effort = fm.Effort
	a.MaxTokens = fm.MaxTokens
	a.MaxContextTokens = fm.MaxContextTokens
	a.MaxIterations = fm.MaxIterations
	a.MaxConcurrentChildren = fm.MaxConcurrentChildren
	a.Skills = fm.Skills
	a.Providers = fm.Providers
	a.SearchProviders = fm.SearchProviders
	a.Models = fm.Models
	a.MemoryScopes = fm.MemoryScopes
	a.MemoryQuotaBytes = fm.MemoryQuotaBytes
	a.MemoryBackend = fm.MemoryBackend
	a.CoreBlocks = fm.CoreBlocks
	a.InheritCoreBlocks = fm.InheritCoreBlocks
	a.MemoryInjectMaxTokens = fm.MemoryInjectMaxTokens
	a.InjectToolGuide = fm.InjectToolGuide
	a.MemoryProtocol = fm.MemoryProtocol
	a.MemoryConsolidation = fm.MemoryConsolidation
	a.RecallIncludeTurns = fm.RecallIncludeTurns
	a.RecallAttachTraces = fm.RecallAttachTraces
	a.MemoryRerank = fm.MemoryRerank
	a.MemoryUnits = fm.MemoryUnits
	a.Decision = fm.Decision
	a.MemoryIndexMaxBytes = fm.MemoryIndexMaxBytes
	a.MemoryRoots = fm.MemoryRoots
	a.Channels = fm.Channels
	a.AgentDefScopes = fm.AgentDefScopes
	a.VolumeDefScopes = fm.VolumeDefScopes
	a.DesignDefScopes = fm.DesignDefScopes
	a.AllowOverrides = fm.AllowOverrides
	a.EphemeralVolumes = fm.EphemeralVolumes
	a.Retention = fm.Retention
	a.EvaluationScopes = fm.EvaluationScopes
	a.CryptoScopes = fm.CryptoScopes
	a.RestoreScopes = fm.RestoreScopes
	a.ReleaseScopes = fm.ReleaseScopes
	a.ToolModes = fm.ToolModes
	if !fm.ShellCredentials.IsZero() {
		a.RemovedFields = []string{"shell_credentials"}
	}
	a.GitRemote = fm.GitRemote
	a.DocumentSync = fm.DocumentSync
	a.Workspace = fm.Workspace
	a.Webhooks = fm.Webhooks
	a.StatementMethods = fm.StatementMethods
	a.Interruption = fm.Interruption
	a.SystemPromptFile = fm.SystemPromptFile
	a.SystemPrompt = body

	// The single `tools` key accepts a comma-string OR a list; nil →
	// Tools stays nil (default-deny — matches the existing semantics
	// that an agent without a tools list sees no tools).
	if fm.Tools != nil {
		toolsList, err := coerceToolsField(fm.Tools)
		if err != nil {
			return nil, fmt.Errorf("tools: %w", err)
		}
		a.Tools = toolsList
	}

	return a, nil
}

// coerceToolsField accepts Claude Code's comma-string OR an explicit
// YAML list and normalises to []string. Returns an error for unsupported
// shapes (numbers, maps, etc.) so a typo'd value gets caught at config-
// load rather than silently dropping to nil.
func coerceToolsField(v any) ([]string, error) {
	switch t := v.(type) {
	case string:
		return ParseToolList(t), nil
	case []any:
		out := make([]string, 0, len(t))
		for i, el := range t {
			s, ok := el.(string)
			if !ok {
				return nil, fmt.Errorf("element %d is %T, want string", i, el)
			}
			s = strings.TrimSpace(s)
			if s != "" {
				out = append(out, s)
			}
		}
		return out, nil
	case nil:
		return nil, nil
	default:
		return nil, fmt.Errorf("expected string or list, got %T", v)
	}
}

// ParseToolList splits a comma-separated tool string ("A, B, C") into
// a trimmed []string. Empty input → empty slice (NOT nil; that
// distinction matters in the merge layer where a non-nil empty list
// signals "explicit empty, override discovered" vs nil "absent").
//
// Exported because the same comma-vs-list duality appears in MCP
// server tools fields and would benefit from one canonical
// implementation; future callers can reuse this without copy-pasting.
func ParseToolList(s string) []string {
	out := []string{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}
