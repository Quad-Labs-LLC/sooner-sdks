//! Verify Sooner webhooks: Svix-compatible headers, HMAC-SHA256 and `whsec_` secrets.

use crate::{local_error, SoonerError};
use base64::{engine::general_purpose::STANDARD, Engine};
use serde::Deserialize;
use std::{
    collections::HashMap,
    time::{Duration, SystemTime, UNIX_EPOCH},
};

/// Default allowed clock difference between Sooner and your server.
pub const TOLERANCE: Duration = Duration::from_secs(5 * 60);

/// Header sources accepted by [`verify`]: `http::HeaderMap` (as used by reqwest,
/// axum and hyper), `HashMap<String, String>` and `[(&str, &str)]` pairs.
/// Lookups are case-insensitive.
pub trait WebhookHeaders {
    fn header(&self, name: &str) -> Option<&str>;
}
impl WebhookHeaders for reqwest::header::HeaderMap {
    fn header(&self, name: &str) -> Option<&str> {
        self.get(name).and_then(|value| value.to_str().ok())
    }
}
impl WebhookHeaders for HashMap<String, String> {
    fn header(&self, name: &str) -> Option<&str> {
        self.iter()
            .find(|(key, _)| key.eq_ignore_ascii_case(name))
            .map(|(_, value)| value.as_str())
    }
}
impl WebhookHeaders for [(&str, &str)] {
    fn header(&self, name: &str) -> Option<&str> {
        self.iter()
            .find(|(key, _)| key.eq_ignore_ascii_case(name))
            .map(|(_, value)| *value)
    }
}
impl<const N: usize> WebhookHeaders for [(&str, &str); N] {
    fn header(&self, name: &str) -> Option<&str> {
        self.as_slice().header(name)
    }
}

/// Fields every `email.*` event carries for a sent email. The detail field that
/// matches the event type is set, for example `bounce` on `email.bounced`.
#[derive(Debug, Clone, Deserialize)]
pub struct EmailEventData {
    pub email_id: String,
    pub from: String,
    pub to: Vec<String>,
    pub subject: String,
    pub created_at: String,
    #[serde(default)]
    pub tags: HashMap<String, String>,
    pub broadcast_id: Option<String>,
    pub template_id: Option<String>,
    #[serde(default)]
    pub test: bool,
    pub bounce: Option<Bounce>,
    pub complaint: Option<Complaint>,
    pub open: Option<Engagement>,
    pub click: Option<Click>,
    pub delay: Option<Delay>,
    pub failed: Option<Failure>,
    pub reason: Option<String>,
    pub suppressed: Option<Suppressed>,
}
#[derive(Debug, Clone, Deserialize)]
pub struct Bounce {
    #[serde(rename = "type")]
    pub kind: String,
    #[serde(rename = "subType")]
    pub sub_type: String,
    pub message: Option<String>,
}
#[derive(Debug, Clone, Deserialize)]
pub struct Complaint {
    #[serde(rename = "type")]
    pub kind: Option<String>,
}
#[derive(Debug, Clone, Deserialize)]
pub struct Engagement {
    #[serde(rename = "ipAddress")]
    pub ip_address: Option<String>,
    #[serde(rename = "userAgent")]
    pub user_agent: Option<String>,
}
#[derive(Debug, Clone, Deserialize)]
pub struct Click {
    pub link: String,
    #[serde(rename = "ipAddress")]
    pub ip_address: Option<String>,
    #[serde(rename = "userAgent")]
    pub user_agent: Option<String>,
}
#[derive(Debug, Clone, Deserialize)]
pub struct Delay {
    #[serde(rename = "type")]
    pub kind: Option<String>,
}
#[derive(Debug, Clone, Deserialize)]
pub struct Failure {
    pub reason: Option<String>,
}
#[derive(Debug, Clone, Deserialize)]
pub struct Suppressed {
    pub message: String,
    #[serde(rename = "type")]
    pub kind: String,
}
#[derive(Debug, Clone, Deserialize)]
pub struct ReceivedAttachment {
    pub id: String,
    pub filename: String,
    pub content_type: String,
    pub content_disposition: Option<String>,
    pub content_id: Option<String>,
}
/// Data of `email.received`.
#[derive(Debug, Clone, Deserialize)]
pub struct ReceivedEmailData {
    pub email_id: String,
    pub created_at: String,
    pub from: String,
    pub to: Vec<String>,
    #[serde(default)]
    pub cc: Vec<String>,
    #[serde(default)]
    pub bcc: Vec<String>,
    #[serde(default)]
    pub received_for: Vec<String>,
    pub message_id: Option<String>,
    pub subject: String,
    #[serde(default)]
    pub attachments: Vec<ReceivedAttachment>,
}
/// Data of `contact.*` events.
#[derive(Debug, Clone, Deserialize)]
pub struct ContactEventData {
    pub id: String,
    pub email: String,
    pub first_name: Option<String>,
    pub last_name: Option<String>,
    pub unsubscribed: bool,
    pub created_at: String,
}
/// Data of `domain.*` events.
#[derive(Debug, Clone, Deserialize)]
pub struct DomainEventData {
    pub id: String,
    pub name: String,
    pub status: String,
}

/// A verified webhook event. Match on the variant to get the typed data.
#[derive(Debug, Clone, Deserialize)]
#[serde(tag = "type")]
pub enum WebhookEvent {
    #[serde(rename = "email.sent")]
    EmailSent {
        created_at: String,
        data: EmailEventData,
    },
    #[serde(rename = "email.delivered")]
    EmailDelivered {
        created_at: String,
        data: EmailEventData,
    },
    #[serde(rename = "email.delivery_delayed")]
    EmailDeliveryDelayed {
        created_at: String,
        data: EmailEventData,
    },
    #[serde(rename = "email.bounced")]
    EmailBounced {
        created_at: String,
        data: EmailEventData,
    },
    #[serde(rename = "email.complained")]
    EmailComplained {
        created_at: String,
        data: EmailEventData,
    },
    #[serde(rename = "email.opened")]
    EmailOpened {
        created_at: String,
        data: EmailEventData,
    },
    #[serde(rename = "email.clicked")]
    EmailClicked {
        created_at: String,
        data: EmailEventData,
    },
    #[serde(rename = "email.failed")]
    EmailFailed {
        created_at: String,
        data: EmailEventData,
    },
    #[serde(rename = "email.scheduled")]
    EmailScheduled {
        created_at: String,
        data: EmailEventData,
    },
    #[serde(rename = "email.canceled")]
    EmailCanceled {
        created_at: String,
        data: EmailEventData,
    },
    #[serde(rename = "email.suppressed")]
    EmailSuppressed {
        created_at: String,
        data: EmailEventData,
    },
    #[serde(rename = "email.received")]
    EmailReceived {
        created_at: String,
        data: ReceivedEmailData,
    },
    #[serde(rename = "contact.created")]
    ContactCreated {
        created_at: String,
        data: ContactEventData,
    },
    #[serde(rename = "contact.updated")]
    ContactUpdated {
        created_at: String,
        data: ContactEventData,
    },
    #[serde(rename = "contact.deleted")]
    ContactDeleted {
        created_at: String,
        data: ContactEventData,
    },
    #[serde(rename = "domain.verified")]
    DomainVerified {
        created_at: String,
        data: DomainEventData,
    },
    #[serde(rename = "domain.failed")]
    DomainFailed {
        created_at: String,
        data: DomainEventData,
    },
    /// An event type this SDK version predates.
    #[serde(other)]
    Unknown,
}

/// `client.webhooks()`.
#[derive(Debug, Clone, Copy, Default)]
pub struct Webhooks;
impl Webhooks {
    pub fn verify<H: WebhookHeaders + ?Sized>(
        &self,
        payload: &[u8],
        headers: &H,
        secret: &str,
    ) -> Result<WebhookEvent, SoonerError> {
        verify(payload, headers, secret)
    }
}

fn webhook_error(message: &str) -> SoonerError {
    local_error("webhook_verification_failed", message)
}

/// Verify a webhook request and return its typed event. `payload` must be the
/// raw request body; `secret` is the endpoint's `whsec_` signing secret.
pub fn verify<H: WebhookHeaders + ?Sized>(
    payload: &[u8],
    headers: &H,
    secret: &str,
) -> Result<WebhookEvent, SoonerError> {
    verify_with_options(payload, headers, secret, TOLERANCE, SystemTime::now())
}

/// [`verify`] with a custom tolerance and clock.
pub fn verify_with_options<H: WebhookHeaders + ?Sized>(
    payload: &[u8],
    headers: &H,
    secret: &str,
    tolerance: Duration,
    now: SystemTime,
) -> Result<WebhookEvent, SoonerError> {
    let pick = |names: [&str; 2]| {
        names
            .into_iter()
            .find_map(|name| headers.header(name).filter(|v| !v.is_empty()))
    };
    let (Some(id), Some(timestamp), Some(signatures)) = (
        pick(["svix-id", "webhook-id"]),
        pick(["svix-timestamp", "webhook-timestamp"]),
        pick(["svix-signature", "webhook-signature"]),
    ) else {
        return Err(webhook_error(
            "Missing svix-id, svix-timestamp or svix-signature header.",
        ));
    };
    if timestamp.is_empty()
        || timestamp.len() > 15
        || !timestamp.bytes().all(|b| b.is_ascii_digit())
    {
        return Err(webhook_error("Invalid webhook timestamp."));
    }
    let sent_at: i64 = timestamp
        .parse()
        .map_err(|_| webhook_error("Invalid webhook timestamp."))?;
    let current = now
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_secs() as i64)
        .unwrap_or(0);
    let limit = tolerance.as_secs() as i64;
    if current - sent_at > limit {
        return Err(webhook_error("Webhook timestamp is too old."));
    }
    if sent_at - current > limit {
        return Err(webhook_error("Webhook timestamp is in the future."));
    }
    let key = STANDARD
        .decode(secret.strip_prefix("whsec_").unwrap_or(secret))
        .ok()
        .filter(|key| !key.is_empty())
        .ok_or_else(|| webhook_error("The webhook signing secret is not valid base64."))?;
    let key = ring::hmac::Key::new(ring::hmac::HMAC_SHA256, &key);
    let mut signed = Vec::with_capacity(id.len() + timestamp.len() + 2 + payload.len());
    signed.extend_from_slice(id.as_bytes());
    signed.push(b'.');
    signed.extend_from_slice(timestamp.as_bytes());
    signed.push(b'.');
    signed.extend_from_slice(payload);
    let mut valid = false;
    for entry in signatures.split(' ') {
        let Some(("v1", value)) = entry.split_once(',') else {
            continue;
        };
        if let Ok(candidate) = STANDARD.decode(value) {
            // ring compares tags in constant time.
            if ring::hmac::verify(&key, &signed, &candidate).is_ok() {
                valid = true;
            }
        }
    }
    if !valid {
        return Err(webhook_error("No matching webhook signature."));
    }
    serde_json::from_slice(payload)
        .map_err(|_| webhook_error("Webhook payload is not a Sooner event."))
}
