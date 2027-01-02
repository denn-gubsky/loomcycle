"""Typed exceptions raised by ``LoomcycleClient``.

The gRPC server returns standard ``codes.*`` values which we map to
typed Python exceptions so callers can ``except`` on the specific
class instead of switching on ``e.code()``. The mapping mirrors
internal/api/grpc/server.go's ``mapRunnerErr``:

    InvalidArgument    → LoomcycleError (default for bad-request shape)
    FailedPrecondition → LoomcycleError (configuration/state mismatch)
    NotFound           → AgentNotFoundError or SessionNotFoundError
    AlreadyExists      → AgentIDInUseError
    ResourceExhausted  → BackpressureError
    Unauthenticated    → AuthError
    Unavailable        → UnavailableError
    Internal / other   → LoomcycleError (with the original message)

Every error has a read-only ``retryable``: True only for a refusal that
clears on its own, judged from the class and ``reason``.

The ``code`` and ``message`` attributes preserve the gRPC payload
for log correlation when the typed class doesn't carry enough.
The ``reason`` attribute names the condition when the server said which
one it is (see ``LoomcycleError``).
"""

from __future__ import annotations
from typing import Any, List, Mapping, Optional


class LoomcycleError(Exception):
    """Base class for every error LoomcycleClient raises."""

    def __init__(self, message: str, code: Optional[Any] = None) -> None:
        super().__init__(message)
        self.message = message
        # ``code`` is a ``grpc.StatusCode`` when this came from the
        # gRPC layer; ``None`` for client-side validation errors.
        self.code = code
        # ``reason`` is the server's machine-readable name for the condition
        # (``token_limit_exceeded``, ``model_not_allowed``, …): the reason of
        # the ``google.rpc.ErrorInfo`` in the status details, and the same
        # string the HTTP surface puts in an error body's ``code``. One gRPC
        # code covers several conditions, so branch on this, not on the
        # message. ``None`` when the server attached none.
        self.reason: Optional[str] = None

    @property
    def retryable(self) -> bool:
        """Whether the same call, sent again unchanged, can succeed once time
        has passed: True only for a refusal that clears on its own (see
        ``BackpressureError``, ``UnavailableError`` and ``_TRANSIENT_REASONS``),
        False otherwise.

        A read-only property rather than an attribute because it follows
        ``reason``, which is filled in after the error is built. False is the
        default because a wrong True turns a refusal that never clears into a
        retry loop that never ends, while a wrong False only surfaces an error
        the caller could have waited out. The client never retries on its
        own; bound your retries even when this is True."""
        return self.reason in _TRANSIENT_REASONS


# Reasons that clear on their own although their gRPC code, which also covers
# conditions that never do, maps to a class whose answer is otherwise False.
# The server classifies each as transient:
#   runtime_paused (UNAVAILABLE)      new runs refused until the operator resumes
#   model_config_unavailable (UNAVAILABLE)  the stored model configuration
#                                     could not be read, so the run was refused
#   volume_unavailable (UNAVAILABLE)  a volume the agent binds could not be
#                                     read, so the run was refused
#   run_queued (FAILED_PRECONDITION)  a message, retune, turn cancel or
#                                     compaction sent to a run that has not
#                                     started yet; nothing was applied
#   tier_unavailable, pin_unavailable no provider for the tier/pin is up right now
#   call_failed (UNAVAILABLE)         a decision-model call did not complete
#   timeout (DEADLINE_EXCEEDED)       a decision-model call did not answer in time
_TRANSIENT_REASONS = frozenset(
    {
        "runtime_paused",
        "model_config_unavailable",
        "volume_unavailable",
        "run_queued",
        "tier_unavailable",
        "pin_unavailable",
        "call_failed",
        "timeout",
    }
)

# RESOURCE_EXHAUSTED reasons that do NOT clear by waiting: an operator or the
# caller has to act first, so a retry loop on them never ends.
#   token_limit_exceeded  a hard token budget (until raised or the month rolls)
#   configured_run_cap    the user holds as many configured runs as allowed;
#                         start or discard one first
_CALLER_ACTION_RESOURCE_REASONS = frozenset({"token_limit_exceeded", "configured_run_cap"})

# A server that names the configured-run cap in ErrorInfo (reason
# configured_run_cap) is read by reason above. An older one sent the cap with
# no ErrorInfo — its configured-run refusals mapped by HTTP status alone — so
# for it the message is the only discriminator: the stable tail of the
# refusal's text in internal/api/http/configured_runs.go.
_CONFIGURED_RUN_CAP_MESSAGE = "start or discard one first"


class AgentNotFoundError(LoomcycleError):
    """Raised by ``get_agent`` / ``cancel_agent`` when the agent_id
    has no matching run in the cancel registry or store."""


class SessionNotFoundError(LoomcycleError):
    """Raised by ``continue_session`` / ``get_transcript`` when the
    session_id has no matching row in the store."""


class SessionBusyError(LoomcycleError):
    """Raised by ``continue_session`` when another request is already
    in flight on the same session_id. Wait + retry, or cancel the
    in-flight one via ``cancel_agent``."""


class AgentIDInUseError(LoomcycleError):
    """Raised by ``run_streaming`` / ``continue_session`` when a
    caller-supplied agent_id is already mapped to an active run.
    The caller should pick a fresh agent_id (or omit it and let the
    server generate one)."""


class BackpressureError(LoomcycleError):
    """Raised for every gRPC ``RESOURCE_EXHAUSTED`` except a snapshot over
    its size cap. ``reason`` says which condition it is:

    * ``backpressure`` — the run queue is full; ``per_user_quota_exhausted``
      — the caller's own in-flight runs are at their cap;
      ``per_tenant_quota_exhausted`` — its tenant's are; ``rate_limited``
      — the caller is starting runs too fast. These clear on their own:
      ``retryable`` is True.
    * ``token_limit_exceeded`` — a hard token budget. It does not clear
      until an operator raises the budget or the month rolls over, so
      ``retryable`` is False. Test ``retryable`` (or ``reason``) before
      retrying a BackpressureError; ``except BackpressureError: retry()``
      alone spins on the budget for the rest of the month.
    * the configured-run cap — the user already holds as many configured
      (not yet started) runs as allowed; only starting or discarding one
      makes room, so ``retryable`` is False. ``reason`` is
      ``configured_run_cap``; from an older server that sent no reason it is
      recognised by its message."""

    @property
    def retryable(self) -> bool:
        if self.reason in _CALLER_ACTION_RESOURCE_REASONS:
            return False
        return _CONFIGURED_RUN_CAP_MESSAGE not in (self.message or "")


class AuthError(LoomcycleError):
    """Raised on bad/missing bearer token. Re-issue with a valid
    ``auth_token=`` constructor arg."""


class UnavailableError(LoomcycleError):
    """Raised for gRPC ``UNAVAILABLE``: the channel can't reach the server
    (network error, server down, TLS handshake failure), the runtime is
    paused, no provider in the tier is up, or a feature the deployment does
    not have (``decision_not_configured``, an unwired connector).

    ``retryable`` (inherited) is True only where the server's ``reason``
    names a condition that clears on its own: ``runtime_paused`` (until the
    operator resumes), ``tier_unavailable`` and ``pin_unavailable`` (until a
    provider recovers), ``call_failed`` (a decision-model call that did not
    complete). A transport failure carries no reason and neither does an
    unwired connector, so ``retryable`` cannot tell them apart and stays
    False; retry a reason-less UnavailableError on your own judgement, with
    backoff and a bound."""


class InvalidArgumentError(LoomcycleError):
    """Raised on caller-supplied input validation failures.

    Two sources, distinguished by the ``code`` attribute:

    * Client-side validation (v0.8.18+): a caller-side
      precondition fails before any wire call is made — e.g.
      ``restore_snapshot`` invoked with neither ``snapshot_id`` nor
      ``raw_json``, or ``create_snapshot`` given an invalid RFC3339
      ``since_ts``. ``code`` is ``None`` for these cases.
    * Server-side validation (v0.8.22+): the server returns gRPC
      ``INVALID_ARGUMENT`` — typically on substrate admin RPCs with
      malformed JSON in ``input_json``. ``code`` is
      ``grpc.StatusCode.INVALID_ARGUMENT`` for these cases.

    Callers wanting to distinguish should inspect ``e.code``.

    ``problems`` names each entry a refused model configuration cannot have
    (``update_model_config``, ``reason`` ``invalid_model_config``), as
    ``{"path", "message"}``; empty on every other refusal."""

    def __init__(self, message: str, code: Optional[Any] = None) -> None:
        super().__init__(message, code)
        self.problems: List[Mapping[str, str]] = []


# v0.8.18 — Pause/Resume/Snapshot typed errors. Each maps from a
# specific gRPC status code on the new Pause/Snapshot RPCs.

class PauseNotConfiguredError(UnavailableError):
    """Raised when the server has no pause Manager wired (no Store
    backend on the deployment). Operator config issue; not a transient
    failure. Server returns gRPC Unavailable for this case."""

    @property
    def retryable(self) -> bool:
        return False


class AlreadyPausingError(LoomcycleError):
    """Raised by ``pause_runtime`` when the runtime is already pausing
    or paused. Server returns gRPC FailedPrecondition. Idempotent —
    a scripted ``pause if not paused`` loop can swallow this."""


class NotPausedError(LoomcycleError):
    """Raised by ``resume_runtime`` when the runtime is not paused.
    Server returns gRPC FailedPrecondition. Symmetric with
    ``AlreadyPausingError``."""


class SnapshotNotFoundError(LoomcycleError):
    """Raised by ``get_snapshot`` / ``export_snapshot`` /
    ``restore_snapshot`` / ``delete_snapshot`` when no snapshot has
    the supplied id. Server returns gRPC NotFound."""


class SnapshotTooLargeError(LoomcycleError):
    """Raised by ``create_snapshot`` when the serialised envelope
    exceeds the size cap (``max_bytes`` on the request; 512 MiB by
    default).
    Server returns gRPC ResourceExhausted."""


class SnapshotVersionError(LoomcycleError):
    """Raised by ``restore_snapshot`` when a section's declared
    version is newer than the reader supports OR unknown to the
    migration registry. Operator upgrades loomcycle before restoring.
    Server returns gRPC FailedPrecondition for both subcases."""


class CalcError(LoomcycleError):
    """Raised by ``calc`` when the Calc tool refused the expression (RFC GY):
    a syntax error, an unknown name, a domain error such as ``sqrt(-1)``, a
    limit. The same class name the TypeScript client raises.

    * ``reason`` is the tool's error code (``syntax``, ``unknown_function``,
      ``domain``, ``step_limit``, …; the help topic ``Calc/errors`` lists
      them) and ``message`` (also ``detail``) what went wrong;
    * ``hint`` is what to write instead and ``pos`` the offset in ``expr``
      where it went wrong, each ``None`` when the tool gave none;
    * ``category`` is ``validation`` (fix the call; gRPC ``INVALID_ARGUMENT``),
      ``business`` (the mathematics or a limit refused a well-formed call, so
      resending it fails the same way; ``FAILED_PRECONDITION``) or
      ``transient`` (send it again; ``UNAVAILABLE``), and ``code`` the gRPC
      status code;
    * ``retryable`` is the server's own answer.

    A call refused before the tool ran (empty input, a spent run rate, a
    run-plane token) is not a CalcError: it raises the class its gRPC code
    maps to, as on every RPC."""

    def __init__(
        self,
        message: str,
        code: Optional[Any] = None,
        *,
        reason: Optional[str] = None,
        hint: Optional[str] = None,
        pos: Optional[int] = None,
        category: Optional[str] = None,
        retryable: bool = False,
    ) -> None:
        super().__init__(message, code=code)
        self.reason = reason
        self.detail = message
        self.hint = hint
        self.pos = pos
        self.category = category
        self._retryable = retryable

    @property
    def retryable(self) -> bool:
        return self._retryable


class SubstrateToolRefusedError(LoomcycleError):
    """Raised by ``agent_def`` / ``skill_def`` when the in-process
    substrate tool refused the call (scope deny, empty body,
    allowed-tools widening, etc.). Distinct from transport
    failures: the request reached the server, the substrate tool
    ran, and the tool itself returned is_error=True with a
    human-readable reason in ``message``.

    The ``tool`` attribute identifies which substrate tool refused
    ("AgentDef" or "SkillDef"). Operators catching this error
    should surface ``message`` to the calling agent / user rather
    than retrying."""

    def __init__(self, message: str, *, tool: str = "", error_info=None) -> None:
        super().__init__(message)
        self.tool = tool
        # The refusal's structure (a loomcycle.events.ErrorInfo): category,
        # retryability, next step, and the correct call format. None when the
        # runtime did not classify it.
        self.error_info = error_info


class AclRefusedError(SubstrateToolRefusedError):
    """Raised by ``group_def`` / ``acl_def`` / ``acl_binding`` / ``authz``
    when the server refused the call. The refusal arrives as the HTTP route's
    JSON error body (``{"code": ..., "error": ...}``), which this class reads:

    * ``message`` is the body's ``error`` (the readable sentence);
    * ``reason`` is the body's ``code`` — branch on it: ``insufficient_scope``
      (not a tenant operator; ``required_scope`` names the scope),
      ``acl_self_elevation`` (a delegated writer changing its own authority),
      ``authz_subject`` (asking about another subject without being a tenant
      operator, or the subject's set could not be read), ``acl_binding_invalid``
      (the list does not exist, or the expiry has passed), ``acl_invalid``,
      ``group_external`` (a group an identity provider owns), ``*_not_found``,
      ``*_exists``, ``invalid_body``, ``unknown_op``, ``operator_plane``,
      ``restricted_token``, ``store_unavailable``, ``acl_unavailable``;
    * ``body`` is the whole decoded body (``{}`` when it was not JSON).

    It is a ``SubstrateToolRefusedError``, so a caller that already catches
    that class keeps catching these. ``retryable`` follows the server's own
    classification of the refusal (``error_info.is_retryable``), False when
    it sent none."""

    def __init__(
        self,
        message: str,
        *,
        tool: str = "",
        error_info=None,
        reason: Optional[str] = None,
        body: Optional[dict] = None,
    ) -> None:
        super().__init__(message, tool=tool, error_info=error_info)
        self.reason = reason
        self.body: dict = body if body is not None else {}
        rs = self.body.get("required_scope")
        self.required_scope: Optional[str] = rs if isinstance(rs, str) and rs else None

    @property
    def retryable(self) -> bool:
        return bool(self.error_info is not None and self.error_info.is_retryable)


class CodeAuthoringRestrictedError(LoomcycleError):
    """The caller may not store new or changed code: an agent's ``code_body``
    (one of a team's own agents included) or a code-js hook. ``reason`` is
    ``code_authoring_restricted``. By default only the operator of a deployment
    more than one principal uses may; it opens this with
    ``LOOMCYCLE_CODEJS_AUTHORING``. Nothing was stored. A save that leaves the
    code in force unchanged is not refused. Not retryable."""


class AclDeniedError(AclRefusedError):
    """An ``AclRefusedError`` with reason ``acl_denied``: an access-control
    rule bound to the caller (its subject, a group it is in, its token or its
    tenant) denies the call, or, where the deployment enforces lists, no rule
    allows it. ``action`` is the verb asked (``read``, ``author``,
    ``manage``…), ``resource`` the ``type:name`` asked about, and ``reasons``
    the rules that decided, denies first — each ``{"acl", "rule", "effect"}``
    and ``"version"`` when known; empty when no rule matched. The same call is
    refused until a list or binding changes. The TypeScript client raises its
    ``AclDeniedError`` for the same refusal."""

    def __init__(
        self,
        message: str,
        *,
        tool: str = "",
        error_info=None,
        body: Optional[dict] = None,
    ) -> None:
        super().__init__(message, tool=tool, error_info=error_info, reason="acl_denied", body=body)
        action = self.body.get("action")
        resource = self.body.get("resource")
        self.action: Optional[str] = action if isinstance(action, str) and action else None
        self.resource: Optional[str] = resource if isinstance(resource, str) and resource else None
        self.reasons: list = [
            r
            for r in (self.body.get("reasons") or [])
            if isinstance(r, dict)
            and isinstance(r.get("acl"), str)
            and isinstance(r.get("rule"), int)
            and not isinstance(r.get("rule"), bool)
            and r.get("effect") in ("allow", "deny")
        ]
