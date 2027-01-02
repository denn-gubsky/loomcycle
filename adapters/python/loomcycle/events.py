"""Typed wrappers over the proto Event message.

The wire shape is dictated by ``loomcycle_pb2.Event`` — but exposing
the raw protobuf type to callers leaks an implementation detail
(generated code can change between proto compiler versions; users
shouldn't have to import ``loomcycle._generated`` to type-check
their handlers). Mirror the fields here as a frozen dataclass.
"""

from __future__ import annotations

import json
from dataclasses import dataclass, field
from typing import Any, Optional


@dataclass(frozen=True)
class ToolUse:
    """One ``tool_use`` block emitted by the model."""

    id: str
    name: str
    # Raw JSON bytes — the model's tool_use input. Decode with
    # ``json.loads(input)`` if you want the parsed shape; left as
    # bytes here so the caller's decoder owns the JSON parser
    # (a downstream might want yajl or orjson for hot paths).
    input: bytes


@dataclass(frozen=True)
class Usage:
    """Per-call token accounting."""

    input_tokens: int
    output_tokens: int
    cache_creation_tokens: int
    cache_read_tokens: int
    model: str = ""
    # The long-TTL part of cache_creation_tokens (RFC IL).
    cache_write_long_tokens: int = 0
    # True when the provider did not say how much of the prompt came from
    # cache: the cache fields then read 0 for "not reported".
    cache_unknown: bool = False


@dataclass(frozen=True)
class Retry:
    """Rate-limit retry telemetry. Fired when a provider 429 is being
    retried with backoff; gives adapters live "waiting on rate
    limit" feedback to surface in their UI."""

    provider: str
    attempt: int
    wait_ms: int
    reason: str  # "header" | "schedule"
    # The failed call had streamed part of its answer. The text, thinking and
    # tool calls received since the last accepted turn are void: clear them,
    # the turn is asked for again. None of those tools ran.
    discards_attempt: bool = False


@dataclass(frozen=True)
class FallbackInfo:
    """Payload on ``provider_fallback`` events: the run moved to another
    provider, after a failure or (``reason`` ``"queue_wait"``) to skip a queue.
    Mirrors ``providers.FallbackInfo``."""

    failed_provider: str
    failed_model: str
    new_provider: str
    new_model: str
    attempt: int
    user_tier: str
    reason: str
    cause_error: str = ""
    # As ``Retry.discards_attempt``.
    discards_attempt: bool = False


@dataclass(frozen=True)
class HostWidening:
    """Structured payload on ``host_widened`` events (v0.8.17+).

    Emitted once per dispatched tool call whose Pre-hook
    ``allow_hosts`` grant fired. Operators correlate
    ``(tool_call_id, url, hosts_added)`` to detect confused-deputy
    patterns where the hook echoes the model's requested host
    without independent validation. Mirrors
    ``providers.HostWideningEventInfo`` on the Go side."""

    tool_call_id: str
    tool_name: str
    url: str
    hook_owner: str
    hook_name: str
    hosts_added: tuple  # tuple of str — frozen for the dataclass


@dataclass(frozen=True)
class AwaitingInput:
    """Structured payload on ``awaiting_input`` events (RFC AI) — a
    persistent interactive run parked at end_turn. ``since_turn`` is the
    iteration it parked after. ``expires_at`` (RFC 3339, UTC) is when a team
    walk member's park ends by itself; empty when it has no deadline. Mirrors
    ``providers.AwaitingInputEventInfo``."""

    since_turn: int
    expires_at: str = ""


@dataclass(frozen=True)
class PromptSuggestion:
    """Structured payload on ``prompt_suggestion`` events (RFC IS): the
    operator's likely next message while an interactive run is parked.
    Show it; never send it unasked. Never stored, so a replay has none; a
    re-attach gets the current one. Mirrors
    ``providers.PromptSuggestionEventInfo``."""

    text: str
    since_turn: int


@dataclass(frozen=True)
class AwaitingChildren:
    """Structured payload on ``awaiting_children`` events — the run ended its
    turn with background (poll-mode) children outstanding and waits for them
    before its next turn. ``child_run_ids`` names them; ``since_turn`` is the
    iteration it ended its turn at. Mirrors
    ``providers.AwaitingChildrenEventInfo``."""

    child_run_ids: tuple  # tuple of str — frozen for the dataclass
    since_turn: int


@dataclass(frozen=True)
class ChildrenNote:
    """Structured payload on ``children_note`` events — the runtime note that
    ends a run's wait for its background children, as the model reads it.
    ``child_run_ids`` names the children it reports. ``wake`` is True when
    the note ended a park for the operator because the run was started with
    ``wake_on_child_end`` (RFC IA). Mirrors ``providers.ChildrenNoteEventInfo``."""

    text: str
    child_run_ids: tuple = ()  # tuple of str — frozen for the dataclass
    wake: bool = False


@dataclass(frozen=True)
class TeamTakes:
    """How much of one transition's ``max_takes`` a team walk has used."""

    from_: str
    on: str
    to: str
    taken: int = 0
    max_takes: int = 0


@dataclass(frozen=True)
class TeamProgress:
    """Structured payload on ``team_progress`` events, on a team walk's own
    run: the state it entered, which entry of it this is (``iteration`` of
    ``iteration_limit``) and the team's limited transitions. ``limit`` is
    ``"state"`` or ``"transition"`` when a used-up limit sent the walk there.
    ``visit`` and the counts are 0 at an end state. Mirrors
    ``providers.TeamProgressInfo``."""

    state: str
    visit: int = 0
    iteration: int = 0
    iteration_limit: int = 0
    limit: str = ""
    takes: tuple = ()  # tuple of TeamTakes


def _team_progress(p) -> "TeamProgress":
    return TeamProgress(
        state=p.state,
        visit=p.visit,
        iteration=p.iteration,
        iteration_limit=p.iteration_limit,
        limit=p.limit,
        takes=tuple(
            TeamTakes(from_=getattr(t, "from"), on=t.on, to=t.to, taken=t.taken, max_takes=t.max_takes)
            for t in p.takes
        ),
    )


@dataclass(frozen=True)
class TeamStep:
    """Structured payload on ``team_step`` events, on a team walk's own run:
    how one step ended. ``outcome`` is ``done``, ``failed``, ``cancelled`` or
    ``skipped`` (the state's own limit was used up and its handler did not run;
    ``visit`` is then 0). ``edge`` is the transition taken and ``next`` where
    the walk went, empty where it ended. ``limit`` is ``"state"`` or
    ``"transition"`` when a used-up limit decided that. The times are RFC 3339,
    UTC. The answer is in the member's run, whose state_visit is ``visit``.
    Mirrors ``providers.TeamStepInfo``."""

    state: str
    handler: str
    outcome: str
    visit: int = 0
    agent: str = ""
    edge: str = ""
    next: str = ""
    limit: str = ""
    cancelled_run: str = ""
    error: str = ""
    started_at: str = ""
    ended_at: str = ""


@dataclass(frozen=True)
class ReviewVerdict:
    """Structured payload on ``review_verdict`` events: how a hold for review
    ended. ``verdict`` is ``approved``, ``sent_back`` (rejected with feedback,
    which is the user turn that follows), ``rejected``, ``expired`` or
    ``released`` (review was turned off while the run was held, so nobody
    approved the answer). ``round`` is the one of ``awaiting_review``, and
    ``at`` is RFC 3339, UTC. Who ruled is not in it. Mirrors
    ``providers.ReviewVerdictInfo``."""

    verdict: str
    round: int
    at: str


@dataclass(frozen=True)
class TeamDecision:
    """Structured payload on ``team_decision`` events: one visit of a team
    walk to a decision state, recorded on the walk's own run. ``visit`` is the
    walk's ordinal of state visits (the number a member run carries as its
    state_visit), ``edge`` the transition taken and ``next`` the state it
    leads to. ``answer`` is the model's answer as JSON bytes: an object with
    ``model``, ``provider``, ``served_model``, ``answers`` and ``usage``.
    Mirrors ``providers.TeamDecisionInfo``."""

    state: str
    visit: int
    edge: str
    next: str
    answer: bytes = b""


@dataclass(frozen=True)
class AwaitingReview:
    """Structured payload on ``awaiting_review`` events (RFC DJ) — a run armed
    for review finished its answer and is held for an operator's verdict
    (:meth:`LoomcycleClient.review_run`). ``round`` is 1 on the first answer
    and counts up with each revision. Mirrors
    ``providers.AwaitingReviewEventInfo``."""

    since_turn: int
    round: int
    # RFC 3339 UTC: when the hold ends as rejected if nobody rules on it.
    # Empty when the run has no review deadline.
    expires_at: str = ""
    # The agent_stop hook ("<owner>/<name>") that held the answer. Empty when
    # review arming held it; disarming review releases only that kind.
    held_by: str = ""


@dataclass(frozen=True)
class SubagentHold:
    """Structured payload on ``subagent_hold`` events — on a parent's stream,
    a sub-agent it started through the Agent tool is held for a verdict
    (``state`` "held"; rule on it with :meth:`LoomcycleClient.review_run` on
    ``subagent_run_id``) or has ended (``state`` "released", with ``status``).
    Mirrors ``providers.SubagentHoldEventInfo``."""

    subagent: str
    subagent_run_id: str
    state: str
    held_by: str = ""
    round: int = 0
    expires_at: str = ""
    status: str = ""


@dataclass(frozen=True)
class UserInput:
    """Structured payload on ``steer`` events (RFC AI) — an operator
    steering message drained into the conversation, or (on a
    ``stream_run`` re-attach) a replayed operator turn (``source="replay"``).
    Mirrors ``providers.UserInputEventInfo``."""

    text: str
    source: str  # "api" | "webui" | "replay"
    seen_at: str  # RFC3339Nano


@dataclass(frozen=True)
class LimitInfo:
    """Structured payload on ``limit`` events (RFC AW per-scope token budgets).

    Names which scope tripped, how hard (``soft`` warns and the run continues;
    ``hard`` means the NEXT run is refused at admission), and where the scope
    stands against its ceiling. No secrets: ``scope``/``scope_id`` are a
    tenant/subject id (already non-secret, like user_id) and the counts are
    integers. Mirrors ``providers.LimitInfo`` on the Go side."""

    scope: str  # "operator" | "tenant" | "user" | "app_binding" (RFC IO program budget)
    scope_id: str  # tenant id (scope=tenant), user subject (scope=user), "" (operator)
    severity: str  # "soft" | "hard"
    window: str  # "month" (calendar month, UTC) in Phase 1
    used: int  # scope's month-to-date token total at the crossing
    limit: int  # the tier that was crossed (soft or hard ceiling)
    message: str = ""  # human-readable banner (optional)


@dataclass(frozen=True)
class FileCapturedInfo:
    """Structured payload on ``file_captured`` events: a file a tool returned,
    kept in the run tree's inbox volume instead of reaching the model as bytes;
    and on ``file_stored`` events: a file the File tool wrote into a named
    volume (keep, copy, render with ``to``), a copy that outlives the run.
    Never the bytes, never a URL's query string. Mirrors
    ``providers.FileCapturedInfo`` on the Go side."""

    ref: str  # file_captured: volume:inbox:<dir>/<name>; file_stored: volume:<volume>:<path>
    media_type: str
    size: int
    sha256: str  # hex
    origin: str  # file_captured: mcp:<server>/<tool> | http | webfetch | download:<host>
    run_id: str = ""  # the run whose tool call returned (or wrote) it
    # Set on file_stored only.
    volume: str = ""
    path: str = ""  # inside the volume
    from_ref: str = ""  # the reference the bytes were read from; empty for a render
    op: str = ""  # keep | copy | render
    download_path: str = ""  # GET /v1/volumes/<volume>/files/<path>, segments escaped; "" for a static volume without downloads: true
    # A folder copy's summary event only: the files placed past the first 100
    # reported one by one. That event's ref (ending in "/") and path name the
    # destination folder, from_ref the source folder, size the unreported
    # files' total bytes; sha256, media_type and download_path are "".
    more_files: int = 0


@dataclass(frozen=True)
class SurfaceInfo:
    """Structured payload on ``surface``, ``surface_closed`` and
    ``surface_parked`` events: a page the run exposed from its workspace (RFC
    GW D24). ``surface_parked`` is a persistent surface that outlived its run
    (RFC IH §6.13): it stays open, served as last drawn. Never a bearer, a
    ticket or a host path. Mirrors ``providers.SurfaceInfo`` on the Go side."""

    exposure_id: str
    workspace: str = ""  # surface: the workspace's name in its run
    title: str = ""
    kind: str = ""  # page | panel
    base_path: str = ""  # the exposure route's prefix
    expires_at: str = ""  # RFC 3339 idle deadline when told; moves with use
    reason: str = ""  # surface_closed: unexposed | released | idle | lost
    fluid: int = 0  # FluidUI protocol version of a shell-drawn surface (RFC HM); 0 otherwise


@dataclass(frozen=True)
class WorkspaceSurfaceState:
    """One page of a workspace on ``workspace_lost`` / ``workspace_ready``.
    ``page_kept``: the page is still live. On ``workspace_lost`` a page whose
    surface channels could not be dropped stays live; ``False`` is a page that
    closed (it also gets ``surface_closed``, reason ``lost``)."""

    exposure_id: str
    page_kept: bool = False


@dataclass(frozen=True)
class WorkspaceStateInfo:
    """Structured payload on ``workspace_lost`` and ``workspace_ready`` events:
    a workspace the run owns was lost (its worker went away) or is ready
    again, whether or not it showed a page. Never a credential, a host path or
    a worker's address. Mirrors ``providers.WorkspaceStateInfo`` on the Go
    side."""

    workspace: str
    surfaces: tuple = ()  # WorkspaceSurfaceState, the pages it showed


@dataclass(frozen=True)
class AppCallInfo:
    """Structured payload on ``app_call`` events: one call a workspace
    program made through its run (RFC IO). ``outcome`` is ok, error or
    refused; ``code`` names the refusal. ``input`` and ``result`` are cut to a
    few KiB and masked as a tool call's are, and empty in a run that stores no
    content. Never the binding's address, a credential or a host path.
    Mirrors ``providers.AppCallInfo`` on the Go side."""

    workspace_id: str
    tool: str
    outcome: str
    workspace: str = ""
    binding: int = 0
    seq: int = 0
    op: str = ""
    code: str = ""
    duration_ms: int = 0
    request_bytes: int = 0
    result_bytes: int = 0
    input: str = ""
    result: str = ""
    # Set only on a summary record (outcome "unrecorded", tool ""): the
    # binding's calls over its record cap, counted, as AppCallCount.
    unrecorded: tuple = ()


@dataclass(frozen=True)
class AppCallCount:
    """How many of a binding's calls with one tool, op, outcome and code went
    unrecorded (an ``app_call`` summary record). Tool ``other`` counts those
    past the summary's bound on distinct keys. Mirrors
    ``providers.AppCallCount``."""

    tool: str
    outcome: str
    count: int
    op: str = ""
    code: str = ""


@dataclass(frozen=True)
class InterruptionInfo:
    """Structured payload on ``interruption_pending`` events: the question a
    run asked (RFC HG D6). With ``options``, an answer must be one of them
    unless ``allow_other`` is set, when an answer of the person's own is
    accepted too. Mirrors ``providers.InterruptionEventInfo`` on the Go side."""

    interrupt_id: str
    kind: str = ""  # question
    question: str = ""
    options: tuple[str, ...] = ()  # empty = a free-text answer
    context: str = ""
    priority: str = ""  # low | normal | high
    expires_at: str = ""  # RFC 3339; "" = no timeout
    allow_other: bool = False
    # How much the agent recommends an option, by the option's text, above 0.0
    # up to 1.0 (RFC IQ); an option not in it is unmarked. Display only.
    recommended: dict[str, float] = field(default_factory=dict)
    # Set when a team walk asks because it is paused: what it is paused on,
    # without the pending prompts (they are on the interrupt). None otherwise.
    walk_pause: Optional[dict[str, Any]] = None


@dataclass(frozen=True)
class ChannelEventInfo:
    """Structured payload on ``channel_publish`` and ``channel_delivery``
    events: the channel, the message and a preview of its payload.
    ``listener`` and ``wake`` mark a delivery to a run listening to the
    channel (RFC HL). Mirrors ``providers.ChannelEventInfo`` on the Go side."""

    channel: str
    message_id: str = ""
    scope: str = ""  # agent | user | tenant | global
    scope_id: str = ""
    payload_bytes: int = 0
    payload_preview: str = ""  # the first 200 characters
    dropped_oldest: int = 0  # channel_publish: messages trimmed on overflow
    cursor: str = ""  # channel_delivery: the cursor after this message
    listener: bool = False  # a delivery to a listening run
    wake: bool = False  # the run listens to the channel with wake
    # A listener's delivery: who published, as stored, and its kind (app |
    # runtime | person | component on a workspace's own channel, subject
    # elsewhere; component is a FluidUI custom component, never the person).
    publisher: str = ""
    publisher_kind: str = ""
    # A listener's delivery from a shared FluidUI surface (RFC IH): the
    # person's role when the runtime published it (owner | participant), or
    # agent for an agent member's act.
    publisher_role: str = ""
    # A listener's delivery of an agent member's act on a shared FluidUI
    # surface (RFC IH §6.10): the user it acted for. publisher_kind is then
    # agent, never person.
    acting_for: str = ""
    # A listener's delivery: the message's whole JSON text when it is at most
    # 16 KiB. The publisher's content, untrusted.
    payload: str = ""


@dataclass(frozen=True)
class TranscriptionInfo:
    """Structured payload on ``transcription`` events: one OCR or
    speech-to-text pass a File tool call made over an inbox file — the
    source, the engine, the units and tokens spent and the cost. Never the
    transcribed text. Mirrors ``providers.TranscriptionInfo`` on the Go side."""

    ref: str  # the source file, volume:inbox:<dir>/<name>
    purpose: str  # "ocr" | "stt"
    engine: str  # the configured engine: "vision", "openai-audio", "command", …
    status: str  # "ok" | "partial" | "failed"
    out: str = ""  # the Markdown the pass wrote, when it wrote one
    provider: str = ""  # the concrete pair the engine called, when it called a model
    model: str = ""
    pages: int = 0  # pages sent to an OCR engine
    seconds: float = 0.0  # audio duration sent to a speech-to-text engine
    input_tokens: int = 0
    output_tokens: int = 0
    cost: Optional[float] = None  # None when the pair is unpriced — not the same as free
    currency: str = ""
    dry_run: bool = False  # an estimate: no engine was called, nothing was spent
    run_id: str = ""  # the run whose tool call made the pass
    error: str = ""  # why it failed or stopped early; never a secret, a URL query or file content


@dataclass(frozen=True)
class AdmissionInfo:
    """Structured payload on ``queued`` and ``admitted`` events, and on
    ``call_queued`` and ``call_admitted``.

    ``queued``: the run was accepted but waits for a run slot — ``reason`` says
    why (``"user_cap"``: its user already has its cap of runs active;
    ``"tenant_cap"``: its tenant has;
    ``"global_cap"``: every run slot is taken;
    ``"sub_run_cap"``, for a sub-agent: every sub-run slot is) and ``position`` its place when
    queued, 1 being the next to start (for ``user_cap`` it counts only the same
    user's waiting runs). ``admitted``: it got its slot; ``wait_ms`` is how long
    it waited.

    ``call_queued`` / ``call_admitted``: the same for one model call of a
    running run, waiting for its provider — ``reason`` is ``"lane"`` (every
    slot of the call lane is taken) or ``"models_in_flight"`` (the provider has
    its cap of models in flight), and ``provider`` / ``kind`` name the lane.
    Mirrors ``providers.AdmissionInfo`` on the Go side."""

    reason: str = ""  # "user_cap" | "tenant_cap" | "global_cap" | "sub_run_cap" | "walk_limit" | "lane" | "models_in_flight"
    position: int = 0  # place when queued, 1 = next served (on *queued)
    wait_ms: int = 0  # how long the run or call waited (on *admitted)
    provider: str = ""  # the call lane's provider id (on call_*)
    kind: str = ""  # the call lane's model kind, e.g. "chat" (on call_*)


@dataclass(frozen=True)
class CapabilityInertInfo:
    """Structured payload on ``capability_inert`` events.

    One tool the agent HOLDS and cannot use, because the capability gate that
    tool reads grants nothing. Server-generated and emitted ONCE at run start —
    the condition belongs to the definition, not to any one call.

    It carries the FIX as well as the fact: the governing yaml key is not
    guessable from the tool name, which is most of why this failure was hard to
    act on. Mirrors ``providers.CapabilityInertInfo`` on the Go side."""

    tool: str  # the granted tool, as named in the agent's `tools`
    # The yaml key that governs it, e.g. "agent_def_scopes"; or "mcp_discovery":
    # the tools of an MCP server (tool is "mcp__<server>__*") could not be
    # listed at run start, and message has the reason code.
    gate: str
    message: str = ""  # names the tool, the gate, and what to set


@dataclass(frozen=True)
class OverrideInfo:
    """Structured payload on ``override`` events (RFC DC per-run overrides).

    A run's own configuration changed WHILE IT WAS RUNNING, because an operator
    retuned it. Distinct from a provider fallback on purpose: a fallback means
    the runtime moved the run because something failed, this means a person
    chose to, and the two want opposite responses from a consumer.

    Names what MOVED rather than what the settings now are — "the configuration
    changed" answers nothing for someone trying to explain why the answers got
    different after turn 12. Carries only operator-chosen configuration whose
    effects are already visible: a model name, a budget. No credential, no
    operator host. Mirrors ``providers.OverrideInfo`` on the Go side."""

    source: str  # who changed it; "operator" today
    from_model: str = ""  # "provider/model" before, when routing moved
    to_model: str = ""  # "provider/model" after
    fields: tuple[str, ...] = ()  # the override keys the request actually set


@dataclass(frozen=True)
class ContextEvictInfo:
    """Payload on ``context_evict`` events (RFC JN): tool results taken out of
    the context the model is sent, each replaced by a one-line stub. The stored
    transcript keeps them. Mirrors ``providers.ContextEvictEventInfo``."""

    phase: str  # "requested" (the agent asked) | "applied" (stubs in place)
    tool_use_ids: tuple[str, ...] = ()
    reason: str = ""  # the agent's own words; may be empty
    trigger: str = ""  # self | policy | duplicate | superseded | unload
    now: bool = False  # requested: an immediate eviction was asked for
    freed_chars: int = 0  # applied: the text removed less the stubs


@dataclass(frozen=True)
class CallRef:
    """One tool call: the tool's name and its argument object as JSON bytes."""

    tool: str
    input_json: bytes = b""


@dataclass(frozen=True)
class CallFormat:
    """What a correct call to a documented tool looks like, taken from the
    operation's help article. Carried on a failed tool call whose shape may
    be the cause."""

    tool: str
    op: str = ""  # empty when the call named no valid op
    example_json: bytes = b""  # the argument object of one correct call
    operations: tuple[str, ...] = ()  # only when the op was missing or unknown
    reference: Optional[CallRef] = None  # the call that returns the full article


@dataclass(frozen=True)
class ErrorInfo:
    """The machine-readable half of a failure.

    Carried on ``type="error"`` frames (a terminal run failure), on a failed
    ``tool_result`` frame, and on :class:`SubstrateToolRefusedError`. ``None``
    on every other event type AND on a failure the runtime cannot categorise —
    there is deliberately no "unknown" category, because a bucket that carries
    no decision is worse than an absent field. ``category`` is empty only on a
    failed tool call not yet classified that still carries ``call_format``.
    """

    category: str  # "transient" | "validation" | "business" | "permission" | "cancelled"
    is_retryable: bool
    description: str = ""
    # Optional backoff hint in milliseconds, meaningful only when
    # is_retryable. ``None`` rather than 0 because an absent hint and a
    # zero one are opposite instructions: "wait as you judge best"
    # versus "retry immediately".
    retry_after_ms: Optional[int] = None
    # The correct shape of the call that failed, on a failed tool call where
    # the shape may be the cause.
    call_format: Optional[CallFormat] = None


def error_info_from_pb(ei) -> ErrorInfo:
    """Maps a ``loomcycle.v1.ErrorInfo`` message onto :class:`ErrorInfo`."""
    cf: Optional[CallFormat] = None
    if ei.HasField("call_format"):
        pcf = ei.call_format
        ref: Optional[CallRef] = None
        if pcf.HasField("reference"):
            ref = CallRef(tool=pcf.reference.tool, input_json=bytes(pcf.reference.input_json))
        cf = CallFormat(
            tool=pcf.tool,
            op=pcf.op,
            example_json=bytes(pcf.example_json),
            operations=tuple(pcf.operations),
            reference=ref,
        )
    return ErrorInfo(
        category=ei.category,
        is_retryable=ei.is_retryable,
        description=ei.description,
        retry_after_ms=ei.retry_after_ms if ei.HasField("retry_after_ms") else None,
        call_format=cf,
    )


@dataclass(frozen=True)
class HookDecision:
    """Structured payload on ``hook_decision`` events (RFC DK) — what one
    hook did to one tool call, or to the run. ``decision`` is ``deny``,
    ``rewrite_input``, ``rewrite_output``, ``context``, ``block``, ``hold``
    or ``unavailable``; ``block`` and ``hold`` are agent_stop's, and
    ``tool_use_id`` / ``tool_name`` are empty for agent_start / agent_stop.
    ``updated_input`` (JSON bytes) is the input the tool ran with after a
    rewrite. A ``channel_publish`` hook decides on a channel message instead:
    ``channel`` and ``message_id`` name it, and ``decision`` is ``release``,
    ``rewrite_body``, ``drop``, ``hold`` or ``unavailable``. Mirrors
    ``providers.HookDecisionInfo``."""

    hook: str
    phase: str
    tool_use_id: str
    tool_name: str
    decision: str
    fail_mode: str = ""
    reason: str = ""
    updated_input: bytes = b""
    additional_context: str = ""
    channel: str = ""
    message_id: str = ""


@dataclass(frozen=True)
class AgentEvent:
    """One frame from a Run/Continue stream.

    Field semantics mirror loomcycle's ``providers.Event`` Go type
    1:1. The proto encoding nullable-message fields as
    sub-messages translates here to ``Optional[T]`` for tool_use /
    usage / retry / host_widening — they're only set on events of
    the matching type. Adapters should switch on ``event.type`` to
    know which sub-fields to read.
    """

    # "text" | "tool_use" | "tool_result" | "usage" | "retry" |
    # "done" | "error" | "session" | "agent" | "host_widened"
    type: str
    text: str = ""
    tool_use: Optional[ToolUse] = None
    usage: Optional[Usage] = None
    retry: Optional[Retry] = None
    host_widening: Optional[HostWidening] = None
    awaiting_input: Optional[AwaitingInput] = None
    prompt_suggestion: Optional[PromptSuggestion] = None
    awaiting_children: Optional[AwaitingChildren] = None
    children_note: Optional[ChildrenNote] = None
    awaiting_review: Optional[AwaitingReview] = None
    subagent_hold: Optional[SubagentHold] = None
    hook_decision: Optional[HookDecision] = None
    team_decision: Optional[TeamDecision] = None
    team_progress: Optional[TeamProgress] = None
    team_step: Optional[TeamStep] = None
    review_verdict: Optional[ReviewVerdict] = None
    user_input: Optional[UserInput] = None
    limit: Optional[LimitInfo] = None
    file: Optional[FileCapturedInfo] = None
    transcription: Optional[TranscriptionInfo] = None
    surface: Optional[SurfaceInfo] = None
    workspace_state: Optional[WorkspaceStateInfo] = None
    app_call: Optional[AppCallInfo] = None
    interruption: Optional[InterruptionInfo] = None
    channel: Optional[ChannelEventInfo] = None
    admission: Optional[AdmissionInfo] = None
    capability_inert: Optional[CapabilityInertInfo] = None
    override: Optional[OverrideInfo] = None
    context_evict: Optional[ContextEvictInfo] = None
    fallback: Optional[FallbackInfo] = None
    error_info: Optional[ErrorInfo] = None
    error: str = ""
    is_error: bool = False
    stop_reason: str = ""
    # On a "started" event: the OpenTelemetry trace the run is recorded in;
    # "" when tracing is off or the trace is not sampled.
    trace_id: str = ""

    @classmethod
    def _from_proto(cls, ev) -> "AgentEvent":
        """Convert a generated ``loomcycle_pb2.Event`` into the public
        ``AgentEvent``. Internal use — exposed via the package only
        through ``client.run_streaming``."""
        tu: Optional[ToolUse] = None
        if ev.HasField("tool_use"):
            tu = ToolUse(
                id=ev.tool_use.id,
                name=ev.tool_use.name,
                input=ev.tool_use.input,
            )
        u: Optional[Usage] = None
        if ev.HasField("usage"):
            u = Usage(
                input_tokens=ev.usage.input_tokens,
                output_tokens=ev.usage.output_tokens,
                cache_creation_tokens=ev.usage.cache_creation_tokens,
                cache_read_tokens=ev.usage.cache_read_tokens,
                model=ev.usage.model,
                cache_write_long_tokens=ev.usage.cache_write_long_tokens,
                cache_unknown=ev.usage.cache_unknown,
            )
        r: Optional[Retry] = None
        if ev.HasField("retry"):
            r = Retry(
                provider=ev.retry.provider,
                attempt=ev.retry.attempt,
                wait_ms=ev.retry.wait_ms,
                reason=ev.retry.reason,
                discards_attempt=ev.retry.discards_attempt,
            )
        fb: Optional[FallbackInfo] = None
        if ev.HasField("fallback"):
            fb = FallbackInfo(
                failed_provider=ev.fallback.failed_provider,
                failed_model=ev.fallback.failed_model,
                new_provider=ev.fallback.new_provider,
                new_model=ev.fallback.new_model,
                attempt=ev.fallback.attempt,
                user_tier=ev.fallback.user_tier,
                reason=ev.fallback.reason,
                cause_error=ev.fallback.cause_error,
                discards_attempt=ev.fallback.discards_attempt,
            )
        hw: Optional[HostWidening] = None
        if ev.HasField("host_widening"):
            hw = HostWidening(
                tool_call_id=ev.host_widening.tool_call_id,
                tool_name=ev.host_widening.tool_name,
                url=ev.host_widening.url,
                hook_owner=ev.host_widening.hook_owner,
                hook_name=ev.host_widening.hook_name,
                hosts_added=tuple(ev.host_widening.hosts_added),
            )
        ai: Optional[AwaitingInput] = None
        if ev.HasField("awaiting_input"):
            ai = AwaitingInput(since_turn=ev.awaiting_input.since_turn, expires_at=ev.awaiting_input.expires_at)
        ps: Optional[PromptSuggestion] = None
        if ev.HasField("prompt_suggestion"):
            ps = PromptSuggestion(text=ev.prompt_suggestion.text, since_turn=ev.prompt_suggestion.since_turn)
        ac: Optional[AwaitingChildren] = None
        if ev.HasField("awaiting_children"):
            ac = AwaitingChildren(
                child_run_ids=tuple(ev.awaiting_children.child_run_ids),
                since_turn=ev.awaiting_children.since_turn,
            )
        cn: Optional[ChildrenNote] = None
        if ev.HasField("children_note"):
            cn = ChildrenNote(
                text=ev.children_note.text,
                child_run_ids=tuple(ev.children_note.child_run_ids),
                wake=ev.children_note.wake,
            )
        td: Optional[TeamDecision] = None
        if ev.HasField("team_decision"):
            d = ev.team_decision
            td = TeamDecision(
                state=d.state,
                visit=d.visit,
                edge=d.edge,
                next=d.next,
                answer=d.answer,
            )
        ts: Optional[TeamStep] = None
        if ev.HasField("team_step"):
            s = ev.team_step
            ts = TeamStep(
                state=s.state,
                visit=s.visit,
                handler=s.handler,
                agent=s.agent,
                outcome=s.outcome,
                edge=s.edge,
                next=s.next,
                limit=s.limit,
                cancelled_run=s.cancelled_run,
                error=s.error,
                started_at=s.started_at,
                ended_at=s.ended_at,
            )
        rv: Optional[ReviewVerdict] = None
        if ev.HasField("review_verdict"):
            v = ev.review_verdict
            rv = ReviewVerdict(verdict=v.verdict, round=v.round, at=v.at)
        ar: Optional[AwaitingReview] = None
        if ev.HasField("awaiting_review"):
            ar = AwaitingReview(
                since_turn=ev.awaiting_review.since_turn,
                round=ev.awaiting_review.round,
                expires_at=ev.awaiting_review.expires_at,
                held_by=ev.awaiting_review.held_by,
            )
        sh: Optional[SubagentHold] = None
        if ev.HasField("subagent_hold"):
            s = ev.subagent_hold
            sh = SubagentHold(
                subagent=s.subagent,
                subagent_run_id=s.subagent_run_id,
                state=s.state,
                held_by=s.held_by,
                round=s.round,
                expires_at=s.expires_at,
                status=s.status,
            )
        hd: Optional[HookDecision] = None
        if ev.HasField("hook_decision"):
            h = ev.hook_decision
            hd = HookDecision(
                hook=h.hook,
                phase=h.phase,
                tool_use_id=h.tool_use_id,
                tool_name=h.tool_name,
                decision=h.decision,
                fail_mode=h.fail_mode,
                reason=h.reason,
                updated_input=h.updated_input,
                additional_context=h.additional_context,
                channel=h.channel,
                message_id=h.message_id,
            )
        ui: Optional[UserInput] = None
        if ev.HasField("user_input"):
            ui = UserInput(
                text=ev.user_input.text,
                source=ev.user_input.source,
                seen_at=ev.user_input.seen_at,
            )
        li: Optional[LimitInfo] = None
        if ev.HasField("limit"):
            li = LimitInfo(
                scope=ev.limit.scope,
                scope_id=ev.limit.scope_id,
                severity=ev.limit.severity,
                window=ev.limit.window,
                used=ev.limit.used,
                limit=ev.limit.limit,
                message=ev.limit.message,
            )
        fc: Optional[FileCapturedInfo] = None
        if ev.HasField("file"):
            fc = FileCapturedInfo(
                ref=ev.file.ref,
                media_type=ev.file.media_type,
                size=ev.file.size,
                sha256=ev.file.sha256,
                origin=ev.file.origin,
                run_id=ev.file.run_id,
                volume=ev.file.volume,
                path=ev.file.path,
                # `from` is a Python keyword, so the proto field is read by name.
                from_ref=getattr(ev.file, "from"),
                op=ev.file.op,
                download_path=ev.file.download_path,
                more_files=ev.file.more_files,
            )
        sf: Optional[SurfaceInfo] = None
        if ev.HasField("surface"):
            s = ev.surface
            sf = SurfaceInfo(
                exposure_id=s.exposure_id,
                workspace=s.workspace,
                title=s.title,
                kind=s.kind,
                base_path=s.base_path,
                expires_at=s.expires_at.ToJsonString() if s.HasField("expires_at") else "",
                reason=s.reason,
                fluid=s.fluid,
            )
        wst: Optional[WorkspaceStateInfo] = None
        if ev.HasField("workspace_state"):
            w = ev.workspace_state
            wst = WorkspaceStateInfo(
                workspace=w.workspace,
                surfaces=tuple(
                    WorkspaceSurfaceState(exposure_id=p.exposure_id, page_kept=p.page_kept)
                    for p in w.surfaces
                ),
            )
        apc: Optional[AppCallInfo] = None
        if ev.HasField("app_call"):
            a = ev.app_call
            apc = AppCallInfo(
                workspace_id=a.workspace_id,
                tool=a.tool,
                outcome=a.outcome,
                workspace=a.workspace,
                binding=a.binding,
                seq=a.seq,
                op=a.op,
                code=a.code,
                duration_ms=a.duration_ms,
                request_bytes=a.request_bytes,
                result_bytes=a.result_bytes,
                input=a.input,
                result=a.result,
                unrecorded=tuple(
                    AppCallCount(tool=c.tool, outcome=c.outcome, count=c.count, op=c.op, code=c.code)
                    for c in a.unrecorded
                ),
            )
        intr: Optional[InterruptionInfo] = None
        if ev.HasField("interruption"):
            q = ev.interruption
            intr = InterruptionInfo(
                interrupt_id=q.interrupt_id,
                kind=q.kind,
                question=q.question,
                options=tuple(q.options),
                context=q.context,
                priority=q.priority,
                expires_at=q.expires_at.ToJsonString() if q.HasField("expires_at") else "",
                allow_other=q.allow_other,
                recommended=dict(q.recommended),
                walk_pause=json.loads(q.walk_pause) if q.walk_pause else None,
            )
        ch: Optional[ChannelEventInfo] = None
        if ev.HasField("channel"):
            c = ev.channel
            ch = ChannelEventInfo(
                channel=c.channel,
                message_id=c.message_id,
                scope=c.scope,
                scope_id=c.scope_id,
                payload_bytes=c.payload_bytes,
                payload_preview=c.payload_preview,
                dropped_oldest=c.dropped_oldest,
                cursor=c.cursor,
                listener=c.listener,
                wake=c.wake,
                publisher=c.publisher,
                publisher_kind=c.publisher_kind,
                publisher_role=c.publisher_role,
                acting_for=c.acting_for,
                payload=c.payload,
            )
        tr: Optional[TranscriptionInfo] = None
        if ev.HasField("transcription"):
            t = ev.transcription
            tr = TranscriptionInfo(
                ref=t.ref,
                purpose=t.purpose,
                engine=t.engine,
                status=t.status,
                out=t.out,
                provider=t.provider,
                model=t.model,
                pages=t.pages,
                seconds=t.seconds,
                input_tokens=t.input_tokens,
                output_tokens=t.output_tokens,
                cost=t.cost if t.HasField("cost") else None,
                currency=t.currency,
                dry_run=t.dry_run,
                run_id=t.run_id,
                error=t.error,
            )
        adm: Optional[AdmissionInfo] = None
        if ev.HasField("admission"):
            adm = AdmissionInfo(
                reason=ev.admission.reason,
                position=ev.admission.position,
                wait_ms=ev.admission.wait_ms,
                provider=ev.admission.provider,
                kind=ev.admission.kind,
            )
        ci: Optional[CapabilityInertInfo] = None
        if ev.HasField("capability_inert"):
            ci = CapabilityInertInfo(
                tool=ev.capability_inert.tool,
                gate=ev.capability_inert.gate,
                message=ev.capability_inert.message,
            )
        ov: Optional[OverrideInfo] = None
        if ev.HasField("override"):
            ov = OverrideInfo(
                source=ev.override.source,
                from_model=ev.override.from_model,
                to_model=ev.override.to_model,
                fields=tuple(ev.override.fields),
            )
        ce: Optional[ContextEvictInfo] = None
        if ev.HasField("context_evict"):
            e = ev.context_evict
            ce = ContextEvictInfo(
                phase=e.phase,
                tool_use_ids=tuple(e.tool_use_ids),
                reason=e.reason,
                trigger=e.trigger,
                now=e.now,
                freed_chars=e.freed_chars,
            )
        ei: Optional[ErrorInfo] = None
        if ev.HasField("error_info"):
            ei = error_info_from_pb(ev.error_info)
        return cls(
            type=ev.type,
            text=ev.text,
            tool_use=tu,
            usage=u,
            retry=r,
            host_widening=hw,
            awaiting_input=ai,
            prompt_suggestion=ps,
            awaiting_children=ac,
            children_note=cn,
            awaiting_review=ar,
            subagent_hold=sh,
            hook_decision=hd,
            team_decision=td,
            team_progress=_team_progress(ev.team_progress) if ev.HasField("team_progress") else None,
            team_step=ts,
            review_verdict=rv,
            user_input=ui,
            limit=li,
            file=fc,
            transcription=tr,
            surface=sf,
            workspace_state=wst,
            app_call=apc,
            interruption=intr,
            channel=ch,
            admission=adm,
            capability_inert=ci,
            override=ov,
            context_evict=ce,
            fallback=fb,
            error_info=ei,
            error=ev.error,
            is_error=ev.is_error,
            stop_reason=ev.stop_reason,
            trace_id=ev.trace_id,
        )
