package sooner

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

var (
	webhookSecret = "whsec_" + base64.StdEncoding.EncodeToString([]byte("synthetic-webhook-signing-key!!"))
	webhookNow    = time.Unix(1_763_600_000, 0)
	webhookBody   = `{"type":"email.bounced","created_at":"2026-11-20T00:00:00.000Z","data":{"email_id":"e1","from":"a@example.com","to":["b@example.com"],"subject":"Hi","created_at":"2026-11-20T00:00:00.000Z","bounce":{"type":"Permanent","subType":"General"}}}`
)

func signWebhook(body string, timestamp int64, secret string) string {
	key, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("msg_1." + strconv.FormatInt(timestamp, 10) + "." + body))
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func webhookHeaders(body string, timestamp int64, signature string) http.Header {
	if signature == "" {
		signature = signWebhook(body, timestamp, webhookSecret)
	}
	headers := http.Header{}
	headers.Set("svix-id", "msg_1")
	headers.Set("svix-timestamp", strconv.FormatInt(timestamp, 10))
	headers.Set("svix-signature", signature)
	return headers
}

func verifyAt(body string, headers http.Header, secret string) (*WebhookEvent, error) {
	return VerifyWebhookWithOptions([]byte(body), headers, secret, WebhookVerifyOptions{Now: webhookNow})
}

func TestWebhookVerifyReturnsTypedEvent(t *testing.T) {
	event, err := verifyAt(webhookBody, webhookHeaders(webhookBody, webhookNow.Unix(), ""), webhookSecret)
	if err != nil {
		t.Fatal(err)
	}
	data, ok := event.Data.(*EmailEventData)
	if event.Type != EventEmailBounced || !ok || data.Bounce == nil || data.Bounce.Type != "Permanent" || data.To[0] != "b@example.com" {
		t.Fatalf("%+v", event)
	}
	// Lowercase map keys and rotated signatures are accepted.
	raw := http.Header{"svix-id": {"msg_1"}, "svix-timestamp": {strconv.FormatInt(webhookNow.Unix(), 10)},
		"svix-signature": {"v1,AAAA " + signWebhook(webhookBody, webhookNow.Unix(), webhookSecret)}}
	if _, err := verifyAt(webhookBody, raw, webhookSecret); err != nil {
		t.Fatal(err)
	}
	contact := `{"type":"contact.created","created_at":"x","data":{"id":"c1","email":"a@example.com","first_name":null,"last_name":null,"unsubscribed":false,"created_at":"x"}}`
	event, err = verifyAt(contact, webhookHeaders(contact, webhookNow.Unix(), ""), webhookSecret)
	if err != nil {
		t.Fatal(err)
	}
	if data, ok := event.Data.(*ContactEventData); !ok || data.Email != "a@example.com" {
		t.Fatalf("%+v", event.Data)
	}
}

func TestWebhookVerifyRejectsTamperingAndBadInput(t *testing.T) {
	other := "whsec_" + base64.StdEncoding.EncodeToString([]byte("another-signing-key-of-32-bytes"))
	now := webhookNow.Unix()
	cases := map[string]func() (*WebhookEvent, error){
		"tampered": func() (*WebhookEvent, error) {
			return verifyAt(strings.Replace(webhookBody, "Hi", "Ho", 1), webhookHeaders(webhookBody, now, ""), webhookSecret)
		},
		"secret": func() (*WebhookEvent, error) {
			return verifyAt(webhookBody, webhookHeaders(webhookBody, now, ""), other)
		},
		"base64": func() (*WebhookEvent, error) {
			return verifyAt(webhookBody, webhookHeaders(webhookBody, now, "v1,!!!"), webhookSecret)
		},
		"version": func() (*WebhookEvent, error) {
			return verifyAt(webhookBody, webhookHeaders(webhookBody, now, "v2,"+strings.TrimPrefix(signWebhook(webhookBody, now, webhookSecret), "v1,")), webhookSecret)
		},
		"headers": func() (*WebhookEvent, error) { return verifyAt(webhookBody, http.Header{}, webhookSecret) },
		"expired": func() (*WebhookEvent, error) {
			return verifyAt(webhookBody, webhookHeaders(webhookBody, now-301, ""), webhookSecret)
		},
		"future": func() (*WebhookEvent, error) {
			return verifyAt(webhookBody, webhookHeaders(webhookBody, now+301, ""), webhookSecret)
		},
		"not secret": func() (*WebhookEvent, error) {
			return verifyAt(webhookBody, webhookHeaders(webhookBody, now, ""), "whsec_###")
		},
	}
	for name, attempt := range cases {
		_, err := attempt()
		var verification *WebhookVerificationError
		if !errors.As(err, &verification) || verification.Name != "webhook_verification_failed" {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, err := verifyAt(webhookBody, webhookHeaders(webhookBody, now-299, ""), webhookSecret); err != nil {
		t.Fatal("inside tolerance", err)
	}
	client, _ := New(testKey, Options{})
	if _, err := client.Webhooks.Verify([]byte(webhookBody), webhookHeaders(webhookBody, time.Now().Unix(), ""), webhookSecret); err != nil {
		t.Fatal(err)
	}
}
