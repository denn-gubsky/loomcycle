"""list_walk_steps — what happened at each step of a team walk (ListWalkSteps
RPC). Stub-mock pattern; the server side is covered in
internal/api/grpc/list_walk_steps_test.go."""

from __future__ import annotations

import grpc.aio
import pytest

from loomcycle import LoomcycleClient
from loomcycle._generated import loomcycle_pb2 as pb


@pytest.mark.asyncio
async def test_list_walk_steps_sends_the_page_arguments_and_decodes_every_field():
    client = LoomcycleClient(channel=grpc.aio.insecure_channel("127.0.0.1:1"))
    seen: list = []
    step = dict(state="review", visit=2, handler="agent", agent="reviewer", outcome="done", edge="success", next="done",
                limit="state", cancelled_run="r_c", error="e", started_at="t0", ended_at="t1")
    verdict = dict(verdict="sent_back", round=1, at="t", by="maria", by_tenant="platform", feedback="again", feedback_truncated=True)
    member = dict(run_id="r_m", agent="reviewer", status="completed", answer="ok", answer_truncated=True)
    page = dict(walk_id="r_w", status="completed", terminal="done", recorded="partial", next_cursor="step_9",
                content="withheld", by_withheld=True)

    async def fake(req, metadata=None):
        seen.append(req)
        return pb.ListWalkStepsResponse(
            steps=[
                pb.WalkStep(step=pb.TeamStep(**step), decision=b'{"answers":{"q":"yes"}}', members_truncated=True,
                            members=[pb.WalkStepMember(**member, verdicts=[pb.WalkStepVerdict(**verdict)])]),
                pb.WalkStep(step=pb.TeamStep(state="next", outcome="unfinished")),
            ],
            **page,
        )

    client._stub.ListWalkSteps = fake  # type: ignore[attr-defined]
    got = await client.list_walk_steps("r_w", limit=2, cursor="step_4")
    assert seen[0] == pb.ListWalkStepsRequest(walk_id="r_w", limit=2, cursor="step_4")
    first, second = got["steps"]
    assert {k: v for k, v in got.items() if k != "steps"} == page
    assert first == {**step, "decision": {"answers": {"q": "yes"}}, "members_truncated": True, "members": [{**member, "verdicts": [verdict]}]}
    assert (second["outcome"], second["ended_at"], second["decision"], second["members"]) == ("unfinished", "", None, [])

    await client.list_walk_steps("r_w")
    assert seen[1] == pb.ListWalkStepsRequest(walk_id="r_w")
