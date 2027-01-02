"""Walk groups over the WalkGroup RPC, and the refusal of a team start in one."""

import json

import grpc
import pytest

from loomcycle import LoomcycleClient
from loomcycle._generated import loomcycle_pb2 as pb
from loomcycle.errors import SubstrateToolRefusedError


class _Stub:
    def __init__(self, groups=(), refusal: str = "") -> None:
        self.resp = pb.WalkGroupResponse(groups=groups)
        self.refusal = refusal
        self.last = None

    async def WalkGroup(self, req, metadata=None):
        self.last = req
        return self.resp

    async def TeamDef(self, req, metadata=None):
        return pb.SubstrateResponse(output_json=self.refusal.encode(), is_error=True)


def _client(stub: _Stub) -> LoomcycleClient:
    client = LoomcycleClient(channel=grpc.aio.insecure_channel("127.0.0.1:1"))
    client._stub = stub  # type: ignore[assignment]
    return client


_ENTRY = pb.WalkGroupEntry(
    tenant="acme", name="dev", max_running=3, running=2, queued=1, updated_at="2027-01-02T10:00:00Z", updated_by="ops"
)
_DICT = {
    "tenant": "acme",
    "name": "dev",
    "max_running": 3,
    "running": 2,
    "queued": 1,
    "updated_at": "2027-01-02T10:00:00Z",
    "updated_by": "ops",
}


@pytest.mark.asyncio
async def test_list_set_and_delete_send_their_op():
    stub = _Stub([_ENTRY])
    client = _client(stub)
    assert await client.list_walk_groups(tenant="globex") == [_DICT]
    assert (stub.last.op, stub.last.tenant) == ("list", "globex")
    assert await client.set_walk_group(name="dev", max_running=3) == _DICT
    assert (stub.last.op, stub.last.name, stub.last.max_running, stub.last.tenant) == ("set", "dev", 3, "")
    assert await client.delete_walk_group(name="dev") is None
    assert (stub.last.op, stub.last.name) == ("delete", "dev")


@pytest.mark.asyncio
async def test_a_start_its_group_refused_carries_the_code():
    body = json.dumps({"code": "walk_limit", "error": "the group is full", "group": "dev"})
    with pytest.raises(SubstrateToolRefusedError) as e:
        await _client(_Stub(refusal=body)).team_def({"op": "run", "name": "dev", "admission": "reject"})
    assert (e.value.reason, e.value.message) == ("walk_limit", "the group is full")


@pytest.mark.asyncio
@pytest.mark.parametrize("text", ["run: no such team", '{"code": "other", "error": "x"}', "[]"])
async def test_any_other_refusal_keeps_its_text(text):
    with pytest.raises(SubstrateToolRefusedError) as e:
        await _client(_Stub(refusal=text)).team_def({"op": "run", "name": "dev"})
    assert e.value.message == text
