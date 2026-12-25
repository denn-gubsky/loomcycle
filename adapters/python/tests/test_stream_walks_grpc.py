"""stream_walks — many team walks live (StreamWalks RPC). Stub-mock test: the
request carries the filter and every frame kind is decoded."""

from __future__ import annotations

from unittest.mock import MagicMock

import pytest

from loomcycle import LoomcycleClient
from loomcycle._generated import loomcycle_pb2 as pb


@pytest.mark.asyncio
async def test_stream_walks_sends_the_filter_and_decodes_every_frame():
    async def frames():
        yield pb.WalkStreamFrame(open=pb.WalkStreamOpen())
        yield pb.WalkStreamFrame(run_state=pb.RunStateEvent(run_id="r_m"))
        yield pb.WalkStreamFrame(run_state=pb.RunStateEvent(run_id="r_w", needs_person=pb.NeedsPerson(count=0)))
        yield pb.WalkStreamFrame(gap=pb.WalkStreamGap(lost=3))

    client = LoomcycleClient(target="localhost:0")
    client._stub = MagicMock()
    client._stub.StreamWalks = MagicMock(side_effect=lambda *_a, **_k: frames())
    got = [f async for f in client.stream_walks(labels={"project": "p1"}, team="dev", walks_only=True)]

    assert [f["kind"] for f in got] == ["open", "event", "event", "gap"]
    assert got[1]["event"]["needs_person"] is None  # says nothing about it
    assert got[2]["event"]["needs_person"] == {"count": 0, "waits": [], "partial": False}
    assert got[3]["lost"] == 3
    req = client._stub.StreamWalks.call_args.args[0]
    assert (dict(req.labels), req.team, req.walks_only, req.tenant) == ({"project": "p1"}, "dev", True, "")
