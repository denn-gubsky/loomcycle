package http

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/redact"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// runConfigRecord is the run's OWN resolved configuration: the values the run
// actually started with, after per-run overrides were merged over the agent
// definition.
//
// It exists because resume rebuilt every one of these FROM THE DEFINITION. A
// long interactive chat that paused and resumed silently reverted its
// temperature, its compaction policy and its caller host narrowing
// mid-conversation, and nothing in the transcript said so. These are
// properties of the RUN, not of the definition it started from, so they are
// persisted with the run and restored on resume.
//
// Persisted as OPAQUE JSON in runs.run_config: internal/config imports
// internal/store, so the store cannot name these types — and deliberately does
// not interpret the record. It stores bytes.
type runConfigRecord struct {
	// Retention is all a no-trace run's record holds (see noTraceRunConfig):
	// such a run is never resumed, so nothing else has a reader.
	Retention string `json:"retention,omitempty"`

	Sampling          *config.Sampling     `json:"sampling,omitempty"`
	ToolChoice        *config.ToolChoice   `json:"tool_choice,omitempty"`   // RFC DI
	OutputFormat      *config.OutputFormat `json:"output_format,omitempty"` // RFC DI
	Compaction        *config.Compaction   `json:"compaction,omitempty"`
	PromptCache       *config.PromptCache  `json:"prompt_cache,omitempty"` // RFC IL
	Suggestions       *config.Suggestions  `json:"suggestions,omitempty"`  // RFC IS
	Context           *config.Context      `json:"context,omitempty"`
	MaxContextTokens  int                  `json:"max_context_tokens,omitempty"`
	RunTimeoutSeconds int                  `json:"run_timeout_seconds,omitempty"`
	// MaxWallSeconds is the run's own lifetime limit (0 = none). Kept here so
	// a resumed run is still bound by it, and so the run's spec shows it.
	MaxWallSeconds int `json:"max_wall_seconds,omitempty"`

	// Metadata is the run's trusted metadata (RunInput.Metadata: the caller's,
	// or its webhook's or schedule's), so whoever may read the run can tell
	// what it was started for. Never the part a webhook projected from a
	// payload, which is anyone's text. Masked as a walk's input is, and absent
	// past runMetadataCap, which MetadataOmitted then says. For reading only:
	// a resume and a continuation do not take it back.
	Metadata        json.RawMessage `json:"metadata,omitempty"`
	MetadataOmitted bool            `json:"metadata_omitted,omitempty"`

	// EphemeralReadOnly is true when the run started with its tree's
	// ephemeral volumes read-only: its own definition said
	// `ephemeral_volumes: ro`, or an ancestor's did. It is recorded, and a
	// resume reads it back, for two reasons. A resumed child has no parent
	// ctx to inherit from. And the definition can change while a run is
	// paused: a run that could not write before the pause must not be able to
	// after it because a later version dropped the setting.
	EphemeralReadOnly bool `json:"ephemeral_read_only,omitempty"`

	// Routing is the run's own answer to which model serves it (RFC DC P1).
	// It lives here rather than beside it on the run row for the same reason
	// everything else here does: it must survive a pause, and resume must
	// restore it instead of re-deriving from a definition that may have moved.
	Routing *routingOverride `json:"routing,omitempty"`

	// QueueRouting is the run's own `routing:` block (queue_aware,
	// switch_after_ms), as the request gave it. It acts only where the run
	// starts, so a resume does not read it back; it is kept so the run's spec
	// and its effective-config report say the run chose it. Its own key,
	// because "routing" above was taken first by the model choice.
	QueueRouting *config.AgentRouting `json:"queue_routing,omitempty"`

	// Resources is the run's own budget (RFC DC P2) — here for the same reason
	// Routing is: it must survive a pause, and a resumed run must not quietly
	// go back to the definition's limits.
	Resources *resourceOverride `json:"resources,omitempty"`

	// Tuning is the run's own shaping (RFC DC §4's tuning row), here for the
	// same reason its siblings are: it must survive a pause.
	Tuning *tuningOverride `json:"tuning,omitempty"`

	// Interactive PROMOTES a run to parking at its turn boundaries instead of
	// finishing — set while the run is already going, so an operator can take
	// hold of an agent mid-flight and correct it.
	//
	// A POINTER because the three states differ: absent means "the run keeps
	// whatever it started as", true promotes, and false demotes a run that was
	// started interactive so it finishes at its next boundary. A bool could not
	// express the first, and "never retuned" is the common case.
	//
	// It lives here rather than only on the runs.interactive column because the
	// column is the run's ORIGINAL shape and this is its current one; keeping
	// them apart is what lets a resume restore a promoted run as promoted.
	Interactive *bool `json:"interactive,omitempty"`

	// Review holds the run for an operator's verdict when its model finishes.
	// Unlike Interactive there is no column for the start-time answer, so the
	// record carries it from the start: true when the run began armed, and
	// whatever a retune set since. Absent means never armed.
	Review *bool `json:"review,omitempty"`

	// WakeOnChildEnd is whether the parked interactive run wakes when a notify
	// child ends (RFC IA): true when the run began armed, and whatever a
	// retune set since. Absent means never armed. Kept here, as Review is, so
	// a resume restores it with no column.
	WakeOnChildEnd *bool `json:"wake_on_child_end,omitempty"`

	// InteractiveTTLSeconds is how long a walk member's park waits for a
	// message, set by a retune. 0 waits forever.
	InteractiveTTLSeconds int `json:"interactive_ttl_seconds,omitempty"`
	// ReviewTTLSeconds is the run's review deadline, kept so a restored hold
	// expires when it would have, not a full window after the restart.
	ReviewTTLSeconds int `json:"review_ttl_seconds,omitempty"`

	// Interruption is the run's own answer to whether the agent may ASK a human
	// a question. It NARROWS the definition's policy (interruptionPolicyForRun)
	// and never grants the tool. Recorded at start so a resume re-narrows from
	// it, and by a retune, which a parked run adopts at its next operator turn.
	//
	// The definition's classification used to be notOverridable, filed under
	// "reach". That was wrong: an interruption touches no data and no host — it
	// blocks and waits for a person. The real exposure is LIVENESS, which puts
	// it beside unbounded_iterations rather than beside memory_scopes, and which
	// run_timeout_seconds and the interruption's own timeout already bound.
	Interruption *config.AgentInterruptionACL `json:"interruption,omitempty"`

	// HistoryPreload is the run's own "off" for the agent's history preload
	// (RFC HE F3). The preload happens once, at start; it is recorded so the
	// effective-config report can say this run switched it off.
	HistoryPreload string `json:"history_preload,omitempty"`

	// Hosts is the caller-authoritative host narrowing. Restoring it makes a
	// resumed run no WIDER than the original: without it the run came back on
	// the bare operator floor, the one case where losing an override weakened
	// a boundary rather than merely changing behaviour.
	Hosts *runHostRecord `json:"hosts,omitempty"`

	// Tools is the caller's own `tools` narrowing, so a resumed run offers the
	// model what the original did. Without it a paused, restored or recovered
	// run came back on its agent's full set. It only ever narrows: resume
	// intersects it with the definition's tools, as the start did. Absent when
	// the caller sent no list, and on a run recorded before it existed, which
	// resumes unnarrowed as every run did before.
	Tools *runToolsRecord `json:"tools,omitempty"`

	// ACLOrigin names whose access-control rules (RFC EY) bound the run: its
	// caller's, or for a sub-run the originating caller's it inherited. A
	// resume compiles that subject's CURRENT set and narrows the run by it as
	// its start did; without it a paused, restored or restarted run came back
	// on its agent's full grants. A caller whose rules could not be read at the
	// start is named all the same (aclOriginOf). Absent when the run had no
	// caller with rules (open mode, a trigger with no owner), and on a run
	// recorded before it existed, which resumes unnarrowed as every run did
	// before (see resumedACL).
	ACLOrigin *aclOriginRecord `json:"acl_origin,omitempty"`

	// Hooks are the hooks the run added to its agent's — its request's, and a
	// sub-agent's inherited ones — so a resumed run fires what it fired before.
	Hooks *hooks.Additions `json:"hooks,omitempty"`

	// SourcedHooks are the hooks a definition added to the run — a TeamDef
	// state's — each with the definition it came from, so a resumed run
	// resolves them in that definition's tenant and with its authorship, as it
	// did at start. Kept apart from Hooks because only the runtime writes this
	// record: no request shape can carry a source (hooks.Additions.Sourced).
	SourcedHooks []hooks.SourcedAdditions `json:"sourced_hooks,omitempty"`

	// PinnedHooks is what the run's hooks resolved to when it started, so a
	// resumed run fires those and no others (see pinnedHooks).
	PinnedHooks *pinnedHooks `json:"pinned_hooks,omitempty"`

	// IterationLimit is the iteration limit the run started with (0 = none:
	// unbounded, or an interactive run with no limit of its own). A reader
	// holding only the run's row — another replica, a resume — names it when it
	// tells a parent the run stopped at its limit. Absent on a run recorded
	// before it existed, which is told without the number.
	IterationLimit int `json:"iteration_limit,omitempty"`

	// Spawn is what bounded a SUB-run at its spawn beyond its own definition:
	// the parent's volume confinement and the fan-out width it inherited. A
	// live child reads both off its parent's context; a resumed child has no
	// parent context, so without this record it came back on its definition's
	// own volumes and width — wider than it ran live. Absent on a top-level
	// run, and on a sub-run recorded before it existed (see resumedVolumePolicy).
	Spawn *spawnRecord `json:"spawn,omitempty"`

	// AgentVersion is the definition the run's agent NAME resolved to when it
	// started, so a resume continues on that version rather than on whatever
	// the name resolves to by then — a newer version may offer wider tools or a
	// different prompt. Absent on a run recorded before it existed, which
	// resumes by name as every run did before (see resumedAgentDef).
	//
	// Not runs.agent_def_id: that column is the version a parent PINNED when
	// it spawned the run by def_id, which the Evaluation tool attributes scores
	// to. A pinned sub-run's definition is this version with the pinned one laid
	// over it, so resume needs both.
	AgentVersion *agentVersionRecord `json:"agent_version,omitempty"`

	// Team is what a team walk's own run started with: the TeamDef version
	// its name or def_id resolved to, its input and its run arguments. Present
	// only on a walk's run, written once when the row is created and never
	// changed — a walk runs no loop, so nothing retunes or resumes it. Absent
	// on a walk recorded before it existed: its version was not recorded and
	// is not inferred.
	//
	// Not runs.agent_def_id, for the reason AgentVersion is not: that column
	// names an AgentDef version, and the Evaluation tool reads it as one.
	Team *teamWalkRecord `json:"team,omitempty"`

	// TeamScope is the team this run belongs to: set on every run in a walk's
	// spawn tree — its members, their sub-agents, and theirs — and on a
	// continuation of one. A resumed or continued run reads the team's own
	// agents from the version named here, whatever the team is by then.
	// Absent on a run outside every team, and on the walk's own run, which
	// names its team in Team and resolves no agent.
	//
	// Here rather than in parent_context, which a caller supplies: this names
	// definitions a run may execute, so only the runtime may write it.
	TeamScope *teamScopeRecord `json:"team_scope,omitempty"`

	// Clock is how much of its time budget a code-js run had spent, how long
	// it had waited and how long it had lived when it last paused — written
	// by the pause gate as the run parks, so a resume (on this instance or
	// another) continues the budget and the lifetime limit where they stopped
	// rather than granting fresh ones. Absent on every run whose provider
	// keeps no clock, and on one that never paused.
	Clock *runClockRecord `json:"run_clock,omitempty"`

	// Pauses are the runtime pauses this run lived through, oldest first.
	// Each begins when the RUNTIME paused — where a parent's live timeout_ms
	// on this run stopped, though the run may have parked later, once its
	// call finished, or not at all — and ends when the run was released: by
	// the resume, or by its re-dispatch after a restore or a restart, so the
	// downtime between is inside the pause. The last has no end while the
	// pause lasts. A parent that re-arms this run's timeout_ms after a resume
	// leaves them out (resumedChildClock). Written by the pause manager for
	// every run live when the runtime pauses, and by the pause gate as the run
	// parks and is released; absent on a run that never lived through one.
	// Past maxRunPauses the oldest are folded into PausesFolded.
	Pauses []runPauseRecord `json:"pauses,omitempty"`

	// PausesFolded is what the clock was stopped for before its Until, for
	// the pauses folded out of Pauses (foldPauses). Absent until the run has
	// lived through more than maxRunPauses pauses.
	PausesFolded *runPauseFold `json:"pauses_folded,omitempty"`
}

// maxRunPauses bounds Pauses. A run gets one entry per runtime pause it lives
// through, and the record is decoded on every read of a re-armed timeout_ms
// (each poll of a bounded child), so the list must not grow with the run's
// age. 16 lets a run live through a pause a day for two weeks before anything
// is folded; folding is exact but reads the run's transcript, so past the cap
// it folds down to half, paying that read once in nine pauses rather than on
// each one.
const maxRunPauses = 16

// runPauseFold is the pauses folded out of a run's record: the time before
// Until that the run's timeout_ms was stopped, StoppedNs — its pauses and its
// review holds merged, an overlap counted once, nothing before its start.
//
// The holds are in it, and not only the folded pauses, because a hold and a
// pause often overlap (a run held for review when the runtime pauses), and
// the clock counts that stretch once. A pause folded to a bare duration could
// not say how much of it a hold also covered, so the clock would count it
// twice or not at all; the stopped time up to Until can be. A re-armed clock
// counts StoppedNs for everything before Until, and its holds and the pauses
// still listed only from Until on.
type runPauseFold struct {
	Until     time.Time `json:"until"`
	StoppedNs int64     `json:"stopped_ns"`
}

// runPauseRecord is one runtime pause a run was parked for: Until is nil while
// it is still open.
type runPauseRecord struct {
	Since time.Time  `json:"since"`
	Until *time.Time `json:"until,omitempty"`
}

// pauseOpen reports whether the run's last recorded pause has not ended.
func (rc runConfigRecord) pauseOpen() bool {
	return len(rc.Pauses) > 0 && rc.Pauses[len(rc.Pauses)-1].Until == nil
}

// errNoPauseOpen is an end that found no open pause to end — none is open, or
// the open one is another pause: nothing to write.
var errNoPauseOpen = errors.New("run config: no open pause")

// openPause opens a pause that began at since. The same pause opened twice —
// by the pause manager and by the run's own park — is one entry. An open
// pause whose end was never written is replaced by a new one rather than
// closed: when it really ended is unknown, so it is not counted.
func (rc *runConfigRecord) openPause(since time.Time) {
	if rc.pauseOpen() {
		rc.Pauses[len(rc.Pauses)-1] = runPauseRecord{Since: since}
		return
	}
	rc.Pauses = append(rc.Pauses, runPauseRecord{Since: since})
}

// endPause ends the open pause at until — only the one opened at since, when
// since is set, so a late end of one pause never ends the next.
func (rc *runConfigRecord) endPause(since, until time.Time) error {
	if !rc.pauseOpen() {
		return errNoPauseOpen
	}
	last := &rc.Pauses[len(rc.Pauses)-1]
	if !since.IsZero() && !last.Since.Equal(since) {
		return errNoPauseOpen
	}
	last.Until = &until
	return nil
}

// foldPauses keeps Pauses to maxRunPauses: past it, all but the newest half
// are folded into PausesFolded, which then holds the time the clock was
// stopped up to the last folded pause's end. held is the run's review holds
// as its transcript reads now, and start its start, both as a re-armed clock
// reads them; a hold still open counts as going on, which it does past every
// folded pause. Only closed pauses are folded — an open one is always the
// last.
func (rc *runConfigRecord) foldPauses(start time.Time, held resumedChildClock) {
	if len(rc.Pauses) <= maxRunPauses {
		return
	}
	n := len(rc.Pauses) - maxRunPauses/2
	var until time.Time
	for i, p := range rc.Pauses[:n] {
		if p.Until == nil {
			n = i
			break
		}
		until = maxTime(until, *p.Until)
	}
	if n == 0 {
		return
	}
	from := start
	prev := runPauseFold{}
	if rc.PausesFolded != nil {
		prev = *rc.PausesFolded
		from = maxTime(from, prev.Until)
	}
	// Every pause, the ones staying listed too: one of them may have begun
	// before until, and that part is folded with the rest.
	held.pauses = rc.Pauses
	stopped, _ := mergedStops(held.spans(), from, until)
	rc.PausesFolded = &runPauseFold{Until: maxTime(from, until), StoppedNs: prev.StoppedNs + int64(stopped)}
	rc.Pauses = slices.Clone(rc.Pauses[n:])
}

// maxTime is the later of a and b.
func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// recordRunPause opens a pause that began at since on the run's record (until
// zero), or ends at until the pause opened at since — whichever is open, when
// since is zero — with the record's compare-and-swap update, so it never
// overwrites another writer's field. A run with no record is left without
// one, as recordRunClock leaves it.
//
// An open that takes the list past maxRunPauses folds the oldest (foldPauses),
// which needs the run's holds: they are read first, once. If they cannot be
// read the list is left one longer and folded at the next pause.
func recordRunPause(ctx context.Context, st store.Store, runID string, since, until time.Time) error {
	run, err := st.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	if len(run.RunConfig) == 0 {
		return nil
	}
	var held resumedChildClock
	foldable := false
	if rec, ok := decodeRunConfig(run.RunConfig); ok && until.IsZero() && len(rec.Pauses) >= maxRunPauses {
		if err := held.readEvents(ctx, st, runID); err != nil {
			slog.Warn("pause: read the run's holds to fold its pauses failed — folded at its next pause", "run_id", runID, "err", err)
		} else {
			foldable = true
		}
	}
	_, err = updateRunConfigIn(ctx, st, runID, func(rec *runConfigRecord, unreadable bool) error {
		if unreadable {
			return errRunConfigUnreadable
		}
		if !until.IsZero() {
			return rec.endPause(since, until)
		}
		rec.openPause(since)
		if foldable {
			rec.foldPauses(run.StartedAt, held)
		}
		return nil
	})
	if errors.Is(err, errNoPauseOpen) {
		return nil
	}
	return err
}

// runClockRecord is providers.RunClockState as a run records it.
type runClockRecord struct {
	ActiveMs int64 `json:"active_ms"`
	WaitedMs int64 `json:"waited_ms"`
	WallMs   int64 `json:"wall_ms"`
}

// clockCarry is the clock state a resumed run starts from (zero when none
// was recorded).
func (rc runConfigRecord) clockCarry() providers.RunClockState {
	if rc.Clock == nil {
		return providers.RunClockState{}
	}
	return providers.RunClockState{
		Active: time.Duration(rc.Clock.ActiveMs) * time.Millisecond,
		Waited: time.Duration(rc.Clock.WaitedMs) * time.Millisecond,
		Wall:   time.Duration(rc.Clock.WallMs) * time.Millisecond,
	}
}

// clockCarryFrom is clockCarry for a resume. A run with a lifetime limit of
// its own that recorded no clock — it did not park before the restart that
// ended its process — is charged the whole time since it started. That counts
// any runtime pause in between against it, which errs toward ending the run:
// the alternative, a fresh clock, would give every restart a full new limit.
func (rc runConfigRecord) clockCarryFrom(startedAt time.Time) providers.RunClockState {
	carry := rc.clockCarry()
	if rc.Clock == nil && rc.MaxWallSeconds > 0 && !startedAt.IsZero() {
		if lived := time.Since(startedAt); lived > 0 {
			carry.Wall = lived
		}
	}
	return carry
}

// recordRunClock writes a parking run's clock state into its record. A run
// with no record at all is left without one: a record holding only the clock
// would read, on resume, as the run's whole configuration and replace the
// definition fallback such a run resumes from.
func (s *Server) recordRunClock(ctx context.Context, runID string, st providers.RunClockState) error {
	run, err := s.store.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	if len(run.RunConfig) == 0 {
		return nil
	}
	_, err = s.updateRunConfig(ctx, runID, func(rec *runConfigRecord, unreadable bool) error {
		if unreadable {
			return errRunConfigUnreadable
		}
		rec.Clock = &runClockRecord{ActiveMs: st.Active.Milliseconds(), WaitedMs: st.Waited.Milliseconds(), WallMs: st.Wall.Milliseconds()}
		return nil
	})
	return err
}

// teamScopeRecord is store.TeamScope as a run records it.
type teamScopeRecord struct {
	Team      string `json:"team"`
	DefID     string `json:"def_id"`
	DefTenant string `json:"def_tenant,omitempty"`
}

// teamScopeRecordOf records the team scope on ctx; nil outside every team.
func teamScopeRecordOf(ctx context.Context) *teamScopeRecord {
	sc, ok := store.TeamScopeFromContext(ctx)
	if !ok {
		return nil
	}
	return &teamScopeRecord{Team: sc.Team, DefID: sc.DefID, DefTenant: sc.Tenant}
}

// withTeamScope returns ctx carrying the team scope the run recorded — or
// carrying NONE when it recorded none, whatever ctx held. A run's scope is its
// own record's, never the scope of whoever is acting on it.
func (rc runConfigRecord) withTeamScope(ctx context.Context) context.Context {
	if rc.TeamScope == nil {
		return store.WithTeamScope(ctx, store.TeamScope{})
	}
	return store.WithTeamScope(ctx, store.TeamScope{
		Tenant: rc.TeamScope.DefTenant, Team: rc.TeamScope.Team, DefID: rc.TeamScope.DefID,
	})
}

// teamWalkRecord is a walk's start, as its run records it. Nothing in it is
// secret: the input and the supplied variable values are masked before they
// are stored, and the input bounded (teamWalkRecordOf).
// No copy of the definition body is kept; content_sha256 still identifies it
// after the row is deleted.
type teamWalkRecord struct {
	Name          string `json:"name"`
	DefID         string `json:"def_id"`
	Version       int    `json:"version"`
	ContentSHA256 string `json:"content_sha256,omitempty"`
	DefTenant     string `json:"def_tenant,omitempty"`
	// ResolvedBy is "def_id" (the caller pinned a version) or "name" (it
	// took the active one).
	ResolvedBy string `json:"resolved_by"`
	// Input is the walk's input, masked and cut at teamWalkInputCap bytes.
	// InputBytes is the length of the input as given, so a reader can tell
	// how much a truncated input lost.
	Input          string         `json:"input,omitempty"`
	InputBytes     int            `json:"input_bytes,omitempty"`
	InputTruncated bool           `json:"input_truncated,omitempty"`
	Mode           string         `json:"mode"`
	Board          *teamWalkBoard `json:"board,omitempty"`
	Breakpoints    []string       `json:"breakpoints,omitempty"`
	Review         []string       `json:"review,omitempty"`
	ReviewTTL      int            `json:"review_ttl_seconds,omitempty"`
	InterruptOnCap bool           `json:"interrupt_on_cap,omitempty"`
	// Limits are the loop limits this start gave in place of the definition's.
	Limits *teamgraph.Limits `json:"limits,omitempty"`

	// Vars are the variable values the caller supplied at start, each masked
	// like the input. Only those: a default is in the definition version this
	// record names, so a reader tells "given" from "defaulted" by what is
	// here. Not cut — a start refuses a value over 4096 bytes and a name the
	// team does not declare, and a team declares at most 64. Absent when the
	// start supplied none, so such a record is the bytes it always was.
	Vars map[string]string `json:"vars,omitempty"`
}

// teamWalkBoard is the walk's board binding at start. Breakpoints and review
// above are the start seed only: arming a live walk changes an in-memory set,
// not this record.
type teamWalkBoard struct {
	Scope       string `json:"scope"`
	ChunkID     string `json:"chunk_id"`
	ResumedFrom string `json:"resumed_from,omitempty"`
}

// teamWalkInputCap bounds the walk input a run record keeps. Walk input is
// usually a task line; where a member received the full text it stays in that
// member's own transcript.
const teamWalkInputCap = 16 << 10

// teamWalkRecordOf records spec, masking its input with r before cutting it,
// so a secret in a walk's input is not put at rest unmasked on the run row,
// and a cut never splits the mask. The supplied variable values are masked by
// the same r: a caller can put anything in one, so they are held to what the
// input is and are never more readable than it.
func teamWalkRecordOf(r *redact.Redactor, spec builtin.WalkRunSpec) *teamWalkRecord {
	mode := "sync"
	switch {
	case spec.Detach:
		mode = "detach"
	case spec.Poll:
		mode = "poll"
	}
	input := r.String(spec.Input)
	truncated := false
	if len(input) > teamWalkInputCap {
		input, truncated = cutUTF8(input, teamWalkInputCap), true
	}
	rec := &teamWalkRecord{
		Name:           spec.Name,
		DefID:          spec.DefID,
		Version:        spec.Version,
		ContentSHA256:  spec.ContentSHA256,
		DefTenant:      spec.DefTenant,
		ResolvedBy:     spec.ResolvedBy,
		Input:          input,
		InputBytes:     len(spec.Input),
		InputTruncated: truncated,
		Mode:           mode,
		Breakpoints:    spec.Breakpoints,
		Review:         spec.Review,
		ReviewTTL:      spec.ReviewTTLSeconds,
		InterruptOnCap: spec.InterruptOnCap,
		Limits:         spec.Limits,
	}
	if len(spec.Vars) > 0 {
		rec.Vars = make(map[string]string, len(spec.Vars))
		for name, value := range spec.Vars {
			rec.Vars[name] = r.String(value)
		}
	}
	if spec.Board != nil {
		rec.Board = &teamWalkBoard{Scope: spec.Board.Scope, ChunkID: spec.Board.ChunkID, ResumedFrom: spec.Board.ResumedFrom}
	}
	return rec
}

// runMetadataCap bounds the metadata a run record keeps. The record is decoded
// on many reads, and metadata is meant for a repository name or a policy.
const runMetadataCap = 16 << 10

// runMetadataRecord is a run's trusted metadata as its record keeps it, the
// secrets r knows masked. omitted reports metadata too large to keep: a part of
// it would read as the whole.
func runMetadataRecord(r *redact.Redactor, m map[string]any) (kept json.RawMessage, omitted bool) {
	if len(m) == 0 {
		return nil, false
	}
	b, err := json.Marshal(m)
	if err != nil || len(b) > runMetadataCap {
		return nil, true
	}
	return r.Bytes(b), false
}

// cutUTF8 returns at most n bytes of s, ending on a rune boundary so the cut
// never leaves half a character that JSON would turn into U+FFFD.
func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// agentVersionRecord names the version a run started on. DefID "" means the
// name resolved to a definition with no versions: the operator's yaml, or a
// registered agent. Present-but-empty is how resume tells that apart from a
// run recorded before versions were.
//
// RegisteredSHA256 stands in for a version when the definition was a
// registered agent, whose row is rewritten in place: the digest of the row the
// run started on. "" for every other source, and on a run recorded before it
// existed, which resumes by name as before.
//
// Static marks a run that started on the operator's static configuration
// (yaml, presets, bundles), which a registered agent or a tenant's AgentDef of
// the same name can shadow later; a resume reads the static definition again.
// false for every other source, and on a run recorded before it existed, which
// resumes by name as before.
//
// TeamDefID marks a run of a team's OWN agent, with the team version it was
// read from. A resume reads it from that version and nowhere else — never from
// a global agent that has the same full name by then. "" for every other
// source.
type agentVersionRecord struct {
	DefID            string `json:"def_id,omitempty"`
	RegisteredSHA256 string `json:"registered_sha256,omitempty"`
	Static           bool   `json:"static,omitempty"`
	TeamDefID        string `json:"team_def_id,omitempty"`
}

// agentVersionOf records the version def was read from.
func agentVersionOf(def config.AgentDef) *agentVersionRecord {
	return &agentVersionRecord{DefID: def.DefID, RegisteredSHA256: def.RegisteredSHA256, Static: def.Static, TeamDefID: def.TeamDefID}
}

// spawnRecord is a sub-run's inherited ceiling, captured from the parent's
// context at spawn.
type spawnRecord struct {
	Volumes volumeCeilingRecord `json:"volumes"`
	// FanoutCap is the parallel_spawn width the child runs with: its parent's
	// run cap narrowed by its own definition's (tools.NarrowFanoutCap); 0 when
	// neither sets one and the cap lookup resolves the agent by name.
	FanoutCap int `json:"fanout_cap,omitempty"`
	// Resident marks a resident child (Agent op=open): a resume rebuilds it as
	// one — parked between its parent's sends, reachable by its run id.
	Resident bool `json:"resident,omitempty"`
	// AddressedAt is when (unix seconds) a resident child was last polled or
	// cancelled from a replica that does not hold it. Only the child's own
	// replica sees calls made on it, so this is how the others tell it the
	// child is in use: its idle reaper reads it before it reaps
	// (residentAddressedSince). Written at most once per
	// residentAddressedEvery.
	AddressedAt int64 `json:"addressed_at,omitempty"`
	// CryptoScopes is the parent run's effective Crypto key scopes at spawn —
	// the ceiling the child's own crypto_scopes were narrowed to. A resume
	// narrows again against it (resumedCryptoPolicy); absent means the parent
	// held none, so a sub-run recorded before this field resumes with none.
	CryptoScopes []string `json:"crypto_scopes,omitempty"`
	// RestoreScopes is the parent run's restore grant at spawn (RFC HW), the
	// ceiling the child's own restore_scopes were narrowed to. A resume narrows
	// again against it; absent means the parent held none.
	RestoreScopes []string `json:"restore_scopes,omitempty"`
	// ReleaseScopes is the parent run's document release grant at spawn (RFC
	// IB), as RestoreScopes is for restore. Absent means the parent held none.
	ReleaseScopes []string `json:"release_scopes,omitempty"`
	// ToolModes is the parent run's tool modes at spawn (RFC GL): every read
	// mode the child was held to beyond its own definition's. A resume adds
	// them again (resumedToolModes); absent means the parent held none.
	ToolModes map[string]string `json:"tool_modes,omitempty"`
	// GitRemote is the parent run's Git network grant at spawn (RFC FB): the
	// operations the child's own git_remote was narrowed to. A resume narrows
	// again against it. Absent means the parent had none, which is also what
	// a record written before the field means, since no run had a Git network
	// grant before it existed.
	GitRemote []string `json:"git_remote,omitempty"`
	// DocumentSync is the parent run's Document sync grant at spawn (RFC IC),
	// as GitRemote is for the Git network. Absent means the parent held none,
	// which is also what a record written before the field means.
	DocumentSync []string `json:"document_sync,omitempty"`
	// Workspace is the parent run's workspace grant at spawn (RFC GW): what
	// the child's own workspace was narrowed to. A resume narrows again
	// against it. Absent means the parent had none, which is also what a
	// record written before the field means, since no run had a workspace
	// grant before it existed.
	Workspace *config.AgentWorkspace `json:"workspace,omitempty"`
	// Webhooks is the parent run's outbound webhook grant at spawn (RFC HX):
	// the names the child's own webhooks were narrowed to. A resume narrows
	// again against it. Absent means the parent held none, which is also what
	// a record written before the field means, since no run held a webhook
	// grant before it existed.
	Webhooks []string `json:"webhooks,omitempty"`
	// OfferedOverrides is the override offer the child holds for its own
	// children: its parent's, passed down unchanged (tools.RunPolicy.Inherit),
	// so a grandchild of the offering run's definition takes that run's
	// overrides even through a child of another definition (A→B→A′). A resume
	// has no parent ctx to take it from and cannot rebuild it from the parent
	// chain without losing that case, so it is recorded. Present on every
	// sub-run recorded since — `{}` when the parent offered nothing — and
	// absent on one recorded before, which offers its own record on resume, as
	// every resumed sub-run did before.
	OfferedOverrides *offeredOverridesRecord `json:"offered_overrides,omitempty"`
}

// offeredOverridesRecord mirrors tools.RunOverridesValue. Record is the
// offering run's own configuration record, kept as JSON (not as opaque bytes)
// so a snapshot's literal scan reads inside it as it reads the rest.
type offeredOverridesRecord struct {
	Record    json.RawMessage `json:"record,omitempty"`
	DefID     string          `json:"def_id,omitempty"`
	AgentName string          `json:"agent_name,omitempty"`
	RunID     string          `json:"run_id,omitempty"`
}

// offeredOverridesRecordOf records the offer a child holds. Always non-nil:
// its presence is what tells a resume the offer was recorded. A record that is
// not JSON — never one this package marshalled — is left out rather than
// failing the marshal of the whole child record; the run id still lets a
// grandchild read the offering run's record from the store.
func offeredOverridesRecordOf(v tools.RunOverridesValue) *offeredOverridesRecord {
	rec := &offeredOverridesRecord{DefID: v.DefID, AgentName: v.AgentName, RunID: v.RunID}
	if len(v.Record) > 0 {
		if !json.Valid(v.Record) {
			slog.Warn("run_config: the run's override offer is not JSON; recording it without its record", "run_id", v.RunID)
		} else {
			rec.Record = json.RawMessage(v.Record)
		}
	}
	return rec
}

// value is the offer as the child held it.
func (r *offeredOverridesRecord) value() tools.RunOverridesValue {
	v := tools.RunOverridesValue{DefID: r.DefID, AgentName: r.AgentName, RunID: r.RunID}
	if len(r.Record) > 0 {
		v.Record = []byte(r.Record)
	}
	return v
}

// volumeCeilingRecord mirrors tools.VolumePolicyValue minus each binding's
// Root. The root is deliberately NOT recorded: a record travels in snapshots
// to other instances, and a path carried from one host's config must never
// become a binding on another's. Resume resolves each name again, now, the
// way a fresh run would (see recordedParentVolumes).
type volumeCeilingRecord struct {
	Active   bool                   `json:"active"`
	Bindings []volumeCeilingBinding `json:"bindings,omitempty"`
}

type volumeCeilingBinding struct {
	Name     string `json:"name"`
	ReadOnly bool   `json:"read_only"`
	Default  bool   `json:"default,omitempty"`
}

// spawnRecordOf captures a child's ceiling from its parent's volume policy and
// the fan-out cap the child runs with. Always non-nil: its presence is what
// tells resume the child's ceiling is known, including "the parent was not
// confined by volumes" (Active false), which a nil record cannot say.
func spawnRecordOf(parentVol tools.VolumePolicyValue, fanoutCap int) *spawnRecord {
	rec := &spawnRecord{
		Volumes:   volumeCeilingRecord{Active: parentVol.Active},
		FanoutCap: fanoutCap,
	}
	for _, b := range parentVol.Bindings {
		rec.Volumes.Bindings = append(rec.Volumes.Bindings, volumeCeilingBinding{
			Name: b.Name, ReadOnly: b.ReadOnly, Default: b.Default,
		})
	}
	return rec
}

// aclOriginRecord is the subject whose RFC EY set bound a run, and the
// transport its request arrived on, which a rule's condition may name. Not the
// rules themselves: a resume compiles the subject's set again
// (aclres.ResolveSubject), so a binding revoked or added while the run was
// paused holds when it resumes, as its definition is read again. Ids and a
// class only, never a bearer.
type aclOriginRecord struct {
	TenantID   string `json:"tenant_id"`
	Subject    string `json:"subject"`
	TokenDefID string `json:"token_def_id,omitempty"`
	// Class is the token class the set's baseline was chosen for
	// (aclres.ClassKey).
	Class     string `json:"class"`
	Transport string `json:"transport,omitempty"`
	// SourceIP is the client address of the request that started the run
	// (RFC FY Part E), re-stamped when the run outlives that request — a
	// resume, a queued run started after a restart — so a source_cidr
	// condition reads what it read at the start. "" for a run with no client
	// (a schedule's fire) or one recorded before it was kept.
	SourceIP string `json:"source_ip,omitempty"`
	// HeldTo is the other subjects whose rules bind the run too: the author of
	// a webhook whose run acts as its user (Subject). Their sets are compiled
	// again beside Subject's wherever it is.
	HeldTo []authz.SubjectRef `json:"held_to,omitempty"`
}

// noClientTransports are the origins that have no client by nature.
var noClientTransports = map[string]bool{"schedule": true, "": true}

// withOriginClient stamps ctx with what the record says of the starting
// request's client: its address when recorded; no client when the run came
// from a schedule (or an origin with no transport, a run the server itself
// started); otherwise nothing, so a source_cidr deny holds for a client
// request whose address was not kept (one recorded before this build).
func (o *aclOriginRecord) withOriginClient(ctx context.Context) context.Context {
	if ip := net.ParseIP(o.SourceIP); ip != nil {
		return authz.WithSourceIP(ctx, ip)
	}
	if noClientTransports[o.Transport] {
		return authz.WithNoClient(ctx)
	}
	return ctx
}

// sourceIPString is the address stamped on ctx, as recorded.
func sourceIPString(ctx context.Context) string {
	if ip := authz.SourceIPFrom(ctx); ip != nil {
		return ip.String()
	}
	return ""
}

// aclOriginOf records whose set eff is, with the transport on ctx; nil when
// no set binds the run.
//
// A caller whose set could not be read (auth.Principal.ACLFault: shadow mode
// starts the run all the same) is recorded too. Recorded as no one, the run
// would come back on its agent's full grants, under enforce as well, since
// nothing tells it from a run no one started.
func aclOriginOf(ctx context.Context, eff *authz.Effective) *aclOriginRecord {
	if eff == nil {
		p, _ := auth.PrincipalFromContext(ctx)
		if !p.ACLFault {
			return nil
		}
		ref := aclres.RefOf(p)
		if ref == nil {
			return nil
		}
		return &aclOriginRecord{
			TenantID: ref.TenantID, Subject: ref.Subject, TokenDefID: ref.TokenDefID,
			Class: ref.Class, Transport: authz.TransportFrom(ctx), SourceIP: sourceIPString(ctx),
		}
	}
	return &aclOriginRecord{
		TenantID: eff.Subject.TenantID, Subject: eff.Subject.ID, TokenDefID: eff.Subject.TokenDefID,
		Class: eff.Subject.Class, Transport: authz.TransportFrom(ctx), SourceIP: sourceIPString(ctx),
		HeldTo: eff.HeldTo(),
	}
}

// principal names the recorded caller for an audit record or a gate's
// refusal: ids only, no scopes.
func (o *aclOriginRecord) principal() auth.Principal {
	return auth.Principal{TenantID: o.TenantID, Subject: o.Subject, TokenDefID: o.TokenDefID}
}

// subject is the record as the resolver reads it.
func (o *aclOriginRecord) subject() authz.Subject {
	return authz.Subject{TenantID: o.TenantID, ID: o.Subject, TokenDefID: o.TokenDefID, Class: o.Class}
}

// additions is what the run added to its agent's hooks, as the record keeps
// it: a caller's, and a definition's with their source.
func (rc runConfigRecord) additions() hooks.Additions {
	var a hooks.Additions
	if rc.Hooks != nil {
		a.Hooks, a.ToolHooks = rc.Hooks.Hooks, rc.Hooks.ToolHooks
	}
	a.Sourced = rc.SourcedHooks
	return a
}

// runHostRecord mirrors tools.HostPolicyValue. HasList is carried explicitly
// because an EMPTY caller list means "allow nothing", which is not the same as
// "the caller sent no list at all" — a distinction the zero value erases.
type runHostRecord struct {
	AllowedHosts    []string `json:"allowed_hosts,omitempty"`
	HasList         bool     `json:"has_list,omitempty"`
	WebSearchFilter string   `json:"web_search_filter,omitempty"`
	NarrowOnly      bool     `json:"narrow_only,omitempty"`
}

// hostRecordOf captures a run's host policy, or nil when the caller narrowed
// nothing (so an unnarrowed run's record stays absent rather than carrying an
// empty object).
func hostRecordOf(p tools.HostPolicyValue) *runHostRecord {
	if !p.HasList && p.WebSearchFilter == "" && len(p.AllowedHosts) == 0 {
		return nil
	}
	return &runHostRecord{
		AllowedHosts:    p.AllowedHosts,
		HasList:         p.HasList,
		WebSearchFilter: p.WebSearchFilter,
		NarrowOnly:      p.NarrowOnly,
	}
}

// callerHosts returns the caller's list in the nil-vs-empty shape NarrowHosts
// reads: nil means "the caller sent no list", while a non-nil EMPTY list means
// "allow nothing". The JSON round trip erases that difference — omitempty drops
// an empty slice — which is the whole reason HasList is carried.
func (rc runConfigRecord) callerHosts() []string {
	if rc.Hosts == nil || !rc.Hosts.HasList {
		return nil
	}
	if rc.Hosts.AllowedHosts == nil {
		return []string{}
	}
	return rc.Hosts.AllowedHosts
}

// runToolsRecord holds the caller's tool list. A struct rather than a bare
// slice because the record's presence is the "a list was sent" bit: a non-nil
// EMPTY list narrows to no tools, and a nil one would read back as no list at
// all — a widening. Names has no omitempty, and callerTools reads null as empty.
type runToolsRecord struct {
	Names []string `json:"names"`
}

// toolsRecordOf records the caller's list as RunOnce handed it to filterTools:
// nil (no narrowing) records nothing, anything else is kept, empty included.
func toolsRecordOf(callerTools []string) *runToolsRecord {
	if callerTools == nil {
		return nil
	}
	return &runToolsRecord{Names: append([]string{}, callerTools...)}
}

// callerTools returns the recorded list in the nil-vs-empty shape filterTools
// reads: nil means no narrowing. A {"names": null} record narrows to nothing
// rather than widening; a "tools": null key decodes as absent, which this
// code never writes (the field is a pointer with omitempty).
func (rc runConfigRecord) callerTools() []string {
	if rc.Tools == nil {
		return nil
	}
	if rc.Tools.Names == nil {
		return []string{}
	}
	return rc.Tools.Names
}

// hostPolicy rebuilds the ctx value a resumed run needs, with the caller's list
// in the same nil-vs-empty shape the original run put on ctx.
func (rc runConfigRecord) hostPolicy() tools.HostPolicyValue {
	if rc.Hosts == nil {
		return tools.HostPolicyValue{}
	}
	return tools.HostPolicyValue{
		AllowedHosts:    rc.callerHosts(),
		HasList:         rc.Hosts.HasList,
		WebSearchFilter: rc.Hosts.WebSearchFilter,
		NarrowOnly:      rc.Hosts.NarrowOnly,
	}
}

// marshal encodes the record for the runs.run_config column. A marshal failure
// degrades to "no record": a run must never fail to START because its fidelity
// record could not be encoded, and an absent record resumes exactly the way
// every pre-existing run does.
func (rc runConfigRecord) marshal() json.RawMessage {
	b, err := json.Marshal(rc)
	if err != nil {
		slog.Warn("run_config: marshal failed; this run will resume from its definition", "err", err)
		return nil
	}
	return b
}

// decodeRunConfig reads a persisted record. A run started before the column
// existed — or one whose record is corrupt — returns ok=false, and the caller
// re-derives from the definition, which is the behaviour every run had before
// the record existed.
func decodeRunConfig(raw json.RawMessage) (runConfigRecord, bool) {
	if len(raw) == 0 {
		return runConfigRecord{}, false
	}
	var rc runConfigRecord
	if err := json.Unmarshal(raw, &rc); err != nil {
		slog.Warn("run_config: decode failed; resuming from the agent definition instead", "err", err)
		return runConfigRecord{}, false
	}
	return rc, true
}

// runConfigWriteAttempts bounds updateRunConfig's retries. A run's record has a
// handful of writers, each writing once per operator action or arming change,
// so losing this many reads in a row means something is writing in a loop.
const runConfigWriteAttempts = 8

// errRunConfigContended is updateRunConfig giving up after
// runConfigWriteAttempts refused writes.
var errRunConfigContended = errors.New("run config: another writer kept changing it; not written")

// errRunConfigUnreadable is a change refusing to overwrite a stored record
// that does not decode.
var errRunConfigUnreadable = errors.New("run config: stored record does not decode; not overwritten")

// updateRunConfig applies change to the run's stored record and writes the
// result back only over the record it read, re-reading and re-applying when
// another writer got there first. It returns the record as written.
//
// Every writer that edits a field of a live run's record goes through here.
// Each used to read the record, set its field and replace the column, so two
// of them interleaving (a retune landing as a team member's review arming
// flips) wrote back two versions of the same read, and the later one erased
// the other's field. change must therefore be a pure edit of rec: it may run
// more than once. unreadable is a stored record that does not decode; change
// decides whether to overwrite it, and any error it returns aborts the write.
func (s *Server) updateRunConfig(ctx context.Context, runID string, change func(rec *runConfigRecord, unreadable bool) error) (runConfigRecord, error) {
	return updateRunConfigIn(ctx, s.store, runID, change)
}

// updateRunConfigIn is updateRunConfig on st, for a writer that holds the
// store but not the server (the pause gate).
func updateRunConfigIn(ctx context.Context, st store.Store, runID string, change func(rec *runConfigRecord, unreadable bool) error) (runConfigRecord, error) {
	for attempt := 0; attempt < runConfigWriteAttempts; attempt++ {
		run, err := st.GetRun(ctx, runID)
		if err != nil {
			return runConfigRecord{}, err
		}
		rec, ok := decodeRunConfig(run.RunConfig)
		if err := change(&rec, !ok && len(run.RunConfig) > 0); err != nil {
			return runConfigRecord{}, err
		}
		written, err := st.SetRunConfigCAS(ctx, runID, run.RunConfig, rec.marshal())
		if err != nil {
			return runConfigRecord{}, err
		}
		if written {
			return rec, nil
		}
	}
	return runConfigRecord{}, errRunConfigContended
}

// toolChoiceSpent reports whether a paused run already used up its tool_choice
// before it paused (RFC DI), read from the run's OWN events.
//
// Resume re-enters the loop, and the loop starts each entry with a fresh
// policy, so without this a resumed run would force its first call a second
// time — after the run's actual first call happened hours earlier. A session
// continuation is unaffected: it is a new run with no events of its own yet.
//
// A store read failure counts as not spent: re-forcing once is a smaller harm
// than dropping a choice the run never got to use.
//
// A RETUNE starts the count over. tc is the run's current choice, and the
// operator override event naming tool_choice (written when the retune was made)
// means the calls before it spent a DIFFERENT choice. Known imprecision: a run
// retuned while mid-turn keeps its old choice until its next operator turn, so
// that turn's call — completing after the marker — is counted against the new
// choice if the run is paused before that turn.
func toolChoiceSpent(ctx context.Context, st store.Store, runID string, tc *config.ToolChoice) bool {
	if tc.IsZero() || st == nil || tc.EffectiveUntil() == config.ToolChoiceUntilAlways {
		return false
	}
	const page = 500
	var after int64
	spent := false
	voidable := false // spent by a call of a turn that is not accepted yet
	for {
		evs, err := st.GetRunEventsSince(ctx, runID, after, page)
		if err != nil {
			return false
		}
		for _, ev := range evs {
			after = ev.Seq
			switch {
			case ev.Type == string(providers.EventOverride):
				var pe providers.Event
				if json.Unmarshal(ev.Payload, &pe) == nil && pe.Override != nil &&
					slices.Contains(pe.Override.Fields, "tool_choice") {
					spent, voidable = false, false
				}
			case voidable && ev.Type == string(providers.EventUsage):
				voidable = false
			case voidable && (ev.Type == string(providers.EventRetry) || ev.Type == string(providers.EventProviderFallback)):
				// The call's turn broke off and was asked for again.
				spent, voidable = false, false
			case spent:
			case tc.EffectiveUntil() == config.ToolChoiceUntilFirstCall && ev.Type == string(providers.EventUsage):
				spent = true // a model call completed
			case tc.EffectiveUntil() == config.ToolChoiceUntilUntilCalled && ev.Type == string(providers.EventToolCall):
				var pe providers.Event
				if json.Unmarshal(ev.Payload, &pe) == nil && pe.ToolUse != nil &&
					(tc.Mode == config.ToolChoiceModeRequired || pe.ToolUse.Name == tc.Name) {
					spent, voidable = true, true
				}
			}
		}
		if len(evs) < page {
			return spent
		}
	}
}

// reviewRecord is the record's Review for a run that starts armed or not: a
// run that was never armed leaves the field absent, so its record is
// byte-identical to one written before review existed.
func reviewRecord(armed bool) *bool {
	if !armed {
		return nil
	}
	return &armed
}

// reviewTTL is the run's review deadline as a duration (0 = none).
func (rc runConfigRecord) reviewTTL() time.Duration {
	return time.Duration(rc.ReviewTTLSeconds) * time.Second
}

// positiveOrZero treats a non-positive count as unset, the way
// run_timeout_seconds does.
func positiveOrZero(n int) int {
	if n < 0 {
		return 0
	}
	return n
}
