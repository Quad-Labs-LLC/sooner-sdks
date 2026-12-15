# Sooner Go SDK

Typed email sending and lifecycle operations for Go 1.22 and later. Uses the Go standard library.

This checkout previews 0.2.0. To test the source from this directory, run

```sh
go test ./...
```

```go
package main

import (
    "context"
    "log"
    "os"

    sooner "github.com/Quad-Labs-LLC/sooner-sdks/go"
)

func main() {
    client, err := sooner.New(os.Getenv("SOONER_API_KEY"), sooner.Options{})
    if err != nil {
        log.Fatal(err)
    }
    email, err := client.Emails.Send(context.Background(), sooner.SendEmail{
        From: "Acme <hello@mail.example.com>",
        To: []string{"ada@example.com"},
        Subject: "Welcome",
        Text: "Welcome to Acme.",
    }, sooner.SendOptions{IdempotencyKey: "welcome-user-123"})
    if err != nil {
        log.Fatal(err)
    }
    log.Print(email.ID)
}
```

The client supports these methods.

- `Emails.Send(ctx, email, options)`
- `Emails.SendBatch(ctx, emails, options)`
- `Emails.List(ctx, ListOptions{Limit: 100, After: "email-id"})`
- `Emails.Get(ctx, "email-id")`
- `Emails.Reschedule(ctx, "email-id", "2026-12-01T09:00:00Z")`
- `Emails.Cancel(ctx, "email-id")`

The sending domain must be verified. Sending-only keys can send single and batch messages. Reading, canceling and rescheduling require full access. Batch sends allow 1–100 messages and reject attachments and scheduling.

Successful methods return typed API data. HTTP failures return `*sooner.APIError`, accessible through `errors.As`, with `StatusCode`, `Code`/`Name`, `Message`, `RequestID` (set when the API returned a request ID header), `Retryable`, `IdempotencyKey` and the raw `RetryAfter` header. Request failures return a redacted `*sooner.TransportError`. Its `Is` method preserves error matching, so `errors.Is(err, context.DeadlineExceeded)` works. Both error types carry `IdempotencyKey`: the key the call sent, including a generated one, or empty when none was sent. A request failure can leave a send outcome unknown. To retry that send yourself, send the exact payload with the error's `IdempotencyKey`.

The default origin is `https://api.sooner.dev`. Configure `Options.BaseURL` for staging or a loopback HTTP test server. Custom origins must use HTTPS, except for localhost and loopback IPs. Redirects are rejected so the project key stays with the configured origin. Each attempt has a 30-second deadline unless `Options.Timeout` overrides it. A shorter caller context wins. Network errors, 429 and 5xx responses are retried twice by default (`Options.MaxRetries`, negative disables) with exponential backoff and full jitter, honoring `Retry-After` up to 10 seconds. A longer `Retry-After` is not waited out: the `*APIError` comes back at once with `Retryable` true and `RetryAfter` set. `Options.TotalTimeout` (default 60 seconds) caps the time one call spends across retries. Sends and batches retry with your idempotency key or one generated per call, so a retry cannot send twice; cancel and reschedule retry only after a 429 or in-progress 409.

`sooner.VerifyWebhook(payload, r.Header, secret)` checks Svix-compatible signatures with the standard library and returns a typed event.

Run the offline loopback tests with `go test ./...`.

Source and releases are available at https://github.com/Quad-Labs-LLC/sooner-sdks. Licensed under MIT.
