# Sooner Ruby SDK

Ruby 3.1 or later. Uses standard and bundled `net/http`, `json`, `uri`, `ipaddr` and `timeout`. Verified locally with Ruby 3.4.5.

To test the 0.2.0 preview from this directory, run

```sh
gem build sooner-email.gemspec
gem install --local sooner-email-0.2.0.gem
```

```ruby
require "sooner_email"

client = SoonerEmail::Client.new(ENV.fetch("SOONER_API_KEY"))
email = client.emails.send({
  from: "Acme <hello@mail.example.com>",
  to: ["ada@example.com"],
  subject: "Welcome",
  text: "Welcome to Acme."
}, idempotency_key: "welcome-user-123")

puts email.fetch("id")
```

The client supports these email methods.

- `emails.send(payload, idempotency_key: nil)`
- `emails.send_batch(payloads, idempotency_key: nil)`
- `emails.list(limit: nil, after: nil)`
- `emails.get(id)`
- `emails.reschedule(id, scheduled_at: "2026-12-01T09:00:00Z")`
- `emails.cancel(id)`

Payload hashes use the API's snake_case field names with symbol or string keys. Calls return parsed response hashes with string keys. Batch sends accept 1–100 messages and reject attachments or scheduling. Sending-only keys can send email. Reading, canceling and rescheduling require full access. The sending domain must be verified.

All errors inherit from `SoonerEmail::Error` (`name`, `message`, `status_code`, `request_id` (set when the API returned a request ID header), `retryable?`, `idempotency_key`). HTTP failures raise `SoonerEmail::APIError` with `status`, `code`, `message` and the raw `retry_after` header. Network failures and timeouts raise `SoonerEmail::TransportError` with a stable `code` of `network_error`, `timeout_error` or `invalid_response`. Transport exception text is redacted. `idempotency_key` is the key the call sent, including a generated one, or `nil` when none was sent. Request failure can leave a send outcome unknown. To retry that send yourself, send the exact payload with the error's `idempotency_key`.

The constructor accepts `base_url:`, `timeout:` and `total_timeout:`. The default origin is `https://api.sooner.dev`. The default deadline is 30 seconds per attempt. Custom origins require HTTPS, except localhost or loopback HTTP origins for development. Redirects are rejected. Network errors, 429 and 5xx responses are retried twice by default (`max_retries:`) with exponential backoff and full jitter, honoring `Retry-After` up to 10 seconds. A longer `Retry-After` is not waited out: the `APIError` is raised at once with `retryable?` true and `retry_after` set. `total_timeout:` (default 60 seconds) caps the time one call spends across retries. The client encodes each send or batch once. Every retry reuses the same bytes and the same idempotency key, supplied by you or generated per call. Cancel and reschedule retry only after a 429 or in-progress 409.

`SoonerEmail::Webhooks.verify(payload, headers, secret)` checks Svix-compatible signatures with the standard library and returns a `SoonerEmail::WebhookEvent`.

Run offline tests with `ruby -Ilib test/client_test.rb`. Build from this directory using `gem build sooner-email.gemspec --output /tmp/sooner-email-0.2.0.gem`.

Source and releases are available at https://github.com/Quad-Labs-LLC/sooner-sdks/tree/main/ruby. Licensed under MIT.
