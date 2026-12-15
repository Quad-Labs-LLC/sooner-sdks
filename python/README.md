# Sooner Python SDK

First-party Python client for sending, listing, retrieving, rescheduling, and canceling Sooner emails. Requires Python 3.11 or newer and has no runtime dependencies.

To test the 0.2.0 preview, install from this directory in a virtual environment.

```sh
python -m pip install .
```

```python
import os
from sooner_email import Sooner, SoonerApiError

sooner = Sooner(os.environ["SOONER_API_KEY"])

try:
    email = sooner.emails.send({
        "from": "Acme <hello@mail.example.com>",
        "to": ["ada@example.com"],
        "subject": "Welcome",
        "text": "Thanks for joining.",
    }, idempotency_key="welcome-user-42")
    print(email["id"])
except SoonerApiError as error:
    print(error.status, error.code, error.retry_after)
```

All fields use the API's snake_case spellings. API keys stay on your server. `base_url` accepts an HTTPS origin, with HTTP permitted for loopback development endpoints. HTTP redirects are rejected to protect the bearer key.

```python
sooner.emails.send_batch([
    {"from": "hello@mail.example.com", "to": "ada@example.com", "subject": "Hello", "text": "Hi"},
], idempotency_key="batch-42")
page = sooner.emails.list(limit=20)
email = sooner.emails.get("EMAIL_ID")
sooner.emails.reschedule("EMAIL_ID", "2026-12-01T09:00:00Z")
sooner.emails.cancel("EMAIL_ID")
```

Management endpoints require a Full access key. Batches reject attachments and scheduling. Sending-domain verification, quotas, message limits, and permissions are enforced by the API.

API failures raise `SoonerApiError` with `name`/`code`, `message`, `status_code`/`status`, `request_id` (set when the API returned a request ID header), `retryable`, `idempotency_key` (the key the call sent, including a generated one, or `None`) and the raw `retry_after` HTTP header. Network failures use status `0` with `network_error` or `timeout`. Malformed or oversized responses raise `invalid_response` or `response_too_large`. Network errors, 429 and 5xx responses are retried twice by default (`max_retries`) with exponential backoff and full jitter, honoring `Retry-After` up to 10 seconds. A longer `Retry-After` is not waited out: the error is raised at once with `retryable` true and `retry_after` set. `total_timeout` (default 60 seconds) caps the time one call spends across retries. The client encodes each send or batch once. Every retry reuses the same bytes and the same idempotency key, supplied by you or generated per call. Cancel and reschedule retry only after a 429 or in-progress 409. To retry an uncertain send yourself, send the same payload with `error.idempotency_key`.

`sooner_email.webhooks.verify(payload, headers, secret)` checks Svix-compatible signatures with the standard library and returns a typed event.

`timeout` defaults to 30 seconds and bounds each blocking HTTP operation of an attempt. A slowly delivered response can take longer than this setting overall. The client caps response bodies at 2 MiB. Use pagination to bound list responses.

The SDK is MIT licensed. Its source and release history are maintained in [sooner-sdks](https://github.com/Quad-Labs-LLC/sooner-sdks), with the API guide at [Sooner Python documentation](https://sooner.dev/docs/sdks/python).

Run the offline contract checks from this package directory with `PYTHONPATH=src python -m unittest discover -s tests`. Build wheel and source distributions with `python -m build` in a packaging environment that has the build frontend and setuptools installed. The distribution includes inline types and the `py.typed` marker.
