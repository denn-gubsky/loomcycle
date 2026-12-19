"""Async Python client for loomcycle's gRPC API.

Quick start:

    import asyncio
    from loomcycle import LoomcycleClient

    async def main():
        client = LoomcycleClient(target="127.0.0.1:8788", auth_token="...")
        try:
            async for ev in client.run_streaming(
                agent="default",
                segments=[{"role": "user", "content": [
                    {"type": "trusted-text", "text": "Hello, world."}
                ]}],
            ):
                if ev.type == "text":
                    print(ev.text, end="", flush=True)
        finally:
            await client.close()

    asyncio.run(main())

The client surface mirrors the gRPC service in proto/loomcycle.proto:

    run_streaming(...)        — server-stream events from a fresh run
    continue_session(...)     — server-stream events from a continuation
    spawn_run_batch(...)      — spawn up to 32 runs concurrently (RFC Y)
    compact_run(...)          — summarize a parked run's context
    delete_run_tree(...)      — delete a run and every run it spawned
    replay_session(...)       — carry a session's transcript into a new agent
    get_agent(...)            — read one agent's status + usage
    get_run(...)              — read one run by its run id
    cancel_agent(...)         — cancel a live agent (cascades to children)
    list_user_agents(...)     — list a user's recent runs
    list_walk_runs(...)       — page through one team walk's runs
    stream_user_run_states(...) — stream a user's run-state transitions
                                 (walk_id= narrows to one team walk)
    get_transcript(...)       — read the persisted event log for a session
    resolve_probe()           — resolver provider/model availability matrix
    decide(...)               — ask a decision model typed questions
    list_decision_models()    — the decision models decide() may name
    health()                  — liveness probe

As of v1.1.1 the client covers all 42 gRPC RPCs: the substrate-def family
(agent_def / skill_def / mcp_server_def / schedule_def / a2a_server_card_def /
a2a_agent_def / webhook_def / memory_backend_def / operator_token_def /
volume_def / team_def), the channel ops (list_channels / publish_channel /
subscribe_channel / peek_channel / ack_channel / await_channels /
broadcast_channels), the RFC AI interactive session (run_input + stream_run +
an ``interactive=True`` flag on run_streaming / continue_session),
pause/resume/state, and the snapshot lifecycle. run_streaming / continue_session /
spawn_run_batch accept per-run ``sampling`` + ``compaction`` + ``prompt_cache`` overrides. The
HTTP-only surface (memory-entry admin, interruptions, library enumeration, the
LLM gateway, whoami/list-users) has no gRPC RPC and is not exposed here.

All methods are async. Server-streaming methods return an
``AsyncIterator[AgentEvent]``. The synthetic ``"session"`` and
``"agent"`` registration frames the gRPC server emits before the
first provider event are NOT yielded to the caller — instead they're
captured into ``RunHandle`` (returned alongside the iterator when
the caller wants the IDs without re-decoding the first frames).

For environments that can't use gRPC, use HTTP+SSE through your own
``httpx``-based client; loomcycle's HTTP+SSE surface is
documented in the project README.

A program running inside a loomcycle workspace uses ``from_workspace()``
(``loomcycle.workspace``) instead: a standard-library client that calls
loomcycle as the run owning the workspace. ``import loomcycle`` imports the
gRPC client lazily, so it works without grpcio installed.
"""

import importlib
from typing import TYPE_CHECKING, Any

if TYPE_CHECKING:
    from .client import AgentList, LoomcycleClient, RunHandle
from .events import (
    AgentEvent,
    ToolUse,
    Usage,
    Retry,
    HostWidening,
    AwaitingInput,
    AwaitingChildren,
    ChildrenNote,
    AwaitingReview,
    SubagentHold,
    HookDecision,
    TeamDecision,
    UserInput,
    LimitInfo,
    FileCapturedInfo,
    SurfaceInfo,
    WorkspaceStateInfo,
    WorkspaceSurfaceState,
    AppCallInfo,
    AppCallCount,
    InterruptionInfo,
    ChannelEventInfo,
    TranscriptionInfo,
    AdmissionInfo,
    ErrorInfo,
    CallFormat,
    CallRef,
)
from .errors import (
    LoomcycleError,
    AgentNotFoundError,
    SessionNotFoundError,
    SessionBusyError,
    AgentIDInUseError,
    BackpressureError,
    AuthError,
    CalcError,
    UnavailableError,
    # v0.8.18 — pause/snapshot typed errors.
    PauseNotConfiguredError,
    AlreadyPausingError,
    NotPausedError,
    SnapshotNotFoundError,
    SnapshotTooLargeError,
    SnapshotVersionError,
    SubstrateToolRefusedError,
    InvalidArgumentError,
    AclRefusedError,
    AclDeniedError,
)
from .signature import verify_loomcycle_delivery, verify_loomcycle_signature
from .workspace import (
    WorkspaceAppError,
    WorkspaceClient,
    WorkspaceModeError,
    WorkspaceToolError,
    from_workspace,
)

# The gRPC client is imported on first use, not here: it needs grpcio, and a
# workspace program (RFC IO §8) imports this package where grpcio is absent.
# ``from loomcycle import LoomcycleClient`` still works where it is installed.
_CLIENT_NAMES = frozenset({"AgentList", "LoomcycleClient", "RunHandle"})


def __getattr__(name: str) -> Any:
    if name in _CLIENT_NAMES:
        try:
            client = importlib.import_module(".client", __name__)
        except ModuleNotFoundError as e:
            # The workspace session image vendors this package without the
            # gRPC client; elsewhere grpcio may simply not be installed.
            raise ModuleNotFoundError(
                f"loomcycle.{name} is the gRPC client, which needs grpcio and "
                f"loomcycle.client ({e}); a workspace program uses "
                "loomcycle.workspace.from_workspace() instead",
                name=e.name,
            ) from e
        return getattr(client, name)
    raise AttributeError(f"module {__name__!r} has no attribute {name!r}")


def __dir__() -> "list[str]":
    return sorted(set(globals()) | _CLIENT_NAMES)

__all__ = [
    "LoomcycleClient",
    "RunHandle",
    "AgentList",
    "AgentEvent",
    "ToolUse",
    "Usage",
    "Retry",
    "HostWidening",
    "AwaitingInput",
    "AwaitingChildren",
    "ChildrenNote",
    "AwaitingReview",
    "SubagentHold",
    "HookDecision",
    "TeamDecision",
    "UserInput",
    "LimitInfo",
    "FileCapturedInfo",
    "SurfaceInfo",
    "WorkspaceStateInfo",
    "WorkspaceSurfaceState",
    "AppCallInfo",
    "AppCallCount",
    "InterruptionInfo",
    "ChannelEventInfo",
    "TranscriptionInfo",
    "AdmissionInfo",
    "ErrorInfo",
    "CallFormat",
    "CallRef",
    "LoomcycleError",
    "AgentNotFoundError",
    "SessionNotFoundError",
    "SessionBusyError",
    "AgentIDInUseError",
    "BackpressureError",
    "AuthError",
    "CalcError",
    "UnavailableError",
    # v0.8.18 additions.
    "PauseNotConfiguredError",
    "AlreadyPausingError",
    "NotPausedError",
    "SnapshotNotFoundError",
    "SnapshotTooLargeError",
    "SnapshotVersionError",
    "InvalidArgumentError",
    # v0.8.22 substrate admin
    "SubstrateToolRefusedError",
    # Access control (RFC EY / EZ)
    "AclRefusedError",
    "AclDeniedError",
    "verify_loomcycle_signature",
    "verify_loomcycle_delivery",
    # The workspace client (RFC IO §8): standard library only.
    "from_workspace",
    "WorkspaceClient",
    "WorkspaceAppError",
    "WorkspaceToolError",
    "WorkspaceModeError",
]

__version__ = "1.189.0"
