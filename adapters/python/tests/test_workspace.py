"""The workspace client (RFC IO §8, Amendment 1 §12 item 10): a program in a
workspace calls loomcycle through its app address. Each typed method must
become the right ``{tool, input}`` on POST <address>/v1/call with no bearer;
the address's answers must surface as typed errors that never hold the
address. The twin of adapters/ts/tests/workspace.test.ts, against a real
HTTP server on 127.0.0.1 rather than a fetch mock.
"""

from __future__ import annotations

import json
import os
import subprocess
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any, Dict, Iterator, List, Optional, Tuple

import pytest

from loomcycle.errors import LoomcycleError
from loomcycle.workspace import (
    WorkspaceAppError,
    WorkspaceClient,
    WorkspaceModeError,
    WorkspaceToolError,
    from_workspace,
)

SECRET = "c0ffee" * 10
# A header an answer is queued with to have the stub cut its body short.
_CUT = "X-Test-Cut"


def _assert_secret_nowhere(exc: BaseException) -> None:
    """Neither the error nor anything chained to it holds the secret: not
    its message, args or attributes, not a __cause__ or __context__."""
    seen = 0
    e: Optional[BaseException] = exc
    while e is not None:
        seen += 1
        assert seen < 20
        for part in (str(e), repr(e), repr(e.args), repr(vars(e))):
            assert SECRET not in part, f"{type(e).__name__} holds the address"
        if e is not exc:
            pytest.fail(f"{type(exc).__name__} chains {type(e).__name__}")
        e = e.__cause__ or e.__context__


class _Stub:
    """An app address on 127.0.0.1: records each request and answers from a
    queue (200 with ``{}`` once it is empty)."""

    def __init__(self) -> None:
        self.answers: List[Tuple[int, str, Dict[str, str]]] = []
        self.requests: List[Dict[str, Any]] = []
        stub = self

        class Handler(BaseHTTPRequestHandler):
            def _serve(self) -> None:
                n = int(self.headers.get("Content-Length") or 0)
                raw = self.rfile.read(n) if n else b""
                stub.requests.append(
                    {
                        "method": self.command,
                        "path": self.path,
                        "headers": {k.lower(): v for k, v in self.headers.items()},
                        "body": json.loads(raw) if raw else None,
                    }
                )
                status, body, headers = stub.answers.pop(0) if stub.answers else (200, "{}", {})
                data = body.encode("utf-8")
                self.send_response(status)
                for k, v in headers.items():
                    self.send_header(k, v)
                if headers.get(_CUT):
                    # Promise a body, send part of it, close the connection.
                    self.send_header("Content-Length", str(len(data) + 100))
                    self.end_headers()
                    self.wfile.write(data)
                    self.wfile.flush()
                    self.close_connection = True
                    return
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            do_GET = _serve
            do_POST = _serve

            def log_message(self, *args: Any) -> None:
                pass

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.port = self.server.server_address[1]
        self.base = f"http://127.0.0.1:{self.port}/{SECRET}"
        self.thread = threading.Thread(target=self.server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True)
        self.thread.start()

    def answer(self, status: int = 200, body: str = "{}", headers: Optional[Dict[str, str]] = None) -> None:
        self.answers.append((status, body, headers or {}))

    def client(self) -> WorkspaceClient:
        return from_workspace({"LOOMCYCLE_API_URL": self.base + "/"})

    def close(self) -> None:
        self.server.shutdown()
        self.server.server_close()


@pytest.fixture
def stub() -> Iterator[_Stub]:
    s = _Stub()
    try:
        yield s
    finally:
        s.close()


# -- typed methods become {tool, input} on /v1/call ----------------------

_CASES = [
    ("path", lambda c: c.path(op="ls", scope="user", path="/docs"), "Path", {"op": "ls", "scope": "user", "path": "/docs"}),
    (
        "document",
        lambda c: c.document({"op": "get_document", "scope": "user"}, id="d1"),
        "Document",
        {"op": "get_document", "scope": "user", "id": "d1"},
    ),
    ("calc", lambda c: c.calc({"expr": "0.1 + 0.2", "from": {"x": "k"}}), "Calc", {"expr": "0.1 + 0.2", "from": {"x": "k"}}),
    (
        "decide",
        lambda c: c.decide(state={"text": "hi"}, questions={"q": {"type": "noul"}}, model="m"),
        "Decision",
        {"state": {"text": "hi"}, "questions": {"q": {"type": "noul"}}, "model": "m"},
    ),
    ("memory", lambda c: c.memory(op="get", scope="user", key="k"), "Memory", {"op": "get", "scope": "user", "key": "k"}),
    ("file", lambda c: c.file(op="ls", where="inbox"), "File", {"op": "ls", "where": "inbox"}),
    ("call_tool", lambda c: c.call_tool("Recall", {"query": "x"}), "Recall", {"query": "x"}),
    (
        "sql_query",
        lambda c: c.sql_query("user", "SELECT 1 WHERE ? = 1", [1]),
        "Memory",
        {"op": "sql_query", "scope": "user", "statement": "SELECT 1 WHERE ? = 1", "args": [1]},
    ),
    (
        "sql_exec",
        lambda c: c.sql_exec("user", "DELETE FROM t"),
        "Memory",
        {"op": "sql_exec", "scope": "user", "statement": "DELETE FROM t"},
    ),
]


@pytest.mark.parametrize("name,run,tool,input", _CASES, ids=[c[0] for c in _CASES])
def test_from_workspace_method_posts_tool_input_without_bearer(stub: _Stub, name, run, tool, input) -> None:
    stub.answer(body='{"ok":true}')
    run(stub.client())
    assert len(stub.requests) == 1
    req = stub.requests[0]
    assert req["method"] == "POST"
    assert req["path"] == f"/{SECRET}/v1/call"
    assert req["body"] == {"tool": tool, "input": input}
    h = req["headers"]
    assert "authorization" not in h
    # The relay requires an exact Host and a Content-Length.
    assert h["host"] == f"127.0.0.1:{stub.port}"
    assert int(h["content-length"]) > 0
    assert h["content-type"] == "application/json"


def test_from_workspace_returns_the_tools_json(stub: _Stub) -> None:
    stub.answer(body='{"ok":true}')
    assert stub.client().path(op="ls", path="/") == {"ok": True}


def test_from_workspace_keywords_win_over_the_input_dict(stub: _Stub) -> None:
    stub.client().memory({"op": "get", "key": "a"}, key="b")
    assert stub.requests[0]["body"]["input"] == {"op": "get", "key": "b"}


def test_from_workspace_call_tool_returns_plain_text_as_text(stub: _Stub) -> None:
    stub.answer(body="a.txt:1:hello")
    assert stub.client().call_tool("Grep", pattern="hello") == "a.txt:1:hello"


def test_from_workspace_sql_query_rows_are_keyed_by_column(stub: _Stub) -> None:
    big = 2**63 - 1
    stub.answer(body=json.dumps({"columns": ["id", "name"], "rows": [[big, "a"]], "truncated": False}))
    res = stub.client().sql_query("user", "SELECT id, name FROM t")
    # A bigint stays exact in Python, unlike a JS number.
    assert res == {"columns": ["id", "name"], "rows": [{"id": big, "name": "a"}], "truncated": False}


def test_from_workspace_sql_query_arrays_keeps_rows_as_lists(stub: _Stub) -> None:
    stub.answer(body=json.dumps({"columns": ["a", "a"], "rows": [[1, 2]], "truncated": True}))
    res = stub.client().sql_query("user", "SELECT 1 a, 2 a", rows="arrays")
    assert res == {"columns": ["a", "a"], "rows": [[1, 2]], "truncated": True}


def test_from_workspace_sql_query_reads_null_columns_as_none(stub: _Stub) -> None:
    stub.answer(body=json.dumps({"columns": None, "rows": None, "truncated": False}))
    assert stub.client().sql_query("tenant", "SELECT 1 WHERE 0") == {"columns": [], "rows": [], "truncated": False}


def test_from_workspace_sql_query_refuses_an_unknown_row_shape_unsent(stub: _Stub) -> None:
    with pytest.raises(ValueError):
        stub.client().sql_query("user", "SELECT 1", rows="tuples")
    assert stub.requests == []


def test_from_workspace_sql_exec_answers_rows_affected(stub: _Stub) -> None:
    stub.answer(body=json.dumps({"rows_affected": 3, "last_insert_id": 0}))
    assert stub.client().sql_exec("user", "DELETE FROM t") == {"rows_affected": 3}


def test_from_workspace_self_gets_v1_self(stub: _Stub) -> None:
    self_ = {
        "run_id": "r1",
        "agent": "builder",
        "workspace_id": "w1",
        "workspace": "ws",
        "tools": {"Path": ["ls"]},
        "tool_names": ["Path"],
        "scopes": ["user"],
        "rate_per_s": 20,
        "shared": True,
        "protocol": 1,
    }
    stub.answer(body=json.dumps(self_))
    assert stub.client().workspace_self() == self_
    req = stub.requests[0]
    assert req["method"] == "GET"
    assert req["path"] == f"/{SECRET}/v1/self"
    assert req["body"] is None
    assert "authorization" not in req["headers"]


def test_from_workspace_refuses_nan_unsent(stub: _Stub) -> None:
    with pytest.raises(ValueError):
        stub.client().calc(expr="x", value=float("nan"))
    assert stub.requests == []


# -- the address's answers are typed errors ------------------------------

_REFUSALS = [
    (403, "app_op_not_granted", False, None),
    (403, "app_tool_unsupported", False, None),
    (403, "app_surface_shared", False, None),
    (403, "app_budget_exhausted", False, None),
    (410, "binding_ended", False, None),
    (503, "run_not_live", True, None),
    (429, "rate_limited", True, "1"),
    (413, "too_large", False, None),
    (502, "unavailable", True, None),
]


@pytest.mark.parametrize("status,code,retryable,retry_after", _REFUSALS, ids=[f"{r[0]}-{r[1]}" for r in _REFUSALS])
def test_from_workspace_named_refusal_is_a_workspace_app_error(stub: _Stub, status, code, retryable, retry_after) -> None:
    stub.answer(status, json.dumps({"error": code, "detail": "because"}), {"Retry-After": retry_after} if retry_after else {})
    with pytest.raises(WorkspaceAppError) as ei:
        stub.client().document(op="get_document", id="d1")
    e = ei.value
    assert isinstance(e, LoomcycleError)
    assert e.code == code
    assert e.reason == code
    assert e.status == status
    assert e.detail == "because"
    assert e.retryable is retryable
    assert e.retry_after_s == (float(retry_after) if retry_after else None)
    assert SECRET not in str(e)


# The relay answers a wrong secret or Host with a bare 404, a cut body with a
# bare 400, and a wrong method with a bare 405: none clears by waiting, so
# none may read as a retryable unavailable. A bare 429 and 5xx keep theirs.
_UNNAMED = [
    (404, "address_refused", False),
    (400, "invalid", False),
    (405, "method_not_allowed", False),
    (429, "rate_limited", True),
    (502, "unavailable", True),
    (503, "unavailable", True),
    (504, "unavailable", True),
]


@pytest.mark.parametrize("status,code,retryable", _UNNAMED, ids=[f"{u[0]}" for u in _UNNAMED])
def test_from_workspace_bare_status_is_named_by_status(stub: _Stub, status, code, retryable) -> None:
    stub.answer(status, "")
    with pytest.raises(WorkspaceAppError) as ei:
        stub.client().memory(op="get")
    e = ei.value
    assert e.code == code
    assert e.status == status
    assert e.retryable is retryable
    assert SECRET not in str(e)


def test_from_workspace_bare_429_reads_retry_after(stub: _Stub) -> None:
    stub.answer(429, "", {"Retry-After": "2.5"})
    with pytest.raises(WorkspaceAppError) as ei:
        stub.client().memory(op="get")
    assert ei.value.retry_after_s == 2.5


@pytest.mark.parametrize("value", ["0", "-1", "soon", "inf", "nan"])
def test_from_workspace_unusable_retry_after_is_none(stub: _Stub, value: str) -> None:
    stub.answer(429, "", {"Retry-After": value})
    with pytest.raises(WorkspaceAppError) as ei:
        stub.client().memory(op="get")
    assert ei.value.retry_after_s is None


def test_from_workspace_self_refusal_is_typed(stub: _Stub) -> None:
    stub.answer(410, json.dumps({"error": "binding_ended", "detail": "gone"}))
    with pytest.raises(WorkspaceAppError) as ei:
        stub.client().workspace_self()
    assert ei.value.code == "binding_ended"


def test_from_workspace_long_422_is_cut_in_the_message_and_whole_in_text(stub: _Stub) -> None:
    long = "x" * 5000
    stub.answer(422, long)
    with pytest.raises(WorkspaceToolError) as ei:
        stub.client().memory(op="get")
    e = ei.value
    assert e.text == long
    assert len(str(e)) < 1100
    assert "3976 more characters in .text" in str(e)


def test_from_workspace_422_carries_calcs_code(stub: _Stub) -> None:
    stub.answer(422, json.dumps({"error": "division_by_zero", "detail": "1/0"}))
    with pytest.raises(WorkspaceToolError) as ei:
        stub.client().calc(expr="1/0")
    e = ei.value
    assert e.tool == "Calc"
    assert e.status == 422
    assert e.code == "division_by_zero"
    assert e.retryable is False


def test_from_workspace_plain_text_422_keeps_the_text_as_message(stub: _Stub) -> None:
    stub.answer(422, "no such key")
    with pytest.raises(WorkspaceToolError) as ei:
        stub.client().memory(op="get", key="k")
    e = ei.value
    assert e.tool == "Memory"
    assert str(e) == "no such key"
    assert e.code is None


def test_from_workspace_redirect_is_not_followed(stub: _Stub) -> None:
    stub.answer(302, "", {"Location": "http://127.0.0.1:1/elsewhere"})
    with pytest.raises(WorkspaceAppError) as ei:
        stub.client().memory(op="get")
    assert ei.value.code == "address_refused"
    assert len(stub.requests) == 1


def test_from_workspace_ignores_an_http_proxy(stub: _Stub, monkeypatch: pytest.MonkeyPatch) -> None:
    # A proxy would receive the address, which is the capability.
    monkeypatch.setenv("HTTP_PROXY", "http://127.0.0.1:1")
    monkeypatch.setenv("http_proxy", "http://127.0.0.1:1")
    monkeypatch.delenv("NO_PROXY", raising=False)
    monkeypatch.delenv("no_proxy", raising=False)
    stub.answer(body='{"ok":true}')
    assert stub.client().path(op="ls") == {"ok": True}


def test_from_workspace_unreachable_address_is_unavailable_without_the_address() -> None:
    s = _Stub()
    c = s.client()
    s.close()  # nothing listens on the port now
    with pytest.raises(WorkspaceAppError) as ei:
        c.path(op="ls")
    e = ei.value
    assert e.code == "unavailable"
    assert e.reason == "connection_refused"
    assert e.retryable is True
    assert "usually gone" in e.detail
    assert e.status == 0
    _assert_secret_nowhere(e)


@pytest.mark.parametrize("status", [503, 422, 200])
def test_from_workspace_answer_cut_after_its_headers_is_unavailable_without_the_address(stub: _Stub, status: int) -> None:
    stub.answer(status, '{"error": "unavai', {_CUT: "1"})
    with pytest.raises(WorkspaceAppError) as ei:
        stub.client().memory(op="get")
    e = ei.value
    assert e.code == "unavailable"
    assert e.reason == "answer_cut"
    assert e.status == 0
    assert e.retryable is True
    _assert_secret_nowhere(e)


def test_from_workspace_refusal_and_tool_error_hold_no_address(stub: _Stub) -> None:
    stub.answer(404, "")
    with pytest.raises(WorkspaceAppError) as app:
        stub.client().memory(op="get")
    _assert_secret_nowhere(app.value)
    stub.answer(422, "no such key")
    with pytest.raises(WorkspaceToolError) as tool:
        stub.client().memory(op="get")
    _assert_secret_nowhere(tool.value)


# -- the address ----------------------------------------------------------


@pytest.mark.parametrize("env", [{}, {"LOOMCYCLE_API_URL": "  "}])
def test_from_workspace_missing_address_is_refused(env) -> None:
    with pytest.raises(WorkspaceModeError) as ei:
        from_workspace(env)
    assert ei.value.code == "workspace_address_missing"


@pytest.mark.parametrize(
    "bad",
    [
        "not a url",
        f"file:///{SECRET}",
        f"ftp://h/{SECRET}",
        f"http:///{SECRET}",
        f"http://[::1/{SECRET}",
        f"http://127.0.0.1:abc/{SECRET}",
        f"http://127.0.0.1:99999/{SECRET}",
        f"http://127.0.0.1:41234/{SECRET} x",
        f"http://127.0.0.1:41234/{SECRET}\r\nX: y",
        f"http://127.0.0.1:41234/\x00{SECRET}",
    ],
)
def test_from_workspace_invalid_address_is_refused_without_echoing_it(bad: str) -> None:
    with pytest.raises(WorkspaceModeError) as ei:
        from_workspace({"LOOMCYCLE_API_URL": bad})
    assert ei.value.code == "workspace_address_invalid"
    _assert_secret_nowhere(ei.value)


def test_from_workspace_repr_hides_the_address(stub: _Stub) -> None:
    assert SECRET not in repr(stub.client())


def test_from_workspace_drops_every_trailing_slash(stub: _Stub) -> None:
    c = from_workspace({"LOOMCYCLE_API_URL": stub.base + "/" * 10000})
    c.path(op="ls", path="/")
    assert stub.requests[0]["path"] == f"/{SECRET}/v1/call"


def test_from_workspace_reads_os_environ_by_default(stub: _Stub, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("LOOMCYCLE_API_URL", stub.base)
    from_workspace().path(op="ls")
    assert stub.requests[0]["path"] == f"/{SECRET}/v1/call"


# -- the package without grpc ---------------------------------------------

_BLOCK_GRPC = """
import sys
class Block:
    def find_spec(self, name, path=None, target=None):
        if name.split(".")[0] in ("grpc", "google"):
            raise ModuleNotFoundError("blocked: " + name, name=name)
        return None
sys.meta_path.insert(0, Block())
"""


def _run_without_grpc(code: str) -> subprocess.CompletedProcess:
    adapter = Path(__file__).resolve().parents[1]
    env = dict(os.environ, PYTHONPATH=str(adapter))
    return subprocess.run(
        [sys.executable, "-c", _BLOCK_GRPC + code],
        cwd=str(adapter),
        env=env,
        capture_output=True,
        text=True,
        timeout=60,
    )


def test_from_workspace_import_loomcycle_works_without_grpc() -> None:
    r = _run_without_grpc(
        "import loomcycle\n"
        "from loomcycle.workspace import from_workspace\n"
        "assert loomcycle.from_workspace is from_workspace\n"
        "assert 'grpc' not in sys.modules and 'loomcycle.client' not in sys.modules\n"
        "print('ok')\n"
    )
    assert r.returncode == 0, r.stderr
    assert r.stdout.strip() == "ok"


def test_from_workspace_grpc_client_names_fail_only_when_used_without_grpc() -> None:
    r = _run_without_grpc(
        "import loomcycle\n"
        "try:\n"
        "    loomcycle.LoomcycleClient\n"
        "except ModuleNotFoundError as e:\n"
        "    print('refused', e.name)\n"
    )
    assert r.returncode == 0, r.stderr
    assert r.stdout.strip() == "refused grpc"


def test_from_workspace_grpc_client_names_still_import_from_the_package() -> None:
    import loomcycle
    from loomcycle import AgentList, LoomcycleClient, RunHandle
    from loomcycle.client import LoomcycleClient as Direct

    assert LoomcycleClient is Direct
    assert {"LoomcycleClient", "RunHandle", "AgentList"} <= set(loomcycle.__all__)
    assert "LoomcycleClient" in dir(loomcycle)
    assert AgentList is not None and RunHandle is not None
    with pytest.raises(AttributeError):
        loomcycle.NoSuchName  # noqa: B018


def test_from_workspace_vendored_files_import_alone(tmp_path: Path) -> None:
    """The files Dockerfile.workspace copies into the session image are the
    whole package there: they must import with no grpcio and no client.py,
    and a gRPC name must fail with a message that says what to use."""
    import re
    import shutil

    repo = Path(__file__).resolve().parents[3]
    dockerfile = (repo / "Dockerfile.workspace").read_text()
    files = re.findall(r"adapters/python/loomcycle/(\S+)", dockerfile)
    assert "workspace.py" in files and "__init__.py" in files
    pkg = tmp_path / "loomcycle"
    pkg.mkdir()
    for f in files:
        shutil.copy(repo / "adapters" / "python" / "loomcycle" / f, pkg / f)
    r = subprocess.run(
        [
            sys.executable,
            "-c",
            _BLOCK_GRPC
            + "import loomcycle, os\n"
            + "from loomcycle.workspace import from_workspace\n"
            + "assert os.path.realpath(loomcycle.__file__).startswith(os.path.realpath(os.getcwd())), loomcycle.__file__\n"
            + "loomcycle._VENDORED_ROOT = os.getcwd()\n"
            + "try:\n"
            + "    loomcycle.LoomcycleClient\n"
            + "except ModuleNotFoundError as e:\n"
            + "    print('refused', 'from_workspace' in str(e), 'unset PYTHONPATH or run python -I' in str(e))\n",
        ],
        cwd=str(tmp_path),
        env=dict(os.environ, PYTHONPATH=str(tmp_path)),
        capture_output=True,
        text=True,
        timeout=60,
    )
    assert r.returncode == 0, r.stderr
    assert r.stdout.strip() == "refused True True"


def test_from_workspace_import_loomcycle_loads_neither_client() -> None:
    """A gRPC user pays for neither urllib.request nor the workspace client,
    and a workspace program for neither grpc nor the gRPC client; each loads
    on first use of one of its names."""
    adapter = Path(__file__).resolve().parents[1]
    r = subprocess.run(
        [
            sys.executable,
            "-c",
            "import sys, loomcycle\n"
            "for m in ('loomcycle.workspace', 'urllib.request', 'loomcycle.client', 'grpc'):\n"
            "    assert m not in sys.modules, m\n"
            "from loomcycle import from_workspace, WorkspaceAppError\n"
            "import loomcycle.workspace as w\n"
            "assert from_workspace is w.from_workspace and WorkspaceAppError is w.WorkspaceAppError\n"
            "assert 'loomcycle.client' not in sys.modules\n"
            "assert 'from_workspace' in dir(loomcycle) and 'LoomcycleClient' in dir(loomcycle)\n"
            "print('ok')\n",
        ],
        cwd=str(adapter),
        env=dict(os.environ, PYTHONPATH=str(adapter)),
        capture_output=True,
        text=True,
        timeout=60,
    )
    assert r.returncode == 0, r.stderr
    assert r.stdout.strip() == "ok"
