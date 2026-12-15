# frozen_string_literal: true

require "minitest/autorun"
require "sooner_email"

class TestWebhooks < Minitest::Test
  SECRET = "whsec_" + ["synthetic-webhook-signing-key!!"].pack("m0")
  NOW = Time.at(1_763_600_000)
  BODY = JSON.generate({
    type: "domain.verified",
    created_at: "2026-11-20T00:00:00.000Z",
    data: {id: "d1", name: "mail.example.com", status: "verified"}
  })

  def sign(body, timestamp = NOW.to_i, secret = SECRET)
    key = secret.delete_prefix("whsec_").unpack1("m0")
    "v1," + [OpenSSL::HMAC.digest("SHA256", key, "msg_1.#{timestamp}.#{body}")].pack("m0")
  end

  def headers(body = BODY, timestamp = NOW.to_i, signature = nil)
    {"svix-id" => "msg_1", "svix-timestamp" => timestamp.to_s, "svix-signature" => signature || sign(body, timestamp)}
  end

  def test_valid_signature_returns_event
    event = SoonerEmail::Webhooks.verify(BODY, headers, SECRET, now: NOW)
    assert_equal "domain.verified", event.type
    assert event.domain?
    assert_equal "mail.example.com", event.data["name"]
    rack = {"HTTP_SVIX_ID" => "msg_1", "HTTP_SVIX_TIMESTAMP" => NOW.to_i.to_s, "HTTP_SVIX_SIGNATURE" => "v1,AAAA #{sign(BODY)}"}
    client = SoonerEmail::Client.new("sn_abcdefghijklmnop")
    assert_equal "domain.verified", client.webhooks.verify(BODY, rack, SECRET, now: NOW).type
    assert_equal "domain.verified", SoonerEmail::Webhooks.verify(BODY, {"Svix-Id" => ["msg_1"], "SVIX-TIMESTAMP" => NOW.to_i.to_s, "Svix-Signature" => sign(BODY)}, SECRET, now: NOW).type
  end

  def test_rejects_tampered_or_malformed_requests
    other = "whsec_" + ["another-signing-key-of-32-bytes"].pack("m0")
    [
      [BODY.sub("verified\"}", "failed\"}"), headers, SECRET],
      [BODY, headers, other],
      [BODY, headers(BODY, NOW.to_i, "v1,!!!"), SECRET],
      [BODY, headers(BODY, NOW.to_i, sign(BODY).sub("v1,", "v2,")), SECRET],
      [BODY, {"svix-id" => "msg_1"}, SECRET],
      [JSON.parse(BODY), headers, SECRET],
      [BODY, headers, "whsec_###"]
    ].each do |payload, hdrs, secret|
      error = assert_raises(SoonerEmail::WebhookVerificationError) { SoonerEmail::Webhooks.verify(payload, hdrs, secret, now: NOW) }
      assert_equal "webhook_verification_failed", error.name
      refute error.retryable?
    end
  end

  def test_signature_uses_original_non_ascii_bytes
    body = '{"type":"email.clicked","data":{"subject":"Hello 🌎"}}'
    event = SoonerEmail::Webhooks.verify(body.b, headers(body), SECRET, now: NOW)
    assert_equal "Hello 🌎", event.data["subject"]
  end

  def test_rejects_expired_and_future_timestamps
    assert_raises(SoonerEmail::WebhookVerificationError) { SoonerEmail::Webhooks.verify(BODY, headers(BODY, NOW.to_i - 301), SECRET, now: NOW) }
    assert_raises(SoonerEmail::WebhookVerificationError) { SoonerEmail::Webhooks.verify(BODY, headers(BODY, NOW.to_i + 301), SECRET, now: NOW) }
    SoonerEmail::Webhooks.verify(BODY, headers(BODY, NOW.to_i - 299), SECRET, now: NOW)
    SoonerEmail::Webhooks.verify(BODY, headers(BODY, NOW.to_i - 600), SECRET, now: NOW, tolerance: 900)
  end
end
