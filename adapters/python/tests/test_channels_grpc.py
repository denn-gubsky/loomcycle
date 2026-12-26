"""v0.8.0 — channel ops + run-state stream gRPC parity:
list_channels, publish_channel, subscribe_channel, peek_channel,
ack_channel, await_channels, broadcast_channels, stream_user_run_states.

Stub-mock pattern (no live server). Server-side path covered by
internal/api/grpc/server_test.go + n8n.go tests.
"""

from __future__ import annotations

import json
from typing import Any, List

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


@pytest.mark.asyncio
async def test_list_channels_decodes_descriptors():
    client = _make_client()
    resp = pb.ListChannelsResponse(
        channels=[pb.ChannelDescriptor(name="alarms", scope="global", message_count=3)]
    )
    fake, _ = _async_returning(resp)
    client._stub.ListChannels = fake  # type: ignore[attr-defined]
    out = await client.list_channels()
    assert out == [
        {
            "name": "alarms",
            "scope": "global",
            "semantic": "",
            "publisher": "",
            "period": "",
            "default_ttl": 0,
            "max_messages": 0,
            "message_count": 3,
            "oldest_visible_at": "",
            "newest_visible_at": "",
            "description": "",
            "hold": False,
            "source": "",
            "hooks_json": b"",
            "held_count": 0,
            "awaiting_hooks_count": 0,
            "webhooks_json": b"",
        }
    ]


@pytest.mark.asyncio
async def test_list_channels_carries_the_webhook_bindings():
    client = _make_client()
    bound = b'[{"name":"tickets","params":{"queue":"support"}}]'
    resp = pb.ListChannelsResponse(
        channels=[pb.ChannelDescriptor(name="alarms", scope="tenant", webhooks_json=bound)]
    )
    fake, _ = _async_returning(resp)
    client._stub.ListChannels = fake  # type: ignore[attr-defined]
    out = await client.list_channels()
    assert json.loads(out[0]["webhooks_json"]) == [{"name": "tickets", "params": {"queue": "support"}}]


@pytest.mark.asyncio
async def test_publish_channel_threads_payload_bytes_and_decodes():
    client = _make_client()
    resp = pb.PublishChannelResponse(msg_id="m1", channel="c", created_at="2026-01-01T00:00:00Z")
    fake, captured = _async_returning(resp)
    client._stub.PublishChannel = fake  # type: ignore[attr-defined]
    out = await client.publish_channel("c", payload=b'{"x":1}', scope="user", scope_id="u1")
    req = captured["req"]
    assert req.channel == "c"
    assert req.scope == "user"
    assert req.scope_id == "u1"
    assert req.payload == b'{"x":1}'
    assert out["msg_id"] == "m1"
    assert out["subject_known"] is None


@pytest.mark.asyncio
async def test_publish_and_broadcast_say_when_the_user_is_unknown():
    client = _make_client()
    fake, _ = _async_returning(pb.PublishChannelResponse(msg_id="m1", subject_known=False))
    client._stub.PublishChannel = fake  # type: ignore[attr-defined]
    out = await client.publish_channel("c", payload=b"{}", scope="user", scope_id="nobody")
    assert out["subject_known"] is False
    fake, _ = _async_returning(pb.BroadcastChannelsResponse(published=1, subject_known=False))
    client._stub.BroadcastChannels = fake  # type: ignore[attr-defined]
    out = await client.broadcast_channels(["c"], payload=b"{}", scope="user", scope_id="nobody")
    assert out["subject_known"] is False


@pytest.mark.asyncio
async def test_subscribe_channel_decodes_messages_and_cursor():
    client = _make_client()
    resp = pb.SubscribeChannelResponse(
        channel="c",
        messages=[pb.ChannelMessage(id="m1", value=b'{"a":1}', published_at="2026-01-01T00:00:00Z")],
        next_cursor="cur_1",
    )
    fake, captured = _async_returning(resp)
    client._stub.SubscribeChannel = fake  # type: ignore[attr-defined]
    out = await client.subscribe_channel("c", from_cursor="cur_0", max_messages=5, wait_ms=100)
    assert captured["req"].from_cursor == "cur_0"
    assert captured["req"].wait_ms == 100
    assert out["next_cursor"] == "cur_1"
    assert out["messages"][0]["id"] == "m1"
    assert out["messages"][0]["value"] == b'{"a":1}'


@pytest.mark.asyncio
async def test_peek_channel_decodes_messages():
    client = _make_client()
    resp = pb.PeekChannelResponse(
        next_cursor="cur_1",
        channel="c", messages=[pb.ChannelMessage(id="m1", value=b"{}")]
    )
    fake, _ = _async_returning(resp)
    client._stub.PeekChannel = fake  # type: ignore[attr-defined]
    out = await client.peek_channel("c")
    assert out["next_cursor"] == "cur_1"
    assert out["channel"] == "c"
    assert out["messages"][0]["id"] == "m1"


@pytest.mark.asyncio
async def test_ack_channel_returns_ok():
    client = _make_client()
    fake, captured = _async_returning(pb.AckChannelResponse(ok=True))
    client._stub.AckChannel = fake  # type: ignore[attr-defined]
    ok = await client.ack_channel("c", cursor="cur_2")
    assert ok is True
    assert captured["req"].cursor == "cur_2"


@pytest.mark.asyncio
async def test_await_channels_decodes_fan_in():
    client = _make_client()
    resp = pb.AwaitChannelsResponse(satisfied=True, mode="any", fired=["c1"], total_messages=2)
    resp.results["c1"].next_cursor = "cur_9"
    resp.results["c1"].messages.append(pb.ChannelMessage(id="m1", value=b"{}"))
    fake, captured = _async_returning(resp)
    client._stub.AwaitChannels = fake  # type: ignore[attr-defined]
    out = await client.await_channels(["c1", "c2"], mode="any", wait_ms=200)
    assert list(captured["req"].channels) == ["c1", "c2"]
    assert captured["req"].mode == "any"
    assert out["satisfied"] is True
    assert out["fired"] == ["c1"]
    assert out["results"]["c1"]["next_cursor"] == "cur_9"
    assert out["results"]["c1"]["messages"][0]["id"] == "m1"


@pytest.mark.asyncio
async def test_broadcast_channels_decodes_fan_out():
    client = _make_client()
    resp = pb.BroadcastChannelsResponse(
        published=2,
        failed=0,
        results=[
            pb.BroadcastChannelEntry(channel="c1", msg_id="m1"),
            pb.BroadcastChannelEntry(channel="c2", msg_id="m2"),
        ],
    )
    fake, captured = _async_returning(resp)
    client._stub.BroadcastChannels = fake  # type: ignore[attr-defined]
    out = await client.broadcast_channels(["c1", "c2"], payload=b'{"event":"ping"}')
    assert captured["req"].payload == b'{"event":"ping"}'
    assert out["published"] == 2
    assert [r["channel"] for r in out["results"]] == ["c1", "c2"]


class _ItemStream:
    """Async-iterates a fixed list of proto messages, then stops."""

    def __init__(self, items: List[Any]) -> None:
        self._it = iter(items)

    def __aiter__(self):
        return self

    async def __anext__(self):
        try:
            return next(self._it)
        except StopIteration:
            raise StopAsyncIteration


@pytest.mark.asyncio
async def test_stream_user_run_states_yields_decoded_events():
    client = _make_client()
    events = [
        pb.RunStateEvent(run_id="r1", agent="reviewer", user_id="u1", status="running"),
        pb.RunStateEvent(run_id="r1", agent="reviewer", user_id="u1", status="completed"),
    ]
    captured: dict = {}

    def fake(req, metadata=None):
        captured["req"] = req
        return _ItemStream(events)

    client._stub.StreamUserRunStates = fake  # type: ignore[attr-defined]

    got = []
    async for e in client.stream_user_run_states("u1", statuses=["running", "completed"]):
        got.append(e)

    assert captured["req"].user_id == "u1"
    assert list(captured["req"].statuses) == ["running", "completed"]
    assert [e["status"] for e in got] == ["running", "completed"]
    assert got[0]["run_id"] == "r1"


@pytest.mark.asyncio
async def test_stream_user_run_states_forwards_the_walk_filter():
    """The walk filter is SERVER-side, so the only thing the adapter has to
    get right is putting it on the request. An unforwarded filter does not
    error — the stream simply carries every walk's runs, which looks exactly
    like a walk that spawned a lot of agents. So assert on what was SENT."""
    client = _make_client()
    captured: dict = {}

    def fake(req, metadata=None):
        captured["req"] = req
        return _ItemStream([])

    client._stub.StreamUserRunStates = fake  # type: ignore[attr-defined]

    async for _ in client.stream_user_run_states("u1", walk_id="run_walk_123"):
        pass

    assert captured["req"].walk_id == "run_walk_123"


@pytest.mark.asyncio
async def test_stream_user_run_states_forwards_the_parent_run_filter():
    """An unforwarded parent_run_id streams every run, which looks like a busy
    parent. So assert on what was SENT."""
    client = _make_client()
    captured: dict = {}

    def fake(req, metadata=None):
        captured["req"] = req
        return _ItemStream([])

    client._stub.StreamUserRunStates = fake  # type: ignore[attr-defined]

    async for _ in client.stream_user_run_states("u1", parent_run_id="r_parent_1"):
        pass

    assert captured["req"].parent_run_id == "r_parent_1"


@pytest.mark.asyncio
async def test_stream_user_run_states_surfaces_the_wave_correlation():
    """walk_id says a run is INSIDE a walk; wave_id and wave_index say where.

    A fan-out of N runs dispatched from one channel read shares a wave_id and
    differs only by index, so a client that can filter but cannot read these
    can list a walk's agents without being able to draw it.

    wave_index 0 is a REAL first position. proto3 cannot tell 0 from unset on
    a scalar, which is why parent_context is a MESSAGE — absence is carried by
    the message, not by its fields."""
    client = _make_client()
    events = [
        pb.RunStateEvent(
            run_id="r0",
            agent="researcher",
            user_id="u1",
            status="running",
            parent_context=pb.ParentContext(
                root_agent_run_id="root-1",
                function_key="triage",
                walk_id="run_walk_123",
                wave_id="wave_1",
                wave_index=0,
                state="review",
                state_visit=3,
            ),
        ),
        # A sub-agent with lineage but NO walk — every sub-agent has carried
        # root_agent_run_id since long before team walks existed. This is the
        # case a truthiness check on walk_id/wave_id gets wrong: the lineage is
        # present and must be surfaced, even though nothing about a walk is.
        pb.RunStateEvent(
            run_id="r2",
            agent="helper",
            user_id="u1",
            status="running",
            parent_context=pb.ParentContext(root_agent_run_id="root-1"),
        ),
        # A run outside any walk. parent_context must be None, not an empty
        # mapping a caller would read as "walk_id happens to be blank".
        pb.RunStateEvent(run_id="r1", agent="solo", user_id="u1", status="completed"),
    ]

    def fake(req, metadata=None):
        return _ItemStream(events)

    client._stub.StreamUserRunStates = fake  # type: ignore[attr-defined]

    got = []
    async for e in client.stream_user_run_states("u1", walk_id="run_walk_123"):
        got.append(e)

    pc = got[0]["parent_context"]
    assert pc is not None, "parent_context was dropped — the run cannot be placed in its walk"
    assert pc["walk_id"] == "run_walk_123"
    assert pc["wave_id"] == "wave_1"
    assert pc["wave_index"] == 0
    assert pc["state"] == "review"
    assert pc["state_visit"] == 3
    # The lineage fields that predate the wave correlation come through too.
    assert pc["root_agent_run_id"] == "root-1"
    assert pc["function_key"] == "triage"

    # Lineage without a walk still surfaces. Presence is decided by the
    # MESSAGE, never by whether its fields happen to be set.
    no_walk = got[1]["parent_context"]
    assert no_walk is not None, (
        "a sub-agent's lineage was dropped because it named no walk — presence "
        "must be HasField, not a truthiness check on walk_id/wave_id"
    )
    assert no_walk["root_agent_run_id"] == "root-1"
    assert no_walk["walk_id"] == ""
    assert no_walk["wave_index"] == 0

    # Present as a KEY even when absent, so this is a value to test rather
    # than a KeyError to guard.
    assert "parent_context" in got[2]
    assert got[2]["parent_context"] is None


@pytest.mark.asyncio
async def test_stream_user_run_states_surfaces_a_runs_wait():
    """A run held for review (or parked, or blocked on a channel) announces
    the wait as a "running" event naming it, and the end of the wait as a
    "running" event naming none. A client that cannot read the wait sees two
    identical "running" events and a run that merely looks slow."""
    client = _make_client()
    events = [
        pb.RunStateEvent(
            run_id="r1", agent="writer", user_id="u1", status="running",
            awaited_state="review", awaited_on="ops/gate",
            hold_expires_at="2026-09-29T12:00:00Z",
        ),
        pb.RunStateEvent(run_id="r1", agent="writer", user_id="u1", status="running"),
    ]

    def fake(req, metadata=None):
        return _ItemStream(events)

    client._stub.StreamUserRunStates = fake  # type: ignore[attr-defined]

    got = []
    async for e in client.stream_user_run_states("u1"):
        got.append(e)

    assert got[0]["awaited_state"] == "review"
    assert got[0]["awaited_on"] == "ops/gate"
    assert got[0]["hold_expires_at"] == "2026-09-29T12:00:00Z"
    assert got[1]["status"] == "running"
    assert got[1]["awaited_state"] == ""


@pytest.mark.asyncio
async def test_stream_user_run_states_names_a_sub_runs_parent_run():
    """A sub-run's event names the run that spawned it; a top-level run's
    names none. parent_agent_id cannot stand in: every run of an agent
    reuses its agent id."""
    client = _make_client()
    events = [
        pb.RunStateEvent(
            run_id="r_child", agent="helper", user_id="u1", status="running",
            parent_agent_id="ag_parent", parent_run_id="r_parent",
        ),
        pb.RunStateEvent(run_id="r_parent", agent="lead", user_id="u1", status="running"),
    ]

    def fake(req, metadata=None):
        return _ItemStream(events)

    client._stub.StreamUserRunStates = fake  # type: ignore[attr-defined]

    got = []
    async for e in client.stream_user_run_states("u1"):
        got.append(e)

    assert got[0]["parent_run_id"] == "r_parent"
    assert got[1]["parent_run_id"] == ""


@pytest.mark.asyncio
async def test_list_team_channels_sends_the_team_and_decodes_every_field():
    client = _make_client()
    resp = pb.ListTeamChannelsResponse(
        team="triage",
        channels=[
            pb.TeamChannelDescriptor(
                name="journal",
                scope="user",
                semantic="queue",
                hold=True,
                default_ttl=60,
                max_messages=50,
                declared_in="retired",
                def_id="tdf_1",
                version=3,
                message_count=4,
                held_count=2,
                awaiting_hooks_count=1,
                oldest_visible_at="2026-10-08T00:00:00Z",
                newest_visible_at="2026-10-08T01:00:00Z",
            )
        ],
    )
    fake, captured = _async_returning(resp)
    client._stub.ListTeamChannels = fake  # type: ignore[attr-defined]
    out = await client.list_team_channels("triage", tenant="acme")
    assert captured["req"].team == "triage"
    assert captured["req"].tenant == "acme"
    assert out == {
        "team": "triage",
        "channels": [
            {
                "name": "journal",
                "scope": "user",
                "semantic": "queue",
                "hold": True,
                "default_ttl": 60,
                "max_messages": 50,
                "declared_in": "retired",
                "def_id": "tdf_1",
                "version": 3,
                "message_count": 4,
                "held_count": 2,
                "awaiting_hooks_count": 1,
                "oldest_visible_at": "2026-10-08T00:00:00Z",
                "newest_visible_at": "2026-10-08T01:00:00Z",
            }
        ],
    }


@pytest.mark.asyncio
async def test_peek_team_channel_addresses_by_team_and_local_name():
    client = _make_client()
    resp = pb.PeekTeamChannelResponse(
        team="triage",
        name="journal",
        scope="user",
        declared_in="active",
        messages=[pb.ChannelMessage(id="m1", value=b'{"note":"hi"}', published_at="2026-10-08T00:00:00Z")],
    )
    fake, captured = _async_returning(resp)
    client._stub.PeekTeamChannel = fake  # type: ignore[attr-defined]
    out = await client.peek_team_channel(
        "triage", "journal", user_id="alice", from_cursor="cur_2", max_messages=5, tenant="acme"
    )
    req = captured["req"]
    assert (req.team, req.name, req.user_id, req.from_cursor, req.max_messages, req.tenant) == (
        "triage",
        "journal",
        "alice",
        "cur_2",
        5,
        "acme",
    )
    assert out["team"] == "triage" and out["name"] == "journal"
    assert out["scope"] == "user" and out["declared_in"] == "active"
    assert len(out["messages"]) == 1 and out["messages"][0]["id"] == "m1"


@pytest.mark.asyncio
async def test_release_team_channel_sends_the_address_and_decodes_the_result():
    client = _make_client()
    resp = pb.ReleaseTeamChannelResponse(
        team="triage", name="inbox", released=["m1", "m2"], released_count=2, still_held=3
    )
    fake, captured = _async_returning(resp)
    client._stub.ReleaseTeamChannel = fake  # type: ignore[attr-defined]
    out = await client.release_team_channel("triage", "inbox", count=2, user_id="alice", tenant="acme")
    req = captured["req"]
    assert (req.team, req.name, req.count, req.user_id, req.tenant) == ("triage", "inbox", 2, "alice", "acme")
    assert out == {
        "team": "triage",
        "name": "inbox",
        "released": ["m1", "m2"],
        "released_count": 2,
        "still_held": 3,
    }
