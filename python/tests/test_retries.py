import io
import json
import socket
import threading
import time
import unittest
from email.message import Message
from http.server import BaseHTTPRequestHandler, HTTPServer
from unittest.mock import patch
from urllib.error import HTTPError, URLError

from sooner_email import Sooner, SoonerApiError, parse_retry_after

KEY = "sn_" + "x" * 32


class Response:
    def __init__(self, body, status=200, headers=None):
        self.status = status
        self.headers = headers or {}
        self.body = body

    def __enter__(self):
        return self

    def __exit__(self, *args):
        pass

    def read(self, limit):
        return self.body[:limit]


def http_error(status, name, retry_after=None):
    headers = Message()
    if retry_after is not None:
        headers["Retry-After"] = retry_after
    body = json.dumps({"name": name, "message": "failure"}).encode()
    return HTTPError("https://api.sooner.dev/emails", status, "error", headers, io.BytesIO(body))


class RetryTests(unittest.TestCase):
    def client(self, **options):
        client = Sooner(KEY, **options)
        self.sleeps = []
        client._sleep = self.sleeps.append
        return client

    def test_retry_after_is_honored_over_a_real_server_with_one_key(self):
        seen = []

        class Handler(BaseHTTPRequestHandler):
            def do_POST(self):
                self.rfile.read(int(self.headers["Content-Length"]))
                seen.append((time.monotonic(), self.headers["Idempotency-Key"]))
                if len(seen) == 1:
                    body, status = b'{"name":"rate_limit_exceeded","message":"Slow down"}', 429
                else:
                    body, status = b'{"id":"email_1"}', 200
                self.send_response(status)
                if status == 429:
                    self.send_header("Retry-After", "1")
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass

        server = HTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            client = Sooner(KEY, base_url=f"http://127.0.0.1:{server.server_port}")
            self.assertEqual(client.emails.send({"to": "b@example.test"}), {"id": "email_1"})
        finally:
            server.shutdown()
            server.server_close()
            thread.join()
        self.assertEqual(len(seen), 2)
        self.assertGreaterEqual(seen[1][0] - seen[0][0], 0.95)
        self.assertRegex(seen[0][1], r"^sooner-sdk-[0-9a-f-]{36}$")
        self.assertEqual(seen[0][1], seen[1][1])

    def test_5xx_and_network_errors_retry_with_the_same_key(self):
        client = self.client()
        failures = [http_error(500, "internal_server_error"), URLError("unavailable"), Response(b'{"id":"email_1"}')]
        with patch.object(client._opener, "open", side_effect=failures) as opening:
            self.assertEqual(client.emails.send({"to": "b@example.test"}, idempotency_key="order-1"), {"id": "email_1"})
        keys = [call.args[0].get_header("Idempotency-key") for call in opening.call_args_list]
        self.assertEqual(keys, ["order-1"] * 3)
        self.assertEqual(len(self.sleeps), 2)
        self.assertTrue(all(0 <= wait <= 1.0 for wait in self.sleeps))

    def test_batch_gets_a_generated_key_per_call(self):
        client = self.client()
        with patch.object(client._opener, "open", side_effect=[http_error(503, "internal_server_error"), Response(b'{"data":[]}'), Response(b'{"data":[]}')]) as opening:
            client.emails.send_batch([])
            client.emails.send_batch([])
        keys = [call.args[0].get_header("Idempotency-key") for call in opening.call_args_list]
        self.assertEqual(keys[0], keys[1])
        self.assertNotEqual(keys[1], keys[2])

    def test_4xx_and_quota_errors_are_not_retried(self):
        for status, name in [(422, "validation_error"), (403, "invalid_api_key"), (429, "monthly_quota_exceeded"), (409, "invalid_idempotent_request")]:
            client = self.client()
            with self.subTest(name=name), patch.object(client._opener, "open", side_effect=http_error(status, name, "1")) as opening:
                with self.assertRaises(SoonerApiError) as caught:
                    client.emails.send({"to": "b@example.test"})
                self.assertFalse(caught.exception.retryable)
                self.assertEqual(caught.exception.name, name)
                self.assertEqual(opening.call_count, 1)

    def test_gives_up_after_max_retries(self):
        client = self.client(max_retries=3)
        with patch.object(client._opener, "open", side_effect=lambda *a, **k: (_ for _ in ()).throw(http_error(502, "internal_server_error"))) as opening:
            with self.assertRaises(SoonerApiError) as caught:
                client.emails.get("email_1")
        self.assertEqual(opening.call_count, 4)
        self.assertTrue(caught.exception.retryable)
        self.assertEqual(caught.exception.status_code, 502)

    def test_cancel_is_not_replayed_after_uncertain_failures(self):
        for failure in (http_error(500, "internal_server_error"), socket.timeout()):
            client = self.client()
            with self.subTest(failure=type(failure).__name__), patch.object(client._opener, "open", side_effect=failure) as opening:
                with self.assertRaises(SoonerApiError):
                    client.emails.cancel("email_1")
                self.assertEqual(opening.call_count, 1)
        client = self.client()
        with patch.object(client._opener, "open", side_effect=[http_error(429, "rate_limit_exceeded", "2"), Response(b'{"id":"email_1"}')]) as opening:
            client.emails.cancel("email_1")
        self.assertEqual(opening.call_count, 2)
        self.assertEqual(self.sleeps, [2.0])

    def test_long_retry_after_is_returned_to_the_caller(self):
        client = self.client()
        with patch.object(client._opener, "open", side_effect=http_error(429, "rate_limit_exceeded", "3600")) as opening:
            with self.assertRaises(SoonerApiError) as caught:
                client.emails.get("email_1")
        self.assertEqual(opening.call_count, 1)
        self.assertEqual(caught.exception.retry_after, "3600")
        self.assertEqual(self.sleeps, [])

    def test_errors_expose_the_idempotency_key_the_call_sent(self):
        client = self.client()
        with patch.object(client._opener, "open", side_effect=lambda *a, **k: (_ for _ in ()).throw(http_error(503, "internal_server_error"))) as opening:
            with self.assertRaises(SoonerApiError) as caught:
                client.emails.send({"to": "b@example.test"})
        sent = opening.call_args_list[0].args[0].get_header("Idempotency-key")
        self.assertRegex(sent, r"^sooner-sdk-[0-9a-f-]{36}$")
        self.assertEqual(caught.exception.idempotency_key, sent)
        self.assertTrue(caught.exception.retryable)
        client = self.client()
        with patch.object(client._opener, "open", side_effect=URLError("down")):
            with self.assertRaises(SoonerApiError) as caught:
                client.emails.send({"to": "b@example.test"}, idempotency_key="order-9")
        self.assertEqual(caught.exception.idempotency_key, "order-9")
        self.assertIn("idempotency_key", caught.exception.message)
        client = self.client(max_retries=0)
        with patch.object(client._opener, "open", side_effect=URLError("down")):
            with self.assertRaises(SoonerApiError) as caught:
                client.emails.send({"to": "b@example.test"})
        self.assertIsNone(caught.exception.idempotency_key)
        self.assertIn("No idempotency key was sent", caught.exception.message)

    def test_retry_after_above_ten_seconds_is_returned_as_retryable(self):
        client = self.client()
        with patch.object(client._opener, "open", side_effect=http_error(429, "rate_limit_exceeded", "11")) as opening:
            with self.assertRaises(SoonerApiError) as caught:
                client.emails.send({"to": "b@example.test"})
        self.assertEqual(opening.call_count, 1)
        self.assertTrue(caught.exception.retryable)
        self.assertEqual(caught.exception.retry_after, "11")
        self.assertIsNotNone(caught.exception.idempotency_key)
        self.assertEqual(self.sleeps, [])

    def test_batch_retry_reuses_a_single_snapshot(self):
        client = self.client()
        batch = [{"to": "first@example.test"}]
        client._sleep = lambda wait: batch[0].update(to="second@example.test")
        replies = [http_error(503, "internal_server_error"), Response(b'{"data":[]}')]
        with patch.object(client._opener, "open", side_effect=replies) as opening:
            client.emails.send_batch(batch)
        first, second = (call.args[0] for call in opening.call_args_list)
        self.assertIs(first.data, second.data)
        self.assertEqual(json.loads(second.data), [{"to": "first@example.test"}])
        self.assertEqual(first.get_header("Idempotency-key"), second.get_header("Idempotency-key"))

    def test_delayed_wakeup_does_not_start_another_write(self):
        client = self.client(total_timeout=2)
        now = [0.0]
        client._clock = lambda: now[0]
        client._sleep = lambda wait: now.__setitem__(0, 3)
        with patch.object(client._opener, "open", side_effect=http_error(503, "busy", "1")) as opening:
            with self.assertRaises(SoonerApiError) as caught:
                client.emails.send({"to": "first@example.test"})
        self.assertEqual(caught.exception.status, 503)
        self.assertEqual(opening.call_count, 1)
        self.assertEqual(opening.call_args.kwargs["timeout"], 2)

    def test_reflected_key_is_redacted_from_response_headers(self):
        client = self.client(max_retries=0)
        response = Response(b'{}', 403, {"X-Request-Id": KEY, "Retry-After": KEY})
        with patch.object(client._opener, "open", return_value=response):
            with self.assertRaises(SoonerApiError) as caught:
                client.emails.get("email_1")
        self.assertEqual(caught.exception.request_id, "[redacted]")
        self.assertEqual(caught.exception.retry_after, "[redacted]")

    def test_blank_key_never_starts_a_write(self):
        client = self.client()
        with patch.object(client._opener, "open") as opening:
            with self.assertRaises(ValueError):
                client.emails.send({"to": "first@example.test"}, idempotency_key="   ")
        opening.assert_not_called()

    def test_total_timeout_bounds_the_call_across_retries(self):
        client = self.client(max_retries=10, initial_retry_delay=4, max_retry_delay=4, total_timeout=10)
        now = [0.0]
        client._clock = lambda: now[0]
        client._sleep = lambda wait: (self.sleeps.append(wait), now.__setitem__(0, now[0] + wait))
        timeouts = []
        def fail(request, timeout):
            timeouts.append(timeout)
            raise http_error(503, "internal_server_error")
        with patch("random.uniform", side_effect=lambda low, high: high), patch.object(client._opener, "open", side_effect=fail):
            with self.assertRaises(SoonerApiError) as caught:
                client.emails.get("email_1")
        self.assertTrue(caught.exception.retryable)
        self.assertEqual(self.sleeps, [4, 4])
        self.assertEqual(timeouts, [10, 6.0, 2.0])
        with self.assertRaises(ValueError):
            Sooner(KEY, total_timeout=0)

    def test_parse_retry_after(self):
        self.assertEqual(parse_retry_after("3"), 3.0)
        self.assertEqual(parse_retry_after("Thu, 01 Jan 1970 00:00:10 GMT", now=4), 6.0)
        self.assertIsNone(parse_retry_after("soon"))
        self.assertIsNone(parse_retry_after(None))

    def test_retry_option_validation(self):
        for value in (-1, 11, True, 1.5):
            with self.subTest(value=value), self.assertRaises(ValueError):
                Sooner(KEY, max_retries=value)
        self.assertNotIn(KEY, repr(Sooner(KEY)))


if __name__ == "__main__":
    unittest.main()
