"""Verify Sooner webhooks (Svix-compatible signatures) with the standard library only."""
import base64
import binascii
import hashlib
import hmac
import json
import re
import time
from collections.abc import Mapping
from typing import Any, cast

from .types import WebhookEvent

WEBHOOK_TOLERANCE_SECONDS = 5 * 60


def _error(message: str) -> Exception:
    from .client import SoonerApiError  # Imported lazily: client imports this module.
    return SoonerApiError(0, "webhook_verification_failed", message, retryable=False)


def _header(headers: Any, lowered: dict[str, Any], names: tuple[str, ...]) -> str | None:
    get = getattr(headers, "get", None)
    for name in names:
        value = lowered.get(name)
        if value is None and callable(get):
            value = get(name)
        if isinstance(value, (list, tuple)):
            value = value[0] if value else None
        if isinstance(value, bytes):
            value = value.decode("latin-1")
        if isinstance(value, str) and value:
            return value
    return None


def verify(payload: str | bytes, headers: Mapping[str, Any] | Any, secret: str, *,
           tolerance: int = WEBHOOK_TOLERANCE_SECONDS, now: float | None = None) -> WebhookEvent:
    """Verify a webhook request and return its typed event.

    ``payload`` must be the raw request body, exactly as received. ``headers`` can be
    any mapping (case-insensitive lookup) holding ``svix-id``, ``svix-timestamp`` and
    ``svix-signature``. ``secret`` is the endpoint's ``whsec_`` signing secret.
    Raises ``SoonerApiError`` with name ``webhook_verification_failed`` on failure.
    """
    if isinstance(payload, str):
        body = payload.encode("utf-8")
    elif isinstance(payload, (bytes, bytearray, memoryview)):
        body = bytes(payload)
    else:
        raise _error("Pass the raw request body as str or bytes. A parsed and re-serialized body cannot be verified.")
    if headers is None:
        raise _error("Missing webhook headers.")
    lowered: dict[str, Any] = {}
    if hasattr(headers, "items"):
        for name, value in headers.items():
            lowered.setdefault(str(name).lower(), value)
    message_id = _header(headers, lowered, ("svix-id", "webhook-id", "id"))
    timestamp = _header(headers, lowered, ("svix-timestamp", "webhook-timestamp", "timestamp"))
    signatures = _header(headers, lowered, ("svix-signature", "webhook-signature", "signature"))
    if not message_id or not timestamp or not signatures:
        raise _error("Missing svix-id, svix-timestamp or svix-signature header.")
    if not re.fullmatch(r"[0-9]{1,15}", timestamp):
        raise _error("Invalid webhook timestamp.")
    current = int(time.time() if now is None else now)
    sent_at = int(timestamp)
    if current - sent_at > tolerance:
        raise _error("Webhook timestamp is too old.")
    if sent_at - current > tolerance:
        raise _error("Webhook timestamp is in the future.")
    if not isinstance(secret, str) or not secret:
        raise _error("A webhook signing secret is required.")
    try:
        key = base64.b64decode(secret.removeprefix("whsec_"), validate=True)
    except (binascii.Error, ValueError):
        raise _error("The webhook signing secret is not valid base64.") from None
    if not key:
        raise _error("The webhook signing secret is not valid base64.")
    # Avoid allocating a second copy of the raw body for the signed message.
    mac = hmac.new(key, f"{message_id}.{timestamp}.".encode("utf-8"), hashlib.sha256)
    mac.update(body)
    expected = mac.digest()
    valid = False
    for entry in signatures.split(" "):
        version, _, value = entry.partition(",")
        if version != "v1" or not value:
            continue
        try:
            candidate = base64.b64decode(value, validate=True)
        except (binascii.Error, ValueError):
            continue
        if hmac.compare_digest(candidate, expected):
            valid = True
    if not valid:
        raise _error("No matching webhook signature.")
    try:
        event = json.loads(body)
    except (ValueError, RecursionError):
        raise _error("Webhook payload is not valid JSON.") from None
    if not isinstance(event, dict) or not isinstance(event.get("type"), str) or not isinstance(event.get("data"), dict):
        raise _error("Webhook payload is not a Sooner event.")
    return cast(WebhookEvent, event)


class Webhooks:
    """``client.webhooks``. Verification needs no network access."""

    def verify(self, payload: str | bytes, headers: Mapping[str, Any] | Any, secret: str, *,
               tolerance: int = WEBHOOK_TOLERANCE_SECONDS, now: float | None = None) -> WebhookEvent:
        return verify(payload, headers, secret, tolerance=tolerance, now=now)
