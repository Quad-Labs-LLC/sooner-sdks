use base64::{engine::general_purpose::STANDARD, Engine};
use sooner_email::webhooks::{verify_with_options, TOLERANCE};
use sooner_email::{Sooner, WebhookEvent};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

const NOW: u64 = 1_763_600_000;
const BODY: &str = r#"{"type":"email.bounced","created_at":"2026-11-20T00:00:00.000Z","data":{"email_id":"e1","from":"a@example.test","to":["b@example.test"],"subject":"Hi","created_at":"2026-11-20T00:00:00.000Z","bounce":{"type":"Permanent","subType":"General"}}}"#;

fn secret(raw: &[u8]) -> String {
    format!("whsec_{}", STANDARD.encode(raw))
}

fn sign(body: &str, timestamp: u64, secret: &str) -> String {
    let key = STANDARD
        .decode(secret.trim_start_matches("whsec_"))
        .unwrap();
    let key = ring::hmac::Key::new(ring::hmac::HMAC_SHA256, &key);
    let tag = ring::hmac::sign(&key, format!("msg_1.{timestamp}.{body}").as_bytes());
    format!("v1,{}", STANDARD.encode(tag.as_ref()))
}

fn at(seconds: u64) -> SystemTime {
    UNIX_EPOCH + Duration::from_secs(seconds)
}

fn check(
    body: &str,
    timestamp: u64,
    signature: &str,
    key: &str,
) -> Result<WebhookEvent, sooner_email::SoonerError> {
    let ts = timestamp.to_string();
    let headers = [
        ("svix-id", "msg_1"),
        ("svix-timestamp", ts.as_str()),
        ("svix-signature", signature),
    ];
    verify_with_options(body.as_bytes(), &headers, key, TOLERANCE, at(NOW))
}

#[test]
fn valid_signature_returns_typed_event() {
    let key = secret(b"synthetic-webhook-signing-key!!");
    let event = check(BODY, NOW, &sign(BODY, NOW, &key), &key).unwrap();
    match event {
        WebhookEvent::EmailBounced { data, .. } => {
            assert_eq!(data.bounce.unwrap().kind, "Permanent");
            assert_eq!(data.to, vec!["b@example.test"]);
        }
        other => panic!("unexpected {other:?}"),
    }
    let rotated = format!("v1,AAAA {}", sign(BODY, NOW, &key));
    assert!(check(BODY, NOW, &rotated, &key).is_ok());
    let mut headers = reqwest::header::HeaderMap::new();
    let now = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_secs();
    headers.insert("Svix-Id", "msg_1".parse().unwrap());
    headers.insert("svix-timestamp", now.to_string().parse().unwrap());
    headers.insert("svix-signature", sign(BODY, now, &key).parse().unwrap());
    let client = Sooner::new("sn_test_fixture_key").unwrap();
    assert!(client
        .webhooks()
        .verify(BODY.as_bytes(), &headers, &key)
        .is_ok());
    let unknown = r#"{"type":"future.event","created_at":"x","data":{}}"#;
    assert!(matches!(
        check(unknown, NOW, &sign(unknown, NOW, &key), &key),
        Ok(WebhookEvent::Unknown)
    ));
}

#[test]
fn tampered_or_malformed_requests_are_rejected() {
    let key = secret(b"synthetic-webhook-signing-key!!");
    let other = secret(b"another-signing-key-of-32-bytes");
    let good = sign(BODY, NOW, &key);
    let cases = [
        check(&BODY.replace("Hi", "Ho"), NOW, &good, &key),
        check(BODY, NOW, &good, &other),
        check(BODY, NOW, "v1,!!!", &key),
        check(BODY, NOW, &good.replace("v1,", "v2,"), &key),
        check(BODY, NOW, &good, "whsec_###"),
        verify_with_options(
            BODY.as_bytes(),
            &[("svix-id", "msg_1")],
            &key,
            TOLERANCE,
            at(NOW),
        ),
    ];
    for result in cases {
        let error = result.unwrap_err();
        assert_eq!(error.name(), "webhook_verification_failed");
        assert!(!error.retryable);
    }
}

#[test]
fn expired_and_future_timestamps_are_rejected() {
    let key = secret(b"synthetic-webhook-signing-key!!");
    for timestamp in [NOW - 301, NOW + 301] {
        assert!(check(BODY, timestamp, &sign(BODY, timestamp, &key), &key).is_err());
    }
    assert!(check(BODY, NOW - 299, &sign(BODY, NOW - 299, &key), &key).is_ok());
}
