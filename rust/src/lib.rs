//! Typed asynchronous client for Sooner's email API.
//!
//! Network errors, 429 and 5xx responses are retried with exponential backoff
//! and full jitter, honoring `Retry-After` up to 10 seconds; a longer one is
//! returned at once, still retryable. One call spends at most the total timeout
//! (default 60 seconds) across retries. Sends and batches are retried only
//! with an idempotency key, which is generated when you pass `None`. Cancel and
//! reschedule are retried only when the API refused them before doing any work
//! (429 or 409). Use [`webhooks::verify`] to check signed webhook requests.

use reqwest::{header, Method, Url};
use serde::{de::DeserializeOwned, Deserialize, Serialize};
use std::{
    collections::HashMap,
    fmt,
    time::{Duration, Instant},
};

pub mod webhooks;
pub use webhooks::{
    ContactEventData, DomainEventData, EmailEventData, ReceivedAttachment, ReceivedEmailData,
    WebhookEvent, Webhooks,
};

pub const DEFAULT_BASE_URL: &str = "https://api.sooner.dev";
/// SDK version, sent in the User-Agent header.
pub const VERSION: &str = "0.2.0";
const MAX_RESPONSE_BYTES: usize = 2 * 1024 * 1024;
/// Retries after the first attempt.
pub const DEFAULT_MAX_RETRIES: u32 = 2;
const DEFAULT_INITIAL_RETRY_DELAY: Duration = Duration::from_millis(500);
const DEFAULT_MAX_RETRY_DELAY: Duration = Duration::from_secs(8);
/// Default budget for one call across retries.
pub const DEFAULT_TOTAL_TIMEOUT: Duration = Duration::from_secs(60);
/// A longer Retry-After is returned to the caller instead of waited out. The
/// error stays `retryable` and keeps `retry_after`.
pub const MAX_RETRY_AFTER: Duration = Duration::from_secs(10);

/// The one error type of the SDK.
#[derive(Debug)]
pub struct SoonerError {
    /// HTTP status, or None when no response was received.
    pub status: Option<u16>,
    /// API error name (Resend-compatible) or a transport/configuration error code.
    pub code: String,
    pub message: String,
    /// Raw Retry-After value, which can be seconds or an HTTP date.
    pub retry_after: Option<String>,
    /// Request ID from the response headers, when the API sent one.
    pub request_id: Option<String>,
    /// True when sending the same request again, with the same idempotency key, may succeed.
    pub retryable: bool,
    /// The idempotency key the call sent (yours, or the one the SDK generated),
    /// or None when none was sent. Retry an uncertain send with it and the same payload.
    pub idempotency_key: Option<String>,
}
impl SoonerError {
    /// The API's Resend-compatible error name; same as `code`.
    pub fn name(&self) -> &str {
        &self.code
    }
    /// HTTP status, or None when no response was received.
    pub fn status_code(&self) -> Option<u16> {
        self.status
    }
}
impl fmt::Display for SoonerError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}: {}", self.code, self.message)
    }
}
impl std::error::Error for SoonerError {}
fn local_error(code: &str, message: &str) -> SoonerError {
    SoonerError {
        status: None,
        code: code.into(),
        message: message.into(),
        retry_after: None,
        request_id: None,
        retryable: false,
        idempotency_key: None,
    }
}
fn transport_error(error: reqwest::Error, idempotency_key: Option<&str>) -> SoonerError {
    let guidance = if idempotency_key.is_some() {
        "A write may have been accepted. Retry with the same payload and the error's idempotency_key."
    } else {
        "A write may have been accepted. No idempotency key was sent, so check the outcome before retrying."
    };
    let mut error = if error.is_timeout() {
        local_error("request_timeout", &format!("Request timed out. {guidance}"))
    } else {
        local_error("network_error", &format!("Request failed. {guidance}"))
    };
    error.retryable = true;
    error
}
fn transient_status(status: u16, name: &str) -> bool {
    match status {
        429 => name != "daily_quota_exceeded" && name != "monthly_quota_exceeded",
        409 => name == "concurrent_idempotent_requests",
        408 => true,
        status => status >= 500,
    }
}

/// Parse a Retry-After header given in delta seconds. HTTP dates are not
/// parsed and fall back to exponential backoff.
pub fn parse_retry_after(value: &str) -> Option<Duration> {
    let value = value.trim();
    let mut parts = value.splitn(2, '.');
    let whole = parts.next()?;
    let fraction = parts.next();
    if whole.is_empty()
        || !whole.bytes().all(|b| b.is_ascii_digit())
        || fraction.is_some_and(|f| f.is_empty() || !f.bytes().all(|b| b.is_ascii_digit()))
    {
        return None;
    }
    value
        .parse::<f64>()
        .ok()
        .filter(|seconds| *seconds < 1e9)
        .map(Duration::from_secs_f64)
}

fn random_u64() -> u64 {
    use ring::rand::SecureRandom;
    let mut bytes = [0u8; 8];
    if ring::rand::SystemRandom::new().fill(&mut bytes).is_err() {
        return 0;
    }
    u64::from_le_bytes(bytes)
}

fn generated_idempotency_key() -> Option<String> {
    use ring::rand::SecureRandom;
    let mut bytes = [0u8; 16];
    ring::rand::SystemRandom::new().fill(&mut bytes).ok()?;
    Some(format!(
        "sooner-sdk-{}",
        bytes.iter().map(|b| format!("{b:02x}")).collect::<String>()
    ))
}

#[derive(Clone)]
pub struct Sooner {
    client: reqwest::Client,
    base_url: Url,
    timeout: Duration,
    total_timeout: Duration,
    max_retries: u32,
    initial_retry_delay: Duration,
    max_retry_delay: Duration,
}
impl Sooner {
    pub fn new(api_key: impl AsRef<str>) -> Result<Self, SoonerError> {
        Self::with_options(api_key, DEFAULT_BASE_URL, Duration::from_secs(30))
    }
    /// HTTPS origins, or HTTP loopback origins for local development, are accepted.
    pub fn with_options(
        api_key: impl AsRef<str>,
        base_url: &str,
        timeout: Duration,
    ) -> Result<Self, SoonerError> {
        let key = api_key.as_ref();
        if !key.starts_with("sn_")
            || !(4..=203).contains(&key.len())
            || !key
                .bytes()
                .all(|byte| byte.is_ascii_alphanumeric() || byte == b'_' || byte == b'-')
        {
            return Err(local_error("invalid_api_key", "Provide a Sooner API key."));
        }
        if base_url.trim() != base_url {
            return Err(local_error(
                "invalid_base_url",
                "Use an origin without surrounding whitespace.",
            ));
        }
        let mut base = Url::parse(base_url)
            .map_err(|_| local_error("invalid_base_url", "Provide an HTTPS API origin."))?;
        let host = base.host_str().unwrap_or("").trim_matches(['[', ']']);
        let loopback = host == "localhost"
            || host
                .parse::<std::net::IpAddr>()
                .is_ok_and(|address| address.is_loopback());
        if base.host().is_none()
            || !base.username().is_empty()
            || base.password().is_some()
            || base.query().is_some()
            || base.fragment().is_some()
            || base.path() != "/"
            || !(base.scheme() == "https" || (base.scheme() == "http" && loopback))
        {
            return Err(local_error("invalid_base_url", "Use an HTTPS origin without credentials, path, query, or fragment. HTTP loopback is supported locally."));
        }
        if timeout.is_zero() {
            return Err(local_error(
                "invalid_timeout",
                "Timeout must be greater than zero.",
            ));
        }
        base.set_path("/");
        let mut authorization = header::HeaderValue::from_str(&format!("Bearer {key}"))
            .map_err(|_| local_error("invalid_api_key", "Provide a valid Sooner API key."))?;
        authorization.set_sensitive(true);
        let mut headers = header::HeaderMap::new();
        headers.insert(header::AUTHORIZATION, authorization);
        headers.insert(
            header::ACCEPT,
            header::HeaderValue::from_static("application/json"),
        );
        let client = reqwest::Client::builder()
            .default_headers(headers)
            .user_agent(format!("sooner-rust/{VERSION}"))
            .timeout(timeout)
            .redirect(reqwest::redirect::Policy::none())
            .retry(reqwest::retry::never())
            .build()
            .map_err(|error| transport_error(error, None))?;
        Ok(Self {
            client,
            base_url: base,
            timeout,
            total_timeout: DEFAULT_TOTAL_TIMEOUT,
            max_retries: DEFAULT_MAX_RETRIES,
            initial_retry_delay: DEFAULT_INITIAL_RETRY_DELAY,
            max_retry_delay: DEFAULT_MAX_RETRY_DELAY,
        })
    }
    /// Retries after the first attempt (default 2). `0` disables retries.
    pub fn with_max_retries(mut self, max_retries: u32) -> Self {
        self.max_retries = max_retries.min(10);
        self
    }
    /// Budget for one call across retries (default 60 seconds). No retry starts
    /// once it would end past this budget, and retried attempts are cut short to
    /// fit it. The first attempt always gets the full per-attempt timeout. A zero
    /// value keeps the default.
    pub fn with_total_timeout(mut self, total_timeout: Duration) -> Self {
        if !total_timeout.is_zero() {
            self.total_timeout = total_timeout;
        }
        self
    }
    /// Backoff bounds: the first ceiling (default 500ms) doubles up to `max` (default 8s), with full jitter.
    pub fn with_retry_delays(mut self, initial: Duration, max: Duration) -> Self {
        self.initial_retry_delay = initial;
        self.max_retry_delay = max;
        self
    }
    pub fn emails(&self) -> Emails<'_> {
        Emails { client: self }
    }
    /// Webhook signature verification. Needs no network access.
    pub fn webhooks(&self) -> Webhooks {
        Webhooks
    }

    fn send_key(&self, key: Option<&str>) -> Option<String> {
        match key {
            Some(key) => Some(key.to_owned()),
            None if self.max_retries > 0 => generated_idempotency_key(),
            None => None,
        }
    }

    fn backoff(&self, retry: u32) -> Duration {
        let ceiling = self
            .initial_retry_delay
            .saturating_mul(2u32.saturating_pow(retry))
            .min(self.max_retry_delay);
        let nanos = ceiling.as_nanos().min(u64::MAX as u128) as u64;
        if nanos == 0 {
            return Duration::ZERO;
        }
        Duration::from_nanos(random_u64() % nanos)
    }

    async fn request<T: DeserializeOwned>(
        &self,
        method: Method,
        path: &str,
        body: Option<serde_json::Value>,
        idempotency_key: Option<&str>,
    ) -> Result<T, SoonerError> {
        // Without a key, a POST or PATCH that may have reached the API is never repeated.
        let replay_safe = method == Method::GET || idempotency_key.is_some();
        let url = self
            .base_url
            .join(path)
            .map_err(|_| local_error("invalid_path", "Invalid API path."))?;
        let mut request = self.client.request(method, url);
        if let Some(key) = idempotency_key {
            if key.is_empty()
                || key.len() > 256
                || !key.is_ascii()
                || key.bytes().any(|byte| byte < 32 || byte == 127)
            {
                return Err(local_error(
                    "invalid_idempotency_key",
                    "Use a printable ASCII idempotency key of 1 to 256 characters.",
                ));
            }
            request = request.header("idempotency-key", key);
        }
        if let Some(body) = body {
            request = request.json(&body);
        }
        // Buffered JSON bodies are shared by reference across attempts. Keep the
        // canonical JSON ordering, including maps, for idempotency replays.
        let started = Instant::now();
        let mut attempt = 0;
        loop {
            let timeout = if attempt == 0 {
                self.timeout
            } else {
                self.timeout
                    .min(self.total_timeout.saturating_sub(started.elapsed()))
            };
            let next = request
                .try_clone()
                .ok_or_else(|| local_error("invalid_payload", "Request body is not replayable."))?;
            let mut error = match self.attempt(next.timeout(timeout), idempotency_key).await {
                Ok(value) => return Ok(value),
                Err(error) => error,
            };
            error.idempotency_key = idempotency_key.map(str::to_owned);
            if attempt >= self.max_retries || !error.retryable {
                return Err(error);
            }
            let refused = matches!(error.status, Some(409 | 429));
            if !replay_safe && !refused {
                return Err(error);
            }
            let retry_after = error.retry_after.as_deref().and_then(parse_retry_after);
            if retry_after.is_some_and(|delay| delay > MAX_RETRY_AFTER) {
                return Err(error);
            }
            let delay = retry_after.unwrap_or_else(|| self.backoff(attempt));
            // Leave room for the retry itself; otherwise hand the last error back now.
            if delay >= self.total_timeout.saturating_sub(started.elapsed()) {
                return Err(error);
            }
            tokio::time::sleep(delay).await;
            if started.elapsed() >= self.total_timeout {
                return Err(error);
            }
            attempt += 1;
        }
    }

    async fn attempt<T: DeserializeOwned>(
        &self,
        request: reqwest::RequestBuilder,
        idempotency_key: Option<&str>,
    ) -> Result<T, SoonerError> {
        let mut response = request
            .send()
            .await
            .map_err(|error| transport_error(error, idempotency_key))?;
        let status = response.status();
        let header_value = |name: &str| {
            response
                .headers()
                .get(name)
                .and_then(|v| v.to_str().ok())
                .map(str::to_owned)
        };
        let retry_after = header_value("retry-after");
        let request_id = header_value("x-request-id").or_else(|| header_value("request-id"));
        let failure = |code: &str, message: &str, retryable: bool| SoonerError {
            status: Some(status.as_u16()),
            code: code.into(),
            message: message.into(),
            retry_after: retry_after.clone(),
            request_id: request_id.clone(),
            retryable,
            idempotency_key: idempotency_key.map(str::to_owned),
        };
        let too_large_retryable = !status.is_success() && transient_status(status.as_u16(), "");
        if status.is_redirection() {
            return Err(failure(
                "unexpected_redirect",
                "The API returned a redirect. The request was not forwarded.",
                false,
            ));
        }
        if response
            .content_length()
            .is_some_and(|length| length > MAX_RESPONSE_BYTES as u64)
        {
            return Err(failure(
                "response_too_large",
                "The API response exceeded the SDK response limit.",
                too_large_retryable,
            ));
        }
        // A peer can overstate Content-Length. Bound eager allocation separately.
        let mut bytes =
            Vec::with_capacity(response.content_length().unwrap_or(0).min(64 * 1024) as usize);
        while let Some(chunk) = response.chunk().await.map_err(|cause| {
            let mut error = transport_error(cause, idempotency_key);
            error.status = Some(status.as_u16());
            error.retry_after = retry_after.clone();
            error.request_id = request_id.clone();
            error
        })? {
            if bytes.len().saturating_add(chunk.len()) > MAX_RESPONSE_BYTES {
                return Err(failure(
                    "response_too_large",
                    "The API response exceeded the SDK response limit.",
                    too_large_retryable,
                ));
            }
            bytes.extend_from_slice(&chunk);
        }
        if !status.is_success() {
            let data = serde_json::from_slice::<serde_json::Value>(&bytes).unwrap_or_default();
            let name = data
                .get("name")
                .and_then(|v| v.as_str())
                .unwrap_or("api_error");
            let message = data
                .get("message")
                .and_then(|v| v.as_str())
                .unwrap_or("Sooner rejected the request.");
            return Err(failure(
                name,
                message,
                transient_status(status.as_u16(), name),
            ));
        }
        serde_json::from_slice(&bytes).map_err(|_| {
            failure(
                "invalid_response",
                "Sooner returned an invalid JSON response.",
                false,
            )
        })
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(untagged)]
pub enum Addresses {
    One(String),
    Many(Vec<String>),
}
impl From<&str> for Addresses {
    fn from(value: &str) -> Self {
        Self::One(value.into())
    }
}
impl From<String> for Addresses {
    fn from(value: String) -> Self {
        Self::One(value)
    }
}
impl From<Vec<String>> for Addresses {
    fn from(value: Vec<String>) -> Self {
        Self::Many(value)
    }
}
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Tag {
    pub name: String,
    pub value: String,
}
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Template {
    pub id: String,
    #[serde(default, skip_serializing_if = "HashMap::is_empty")]
    pub variables: HashMap<String, TemplateValue>,
}
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(untagged)]
pub enum TemplateValue {
    Text(String),
    Number(serde_json::Number),
}
#[derive(Debug, Clone, Serialize, Deserialize, Default)]
pub struct Attachment {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub filename: Option<String>,
    /// Base64 encoded file contents.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub content: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub path: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub content_type: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub content_id: Option<String>,
}
#[derive(Debug, Clone, Serialize, Default)]
pub struct SendEmail {
    pub to: Option<Addresses>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub from: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub subject: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub html: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub text: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub cc: Option<Addresses>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub bcc: Option<Addresses>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reply_to: Option<Addresses>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub scheduled_at: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub topic_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub template: Option<Template>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub headers: Option<HashMap<String, String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub tags: Option<Vec<Tag>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub attachments: Option<Vec<Attachment>>,
}
#[derive(Debug, Deserialize)]
pub struct EmailId {
    pub id: String,
}
#[derive(Debug, Deserialize)]
pub struct BatchResult {
    pub data: Vec<EmailId>,
}
#[derive(Debug, Deserialize)]
pub struct Email {
    pub id: String,
    pub object: String,
    pub from: String,
    pub to: Vec<String>,
    pub cc: Option<Vec<String>>,
    pub bcc: Option<Vec<String>>,
    pub reply_to: Option<Vec<String>>,
    pub subject: String,
    pub html: Option<String>,
    pub text: Option<String>,
    pub created_at: String,
    pub scheduled_at: Option<String>,
    pub status: String,
    pub last_event: String,
    #[serde(default)]
    pub tags: Vec<Tag>,
    pub error: Option<String>,
}
#[derive(Debug, Deserialize)]
pub struct EmailList {
    pub object: String,
    pub data: Vec<Email>,
    pub has_more: bool,
}
#[derive(Debug, Default)]
pub struct ListOptions {
    pub limit: Option<u8>,
    pub after: Option<String>,
}

pub struct Emails<'a> {
    client: &'a Sooner,
}
fn email_path(id: &str) -> Result<String, SoonerError> {
    if id.is_empty()
        || id.len() > 128
        || !id
            .bytes()
            .all(|c| c.is_ascii_alphanumeric() || c == b'_' || c == b'-')
    {
        return Err(local_error(
            "invalid_identifier",
            "Use an email ID without paths or dot segments.",
        ));
    }
    Ok(format!("emails/{id}"))
}
fn payload<T: Serialize>(data: &T) -> Result<serde_json::Value, SoonerError> {
    serde_json::to_value(data)
        .map_err(|_| local_error("invalid_payload", "Could not serialize request payload."))
}
impl Emails<'_> {
    /// Send one email. With retries on and no key, a key is generated so retries cannot duplicate it.
    pub async fn send(
        &self,
        email: &SendEmail,
        idempotency_key: Option<&str>,
    ) -> Result<EmailId, SoonerError> {
        let key = self.client.send_key(idempotency_key);
        self.client
            .request(
                Method::POST,
                "emails",
                Some(payload(email)?),
                key.as_deref(),
            )
            .await
    }
    pub async fn send_batch(
        &self,
        emails: &[SendEmail],
        idempotency_key: Option<&str>,
    ) -> Result<BatchResult, SoonerError> {
        let key = self.client.send_key(idempotency_key);
        self.client
            .request(
                Method::POST,
                "emails/batch",
                Some(payload(&emails)?),
                key.as_deref(),
            )
            .await
    }
    pub async fn get(&self, id: &str) -> Result<Email, SoonerError> {
        self.client
            .request(Method::GET, &email_path(id)?, None, None)
            .await
    }
    pub async fn list(&self, options: &ListOptions) -> Result<EmailList, SoonerError> {
        if options
            .limit
            .is_some_and(|limit| !(1..=100).contains(&limit))
        {
            return Err(local_error(
                "invalid_limit",
                "Use a list limit between 1 and 100.",
            ));
        }
        let mut url = self.client.base_url.join("emails").expect("fixed API path");
        if let Some(limit) = options.limit {
            url.query_pairs_mut()
                .append_pair("limit", &limit.to_string());
        }
        if let Some(after) = &options.after {
            url.query_pairs_mut().append_pair("after", after);
        }
        let path = format!(
            "emails{}",
            url.query()
                .map(|query| format!("?{query}"))
                .unwrap_or_default()
        );
        self.client.request(Method::GET, &path, None, None).await
    }
    pub async fn reschedule(&self, id: &str, scheduled_at: &str) -> Result<EmailId, SoonerError> {
        self.client
            .request(
                Method::PATCH,
                &email_path(id)?,
                Some(serde_json::json!({"scheduled_at": scheduled_at})),
                None,
            )
            .await
    }
    pub async fn cancel(&self, id: &str) -> Result<EmailId, SoonerError> {
        self.client
            .request(
                Method::POST,
                &format!("{}/cancel", email_path(id)?),
                None,
                None,
            )
            .await
    }
}
