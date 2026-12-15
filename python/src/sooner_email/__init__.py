"""First-party Python SDK for the Sooner email API."""
from .client import Sooner, SoonerApiError, SoonerError, parse_retry_after
from .types import (
    Attachment, BatchResult, ContactEvent, ContactEventData, DomainEvent, DomainEventData, Email, EmailEvent,
    EmailEventData, EmailId, EmailPage, EmailReceivedEvent, ReceivedEmailData, SendEmail, Tag, Template, WebhookEvent,
)
from . import webhooks
from .webhooks import Webhooks

__version__ = "0.2.0"
__all__ = [
    "Sooner", "SoonerApiError", "SoonerError", "parse_retry_after", "webhooks", "Webhooks",
    "Attachment", "BatchResult", "Email", "EmailId", "EmailPage", "SendEmail", "Tag", "Template",
    "WebhookEvent", "EmailEvent", "EmailEventData", "EmailReceivedEvent", "ReceivedEmailData",
    "ContactEvent", "ContactEventData", "DomainEvent", "DomainEventData",
]
