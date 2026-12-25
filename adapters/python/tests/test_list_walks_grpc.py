"""list_walks — team walks by label, team and status (ListWalks RPC). Stub-mock
pattern; the server side is covered in internal/api/grpc/list_walks_test.go."""

from __future__ import annotations

import grpc.aio
import pytest

from loomcycle import LoomcycleClient
from loomcycle._generated import loomcycle_pb2 as pb


@pytest.mark.asyncio
async def test_list_walks_sends_the_filter_and_decodes_the_page():
    client = LoomcycleClient(channel=grpc.aio.insecure_channel("127.0.0.1:1"))
    seen: list = []

    async def fake(req, metadata=None):
        seen.append(req)
        return pb.ListWalksResponse(
            walks=[pb.Agent(run_id="r_w", team="dev", terminal="done", parent_context=pb.ParentContext(labels={"project": "p1"}))],
            next_cursor="run_1_r_w",
        )

    client._stub.ListWalks = fake  # type: ignore[attr-defined]
    page = await client.list_walks(labels={"project": "p1"}, team="dev", statuses=["running", "failed"], limit=5, cursor="c")
    req = seen[0]
    assert (dict(req.labels), req.team, list(req.statuses), req.limit, req.cursor) == ({"project": "p1"}, "dev", ["running", "failed"], 5, "c")
    walk = page["walks"][0]
    assert (walk["run_id"], walk["team"], walk["terminal"], walk["parent_context"]["labels"]) == ("r_w", "dev", "done", {"project": "p1"})
    assert page["next_cursor"] == "run_1_r_w"

    await client.list_walks()
    assert seen[1] == pb.ListWalksRequest()
