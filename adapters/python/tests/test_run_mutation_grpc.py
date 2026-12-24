"""v0.8.0 — run-mutation + resolver gRPC parity:
spawn_run_batch, compact_run, resolve_probe, and the per-run
sampling/compaction overrides on run_streaming.

Stub-mock pattern (no live server). The server-side path is covered by
internal/api/grpc/server_test.go.
"""

from __future__ import annotations

import json
from typing import Any

import grpc.aio
import pytest

from loomcycle import LoomcycleClient
from loomcycle._generated import loomcycle_pb2 as pb
from loomcycle.client import _run_request_from_dict


def _make_client() -> LoomcycleClient:
    channel = grpc.aio.insecure_channel("127.0.0.1:1")
    return LoomcycleClient(channel=channel)


def _async_returning(result: Any):
    captured: dict = {}

    async def fn(req, metadata=None):
        captured["req"] = req
        captured["metadata"] = metadata
        return result

    return fn, captured


class _EmptyStream:
    def __aiter__(self):
        return self

    async def __anext__(self):
        raise StopAsyncIteration


@pytest.mark.asyncio
async def test_spawn_run_batch_builds_children_and_decodes_envelope():
    client = _make_client()
    resp = pb.BatchSpawnResult(
        spawned=2,
        results=[
            pb.SpawnResult(agent_id="a1", run_id="r1", status="completed", final_text="hi"),
            pb.SpawnResult(agent_id="a2", run_id="r2", status="failed", error="boom"),
        ],
    )
    fake, captured = _async_returning(resp)
    client._stub.SpawnRunBatch = fake  # type: ignore[attr-defined]

    out = await client.spawn_run_batch(
        [
            {"agent": "reviewer", "segments": [], "user_tier": "pro"},
            {"agent": "reviewer", "segments": []},
        ],
        timeout_ms=5000,
    )
    # Request: two RunRequest children, mode default "join", timeout threaded.
    req = captured["req"]
    assert len(req.spawns) == 2
    assert req.spawns[0].agent == "reviewer"
    assert req.spawns[0].user_tier == "pro"
    assert req.mode == "join"
    assert req.timeout_ms == 5000
    # Response: index-aligned envelope, per-child failure in-envelope.
    assert out["spawned"] == 2
    assert out["results"][0]["status"] == "completed"
    assert out["results"][0]["final_text"] == "hi"
    assert out["results"][1]["status"] == "failed"
    assert out["results"][1]["error"] == "boom"


@pytest.mark.asyncio
async def test_spawn_run_batch_detach_sends_the_mode_and_decodes_running_handles():
    client = _make_client()
    resp = pb.BatchSpawnResult(
        spawned=2,
        results=[
            pb.SpawnResult(agent_id="a1", run_id="r1", session_id="s1", status="running"),
            pb.SpawnResult(status="failed", error="unknown agent"),
        ],
    )
    fake, captured = _async_returning(resp)
    client._stub.SpawnRunBatch = fake  # type: ignore[attr-defined]

    out = await client.spawn_run_batch(
        [{"agent": "reviewer", "segments": []}, {"agent": "nope", "segments": []}],
        mode="detach",
    )
    req = captured["req"]
    assert req.mode == "detach"
    assert req.timeout_ms == 0
    assert out["results"][0]["status"] == "running"
    assert out["results"][0]["run_id"] == "r1"
    assert out["results"][1]["status"] == "failed"


@pytest.mark.asyncio
async def test_delete_run_tree_sends_the_id_and_decodes_the_counts():
    client = _make_client()
    resp = pb.DeleteRunTreeResult(
        run_id="r1",
        deleted_runs=3,
        counts={"runs": 3, "events": 12},
        kept={"usage_ledger": "kept by design"},
        not_reached=[
            pb.RunTreeNotReached(name="snapshots", count=0, reason="a copy"),
            pb.RunTreeNotReached(name="retention_exports", reason="files"),
            pb.RunTreeNotReached(name="derived_facts", count=5000, count_is_floor=True, reason="memory"),
        ],
    )
    fake, captured = _async_returning(resp)
    client._stub.DeleteRunTree = fake  # type: ignore[attr-defined]

    out = await client.delete_run_tree("r1")
    assert captured["req"].run_id == "r1"
    assert captured["req"].session_id == ""
    assert out == {
        "run_id": "r1",
        "session_id": "",
        "deleted_runs": 3,
        "counts": {"runs": 3, "events": 12},
        "kept": {"usage_ledger": "kept by design"},
        # A count of 0 is a count; a count that was not computed is absent.
        "not_reached": [
            {"name": "snapshots", "count": 0, "reason": "a copy"},
            {"name": "retention_exports", "reason": "files"},
            {"name": "derived_facts", "count": 5000, "count_is_floor": True, "reason": "memory"},
        ],
    }

    await client.delete_run_tree(session_id="s1")
    assert captured["req"].run_id == ""
    assert captured["req"].session_id == "s1"


@pytest.mark.asyncio
async def test_compact_run_decodes_result():
    client = _make_client()
    resp = pb.CompactRunResult(
        run_id="r1", compacted=True, before_tokens=1000, after_tokens=300, applied="live"
    )
    fake, captured = _async_returning(resp)
    client._stub.CompactRun = fake  # type: ignore[attr-defined]

    out = await client.compact_run("r1", reason="manual")
    assert captured["req"].run_id == "r1"
    assert captured["req"].reason == "manual"
    assert out == {
        "run_id": "r1",
        "compacted": True,
        "before_tokens": 1000,
        "after_tokens": 300,
        "applied": "live",
    }


@pytest.mark.asyncio
async def test_cancel_turn_decodes_result():
    client = _make_client()
    resp = pb.CancelTurnResponse(run_id="r1", stopped=True, parked=True)
    fake, captured = _async_returning(resp)
    client._stub.CancelTurn = fake  # type: ignore[attr-defined]

    out = await client.cancel_turn("r1", reason="too slow")
    assert captured["req"].run_id == "r1"
    assert captured["req"].reason == "too slow"
    assert out == {"run_id": "r1", "stopped": True, "parked": True}


@pytest.mark.asyncio
async def test_resolve_interrupt_answer_decodes_result():
    client = _make_client()
    resp = pb.ResolveInterruptResponse(interrupt_id="i1", status="resolved")
    fake, captured = _async_returning(resp)
    client._stub.ResolveInterrupt = fake  # type: ignore[attr-defined]

    out = await client.resolve_interrupt("r1", "i1", answer="Yes")
    req = captured["req"]
    assert req.run_id == "r1"
    assert req.interrupt_id == "i1"
    assert req.answer == "Yes"
    assert req.disposition == ""
    assert out == {"interrupt_id": "i1", "status": "resolved"}


@pytest.mark.asyncio
async def test_resolve_interrupt_sends_a_typed_answer():
    client = _make_client()
    fake, captured = _async_returning(pb.ResolveInterruptResponse(interrupt_id="i1", status="resolved"))
    client._stub.ResolveInterrupt = fake  # type: ignore[attr-defined]

    await client.resolve_interrupt("r1", "i1", action="release", count=2)
    req = captured["req"]
    assert (req.answer, req.action, req.count, req.state) == ("", "release", 2, "")


@pytest.mark.asyncio
async def test_cancel_interrupt_sends_declined_without_answer():
    client = _make_client()
    resp = pb.ResolveInterruptResponse(interrupt_id="i1", status="declined")
    fake, captured = _async_returning(resp)
    client._stub.ResolveInterrupt = fake  # type: ignore[attr-defined]

    out = await client.cancel_interrupt("r1", "i1")
    req = captured["req"]
    assert req.disposition == "declined"
    assert req.answer == ""
    assert out == {"interrupt_id": "i1", "status": "declined"}


@pytest.mark.asyncio
async def test_resolve_probe_decodes_matrix():
    client = _make_client()
    resp = pb.ResolverMatrixResponse()
    prov = resp.providers["anthropic"]
    prov.excluded = False
    prov.reachable = True
    prov.models["claude-opus-4-8"].listed = True
    prov.models["claude-opus-4-8"].stalled = False
    fake, _ = _async_returning(resp)
    client._stub.ResolveProbe = fake  # type: ignore[attr-defined]

    out = await client.resolve_probe()
    assert out["providers"]["anthropic"]["reachable"] is True
    assert out["providers"]["anthropic"]["models"]["claude-opus-4-8"]["listed"] is True


class _CaptureRunStub:
    def __init__(self) -> None:
        self.last_run_req = None

    def Run(self, req, metadata=None):
        self.last_run_req = req
        return _EmptyStream()


@pytest.mark.asyncio
async def test_run_streaming_threads_sampling_preserving_zero_temperature():
    """The exp7/F33 contract: an explicit temperature 0.0 is
    deterministic, NOT dropped as falsy. Proto3 optional presence
    distinguishes set-to-zero from unset."""
    stub = _CaptureRunStub()
    client = _make_client()
    client._stub = stub  # type: ignore[assignment]

    async for _ in client.run_streaming(
        agent="default",
        segments=[],
        sampling={"temperature": 0.0, "top_p": 0.9, "stop": ["END"]},
        compaction={"enabled": True, "keep_last_n": 8},
    ):
        pass

    req = stub.last_run_req
    assert req.HasField("sampling")
    assert req.sampling.HasField("temperature")
    assert req.sampling.temperature == 0.0
    assert req.sampling.top_p == 0.9
    assert list(req.sampling.stop) == ["END"]
    # top_k was not supplied → unset (presence false).
    assert not req.sampling.HasField("top_k")
    assert req.HasField("compaction")
    assert req.compaction.enabled is True
    assert req.compaction.keep_last_n == 8


@pytest.mark.asyncio
async def test_run_streaming_omits_sampling_when_not_supplied():
    stub = _CaptureRunStub()
    client = _make_client()
    client._stub = stub  # type: ignore[assignment]
    async for _ in client.run_streaming(agent="default", segments=[]):
        pass
    assert not stub.last_run_req.HasField("sampling")
    assert not stub.last_run_req.HasField("compaction")


@pytest.mark.asyncio
async def test_run_continue_and_batch_child_thread_prompt_cache():
    """RFC IL: a run's own prompt_cache reaches the request on each path; an
    absent key stays empty (inherit), an absent block stays unset."""
    stub = _CaptureRunStub()
    stub.Continue = stub.Run  # type: ignore[attr-defined]
    client = _make_client()
    client._stub = stub  # type: ignore[assignment]

    async for _ in client.run_streaming(
        agent="default", segments=[], prompt_cache={"conversation": "off", "ttl": "1h"}
    ):
        pass
    assert stub.last_run_req.prompt_cache.conversation == "off"
    assert stub.last_run_req.prompt_cache.ttl == "1h"

    async for _ in client.continue_session(session_id="s1", segments=[], prompt_cache={"ttl": "5m"}):
        pass
    assert stub.last_run_req.prompt_cache.conversation == ""
    assert stub.last_run_req.prompt_cache.ttl == "5m"

    async for _ in client.run_streaming(agent="default", segments=[]):
        pass
    assert not stub.last_run_req.HasField("prompt_cache")

    child = _run_request_from_dict({"agent": "a", "prompt_cache": {"ttl": "1h"}})
    assert child.prompt_cache.ttl == "1h"


@pytest.mark.asyncio
async def test_run_streaming_threads_max_context_tokens():
    """RFC CJ per-run context-window override rides run_streaming through to the
    RunRequest scalar; unset stays 0 (inherit the agent def)."""
    stub = _CaptureRunStub()
    client = _make_client()
    client._stub = stub  # type: ignore[assignment]

    async for _ in client.run_streaming(agent="default", segments=[], max_context_tokens=131072):
        pass
    assert stub.last_run_req.max_context_tokens == 131072

    async for _ in client.run_streaming(agent="default", segments=[]):
        pass
    assert stub.last_run_req.max_context_tokens == 0


@pytest.mark.asyncio
async def test_run_streaming_threads_tool_choice():
    """RFC DI: a per-run tool_choice reaches the wire field for field; an
    unset one leaves the field absent so the run inherits the agent's."""
    stub = _CaptureRunStub()
    client = _make_client()
    client._stub = stub  # type: ignore[assignment]

    async for _ in client.run_streaming(
        agent="default",
        segments=[],
        tool_choice={"mode": "tool", "name": "WebSearch", "until": "until_called"},
    ):
        pass
    req = stub.last_run_req
    assert req.HasField("tool_choice")
    assert (req.tool_choice.mode, req.tool_choice.name, req.tool_choice.until) == (
        "tool",
        "WebSearch",
        "until_called",
    )

    async for _ in client.run_streaming(agent="default", segments=[]):
        pass
    assert not stub.last_run_req.HasField("tool_choice")


@pytest.mark.asyncio
async def test_run_streaming_threads_output_format():
    """RFC DI: a per-run output_format reaches the wire with the schema as
    JSON bytes; an unset one leaves the field absent (inherit the agent's)."""
    stub = _CaptureRunStub()
    client = _make_client()
    client._stub = stub  # type: ignore[assignment]

    schema = {"type": "object", "properties": {"ok": {"type": "boolean"}}}
    async for _ in client.run_streaming(
        agent="default",
        segments=[],
        output_format={"type": "json_schema", "name": "verdict", "schema": schema},
    ):
        pass
    req = stub.last_run_req
    assert req.HasField("output_format")
    assert (req.output_format.type, req.output_format.name) == ("json_schema", "verdict")
    assert json.loads(req.output_format.schema) == schema

    async for _ in client.run_streaming(agent="default", segments=[]):
        pass
    assert not stub.last_run_req.HasField("output_format")
