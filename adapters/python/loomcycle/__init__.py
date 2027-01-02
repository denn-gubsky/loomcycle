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
    list_walks(...)           — find team walks by label, team or status
    list_walk_steps(...)      — what happened at each step of one team walk
    stream_walks(...)         — watch many team walks at once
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
import os
from typing import TYPE_CHECKING, Any

from .events import (
    AgentEvent,
    ToolUse,
    Usage,
    Retry,
    HostWidening,
    AwaitingInput,
    PromptSuggestion,
    AwaitingChildren,
    ChildrenNote,
    AwaitingReview,
    SubagentHold,
    HookDecision,
    TeamDecision,
    TeamProgress,
    TeamStep,
    ReviewVerdict,
    TeamTakes,
    ContextEvictInfo,
    FallbackInfo,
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
    CodeAuthoringRestrictedError,
)
from .signature import verify_loomcycle_delivery, verify_loomcycle_signature
# The gRPC client and the workspace client are imported on first use, not
# here. The gRPC client needs grpcio, and a workspace program (RFC IO §8)
# imports this package where grpcio is absent; the workspace client pulls in
# urllib.request, which a gRPC user has no use for. ``from loomcycle import
# LoomcycleClient`` and ``from loomcycle import from_workspace`` both work.
_LAZY = {
    "AgentList": ".client",
    "LoomcycleClient": ".client",
    "RunHandle": ".client",
    "from_workspace": ".workspace",
    "WorkspaceClient": ".workspace",
    "WorkspaceAppError": ".workspace",
    "WorkspaceToolError": ".workspace",
    "WorkspaceModeError": ".workspace",
}

# Where Dockerfile.workspace vendors this package: there it holds no gRPC
# client, and PYTHONPATH puts it ahead of a loomcycle pip-installed in a venv.
_VENDORED_ROOT = "/opt/loomcycle/python"

if TYPE_CHECKING:
    # Static checkers see the names; a module __getattr__ would make them
    # accept any attribute, so it exists only at run time.
    from .client import AgentList, LoomcycleClient, RunHandle
    from .workspace import (
        WorkspaceAppError,
        WorkspaceClient,
        WorkspaceModeError,
        WorkspaceToolError,
        from_workspace,
    )
else:

    def __getattr__(name: str) -> Any:
        module = _LAZY.get(name)
        if module is None:
            raise AttributeError(f"module {__name__!r} has no attribute {name!r}")
        if module != ".client":
            value = getattr(importlib.import_module(module, __name__), name)
        else:
            try:
                value = getattr(importlib.import_module(module, __name__), name)
            except ModuleNotFoundError as e:
                raise ModuleNotFoundError(_no_grpc_client_message(name, e), name=e.name) from e
        globals()[name] = value
        return value

    def __dir__() -> "list[str]":
        return sorted(set(globals()) | set(_LAZY))


def _no_grpc_client_message(name: str, e: ModuleNotFoundError) -> str:
    msg = (
        f"loomcycle.{name} is the gRPC client, which needs grpcio and loomcycle.client ({e}); "
        "a workspace program uses loomcycle.workspace.from_workspace() instead"
    )
    here = os.path.dirname(os.path.dirname(os.path.realpath(__file__)))
    if here == os.path.realpath(_VENDORED_ROOT):
        msg += (
            f". This is the workspace image's vendored copy at {_VENDORED_ROOT}, which PYTHONPATH "
            "puts ahead of a loomcycle pip-installed in a venv: to use that one, unset PYTHONPATH "
            "or run python -I"
        )
    return msg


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
    "PromptSuggestion",
    "AwaitingChildren",
    "ChildrenNote",
    "AwaitingReview",
    "SubagentHold",
    "HookDecision",
    "TeamDecision",
    "TeamProgress",
    "TeamStep",
    "ReviewVerdict",
    "TeamTakes",
    "ContextEvictInfo",
    "FallbackInfo",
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
    "CodeAuthoringRestrictedError",
    "verify_loomcycle_signature",
    "verify_loomcycle_delivery",
    # The workspace client (RFC IO §8): standard library only.
    "from_workspace",
    "WorkspaceClient",
    "WorkspaceAppError",
    "WorkspaceToolError",
    "WorkspaceModeError",
]

__version__ = "1.197.0"
