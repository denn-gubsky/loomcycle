"""TLS for the adapter's channel (review finding C-4).

The client used to build only a cleartext channel, so a bearer token sent to
a remote server travelled in the clear. ``tls=True`` / ``root_certificates``
build a secure channel; a bearer on a cleartext channel to a non-loopback
target warns.
"""

from __future__ import annotations

import warnings

import grpc
import pytest

from loomcycle.client import LoomcycleClient, _is_loopback_target


@pytest.mark.parametrize(
    "target,loopback",
    [
        ("127.0.0.1:8788", True),
        ("localhost:8788", True),
        ("[::1]:8788", True),
        ("dns:///localhost:8788", True),
        ("unix:/tmp/loomcycle.sock", True),
        ("10.0.0.5:8788", False),
        ("loomcycle.example.com:443", False),
        ("dns:///loomcycle.example.com:443", False),
        ("ipv4:10.1.2.3:8788", False),
        ("localhost.evil.example:8788", False),
    ],
)
def test_is_loopback_target(target, loopback):
    assert _is_loopback_target(target) is loopback


class _Spy:
    def __init__(self, monkeypatch):
        self.calls = []
        real_insecure = grpc.aio.insecure_channel
        monkeypatch.setattr(
            grpc.aio, "insecure_channel",
            lambda target, options=None: (self.calls.append(("insecure", target)), real_insecure(target, options=options))[1],
        )
        real_secure = grpc.aio.secure_channel
        monkeypatch.setattr(
            grpc.aio, "secure_channel",
            lambda target, creds, options=None: (self.calls.append(("secure", target, creds)), real_secure(target, creds, options=options))[1],
        )
        real_creds = grpc.ssl_channel_credentials
        monkeypatch.setattr(
            grpc, "ssl_channel_credentials",
            lambda root_certificates=None, **kw: (self.calls.append(("creds", root_certificates)), real_creds(root_certificates=root_certificates, **kw))[1],
        )


async def test_default_is_cleartext_as_before(monkeypatch):
    spy = _Spy(monkeypatch)
    async with LoomcycleClient(target="127.0.0.1:8788"):
        pass
    assert spy.calls == [("insecure", "127.0.0.1:8788")]


async def test_tls_true_builds_a_secure_channel(monkeypatch):
    spy = _Spy(monkeypatch)
    async with LoomcycleClient(target="loomcycle.example.com:443", auth_token="t", tls=True):
        pass
    kinds = [c[0] for c in spy.calls]
    assert kinds == ["creds", "secure"], spy.calls
    assert spy.calls[0][1] is None  # the system roots


async def test_root_certificates_imply_tls_and_are_used(monkeypatch):
    spy = _Spy(monkeypatch)
    pem = b"-----BEGIN CERTIFICATE-----\nnot-a-real-cert\n-----END CERTIFICATE-----\n"
    async with LoomcycleClient(target="loomcycle.example.com:443", root_certificates=pem):
        pass
    assert spy.calls[0] == ("creds", pem)


async def test_bearer_on_cleartext_to_a_remote_target_warns():
    with pytest.warns(UserWarning, match="cleartext"):
        async with LoomcycleClient(target="10.0.0.5:8788", auth_token="t"):
            pass


async def test_no_warning_on_loopback_with_tls_or_without_a_token():
    with warnings.catch_warnings():
        warnings.simplefilter("error")
        async with LoomcycleClient(target="127.0.0.1:8788", auth_token="t"):
            pass
        async with LoomcycleClient(target="10.0.0.5:8788"):
            pass
        async with LoomcycleClient(target="10.0.0.5:8788", auth_token="t", tls=True):
            pass
