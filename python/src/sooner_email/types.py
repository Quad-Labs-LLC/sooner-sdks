"""JSON types accepted and returned by the Sooner emails API."""
from typing import Literal, NotRequired, TypedDict


class Tag(TypedDict):
    name: str
    value: str


class Attachment(TypedDict, total=False):
    filename: str
    content: str | list[int]
    path: str
    content_type: str
    content_id: str


class Template(TypedDict):
    id: str
    variables: NotRequired[dict[str, str | int | float]]


SendEmail = TypedDict("SendEmail", {
    "from": NotRequired[str],
    "to": str | list[str],
    "subject": NotRequired[str],
    "html": NotRequired[str],
    "text": NotRequired[str],
    "cc": NotRequired[str | list[str]],
    "bcc": NotRequired[str | list[str]],
    "reply_to": NotRequired[str | list[str]],
    "headers": NotRequired[dict[str, str]],
    "tags": NotRequired[list[Tag]],
    "attachments": NotRequired[list[Attachment]],
    "template": NotRequired[Template],
    "scheduled_at": NotRequired[str],
    "topic_id": NotRequired[str],
})


class EmailId(TypedDict):
    id: str


class BatchResult(TypedDict):
    data: list[EmailId]


Email = TypedDict("Email", {
    "object": str,
    "id": str,
    "from": str,
    "to": list[str],
    "subject": str,
    "status": str,
    "created_at": str,
    "html": str | None,
    "text": str | None,
    "cc": list[str] | None,
    "bcc": list[str] | None,
    "reply_to": list[str] | None,
    "tags": list[Tag],
    "scheduled_at": str | None,
    "last_event": str,
    "error": NotRequired[str],
})

class EmailPage(TypedDict):
    object: str
    data: list[Email]
    has_more: bool


# ── Webhook events ──────────────────────────────────────────────────────────

EmailEventData = TypedDict("EmailEventData", {
    "email_id": str,
    "from": str,
    "to": list[str],
    "subject": str,
    "created_at": str,
    "tags": NotRequired[dict[str, str]],
    "broadcast_id": NotRequired[str],
    "template_id": NotRequired[str],
    "test": NotRequired[bool],
    # Event-specific details, present for the matching event type.
    "bounce": NotRequired[dict[str, str]],
    "complaint": NotRequired[dict[str, str]],
    "open": NotRequired[dict[str, str]],
    "click": NotRequired[dict[str, str]],
    "delay": NotRequired[dict[str, str]],
    "failed": NotRequired[dict[str, str]],
    "reason": NotRequired[str],
    "suppressed": NotRequired[dict[str, str]],
})


class ReceivedAttachment(TypedDict):
    id: str
    filename: str
    content_type: str
    content_disposition: str | None
    content_id: str | None


ReceivedEmailData = TypedDict("ReceivedEmailData", {
    "email_id": str,
    "created_at": str,
    "from": str,
    "to": list[str],
    "cc": list[str],
    "bcc": list[str],
    "received_for": list[str],
    "message_id": str | None,
    "subject": str,
    "attachments": list[ReceivedAttachment],
})


class ContactEventData(TypedDict):
    id: str
    email: str
    first_name: str | None
    last_name: str | None
    unsubscribed: bool
    created_at: str


class DomainEventData(TypedDict):
    id: str
    name: str
    status: str


EmailEventType = Literal[
    "email.sent", "email.delivered", "email.delivery_delayed", "email.bounced", "email.complained",
    "email.opened", "email.clicked", "email.failed", "email.scheduled", "email.canceled", "email.suppressed",
]


class EmailEvent(TypedDict):
    type: EmailEventType
    created_at: str
    data: EmailEventData


class EmailReceivedEvent(TypedDict):
    type: Literal["email.received"]
    created_at: str
    data: ReceivedEmailData


class ContactEvent(TypedDict):
    type: Literal["contact.created", "contact.updated", "contact.deleted"]
    created_at: str
    data: ContactEventData


class DomainEvent(TypedDict):
    type: Literal["domain.verified", "domain.failed"]
    created_at: str
    data: DomainEventData


WebhookEvent = EmailEvent | EmailReceivedEvent | ContactEvent | DomainEvent
"""Narrow on ``event["type"]`` to get the typed ``data``."""
