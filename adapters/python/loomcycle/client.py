"""Async LoomcycleClient over loomcycle's gRPC API.

The class is a thin wrapper over the generated ``loomcycle_pb2_grpc``
stubs. It exists so callers don't have to:

  - Import generated protobuf modules directly (which leak codegen
    versioning into user code).
  - Build ``loomcycle_pb2.RunRequest`` by hand for every call.
  - Translate gRPC ``codes.*`` into try/except branches (we map to
    typed exceptions in ``errors.py``).
  - Decode the synthetic ``"session"`` / ``"agent"`` registration
    frames the gRPC server emits before the first provider event
    (we capture them into ``RunHandle``).

Construct one client per ``(target, auth_token)`` pair and reuse it
across runs — the underlying ``grpc.aio.Channel`` is connection-pooled
and threadsafe.
"""

from __future__ import annotations

import asyncio
import datetime
import decimal
import ipaddress
import json
import warnings
from dataclasses import dataclass
from typing import (
    Any,
    AsyncIterator,
    Callable,
    Iterable,
    List,
    Mapping,
    Optional,
    Sequence,
    Tuple,
    Union,
)

import grpc
import grpc.aio
from google.protobuf import any_pb2

from ._generated import loomcycle_pb2 as pb
from ._generated import loomcycle_pb2_grpc as pb_grpc

from .events import AgentEvent, error_info_from_pb
from .errors import (
    AclDeniedError,
    CodeAuthoringRestrictedError,
    AclRefusedError,
    AgentIDInUseError,
    AgentNotFoundError,
    AlreadyPausingError,
    AuthError,
    BackpressureError,
    CalcError,
    InvalidArgumentError,
    LoomcycleError,
    NotPausedError,
    PauseNotConfiguredError,
    SessionBusyError,
    SessionNotFoundError,
    SnapshotNotFoundError,
    SnapshotTooLargeError,
    SnapshotVersionError,
    SubstrateToolRefusedError,
    UnavailableError,
)


# Type aliases for the public input shape. Callers can pass plain
# dicts (the canonical form used in the README + examples) or
# typed objects — we accept both for ergonomic friendliness.
PromptContent = Mapping[str, Any]
PromptSegment = Mapping[str, Any]


class AgentList(list):
    """``list_user_agents``' answer: a plain list of agent dicts, so every
    caller that indexes or iterates it keeps working, plus ``truncated`` —
    True when an ``awaited_state`` listing stopped before reading every
    running run (the server reads at most 1,000), so a matching run may be
    missing."""

    truncated: bool = False


@dataclass(frozen=True)
class RunHandle:
    """Captures the IDs the gRPC server emits in its synthetic
    registration frames before the first provider event.

    Returned alongside a stream when callers want to know the
    server-assigned ``run_id`` / ``session_id`` without having to
    re-decode the first two stream frames themselves.
    """

    agent_id: str
    run_id: str
    session_id: str
    parent_agent_id: str = ""
    #: True when the request's idempotency_key was already held by a run:
    #: nothing was started, and the stream is that existing run's.
    deduplicated: bool = False


def _is_loopback_target(target: str) -> bool:
    """True when a gRPC target names this machine: a unix socket, ``localhost``
    or a loopback IP, with or without a ``dns:///`` / ``ipv4:`` / ``ipv6:``
    scheme and a port. Anything else, an unresolved host name included, is
    not assumed to be loopback."""
    t = target.strip()
    if t.startswith("unix:") or t.startswith("unix-abstract:"):
        return True
    for scheme in ("dns:///", "dns:", "ipv4:", "ipv6:"):
        if t.startswith(scheme):
            t = t[len(scheme):].lstrip("/")
            break
    if t.startswith("["):
        host = t[1:].split("]", 1)[0]
    elif t.count(":") == 1:
        host = t.split(":", 1)[0]
    else:
        host = t
    if host.lower() == "localhost":
        return True
    try:
        return ipaddress.ip_address(host).is_loopback
    except ValueError:
        return False


class LoomcycleClient:
    """Async gRPC client for loomcycle.

    Construct once, reuse across runs. Caller is responsible for
    calling ``await client.close()`` when done; using
    ``async with LoomcycleClient(...)`` does this automatically.
    """

    def __init__(
        self,
        *,
        target: str = "127.0.0.1:8788",
        auth_token: Optional[str] = None,
        # Channel options for advanced operators (keepalive tuning).
        # Empty by default.
        channel_options: Optional[Sequence[Tuple[str, Any]]] = None,
        # TLS. The default channel is cleartext H2, which is only for a
        # loopback or otherwise private link: the bearer token is sent in
        # every call. ``tls=True`` builds a secure channel against the
        # system roots; ``root_certificates`` (PEM bytes, e.g. a private CA)
        # implies it.
        tls: bool = False,
        root_certificates: Optional[bytes] = None,
        # Pre-built channel for tests + advanced wiring (e.g. a
        # dialed-in mock or a TLS-credentialled channel).
        channel: Optional[grpc.aio.Channel] = None,
    ) -> None:
        self._auth_token = auth_token
        if channel is not None:
            self._channel = channel
            self._owns_channel = False
        else:
            opts = list(channel_options or ())
            if tls or root_certificates is not None:
                creds = grpc.ssl_channel_credentials(root_certificates=root_certificates)
                self._channel = grpc.aio.secure_channel(target, creds, options=opts)
            else:
                if auth_token and not _is_loopback_target(target):
                    warnings.warn(
                        f"loomcycle: auth_token is sent in cleartext to {target!r}, "
                        "which is not a loopback address; pass tls=True (and "
                        "root_certificates= for a private CA) or terminate TLS in front of the server",
                        UserWarning,
                        stacklevel=2,
                    )
                self._channel = grpc.aio.insecure_channel(target, options=opts)
            self._owns_channel = True
        self._stub = pb_grpc.LoomcycleStub(self._channel)

    async def __aenter__(self) -> "LoomcycleClient":
        return self

    async def __aexit__(self, exc_type, exc, tb) -> None:
        await self.close()

    async def close(self) -> None:
        """Close the underlying channel. Idempotent. Skips when the
        client was constructed with a caller-supplied channel
        (caller owns lifecycle)."""
        if self._owns_channel:
            await self._channel.close()
            self._owns_channel = False

    # ---- Metadata RPCs ----

    async def health(self) -> Mapping[str, Any]:
        """Liveness probe. Unauthenticated. Returns a dict matching
        the proto ``HealthResponse`` shape."""
        try:
            resp = await self._stub.Health(pb.HealthRequest())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "ok": resp.ok,
            "commit": resp.commit,
            "built": resp.built,
            "uptime_seconds": resp.uptime_seconds,
        }

    async def get_config(self) -> Mapping[str, Any]:
        """Instance configuration: build identity, the feature matrix, and
        the live provider/model/search cascade with coarse active/inactive
        status. Mirrors ``GET /v1/config``.

        Returns a plain dict, because the report is a heterogeneous config
        document whose ``features`` values change shape by disclosure level
        — the RPC carries it as JSON for that reason (see ``ConfigResponse``
        in the proto), and decoding to a dict here is the honest surface.

        Useful keys:

        - ``view`` — ``"authenticated"`` or ``"admin"``, naming the
          disclosure level this response was rendered at, so you can tell
          "this deployment has none" from "you weren't shown them". The
          HTTP surface has a third, narrower ``"public"`` level reachable
          with no bearer; it does not exist over gRPC, which authenticates
          before dispatch.
        - ``instance`` — version, commit, build_time, url.
        - ``features`` — per-subsystem availability.
        - ``providers`` / ``models`` / ``search`` — each with ``active``;
          ``models`` is one entry per (provider, model) deduplicated across
          plans, and ``selected`` marks what actually runs.
        """
        try:
            resp = await self._stub.Config(pb.ConfigRequest())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return json.loads(resp.config_json)

    async def get_agent(self, agent_id: str) -> Mapping[str, Any]:
        """Read one agent's status + usage stats. Raises
        ``AgentNotFoundError`` if the ID is unknown."""
        try:
            resp = await self._stub.GetAgent(
                pb.GetAgentRequest(agent_id=agent_id),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return _agent_to_dict(resp)

    async def get_run(self, run_id: str) -> Mapping[str, Any]:
        """Read one run by its run id — the same dict as ``get_agent``.
        An agent id can name many runs (every walk of a team is filed
        under ``team:<name>``, which ``get_agent`` cannot address) and
        ``get_agent`` answers the latest; a run id names one. Raises
        ``AgentNotFoundError`` (the gRPC NotFound mapping) for an unknown
        run, or one the caller may not see."""
        try:
            resp = await self._stub.GetRun(
                pb.GetRunRequest(run_id=run_id),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return _agent_to_dict(resp)

    async def cancel_agent(
        self, agent_id: str, *, reason: str = ""
    ) -> int:
        """Cancel a live agent (cascades to children via
        ``parent_agent_id``). Returns the count of agents cancelled
        (1 + descendants). 0 when the agent already terminated.
        Raises ``AgentNotFoundError`` if the ID is unknown."""
        try:
            resp = await self._stub.CancelAgent(
                pb.CancelAgentRequest(agent_id=agent_id, reason=reason),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return resp.cancelled_count

    async def list_user_agents(
        self,
        user_id: str,
        *,
        status: str | Sequence[str] = "",
        awaited_state: str | Sequence[str] = (),
    ) -> AgentList:
        """List a user's recent agent runs (at most 100), optionally
        filtered by status (``"running"`` | ``"completed"`` | ``"failed"`` |
        ``"cancelled"`` | …; empty = all).

        ``status`` as one string is sent as before; as a list or tuple it
        lists a run in any of the statuses (``["all"]`` alone = no filter),
        and an unknown one raises ``InvalidArgumentError``.

        ``awaited_state`` (one state or several: ``"channel"`` |
        ``"interrupted"`` | ``"review"`` | ``"input"`` | ``"children"``) lists
        only running runs blocked on one of those waits; a status other than
        running with it raises ``InvalidArgumentError``. The server reads at
        most 1,000 running runs for it; the answer's ``truncated`` is True
        when some were left unread."""
        req = pb.ListUserAgentsRequest(user_id=user_id)
        if isinstance(status, str):
            req.status = status
        else:
            req.statuses.extend(status)
        req.awaited_states.extend([awaited_state] if isinstance(awaited_state, str) else awaited_state)
        try:
            resp = await self._stub.ListUserAgents(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        out = AgentList(_agent_to_dict(a) for a in resp.agents)
        out.truncated = resp.truncated
        return out

    async def list_walk_runs(
        self,
        walk_id: str,
        limit: int | None = None,
        cursor: str | None = None,
    ) -> Mapping[str, Any]:
        """One page of a team walk's runs — the walk's own run (its run id
        IS the walk id) and every member it spawned, oldest first. Returns
        ``{"agents": [...], "next_cursor": str}``; each agent is
        ``get_agent``'s dict; the walk's own row carries its ``result``, with
        the ``terminal`` state it reached. Pass ``next_cursor`` back as
        ``cursor`` for the next page; it is ``""`` on the last. ``limit``
        defaults to 100, at most 1000. A walk the caller may not see raises
        ``AgentNotFoundError``, as an unknown one does."""
        try:
            resp = await self._stub.ListWalkRuns(
                pb.ListWalkRunsRequest(walk_id=walk_id, limit=limit or 0, cursor=cursor or ""),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "agents": [_agent_to_dict(a) for a in resp.agents],
            "next_cursor": resp.next_cursor,
        }

    async def list_child_runs(
        self,
        parent_run_id: str,
        limit: int | None = None,
        cursor: str | None = None,
    ) -> Mapping[str, Any]:
        """One page of a run's direct children — the runs it started itself,
        for example through the Agent tool — of every status, oldest first.
        Not the run itself, and not its grandchildren. Returns
        ``{"agents": [...], "next_cursor": str}``; each agent is
        ``get_agent``'s dict. Pass ``next_cursor`` back as ``cursor`` for the
        next page; it is ``""`` on the last. ``limit`` defaults to 100, at
        most 1000. A run the caller may not see raises
        ``AgentNotFoundError``, as an unknown one does."""
        try:
            resp = await self._stub.ListChildRuns(
                pb.ListChildRunsRequest(
                    parent_run_id=parent_run_id, limit=limit or 0, cursor=cursor or ""
                ),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "agents": [_agent_to_dict(a) for a in resp.agents],
            "next_cursor": resp.next_cursor,
        }

    async def list_walk_steps(
        self,
        walk_id: str,
        limit: int | None = None,
        cursor: str | None = None,
    ) -> Mapping[str, Any]:
        """One page of what happened at each step of a team walk, in the order
        the steps ended, while it runs and after. Returns ``{"walk_id",
        "status", "terminal", "recorded", "steps", "next_cursor", "content",
        "by_withheld"}``. Each step has its ``state``, ``visit``, ``outcome``,
        ``edge`` and ``next``, a decision state's ``decision``, and
        ``members``: the runs it started, each with its ``answer`` and the
        ``verdicts`` on it. A field that does not apply is ``""``, ``0``,
        ``False``, ``[]`` or ``None``.

        ``recorded`` is ``full``, ``partial`` (a step has no recorded end) or
        ``none`` (the walk ran on a server that kept no steps). ``content`` is
        ``"withheld"`` when you may see the steps but not what was said, and
        ``by_withheld`` is true when you are not told who ruled. ``limit``
        defaults to 50, at most 200; a page also ends when its texts reach
        1 MiB, so go on until ``next_cursor`` is ``""``."""
        try:
            resp = await self._stub.ListWalkSteps(
                pb.ListWalkStepsRequest(walk_id=walk_id, limit=limit or 0, cursor=cursor or ""),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "walk_id": resp.walk_id,
            "status": resp.status,
            "terminal": resp.terminal,
            "recorded": resp.recorded,
            "steps": [_walk_step_to_dict(s) for s in resp.steps],
            "next_cursor": resp.next_cursor,
            "content": resp.content,
            "by_withheld": resp.by_withheld,
        }

    async def list_walks(
        self,
        labels: Mapping[str, str] | None = None,
        team: str | None = None,
        statuses: Sequence[str] | None = None,
        tenant: str | None = None,
        limit: int | None = None,
        cursor: str | None = None,
        board_chunk_id: str | None = None,
        board_scope: str | None = None,
    ) -> Mapping[str, Any]:
        """One page of team walks, newest first: find a project's walks by the
        ``labels`` they were started with (all must match), by ``team`` or by
        ``statuses`` (any of them). Returns ``{"walks": [...], "next_cursor":
        str}``; each walk is ``get_run``'s dict for the walk's own run, with its
        ``team``, ``parent_context["labels"]``, ``team_progress`` and
        ``terminal``. You get the walks you may read, so a page can be short or
        empty: only ``next_cursor == ""`` is the end. ``limit`` defaults to 50,
        at most 100. ``tenant`` is an admin's focus and ignored for anyone
        else. ``board_chunk_id`` lists the walks started on that Document chunk;
        ``board_scope`` (agent, user or tenant) names its scope too and is
        refused without it. A server older than this filter ignores both and
        lists every walk."""
        try:
            resp = await self._stub.ListWalks(
                pb.ListWalksRequest(
                    labels=dict(labels or {}),
                    team=team or "",
                    statuses=list(statuses or []),
                    tenant=tenant or "",
                    limit=limit or 0,
                    cursor=cursor or "",
                    board_chunk_id=board_chunk_id or "",
                    board_scope=board_scope or "",
                ),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "walks": [_agent_to_dict(a) for a in resp.walks],
            "next_cursor": resp.next_cursor,
        }

    async def usage_report(
        self,
        *,
        group_by: Sequence[str] = (),
        from_time: str = "",
        to_time: str = "",
        tenant: str = "",
        bucket: str = "",
        top: int = 0,
        top_by: str = "",
        filters: Mapping[str, Sequence[str]] | None = None,
    ) -> Mapping[str, Any]:
        """Aggregated token-usage + cost report (RFC AV). Group by any of
        ``tenant``/``user``/``provider``/``model``/``source``/``purpose``/
        ``tier``/``user_tier``/``agent``/``class``/``function_key`` over an optional RFC3339
        window (``from_time``/``to_time``); group by ``source`` for the
        operator-vs-tenant split, by ``purpose`` or ``class`` to see what the
        background calls cost. ``bucket`` (``hour``/``day``/``week``/``month``,
        UTC) splits the window and gives each row a ``period``; ``top`` keeps
        the largest values of the first dimension (by ``top_by``: ``cost``,
        ``tokens`` or ``calls``) and folds the rest into rows with ``other``;
        ``filters`` maps a dimension (any but ``tenant``) to the values to keep.
        Tenant-scoped server-side (a tenant principal sees only its own tenant;
        ``tenant`` is an admin-only focus). Returns
        ``{"group_by": [...], "bucket": ..., "detail_since": ..., "rows": [{...}, ...]}``."""
        try:
            resp = await self._stub.UsageReport(
                pb.UsageReportRequest(
                    group_by=list(group_by),
                    from_time=from_time,
                    to_time=to_time,
                    tenant=tenant,
                    bucket=bucket,
                    top=top,
                    top_by=top_by,
                    filters=[
                        pb.UsageFilter(dimension=dim, values=list(values))
                        for dim, values in (filters or {}).items()
                        if values
                    ],
                ),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "group_by": list(resp.group_by),
            "bucket": resp.bucket,
            "detail_since": resp.detail_since,
            "rows": [
                {
                    "tenant_id": r.tenant_id,
                    "user_id": r.user_id,
                    "provider": r.provider,
                    "model": r.model,
                    "credential_source": r.credential_source,
                    "input_tokens": r.input_tokens,
                    "output_tokens": r.output_tokens,
                    "cache_creation_tokens": r.cache_creation_tokens,
                    "cache_read_tokens": r.cache_read_tokens,
                    "cache_write_long_tokens": r.cache_write_long_tokens,
                    "cost": r.cost,
                    "currency": r.currency,
                    "call_count": r.call_count,
                    "unpriced_calls": r.unpriced_calls,
                    "purpose": r.purpose,
                    "audio_seconds": r.audio_seconds,
                    "tier": r.tier,
                    "user_tier": r.user_tier,
                    "agent": r.agent,
                    # `class` is a Python keyword, so the field is read by name.
                    "class": getattr(r, "class"),
                    "period": r.period,
                    "other": r.other,
                    "input_chars": r.input_chars,
                    "function_key": r.function_key,
                    "pieces": r.pieces,
                }
                for r in resp.rows
            ],
        }

    # ---- RFC AW per-scope token budgets (TokenLimit RPC) ----

    async def list_token_limits(self, *, tenant: str = "") -> Sequence[Mapping[str, Any]]:
        """List the per-scope token budgets visible to the caller (RFC AW), each
        with its live month-to-date usage. Tenant-scoped server-side: a tenant
        principal sees only its own tenant's budgets; ``tenant`` is an admin-only
        focus. Returns a list of dicts with ``tenant_id``/``scope``/``scope_id``/
        ``soft_limit``/``hard_limit`` (``None`` when a tier is unset)/``used``/
        ``updated_at``/``updated_by``."""
        try:
            resp = await self._stub.TokenLimit(
                pb.TokenLimitRequest(op="list", tenant=tenant),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return [_token_limit_entry(e) for e in resp.limits]

    async def set_token_limit(
        self,
        *,
        scope: str,
        scope_id: str = "",
        tenant: str = "",
        soft_limit: Optional[int] = None,
        hard_limit: Optional[int] = None,
    ) -> Mapping[str, Any]:
        """Upsert one token budget (RFC AW). A non-``None`` ``soft_limit``/
        ``hard_limit`` sets that tier; ``None`` clears it (unlimited on that
        axis) — a full-row upsert. The operator-global scope and any cross-tenant
        ``tenant`` are admin-only (PermissionDenied otherwise). Returns the
        written row (same shape as ``list_token_limits`` entries)."""
        req = pb.TokenLimitRequest(op="set", scope=scope, scope_id=scope_id, tenant=tenant)
        if soft_limit is not None:
            req.soft_limit = soft_limit
        if hard_limit is not None:
            req.hard_limit = hard_limit
        try:
            resp = await self._stub.TokenLimit(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return _token_limit_entry(resp.limits[0]) if resp.limits else {}

    async def delete_token_limit(
        self, *, scope: str, scope_id: str = "", tenant: str = ""
    ) -> None:
        """Delete a token budget → the scope is unlimited again (RFC AW). Same
        tenant-confinement as ``set_token_limit``."""
        try:
            await self._stub.TokenLimit(
                pb.TokenLimitRequest(op="delete", scope=scope, scope_id=scope_id, tenant=tenant),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)

    # ---- Walk groups (WalkGroup RPC) ----

    async def list_walk_groups(self, *, tenant: str = "") -> Sequence[Mapping[str, Any]]:
        """List the tenant's walk groups: how many team walks of each run at
        once. Every member reads them; an admin sees every tenant's, or one
        with ``tenant``. Returns dicts with ``tenant``/``name``/
        ``max_running``/``running``/``queued``/``updated_at``/``updated_by``;
        ``running`` and ``queued`` are the walks running and waiting now."""
        resp = await self._walk_group(pb.WalkGroupRequest(op="list", tenant=tenant))
        return [_walk_group_entry(g) for g in resp.groups]

    async def set_walk_group(self, *, name: str, max_running: int, tenant: str = "") -> Mapping[str, Any]:
        """Create a walk group, or change how many of its walks run at once (1
        to 1000). It applies at once: raised, the next waiting walks start;
        lowered, none is stopped and none starts until fewer run. For an admin
        or a tenant operator; ``tenant`` is admin-only. A team counts its walks
        in the group by naming it: ``walk_limit: {"group": name}``."""
        resp = await self._walk_group(
            pb.WalkGroupRequest(op="set", name=name, max_running=max_running, tenant=tenant)
        )
        return _walk_group_entry(resp.groups[0]) if resp.groups else {}

    async def delete_walk_group(self, *, name: str, tenant: str = "") -> None:
        """Remove a walk group. While walks of it run or wait it raises with
        ``reason`` ``walk_group_in_use``, and with ``walk_group_not_found``
        when there is none. A team that still names it then starts no walk."""
        await self._walk_group(pb.WalkGroupRequest(op="delete", name=name, tenant=tenant))

    async def _walk_group(self, req: "pb.WalkGroupRequest") -> "pb.WalkGroupResponse":
        try:
            return await self._stub.WalkGroup(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
            raise  # unreachable: _raise_from_grpc always raises

    # ---- No-trace overrides (RetentionOverride RPC) ----

    async def list_retention_overrides(self, *, tenant: str = "") -> Sequence[Mapping[str, Any]]:
        """List the timed no-trace overrides in force: agents whose runs are
        being stored although they normally store none. An admin sees every
        tenant's, or one with ``tenant``; a tenant operator sees its own.
        Operator-only (PermissionDenied otherwise). Returns a list of dicts
        with ``tenant``/``agent``/``until``/``set_by``/``created_at``."""
        try:
            resp = await self._stub.RetentionOverride(
                pb.RetentionOverrideRequest(op="list", tenant=tenant),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return [_retention_override_entry(o) for o in resp.overrides]

    async def set_retention_override(
        self, *, agent: str, until: Union[str, datetime.datetime], tenant: str = ""
    ) -> Mapping[str, Any]:
        """Store the runs of one no-trace agent until ``until``, to debug it.
        ``until`` is an RFC 3339 string or a timezone-aware ``datetime``, at
        most 24 hours ahead; setting one for an agent replaces the last.

        It lifts a mode that came from the agent's definition or the run
        request, never one a caller's token requires, and not the mode a
        sub-agent inherits from a no-trace parent. ``tenant`` is admin-only: a
        tenant operator's override is always for its own tenant. Audited; an
        override whose audit record cannot be written is not set. Returns the
        override (same shape as ``list_retention_overrides`` entries)."""
        if isinstance(until, datetime.datetime):
            if until.tzinfo is None:
                raise ValueError("until must be timezone-aware: a naive datetime does not say which instant it is")
            until = until.astimezone(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        try:
            resp = await self._stub.RetentionOverride(
                pb.RetentionOverrideRequest(op="set", agent=agent, until=until, tenant=tenant),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return _retention_override_entry(resp.overrides[0]) if resp.overrides else {}

    async def clear_retention_override(self, *, agent: str, tenant: str = "") -> bool:
        """End an agent's no-trace override before it runs out. Returns whether
        there was one to end; clearing one that is not there is not an error.
        Same tenant rule as ``set_retention_override``."""
        try:
            resp = await self._stub.RetentionOverride(
                pb.RetentionOverrideRequest(op="clear", agent=agent, tenant=tenant),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return bool(resp.cleared)

    # ---- Tenant trace export (TenantTelemetry RPC) ----
    #
    # Each method returns the same dict: ``tenant``, ``policy`` (a dict, or
    # ``None`` when the tenant has none), ``status`` (the export on the replica
    # that answered, or ``None``), ``deleted`` and ``test`` (``None`` unless
    # the call was a test). Operator-only: an admin for any tenant (named with
    # ``tenant``), a tenant operator for its own (PermissionDenied for naming
    # another). Unimplemented while the operator has not turned tenant export
    # on.

    async def get_telemetry(self, *, tenant: str = "") -> Mapping[str, Any]:
        """A tenant's own trace export: its policy and how the export is
        going."""
        return await self._tenant_telemetry(pb.TenantTelemetryRequest(op="get", tenant=tenant))

    async def set_telemetry(
        self,
        endpoint: str,
        *,
        protocol: str = "",
        headers_credential: str = "",
        signals: Optional[Sequence[str]] = None,
        sampler_ratio: Optional[float] = None,
        content_capture: str = "",
        content_max_chars: Optional[int] = None,
        tenant: str = "",
    ) -> Mapping[str, Any]:
        """Store the tenant's telemetry export policy, replacing the last.
        ``endpoint`` is the https OTLP base URL of the tenant's collector;
        ``protocol`` is ``http/protobuf`` (default) or ``grpc``;
        ``headers_credential`` names a tenant credential (never its value)
        whose value is the header block; ``signals`` is ``traces``,
        ``metrics`` (the tenant's own series, pushed every minute) or both,
        traces by default; ``content_capture`` is ``off`` (default) or ``on``,
        which also sends the prompts, answers and tool calls of the tenant's
        runs, secrets masked and each field cut to ``content_max_chars``
        (256..65536, default 4096) — it needs ``traces`` in ``signals``, is
        refused unless the operator allows it, and is outside loomcycle's
        erasure once sent. Audited; a policy whose audit record cannot be
        written is not stored (Unavailable)."""
        policy = pb.TenantTelemetryPolicyInput(
            endpoint=endpoint,
            protocol=protocol,
            headers_credential=headers_credential,
            signals=list(signals or []),
            content_capture=content_capture,
        )
        # Set only when given: an unset ratio means 1 (or the operator's cap),
        # while an explicit 0.0 must reach the server as 0.
        if sampler_ratio is not None:
            policy.sampler_ratio = sampler_ratio
        if content_max_chars is not None:
            policy.content_max_chars = content_max_chars
        return await self._tenant_telemetry(pb.TenantTelemetryRequest(op="set", tenant=tenant, policy=policy))

    async def delete_telemetry(self, *, tenant: str = "") -> Mapping[str, Any]:
        """Stop the tenant's trace export and drop its policy. Deleting one
        that is not there is not an error: ``deleted`` says whether there was
        one."""
        return await self._tenant_telemetry(pb.TenantTelemetryRequest(op="delete", tenant=tenant))

    async def test_telemetry(self, *, tenant: str = "") -> Mapping[str, Any]:
        """Send one synthetic span to the stored destination and answer, once
        it is done, with what happened in ``test`` (``ok``/``error``/
        ``duration_ms``)."""
        return await self._tenant_telemetry(pb.TenantTelemetryRequest(op="test", tenant=tenant))

    async def _tenant_telemetry(self, req: "pb.TenantTelemetryRequest") -> Mapping[str, Any]:
        try:
            resp = await self._stub.TenantTelemetry(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return _tenant_telemetry_result(resp)

    # ---- Model configuration changed at run time (ModelConfig RPC, RFC IU) ----
    #
    # Each method returns the dict ``GET /v1/_model_config`` and its siblings
    # answer with: ``scope``, ``tenant``, ``revision`` and what the call is
    # about. For an admin or a tenant operator. ``scope="deployment"`` is the
    # layer under every tenant's, and an admin's; ``tenant`` is an admin's
    # choice, and otherwise the caller's own.

    async def get_model_config(self, *, scope: str = "", tenant: str = "") -> Mapping[str, Any]:
        """The layer and its ``revision``, what runs resolve against
        (``effective``, each entry with the ``source`` layer that set it), the
        ``providers`` and whose key each would use, and where each of the
        ``agents`` runs."""
        return await self._model_config(pb.ModelConfigRequest(op="get", scope=scope, tenant=tenant))

    async def update_model_config(
        self,
        patch: Mapping[str, Any],
        *,
        base_revision: Optional[int] = None,
        dry_run: bool = False,
        scope: str = "",
        tenant: str = "",
    ) -> Mapping[str, Any]:
        """Change the layer; the next run uses it. ``patch`` is a JSON merge
        patch: ``{"tiers": {"middle": ["fast"]}}`` replaces that tier's list,
        and ``None`` takes an entry out, so that the inherited one shows again.

        Try it first with ``dry_run=True``: nothing is stored, and the answer
        has the agents that would move (``moves``) and ``warnings``. A save
        needs ``base_revision``, the revision the change was made from: when
        someone saved since, it raises with ``reason`` ``revision_conflict``
        and stores nothing. A change the rules refuse raises
        InvalidArgumentError with the entries in ``problems``; past 4 KiB of
        them the last one, with an empty path, counts the rest. Audited."""
        return await self._model_config(
            pb.ModelConfigRequest(
                op="update",
                scope=scope,
                tenant=tenant,
                base_revision=base_revision,
                patch_json=json.dumps(patch).encode("utf-8"),
                dry_run=dry_run,
            )
        )

    async def delete_model_config(
        self,
        *,
        base_revision: Optional[int] = None,
        dry_run: bool = False,
        scope: str = "",
        tenant: str = "",
    ) -> Mapping[str, Any]:
        """Empty the layer: everything is inherited again. It can be undone
        with ``restore_model_config``."""
        return await self._model_config(
            pb.ModelConfigRequest(
                op="delete", scope=scope, tenant=tenant, base_revision=base_revision, dry_run=dry_run
            )
        )

    async def list_model_config_revisions(
        self, *, revision: int = 0, scope: str = "", tenant: str = ""
    ) -> Mapping[str, Any]:
        """The layer's history, newest first, in ``revisions``; with
        ``revision``, that one alone and its document."""
        return await self._model_config(
            pb.ModelConfigRequest(op="revisions", scope=scope, tenant=tenant, revision=revision)
        )

    async def restore_model_config(
        self,
        revision: int,
        *,
        base_revision: Optional[int] = None,
        dry_run: bool = False,
        scope: str = "",
        tenant: str = "",
    ) -> Mapping[str, Any]:
        """Go back to an earlier revision, stored as a new one."""
        return await self._model_config(
            pb.ModelConfigRequest(
                op="restore",
                scope=scope,
                tenant=tenant,
                revision=revision,
                base_revision=base_revision,
                dry_run=dry_run,
            )
        )

    async def test_model(
        self, model: str, *, provider: str = "", scope: str = "", tenant: str = ""
    ) -> Mapping[str, Any]:
        """Send one short prompt to a model on the key the tenant's runs would
        use: a real, charged call, at most one every 10 seconds per tenant.
        Without ``provider``, ``model`` is an alias. A model that fails is an
        answer with ``ok`` False and ``error``, not an exception."""
        res = await self._model_config(
            pb.ModelConfigRequest(op="test", scope=scope, tenant=tenant, provider=provider, model=model)
        )
        return res["test"]

    async def list_model_config_provider_models(
        self, provider: str, *, scope: str = "", tenant: str = ""
    ) -> List[str]:
        """The models a provider lists on the key the tenant's runs would use,
        less what the tenant's policy keeps from it."""
        res = await self._model_config(
            pb.ModelConfigRequest(op="provider_models", scope=scope, tenant=tenant, provider=provider)
        )
        return res.get("models") or []

    async def set_model_config_policy(
        self, policy: Optional[Mapping[str, Any]], *, tenant: str = ""
    ) -> Mapping[str, Any]:
        """Set what a tenant may change, replacing the last; ``None`` takes the
        tenant's own policy away. A field left out keeps the deployment's
        value. For an admin."""
        body = json.dumps(policy).encode("utf-8")  # None is null; no policy at all is refused
        return await self._model_config(pb.ModelConfigRequest(op="set_policy", tenant=tenant, policy_json=body))

    async def _model_config(self, req: "pb.ModelConfigRequest") -> Mapping[str, Any]:
        try:
            resp = await self._stub.ModelConfig(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            try:
                _raise_from_grpc(e)
            except AgentNotFoundError as not_found:
                # NOT_FOUND here is a revision, never an agent.
                missing = LoomcycleError(not_found.message, code=not_found.code)
                missing.reason = not_found.reason
                raise missing from e
        return json.loads(resp.result_json)

    # ---- Decision models (Decide / ListDecisionModels RPCs) ----

    async def decide(
        self,
        state: Mapping[str, Any],
        questions: Mapping[str, Mapping[str, Any]],
        *,
        model: str = "",
    ) -> Mapping[str, Any]:
        """Ask a decision model typed questions about ``state`` and get each
        answer with its probabilities. A decision model does not write: there is
        no reply to parse and the call costs a few output tokens. No run is
        involved; the tokens are charged to the caller and count against its
        token budget.

        ``state`` is any JSON-serializable dict: what the questions are about.
        ``questions`` maps names you choose to
        ``{"type", "instructions", "criteria"}``; each answer comes back under
        its question's name. ``criteria`` depends on ``type``:

        * ``"choice"`` (required) — a dict: each key is an option, its value
          describes it, or is ``None`` when the key explains itself.
        * ``"noul"`` (optional) — a dict describing ``"true"`` and/or
          ``"false"``. Leave ``criteria`` out when the question is enough.
        * ``"score"`` (required) — a list of level descriptions, lowest first.

        ``model`` names which decision model answers (see
        :meth:`list_decision_models`); empty asks the default.

        Returns ``{"model", "provider", "served_model", "answers", "usage"}``.
        Each answer is the model's own, decoded to a dict and otherwise
        untouched: a choice is ``{type, choice, probabilities, confidence}``, a
        noul ``{type, noul}`` (the probability of yes — ``0`` is a definite no,
        not a missing answer), a score ``{type, score, legend, probabilities,
        confidence}``. ``usage`` is ``{input_tokens, output_tokens}``.

        A refusal raises with the decision's code on ``.reason``:
        ``invalid_input`` / ``bad_question`` / ``bad_options`` /
        ``too_many_questions`` / ``model_not_allowed`` / ``prompt_too_large``
        (:class:`InvalidArgumentError`), ``operator_key_restricted``,
        ``token_limit_exceeded`` (:class:`BackpressureError`),
        ``model_not_found`` / ``decision_not_configured``, ``timeout``,
        ``call_failed`` (:class:`UnavailableError`). A ``state`` or ``criteria``
        that is not JSON-serializable raises :class:`InvalidArgumentError`
        before any call."""
        req = pb.DecideRequest(model=model, state_json=_decision_json("state", state))
        for name, q in questions.items():
            entry = req.questions[name]
            entry.type = q.get("type", "")
            entry.instructions = q.get("instructions", "")
            # No criteria is sent as none: an encoded `null` would be a
            # criteria of the wrong shape.
            if q.get("criteria") is not None:
                entry.criteria_json = _decision_json(
                    "question %r: criteria" % name, q["criteria"]
                )
        try:
            resp = await self._stub.Decide(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "model": resp.model,
            "provider": resp.provider,
            "served_model": resp.served_model,
            # json.loads keeps each number as the model wrote it: an integer 0
            # stays the int 0.
            "answers": {name: json.loads(raw) for name, raw in resp.answers.items()},
            "usage": {
                "input_tokens": resp.usage.input_tokens,
                "output_tokens": resp.usage.output_tokens,
            },
        }

    async def list_decision_models(self) -> Mapping[str, Any]:
        """The decision models a :meth:`decide` call may name, and the default.
        Returns ``{"default": str, "models": [{"name", "provider", "model",
        "limits": {"max_questions", "min_options", "max_options"}}, ...]}``;
        ``min_options`` / ``max_options`` bound a choice's options and a
        score's levels. Raises with ``.reason == "decision_not_configured"``
        on a deployment that declares none."""
        try:
            resp = await self._stub.ListDecisionModels(
                pb.ListDecisionModelsRequest(), metadata=self._auth_metadata()
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "default": resp.default_model,
            "models": [
                {
                    "name": m.name,
                    "provider": m.provider,
                    "model": m.model,
                    "limits": {
                        "max_questions": m.limits.max_questions,
                        "min_options": m.limits.min_options,
                        "max_options": m.limits.max_options,
                    },
                }
                for m in resp.models
            ],
        }

    async def calc(
        self,
        expr: str,
        *,
        vars: Optional[Mapping[str, Any]] = None,  # noqa: A002 - the tool's field name
        digits: Optional[int] = None,
        seed: Optional[int] = None,
        format: Optional[str] = None,  # noqa: A002 - the tool's field name
    ) -> Mapping[str, Any]:
        """Evaluate math exactly with the Calc tool, outside a run (RFC GY):
        arithmetic, rounding, powers, logarithms, trigonometry, combinatorics,
        lists, units, statistics, matrices, finance and dates. A pure function
        of its input: it reads and writes no stored data. Over the ``Calc``
        RPC, the twin of ``POST /v1/_calc``.

        ``expr`` is one or more statements separated by ``;`` or newlines; the
        last one's value is the result. ``vars`` binds names before
        evaluation: a number, a numeric string (exact — a ``Decimal`` is sent
        as one), a string, a boolean, a list, or a table (``{"columns": [...],
        "rows": [[...]]}`` or a list of dicts). ``digits`` sets the
        significant digits of an approximate or non-terminating result
        (default 15); ``seed`` makes the random functions repeatable;
        ``format`` (``"json"``, ``"markdown"`` or ``"csv"``) is how a table
        or matrix result is written in ``text``. The
        tool's ``from`` / ``to`` need a run and are refused outside one.

        Returns the tool's result: ``{"result", "type", "exact", "text"}``
        plus, when they apply, ``fraction`` (the exact ``"n/d"`` of a
        non-terminating result), ``assigned``, ``shape`` and ``truncated``.
        An integer ``result`` is exact; a decimal one is a ``float``, so read
        ``text`` for its exact digits.

        A refusal of the expression raises :class:`CalcError` (``.reason`` the
        tool's code, ``.hint``, ``.pos``, ``.category``). Any token may call it
        except one held to the run plane (``PERMISSION_DENIED``); each call
        takes one from the token's run rate, and a spent rate raises
        :class:`BackpressureError` with ``reason == "rate_limited"``. A
        ``vars`` value that is not JSON-serializable raises
        :class:`InvalidArgumentError` before any call."""
        body: dict = {"expr": expr}
        if vars is not None:
            body["vars"] = vars
        if digits is not None:
            body["digits"] = digits
        if seed is not None:
            body["seed"] = seed
        if format is not None:
            body["format"] = format
        try:
            data = json.dumps(body, allow_nan=False, default=_calc_json_default).encode("utf-8")
        except (TypeError, ValueError) as e:
            raise InvalidArgumentError("calc: the input is not JSON-serializable: %s" % e) from e
        try:
            resp = await self._stub.Calc(pb.CalcRequest(input_json=data), metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_calc_from_grpc(e)
        return json.loads(resp.result_json)

    async def get_transcript(self, session_id: str) -> Sequence[Mapping[str, Any]]:
        """Read the full event log for a session. Each entry is a
        dict with ``seq``, ``run_id``, ``ts``, ``type``, ``payload``
        (raw JSON bytes — caller decodes via ``json.loads``).
        Raises ``SessionNotFoundError`` if the session is unknown."""
        try:
            resp = await self._stub.GetTranscript(
                pb.GetTranscriptRequest(session_id=session_id),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return [
            {
                "seq": e.seq,
                "session_id": e.session_id,
                "run_id": e.run_id,
                "ts": _ts_to_iso(e.ts),
                "type": e.type,
                "payload": bytes(e.payload),
            }
            for e in resp.events
        ]

    # ---- v0.8.18 Pause / Resume / State + Snapshot lifecycle ----

    async def pause_runtime(self, *, timeout_ms: int = 0) -> Mapping[str, Any]:
        """Quiesce the runtime: new runs are refused and each in-flight
        run parks at its next iteration boundary, after the model or tool
        call it is in finishes — no tool call is cancelled. Waits up to
        ``timeout_ms`` (default 30 s; max 5 min) for runs to park; any that
        did not are named in ``warnings``. New /v1/runs return 503 while
        paused. Returns a dict matching ``PauseRuntimeResponse`` (status,
        duration_ms, force_cancelled_count — always 0 — paused_runs_count,
        warnings).

        Raises ``AlreadyPausingError`` (FailedPrecondition) when the
        runtime is already pausing or paused. Raises
        ``PauseNotConfiguredError`` (Unavailable) when the deployment
        doesn't have a Store backend wired."""
        try:
            resp = await self._stub.PauseRuntime(
                pb.PauseRuntimeRequest(timeout_ms=timeout_ms),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "status": resp.status,
            "duration_ms": resp.duration_ms,
            "force_cancelled_count": resp.force_cancelled_count,
            "paused_runs_count": resp.paused_runs_count,
            "unpausable_runs_count": resp.unpausable_runs_count,
            "warnings": list(resp.warnings),
        }

    async def resume_runtime(self) -> Mapping[str, Any]:
        """Release the runtime quiesce. Each previously-paused run
        flips back to running; the runner goroutines re-enter their
        loops. Returns a dict matching ``ResumeRuntimeResponse``
        (status, resumed_run_count, warnings).

        Raises ``NotPausedError`` (FailedPrecondition) when the runtime
        is not paused."""
        try:
            resp = await self._stub.ResumeRuntime(
                pb.ResumeRuntimeRequest(), metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "status": resp.status,
            "resumed_run_count": resp.resumed_run_count,
            "warnings": list(resp.warnings),
        }

    async def get_runtime_state(self) -> Mapping[str, Any]:
        """Return the current runtime quiesce state. Returns a dict
        with ``status`` (``"running"`` | ``"pausing"`` | ``"paused"``),
        ``paused_at`` (ISO8601 string or empty), ``paused_run_count``,
        and ``snapshots_count`` (best-effort count from the snapshots
        table)."""
        try:
            resp = await self._stub.GetRuntimeState(
                pb.GetRuntimeStateRequest(), metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "status": resp.status,
            "paused_at": _ts_to_iso(resp.paused_at),
            "paused_run_count": resp.paused_run_count,
            "snapshots_count": resp.snapshots_count,
        }

    async def create_snapshot(
        self,
        *,
        description: str = "",
        include_history: bool = False,
        since_ts: Optional[str] = None,
        max_bytes: int = 0,
    ) -> Mapping[str, Any]:
        """Capture running-state into a per-section-semver JSON
        envelope. Returns a SnapshotDescriptor dict (snapshot_id,
        created_at, size_bytes, includes_history, since_ts, description,
        format_version). The envelope itself is fetched via
        ``get_snapshot`` / ``export_snapshot``.

        ``since_ts`` is RFC3339; only honoured when ``include_history``
        is True. ``max_bytes`` is the size cap for this call, in bytes
        (0 = the default, 512 MiB).

        Raises ``SnapshotTooLargeError`` (ResourceExhausted) when the
        envelope exceeds the cap."""
        req = pb.CreateSnapshotRequest(
            include_history=include_history,
            description=description,
            max_bytes=max_bytes,
        )
        if since_ts:
            # FromJsonString raises a bare ValueError on malformed RFC3339.
            # Catch + re-raise as InvalidArgumentError so callers can
            # discriminate client-side validation from server-returned
            # errors (which carry a non-None gRPC code).
            try:
                req.since_ts.FromJsonString(since_ts)
            except ValueError as exc:
                raise InvalidArgumentError(
                    f"create_snapshot: invalid since_ts (expected RFC3339): {exc}"
                ) from exc
        try:
            resp = await self._stub.CreateSnapshot(
                req, metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return _snapshot_descriptor_to_dict(resp)

    async def list_snapshots(self) -> Sequence[Mapping[str, Any]]:
        """List captured snapshots (most-recent first; capped at 200).
        Returns metadata only — use ``get_snapshot`` / ``export_snapshot``
        for the JSON envelope."""
        try:
            resp = await self._stub.ListSnapshots(
                pb.ListSnapshotsRequest(), metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return [_snapshot_descriptor_to_dict(s) for s in resp.snapshots]

    async def get_snapshot(self, snapshot_id: str) -> Mapping[str, Any]:
        """Return the full snapshot envelope including JSON content.
        Returns a dict with snapshot_id, created_at, description,
        format_version, size_bytes, and ``json_content`` (raw bytes —
        caller decodes via ``json.loads``).

        Raises ``SnapshotNotFoundError`` (NotFound) when no snapshot
        matches."""
        try:
            resp = await self._stub.GetSnapshot(
                pb.GetSnapshotRequest(snapshot_id=snapshot_id),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "snapshot_id": resp.snapshot_id,
            "created_at": _ts_to_iso(resp.created_at),
            "description": resp.description,
            "format_version": resp.format_version,
            "size_bytes": resp.size_bytes,
            "json_content": bytes(resp.json_content),
        }

    async def export_snapshot(self, snapshot_id: str) -> Mapping[str, Any]:
        """Return canonical envelope bytes for a snapshot id.
        Returns a dict with snapshot_id, file_path (empty unless the
        server materialised to disk), checksum (ditto), size_bytes,
        and ``raw_json`` (raw bytes for streaming consumers).

        Raises ``SnapshotNotFoundError`` (NotFound) when no snapshot
        matches."""
        try:
            resp = await self._stub.ExportSnapshot(
                pb.ExportSnapshotRequest(snapshot_id=snapshot_id),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "snapshot_id": resp.snapshot_id,
            "file_path": resp.file_path,
            "checksum": resp.checksum,
            "size_bytes": resp.size_bytes,
            "raw_json": bytes(resp.raw_json),
        }

    async def restore_snapshot(
        self,
        *,
        snapshot_id: str = "",
        raw_json: Optional[bytes] = None,
        include_history: bool = False,
    ) -> Mapping[str, Any]:
        """Restore from a same-instance ``snapshot_id`` OR cross-
        instance ``raw_json`` bytes. Exactly one must be supplied.
        Idempotent: ON CONFLICT DO NOTHING per row; counters reflect
        rows actually written.

        Returns a dict with per-section counters
        (memory_restored, paused_runs_restored, transcript_events_restored,
        synthesized_sessions, etc.) plus warnings + format_migrations.
        ``paused_runs_resumed`` counts the restored paused runs the server
        re-dispatched as live loops. ``sqlmem_skipped`` lists the SQL Memory
        scopes that were not restored, each with the reason and, for
        ``rows_in_the_way``, the live tables in the way.

        Raises ``SnapshotNotFoundError`` (NotFound) when ``snapshot_id``
        doesn't exist. Raises ``SnapshotVersionError`` (FailedPrecondition)
        when a section's declared version is newer than the reader
        supports."""
        if not snapshot_id and not raw_json:
            raise InvalidArgumentError("restore_snapshot: snapshot_id or raw_json required")
        if snapshot_id and raw_json:
            raise InvalidArgumentError("restore_snapshot: pass only one of snapshot_id or raw_json")
        req = pb.RestoreSnapshotRequest(
            snapshot_id=snapshot_id,
            raw_json=raw_json or b"",
            include_history=include_history,
        )
        try:
            resp = await self._stub.RestoreSnapshot(
                req, metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "agent_defs_restored": resp.agent_defs_restored,
            "agent_def_active_restored": resp.agent_def_active_restored,
            "memory_restored": resp.memory_restored,
            "channel_messages_restored": resp.channel_messages_restored,
            "channel_cursors_restored": resp.channel_cursors_restored,
            "evaluations_restored": resp.evaluations_restored,
            "paused_runs_restored": resp.paused_runs_restored,
            # Restored paused runs re-dispatched as live loops; one that cannot
            # resume is named in warnings instead.
            "paused_runs_resumed": resp.paused_runs_resumed,
            "synthesized_sessions": resp.synthesized_sessions,
            "transcript_events_restored": resp.transcript_events_restored,
            "interaction_history_restored": resp.interaction_history_restored,
            "warnings": list(resp.warnings),
            "format_migrations": list(resp.format_migrations),
            # Every restore counter keyed by name, including the ones the
            # typed keys above never carried (hook_defs, channel_defs, ...).
            "restored": dict(resp.restored),
            # SQL Memory scopes the restore did not bring back, and why.
            "sqlmem_skipped": [
                {
                    "tenant": s.tenant,
                    "scope": s.scope,
                    "scope_id": s.scope_id,
                    "reason": s.reason,
                    "tables": [{"name": t.name, "reason": t.reason} for t in s.tables],
                }
                for s in resp.sqlmem_skipped
            ],
        }

    async def delete_snapshot(self, snapshot_id: str) -> bool:
        """Delete a snapshot. Idempotent — succeeds whether or not the
        row existed (mirrors HTTP DELETE /v1/_snapshots/{id} = 204).
        Returns True on success."""
        try:
            resp = await self._stub.DeleteSnapshot(
                pb.DeleteSnapshotRequest(snapshot_id=snapshot_id),
                metadata=self._auth_metadata(),
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return resp.deleted

    # ---- v0.8.22 substrate admin (AgentDef + SkillDef) ----

    async def agent_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the AgentDef substrate tool. Mirror of the MCP
        `agentdef` meta-tool and the HTTP POST /v1/_agentdef
        endpoint — different transport, identical semantics.

        ``input`` is the op-discriminated body the in-process tool
        accepts: ``{op: "create"|"fork"|"get"|"list"|"promote"|"retire",
        name?, def_id?, parent_def_id?, overlay?, description?,
        promote?, retired?}``. Returns the tool's output JSON
        deserialised as a dict.

        Raises :class:`SubstrateToolRefusedError` when the tool
        itself refused the call (scope deny, empty body, allowed-
        tools widening, etc.) — distinct from transport failures
        like :class:`UnavailableError` (503) or
        :class:`InvalidArgumentError` (malformed JSON body)."""
        return await self._dispatch_substrate("AgentDef", input)

    async def skill_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the SkillDef substrate tool. Mirror of
        :meth:`agent_def` for skills (v0.8.22+). Same input
        grammar, same error contract. See :meth:`agent_def` for
        the full shape."""
        return await self._dispatch_substrate("SkillDef", input)

    async def mcp_server_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the MCPServerDef substrate tool — dynamic MCP-server
        registration (verify-or-create, content-addressed). Mirror of
        :meth:`agent_def`; same op-discriminated input + error contract."""
        return await self._dispatch_substrate("MCPServerDef", input)

    async def schedule_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the ScheduleDef substrate tool — runtime-mutable
        scheduled runs (RFC E). Mirror of :meth:`agent_def`."""
        return await self._dispatch_substrate("ScheduleDef", input)

    async def a2a_server_card_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the A2AServerCardDef substrate tool — agent-to-agent
        server card publication (RFC G). Mirror of :meth:`agent_def`."""
        return await self._dispatch_substrate("A2AServerCardDef", input)

    async def a2a_agent_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the A2AAgentDef substrate tool — agent-to-agent peer
        registration (RFC G). Mirror of :meth:`agent_def`."""
        return await self._dispatch_substrate("A2AAgentDef", input)

    async def webhook_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the WebhookDef substrate tool — inbound webhook trigger
        registration (RFC H). Mirror of :meth:`agent_def`."""
        return await self._dispatch_substrate("WebhookDef", input)

    async def memory_backend_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the MemoryBackendDef substrate tool — pluggable memory
        backend registration. Mirror of :meth:`agent_def`."""
        return await self._dispatch_substrate("MemoryBackendDef", input)

    async def document_source_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the DocumentSourceDef substrate tool — remote-document-source
        registration (RFC CE). Authors + forks named peer document sources the
        Document tool's set_remote/sync consume. Mirror of :meth:`agent_def`."""
        return await self._dispatch_substrate("DocumentSourceDef", input)

    async def hook_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the HookDef substrate tool — reusable hook definitions: the
        event a hook answers, the tools it matches, its body (code-js or a
        webhook URL), fail mode and timeout. Op-discriminated: create / fork /
        get / list / promote / retire / verify / delete. Tenant-confined; a
        HookDef fires on nothing by itself — an agent definition, a team
        definition or a run names it. Mirror of :meth:`agent_def`."""
        return await self._dispatch_substrate("HookDef", input)

    async def operator_token_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the OperatorTokenDef substrate tool — mint/list/revoke
        per-principal bearer tokens (RFC L multi-tenant auth). Mirror of
        :meth:`agent_def`."""
        return await self._dispatch_substrate("OperatorTokenDef", input)

    async def client_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the ClientDef substrate tool — the apps that sign people in
        through this server's gates (RFC FL), registered at runtime beside
        the config's ``auth.clients``. Op-discriminated: ``create`` /
        ``update`` (``name``, ``client`` — the same fields as a config
        client: ``kind``, ``label``, ``redirect_uris``, ``allowed_origins``,
        ``access_token_ttl``, ``refresh``, ``restrictions``,
        ``allowed_gates``, ``oidc``, ``oidc_groups``, ``oidc_email_gates``,
        ``oidc_fallback_email``, ``oidc_id_token_alg`` (``ES256`` or
        ``ML-DSA-65``) — and ``description``), ``get`` (``name`` or ``def_id``), ``list``,
        ``retire`` (``name``), ``verify`` (``name``, ``content_sha256``),
        ``rotate_secret`` (``name``, ``overlap``). A ``kind: confidential``
        client gets a generated ``client_secret`` in the ``create`` answer
        and from ``rotate_secret``, shown once; the replaced secrets keep
        working for ``overlap`` (default 24h, at most 30d). An ``oidc: true``
        client is an OpenID Connect relying party: its sign-ins get an
        ``id_token`` and a userinfo-only access token, never an API token.
        A tenant operator (``substrate:tenant``) registers its own tenant's
        apps; an admin any tenant's, or one for every tenant (``tenant``,
        ``""`` the default). Config clients are read only here, and another
        tenant's client reads as not found. ``list`` answers
        ``{"clients": [...]}``, config clients marked ``"source": "config"``.
        Mirror of :meth:`agent_def`; same error contract. The sign-in flow
        itself is the TypeScript adapter's (``LoomcycleOAuth``)."""
        return await self._dispatch_substrate("ClientDef", input)

    # ---- Access control: groups, rule lists, bindings, decisions (RFC EY / EZ) ----
    #
    # Op-dispatched JSON over the GroupDef / AclDef / AclBinding / Authz RPCs,
    # the same operations as the HTTP routes (/v1/_groups, /v1/_acldef,
    # /v1/_aclbinding, /v1/_authz/*): ``input`` is the route's JSON body plus
    # ``"op"`` and, for an admin, an optional ``"tenant"`` focus (ignored for
    # a tenant operator). Each answer is the route's JSON body. A refusal
    # raises AclRefusedError (AclDeniedError when a rule decided) with the
    # body's ``code`` on ``reason``. Groups, lists and bindings need a tenant
    # operator token (``substrate:tenant``, admin, or the legacy shared token);
    # the ``authz`` questions are open to any principal about itself.

    async def group_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """User groups. Ops: ``list``; ``get`` / ``effective`` / ``delete``
        (``name``); ``create`` (``name``, ``description``, ``external_id`` —
        an upsert by name); ``add_member`` (``name``, ``kind`` ``"user"`` |
        ``"group"``, ``id``); ``remove_member`` (``name``, ``kind``, ``id``).
        ``list`` includes config-declared groups, marked ``"source":
        "config"``; ``effective`` lists every user the group holds through
        nested groups. A write to a group an identity provider owns raises
        AclRefusedError with reason ``group_external``. A group that a
        password gate lists in ``manager_groups`` carries
        ``manager_of_gates`` (the gate names) on ``list`` and ``get``; while
        it is listed, nesting it either way or giving it an ``external_id``
        raises AclRefusedError with reason ``group_is_manager_group``."""
        return await self._dispatch_acl("GroupDef", input)

    async def acl_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Access-control rule lists. Ops: ``create`` / ``update`` / ``put``
        (one upsert: ``name``, ``rules``, ``description``); ``get`` and
        ``retire`` (``name``); ``list`` (``include_retired``; answers
        ``{"acls": [...], "builtin": [...]}``, config lists marked
        ``"source": "config"``); ``validate`` (``rules``); ``catalog`` (the
        types, verbs and transports a rule may name: ``catalog_version``,
        ``transports`` and ``types``, each type a dict of ``type``,
        ``verbs``, ``scopes`` and ``separator`` for a scoped or enum type,
        and ``type_level_only`` — the verbs a rule must name every instance
        of, ``<type>:*``); ``names`` (every live list name a binding can
        reach). Rules the engine cannot enforce raise AclRefusedError with
        reason ``acl_invalid``; an allow rule in a list that a binding with
        ``except_groups`` binds raises it with reason
        ``list_has_exemptions``."""
        return await self._dispatch_acl("AclDef", input)

    async def acl_binding(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Bindings of a rule list to a subject. Ops: ``list``
        (``include_retired``); ``create`` (``acl``, ``subject_kind``
        ``"user"`` | ``"group"`` | ``"token"`` | ``"tenant"``,
        ``subject_id``, ``expires_at`` RFC 3339 or omitted, and
        ``except_groups`` — on a tenant or group binding of a list with no
        allow rule, up to 16 groups it does not apply to); ``delete``
        (``id`` — the ``binding_id``; the binding is retired). A binding to a
        list no layer has, or with an expiry in the past, raises
        AclRefusedError with reason ``acl_binding_invalid``; ``except_groups``
        on a list with an allow rule raises it with reason
        ``exemption_on_allow_list``, and naming a group the tenant does not
        have with reason ``except_group_not_found``. A group binding to a
        password gate's manager group raises it with reason
        ``group_is_manager_group``."""
        return await self._dispatch_acl("AclBinding", input)

    async def authz(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Access-control decisions, AuthZEN 1.0 shapes. Ops: ``evaluation``
        and ``explain`` (``action: {"name"}``, ``resource: {"type", "id",
        "owner"?}``, optional ``subject: {"type", "id"}`` and ``context``);
        ``evaluations`` (1 to 256 ``evaluations``, each inheriting a
        top-level ``action`` / ``resource`` / ``context`` it omits, and
        ``options.evaluations_semantic``); ``simulate`` (draft ``acls`` and
        ``bindings`` plus 1 to 256 ``requests``; nothing is written). Omit
        ``subject`` to ask about yourself; naming another subject needs a
        tenant operator (reason ``authz_subject`` otherwise). A decision's
        ``decision`` is True only when a rule allowed; ``outcome``
        ``no_match`` means no rule spoke."""
        return await self._dispatch_acl("Authz", input)

    async def _dispatch_acl(self, tool: str, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """``_dispatch_substrate`` for the access-control RPCs, whose refusal
        text is the HTTP route's JSON error body: it is decoded onto
        AclRefusedError (AclDeniedError for ``acl_denied``) instead of being
        surfaced as raw JSON. A body that is not JSON keeps the raw text as
        the message."""
        try:
            return await self._dispatch_substrate(tool, input)
        except SubstrateToolRefusedError as e:
            body: dict = {}
            try:
                parsed = json.loads(e.message)
                if isinstance(parsed, dict):
                    body = parsed
            except ValueError:
                pass
            code = body.get("code") if isinstance(body.get("code"), str) else None
            err = body.get("error")
            message = err if isinstance(err, str) and err else e.message
            if code == "acl_denied":
                raise AclDeniedError(message, tool=tool, error_info=e.error_info, body=body) from e
            raise AclRefusedError(
                message, tool=tool, error_info=e.error_info, reason=code, body=body
            ) from e

    async def volume_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the VolumeDef substrate tool — dynamic filesystem-volume
        provisioning (RFC AH). Op-discriminated: create / get / list /
        delete / purge. Tenant-confined; the runtime derives the path inside
        an operator-blessed parent, so you pass name + mode, never a host
        path. Mirror of :meth:`agent_def`."""
        return await self._dispatch_substrate("VolumeDef", input)

    async def egress_route_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the EgressRouteDef tool — the egress routes this tenant's
        workspaces may reach the network through, as
        ``http://egress/<name>/`` in a session (RFC GW P4). Op-discriminated:
        ``create`` (``name``, ``url``, optional ``methods`` — default GET,
        HEAD — ``credential`` as ``"$cred:<name>"``, ``auth``, ``header``),
        ``get`` (``name``), ``list``, ``delete`` (``name``). ``get`` and
        ``list`` mark a route with a write method ``"writes": True``. Tenant
        operators only (``substrate:tenant``); off unless the operator sets
        ``workspace.egress.tenant_routes``. A credential must be a tenant
        credential whose ``allowed_urls`` cover the route's URL. Mirror of
        :meth:`agent_def`; same error contract."""
        return await self._dispatch_substrate("EgressRouteDef", input)

    async def design_system_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the DesignSystemDef tool — this tenant's stored FluidUI
        design systems (RFC HM Amendment 4), which every agent of the tenant
        may name as a surface's ``design.system``. Versioned like
        :meth:`skill_def`: ``create`` (``name``, ``design`` — a whole design
        object), ``fork`` (``name``, optional ``parent_def_id`` / ``design``),
        ``get`` (``def_id``), ``list`` (optional ``name``), ``retire``
        (``def_id``, ``retired``), ``promote`` (``def_id``) and ``check``
        (``design``: validate and resolve without storing). Tenant operators
        only (``substrate:tenant``). Mirror of :meth:`agent_def`; same error
        contract."""
        return await self._dispatch_substrate("DesignSystemDef", input)

    async def font_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the FontDef tool — this tenant's own WOFF2 fonts (RFC HM
        Amendment 5), for a FluidUI design to name beside the bundled
        families. Versioned like :meth:`design_system_def`: ``create``
        (``name``, ``family``, ``license``, ``faces`` — each ``weight``,
        ``style``, optional ``unicode_range`` and ``data``, the WOFF2 file as
        standard base64, or ``sha256`` of a stored file), ``fork`` (``name``,
        optional ``parent_def_id`` / ``family`` / ``license`` / ``faces``),
        ``get`` (``def_id`` or ``name``), ``list`` (optional ``name``),
        ``retire`` (``def_id``, ``retired``), ``promote`` (``def_id``) and
        ``face`` (``sha256``: one stored face file as base64). WOFF2 only, at
        most 1 MiB a face, 8 faces a font, 32 MiB of font files a tenant; a
        gRPC message is bounded at 4 MiB, so a larger family is stored with
        ``fork``, naming the stored faces by ``sha256``. Tenant operators only
        (``substrate:tenant``); no agent can call it. Same error contract as
        :meth:`agent_def`."""
        return await self._dispatch_substrate("FontDef", input)

    async def outbound_webhook_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the OutboundWebhookDef tool — the outbound webhooks this
        tenant's agents may call (an agent's ``webhooks`` grant names them)
        and its channels may deliver to (RFC HX). Versioned, owned at
        ``level`` ``"tenant"`` (default) or ``"user"`` (with ``user_id``).
        Op-discriminated: ``create`` / ``fork`` (``name``, ``definition`` —
        the WHOLE definition, decoded strictly; a fork without one keeps the
        parent's — ``description``, ``promote``), ``get`` / ``promote`` /
        ``delete`` (``def_id``), ``retire`` (``def_id``, ``retired``),
        ``list`` (the level's names, or with ``name`` its versions), ``test``
        (one real request through ``def_id`` or the active version of
        ``name``, with ``params`` and ``body``) and ``deliveries`` (``name``'s
        queued sends, newest first: ``state``, ``limit``, ``before``; never a
        body). A credential is a ``"$cred:<name>"`` reference. Tenant
        operators only (``substrate:tenant``). Mirror of :meth:`agent_def`;
        same error contract."""
        return await self._dispatch_substrate("OutboundWebhookDef", input)

    async def team_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the TeamDef substrate tool — agent-team workflow graphs
        (RFC AP). Op-discriminated: create / fork / get / list / retire /
        delete / promote / verify / render_diagram / run. A versioned def
        family (content-addressed, like :meth:`agent_def`); tenant-confined —
        the runtime stamps the caller's authoritative tenant and opaque-404s
        cross-tenant. ``op="run"`` walks the team's state graph, spawning each
        state's agent under the same admission a run gets. Mirror of
        :meth:`agent_def`.

        ``op="verify"`` with an ``overlay`` checks an UNSAVED team without
        writing it: pass ``{"op": "verify", "name": ..., "overlay": <what
        create/fork would be sent>}`` (optionally ``"as": "create"|"fork"``,
        ``"parent_def_id"``, ``"description"``). The answer is a report, never
        a refusal — ``valid`` (a save would be accepted), ``runnable``,
        ``content_sha256``, ``matches`` and ``issues``: every problem at once,
        each with a ``severity`` (``refused`` | ``unrunnable`` | ``advisory``)
        and the JSON ``path`` of the value at fault.

        A team with ``walk_limit`` shares a number of walks with the teams of
        its group (:meth:`list_walk_groups`). ``op="run"`` over it is answered
        with ``status: "queued"`` and ``queue_position``; with ``"admission":
        "reject"`` it is refused. A start the group refuses raises
        SubstrateToolRefusedError with ``reason`` ``walk_limit``,
        ``walk_queue_full`` or ``walk_group_not_found``."""
        try:
            return await self._dispatch_substrate("TeamDef", input)
        except SubstrateToolRefusedError as e:
            # The refusal is HTTP's JSON body: show its sentence, keep its code.
            try:
                body = json.loads(e.message)
            except ValueError:
                raise e from None
            if isinstance(body, dict) and body.get("code") in _WALK_GROUP_REFUSALS:
                e.reason, e.message = body["code"], str(body.get("error") or e.message)
                e.args = (e.message,)
            raise

    async def path(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the Path VFS tool — a Unix-like filesystem over your Memory
        entries, Volume mounts, and Documents (RFC AL). Op-discriminated:
        resolve / ls / stat / mkdir / mv / rm. Address resources by
        human-readable paths (e.g. ``/docs/launch``). Scope (agent/user/
        tenant) + tenant are resolved server-side from the authenticated
        principal, never the wire. Mirror of :meth:`agent_def`.

        A one-level ``ls`` takes ``with_counts`` (each folder entry gains
        ``documents``: the documents the caller may read under it, exact to
        10,000, then ``documents_capped``) and the filters ``name_contains`` /
        ``type`` (with subtypes) / ``status``, echoed back as ``filters``
        (RFC HA)."""
        return await self._dispatch_substrate("Path", input)

    async def document(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the Document tool — chunked-graph documents where each chunk
        is a first-class unit (UUID, hierarchy, type, fields, edges, Markdown
        body) that agents and humans co-author (RFC AK). Op-discriminated (13
        ops: document/chunk lifecycle, edges, query_chunks, type defs). Scope
        agent/user (tenant deferred). Requires SQL Memory enabled on the
        sidecar. Mirror of :meth:`agent_def`.

        ``op="set_remote"`` on a git source takes ``images``: ``"inline"``
        (default, an image's bytes written into the file as a data URI) or
        ``"omit"`` (a link to the image's chunk, ``![caption](loom-image:<id>)``,
        so redrawing an image alone makes no commit). A peer, Skybits or Google
        Docs binding refuses it (RFC IC Amendment 1).

        ``op="search"`` and ``op="related"`` accept structural filters, applied
        inside every retrieval leg before its limit so the best matches come
        from the wanted corpus: ``under_path`` / ``under_paths``,
        ``exclude_under_path`` / ``exclude_under_paths``, ``document_id`` /
        ``document_ids``, ``exclude_document_ids``, ``type`` / ``types`` (each
        widened to its ontology subtypes), ``status`` / ``statuses``, ``tag``,
        ``tag_prefix``, ``concept`` / ``concept_prefix`` (a concept of the
        tenant ontology's schemes and everything narrower; matched by relation
        in the tenant scope, by tag elsewhere) and ``as_of`` (unix
        nanoseconds). Kinds combine with AND, list values with OR. When any is
        passed the response carries ``filter``
        — ``applied``, ``matched_documents``, ``matched_chunks``,
        ``type_expanded_to`` (when a type widened) and ``inverted``; a
        filter-free response has no ``filter`` key. A filter needing more ids
        than the server's limit is refused (``filter_too_wide``) and raises
        :class:`SubstrateToolRefusedError`.

        ``op="search"`` with ``facets`` (any of ``"type"``, ``"folder"``,
        ``"concept"``) also returns ``facets``: for each facet asked, a list of
        ``{"value", "count"}`` — how many DOCUMENTS among the matches have each
        document type, Path folder or ontology concept — most first, at most
        50, with ``truncated`` naming any list that was cut, plus
        ``facet_window``, ``chunks_counted``, ``documents_counted`` and
        ``complete`` (true when the counts cover every matching chunk), and
        ``concept_error`` in place of ``concept`` when the ontology could not
        be read. The matches are the documents of the ``facet_window`` chunks
        nearest the query (default 100, at most 500) and the ranked hits, after
        every filter, and only documents the caller may read; ``facets`` is
        refused with ``annotations="only"``. Without ``facets`` the response
        has no ``facets`` key.

        Any chunk can carry its own validity period: ``valid_at`` /
        ``invalid_at`` (unix nanoseconds, ``invalid_at`` exclusive) on
        ``op="create_chunk"`` and ``op="update_chunk"`` (``None`` clears an end
        on update). ``search``, ``related`` and ``query_chunks`` with ``as_of``
        return only chunks whose period contains the instant; an undated chunk
        always matches. Hits and chunk rows report the two keys only when
        set. ``query_chunks`` rows also carry ``updated_at``.

        ``op="graph_snapshot"`` exports a whole scope's documents, chunk trees,
        relations, Path names and fact flags as parallel columns, paged by
        whole documents: pass ``page["next_cursor"]`` back as ``after`` until
        it is absent. ``include`` picks the sections; ``under_path``,
        ``document_ids``, ``chunk_ids``, ``types``, ``statuses``, ``tag`` and
        ``tag_prefix`` select documents; ``page_documents`` and ``edge_budget``
        bound a page. Documents the caller may not read are left out. With
        ``include`` naming ``"projection"``, the ``projection`` block places
        each chunk on the scope's 3D map by meaning (``xyz``, one triple per
        chunk, ``missing`` for chunks not yet placed; ``basis_version`` 0 =
        no map; ``method`` ``"pca"`` or ``"umap"``, how the map was fitted).
        With ``lens`` too (tenant scope), the block is that lens's map of the
        DOCUMENTS: ``lens`` and ``lens_version`` are added, each document's
        triple sits at its root chunk's position and every other chunk is in
        ``missing``; before the first fit ``xyz`` is empty and ``note`` says
        why. An unusable lens is refused ``lens_unavailable``.
        ``op="search"`` with ``with_projection=True`` adds the query's own
        ``query_xyz`` on that map.

        ``op="graph_recall"`` rows carry, for chunks that are not facts, the
        first 600 characters of their body as ``body`` (``body_truncated`` when
        cut); facts stay title-only. ``body_chars`` changes that: ``0`` returns
        titles only, ``N`` (at most 4000) puts up to N characters on every row.
        ``budget_chars`` counts body characters too. With ``as_of`` a chunk's
        own ``valid_at``/``invalid_at`` must also contain the instant; a fact
        that has its own chunk dates reports them as ``chunk_valid_at`` /
        ``chunk_invalid_at``."""
        return await self._dispatch_substrate("Document", input)

    async def copy_documents(
        self,
        *,
        to_scope: str,
        scope: Optional[str] = None,
        document_ids: Optional[Sequence[str]] = None,
        under_path: Optional[str] = None,
        under_paths: Optional[Sequence[str]] = None,
        path_map: Optional[Mapping[str, str]] = None,
        dry_run: bool = True,
    ) -> Mapping[str, Any]:
        """Copy a set of documents into another scope (``document`` op
        ``copy_documents``, RFC FT). The copies get new ids and carry their
        history, tags, images and the relations between them; a relation to a
        document outside the set stays in the source and is listed under
        ``dangling``. ``document_ids``, ``under_path`` and ``under_paths``
        combine (at most 500 documents); ``path_map`` rewrites name prefixes,
        the longest match winning. A dry run unless ``dry_run=False``.

        Returns ``{scope, to_scope, dry_run, documents: [{id, new_id?, paths}],
        counts, refused, dangling, dangling_count, ...}``."""
        body = _transfer_body(
            "copy_documents", to_scope, scope, document_ids, under_path, under_paths, path_map, dry_run
        )
        return await self.document(body)

    async def cluster_documents(
        self,
        *,
        lens: str,
        levels: Optional[int] = None,
        k: Optional[Sequence[int]] = None,
        min_size: Optional[int] = None,
        runs: Optional[int] = None,
        projects: Optional[Sequence[str]] = None,
        under_path: Optional[str] = None,
        seed: Optional[int] = None,
        name: Optional[str] = None,
        compare_drafts: Optional[Sequence[str]] = None,
        dry_run: Optional[bool] = None,
    ) -> Mapping[str, Any]:
        """Cluster the tenant's documents in one lens into a tree, written as a
        draft taxonomy at ``/taxonomies/.drafts/<name>`` (``document`` op
        ``cluster``, RFC HU P5). No model call; the draft is an untyped
        document that governs nothing. Always the tenant scope; the arguments
        not given take the server's defaults (``levels`` 1, ``min_size`` 10,
        ``runs`` 5, ``seed`` 1, ``name`` ``<lens>-<UTC time>``). Writes the
        draft unless ``dry_run=True``. Without vectors (SQLite, or no embedder)
        the answer has ``vectors`` False and a ``note``, and nothing is written.

        Returns ``{lens, vectors, note?, dry_run, inputs, corpus, clustered,
        routed, skipped, overall?, clusters: [{key, level, name, size,
        stability, exemplars, terms, children?, ...}], loose, draft?: {path,
        document_id, chunks}}``."""
        body: dict[str, Any] = {"op": "cluster", "scope": "tenant", "lens": lens}
        for key, v in (
            ("levels", levels),
            ("k", None if k is None else list(k)),
            ("min_size", min_size),
            ("runs", runs),
            ("projects", None if projects is None else list(projects)),
            ("under_path", under_path),
            ("seed", seed),
            ("name", name),
            ("compare_drafts", None if compare_drafts is None else list(compare_drafts)),
            ("dry_run", dry_run),
        ):
            if v is not None:
                body[key] = v
        return await self.document(body)

    async def cluster_edit(
        self,
        *,
        draft: str,
        action: str,
        id: Optional[str] = None,
        from_ids: Optional[Sequence[str]] = None,
        into_id: Optional[str] = None,
        new_parent_id: Optional[str] = None,
        groups: Optional[Sequence[Sequence[str]]] = None,
        k: Optional[int] = None,
        seed: Optional[int] = None,
        name: Optional[str] = None,
        meaning: Optional[str] = None,
    ) -> Mapping[str, Any]:
        """Edit the clusters of a draft ``cluster_documents`` wrote
        (``document`` op ``cluster_edit``, RFC HU P6), keeping each cluster's
        members and centroid consistent with its chunk. ``action`` is
        ``merge`` (``from_ids`` into ``into_id``), ``move`` (``id`` under
        ``new_parent_id``, the draft's root when it is ``""``), ``split``
        (``id`` by ``groups`` of document ids, or ``k`` clusters by k-means,
        seeded by ``seed``) or ``rename`` (``id`` to ``name``, with an optional
        ``meaning``). ``draft`` is the draft's path or document id. Always the
        tenant scope. A failure leaves the draft as it was.

        Returns ``{draft, document_id, action, clusters: [{chunk_id, key,
        title, level, size, loose, created?}], removed?}``."""
        body: dict[str, Any] = {"op": "cluster_edit", "scope": "tenant", "draft": draft, "action": action}
        for key, v in (
            ("id", id),
            ("from_ids", None if from_ids is None else list(from_ids)),
            ("into_id", into_id),
            ("new_parent_id", new_parent_id),
            ("groups", None if groups is None else [list(g) for g in groups]),
            ("k", None if k is None else [k]),
            ("seed", seed),
            ("name", name),
            ("meaning", meaning),
        ):
            if v is not None:
                body[key] = v
        return await self.document(body)

    async def restore_document(
        self,
        *,
        id: Optional[str] = None,  # noqa: A002 - the wire name
        path: Optional[str] = None,
        chunk_id: Optional[str] = None,
        scope: Optional[str] = None,
    ) -> Mapping[str, Any]:
        """Restore a deleted document, or one deleted chunk subtree (``document``
        op ``restore_document``, RFC HW). Name the document by ``id``, or by a
        ``path`` it had; with ``id``, ``path`` is a new name for when the old one
        was taken. ``chunk_id`` restores a chunk subtree of a live document.
        Off-run, the scope's owner, the tenant's operator and the admin may
        restore, with the access-control ``delete`` permission.

        Returns ``{restored, document_id, chunk_id?, chunks_restored, paths?}``."""
        body: dict[str, Any] = {"op": "restore_document"}
        for k, v in (("scope", scope), ("id", id), ("path", path), ("chunk_id", chunk_id)):
            if v is not None:
                body[k] = v
        return await self.document(body)

    async def list_deleted_documents(
        self,
        *,
        scope: Optional[str] = None,
        under_path: Optional[str] = None,
        limit: Optional[int] = None,
    ) -> Mapping[str, Any]:
        """The deleted documents and chunk subtrees still restorable
        (``document`` op ``list_deleted``, RFC HW). Refused when the caller's
        access-control rules do not let it read every document of the scope.

        Returns ``{documents: [{document_id, title, paths, deleted_at,
        deleted_by, restorable_until, chunk_count, held_bytes}], chunks: [...],
        truncated, retention_days, held_bytes}`` (times in unix nanoseconds)."""
        body: dict[str, Any] = {"op": "list_deleted"}
        for k, v in (("scope", scope), ("under_path", under_path), ("limit", limit)):
            if v is not None:
                body[k] = v
        return await self.document(body)

    async def get_annotation(
        self,
        *,
        id: Optional[str] = None,  # noqa: A002 - the wire name
        document_id: Optional[str] = None,
        path: Optional[str] = None,
        level: Optional[str] = None,
    ) -> Mapping[str, Any]:
        """The annotations of one chunk, document or folder (``document`` op
        ``get_annotation``): a brief and an abstract each, marked ``stale``
        when the text they were written from changed since. A folder is named by
        ``path`` with ``level="path"``. Tenant scope.

        Returns ``{annotations: [{chunk_id, document_id, level, brief,
        abstract, language, manual, written_at, written_by, folder?, stale}]}``."""
        body: dict[str, Any] = {"op": "get_annotation", "scope": "tenant"}
        for k, v in (("id", id), ("document_id", document_id), ("path", path), ("level", level)):
            if v is not None:
                body[k] = v
        return await self.document(body)

    async def list_annotations(
        self,
        *,
        level: Optional[str] = None,
        document_id: Optional[str] = None,
        under_path: Optional[str] = None,
        stale: Optional[bool] = None,
        manual: Optional[bool] = None,
        written_before: Optional[str] = None,
        limit: Optional[int] = None,
        after: Optional[str] = None,
    ) -> Mapping[str, Any]:
        """Page through the tenant's annotations (``document`` op
        ``list_annotations``); pass the answer's ``next_cursor`` as ``after``.

        Returns ``{annotations: [...], next_cursor?}``."""
        body: dict[str, Any] = {"op": "list_annotations", "scope": "tenant"}
        for k, v in (
            ("level", level), ("document_id", document_id), ("under_path", under_path), ("stale", stale),
            ("manual", manual), ("written_before", written_before), ("limit", limit), ("after", after),
        ):
            if v is not None:
                body[k] = v
        return await self.document(body)

    async def annotate(
        self,
        *,
        brief: str,
        abstract: str,
        id: Optional[str] = None,  # noqa: A002 - the wire name
        document_id: Optional[str] = None,
        path: Optional[str] = None,
        level: Optional[str] = None,
        inputs_sha256: Optional[str] = None,
        prompt_version: Optional[int] = None,
        language: Optional[str] = None,
        model: Optional[str] = None,
        manual: Optional[bool] = None,
    ) -> Mapping[str, Any]:
        """Write an annotation (``document`` op ``set_annotation``). Without
        ``inputs_sha256`` it is sent as an operator's manual annotation
        (``manual=True`` unless given), which the annotation pass never
        overwrites; the operator plane alone may write one.

        Returns ``{annotation: {...}}``."""
        body: dict[str, Any] = {"op": "set_annotation", "scope": "tenant", "brief": brief, "abstract": abstract}
        for k, v in (
            ("id", id), ("document_id", document_id), ("path", path), ("level", level),
            ("inputs_sha256", inputs_sha256), ("prompt_version", prompt_version),
            ("language", language), ("model", model),
        ):
            if v is not None:
                body[k] = v
        if manual is not None:
            body["manual"] = manual
        elif inputs_sha256 is None:
            body["manual"] = True
        return await self.document(body)

    async def move_documents(
        self,
        *,
        to_scope: str,
        scope: Optional[str] = None,
        document_ids: Optional[Sequence[str]] = None,
        under_path: Optional[str] = None,
        under_paths: Optional[Sequence[str]] = None,
        path_map: Optional[Mapping[str, str]] = None,
        dangling: Optional[str] = None,
        dry_run: bool = True,
        expect_count: Optional[int] = None,
    ) -> Mapping[str, Any]:
        """Move a set of documents into another scope, keeping every id
        (``document`` op ``move_documents``, RFC FT). The source is removed only
        once the target is checked, and an interrupted move finishes when the
        same call runs again. A dry run unless ``dry_run=False``, which then
        needs ``expect_count``: the dry run's ``counts["documents"]``. A
        relation between a moved document and one outside the set refuses the
        move unless ``dangling="drop"``. ``to_scope`` must differ from
        ``scope``.

        Returns the copy's answer without ``new_id``, plus ``moved`` (the ids
        now in ``to_scope``), ``unfinished``, ``dropped``, ``blocked_by`` and,
        on a dry run, ``to_finish``. A refused call raises
        :class:`SubstrateToolRefusedError`."""
        body = _transfer_body(
            "move_documents", to_scope, scope, document_ids, under_path, under_paths, path_map, dry_run
        )
        if dangling is not None:
            body["dangling"] = dangling
        if expect_count is not None:
            body["expect_count"] = expect_count
        return await self.document(body)

    async def find_duplicates(
        self,
        *,
        scope: Optional[str] = None,
        document_ids: Optional[Sequence[str]] = None,
        under_path: Optional[str] = None,
        under_paths: Optional[Sequence[str]] = None,
        basis: Optional[Sequence[str]] = None,
        propose: bool = False,
        method: Optional[str] = None,
    ) -> Mapping[str, Any]:
        """Find the copies in a set of documents (``document`` op
        ``find_duplicates``, RFC GB): the same text by ``sha256``, or the same
        title once copy markers like "Copy of" or " (1)" are stripped
        (``title``), each copy pointed at its original. ``basis`` picks either
        or both (the default). At most 5000 documents per call.

        A report unless ``propose=True``, which files a ``duplicate_of``
        proposal per pair through ``propose_statement``; a pair that already
        has one, either way round and in any status, is skipped. ``method`` is
        ``rule:<name>`` / ``extractor:<name>`` for an agent granted it.

        Returns ``{"pairs": [...], "counts": {...}, "truncated": bool}``; each
        pair names ``copy_id`` / ``original_id`` (document ids), their root
        chunk ids and titles, ``basis``, ``confidence`` and, when proposed,
        ``statement_id`` (or ``skipped``). A refused call raises
        :class:`SubstrateToolRefusedError`."""
        body: dict[str, Any] = {"op": "find_duplicates", "propose": propose}
        if scope is not None:
            body["scope"] = scope
        if document_ids is not None:
            body["document_ids"] = list(document_ids)
        if under_path is not None:
            body["under_path"] = under_path
        if under_paths is not None:
            body["under_paths"] = list(under_paths)
        if basis is not None:
            body["basis"] = list(basis)
        if method is not None:
            body["method"] = method
        return await self.document(body)

    async def credential_def(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the CredentialDef tool — the RFC AR secure credential store
        (RFC CN gRPC/Python parity). Op-discriminated: ``create`` / ``get`` /
        ``list`` / ``delete``. ``get`` / ``list`` return METADATA only, never a
        secret value. ``scope`` selects the bucket — ``user`` (your own subject's
        per-user tokens, e.g. a personal Telegram bot token) or ``tenant``
        (shared, operator authority); ``scope_id`` is resolved server-side from
        the authenticated principal, never the wire. RFC CN: an isolated
        ``substrate:user`` token may only manage ``scope="user"`` — requesting
        ``tenant``/``agent`` raises :class:`SubstrateToolRefusedError`. An
        operator outside a run may name ``scope_id`` with ``scope`` ``user`` or
        ``agent`` on ``create`` / ``list`` / ``delete`` to place a credential for
        that user or agent (RFC ID part B; ``allowed_urls`` required, ``tenant``
        for an admin naming another tenant); the metadata then carries
        ``placed_by``. An agent-scope secret takes ``lend_to`` on ``create``
        (RFC IK): the child agents (names or ``/``-globs) it is lent to in a
        run with no person behind it, bounded by the agent's ``spawn:`` list;
        ``get`` / ``list`` return it, and ``set_lend_to`` (``scope="agent"``,
        ``name``, ``lend_to``, an operator's ``scope_id``) changes it without
        the value, with the authority that writes the credential. Mirror of
        :meth:`document`."""
        return await self._dispatch_substrate("CredentialDef", input)

    # OAuth credentials: a credential with usage "oauth" holds a connection to
    # an OAuth-protected server (a remote MCP server, say). Its owner connects
    # it once in a browser (the OAuth device grant, or for a client registered
    # by hand the authorization code flow, RFC IM), and
    # loomcycle refreshes the access token itself wherever config names it as
    # "$oauth:<name>". No answer carries an access token, a refresh token or
    # the device code. These are made outside a run: scope "user" is the
    # caller's own, "tenant" needs substrate:tenant. Typed twins of
    # credential_def; read one with op "get", delete one with op "delete".

    async def create_oauth_credential(
        self,
        *,
        scope: str,
        name: str,
        resource: str,
        issuer: Optional[str] = None,
        scopes: Optional[Sequence[str]] = None,
        token_endpoint_auth: Optional[str] = None,
        allowed_urls: Optional[Sequence[str]] = None,
        registration: Optional[str] = None,
        client_id: Optional[str] = None,
        client_secret: Optional[str] = None,
        flow: Optional[str] = None,
        authorize_params: Optional[Mapping[str, str]] = None,
    ) -> Mapping[str, Any]:
        """Create an OAuth credential for the protected ``resource`` (the
        server's https URL; the authorization server is discovered from it).
        ``issuer`` picks one when the resource lists several; ``scopes`` are
        the scopes to ask for; ``token_endpoint_auth`` is ``"none"`` (the
        default), ``"client_secret_basic"`` or ``"client_secret_post"``.
        ``allowed_urls`` defaults to ``[resource]``. It starts as
        ``pending_connect``: connect it with :meth:`oauth_connect_start`.
        Create-only; to change it, delete and create it again.

        ``registration`` is ``"dynamic"`` (the default: the runtime registers
        itself) or ``"static"`` (RFC IM: a client the owner registered by
        hand, e.g. in the Google Cloud console), which takes ``client_id``,
        ``client_secret`` unless ``token_endpoint_auth`` is ``"none"``, and
        needs ``issuer``. ``client_secret`` is write-only: sealed at create
        and never returned by any call. ``flow`` fixes the connect flow,
        ``"code"`` or ``"device"`` (default: code for a static client, device
        for a dynamic one). ``authorize_params`` adds ``access_type``,
        ``prompt``, ``include_granted_scopes``, ``login_hint`` or ``hd`` to
        the code flow's authorization URL (for Google:
        ``{"access_type": "offline", "prompt": "consent"}``).

        Returns the credential's metadata, with an ``oauth`` block
        (``resource``, ``registration``, ``state``, and for a static client
        ``client_id`` and ``redirect_uri``, the URI to register with the
        authorization server). A refusal raises
        :class:`SubstrateToolRefusedError`."""
        oauth: dict[str, Any] = {"resource": resource}
        if issuer is not None:
            oauth["issuer"] = issuer
        if scopes is not None:
            oauth["scopes"] = list(scopes)
        client: dict[str, Any] = {}
        if registration is not None:
            client["registration"] = registration
        if token_endpoint_auth is not None:
            client["token_endpoint_auth"] = token_endpoint_auth
        if client_id is not None:
            client["client_id"] = client_id
        if client_secret is not None:
            client["client_secret"] = client_secret
        if flow is not None:
            client["flow"] = flow
        if client:
            oauth["client"] = client
        if authorize_params is not None:
            oauth["authorize_params"] = dict(authorize_params)
        body: dict[str, Any] = {
            "op": "create",
            "usage": "oauth",
            "scope": scope,
            "name": name,
            "oauth": oauth,
        }
        if allowed_urls is not None:
            body["allowed_urls"] = list(allowed_urls)
        return await self.credential_def(body)

    async def oauth_connect_start(
        self, *, scope: str, name: str, flow: Optional[str] = None
    ) -> Mapping[str, Any]:
        """Start connecting an OAuth credential. ``flow`` (``"code"`` or
        ``"device"``) asks for one; it must agree with a flow the credential's
        config fixes, and is the credential's default when omitted.

        The device grant returns ``{name, scope, status: "pending_connect",
        flow: "device", user_code, verification_uri,
        verification_uri_complete?, expires_in, interval, next}``. Show the
        person ``verification_uri`` and ``user_code``; once they approve, the
        server finishes the connect on its own. Poll
        :meth:`oauth_connect_status` every ``interval`` seconds until
        ``oauth["state"]`` is ``"connected"`` or ``expires_in`` passes.

        The code flow (RFC IM) returns ``{name, scope, status, flow: "code",
        authorization_url, expires_in, redirect_uri, next}``: open
        ``authorization_url`` in a browser signed in to the loomcycle Web UI
        as the caller (only that person's session completes it), approve,
        confirm on loomcycle's page, then poll the status. A second start
        supersedes the first, and on a connected credential drops the current
        grant until the new one is approved."""
        body: dict[str, Any] = {"op": "oauth_connect_start", "scope": scope, "name": name}
        if flow is not None:
            body["flow"] = flow
        return await self.credential_def(body)

    async def oauth_connect_status(self, *, scope: str, name: str) -> Mapping[str, Any]:
        """An OAuth credential's metadata with its ``oauth`` block: ``state``
        (``pending_connect`` / ``connected`` / ``needs_reauth`` /
        ``revoked``), ``connected_as``, ``access_expires_at`` and
        ``last_error`` when set. A check also finishes a connect the server
        lost track of across a restart."""
        return await self.credential_def({"op": "oauth_connect_status", "scope": scope, "name": name})

    async def oauth_disconnect(self, *, scope: str, name: str) -> Mapping[str, Any]:
        """Disconnect an OAuth credential: revoke the grant at the server
        (best effort) and clear it here. Returns its metadata with
        ``oauth["state"] == "revoked"``; the credential and its client
        registration stay for the next :meth:`oauth_connect_start`."""
        return await self.credential_def({"op": "oauth_disconnect", "scope": scope, "name": name})

    async def crypto(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the Crypto tool outside a run — cryptography with keys the
        runtime holds, so the caller never sees key material. Op-discriminated:
        ``encrypt`` / ``decrypt`` / ``rewrap`` / ``mac`` / ``verify_mac`` /
        ``sign`` / ``verify`` / ``public_key`` / ``totp`` / ``hash`` /
        ``random``. A value encrypted here decrypts in your tenant's runs, and
        the reverse. ``rewrap`` with ``to_key`` moves a ciphertext to another
        key, such as a post-quantum ``mlkem768-x25519`` one.

        Keys: your tenant's keys and your own user keys, resolved server-side
        from the authenticated principal, never the wire. An agent's keys are
        not reachable, and there are no run credentials outside a run.
        ``tenant`` (top-level, admin only) names another tenant whose keys to
        use; you then get that tenant's keys and no user keys. A non-admin
        naming a tenant other than its own raises
        :class:`SubstrateToolRefusedError`.

        A failed ``decrypt`` or ``verify`` is deliberately opaque: it does not
        say whether the key, the ciphertext or the associated data was wrong.
        Tool refusals (a bad op, an unknown key, a failed decrypt) raise
        :class:`SubstrateToolRefusedError`. Each call takes one from the
        token's run rate; when it is spent the server answers gRPC
        ``RESOURCE_EXHAUSTED`` and this raises :class:`BackpressureError` with
        ``reason == "rate_limited"`` and ``retryable`` True. The RPC requires
        ``substrate:tenant``. Mirror of :meth:`credential_def`."""
        return await self._dispatch_substrate("Crypto", input)

    async def history(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the History tool — browse/search/annotate PAST CHATS, where a
        chat is a session (RFC BE). Op-discriminated: list / get / search /
        rename / annotate / pin / archive / recap / resume. The owner is
        resolved server-side from the authenticated principal, NEVER the wire —
        you pass a ``scope`` selector (self/user/tenant/global), not an owner id.
        Tenant-confined: ``scope="tenant"`` keys on your tenant; the
        cross-tenant ``scope="global"`` is admin-only (a tenant caller
        requesting it is refused). Mirror of :meth:`document`."""
        return await self._dispatch_substrate("History", input)

    async def evaluation(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the Evaluation tool outside a run — record scores against
        runs and read them back. Op-discriminated: ``submit`` / ``get`` /
        ``list_for_run`` / ``list_for_def`` / ``aggregate``. The typed helpers
        below (:meth:`submit_evaluation` and friends) build the same input.

        What a token may do: ``substrate:tenant`` every op, inside its own
        tenant; admin every op, in every tenant; any other token (an isolated
        ``substrate:user``, a tenant member) ``submit_self`` only, which a call
        from outside a run cannot use — it is not the run's agent — so each op
        raises :class:`SubstrateToolRefusedError`. A token without
        ``runs:read`` is refused by the RPC gate. Another tenant's evaluation
        or run reads exactly like one that does not exist. Mirror of
        :meth:`history`."""
        return await self._dispatch_substrate("Evaluation", input)

    async def submit_evaluation(
        self,
        run_id: str,
        score: float,
        *,
        dimensions: Optional[Mapping[str, float]] = None,
        judgement: Any = None,
        rationale: Optional[str] = None,
    ) -> Mapping[str, Any]:
        """Record a score against a run (``evaluation`` op ``submit``). Scores
        are additive: a second submit records another evaluation. Returns the
        stored row's ``eval_id``, ``run_id``, ``def_id``, ``emitter_role``,
        ``score`` and ``created_at``."""
        body: dict[str, Any] = {"op": "submit", "run_id": run_id, "score": score}
        if dimensions is not None:
            body["dimensions"] = dict(dimensions)
        if judgement is not None:
            body["judgement"] = judgement
        if rationale is not None:
            body["rationale"] = rationale
        return await self.evaluation(body)

    async def get_evaluation(self, eval_id: str) -> Mapping[str, Any]:
        """One evaluation by id (``evaluation`` op ``get``)."""
        return await self.evaluation({"op": "get", "eval_id": eval_id})

    async def list_evaluations_for_run(
        self, run_id: str, *, limit: Optional[int] = None
    ) -> Mapping[str, Any]:
        """Every evaluation of one run (``evaluation`` op ``list_for_run``):
        ``{run_id, evaluations}``."""
        body: dict[str, Any] = {"op": "list_for_run", "run_id": run_id}
        if limit is not None:
            body["limit"] = limit
        return await self.evaluation(body)

    async def list_evaluations_for_def(
        self, def_id: str, *, limit: Optional[int] = None
    ) -> Mapping[str, Any]:
        """Every evaluation of one definition version, in your tenant
        (``evaluation`` op ``list_for_def``): ``{def_id, evaluations}``."""
        body: dict[str, Any] = {"op": "list_for_def", "def_id": def_id}
        if limit is not None:
            body["limit"] = limit
        return await self.evaluation(body)

    async def aggregate_evaluations(
        self, def_id: str, *, include_lineage: bool = False
    ) -> Mapping[str, Any]:
        """A definition's scores rolled up (``evaluation`` op ``aggregate``):
        ``{def_id, count, score, dimensions, by_emitter_role,
        lineage_included}``. ``include_lineage`` adds the ancestors'
        evaluations along ``parent_def_id``."""
        body: dict[str, Any] = {"op": "aggregate", "def_id": def_id}
        if include_lineage:
            body["include_lineage"] = True
        return await self.evaluation(body)

    async def memory(self, input: Mapping[str, Any]) -> Mapping[str, Any]:
        """Invoke the Memory tool — persistent key/value + vector memory scoped
        to an agent, an end-user, or the tenant (RFC CD Part D). Op-discriminated:
        key/value ``get`` / ``set`` / ``delete`` / ``list`` / ``incr`` /
        ``merge`` / ``append_dedupe`` / ``bounded_list`` / ``search`` (semantic) /
        ``restore`` (the key's one previous value, after a set or delete),
        plus the memory-layer ``add`` / ``recall``. Scope (agent/user/tenant) +
        tenant are resolved server-side from the authenticated principal, never
        the wire — a ``scope="user"`` op keys on your own subject. ``search`` /
        ``recall`` need the vector stack; without an embedder they refuse
        (``vector_unsupported``). Mirror of :meth:`document`.

        This is the gRPC/Python twin of the memory surface the TypeScript client
        reaches over HTTP.

        ``search`` / ``recall`` also take a ``when`` predicate that narrows by WHEN
        the remembered thing was SAID — its ``observed_at`` — rather than when it was
        stored, and ``set`` takes ``observed_at`` to date a row so ``when`` can find
        it. ``input`` is passed to the tool verbatim, so both are available here with
        no adapter-side schema.

        Give a GENEROUS window. A remark about an event is normally made after it, so
        an unwidened one-day window misses the row you want most of the time;
        ``slack`` (default ``"3d"``) widens both bounds. ``missing`` decides what
        happens to rows nobody dated — ``"prefer"`` (the default when a window is
        given) drops nothing and merely promotes in-window rows, while ``"require"``
        is a real filter, and a tight ``"require"`` window is how a scope that holds
        the answer comes back empty. The reply carries ``time_filter``: read it
        before concluding a scope knows nothing, because ``in_window: 0`` with a
        large ``untimed`` means an undated corpus, not an absent answer.

        ``search`` / ``recall`` can also be aimed at part of the scope's documents
        with ``under_paths``, ``exclude_under_paths``, ``document_ids`` and
        ``exclude_document_ids`` (lists). They narrow document chunks only — facts
        and notes in the same search are untouched — and are applied before
        ranking. They need a search that can return documents (no ``sources``, or
        ``sources`` including ``"documents"``; ``recall`` must ask for documents
        explicitly) and are refused otherwise; on ``tenant`` scope they need both
        tenant grants. The reply then carries ``filter: {applied,
        matched_documents, matched_chunks, inverted}``.

        ``documents_scope`` (``"agent"`` / ``"user"`` / ``"tenant"``) also searches
        the DOCUMENTS of a second scope in the same call — your own notes in
        ``user`` with the shared reference documents in ``tenant``, say — ranked
        with this scope's results into one list under one ``top_k``. Each hit then
        carries ``scope``, and the document filters aim at that scope's documents
        (the ``filter`` block names it). It needs what the Document tool needs to
        search that scope's documents, plus that scope in ``memory_scopes``;
        otherwise the whole call is refused. Equal to ``scope`` it just adds
        ``"documents"`` to ``sources``.

        Example::

            await client.memory({"op": "set", "scope": "user", "key": "tone", "value": "concise"})
            got = await client.memory({"op": "get", "scope": "user", "key": "tone"})

            # this user's notes and the tenant's reference documents, one ranked list
            both = await client.memory({
                "op": "search", "scope": "user", "documents_scope": "tenant",
                "query": "supplier audit frequency", "sources": ["notes"],
            })

            # narrow by when it was said, not when it was stored
            hits = await client.memory({
                "op": "recall", "scope": "user", "query": "which city",
                "when": {"from": "2023-10-01T00:00:00Z", "to": "2023-10-04T00:00:00Z"},
            })
        """
        return await self._dispatch_substrate("Memory", input)


    async def restore_memory(self, *, scope: str, key: str) -> Mapping[str, Any]:
        """Swap a key's one previous value back in (``memory`` op ``restore``,
        RFC HW): the value its last set or delete replaced becomes the entry
        again, and the value it replaces becomes the previous one. Off-run, the
        scope's owner, the tenant's operator and the admin may restore.

        Returns ``{restored, key, expires_at}``: like ``set``, no value (read it
        with :meth:`get_previous_memory` before, or ``get`` after)."""
        return await self.memory({"op": "restore", "scope": scope, "key": key})

    async def get_previous_memory(self, *, scope: str, key: str) -> Mapping[str, Any]:
        """Read a key's one previous value without restoring it (``memory`` op
        ``get`` with ``previous``). ``value`` is None when there is none.

        Returns ``{value, expires_at, replaced_at?, deleted?}``."""
        return await self.memory({"op": "get", "scope": scope, "key": key, "previous": True})
    async def _dispatch_substrate(
        self, tool: str, input: Mapping[str, Any]
    ) -> Mapping[str, Any]:
        """Shared body of the substrate-def methods. Serialises
        ``input`` as JSON, dispatches the matching gRPC RPC (the stub
        method name equals ``tool``, and every substrate RPC shares the
        SubstrateRequest→SubstrateResponse shape), decodes the response.
        Tool-level refusals (is_error=True) raise
        :class:`SubstrateToolRefusedError`; transport-level errors map
        via _raise_from_grpc as usual."""
        input_json = json.dumps(input).encode("utf-8")
        req = pb.SubstrateRequest(input_json=input_json)
        try:
            rpc = getattr(self._stub, tool)
            resp = await rpc(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        output_text = (resp.output_json or b"").decode("utf-8")
        if resp.is_error:
            raise SubstrateToolRefusedError(
                output_text,
                tool=tool,
                error_info=(
                    error_info_from_pb(resp.error_info)
                    if resp.HasField("error_info")
                    else None
                ),
            )
        if not output_text:
            return {}
        parsed = json.loads(output_text)
        if not isinstance(parsed, dict):
            raise LoomcycleError(
                f"{tool}: unexpected non-dict response: {output_text[:200]}"
            )
        return parsed

    # ---- v0.8.0 run mutation + resolver (gRPC parity) ----

    async def spawn_run_batch(
        self,
        spawns: Iterable[Mapping[str, Any]],
        *,
        mode: str = "join",
        timeout_ms: int = 0,
    ) -> Mapping[str, Any]:
        """Spawn up to 32 fresh runs server-side-concurrent in ONE call
        (RFC Y; mirror of the HTTP ``POST /v1/runs:batch`` + the
        ``spawn_runs`` MCP tool). ``spawns`` is an iterable of run dicts
        whose keys mirror :meth:`run_streaming`'s kwargs (``agent``,
        ``segments``, ``tools``, ``allowed_hosts``, ``user_id``,
        ``tenant_id``, ``user_tier``, ``user_bearer``, ``sampling``,
        ``compaction``, …). ``mode="join"`` (default) blocks until every
        child settles; ``timeout_ms`` optionally caps the join (a child
        still running is cancelled + reported in-envelope).
        ``mode="detach"`` returns once every child has started or queued:
        each reports ``status`` ``"running"`` (or ``"queued"`` while it
        waits for a run slot, starting by itself when one frees) with its
        ``run_id`` and goes on after the call (read it with
        :meth:`get_run`); a child that could not start is reported in its
        slot. ``timeout_ms``
        is refused with ``"detach"``, which does not wait.

        Returns ``{"spawned": int, "results": [<spawn result>, …]}``
        index-aligned with ``spawns``; a per-child failure rides in that
        child's result (``status`` + ``error``), never raising."""
        req = pb.BatchSpawnRequest(
            spawns=[_run_request_from_dict(s) for s in spawns],
            mode=mode,
            timeout_ms=timeout_ms,
        )
        try:
            resp = await self._stub.SpawnRunBatch(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "spawned": resp.spawned,
            "results": [_spawn_result_to_dict(r) for r in resp.results],
        }

    async def directory_users(self) -> Mapping[str, Any]:
        """List the subjects with activity in your tenant (RFC-free: a
        "user" here is DERIVED from run activity, not a stored record —
        so there is no create or update, and removing a subject's
        footprint is :meth:`erasure_execute`).

        Returns ``{tenant, users: [{subject, running_count,
        total_count, last_started_at}]}``. The tenant comes from your
        credentials; there is no wire field for it."""
        req = pb.DirectoryUsersRequest()
        try:
            resp = await self._stub.DirectoryUsers(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "tenant": resp.tenant,
            "users": [_directory_user(u) for u in resp.users],
        }

    async def directory_inspect(self, subject: str) -> Mapping[str, Any]:
        """Aggregate one *subject*'s activity, chats, memory, documents,
        token budget and usage in a single call.

        Returns ``{tenant, subject, activity, chats, memory, documents,
        budget, usage, errors, notes, git_author}``.

        Two absences are meaningful and must not be read as zero:
        ``documents`` is ``None`` when SQL Memory is not configured, so
        that plane was NOT examined; and a non-empty ``errors`` means a
        plane could not be read, making every count a LOWER BOUND.

        ``git_author`` is ``{name, email, source}`` — who a commit made for
        this person names as its author, ``source`` ``verified`` or
        ``fallback`` — under ``git.author.mode: user``, else ``None``."""
        req = pb.DirectoryInspectRequest(subject=subject)
        try:
            resp = await self._stub.DirectoryInspect(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        out: dict[str, Any] = {
            "tenant": resp.tenant,
            "subject": resp.subject,
            "activity": _directory_user(resp.activity),
            "chats": resp.chats,
            "memory": dict(resp.memory),
            "usage": {"calls": resp.usage.calls, "cost": resp.usage.cost},
            "errors": list(resp.errors),
            "notes": list(resp.notes),
        }
        # HasField, not truthiness: an explicit 0 documents is different from the
        # field being unset (plane not examined).
        out["documents"] = resp.documents if resp.HasField("documents") else None
        if resp.HasField("budget"):
            b = resp.budget
            out["budget"] = {
                "soft_limit": b.soft_limit if b.HasField("soft_limit") else None,
                "hard_limit": b.hard_limit if b.HasField("hard_limit") else None,
            }
        else:
            out["budget"] = None
        if resp.HasField("git_author"):
            g = resp.git_author
            out["git_author"] = {"name": g.name, "email": g.email, "source": g.source}
        else:
            out["git_author"] = None
        return out

    async def directory_tenants(self) -> Mapping[str, Any]:
        """Enumerate tenants with derived counts. **Requires an
        operator-admin token** — the list of tenants is itself
        cross-tenant information, so a scoped token is refused rather
        than handed a filtered list (which would still confirm its own
        tenant's existence).

        Derived from runs, so a tenant that has never started a run does
        not appear: an empty list means no ACTIVITY, not no tenants."""
        req = pb.DirectoryTenantsRequest()
        try:
            resp = await self._stub.DirectoryTenants(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "tenants": [
                {"tenant": t.tenant, "users": t.users, "runs": t.runs}
                for t in resp.tenants
            ],
            "notes": list(resp.notes),
        }

    async def list_user_app_sign_ins(self, subject: str) -> Mapping[str, Any]:
        """The apps *subject* is signed in to through loomcycle's OAuth
        authorization server: ``{subject, app_sign_ins: [{family_id,
        client_id, client_name, gate, created_at, last_used_at,
        expires_at}]}``, never a token. For a tenant operator, about a user
        of its own tenant; an unknown subject raises the not-found error."""
        req = pb.ListUserAppSignInsRequest(subject=subject)
        try:
            resp = await self._stub.ListUserAppSignIns(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return _app_sign_ins(resp)

    async def end_user_app_sign_in(self, subject: str, family_id: str) -> None:
        """End one of *subject*'s app sign-ins: the app's refresh token and
        every access token issued through it stop working. A family that is
        not a live sign-in of that user raises the not-found error."""
        req = pb.EndUserAppSignInRequest(subject=subject, family_id=family_id)
        try:
            await self._stub.EndUserAppSignIn(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)

    async def list_my_app_sign_ins(self) -> Mapping[str, Any]:
        """The apps the caller itself is signed in to, in the shape
        :meth:`list_user_app_sign_ins` returns. Any signed-in principal."""
        try:
            resp = await self._stub.ListMyAppSignIns(pb.ListMyAppSignInsRequest(), metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return _app_sign_ins(resp)

    async def end_my_app_sign_in(self, family_id: str) -> None:
        """Sign the caller out of one app. A family that is not the caller's
        own live sign-in raises the not-found error."""
        req = pb.EndMyAppSignInRequest(family_id=family_id)
        try:
            await self._stub.EndMyAppSignIn(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)

    async def erasure_report(self, subject: str) -> Mapping[str, Any]:
        """Report what this deployment holds about one *subject*, in three
        tiers separated by what they guarantee (RFC BL P5). Read-only.

        Returns ``{tenant, subject, tier1_covered, tier2_uncovered,
        tier3_residue, access, bound_subjects, bound_subjects_withheld,
        notes, errors}``. ``access`` names what an
        erasure would remove from the subject's authority:
        ``{groups, lists, tokens: [{def_id, name}]}``. ``bound_subjects``
        lists the tenant ontology subjects bound to this principal
        (``[{document_id, natural_key, path}]``), which an erasure unbinds
        and keeps; ``bound_subjects_withheld`` counts the ones your
        access-control rules hide from reading. A key's PRESENCE in a tier's
        ``counts`` means the plane was examined; its value is the row
        count. Absence means NOT examined — a different statement from
        zero.

        ``tier3_residue`` is what a subject-keyed delete cannot reach:
        facts *about* the subject in scopes they do not own. ``rows: 0``
        with ``sessions_examined: 0`` means UNDETERMINABLE, not none.

        The tenant comes from your credentials; there is no wire field
        for it, because a subject id is only unique within one tenant."""
        req = pb.ErasureReportRequest(subject=subject)
        try:
            resp = await self._stub.ErasureReport(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "tenant": resp.tenant,
            "subject": resp.subject,
            "tier1_covered": _erasure_tier(resp.tier1_covered),
            "tier2_uncovered": _erasure_tier(resp.tier2_uncovered),
            "tier3_residue": _erasure_residue(resp.tier3_residue),
            "access": _erasure_access(resp.access),
            "bound_subjects": _erasure_bound_subjects(resp.bound_subjects),
            "bound_subjects_withheld": resp.bound_subjects_withheld,
            "notes": list(resp.notes),
            "errors": list(resp.errors),
        }

    async def erasure_execute(
        self, subject: str, *, dry_run: bool = True, confirm: str = ""
    ) -> Mapping[str, Any]:
        """Erase tiers 1 and 2 for a *subject*, reporting what could not
        be reached (RFC BL P5).

        DEFAULTS TO A DRY RUN. ``dry_run`` defaults to ``True``; a live
        run additionally requires ``confirm`` to equal ``subject``.
        Omitting either deletes nothing — a mismatch raises
        :class:`InvalidArgumentError`.

        IMPORTANT: tier-3 residue is traceable only through the
        subject's chats, which a live run deletes — so a report
        afterwards shows ``rows: 0`` while those facts remain. **The
        returned mapping is the only durable record of what was not
        reached; persist it.**

        The subject's member bearer tokens are revoked and named under
        ``access.tokens`` (def id and name, never the bearer), with the
        groups and lists removed in ``access.groups`` / ``access.lists``.

        The usage/cost ledger is retained by design (accounting
        records) and is reported under ``retained``.

        Ontology subjects bound to the principal are unbound, never
        deleted, and listed in ``bound_subjects`` (the ones you may not
        read only counted in ``bound_subjects_withheld``); an ``erased``
        event is announced for each, and ``not_announced`` says why it
        was not."""
        req = pb.ErasureExecuteRequest(subject=subject, dry_run=dry_run, confirm=confirm)
        try:
            resp = await self._stub.ErasureExecute(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "tenant": resp.tenant,
            "subject": resp.subject,
            "dry_run": resp.dry_run,
            "deleted": dict(resp.deleted),
            "retained": dict(resp.retained),
            "residue": _erasure_residue(resp.residue),
            "access": _erasure_access(resp.access),
            "bound_subjects": _erasure_bound_subjects(resp.bound_subjects),
            "bound_subjects_withheld": resp.bound_subjects_withheld,
            "not_announced": resp.not_announced,
            "errors": list(resp.errors),
            "notes": list(resp.notes),
        }

    async def merge_subjects(
        self, duplicate: str, survivor: str, *, tenant: str = ""
    ) -> Mapping[str, Any]:
        """Fold one subject of the tenant ontology (*duplicate*) into
        another (*survivor*), each named by its document id or natural key
        (``person:ada-lovelace``). Mirrors
        ``POST /v1/_ontology/subjects/merge``.

        In one transaction the duplicate's facts move under the survivor,
        every statement about the duplicate is copied onto the survivor
        (the original expired as merged, never deleted), and the
        duplicate stays as a retired document recording where it went
        (``fields.merged_into``, status ``merged``). A ``merged`` event
        then goes to the tenant's memory/subjects channel, unless the
        caller's access-control rules hide part of the tenant's
        documents — ``not_announced`` then says why.

        A user the duplicate is bound to is bound to the survivor
        instead; a survivor bound to a different user refuses the merge
        (``principal_conflict``).

        For an admin or a tenant operator only; *tenant* is honored only
        for an admin token. A refusal raises the error class its gRPC code
        maps to, with the merge code (``same_subject``, ``not_a_subject``,
        ``subject_not_in_scope``, ``already_merged``, ``principal_conflict``,
        ``forbidden``) on its ``.reason``."""
        req = pb.MergeSubjectsRequest(duplicate=duplicate, survivor=survivor, tenant=tenant)
        try:
            resp = await self._stub.MergeSubjects(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)

        def ref(r: Any) -> Mapping[str, Any]:
            return {
                "document_id": r.document_id,
                "root_chunk_id": r.root_chunk_id,
                "natural_key": r.natural_key,
            }

        return {
            "tenant": resp.tenant,
            "duplicate": ref(resp.duplicate),
            "survivor": ref(resp.survivor),
            "facts_moved": resp.facts_moved,
            "statements_repointed": resp.statements_repointed,
            "statements_retired": resp.statements_retired,
            "statements_left": resp.statements_left,
            "not_announced": resp.not_announced,
        }

    async def bind_subject_principal(
        self, subject: str, principal: str, *, tenant: str = ""
    ) -> Mapping[str, Any]:
        """Bind a subject of the tenant ontology to the user it stands for,
        or clear the binding with ``principal=""``. *subject* is the
        subject's document id, root chunk id or natural key; *principal* a
        user's subject id, registered in the tenant (any status). Mirrors
        ``POST /v1/_ontology/subjects/principal``.

        Erasing that user then finds the subject: the erasure reports it,
        clears the binding and announces ``erased``; the subject itself is
        never deleted. One user per subject (clear before rebinding) and
        one subject per user.

        Returns ``{tenant, document_id, root_chunk_id, natural_key, path,
        principal, previous, changed}``. For an admin or a tenant operator
        only; *tenant* is honored only for an admin token. A refusal raises
        the error class its gRPC code maps to, with the code
        (``subject_not_found``, ``not_a_subject``, ``binding_conflict``,
        ``principal_not_found``, ``forbidden``, ``invalid_request``,
        ``unavailable``) on its ``.reason``."""
        req = pb.BindSubjectPrincipalRequest(subject=subject, principal=principal, tenant=tenant)
        try:
            resp = await self._stub.BindSubjectPrincipal(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "tenant": resp.tenant,
            "document_id": resp.document_id,
            "root_chunk_id": resp.root_chunk_id,
            "natural_key": resp.natural_key,
            "path": resp.path,
            "principal": resp.principal,
            "previous": resp.previous,
            "changed": resp.changed,
        }

    async def plan_ontology(
        self, changes: Sequence[Mapping[str, Any]], *, tenant: str = "", run_questions: bool = False
    ) -> Mapping[str, Any]:
        """Say what changes to the tenant ontology's entries would do before
        any is made; writes nothing. Mirrors ``POST /v1/_ontology/plan``.

        *changes* is 1 to 50 mappings ``{op, entry, name?, parent?, body?}``:
        ``retire``, ``rename`` (needs ``name``), ``move`` (needs ``parent``),
        ``edit`` (needs ``body``) or ``delete``, each ``entry`` a chunk id of
        the ontology; or ``{"op": "proposal", "id": <chunk id>}``, an open
        proposal, planned as the direct changes accepting it makes (an add
        proposal as op ``add``, risk ``none``), together with the rest;
        ``{"op": "unretire", "entry"}``; ``{"op": "add", "seq", "entry"}``
        (an entry of release *seq* added back); ``{"op": "merge", "entry",
        "into"}``, merging the class *entry* into the class *into* (both chunk
        ids; its ``job`` has ``kind`` ``class_merge``); or ``{"op": "release",
        "seq"}``, the request's only change, which plans rolling the ontology
        back to release *seq* (apply it with :meth:`rollback_ontology`); or
        ``{"op": "move_scheme", "entry", "parent"?}``, the request's only
        change, which plans moving the scheme *entry*'s concepts into a scheme
        document (*parent* an empty one, omitted a new one) or back inline
        (apply it with :meth:`move_ontology_scheme`).

        Returns ``{tenant, fingerprint, content_version, changes, issues,
        new_issues, scopes_counted, scopes_skipped, complete}``
        (``content_version`` names what the ontology in force declares now; it
        moves only when an in-force entry does); each change is ``{op,
        entry, risk, counts, subtree, notes, proposal, job}`` with ``entry``
        ``{chunk_id, name, section, kind}``, ``proposal`` the proposal's chunk
        id ("" for a direct change), ``job`` the block of the ontology job
        the change would start — the class-rename job for a rename of a
        class something rests on, the concept re-tag job for a concept
        rename or move or a scheme rename that moves a tag (``{kind, steps,
        runnable, blocked, collisions, collisions_total,
        collisions_other_scopes, scopes_not_counted, running, notes,
        tag_moves}``, ``kind`` ``class_rename`` or ``concept_retag``,
        ``tag_moves`` ``[{from, to}]`` for a re-tag, ``running`` the
        unfinished job as :meth:`get_ontology_job` shapes it or ``None``)
        and ``None`` for every other change, ``release`` the release a rollback plans toward
        (0 for any other change), and each count ``{n, effect,
        tenant_scope, other_scopes, by_status, sample}`` — the same shape as
        the HTTP route's JSON, with absent strings, lists and maps empty.

        With *run_questions* the plan also runs the competency questions (the
        ontology's Questions section) against the tenant scope as it stands,
        the planned retires and deletes counted against their sources, and
        the result adds ``questions`` ``{ran, pass, fail, unresolved,
        not_run, complete, top_documents, backend, unavailable, issues, note,
        questions}``, each question ``{chunk_id, question, groups, result,
        sources, out_of_force, would_fail}``; *changes* may then be empty, a
        plan of the ontology as it stands. Nothing is stored.

        For an admin or a tenant operator only; *tenant* is honored only for
        an admin token. A refusal raises the error class its gRPC code maps
        to, with the code (``invalid_body``, ``invalid_request``,
        ``entry_not_found``, ``forbidden``, ``unavailable``) on its
        ``.reason``."""
        req = pb.PlanOntologyRequest(
            tenant=tenant,
            run_questions=run_questions,
            changes=[
                pb.OntologyChange(
                    op=c.get("op", ""),
                    entry=c.get("entry", ""),
                    name=c.get("name", ""),
                    parent=c.get("parent", ""),
                    body=c.get("body", ""),
                    id=c.get("id", ""),
                    seq=int(c.get("seq", 0)),
                    into=c.get("into", ""),
                )
                for c in changes
            ],
        )
        try:
            resp = await self._stub.PlanOntology(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)

        def entry(e: Any) -> Mapping[str, Any]:
            return {"chunk_id": e.chunk_id, "name": e.name, "section": e.section, "kind": e.kind}

        def count(n: Any) -> Mapping[str, Any]:
            return {
                "n": n.n,
                "effect": n.effect,
                "tenant_scope": n.tenant_scope,
                "other_scopes": n.other_scopes,
                "by_status": dict(n.by_status),
                "sample": list(n.sample),
            }

        out: dict[str, Any] = {
            "tenant": resp.tenant,
            "fingerprint": resp.fingerprint,
            "content_version": resp.content_version,
            "changes": [
                {
                    "op": c.op,
                    "entry": entry(c.entry),
                    "risk": c.risk,
                    "counts": {k: count(v) for k, v in c.counts.items()},
                    "subtree": [entry(s) for s in c.subtree],
                    "notes": list(c.notes),
                    "proposal": c.proposal,
                    "job": _rename_job_plan(c.job) if c.HasField("job") else None,
                    "release": c.release,
                }
                for c in resp.changes
            ],
            "issues": list(resp.issues),
            "new_issues": list(resp.new_issues),
            "scopes_counted": resp.scopes_counted,
            "scopes_skipped": resp.scopes_skipped,
            "complete": resp.complete,
        }
        if resp.HasField("questions"):
            out["questions"] = _ontology_questions_run(resp.questions)
        return out

    async def accept_ontology_change(
        self,
        chunk_id: str,
        *,
        plan_fingerprint: str = "",
        tenant: str = "",
        run_questions: bool = False,
        margins: Optional[Mapping[str, float]] = None,
    ) -> Mapping[str, Any]:
        """Accept an open change or retire proposal of the tenant ontology:
        the change it carries is applied to the entry it names through the
        ontology's own guards. Pass *plan_fingerprint*, the fingerprint of a
        plan of ``{"op": "proposal", "id": chunk_id}`` (:meth:`plan_ontology`),
        when that plan classes the change ``destroys`` or ``stales``. Mirrors
        ``POST /v1/_ontology/proposals`` (action ``accept``) over the
        ``AcceptOntologyChange`` RPC. A scheme proposal (a whole scheme, a
        concept carrying structured directives, an import) is accepted with
        its concepts and answers ``scheme_accepted`` ``{scheme, concepts, job,
        section_created, warnings}`` in place of ``change_accepted``; a
        proposal of another kind (an add, a subject) is refused
        ``not_a_change_proposal``.

        Returns ``{tenant, change_accepted}``, ``change_accepted``
        ``{proposal, target, target_name, kind, op, applied, risk, counts,
        complete, superseded, warnings, job}``: ``applied`` what was written
        to the entry (retire, rename, move, edit), ``superseded`` the other
        open proposals of the same entry and op, now rejected, ``job`` the
        class_merge job a retire with merge_into started (as
        :meth:`get_ontology_job` shapes a job) or ``None``.

        With *run_questions* the competency questions run immediately
        before the accept writes and again once it applied, and the result
        adds ``questions_run``, shaped as :meth:`rollback_ontology`'s. A
        refused accept answers no run; nothing is stored.

        For an admin or a tenant operator only. A refusal raises with the
        code on ``.reason``: ``not_a_proposal``, ``not_pending``,
        ``not_a_change_proposal``, ``plan_required`` / ``plan_stale`` (the
        error's ``.fingerprint`` is the ontology's current one),
        ``partially_applied`` (``.applied`` lists the writes made),
        ``invalid_proposal``, ``entry_locked``, ``rename_job_pending``,
        ``target_changed``, ``invalid_request``, ``forbidden``,
        ``unavailable``.

        A generated scheme drawn from a draft starts a placements job (RFC HU
        P6), whose id ``scheme_accepted["job"]`` carries; *margins* sets its
        threshold per level, keyed by the level (``{"2": 0.05}``; a negative
        margin turns a level off), node_stats assign's defaults when omitted."""
        req = pb.AcceptOntologyChangeRequest(
            tenant=tenant,
            chunk_id=chunk_id,
            plan_fingerprint=plan_fingerprint,
            run_questions=run_questions,
            margins=dict(margins or {}),
        )
        try:
            resp = await self._stub.AcceptOntologyChange(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            info = _error_info(e)
            try:
                _raise_from_grpc(e)
            except LoomcycleError as le:
                # What HTTP's 409 body carries beside the code rides the
                # ErrorInfo's metadata (internal/api/grpc/ontology_accept.go).
                meta = info[1] if info is not None else {}
                le.fingerprint = meta.get("fingerprint", "")  # type: ignore[attr-defined]
                le.applied = json.loads(meta["applied"]) if meta.get("applied") else []  # type: ignore[attr-defined]
                raise
        out: dict[str, Any] = {"tenant": resp.tenant}
        if resp.HasField("change_accepted"):
            c = resp.change_accepted
            out["change_accepted"] = {
                "proposal": c.proposal,
                "target": c.target,
                "target_name": c.target_name,
                "kind": c.kind,
                "op": c.op,
                "applied": list(c.applied),
                "risk": c.risk,
                "counts": dict(c.counts),
                "complete": c.complete,
                "superseded": list(c.superseded),
                "warnings": list(c.warnings),
                "job": _ontology_job(c.job) if c.HasField("job") else None,
            }
        if resp.HasField("scheme_accepted"):
            sa = resp.scheme_accepted
            out["scheme_accepted"] = {
                "scheme": sa.scheme,
                "concepts": sa.concepts,
                "section_created": sa.section_created,
                "warnings": list(sa.warnings),
                "job": sa.job,
            }
        if resp.HasField("questions_run"):
            out["questions_run"] = _ontology_questions_compare(resp.questions_run)
        return out

    async def rollback_ontology(
        self, seq: int, plan_fingerprint: str, *, tenant: str = "", run_questions: bool = False
    ) -> Mapping[str, Any]:
        """Roll the tenant ontology back to release *seq*: apply the plan of
        ``{"op": "release", "seq": seq}`` (:meth:`plan_ontology`), which the
        server computes again and refuses unless *plan_fingerprint* is still
        its fingerprint. The writes go through the ontology's own guards; a
        write by anyone else stops the rollback. Never automatic. Mirrors
        ``POST /v1/_ontology/rollback`` over the ``ApplyOntologyRollback``
        RPC.

        Returns ``{tenant, rollback}``, ``rollback`` ``{release,
        release_content_version, content_version, matches, risk, applied,
        rename_jobs, rollback_release, notes, warnings}``: ``applied`` the
        writes made (``{op, entry, name, new_id}``), ``rename_jobs`` the
        class-rename jobs its renames started (as :meth:`get_ontology_job`
        shapes a job), ``matches`` whether the ontology in force now
        declares the release's content version.

        With *run_questions* the competency questions run immediately
        before the rollback writes and again once it applied, and the
        result adds ``questions_run`` ``{before, after, stopped_passing,
        unavailable, note}``: ``before`` and ``after`` each a run as the
        plan's ``questions`` block shapes it (``after`` ``None`` when the
        run after the write failed, ``unavailable`` saying why),
        ``stopped_passing`` the questions that passed before and not after
        (``{chunk_id, question, result}``). A refused rollback answers no
        run; nothing is stored.

        For an admin or a tenant operator only. A refusal raises with the
        code on ``.reason``: ``plan_required`` / ``plan_stale`` (the error's
        ``.fingerprint`` is the ontology's current one), ``partially_applied``
        (``.applied`` lists the writes made), ``rename_job_pending``,
        ``entry_locked``, ``invalid_request``, ``entry_not_found``,
        ``forbidden``, ``unavailable``."""
        req = pb.ApplyOntologyRollbackRequest(
            tenant=tenant, seq=seq, plan_fingerprint=plan_fingerprint, run_questions=run_questions
        )
        try:
            resp = await self._stub.ApplyOntologyRollback(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            info = _error_info(e)
            try:
                _raise_from_grpc(e)
            except LoomcycleError as le:
                # What HTTP's 409 body carries beside the code rides the
                # ErrorInfo's metadata (internal/api/grpc/ontology_rollback.go).
                meta = info[1] if info is not None else {}
                le.fingerprint = meta.get("fingerprint", "")  # type: ignore[attr-defined]
                le.applied = json.loads(meta["applied"]) if meta.get("applied") else []  # type: ignore[attr-defined]
                raise
        r = resp.rollback
        out: dict[str, Any] = {
            "tenant": resp.tenant,
            "rollback": {
                "release": r.release,
                "release_content_version": r.release_content_version,
                "content_version": r.content_version,
                "matches": r.matches,
                "risk": r.risk,
                "applied": [
                    {"op": a.op, "entry": a.entry, "name": a.name, "new_id": a.new_id} for a in r.applied
                ],
                "rename_jobs": [_ontology_job(j) for j in r.rename_jobs],
                "rollback_release": r.rollback_release,
                "notes": list(r.notes),
                "warnings": list(r.warnings),
            },
        }
        if resp.HasField("questions_run"):
            out["questions_run"] = _ontology_questions_compare(resp.questions_run)
        return out

    async def move_ontology_scheme(
        self,
        scheme: str,
        to: str,
        *,
        plan_fingerprint: str = "",
        document_id: str = "",
        tenant: str = "",
    ) -> Mapping[str, Any]:
        """Move a scheme's concepts into a scheme document (*to* ``"document"``)
        or back into the ontology document (*to* ``"inline"``), in place: every
        concept keeps its chunk id. *scheme* is the scheme entry's chunk id or
        its name; *document_id*, for ``"document"`` only, an existing empty
        tenant document (omitted, the move creates one). The server plans
        ``{"op": "move_scheme", "entry", "parent"?}`` again
        (:meth:`plan_ontology`) and refuses unless *plan_fingerprint* is still
        that plan's. Never automatic. Mirrors ``POST
        /v1/_ontology/schemes/move`` over the ``MoveOntologyScheme`` RPC.

        Returns ``{tenant, move}``, ``move`` ``{scheme, to, from_document,
        to_document, document_created, concepts, chunks,
        content_version_before, content_version, release, notes, warnings}``:
        ``scheme`` ``{chunk_id, name, section, kind}``, ``concepts`` the
        scheme's concepts in force, ``chunks`` every chunk moved, ``release``
        the release taken of the ontology the move left (0: none).

        For an admin or a tenant operator only; *tenant* is honored only for
        an admin token, and the fingerprint must come from a plan of that
        tenant. A refusal raises with the code on ``.reason`` and wrote
        nothing: ``plan_required`` / ``plan_stale`` (the error's
        ``.fingerprint`` is the ontology's current one and ``.plan`` the
        current plan, as the HTTP route's JSON — send the fingerprint back to
        retry), ``scheme_move_refused`` (the message says why),
        ``invalid_request``, ``entry_not_found``, ``forbidden``,
        ``unavailable``."""
        req = pb.MoveOntologySchemeRequest(
            tenant=tenant, scheme=scheme, to=to, document_id=document_id, plan_fingerprint=plan_fingerprint
        )
        try:
            resp = await self._stub.MoveOntologyScheme(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            info = _error_info(e)
            try:
                _raise_from_grpc(e)
            except LoomcycleError as le:
                # What HTTP's 409 body carries beside the code rides the
                # ErrorInfo's metadata (internal/api/grpc/ontology_scheme_move.go).
                meta = info[1] if info is not None else {}
                le.fingerprint = meta.get("fingerprint", "")  # type: ignore[attr-defined]
                le.plan = json.loads(meta["plan"]) if meta.get("plan") else None  # type: ignore[attr-defined]
                raise
        m = resp.move
        s = m.scheme
        return {
            "tenant": resp.tenant,
            "move": {
                "scheme": {"chunk_id": s.chunk_id, "name": s.name, "section": s.section, "kind": s.kind},
                "to": m.to,
                "from_document": m.from_document,
                "to_document": m.to_document,
                "document_created": m.document_created,
                "concepts": m.concepts,
                "chunks": m.chunks,
                "content_version_before": m.content_version_before,
                "content_version": m.content_version,
                "release": m.release,
                "notes": list(m.notes),
                "warnings": list(m.warnings),
            },
        }

    async def create_ontology_scheme_document(
        self,
        scheme: str,
        *,
        title: str = "",
        path: str = "",
        plan_fingerprint: str = "",
        tenant: str = "",
    ) -> Mapping[str, Any]:
        """Give an empty scheme of the tenant ontology a scheme document: create
        an empty tenant document and write ``@document <id>`` into the scheme's
        entry, through the ontology's own guards (the plan gate, ``@locked``,
        the peer-binding refusal). *scheme* is the name of an in-force scheme
        with no concepts and no chunk under its entry (move one that has them
        with :meth:`move_ontology_scheme`). *title* defaults to ``"<scheme>
        concepts"``, *path* to the ontology document's Path name plus
        ``"-schemes/<scheme>"``. *plan_fingerprint* is a plan's fingerprint,
        for a scheme something rests on. Mirrors ``POST
        /v1/_ontology/schemes/document`` over the
        ``CreateOntologySchemeDocument`` RPC.

        Returns ``{tenant, scheme, document_id, path, content_version}``,
        ``content_version`` the ontology's after the reference was written.

        For an admin or a tenant operator only; *tenant* is honored only for
        an admin token. A refusal raises with the code on ``.reason`` and left
        no document: ``scheme_not_found``; ``scheme_retired``,
        ``scheme_has_document``, ``scheme_not_empty``, ``entry_locked``,
        ``entry_write_refused``; ``plan_required`` / ``plan_stale`` (the
        error's ``.fingerprint`` is the ontology's current one, to send back);
        ``invalid_body``, ``document_refused`` (the title or path was
        refused), ``forbidden``, ``ontology_unavailable``,
        ``ontology_write_failed``."""
        req = pb.CreateOntologySchemeDocumentRequest(
            tenant=tenant, scheme=scheme, title=title, path=path, plan_fingerprint=plan_fingerprint
        )
        try:
            resp = await self._stub.CreateOntologySchemeDocument(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            info = _error_info(e)
            try:
                _raise_from_grpc(e)
            except LoomcycleError as le:
                # What HTTP's 409 body carries beside the code rides the ErrorInfo's
                # metadata (internal/api/grpc/ontology_scheme_document.go).
                meta = info[1] if info is not None else {}
                le.fingerprint = meta.get("fingerprint", "")  # type: ignore[attr-defined]
                raise
        return {
            "tenant": resp.tenant,
            "scheme": resp.scheme,
            "document_id": resp.document_id,
            "path": resp.path,
            "content_version": resp.content_version,
        }

    async def ontology_scheme_tree(
        self,
        scheme: str,
        *,
        node: str = "",
        after: str = "",
        limit: int = 0,
        include_proposed: bool = False,
        tenant: str = "",
    ) -> Mapping[str, Any]:
        """List one level of a scheme of the tenant ontology as a document
        tree. *node* is a concept's chunk id or tag, or ``"(unplaced)"`` for
        the documents of the classes the scheme arranges placed under none of
        its concepts; omitted, the scheme's top. A document is placed by a
        ``subject`` statement to a concept; *include_proposed* counts and lists
        proposed placements too. Only the documents the caller may read are
        listed or counted. Writes nothing. Mirrors ``GET
        /v1/_ontology/schemes/tree`` over the ``OntologySchemeTree`` RPC.

        Returns ``{tenant, scheme, node, children, documents, next_cursor}``:
        ``scheme`` ``{name, chunk_id, domain, origin, retired, members,
        unplaced}``; ``node`` (``None`` at the top) and each child ``{chunk_id,
        tag, name, members, direct_members, has_children, retired}``; each
        document ``{document_id, title, type, path, brief, placement, also}``,
        ``placement`` ``{status, method, confidence}`` (``None`` on the
        unplaced node; ``confidence`` ``None`` when the statement has none).
        ``next_cursor`` (``""`` on the last page) pages the documents only,
        passed back as *after*; *limit* is 1..500, 0 the default (100).

        Open to members as to operators; *tenant* is honored only for an admin
        token. A refusal raises with the code on ``.reason``:
        ``invalid_scheme``, ``invalid_limit``, ``forbidden``,
        ``scheme_not_found``, ``node_not_found``, ``ontology_unavailable``,
        ``ontology_read_failed``."""
        req = pb.OntologySchemeTreeRequest(
            tenant=tenant, scheme=scheme, node=node, after=after, limit=limit, include_proposed=include_proposed
        )
        try:
            resp = await self._stub.OntologySchemeTree(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)

        def tree_node(n: Any) -> dict:
            return {
                "chunk_id": n.chunk_id,
                "tag": n.tag,
                "name": n.name,
                "members": n.members,
                "direct_members": n.direct_members,
                "has_children": n.has_children,
                "retired": n.retired,
            }

        def tree_document(d: Any) -> dict:
            placement = None
            if d.HasField("placement"):
                p = d.placement
                placement = {
                    "status": p.status,
                    "method": p.method,
                    "confidence": p.confidence if p.HasField("confidence") else None,
                }
            return {
                "document_id": d.document_id,
                "title": d.title,
                "type": d.type,
                "path": d.path,
                "brief": d.brief,
                "placement": placement,
                "also": list(d.also),
            }

        sc = resp.scheme
        return {
            "tenant": resp.tenant,
            "scheme": {
                "name": sc.name,
                "chunk_id": sc.chunk_id,
                "domain": sc.domain,
                "origin": sc.origin,
                "retired": sc.retired,
                "members": sc.members,
                "unplaced": sc.unplaced,
            },
            "node": tree_node(resp.node) if resp.HasField("node") else None,
            "children": [tree_node(c) for c in resp.children],
            "documents": [tree_document(d) for d in resp.documents],
            "next_cursor": resp.next_cursor,
        }

    async def ontology_placements(
        self,
        scheme: str,
        changes: Sequence[Mapping[str, str]],
        *,
        dry_run: bool = False,
        tenant: str = "",
    ) -> Mapping[str, Any]:
        """Add, remove and move documents' placements under the concepts of
        one scheme of the tenant ontology, in bulk. *changes* is 1 to 500
        ``{"document_id", "add"?, "remove"?}``, each concept a chunk id or a
        tag; both ``add`` and ``remove`` is a move. A placement is a
        ``subject`` statement from the document's root to the concept: an add
        asserts one (method manual) or accepts the document's proposed one; a
        remove expires a live one (reason ``removed``) or rejects a proposed
        one. Each change is made or refused on its own; *dry_run* answers the
        same outcomes and writes nothing. Mirrors ``POST
        /v1/_ontology/placements`` over the ``OntologyPlacements`` RPC.

        Returns ``{tenant, scheme, dry_run, results, counts}``: each result
        ``{index, document_id, add, remove, outcome, reason, detail,
        add_outcome, remove_outcome, statement_id}`` (``""`` where absent),
        ``outcome`` one of ``added``, ``accepted``, ``proposed``, ``moved``,
        ``removed``, ``rejected``, ``exists``, ``absent``, ``refused`` (with
        ``reason`` ``invalid``, ``not_found``, ``forbidden``,
        ``not_projected``, ``retired``, ``run_plane``,
        ``statement_rejected`` or ``write_refused``); ``counts`` by outcome.
        Never a title.

        For an admin or a tenant operator only; *tenant* is honored only for
        an admin token. A refused call raises with the code on ``.reason``:
        ``invalid_request``, ``forbidden``, ``scheme_not_found``,
        ``ontology_unavailable``, ``ontology_write_failed``."""
        req = pb.OntologyPlacementsRequest(
            tenant=tenant,
            scheme=scheme,
            dry_run=dry_run,
            changes=[
                pb.OntologyPlacementChange(
                    document_id=c.get("document_id", ""), add=c.get("add", ""), remove=c.get("remove", "")
                )
                for c in changes
            ],
        )
        try:
            resp = await self._stub.OntologyPlacements(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "tenant": resp.tenant,
            "scheme": resp.scheme,
            "dry_run": resp.dry_run,
            "results": [
                {
                    "index": r.index,
                    "document_id": r.document_id,
                    "add": r.add,
                    "remove": r.remove,
                    "outcome": r.outcome,
                    "reason": r.reason,
                    "detail": r.detail,
                    "add_outcome": r.add_outcome,
                    "remove_outcome": r.remove_outcome,
                    "statement_id": r.statement_id,
                }
                for r in resp.results
            ],
            "counts": dict(resp.counts),
        }

    async def list_ontology_releases(self, *, tenant: str = "") -> Mapping[str, Any]:
        """List the tenant ontology's releases — the copies taken when it
        was confirmed and on each applied or rolled-back change, the newest
        50 kept — newest first. Writes nothing. Mirrors
        ``GET /v1/_ontology/releases`` over the ``ListOntologyReleases`` RPC.

        Returns ``{tenant, releases}``, each release ``{seq,
        content_version, fingerprint, reason, actor, created_at, entries,
        redacted}`` (``redacted`` True once a subject erasure changed the
        release; its content_version stays as recorded) (``reason`` is ``confirm``, ``apply``, ``rollback`` or ``catch_up``;
        ``actor`` "" when none was known; ``created_at`` in unix
        nanoseconds).

        There is no RPC to read one release with its Markdown export: that
        is ``GET /v1/_ontology/releases/{seq}`` on HTTP only.

        For an admin or a tenant operator only; *tenant* is honored only for
        an admin token. A refusal raises the error class its gRPC code maps
        to, with the code (``forbidden``, ``unavailable``) on its
        ``.reason``."""
        req = pb.ListOntologyReleasesRequest(tenant=tenant)
        try:
            resp = await self._stub.ListOntologyReleases(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "tenant": resp.tenant,
            "releases": [
                {
                    "seq": r.seq,
                    "content_version": r.content_version,
                    "fingerprint": r.fingerprint,
                    "reason": r.reason,
                    "actor": r.actor,
                    "created_at": r.created_at,
                    "entries": r.entries,
                    "redacted": r.redacted,
                }
                for r in resp.releases
            ],
        }

    async def diff_ontology_releases(
        self, from_seq: int, to_seq: int = 0, *, tenant: str = ""
    ) -> Mapping[str, Any]:
        """Compare two releases of the tenant ontology, or a release with
        the ontology in force, entry by entry. Writes nothing. Mirrors
        ``GET /v1/_ontology/releases/diff`` over the ``DiffOntologyReleases``
        RPC.

        *from_seq* is a release's sequence number; *to_seq* another's, or 0
        (the default) for the ontology as it stands now (HTTP's
        ``to=current``).

        Returns ``{tenant, from, to, changes, issues}``: each side ``{seq,
        current, content_version, redacted}``; each change ``{chunk_id, kind,
        change, changed, before, after}`` with ``change`` ``added``,
        ``removed``, ``changed`` or ``erased`` (a subject erasure redacted
        the entry; no before or after), ``changed`` listing ``renamed``, ``moved``, ``kind``,
        ``status``, ``meaning``, ``directives``, and ``before`` / ``after``
        ``{name, parent, parent_name, status, meaning, directives}`` or
        ``None`` (absent for an added entry, resp. a removed one).
        ``directives`` is the decoded JSON, as HTTP returns it. A rename is
        one changed entry, never an add and a remove.

        For an admin or a tenant operator only; *tenant* is honored only for
        an admin token. A refusal raises the error class its gRPC code maps
        to, with the code (``invalid_request``, ``forbidden``,
        ``release_not_found``, ``unavailable``) on its ``.reason``."""
        # "from" is a Python keyword, so the field is set through kwargs.
        req = pb.DiffOntologyReleasesRequest(tenant=tenant, to=to_seq, **{"from": from_seq})
        try:
            resp = await self._stub.DiffOntologyReleases(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)

        def side(s: Any) -> Mapping[str, Any]:
            return {
                "seq": s.seq,
                "current": s.current,
                "content_version": s.content_version,
                "redacted": s.redacted,
            }

        def state(d: Any, name: str) -> Mapping[str, Any] | None:
            if not d.HasField(name):
                return None
            e = getattr(d, name)
            return {
                "name": e.name,
                "parent": e.parent,
                "parent_name": e.parent_name,
                "status": e.status,
                "meaning": e.meaning,
                "directives": json.loads(e.directives_json) if e.directives_json else None,
            }

        return {
            "tenant": resp.tenant,
            "from": side(getattr(resp, "from")),
            "to": side(resp.to),
            "changes": [
                {
                    "chunk_id": d.chunk_id,
                    "kind": d.kind,
                    "change": d.change,
                    "changed": list(d.changed),
                    "before": state(d, "before"),
                    "after": state(d, "after"),
                }
                for d in resp.changes
            ],
            "issues": list(resp.issues),
        }

    async def get_ontology_job(self, *, tenant: str = "") -> Mapping[str, Any]:
        """Read the tenant's ontology job — the class rename or concept
        re-tag carrying a change through the stored rows of the tenant scope
        and every user and agent scope: the unfinished one, else the one
        updated last. Writes nothing. Mirrors ``GET /v1/_ontology/job`` over
        the ``GetOntologyJob`` RPC.

        Returns ``{tenant, job}``; ``job`` is ``None`` when the tenant never
        had one, else ``{id, kind, entry, from, to, to_tags, state, step,
        done, error, remaining, scope, scopes_done, scopes_total, created_at,
        updated_at, alias}`` (``kind`` ``class_rename``, ``concept_retag`` or
        ``class_merge``; ``alias`` ``written`` or ``not_written`` for a finished
        ``class_merge``, else "";
        ``state`` ``pending``, ``running``, ``blocked``, ``done`` or
        ``abandoned``; ``done`` the rows rewritten per step; ``remaining``
        the rows still under an old name in the scope it is at; the times
        in unix nanoseconds) — HTTP's JSON shape, absent strings and lists
        empty.

        For an admin or a tenant operator only; *tenant* is honored only for
        an admin token. A refusal raises the error class its gRPC code maps
        to, with the code (``forbidden``, ``unavailable``) on its
        ``.reason``."""
        req = pb.GetOntologyJobRequest(tenant=tenant)
        try:
            resp = await self._stub.GetOntologyJob(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "tenant": resp.tenant,
            "job": _ontology_job(resp.job) if resp.HasField("job") else None,
        }

    async def resume_ontology_job(self, *, id: str, tenant: str = "") -> Mapping[str, Any]:
        """Give the tenant's unfinished ontology job one slice of work
        (about 20 seconds) under the ontology rename lease, from the scope
        and step it is at, as the next class rename or concept move would; a
        job whose change never reached the ontology is marked ``abandoned``.
        Mirrors ``POST /v1/_ontology/job/resume`` over the
        ``ResumeOntologyJob`` RPC.

        *id* (from :meth:`get_ontology_job`) is required: the resume is
        refused unless that job is still the unfinished one, so a resume aimed
        at a job that has since finished cannot carry on a newer one (an empty
        id is refused ``invalid_request``). Returns ``{tenant, job}`` as
        :meth:`get_ontology_job` does, the job as the slice left it; call
        again while it is unfinished.

        Operator only, as :meth:`get_ontology_job`. A refusal raises with the
        code (``job_not_found``, ``job_busy``, ``invalid_request``,
        ``forbidden``, ``unavailable``) on its ``.reason``."""
        req = pb.ResumeOntologyJobRequest(tenant=tenant, id=id)
        try:
            resp = await self._stub.ResumeOntologyJob(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "tenant": resp.tenant,
            "job": _ontology_job(resp.job) if resp.HasField("job") else None,
        }

    async def refit_lens_map(self, *, lens: str, tenant: str = "") -> Mapping[str, Any]:
        """Refit one lens's 3D map of the tenant's documents now and place
        the documents on it, rather than waiting for the projection sweeper
        (RFC HU P6). Mirrors ``POST /v1/_ontology/lenses/refit`` over the
        ``RefitLensMap`` RPC.

        *lens* is a lens of the ontology's Lenses section in force, or the
        built-in ``raw``. Returns ``{tenant, lens, status, note, model,
        version, lens_version, documents, placed, removed, more}``:
        ``status`` ``fitted`` (a new map version), ``raced`` (another pass
        saved that version first; nothing placed) or ``skipped`` (nothing
        fitted; ``note`` says why, e.g. the 3D map is off).

        Operator only. A refusal raises with the code (``lens_unavailable``
        — gRPC ``FAILED_PRECONDITION``: no lens of the name in force, or a
        subspace lens with no basis yet —, ``invalid_request`` (an empty
        *lens*), ``forbidden``, ``unavailable``) on its ``.reason``."""
        req = pb.RefitLensMapRequest(tenant=tenant, lens=lens)
        try:
            resp = await self._stub.RefitLensMap(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "tenant": resp.tenant,
            "lens": resp.lens,
            "status": resp.status,
            "note": resp.note,
            "model": resp.model,
            "version": resp.version,
            "lens_version": resp.lens_version,
            "documents": resp.documents,
            "placed": resp.placed,
            "removed": resp.removed,
            "more": resp.more,
        }

    async def list_review_queue(
        self,
        *,
        filter: Mapping[str, Any] | None = None,
        summarize: bool = False,
        limit: int = 0,
        after: str = "",
        order: str = "",
        scope: str = "",
        scope_id: str = "",
        tenant: str = "",
    ) -> Mapping[str, Any]:
        """The statement review queue: a scope's proposed relations (or
        another ``filter["status"]``), narrowed by *filter*, newest first;
        or, with *summarize*, their counts grouped by kind, method, the
        from-document's path prefix and judge verdict. Rows the caller may
        not read are left out. Mirrors ``GET /v1/_statements/review``.

        *filter* keys: ``status``, ``kind``, ``kinds``, ``method`` (an
        exact prefix such as ``rule:``), ``actor``, ``document_id``,
        ``under_path``, ``from_document_id``, ``to_document_id``,
        ``from_under_path``, ``to_under_path``, ``min_confidence``,
        ``created_before`` / ``created_after`` (unix nanoseconds, or a
        timezone-aware ``datetime``), ``has_judge_verdict``,
        ``judge_verdict``, the exact ``method_exact``, ``kind_exact``,
        ``from_path_prefix``, ``from_unfiled``, and ``review_route``
        (``judge``: the proposals the review policy left for the judge) /
        ``judge_audit`` (``pending`` / ``confirmed`` / ``overturned``: a
        judge's acceptances in that audit state, with ``status``). *scope* is ``tenant``
        (default) or ``user``; with ``user``, *scope_id* names whose user
        documents (an admin or a tenant operator may name another subject of
        its tenant, a member only itself). *tenant* is honored only for an
        admin token.

        Returns ``{tenant, scope, statements, truncated, next_cursor}``,
        each statement a mapping as ``list_statements`` renders it, plus
        ``summary`` and ``total`` with *summarize*; each summary group
        carries ``filter``, which selects exactly that group."""
        req = pb.ListReviewQueueRequest(
            tenant=tenant, scope=scope, scope_id=scope_id, filter=_review_filter_pb(filter),
            summarize=summarize, limit=limit, after=after, order=order,
        )
        try:
            resp = await self._stub.ListReviewQueue(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        out: dict[str, Any] = {
            "tenant": resp.tenant,
            "scope": resp.scope,
            "statements": [json.loads(s) for s in resp.statements_json],
            "truncated": resp.truncated,
            "next_cursor": resp.next_cursor,
        }
        if summarize:
            out["summary"] = [
                {
                    "kind": g.kind,
                    "method": g.method,
                    "from_path_prefix": g.from_path_prefix,
                    "judge_verdict": g.judge_verdict,
                    "count": g.count,
                    "filter": _review_filter_dict(g.filter),
                }
                for g in resp.summary
            ]
            out["total"] = resp.total
        return out

    async def rule_statements(
        self,
        action: str,
        *,
        ids: Sequence[str] | None = None,
        filter: Mapping[str, Any] | None = None,
        reason: str = "",
        dry_run: bool = True,
        expect_count: int | None = None,
        max: int = 0,
        scope: str = "",
        scope_id: str = "",
        tenant: str = "",
    ) -> Mapping[str, Any]:
        """Accept or reject proposed statements in bulk (*action* ``accept``
        or ``reject``), named by *ids* or by the queue's *filter* (an empty
        mapping is the whole queue), at most 1000 per call (*max*). Mirrors
        ``POST /v1/_statements/rule``.

        A DRY RUN unless ``dry_run=False``: it returns ``matched``, a
        ``sample`` of 20 and the kind/method ``breakdown``. To rule, call
        again with ``dry_run=False`` and *expect_count* set to the dry
        run's ``matched``; a queue that changed in between is refused
        (``queue_changed``) and nothing is ruled. *reason* is required to
        reject. Each statement is ruled as ``accept_statement`` /
        ``reject_statement`` would, with a result per statement in
        ``items``, and records ``ruled_by: bulk:<ruling_id>``.

        *action* ``demote`` takes live asserted statements back to
        proposed instead (the filter's ``status`` is ``asserted``), with
        the same dry run; *reason* is required and recorded on each. It
        leaves a statement a person wrote or an operator ruled on
        (``statement_manual``, ``statement_operator_ruled``), is an admin's
        or a tenant operator's alone, and is not reverted: accept its
        statements again.

        For an admin or a tenant operator (write on each from-document),
        or a member holding the access-control action ``review`` on the
        from-document's path; what the caller may not rule on is skipped
        and counted in ``skipped``. A refusal raises the error class its
        gRPC code maps to, with the code (``invalid_request``,
        ``forbidden``, ``queue_changed``, ``unavailable``) on its
        ``.reason``."""
        if (ids is None) == (filter is None):
            raise ValueError("rule_statements: pass ids or filter, not both and not neither")
        req = pb.RuleStatementsRequest(
            tenant=tenant, scope=scope, scope_id=scope_id, action=action, ids=list(ids or []),
            reason=reason, max=max,
        )
        if filter is not None:
            req.has_filter = True
            req.filter.CopyFrom(_review_filter_pb(filter))
        if not dry_run:
            req.dry_run = False
        if expect_count is not None:
            req.expect_count = expect_count
        try:
            resp = await self._stub.RuleStatements(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "tenant": resp.tenant,
            "scope": resp.scope,
            "action": resp.action,
            "dry_run": resp.dry_run,
            "ruling_id": resp.ruling_id,
            "matched": resp.matched,
            "selected": resp.selected,
            "skipped": resp.skipped,
            "to_rule": resp.to_rule,
            "ruled": resp.ruled,
            "failed": resp.failed,
            "sample": [json.loads(s) for s in resp.sample_json],
            "breakdown": [{"kind": b.kind, "method": b.method, "count": b.count} for b in resp.breakdown],
            "items": [_ruling_item(i) for i in resp.items],
        }

    async def revert_ruling(
        self, ruling_id: str, *, scope: str = "", scope_id: str = "", tenant: str = ""
    ) -> Mapping[str, Any]:
        """Undo a bulk ruling: each statement it ruled goes back to its
        status before, if nothing changed it since (no new evidence, no
        maintenance, no later ruling); a rejected one is no longer refused
        when proposed again. Changed ones are listed in ``items`` with
        error ``changed`` and left. Same authority as
        :meth:`rule_statements`. Mirrors ``POST /v1/_statements/revert``;
        an unknown ruling raises with ``.reason == "ruling_not_found"``.

        Returns ``{tenant, scope, ruling_id, action, reverted, changed,
        skipped, items, revert_id}``; ``revert_id`` is the revert's own
        record in :meth:`list_rulings`."""
        req = pb.RevertRulingRequest(tenant=tenant, scope=scope, scope_id=scope_id, ruling_id=ruling_id)
        try:
            resp = await self._stub.RevertRuling(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "tenant": resp.tenant,
            "scope": resp.scope,
            "ruling_id": resp.ruling_id,
            "action": resp.action,
            "reverted": resp.reverted,
            "changed": resp.changed,
            "skipped": resp.skipped,
            "items": [_ruling_item(i) for i in resp.items],
            "revert_id": resp.revert_id,
        }

    async def list_rulings(
        self,
        *,
        limit: int = 0,
        after: str = "",
        scope: str = "",
        scope_id: str = "",
        tenant: str = "",
    ) -> Mapping[str, Any]:
        """The scope's bulk rulings and their reverts, newest first (*limit*
        default 20, at most 100; *after* = the previous page's
        ``next_cursor``), so an undo can be found after the ruling's own
        answer is gone. An operator sees every ruling, a member only its
        own. Mirrors ``GET /v1/_statements/rulings``.

        Returns ``{tenant, scope, rulings, next_cursor}``; each ruling is
        ``{id, action, ruled_by, actor, reason, selector, matched, ruled,
        failed, skipped, created_at, reverted, reverted_at, reverted_by}``,
        its ``selector`` ``{filter, ids_count, max, reverts, policy, judge}`` — the
        filter (``None`` when it named ids), or how many ids, never the ids. A
        revert is a record of its own (action ``revert``, ``selector.reverts``
        the ruling it undid). A review policy's ruling carries ``policy``
        ``{version, source, run_id}`` and a judge run's (action ``judge``)
        ``judge`` ``{run_id, agent}`` (each ``None`` on any other)."""
        req = pb.ListRulingsRequest(tenant=tenant, scope=scope, scope_id=scope_id, limit=limit, after=after)
        try:
            resp = await self._stub.ListRulings(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "tenant": resp.tenant,
            "scope": resp.scope,
            "next_cursor": resp.next_cursor,
            "rulings": [
                {
                    "id": r.id,
                    "action": r.action,
                    "ruled_by": r.ruled_by,
                    "actor": r.actor,
                    "reason": r.reason,
                    "selector": {
                        "filter": _review_filter_dict(r.selector.filter) if r.selector.has_filter else None,
                        "ids_count": r.selector.ids_count,
                        "max": r.selector.max,
                        "reverts": r.selector.reverts,
                        "policy": (
                            {
                                "version": r.selector.policy.version,
                                "source": r.selector.policy.source,
                                "run_id": r.selector.policy.run_id,
                            }
                            if r.selector.HasField("policy")
                            else None
                        ),
                        "judge": (
                            {"run_id": r.selector.judge.run_id, "agent": r.selector.judge.agent}
                            if r.selector.HasField("judge")
                            else None
                        ),
                    },
                    "matched": r.matched,
                    "ruled": r.ruled,
                    "failed": r.failed,
                    "skipped": r.skipped,
                    "created_at": r.created_at,
                    "reverted": r.reverted,
                    "reverted_at": r.reverted_at,
                    "reverted_by": r.reverted_by,
                }
                for r in resp.rulings
            ],
        }

    async def apply_review_policy(
        self,
        *,
        filter: Mapping[str, Any] | None = None,
        dry_run: bool = True,
        expect_count: int | None = None,
        max: int = 0,
        scope: str = "",
        scope_id: str = "",
        tenant: str = "",
    ) -> Mapping[str, Any]:
        """Run the tenant's review policy (the ontology's Review section, or
        the policy ``@auto_assert`` implies) over the proposals already in
        the queue, narrowed by *filter* (the queue's keys; its ``status``,
        if any, must be ``proposed``; ``None`` is the whole queue). Mirrors
        ``POST /v1/_statements/apply_policy``.

        A DRY RUN unless ``dry_run=False``: it returns ``matched``, what the
        policy would ``accept``, ``reject``, route to the ``judge`` or leave
        for a person (``human``), the count per rule in ``rules`` and a
        ``sample``. To apply, call again with ``dry_run=False`` and
        *expect_count* set to the dry run's ``matched``: at most *max*
        (default and ceiling 1000) accepts and rejects are ruled as one
        ruling (``ruling_id``, undone by :meth:`revert_ruling`), each
        statement recording ``ruled_by: policy:<rule>@<ontology version>``;
        the rest are ``deferred``.

        For an admin or a tenant operator only: a member is refused
        (``.reason == "forbidden"``) even holding ``review``. Other refusals:
        ``invalid_request`` (no policy in force, or the Review section has
        issues), ``queue_changed``, ``unavailable``. *scope_id* names another
        subject's user scope with ``scope="user"``, as for
        :meth:`rule_statements`."""
        req = pb.ApplyReviewPolicyRequest(tenant=tenant, scope=scope, scope_id=scope_id, max=max)
        if filter is not None:
            req.filter.CopyFrom(_review_filter_pb(filter))
        if not dry_run:
            req.dry_run = False
        if expect_count is not None:
            req.expect_count = expect_count
        try:
            resp = await self._stub.ApplyReviewPolicy(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "tenant": resp.tenant,
            "scope": resp.scope,
            "dry_run": resp.dry_run,
            "source": resp.source,
            "version": resp.version,
            "ruling_id": resp.ruling_id,
            "matched": resp.matched,
            "skipped": resp.skipped,
            "accept": resp.accept,
            "reject": resp.reject,
            "judge": resp.judge,
            "human": resp.human,
            "to_rule": resp.to_rule,
            "deferred": resp.deferred,
            "ruled": resp.ruled,
            "failed": resp.failed,
            "marked": resp.marked,
            "rules": [{"rule": r.rule, "action": r.action, "text": r.text, "count": r.count} for r in resp.rules],
            "sample": [json.loads(s) for s in resp.sample_json],
            "items": [_ruling_item(i) for i in resp.items],
        }

    async def compact_run(self, run_id: str, *, reason: str = "") -> Mapping[str, Any]:
        """Summarize a parked run's context (mirror of the HTTP
        ``POST /v1/runs/{run_id}/compact`` + the ``compact_run`` MCP
        tool). ``reason`` is an optional audit note. Returns
        ``{run_id, compacted, before_tokens, after_tokens, applied}``
        where ``applied`` is ``"live"`` | ``"marker"`` | ``"noop"``.
        A run parked at a boundary that can't be compacted maps to a
        :class:`NotPausedError` (FailedPrecondition)."""
        req = pb.CompactRunRequest(run_id=run_id, reason=reason)
        try:
            resp = await self._stub.CompactRun(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "run_id": resp.run_id,
            "compacted": resp.compacted,
            "before_tokens": resp.before_tokens,
            "after_tokens": resp.after_tokens,
            "applied": resp.applied,
        }

    async def delete_run_tree(
        self, run_id: str = "", *, session_id: str = ""
    ) -> Mapping[str, Any]:
        """Permanently delete a run and every run it spawned, with what is
        stored about them: transcripts, their sessions when no other run is
        left in them, interrupts, evaluations of them, queued memory rows and
        indexed turns. The usage ledger (tokens, cost) is kept. Mirror of the
        HTTP ``DELETE /v1/runs/{run_id}/tree`` and
        ``DELETE /v1/sessions/{session_id}?cascade=children``.

        Pass exactly one of ``run_id`` (that run and its descendants) and
        ``session_id`` (every run of that session, each with its
        descendants).

        Returns ``{run_id, session_id, deleted_runs, counts, kept,
        not_reached}``. ``counts`` is rows removed per table; ``not_reached``
        lists where a copy may remain that this call cannot remove, each
        ``{name, reason}`` plus ``count`` when it is known.

        Needs the ``runs:delete`` scope (an admin and a tenant operator have
        it; any other token only if it was granted at mint): without it the
        call raises ``PermissionDenied``. A run that does not exist, was
        already deleted, or is not yours to read returns ``deleted_runs: 0``
        rather than raising, so repeating the call is safe. A tree holding a
        run that is still running, awaiting input or paused deletes nothing
        and raises ``FailedPrecondition``: cancel it first."""
        req = pb.DeleteRunTreeRequest(run_id=run_id, session_id=session_id)
        try:
            resp = await self._stub.DeleteRunTree(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        not_reached = []
        for nr in resp.not_reached:
            item: dict[str, Any] = {"name": nr.name, "reason": nr.reason}
            if nr.HasField("count"):
                item["count"] = nr.count
            if nr.count_is_floor:
                item["count_is_floor"] = True
            not_reached.append(item)
        return {
            "run_id": resp.run_id,
            "session_id": resp.session_id,
            "deleted_runs": resp.deleted_runs,
            "counts": dict(resp.counts),
            "kept": dict(resp.kept),
            "not_reached": not_reached,
        }

    async def create_configured_run(
        self,
        *,
        agent: str,
        segments: Iterable[PromptSegment],
        **run_options: Any,
    ) -> Mapping[str, Any]:
        """Create a run WITHOUT starting it (RFC DI configured runs). It is
        validated exactly as :meth:`run_streaming` would validate it, then
        stored: it takes no concurrency slot and no token budget until
        :meth:`start_configured_run`.

        ``run_options`` are :meth:`run_streaming`'s keyword options
        (``sampling``, ``tool_choice``, ``model``, ``max_iterations``, …).
        ``user_bearer`` / ``user_credentials`` / ``session_id`` are refused
        (INVALID_ARGUMENT): a configured run never stores a secret — pass them
        to the start. Returns ``{run_id, agent_id, session_id, status, draft}``,
        ``draft`` being the stored request as a dict."""
        req = _build_run_request(agent=agent, segments=segments, **run_options)
        try:
            resp = await self._stub.CreateConfiguredRun(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return _configured_run_to_dict(resp)

    async def update_configured_run(
        self, run_id: str, patch: Mapping[str, Any]
    ) -> Mapping[str, Any]:
        """Replace fields of a configured run's request. ``patch`` uses the
        wire's snake_case field names; a ``None`` value removes a field. The
        agent, the identity and secrets cannot be patched; a run that has
        started is FAILED_PRECONDITION."""
        req = pb.UpdateConfiguredRunRequest(run_id=run_id, patch=json.dumps(dict(patch)).encode())
        try:
            resp = await self._stub.UpdateConfiguredRun(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return _configured_run_to_dict(resp)

    def start_configured_run(
        self,
        run_id: str,
        *,
        user_bearer: str = "",
        user_credentials: Optional[Mapping[str, str]] = None,
        on_handle: Optional[Callable[["RunHandle"], None]] = None,
    ) -> AsyncIterator[AgentEvent]:
        """Start a configured run and stream it exactly as
        :meth:`run_streaming` streams a new one. Admission happens here: a
        refusal (RESOURCE_EXHAUSTED / UNAVAILABLE) raises before any event and
        leaves the run configured, to be started again later. The secrets the
        draft never stored are passed here."""
        req = pb.StartConfiguredRunRequest(run_id=run_id, user_bearer=user_bearer)
        if user_credentials:
            req.user_credentials.update(dict(user_credentials))
        return self._drive_stream(
            self._stub.StartConfiguredRun(req, metadata=self._auth_metadata()),
            on_handle=on_handle,
        )

    async def delete_configured_run(self, run_id: str) -> bool:
        """Discard a configured run and its session. A run that has started is
        FAILED_PRECONDITION — cancel it instead."""
        req = pb.DeleteConfiguredRunRequest(run_id=run_id)
        try:
            resp = await self._stub.DeleteConfiguredRun(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return resp.deleted

    async def replay_session(
        self, source_session_id: str, agent: str, *, compress: bool = False
    ) -> Mapping[str, Any]:
        """Replay a session's transcript into a NEW session bound to a
        (possibly different) target ``agent`` (mirror of the HTTP
        ``POST /v1/sessions/{id}/replay`` + the gRPC ``ReplaySession`` RPC,
        RFC BJ Phase 4). Provider-specific reasoning is stripped so the carried
        history is safe under a different-provider target; pass
        ``compress=True`` to collapse it to a summary + recent tail. Returns
        ``{new_session_id, seed_run_id, events_copied, compacted}``; continue
        the new session with the normal run path — the carried context replays
        automatically. A missing/cross-tenant source maps to
        :class:`NotFoundError`."""
        req = pb.ReplaySessionRequest(
            session_id=source_session_id, agent=agent, compress=compress
        )
        try:
            resp = await self._stub.ReplaySession(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "new_session_id": resp.new_session_id,
            "seed_run_id": resp.seed_run_id,
            "events_copied": resp.events_copied,
            "compacted": resp.compacted,
        }

    async def cancel_turn(self, run_id: str, *, reason: str = "") -> Mapping[str, Any]:
        """Stop the CURRENT turn of a live interactive run and park it at
        awaiting_input — session + transcript intact (RFC BH; mirror of
        ``POST /v1/runs/{run_id}/cancel``). This is NOT whole-run cancel
        (:meth:`cancel_agent`), which terminates the run. ``reason`` is an
        optional operator annotation. Returns ``{run_id, stopped, parked}``.
        A team walk's run has no turns, so this ends the walk and the runs it
        spawned (``stopped=True, parked=False``, recorded as cancelled).
        A run that isn't mid-turn / isn't interactive maps to
        :class:`NotPausedError` (FailedPrecondition); an unknown /
        cross-tenant run to :class:`AgentNotFoundError` (NotFound)."""
        req = pb.CancelTurnRequest(run_id=run_id, reason=reason)
        try:
            resp = await self._stub.CancelTurn(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {"run_id": resp.run_id, "stopped": resp.stopped, "parked": resp.parked}

    async def review_run(
        self, run_id: str, decision: str, *, feedback: str = "", round: int = 0
    ) -> Mapping[str, Any]:
        """Deliver a verdict on a run held for review (RFC DJ; mirror of
        ``POST /v1/runs/{run_id}/review``) — one started or retuned with
        ``review=True`` whose stream emitted ``awaiting_review``.

        ``decision="approve"`` completes it on the held answer.
        ``decision="reject"`` with ``feedback`` sends the feedback as its next
        user turn; it revises and is held again. ``"reject"`` without feedback
        ends the run with status ``"rejected"``. Returns
        ``{run_id, decision, delivered}``.

        ``round`` is the round of the answer you read (``held_review["round"]``
        on :meth:`get_run`). A run held at another round, because someone else
        sent the answer back meanwhile, refuses the verdict; 0 rules on whatever
        is held.

        A run that is live but not held, or held at another round, raises
        :class:`LoomcycleError` with ``code=FAILED_PRECONDITION``; an unknown, finished or cross-tenant run
        maps to :class:`AgentNotFoundError` (NotFound); another decision, or
        feedback with an approval, to :class:`InvalidArgumentError`."""
        req = pb.ReviewRunRequest(run_id=run_id, decision=decision, feedback=feedback, round=round)
        try:
            resp = await self._stub.ReviewRun(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {"run_id": resp.run_id, "decision": resp.decision, "delivered": resp.delivered}

    async def resolve_interrupt(
        self,
        run_id: str,
        interrupt_id: str,
        *,
        answer: str = "",
        resolved_by: str = "",
        disposition: str = "",
        action: str = "",
        count: int = 0,
        state: str = "",
    ) -> Mapping[str, Any]:
        """Resolve a pending interruption (RFC BH; mirror of
        ``POST /v1/runs/{run_id}/interrupts/{interrupt_id}/resolve``). With
        ``disposition`` "" / "answer" the ``answer`` is validated against the
        declared options; ``disposition="declined"`` (see :meth:`cancel_interrupt`)
        carries no answer and skips option validation so the waiting Question
        tool proceeds. ``resolved_by`` defaults server-side to "api" over gRPC.
        Returns ``{interrupt_id, status}`` (status "resolved" | "declined").

        A team walk's pause (an interrupt with ``walk_pause``) takes a typed
        answer in place of ``answer``: ``action`` is "continue", "release" with
        ``count``, "reroute" with ``state``, or "abort". One that is incomplete
        or not offered is refused and the walk stays paused.

        A bad kind / disposition / answer maps to :class:`LoomcycleError`
        (INVALID_ARGUMENT); an unknown / cross-tenant interrupt to
        :class:`AgentNotFoundError` (NotFound); an already-terminal or expired
        interrupt to :class:`NotPausedError` (FailedPrecondition)."""
        req = pb.ResolveInterruptRequest(
            run_id=run_id,
            interrupt_id=interrupt_id,
            answer=answer,
            resolved_by=resolved_by,
            disposition=disposition,
            action=action,
            count=count,
            state=state,
        )
        try:
            resp = await self._stub.ResolveInterrupt(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {"interrupt_id": resp.interrupt_id, "status": resp.status}

    async def cancel_interrupt(self, run_id: str, interrupt_id: str) -> Mapping[str, Any]:
        """Decline a pending interruption WITHOUT answering it (RFC BH) — the
        waiting Question tool returns a non-error "declined" result so the agent
        proceeds, and the run keeps going. Thin wrapper over
        :meth:`resolve_interrupt` with ``disposition="declined"``."""
        return await self.resolve_interrupt(run_id, interrupt_id, disposition="declined")

    async def run_input(
        self,
        run_id: str,
        text: str = "",
        *,
        content: Optional[Iterable[Mapping[str, Any]]] = None,
        model: str = "",
        provider: str = "",
        tier: str = "",
        effort: str = "",
        max_tokens: int = 0,
        max_iterations: int = 0,
        max_concurrent_children: int = 0,
        unbounded_iterations: Optional[bool] = None,
        retry_attempts: Optional[int] = None,
        memory_inject_max_tokens: Optional[int] = None,
        memory_index_max_bytes: Optional[int] = None,
        inject_tool_guide: Optional[bool] = None,
        interactive: Optional[bool] = None,
        # Only for a team walk's member: end a park that gets no message within
        # this many seconds; the member finishes on its last answer. 0 removes it.
        interactive_ttl_seconds: Optional[int] = None,
        # RFC IA: arm (True) or disarm (False) the wake of the parked run when
        # a notify child ends; applies from its next park. None keeps it.
        wake_on_child_end: Optional[bool] = None,
        interruption: Optional[Mapping[str, Any]] = None,
        review: Optional[bool] = None,
        tool_choice: Optional[Mapping[str, Any]] = None,
        output_format: Optional[Mapping[str, Any]] = None,
        routing: Optional[Mapping[str, Any]] = None,
        # RFC IS: this turn is the suggestion the run showed (resets the
        # unused-suggestion throttle), and/or no suggestion at the next park.
        suggestion_used: bool = False,
        skip_suggestion: bool = False,
    ) -> Mapping[str, Any]:
        """Push an operator steering message into a LIVE interactive run
        (RFC AI; mirror of ``POST /v1/runs/{run_id}/input``). The run must
        be in-flight — parked at end_turn awaiting input, or mid-turn (the
        message is drained at the next iteration boundary). A message that
        reaches a run before it finishes is answered: one sent while a
        non-interactive run writes its final answer makes the run take one
        more turn, and that answer is the run's result. Once the run has
        finished, a message is refused as not in flight (NotFound) rather
        than accepted and never read. Returns
        ``{run_id, delivered}``. An unknown / cross-tenant run_id maps to
        :class:`AgentNotFoundError` (NotFound); a run that is queued or
        still starting to a :class:`LoomcycleError` with
        ``reason == "run_queued"`` (``retryable``: nothing was delivered, send
        it again once the run has started); a full steer queue to
        :class:`BackpressureError` (ResourceExhausted). The injected source
        is server-stamped (``"api"``), never sent from here.

        The per-run overrides are applied BEFORE the text is delivered —
        retune and speak in one call. Use :meth:`retune_run` when you want
        to change a parked run's settings WITHOUT putting a message in its
        transcript. They select within what the agent's definition already
        allows and cannot widen it; one it forbids is refused here rather
        than stored and discovered on the next turn.

        ``content`` sends the turn as content blocks instead of ``text``
        (RFC HE): ``{"type": "trusted-text", "text": ...}`` for the person's
        words and ``{"type": "untrusted-block", "kind": ..., "text": ...}``
        for text from elsewhere (a file the person attached, as kind
        ``attached_file``), each untrusted-block fenced as one in a run's
        prompt is. Exclusive with ``text``; an image block is refused
        (InvalidArgument)."""
        req = pb.RunInputRequest(
            run_id=run_id,
            text=text,
            model=model,
            provider=provider,
            tier=tier,
            effort=effort,
            max_tokens=max_tokens,
            max_iterations=max_iterations,
            max_concurrent_children=max_concurrent_children,
            **_optional_overrides(
                unbounded_iterations=unbounded_iterations,
                retry_attempts=retry_attempts,
                memory_inject_max_tokens=memory_inject_max_tokens,
                memory_index_max_bytes=memory_index_max_bytes,
                inject_tool_guide=inject_tool_guide,
                interactive=interactive,
                interactive_ttl_seconds=interactive_ttl_seconds,
                review=review,
                wake_on_child_end=wake_on_child_end,
            ),
        )
        if interruption is not None:
            req.interruption.CopyFrom(_build_interruption(interruption))
        _set_retuned_shape(req, tool_choice, output_format, routing)
        req.suggestion_used = suggestion_used
        req.skip_suggestion = skip_suggestion
        if content is not None:
            req.content.extend(_segments_to_proto([{"role": "user", "content": list(content)}])[0].content)
        try:
            resp = await self._stub.RunInput(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {"run_id": resp.run_id, "delivered": resp.delivered}

    async def put_inbox_file(
        self,
        run_id: str,
        name: str,
        data: bytes,
        *,
        media_type: str = "",
        chunk_size: int = 1 << 20,
    ) -> Mapping[str, Any]:
        """Put a file into the inbox of a run you own (RFC HE F1; mirror of
        ``PUT /v1/runs/{run_id}/inbox/{name}``, over the client-streaming
        ``PutInboxFile`` RPC). The bytes go in ``chunk_size`` pieces, so a
        file larger than one gRPC message fits. The agent then reads it with
        the File tool by the returned ``ref``; its record says
        ``origin: "client"`` and who put it.

        Returns ``{ref, name, bytes, sha256, media_type}``: ``name`` is the
        sent name sanitised to a base name (``-2``, ``-3`` on a clash).

        Only the run's owner or an admin, and only while the run is live:
        another user's run is NotFound, an ended run FailedPrecondition
        (``run_not_live``), a run served by another server Unavailable
        (``run_elsewhere``). Over the client put cap or the inbox quota is
        ResourceExhausted (``client_put_max_bytes`` / ``inbox_full``) and
        nothing is kept. A token limited to certain agents needs the
        ``inbox_put`` surface (PermissionDenied otherwise)."""
        if chunk_size <= 0:
            raise ValueError("chunk_size must be positive")
        payload = bytes(data)

        def requests():
            yield pb.PutInboxFileRequest(
                run_id=run_id, name=name, media_type=media_type, data=payload[:chunk_size]
            )
            for off in range(chunk_size, len(payload), chunk_size):
                yield pb.PutInboxFileRequest(data=payload[off : off + chunk_size])

        try:
            resp = await self._stub.PutInboxFile(requests(), metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "ref": resp.ref,
            "name": resp.name,
            "bytes": resp.bytes,
            "sha256": resp.sha256,
            "media_type": resp.media_type,
        }

    async def download_run_inbox_file(
        self,
        run_id: str,
        path: str,
        *,
        offset: int = 0,
        length: int = 0,
    ) -> Mapping[str, Any]:
        """Download one file of a run's inbox (RFC HS P4; mirror of
        ``GET /v1/runs/{run_id}/inbox/{path}``, over the server-streaming
        ``DownloadRunInboxFile`` RPC). ``path`` is relative to the inbox
        (``documents/a.pdf``) or the File tool's reference
        (``volume:inbox:documents/a.pdf``).

        Returns ``{data, name, media_type, size, sha256, origin,
        modified_at, offset, length}``: ``data`` the bytes, the rest what the
        HTTP download's headers say (``media_type`` is never a type a
        browser runs; ``origin`` is ``"unknown"`` when no record vouches for
        the bytes; ``size`` and ``sha256`` are the whole file's).
        ``offset``/``length`` ask for a byte range (``length`` 0 = to the
        end), HTTP Range's counterpart.

        Any caller who may read the run; anyone else, and a missing file,
        is NotFound. Use :meth:`iter_run_inbox_file` to receive a large file
        piece by piece."""
        return await _collect_download(self.iter_run_inbox_file(run_id, path, offset=offset, length=length))

    def iter_run_inbox_file(
        self,
        run_id: str,
        path: str,
        *,
        offset: int = 0,
        length: int = 0,
    ) -> AsyncIterator[Mapping[str, Any]]:
        """:meth:`download_run_inbox_file` as it arrives: first one dict
        with the file's info (no ``data``), then ``{"data": bytes}`` for each
        piece in order. Consume with ``async for``."""
        req = pb.DownloadRunInboxFileRequest(
            run_id=run_id, path=_strip_volume_prefix("inbox", path), offset=offset, length=length
        )
        return self._drive_download(self._stub.DownloadRunInboxFile(req, metadata=self._auth_metadata()))

    async def download_volume_file(
        self,
        volume: str,
        path: str,
        *,
        offset: int = 0,
        length: int = 0,
    ) -> Mapping[str, Any]:
        """Download one file of a named volume after the run that wrote it
        has ended (RFC HS; mirror of ``GET /v1/volumes/{volume}/files/{path}``,
        over the server-streaming ``DownloadVolumeFile`` RPC). ``path`` is
        relative to the volume's root (``board/minutes.pdf``) or the volume
        reference the File tool and the ``file_stored`` event name
        (``volume:docs:board/minutes.pdf``). Returns what
        :meth:`download_run_inbox_file` returns.

        The volume is a dynamic volume of your tenant, or a static one the
        operator opened with ``downloads: true``. Only the file's writer (the
        user whose run kept, copied or rendered it there, or who uploaded
        it) and operators may download it; for anyone else — another user,
        another tenant, a volume your access rules deny — it is NotFound,
        the same as a missing file. Needs ``runs:read``; a token limited to
        certain agents also needs the ``volume_files`` surface
        (PermissionDenied otherwise). Each download is audited; when the
        record cannot be written it is refused Unavailable. A file over
        ``LOOMCYCLE_FILE_MAX_BYTES`` is ResourceExhausted for its writer
        (an operator can download it)."""
        return await _collect_download(self.iter_volume_file(volume, path, offset=offset, length=length))

    def iter_volume_file(
        self,
        volume: str,
        path: str,
        *,
        offset: int = 0,
        length: int = 0,
    ) -> AsyncIterator[Mapping[str, Any]]:
        """:meth:`download_volume_file` as it arrives, as
        :meth:`iter_run_inbox_file` yields."""
        req = pb.DownloadVolumeFileRequest(
            volume=volume, path=_strip_volume_prefix(volume, path), offset=offset, length=length
        )
        return self._drive_download(self._stub.DownloadVolumeFile(req, metadata=self._auth_metadata()))

    async def _drive_download(self, stream: grpc.aio.UnaryStreamCall) -> AsyncIterator[Mapping[str, Any]]:
        """Consume a download stream: the info, then the data pieces.
        Translates gRPC errors to typed exceptions on the way out."""
        try:
            async for chunk in stream:
                if chunk.HasField("info"):
                    i = chunk.info
                    yield {
                        "name": i.name,
                        "media_type": i.media_type,
                        "size": i.size,
                        "sha256": i.sha256,
                        "origin": i.origin,
                        "modified_at": i.modified_at,
                        "offset": i.offset,
                        "length": i.length,
                    }
                else:
                    yield {"data": chunk.data}
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)

    async def retune_run(
        self,
        run_id: str,
        *,
        model: str = "",
        provider: str = "",
        tier: str = "",
        effort: str = "",
        max_tokens: int = 0,
        max_iterations: int = 0,
        max_concurrent_children: int = 0,
        unbounded_iterations: Optional[bool] = None,
        retry_attempts: Optional[int] = None,
        memory_inject_max_tokens: Optional[int] = None,
        memory_index_max_bytes: Optional[int] = None,
        inject_tool_guide: Optional[bool] = None,
        interactive: Optional[bool] = None,
        # Only for a team walk's member: end a park that gets no message within
        # this many seconds; the member finishes on its last answer. 0 removes it.
        interactive_ttl_seconds: Optional[int] = None,
        # RFC IA: arm (True) or disarm (False) the wake of the parked run when
        # a notify child ends; applies from its next park. None keeps it.
        wake_on_child_end: Optional[bool] = None,
        interruption: Optional[Mapping[str, Any]] = None,
        review: Optional[bool] = None,
        tool_choice: Optional[Mapping[str, Any]] = None,
        output_format: Optional[Mapping[str, Any]] = None,
        routing: Optional[Mapping[str, Any]] = None,
    ) -> Mapping[str, Any]:
        """Change a run's settings WITHOUT sending it a turn (mirror of
        ``POST /v1/runs/{run_id}/retune``).

        Use this to retune a PARKED chat — switch it to another model, raise
        its iteration bound — when a message in the transcript would be an
        artefact of changing a setting rather than something the operator
        said. :meth:`run_input` is the other half: retune and speak at once.

        The overrides select WITHIN what the agent's definition allows and
        cannot widen it. ``tool_choice`` and ``output_format`` replace the
        run's own whole and take effect from its next turn, where a replaced
        tool_choice starts counting its ``until``; tool_choice mode ``auto``
        removes the forcing. Returns ``{run_id, retuned}``. An unknown or
        cross-tenant run_id maps to :class:`AgentNotFoundError` (NotFound) —
        the same answer for both, so the gate is not an existence oracle —
        a run that has not started to a :class:`LoomcycleError` with
        ``reason == "run_queued"`` (``retryable``), and supplying no override at all is an ``InvalidArgumentError``."""
        req = pb.RetuneRunRequest(
            run_id=run_id,
            model=model,
            provider=provider,
            tier=tier,
            effort=effort,
            max_tokens=max_tokens,
            max_iterations=max_iterations,
            max_concurrent_children=max_concurrent_children,
            **_optional_overrides(
                unbounded_iterations=unbounded_iterations,
                retry_attempts=retry_attempts,
                memory_inject_max_tokens=memory_inject_max_tokens,
                memory_index_max_bytes=memory_index_max_bytes,
                inject_tool_guide=inject_tool_guide,
                interactive=interactive,
                interactive_ttl_seconds=interactive_ttl_seconds,
                review=review,
                wake_on_child_end=wake_on_child_end,
            ),
        )
        if interruption is not None:
            req.interruption.CopyFrom(_build_interruption(interruption))
        _set_retuned_shape(req, tool_choice, output_format, routing)
        try:
            resp = await self._stub.RetuneRun(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {"run_id": resp.run_id, "retuned": resp.retuned}

    def stream_run(self, run_id: str, *, from_seq: int = 0) -> AsyncIterator[AgentEvent]:
        """Re-attach to a run's event stream by ``run_id`` (RFC AI; mirror
        of ``GET /v1/runs/{run_id}/stream``), replaying from ``from_seq``
        then live-tailing. The operator's own turns are replayed too (as
        ``steer`` events with ``user_input.source == "replay"``), so a
        cold client — e.g. resuming on another device — reconstructs the
        whole conversation. A PARKED interactive run keeps streaming until
        it ends or the call's context is cancelled. An unknown /
        cross-tenant run_id maps to :class:`AgentNotFoundError` (NotFound).

        Sync-returning — consume with ``async for`` (see
        :meth:`run_streaming`)."""
        req = pb.StreamRunRequest(run_id=run_id, from_seq=from_seq)
        return self._drive_stream(
            self._stub.StreamRun(req, metadata=self._auth_metadata()),
            on_handle=None,
        )

    async def resolve_probe(self) -> Mapping[str, Any]:
        """Return the resolver's current per-(provider, model)
        availability matrix (issue #88 operator escape hatch; mirror of
        ``GET /v1/_resolve/probe``). Returns
        ``{"generated_at": <ISO8601>, "providers": {<id>: {...}}}``."""
        try:
            resp = await self._stub.ResolveProbe(
                pb.ResolveProbeRequest(), metadata=self._auth_metadata()
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return _resolver_matrix_to_dict(resp)

    # ---- v0.8.0 channels (gRPC parity) ----

    async def list_channels(self) -> Sequence[Mapping[str, Any]]:
        """List the operator-declared + runtime channels with cheap
        aggregate stats (mirror of ``GET /v1/_channels``)."""
        try:
            resp = await self._stub.ListChannels(
                pb.ListChannelsRequest(), metadata=self._auth_metadata()
            )
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return [_channel_descriptor_to_dict(c) for c in resp.channels]

    async def publish_channel(
        self,
        channel: str,
        *,
        payload: bytes,
        scope: str = "global",
        scope_id: str = "",
        deliver_at: str = "",
    ) -> Mapping[str, Any]:
        """Publish one message to a channel. ``payload`` is raw JSON
        bytes (the server validates ``json.Valid`` + the size cap).
        ``deliver_at`` (RFC3339Nano) defers visibility; empty publishes
        immediately. Returns ``{msg_id, channel, created_at, visible_at, held,
        awaiting_hooks, dropped_oldest, subject_known}`` — ``held``: the
        channel holds it; ``awaiting_hooks``: its hooks decide whether it is
        delivered; ``subject_known``: ``False`` when the tenant has no user
        record for the user addressed (the message is stored all the same),
        ``None`` otherwise."""
        req = pb.PublishChannelRequest(
            channel=channel,
            scope=scope,
            scope_id=scope_id,
            payload=payload,
            deliver_at=deliver_at,
        )
        try:
            resp = await self._stub.PublishChannel(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "msg_id": resp.msg_id,
            "channel": resp.channel,
            "created_at": resp.created_at,
            "visible_at": resp.visible_at,
            "held": resp.held,
            "awaiting_hooks": resp.awaiting_hooks,
            "dropped_oldest": resp.dropped_oldest,
            "subject_known": resp.subject_known if resp.HasField("subject_known") else None,
        }

    async def subscribe_channel(
        self,
        channel: str,
        *,
        scope: str = "global",
        scope_id: str = "",
        from_cursor: str = "",
        max_messages: int = 0,
        wait_ms: int = 0,
    ) -> Mapping[str, Any]:
        """Long-poll a channel. ``from_cursor`` empty = committed cursor,
        ``"cur_0"`` = replay from oldest. ``wait_ms`` 0 = poll-and-return.
        Returns ``{channel, messages: [{id, value, published_at}, …],
        next_cursor}`` (``value`` is raw JSON bytes)."""
        req = pb.SubscribeChannelRequest(
            channel=channel,
            scope=scope,
            scope_id=scope_id,
            from_cursor=from_cursor,
            max_messages=max_messages,
            wait_ms=wait_ms,
        )
        try:
            resp = await self._stub.SubscribeChannel(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "channel": resp.channel,
            "messages": [_channel_message_to_dict(m) for m in resp.messages],
            "next_cursor": resp.next_cursor,
        }

    async def peek_channel(
        self,
        channel: str,
        *,
        scope: str = "global",
        scope_id: str = "",
        from_cursor: str = "",
        max_messages: int = 0,
    ) -> Mapping[str, Any]:
        """Non-destructively read a channel without advancing any cursor.
        Returns ``{channel, messages: [...], next_cursor}``. Pass
        ``next_cursor`` as ``from_cursor`` to read only what came after."""
        req = pb.PeekChannelRequest(
            channel=channel,
            scope=scope,
            scope_id=scope_id,
            from_cursor=from_cursor,
            max_messages=max_messages,
        )
        try:
            resp = await self._stub.PeekChannel(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "channel": resp.channel,
            "messages": [_channel_message_to_dict(m) for m in resp.messages],
            "next_cursor": resp.next_cursor,
        }

    async def list_team_channels(self, team: str, *, tenant: str = "") -> Mapping[str, Any]:
        """List the channels a team declares for itself, with each one's
        definition and traffic counts.

        A team's own channel is written and read only from inside the team,
        so ``list_channels`` never shows it; this is how the person who runs
        the team sees it. Returns ``{team, channels: [{name, scope, semantic,
        hold, default_ttl, max_messages, declared_in, def_id, version,
        message_count, held_count, awaiting_hooks_count, oldest_visible_at,
        newest_visible_at}]}``. ``declared_in`` is ``active``, ``inactive``
        or ``retired``. Counts for a user-scoped channel are summed over
        every user. An unknown team, or one in another tenant, raises
        NotFound. ``tenant`` is only for a caller who sees every tenant.
        """
        req = pb.ListTeamChannelsRequest(team=team, tenant=tenant)
        try:
            resp = await self._stub.ListTeamChannels(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "team": resp.team,
            "channels": [_team_channel_to_dict(c) for c in resp.channels],
        }

    async def peek_team_channel(
        self,
        team: str,
        name: str,
        *,
        user_id: str = "",
        from_cursor: str = "",
        max_messages: int = 0,
        tenant: str = "",
    ) -> Mapping[str, Any]:
        """Read messages on one of a team's own channels without advancing
        any cursor. ``name`` is the channel's name inside the team
        (``journal`` for ``./journal``).

        Returns ``{team, name, scope, declared_in, messages: [...],
        next_cursor}``. Nothing
        is consumed. Held messages are not listed; ``list_team_channels``
        counts them. A user-scoped channel is read at the caller's own user
        unless ``user_id`` names another and the caller may read any user's
        channel. A name the team does not declare raises NotFound.
        """
        req = pb.PeekTeamChannelRequest(
            team=team,
            name=name,
            tenant=tenant,
            user_id=user_id,
            from_cursor=from_cursor,
            max_messages=max_messages,
        )
        try:
            resp = await self._stub.PeekTeamChannel(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "team": resp.team,
            "name": resp.name,
            "scope": resp.scope,
            "declared_in": resp.declared_in,
            "messages": [_channel_message_to_dict(m) for m in resp.messages],
            "next_cursor": resp.next_cursor,
        }

    async def release_team_channel(
        self,
        team: str,
        name: str,
        *,
        count: int = 0,
        user_id: str = "",
        tenant: str = "",
    ) -> Mapping[str, Any]:
        """Deliver held messages on one of a team's own channels to the
        team's readers: the operator's side of ``hold: true`` there.

        ``count`` is how many, oldest first (0 = 1, at most 1000). Returns
        ``{team, name, released: [message ids], released_count, still_held}``.
        It delivers only what the team itself wrote. Releasing when nothing
        is held returns ``released_count`` 0. A user-scoped channel is
        released at the caller's own user unless ``user_id`` names another
        and the caller may act on any user's channel.
        """
        req = pb.ReleaseTeamChannelRequest(
            team=team, name=name, tenant=tenant, user_id=user_id, count=count
        )
        try:
            resp = await self._stub.ReleaseTeamChannel(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "team": resp.team,
            "name": resp.name,
            "released": list(resp.released),
            "released_count": resp.released_count,
            "still_held": resp.still_held,
        }

    async def ack_channel(
        self,
        channel: str,
        *,
        cursor: str,
        scope: str = "global",
        scope_id: str = "",
    ) -> bool:
        """Commit a channel cursor (advance the read position). Returns
        the server's ``ok`` flag."""
        req = pb.AckChannelRequest(
            channel=channel, scope=scope, scope_id=scope_id, cursor=cursor
        )
        try:
            resp = await self._stub.AckChannel(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return resp.ok

    async def await_channels(
        self,
        channels: Sequence[str],
        *,
        scope: str = "global",
        scope_id: str = "",
        mode: str = "any",
        n: int = 0,
        from_cursor: str = "",
        max_messages: int = 0,
        wait_ms: int = 0,
    ) -> Mapping[str, Any]:
        """Multi-channel fan-in (RFC S): wait for messages across
        ``channels`` per ``mode`` (``"any"`` | ``"all"`` | ``"at_least"``
        with threshold ``n``), or until ``wait_ms`` elapses. Non-committing.
        Returns ``{satisfied, timed_out, mode, fired: [...], total_messages,
        results: {<channel>: {messages: [...], next_cursor}}}``."""
        req = pb.AwaitChannelsRequest(
            channels=list(channels),
            scope=scope,
            scope_id=scope_id,
            mode=mode,
            n=n,
            from_cursor=from_cursor,
            max_messages=max_messages,
            wait_ms=wait_ms,
        )
        try:
            resp = await self._stub.AwaitChannels(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return _await_result_to_dict(resp)

    async def broadcast_channels(
        self,
        channels: Sequence[str],
        *,
        payload: bytes,
        scope: str = "global",
        scope_id: str = "",
        deliver_at: str = "",
    ) -> Mapping[str, Any]:
        """Multi-channel fan-out (RFC S): publish one ``payload`` (raw
        JSON bytes) to every channel in ``channels``. Atomic at the
        declare pre-flight (one undeclared channel → nothing published).
        Returns ``{published, failed, results: [{channel, msg_id,
        created_at, visible_at, error, held, awaiting_hooks}, …],
        subject_known}`` (``subject_known`` as on :meth:`publish_channel`)."""
        req = pb.BroadcastChannelsRequest(
            channels=list(channels),
            scope=scope,
            scope_id=scope_id,
            payload=payload,
            deliver_at=deliver_at,
        )
        try:
            resp = await self._stub.BroadcastChannels(req, metadata=self._auth_metadata())
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)
        return {
            "published": resp.published,
            "failed": resp.failed,
            "results": [
                {
                    "channel": r.channel,
                    "msg_id": r.msg_id,
                    "created_at": r.created_at,
                    "visible_at": r.visible_at,
                    "error": r.error,
                    "held": r.held,
                    "awaiting_hooks": r.awaiting_hooks,
                }
                for r in resp.results
            ],
            "subject_known": resp.subject_known if resp.HasField("subject_known") else None,
        }

    # ---- Streaming RPCs ----

    def run_streaming(
        self,
        *,
        agent: str,
        segments: Iterable[PromptSegment],
        tools: Optional[Sequence[str]] = None,
        allowed_hosts: Optional[Sequence[str]] = None,
        web_search_filter: str = "",
        user_id: str = "",
        agent_id: str = "",
        session_id: str = "",
        tenant_id: str = "",
        user_tier: str = "",
        user_bearer: str = "",
        metadata: Optional[Mapping[str, Any]] = None,
        context: Optional[Mapping[str, Any]] = None,
        parent_context: Optional[Mapping[str, str]] = None,
        idempotency_key: str = "",
        max_wall_seconds: int = 0,
        retention: str = "",
        # What the run does when it cannot start at once: "wait" (the default,
        # also "") is accepted as status "queued" — the stream yields a
        # "queued" event, then "admitted" — and "reject" refuses it at once.
        admission: str = "",
        user_credentials: Optional[Mapping[str, str]] = None,
        sampling: Optional[Mapping[str, Any]] = None,
        tool_choice: Optional[Mapping[str, Any]] = None,
        output_format: Optional[Mapping[str, Any]] = None,
        # The run's own routing block: how the agent's tier candidates are
        # walked when it starts ({"queue_aware": bool, "switch_after_ms": int}).
        # Replaces the agent's whole; {} turns queue-aware routing off. None =
        # the agent's. queue_aware on a pinned agent or run is refused.
        routing: Optional[Mapping[str, Any]] = None,
        compaction: Optional[Mapping[str, Any]] = None,
        # The run's own prompt-cache choice ({"conversation": "auto"|"off",
        # "ttl": "5m"|"1h"}), merged per field over the agent's; None = the
        # agent's. Sub-agents the run starts inherit it.
        prompt_cache: Optional[Mapping[str, Any]] = None,
        # RFC IS: the run's suggested-next-message choice ({"enabled": bool,
        # "max_words": 2..30}), merged per field over the agent's; None = the
        # agent's. It may turn them on only for an agent with the block.
        # Interactive runs only; sub-agents do not inherit it.
        suggestions: Optional[Mapping[str, Any]] = None,
        max_context_tokens: int = 0,
        interactive: bool = False,
        # RFC IA: with interactive, a parked run takes a turn when a
        # background child it started with notify ends.
        wake_on_child_end: bool = False,
        review: bool = False,
        review_ttl_seconds: int = 0,
        # Hooks this run adds to its agent's own ({event: [entry, ...]}) and
        # its tools' own ({tool: {"pre": [...], "post": [...]}}). Added only.
        hooks: Optional[Mapping[str, Any]] = None,
        tool_hooks: Optional[Mapping[str, Any]] = None,
        # RFC DC per-run overrides. Routing selects WITHIN what the agent's
        # definition declares; the budget knobs are raisable except
        # max_concurrent_children, which may only be LOWERED. The tuning
        # arguments are Optional because each has a meaningful zero, so
        # "turn it off" has to be distinguishable from "unset".
        model: str = "",
        provider: str = "",
        tier: str = "",
        effort: str = "",
        max_tokens: int = 0,
        max_iterations: int = 0,
        unbounded_iterations: Optional[bool] = None,
        max_concurrent_children: int = 0,
        retry_attempts: Optional[int] = None,
        memory_inject_max_tokens: Optional[int] = None,
        memory_index_max_bytes: Optional[int] = None,
        inject_tool_guide: Optional[bool] = None,
        on_handle: Optional[Callable[["RunHandle"], None]] = None,
    ) -> AsyncIterator[AgentEvent]:
        """Drive one agent run end-to-end, yielding each
        ``AgentEvent`` as it arrives.

        ``interactive=True`` (RFC AI) starts a PERSISTENT run that parks
        at end_turn awaiting operator steering instead of terminating;
        drive it with :meth:`run_input`, re-attach with :meth:`stream_run`,
        and ``cancel_agent`` to end it.

        The synthetic ``"session"`` and ``"agent"`` registration
        frames the server emits before the first provider event are
        NOT yielded to the caller. Pass an ``on_handle`` callback
        (sync function ``(RunHandle) -> None``) to receive the
        captured ``RunHandle`` once the agent registers.

        ``allowed_hosts`` semantics mirror the HTTP API:

          - ``None``        → no narrowing
          - ``[]``          → deny-all
          - ``["foo.com"]`` → intersection with operator's static list

        Per-run policy fields (v0.8.x):

          - ``tenant_id``    — recorded on a fresh session; ignored
            for continuations.
          - ``user_tier``    — v0.8.2+ tier policy name (maps to
            ``cfg.UserTiers[<name>]``). Server returns
            ``InvalidArgumentError`` (INVALID_ARGUMENT) on unknown
            tier. Empty falls through to ``default``.
          - ``user_bearer``  — v0.8.x+ per-run MCP bearer substituted
            into outbound MCP headers containing
            ``${run.user_bearer}``. Charset
            ``[A-Za-z0-9._\\-+/=]{16,512}``. Sub-agents inherit
            identically. Never persisted, never logged in full.

        Returns an ``AsyncIterator[AgentEvent]`` directly (this
        method is sync — the underlying gRPC stub call is lazy
        enough that no ``await`` is needed at the call site;
        consume with ``async for``).
        """
        req = _build_run_request(
            agent=agent,
            segments=segments,
            session_id=session_id,
            tools=tools,
            allowed_hosts=allowed_hosts,
            web_search_filter=web_search_filter,
            user_id=user_id,
            agent_id=agent_id,
            tenant_id=tenant_id,
            user_tier=user_tier,
            user_bearer=user_bearer,
            metadata=metadata,
            context=context,
            parent_context=parent_context,
            idempotency_key=idempotency_key,
            max_wall_seconds=max_wall_seconds,
            retention=retention,
            admission=admission,
            user_credentials=user_credentials,
            sampling=sampling,
            tool_choice=tool_choice,
            output_format=output_format,
            routing=routing,
            compaction=compaction,
            prompt_cache=prompt_cache,
            suggestions=suggestions,
            max_context_tokens=max_context_tokens,
            interactive=interactive,
            wake_on_child_end=wake_on_child_end,
            review=review,
            review_ttl_seconds=review_ttl_seconds,
            hooks=hooks,
            tool_hooks=tool_hooks,
            model=model,
            provider=provider,
            tier=tier,
            effort=effort,
            max_tokens=max_tokens,
            max_iterations=max_iterations,
            max_concurrent_children=max_concurrent_children,
            **_optional_overrides(
                unbounded_iterations=unbounded_iterations,
                retry_attempts=retry_attempts,
                memory_inject_max_tokens=memory_inject_max_tokens,
                memory_index_max_bytes=memory_index_max_bytes,
                inject_tool_guide=inject_tool_guide,
            ),
        )
        return self._drive_stream(
            self._stub.Run(req, metadata=self._auth_metadata()),
            on_handle=on_handle,
        )

    def continue_session(
        self,
        *,
        session_id: str,
        segments: Iterable[PromptSegment],
        tools: Optional[Sequence[str]] = None,
        allowed_hosts: Optional[Sequence[str]] = None,
        web_search_filter: str = "",
        agent_id: str = "",
        user_tier: str = "",
        user_bearer: str = "",
        metadata: Optional[Mapping[str, Any]] = None,
        context: Optional[Mapping[str, Any]] = None,
        parent_context: Optional[Mapping[str, str]] = None,
        user_credentials: Optional[Mapping[str, str]] = None,
        sampling: Optional[Mapping[str, Any]] = None,
        tool_choice: Optional[Mapping[str, Any]] = None,
        output_format: Optional[Mapping[str, Any]] = None,
        # The continuation's own routing block — see run_streaming.
        routing: Optional[Mapping[str, Any]] = None,
        compaction: Optional[Mapping[str, Any]] = None,
        # The run's own prompt-cache choice ({"conversation": "auto"|"off",
        # "ttl": "5m"|"1h"}), merged per field over the agent's; None = the
        # agent's. Sub-agents the run starts inherit it.
        prompt_cache: Optional[Mapping[str, Any]] = None,
        # RFC IS: the run's suggested-next-message choice ({"enabled": bool,
        # "max_words": 2..30}), merged per field over the agent's; None = the
        # agent's. It may turn them on only for an agent with the block.
        # Interactive runs only; sub-agents do not inherit it.
        suggestions: Optional[Mapping[str, Any]] = None,
        max_context_tokens: int = 0,
        interactive: bool = False,
        # RFC IA: with interactive, a parked run takes a turn when a
        # background child it started with notify ends.
        wake_on_child_end: bool = False,
        review: bool = False,
        review_ttl_seconds: int = 0,
        # Hooks this run adds to its agent's own ({event: [entry, ...]}) and
        # its tools' own ({tool: {"pre": [...], "post": [...]}}). Added only.
        hooks: Optional[Mapping[str, Any]] = None,
        tool_hooks: Optional[Mapping[str, Any]] = None,
        # RFC DC per-run overrides. Routing selects WITHIN what the agent's
        # definition declares; the budget knobs are raisable except
        # max_concurrent_children, which may only be LOWERED. The tuning
        # arguments are Optional because each has a meaningful zero, so
        # "turn it off" has to be distinguishable from "unset".
        model: str = "",
        provider: str = "",
        tier: str = "",
        effort: str = "",
        max_tokens: int = 0,
        max_iterations: int = 0,
        unbounded_iterations: Optional[bool] = None,
        max_concurrent_children: int = 0,
        retry_attempts: Optional[int] = None,
        memory_inject_max_tokens: Optional[int] = None,
        memory_index_max_bytes: Optional[int] = None,
        inject_tool_guide: Optional[bool] = None,
        on_handle: Optional[Callable[["RunHandle"], None]] = None,
    ) -> AsyncIterator[AgentEvent]:
        """Continue an existing session. Same yield shape as
        ``run_streaming``; the agent + user_id + tenant_id are
        inherited from the existing session row server-side.

        ``interactive=True`` (RFC AI) parks the continuation at end_turn
        for operator steering (see :meth:`run_streaming`).

        ``user_tier`` and ``user_bearer`` are per-call (not session-
        bound) — a user upgrading mid-session sees the new tier
        applied to the next continuation; the bearer threads through
        for ``${run.user_bearer}`` substitution on each turn. See
        ``run_streaming`` for the policy field semantics.

        Sync-returning — see ``run_streaming`` for consumption
        pattern."""
        req = pb.ContinueRequest(
            session_id=session_id,
            segments=_segments_to_proto(segments),
            tools=list(tools or ()),
            web_search_filter=web_search_filter,
            agent_id=agent_id,
            user_tier=user_tier,
            user_bearer=user_bearer,
            metadata=json.dumps(metadata).encode() if metadata is not None else b"",
            # A proto map needs a dict, never None.
            user_credentials=dict(user_credentials or {}),
            max_context_tokens=max_context_tokens,
            interactive=interactive,
            wake_on_child_end=wake_on_child_end,
            review=review,
            review_ttl_seconds=review_ttl_seconds,
            hooks_json=_hooks_json(hooks, tool_hooks),
            model=model,
            provider=provider,
            tier=tier,
            effort=effort,
            max_tokens=max_tokens,
            max_iterations=max_iterations,
            max_concurrent_children=max_concurrent_children,
            **_optional_overrides(
                unbounded_iterations=unbounded_iterations,
                retry_attempts=retry_attempts,
                memory_inject_max_tokens=memory_inject_max_tokens,
                memory_index_max_bytes=memory_index_max_bytes,
                inject_tool_guide=inject_tool_guide,
            ),
        )
        if allowed_hosts is not None:
            req.allowed_hosts.list.extend(allowed_hosts)
        if sampling is not None:
            req.sampling.CopyFrom(_build_sampling(sampling))
        if tool_choice is not None:
            req.tool_choice.CopyFrom(_build_tool_choice(tool_choice))
        if output_format is not None:
            req.output_format.CopyFrom(_build_output_format(output_format))
        if routing is not None:
            req.routing.CopyFrom(_build_routing(routing))
        if compaction is not None:
            req.compaction.CopyFrom(_build_compaction(compaction))
        if prompt_cache is not None:
            req.prompt_cache.CopyFrom(_build_prompt_cache(prompt_cache))
        if suggestions is not None:
            req.suggestions.CopyFrom(_build_suggestions(suggestions))
        if context is not None:
            req.context.CopyFrom(_build_context(context))
        if parent_context is not None:
            req.parent_context.CopyFrom(_build_parent_context(parent_context))

        return self._drive_stream(
            self._stub.Continue(req, metadata=self._auth_metadata()),
            on_handle=on_handle,
        )

    def stream_user_run_states(
        self,
        user_id: str,
        *,
        statuses: Optional[Sequence[str]] = None,
        agent: str = "",
        walk_id: str = "",
        parent_run_id: str = "",
        labels: Mapping[str, str] | None = None,
    ) -> AsyncIterator[Mapping[str, Any]]:
        """Stream run-state transitions for a user's runs (mirror of the
        gRPC ``StreamUserRunStates`` / HTTP
        ``GET /v1/users/{user_id}/agents/stream``). Optional ``statuses``
        filter (empty = all transitions); optional ``agent`` filter
        (empty = any agent). Yields ``{run_id, agent_id, agent, user_id,
        parent_agent_id, status, stop_reason, error, ts, parent_context}``
        dicts as transitions arrive.

        ``walk_id`` narrows the stream, server-side, to ONE team walk: the
        walk's own run (the event's ``run_id``) and the runs it spawned (each
        event's ``parent_context["walk_id"]``). A team walk's own run id IS
        its walk id, so a caller that started a team detached passes back
        exactly the handle it already holds::

            async for evt in client.stream_user_run_states(
                user_id, walk_id=run_id
            ):
                pc = evt["parent_context"]
                # pc is None for the walk's own run. On its members,
                # wave_id groups a fan-out and wave_index is the position
                # within it — index 0 is a real first position.
                place(evt["agent"], evt["status"], pc and pc["wave_id"])

        ``parent_run_id`` narrows it, server-side, to ONE run's direct
        children: the events whose ``parent_run_id`` is that run id. The
        run's own transitions are not in it. With ``walk_id``, an event must
        pass both.

        ``labels`` narrows it, server-side, to the runs of team walks that carry
        every one of them.

        Sync-returning — consume with ``async for`` (see
        :meth:`run_streaming`)."""
        req = pb.StreamUserRunStatesRequest(
            user_id=user_id,
            statuses=list(statuses or ()),
            agent=agent,
            walk_id=walk_id,
            parent_run_id=parent_run_id,
            labels=dict(labels or {}),
        )
        return self._drive_run_state_stream(
            self._stub.StreamUserRunStates(req, metadata=self._auth_metadata())
        )

    async def stream_walks(
        self,
        *,
        labels: Mapping[str, str] | None = None,
        team: str = "",
        walks_only: bool = False,
        tenant: str = "",
    ) -> AsyncIterator[Mapping[str, Any]]:
        """Watch many team walks at once: every transition of a matching walk's
        own run and of the runs in it, for the walks you may read (as
        ``list_walks`` decides it). ``walks_only`` leaves out the runs in them;
        ``tenant`` is an admin's focus.

        Yields ``{"kind": "open"}`` first, then ``{"kind": "event", "event":
        {...}}`` per transition (``stream_user_run_states``' dict), and
        ``{"kind": "gap", "lost": n}`` where events were lost. Start the stream
        first and call ``list_walks`` on ``open``, so nothing falls between; call
        it again on ``gap``. Consume with ``async for``."""
        req = pb.StreamWalksRequest(
            labels=dict(labels or {}), team=team, walks_only=walks_only, tenant=tenant
        )
        try:
            async for f in self._stub.StreamWalks(req, metadata=self._auth_metadata()):
                kind = f.WhichOneof("frame")
                if kind == "open":
                    yield {"kind": "open"}
                elif kind == "run_state":
                    yield {"kind": "event", "event": _run_state_event_to_dict(f.run_state)}
                elif kind == "gap":
                    yield {"kind": "gap", "lost": f.gap.lost}
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)

    # ---- Internal ----

    async def _drive_run_state_stream(
        self, stream: grpc.aio.UnaryStreamCall
    ) -> AsyncIterator[Mapping[str, Any]]:
        """Consume the run-state server-stream, yielding each
        RunStateEvent as a public dict. Translates gRPC errors to typed
        exceptions on the way out."""
        try:
            async for raw in stream:
                yield _run_state_event_to_dict(raw)
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)

    async def _drive_stream(
        self,
        stream: grpc.aio.UnaryStreamCall,
        *,
        on_handle: Optional[Any],
    ) -> AsyncIterator[AgentEvent]:
        """Consume the gRPC server-stream, capture the synthetic
        registration frames into a RunHandle, and yield every
        provider event as an AgentEvent. Translates gRPC errors
        to typed Python exceptions on the way out.
        """
        # Capture the first two synthetic frames before yielding to
        # the caller. The contract from internal/api/grpc/server.go
        # driveStream:
        #
        #   Frame 0: type="session", text=<session_id>
        #   Frame 1: type="agent", text=<agent_id>,
        #            stop_reason=<parent_agent_id>,
        #            error=<JSON envelope: {agent_id,run_id,session_id,parent_agent_id}>
        #
        # If the server returns an error (e.g. ErrUnknownAgent →
        # InvalidArgument) before any frame, the first await raises
        # AioRpcError. Translate via _raise_from_grpc.
        registration_seen = 0
        run_handle: Optional[RunHandle] = None

        try:
            async for raw in stream:
                t = raw.type
                if t == "session" and registration_seen == 0:
                    # Frame 0 — session ID. Keep until frame 1
                    # arrives so we can build the RunHandle in one
                    # shot.
                    registration_seen = 1
                    session_id = raw.text
                    continue
                if t == "agent" and registration_seen == 1:
                    # Frame 1 — agent ID + JSON envelope. Build the
                    # RunHandle, fire the callback, suppress the
                    # frame from the caller's iterator.
                    registration_seen = 2
                    parent_agent_id = raw.stop_reason
                    run_id = ""
                    deduplicated = False
                    try:
                        env = json.loads(raw.error or "{}")
                        run_id = str(env.get("run_id", ""))
                        deduplicated = env.get("deduplicated") is True
                    except (ValueError, TypeError, AttributeError):
                        # Server changed the envelope shape — leave
                        # run_id empty rather than crashing the stream.
                        pass
                    run_handle = RunHandle(
                        agent_id=raw.text,
                        run_id=run_id,
                        session_id=session_id,  # type: ignore[has-type]
                        parent_agent_id=parent_agent_id,
                        deduplicated=deduplicated,
                    )
                    if on_handle is not None:
                        try:
                            on_handle(run_handle)
                        except Exception:
                            # The callback is best-effort — a
                            # callback exception must not tear down
                            # the stream. Swallow + continue.
                            pass
                    continue
                # Real provider event — yield to caller.
                yield AgentEvent._from_proto(raw)
        except grpc.aio.AioRpcError as e:
            _raise_from_grpc(e)

    def _auth_metadata(self) -> Sequence[Tuple[str, str]]:
        """gRPC metadata header carrying the bearer token. Empty
        when ``auth_token`` wasn't supplied (open-mode server)."""
        if not self._auth_token:
            return ()
        return (("authorization", f"Bearer {self._auth_token}"),)


# ---- Module-private helpers ----


def _segments_to_proto(segments: Iterable[PromptSegment]) -> List[pb.PromptSegment]:
    """Convert the public dict-shape segments to proto messages.

    An image content block (type="image", RFC AT) carries media_type plus raw
    image bytes: ``{"type": "image", "media_type": "image/png", "data": b"..."}``.
    Over gRPC ``data`` is the RAW bytes (the proto field is ``bytes``) — read a
    file with ``open(path, "rb").read()``. The server base64-encodes it for the
    model. Media types: image/png, image/jpeg, image/gif, image/webp.
    """
    out: List[pb.PromptSegment] = []
    for s in segments:
        blocks = []
        for b in s.get("content", []):
            blocks.append(
                pb.PromptContentBlock(
                    type=b.get("type", "trusted-text"),
                    text=b.get("text", ""),
                    cacheable=bool(b.get("cacheable", False)),
                    kind=b.get("kind", ""),
                    media_type=b.get("media_type", ""),
                    data=b.get("data", b""),
                )
            )
        out.append(pb.PromptSegment(role=s.get("role", "user"), content=blocks))
    return out


def _decision_json(what: str, value: Any) -> bytes:
    """Encode one free-form part of a Decide request as the JSON bytes the wire
    carries. allow_nan=False because NaN and Infinity are not JSON: the server
    would refuse the bytes, less clearly."""
    try:
        return json.dumps(value, allow_nan=False).encode("utf-8")
    except (TypeError, ValueError) as e:
        raise InvalidArgumentError("decide: %s is not JSON-serializable: %s" % (what, e)) from e


# The gRPC codes internal/api/grpc/calc.go gives a refusal the tool made, by
# its category: validation, business, transient.
_CALC_REFUSAL_CODES = frozenset(
    {grpc.StatusCode.INVALID_ARGUMENT, grpc.StatusCode.FAILED_PRECONDITION, grpc.StatusCode.UNAVAILABLE}
)


def _calc_json_default(value: Any) -> Any:
    """Encode a ``Decimal`` in a Calc input as the numeric string the tool
    keeps exact; a float would be rounded on the way. Anything else is not
    JSON, as ``json.dumps`` would say."""
    if isinstance(value, decimal.Decimal) and value.is_finite():
        return str(value)
    raise TypeError("Object of type %s is not JSON serializable" % type(value).__name__)


def _raise_calc_from_grpc(err: grpc.aio.AioRpcError) -> "None":
    """Raise a failed Calc call. A refusal the tool made carries its category
    in the ErrorInfo's metadata (internal/api/grpc/calc.go) and raises
    ``CalcError``; anything else was refused before the tool ran and maps like
    every other RPC. Always raises."""
    info = _error_info(err)
    # The code as well as the category: a spent run rate's ErrorInfo carries a
    # category too (transient), but it is RESOURCE_EXHAUSTED, not the tool's.
    if (
        info is not None
        and err.code() in _CALC_REFUSAL_CODES
        and info[1].get("category") in ("validation", "business", "transient")
    ):
        reason, meta = info
        pos: Optional[int] = None
        try:
            pos = int(meta["pos"]) if "pos" in meta else None
        except ValueError:
            pos = None
        raise CalcError(
            err.details() or str(err),
            code=err.code(),
            reason=reason,
            hint=meta.get("hint") or None,
            pos=pos,
            category=meta["category"],
            retryable=meta.get("is_retryable") == "true",
        ) from err
    _raise_from_grpc(err)


def _ontology_job(j: "pb.OntologyJobStatus") -> Mapping[str, Any]:
    """An ontology job as HTTP's JSON shapes it (``remaining`` for the
    rows still under an old name)."""
    return {
        "id": j.id,
        "kind": j.kind,
        "entry": j.entry,
        "from": list(getattr(j, "from")),
        "to": j.to,
        "to_tags": list(j.to_tags),
        "state": j.state,
        "step": j.step,
        "done": dict(j.done),
        "error": j.error,
        "remaining": j.remaining,
        "scope": j.scope,
        "scopes_done": j.scopes_done,
        "scopes_total": j.scopes_total,
        "created_at": j.created_at,
        "updated_at": j.updated_at,
        "alias": j.alias,
    }


def _ontology_questions_run(r: "pb.OntologyQuestionsRun") -> Mapping[str, Any]:
    """A run of the competency questions as HTTP's ``questions`` object
    shapes it (RFC GQ P7.4); the empty optional strings are ``""``."""
    return {
        "ran": r.ran,
        "pass": getattr(r, "pass"),  # a Python keyword
        "fail": r.fail,
        "unresolved": r.unresolved,
        "not_run": r.not_run,
        "complete": r.complete,
        "top_documents": r.top_documents,
        "backend": r.backend,
        "unavailable": r.unavailable,
        "issues": list(r.issues),
        "note": r.note,
        "questions": [
            {
                "chunk_id": q.chunk_id,
                "question": q.question,
                "groups": list(q.groups),
                "result": q.result,
                "sources": [
                    {
                        "form": s.form,
                        "value": s.value,
                        "document_id": s.document_id,
                        "rank": s.rank,
                        "issue": s.issue,
                        "out_of_force": s.out_of_force,
                    }
                    for s in q.sources
                ],
                "out_of_force": q.out_of_force,
                "would_fail": q.would_fail,
            }
            for q in r.questions
        ],
    }


def _ontology_questions_compare(c: "pb.OntologyQuestionsCompare") -> Mapping[str, Any]:
    """The questions run before and after an ontology write (RFC GQ
    P7.4b); ``after`` is ``None`` when the run after the write failed."""
    return {
        "before": _ontology_questions_run(c.before),
        "after": _ontology_questions_run(c.after) if c.HasField("after") else None,
        "stopped_passing": [
            {"chunk_id": q.chunk_id, "question": q.question, "result": q.result} for q in c.stopped_passing
        ],
        "unavailable": c.unavailable,
        "note": c.note,
    }


def _rename_job_plan(p: "pb.OntologyRenameJobPlan") -> Mapping[str, Any]:
    """A planned change's job block, as HTTP's ``job``: a class rename's
    (``kind`` ``class_rename``) or a concept re-tag's (``concept_retag``,
    with ``tag_moves``)."""
    return {
        "steps": [
            {"name": s.name, "tenant_scope": s.tenant_scope, "other_scopes": s.other_scopes} for s in p.steps
        ],
        "runnable": p.runnable,
        "blocked": list(p.blocked),
        "collisions": [
            {"column": c.column, "key": c.key, "into": c.into, "holder": c.holder} for c in p.collisions
        ],
        "collisions_total": p.collisions_total,
        "collisions_other_scopes": p.collisions_other_scopes,
        "scopes_not_counted": p.scopes_not_counted,
        "running": _ontology_job(p.running) if p.HasField("running") else None,
        "notes": list(p.notes),
        "kind": p.kind,
        # "from" is a Python keyword, so the field is read through getattr.
        "tag_moves": [{"from": getattr(m, "from"), "to": m.to} for m in p.tag_moves],
    }


def _walk_group_entry(g: "pb.WalkGroupEntry") -> Mapping[str, Any]:
    return {
        "tenant": g.tenant,
        "name": g.name,
        "max_running": g.max_running,
        "running": g.running,
        "queued": g.queued,
        "updated_at": g.updated_at,
        "updated_by": g.updated_by,
    }


def _retention_override_entry(o: "pb.RetentionOverrideEntry") -> Mapping[str, Any]:
    return {
        "tenant": o.tenant,
        "agent": o.agent,
        "until": o.until,
        "set_by": o.set_by,
        "created_at": o.created_at,
    }


def _tenant_telemetry_result(r: "pb.TenantTelemetryResponse") -> Mapping[str, Any]:
    """Convert a TenantTelemetryResponse → the dict the HTTP surface answers
    with, so a caller reads one shape whichever transport it uses."""
    policy: Optional[Mapping[str, Any]] = None
    if r.HasField("policy"):
        p = r.policy
        policy = {
            "endpoint": p.endpoint,
            "protocol": p.protocol,
            "headers_credential": p.headers_credential,
            "signals": list(p.signals),
            "sampler_ratio": p.sampler_ratio,
            "updated_at": p.updated_at,
            "updated_by": p.updated_by,
        }
    status: Optional[Mapping[str, Any]] = None
    if r.HasField("status"):
        s = r.status
        status = {
            "replica": s.replica,
            "exporting": s.exporting,
            "exported_spans": s.exported_spans,
            "dropped_spans": s.dropped_spans,
            "export_failures": s.export_failures,
            "last_success_at": s.last_success_at,
            "last_error": s.last_error,
            "last_error_at": s.last_error_at,
        }
    test: Optional[Mapping[str, Any]] = None
    if r.HasField("test"):
        test = {"ok": r.test.ok, "error": r.test.error, "duration_ms": r.test.duration_ms}
    return {"tenant": r.tenant, "policy": policy, "status": status, "deleted": r.deleted, "test": test}


def _token_limit_entry(e: "pb.TokenLimitEntry") -> Mapping[str, Any]:
    """Convert a proto TokenLimitEntry → public dict (RFC AW). soft_limit /
    hard_limit are ``None`` when that tier is unset (no ceiling on the axis) so
    a consumer can distinguish "unlimited" from a real zero ceiling."""
    return {
        "tenant_id": e.tenant_id,
        "scope": e.scope,
        "scope_id": e.scope_id,
        "soft_limit": e.soft_limit if e.HasField("soft_limit") else None,
        "hard_limit": e.hard_limit if e.HasField("hard_limit") else None,
        "used": e.used,
        "updated_at": e.updated_at,
        "updated_by": e.updated_by,
    }


def _walk_step_to_dict(s: pb.WalkStep) -> Mapping[str, Any]:
    """One step as HTTP has it: the record's fields beside the members."""
    r = s.step
    return {
        "state": r.state,
        "visit": r.visit,
        "handler": r.handler,
        "agent": r.agent,
        "outcome": r.outcome,
        "edge": r.edge,
        "next": r.next,
        "limit": r.limit,
        "cancelled_run": r.cancelled_run,
        "error": r.error,
        "started_at": r.started_at,
        "ended_at": r.ended_at,
        "decision": json.loads(s.decision) if s.decision else None,
        "members": [
            {
                "run_id": m.run_id,
                "agent": m.agent,
                "status": m.status,
                "answer": m.answer,
                "answer_truncated": m.answer_truncated,
                "verdicts": [
                    {
                        "verdict": v.verdict,
                        "round": v.round,
                        "at": v.at,
                        "by": v.by,
                        "by_tenant": v.by_tenant,
                        "feedback": v.feedback,
                        "feedback_truncated": v.feedback_truncated,
                    }
                    for v in m.verdicts
                ],
            }
            for m in s.members
        ],
        "members_truncated": s.members_truncated,
    }


def _agent_to_dict(a: pb.Agent) -> Mapping[str, Any]:
    """Convert proto Agent → public dict. Mirrors HTTP's
    agentResponse JSON shape so adapters porting from HTTP+SSE
    don't have to relearn keys."""
    return {
        "agent_id": a.agent_id,
        "run_id": a.run_id,
        "session_id": a.session_id,
        "agent": a.agent,
        "user_id": a.user_id,
        "parent_agent_id": a.parent_agent_id,
        # The run that spawned this one; "" for a top-level run.
        "parent_run_id": a.parent_run_id,
        # The top of this run's spawn tree (itself when top-level); set by
        # get_agent and get_run only.
        "root_run_id": a.root_run_id,
        "status": a.status,
        "started_at": _ts_to_iso(a.started_at),
        "completed_at": _ts_to_iso(a.completed_at) if a.HasField("completed_at") else None,
        "stop_reason": a.stop_reason,
        "retention": a.retention,
        # The OpenTelemetry trace the run was recorded in; "" when tracing was
        # off or the trace was not sampled.
        "trace_id": a.trace_id,
        "error": a.error,
        "usage": {
            "input_tokens": a.usage.input_tokens,
            "output_tokens": a.usage.output_tokens,
            "cache_creation_tokens": a.usage.cache_creation_tokens,
            "cache_read_tokens": a.usage.cache_read_tokens,
            "cache_write_long_tokens": a.usage.cache_write_long_tokens,
            "model": a.usage.model,
            "provider": a.usage.provider,
        } if a.HasField("usage") else None,
        "last_heartbeat_at": _ts_to_iso(a.last_heartbeat_at) if a.HasField("last_heartbeat_at") else None,
        "live": a.live,
        "interactive": a.interactive,
        # What a RUNNING run is blocked on: "channel", "interrupted" or
        # "review"; "" while it makes progress and for every ended run.
        # awaited_on names the channel or interruption kind.
        "awaited_state": a.awaited_state,
        "awaited_on": a.awaited_on,
        # The answer a run held for review waits for a verdict on: {"round",
        # "held_by", "expires_at", "answer"}. get_agent / get_run only; None
        # unless the run is held. Not the run's result, which a run has only
        # once it has ended.
        "held_review": {
            "round": a.held_review.round,
            "held_by": a.held_review.held_by,
            "expires_at": a.held_review.expires_at,
            "answer": a.held_review.answer,
        } if a.HasField("held_review") else None,
        # On a team walk's run: the last state it entered and its loop counts.
        # get_agent / get_run / list_walks only; None on every other run.
        "team_progress": {
            "state": a.team_progress.state,
            "visit": a.team_progress.visit,
            "iteration": a.team_progress.iteration,
            "iteration_limit": a.team_progress.iteration_limit,
            "limit": a.team_progress.limit,
            "takes": [
                {"from": getattr(t, "from"), "on": t.on, "to": t.to, "taken": t.taken, "max_takes": t.max_takes}
                for t in a.team_progress.takes
            ],
        } if a.HasField("team_progress") else None,
        # On a team walk's run: which runs in the walk wait for a person now.
        # get_agent / get_run / list_walks only; None when nobody is needed.
        "needs_person": _needs_person_to_dict(a),
        # "withheld" on a run another person started, shown because a rule
        # grants reading its walk: result, spec, draft, held_review and error
        # are left out. "" otherwise.
        "content": a.content,
        # A walk's team and the end state it reached. list_walks only.
        "team": a.team,
        "terminal": a.terminal,
        # Where a "queued" run stands now: 1 is the next to start; the reason
        # is "user_cap", "tenant_cap" or "global_cap". get_agent / get_run only, from the
        # replica holding the run's wait; 0 / "" on every other run. A team walk
        # waiting for its walk group says "walk_limit", in list_walks too.
        "queue_position": a.queue_position,
        "queue_reason": a.queue_reason,
        "replica_id": a.replica_id,
        # The run's lineage, or None when it carried none (see
        # _parent_context_to_dict for why None rather than an empty dict).
        "parent_context": _parent_context_to_dict(a),
        # The run's answer (RFC DI): {"final_text", "state"}, and for a team
        # walk "terminal" — the end state it reached, absent when it failed or
        # was cancelled. get_agent / get_run, and the walk's own row in
        # list_walk_runs; other listings leave it empty. None while running and
        # when the run finished with nothing to report.
        "result": json.loads(a.result) if a.result else None,
        # The run's own configuration record (RFC DI): the overrides it ran
        # with, merged over its definition. get_agent only; None when the run
        # overrode nothing.
        "spec": json.loads(a.spec) if a.spec else None,
        # A CONFIGURED run's request as it will start (RFC DI): what
        # update_configured_run edits. None once the run has started.
        "draft": json.loads(a.draft) if a.draft else None,
    }


def _configured_run_to_dict(r: pb.ConfiguredRun) -> Mapping[str, Any]:
    return {
        "run_id": r.run_id,
        "agent_id": r.agent_id,
        "session_id": r.session_id,
        "status": r.status,
        "draft": json.loads(r.draft) if r.draft else None,
    }


def _snapshot_descriptor_to_dict(d: pb.SnapshotDescriptor) -> Mapping[str, Any]:
    """Convert proto SnapshotDescriptor → public dict. Reused by
    create_snapshot + list_snapshots."""
    return {
        "snapshot_id": d.snapshot_id,
        "created_at": _ts_to_iso(d.created_at),
        "size_bytes": d.size_bytes,
        "includes_history": d.includes_history,
        "since_ts": _ts_to_iso(d.since_ts) if d.HasField("since_ts") else "",
        "description": d.description,
        "format_version": d.format_version,
        # Set by create_snapshot only: literal-looking credentials in captured
        # definitions (headers, URLs, stdio env/command/args) and paused runs
        # parked on a pending interrupt, named by location, never by value.
        "warnings": list(d.warnings),
    }


# ---- v0.8.0 request builders + response decoders (gRPC parity) ----


def _build_tool_choice(d: Mapping[str, Any]) -> "pb.ToolChoice":
    """Map a tool_choice dict (``mode``, ``name``, ``until``) → pb.ToolChoice.

    Whether and which tool the model must call, and for how many calls; it
    replaces the agent's own choice whole. The server validates it (an
    ``until: always`` with a forcing mode is refused), so this only maps."""
    return pb.ToolChoice(
        mode=d.get("mode", ""), name=d.get("name", ""), until=d.get("until", "")
    )


def _build_output_format(d: Mapping[str, Any]) -> "pb.OutputFormat":
    """Map an output_format dict (``type``, ``name``, ``schema``) →
    pb.OutputFormat, the schema sent as JSON bytes.

    The run's final answer is held to the schema where the model supports it
    and comes back parsed as ``result.structured``; it replaces the agent's
    own format whole. The server validates it, so this only maps."""
    schema = d.get("schema")
    return pb.OutputFormat(
        type=d.get("type", ""),
        name=d.get("name", ""),
        schema=json.dumps(schema).encode() if schema is not None else b"",
    )


def _build_routing(d: Mapping[str, Any]) -> "pb.RunRouting":
    """Map a routing dict (``queue_aware``, ``switch_after_ms``) → pb.RunRouting.

    How the agent's tier candidates are walked when the run starts; it replaces
    the agent's own block whole, so an empty dict is sent as an empty message —
    the run turning queue-aware routing off. The server validates it (queue_aware
    on a pinned agent or run, or a negative switch_after_ms, is refused), so this
    only maps."""
    return pb.RunRouting(
        queue_aware=bool(d.get("queue_aware", False)),
        switch_after_ms=int(d.get("switch_after_ms", 0)),
    )


def _set_retuned_shape(
    req: Any,
    tool_choice: Optional[Mapping[str, Any]],
    output_format: Optional[Mapping[str, Any]],
    routing: Optional[Mapping[str, Any]] = None,
) -> None:
    """Set tool_choice / output_format / routing on a RetuneRun or RunInput
    request. None leaves the field unset, which the server reads as "keep what
    the run has"; a dict (even ``{"mode": "auto"}``, or ``{}`` for routing) is
    sent and replaces it."""
    if tool_choice is not None:
        req.tool_choice.CopyFrom(_build_tool_choice(tool_choice))
    if output_format is not None:
        req.output_format.CopyFrom(_build_output_format(output_format))
    if routing is not None:
        # Sent even when empty: {} turns queue-aware routing off, which an
        # unset field (keep what the run has) would not.
        req.routing.CopyFrom(_build_routing(routing))


def _build_sampling(d: Mapping[str, Any]) -> "pb.Sampling":
    """Map a sampling dict → pb.Sampling, setting only the keys the
    caller provided. Presence (proto3 optional) preserves an explicit
    ``temperature: 0.0`` as deterministic rather than dropping it as
    falsy — the whole point of the per-run override."""
    s = pb.Sampling()
    if d.get("temperature") is not None:
        s.temperature = float(d["temperature"])
    if d.get("top_p") is not None:
        s.top_p = float(d["top_p"])
    if d.get("top_k") is not None:
        s.top_k = int(d["top_k"])
    if d.get("frequency_penalty") is not None:
        s.frequency_penalty = float(d["frequency_penalty"])
    if d.get("presence_penalty") is not None:
        s.presence_penalty = float(d["presence_penalty"])
    if d.get("seed") is not None:
        s.seed = int(d["seed"])
    stop = d.get("stop")
    if stop:
        s.stop.extend(stop)
    return s


def _build_compaction(d: Mapping[str, Any]) -> "pb.Compaction":
    """Map a compaction dict → pb.Compaction, setting only provided
    keys (proto3 optional presence)."""
    c = pb.Compaction()
    if d.get("enabled") is not None:
        c.enabled = bool(d["enabled"])
    if d.get("target_percentage") is not None:
        c.target_percentage = int(d["target_percentage"])
    if d.get("keep_last_n") is not None:
        c.keep_last_n = int(d["keep_last_n"])
    if d.get("keep_first") is not None:
        c.keep_first = bool(d["keep_first"])
    if d.get("autocompact_at_pct") is not None:
        c.autocompact_at_pct = int(d["autocompact_at_pct"])
    if d.get("model") is not None:
        c.model = str(d["model"])
    return c


def _build_prompt_cache(d: Mapping[str, Any]) -> "pb.PromptCache":
    """Map a prompt_cache dict → pb.PromptCache. An absent key stays empty,
    which the server reads as unset (inherit the agent's)."""
    return pb.PromptCache(conversation=d.get("conversation") or "", ttl=d.get("ttl") or "")


def _build_suggestions(d: Mapping[str, Any]) -> "pb.Suggestions":
    """Map a suggestions dict → pb.Suggestions. An absent key stays unset,
    which the server reads as the agent's value."""
    s = pb.Suggestions()
    if d.get("enabled") is not None:
        s.enabled = bool(d["enabled"])
    if d.get("max_words") is not None:
        s.max_words = int(d["max_words"])
    return s


def _build_run_request(
    *,
    agent: str = "",
    segments: Iterable[PromptSegment] = (),
    session_id: str = "",
    tools: Optional[Sequence[str]] = None,
    allowed_hosts: Optional[Sequence[str]] = None,
    web_search_filter: str = "",
    user_id: str = "",
    agent_id: str = "",
    tenant_id: str = "",
    user_tier: str = "",
    user_bearer: str = "",
    metadata: Optional[Mapping[str, Any]] = None,
    context: Optional[Mapping[str, Any]] = None,
    parent_context: Optional[Mapping[str, str]] = None,
    idempotency_key: str = "",
    max_wall_seconds: int = 0,
    retention: str = "",
    admission: str = "",
    user_credentials: Optional[Mapping[str, str]] = None,
    sampling: Optional[Mapping[str, Any]] = None,
    tool_choice: Optional[Mapping[str, Any]] = None,
    output_format: Optional[Mapping[str, Any]] = None,
    # The run's own routing block ({"queue_aware": bool, "switch_after_ms":
    # int}); None leaves the agent's, {} turns queue-aware routing off.
    routing: Optional[Mapping[str, Any]] = None,
    compaction: Optional[Mapping[str, Any]] = None,
    prompt_cache: Optional[Mapping[str, Any]] = None,
    suggestions: Optional[Mapping[str, Any]] = None,
    max_context_tokens: int = 0,
    interactive: bool = False,
    wake_on_child_end: bool = False,
    # Hold the finished answer for an operator's verdict (review_run), and end
    # a hold nobody rules on within review_ttl_seconds as rejected (0 = never).
    review: bool = False,
    review_ttl_seconds: int = 0,
    hooks: Optional[Mapping[str, Any]] = None,
    tool_hooks: Optional[Mapping[str, Any]] = None,
    # Per-run overrides. Routing selects WITHIN what the agent's definition
    # declares; the budget knobs are raisable except max_concurrent_children,
    # which may only be LOWERED. These are plain proto3 fields, so "" / 0 IS
    # unset and needs no special handling.
    model: str = "",
    provider: str = "",
    tier: str = "",
    effort: str = "",
    max_tokens: int = 0,
    max_iterations: int = 0,
    max_concurrent_children: int = 0,
    # The tuning row is proto3 `optional` because each has a meaningful zero —
    # 0 retries, inject nothing, omit the guide. None means "the caller said
    # nothing" and must reach the wire as an UNSET field, not as that zero.
    # (The protobuf runtime already drops a None kwarg; _optional_overrides makes
    # that independent of a runtime detail rather than supplying it.)
    unbounded_iterations: Optional[bool] = None,
    retry_attempts: Optional[int] = None,
    memory_inject_max_tokens: Optional[int] = None,
    memory_index_max_bytes: Optional[int] = None,
    inject_tool_guide: Optional[bool] = None,
    # Take hold of a run: park it at its turn boundaries so an operator can
    # correct it, and let it ask a question. `interactive` is a separate
    # parameter above (it is also a run-START flag); this is the override form.
    interruption: Optional[Mapping[str, Any]] = None,
) -> "pb.RunRequest":
    """Construct a pb.RunRequest from the run params. Shared by
    run_streaming + the batch builder so the field-mapping lives in one
    place. ``allowed_hosts`` keeps the three-state semantics (None = no
    narrowing; [] = deny-all; [...] = intersection)."""
    req = pb.RunRequest(
        agent=agent,
        session_id=session_id,
        segments=_segments_to_proto(segments),
        tools=list(tools or ()),
        web_search_filter=web_search_filter,
        user_id=user_id,
        agent_id=agent_id,
        tenant_id=tenant_id,
        user_tier=user_tier,
        user_bearer=user_bearer,
        # RFC F named credentials. This was absent entirely: the field is
        # RunRequest 12 on the wire and the adapter never set it, so a caller
        # whose MCP headers carry ${run.credentials.<name>} got an empty map,
        # the substitution resolved to nothing, and the downstream call 401'd
        # with nothing client-side saying the credential had been dropped.
        user_credentials=dict(user_credentials or {}),
        max_context_tokens=max_context_tokens,
        interactive=interactive,
        wake_on_child_end=wake_on_child_end,
        review=review,
        review_ttl_seconds=review_ttl_seconds,
        hooks_json=_hooks_json(hooks, tool_hooks),
        idempotency_key=idempotency_key,
        max_wall_seconds=max_wall_seconds,
        retention=retention,
        admission=admission,
        # Canonical JSON bytes: the value is map[string]any by definition, so
        # there is no typed message to map it onto.
        metadata=json.dumps(metadata).encode() if metadata is not None else b"",
        model=model,
        provider=provider,
        tier=tier,
        effort=effort,
        max_tokens=max_tokens,
        max_iterations=max_iterations,
        max_concurrent_children=max_concurrent_children,
        **_optional_overrides(
            unbounded_iterations=unbounded_iterations,
            retry_attempts=retry_attempts,
            memory_inject_max_tokens=memory_inject_max_tokens,
            memory_index_max_bytes=memory_index_max_bytes,
            inject_tool_guide=inject_tool_guide,
        ),
    )
    if interruption is not None:
        req.interruption.CopyFrom(_build_interruption(interruption))
    if context is not None:
        req.context.CopyFrom(_build_context(context))
    if parent_context is not None:
        req.parent_context.CopyFrom(_build_parent_context(parent_context))
    if allowed_hosts is not None:
        req.allowed_hosts.list.extend(allowed_hosts)
    if sampling is not None:
        req.sampling.CopyFrom(_build_sampling(sampling))
    if tool_choice is not None:
        req.tool_choice.CopyFrom(_build_tool_choice(tool_choice))
    if output_format is not None:
        req.output_format.CopyFrom(_build_output_format(output_format))
    if routing is not None:
        req.routing.CopyFrom(_build_routing(routing))
    if compaction is not None:
        req.compaction.CopyFrom(_build_compaction(compaction))
    if prompt_cache is not None:
        req.prompt_cache.CopyFrom(_build_prompt_cache(prompt_cache))
    if suggestions is not None:
        req.suggestions.CopyFrom(_build_suggestions(suggestions))
    return req


def _run_request_from_dict(spawn: Mapping[str, Any]) -> "pb.RunRequest":
    """Build a pb.RunRequest from a spawn dict (the per-child shape of
    spawn_run_batch). Keys mirror run_streaming's kwargs, per-run overrides
    included, so one batch can fan the same agent out across different models
    or budgets; unknown keys are ignored."""
    return _build_run_request(
        agent=spawn.get("agent", ""),
        segments=spawn.get("segments", ()),
        session_id=spawn.get("session_id", ""),
        idempotency_key=spawn.get("idempotency_key", ""),
        max_wall_seconds=spawn.get("max_wall_seconds", 0),
        retention=spawn.get("retention", ""),
        admission=spawn.get("admission", ""),
        tools=spawn.get("tools"),
        allowed_hosts=spawn.get("allowed_hosts"),
        web_search_filter=spawn.get("web_search_filter", ""),
        user_id=spawn.get("user_id", ""),
        agent_id=spawn.get("agent_id", ""),
        tenant_id=spawn.get("tenant_id", ""),
        user_tier=spawn.get("user_tier", ""),
        user_bearer=spawn.get("user_bearer", ""),
        user_credentials=spawn.get("user_credentials"),
        sampling=spawn.get("sampling"),
        tool_choice=spawn.get("tool_choice"),
        output_format=spawn.get("output_format"),
        routing=spawn.get("routing"),
        compaction=spawn.get("compaction"),
        prompt_cache=spawn.get("prompt_cache"),
        max_context_tokens=spawn.get("max_context_tokens", 0),
        model=spawn.get("model", ""),
        provider=spawn.get("provider", ""),
        tier=spawn.get("tier", ""),
        effort=spawn.get("effort", ""),
        max_tokens=spawn.get("max_tokens", 0),
        max_iterations=spawn.get("max_iterations", 0),
        max_concurrent_children=spawn.get("max_concurrent_children", 0),
        # .get with no default returns None for an absent key, which is exactly
        # what these mean: unset, not zero. Do NOT give them a 0/False default.
        unbounded_iterations=spawn.get("unbounded_iterations"),
        retry_attempts=spawn.get("retry_attempts"),
        memory_inject_max_tokens=spawn.get("memory_inject_max_tokens"),
        memory_index_max_bytes=spawn.get("memory_index_max_bytes"),
        inject_tool_guide=spawn.get("inject_tool_guide"),
        interruption=spawn.get("interruption"),
        review=bool(spawn.get("review", False)),
        review_ttl_seconds=int(spawn.get("review_ttl_seconds", 0)),
        hooks=spawn.get("hooks"),
        tool_hooks=spawn.get("tool_hooks"),
    )


def _hooks_json(hooks: Optional[Mapping[str, Any]], tool_hooks: Optional[Mapping[str, Any]]) -> bytes:
    """Encode a run's hook additions for RunRequest/ContinueRequest.hooks_json:
    {"hooks": {...}, "tool_hooks": {...}}; b"" when there are none."""
    out: dict = {}
    if hooks:
        out["hooks"] = dict(hooks)
    if tool_hooks:
        out["tool_hooks"] = dict(tool_hooks)
    return json.dumps(out).encode() if out else b""


def _usage_to_dict(u: "pb.Usage") -> Mapping[str, Any]:
    """Convert proto Usage → public dict (shared by spawn results)."""
    return {
        "input_tokens": u.input_tokens,
        "output_tokens": u.output_tokens,
        "cache_creation_tokens": u.cache_creation_tokens,
        "cache_read_tokens": u.cache_read_tokens,
        "cache_write_long_tokens": u.cache_write_long_tokens,
        "cache_unknown": u.cache_unknown,
        "model": u.model,
    }


def _spawn_result_to_dict(r: "pb.SpawnResult") -> Mapping[str, Any]:
    """Convert proto SpawnResult → public dict (one batch child)."""
    return {
        "agent_id": r.agent_id,
        "run_id": r.run_id,
        "session_id": r.session_id,
        "status": r.status,
        "stop_reason": r.stop_reason,
        "final_text": r.final_text,
        "usage": _usage_to_dict(r.usage) if r.HasField("usage") else None,
        "error": r.error,
        # True when the child's idempotency_key was already held: the ids,
        # status and result are that existing run's.
        "deduplicated": r.deduplicated,
        # The user the run belongs to: the token decides it, not the
        # request's user_id. "" for a run that never started.
        "user_id": r.user_id,
    }


def _team_channel_to_dict(c: "pb.TeamChannelDescriptor") -> Mapping[str, Any]:
    """Convert proto TeamChannelDescriptor → public dict."""
    return {
        "name": c.name,
        "scope": c.scope,
        "semantic": c.semantic,
        "hold": c.hold,
        "default_ttl": c.default_ttl,
        "max_messages": c.max_messages,
        "declared_in": c.declared_in,
        "def_id": c.def_id,
        "version": c.version,
        "message_count": c.message_count,
        "held_count": c.held_count,
        "awaiting_hooks_count": c.awaiting_hooks_count,
        "oldest_visible_at": c.oldest_visible_at,
        "newest_visible_at": c.newest_visible_at,
    }


def _channel_descriptor_to_dict(c: "pb.ChannelDescriptor") -> Mapping[str, Any]:
    """Convert proto ChannelDescriptor → public dict."""
    return {
        "name": c.name,
        "scope": c.scope,
        "semantic": c.semantic,
        "publisher": c.publisher,
        "period": c.period,
        "default_ttl": c.default_ttl,
        "max_messages": c.max_messages,
        "message_count": c.message_count,
        "oldest_visible_at": c.oldest_visible_at,
        "newest_visible_at": c.newest_visible_at,
        "description": c.description,
        "hold": c.hold,
        "source": c.source,
        # The channel's hooks as JSON bytes (b"" when none); decode with json.loads.
        "hooks_json": c.hooks_json,
        "held_count": c.held_count,
        "awaiting_hooks_count": c.awaiting_hooks_count,
        # The outbound webhooks each message is delivered to (RFC HX), JSON
        # bytes ([{"name", "params"}]; b"" when none); decode with json.loads.
        "webhooks_json": c.webhooks_json,
    }


def _channel_message_to_dict(m: "pb.ChannelMessage") -> Mapping[str, Any]:
    """Convert proto ChannelMessage → public dict. ``value`` stays raw
    JSON bytes — caller decodes with ``json.loads``."""
    return {"id": m.id, "value": m.value, "published_at": m.published_at}


def _await_result_to_dict(resp: "pb.AwaitChannelsResponse") -> Mapping[str, Any]:
    """Convert proto AwaitChannelsResponse → public dict."""
    return {
        "satisfied": resp.satisfied,
        "timed_out": resp.timed_out,
        "mode": resp.mode,
        "fired": list(resp.fired),
        "total_messages": resp.total_messages,
        "results": {
            ch: {
                "messages": [_channel_message_to_dict(m) for m in entry.messages],
                "next_cursor": entry.next_cursor,
            }
            for ch, entry in resp.results.items()
        },
    }


def _resolver_matrix_to_dict(resp: "pb.ResolverMatrixResponse") -> Mapping[str, Any]:
    """Convert proto ResolverMatrixResponse → public dict."""
    return {
        "generated_at": _ts_to_iso(resp.generated_at),
        "providers": {
            pid: {
                "excluded": p.excluded,
                "reachable": p.reachable,
                "last_check": _ts_to_iso(p.last_check) if p.HasField("last_check") else "",
                "last_error": p.last_error,
                "models": {
                    m: {"listed": s.listed, "stalled": s.stalled}
                    for m, s in p.models.items()
                },
            }
            for pid, p in resp.providers.items()
        },
    }


def _strip_volume_prefix(volume: str, path: str) -> str:
    """A volume reference (``volume:<volume>:<path>``) as the path the
    download takes; any other path as given."""
    prefix = f"volume:{volume}:"
    return path[len(prefix) :] if path.startswith(prefix) else path


async def _collect_download(pieces: AsyncIterator[Mapping[str, Any]]) -> Mapping[str, Any]:
    """A download stream gathered into one dict: the info plus ``data``."""
    out: dict = {}
    data = bytearray()
    async for piece in pieces:
        if "data" in piece:
            data.extend(piece["data"])
        else:
            out.update(piece)
    if not out:
        raise LoomcycleError("download: the stream ended before the file's info")
    out["data"] = bytes(data)
    return out


def _run_state_event_to_dict(e: "pb.RunStateEvent") -> Mapping[str, Any]:
    """Convert proto RunStateEvent → public dict.

    ``parent_context`` is always present as a KEY and is ``None`` for a run
    that carried no lineage, so absence is a value to test rather than a
    ``KeyError`` to guard. That distinction is load-bearing: an empty dict
    would read as "this run is in a walk whose id happens to be blank"."""
    return {
        "run_id": e.run_id,
        "agent_id": e.agent_id,
        "agent": e.agent,
        "user_id": e.user_id,
        "parent_agent_id": e.parent_agent_id,
        "parent_run_id": e.parent_run_id,
        "status": e.status,
        "stop_reason": e.stop_reason,
        "error": e.error,
        "ts": e.ts,
        "parent_context": _parent_context_to_dict(e),
        # What a "running" run has started waiting on ("" when it is not):
        # the end of a wait is a "running" event with awaited_state "".
        "awaited_state": e.awaited_state,
        "awaited_on": e.awaited_on,
        "hold_expires_at": e.hold_expires_at,
        # stream_walks only: which runs in this walk wait for a person now, on
        # the walk's own row when it changes ("count" 0: nobody any more).
        # None says nothing about it: keep what you had.
        "needs_person": _needs_person_to_dict(e),
        # stream_walks only: "withheld" on a run another person started, shown
        # because a rule grants reading its walk; error is left out.
        "content": e.content,
    }


def _needs_person_to_dict(m: "pb.RunStateEvent | pb.Agent") -> Optional[Mapping[str, Any]]:
    if not m.HasField("needs_person"):
        return None
    n = m.needs_person
    return {
        "count": n.count,
        "waits": [
            {
                "kind": w.kind,
                "run_id": w.run_id,
                "state": w.state,
                "agent": w.agent,
                "interrupt_id": w.interrupt_id,
                "pause_type": w.pause_type,
                "expires_at": w.expires_at,
            }
            for w in n.waits
        ],
        "partial": n.partial,
    }


def _parent_context_to_dict(e: "pb.RunStateEvent | pb.Agent") -> Optional[Mapping[str, Any]]:
    """Project the run's lineage, or None when it carried none.

    HasField is the presence test rather than a truthiness check on the
    fields: every one of them can legitimately be empty or zero, and
    ``wave_index == 0`` is a real first position in a wave."""
    if not e.HasField("parent_context"):
        return None
    pc = e.parent_context
    return {
        "root_agent_run_id": pc.root_agent_run_id,
        "function_key": pc.function_key,
        "tier_at_run": pc.tier_at_run,
        "board_scope": pc.board_scope,
        "board_chunk_id": pc.board_chunk_id,
        "board_document_id": pc.board_document_id,
        "walk_id": pc.walk_id,
        "wave_id": pc.wave_id,
        "wave_index": pc.wave_index,
        "state": pc.state,
        "state_visit": pc.state_visit,
        # What the team walk was started with; {} outside a labelled walk.
        "labels": dict(pc.labels),
    }


def _ts_to_iso(ts) -> str:
    """Convert google.protobuf.Timestamp → ISO 8601 string. Empty
    timestamps surface as ``""`` (the caller distinguishes via the
    field's ``HasField`` rather than a sentinel)."""
    if ts is None:
        return ""
    if ts.seconds == 0 and ts.nanos == 0:
        return ""
    return ts.ToJsonString()


_REVIEW_FILTER_TEXT = (
    "status", "kind", "method", "actor", "document_id", "under_path",
    "from_document_id", "to_document_id", "from_under_path", "to_under_path",
    "judge_verdict", "method_exact", "kind_exact", "from_path_prefix",
    "review_route", "judge_audit",
)


def _review_filter_pb(f: Mapping[str, Any] | None) -> Any:
    """A review queue filter mapping as the ReviewQueueFilter message. An
    unknown key is refused rather than dropped: a filter that silently lost
    a key would select, and rule on, more than the caller meant."""
    msg = pb.ReviewQueueFilter()
    for key, value in (f or {}).items():
        if value is None:
            continue
        if key in _REVIEW_FILTER_TEXT:
            setattr(msg, key, value)
        elif key == "kinds":
            msg.kinds.extend(value)
        elif key == "min_confidence":
            msg.min_confidence = float(value)
        elif key in ("created_before", "created_after"):
            if isinstance(value, datetime.datetime):
                if value.tzinfo is None:
                    raise ValueError(f"review filter {key}: pass a timezone-aware datetime")
                value = int(value.timestamp()) * 1_000_000_000 + value.microsecond * 1_000
            setattr(msg, key, int(value))
        elif key == "has_judge_verdict":
            msg.has_judge_verdict = bool(value)
        elif key == "from_unfiled":
            msg.from_unfiled = bool(value)
        else:
            raise ValueError(f"review filter: unknown key {key!r}")
    return msg


def _review_filter_dict(msg: Any) -> dict[str, Any]:
    """A ReviewQueueFilter message as the mapping :func:`_review_filter_pb`
    takes, set fields only, so a summary group's filter can be passed back
    as it is."""
    out: dict[str, Any] = {k: getattr(msg, k) for k in _REVIEW_FILTER_TEXT if getattr(msg, k)}
    if msg.kinds:
        out["kinds"] = list(msg.kinds)
    for key in ("min_confidence", "created_before", "created_after", "has_judge_verdict"):
        if msg.HasField(key):
            out[key] = getattr(msg, key)
    if msg.from_unfiled:
        out["from_unfiled"] = True
    return out


def _ruling_item(i: Any) -> Mapping[str, Any]:
    return {"id": i.id, "status": i.status, "error": i.error, "message": i.message}


def _raise_from_grpc(err: grpc.aio.AioRpcError) -> "None":
    """Translate a gRPC error into one of our typed exceptions, with the
    server's reason for it on ``.reason`` (see ``_error_reason``). Always
    raises."""
    try:
        _raise_typed_from_grpc(err)
    except LoomcycleError as e:
        e.reason = _error_reason(err)
        if e.reason == "invalid_model_config" and isinstance(e, InvalidArgumentError):
            e.problems = _field_violations(err)
        raise


# What a team start its walk group refused is called, on every transport.
_WALK_GROUP_REFUSALS = ("walk_limit", "walk_queue_full", "walk_group_not_found")

_STATUS_DETAILS_KEY = "grpc-status-details-bin"
_ERROR_INFO_TYPE_URL = "type.googleapis.com/google.rpc.ErrorInfo"
_BAD_REQUEST_TYPE_URL = "type.googleapis.com/google.rpc.BadRequest"


def _error_reason(err: Any) -> Optional[str]:
    """The ``reason`` of the ``google.rpc.ErrorInfo`` a failed call carries in
    its status details, or ``None`` when it carries none (see
    ``_error_info``)."""
    info = _error_info(err)
    return info[0] if info is not None else None


def _error_info(err: Any) -> Optional[Tuple[str, Mapping[str, str]]]:
    """``(reason, metadata)`` of the first ``google.rpc.ErrorInfo`` with a
    reason that a failed call carries in its status details, or ``None`` when
    it carries none.

    The details ride the ``grpc-status-details-bin`` trailer as a serialized
    ``google.rpc.Status``. Its messages are read off the wire here because
    their generated classes ship in ``googleapis-common-protos``, which this
    package does not depend on, and a few fields do not justify adding it:

        Status    { repeated google.protobuf.Any details = 3; }
        ErrorInfo { string reason = 1; map<string, string> metadata = 3; }

    (A map field is a repeated entry message ``{key = 1; value = 2}``.)

    A trailer that does not parse yields ``None``: decorating an error must
    never replace it with a different one.
    """
    trailers = getattr(err, "trailing_metadata", None)
    if trailers is None:
        return None
    try:
        for key, value in trailers() or ():
            if key != _STATUS_DETAILS_KEY or not isinstance(value, bytes):
                continue
            for number, detail in _length_delimited_fields(value):
                if number != 3:
                    continue
                packed = any_pb2.Any.FromString(detail)
                if packed.type_url != _ERROR_INFO_TYPE_URL:
                    continue
                reason = ""
                metadata = {}
                for field, raw in _length_delimited_fields(packed.value):
                    if field == 1:
                        reason = raw.decode("utf-8")
                    elif field == 3:
                        entry = dict(_length_delimited_fields(raw))
                        metadata[entry.get(1, b"").decode("utf-8")] = entry.get(2, b"").decode("utf-8")
                if reason:
                    return reason, metadata
    except Exception:  # noqa: BLE001 - see the docstring: never mask the error
        return None
    return None


def _field_violations(err: Any) -> List[Mapping[str, str]]:
    """The entries of the ``google.rpc.BadRequest`` a failed call carries, each
    as ``{"path", "message"}``. Read off the wire for the reason
    ``_error_info`` gives:

        BadRequest     { repeated FieldViolation field_violations = 1; }
        FieldViolation { string field = 1; string description = 2; }
    """
    out: List[Mapping[str, str]] = []
    try:
        for key, value in err.trailing_metadata() or ():
            if key != _STATUS_DETAILS_KEY or not isinstance(value, bytes):
                continue
            for number, detail in _length_delimited_fields(value):
                if number != 3:
                    continue
                packed = any_pb2.Any.FromString(detail)
                if packed.type_url != _BAD_REQUEST_TYPE_URL:
                    continue
                for field, raw in _length_delimited_fields(packed.value):
                    if field == 1:
                        entry = dict(_length_delimited_fields(raw))
                        out.append(
                            {"path": entry.get(1, b"").decode("utf-8"), "message": entry.get(2, b"").decode("utf-8")}
                        )
    except Exception:  # noqa: BLE001 - as _error_info: never mask the error
        return []
    return out


def _length_delimited_fields(buf: bytes) -> Iterable[Tuple[int, bytes]]:
    """Yield ``(field_number, payload)`` for each length-delimited field of a
    serialized protobuf message, skipping the other wire types. Raises
    ``ValueError`` on a truncated or malformed message."""

    def varint(pos: int) -> Tuple[int, int]:
        value = shift = 0
        while True:
            if pos >= len(buf) or shift > 63:
                raise ValueError("malformed varint")
            byte = buf[pos]
            pos += 1
            value |= (byte & 0x7F) << shift
            if not byte & 0x80:
                return value, pos
            shift += 7

    pos = 0
    while pos < len(buf):
        tag, pos = varint(pos)
        number, wire_type = tag >> 3, tag & 0x7
        if wire_type == 0:  # varint
            _, pos = varint(pos)
        elif wire_type == 1:  # 64-bit
            pos += 8
        elif wire_type == 5:  # 32-bit
            pos += 4
        elif wire_type == 2:  # length-delimited
            size, pos = varint(pos)
            if pos + size > len(buf):
                raise ValueError("truncated field")
            yield number, buf[pos : pos + size]
            pos += size
        else:
            raise ValueError("unsupported wire type %d" % wire_type)
    if pos != len(buf):
        raise ValueError("truncated message")


def _raise_typed_from_grpc(err: grpc.aio.AioRpcError) -> "None":
    """Translate a gRPC error into one of our typed exceptions.
    Mirrors the inverse of internal/api/grpc/server.go's
    ``mapRunnerErr`` plus the direct ``codes.NotFound`` emissions
    in ``GetAgent`` / ``CancelAgent`` / ``GetTranscript``.

    Discriminates ``NotFound`` between session/agent by
    inspecting the status message — the server's wire-stable
    strings are the source of truth:

      - ``"session not found"`` (Continue, GetTranscript) →
        ``SessionNotFoundError``
      - ``"no live run for"`` / ``"no run found for agent_id"``
        (GetAgent, CancelAgent) → ``AgentNotFoundError``

    Keeping the function context-free means the streaming path
    (which can't easily thread call-kind context through
    ``_drive_stream``) routes correctly without special-casing.

    Always raises — the function is annotated as returning ``None``
    only because Python's type system needs a return for ``except``
    handlers that fall through to it.
    """
    code = err.code()
    msg = err.details() or str(err)
    msg_lower = msg.lower()
    if code == grpc.StatusCode.NOT_FOUND:
        # v0.8.18: snapshot not-found gets its own typed error to
        # distinguish from session / agent NotFound cases that
        # other RPCs return.
        #
        # Priority order (most-specific first): "snapshot" wins
        # over "session" wins over "agent" (the default). This
        # matters when a server message contains multiple keywords —
        # e.g., "restore_snapshot: session_id snap_sess_X not found"
        # routes to SnapshotNotFoundError rather than
        # SessionNotFoundError because the snapshot is the operation
        # that failed; the session reference is incidental.
        # If new RPCs introduce overlapping keywords, document the
        # priority here and add a regression test in
        # tests/test_pause_snapshot_errors.py.
        if "snapshot" in msg_lower:
            raise SnapshotNotFoundError(msg, code=code) from err
        if "session" in msg_lower:
            raise SessionNotFoundError(msg, code=code) from err
        raise AgentNotFoundError(msg, code=code) from err
    if code == grpc.StatusCode.FAILED_PRECONDITION:
        # Server uses FailedPrecondition for ErrSessionRequired /
        # ErrSessionBusy / pause-state mismatches (AlreadyPausing /
        # NotPaused) / snapshot version skew. The message string is
        # the discriminator (matches connector.Err* sentinels).
        if "already pausing" in msg_lower or "already paused" in msg_lower:
            raise AlreadyPausingError(msg, code=code) from err
        if "not paused" in msg_lower:
            raise NotPausedError(msg, code=code) from err
        if "snapshot section version" in msg_lower or "version too new" in msg_lower or "version unknown" in msg_lower:
            raise SnapshotVersionError(msg, code=code) from err
        if "session busy" in msg_lower or "another request" in msg_lower:
            raise SessionBusyError(msg, code=code) from err
        raise LoomcycleError(msg, code=code) from err
    if code == grpc.StatusCode.ALREADY_EXISTS:
        raise AgentIDInUseError(msg, code=code) from err
    if code == grpc.StatusCode.RESOURCE_EXHAUSTED:
        # v0.8.18: snapshot-too-large reuses ResourceExhausted; the
        # message discriminates from BackpressureError (concurrency
        # semaphore rejection).
        if "snapshot" in msg_lower:
            raise SnapshotTooLargeError(msg, code=code) from err
        raise BackpressureError(msg, code=code) from err
    if code == grpc.StatusCode.UNAUTHENTICATED:
        raise AuthError(msg, code=code) from err
    if code == grpc.StatusCode.PERMISSION_DENIED and _error_reason(err) == "code_authoring_restricted":
        raise CodeAuthoringRestrictedError(msg, code=code) from err
    if code == grpc.StatusCode.UNAVAILABLE:
        # v0.8.18: pause-not-configured is a specific Unavailable
        # subcase (operator hasn't wired a pause Manager) — distinct
        # from generic network failures.
        if "pause manager not configured" in msg_lower or "pause_not_configured" in msg_lower:
            raise PauseNotConfiguredError(msg, code=code) from err
        raise UnavailableError(msg, code=code) from err
    if code == grpc.StatusCode.INVALID_ARGUMENT:
        # Surface server-side INVALID_ARGUMENT as InvalidArgumentError
        # so callers can branch on the typed exception class. The
        # client-side variant of this exception has code=None; the
        # server-side variant carries the gRPC code — see the
        # InvalidArgumentError docstring for the discrimination
        # contract.
        raise InvalidArgumentError(msg, code=code) from err
    raise LoomcycleError(msg, code=code) from err


# Help the linter / mypy understand asyncio is in use even when
# imports are wrapped in TYPE_CHECKING.
_ = asyncio


def _erasure_tier(t: Any) -> Mapping[str, Any]:
    """Flatten an ErasureTier. counts is returned whole — including its
    zeros, which carry meaning here: a present key means the plane was
    examined."""
    return {"counts": dict(t.counts), "total": t.total}


def _erasure_residue(r: Any) -> Mapping[str, Any]:
    return {
        "rows": r.rows,
        "scopes": list(r.scopes),
        "sessions_examined": r.sessions_examined,
        "truncated": r.truncated,
    }


def _erasure_access(a: Any) -> Mapping[str, Any]:
    """Flatten an ErasureAccess: the groups, lists and member tokens an
    erasure removes (or would). Tokens are named by def id and name —
    never the bearer."""
    return {
        "groups": list(a.groups),
        "lists": list(a.lists),
        "tokens": [{"def_id": t.def_id, "name": t.name} for t in a.tokens],
    }


def _erasure_bound_subjects(subjects: Any) -> List[Mapping[str, Any]]:
    """Flatten the ontology subjects bound to an erased principal: each
    named by document id, natural key and path. Ones the caller may not
    read are not in the list; the response counts them separately."""
    return [
        {"document_id": b.document_id, "natural_key": b.natural_key, "path": b.path}
        for b in subjects
    ]


def _app_sign_ins(resp: Any) -> Mapping[str, Any]:
    return {
        "subject": resp.subject,
        "app_sign_ins": [
            {
                "family_id": a.family_id,
                "client_id": a.client_id,
                "client_name": a.client_name,
                "gate": a.gate,
                "created_at": a.created_at,
                "last_used_at": a.last_used_at,
                "expires_at": a.expires_at,
            }
            for a in resp.app_sign_ins
        ],
    }


def _directory_user(u: Any) -> Mapping[str, Any]:
    """Flatten a DirectoryUser. last_started_at is omitted rather than
    sent as an empty string when the subject has never started a run."""
    out: dict[str, Any] = {
        "subject": u.subject,
        "running_count": u.running_count,
        "total_count": u.total_count,
    }
    if u.last_started_at:
        out["last_started_at"] = u.last_started_at
    return out


def _build_context(d: Mapping[str, Any]) -> "pb.Context":
    """Build pb.Context from a plain dict.

    Every scalar is proto3 ``optional`` because each has a MEANINGFUL zero —
    ``keep_last_n: 0`` means keep none, not "unset" — so a key that is absent is
    left unset rather than written as its zero.

    ``state_schema`` is bytes carrying canonical JSON: it is a caller-supplied
    JSON-Schema of arbitrary shape, and a stateful run validates every patch
    against it.
    """
    out = pb.Context()
    for key in ("mode", "reasoning", "on_invalid_patch", "model"):
        if d.get(key) is not None:
            setattr(out, key, str(d[key]))
    for key in ("keep_last_n", "recap_max_chars", "autorecap_at_pct", "max_patch_retries"):
        if d.get(key) is not None:
            setattr(out, key, int(d[key]))
    for key in ("recall", "harvest_to_memory"):
        if d.get(key) is not None:
            setattr(out, key, bool(d[key]))
    evict = d.get("evict")
    if evict is not None:
        # The block's presence is the grant, so an empty dict must still set it.
        out.evict.SetInParent()
        if evict.get("apply") is not None:
            out.evict.apply = str(evict["apply"])
        for key in ("duplicates", "duplicates_changed"):
            if evict.get(key) is not None:
                setattr(out.evict, key, bool(evict[key]))
        # An empty list is "not given" on gRPC: it cannot clear the agent's own.
        out.evict.duplicates_tools.extend(evict.get("duplicates_tools") or [])
        results = evict.get("tool_results")
        if results is not None:
            # Presence turns the automatic policy on, as for the block itself.
            out.evict.tool_results.SetInParent()
            for key in ("older_than_calls", "min_chars", "keep_last"):
                if results.get(key) is not None:
                    setattr(out.evict.tool_results, key, int(results[key]))
            out.evict.tool_results.exclude_tools.extend(results.get("exclude_tools") or [])
    if d.get("state_schema") is not None:
        out.state_schema = json.dumps(d["state_schema"]).encode()
    return out


def _build_parent_context(d: Mapping[str, str]) -> "pb.ParentContext":
    """Build pb.ParentContext — the caller's opaque cost-attribution lineage."""
    return pb.ParentContext(
        root_agent_run_id=str(d.get("root_agent_run_id", "") or ""),
        function_key=str(d.get("function_key", "") or ""),
        tier_at_run=str(d.get("tier_at_run", "") or ""),
    )


def _build_interruption(d: Mapping[str, Any]) -> "pb.Interruption":
    """Build pb.Interruption from a plain dict.

    Unknown keys are IGNORED rather than raising: the block is a forward-compatible
    policy shape, and a client one version behind should not fail on a field it has
    not learned about yet.
    """
    return pb.Interruption(
        enabled=bool(d.get("enabled", False)),
        kinds=list(d.get("kinds") or ()),
        max_pending=int(d.get("max_pending", 0) or 0),
    )


def _optional_overrides(**kwargs: Any) -> dict[str, Any]:
    """Drops the None-valued per-run overrides before they reach the proto.

    These fields are proto3 ``optional`` because each has a MEANINGFUL zero — 0
    retries, inject nothing, omit the guide — so "the caller said nothing" has to
    reach the wire as an UNSET field rather than as that zero.

    NOTE ON WHAT THIS DOES *NOT* DO. It was documented as the thing that prevents
    ``None`` being written as the field's zero. That is not what happens: the
    protobuf runtime already treats a ``None`` keyword as absent (upb skips it;
    the pure-Python implementation does ``if field_value is None: continue``), so
    ``pb.RunRequest(retry_attempts=None)`` leaves ``HasField`` False on its own.

    What this filter actually buys is independence from that behaviour, which is
    a runtime detail rather than a documented part of the message API. It is
    cheap, and it keeps the call sites reading as "pass only what was supplied".
    Do not delete it on the grounds that it is redundant today, and do not trust
    the old claim that removing it would silently disable the feature.
    """
    return {k: v for k, v in kwargs.items() if v is not None}


def _transfer_body(
    op: str,
    to_scope: str,
    scope: Optional[str],
    document_ids: Optional[Sequence[str]],
    under_path: Optional[str],
    under_paths: Optional[Sequence[str]],
    path_map: Optional[Mapping[str, str]],
    dry_run: bool,
) -> dict[str, Any]:
    """The Document input shared by copy_documents and move_documents: only
    the arguments given, so the server's defaults apply to the rest."""
    body: dict[str, Any] = {"op": op, "to_scope": to_scope, "dry_run": dry_run}
    if scope is not None:
        body["scope"] = scope
    if document_ids is not None:
        body["document_ids"] = list(document_ids)
    if under_path is not None:
        body["under_path"] = under_path
    if under_paths is not None:
        body["under_paths"] = list(under_paths)
    if path_map is not None:
        body["path_map"] = dict(path_map)
    return body
