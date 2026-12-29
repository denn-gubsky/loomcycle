"""The model configuration changed at run time (RFC IU) over the ModelConfig
RPC: the request each method builds, and what an answer and a refusal become."""

import json

import grpc
import pytest
from google.protobuf import any_pb2

from loomcycle import LoomcycleClient
from loomcycle._generated import loomcycle_pb2 as pb
from loomcycle.errors import InvalidArgumentError, LoomcycleError, UnavailableError


class _Stub:
    def __init__(self, answer=None, error=None) -> None:
        self.answer, self.error, self.reqs = answer or {}, error, []

    async def ModelConfig(self, req, metadata=None):
        self.reqs.append(req)
        if self.error is not None:
            raise self.error
        return pb.ModelConfigResponse(result_json=json.dumps(self.answer).encode())


def _client(stub: _Stub) -> LoomcycleClient:
    client = LoomcycleClient(channel=grpc.aio.insecure_channel("127.0.0.1:1"))
    client._stub = stub  # type: ignore[assignment]
    return client


def _field(number: int, payload: bytes) -> bytes:
    assert len(payload) < 128
    return bytes([number << 3 | 2, len(payload)]) + payload


def _refusal(code: grpc.StatusCode, reason: str, *violations) -> grpc.aio.AioRpcError:
    details = [any_pb2.Any(type_url="type.googleapis.com/google.rpc.ErrorInfo", value=_field(1, reason.encode()))]
    if violations:
        bad = b"".join(_field(1, _field(1, p.encode()) + _field(2, m.encode())) for p, m in violations)
        details.append(any_pb2.Any(type_url="type.googleapis.com/google.rpc.BadRequest", value=bad))
    trailer = b"".join(_field(3, d.SerializeToString()) for d in details)
    return grpc.aio.AioRpcError(
        code, grpc.aio.Metadata(), grpc.aio.Metadata(("grpc-status-details-bin", trailer)), details="refused"
    )


@pytest.mark.asyncio
async def test_each_method_builds_its_request():
    stub = _Stub({"revision": 3, "test": {"ok": False}, "models": ["m"]})
    c = _client(stub)
    patch = {"tiers": {"middle": ["fast"], "low": None}}
    assert (await c.get_model_config(tenant="acme"))["revision"] == 3
    await c.get_model_config(scope="deployment")
    await c.update_model_config(patch, base_revision=0)
    await c.update_model_config(patch, dry_run=True)
    await c.delete_model_config(base_revision=3)
    await c.list_model_config_revisions(revision=2)
    await c.restore_model_config(2, base_revision=3, tenant="acme")
    assert await c.test_model("fast") == {"ok": False}
    assert await c.list_model_config_provider_models("primary") == ["m"]
    await c.set_model_config_policy({"self_service": False, "providers": []}, tenant="acme")
    await c.set_model_config_policy(None, tenant="acme")

    want = [
        pb.ModelConfigRequest(op="get", tenant="acme"),
        pb.ModelConfigRequest(op="get", scope="deployment"),
        pb.ModelConfigRequest(op="update", patch_json=json.dumps(patch).encode(), base_revision=0),
        pb.ModelConfigRequest(op="update", patch_json=json.dumps(patch).encode(), dry_run=True),
        pb.ModelConfigRequest(op="delete", base_revision=3),
        pb.ModelConfigRequest(op="revisions", revision=2),
        pb.ModelConfigRequest(op="restore", revision=2, base_revision=3, tenant="acme"),
        pb.ModelConfigRequest(op="test", model="fast"),
        pb.ModelConfigRequest(op="provider_models", provider="primary"),
        pb.ModelConfigRequest(
            op="set_policy", tenant="acme", policy_json=b'{"self_service": false, "providers": []}'
        ),
        pb.ModelConfigRequest(op="set_policy", tenant="acme", policy_json=b"null"),
    ]
    assert stub.reqs == want
    # 0 is a layer never set; none given is a different request.
    assert stub.reqs[2].HasField("base_revision")
    assert not stub.reqs[3].HasField("base_revision")


@pytest.mark.asyncio
async def test_a_refused_change_names_every_entry():
    err = _refusal(grpc.StatusCode.INVALID_ARGUMENT, "invalid_model_config", ("tiers.middle", "é"), ("models.x", "b"))
    with pytest.raises(InvalidArgumentError) as e:
        await _client(_Stub(error=err)).update_model_config({}, dry_run=True)
    assert e.value.problems == [{"path": "tiers.middle", "message": "é"}, {"path": "models.x", "message": "b"}]


@pytest.mark.asyncio
async def test_a_conflict_and_an_unreadable_configuration_are_told_apart():
    with pytest.raises(LoomcycleError) as e:
        await _client(_Stub(error=_refusal(grpc.StatusCode.ABORTED, "revision_conflict"))).delete_model_config()
    assert e.value.reason == "revision_conflict" and not e.value.retryable
    with pytest.raises(UnavailableError) as u:
        await _client(_Stub(error=_refusal(grpc.StatusCode.UNAVAILABLE, "model_config_unavailable"))).get_model_config()
    assert u.value.retryable


@pytest.mark.asyncio
async def test_a_missing_revision_is_not_a_missing_agent():
    with pytest.raises(LoomcycleError) as e:
        await _client(_Stub(error=_refusal(grpc.StatusCode.NOT_FOUND, "not_found"))).restore_model_config(99)
    assert type(e.value) is LoomcycleError and e.value.reason == "not_found"


@pytest.mark.asyncio
@pytest.mark.parametrize("reason,code,retryable", [
    ("volume_unavailable", grpc.StatusCode.UNAVAILABLE, True),
    ("volume_corrupt", grpc.StatusCode.INTERNAL, False),
])
async def test_a_volume_fault_says_whether_a_retry_helps(reason, code, retryable):
    with pytest.raises(LoomcycleError) as e:
        await _client(_Stub(error=_refusal(code, reason))).get_model_config()
    assert e.value.reason == reason and e.value.retryable is retryable
