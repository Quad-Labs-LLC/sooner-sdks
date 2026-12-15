package sooner

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// WebhookTolerance is the default allowed clock difference for webhook timestamps.
const WebhookTolerance = 5 * time.Minute

// WebhookVerificationError reports a webhook that failed signature, timestamp
// or payload checks. Its Name is "webhook_verification_failed".
type WebhookVerificationError struct {
	Name    string
	Message string
}

func (e *WebhookVerificationError) Error() string { return "sooner: " + e.Message }

func webhookError(message string) error {
	return &WebhookVerificationError{Name: "webhook_verification_failed", Message: message}
}

// WebhookEventData is the typed data of a webhook event. Use a type switch:
// *EmailEventData, *ReceivedEmailEventData, *ContactEventData,
// *DomainEventData, or *UnknownEventData for event types this SDK predates.
type WebhookEventData interface{ webhookEventData() }

// WebhookEvent is a verified webhook. Raw holds the exact data JSON.
type WebhookEvent struct {
	Type      string           `json:"type"`
	CreatedAt string           `json:"created_at"`
	Data      WebhookEventData `json:"-"`
	Raw       json.RawMessage  `json:"data"`
}

// Webhook event types.
const (
	EventEmailSent            = "email.sent"
	EventEmailDelivered       = "email.delivered"
	EventEmailDeliveryDelayed = "email.delivery_delayed"
	EventEmailBounced         = "email.bounced"
	EventEmailComplained      = "email.complained"
	EventEmailOpened          = "email.opened"
	EventEmailClicked         = "email.clicked"
	EventEmailFailed          = "email.failed"
	EventEmailScheduled       = "email.scheduled"
	EventEmailCanceled        = "email.canceled"
	EventEmailSuppressed      = "email.suppressed"
	EventEmailReceived        = "email.received"
	EventContactCreated       = "contact.created"
	EventContactUpdated       = "contact.updated"
	EventContactDeleted       = "contact.deleted"
	EventDomainVerified       = "domain.verified"
	EventDomainFailed         = "domain.failed"
)

// EmailEventData is the data of every email.* event except email.received.
// The detail field matching the event type is set (Bounce for email.bounced, ...).
type EmailEventData struct {
	EmailID     string            `json:"email_id"`
	From        string            `json:"from"`
	To          []string          `json:"to"`
	Subject     string            `json:"subject"`
	CreatedAt   string            `json:"created_at"`
	Tags        map[string]string `json:"tags,omitempty"`
	BroadcastID string            `json:"broadcast_id,omitempty"`
	TemplateID  string            `json:"template_id,omitempty"`
	Test        bool              `json:"test,omitempty"`
	Bounce      *struct {
		Type    string `json:"type"`
		SubType string `json:"subType"`
		Message string `json:"message,omitempty"`
	} `json:"bounce,omitempty"`
	Complaint *struct {
		Type string `json:"type,omitempty"`
	} `json:"complaint,omitempty"`
	Open *struct {
		IPAddress string `json:"ipAddress,omitempty"`
		UserAgent string `json:"userAgent,omitempty"`
	} `json:"open,omitempty"`
	Click *struct {
		Link      string `json:"link"`
		IPAddress string `json:"ipAddress,omitempty"`
		UserAgent string `json:"userAgent,omitempty"`
	} `json:"click,omitempty"`
	Delay *struct {
		Type string `json:"type,omitempty"`
	} `json:"delay,omitempty"`
	Failed *struct {
		Reason string `json:"reason,omitempty"`
	} `json:"failed,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Suppressed *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"suppressed,omitempty"`
}

// ReceivedAttachment describes an attachment of a received email.
type ReceivedAttachment struct {
	ID                 string  `json:"id"`
	Filename           string  `json:"filename"`
	ContentType        string  `json:"content_type"`
	ContentDisposition *string `json:"content_disposition"`
	ContentID          *string `json:"content_id"`
}

// ReceivedEmailEventData is the data of email.received.
type ReceivedEmailEventData struct {
	EmailID     string               `json:"email_id"`
	CreatedAt   string               `json:"created_at"`
	From        string               `json:"from"`
	To          []string             `json:"to"`
	CC          []string             `json:"cc"`
	BCC         []string             `json:"bcc"`
	ReceivedFor []string             `json:"received_for"`
	MessageID   *string              `json:"message_id"`
	Subject     string               `json:"subject"`
	Attachments []ReceivedAttachment `json:"attachments"`
}

// ContactEventData is the data of contact.* events.
type ContactEventData struct {
	ID           string  `json:"id"`
	Email        string  `json:"email"`
	FirstName    *string `json:"first_name"`
	LastName     *string `json:"last_name"`
	Unsubscribed bool    `json:"unsubscribed"`
	CreatedAt    string  `json:"created_at"`
}

// DomainEventData is the data of domain.* events.
type DomainEventData struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

// UnknownEventData holds the data of an event type this SDK version predates.
type UnknownEventData map[string]any

func (*EmailEventData) webhookEventData()         {}
func (*ReceivedEmailEventData) webhookEventData() {}
func (*ContactEventData) webhookEventData()       {}
func (*DomainEventData) webhookEventData()        {}
func (*UnknownEventData) webhookEventData()       {}

// WebhooksService verifies webhooks. It needs no network access.
type WebhooksService struct{}

// Verify is VerifyWebhook with the default 5-minute tolerance.
func (*WebhooksService) Verify(payload []byte, headers http.Header, secret string) (*WebhookEvent, error) {
	return VerifyWebhook(payload, headers, secret)
}

// WebhookVerifyOptions overrides the tolerance or the current time (for tests).
type WebhookVerifyOptions struct {
	Tolerance time.Duration
	Now       time.Time
}

// VerifyWebhook checks the Svix-compatible signature of a webhook request and
// returns its typed event. payload must be the raw request body. secret is the
// endpoint's whsec_ signing secret.
func VerifyWebhook(payload []byte, headers http.Header, secret string) (*WebhookEvent, error) {
	return VerifyWebhookWithOptions(payload, headers, secret, WebhookVerifyOptions{})
}

var webhookTimestamp = regexp.MustCompile(`^\d{1,15}$`)

func webhookHeader(headers http.Header, names ...string) string {
	for _, name := range names {
		if value := headers.Get(name); value != "" {
			return value
		}
		for key, values := range headers {
			if strings.EqualFold(key, name) && len(values) > 0 && values[0] != "" {
				return values[0]
			}
		}
	}
	return ""
}

// VerifyWebhookWithOptions is VerifyWebhook with a custom tolerance or clock.
func VerifyWebhookWithOptions(payload []byte, headers http.Header, secret string, options WebhookVerifyOptions) (*WebhookEvent, error) {
	id := webhookHeader(headers, "svix-id", "webhook-id")
	timestamp := webhookHeader(headers, "svix-timestamp", "webhook-timestamp")
	signatures := webhookHeader(headers, "svix-signature", "webhook-signature")
	if id == "" || timestamp == "" || signatures == "" {
		return nil, webhookError("missing svix-id, svix-timestamp or svix-signature header")
	}
	if !webhookTimestamp.MatchString(timestamp) {
		return nil, webhookError("invalid webhook timestamp")
	}
	sentAt, _ := strconv.ParseInt(timestamp, 10, 64)
	now := options.Now
	if now.IsZero() {
		now = time.Now()
	}
	tolerance := options.Tolerance
	if tolerance <= 0 {
		tolerance = WebhookTolerance
	}
	limit := int64(tolerance / time.Second)
	if now.Unix()-sentAt > limit {
		return nil, webhookError("webhook timestamp is too old")
	}
	if sentAt-now.Unix() > limit {
		return nil, webhookError("webhook timestamp is in the future")
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil || len(key) == 0 {
		return nil, webhookError("the webhook signing secret is not valid base64")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + timestamp + "."))
	mac.Write(payload)
	expected := mac.Sum(nil)
	valid := false
	for _, entry := range strings.Split(signatures, " ") {
		version, value, found := strings.Cut(entry, ",")
		if !found || version != "v1" {
			continue
		}
		candidate, err := base64.StdEncoding.DecodeString(value)
		if err == nil && hmac.Equal(candidate, expected) {
			valid = true
		}
	}
	if !valid {
		return nil, webhookError("no matching webhook signature")
	}
	var event WebhookEvent
	if err := json.Unmarshal(payload, &event); err != nil || event.Type == "" || len(event.Raw) == 0 || event.Raw[0] != '{' {
		return nil, webhookError("webhook payload is not a Sooner event")
	}
	var data WebhookEventData
	switch {
	case event.Type == EventEmailReceived:
		data = &ReceivedEmailEventData{}
	case strings.HasPrefix(event.Type, "email."):
		data = &EmailEventData{}
	case strings.HasPrefix(event.Type, "contact."):
		data = &ContactEventData{}
	case strings.HasPrefix(event.Type, "domain."):
		data = &DomainEventData{}
	default:
		data = &UnknownEventData{}
	}
	if err := json.Unmarshal(event.Raw, data); err != nil {
		return nil, webhookError("webhook payload has unexpected data")
	}
	event.Data = data
	return &event, nil
}
