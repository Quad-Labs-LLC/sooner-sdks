"""Synchronous, dependency-free HTTP client with automatic, idempotency-safe retries."""
import email.utils
import ipaddress
import json
import math
import random
import re
import socket
import time
import uuid
from http.client import HTTPException
from urllib.error import HTTPError, URLError
from urllib.parse import urlencode, urlsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener
from typing import Any, cast

from .types import BatchResult, Email, EmailId, EmailPage, SendEmail
from .webhooks import Webhooks

MAX_RESPONSE_BYTES = 2 * 1024 * 1024
DEFAULT_MAX_RETRIES = 2
DEFAULT_INITIAL_RETRY_DELAY = 0.5
DEFAULT_MAX_RETRY_DELAY = 8.0
DEFAULT_TOTAL_TIMEOUT = 60.0
# A longer Retry-After is returned to the caller instead of waited out. The error
# keeps ``retryable`` and exposes ``retry_after`` so the caller decides when to retry.
MAX_RETRY_AFTER = 10.0
USER_AGENT = "sooner-python/0.2.0"
_QUOTA_ERRORS = frozenset({"daily_quota_exceeded", "monthly_quota_exceeded"})
_TRANSPORT_RETRYABLE = frozenset({"timeout", "network_error"})


def _transient(status: int, name: str) -> bool:
    if status == 429:
        return name not in _QUOTA_ERRORS
    if status == 409:
        return name == "concurrent_idempotent_requests"
    return status == 408 or status >= 500


def parse_retry_after(value: str | None, now: float | None = None) -> float | None:
    """Retry-After in seconds, from delta seconds or an HTTP date."""
    if not value:
        return None
    value = value.strip()
    if re.fullmatch(r"\d+(\.\d+)?", value):
        return float(value)
    try:
        parsed = email.utils.parsedate_to_datetime(value)
    except (TypeError, ValueError, IndexError):
        return None
    if parsed is None:
        return None
    return max(0.0, parsed.timestamp() - (time.time() if now is None else now))


class SoonerApiError(Exception):
    """The one error type the SDK raises, for API, transport and webhook failures.

    ``name`` (also ``code``) is the API's Resend-compatible error name, or a
    transport code such as ``network_error``. ``status_code`` (also ``status``)
    is 0 when no response was received. ``retryable`` is true when sending the
    same request again, with the same idempotency key, may succeed.

    A transport failure can occur after the API accepted a write.
    ``idempotency_key`` is the key the call sent (yours, or the one the SDK
    generated), or ``None`` when none was sent. Retry an uncertain send or batch
    with that key and the same payload.
    """

    def __init__(self, status: int, code: str, message: str, retry_after: str | None = None,
                 *, request_id: str | None = None, retryable: bool | None = None,
                 idempotency_key: str | None = None):
        super().__init__(message)
        self.idempotency_key = idempotency_key
        self.status = status
        self.code = code
        self.message = message
        self.retry_after = retry_after
        self.request_id = request_id
        if retryable is None:
            retryable = code in _TRANSPORT_RETRYABLE if status == 0 else _transient(status, code)
        self.retryable = retryable

    @property
    def name(self) -> str:
        return self.code

    @property
    def status_code(self) -> int:
        return self.status

    def to_dict(self) -> dict[str, Any]:
        """Resend's error object shape."""
        return {"name": self.code, "message": self.message, "statusCode": self.status}


SoonerError = SoonerApiError


def _uncertain_hint(idempotency_key: str | None) -> str:
    if idempotency_key is not None:
        return ("A write may have been accepted. Retry with the same payload and the error's idempotency_key.")
    return "A write may have been accepted. No idempotency key was sent, so check the outcome before retrying."


class _NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def _identifier(value: str) -> str:
    if not isinstance(value, str) or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_-]{0,127}", value):
        raise ValueError("Use a valid email identifier without paths or dot segments")
    return value


def _origin(value: str) -> str:
    if (not isinstance(value, str) or any(ord(char) < 33 for char in value)
            or any(char in value for char in "\\?#")):
        raise ValueError("base_url must be an HTTPS origin or a local loopback HTTP origin")
    parsed = urlsplit(value)
    try:
        local = parsed.hostname == "localhost" or ipaddress.ip_address(parsed.hostname or "").is_loopback
    except ValueError:
        local = False
    if (not parsed.hostname or parsed.username is not None or parsed.password is not None
            or parsed.query or parsed.fragment or parsed.path not in ("", "/")
            or (parsed.scheme != "https" and not (parsed.scheme == "http" and local))):
        raise ValueError("base_url must be an HTTPS origin or a local loopback HTTP origin")
    parsed.port  # Validate malformed or out-of-range ports before any I/O.
    return value.rstrip("/")


class Emails:
    def __init__(self, client: "Sooner"):
        self._client = client

    def send(self, payload: SendEmail, *, idempotency_key: str | None = None) -> EmailId:
        """Send one email. With retries on and no key, a key is generated so retries cannot duplicate it."""
        key = self._client._send_key(idempotency_key)
        return cast(EmailId, self._client._request("POST", "/emails", payload, key))

    def send_batch(self, payload: list[SendEmail], *, idempotency_key: str | None = None) -> BatchResult:
        key = self._client._send_key(idempotency_key)
        return cast(BatchResult, self._client._request("POST", "/emails/batch", payload, key))

    def list(self, *, limit: int = 20, after: str | None = None) -> EmailPage:
        if isinstance(limit, bool) or not isinstance(limit, int) or not 1 <= limit <= 100:
            raise ValueError("limit must be an integer between 1 and 100")
        params: dict[str, str | int] = {"limit": limit}
        if after is not None:
            params["after"] = _identifier(after)
        return cast(EmailPage, self._client._request("GET", "/emails?" + urlencode(params)))

    def get(self, email_id: str) -> Email:
        return cast(Email, self._client._request("GET", "/emails/" + _identifier(email_id)))

    def reschedule(self, email_id: str, scheduled_at: str) -> EmailId:
        return cast(EmailId, self._client._request("PATCH", "/emails/" + _identifier(email_id), {"scheduled_at": scheduled_at}))

    def cancel(self, email_id: str) -> EmailId:
        return cast(EmailId, self._client._request("POST", "/emails/" + _identifier(email_id) + "/cancel"))


def _seconds(value: float, name: str) -> float:
    if isinstance(value, bool) or not isinstance(value, (int, float)) or not math.isfinite(value) or value < 0:
        raise ValueError(f"{name} must be a finite non-negative number of seconds")
    return float(value)


class Sooner:
    """Client for the Sooner email API.

    ``timeout`` applies to each attempt and ``total_timeout`` (default 60 seconds)
    to the whole call across retries: no retry starts once it would end past it,
    and retried attempts are cut short to fit it. Network errors, 429 and 5xx
    responses are retried up to ``max_retries`` times with exponential backoff and
    full jitter, honoring ``Retry-After`` up to 10 seconds. A longer
    ``Retry-After`` raises at once with ``retryable`` and ``retry_after`` set. Sends and batches are retried only with an
    idempotency key (generated when you don't pass one); cancel and reschedule
    are retried only when the API refused them before doing any work (429).
    """

    def __init__(self, api_key: str, *, base_url: str = "https://api.sooner.dev", timeout: float = 30,
                 max_retries: int = DEFAULT_MAX_RETRIES, initial_retry_delay: float = DEFAULT_INITIAL_RETRY_DELAY,
                 max_retry_delay: float = DEFAULT_MAX_RETRY_DELAY, total_timeout: float = DEFAULT_TOTAL_TIMEOUT):
        if not isinstance(api_key, str) or not re.fullmatch(r"sn_[A-Za-z0-9_-]{16,200}", api_key):
            raise ValueError("A Sooner API key starting with sn_ is required")
        if isinstance(timeout, bool) or not isinstance(timeout, (int, float)) or not math.isfinite(timeout) or timeout <= 0:
            raise ValueError("timeout must be a finite positive number of seconds")
        if (isinstance(total_timeout, bool) or not isinstance(total_timeout, (int, float))
                or not math.isfinite(total_timeout) or total_timeout <= 0):
            raise ValueError("total_timeout must be a finite positive number of seconds")
        if isinstance(max_retries, bool) or not isinstance(max_retries, int) or not 0 <= max_retries <= 10:
            raise ValueError("max_retries must be an integer between 0 and 10")
        self._base_url = _origin(base_url)
        self._api_key = api_key
        self._timeout = timeout
        self._total_timeout = float(total_timeout)
        self._clock = time.monotonic
        self._max_retries = max_retries
        self._initial_retry_delay = _seconds(initial_retry_delay, "initial_retry_delay")
        self._max_retry_delay = _seconds(max_retry_delay, "max_retry_delay")
        self._sleep = time.sleep
        self._opener = build_opener(_NoRedirect())
        self.emails = Emails(self)
        self.webhooks = Webhooks()

    def __repr__(self) -> str:
        return f"Sooner(base_url={self._base_url!r})"

    def _send_key(self, idempotency_key: str | None) -> str | None:
        if idempotency_key is None and self._max_retries > 0:
            return "sooner-sdk-" + str(uuid.uuid4())
        return idempotency_key

    def _request(self, method: str, path: str, body: Any = None, idempotency_key: str | None = None) -> dict[str, Any]:
        if idempotency_key is not None:
            if (not isinstance(idempotency_key, str) or not re.fullmatch(r"[\x20-\x7e]{1,256}", idempotency_key)
                    or not idempotency_key.strip()):
                raise ValueError("idempotency_key must contain 1 to 256 printable ASCII characters and cannot be blank")
        # Snapshot once. A mutable payload may change while a request is in flight.
        data = json.dumps(body, allow_nan=False).encode("utf-8") if body is not None else None
        # Without a key, a POST or PATCH that may have reached the API is never repeated.
        replay_safe = method == "GET" or idempotency_key is not None
        deadline = self._clock() + self._total_timeout
        timeout = min(self._timeout, self._total_timeout)
        attempt = 0
        while True:
            try:
                return self._attempt(method, path, data, idempotency_key, timeout)
            except SoonerApiError as error:
                if attempt >= self._max_retries or not error.retryable:
                    raise
                refused_before_work = error.status in (409, 429)
                if not replay_safe and not refused_before_work:
                    raise
                wait = parse_retry_after(error.retry_after) if error.status else None
                if wait is not None and wait > MAX_RETRY_AFTER:
                    raise
                if wait is None:
                    ceiling = min(self._max_retry_delay, self._initial_retry_delay * 2 ** attempt)
                    wait = random.uniform(0, ceiling)
                # Leave room for the retry itself; otherwise hand the last error back now.
                if self._clock() + wait >= deadline:
                    raise
                self._sleep(wait)
                timeout = min(self._timeout, deadline - self._clock())
                if timeout <= 0:
                    raise  # Scheduler delays can exhaust the budget during backoff.
                attempt += 1

    def _attempt(self, method: str, path: str, data: bytes | None, idempotency_key: str | None,
                 timeout: float) -> dict[str, Any]:
        headers = {"Authorization": "Bearer " + self._api_key, "Accept": "application/json", "User-Agent": USER_AGENT}
        if idempotency_key is not None:
            headers["Idempotency-Key"] = idempotency_key
        if data is not None:
            headers["Content-Type"] = "application/json"
        request = Request(self._base_url + path, data=data, headers=headers, method=method)
        try:
            try:
                response = self._opener.open(request, timeout=timeout)
            except HTTPError as error:
                response = error
            with response:
                status = response.status
                retry_after = response.headers.get("Retry-After")
                request_id = response.headers.get("X-Request-Id") or response.headers.get("Request-Id")
                if retry_after:
                    retry_after = retry_after.replace(self._api_key, "[redacted]")
                if request_id:
                    request_id = request_id.replace(self._api_key, "[redacted]")
                raw = response.read(MAX_RESPONSE_BYTES + 1)
            if len(raw) > MAX_RESPONSE_BYTES:
                raise SoonerApiError(status, "response_too_large", "Sooner returned an oversized response", retry_after,
                                     request_id=request_id, retryable=not 200 <= status < 300 and _transient(status, ""),
                                     idempotency_key=idempotency_key)
            try:
                result = json.loads(raw)
            except (ValueError, RecursionError):
                result = None
            if not 200 <= status < 300:
                code = result.get("name") if isinstance(result, dict) else None
                message = result.get("message") if isinstance(result, dict) else None
                code = code if isinstance(code, str) else "http_error"
                message = message if isinstance(message, str) else "Sooner returned an unsuccessful HTTP response"
                redact = lambda value: value.replace(self._api_key, "[redacted]")
                raise SoonerApiError(status, redact(code), redact(message), retry_after,
                                     request_id=request_id, retryable=_transient(status, code),
                                     idempotency_key=idempotency_key)
            if not isinstance(result, dict):
                raise SoonerApiError(status, "invalid_response", "Sooner returned an invalid JSON object",
                                     request_id=request_id, retryable=False, idempotency_key=idempotency_key)
            return result
        except (TimeoutError, socket.timeout):
            raise SoonerApiError(0, "timeout", "Sooner request timed out. " + _uncertain_hint(idempotency_key),
                                 idempotency_key=idempotency_key) from None
        except URLError as error:
            timed_out = isinstance(error.reason, TimeoutError)
            raise SoonerApiError(0, "timeout" if timed_out else "network_error",
                                 "Sooner request could not complete. " + _uncertain_hint(idempotency_key),
                                 idempotency_key=idempotency_key) from None
        except (OSError, HTTPException):
            raise SoonerApiError(0, "network_error", "Sooner request could not complete. " + _uncertain_hint(idempotency_key),
                                 idempotency_key=idempotency_key) from None
