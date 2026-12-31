"""Unit tests for the v0.8.x per-run policy fields on RunRequest
and ContinueRequest.

PR #150 closed the gap between the Go server's HTTP wire and the
TS adapter; this test family pins the equivalent gap-close on the
gRPC + Python side. Without these fields wired through, the
Python adapter couldn't pass per-tenant / per-tier / per-user-bearer
signals — gRPC consumers were stuck with the v0.4 baseline.

We don't exercise an end-to-end RPC; we inspect the stub's last
request to confirm the kwargs land on the proto message. The
proto regen + Python client wiring is what's being verified.
"""

from __future__ import annotations

from typing import List

import grpc.aio
import pytest

from loomcycle import LoomcycleClient
from loomcycle._generated import loomcycle_pb2 as pb


class _FakeStub:
    """Captures the most recent RunRequest / ContinueRequest so
    tests can assert the field map. Returns an empty async-iter
    so the public methods don't block."""

    def __init__(self) -> None:
        self.last_run_req: pb.RunRequest = None  # type: ignore[assignment]
        self.last_continue_req: pb.ContinueRequest = None  # type: ignore[assignment]

    def Run(self, req: pb.RunRequest, metadata=None) -> "_EmptyStream":
        self.last_run_req = req
        return _EmptyStream()

    def Continue(self, req: pb.ContinueRequest, metadata=None) -> "_EmptyStream":
        self.last_continue_req = req
        return _EmptyStream()


class _EmptyStream:
    def __aiter__(self) -> "_EmptyStream":
        return self

    async def __anext__(self):
        raise StopAsyncIteration


def _make_client_with_stub(stub: _FakeStub) -> LoomcycleClient:
    # Build the client without opening a real channel; swap the
    # stub out from under it. Mirrors the pattern used by the
    # hook tests.
    channel = grpc.aio.insecure_channel("127.0.0.1:1")
    client = LoomcycleClient(channel=channel)
    client._stub = stub  # type: ignore[assignment]
    return client


@pytest.mark.asyncio
async def test_run_streaming_threads_tenant_tier_bearer():
    """tenant_id / user_tier / user_bearer land on RunRequest."""
    stub = _FakeStub()
    client = _make_client_with_stub(stub)
    # Consume the (empty) stream to ensure Run() is actually called.
    async for _ in client.run_streaming(
        agent="default",
        segments=[],
        tenant_id="acme-corp",
        user_tier="pro",
        user_bearer="bearer_AbCdEfGhIjKlMnOpQrStUv0123456789",
        user_id="u_test",
    ):
        pass
    req = stub.last_run_req
    assert req is not None, "Run was not called on the stub"
    assert req.tenant_id == "acme-corp"
    assert req.user_tier == "pro"
    assert req.user_bearer == "bearer_AbCdEfGhIjKlMnOpQrStUv0123456789"
    # Regression guard for the v0.4 wiring we didn't touch:
    assert req.user_id == "u_test"


@pytest.mark.asyncio
async def test_run_streaming_omits_policy_fields_when_not_supplied():
    """Empty defaults — proto fields are empty strings, not unset
    sub-messages. This is the wire-shape contract: the server
    treats empty strings as "no policy override" per the HTTP
    surface's omitempty behaviour."""
    stub = _FakeStub()
    client = _make_client_with_stub(stub)
    async for _ in client.run_streaming(agent="default", segments=[]):
        pass
    req = stub.last_run_req
    assert req.tenant_id == ""
    assert req.user_tier == ""
    assert req.user_bearer == ""


@pytest.mark.asyncio
async def test_continue_session_threads_tier_bearer():
    """user_tier and user_bearer are per-call on ContinueRequest;
    tenant_id is NOT on Continue (server inherits from session)."""
    stub = _FakeStub()
    client = _make_client_with_stub(stub)
    async for _ in client.continue_session(
        session_id="s_existing",
        segments=[],
        user_tier="enterprise",
        user_bearer="bearer_ZyXwVuTsRqPoNmLkJiHgFeDcBa9876543210",
    ):
        pass
    req = stub.last_continue_req
    assert req is not None, "Continue was not called on the stub"
    assert req.session_id == "s_existing"
    assert req.user_tier == "enterprise"
    assert req.user_bearer == "bearer_ZyXwVuTsRqPoNmLkJiHgFeDcBa9876543210"
    # ContinueRequest does NOT have a tenant_id field — pin that
    # so a future "let's just mirror RunRequest" PR doesn't
    # accidentally widen the surface.
    assert not hasattr(req, "tenant_id") or pb.ContinueRequest.DESCRIPTOR.fields_by_name.get("tenant_id") is None


class _FramesStream:
    """Yields fixed proto frames."""

    def __init__(self, frames) -> None:
        self._frames = list(frames)

    def __aiter__(self) -> "_FramesStream":
        return self

    async def __anext__(self):
        if not self._frames:
            raise StopAsyncIteration
        return self._frames.pop(0)


@pytest.mark.asyncio
async def test_run_streaming_sends_idempotency_key_and_reports_a_deduplicated_run():
    """The key lands on RunRequest, and the agent frame's deduplicated flag
    reaches the RunHandle: the stream is an existing run's, not a new one."""

    class _Stub(_FakeStub):
        def Run(self, req, metadata=None):
            self.last_run_req = req
            return _FramesStream([
                pb.Event(type="session", text="s_1"),
                pb.Event(
                    type="agent",
                    text="a_1",
                    error='{"agent_id":"a_1","run_id":"r_1","session_id":"s_1","deduplicated":true}',
                ),
            ])

    stub = _Stub()
    client = _make_client_with_stub(stub)
    handles = []
    async for _ in client.run_streaming(
        agent="judge", segments=[], idempotency_key="ccq-score:c1:abc", on_handle=handles.append
    ):
        pass
    assert stub.last_run_req.idempotency_key == "ccq-score:c1:abc"
    assert len(handles) == 1
    assert handles[0].run_id == "r_1"
    assert handles[0].deduplicated is True


@pytest.mark.asyncio
async def test_a_fresh_run_is_not_reported_deduplicated():
    class _Stub(_FakeStub):
        def Run(self, req, metadata=None):
            self.last_run_req = req
            return _FramesStream([
                pb.Event(type="session", text="s_1"),
                pb.Event(type="agent", text="a_1", error='{"agent_id":"a_1","run_id":"r_1","session_id":"s_1"}'),
            ])

    stub = _Stub()
    client = _make_client_with_stub(stub)
    handles = []
    async for _ in client.run_streaming(agent="judge", segments=[], on_handle=handles.append):
        pass
    assert stub.last_run_req.idempotency_key == ""
    assert handles[0].deduplicated is False


def test_a_batch_child_carries_its_key_and_its_deduplicated_flag():
    from loomcycle.client import _run_request_from_dict, _spawn_result_to_dict

    req = _run_request_from_dict({"agent": "judge", "idempotency_key": "k1"})
    assert req.idempotency_key == "k1"
    assert _spawn_result_to_dict(pb.SpawnResult(run_id="r_1", deduplicated=True))["deduplicated"] is True
    assert _spawn_result_to_dict(pb.SpawnResult(run_id="r_2"))["deduplicated"] is False


@pytest.mark.asyncio
async def test_max_wall_seconds_lands_on_the_run_request():
    stub = _FakeStub()
    client = _make_client_with_stub(stub)
    async for _ in client.run_streaming(agent="judge", segments=[], max_wall_seconds=60):
        pass
    assert stub.last_run_req.max_wall_seconds == 60

    from loomcycle.client import _run_request_from_dict

    assert _run_request_from_dict({"agent": "judge", "max_wall_seconds": 90}).max_wall_seconds == 90
    assert _run_request_from_dict({"agent": "judge"}).max_wall_seconds == 0


@pytest.mark.asyncio
async def test_admission_lands_on_the_run_request():
    stub = _FakeStub()
    client = _make_client_with_stub(stub)
    async for _ in client.run_streaming(agent="judge", segments=[], admission="reject"):
        pass
    assert stub.last_run_req.admission == "reject"

    from loomcycle.client import _run_request_from_dict

    assert _run_request_from_dict({"agent": "judge", "admission": "wait"}).admission == "wait"
    assert _run_request_from_dict({"agent": "judge"}).admission == ""


@pytest.mark.asyncio
async def test_retention_lands_on_the_run_request():
    stub = _FakeStub()
    client = _make_client_with_stub(stub)
    async for _ in client.run_streaming(agent="judge", segments=[], retention="none"):
        pass
    assert stub.last_run_req.retention == "none"

    from loomcycle.client import _run_request_from_dict

    assert _run_request_from_dict({"agent": "judge", "retention": "none"}).retention == "none"
    assert _run_request_from_dict({"agent": "judge"}).retention == ""


@pytest.mark.asyncio
async def test_routing_lands_on_the_run_and_continue_requests():
    """The run's own routing block reaches both request messages. Presence is
    the point: None leaves the field unset (the agent's block), while an empty
    dict is SENT, as an empty message — the run turning queue-aware routing
    off — and must not collapse into unset."""
    stub = _FakeStub()
    client = _make_client_with_stub(stub)
    async for _ in client.run_streaming(
        agent="judge", segments=[], routing={"queue_aware": True, "switch_after_ms": 15000}
    ):
        pass
    req = stub.last_run_req
    assert req.HasField("routing")
    assert req.routing.queue_aware is True
    assert req.routing.switch_after_ms == 15000

    async for _ in client.continue_session(session_id="s_1", segments=[], routing={}):
        pass
    cont = stub.last_continue_req
    assert cont.HasField("routing"), "an empty routing block was dropped as if unset"
    assert cont.routing.queue_aware is False

    async for _ in client.run_streaming(agent="judge", segments=[]):
        pass
    assert not stub.last_run_req.HasField("routing")

    from loomcycle.client import _run_request_from_dict

    child = _run_request_from_dict({"agent": "judge", "routing": {"queue_aware": True}})
    assert child.HasField("routing") and child.routing.queue_aware is True
    assert not _run_request_from_dict({"agent": "judge"}).HasField("routing")


def test_an_empty_evict_block_is_sent_and_an_absent_one_is_not():
    """``context.evict`` grants by being there, so ``{}`` must reach the wire
    as an empty message rather than collapse into unset."""
    from loomcycle.client import _build_context

    assert not _build_context({"mode": "append"}).HasField("evict")
    empty = _build_context({"evict": {}})
    assert empty.HasField("evict") and not empty.evict.HasField("apply")
    assert _build_context({"evict": {"apply": "now"}}).evict.apply == "now"


def test_every_evict_key_reaches_the_wire():
    """The automatic policy's keys, zero and false values included."""
    from loomcycle.client import _build_context

    ev = _build_context(
        {
            "evict": {
                "tool_results": {
                    "older_than_calls": 10,
                    "min_chars": 0,
                    "keep_last": 0,
                    "exclude_tools": ["Path", "Document.query_documents"],
                },
                "duplicates": False,
                "duplicates_changed": True,
                "duplicates_tools": ["mcp__x__plan_get", "-Read"],
            }
        }
    ).evict
    tr = ev.tool_results
    assert tr.older_than_calls == 10
    assert tr.HasField("min_chars") and tr.min_chars == 0
    assert tr.HasField("keep_last") and tr.keep_last == 0
    assert list(tr.exclude_tools) == ["Path", "Document.query_documents"]
    assert ev.HasField("duplicates") and ev.duplicates is False
    assert ev.duplicates_changed is True
    assert list(ev.duplicates_tools) == ["mcp__x__plan_get", "-Read"]


def test_an_empty_evict_tool_results_is_sent_and_an_absent_one_is_not():
    """``tool_results: {}`` turns the automatic policy on by being there."""
    from loomcycle.client import _build_context

    bare = _build_context({"evict": {}}).evict
    assert not bare.HasField("tool_results")
    assert not bare.HasField("duplicates") and not bare.HasField("duplicates_changed")
    tr = _build_context({"evict": {"tool_results": {}}}).evict
    assert tr.HasField("tool_results")
    assert not tr.tool_results.HasField("older_than_calls")
