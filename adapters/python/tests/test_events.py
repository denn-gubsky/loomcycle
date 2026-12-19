"""Unit tests for events.AgentEvent <-> proto conversion.

These run offline (no gRPC channel needed). They're the
load-bearing tests because every event a caller sees flows
through ``AgentEvent._from_proto``.
"""

from __future__ import annotations

from loomcycle.events import (
    AgentEvent,
    ToolUse,
    Usage,
    Retry,
    LimitInfo,
    AdmissionInfo,
    FileCapturedInfo,
    SurfaceInfo,
    TranscriptionInfo,
    WorkspaceStateInfo,
    WorkspaceSurfaceState,
    AppCallInfo,
    AppCallCount,
)
from loomcycle._generated import loomcycle_pb2 as pb


def test_text_event_round_trips():
    proto = pb.Event(type="text", text="hello world")
    ev = AgentEvent._from_proto(proto)
    assert ev.type == "text"
    assert ev.text == "hello world"
    assert ev.tool_use is None
    assert ev.usage is None
    assert ev.retry is None


def test_tool_use_event_unwraps_submessage():
    proto = pb.Event(
        type="tool_use",
        tool_use=pb.ToolUse(id="tu_01", name="Read", input=b'{"path":"/tmp"}'),
    )
    ev = AgentEvent._from_proto(proto)
    assert ev.type == "tool_use"
    assert isinstance(ev.tool_use, ToolUse)
    assert ev.tool_use.id == "tu_01"
    assert ev.tool_use.name == "Read"
    assert ev.tool_use.input == b'{"path":"/tmp"}'


def test_usage_event_carries_token_counts():
    proto = pb.Event(
        type="usage",
        usage=pb.Usage(
            input_tokens=120,
            output_tokens=45,
            cache_creation_tokens=10,
            cache_read_tokens=5,
            model="claude-opus-4-7",
        ),
    )
    ev = AgentEvent._from_proto(proto)
    assert isinstance(ev.usage, Usage)
    assert ev.usage.input_tokens == 120
    assert ev.usage.output_tokens == 45
    assert ev.usage.cache_creation_tokens == 10
    assert ev.usage.cache_read_tokens == 5
    assert ev.usage.model == "claude-opus-4-7"


def test_retry_event_carries_provider_and_attempt():
    proto = pb.Event(
        type="retry",
        retry=pb.Retry(
            provider="anthropic",
            attempt=2,
            wait_ms=2500,
            reason="header",
        ),
    )
    ev = AgentEvent._from_proto(proto)
    assert isinstance(ev.retry, Retry)
    assert ev.retry.provider == "anthropic"
    assert ev.retry.attempt == 2
    assert ev.retry.wait_ms == 2500
    assert ev.retry.reason == "header"


def test_error_event_propagates_flag_and_message():
    proto = pb.Event(type="error", error="upstream 500", is_error=True)
    ev = AgentEvent._from_proto(proto)
    assert ev.type == "error"
    assert ev.error == "upstream 500"
    assert ev.is_error is True


def test_limit_event_unwraps_budget_payload():
    # RFC AW: a `limit` frame carries a token-budget crossing. Fails before the
    # events parser learns the limit sub-message (ev.limit would stay None).
    proto = pb.Event(
        type="limit",
        limit=pb.LimitInfo(
            scope="tenant",
            scope_id="acme",
            severity="soft",
            window="month",
            used=1200,
            limit=1000,
            message="tenant acme soft budget reached",
        ),
    )
    ev = AgentEvent._from_proto(proto)
    assert ev.type == "limit"
    assert isinstance(ev.limit, LimitInfo)
    assert ev.limit.scope == "tenant"
    assert ev.limit.scope_id == "acme"
    assert ev.limit.severity == "soft"
    assert ev.limit.used == 1200
    assert ev.limit.limit == 1000
    assert ev.limit.message == "tenant acme soft budget reached"


def test_surface_events_unwrap_the_page():
    # A page the run exposed from its workspace, and its close (RFC GW D24).
    from google.protobuf.timestamp_pb2 import Timestamp

    at = Timestamp()
    at.FromJsonString("2026-11-25T12:00:00Z")
    ev = AgentEvent._from_proto(
        pb.Event(
            type="surface",
            surface=pb.SurfaceInfo(
                exposure_id="x1",
                workspace="web",
                title="Chart",
                kind="panel",
                base_path="/v1/workspaces/exposures/x1/",
                expires_at=at,
            ),
        )
    )
    assert ev.type == "surface"
    assert ev.surface == SurfaceInfo(
        exposure_id="x1",
        workspace="web",
        title="Chart",
        kind="panel",
        base_path="/v1/workspaces/exposures/x1/",
        expires_at="2026-11-25T12:00:00Z",
    )
    closed = AgentEvent._from_proto(
        pb.Event(
            type="surface_closed",
            surface=pb.SurfaceInfo(exposure_id="x1", reason="idle"),
        )
    )
    assert closed.surface == SurfaceInfo(exposure_id="x1", reason="idle")
    assert AgentEvent._from_proto(pb.Event(type="text", text="hi")).surface is None


def test_surface_parked_event_carries_the_surface():
    # A persistent surface whose run ended parks rather than closes (RFC IH
    # §6.13): the frame is surface_parked, with the page's SurfaceInfo.
    parked = AgentEvent._from_proto(
        pb.Event(type="surface_parked", surface=pb.SurfaceInfo(exposure_id="x1", title="Board", fluid=1))
    )
    assert parked.type == "surface_parked"
    assert parked.surface == SurfaceInfo(exposure_id="x1", title="Board", fluid=1)


def test_workspace_state_events_unwrap_the_workspace():
    # A workspace the run owns was lost, then is ready again; a page whose
    # surface channels could not be dropped stayed live (page_kept).
    lost = AgentEvent._from_proto(
        pb.Event(
            type="workspace_lost",
            workspace_state=pb.WorkspaceStateInfo(
                workspace="game",
                surfaces=[
                    pb.WorkspaceSurfaceState(exposure_id="x1", page_kept=True),
                    pb.WorkspaceSurfaceState(exposure_id="x2"),
                ],
            ),
        )
    )
    assert lost.type == "workspace_lost"
    assert lost.workspace_state == WorkspaceStateInfo(
        workspace="game",
        surfaces=(
            WorkspaceSurfaceState(exposure_id="x1", page_kept=True),
            WorkspaceSurfaceState(exposure_id="x2", page_kept=False),
        ),
    )
    ready = AgentEvent._from_proto(
        pb.Event(type="workspace_ready", workspace_state=pb.WorkspaceStateInfo(workspace="game"))
    )
    assert ready.workspace_state == WorkspaceStateInfo(workspace="game")
    assert AgentEvent._from_proto(pb.Event(type="text", text="hi")).workspace_state is None


def test_app_call_event_unwraps_the_call_record():
    # One call a workspace program made through its run (RFC IO).
    ev = AgentEvent._from_proto(
        pb.Event(
            type="app_call",
            app_call=pb.AppCallInfo(
                workspace_id="ws_1",
                workspace="game",
                binding=7,
                seq=3,
                tool="Memory",
                op="sql_exec",
                outcome="refused",
                code="app_op_not_granted",
                duration_ms=12,
                request_bytes=40,
                result_bytes=90,
                input='{"op":"sql_exec"}',
            ),
        )
    )
    assert ev.type == "app_call"
    assert ev.app_call == AppCallInfo(
        workspace_id="ws_1",
        tool="Memory",
        outcome="refused",
        workspace="game",
        binding=7,
        seq=3,
        op="sql_exec",
        code="app_op_not_granted",
        duration_ms=12,
        request_bytes=40,
        result_bytes=90,
        input='{"op":"sql_exec"}',
    )
    summary = AgentEvent._from_proto(
        pb.Event(
            type="app_call",
            app_call=pb.AppCallInfo(
                workspace_id="ws_1",
                binding=7,
                outcome="unrecorded",
                unrecorded=[pb.AppCallCount(tool="Path", op="ls", outcome="ok", count=40)],
            ),
        )
    )
    assert summary.app_call.unrecorded == (AppCallCount(tool="Path", outcome="ok", count=40, op="ls"),)
    assert AgentEvent._from_proto(pb.Event(type="text", text="hi")).app_call is None


def test_file_captured_event_unwraps_the_record():
    # A file a tool returned was kept in the run's inbox; the frame names it.
    proto = pb.Event(
        type="file_captured",
        file=pb.FileCapturedInfo(
            ref="volume:inbox:documents/a.pdf",
            media_type="application/pdf",
            size=1234,
            sha256="ab12",
            origin="mcp:ms365/get",
            run_id="run-2",
        ),
    )
    ev = AgentEvent._from_proto(proto)
    assert ev.type == "file_captured"
    assert ev.file == FileCapturedInfo(
        ref="volume:inbox:documents/a.pdf",
        media_type="application/pdf",
        size=1234,
        sha256="ab12",
        origin="mcp:ms365/get",
        run_id="run-2",
    )
    assert AgentEvent._from_proto(pb.Event(type="text", text="hi")).file is None


def test_file_stored_event_names_the_volume_copy_and_its_route():
    # The File tool kept a file in a named volume; the frame names where it
    # went and the route a client downloads it from.
    info = pb.FileCapturedInfo(
        ref="volume:docs:board/minutes.pdf",
        media_type="application/pdf",
        size=48211,
        sha256="cd34",
        run_id="run-3",
        volume="docs",
        path="board/minutes.pdf",
        op="keep",
        download_path="/v1/volumes/docs/files/board/minutes.pdf",
    )
    setattr(info, "from", "volume:inbox:rendered/minutes.pdf")
    ev = AgentEvent._from_proto(pb.Event(type="file_stored", file=info))
    assert ev.type == "file_stored"
    assert ev.file == FileCapturedInfo(
        ref="volume:docs:board/minutes.pdf",
        media_type="application/pdf",
        size=48211,
        sha256="cd34",
        origin="",
        run_id="run-3",
        volume="docs",
        path="board/minutes.pdf",
        from_ref="volume:inbox:rendered/minutes.pdf",
        op="keep",
        download_path="/v1/volumes/docs/files/board/minutes.pdf",
    )


def test_file_stored_summary_event_carries_more_files():
    # A folder copy past its per-file events: one frame names the folder and
    # counts the files it did not report one by one.
    info = pb.FileCapturedInfo(
        ref="volume:docs:in/batch/",
        size=9000,
        run_id="run-3",
        volume="docs",
        path="in/batch",
        op="copy",
        more_files=250,
    )
    setattr(info, "from", "volume:inbox:batch/")
    ev = AgentEvent._from_proto(pb.Event(type="file_stored", file=info))
    assert ev.file == FileCapturedInfo(
        ref="volume:docs:in/batch/",
        media_type="",
        size=9000,
        sha256="",
        origin="",
        run_id="run-3",
        volume="docs",
        path="in/batch",
        from_ref="volume:inbox:batch/",
        op="copy",
        more_files=250,
    )


def test_transcription_event_unwraps_the_record():
    # One OCR pass a File tool call made: what it read, what it spent.
    proto = pb.Event(
        type="transcription",
        transcription=pb.TranscriptionInfo(
            ref="volume:inbox:documents/scan.pdf",
            out="volume:inbox:documents/scan.ocr.md",
            purpose="ocr",
            engine="vision",
            provider="anthropic",
            model="claude-haiku-5-5",
            pages=12,
            input_tokens=9000,
            output_tokens=4000,
            cost=0.04,
            currency="USD",
            status="partial",
            dry_run=True,
            run_id="run-2",
            error="max_pages_per_run reached",
        ),
    )
    ev = AgentEvent._from_proto(proto)
    assert ev.type == "transcription"
    assert ev.transcription == TranscriptionInfo(
        ref="volume:inbox:documents/scan.pdf",
        out="volume:inbox:documents/scan.ocr.md",
        purpose="ocr",
        engine="vision",
        provider="anthropic",
        model="claude-haiku-5-5",
        pages=12,
        seconds=0.0,
        input_tokens=9000,
        output_tokens=4000,
        cost=0.04,
        currency="USD",
        status="partial",
        dry_run=True,
        run_id="run-2",
        error="max_pages_per_run reached",
    )
    # An unpriced pass is not a free one: cost stays None, not 0.0.
    stt = AgentEvent._from_proto(
        pb.Event(
            type="transcription",
            transcription=pb.TranscriptionInfo(
                ref="volume:inbox:call.mp4", purpose="stt", engine="command", seconds=2550.0, status="ok"
            ),
        )
    )
    assert stt.transcription is not None
    assert stt.transcription.seconds == 2550.0
    assert stt.transcription.cost is None
    assert AgentEvent._from_proto(pb.Event(type="text", text="hi")).transcription is None


def test_queued_and_admitted_events_unwrap_the_admission_payload():
    # A `queued` frame says why the run waits and its place; `admitted` how
    # long it waited. ev.admission stays None if the parser never learns it.
    q = AgentEvent._from_proto(
        pb.Event(type="queued", admission=pb.AdmissionInfo(reason="user_cap", position=2))
    )
    assert q.type == "queued"
    assert q.admission == AdmissionInfo(reason="user_cap", position=2)

    a = AgentEvent._from_proto(pb.Event(type="admitted", admission=pb.AdmissionInfo(wait_ms=4200)))
    assert a.type == "admitted"
    assert a.admission == AdmissionInfo(wait_ms=4200)

    assert AgentEvent._from_proto(pb.Event(type="text", text="hi")).admission is None


def test_call_queued_and_call_admitted_name_the_call_lane():
    # A model call waiting for its provider says which provider and lane kind.
    q = AgentEvent._from_proto(
        pb.Event(
            type="call_queued",
            admission=pb.AdmissionInfo(reason="lane", position=2, provider="ollama-local", kind="chat"),
        )
    )
    assert q.type == "call_queued"
    assert q.admission == AdmissionInfo(reason="lane", position=2, provider="ollama-local", kind="chat")

    a = AgentEvent._from_proto(
        pb.Event(
            type="call_admitted",
            admission=pb.AdmissionInfo(wait_ms=900, provider="ollama-local", kind="chat"),
        )
    )
    assert a.admission == AdmissionInfo(wait_ms=900, provider="ollama-local", kind="chat")


def test_agentevent_is_frozen():
    ev = AgentEvent(type="text", text="x")
    try:
        ev.text = "y"  # type: ignore[misc]
    except Exception:
        return
    assert False, "AgentEvent should be frozen — caller must not mutate"


def test_failed_tool_result_carries_its_error_info_and_call_format():
    """A failed tool_result frame carries the failure's structure, including
    the correct call format, so a caller can act on it without parsing the
    text the model reads."""
    proto = pb.Event(
        type="tool_result",
        text='{"isError":true,"error":"unknown argument"}',
        is_error=True,
        error_info=pb.ErrorInfo(
            category="validation",
            is_retryable=False,
            description="Pass only this tool's own arguments.",
            call_format=pb.CallFormat(
                tool="Document",
                op="create_chunk",
                example_json=b'{"op":"create_chunk","title":"T"}',
                reference=pb.CallRef(tool="Context", input_json=b'{"op":"help","topic":"Document/create_chunk"}'),
            ),
        ),
    )
    ev = AgentEvent._from_proto(proto)
    assert ev.error_info is not None
    assert ev.error_info.category == "validation"
    assert ev.error_info.is_retryable is False
    cf = ev.error_info.call_format
    assert cf is not None and cf.tool == "Document" and cf.op == "create_chunk"
    assert cf.example_json == b'{"op":"create_chunk","title":"T"}'
    assert cf.reference is not None and cf.reference.tool == "Context"
    assert cf.operations == ()


def test_error_info_without_call_format_has_none():
    proto = pb.Event(type="error", error="budget", error_info=pb.ErrorInfo(category="business"))
    ev = AgentEvent._from_proto(proto)
    assert ev.error_info is not None and ev.error_info.call_format is None


def test_started_event_carries_the_trace_id():
    ev = AgentEvent._from_proto(pb.Event(type="started", trace_id="4bf92f3577b34da6a3ce929d0e0e4736"))
    assert ev.type == "started"
    assert ev.trace_id == "4bf92f3577b34da6a3ce929d0e0e4736"
    assert AgentEvent._from_proto(pb.Event(type="text", text="x")).trace_id == ""
