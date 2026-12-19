"""The client of a program running inside a loomcycle workspace (RFC IO §8,
Amendment 1 §12 item 10).

A program in a workspace whose agent holds an app grant calls loomcycle as
the run that owns the workspace, through the app address the worker gives it
in ``LOOMCYCLE_API_URL``::

    from loomcycle.workspace import from_workspace

    lc = from_workspace()
    doc = lc.document(op="get_document", scope="user", id="d1")
    res = lc.sql_query("user", "SELECT id, name FROM t WHERE id = ?", [1])
    for row in res["rows"]:
        print(row["name"])

The address takes two calls: ``POST <address>/v1/call`` with
``{"tool", "input"}`` (the input a model's call of that tool takes) and
``GET <address>/v1/self``. It is a capability: whoever holds it acts as the
run, so no bearer is sent and the address never appears in an error message
this module makes.

Standard library only (urllib + json), and synchronous: it imports nothing of
the gRPC client, so it works where grpcio is not installed (the workspace
session image vendors this package without it).

This is the Python twin of the TS client's ``LoomcycleClient.fromWorkspace()``
(``adapters/ts/src/workspace.ts``): the same error codes, the same mapping of
an answer with no named refusal, the same cap on a tool error's message.
"""

from __future__ import annotations

import http.client
import json
import math
import os
import urllib.error
import urllib.parse
import urllib.request
from typing import Any, Dict, List, Mapping, Optional, Sequence

from .errors import LoomcycleError

__all__ = [
    "WORKSPACE_API_URL_ENV",
    "WorkspaceClient",
    "WorkspaceAppError",
    "WorkspaceToolError",
    "WorkspaceModeError",
    "from_workspace",
]

#: The variable a workspace process finds its app address in.
WORKSPACE_API_URL_ENV = "LOOMCYCLE_API_URL"

# Refusals that can clear on their own: the run is between replicas or
# paused, the binding's rate or the address's calls in flight are spent, the
# run holds too many bindings for now, or the worker could not reach the
# runtime.
_RETRYABLE_APP_CODES = frozenset({"run_not_live", "rate_limited", "too_many_bindings", "unavailable"})

# The most of a tool's error text the message carries.
_TOOL_ERROR_MESSAGE_MAX = 1024


class WorkspaceAppError(LoomcycleError):
    """A call the app address refused by name.

    ``code`` (and ``reason``) is the refusal's name — ``run_not_live``,
    ``binding_ended``, ``rate_limited``, ``too_large``, ``app_op_not_granted``,
    ``app_budget_exhausted``, … (open-ended: a newer server may name others)
    — ``detail`` its sentence and ``status`` the HTTP status it came with. An
    answer with no named refusal is named by its status: ``address_refused``
    (404: the address is wrong or no longer served), ``invalid`` (400),
    ``method_not_allowed`` (405), ``rate_limited`` (429), ``unavailable``
    (502/503/504). ``binding_ended`` is final for this address: the run
    ended, the workspace was released or parked, or the grant changed.

    ``retryable`` says the refusal can clear on its own, not that the call
    did nothing. An ``unavailable`` answer (the runtime's answer was lost or
    cut, the call ran out of time, or the address did not answer at all) may
    come after the call already ran: a write may have been applied. Retry
    only a read or an idempotent write; check before repeating any other.
    ``retry_after_s`` is the wait the address asked for, when it said.

    When no answer came at all, ``status`` is 0 and ``code`` is
    ``unavailable`` (retryable), with ``reason`` saying which failure it was:
    ``connection_refused`` (nothing listens on the address: it is usually
    gone, because the binding ended or the session restarted, so a retry
    loop on it should be short), ``answer_cut`` (the connection dropped
    during the answer: the call may have run) or ``no_answer`` (any other
    failure, a timeout included)."""

    def __init__(
        self,
        code: str,
        detail: str,
        *,
        status: int,
        body_text: str = "",
        retry_after_s: Optional[float] = None,
        reason: Optional[str] = None,
    ) -> None:
        super().__init__(f"{code}: {detail}" if detail else code, code)
        self.reason = reason or code
        self.detail = detail
        self.status = status
        self.body_text = body_text
        self.retry_after_s = retry_after_s

    @property
    def retryable(self) -> bool:
        return self.code in _RETRYABLE_APP_CODES


class WorkspaceToolError(LoomcycleError):
    """The tool ran and answered with its own error (the address's 422), as a
    model's call of it would get.

    ``tool`` names it; ``text`` is the tool's whole text, and the message its
    first 1 KiB (marked when cut), since a message ends up in logs. ``code``
    is the tool's own code when its text is a JSON object with a string
    ``error`` (Calc's refusals are), else None. A SQL refusal is one of
    these, with the Memory tool's text."""

    def __init__(self, tool: str, text: str, *, status: int, code: Optional[str] = None) -> None:
        if len(text) > _TOOL_ERROR_MESSAGE_MAX:
            message = (
                f"{text[:_TOOL_ERROR_MESSAGE_MAX]}… "
                f"[{len(text) - _TOOL_ERROR_MESSAGE_MAX} more characters in .text]"
            )
        else:
            message = text or f"{tool} failed"
        super().__init__(message, code)
        self.reason = code
        self.tool = tool
        self.text = text
        self.status = status
        self.body_text = text[:1024]


class WorkspaceModeError(LoomcycleError):
    """A refusal made in the client, before any request. ``code`` is:

    * ``workspace_address_missing`` — ``LOOMCYCLE_API_URL`` is not set (the
      process is not in a workspace whose agent holds an app grant, or was
      not started by an op that gives the address);
    * ``workspace_address_invalid`` — it is set but is not an http(s) URL.

    The message never holds the address."""

    def __init__(self, code: str, message: str) -> None:
        super().__init__(message, code)
        self.reason = code


def from_workspace(
    env: Optional[Mapping[str, str]] = None,
    *,
    timeout: Optional[float] = None,
) -> "WorkspaceClient":
    """The client of the app address in ``LOOMCYCLE_API_URL``.

    ``env`` is where the variable is read from (default ``os.environ``);
    ``timeout`` the seconds a call may take before it is given up as
    ``unavailable`` (default: no limit, since a model call can be long).
    Raises ``WorkspaceModeError`` when the variable is unset or not an
    http(s) URL."""
    source = os.environ if env is None else env
    raw = (source.get(WORKSPACE_API_URL_ENV) or "").strip()
    if not raw:
        raise WorkspaceModeError(
            "workspace_address_missing",
            f"{WORKSPACE_API_URL_ENV} is not set: this process has no app address (it runs outside a "
            "workspace, or the agent that owns the workspace holds no app grant)",
        )
    # Whitespace or a control character inside the address would reach the
    # request line or the Host header; no address the worker mints has one.
    if any(c.isspace() or ord(c) < 0x20 or ord(c) == 0x7F for c in raw):
        raise WorkspaceModeError(
            "workspace_address_invalid", f"{WORKSPACE_API_URL_ENV} holds whitespace or a control character"
        )
    try:
        parts = urllib.parse.urlsplit(raw)
        # Read here so a bad port is refused now, not as an InvalidURL (with
        # the address in it) at the first call.
        _ = parts.port
        valid = parts.scheme in ("http", "https") and bool(parts.hostname)
    except ValueError:
        valid = False
    if not valid:
        raise WorkspaceModeError("workspace_address_invalid", f"{WORKSPACE_API_URL_ENV} is not an http(s) URL")
    # A loop, not rstrip-by-regex: CodeQL flagged the TS twin's /\/+$/ as
    # polynomial on a long run of slashes. rstrip("/") is linear too; the
    # loop keeps the two clients' rule visibly the same.
    end = len(raw)
    while end > 0 and raw[end - 1] == "/":
        end -= 1
    return WorkspaceClient(raw[:end], timeout=timeout)


class WorkspaceClient:
    """Calls loomcycle's tools as the run that owns this workspace. Make one
    with ``from_workspace()``.

    Each typed method takes the tool's input as a model would send it, as a
    dict, keyword arguments, or both (keywords win)::

        lc.path(op="ls", scope="user", path="/docs")
        lc.calc({"expr": "x + 1", "from": {...}})   # "from" is a keyword

    and returns the tool's result: parsed JSON, or the text as it is when it
    is not JSON (Read, Grep and Glob answer text). What a call may do is the
    run's authority narrowed by the agent's app grant; ask
    ``workspace_self()`` for it.

    A refusal of the address raises ``WorkspaceAppError``, a tool's own error
    ``WorkspaceToolError``."""

    def __init__(self, base_url: str, *, timeout: Optional[float] = None) -> None:
        # The address without its trailing slash. A capability: never logged
        # or put in an error by this module.
        self._base_url = base_url
        self._timeout = timeout
        # No proxy: urllib would otherwise send the address (the capability)
        # to whatever HTTP_PROXY names. No redirects: the address never
        # answers one, and following it would carry the call elsewhere.
        self._opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), _NoRedirect())

    def __repr__(self) -> str:
        return "WorkspaceClient(<app address>)"

    # -- the tools --------------------------------------------------------

    def path(self, input: Optional[Mapping[str, Any]] = None, /, **fields: Any) -> Any:
        """The Path tool (``op`` resolve / ls / stat / mkdir / mv / rm)."""
        return self.call_tool("Path", input, **fields)

    def document(self, input: Optional[Mapping[str, Any]] = None, /, **fields: Any) -> Any:
        """The Document tool (``op`` get_document / search / export_md /
        create_document / …)."""
        return self.call_tool("Document", input, **fields)

    def calc(self, input: Optional[Mapping[str, Any]] = None, /, **fields: Any) -> Any:
        """The Calc tool (``expr``, and ``from`` / ``to`` references)."""
        return self.call_tool("Calc", input, **fields)

    def decide(self, input: Optional[Mapping[str, Any]] = None, /, **fields: Any) -> Any:
        """The Decision tool (``state``, ``questions``, ``model``): a model
        call, charged to the binding's ``model_budget``."""
        return self.call_tool("Decision", input, **fields)

    def memory(self, input: Optional[Mapping[str, Any]] = None, /, **fields: Any) -> Any:
        """The Memory tool (``op`` get / set / search / sql_query / …)."""
        return self.call_tool("Memory", input, **fields)

    def file(self, input: Optional[Mapping[str, Any]] = None, /, **fields: Any) -> Any:
        """The File tool (``op`` ls / stat / extract / import / …)."""
        return self.call_tool("File", input, **fields)

    def sql_query(
        self,
        scope: str,
        statement: str,
        args: Optional[Sequence[Any]] = None,
        *,
        rows: str = "objects",
    ) -> Dict[str, Any]:
        """One SQL statement that returns rows, as the Memory tool's
        ``sql_query``: ``{"columns", "rows", "truncated"}``. ``rows`` is
        ``"objects"`` (each row a dict keyed by column; of two columns with
        one name the later wins) or ``"arrays"`` (each row a list, in column
        order).

        Values are the Memory tool's, not the REST SQL route's mapping: a
        bigint is a JSON integer (exact in Python), a numeric a float, a date
        or timestamp an RFC 3339 instant in UTC (a DATE reads as midnight
        UTC), a json/jsonb column its JSON text as a string, and a bytea or
        BLOB stored as text that text. Cast in the statement where it
        matters (``id::text``, ``to_char(d, 'YYYY-MM-DD')``). A SQL refusal
        is a ``WorkspaceToolError`` with the tool's text, not a code and an
        SQLSTATE. There are no transactions from a program (RFC IO §12.1):
        each call is one statement."""
        if rows not in ("objects", "arrays"):
            raise ValueError('rows is "objects" or "arrays"')
        res = self.memory(_sql_input("sql_query", scope, statement, args))
        if not isinstance(res, dict):
            res = {}
        # The tool writes a query with no columns as null.
        columns: List[str] = res.get("columns") or []
        raw_rows: List[List[Any]] = res.get("rows") or []
        out_rows: List[Any]
        if rows == "arrays":
            out_rows = raw_rows
        else:
            out_rows = [dict(zip(columns, r)) for r in raw_rows]
        return {"columns": columns, "rows": out_rows, "truncated": bool(res.get("truncated", False))}

    def sql_exec(self, scope: str, statement: str, args: Optional[Sequence[Any]] = None) -> Dict[str, Any]:
        """One SQL statement that writes, as the Memory tool's ``sql_exec``:
        ``{"rows_affected": n}``. DDL (CREATE, ALTER, DROP, …) needs
        ``define`` in the app grant; other writes ``sql_exec``."""
        res = self.memory(_sql_input("sql_exec", scope, statement, args))
        n = res.get("rows_affected", 0) if isinstance(res, dict) else 0
        return {"rows_affected": n}

    def call_tool(self, tool: str, input: Optional[Mapping[str, Any]] = None, /, **fields: Any) -> Any:
        """Any tool the app grant names (Recall, Read, Grep, Glob, Identity,
        Context ``op=self``, Llm ``chat``, …) by its name, with the input a
        model's call takes. The result is the tool's JSON, or its text when
        it is not JSON."""
        body = dict(input or {})
        body.update(fields)
        text = self._call_text(tool, body)
        try:
            return json.loads(text)
        except ValueError:
            return text

    def workspace_self(self) -> Dict[str, Any]:
        """What the app address lets this program do now (``GET /v1/self``):
        ``run_id``, ``agent``, ``workspace_id``, ``workspace``, ``tools``
        (each granted tool and its ops; an op-less tool has the single op
        ``call``), ``tool_names``, ``scopes``, ``rate_per_s``, ``shared``
        (may run while a surface of the workspace is shared with other
        people), ``protocol`` and, when the grant has one, ``model_budget``."""
        status, headers, text = self._send("GET", "/v1/self", None)
        if status != 200:
            raise _answer_error("self", status, headers, text)
        return json.loads(text)

    # -- the transport ----------------------------------------------------

    def _call_text(self, tool: str, input: Mapping[str, Any]) -> str:
        # allow_nan=False: NaN is not JSON, so refuse it here rather than send
        # a body the address cannot read.
        body = json.dumps({"tool": tool, "input": input}, allow_nan=False, separators=(",", ":"))
        status, headers, text = self._send("POST", "/v1/call", body.encode("utf-8"))
        if status != 200:
            raise _answer_error(tool, status, headers, text)
        return text

    def _send(self, method: str, path: str, body: Optional[bytes]) -> "tuple[int, Mapping[str, str], str]":
        # urllib sets Host to the address's host:port and Content-Length for
        # a bytes body, both of which the relay requires. No Authorization:
        # the address is the credential.
        req = urllib.request.Request(self._base_url + path, data=body, method=method)
        if body is not None:
            req.add_header("Content-Type", "application/json")
        # Every failure is raised after the try, not inside an except: an
        # exception raised there would carry the caught one as __context__,
        # and urllib's (HTTPError.url, InvalidURL's text) hold the address.
        failure: Optional[Exception] = None
        try:
            with self._opener.open(req, timeout=self._timeout) as resp:
                return resp.status, resp.headers, resp.read().decode("utf-8", "replace")
        except urllib.error.HTTPError as e:
            try:
                text = e.read().decode("utf-8", "replace")
            except (OSError, http.client.HTTPException) as cut:
                # The headers came and the body did not: whatever the status
                # said, the answer is lost.
                failure = _no_answer(cut, during_answer=True)
            else:
                return e.code, e.headers, text
            finally:
                e.close()
        except (urllib.error.URLError, OSError, http.client.HTTPException) as e:
            failure = _no_answer(e.reason if isinstance(e, urllib.error.URLError) else e, during_answer=False)
        except ValueError:
            # from_workspace refuses an address urllib cannot use; this is a
            # backstop that names nothing of it.
            failure = WorkspaceModeError("workspace_address_invalid", f"{WORKSPACE_API_URL_ENV} is not usable")
        if failure is None:  # unreachable: every branch above returns or sets it
            raise RuntimeError("unreachable")
        raise failure


def _no_answer(why: Any, *, during_answer: bool) -> WorkspaceAppError:
    """The error for a call that got no whole answer. It names only the kind
    of failure: urllib's own messages can carry the URL."""
    if isinstance(why, ConnectionRefusedError):
        return WorkspaceAppError(
            "unavailable",
            "the app address refused the connection; it is usually gone (the binding ended or the session restarted)",
            status=0,
            reason="connection_refused",
        )
    if during_answer or isinstance(why, (ConnectionResetError, http.client.HTTPException)):
        return WorkspaceAppError(
            "unavailable",
            f"the app address's answer was cut ({type(why).__name__}); the call may have run",
            status=0,
            reason="answer_cut",
        )
    return WorkspaceAppError(
        "unavailable", f"the app address did not answer ({type(why).__name__})", status=0, reason="no_answer"
    )


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):  # type: ignore[no-untyped-def]
        return None


def _sql_input(op: str, scope: str, statement: str, args: Optional[Sequence[Any]]) -> Dict[str, Any]:
    out: Dict[str, Any] = {"op": op, "scope": scope, "statement": statement}
    if args is not None:
        out["args"] = list(args)
    return out


def _answer_error(tool: str, status: int, headers: Any, text: str) -> LoomcycleError:
    """The error an answer other than 200 is: the tool's own error (422),
    else the refusal the body names, else (a body with no name: the relay's
    bare 404 for a wrong secret or Host, its bare 400 for a cut body, a 405)
    the name of its status. None of those clears by waiting, so none of them
    is ``unavailable``."""
    body = _json_object(text)
    err = body.get("error") if body is not None else None
    if status == 422:
        return WorkspaceToolError(tool, text, status=status, code=err if isinstance(err, str) else None)
    code = err if isinstance(err, str) and err else _unnamed_refusal(status)
    detail = body.get("detail") if body is not None else None
    if not isinstance(detail, str):
        detail = f"the app address answered {status}"
    return WorkspaceAppError(
        code,
        detail,
        status=status,
        body_text=text[:1024],
        retry_after_s=_retry_after(headers.get("Retry-After") if headers is not None else None),
    )


def _unnamed_refusal(status: int) -> str:
    """The code of an answer whose body names none, by its status."""
    if status == 400:
        return "invalid"
    if status == 405:
        return "method_not_allowed"
    if status == 429:
        return "rate_limited"
    if status in (502, 503, 504):
        return "unavailable"
    return "address_refused"


def _retry_after(value: Optional[str]) -> Optional[float]:
    if value is None:
        return None
    try:
        after = float(value)
    except ValueError:
        return None
    return after if math.isfinite(after) and after > 0 else None


def _json_object(text: str) -> Optional[Dict[str, Any]]:
    try:
        v = json.loads(text)
    except ValueError:
        return None
    return v if isinstance(v, dict) else None
