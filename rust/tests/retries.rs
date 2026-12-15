use sooner_email::{SendEmail, Sooner};
use std::{
    io::{Read, Write},
    net::TcpListener,
    sync::mpsc,
    thread,
    time::{Duration, Instant},
};

/// `None` closes the connection without answering.
type Scripted = Option<(&'static str, &'static str, &'static str)>;

fn read_request(stream: &mut std::net::TcpStream) -> String {
    stream
        .set_read_timeout(Some(Duration::from_secs(2)))
        .unwrap();
    let mut bytes = Vec::new();
    let mut buffer = [0; 4096];
    loop {
        let count = stream.read(&mut buffer).unwrap_or(0);
        if count == 0 {
            break;
        }
        bytes.extend_from_slice(&buffer[..count]);
        let text = String::from_utf8_lossy(&bytes);
        if let Some(position) = text.find("\r\n\r\n") {
            let length: usize = text[..position]
                .lines()
                .find_map(|line| {
                    line.to_lowercase()
                        .strip_prefix("content-length:")
                        .and_then(|v| v.trim().parse().ok())
                })
                .unwrap_or(0);
            if bytes.len() >= position + 4 + length {
                break;
            }
        }
    }
    String::from_utf8_lossy(&bytes).into_owned()
}

fn server(responses: Vec<Scripted>) -> (String, mpsc::Receiver<(Instant, String)>) {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let origin = format!("http://{}", listener.local_addr().unwrap());
    let (sender, receiver) = mpsc::channel();
    thread::spawn(move || {
        for response in responses {
            let Ok((mut stream, _)) = listener.accept() else {
                return;
            };
            let request = read_request(&mut stream);
            let _ = sender.send((Instant::now(), request));
            if let Some((status, headers, body)) = response {
                let reply = format!("HTTP/1.1 {status}\r\nContent-Length: {}\r\nContent-Type: application/json\r\nConnection: close\r\n{headers}\r\n{body}", body.len());
                let _ = stream.write_all(reply.as_bytes());
            }
        }
    });
    (origin, receiver)
}

fn client(origin: &str) -> Sooner {
    Sooner::with_options("sn_test_fixture_key", origin, Duration::from_secs(2))
        .unwrap()
        .with_retry_delays(Duration::from_millis(1), Duration::from_millis(2))
}

fn key_of(request: &str) -> Option<String> {
    request
        .lines()
        .find_map(|line| line.strip_prefix("idempotency-key: ").map(str::to_owned))
}

fn drain(receiver: &mpsc::Receiver<(Instant, String)>) -> Vec<(Instant, String)> {
    receiver.try_iter().collect()
}

fn email() -> SendEmail {
    SendEmail {
        to: Some("recipient@example.test".into()),
        from: Some("from@example.test".into()),
        subject: Some("Hello".into()),
        text: Some("Hi".into()),
        ..Default::default()
    }
}

const SLOW: &str = r#"{"name":"rate_limit_exceeded","message":"Slow down"}"#;
const BOOM: &str = r#"{"name":"internal_server_error","message":"Boom"}"#;

#[tokio::test]
async fn retry_after_is_honored_and_the_generated_key_is_reused() {
    let (origin, requests) = server(vec![
        Some(("429 Too Many Requests", "Retry-After: 1\r\n", SLOW)),
        Some(("200 OK", "", r#"{"id":"email_1"}"#)),
    ]);
    let result = client(&origin).emails().send(&email(), None).await.unwrap();
    assert_eq!(result.id, "email_1");
    let seen = drain(&requests);
    assert_eq!(seen.len(), 2);
    assert!(seen[1].0 - seen[0].0 >= Duration::from_millis(950));
    let first = key_of(&seen[0].1).expect("generated key");
    assert!(first.starts_with("sooner-sdk-"));
    assert_eq!(key_of(&seen[1].1), Some(first));
}

#[tokio::test]
async fn server_errors_and_disconnects_retry_with_the_caller_key() {
    let (origin, requests) = server(vec![
        Some(("500 Internal Server Error", "", BOOM)),
        None,
        Some(("200 OK", "", r#"{"data":[{"id":"email_1"}]}"#)),
    ]);
    client(&origin)
        .emails()
        .send_batch(&[email()], Some("batch-7"))
        .await
        .unwrap();
    let sent = drain(&requests);
    let bodies: Vec<_> = sent
        .iter()
        .map(|(_, r)| r.split_once("\r\n\r\n").unwrap().1)
        .collect();
    assert!(bodies[0].contains("subject"));
    assert!(bodies.iter().all(|body| *body == bodies[0]));
    let keys: Vec<_> = sent.iter().map(|(_, r)| key_of(r)).collect();
    assert_eq!(keys, vec![Some("batch-7".to_owned()); 3]);
}

#[tokio::test]
async fn client_and_quota_errors_are_not_retried() {
    for (status, body) in [
        (
            "422 Unprocessable Entity",
            r#"{"name":"validation_error","message":"No"}"#,
        ),
        (
            "403 Forbidden",
            r#"{"name":"invalid_api_key","message":"No"}"#,
        ),
        (
            "429 Too Many Requests",
            r#"{"name":"monthly_quota_exceeded","message":"No"}"#,
        ),
        (
            "409 Conflict",
            r#"{"name":"invalid_idempotent_request","message":"No"}"#,
        ),
    ] {
        let (origin, requests) = server(vec![
            Some((status, "Retry-After: 1\r\n", body)),
            Some(("200 OK", "", r#"{"id":"email_1"}"#)),
        ]);
        let error = client(&origin)
            .emails()
            .send(&email(), None)
            .await
            .unwrap_err();
        assert!(!error.retryable, "{status}");
        assert_eq!(drain(&requests).len(), 1, "{status}");
    }
}

#[tokio::test]
async fn retries_stop_at_max_retries() {
    let busy = Some(("503 Service Unavailable", "X-Request-Id: req_9\r\n", BOOM));
    let (origin, requests) = server(vec![busy; 5]);
    let error = client(&origin)
        .with_max_retries(3)
        .emails()
        .get("email_1")
        .await
        .unwrap_err();
    assert!(error.retryable);
    assert_eq!(error.status_code(), Some(503));
    assert_eq!(error.request_id.as_deref(), Some("req_9"));
    assert_eq!(drain(&requests).len(), 4);
}

#[tokio::test]
async fn cancel_is_only_retried_when_refused() {
    let (origin, requests) = server(vec![
        Some(("500 Internal Server Error", "", BOOM)),
        Some(("200 OK", "", r#"{"object":"email","id":"email_1"}"#)),
    ]);
    assert!(client(&origin).emails().cancel("email_1").await.is_err());
    assert_eq!(drain(&requests).len(), 1);
    let (origin, requests) = server(vec![
        Some(("429 Too Many Requests", "Retry-After: 0\r\n", SLOW)),
        Some(("200 OK", "", r#"{"object":"email","id":"email_1"}"#)),
    ]);
    client(&origin).emails().cancel("email_1").await.unwrap();
    assert_eq!(drain(&requests).len(), 2);
}

#[tokio::test]
async fn long_retry_after_is_returned_to_the_caller() {
    let (origin, requests) = server(vec![
        Some(("429 Too Many Requests", "Retry-After: 3600\r\n", SLOW)),
        Some(("200 OK", "", r#"{"object":"email","id":"email_1"}"#)),
    ]);
    let error = client(&origin).emails().get("email_1").await.unwrap_err();
    assert_eq!(error.retry_after.as_deref(), Some("3600"));
    assert_eq!(drain(&requests).len(), 1);
}

#[test]
fn retry_after_parsing() {
    assert_eq!(
        sooner_email::parse_retry_after("2"),
        Some(Duration::from_secs(2))
    );
    assert_eq!(
        sooner_email::parse_retry_after("0.5"),
        Some(Duration::from_millis(500))
    );
    for value in ["", "soon", "inf", "1e3", "-1", "1."] {
        assert_eq!(sooner_email::parse_retry_after(value), None, "{value}");
    }
}

#[tokio::test]
async fn errors_carry_the_idempotency_key_sent() {
    let busy = Some(("503 Service Unavailable", "", BOOM));
    let (origin, requests) = server(vec![busy; 3]);
    let error = client(&origin)
        .emails()
        .send(&email(), None)
        .await
        .unwrap_err();
    assert!(error.retryable);
    let sent = drain(&requests);
    assert_eq!(sent.len(), 3);
    let key = error
        .idempotency_key
        .clone()
        .expect("generated key on the error");
    assert!(key.starts_with("sooner-sdk-"));
    assert_eq!(key_of(&sent[0].1), Some(key));

    let (origin, _) = server(vec![None; 3]);
    let error = client(&origin)
        .emails()
        .send(&email(), Some("order-9"))
        .await
        .unwrap_err();
    assert_eq!(error.code, "network_error");
    assert_eq!(error.idempotency_key.as_deref(), Some("order-9"));
    assert!(error.message.contains("idempotency_key"));
}

#[tokio::test]
async fn retry_after_above_ten_seconds_is_returned_as_retryable() {
    let (origin, requests) = server(vec![
        Some(("429 Too Many Requests", "Retry-After: 11\r\n", SLOW)),
        Some(("200 OK", "", r#"{"id":"email_1"}"#)),
    ]);
    let started = Instant::now();
    let error = client(&origin)
        .emails()
        .send(&email(), None)
        .await
        .unwrap_err();
    assert!(error.retryable);
    assert_eq!(error.retry_after.as_deref(), Some("11"));
    assert!(error.idempotency_key.is_some());
    assert_eq!(drain(&requests).len(), 1);
    assert!(started.elapsed() < Duration::from_secs(1));
}

#[tokio::test]
async fn total_timeout_bounds_retries() {
    let busy = Some(("503 Service Unavailable", "Retry-After: 1\r\n", BOOM));
    let (origin, requests) = server(vec![busy; 5]);
    let started = Instant::now();
    let error = client(&origin)
        .with_max_retries(10)
        .with_total_timeout(Duration::from_millis(1500))
        .emails()
        .get("email_1")
        .await
        .unwrap_err();
    assert!(error.retryable);
    assert_eq!(drain(&requests).len(), 2);
    assert!(started.elapsed() < Duration::from_millis(1500));
}

#[tokio::test]
async fn extreme_total_timeout_does_not_overflow_the_clock() {
    let (origin, requests) = server(vec![Some(("200 OK", "", r#"{"id":"email_1"}"#))]);
    let result = client(&origin)
        .with_total_timeout(Duration::MAX)
        .emails()
        .send(&email(), None)
        .await
        .unwrap();
    assert_eq!(result.id, "email_1");
    assert_eq!(drain(&requests).len(), 1);
}
