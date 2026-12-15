import base64
import hashlib
import hmac
import json
import unittest

from sooner_email import Sooner, SoonerApiError, webhooks

SECRET = "whsec_" + base64.b64encode(b"synthetic-webhook-signing-key!!").decode()
MESSAGE_ID = "msg_2c1f6f2b0a6c4f4f9d3b"
NOW = 1_763_600_000
BODY = json.dumps({
    "type": "email.clicked",
    "created_at": "2026-11-20T00:00:00.000Z",
    "data": {"email_id": "e1", "from": "a@example.test", "to": ["b@example.test"], "subject": "Hi",
             "created_at": "2026-11-20T00:00:00.000Z", "click": {"link": "https://example.test"}},
})


def sign(body, timestamp=NOW, secret=SECRET):
    key = base64.b64decode(secret.removeprefix("whsec_"))
    digest = hmac.new(key, f"{MESSAGE_ID}.{timestamp}.{body}".encode(), hashlib.sha256).digest()
    return "v1," + base64.b64encode(digest).decode()


def headers(body=BODY, timestamp=NOW, signature=None):
    return {"svix-id": MESSAGE_ID, "svix-timestamp": str(timestamp), "svix-signature": signature or sign(body, timestamp)}


class WebhookTests(unittest.TestCase):
    def test_valid_signature_returns_typed_event(self):
        event = webhooks.verify(BODY, headers(), SECRET, now=NOW)
        self.assertEqual(event["type"], "email.clicked")
        self.assertEqual(event["data"]["click"]["link"], "https://example.test")
        mixed_case = {"Svix-Id": MESSAGE_ID, "SVIX-TIMESTAMP": str(NOW), "svix-signature": "v1,AAAA " + sign(BODY)}
        self.assertEqual(Sooner("sn_" + "x" * 20).webhooks.verify(BODY.encode(), mixed_case, SECRET, now=NOW)["type"], "email.clicked")

    def test_rejects_tampered_and_malformed_requests(self):
        other = "whsec_" + base64.b64encode(b"another-signing-key-of-32-bytes").decode()
        cases = [
            (BODY.replace("Hi", "Ho"), headers(), SECRET),
            (BODY, headers(), other),
            (BODY, headers(signature="v1,!!!"), SECRET),
            (BODY, headers(signature=sign(BODY).replace("v1,", "v2,")), SECRET),
            (BODY, {"svix-id": MESSAGE_ID}, SECRET),
            (BODY, {**headers(), "svix-timestamp": str(NOW).replace("1", "１")}, SECRET),
            (json.loads(BODY), headers(), SECRET),
            (BODY, headers(), "whsec_###"),
        ]
        for body, hdrs, secret in cases:
            with self.subTest(hdrs=hdrs), self.assertRaises(SoonerApiError) as caught:
                webhooks.verify(body, hdrs, secret, now=NOW)
            self.assertEqual(caught.exception.name, "webhook_verification_failed")
            self.assertFalse(caught.exception.retryable)

    def test_one_pass_headers_and_raw_utf8_bytes(self):
        body = '{"type":"email.clicked","data":{"subject":"Hello 🌎"}}'
        class Headers:
            def __init__(self):
                self.pairs = iter(headers(body).items())

            def items(self):
                return self.pairs

        self.assertEqual(webhooks.verify(body.encode(), Headers(), SECRET, now=NOW), json.loads(body))

    def test_rejects_expired_and_future_timestamps(self):
        with self.assertRaisesRegex(SoonerApiError, "too old"):
            webhooks.verify(BODY, headers(timestamp=NOW - 301), SECRET, now=NOW)
        with self.assertRaisesRegex(SoonerApiError, "future"):
            webhooks.verify(BODY, headers(timestamp=NOW + 301), SECRET, now=NOW)
        webhooks.verify(BODY, headers(timestamp=NOW - 299), SECRET, now=NOW)
        webhooks.verify(BODY, headers(timestamp=NOW - 600), SECRET, now=NOW, tolerance=900)


if __name__ == "__main__":
    unittest.main()
