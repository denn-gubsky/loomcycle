"""RFC IS — the suggested next message over gRPC: the per-run block on a
run, a continuation and a configured run, the two run_input flags, and the
prompt_suggestion event payload.

Stub-mock pattern (no live server). The server side is covered by
internal/api/grpc/run_suggestions_test.go and
internal/api/http/suggestions_grpc_test.go.
"""

from __future__ import annotations

import grpc.aio
import pytest

from loomcycle import LoomcycleClient, PromptSuggestion
from loomcycle._generated import loomcycle_pb2 as pb
from loomcycle.events import AgentEvent


def _make_client() -> LoomcycleClient:
    return LoomcycleClient(channel=grpc.aio.insecure_channel("127.0.0.1:1"))


class _EmptyStream:
    def __aiter__(self):
        return self

    async def __anext__(self):
        raise StopAsyncIteration


class _CaptureStub:
    def __init__(self) -> None:
        self.last_run_req = None
        self.last_input_req = None
        self.last_configured_req = None

    def Run(self, req, metadata=None):
        self.last_run_req = req
        return _EmptyStream()

    Continue = Run

    async def RunInput(self, req, metadata=None):
        self.last_input_req = req
        return pb.RunInputResponse(run_id=req.run_id, delivered=True)

    async def CreateConfiguredRun(self, req, metadata=None):
        self.last_configured_req = req
        return pb.ConfiguredRun(run_id="r1")


@pytest.mark.asyncio
async def test_run_continue_and_configured_run_thread_suggestions():
    """A set key reaches the request with presence (enabled False is sent,
    not dropped as falsy); an absent key stays unset; an absent block stays
    unset."""
    stub = _CaptureStub()
    client = _make_client()
    client._stub = stub  # type: ignore[assignment]

    async for _ in client.run_streaming(agent="chat", segments=[], suggestions={"enabled": False, "max_words": 6}):
        pass
    req = stub.last_run_req
    assert req.suggestions.HasField("enabled") and req.suggestions.enabled is False
    assert req.suggestions.max_words == 6

    async for _ in client.continue_session(session_id="s1", segments=[], suggestions={"max_words": 20}):
        pass
    req = stub.last_run_req
    assert not req.suggestions.HasField("enabled")
    assert req.suggestions.max_words == 20

    async for _ in client.run_streaming(agent="chat", segments=[]):
        pass
    assert not stub.last_run_req.HasField("suggestions")

    await client.create_configured_run(agent="chat", segments=[], interactive=True, suggestions={"enabled": True})
    assert stub.last_configured_req.suggestions.enabled is True


@pytest.mark.asyncio
async def test_run_input_sends_the_suggestion_flags():
    stub = _CaptureStub()
    client = _make_client()
    client._stub = stub  # type: ignore[assignment]

    await client.run_input("r1", "Run the tests now", suggestion_used=True, skip_suggestion=True)
    assert stub.last_input_req.suggestion_used is True
    assert stub.last_input_req.skip_suggestion is True

    await client.run_input("r1", "something else")
    assert stub.last_input_req.suggestion_used is False
    assert stub.last_input_req.skip_suggestion is False


def test_the_prompt_suggestion_payload_is_decoded():
    ev = pb.Event(type="prompt_suggestion", prompt_suggestion=pb.PromptSuggestion(text="Run the tests now", since_turn=2))
    got = AgentEvent._from_proto(ev)
    assert got.prompt_suggestion == PromptSuggestion(text="Run the tests now", since_turn=2)
    assert AgentEvent._from_proto(pb.Event(type="text", text="x")).prompt_suggestion is None
