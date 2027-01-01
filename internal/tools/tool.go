// Package tools defines the Tool interface and the dispatcher that routes
// tool_use calls from the model to a built-in or MCP-backed implementation.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/errkind"
	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Tool is one tool the agent can invoke. The Name is what the model sees and
// what allowlists are matched against. The InputSchema is JSON Schema; the
// dispatcher passes the raw model-generated input straight through.
type Tool interface {
	Name() string
	Description() string
	InputSchema() json.RawMessage
	Execute(ctx context.Context, input json.RawMessage) (Result, error)
}

// MetricLabeler is a tool that names its own label on the tool metrics in
// place of the one its name would get: an MCP tool knows whether the
// operator configured its server, which its name does not say.
type MetricLabeler interface {
	MetricLabel() string
}

// ErrorCategory and ErrorInfo are ALIASES for the errkind vocabulary, not
// copies. They live there because internal/providers has to carry a category
// on a run event and cannot import this package (tools imports providers), and
// one vocabulary with two definitions is the drift this whole line exists to
// avoid.
//
// Kept as aliases so every existing call site reads unchanged. See
// internal/errkind for what each value means.
type (
	ErrorCategory = errkind.Category
	ErrorInfo     = errkind.Info
	CallFormat    = errkind.CallFormat
	CallRef       = errkind.CallRef
)

const (
	CategoryTransient  = errkind.CategoryTransient
	CategoryValidation = errkind.CategoryValidation
	CategoryBusiness   = errkind.CategoryBusiness
	CategoryPermission = errkind.CategoryPermission
)

// Result is the output of one tool invocation. Text is the human-readable
// payload the model will see in the next tool_result block. IsError flags a
// failed execution (the model should self-correct, not surface to the user).
//
// Error and Count are additive and optional. A tool that sets neither behaves
// exactly as it did before they existed, which is what lets the 60-odd built-ins
// adopt them one at a time instead of in one sweep.
type Result struct {
	Text    string
	IsError bool

	// Error carries the structured failure, when the tool knows it. Nil on
	// success and on an unclassified failure.
	Error *ErrorInfo

	// Count is how many items a collection-returning tool actually returned.
	// A pointer because 0 is the interesting value — it is what distinguishes
	// "the query ran and matched nothing" from "the query did not run" — and a
	// plain int could not tell that apart from a tool that never set it.
	Count *int

	// Images are pictures for the model to see (RFC GW §5.8). The dispatcher
	// checks, scales and bounds them after the tool returns (images.go); the
	// loop sends them with the tool_result, or refuses them for a model that
	// cannot see images.
	Images []Image
	// ImagesOptional says the result stands without its pictures: one that
	// cannot be sent, or a model that cannot see them, leaves a line in Text
	// and the call a success. For a tool that did something and also returned
	// a picture, where a failed call would be made again.
	ImagesOptional bool

	// Untrusted names, for a successful call, the stored or fetched content
	// the result carries ("Memory get", "WebFetch"); empty for any other
	// result. The dispatcher sets it from the tool's UntrustedResultTool
	// classification. Text stays exactly as the tool returned it: the loop
	// fences it only in what it sends a model, so a hook, a code-js agent
	// and the transcript read the raw result.
	Untrusted string
}

// UntrustedResultTool is an OPTIONAL interface a tool implements when some of
// its results carry content the run did not write and must not obey: a stored
// memory value or document chunk (which an earlier, perhaps injected, run may
// have written) or a fetched page. The classification is per call and lives
// with the tool, beside its op list.
type UntrustedResultTool interface {
	// UntrustedResult reports whether a successful call with this input
	// returns such content, and the label the model's fence names it by
	// (the tool and its op). The label is a fixed string of the tool's own,
	// never text from the input.
	UntrustedResult(input json.RawMessage) (label string, untrusted bool)
}

// ErrRunCredentialUnavailable reports that a call needed a PER-RUN credential
// the run does not carry — a ${run.user_bearer}, a ${run.credentials.<name>},
// or a $cred: reference that resolved to nothing.
//
// It exists so the failure is a refusal rather than a quieter request. Per-run
// secrets are deliberately never written into a snapshot envelope (the envelope
// is portable by design; a bearer in it is a credential that travels), so a
// restored run genuinely does not have them. The question is only what happens
// next, and "send the request without the header" is the wrong answer: a peer
// that authenticates returns 401, which an agent reads as something it might
// fix by retrying, and a peer that does NOT authenticate serves the call as
// anonymous — the same request, a different identity, no error anywhere.
//
// Callers wrap this and classify it business / not retryable: no rewording of
// the call can conjure a credential, and only an operator re-attaching can.
//
// The deliberate opt-out is the POSIX fallback form — ${run.user_bearer:-} and
// friends — which is an operator saying in the config that proceeding without
// the value is intended. That form never reaches this error.
var ErrRunCredentialUnavailable = errors.New("run credential unavailable")

// Spec converts a Tool to the providers.ToolSpec the model receives.
func Spec(t Tool) providers.ToolSpec {
	return providers.ToolSpec{
		Name:        t.Name(),
		Description: t.Description(),
		InputSchema: t.InputSchema(),
	}
}

// HintedTool is an OPTIONAL interface a Tool may implement to supply a short,
// hand-written usage hint — one line on the op to prefer, a common mistake to
// avoid, or a non-obvious call requirement. Context op=guide surfaces it (via a
// type assertion) next to the schema-derived op/required digest, so an agent
// gets curated guidance for its highest-error tools without the operator
// hand-writing (and drifting) a whole tool narrative. The hint is model-visible
// prompt text: keep it terse, imperative, and free of internal design-doc
// citations.
type HintedTool interface {
	UsageHint() string
}

// UsageHintOf returns t's usage hint if it implements HintedTool, else "".
func UsageHintOf(t Tool) string {
	if h, ok := t.(HintedTool); ok {
		return h.UsageHint()
	}
	return ""
}

// Dispatcher resolves tool names to Tool implementations and invokes them.
// A new Dispatcher is built per run with the run's allowed-tools list so
// off-policy calls fail fast.
type Dispatcher struct {
	tools    map[string]Tool
	fallback FallbackFunc
	// help is the dispatcher's own HelpIndex tool (Context), found when it is
	// built. A failed call to a documented tool points at that tool's help,
	// and the pointer is only worth writing when this dispatcher can serve it.
	help     HelpIndex
	helpName string
	// repeats counts failed calls per exact call, so a run re-sending one that
	// cannot succeed is refused and then stopped (see repeat.go).
	repeats repeatTracker
	// hints is which tools' help this run has read, and which help it has
	// already been given with a failed call (see helphint.go).
	hints helpHints
	// classify maps a Go error a tool returned onto an error category. It is
	// injected (SetErrorClassifier) because the classifier recognises the
	// runtime's typed errors and so imports half the tree, this package
	// included. Nil: a Go error stays unclassified, as it always was.
	classify func(error) (ErrorInfo, bool)
	// panics counts the calls recovered from a panic (SetPanicCounter).
	panics *PanicCounter

	// images scales a tool's picture that is over MaxImageEdge
	// (SetImageReencoder). Nil: such a picture is refused, never sent
	// unscaled.
	images ImageReencoder
	// modes narrows tools to some of their operations (SetToolModes,
	// toolmode.go). nil: every tool is held whole.
	modes map[string]string
}

// SetErrorClassifier sets how a Go error returned by a tool is classified, so
// the failure the model sees carries its category, retryability and next
// step instead of a bare message.
func (d *Dispatcher) SetErrorClassifier(f func(error) (ErrorInfo, bool)) {
	d.classify = f
}

// FallbackFunc is consulted by Dispatcher.Execute when a tool name isn't
// in the static map. It returns (Result, true) when it has a definitive
// outcome for the call (success OR a typed error to surface to the model);
// (zero, false) means "I don't know about this name, fall through to
// the dispatcher's default 'tool not found' error".
//
// Used to implement lazy MCP server registration: a configured server
// that failed initial handshake registers no tools at boot, but a
// fallback can detect mcp__<server>__<tool> names, retry the handshake,
// register the tools, and dispatch. Memoising successful resolutions
// in the fallback avoids re-handshaking on every subsequent call.
type FallbackFunc func(ctx context.Context, name string, input json.RawMessage) (Result, bool)

// NewDispatcher builds a dispatcher from the given tools. No fallback —
// unknown names always return "tool not found".
func NewDispatcher(tools []Tool) *Dispatcher {
	m := make(map[string]Tool, len(tools))
	d := &Dispatcher{tools: m}
	for _, t := range tools {
		m[t.Name()] = t
		if idx, ok := t.(HelpIndex); ok && d.help == nil {
			d.help, d.helpName = idx, t.Name()
		}
	}
	return d
}

// NewDispatcherWithFallback is NewDispatcher plus a FallbackFunc consulted
// for unknown names before returning "tool not found".
func NewDispatcherWithFallback(tools []Tool, fallback FallbackFunc) *Dispatcher {
	d := NewDispatcher(tools)
	d.fallback = fallback
	return d
}

// Specs returns the providers.ToolSpec slice for all registered tools, in the
// order they were passed to NewDispatcher (map iteration would be non-deterministic).
func (d *Dispatcher) Specs(order []Tool) []providers.ToolSpec {
	out := make([]providers.ToolSpec, 0, len(order))
	for _, t := range order {
		if _, ok := d.tools[t.Name()]; ok {
			out = append(out, Spec(t))
		}
	}
	return out
}

type ctxKeySearchProviders struct{}

// WithSearchProviders attaches the agent's per-agent web-search fallback list
// (RFC BB AgentDef.search_providers) to ctx. The HTTP server stamps it once per
// run at every run-start site; the WebSearch tool reads it via SearchProviders
// and passes it to the search resolver's Cascade (empty = the global default).
func WithSearchProviders(ctx context.Context, providers []string) context.Context {
	return context.WithValue(ctx, ctxKeySearchProviders{}, providers)
}

// SearchProviders returns the agent's per-agent web-search fallback list from
// ctx, or nil (= use the global search_priority default) when not attached.
func SearchProviders(ctx context.Context) []string {
	v, _ := ctx.Value(ctxKeySearchProviders{}).([]string)
	return v
}

// HostPolicyValue captures the caller-authoritative HTTP host policy.
//
// HasList distinguishes "caller didn't supply a list at all" (false:
// fall back to operator's static allowlist) from "caller supplied a
// list, possibly empty" (true: the list IS the policy, deny-all if
// empty). The two cases are different in CALLER_AUTHORITATIVE mode:
// nil → operator's static list; empty → deny everything.
type HostPolicyValue struct {
	AllowedHosts    []string
	HasList         bool
	WebSearchFilter string
	// NarrowOnly makes the list a narrowing of the operator's even in
	// CALLER_AUTHORITATIVE mode: it is intersected with the operator's list,
	// and an empty result reaches no host. Set for a caller held to its
	// agent's own settings (a token's override lock, an agent's
	// allow_overrides: false), whose list must never widen what the operator
	// allows. Carried down the spawn tree and into the run's record, so a
	// sub-agent and a resume apply the list the same way.
	NarrowOnly bool
}

// ctxKeyExtraAllowedHosts is the context key for v0.8.17 per-call
// host-widening grants from permitted Pre-hooks. Distinct from
// RunPolicy.Hosts: Hosts carries the caller-authoritative narrowing
// that applies for the entire run and is inherited by sub-agents.
// ExtraAllowedHosts is per-tool-call only — set by loop.dispatchOneTool
// for the SINGLE Execute() call after a permitted Pre-hook returned
// allow_hosts, then dropped when control returns to the loop.
// Sub-agents do NOT inherit it; the v1 scope is one Execute() per
// hook callback (CLAUDE.md confused-deputy guidance).
type ctxKeyExtraAllowedHosts struct{}

// WithExtraAllowedHosts derives a ctx with the per-call host-widening
// grants attached. extras is the deduplicated list from the
// dispatcher's PreOutcome.AllowHosts. Matching semantics live in the
// enforcement-site helper (httptool.hostAllowedWithExtras): bare
// entries are exact-match; entries with a leading dot are suffix-match.
//
// Calling this with a nil / empty slice is a no-op (returns the
// input ctx unchanged) so the loop can call it unconditionally
// without paying for an extra ctx allocation per tool call.
func WithExtraAllowedHosts(ctx context.Context, extras []string) context.Context {
	if len(extras) == 0 {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyExtraAllowedHosts{}, extras)
}

// WithoutExtraAllowedHosts takes any per-call host grant off ctx, which
// WithExtraAllowedHosts cannot do (an empty list leaves ctx unchanged). A run
// spawned from inside a granted call — the Agent tool, a TeamDef walk — derives
// its ctx from that call's, so the spawn boundary clears the grant with this.
func WithoutExtraAllowedHosts(ctx context.Context) context.Context {
	if ExtraAllowedHosts(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyExtraAllowedHosts{}, []string(nil))
}

// ExtraAllowedHosts returns the per-call host-widening grants from
// ctx, or nil when nothing was attached. Tools that enforce a host
// allowlist consult this AFTER their operator-floor + caller-narrowed
// check fails, allowing the per-call grant to widen JUST this call.
func ExtraAllowedHosts(ctx context.Context) []string {
	v, _ := ctx.Value(ctxKeyExtraAllowedHosts{}).([]string)
	return v
}

// VolumeBinding is one filesystem volume an agent is bound to. Root is
// the already-resolved absolute path (validated to exist + be a dir at
// config-load for static volumes); ReadOnly enforces the ro/rw axis
// (Write/Edit/NotebookEdit and Bash require ReadOnly=false); Default
// marks the binding used when a tool call omits the `volume` argument.
type VolumeBinding struct {
	Name     string
	Root     string
	ReadOnly bool
	Default  bool
	// Fence is a directory at or under Root that the file tools refuse to
	// reach through this binding: the operator's dynamic root, set when a
	// static volume's root is that directory or above it. Dynamic and
	// ephemeral volumes live under it, each with its own tenant and mode,
	// so reaching one through a wider static binding would skip both. Empty
	// for every other binding. Copied as Root is wherever a binding is
	// rebuilt (spawn narrowing, resume).
	Fence string
}

// VolumePolicyValue is the run's resolved volume policy.
//
// Active distinguishes "volume confinement is in force" from "no policy",
// which is load-bearing for both spawn confinement and sandbox-by-default
// (RFC AH Phase 3 — the legacy jail is gone):
//   - Active == false (the zero value / never attached): the agent is bound
//     to NO volume, so every file/exec tool REFUSES (no filesystem access).
//     Disk access is an explicit grant — declare a `volumes:` block (with a
//     `default` volume to restore the old single-jail behaviour).
//   - Active == true: the run is confined to Bindings. An Active policy with
//     an EMPTY Bindings slice DENIES every file-tool call (e.g. a sub-agent
//     whose declared volumes share none of the parent's), exactly like the
//     inactive case — there is no longer any fallback root to leak to.
type VolumePolicyValue struct {
	Active   bool
	Bindings []VolumeBinding
}

// ctxKeyEphemeralVolumes carries the run-tree's EphemeralVolumeSet (RFC AH
// Phase 2b). Created ONCE at each top-level run-start and attached to the
// loop ctx; sub-agents inherit the SAME pointer via the ctx chain
// (runSubAgent derives the child ctx from the parent's, so the value flows
// down — and must NOT be overwritten). The set is the run-scoped resolution
// source for ephemeral volumes and is NEVER shared across different
// top-level runs (a fresh set per run-start is the load-bearing isolation
// property — no cross-run leak).
type ctxKeyEphemeralVolumes struct{}

// EphemeralVolumeRef is one resolved ephemeral volume: its on-disk root +
// the ro/rw axis. Stored in the EphemeralVolumeSet keyed by name.
type EphemeralVolumeRef struct {
	Root     string
	ReadOnly bool
}

// EphemeralVolumeSet is the run-tree's in-memory registry of ephemeral
// volumes (RFC AH Phase 2b). It is a POINTER struct shared down the spawn
// tree, so concurrent sub-agents add to and read from the same map under a
// mutex. It is the resolution source effectiveRoot consults FIRST for a
// named volume; it is created fresh per top-level run-start (never reused
// across runs).
type EphemeralVolumeSet struct {
	mu sync.RWMutex
	m  map[string]EphemeralVolumeRef
}

// NewEphemeralVolumeSet returns an empty set ready to share down a run tree.
func NewEphemeralVolumeSet() *EphemeralVolumeSet {
	return &EphemeralVolumeSet{m: make(map[string]EphemeralVolumeRef)}
}

// Add registers (or overwrites) an ephemeral volume by name. Thread-safe —
// concurrent sub-agents may create ephemeral volumes simultaneously.
//
// It never makes a read-only volume writable: adding over a read-only entry
// keeps it read-only. Read-only is one-way, and callers add from a mode they
// read a moment earlier (a stored row, the answer to a create). Deciding here,
// under the lock, is what stops such a stale mode from undoing a SetReadOnly
// that ran in between.
func (s *EphemeralVolumeSet) Add(name string, ref EphemeralVolumeRef) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = make(map[string]EphemeralVolumeRef)
	}
	if old, ok := s.m[name]; ok && old.ReadOnly {
		ref.ReadOnly = true
	}
	s.m[name] = ref
}

// Get returns the ref for name and whether it exists. Nil-safe (a nil set
// reports "not found", so callers don't special-case the no-set path).
func (s *EphemeralVolumeSet) Get(name string) (EphemeralVolumeRef, bool) {
	if s == nil {
		return EphemeralVolumeRef{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ref, ok := s.m[name]
	return ref, ok
}

// SetReadOnly makes the named volume read-only for every run that shares
// this set, and reports whether the name exists. There is no way back: the
// set has no call that makes a volume writable again.
func (s *EphemeralVolumeSet) SetReadOnly(name string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ref, ok := s.m[name]
	if !ok {
		return false
	}
	ref.ReadOnly = true
	s.m[name] = ref
	return true
}

// Names returns the registered volume names, sorted.
func (s *EphemeralVolumeSet) Names() []string {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.m))
	for name := range s.m {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Has reports whether name is already registered (used by the create op to
// refuse a duplicate ephemeral name within the same run tree).
func (s *EphemeralVolumeSet) Has(name string) bool {
	_, ok := s.Get(name)
	return ok
}

// EphemeralModeCheck reads a tree's ephemeral volume from where it is
// recorded and reports whether it is read-only there. An error means the
// record could not be read, or no longer names the volume.
type EphemeralModeCheck func(ctx context.Context, name string) (readOnly bool, err error)

type ctxKeyEphemeralModeCheck struct{}

// WithEphemeralModeCheck attaches the check a write to an ephemeral volume
// makes before it trusts the in-memory set's "writable".
//
// The set is shared by the runs of a tree in ONE process. A run of the same
// tree in another process has its own, so a set_mode made there is not in
// this one. The record is the one thing both read, and asking it before each
// write is what makes read-only hold across processes. A nil check is a no-op.
func WithEphemeralModeCheck(ctx context.Context, check EphemeralModeCheck) context.Context {
	if check == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyEphemeralModeCheck{}, check)
}

// EphemeralModeCheckFrom returns the check attached to ctx, or nil.
func EphemeralModeCheckFrom(ctx context.Context) EphemeralModeCheck {
	c, _ := ctx.Value(ctxKeyEphemeralModeCheck{}).(EphemeralModeCheck)
	return c
}

// EphemeralRecord is one of a run tree's ephemeral volumes as it is recorded,
// which is what every replica reads, placed on THIS replica's disk.
type EphemeralRecord struct {
	Name     string
	ReadOnly bool
	// Root is the volume's directory on this replica, derived from this
	// replica's own dynamic root, never taken from the record. Empty when
	// Elsewhere.
	Root string
	// Elsewhere: the volume is recorded, but its directory is not on this
	// replica's disk. It was made by a run of the tree on another replica,
	// and the dynamic root is not storage the replicas share.
	Elsewhere bool
}

// EphemeralRecords reads the run tree's recorded ephemeral volumes.
type EphemeralRecords func(ctx context.Context) ([]EphemeralRecord, error)

type ctxKeyEphemeralRecords struct{}

// WithEphemeralRecords attaches the reader a lookup uses when the in-memory
// set does not hold a name. The set is per process: a volume a run of the
// same tree creates on another replica after this run started is only in
// the record. A nil reader is a no-op.
func WithEphemeralRecords(ctx context.Context, read EphemeralRecords) context.Context {
	if read == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyEphemeralRecords{}, read)
}

// EphemeralRecordsFrom returns the reader attached to ctx, or nil.
func EphemeralRecordsFrom(ctx context.Context) EphemeralRecords {
	r, _ := ctx.Value(ctxKeyEphemeralRecords{}).(EphemeralRecords)
	return r
}

// WithEphemeralVolumes attaches the run-tree's ephemeral volume set to ctx.
// nil set is a no-op (EphemeralVolumes then returns nil → no ephemeral
// resolution, and the create op refuses with "no ephemeral set on ctx").
func WithEphemeralVolumes(ctx context.Context, set *EphemeralVolumeSet) context.Context {
	if set == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyEphemeralVolumes{}, set)
}

// EphemeralVolumes returns the run-tree's ephemeral volume set from ctx, or
// nil when none was attached. Nil is safe to pass to the set's methods.
func EphemeralVolumes(ctx context.Context) *EphemeralVolumeSet {
	v, _ := ctx.Value(ctxKeyEphemeralVolumes{}).(*EphemeralVolumeSet)
	return v
}

// RunIdentityValue is an ALIAS for runident.Identity, not a copy, and the
// functions below forward to that package. The identity lives there because
// packages below this one (the memory backends, the remote document client)
// need to read who is running and must not import the tool layer to do it.
// The context key is defined once, in runident, so a value attached through
// either package is read through either.
//
// Kept under these names so every existing call site reads unchanged. See
// internal/runident for what each field means.
type RunIdentityValue = runident.Identity

// WithRunIdentity attaches the current run's identity to ctx; see runident.With.
func WithRunIdentity(ctx context.Context, ident RunIdentityValue) context.Context {
	return runident.With(ctx, ident)
}

// RunIdentity returns the current run's identity from ctx, or the zero value
// if none is attached; see runident.From.
func RunIdentity(ctx context.Context) RunIdentityValue {
	return runident.From(ctx)
}

// RunOverridesValue carries a run's own override record DOWN the spawn tree,
// together with the identity of the definition it was authored against.
//
// The identity travels with the record because the record alone is not enough
// to know whether a child may use it: an override names a model valid for ONE
// definition's declared set, and a different agent has a different set. So only
// a child of the SAME definition takes it (RFC DC D9) — across definitions it
// could name a model that agent may not use, and a cheap summariser child
// silently inheriting a frontier model is a cost decision nobody made. This
// keeps the overrides coherent with sampling, compaction and context, which
// also flow WITHIN a definition and stop at its boundary.
type RunOverridesValue struct {
	// Record is the parent's configuration record, opaque here — internal/tools
	// cannot name the shape without importing the HTTP layer.
	Record []byte

	// DefID is the substrate def_id the parent run was pinned to. Empty for a
	// STATIC (yaml) agent, which has no def row.
	DefID string

	// AgentName is the parent's agent name, and the identity fallback for a
	// static agent. Named explicitly rather than left implicit: "same
	// definition" meaning "same row" for one class of agent and "same name" for
	// another is the kind of asymmetry that surfaces as a bug report.
	AgentName string

	// RunID is the run Record belongs to. A spawn reads that run's record as
	// it is then, so a child inherits what a retune set on its parent since
	// the parent started; Record is what the parent started with, used when
	// the stored record cannot be read.
	RunID string
}

// SameDefinitionAs reports whether a child spawning as (defID, name) is the
// same definition this override was authored against.
//
// A def_id match on BOTH sides is exact and wins. Otherwise it falls back to
// the agent NAME.
//
// The fallback is not the edge case RFC DC assumed. D9 says identity is
// runs.agent_def_id and is therefore "exact rather than heuristic", naming
// static yaml agents as the one exception — but a TOP-LEVEL run carries no
// def_id at all (RunInput does not pin one; see the comment at the
// emitSystemPromptEvent call site). So the commonest shape by far — a top-level
// parent spawning a child of the same agent — has a def_id on the child and
// none on the parent, and an id-only comparison would refuse to inherit in
// exactly the case the feature is for.
//
// Comparing names there is sound because RE-VALIDATION is the real guard: a
// name that now resolves to a promoted definition still has its override
// checked against that definition's declared set at spawn, and is dropped if it
// no longer fits. Identity decides whether to OFFER the override; validation
// decides whether it may be used.
func (v RunOverridesValue) SameDefinitionAs(defID, name string) bool {
	if v.DefID != "" && defID != "" {
		return v.DefID == defID
	}
	return v.AgentName != "" && v.AgentName == name
}

// HasRunIdentity reports whether ctx belongs to a RUN at all, as opposed to
// carrying an empty identity; see runident.Has.
func HasRunIdentity(ctx context.Context) bool {
	return runident.Has(ctx)
}

type ctxKeyMCPDiscovery struct{}

// WithMCPDiscovery marks ctx as an MCP discovery handshake — initialize and
// tools/list made at boot, at run start, or by an MCP server definition's
// create, fork and rediscover, to learn a server's tools. It carries the
// tenant, so the pool dials the tenant's server, but it is not a request a run
// makes: it goes without a credential that does not resolve, instead of being
// refused for it. A tool call is never made under this marker.
//
// The list it fetches is shown to the whole tenant, so a stored credential
// ($cred:, $oauth:, $ghapp:) resolves for it at tenant scope only, whoever is
// on ctx (RFC IJ): a user's or an agent's own would show their list to
// everyone.
//
// A per-run credential is sent only by a run whose identity holds it, or a run
// being created: its own credentials, handed over with
// WithMCPDiscoveryCredentials, are used when its identity holds none yet. What
// the server lists for that one run is then shown to the whole tenant, as a
// server that takes only per-run credentials could not be listed otherwise.
func WithMCPDiscovery(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxKeyMCPDiscovery{}, true)
}

// IsMCPDiscovery reports whether ctx is an MCP discovery handshake
// (WithMCPDiscovery).
func IsMCPDiscovery(ctx context.Context) bool {
	v, _ := ctx.Value(ctxKeyMCPDiscovery{}).(bool)
	return v
}

type ctxKeyMCPDiscoveryCredentials struct{}

// MCPDiscoveryCredentials are the per-run secrets of a run that is being
// created, for its run-start discovery handshake only.
type MCPDiscoveryCredentials struct {
	UserBearer      string
	UserCredentials map[string]string
}

// WithMCPDiscoveryCredentials hands a run's own bearer and named credentials
// to its run-start discovery handshake. A top-level run lists its tools before
// its RunIdentity is stamped, so without this a server that authenticates
// tools/list with ${run.credentials.<name>} gets no header, refuses the
// handshake, and the run starts with none of its tools — until some sub-agent,
// which discovers on its parent's credentialed ctx, has warmed the pool.
//
// Only the discovery handshake reads it (see mcp.discoveryCtx), and only when
// the identity on ctx carries no credentials of its own. Nothing else sees it:
// stamping a partial RunIdentity here instead would change what every other
// ctx reader (client-tools key, refusal rule) takes this ctx to be.
func WithMCPDiscoveryCredentials(ctx context.Context, bearer string, creds map[string]string) context.Context {
	if bearer == "" && len(creds) == 0 {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyMCPDiscoveryCredentials{}, MCPDiscoveryCredentials{UserBearer: bearer, UserCredentials: creds})
}

// MCPDiscoveryCredentialsFrom returns what WithMCPDiscoveryCredentials put on
// ctx.
func MCPDiscoveryCredentialsFrom(ctx context.Context) (MCPDiscoveryCredentials, bool) {
	v, ok := ctx.Value(ctxKeyMCPDiscoveryCredentials{}).(MCPDiscoveryCredentials)
	return v, ok
}

// MCPDiscoveryFailure is an MCP server the run's agent names whose tools could
// not be listed at run start, so the run goes without them. It is shown to
// whoever can read the run: it holds the server's name and a fixed reason
// code with its advice, never a URL, a header, a credential or the server's
// own words.
type MCPDiscoveryFailure struct {
	// Tool is the server's tools as an agent names them, mcp__<server>__*.
	Tool string
	// Message names the server, the reason code and what to do.
	Message string
}

// ConfineIsolatedScope enforces the RFC BX P2b data-scope confinement for an
// ISOLATED run (RunIdentity(ctx).Isolated — set from a substrate:user principal
// at run-start, never from a wire/body/model field). An isolated member may
// address only its OWN user/agent scope; the tenant-SHARED (MemoryScopeTenant)
// and cross-tenant GLOBAL (MemoryScopeGlobal) keyspaces are refused for both
// read and write. The scope-resolution path of each data tool (Memory / Channel
// / Document / Path) calls this and surfaces the returned error as a tool_result
// (never a panic). A non-isolated run (the default) is unaffected.
//
// First cut is STRICT: tenant AND global are refused outright. Using bundled
// agents/skills is unaffected — those are run DEFINITIONS, not scoped tool data.
// A future refinement may allow READ-ONLY global/bundled access for an isolated
// member; that is intentionally NOT implemented here.
func ConfineIsolatedScope(ctx context.Context, scope store.MemoryScope) error {
	if RunIdentity(ctx).Isolated && (scope == store.MemoryScopeTenant || scope == store.MemoryScopeGlobal) {
		return fmt.Errorf("isolated user: access to the shared %q scope is not permitted", scope)
	}
	return nil
}

// ctxKeyAgentName is the context key under which the runtime stores the
// yaml-declared agent name (e.g. "qa-agent", "company-researcher"). The
// Memory tool reads this to resolve the `agent` scope_id; other future
// tools that need to namespace state by agent can use it the same way.
type ctxKeyAgentName struct{}

// WithAgentName attaches the agent's yaml-declared name to ctx.
// loop.Run threads opts.AgentName through, but ctx-level access lets
// tools read it without plumbing the value through every Execute
// signature. Empty string is acceptable — tools that need the value
// must validate.
func WithAgentName(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, ctxKeyAgentName{}, name)
}

// AgentName returns the yaml-declared agent name from ctx, or empty
// string if not attached.
func AgentName(ctx context.Context) string {
	v, _ := ctx.Value(ctxKeyAgentName{}).(string)
	return v
}

// MemoryPolicyValue is the per-agent Memory access policy.
//
//   - AllowedScopes is the yaml `memory_scopes` allowlist; an empty
//     slice means the agent has NO Memory access (the tool itself
//     must already be in tools for the agent to even call it,
//     but the scope allowlist is a second gate that lets operators
//     grant Memory:read-only on `user` while withholding `agent`).
//   - QuotaBytes is the yaml `memory_quota_bytes` override; 0 falls
//     back to the global LOOMCYCLE_MEMORY_MAX_SCOPE_BYTES default.
//   - Backend is the resolved per-agent `memory_backend` NAME (RFC I
//     MR-3b); "" routes to the operator-default backend. The name is
//     operator-resolved from agent config — never model-supplied, same
//     trust posture as AllowedScopes.
type MemoryPolicyValue struct {
	AllowedScopes []string
	// ReadOnlyScopes are the AllowedScopes this run may read but not write:
	// the originating caller's access lists do not let it write
	// memory:<scope> (RFC EY §3.7). The Memory tool refuses every mutating op
	// on them. Server-derived at run start, like AllowedScopes; empty for a
	// run with no access lists.
	ReadOnlyScopes []string
	QuotaBytes     int
	Backend        string
	// Consolidation is the RFC BL P2 `memory_consolidation` grant — it gates the
	// Memory tool's consolidation control ops (cursor lease/advance, pending
	// drain/ack, supersede) SEPARATELY from AllowedScopes. Default-deny: false
	// (the zero value) refuses those ops even when the scope is allowed. Sourced
	// operator-side from the agent def — never model-supplied, same trust posture
	// as AllowedScopes.
	Consolidation bool
	// RecallIncludeTurns is the RFC DF `recall_include_turns` grant: recall attaches
	// each fact's originating turn for this agent without the model requesting it.
	// Operator-resolved from the agent def — never model-supplied, same posture as
	// AllowedScopes.
	RecallIncludeTurns bool

	// RecallAttachTraces is the `recall_attach_traces` grant: recall ALSO runs the
	// question-anchored trace search and returns those turns as their own block.
	// Distinct from RecallIncludeTurns, which attaches the turn each recalled FACT
	// came from — fact-anchored retrieval can only return turns some fact was already
	// extracted from, and the 24-point gap between the two routes on a cloud reader is
	// exactly the turns the extractor passed over.
	RecallAttachTraces bool

	// Rerank is the agent's `memory_rerank` block: its document searches are
	// reordered by the operator's memory.reranker. nil = off. Operator-resolved
	// from the agent def — never model-supplied, and there is no tool parameter.
	Rerank *config.MemoryRerank

	// Units is the agent's `memory_units`: false makes its searches ignore
	// Document derived search units. nil (unset) USES them wherever an operator
	// generated them. Operator-resolved from the agent def, like the rest.
	Units *bool
}

// SqlMemPolicyValue is the per-agent SQL Memory access policy.
//
//   - AllowedScopes is the yaml `sql_scopes` allowlist {agent,user,run}. An
//     empty slice means the agent has NO SQL access — the DEFAULT-DENY
//     invariant (the Memory tool must be in tools for the agent to
//     call it at all, but the scope allowlist is a second, SQL-specific gate).
//   - QuotaBytes is the yaml `sql_quota_bytes` override; 0 falls back to the
//     global LOOMCYCLE_SQLMEM_QUOTA_BYTES default.
//
// Same trust posture as MemoryPolicyValue: operator-resolved from agent
// config, never model-supplied. The model picks the scope; the operator
// decides which scopes exist.
type SqlMemPolicyValue struct {
	AllowedScopes []string
	// ReadOnlyScopes are the AllowedScopes the caller's access lists do not
	// let this run write (sqlmem:<scope>): sql_query still runs there,
	// sql_exec and sql_begin do not. See MemoryPolicyValue.ReadOnlyScopes.
	ReadOnlyScopes []string
	// DefineDeniedScopes are the AllowedScopes where the caller may not run
	// CREATE, ALTER or DROP (the sqlmem `define` verb, RFC HN §3.3); writing
	// data there is still governed by ReadOnlyScopes. A deny list, so a policy
	// built without it (a run with LOOMCYCLE_SQLMEM_DEFINE_IN_RUNS off) defines
	// as before.
	DefineDeniedScopes []string
	QuotaBytes         int
}

// WritableScopes is AllowedScopes without ReadOnlyScopes: where a write may
// land. A scope the run holds only for reading is no grant to write.
func (p MemoryPolicyValue) WritableScopes() []string {
	return withoutScopes(p.AllowedScopes, p.ReadOnlyScopes)
}

// WritableScopes is AllowedScopes without ReadOnlyScopes.
func (p SqlMemPolicyValue) WritableScopes() []string {
	return withoutScopes(p.AllowedScopes, p.ReadOnlyScopes)
}

func withoutScopes(all, drop []string) []string {
	if len(drop) == 0 {
		return all
	}
	out := make([]string, 0, len(all))
	for _, s := range all {
		if !slices.Contains(drop, s) {
			out = append(out, s)
		}
	}
	return out
}

// CoreBlocksPolicyValue carries the resolved core memory blocks that apply to
// the current run. Blocks is operator-resolved from agent config (own +
// inherited) — never model-supplied, same trust posture as MemoryPolicyValue.
type CoreBlocksPolicyValue struct {
	Blocks []config.CoreBlock
}

// ChannelPolicyValue is the per-agent Channel access policy.
//
//   - Publish is the operator-yaml `channels.publish` allowlist —
//     channel names (with optional trailing "/*" wildcard) the agent
//     may post to.
//   - Subscribe is the matching allowlist for subscribe / peek / ack.
//   - Listen is the agent's `channels.listen` allowlist (RFC HL §1): the
//     channels a run may listen to, whose messages may start its turns.
//   - Channels is a snapshot of the operator's `channels:` block,
//     keyed by channel name. Carries per-channel defaults (scope,
//     default_ttl, max_messages, semantic) so the tool layer can
//     resolve them without round-tripping through config.
//
// Empty Publish / Subscribe means "no channel access on that side"
// — the tool returns a typed refusal with the allowlist enumerated.
//
// A NAME IS NOT A PATTERN. The matcher supports an exact name and a trailing
// "/*" prefix, and nothing else — a bare "*" in an allowlist is just a channel
// literally called "*", so it matches no real channel at all. An unrestricted
// plane therefore says so with AllPublish / AllSubscribe rather than with a
// string, because a string that LOOKS like a wildcard and grants nothing is a
// capability that silently disappears.
type ChannelPolicyValue struct {
	Publish   []string
	Subscribe []string
	Listen    []string
	Channels  map[string]ChannelDef

	// AllPublish / AllSubscribe lift the allowlist entirely for that side.
	//
	// Set ONLY by the operator/admin planes that genuinely hold every channel —
	// the per-tenant MCP session, the gRPC substrate surface, the HTTP
	// substrate-admin surface. It is an explicit discriminator rather than a
	// sentinel value in the list precisely so a future reader cannot mistake
	// one for the other, and so no operator-authored yaml can ever produce it:
	// the field has no config path.
	//
	// There is no AllListen: only a run listens, so no plane holds them all.
	AllPublish   bool
	AllSubscribe bool
}

// GrantsFor returns one side's allowlist and whether that side is unrestricted.
// Callers ask the policy rather than reaching for the field, so the "or the
// plane holds everything" half can never be forgotten at one of the sites.
// An unknown side grants nothing — the closed default.
func (p ChannelPolicyValue) GrantsFor(side string) (all bool, allowlist []string) {
	switch side {
	case "publish":
		return p.AllPublish, p.Publish
	case "subscribe":
		return p.AllSubscribe, p.Subscribe
	case "listen":
		return false, p.Listen
	}
	return false, nil
}

// ChannelDef mirrors config.Channel for the tool layer. Lives here
// (not in config) so the dependency arrow stays internal/config →
// internal/tools, not the reverse.
type ChannelDef struct {
	Name        string
	Scope       string // "agent" | "user" | "global"
	DefaultTTL  int    // seconds; 0 = no default
	MaxMessages int    // 0 = unbounded (overflow trim disabled)
	Semantic    string // "queue" | "broadcast" (informational; storage shape identical)
	// v0.8.6: when "system", agent publishes are refused; only the
	// internal Go publisher and the admin endpoint may write. Empty =
	// agents may publish (ACL permitting).
	Publisher string
	// Hold makes the channel a breakpoint: a publish is stored but not
	// delivered or notified until a release. See store.ChannelHeldVisibleAt
	// for how a held message is marked.
	Hold bool
	// Hooked: the channel carries hooks, which decide each message published
	// to it before any reader sees it.
	Hooked bool
}

// InterruptionPolicyValue is the per-agent Interruption access
// policy (v0.8.16). Default-deny: an absent block means Enabled is
// false and every Interruption op returns is_error with a clear
// "not enabled" message.
//
//   - Enabled gates the tool entirely. False → tool returns is_error
//     on every op.
//   - Kinds is the allowlist of interrupt kinds this agent may
//     create. v0.8.16 supports only "question"; future "pause" /
//     "wait_until" / "approval" will land here as additive opt-ins.
//     Empty means default (["question"]) when Enabled=true.
//   - MaxPending caps the number of pending interrupts this run may
//     hold simultaneously. 0 = use the operator's global default
//     (LOOMCYCLE_INTERRUPTION_MAX_PENDING_PER_RUN).
type InterruptionPolicyValue struct {
	Enabled    bool
	Kinds      []string
	MaxPending int
}

// InterruptionPolicyHolder is a run's interruption policy that may change
// while the run is going: a retune of a parked run takes effect at its next
// operator turn, long after the loop's ctx was built. The ctx cannot be
// replaced mid-run — it is threaded by value through the loop and into every
// tool call — so the run's policy carries this holder (RunPolicy.Interruption)
// and the server swaps what it holds. Safe for concurrent use: parallel tool
// calls read while the server writes.
type InterruptionPolicyHolder struct {
	p atomic.Pointer[InterruptionPolicyValue]
}

// NewInterruptionPolicyHolder returns a holder starting at p.
func NewInterruptionPolicyHolder(p InterruptionPolicyValue) *InterruptionPolicyHolder {
	h := &InterruptionPolicyHolder{}
	h.Store(p)
	return h
}

// Load returns the current policy; a nil holder grants nothing.
func (h *InterruptionPolicyHolder) Load() InterruptionPolicyValue {
	if h == nil {
		return InterruptionPolicyValue{}
	}
	if p := h.p.Load(); p != nil {
		return *p
	}
	return InterruptionPolicyValue{}
}

// Store replaces the policy every later Load sees.
func (h *InterruptionPolicyHolder) Store(p InterruptionPolicyValue) {
	h.p.Store(&p)
}

// ctxKeyDispatcher is the context key carrying the run's tool
// dispatcher (v0.8.16). The Interruption tool's mcp_server delivery
// backend uses this to call the consumer's `mcp__<name>__ask` tool
// without re-implementing dispatch + retry + bearer substitution.
//
// Nil-safe — the helper Dispatcher(ctx) returns nil when no
// dispatcher is attached; the Interruption tool falls back to its
// webui code path when the operator config requests
// mcp_server:<name> but no dispatcher is available.
type ctxKeyDispatcher struct{}

// WithDispatcher attaches the run's Dispatcher to ctx. Called at run
// start in the HTTP server (same locations as WithRunID /
// WithRunIdentity).
type ctxKeyUnauthenticatedOperator struct{}

// WithUnauthenticatedOperator marks ctx as the operator's own off-run call on a
// surface with NO authentication: open mode (no bearer configured) on HTTP or
// gRPC, and the in-process stdio `loomcycle mcp`. Whoever reaches those is the
// operator — there is no lesser principal to tell apart — so the def tools treat
// such a call as having operator authority, like substrate:admin.
//
// Distinct from the caller tier on purpose (WithCallerTier): TierOperatorPlane
// is on a tenant operator's off-run call too, so reading admin authority off it
// would make every tenant token an admin. Stamp this one ONLY where no principal can
// exist; never on a run, a sub-agent, or a trigger-fired context. Readers must
// still check that no auth.Principal is on ctx (see the builtin
// callerHasOperatorAuthority), so a marker that leaked onto an authenticated
// call grants nothing.
func WithUnauthenticatedOperator(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxKeyUnauthenticatedOperator{}, true)
}

// WithoutUnauthenticatedOperator takes the marker off ctx, whatever an ancestor
// stamped: a run started from an operator plane's ctx is an agent, not the
// operator (see WithCallerTier and TierRun).
func WithoutUnauthenticatedOperator(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxKeyUnauthenticatedOperator{}, false)
}

// IsUnauthenticatedOperator reports whether ctx carries the marker above.
func IsUnauthenticatedOperator(ctx context.Context) bool {
	v, _ := ctx.Value(ctxKeyUnauthenticatedOperator{}).(bool)
	return v
}

func WithDispatcher(ctx context.Context, d *Dispatcher) context.Context {
	if d == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyDispatcher{}, d)
}

// DispatcherFromCtx returns the run's Dispatcher from ctx, or nil
// when none was attached.
func DispatcherFromCtx(ctx context.Context) *Dispatcher {
	v, _ := ctx.Value(ctxKeyDispatcher{}).(*Dispatcher)
	return v
}

// WithRunID attaches the run's store row ID to ctx; see runident.WithRunID.
func WithRunID(ctx context.Context, runID string) context.Context {
	return runident.WithRunID(ctx, runID)
}

// RunID returns the run row ID from ctx, or "" when unset; see runident.RunID.
func RunID(ctx context.Context) string {
	return runident.RunID(ctx)
}

type ctxKeyParentRunID struct{}

// WithParentRunID attaches the id of the run that spawned this one — set where
// a sub-run is prepared, from the parent's own run id. Tool-use hooks report it
// so a hook can tell a sub-agent's calls from its parent's.
func WithParentRunID(ctx context.Context, runID string) context.Context {
	if runID == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyParentRunID{}, runID)
}

// ParentRunID returns the spawning run's id, or "" for a top-level run.
func ParentRunID(ctx context.Context) string {
	v, _ := ctx.Value(ctxKeyParentRunID{}).(string)
	return v
}

type ctxKeyHookedExecute struct{}

// HookedExecuteFunc runs one tool the way the loop runs a model's tool call:
// through the run's tool-use hooks.
type HookedExecuteFunc func(ctx context.Context, name string, input json.RawMessage) Result

// WithHookedExecute attaches the run's hooked executor. The loop sets it for
// every tool call it dispatches.
func WithHookedExecute(ctx context.Context, fn HookedExecuteFunc) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyHookedExecute{}, fn)
}

type ctxKeyHookPreCheck struct{}

// HookPreCheckFunc asks the run's pre-hooks about a call another tool makes
// on the model's behalf WITHOUT running the named tool: ok is false, with the
// refusal, when a hook denied the call or rewrote its input (which the caller,
// not being that tool, cannot honour).
type HookPreCheckFunc func(ctx context.Context, name string, input json.RawMessage) (Result, bool)

// WithHookPreCheck attaches the run's pre-hook check. The loop sets it beside
// the hooked executor for every tool call it dispatches.
func WithHookPreCheck(ctx context.Context, fn HookPreCheckFunc) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyHookPreCheck{}, fn)
}

// HookPreCheck runs the run's pre-hooks for a call to name with input, for a
// tool that reaches that tool's effect itself (the Crypto tool reading or
// writing a file, a memory key or a chunk): a path no hook could otherwise
// see. With no check on ctx (no hooks wired) the call is allowed.
func HookPreCheck(ctx context.Context, name string, input json.RawMessage) (Result, bool) {
	if fn, ok := ctx.Value(ctxKeyHookPreCheck{}).(HookPreCheckFunc); ok && fn != nil {
		return fn(ctx, name, input)
	}
	return Result{}, true
}

// WithoutHookedExecute clears the run's hooked executor: ExecuteHooked on the
// returned ctx is the plain dispatch. A hook's own tool calls use it. A call a
// hook makes never goes back through the hooks — through them it would reach
// the same hook again, which would make the same call, without end.
// (WithHookedExecute cannot do this: a nil fn leaves ctx unchanged.)
func WithoutHookedExecute(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxKeyHookedExecute{}, HookedExecuteFunc(nil))
}

// ExecuteHooked runs a tool on the model's behalf from INSIDE another tool —
// the Interruption tool delivering a question through a consumer's tool, say.
// It goes through the run's tool-use hooks like any call the model makes; a
// tool that called the dispatcher directly would be a path no hook could see.
// Without a hooked executor on ctx (no hooks wired), it is d.Execute.
func ExecuteHooked(ctx context.Context, d *Dispatcher, name string, input json.RawMessage) Result {
	// A tool running another for a program's call holds it to the program's
	// grant (RFC IO); the run's hooks alone would let it through.
	if r, refused := AppNestedRefusal(ctx, name, input); refused {
		return r
	}
	if fn, ok := ctx.Value(ctxKeyHookedExecute{}).(HookedExecuteFunc); ok && fn != nil {
		return fn(ctx, name, input)
	}
	return d.Execute(ctx, name, input)
}

// ctxKeyToolUseID carries the current tool call's tool_use id (RFC X Phase 3).
// The loop stamps it before dispatching each tool so a tool (the Agent tool's
// parallel_spawn) can tag its spawn-ledger events with the parent tool_use id,
// letting the resume reconcile match the ledger to the dangling tool_use.
type ctxKeyToolUseID struct{}

// WithToolUseID attaches the dispatching tool call's tool_use id to ctx.
func WithToolUseID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyToolUseID{}, id)
}

// ToolUseID returns the current tool call's tool_use id, or "" when unset.
func ToolUseID(ctx context.Context) string {
	v, _ := ctx.Value(ctxKeyToolUseID{}).(string)
	return v
}

// ctxKeyChildRunID carries the run id a poll-mode child was handed out under
// before its run row existed: the sub-run runner creates the child's run with
// it. The runner clears it on the child's own ctx, so the child's children
// never inherit it.
type ctxKeyChildRunID struct{}

// WithChildRunID attaches the id the next sub-run created from ctx must use.
func WithChildRunID(ctx context.Context, runID string) context.Context {
	return context.WithValue(ctx, ctxKeyChildRunID{}, runID)
}

// ChildRunID is the id set by WithChildRunID, or "".
func ChildRunID(ctx context.Context) string {
	v, _ := ctx.Value(ctxKeyChildRunID{}).(string)
	return v
}

// PauseGate is the minimal pause-park surface a tool needs (RFC X Phase 3).
// The Agent tool's parallel_spawn uses it to PARK the fan-out parent run while
// it's blocked awaiting children (the loop's own top-of-iteration park is
// unreachable mid-tool-call). The concrete implementation lives in the HTTP
// server (internal/api/http) and is threaded in via ctx; this interface keeps
// the tools package free of a pause/server import. It is a superset of the
// loop's PauseGate (adds PauseCh) so the same concrete value satisfies both.
type PauseGate interface {
	// PauseRequested reports whether the runtime is pausing/paused.
	PauseRequested() bool
	// PauseCh returns the channel closed when a pause is declared (re-fetch
	// each cycle — a fresh channel is allocated on Resume).
	PauseCh() <-chan struct{}
	// Park persists pause_state=paused for this run, blocks until Resume (or
	// ctx cancel), then restores pause_state=running. Returns ctx.Err() on
	// cancel, nil on a clean resume.
	Park(ctx context.Context) error
}

// ctxKeyPauseGate carries the run's PauseGate so a tool can cooperatively park
// while blocked (RFC X Phase 3). Stashed by the server at run dispatch.
type ctxKeyPauseGate struct{}

// WithPauseGate attaches the run's PauseGate to ctx. nil gate is a no-op.
func WithPauseGate(ctx context.Context, g PauseGate) context.Context {
	if g == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyPauseGate{}, g)
}

// PauseGateFromContext returns the run's PauseGate, or nil when unset.
func PauseGateFromContext(ctx context.Context) PauseGate {
	g, _ := ctx.Value(ctxKeyPauseGate{}).(PauseGate)
	return g
}

// SteerSignal reports input waiting for the run — an operator's turn, a
// compaction, a delivery from a channel it listens to — that the loop takes at
// its next iteration boundary. A tool that blocks inside the run (Context
// op=wait, RFC II) watches it to end early; it never takes the input. The
// concrete value is *steer.Signal, threaded in via ctx as the pause gate is.
type SteerSignal interface {
	// InputWatch returns a channel closed when input next arrives (nil: never)
	// and whether input is already waiting.
	InputWatch() (arrived <-chan struct{}, waiting bool)
	// NoteWaitEnded is called by a tool that stopped waiting for that input.
	// TakeWaitEnded reports whether one did since it was last asked: the
	// stateful loop holds an interactive run's input for its park, and must
	// hand it over at once when a wait was ended for it.
	NoteWaitEnded()
	TakeWaitEnded() bool
}

type ctxKeySteerSignal struct{}

// WithSteerSignal attaches the run's SteerSignal to ctx. A nil signal is
// stored too: a sub-agent's ctx descends from its parent's tool call, and
// must not see the parent's input as its own.
func WithSteerSignal(ctx context.Context, s SteerSignal) context.Context {
	return context.WithValue(ctx, ctxKeySteerSignal{}, s)
}

// SteerSignalFromContext returns the run's SteerSignal, or nil when unset.
func SteerSignalFromContext(ctx context.Context) SteerSignal {
	s, _ := ctx.Value(ctxKeySteerSignal{}).(SteerSignal)
	return s
}

type ctxKeyPersonWait struct{}

// WithPersonWait attaches what a tool calls, through PersonWaitBegins, as it
// starts to wait for a person: the run then lends its run slot. begins returns
// what the tool calls as the wait ends. The loop
// stamps it on every tool call; nil is stored too, so a sub-agent's or a
// walk's call never lends the slot of the run above it.
func WithPersonWait(ctx context.Context, begins func() func()) context.Context {
	return context.WithValue(ctx, ctxKeyPersonWait{}, begins)
}

// PersonWaitBegins tells the run that this tool call now does nothing but wait
// for a person, until it calls ends, once. Call both on the tool call's own
// goroutine. The slot comes back after the call returns, so a caller computes
// nothing heavy after its wait.
func PersonWaitBegins(ctx context.Context) (ends func()) {
	if begins, _ := ctx.Value(ctxKeyPersonWait{}).(func() func()); begins != nil {
		return begins()
	}
	return func() {}
}

// --- Compaction (context-compaction v2) ----------------------------------

type ctxKeyCompactRequest struct{}

// WithCompactRequest stashes a "compact requested" flag on ctx so a tool
// (Context op=compact) can ask the loop to compact at its next iteration
// boundary. The loop allocates the flag + checks/clears it; the tool only sets
// it. nil flag is a no-op (no loop is listening).
func WithCompactRequest(ctx context.Context, flag *atomic.Bool) context.Context {
	if flag == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyCompactRequest{}, flag)
}

// CompactRequest returns the compact-request flag, or nil when unset (the
// op=compact tool then reports compaction isn't available for this run).
func CompactRequest(ctx context.Context) *atomic.Bool {
	v, _ := ctx.Value(ctxKeyCompactRequest{}).(*atomic.Bool)
	return v
}

// --- Eviction of tool results (RFC JN) -----------------------------------

// ContextItem is one tool result in the run's context, as Context
// op=context_items lists it.
type ContextItem struct {
	// Handle names the result to Context op=evict. It is derived from the
	// tool_use id, so it is the same after a resume.
	Handle string `json:"handle"`
	// Tool is the tool that produced the result.
	Tool string `json:"tool"`
	// Input is a one-line summary of the call's input.
	Input string `json:"input,omitempty"`
	// Chars is the size of the result's text now in context.
	Chars int `json:"chars"`
	// Images is how many pictures the result carries; they count toward its
	// place in the list, and an eviction drops them.
	Images int `json:"images,omitempty"`
	// CallsAgo is how many model calls ago the result entered the context.
	CallsAgo int `json:"calls_ago"`
	// Evicted is true once the text is a stub; Pending while an eviction is
	// requested and not yet applied.
	Evicted bool `json:"evicted,omitempty"`
	Pending bool `json:"pending,omitempty"`
}

// EvictOutcome is the answer to one eviction request.
type EvictOutcome struct {
	// Accepted are the handles whose eviction was taken; Applied says whether
	// the text is replaced before the next model call or at a later moment.
	Accepted []string `json:"accepted"`
	Applied  string   `json:"applied"` // "next_call" | "deferred"
	// AlreadyEvicted and Unknown are handles that needed nothing or named no
	// result in the context.
	AlreadyEvicted []string `json:"already_evicted,omitempty"`
	Unknown        []string `json:"unknown,omitempty"`
	// TooSmall are handles not taken because the stub would be no shorter than
	// the result, which carries no picture either.
	TooSmall []string `json:"too_small,omitempty"`
	// Chars is what the accepted evictions free: the text less its stubs.
	Chars int `json:"chars"`
}

// EvictStats is what Context op=self reports about evictions in the run.
type EvictStats struct {
	EvictedResults int `json:"evicted_results"`
	EvictedChars   int `json:"evicted_chars"`
	PendingResults int `json:"pending_results"`
	// EvictableChars is the text of tool results still in context in full.
	EvictableChars int `json:"evictable_chars"`
}

// ContextEvictor is the loop's side of Context op=context_items and op=evict.
// The loop puts one on ctx for a run whose agent holds the `context.evict`
// grant; the tool only reads and asks. Safe to call from tools running in
// parallel within one tool round.
type ContextEvictor interface {
	// Items lists the tool results in the run's context, largest first, at
	// most limit (0 = a default the loop picks).
	Items(limit int) []ContextItem
	// Request asks for the named results to be evicted. now forces the text
	// out before the next model call whatever the provider.
	Request(handles []string, reason string, now bool) EvictOutcome
	// Stats reports the run's evictions so far.
	Stats() EvictStats
}

// ReadOnlyCaller is a tool that can say whether one of its calls only reads.
// The loop asks it before taking a newer result of a repeated call as the
// replacement of the earlier one (context.evict.duplicates_changed): that
// holds for a read of state, never for a call that acts. A tool without it is
// taken to write.
type ReadOnlyCaller interface {
	CallReadsOnly(input json.RawMessage) bool
}

type ctxKeyContextEvictor struct{}

// WithContextEvictor puts the run's evictor on ctx.
//
// A nil evictor is STORED, not skipped: a sub-agent's ctx descends from its
// parent's tool call, so skipping would leave the parent's evictor in reach of
// a child, which could then evict from the parent's context without holding
// the grant itself. Every loop stamps its own value, nil included. Pass a
// literal nil, never a nil pointer of a concrete type (that would be a non-nil
// interface).
func WithContextEvictor(ctx context.Context, e ContextEvictor) context.Context {
	return context.WithValue(ctx, ctxKeyContextEvictor{}, e)
}

// ContextEvictorOf returns the run's evictor, or nil when the agent does not
// hold the grant or no loop is listening.
func ContextEvictorOf(ctx context.Context) ContextEvictor {
	e, _ := ctx.Value(ctxKeyContextEvictor{}).(ContextEvictor)
	return e
}

// LoadedSkill is a skill whose text a Skill op=invoke put into the run's
// context and that is still there in full.
type LoadedSkill struct {
	Name string `json:"name"`
	// Chars is the text of the skill in context; a skill loaded twice counts
	// both copies.
	Chars int `json:"chars"`
	// UnloadPending: an unload was asked for and the text is not replaced yet.
	UnloadPending bool `json:"unload_pending,omitempty"`
}

// SkillUnloadOutcome is the answer to one Skill op=unload.
type SkillUnloadOutcome struct {
	// Results is how many loaded copies the request took, Chars what they
	// free (the text less the notes left in its place), and Applied whether
	// the text is replaced before the next model call or at a later moment
	// ("next_call" | "deferred", as EvictOutcome.Applied).
	Results int
	Chars   int
	Applied string
	// Pending: copies an earlier request already holds, still in context. A
	// request for now takes those again, so it leaves none.
	Pending int
	// TooSmall: copies left alone because the note would be no shorter.
	TooSmall int
}

// SkillUnloader is the loop's side of Skill op=unload and of the loaded marks
// in Skill op=list (RFC JN). The loop puts one on ctx for every run that holds
// the Skill tool and sends its tool results to a model; it needs no
// `context.evict` grant, because it reaches only the results of the run's own
// Skill calls. Safe to call from tools running in parallel.
type SkillUnloader interface {
	LoadedSkills() []LoadedSkill
	// UnloadSkill asks for every loaded copy of the skill to be replaced. now
	// forces the text out before the next model call whatever the provider.
	UnloadSkill(name string, now bool) SkillUnloadOutcome
}

type ctxKeySkillUnloader struct{}

// WithSkillUnloader puts the run's unloader on ctx. A nil one is stored, not
// skipped, for the reason WithContextEvictor gives: a child must not reach its
// parent's context.
func WithSkillUnloader(ctx context.Context, u SkillUnloader) context.Context {
	return context.WithValue(ctx, ctxKeySkillUnloader{}, u)
}

// SkillUnloaderOf returns the run's unloader, or nil when the run keeps no
// tool-result history a skill could be taken out of.
func SkillUnloaderOf(ctx context.Context) SkillUnloader {
	u, _ := ctx.Value(ctxKeySkillUnloader{}).(SkillUnloader)
	return u
}

type ctxKeyExecState struct{}

// ExecStateHolder holds the live structured execution state Σ of an L2 stateful
// run (RFC CR `context.mode: stateful`). The loop re-points Sigma each step
// before dispatching an action, so a stateful agent that names `Context` as its
// action (op=state) reads the current state. A pointer holder (not the map
// directly) so the loop can swap Σ wholesale each step without re-stamping ctx.
type ExecStateHolder struct{ Sigma map[string]any }

// WithExecutionState attaches the live-Σ holder to ctx. nil is a no-op.
func WithExecutionState(ctx context.Context, h *ExecStateHolder) context.Context {
	if h == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyExecState{}, h)
}

// ExecutionState returns the live-Σ holder, or nil when the run is not stateful.
func ExecutionState(ctx context.Context) *ExecStateHolder {
	h, _ := ctx.Value(ctxKeyExecState{}).(*ExecStateHolder)
	return h
}

// UntrustedInput is one piece of text a parent hands its child as DATA: the
// Agent tool's `untrusted` field on a spawn. It reaches the child's first user
// turn as an untrusted-block, after the prompt, and never as instructions.
type UntrustedInput struct {
	Text string `json:"text"`
	// Kind labels the block's tag; one the runtime does not know becomes
	// "untrusted" where the block is rendered.
	Kind string `json:"kind,omitempty"`
}

// ChildOutcome is what a sub-run reports about how it ended, beyond the text
// and state its runner returns: who it was, how it stopped, what it used. The
// Agent tool asks for it (a spawn with result "object") by placing a pointer
// on the child's ctx; the sub-run fills it in once the run is over. RunID is
// empty when no run was created.
type ChildOutcome struct {
	AgentID, RunID, SessionID string
	// Status is the run's terminal status (completed, failed, cancelled,
	// rejected) and StopReason why its loop stopped.
	Status, StopReason string
	// FinalText is the child's answer as it wrote it, with no attribution line.
	FinalText string
	// Structured is the answer parsed against the child's output_format, when
	// it has one; State a stateful child's final state.
	Structured, State map[string]any
	Usage             providers.Usage
}

type ctxKeyChildOutcome struct{}

// WithChildOutcome places where the next sub-run on this ctx reports its
// outcome. Like WithSpawnUntrusted it ALWAYS sets the value, nil included, and
// the sub-run clears it on its own ctx: left in place, a grandchild would
// write its outcome over its parent's.
func WithChildOutcome(ctx context.Context, out *ChildOutcome) context.Context {
	return context.WithValue(ctx, ctxKeyChildOutcome{}, out)
}

// ChildOutcomeSink returns where this ctx's sub-run reports its outcome, or
// nil when nobody asked.
func ChildOutcomeSink(ctx context.Context) *ChildOutcome {
	out, _ := ctx.Value(ctxKeyChildOutcome{}).(*ChildOutcome)
	return out
}

// ContentMark records that one tool call handed its run content from a
// no-trace run — a sub-agent's answer, read back as the call's result. The
// calling run's model still reads that result; what the run STORES of the
// call is a marker, as a no-trace run stores its own: the child's answer is
// stored nowhere, its parent's transcript included.
type ContentMark struct{ notRetained, notCaptured atomic.Bool }

// NotRetained reports whether the call's result must not be stored. Nil-safe.
func (m *ContentMark) NotRetained() bool { return m != nil && m.notRetained.Load() }

// NotCaptured reports whether the call's result must not be captured on a
// span (a tenant's content capture): it carries a no-trace run's content, or
// the answer of a run whose agent never captures. Stored it may still be.
// Nil-safe.
func (m *ContentMark) NotCaptured() bool {
	return m != nil && (m.notRetained.Load() || m.notCaptured.Load())
}

type ctxKeyContentMark struct{}

// WithContentMark gives one tool call its own mark. A run's tool calls each
// take a new one, so a mark set inside a child's run lands on the child's own
// call and never on its parent's.
func WithContentMark(ctx context.Context) (context.Context, *ContentMark) {
	m := &ContentMark{}
	return context.WithValue(ctx, ctxKeyContentMark{}, m), m
}

// contentNotRetained reports whether the tool call ctx belongs to was marked:
// its result carries a no-trace run's content.
func contentNotRetained(ctx context.Context) bool {
	m, _ := ctx.Value(ctxKeyContentMark{}).(*ContentMark)
	return m.NotRetained()
}

// contentNotCaptured reports whether the tool call ctx belongs to hands back
// content no span may capture (ContentMark.NotCaptured).
func contentNotCaptured(ctx context.Context) bool {
	m, _ := ctx.Value(ctxKeyContentMark{}).(*ContentMark)
	return m.NotCaptured()
}

// MarkContentNotCaptured flags the tool call ctx belongs to: what it hands
// back is the answer of a run whose agent never captures content
// (telemetry.content_capture: never), so the caller's spans must not capture
// it either. Unlike MarkContentNotRetained it changes nothing stored. A no-op
// off a tool call.
func MarkContentNotCaptured(ctx context.Context) {
	if m, _ := ctx.Value(ctxKeyContentMark{}).(*ContentMark); m != nil {
		m.notCaptured.Store(true)
	}
}

// MarkContentNotRetained flags the tool call ctx belongs to: what it hands
// back carries a no-trace run's content. A no-op off a tool call.
func MarkContentNotRetained(ctx context.Context) {
	if m, _ := ctx.Value(ctxKeyContentMark{}).(*ContentMark); m != nil {
		m.notRetained.Store(true)
	}
}

type ctxKeySpawnUntrusted struct{}

// WithSpawnUntrusted carries a spawn's untrusted inputs from the Agent tool to
// the sub-run that takes them. It ALWAYS sets the value, an empty one too:
// the sub-run's ctx is the root of everything its child does, so a setter that
// did nothing for "no inputs" would leave an outer spawn's text in place for a
// grandchild to receive. The sub-run clears it for the same reason.
func WithSpawnUntrusted(ctx context.Context, in []UntrustedInput) context.Context {
	return context.WithValue(ctx, ctxKeySpawnUntrusted{}, in)
}

// SpawnUntrusted returns the untrusted inputs of the spawn this ctx belongs
// to, or nil.
func SpawnUntrusted(ctx context.Context) []UntrustedInput {
	in, _ := ctx.Value(ctxKeySpawnUntrusted{}).([]UntrustedInput)
	return in
}

type ctxKeyRunUntrusted struct{}

// WithRunUntrusted carries the untrusted input THIS run was started with: the
// untrusted blocks of its opening user turn, raw, in order. The Agent tool
// reads it to forward that text to a child by reference, so the text is never
// retyped into a tool argument (where it would be recorded on this run's
// transcript and fenced a second time). The loop sets it once per run and
// ALWAYS sets it, nil included: a sub-run's ctx descends from its parent's
// dispatch ctx, so a setter that did nothing for "none" would let a child
// forward its parent's input as its own.
func WithRunUntrusted(ctx context.Context, in []UntrustedInput) context.Context {
	return context.WithValue(ctx, ctxKeyRunUntrusted{}, in)
}

// RunUntrusted returns the untrusted input of the run this ctx belongs to, or
// nil.
func RunUntrusted(ctx context.Context) []UntrustedInput {
	in, _ := ctx.Value(ctxKeyRunUntrusted{}).([]UntrustedInput)
	return in
}

// ctxKeyResolvedProvider / ctxKeyResolvedModel carry the run's
// CURRENTLY-RESOLVED provider id and model name so the Context tool's
// op=self can report them to the agent. The model never supplies these
// (the operator's resolver picks them per tier/effort + fallback), so they
// travel via ctx. Stamped per-iteration in loop.Run from opts.Provider.ID()
// / opts.Model, so a mid-run provider fallback is reflected truthfully.
// Non-secret — the agent is allowed to know what it is running on.
type ctxKeyResolvedProvider struct{}
type ctxKeyResolvedModel struct{}

// WithResolvedProvider attaches the resolved provider id to ctx.
func WithResolvedProvider(ctx context.Context, providerID string) context.Context {
	if providerID == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyResolvedProvider{}, providerID)
}

// ResolvedProvider returns the resolved provider id from ctx, or "" when unset.
func ResolvedProvider(ctx context.Context) string {
	v, _ := ctx.Value(ctxKeyResolvedProvider{}).(string)
	return v
}

// WithResolvedModel attaches the resolved model name to ctx.
func WithResolvedModel(ctx context.Context, model string) context.Context {
	if model == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyResolvedModel{}, model)
}

// ResolvedModel returns the resolved model name from ctx, or "" when unset.
func ResolvedModel(ctx context.Context) string {
	v, _ := ctx.Value(ctxKeyResolvedModel{}).(string)
	return v
}

// ctxKeyResolvedSampling carries the run's RESOLVED LLM sampling params
// (per-run > per-agent, already merged) so Context op=self can report them to
// the agent — non-secret introspection, like provider/model. Stamped per-
// iteration in loop.Run from opts.Sampling.
type ctxKeyResolvedSampling struct{}

// WithResolvedSampling attaches the resolved sampling params to ctx. nil is a
// no-op (no sampling configured → op=self omits the field).
func WithResolvedSampling(ctx context.Context, s *config.Sampling) context.Context {
	if s.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyResolvedSampling{}, s)
}

// ResolvedSampling returns the resolved sampling params from ctx, or nil.
func ResolvedSampling(ctx context.Context) *config.Sampling {
	v, _ := ctx.Value(ctxKeyResolvedSampling{}).(*config.Sampling)
	return v
}

// ctxKeyMaxContextTokens carries the run's RESOLVED per-agent context-WINDOW cap
// (RFC CJ; per-run > per-agent, already merged) so Context op=self can report the
// CONFIGURED cap even before the first turn completes (the effective window shows
// up separately as context.max_tokens once a turn has run). Non-secret
// introspection, like provider/model/sampling. Stamped per-iteration in loop.Run
// from opts.MaxContextTokens.
type ctxKeyMaxContextTokens struct{}

// WithMaxContextTokens attaches the resolved context-window cap to ctx. A
// non-positive value is a no-op (unset → op=self omits the field, deferring to
// the provider/driver default).
func WithMaxContextTokens(ctx context.Context, n int) context.Context {
	if n <= 0 {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyMaxContextTokens{}, n)
}

// MaxContextTokens returns the resolved context-window cap from ctx, or 0.
func MaxContextTokens(ctx context.Context) int {
	v, _ := ctx.Value(ctxKeyMaxContextTokens{}).(int)
	return v
}

// ctxKeyEffectiveContextWindow carries the window the model is actually
// running with, in tokens: the per-call window a driver last reported, else
// the provider's static capability, lowered by the configured cap when one is
// set. Separate from ctxKeyMaxContextTokens because that one is the CONFIGURED
// cap and op=self reports it as such; an agent with nothing configured has no
// cap but still has a window, and a tool sizing its output needs the window.
// Stamped by the loop on the ctx tools are dispatched with.
type ctxKeyEffectiveContextWindow struct{}

// WithEffectiveContextWindow attaches the effective context window to ctx. A
// non-positive value is a no-op (window unknown).
func WithEffectiveContextWindow(ctx context.Context, n int) context.Context {
	if n <= 0 {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyEffectiveContextWindow{}, n)
}

// EffectiveContextWindow returns the effective context window from ctx, or 0
// when unknown.
func EffectiveContextWindow(ctx context.Context) int {
	v, _ := ctx.Value(ctxKeyEffectiveContextWindow{}).(int)
	return v
}

// ctxKeyContextUsage carries the run's CURRENT context footprint (tokens used as
// of the last completed turn + the model's window ceiling) so Context op=self
// can report it. An agent reads this alongside its compaction settings to decide
// whether to self-compact (Context op=compact). Stamped per-iteration in loop.Run.
type ctxKeyContextUsage struct{}

// ContextUsageValue is the footprint op=self reports. Used is input + cache
// tokens of the last turn's request; Max is the window ceiling (0 = unknown).
type ContextUsageValue struct {
	Used int
	Max  int
}

// WithContextUsage attaches the current context footprint to ctx. used<=0 is a
// no-op (no turn has completed yet → op=self omits the field).
func WithContextUsage(ctx context.Context, used, max int) context.Context {
	if used <= 0 {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyContextUsage{}, ContextUsageValue{Used: used, Max: max})
}

// ContextUsage returns the current context footprint from ctx (zero value when
// unset — Used==0).
func ContextUsage(ctx context.Context) ContextUsageValue {
	v, _ := ctx.Value(ctxKeyContextUsage{}).(ContextUsageValue)
	return v
}

// ctxKeyIterationBudget carries how many of its loop iterations a run has used
// and how many it has, so Context op=self can tell an agent how much room is
// left before the run ends with max_iterations. Stamped per iteration by the
// loop, which owns both the counter and the cap.
type ctxKeyIterationBudget struct{}

// IterationBudgetValue is what op=self reports. Used counts the iteration in
// progress (the model call that asked); Max is the cap the loop enforces; an
// Unbounded run (code-js, an interactive run with no explicit max_iterations,
// unbounded_iterations) has no meaningful remainder — its Max is only a
// runaway backstop.
type IterationBudgetValue struct {
	Used      int
	Max       int
	Unbounded bool
}

// WithIterationBudget attaches the run's iteration budget to ctx.
func WithIterationBudget(ctx context.Context, used, max int, unbounded bool) context.Context {
	return context.WithValue(ctx, ctxKeyIterationBudget{}, IterationBudgetValue{Used: used, Max: max, Unbounded: unbounded})
}

// IterationBudget returns the run's iteration budget, and false outside a loop
// iteration (nothing stamped it).
func IterationBudget(ctx context.Context) (IterationBudgetValue, bool) {
	v, ok := ctx.Value(ctxKeyIterationBudget{}).(IterationBudgetValue)
	return v, ok
}

// ctxKeyLastDistill carries the most recent context-distillation DECLINE so
// Context op=self can report it, mirroring ctxKeyContextUsage above and stamped
// in the same place so the two can never disagree about the same iteration.
//
// It exists because the footprint alone is a trap. An agent told "you are at
// 99% of your window" reasonably calls Context op=compact — and if distillation
// is declining for a structural reason (keep_last_n pins the whole
// conversation, the summarizer returns nothing), that call lands in the SAME
// decline and the agent learns nothing. Reporting the decline lets it stop
// trying and say what is wrong instead.
//
// Only a DECLINE is carried. A successful distillation needs no report here:
// the footprint drops, which the agent can already see.
type ctxKeyLastDistill struct{}

// LastDistillValue is the decline op=self reports. Mode/Reason are the
// DistillDecline* vocabulary; Message is the human-readable line carrying the
// fix, which is what makes it actionable rather than merely informative.
type LastDistillValue struct {
	Mode    string
	Reason  string
	Message string
}

// WithLastDistill attaches the most recent distillation decline to ctx. An
// empty Reason is a no-op, so op=self omits the field on a run where
// distillation has not declined.
func WithLastDistill(ctx context.Context, v LastDistillValue) context.Context {
	if v.Reason == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyLastDistill{}, v)
}

// LastDistill returns the most recent distillation decline from ctx (zero value
// when none — Reason=="").
func LastDistill(ctx context.Context) LastDistillValue {
	v, _ := ctx.Value(ctxKeyLastDistill{}).(LastDistillValue)
	return v
}

// ctxKeyEventEmitter is the context key for the v0.8.4 typed-audit-
// event emitter. The loop's OnEvent callback is attached at run
// start; tools that want to surface structured wire events (e.g.
// the Channel tool's EventChannelPublish / EventChannelDelivery)
// retrieve it via EventEmitter(ctx) and call it synchronously.
//
// nil is the no-op shape — when no emitter is attached (most
// short-lived contexts, including unit-test ctx), tools should
// silently skip emission. EventEmitter never panics; it returns
// a guaranteed-callable function (no-op when none was attached).
type ctxKeyEventEmitter struct{}

// EventEmitterFunc is the callback shape tools invoke to push a
// typed event onto the run's SSE stream. Same signature as
// loop.RunOptions.OnEvent.
type EventEmitterFunc func(providers.Event)

// WithEventEmitter attaches an emitter to ctx. The HTTP server
// (Server.handleRuns and friends) calls this with the loop's
// `emit` closure so any tool downstream can surface a typed
// event onto the same SSE stream the loop uses. Sub-agent contexts
// inherit the parent's emitter automatically — the parent and
// child run share the same SSE stream.
//
// The same function becomes the ctx's providers.EventSink, so a model call a
// tool makes for the run (a decision, an embedding) reports a wait for its
// call lane on the run's stream.
func WithEventEmitter(ctx context.Context, fn EventEmitterFunc) context.Context {
	if fn == nil {
		return ctx
	}
	ctx = providers.WithEventSink(ctx, fn)
	return context.WithValue(ctx, ctxKeyEventEmitter{}, fn)
}

// EventEmitter returns the emitter from ctx, or a no-op function
// when none was attached. Callers can invoke the result directly
// without nil-checking:
//
//	tools.EventEmitter(ctx)(providers.Event{Type: providers.EventChannelPublish, ...})
func EventEmitter(ctx context.Context) EventEmitterFunc {
	if fn, ok := ctx.Value(ctxKeyEventEmitter{}).(EventEmitterFunc); ok && fn != nil {
		return fn
	}
	return func(providers.Event) {}
}

// HasEventEmitter reports whether a REAL emitter was attached to ctx (vs the
// no-op EventEmitter hands back by default). A caller that only wants to do work
// when its events will actually be recorded — e.g. the RFC X Phase 3 spawn
// ledger, which is pointless if it drains into the no-op — gates on this rather
// than on EventEmitter(ctx) != nil (which is ALWAYS true, since the accessor
// never returns nil).
func HasEventEmitter(ctx context.Context) bool {
	fn, ok := ctx.Value(ctxKeyEventEmitter{}).(EventEmitterFunc)
	return ok && fn != nil
}

// AgentDefPolicyValue is the per-agent AgentDef-tool access policy.
//
//   - Scopes is the operator-yaml agent_def_scopes list. Closed set:
//     "self" / "any" / "named:<name>". Empty = default-deny. A stored
//     "descendants" authorises nothing (refused at load and write).
//
// Auxiliary identity fields stamped server-side at ctx-attach so the
// AgentDef tool can resolve "self" without
// re-reading ctx values that may have been overwritten by sub-agent
// chains:
//
//   - SelfName is the yaml agent name (== tools.AgentName(ctx) at
//     attach time). Used for the "self" scope check.
type AgentDefPolicyValue struct {
	Scopes   []string
	SelfName string
}

type ctxKeyScheduleDefPolicy struct{}

// ScheduleDefPolicyValue is the per-agent ScheduleDef-tool access
// policy (v1.x RFC E). Same shape as AgentDefPolicyValue + same
// "self / named:<n> / any" closed scope set.
// Default-deny when Scopes is empty.
type ScheduleDefPolicyValue struct {
	Scopes   []string
	SelfName string
}

// WithScheduleDefPolicy attaches the policy to ctx.
func WithScheduleDefPolicy(ctx context.Context, p ScheduleDefPolicyValue) context.Context {
	return context.WithValue(ctx, ctxKeyScheduleDefPolicy{}, p)
}

// ScheduleDefPolicy returns the policy from ctx. Zero value =
// default-deny.
func ScheduleDefPolicy(ctx context.Context) ScheduleDefPolicyValue {
	v, _ := ctx.Value(ctxKeyScheduleDefPolicy{}).(ScheduleDefPolicyValue)
	return v
}

type ctxKeyA2AServerCardDefPolicy struct{}

// A2AServerCardDefPolicyValue is the per-agent A2AServerCardDef-tool
// access policy (v1.x RFC G). Same shape as ScheduleDefPolicyValue +
// same "self / named:<n> / any" closed scope set.
// Default-deny when Scopes is empty.
type A2AServerCardDefPolicyValue struct {
	Scopes   []string
	SelfName string
}

// WithA2AServerCardDefPolicy attaches the policy to ctx.
func WithA2AServerCardDefPolicy(ctx context.Context, p A2AServerCardDefPolicyValue) context.Context {
	return context.WithValue(ctx, ctxKeyA2AServerCardDefPolicy{}, p)
}

// A2AServerCardDefPolicy returns the policy from ctx. Zero value =
// default-deny.
func A2AServerCardDefPolicy(ctx context.Context) A2AServerCardDefPolicyValue {
	v, _ := ctx.Value(ctxKeyA2AServerCardDefPolicy{}).(A2AServerCardDefPolicyValue)
	return v
}

type ctxKeyA2AAgentDefPolicy struct{}

// A2AAgentDefPolicyValue is the per-agent A2AAgentDef-tool access
// policy (v1.x RFC G). Same shape as ScheduleDefPolicyValue + same
// "self / named:<n> / any" closed scope set.
// Default-deny when Scopes is empty.
type A2AAgentDefPolicyValue struct {
	Scopes   []string
	SelfName string
}

// WithA2AAgentDefPolicy attaches the policy to ctx.
func WithA2AAgentDefPolicy(ctx context.Context, p A2AAgentDefPolicyValue) context.Context {
	return context.WithValue(ctx, ctxKeyA2AAgentDefPolicy{}, p)
}

// A2AAgentDefPolicy returns the policy from ctx. Zero value =
// default-deny.
func A2AAgentDefPolicy(ctx context.Context) A2AAgentDefPolicyValue {
	v, _ := ctx.Value(ctxKeyA2AAgentDefPolicy{}).(A2AAgentDefPolicyValue)
	return v
}

type ctxKeyWebhookDefPolicy struct{}

// WebhookDefPolicyValue is the per-agent WebhookDef-tool access policy
// (v1.x RFC H). Same shape as A2AAgentDefPolicyValue + same
// "self / named:<n> / any" closed scope set.
// Default-deny when Scopes is empty.
type WebhookDefPolicyValue struct {
	Scopes   []string
	SelfName string
}

// WithWebhookDefPolicy attaches the policy to ctx.
func WithWebhookDefPolicy(ctx context.Context, p WebhookDefPolicyValue) context.Context {
	return context.WithValue(ctx, ctxKeyWebhookDefPolicy{}, p)
}

// WebhookDefPolicy returns the policy from ctx. Zero value =
// default-deny.
func WebhookDefPolicy(ctx context.Context) WebhookDefPolicyValue {
	v, _ := ctx.Value(ctxKeyWebhookDefPolicy{}).(WebhookDefPolicyValue)
	return v
}

type ctxKeyMemoryBackendDefPolicy struct{}

// MemoryBackendDefPolicyValue is the per-agent MemoryBackendDef-tool
// access policy (RFC I MR-3a). Same shape as WebhookDefPolicyValue +
// same "self / named:<n> / any" closed scope set.
// Default-deny when Scopes is empty.
type MemoryBackendDefPolicyValue struct {
	Scopes   []string
	SelfName string
}

// WithMemoryBackendDefPolicy attaches the policy to ctx.
func WithMemoryBackendDefPolicy(ctx context.Context, p MemoryBackendDefPolicyValue) context.Context {
	return context.WithValue(ctx, ctxKeyMemoryBackendDefPolicy{}, p)
}

// MemoryBackendDefPolicy returns the policy from ctx. Zero value =
// default-deny.
func MemoryBackendDefPolicy(ctx context.Context) MemoryBackendDefPolicyValue {
	v, _ := ctx.Value(ctxKeyMemoryBackendDefPolicy{}).(MemoryBackendDefPolicyValue)
	return v
}

type ctxKeyDocumentSourceDefPolicy struct{}

// DocumentSourceDefPolicyValue is the per-agent DocumentSourceDef-tool
// access policy (RFC CE). Same shape as MemoryBackendDefPolicyValue +
// same "self / named:<n> / any" closed scope set.
// Default-deny when Scopes is empty.
type DocumentSourceDefPolicyValue struct {
	Scopes   []string
	SelfName string
}

// WithDocumentSourceDefPolicy attaches the policy to ctx.
func WithDocumentSourceDefPolicy(ctx context.Context, p DocumentSourceDefPolicyValue) context.Context {
	return context.WithValue(ctx, ctxKeyDocumentSourceDefPolicy{}, p)
}

// DocumentSourceDefPolicy returns the policy from ctx. Zero value =
// default-deny.
func DocumentSourceDefPolicy(ctx context.Context) DocumentSourceDefPolicyValue {
	v, _ := ctx.Value(ctxKeyDocumentSourceDefPolicy{}).(DocumentSourceDefPolicyValue)
	return v
}

type ctxKeyOperatorTokenDefPolicy struct{}

// OperatorTokenDefPolicyValue is the per-caller OperatorTokenDef-tool
// access gate (RFC L). Admin == true grants all ops; TenantScrape grants a
// tenant operator its own tenant's metrics scrape tokens and nothing else;
// the zero value is default-deny. The transports set it from the caller's
// principal (OperatorTokenDefPolicyFor), never from the request.
type OperatorTokenDefPolicyValue struct {
	Admin bool
	// TenantScrape confines every op to the metrics:read tokens of Tenant
	// that hold tenant_metrics: mint one, rotate, retire, read them.
	TenantScrape bool
	Tenant       string
}

// WithOperatorTokenDefPolicy attaches the policy to ctx.
func WithOperatorTokenDefPolicy(ctx context.Context, p OperatorTokenDefPolicyValue) context.Context {
	return context.WithValue(ctx, ctxKeyOperatorTokenDefPolicy{}, p)
}

// OperatorTokenDefPolicy returns the policy from ctx. Zero value =
// default-deny.
func OperatorTokenDefPolicy(ctx context.Context) OperatorTokenDefPolicyValue {
	v, _ := ctx.Value(ctxKeyOperatorTokenDefPolicy{}).(OperatorTokenDefPolicyValue)
	return v
}

// SkillPolicyValue is the per-agent skill access policy (RFC BA).
//
//   - Patterns is the operator-yaml `skills:` pattern allowlist evaluated by
//     internal/skillmatch (`doc/*`/`+doc/*` allow, `-doc/*`/`-*` deny). Empty =
//     allow ALL (the RFC BA default); `-*` = deny all. Read it through
//     Effective, which denies all when the policy was never granted.
type SkillPolicyValue struct {
	Patterns []string
	// Granted marks a policy an entry point built. The zero value — a run
	// whose entry point built none — allows no skill, whatever Patterns says;
	// a granted policy with empty Patterns allows every skill (the RFC BA
	// default for an agent that declares no `skills:`).
	Granted bool
}

// Effective is the allowlist to evaluate: the policy's patterns when it was
// granted, and a deny-all ("-*") when it was not.
func (p SkillPolicyValue) Effective() []string {
	if !p.Granted {
		return []string{"-*"}
	}
	return p.Patterns
}

// VolumeDefPolicyValue is the per-agent VolumeDef-tool access policy.
//
//   - Scopes is the operator-yaml volume_def_scopes list. Closed set:
//     "any" / "named:<volume-name>". Empty = default-deny.
//
// Gates create/delete/purge only — get/list are tenant-scoped reads
// available to any agent the tool is attached to (mirrors the other Def
// families' read posture).
type VolumeDefPolicyValue struct {
	Scopes []string
}

// EvaluationPolicyValue is the per-agent Evaluation policy.
// Multi-select scopes; default-deny when Scopes is empty. See
// config.AgentDef.EvaluationScopes docstring for the closed set.
type EvaluationPolicyValue struct {
	Scopes []string
}

// HistoryPolicyValue is the per-agent gate for the History tool (RFC BE).
// Multi-select; empty Scopes = default-deny (History refuses every op).
//
// Owner-scope vocabulary — the caller may browse/read/annotate chats owned by:
//   - "self"   — this agent (sessions whose agent == the caller's agent name)
//   - "user"   — this end-user (sessions with the caller's user_id, same tenant)
//   - "tenant" — this tenant (every subject/agent within the caller's tenant)
//   - "global" — ALL tenants. Cross-tenant; granted ONLY to an admin principal.
//     Non-admin runs have `global` STRIPPED at policy-resolution time
//     (server.go historyPolicyForAgent / mcp grantOperatorPolicies), so the
//     tool trusts this list verbatim without a separate admin check.
//
// The target owner id is always resolved server-side from RunIdentity(ctx) /
// AgentName(ctx); this policy only says which scope SELECTORS are permitted.
type HistoryPolicyValue struct {
	Scopes []string
}

// Execute looks up the named tool and runs it. Unknown tool names consult
// the optional Fallback before returning the standard "tool not found"
// error result (the model can self-correct on the error result; we never
// return a hard Go error here).
//
// v0.10.0 OTEL: opens loomcycle.tool.call for every dispatched call.
// A Go error marks the span Error; an IsError result sets
// loomcycle.tool_is_error. MCP
// tools open a nested loomcycle.mcp.call inside this outer span (the
// MCP-aware nesting happens in the mcpTool wrapper at
// internal/tools/mcp/pool.go).
func (d *Dispatcher) Execute(ctx context.Context, name string, input json.RawMessage) Result {
	res, _ := d.Call(ctx, name, input)
	return res
}

// Call is Execute that also returns a Go error the tool itself returned. The
// result is the same either way — the refusals, the classification, the call
// format — but a caller outside a run (the connector behind MCP, HTTP and
// gRPC) keeps the typed error, because each transport maps it onto its own
// status (an HTTP code, a gRPC status) as it always has.
func (d *Dispatcher) Call(ctx context.Context, name string, input json.RawMessage) (Result, error) {
	return d.observed(ctx, name, input, d.execute)
}

// observed runs one call with its span, its metric and its captured content
// around it: what every way into the dispatcher shares.
func (d *Dispatcher) observed(ctx context.Context, name string, input json.RawMessage,
	exec func(context.Context, string, json.RawMessage) (Result, error)) (Result, error) {
	// The run identity names the tenant authoritatively, and also reaches a
	// call made outside a run's span (the MCP, HTTP and gRPC tool surfaces).
	ctx = lcotel.WithTenant(ctx, RunIdentity(ctx).TenantID)
	ctx, span := lcotel.RecordToolCall(ctx, lcotel.ToolCallAttrs{Name: name, CallID: ToolUseID(ctx)})
	defer span.End()
	start := time.Now()
	res, goErr := exec(ctx, name, input)
	outcome := lcotel.ToolOutcomeOK
	switch {
	case goErr != nil:
		outcome = lcotel.ToolOutcomeError
	case res.IsError:
		outcome = lcotel.ToolOutcomeIsError
	}
	lcotel.RecordToolCallMetric(ctx, d.toolMetricName(name), outcome, time.Since(start))
	// Only when the run captures content for its tenant (RFC GG P3). A
	// result carrying a no-trace run's content is recorded as a marker.
	if lcotel.ContentCaptureFrom(ctx) != nil {
		result := res.Text
		switch {
		case contentNotRetained(ctx):
			result = "[content not retained]"
		case contentNotCaptured(ctx):
			result = "[content not captured]"
		}
		lcotel.SetToolCallContent(ctx, span, name, input, result)
	}
	// An error result — a refusal, a policy or hook denial, a tool answering
	// "no" — is the model's to read and act on, the loop working as designed,
	// so it is an attribute, not the span's error status: a backend keeping
	// "every error trace" must not keep every run that met a refusal. Only a
	// Go error, a tool that broke, fails the span.
	if res.IsError {
		lcotel.SetToolIsError(span)
	}
	switch {
	case goErr != nil && RunIsNoTrace(ctx):
		// A tool's error quotes what the run said as readily as its result
		// does, and a span is exported off the box: a no-trace run's span
		// says only that the call failed, and how.
		class := "tool call failed"
		if res.Error != nil && res.Error.Category != "" {
			class += ": " + string(res.Error.Category)
		}
		lcotel.SetSpanErrorMessage(span, class)
	case goErr != nil:
		// A Go error from the tool is recorded as the span's error event, not
		// only its status message — tracing tells a tool that broke from one
		// that answered "no".
		lcotel.SetSpanError(span, goErr)
	}
	return res, goErr
}

// toolMetricName is name's label on the tool metrics. A tool this run was
// given is named (an MCP tool by its server when the operator configured it,
// else "mcp"; a client tool as "client"); an
// MCP name the fallback may still resolve is "mcp", since until it resolves
// the server in it is the model's text; any other name is "unknown". A label
// is never text the model chose.
func (d *Dispatcher) toolMetricName(name string) string {
	if t, ok := d.tools[name]; ok {
		if l, ok := t.(MetricLabeler); ok {
			return l.MetricLabel()
		}
		return lcotel.ToolMetricName(name, true)
	}
	if server, _ := lcotel.ParseMCPToolName(name); server != "" && d.fallback != nil {
		return lcotel.ToolLabelMCP
	}
	return lcotel.ToolMetricName(name, false)
}

// RunIsNoTrace reports whether ctx belongs to a no-trace run: one whose
// content is stored nowhere, and so written into no trace, log or span.
func RunIsNoTrace(ctx context.Context) bool {
	return RunIdentity(ctx).Retention == retentionmode.None
}

// execute is Execute without the span: the call, the refusals ahead of it,
// the failure count behind it, and the help appended to a failure. goErr is a
// Go error the tool itself returned, reported separately for the span.
func (d *Dispatcher) execute(ctx context.Context, name string, input json.RawMessage) (res Result, goErr error) {
	// A call already known to fail keeps its own refusal: that guard counts its
	// refusals and ends a run that will not stop sending it.
	if r, refused := d.refuseRepeat(name, input); refused {
		return d.withHelpPointer(name, input, r), nil
	}
	if r, refused := d.refuseConsecutive(ctx, name, input); refused {
		// No "correct call" example: the call's shape was never the problem,
		// and an example would read as if it were.
		d.noteResult(name, input, r)
		return r, nil
	}
	// LOOMCYCLE_ACL_LIVE: a tool the caller's rules withdrew during the run
	// is refused here, before it runs, as the model may still name it from
	// an earlier turn. Counted like any failure, so a run that keeps calling
	// it is stopped by the repeat guard.
	if r, refused := liveToolRefusal(ctx, name); refused {
		d.noteResult(name, input, r)
		return r, nil
	}
	// tool_modes (RFC GL): a write to a tool this run holds in read mode, or a
	// delete to one it holds in no_delete mode, is refused here, before the
	// tool or the fallback runs, so nothing changes.
	// Here and not in the loop, so it holds for every caller of the run's
	// dispatcher: the model, a code-js agent's calls, a hook's, a tool's.
	if r, refused := d.refuseToolMode(name, input); refused {
		d.noteResult(name, input, r)
		return r, nil
	}
	// A panic in the tool (or in the fallback that resolves and runs it) is
	// recovered into a failed call (panic.go), which then counts like any
	// other failure: a run that resends it is refused by the repeat guard.
	if t, ok := d.tools[name]; ok {
		res, goErr = d.runTool(ctx, t, name, input)
	} else if d.fallback != nil {
		var handled bool
		r, panicked, _ := d.guarded(ctx, name, func() (Result, error) {
			var r Result
			r, handled = d.fallback(ctx, name, input)
			return r, nil
		})
		if !handled && !panicked {
			return toolNotFound(name), nil
		}
		res = r
	} else {
		return toolNotFound(name), nil
	}
	res = d.finishResult(ctx, name, input, res)
	d.recordResult(ctx, name, input, res)
	d.noteResult(name, input, res)
	d.noteHelpRead(name, input, res)
	return d.withHelpPointer(name, input, res), goErr
}

// runTool runs t with input: refused when the input names a field the tool
// does not take, a panic recovered into a failed call, and a Go error
// classified. goErr is the Go error the tool returned.
func (d *Dispatcher) runTool(ctx context.Context, t Tool, name string, input json.RawMessage) (res Result, goErr error) {
	if r, refused := d.refuseUnknownFields(t, input); refused {
		return r, nil
	}
	r, _, err := d.guarded(ctx, name, func() (Result, error) { return t.Execute(ctx, input) })
	if err == nil {
		return r, nil
	}
	res = Result{Text: err.Error(), IsError: true}
	if d.classify != nil {
		if info, ok := d.classify(err); ok {
			res.Error = &info
		}
	}
	return res, err
}

// finishResult bounds a result's pictures and marks a successful result that
// carries content the run did not write.
func (d *Dispatcher) finishResult(ctx context.Context, name string, input json.RawMessage, res Result) Result {
	res = d.checkImages(ctx, res)
	if t, ok := d.tools[name].(UntrustedResultTool); ok && !res.IsError {
		if label, untrusted := t.UntrustedResult(input); untrusted {
			res.Untrusted = label
		}
	}
	return res
}

// toolNotFound is a call to a tool this run does not have. The name is the
// input, so it is a validation failure: the caller fixes it and calls again.
func toolNotFound(name string) Result {
	return validationRefusal(fmt.Sprintf("tool not found: %s", name),
		"Call one of the tools you were given, by its exact name.")
}
