"""Every structured payload on the wire Event reaches the public AgentEvent.

Derived from the generated descriptor rather than listed: a payload added to
the proto (awaiting_review was one) is otherwise decoded by nobody, and a
Python caller sees the frame's type with its content silently missing."""

from __future__ import annotations

import dataclasses

from loomcycle._generated import loomcycle_pb2 as pb
from loomcycle.events import AgentEvent


def test_every_event_payload_is_a_field_of_agent_event():
    payloads = [f.name for f in pb.Event.DESCRIPTOR.fields if f.message_type is not None]
    assert payloads, "no message-typed fields on Event — the check has stopped checking"
    fields = {f.name for f in dataclasses.fields(AgentEvent)}
    missing = sorted(set(payloads) - fields)
    assert not missing, f"AgentEvent does not carry: {missing}"


def test_the_awaiting_review_payload_is_decoded():
    ev = pb.Event(type="awaiting_review", awaiting_review=pb.AwaitingReview(since_turn=3, round=2))
    got = AgentEvent._from_proto(ev)
    assert got.awaiting_review is not None
    assert (got.awaiting_review.since_turn, got.awaiting_review.round) == (3, 2)
    assert AgentEvent._from_proto(pb.Event(type="text", text="x")).awaiting_review is None


def test_the_hook_decision_payload_is_decoded():
    ev = pb.Event(type="hook_decision", hook_decision=pb.HookDecision(
        hook="sec/pin", phase="pre", tool_use_id="c1", tool_name="WebFetch",
        decision="rewrite_input", updated_input=b'{"url":"https://safe/"}'))
    got = AgentEvent._from_proto(ev).hook_decision
    assert got is not None
    assert (got.hook, got.decision, got.updated_input) == ("sec/pin", "rewrite_input", b'{"url":"https://safe/"}')


def test_a_hold_names_the_hook_that_took_it():
    ev = pb.Event(type="awaiting_review", awaiting_review=pb.AwaitingReview(
        since_turn=1, round=1, held_by="ops/hold"))
    got = AgentEvent._from_proto(ev).awaiting_review
    assert got is not None and got.held_by == "ops/hold"


def test_every_hook_decision_field_is_decoded():
    # Derived from the descriptor: a field added to HookDecision (channel and
    # message_id were) is set here without anyone listing it, and must come
    # through to the dataclass.
    values = {}
    for f in pb.HookDecision.DESCRIPTOR.fields:
        values[f.name] = f.name.encode() if f.type == f.TYPE_BYTES else f.name
    got = AgentEvent._from_proto(pb.Event(type="hook_decision", hook_decision=pb.HookDecision(**values))).hook_decision
    assert got is not None
    for name, want in values.items():
        assert getattr(got, name, None) == want, f"HookDecision.{name} is not decoded"


def test_every_team_decision_field_is_decoded():
    # Derived from the descriptor, like the hook decision's: a field added to
    # TeamDecision must come through to the dataclass.
    values = {}
    for f in pb.TeamDecision.DESCRIPTOR.fields:
        if f.type == f.TYPE_BYTES:
            values[f.name] = f.name.encode()
        elif f.type == f.TYPE_STRING:
            values[f.name] = f.name
        else:
            values[f.name] = 7
    got = AgentEvent._from_proto(pb.Event(type="team_decision", team_decision=pb.TeamDecision(**values))).team_decision
    assert got is not None
    for name, want in values.items():
        assert getattr(got, name, None) == want, f"TeamDecision.{name} is not decoded"
    assert AgentEvent._from_proto(pb.Event(type="text", text="x")).team_decision is None


def test_the_context_evict_payload_is_decoded():
    ev = pb.Event(type="context_evict", context_evict=pb.ContextEvictInfo(
        phase="applied", tool_use_ids=["toolu_1", "toolu_2"], reason="done with it",
        trigger="self", now=True, freed_chars=12345))
    got = AgentEvent._from_proto(ev).context_evict
    assert got is not None
    assert (got.phase, got.tool_use_ids, got.reason) == ("applied", ("toolu_1", "toolu_2"), "done with it")
    assert (got.trigger, got.now, got.freed_chars) == ("self", True, 12345)
    assert AgentEvent._from_proto(pb.Event(type="text", text="x")).context_evict is None


def test_the_interruption_payload_is_decoded():
    # RFC HG D6: the question an interruption_pending frame carries, with its
    # options and whether an answer outside them is accepted.
    from google.protobuf.timestamp_pb2 import Timestamp

    at = Timestamp()
    at.FromJsonString("2026-11-27T12:00:00Z")
    ev = pb.Event(type="interruption_pending", interruption=pb.InterruptionInfo(
        interrupt_id="intr_1", kind="question", question="Which?", options=["A", "B"],
        context="two left", priority="high", expires_at=at, allow_other=True,
        recommended={"A": 1.0, "B": 0.7},
        walk_pause='{"type":"breakpoint","state":"wave","pending":2}'))
    got = AgentEvent._from_proto(ev).interruption
    assert got is not None
    assert (got.interrupt_id, got.kind, got.question, got.options) == ("intr_1", "question", "Which?", ("A", "B"))
    assert (got.context, got.priority, got.expires_at, got.allow_other) == ("two left", "high", "2026-11-27T12:00:00Z", True)
    assert got.recommended == {"A": 1.0, "B": 0.7}
    assert got.walk_pause == {"type": "breakpoint", "state": "wave", "pending": 2}

    free = AgentEvent._from_proto(pb.Event(type="interruption_pending", interruption=pb.InterruptionInfo(
        interrupt_id="intr_2", question="Why?"))).interruption
    assert free is not None and free.options == () and free.allow_other is False and free.recommended == {} and free.walk_pause is None and free.expires_at == ""
    assert AgentEvent._from_proto(pb.Event(type="text", text="x")).interruption is None


def test_every_channel_event_field_is_decoded():
    # RFC HL: a channel frame carries its channel, message and the listener
    # fields. Derived from the descriptor, so a field added later comes through.
    values = {}
    for f in pb.ChannelEventInfo.DESCRIPTOR.fields:
        if f.type == f.TYPE_STRING:
            values[f.name] = f.name
        elif f.type == f.TYPE_BOOL:
            values[f.name] = True
        else:
            values[f.name] = 7
    got = AgentEvent._from_proto(pb.Event(type="channel_delivery", channel=pb.ChannelEventInfo(**values))).channel
    assert got is not None
    for name, want in values.items():
        assert getattr(got, name, None) == want, f"ChannelEventInfo.{name} is not decoded"
    assert AgentEvent._from_proto(pb.Event(type="text", text="x")).channel is None


def test_the_surface_payload_carries_its_fluid_version():
    ev = pb.Event(type="surface", surface=pb.SurfaceInfo(
        exposure_id="x1", workspace="web", kind="page", base_path="/v1/workspaces/exposures/x1/", fluid=1))
    got = AgentEvent._from_proto(ev).surface
    assert got is not None
    assert (got.exposure_id, got.base_path, got.fluid) == ("x1", "/v1/workspaces/exposures/x1/", 1)
    plain = AgentEvent._from_proto(pb.Event(type="surface", surface=pb.SurfaceInfo(exposure_id="x2"))).surface
    assert plain is not None and plain.fluid == 0


def test_team_progress_is_decoded_with_its_takes():
    take = pb.TeamTakes(on="pushback:rework", to="develop", taken=1, max_takes=3)
    setattr(take, "from", "review")
    got = AgentEvent._from_proto(
        pb.Event(
            type="team_progress",
            team_progress=pb.TeamProgress(
                state="develop", visit=3, iteration=2, iteration_limit=5, limit="state", takes=[take]
            ),
        )
    ).team_progress
    assert got is not None
    assert (got.state, got.visit, got.iteration, got.iteration_limit, got.limit) == ("develop", 3, 2, 5, "state")
    k = got.takes[0]
    assert (k.from_, k.on, k.to, k.taken, k.max_takes) == ("review", "pushback:rework", "develop", 1, 3)
    assert AgentEvent._from_proto(pb.Event(type="text", text="x")).team_progress is None


def test_a_voided_attempt_is_told():
    # A model call that broke mid-answer is sent again; the client has to clear
    # what it had shown.
    retry = pb.Event(type="retry", retry=pb.Retry(provider="p", attempt=1, discards_attempt=True))
    assert AgentEvent._from_proto(retry).retry.discards_attempt is True

    ev = pb.Event(type="provider_fallback", fallback=pb.FallbackInfo(
        failed_provider="a", failed_model="m", new_provider="b", new_model="n",
        attempt=1, user_tier="high", reason="retryable", cause_error="cut", discards_attempt=True,
    ))
    got = AgentEvent._from_proto(ev).fallback
    assert (got.failed_provider, got.new_provider, got.new_model) == ("a", "b", "n")
    assert got.attempt == 1 and got.reason == "retryable" and got.discards_attempt is True
    assert AgentEvent._from_proto(pb.Event(type="text", text="x")).fallback is None


def test_team_step_is_decoded():
    got = AgentEvent._from_proto(
        pb.Event(
            type="team_step",
            team_step=pb.TeamStep(
                state="review", visit=4, handler="agent", agent="rev", outcome="done", edge="pushback:rework",
                next="develop", limit="transition", cancelled_run="r_1", error="e", started_at="a", ended_at="b",
            ),
        )
    ).team_step
    assert got is not None
    assert (got.state, got.visit, got.handler, got.agent, got.outcome) == ("review", 4, "agent", "rev", "done")
    assert (got.edge, got.next, got.limit, got.cancelled_run) == ("pushback:rework", "develop", "transition", "r_1")
    assert (got.error, got.started_at, got.ended_at) == ("e", "a", "b")
    assert AgentEvent._from_proto(pb.Event(type="text", text="x")).team_step is None


def test_review_verdict_is_decoded():
    got = AgentEvent._from_proto(
        pb.Event(type="review_verdict", review_verdict=pb.ReviewVerdict(verdict="sent_back", round=2, at="a"))
    ).review_verdict
    assert got is not None
    assert (got.verdict, got.round, got.at) == ("sent_back", 2, "a")
    assert AgentEvent._from_proto(pb.Event(type="text", text="x")).review_verdict is None
