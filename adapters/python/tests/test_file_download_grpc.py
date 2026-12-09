"""RFC HS P4 — download_run_inbox_file / download_volume_file over the
server-streaming DownloadRunInboxFile / DownloadVolumeFile RPCs.

Stub-mock pattern (no live server). Who may download what is decided by the
server and covered by internal/api/http/file_download_grpc_test.go.
"""

from __future__ import annotations

import grpc
import grpc.aio
import pytest

from loomcycle import LoomcycleClient
from loomcycle._generated import loomcycle_pb2 as pb
from loomcycle.errors import LoomcycleError


def _make_client() -> LoomcycleClient:
    channel = grpc.aio.insecure_channel("127.0.0.1:1")
    return LoomcycleClient(channel=channel)


def _info(**kw) -> pb.FileDownloadChunk:
    base = dict(
        name="minutes.pdf",
        media_type="application/pdf",
        size=10,
        sha256="ab",
        origin="run",
        modified_at=1,
        offset=0,
        length=10,
    )
    base.update(kw)
    return pb.FileDownloadChunk(info=pb.FileDownloadInfo(**base))


class _Stream:
    """An async iterator over the server's messages, raising err at the end
    when one is given, as a grpc.aio UnaryStreamCall would."""

    def __init__(self, items, err=None):
        self._items = list(items)
        self._err = err

    def __aiter__(self):
        return self

    async def __anext__(self):
        if self._items:
            return self._items.pop(0)
        if self._err is not None:
            raise self._err
        raise StopAsyncIteration


@pytest.mark.asyncio
async def test_download_volume_file_joins_the_pieces_after_the_info():
    client = _make_client()
    captured: dict = {}

    def fake(req, metadata=None):
        captured["req"] = req
        return _Stream(
            [
                _info(),
                pb.FileDownloadChunk(data=b"01234"),
                pb.FileDownloadChunk(data=b"56789"),
            ]
        )

    client._stub.DownloadVolumeFile = fake  # type: ignore[attr-defined]
    out = await client.download_volume_file("docs", "volume:docs:board/minutes.pdf", offset=0, length=0)

    req = captured["req"]
    assert (req.volume, req.path, req.offset, req.length) == ("docs", "board/minutes.pdf", 0, 0)
    assert out == {
        "name": "minutes.pdf",
        "media_type": "application/pdf",
        "size": 10,
        "sha256": "ab",
        "origin": "run",
        "modified_at": 1,
        "offset": 0,
        "length": 10,
        "data": b"0123456789",
    }


@pytest.mark.asyncio
async def test_download_run_inbox_file_sends_the_range_and_strips_the_inbox_prefix():
    client = _make_client()
    captured: dict = {}

    def fake(req, metadata=None):
        captured["req"] = req
        return _Stream([_info(offset=4, length=2), pb.FileDownloadChunk(data=b"45")])

    client._stub.DownloadRunInboxFile = fake  # type: ignore[attr-defined]
    out = await client.download_run_inbox_file("r_1", "volume:inbox:documents/a.pdf", offset=4, length=2)

    req = captured["req"]
    assert (req.run_id, req.path, req.offset, req.length) == ("r_1", "documents/a.pdf", 4, 2)
    assert out["data"] == b"45" and out["offset"] == 4 and out["size"] == 10


@pytest.mark.asyncio
async def test_iter_volume_file_yields_the_info_then_each_piece():
    client = _make_client()
    client._stub.DownloadVolumeFile = lambda req, metadata=None: _Stream(  # type: ignore[attr-defined]
        [_info(), pb.FileDownloadChunk(data=b"ab"), pb.FileDownloadChunk(data=b"cd")]
    )
    pieces = [p async for p in client.iter_volume_file("docs", "a.pdf")]
    assert pieces[0]["sha256"] == "ab" and "data" not in pieces[0]
    assert [p["data"] for p in pieces[1:]] == [b"ab", b"cd"]


@pytest.mark.asyncio
async def test_a_refused_download_raises_the_typed_error():
    client = _make_client()
    err = grpc.aio.AioRpcError(
        code=grpc.StatusCode.NOT_FOUND,
        initial_metadata=grpc.aio.Metadata(),
        trailing_metadata=grpc.aio.Metadata(),
        details="not found",
    )
    client._stub.DownloadVolumeFile = lambda req, metadata=None: _Stream([], err)  # type: ignore[attr-defined]
    with pytest.raises(LoomcycleError) as ei:
        await client.download_volume_file("docs", "a.pdf")
    assert ei.value.code == grpc.StatusCode.NOT_FOUND


@pytest.mark.asyncio
async def test_a_stream_with_no_info_is_an_error_not_an_empty_file():
    client = _make_client()
    client._stub.DownloadVolumeFile = lambda req, metadata=None: _Stream([])  # type: ignore[attr-defined]
    with pytest.raises(LoomcycleError):
        await client.download_volume_file("docs", "a.pdf")
