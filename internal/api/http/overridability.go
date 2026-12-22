package http

// overridability records, for every field of config.AgentDef, whether a RUN may
// choose its own value.
//
// This table is the security boundary of the per-run override feature, and it
// is a table rather than a convention for one reason: config.AgentDef has fifty
// fields and grows. Without somewhere that every field must appear, a new one
// arrives unclassified, and "unclassified" in a feature like this quietly means
// "nobody decided" — which is how a reach-granting field ends up caller-settable
// because it looked like tuning.
//
// TestOverridability_EveryAgentDefFieldIsClassified fails when a field is added
// and not listed here. That failure is the point: it asks the person adding it
// to decide, at the moment they have the context to decide well.
type overridability int

const (
	// notOverridable — a run may never choose this. The three groups below are
	// not interchangeable and the reasons differ; see the table.
	notOverridable overridability = iota

	// runMayChoose — a run may set this freely. These change what one run does
	// or costs, never what it may reach.
	runMayChoose

	// runMayNarrow — a run may only make this SMALLER than the definition
	// allows. Widening is refused.
	runMayNarrow
)

// agentDefOverridability classifies every config.AgentDef field.
//
// The grouping comments are load-bearing: they say WHY, and a future reader
// deciding where a new field goes needs the reason more than the verdict.
var agentDefOverridability = map[string]overridability{
	// --- routing: which model serves the run, chosen within what the
	// definition declares (RFC DC P1) ---
	"Model":    runMayChoose,
	"Provider": runMayChoose,
	"Tier":     runMayChoose,
	"Effort":   runMayChoose,
	// How that cascade is walked at run start (RFC EI P4b). It picks only among
	// the candidates the definition declares — the same choice a per-run tier,
	// provider or model makes above — and reaches nothing new: the operator's
	// `providers:` / `models:` below still bound it. Replaced whole, and
	// queue_aware is refused where the effective definition is a pin.
	"Routing": runMayChoose,

	// --- budget: what one run costs (RFC DC P2) ---
	"MaxTokens":           runMayChoose,
	"MaxIterations":       runMayChoose,
	"UnboundedIterations": runMayChoose,
	// The ONLY bound on sub-agent fan-out that exists anywhere — a child takes
	// no admission slot and is not budget-checked at spawn. (A provider's
	// max_concurrent counts a child's model calls, but that bounds calls in
	// flight, not how many children exist.)
	"MaxConcurrentChildren": runMayNarrow,

	// --- tuning: how the run is shaped, not what it may reach ---
	"Sampling": runMayChoose,
	// Which tool the model must call shapes the run; it grants no reach — the
	// named tool must already be one the run holds, and the loop refuses one
	// it does not.
	"ToolChoice": runMayChoose,
	// The shape of the answer; grants no reach.
	"OutputFormat":          runMayChoose,
	"Compaction":            runMayChoose,
	"Context":               runMayChoose,
	"MaxContextTokens":      runMayChoose,
	"RunTimeoutSeconds":     runMayChoose,
	"RetryAttempts":         runMayChoose,
	"MemoryInjectMaxTokens": runMayChoose,
	"MemoryIndexMaxBytes":   runMayChoose,
	"InjectToolGuide":       runMayChoose,
	// What the provider is asked to cache (RFC IL §3.5): it changes what a run
	// costs, never what it may reach or what the model answers. Merged per
	// field like Sampling; it flows down the spawn tree like Compaction.
	"PromptCache": runMayChoose,
	// The suggested next message (RFC IS): one extra call at a park, so it
	// changes what a run costs and shows, never what it may reach. A run may
	// turn it off; it may turn it on only for an agent that has the block (Q2,
	// checked at admission).
	"Suggestions": runMayChoose,
	// MOVED OUT OF "reach". It sat beside MemoryScopes and Volumes under "what
	// data and hosts the agent can touch", and it touches neither: an
	// interruption blocks and waits for a PERSON. The exposure is liveness — a
	// run that stops and waits — which is the class unbounded_iterations is in,
	// and which run_timeout_seconds and the interruption's own timeout bound.
	//
	// The operational need settled it: an operator watching an agent go wrong
	// could not let it ask a question, because that decision was frozen into the
	// definition before the run existed. An untrusted trigger still cannot set
	// it — webhook / A2A / scheduled runs build their input from the definition.
	//
	// NARROW ONLY, though. Enabling it for an agent that does not hold the tool
	// would hand the run a tool its definition never listed, and `Tools` below
	// may only shrink. So a run may switch it off, drop kinds and lower
	// max_pending — interruptionPolicyForRun — and nothing else.
	"Interruption": runMayNarrow,
	// The history preload (RFC HE F3) reads the run's own user's earlier
	// chats into a new session. A run may switch it OFF (`history_preload:
	// "off"`), never on or wider: turning it on for an agent whose operator
	// did not would read chats into a prompt nobody asked to receive them.
	"HistoryPreload": runMayNarrow,

	// --- narrowing-only: a run may give up reach it was granted, never take
	// more. Restoring these on resume makes a resumed run no WIDER than the
	// original, which is why RFC DD persists them. ---
	"Tools": runMayNarrow,

	// --- reach: what data and hosts the agent can touch. A caller who could
	// set these could grant themselves access the operator never gave. ---
	"Volumes":          notOverridable,
	"MemoryScopes":     notOverridable,
	"SqlScopes":        notOverridable,
	"HistoryScope":     notOverridable,
	"EvaluationScopes": notOverridable,
	// Key scopes: which tenant/user/agent/run keys the Crypto tool may use.
	// Reach over secret material, so a run cannot set it — not even to narrow,
	// following evaluation_scopes; a sub-agent's narrowing is the spawn
	// invariant, not an override.
	"CryptoScopes": notOverridable,
	// The restore grant (RFC HW): authority to undo an owner's delete, so a run
	// cannot set it, as for crypto_scopes.
	"RestoreScopes": notOverridable,
	// The document release grant (RFC IB): taking or deleting the record a
	// consumer keeps, so a run cannot set it, as for restore_scopes.
	"ReleaseScopes": notOverridable,
	// A read-only tool grant (RFC GL). A per-run override could only matter by
	// removing a read mode, which widens what the run may change, so a caller
	// may neither set nor clear it per run. The run's dispatcher is built from
	// the definition's modes.
	"ToolModes": notOverridable,
	// Which methods a code-js agent may stamp on its relations: a rule:
	// stamp can skip review, so a caller may not grant or move it per run.
	// A sub-agent holds only its own definition's grant.
	"StatementMethods": notOverridable,
	// Which agents the Agent tool may start (RFC HV). A caller-chosen value
	// could only matter by widening the operator's list, so a run may not set
	// it.
	"Spawn": notOverridable,
	// The workspace grant (RFC GW): what a run may execute and change on a
	// worker. A sub-agent's narrowing is the spawn invariant, not an override.
	"Workspace": notOverridable,
	// The Git tool's network grant (RFC FB): authority over what leaves the
	// host, like the key and credential grants above. A sub-agent's narrowing
	// is the spawn invariant, not an override.
	"GitRemote": notOverridable,
	// The Document sync grant (RFC IC): a push writes to someone else's
	// system, so a run cannot set it, as for git_remote.
	"DocumentSync":     notOverridable,
	"Webhooks":         notOverridable,
	"Channels":         notOverridable,
	"MemoryRoots":      notOverridable,
	"MemoryQuotaBytes": notOverridable,
	"SqlQuotaBytes":    notOverridable,
	"DisableContext":   notOverridable,
	"SearchProviders":  notOverridable,
	// A caller-chosen backend base URL is an exfiltration surface — the mem9
	// SSRF class. Never per-run.
	"MemoryBackend": notOverridable,
	// RECALL-ATTACHED TURNS ARE HISTORY REACH WEARING A MEMORY HAT. Setting it
	// causes chat transcript to be returned through the memory path, so a run that
	// could set it would obtain words the operator may have declined to grant via
	// history_scope. The tool enforces history_scope as well — both must say yes —
	// but the DECLARATION of whether turns are offered is the operator's, like every
	// other reach field here.
	"RecallIncludeTurns": notOverridable,

	// SAME REACH, WIDER: the question-anchored search returns raw turns matched to
	// the caller's own query rather than only turns a fact was extracted from, so a
	// run that could set it would reach MORE transcript than the sibling grants, not
	// less. history_scope still gates the read, but the declaration of whether the
	// turns are offered at all is the operator's — and a per-run override would
	// recreate at the API boundary exactly the failure this grant exists to avoid,
	// where the decision sits with the caller instead of the operator.
	"RecallAttachTraces": notOverridable,

	// COST, DECIDED BY WHOEVER OWNS THE AGENT'S COST: the rerank is a model call on
	// every document search. There is no tool parameter for the same reason there is
	// no per-run override — a caller that could switch it on would spend the
	// operator's reranker, and one that could switch it off would undo a quality
	// decision the operator made for every run of the agent.
	"MemoryRerank": notOverridable,

	// Which rows an agent's document searches can match. Operator-declared for the
	// same reason as the rerank: it decides what every search of the agent returns.
	"MemoryUnits": notOverridable,

	// Which decision models the agent's Decision calls may reach, and its default.
	// The call itself names a model, within this list; widening the list is the
	// agent author's decision, not a run's.
	"Decision": notOverridable,

	// OCR opt-in and per-run transcription caps: cost the agent's author
	// decided. Lowering a cap would be a harmless narrowing, but a run-request
	// field for it on every transport was left out of the first phase, so no run
	// may set it yet; when one lands it is runMayNarrow (caps only lower, as
	// against the operator's).
	"Transcription": notOverridable,

	// Whether the agent may speak, and its per-run character cap: same
	// reasoning as Transcription — the author's cost decision, and no run-request
	// field for it on every transport in the first phase; when one lands it is
	// runMayNarrow.
	"Speech": notOverridable,

	// Which media profiles the agent may use and what it may spend on them:
	// the author's cost decision, as Speech.
	"Media": notOverridable,

	// Whether the agent's runs may capture content for its tenant's own
	// telemetry destination (RFC GG P3): its one value, never, only takes
	// capture away. RFC GG D12 lets a run narrow it and never widen it, but no
	// run-request field carries it on any transport yet, so no run may set it;
	// when one lands it is runMayNarrow (a run may say never, never undo it).
	// A sub-run decides for its own agent.
	"Telemetry": notOverridable,

	// --- authoring authority: what the agent may CREATE. Already excluded
	// from content_sha256 as "authority, not content". ---
	"AgentDefScopes":         notOverridable,
	"ScheduleDefScopes":      notOverridable,
	"A2AServerCardDefScopes": notOverridable,
	"A2AAgentDefScopes":      notOverridable,
	"SkillDefScopes":         notOverridable,
	"VolumeDefScopes":        notOverridable,
	"DesignDefScopes":        notOverridable,
	"AllowOverrides":         notOverridable,
	// Takes write access to a run's ephemeral volumes away. A run request has
	// no field for it: it is a property of the definition.
	"EphemeralVolumes": notOverridable,
	// A run can ask for "none" with its own request field (no_trace.go), which
	// only ever stores less. It is not an override of the definition: nothing
	// a run sends can loosen the definition's mode, and the override
	// machinery never touches it.
	"Retention": notOverridable,
	"Hooks":     notOverridable,
	"ToolHooks": notOverridable,

	// --- identity and instructions: letting a caller replace these lets them
	// replace the agent, which is the whole point of a definition being a
	// definition. ---
	"SystemPrompt":        notOverridable,
	"SystemPromptBase":    notOverridable,
	"SystemPromptFile":    notOverridable,
	"Code":                notOverridable,
	"CoreBlocks":          notOverridable,
	"InheritCoreBlocks":   notOverridable,
	"Skills":              notOverridable,
	"Internal":            notOverridable,
	"MemoryProtocol":      notOverridable,
	"MemoryConsolidation": notOverridable,
	// Gates the widened {{memory:…}} / {{tool:…}} argument forms, and is
	// stamped from the runtime's own view of the caller. A per-run override of
	// it would hand an attacker the guard's key.
	"OperatorAuthored": notOverridable,
	"OwnerTenant":      notOverridable,
	// Which version the run is on: resolved by lookup and recorded at start
	// so a resume continues on it. A run naming its own would pick its version.
	"DefID": notOverridable,
	// The same for a registered agent, which has no versions: the digest of
	// the row it started on, which a resume compares against.
	"RegisteredSHA256": notOverridable,
	// And for the operator's static config: that the run started on it, so a
	// resume reads it again past any shadow.
	"Static": notOverridable,
	// And for a team's own agent: the team version it was read from. A run
	// naming its own would pick the definition it runs.
	"TeamDefID": notOverridable,
	// What a stored definition still names that v1.172.0 removed (RFC GW
	// P15), read from its raw JSON by lookup: a run naming its own would
	// silence the notice, or claim a field that does nothing.
	"RemovedFields": notOverridable,

	// --- operator configuration (D6): the declarations themselves are the
	// operator's; an override selects WITHIN them and may not change them. ---
	"Providers": notOverridable,
	"Models":    notOverridable,
}
