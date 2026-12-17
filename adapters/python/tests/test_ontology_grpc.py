"""Ontology subject operations over gRPC: merge_subjects and
bind_subject_principal send their arguments and an admin's tenant focus,
return the result as a mapping, and a refusal carries the code on
``.reason``."""

import json

import grpc
import pytest

from loomcycle import LoomcycleClient
from loomcycle._generated import loomcycle_pb2 as pb
from loomcycle.errors import LoomcycleError

# A FailedPrecondition status whose details hold
# ErrorInfo{reason: "already_merged", domain: "loomcycle"}, as the server sends it.
_ALREADY_MERGED = (
    "08091237706572736f6e3a6164612d6b696e672077617320616c7265616479206d657267656420"
    "696e746f20616e6f74686572207375626a6563741a470a28747970652e676f6f676c6561706973"
    "2e636f6d2f676f6f676c652e7270632e4572726f72496e666f121b0a0e616c72656164795f6d65"
    "7267656412096c6f6f6d6379636c65"
)


class _Stub:
    def __init__(self):
        self.req = None

    async def MergeSubjects(self, req, metadata=None):
        self.req = req
        return pb.MergeSubjectsResponse(
            tenant="acme",
            duplicate=pb.SubjectRef(document_id="d1", root_chunk_id="r1", natural_key="person:ada-king"),
            survivor=pb.SubjectRef(document_id="d2", root_chunk_id="r2", natural_key="person:ada-lovelace"),
            facts_moved=2,
            statements_repointed=1,
            statements_retired=1,
            statements_left=0,
        )


def _client(stub) -> LoomcycleClient:
    client = LoomcycleClient(channel=grpc.aio.insecure_channel("127.0.0.1:1"))
    client._stub = stub  # type: ignore[assignment]
    return client


@pytest.mark.asyncio
async def test_merge_subjects_sends_the_references_and_returns_the_result():
    stub = _Stub()
    got = await _client(stub).merge_subjects("person:ada-king", "d2", tenant="globex")
    assert (stub.req.duplicate, stub.req.survivor, stub.req.tenant) == ("person:ada-king", "d2", "globex")
    assert got == {
        "tenant": "acme",
        "duplicate": {"document_id": "d1", "root_chunk_id": "r1", "natural_key": "person:ada-king"},
        "survivor": {"document_id": "d2", "root_chunk_id": "r2", "natural_key": "person:ada-lovelace"},
        "facts_moved": 2,
        "statements_repointed": 1,
        "statements_retired": 1,
        "statements_left": 0,
        "not_announced": "",
    }


@pytest.mark.asyncio
async def test_merge_subjects_refusal_carries_the_merge_code_as_reason():
    trailing = grpc.aio.Metadata()
    trailing.add("grpc-status-details-bin", bytes.fromhex(_ALREADY_MERGED))
    err = grpc.aio.AioRpcError(
        code=grpc.StatusCode.FAILED_PRECONDITION,
        initial_metadata=grpc.aio.Metadata(),
        trailing_metadata=trailing,
        details="person:ada-king was already merged into another subject",
        debug_error_string="",
    )

    class _Refusing:
        async def MergeSubjects(self, req, metadata=None):
            raise err

    with pytest.raises(LoomcycleError) as ei:
        await _client(_Refusing()).merge_subjects("d1", "d2")
    assert ei.value.reason == "already_merged"
    assert "already merged" in str(ei.value)


# A FailedPrecondition status whose details hold
# ErrorInfo{reason: "binding_conflict", domain: "loomcycle"}, as the server sends it.
_BINDING_CONFLICT = (
    "080912667072696e636970616c2022752d6164612220697320616c726561647920626f756e64"
    "20746f207375626a65637420706572736f6e3a6164612d6b696e672028646f63756d656e7420"
    "6431293b206f6e65207375626a65637420706572207072696e636970616c1a490a2874797065"
    "2e676f6f676c65617069732e636f6d2f676f6f676c652e7270632e4572726f72496e666f121d"
    "0a1062696e64696e675f636f6e666c69637412096c6f6f6d6379636c65"
)


class _BindStub:
    def __init__(self):
        self.req = None

    async def BindSubjectPrincipal(self, req, metadata=None):
        self.req = req
        return pb.BindSubjectPrincipalResponse(
            tenant="acme",
            document_id="d1",
            root_chunk_id="r1",
            natural_key="person:ada",
            path="/facts/ada",
            principal="u-ada",
            changed=True,
        )


@pytest.mark.asyncio
async def test_bind_subject_principal_sends_the_binding_and_returns_the_result():
    stub = _BindStub()
    got = await _client(stub).bind_subject_principal("person:ada", "u-ada", tenant="globex")
    assert (stub.req.subject, stub.req.principal, stub.req.tenant) == ("person:ada", "u-ada", "globex")
    assert got == {
        "tenant": "acme",
        "document_id": "d1",
        "root_chunk_id": "r1",
        "natural_key": "person:ada",
        "path": "/facts/ada",
        "principal": "u-ada",
        "previous": "",
        "changed": True,
    }


@pytest.mark.asyncio
async def test_bind_subject_principal_clears_with_an_empty_principal():
    stub = _BindStub()
    await _client(stub).bind_subject_principal("person:ada", "")
    assert (stub.req.subject, stub.req.principal) == ("person:ada", "")


@pytest.mark.asyncio
async def test_bind_subject_principal_refusal_carries_the_code_as_reason():
    trailing = grpc.aio.Metadata()
    trailing.add("grpc-status-details-bin", bytes.fromhex(_BINDING_CONFLICT))
    err = grpc.aio.AioRpcError(
        code=grpc.StatusCode.FAILED_PRECONDITION,
        initial_metadata=grpc.aio.Metadata(),
        trailing_metadata=trailing,
        details='principal "u-ada" is already bound to subject person:ada-king (document d1); one subject per principal',
        debug_error_string="",
    )

    class _Refusing:
        async def BindSubjectPrincipal(self, req, metadata=None):
            raise err

    with pytest.raises(LoomcycleError) as ei:
        await _client(_Refusing()).bind_subject_principal("person:ada-lovelace", "u-ada")
    assert ei.value.reason == "binding_conflict"
    assert "person:ada-king" in str(ei.value)


class _PlanStub:
    def __init__(self):
        self.req = None

    async def PlanOntology(self, req, metadata=None):
        self.req = req
        return pb.PlanOntologyResponse(
            tenant="acme",
            fingerprint="f" * 64,
            changes=[
                pb.OntologyPlannedChange(
                    op="delete",
                    entry=pb.OntologyPlanEntry(chunk_id="c1", name="Provision", section="classes", kind="class"),
                    risk="destroys",
                    counts={
                        "statements": pb.OntologyPlanCount(
                            n=3, effect="destroyed", tenant_scope=2, other_scopes=1,
                            by_status={"asserted": 3}, sample=["s1"],
                        )
                    },
                    subtree=[pb.OntologyPlanEntry(chunk_id="c2", name="Article", section="classes", kind="class")],
                    notes=["n"],
                    proposal="p1",
                )
            ],
            issues=["i"],
            scopes_counted=2,
            complete=True,
            content_version="0123456789abcdef",
        )


@pytest.mark.asyncio
async def test_plan_ontology():
    stub = _PlanStub()
    got = await _client(stub).plan_ontology(
        [
            {"op": "delete", "entry": "c1"},
            {"op": "rename", "entry": "c3", "name": "refers_to"},
            {"op": "proposal", "id": "p1"},
        ],
        tenant="globex",
    )
    assert stub.req.tenant == "globex"
    assert [(c.op, c.entry, c.name, c.id) for c in stub.req.changes] == [
        ("delete", "c1", "", ""),
        ("rename", "c3", "refers_to", ""),
        ("proposal", "", "", "p1"),
    ]
    assert got == {
        "tenant": "acme",
        "fingerprint": "f" * 64,
        "changes": [
            {
                "op": "delete",
                "entry": {"chunk_id": "c1", "name": "Provision", "section": "classes", "kind": "class"},
                "risk": "destroys",
                "counts": {
                    "statements": {
                        "n": 3,
                        "effect": "destroyed",
                        "tenant_scope": 2,
                        "other_scopes": 1,
                        "by_status": {"asserted": 3},
                        "sample": ["s1"],
                    }
                },
                "subtree": [{"chunk_id": "c2", "name": "Article", "section": "classes", "kind": "class"}],
                "notes": ["n"],
                "proposal": "p1",
                "job": None,
                "release": 0,
            }
        ],
        "issues": ["i"],
        "new_issues": [],
        "scopes_counted": 2,
        "scopes_skipped": 0,
        "complete": True,
        "content_version": "0123456789abcdef",
    }


def _status_details(code: int, message: str, reason: str) -> bytes:
    """A serialized google.rpc.Status carrying ErrorInfo{reason, domain:
    loomcycle}, as the server sends it in grpc-status-details-bin."""

    def field(num: int, payload: bytes) -> bytes:
        # Length-delimited fields only; every length here is under 128.
        assert len(payload) < 128
        return bytes([num << 3 | 2, len(payload)]) + payload

    info = field(1, reason.encode()) + field(2, b"loomcycle")
    any_ = field(1, b"type.googleapis.com/google.rpc.ErrorInfo") + field(2, info)
    return bytes([0x08, code]) + field(2, message.encode()) + field(3, any_)


@pytest.mark.asyncio
async def test_plan_ontology_refusal_carries_the_code_as_reason():
    trailing = grpc.aio.Metadata()
    trailing.add("grpc-status-details-bin", _status_details(5, "no in-force entry c9", "entry_not_found"))
    err = grpc.aio.AioRpcError(
        code=grpc.StatusCode.NOT_FOUND,
        initial_metadata=grpc.aio.Metadata(),
        trailing_metadata=trailing,
        details="changes[0]: no in-force entry c9",
        debug_error_string="",
    )

    class _Refusing:
        async def PlanOntology(self, req, metadata=None):
            raise err

    with pytest.raises(LoomcycleError) as ei:
        await _client(_Refusing()).plan_ontology([{"op": "retire", "entry": "c9"}])
    assert ei.value.reason == "entry_not_found"


class _ReleasesStub:
    def __init__(self):
        self.req = None

    async def ListOntologyReleases(self, req, metadata=None):
        self.req = req
        return pb.ListOntologyReleasesResponse(
            tenant="acme",
            releases=[
                pb.OntologyRelease(
                    seq=2, content_version="0123456789abcdef", fingerprint="f" * 64,
                    reason="confirm", actor="u-op", created_at=1764000000000000000, entries=12, redacted=True,
                ),
                pb.OntologyRelease(seq=1, content_version="0", fingerprint="e", reason="catch_up", entries=10),
            ],
        )

    async def DiffOntologyReleases(self, req, metadata=None):
        self.req = req
        return pb.DiffOntologyReleasesResponse(
            tenant="acme",
            to=pb.OntologyDiffSide(current=True, content_version="fedcba9876543210"),
            changes=[
                pb.OntologyEntryDiff(
                    chunk_id="c1", kind="class", change="changed", changed=["renamed", "directives"],
                    before=pb.OntologyEntryState(name="event", directives_json=b'{"identity":["title"]}'),
                    after=pb.OntologyEntryState(
                        name="incident", parent="c0", parent_name="thing", status="", meaning="m",
                        directives_json=b'{"identity":["title","date"]}',
                    ),
                ),
                pb.OntologyEntryDiff(
                    chunk_id="c2", kind="relation", change="added",
                    after=pb.OntologyEntryState(name="caused_by", directives_json=b"{}"),
                ),
            ],
            issues=["i"],
            **{"from": pb.OntologyDiffSide(seq=2, content_version="0123456789abcdef", redacted=True)},
        )


@pytest.mark.asyncio
async def test_list_ontology_releases_returns_every_header_field():
    stub = _ReleasesStub()
    got = await _client(stub).list_ontology_releases(tenant="globex")
    assert stub.req.tenant == "globex"
    assert got == {
        "tenant": "acme",
        "releases": [
            {
                "seq": 2, "content_version": "0123456789abcdef", "fingerprint": "f" * 64,
                "reason": "confirm", "actor": "u-op", "created_at": 1764000000000000000, "entries": 12,
                "redacted": True,
            },
            {
                "seq": 1, "content_version": "0", "fingerprint": "e",
                "reason": "catch_up", "actor": "", "created_at": 0, "entries": 10,
                "redacted": False,
            },
        ],
    }


@pytest.mark.asyncio
async def test_diff_ontology_releases_sends_from_and_to_and_keeps_an_absent_side_none():
    stub = _ReleasesStub()
    got = await _client(stub).diff_ontology_releases(2, tenant="globex")
    assert (getattr(stub.req, "from"), stub.req.to, stub.req.tenant) == (2, 0, "globex")
    assert got == {
        "tenant": "acme",
        "from": {"seq": 2, "current": False, "content_version": "0123456789abcdef", "redacted": True},
        "to": {"seq": 0, "current": True, "content_version": "fedcba9876543210", "redacted": False},
        "changes": [
            {
                "chunk_id": "c1", "kind": "class", "change": "changed", "changed": ["renamed", "directives"],
                "before": {
                    "name": "event", "parent": "", "parent_name": "", "status": "", "meaning": "",
                    "directives": {"identity": ["title"]},
                },
                "after": {
                    "name": "incident", "parent": "c0", "parent_name": "thing", "status": "", "meaning": "m",
                    "directives": {"identity": ["title", "date"]},
                },
            },
            {
                "chunk_id": "c2", "kind": "relation", "change": "added", "changed": [],
                "before": None,
                "after": {
                    "name": "caused_by", "parent": "", "parent_name": "", "status": "", "meaning": "",
                    "directives": {},
                },
            },
        ],
        "issues": ["i"],
    }


@pytest.mark.asyncio
async def test_diff_ontology_releases_sends_a_release_number_as_to():
    stub = _ReleasesStub()
    await _client(stub).diff_ontology_releases(1, 3)
    assert (getattr(stub.req, "from"), stub.req.to, stub.req.tenant) == (1, 3, "")


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("method", "rpc", "code", "status", "reason"),
    [
        ("list", "ListOntologyReleases", grpc.StatusCode.PERMISSION_DENIED, 7, "forbidden"),
        ("diff", "DiffOntologyReleases", grpc.StatusCode.NOT_FOUND, 5, "release_not_found"),
        ("diff", "DiffOntologyReleases", grpc.StatusCode.INVALID_ARGUMENT, 3, "invalid_request"),
        ("diff", "DiffOntologyReleases", grpc.StatusCode.UNAVAILABLE, 14, "unavailable"),
    ],
)
async def test_ontology_release_refusal_carries_the_code_as_reason(method, rpc, code, status, reason):
    trailing = grpc.aio.Metadata()
    trailing.add("grpc-status-details-bin", _status_details(status, "refused", reason))
    err = grpc.aio.AioRpcError(
        code=code,
        initial_metadata=grpc.aio.Metadata(),
        trailing_metadata=trailing,
        details="refused",
        debug_error_string="",
    )

    async def _raise(req, metadata=None):
        raise err

    stub = type("_Refusing", (), {})()
    setattr(stub, rpc, _raise)
    client = _client(stub)
    call = client.list_ontology_releases() if method == "list" else client.diff_ontology_releases(9)
    with pytest.raises(LoomcycleError) as ei:
        await call
    assert ei.value.reason == reason


def _pb_job(**kw):
    return pb.OntologyJobStatus(
        id="j1", kind="concept_retag", entry="c1", to="topics/reporting/risk",
        to_tags=["topics/reporting/risk"], state="running", step="document_tags", done={"chunk_tags": 4},
        error="", remaining=7, scope="user", scopes_done=1, scopes_total=3,
        created_at=1764000000123456789, updated_at=1764000000123456790,
        **{"from": ["topics/risk"]}, **kw,
    )


_JOB = {
    "id": "j1", "kind": "concept_retag", "entry": "c1", "from": ["topics/risk"], "to": "topics/reporting/risk",
    "to_tags": ["topics/reporting/risk"], "state": "running", "step": "document_tags", "done": {"chunk_tags": 4},
    "error": "", "remaining": 7, "scope": "user", "scopes_done": 1, "scopes_total": 3,
    "created_at": 1764000000123456789, "updated_at": 1764000000123456790, "alias": "",
}


class _JobStub:
    def __init__(self, job=None):
        self.req = None
        self.job = job

    async def GetOntologyJob(self, req, metadata=None):
        self.req = req
        return pb.OntologyJobResponse(tenant="acme", job=self.job)

    async def ResumeOntologyJob(self, req, metadata=None):
        self.req = req
        return pb.OntologyJobResponse(tenant="acme", job=self.job)


@pytest.mark.asyncio
async def test_get_ontology_job_returns_every_field_of_the_job():
    stub = _JobStub(_pb_job())
    got = await _client(stub).get_ontology_job(tenant="globex")
    assert stub.req.tenant == "globex"
    assert got == {"tenant": "acme", "job": _JOB}


@pytest.mark.asyncio
async def test_get_ontology_job_reads_no_job_as_none():
    got = await _client(_JobStub()).get_ontology_job()
    assert got == {"tenant": "acme", "job": None}


@pytest.mark.asyncio
async def test_resume_ontology_job_sends_the_id_and_returns_the_job():
    stub = _JobStub(_pb_job())
    got = await _client(stub).resume_ontology_job(id="j1", tenant="globex")
    assert (stub.req.id, stub.req.tenant) == ("j1", "globex")
    assert got["job"] == _JOB


@pytest.mark.asyncio
async def test_get_ontology_job_carries_a_class_merges_alias():
    got = await _client(_JobStub(_pb_job(alias="not_written"))).get_ontology_job()
    assert got["job"]["alias"] == "not_written"


@pytest.mark.asyncio
async def test_plan_ontology_sends_a_merge_change_with_into():
    stub = _PlanStub()
    await _client(stub).plan_ontology([{"op": "merge", "entry": "b1", "into": "a1"}])
    assert [(c.op, c.entry, c.into) for c in stub.req.changes] == [("merge", "b1", "a1")]


@pytest.mark.asyncio
async def test_plan_ontology_carries_a_class_renames_job_block():
    class _RenamePlanStub:
        async def PlanOntology(self, req, metadata=None):
            return pb.PlanOntologyResponse(
                tenant="acme",
                changes=[
                    pb.OntologyPlannedChange(
                        op="rename",
                        entry=pb.OntologyPlanEntry(chunk_id="c1", name="Bulletin", section="classes", kind="class"),
                        risk="stales",
                        job=pb.OntologyRenameJobPlan(
                            steps=[pb.OntologyRenameJobStep(name="documents_type", tenant_scope=2, other_scopes=5)],
                            blocked=["the plan could not count every scope"],
                            collisions=[pb.OntologyRenameCollision(column="identity_key", key="bulletin:a", into="circular:a", holder="c9")],
                            collisions_total=3, collisions_other_scopes=2, scopes_not_counted=1,
                            running=_pb_job(), notes=["n"], kind="class_rename",
                        ),
                    )
                ],
            )

    got = await _client(_RenamePlanStub()).plan_ontology([{"op": "rename", "entry": "c1", "name": "Circular"}])
    assert got["changes"][0]["job"] == {
        "steps": [{"name": "documents_type", "tenant_scope": 2, "other_scopes": 5}],
        "runnable": False,
        "blocked": ["the plan could not count every scope"],
        "collisions": [{"column": "identity_key", "key": "bulletin:a", "into": "circular:a", "holder": "c9"}],
        "collisions_total": 3,
        "collisions_other_scopes": 2,
        "scopes_not_counted": 1,
        "running": _JOB,
        "notes": ["n"],
        "kind": "class_rename",
        "tag_moves": [],
    }


@pytest.mark.asyncio
async def test_plan_ontology_carries_a_concept_retag_job_block():
    class _RetagPlanStub:
        async def PlanOntology(self, req, metadata=None):
            return pb.PlanOntologyResponse(
                tenant="acme",
                changes=[
                    pb.OntologyPlannedChange(
                        op="move",
                        entry=pb.OntologyPlanEntry(chunk_id="c1", name="Risk", section="schemes", kind="concept"),
                        risk="stales",
                        job=pb.OntologyRenameJobPlan(
                            kind="concept_retag",
                            tag_moves=[pb.OntologyTagMove(**{"from": "topics/risk", "to": "topics/reporting/risk"})],
                            steps=[pb.OntologyRenameJobStep(name="document_tags", tenant_scope=1, other_scopes=2)],
                            runnable=True,
                        ),
                    )
                ],
            )

    got = await _client(_RetagPlanStub()).plan_ontology([{"op": "move", "entry": "c1", "parent": "c2"}])
    job = got["changes"][0]["job"]
    assert job["kind"] == "concept_retag"
    assert job["tag_moves"] == [{"from": "topics/risk", "to": "topics/reporting/risk"}]
    assert job["steps"] == [{"name": "document_tags", "tenant_scope": 1, "other_scopes": 2}]
    assert job["running"] is None


@pytest.mark.asyncio
async def test_resume_ontology_job_requires_the_id():
    # A resume names the job it carries on: without an id the call is not made.
    stub = _JobStub()
    with pytest.raises(TypeError):
        await _client(stub).resume_ontology_job()  # type: ignore[call-arg]
    assert stub.req is None


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("rpc", "code", "status", "reason"),
    [
        ("GetOntologyJob", grpc.StatusCode.PERMISSION_DENIED, 7, "forbidden"),
        ("ResumeOntologyJob", grpc.StatusCode.NOT_FOUND, 5, "job_not_found"),
        ("ResumeOntologyJob", grpc.StatusCode.FAILED_PRECONDITION, 9, "job_busy"),
        ("ResumeOntologyJob", grpc.StatusCode.INVALID_ARGUMENT, 3, "invalid_request"),
        ("ResumeOntologyJob", grpc.StatusCode.UNAVAILABLE, 14, "unavailable"),
    ],
)
async def test_ontology_job_refusal_carries_the_code_as_reason(rpc, code, status, reason):
    trailing = grpc.aio.Metadata()
    trailing.add("grpc-status-details-bin", _status_details(status, "refused", reason))
    err = grpc.aio.AioRpcError(
        code=code,
        initial_metadata=grpc.aio.Metadata(),
        trailing_metadata=trailing,
        details="refused",
        debug_error_string="",
    )

    async def _raise(req, metadata=None):
        raise err

    stub = type("_Refusing", (), {})()
    setattr(stub, rpc, _raise)
    client = _client(stub)
    call = client.get_ontology_job() if rpc == "GetOntologyJob" else client.resume_ontology_job(id="j1")
    with pytest.raises(LoomcycleError) as ei:
        await call
    assert ei.value.reason == reason


class _LensRefitStub:
    def __init__(self):
        self.req = None

    async def RefitLensMap(self, req, metadata=None):
        self.req = req
        return pb.RefitLensMapResponse(
            tenant="acme", lens="shape", status="fitted", model="fake/m1",
            version=2, lens_version=1, documents=16, placed=16, removed=0,
        )


@pytest.mark.asyncio
async def test_refit_lens_map_sends_the_lens_and_returns_every_field():
    stub = _LensRefitStub()
    got = await _client(stub).refit_lens_map(lens="shape", tenant="globex")
    assert (stub.req.lens, stub.req.tenant) == ("shape", "globex")
    assert got == {
        "tenant": "acme", "lens": "shape", "status": "fitted", "note": "", "model": "fake/m1",
        "version": 2, "lens_version": 1, "documents": 16, "placed": 16, "removed": 0, "more": False,
    }


@pytest.mark.asyncio
async def test_refit_lens_map_refusal_carries_the_code_as_reason():
    trailing = grpc.aio.Metadata()
    trailing.add("grpc-status-details-bin", _status_details(9, "refused", "lens_unavailable"))
    err = grpc.aio.AioRpcError(
        code=grpc.StatusCode.FAILED_PRECONDITION,
        initial_metadata=grpc.aio.Metadata(),
        trailing_metadata=trailing,
        details="refused",
        debug_error_string="",
    )

    async def _raise(req, metadata=None):
        raise err

    stub = type("_Refusing", (), {})()
    setattr(stub, "RefitLensMap", _raise)
    with pytest.raises(LoomcycleError) as ei:
        await _client(stub).refit_lens_map(lens="shape")
    assert ei.value.reason == "lens_unavailable"


class _RollbackStub:
    def __init__(self):
        self.req = None
        self.plan_req = None

    async def PlanOntology(self, req, metadata=None):
        self.plan_req = req
        return pb.PlanOntologyResponse(
            tenant="acme",
            changes=[
                pb.OntologyPlannedChange(
                    op="unretire",
                    entry=pb.OntologyPlanEntry(chunk_id="c1", name="Memo", section="classes", kind="class"),
                    risk="none",
                    release=2,
                )
            ],
        )

    async def ApplyOntologyRollback(self, req, metadata=None):
        self.req = req
        return pb.ApplyOntologyRollbackResponse(
            tenant="acme",
            rollback=pb.OntologyRollbackReport(
                release=2, release_content_version="aaaa", content_version="aaaa", matches=True, risk="none",
                applied=[pb.OntologyRollbackStep(op="add", entry="c2", name="Ledger", new_id="c9")],
                rename_jobs=[_pb_job()], rollback_release=3, notes=["n"], warnings=["w"],
            ),
        )


@pytest.mark.asyncio
async def test_plan_ontology_sends_a_release_change_and_reads_its_release():
    stub = _RollbackStub()
    got = await _client(stub).plan_ontology([{"op": "release", "seq": 2}, {"op": "add", "seq": 2, "entry": "c5"}])
    assert [(c.op, c.seq, c.entry) for c in stub.plan_req.changes] == [("release", 2, ""), ("add", 2, "c5")]
    assert got["changes"][0]["release"] == 2


@pytest.mark.asyncio
async def test_rollback_ontology_sends_seq_and_fingerprint_and_returns_the_report():
    stub = _RollbackStub()
    got = await _client(stub).rollback_ontology(2, "f" * 64, tenant="globex")
    assert (stub.req.seq, stub.req.plan_fingerprint, stub.req.tenant) == (2, "f" * 64, "globex")
    assert got == {
        "tenant": "acme",
        "rollback": {
            "release": 2, "release_content_version": "aaaa", "content_version": "aaaa", "matches": True,
            "risk": "none", "applied": [{"op": "add", "entry": "c2", "name": "Ledger", "new_id": "c9"}],
            "rename_jobs": [_JOB], "rollback_release": 3, "notes": ["n"], "warnings": ["w"],
        },
    }


@pytest.mark.asyncio
async def test_rollback_ontology_run_questions_sends_the_flag_and_reads_questions_run():
    def run(result: str, rank: int):
        kw = {"pass": 1} if result == "pass" else {"fail": 1}
        return pb.OntologyQuestionsRun(
            ran=1, complete=True, top_documents=10, backend="in_process",
            questions=[pb.OntologyQuestionResult(
                chunk_id="q1", question="Who approves leave?", result=result,
                sources=[pb.OntologyQuestionSource(form="path", value="/kb/leave", document_id="d1", rank=rank)],
            )],
            **kw,
        )

    class _Questions(_RollbackStub):
        async def ApplyOntologyRollback(self, req, metadata=None):
            resp = await super().ApplyOntologyRollback(req, metadata)
            resp.questions_run.CopyFrom(pb.OntologyQuestionsCompare(
                before=run("pass", 2),
                stopped_passing=[pb.OntologyQuestionChange(chunk_id="q1", question="Who approves leave?", result="fail")],
                unavailable="the questions could not be run after the write",
            ))
            return resp

    stub = _Questions()
    got = await _client(stub).rollback_ontology(2, "f" * 64, run_questions=True)
    assert stub.req.run_questions is True
    qr = got["questions_run"]
    assert qr["before"]["pass"] == 1 and qr["before"]["questions"][0]["sources"][0]["rank"] == 2
    assert qr["after"] is None and qr["unavailable"].startswith("the questions")
    assert qr["stopped_passing"] == [{"chunk_id": "q1", "question": "Who approves leave?", "result": "fail"}]

    plain = _RollbackStub()
    got = await _client(plain).rollback_ontology(2, "f" * 64)
    assert plain.req.run_questions is False
    assert "questions_run" not in got


def _status_with_metadata(code: int, message: str, reason: str, meta: dict) -> bytes:
    """A serialized google.rpc.Status carrying ErrorInfo{reason, domain,
    metadata}."""

    def varint(n: int) -> bytes:
        out = b""
        while True:
            b, n = n & 0x7F, n >> 7
            if n:
                out += bytes([b | 0x80])
            else:
                return out + bytes([b])

    def field(num: int, payload: bytes) -> bytes:
        return bytes([num << 3 | 2]) + varint(len(payload)) + payload

    info = field(1, reason.encode()) + field(2, b"loomcycle")
    for k, v in meta.items():
        info += field(3, field(1, k.encode()) + field(2, v.encode()))
    any_ = field(1, b"type.googleapis.com/google.rpc.ErrorInfo") + field(2, info)
    return bytes([0x08, code]) + field(2, message.encode()) + field(3, any_)


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("code", "status", "reason", "meta", "fingerprint", "applied"),
    [
        (grpc.StatusCode.FAILED_PRECONDITION, 9, "plan_stale", {"fingerprint": "e" * 64}, "e" * 64, []),
        (grpc.StatusCode.FAILED_PRECONDITION, 9, "plan_required", {"fingerprint": "e" * 64}, "e" * 64, []),
        (
            grpc.StatusCode.FAILED_PRECONDITION, 9, "partially_applied",
            {"applied": '[{"op":"retire","entry":"c1","name":"Memo"}]'}, "",
            [{"op": "retire", "entry": "c1", "name": "Memo"}],
        ),
        (grpc.StatusCode.FAILED_PRECONDITION, 9, "rename_job_pending", {}, "", []),
    ],
)
async def test_rollback_ontology_refusal_carries_the_code_and_its_metadata(code, status, reason, meta, fingerprint, applied):
    trailing = grpc.aio.Metadata()
    trailing.add("grpc-status-details-bin", _status_with_metadata(status, "refused", reason, meta))
    err = grpc.aio.AioRpcError(
        code=code,
        initial_metadata=grpc.aio.Metadata(),
        trailing_metadata=trailing,
        details="refused",
        debug_error_string="",
    )

    class _Refusing:
        async def ApplyOntologyRollback(self, req, metadata=None):
            raise err

    with pytest.raises(LoomcycleError) as ei:
        await _client(_Refusing()).rollback_ontology(2, "f" * 64)
    assert ei.value.reason == reason
    assert ei.value.fingerprint == fingerprint
    assert ei.value.applied == applied


class _AcceptStub:
    def __init__(self, questions: bool = False):
        self.req = None
        self.questions = questions

    async def AcceptOntologyChange(self, req, metadata=None):
        self.req = req
        resp = pb.AcceptOntologyChangeResponse(
            tenant="acme",
            change_accepted=pb.OntologyChangeAccepted(
                proposal="p1", target="c1", target_name="Memo", kind="class", op="retire",
                applied=["retire"], risk="stales", counts={"documents": 3}, complete=True,
                superseded=["p2"], warnings=["w"], job=_pb_job(),
            ),
        )
        if self.questions:
            resp.questions_run.CopyFrom(pb.OntologyQuestionsCompare(
                before=pb.OntologyQuestionsRun(ran=1, complete=True, top_documents=10, backend="in_process", **{"pass": 1}),
                after=pb.OntologyQuestionsRun(ran=1, complete=True, top_documents=10, backend="in_process", fail=1),
                stopped_passing=[pb.OntologyQuestionChange(chunk_id="q1", question="Who approves leave?", result="fail")],
            ))
        return resp


@pytest.mark.asyncio
async def test_accept_ontology_change_sends_the_request_and_returns_the_report():
    stub = _AcceptStub()
    got = await _client(stub).accept_ontology_change("p1", plan_fingerprint="f" * 64, tenant="globex")
    assert (stub.req.chunk_id, stub.req.plan_fingerprint, stub.req.tenant, stub.req.run_questions) == (
        "p1", "f" * 64, "globex", False,
    )
    assert got == {
        "tenant": "acme",
        "change_accepted": {
            "proposal": "p1", "target": "c1", "target_name": "Memo", "kind": "class", "op": "retire",
            "applied": ["retire"], "risk": "stales", "counts": {"documents": 3}, "complete": True,
            "superseded": ["p2"], "warnings": ["w"], "job": _JOB,
        },
    }


class _SchemeAcceptStub:
    req = None

    async def AcceptOntologyChange(self, req, metadata=None):
        self.req = req
        return pb.AcceptOntologyChangeResponse(
            tenant="acme",
            scheme_accepted=pb.OntologySchemeAccepted(
                scheme="Stances", concepts=3, section_created=True, warnings=["w"], job="j1"
            ),
        )


@pytest.mark.asyncio
async def test_accept_ontology_change_reads_a_scheme_accept_without_change_accepted():
    stub = _SchemeAcceptStub()
    got = await _client(stub).accept_ontology_change("p1", margins={"2": 0.05, "1": -1})
    assert dict(stub.req.margins) == {"2": 0.05, "1": -1}
    assert got == {
        "tenant": "acme",
        "scheme_accepted": {
            "scheme": "Stances", "concepts": 3, "section_created": True, "warnings": ["w"], "job": "j1",
        },
    }


@pytest.mark.asyncio
async def test_accept_ontology_change_run_questions_sends_the_flag_and_reads_questions_run():
    stub = _AcceptStub(questions=True)
    got = await _client(stub).accept_ontology_change("p1", run_questions=True)
    assert stub.req.run_questions is True
    qr = got["questions_run"]
    assert qr["before"]["pass"] == 1 and qr["after"]["fail"] == 1
    assert qr["stopped_passing"] == [{"chunk_id": "q1", "question": "Who approves leave?", "result": "fail"}]


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("code", "status", "reason", "meta", "fingerprint", "applied"),
    [
        (grpc.StatusCode.FAILED_PRECONDITION, 9, "plan_required", {"fingerprint": "e" * 64}, "e" * 64, []),
        (grpc.StatusCode.FAILED_PRECONDITION, 9, "partially_applied", {"applied": '["edit"]'}, "", ["edit"]),
        (grpc.StatusCode.NOT_FOUND, 5, "not_a_proposal", {}, "", []),
        (grpc.StatusCode.INVALID_ARGUMENT, 3, "not_a_change_proposal", {}, "", []),
    ],
)
async def test_accept_ontology_change_refusal_carries_the_code_and_its_metadata(code, status, reason, meta, fingerprint, applied):
    trailing = grpc.aio.Metadata()
    trailing.add("grpc-status-details-bin", _status_with_metadata(status, "refused", reason, meta))
    err = grpc.aio.AioRpcError(
        code=code,
        initial_metadata=grpc.aio.Metadata(),
        trailing_metadata=trailing,
        details="refused",
        debug_error_string="",
    )

    class _Refusing:
        async def AcceptOntologyChange(self, req, metadata=None):
            raise err

    with pytest.raises(LoomcycleError) as ei:
        await _client(_Refusing()).accept_ontology_change("p1")
    assert ei.value.reason == reason
    assert ei.value.fingerprint == fingerprint
    assert ei.value.applied == applied


@pytest.mark.asyncio
async def test_plan_ontology_run_questions_sends_the_flag_and_reads_questions():
    class _Plan:
        def __init__(self, questions: bool):
            self.req = None
            self.questions = questions

        async def PlanOntology(self, req, metadata=None):
            self.req = req
            resp = pb.PlanOntologyResponse(tenant="acme", fingerprint="fp", complete=True)
            if self.questions:
                resp.questions.CopyFrom(pb.OntologyQuestionsRun(
                    ran=1, fail=1, complete=True, top_documents=10, backend="in_process",
                    questions=[pb.OntologyQuestionResult(
                        chunk_id="q1", question="Who approves leave?", result="pass", out_of_force=True, would_fail=True,
                        sources=[pb.OntologyQuestionSource(form="path", value="/kb/leave", document_id="d1", rank=2)],
                    )],
                ))
            return resp

    stub = _Plan(questions=True)
    got = await _client(stub).plan_ontology([], run_questions=True)
    assert stub.req.run_questions is True and len(stub.req.changes) == 0
    q = got["questions"]
    assert q["fail"] == 1 and q["questions"][0]["would_fail"] is True
    assert q["questions"][0]["sources"][0]["rank"] == 2

    plain = _Plan(questions=False)
    got = await _client(plain).plan_ontology([{"op": "retire", "entry": "c1"}])
    assert plain.req.run_questions is False
    assert "questions" not in got


class _SchemeMoveStub:
    def __init__(self):
        self.req = None

    async def MoveOntologyScheme(self, req, metadata=None):
        self.req = req
        return pb.MoveOntologySchemeResponse(
            tenant="acme",
            move=pb.OntologySchemeMoveReport(
                scheme=pb.OntologyPlanEntry(chunk_id="s1", name="Topics", section="schemes", kind="scheme"),
                to="document", from_document="d-onto", to_document="d-new", document_created=True,
                concepts=4, chunks=6, content_version_before="aaaa", content_version="bbbb", release=7,
                notes=["n"], warnings=["w"],
            ),
        )


@pytest.mark.asyncio
async def test_move_ontology_scheme_sends_the_request_and_returns_the_report():
    stub = _SchemeMoveStub()
    got = await _client(stub).move_ontology_scheme(
        "Topics", "document", plan_fingerprint="f" * 64, document_id="d-new", tenant="globex"
    )
    assert (stub.req.scheme, stub.req.to, stub.req.document_id, stub.req.plan_fingerprint, stub.req.tenant) == (
        "Topics", "document", "d-new", "f" * 64, "globex",
    )
    assert got == {
        "tenant": "acme",
        "move": {
            "scheme": {"chunk_id": "s1", "name": "Topics", "section": "schemes", "kind": "scheme"},
            "to": "document", "from_document": "d-onto", "to_document": "d-new", "document_created": True,
            "concepts": 4, "chunks": 6, "content_version_before": "aaaa", "content_version": "bbbb",
            "release": 7, "notes": ["n"], "warnings": ["w"],
        },
    }


_PLAN = {"tenant": "acme", "fingerprint": "e" * 64, "changes": [{"op": "move_scheme", "entry": {"chunk_id": "s1"}}]}


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("code", "status", "reason", "meta", "fingerprint", "plan"),
    [
        (
            grpc.StatusCode.FAILED_PRECONDITION, 9, "plan_required",
            {"fingerprint": "e" * 64, "plan": json.dumps(_PLAN)}, "e" * 64, _PLAN,
        ),
        (
            grpc.StatusCode.FAILED_PRECONDITION, 9, "plan_stale",
            {"fingerprint": "e" * 64, "plan": json.dumps(_PLAN)}, "e" * 64, _PLAN,
        ),
        (grpc.StatusCode.FAILED_PRECONDITION, 9, "scheme_move_refused", {}, "", None),
        (grpc.StatusCode.INVALID_ARGUMENT, 3, "invalid_request", {}, "", None),
    ],
)
async def test_move_ontology_scheme_refusal_carries_the_code_and_the_plan(code, status, reason, meta, fingerprint, plan):
    trailing = grpc.aio.Metadata()
    trailing.add("grpc-status-details-bin", _status_with_metadata(status, "refused", reason, meta))
    err = grpc.aio.AioRpcError(
        code=code,
        initial_metadata=grpc.aio.Metadata(),
        trailing_metadata=trailing,
        details="refused",
        debug_error_string="",
    )

    class _Refusing:
        async def MoveOntologyScheme(self, req, metadata=None):
            raise err

    with pytest.raises(LoomcycleError) as ei:
        await _client(_Refusing()).move_ontology_scheme("Topics", "inline")
    assert ei.value.reason == reason
    assert ei.value.fingerprint == fingerprint
    assert ei.value.plan == plan


class _SchemeDocStub:
    def __init__(self):
        self.req = None

    async def CreateOntologySchemeDocument(self, req, metadata=None):
        self.req = req
        return pb.CreateOntologySchemeDocumentResponse(
            tenant="acme", scheme="topics", document_id="d-new", path="/ontology-schemes/topics", content_version="bbbb"
        )


@pytest.mark.asyncio
async def test_create_ontology_scheme_document_sends_the_request_and_returns_the_document():
    stub = _SchemeDocStub()
    got = await _client(stub).create_ontology_scheme_document(
        "topics", title="Topics", path="/t", plan_fingerprint="f" * 64, tenant="globex"
    )
    assert (stub.req.scheme, stub.req.title, stub.req.path, stub.req.plan_fingerprint, stub.req.tenant) == (
        "topics", "Topics", "/t", "f" * 64, "globex",
    )
    assert got == {
        "tenant": "acme", "scheme": "topics", "document_id": "d-new",
        "path": "/ontology-schemes/topics", "content_version": "bbbb",
    }


@pytest.mark.asyncio
async def test_create_ontology_scheme_document_sends_only_the_scheme_by_default():
    stub = _SchemeDocStub()
    await _client(stub).create_ontology_scheme_document("topics")
    assert (stub.req.scheme, stub.req.title, stub.req.path, stub.req.plan_fingerprint, stub.req.tenant) == (
        "topics", "", "", "", "",
    )


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("code", "status", "reason", "meta", "fingerprint"),
    [
        (grpc.StatusCode.FAILED_PRECONDITION, 9, "plan_required", {"fingerprint": "e" * 64}, "e" * 64),
        (grpc.StatusCode.FAILED_PRECONDITION, 9, "plan_stale", {"fingerprint": "e" * 64}, "e" * 64),
        (grpc.StatusCode.FAILED_PRECONDITION, 9, "scheme_not_empty", {}, ""),
        (grpc.StatusCode.NOT_FOUND, 5, "scheme_not_found", {}, ""),
        (grpc.StatusCode.INVALID_ARGUMENT, 3, "document_refused", {}, ""),
    ],
)
async def test_create_ontology_scheme_document_refusal_carries_the_code_and_fingerprint(code, status, reason, meta, fingerprint):
    trailing = grpc.aio.Metadata()
    trailing.add("grpc-status-details-bin", _status_with_metadata(status, "refused", reason, meta))
    err = grpc.aio.AioRpcError(
        code=code,
        initial_metadata=grpc.aio.Metadata(),
        trailing_metadata=trailing,
        details="refused",
        debug_error_string="",
    )

    class _Refusing:
        async def CreateOntologySchemeDocument(self, req, metadata=None):
            raise err

    with pytest.raises(LoomcycleError) as ei:
        await _client(_Refusing()).create_ontology_scheme_document("topics")
    assert ei.value.reason == reason
    assert ei.value.fingerprint == fingerprint


class _SchemeTreeStub:
    def __init__(self, resp=None):
        self.req = None
        self.resp = resp

    async def OntologySchemeTree(self, req, metadata=None):
        self.req = req
        return self.resp or pb.OntologySchemeTreeResponse(
            tenant="acme",
            scheme=pb.OntologySchemeTreeScheme(name="topics", chunk_id="s1", domain="Report", origin="native", members=3, unplaced=1),
            node=pb.OntologySchemeTreeNode(chunk_id="c1", tag="topics/risk", name="Risk", members=3, direct_members=1, has_children=True),
            children=[pb.OntologySchemeTreeNode(chunk_id="c2", tag="topics/risk/market", name="Market", members=2, direct_members=2)],
            documents=[
                pb.OntologySchemeTreeDocument(
                    document_id="d1", title="Note", type="Report", path="/kb/n", brief="b",
                    placement=pb.OntologySchemeTreePlacement(status="proposed", method="classify", confidence=0.75),
                    also=["topics/other"],
                ),
                pb.OntologySchemeTreeDocument(
                    document_id="d2", title="Bare",
                    placement=pb.OntologySchemeTreePlacement(status="asserted", method="manual"),
                ),
                pb.OntologySchemeTreeDocument(document_id="d3", title="Unplaced"),
            ],
            next_cursor="d3",
        )


@pytest.mark.asyncio
async def test_ontology_scheme_tree_sends_the_request_and_returns_the_level():
    stub = _SchemeTreeStub()
    got = await _client(stub).ontology_scheme_tree(
        "topics", node="topics/risk", after="d0", limit=5, include_proposed=True, tenant="globex"
    )
    r = stub.req
    assert (r.scheme, r.node, r.after, r.limit, r.include_proposed, r.tenant) == (
        "topics", "topics/risk", "d0", 5, True, "globex",
    )
    assert got == {
        "tenant": "acme",
        "scheme": {"name": "topics", "chunk_id": "s1", "domain": "Report", "origin": "native", "retired": False,
                   "members": 3, "unplaced": 1},
        "node": {"chunk_id": "c1", "tag": "topics/risk", "name": "Risk", "members": 3, "direct_members": 1,
                 "has_children": True, "retired": False},
        "children": [{"chunk_id": "c2", "tag": "topics/risk/market", "name": "Market", "members": 2,
                      "direct_members": 2, "has_children": False, "retired": False}],
        "documents": [
            {"document_id": "d1", "title": "Note", "type": "Report", "path": "/kb/n", "brief": "b",
             "placement": {"status": "proposed", "method": "classify", "confidence": 0.75}, "also": ["topics/other"]},
            {"document_id": "d2", "title": "Bare", "type": "", "path": "", "brief": "",
             "placement": {"status": "asserted", "method": "manual", "confidence": None}, "also": []},
            {"document_id": "d3", "title": "Unplaced", "type": "", "path": "", "brief": "", "placement": None, "also": []},
        ],
        "next_cursor": "d3",
    }


@pytest.mark.asyncio
async def test_ontology_scheme_tree_top_has_no_node():
    stub = _SchemeTreeStub(pb.OntologySchemeTreeResponse(tenant="acme", scheme=pb.OntologySchemeTreeScheme(name="topics")))
    got = await _client(stub).ontology_scheme_tree("topics")
    assert (stub.req.node, stub.req.limit, stub.req.include_proposed, stub.req.tenant) == ("", 0, False, "")
    assert got["node"] is None and got["children"] == [] and got["documents"] == [] and got["next_cursor"] == ""


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("code", "status", "reason"),
    [
        (grpc.StatusCode.INVALID_ARGUMENT, 3, "invalid_scheme"),
        (grpc.StatusCode.INVALID_ARGUMENT, 3, "invalid_limit"),
        (grpc.StatusCode.PERMISSION_DENIED, 7, "forbidden"),
        (grpc.StatusCode.NOT_FOUND, 5, "scheme_not_found"),
        (grpc.StatusCode.NOT_FOUND, 5, "node_not_found"),
        (grpc.StatusCode.UNAVAILABLE, 14, "ontology_unavailable"),
    ],
)
async def test_ontology_scheme_tree_refusal_carries_the_code_as_reason(code, status, reason):
    trailing = grpc.aio.Metadata()
    trailing.add("grpc-status-details-bin", _status_details(status, "refused", reason))
    err = grpc.aio.AioRpcError(
        code=code,
        initial_metadata=grpc.aio.Metadata(),
        trailing_metadata=trailing,
        details="refused",
        debug_error_string="",
    )

    class _Refusing:
        async def OntologySchemeTree(self, req, metadata=None):
            raise err

    with pytest.raises(LoomcycleError) as ei:
        await _client(_Refusing()).ontology_scheme_tree("topics")
    assert ei.value.reason == reason


class _PlacementsStub:
    def __init__(self):
        self.req = None

    async def OntologyPlacements(self, req, metadata=None):
        self.req = req
        return pb.OntologyPlacementsResponse(
            tenant="acme",
            scheme="topics",
            dry_run=True,
            results=[
                pb.OntologyPlacementOutcome(
                    index=0, document_id="d1", add="topics/b", remove="topics/a", outcome="moved",
                    add_outcome="added", remove_outcome="removed", statement_id="e1",
                ),
                pb.OntologyPlacementOutcome(index=1, document_id="d2", add="topics/b", outcome="refused", reason="not_projected"),
            ],
            counts={"moved": 1, "refused": 1},
        )


@pytest.mark.asyncio
async def test_ontology_placements_sends_the_changes_and_returns_the_outcomes():
    stub = _PlacementsStub()
    got = await _client(stub).ontology_placements(
        "topics",
        [{"document_id": "d1", "add": "topics/b", "remove": "topics/a"}, {"document_id": "d2", "add": "topics/b"}],
        dry_run=True,
        tenant="globex",
    )
    r = stub.req
    assert (r.scheme, r.dry_run, r.tenant) == ("topics", True, "globex")
    assert [(c.document_id, c.add, c.remove) for c in r.changes] == [("d1", "topics/b", "topics/a"), ("d2", "topics/b", "")]
    assert got == {
        "tenant": "acme",
        "scheme": "topics",
        "dry_run": True,
        "results": [
            {"index": 0, "document_id": "d1", "add": "topics/b", "remove": "topics/a", "outcome": "moved", "reason": "",
             "detail": "", "add_outcome": "added", "remove_outcome": "removed", "statement_id": "e1"},
            {"index": 1, "document_id": "d2", "add": "topics/b", "remove": "", "outcome": "refused", "reason": "not_projected",
             "detail": "", "add_outcome": "", "remove_outcome": "", "statement_id": ""},
        ],
        "counts": {"moved": 1, "refused": 1},
    }


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("code", "status", "reason"),
    [
        (grpc.StatusCode.INVALID_ARGUMENT, 3, "invalid_request"),
        (grpc.StatusCode.PERMISSION_DENIED, 7, "forbidden"),
        (grpc.StatusCode.NOT_FOUND, 5, "scheme_not_found"),
        (grpc.StatusCode.UNAVAILABLE, 14, "ontology_unavailable"),
        (grpc.StatusCode.INTERNAL, 13, "ontology_write_failed"),
    ],
)
async def test_ontology_placements_refusal_carries_the_code_as_reason(code, status, reason):
    trailing = grpc.aio.Metadata()
    trailing.add("grpc-status-details-bin", _status_details(status, "refused", reason))
    err = grpc.aio.AioRpcError(
        code=code,
        initial_metadata=grpc.aio.Metadata(),
        trailing_metadata=trailing,
        details="refused",
        debug_error_string="",
    )

    class _Refusing:
        async def OntologyPlacements(self, req, metadata=None):
            raise err

    with pytest.raises(LoomcycleError) as ei:
        await _client(_Refusing()).ontology_placements("topics", [{"document_id": "d1", "add": "x"}])
    assert ei.value.reason == reason
