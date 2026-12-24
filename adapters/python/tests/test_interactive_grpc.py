"""RFC AI — interactive-session gRPC parity: run_input, stream_run, and the
``interactive=True`` flag on run_streaming / continue_session.

Stub-mock pattern (no live server). The server-side path is covered by
internal/api/grpc/interactive_test.go.
"""

from __future__ import annotations

from typing import Any, Iterable

import grpc.aio
import pytest

from loomcycle import LoomcycleClient
from loomcycle._generated import loomcycle_pb2 as pb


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


class _FakeStream:
    def __init__(self, frames: Iterable[pb.Event]) -> None:
        self._frames = list(frames)

    def __aiter__(self):
        return _FakeStreamIter(self._frames)


class _FakeStreamIter:
    def __init__(self, frames):
        self._iter = iter(frames)

    def __aiter__(self):
        return self

    async def __anext__(self):
        try:
            return next(self._iter)
        except StopIteration:
            raise StopAsyncIteration


@pytest.mark.asyncio
async def test_run_input_builds_request_and_decodes_response():
    client = _make_client()
    fake, captured = _async_returning(pb.RunInputResponse(run_id="r_abc", delivered=True))
    client._stub.RunInput = fake  # type: ignore[attr-defined]

    out = await client.run_input("r_abc", "focus on the failing test")

    assert captured["req"].run_id == "r_abc"
    assert captured["req"].text == "focus on the failing test"
    assert out == {"run_id": "r_abc", "delivered": True}


@pytest.mark.asyncio
async def test_run_streaming_sets_interactive_flag():
    client = _make_client()
    captured: dict = {}

    def fake_run(req, metadata=None):
        captured["req"] = req
        return _FakeStream([])

    client._stub.Run = fake_run  # type: ignore[attr-defined]

    async for _ in client.run_streaming(agent="chat", segments=[], interactive=True):
        pass
    assert captured["req"].interactive is True


@pytest.mark.asyncio
async def test_stream_run_yields_interactive_events():
    client = _make_client()
    frames = [
        pb.Event(type="text", text="working"),
        pb.Event(type="awaiting_input", awaiting_input=pb.AwaitingInput(since_turn=3)),
        pb.Event(type="steer", user_input=pb.UserInput(text="ship it", source="replay")),
    ]
    captured: dict = {}

    def fake_stream(req, metadata=None):
        captured["req"] = req
        return _FakeStream(frames)

    client._stub.StreamRun = fake_stream  # type: ignore[attr-defined]

    events = [ev async for ev in client.stream_run("r_abc", from_seq=7)]

    assert captured["req"].run_id == "r_abc"
    assert captured["req"].from_seq == 7
    # re-attach has no synthetic session/agent frames → all 3 frames surface.
    assert [e.type for e in events] == ["text", "awaiting_input", "steer"]
    assert events[1].awaiting_input is not None
    assert events[1].awaiting_input.since_turn == 3
    assert events[2].user_input is not None
    assert events[2].user_input.text == "ship it"
    assert events[2].user_input.source == "replay"


@pytest.mark.asyncio
async def test_stream_run_carries_the_children_wait_payloads():
    # A run that ended its turn with background children outstanding, and the
    # note that ends that wait: the payloads say which children and what the
    # note told the run, not only the frame types.
    client = _make_client()
    frames = [
        pb.Event(
            type="awaiting_children",
            awaiting_children=pb.AwaitingChildren(child_run_ids=["r_1", "r_2"], since_turn=2),
        ),
        pb.Event(
            type="children_note",
            children_note=pb.ChildrenNote(text="Background child r_1 finished: completed.", child_run_ids=["r_1"]),
        ),
    ]

    def fake_stream(req, metadata=None):
        return _FakeStream(frames)

    client._stub.StreamRun = fake_stream  # type: ignore[attr-defined]

    events = [ev async for ev in client.stream_run("r_parent")]

    assert [e.type for e in events] == ["awaiting_children", "children_note"]
    assert events[0].awaiting_children is not None
    assert events[0].awaiting_children.child_run_ids == ("r_1", "r_2")
    assert events[0].awaiting_children.since_turn == 2
    assert events[1].children_note is not None
    assert events[1].children_note.text == "Background child r_1 finished: completed."
    assert events[1].children_note.child_run_ids == ("r_1",)


@pytest.mark.asyncio
async def test_run_input_sends_content_blocks_instead_of_text():
    client = _make_client()
    fake, captured = _async_returning(pb.RunInputResponse(run_id="r_abc", delivered=True))
    client._stub.RunInput = fake  # type: ignore[attr-defined]

    await client.run_input(
        "r_abc",
        content=[
            {"type": "trusted-text", "text": "check this"},
            {"type": "untrusted-block", "kind": "attached_file", "text": '{"ref":"volume:inbox:documents/a.pdf"}'},
        ],
    )

    req = captured["req"]
    assert req.text == ""
    assert [(b.type, b.kind, b.text) for b in req.content] == [
        ("trusted-text", "", "check this"),
        ("untrusted-block", "attached_file", '{"ref":"volume:inbox:documents/a.pdf"}'),
    ]


@pytest.mark.asyncio
async def test_wake_on_child_end_reaches_every_request_path():
    # RFC IA: the option rides beside interactive on a run, a continuation,
    # a steered turn's overrides and a retune; None leaves a retune's unset.
    client = _make_client()
    captured: dict = {}

    def fake_stream(req, metadata=None):
        captured.setdefault("streams", []).append(req)
        return _FakeStream([])

    client._stub.Run = fake_stream  # type: ignore[attr-defined]
    client._stub.Continue = fake_stream  # type: ignore[attr-defined]
    async for _ in client.run_streaming(agent="chat", segments=[], interactive=True, wake_on_child_end=True):
        pass
    async for _ in client.continue_session(session_id="s1", segments=[], wake_on_child_end=True):
        pass
    assert [r.wake_on_child_end for r in captured["streams"]] == [True, True]

    fake, got = _async_returning(pb.RunInputResponse(run_id="r1", delivered=True))
    client._stub.RunInput = fake  # type: ignore[attr-defined]
    await client.run_input("r1", "go on", wake_on_child_end=False)
    assert got["req"].HasField("wake_on_child_end") and got["req"].wake_on_child_end is False

    fake, got = _async_returning(pb.RetuneRunResponse(run_id="r1", retuned=True))
    client._stub.RetuneRun = fake  # type: ignore[attr-defined]
    await client.retune_run("r1", wake_on_child_end=True, interactive_ttl_seconds=0)
    assert got["req"].HasField("interactive_ttl_seconds") and got["req"].interactive_ttl_seconds == 0
    assert got["req"].wake_on_child_end is True
    await client.retune_run("r1", max_tokens=10)
    assert not got["req"].HasField("wake_on_child_end")


@pytest.mark.asyncio
async def test_stream_run_marks_a_waking_children_note():
    client = _make_client()
    frames = [
        pb.Event(type="children_note", children_note=pb.ChildrenNote(text="woke", child_run_ids=["r_1"], wake=True)),
        pb.Event(type="children_note", children_note=pb.ChildrenNote(text="noted", child_run_ids=["r_2"])),
    ]
    client._stub.StreamRun = lambda req, metadata=None: _FakeStream(frames)  # type: ignore[attr-defined]
    events = [ev async for ev in client.stream_run("r_parent")]
    assert [e.children_note.wake for e in events] == [True, False]
