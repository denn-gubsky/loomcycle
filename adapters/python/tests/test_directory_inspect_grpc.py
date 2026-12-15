"""directory_inspect over gRPC: git_author (RFC IF Q5) reaches the returned
mapping when the server sets it, and is None when it does not (any
git.author mode other than user)."""

import grpc
import pytest

from loomcycle import LoomcycleClient
from loomcycle._generated import loomcycle_pb2 as pb


def _client(resp: pb.DirectoryInspectResponse) -> LoomcycleClient:
    class _Stub:
        async def DirectoryInspect(self, req, metadata=None):
            return resp

    client = LoomcycleClient(channel=grpc.aio.insecure_channel("127.0.0.1:1"))
    client._stub = _Stub()  # type: ignore[assignment]
    return client


@pytest.mark.asyncio
async def test_inspect_returns_the_git_author_when_set():
    resp = pb.DirectoryInspectResponse(
        tenant="acme",
        subject="anna",
        git_author=pb.GitAuthor(name="Anna K", email="anna@acme.users.loomcycle.invalid", source="fallback"),
    )
    got = await _client(resp).directory_inspect("anna")
    assert got["git_author"] == {
        "name": "Anna K",
        "email": "anna@acme.users.loomcycle.invalid",
        "source": "fallback",
    }


@pytest.mark.asyncio
async def test_inspect_git_author_is_none_when_unset():
    got = await _client(pb.DirectoryInspectResponse(tenant="acme", subject="anna")).directory_inspect("anna")
    assert got["git_author"] is None
