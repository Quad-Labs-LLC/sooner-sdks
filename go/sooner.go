// Package sooner provides a typed client for the Sooner email API.
package sooner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const DefaultBaseURL = "https://api.sooner.dev"

// Version is the SDK version sent in the User-Agent header.
const Version = "0.2.0"
const maxResponseBytes = 4 * 1024 * 1024

var validAPIKey = regexp.MustCompile(`^sn_[A-Za-z0-9_-]{16,200}$`)

const (
	// DefaultMaxRetries is the number of retries after the first attempt.
	DefaultMaxRetries        = 2
	defaultInitialRetryDelay = 500 * time.Millisecond
	defaultMaxRetryDelay     = 8 * time.Second
	// DefaultTotalTimeout bounds one call across all of its retries.
	DefaultTotalTimeout = time.Minute
	// MaxRetryAfter is the longest Retry-After the SDK waits out. A longer one
	// is returned to the caller at once, still Retryable, with RetryAfter set.
	MaxRetryAfter = 10 * time.Second
)

// Options configures a client. HTTPClient is copied so its redirect policy is
// never changed. Redirects are always rejected to protect the project API key.
type Options struct {
	BaseURL string
	// Timeout applies to each attempt. Default 30 seconds.
	Timeout    time.Duration
	HTTPClient *http.Client
	// MaxRetries is how many times network errors, 429 and 5xx responses are
	// retried. Zero uses DefaultMaxRetries; a negative value disables retries.
	MaxRetries int
	// InitialRetryDelay and MaxRetryDelay bound the exponential backoff with
	// full jitter. Defaults are 500ms and 8s. Retry-After takes precedence.
	InitialRetryDelay time.Duration
	MaxRetryDelay     time.Duration
	// TotalTimeout bounds one call across retries. Default 60 seconds. No retry
	// starts once it would end past this budget, and retried attempts are cut
	// short to fit it. The first attempt always gets the full Timeout. A
	// shorter caller context wins.
	TotalTimeout time.Duration
}

type Client struct {
	Emails   *EmailsService
	Webhooks *WebhooksService
	baseURL  string
	apiKey   string
	http     *http.Client
	timeout  time.Duration
	total    time.Duration
	retries  int
	initial  time.Duration
	maximum  time.Duration
	sleep    func(context.Context, time.Duration) error
	now      func() time.Time
}

type EmailsService struct{ client *Client }

// TransportError safely reports request failures without exposing transport
// diagnostics. Is supports errors.Is for context cancellation and deadlines.
// Code is "timeout", "aborted", "network_error" or "invalid_response".
type TransportError struct {
	Code      string
	Retryable bool
	// IdempotencyKey is the key the call sent (yours, or the one the SDK
	// generated), or empty when none was sent. Retry an uncertain send with it
	// and the same payload.
	IdempotencyKey string
	message        string
	cause          error
}

func (e *TransportError) Error() string        { return e.message }
func (e *TransportError) Is(target error) bool { return errors.Is(e.cause, target) }
func (e *TransportError) GoString() string     { return e.Error() }

func transportError(message string, cause error) *TransportError {
	code := "network_error"
	switch {
	case errors.Is(cause, context.Canceled):
		code = "aborted"
	case errors.Is(cause, context.DeadlineExceeded):
		code = "timeout"
	default:
		var netError net.Error
		if errors.As(cause, &netError) && netError.Timeout() {
			code = "timeout"
		}
	}
	return &TransportError{Code: code, Retryable: code != "aborted", message: message, cause: cause}
}

// IsRetryable reports whether sending the same request again, with the same
// idempotency key, may succeed.
func IsRetryable(err error) bool {
	var apiError *APIError
	if errors.As(err, &apiError) {
		return apiError.Retryable
	}
	var transport *TransportError
	return errors.As(err, &transport) && transport.Retryable
}

func (c *Client) String() string {
	return fmt.Sprintf("sooner.Client{BaseURL: %q}", c.baseURL)
}

// GoString keeps the API key out of client values formatted with %#v.
func (c *Client) GoString() string { return c.String() }

// APIError contains a non-success API response. Name and Code hold the API's
// Resend-compatible error name. RetryAfter preserves either form of the
// Retry-After HTTP header. Retryable is true for transient failures (429 rate
// limits, in-progress idempotent requests, 408 and 5xx).
type APIError struct {
	StatusCode int
	Code       string
	Name       string
	Message    string
	RetryAfter string
	RequestID  string
	Retryable  bool
	// IdempotencyKey is the key the call sent (yours, or the one the SDK
	// generated), or empty when none was sent.
	IdempotencyKey string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("sooner: %s (%d): %s", e.Code, e.StatusCode, e.Message)
}

// New creates a client with a 30-second deadline per attempt by default. API
// keys and origins are fixed per client. Network errors, 429 and 5xx responses
// are retried with exponential backoff and full jitter, honoring Retry-After.
// Sends and batches are retried only with an idempotency key, which is
// generated when SendOptions leaves it empty. Cancel and reschedule are retried
// only when the API refused them before doing any work (429 or 409).
func New(apiKey string, options Options) (*Client, error) {
	if !validAPIKey.MatchString(apiKey) {
		return nil, errors.New("sooner: a native sn_ project API key is required")
	}
	base := options.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("sooner: base URL must be an HTTPS origin or loopback HTTP origin")
	}
	ip := net.ParseIP(u.Hostname())
	loopback := u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return nil, errors.New("sooner: base URL must be an HTTPS origin or loopback HTTP origin")
	}
	if options.Timeout < 0 {
		return nil, errors.New("sooner: timeout must be positive")
	}
	timeout := options.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	h := http.Client{}
	if options.HTTPClient != nil {
		h = *options.HTTPClient
	}
	h.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	retries := options.MaxRetries
	if retries == 0 {
		retries = DefaultMaxRetries
	} else if retries < 0 {
		retries = 0
	} else if retries > 10 {
		return nil, errors.New("sooner: MaxRetries must be at most 10")
	}
	initial, maximum := options.InitialRetryDelay, options.MaxRetryDelay
	if initial < 0 || maximum < 0 {
		return nil, errors.New("sooner: retry delays must not be negative")
	}
	if initial == 0 {
		initial = defaultInitialRetryDelay
	}
	if maximum == 0 {
		maximum = defaultMaxRetryDelay
	}
	if options.TotalTimeout < 0 {
		return nil, errors.New("sooner: TotalTimeout must not be negative")
	}
	total := options.TotalTimeout
	if total == 0 {
		total = DefaultTotalTimeout
	}
	c := &Client{baseURL: strings.TrimSuffix(base, "/"), apiKey: apiKey, http: &h, timeout: timeout, total: total,
		retries: retries, initial: initial, maximum: maximum, sleep: sleepContext, now: time.Now}
	c.Emails = &EmailsService{client: c}
	c.Webhooks = &WebhooksService{}
	return c, nil
}

type Tag struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Content is base64 data. Path is a public attachment URL.
type Attachment struct {
	Filename    string `json:"filename,omitempty"`
	Content     string `json:"content,omitempty"`
	Path        string `json:"path,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	ContentID   string `json:"content_id,omitempty"`
}

type Template struct {
	ID        string         `json:"id"`
	Variables map[string]any `json:"variables,omitempty"`
}

// SendEmail uses the API's canonical snake_case field names on the wire.
// Template variables support string and numeric values.
type SendEmail struct {
	From        string            `json:"from,omitempty"`
	To          []string          `json:"to"`
	Subject     string            `json:"subject,omitempty"`
	HTML        string            `json:"html,omitempty"`
	Text        string            `json:"text,omitempty"`
	CC          []string          `json:"cc,omitempty"`
	BCC         []string          `json:"bcc,omitempty"`
	ReplyTo     []string          `json:"reply_to,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Tags        []Tag             `json:"tags,omitempty"`
	Attachments []Attachment      `json:"attachments,omitempty"`
	Template    *Template         `json:"template,omitempty"`
	ScheduledAt string            `json:"scheduled_at,omitempty"`
	TopicID     string            `json:"topic_id,omitempty"`
}

// SendOptions sets the idempotency key. When it is empty and retries are on,
// the SDK generates one per call so its own retries cannot send twice.
type SendOptions struct {
	IdempotencyKey string
}

type EmailID struct {
	ID     string `json:"id"`
	Object string `json:"object,omitempty"`
}

type BatchResult struct {
	Data []EmailID `json:"data"`
}

type Email struct {
	Object      string   `json:"object"`
	ID          string   `json:"id"`
	From        string   `json:"from"`
	To          []string `json:"to"`
	CC          []string `json:"cc"`
	BCC         []string `json:"bcc"`
	ReplyTo     []string `json:"reply_to"`
	Subject     string   `json:"subject"`
	HTML        *string  `json:"html"`
	Text        *string  `json:"text"`
	Tags        []Tag    `json:"tags"`
	CreatedAt   string   `json:"created_at"`
	ScheduledAt *string  `json:"scheduled_at"`
	LastEvent   string   `json:"last_event"`
	Status      string   `json:"status"`
	Error       string   `json:"error,omitempty"`
}

type EmailList struct {
	Object  string  `json:"object"`
	Data    []Email `json:"data"`
	HasMore bool    `json:"has_more"`
}

type ListOptions struct {
	Limit int
	After string
}

func (e *EmailsService) Send(ctx context.Context, email SendEmail, options SendOptions) (*EmailID, error) {
	var result EmailID
	err := e.client.request(ctx, http.MethodPost, "/emails", email, e.client.sendKey(options.IdempotencyKey), &result)
	return &result, err
}

func (e *EmailsService) SendBatch(ctx context.Context, emails []SendEmail, options SendOptions) (*BatchResult, error) {
	if len(emails) == 0 || len(emails) > 100 {
		return nil, errors.New("sooner: batch must contain 1 to 100 emails")
	}
	for _, email := range emails {
		if len(email.Attachments) > 0 || email.ScheduledAt != "" {
			return nil, errors.New("sooner: batch emails cannot include attachments or scheduled_at")
		}
	}
	var result BatchResult
	err := e.client.request(ctx, http.MethodPost, "/emails/batch", emails, e.client.sendKey(options.IdempotencyKey), &result)
	return &result, err
}

func (e *EmailsService) List(ctx context.Context, options ListOptions) (*EmailList, error) {
	params := url.Values{}
	if options.Limit != 0 {
		if options.Limit < 1 || options.Limit > 100 {
			return nil, errors.New("sooner: limit must be between 1 and 100")
		}
		params.Set("limit", strconv.Itoa(options.Limit))
	}
	if options.After != "" {
		if _, err := emailPath(options.After); err != nil {
			return nil, err
		}
		params.Set("after", options.After)
	}
	path := "/emails"
	if len(params) > 0 {
		path += "?" + params.Encode()
	}
	var result EmailList
	err := e.client.request(ctx, http.MethodGet, path, nil, "", &result)
	return &result, err
}

func (e *EmailsService) Get(ctx context.Context, id string) (*Email, error) {
	path, err := emailPath(id)
	if err != nil {
		return nil, err
	}
	var result Email
	err = e.client.request(ctx, http.MethodGet, path, nil, "", &result)
	return &result, err
}

func (e *EmailsService) Reschedule(ctx context.Context, id, scheduledAt string) (*EmailID, error) {
	path, err := emailPath(id)
	if err != nil {
		return nil, err
	}
	var result EmailID
	err = e.client.request(ctx, http.MethodPatch, path, struct {
		ScheduledAt string `json:"scheduled_at"`
	}{scheduledAt}, "", &result)
	return &result, err
}

func (e *EmailsService) Cancel(ctx context.Context, id string) (*EmailID, error) {
	path, err := emailPath(id)
	if err != nil {
		return nil, err
	}
	var result EmailID
	err = e.client.request(ctx, http.MethodPost, path+"/cancel", nil, "", &result)
	return &result, err
}

var validID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func emailPath(id string) (string, error) {
	if !validID.MatchString(id) {
		return "", errors.New("sooner: invalid email ID")
	}
	return "/emails/" + url.PathEscape(id), nil
}

func (c *Client) sendKey(key string) string {
	if key != "" || c.retries == 0 {
		return key
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return ""
	}
	return "sooner-sdk-" + hex.EncodeToString(random[:])
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

var retryAfterSeconds = regexp.MustCompile(`^\d+(\.\d+)?$`)

// ParseRetryAfter converts a Retry-After header (delta seconds or HTTP date).
func ParseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if retryAfterSeconds.MatchString(value) {
		seconds, err := strconv.ParseFloat(value, 64)
		if err == nil && seconds < 1e9 {
			return time.Duration(seconds * float64(time.Second)), true
		}
		return 0, false
	}
	if date, err := http.ParseTime(value); err == nil {
		if delay := date.Sub(now); delay > 0 {
			return delay, true
		}
		return 0, true
	}
	return 0, false
}

func transientStatus(status int, name string) bool {
	switch {
	case status == http.StatusTooManyRequests:
		return name != "daily_quota_exceeded" && name != "monthly_quota_exceeded"
	case status == http.StatusConflict:
		return name == "concurrent_idempotent_requests"
	default:
		return status == http.StatusRequestTimeout || status >= 500
	}
}

func (c *Client) backoff(retry int) time.Duration {
	ceiling := c.initial << retry
	if ceiling > c.maximum || ceiling <= 0 {
		ceiling = c.maximum
	}
	if ceiling <= 0 {
		return 0
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(ceiling)))
	if err != nil {
		return ceiling / 2
	}
	return time.Duration(n.Int64())
}

func (c *Client) request(ctx context.Context, method, path string, body any, key string, result any) error {
	if key != "" && (len(key) > 256 || strings.TrimSpace(key) == "" || strings.ContainsAny(key, "\r\n")) {
		return errors.New("sooner: invalid idempotency key")
	}
	if err := ctx.Err(); err != nil {
		return withKey(transportError("sooner: canceled before sending request", err), key)
	}
	var data []byte
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return &TransportError{Code: "invalid_request", message: "sooner: could not encode request", cause: err}
		}
		data = encoded
	}
	// Without a key, a POST or PATCH that may have reached the API is never repeated.
	replaySafe := method == http.MethodGet || key != ""
	deadline := c.now().Add(c.total)
	for attempt := 0; ; attempt++ {
		timeout := c.timeout
		if attempt > 0 {
			if remaining := deadline.Sub(c.now()); remaining < timeout {
				timeout = max(remaining, time.Millisecond)
			}
		}
		err := withKey(c.attempt(ctx, method, path, data, body != nil, key, result, timeout), key)
		if err == nil || attempt >= c.retries || !IsRetryable(err) || ctx.Err() != nil {
			return err
		}
		var delay time.Duration
		var apiError *APIError
		if errors.As(err, &apiError) {
			refused := apiError.StatusCode == http.StatusTooManyRequests || apiError.StatusCode == http.StatusConflict
			if !replaySafe && !refused {
				return err
			}
			retryAfter, ok := ParseRetryAfter(apiError.RetryAfter, c.now())
			if ok && retryAfter > MaxRetryAfter {
				return err
			}
			if ok {
				delay = retryAfter
			} else {
				delay = c.backoff(attempt)
			}
		} else {
			if !replaySafe {
				return err
			}
			delay = c.backoff(attempt)
		}
		// Leave room for the retry itself; otherwise hand the last error back now.
		if !c.now().Add(delay).Before(deadline) {
			return err
		}
		if sleepErr := c.sleep(ctx, delay); sleepErr != nil {
			return withKey(transportError("sooner: request canceled while waiting to retry", sleepErr), key)
		}
		if !c.now().Before(deadline) {
			return err
		}
	}
}

// withKey records the idempotency key a call sent on the error it returns.
func withKey(err error, key string) error {
	if err == nil || key == "" {
		return err
	}
	var apiError *APIError
	if errors.As(err, &apiError) {
		apiError.IdempotencyKey = key
	}
	var transport *TransportError
	if errors.As(err, &transport) {
		transport.IdempotencyKey = key
	}
	return err
}

// uncertain describes what to do after a write may or may not have been accepted.
func uncertain(prefix, key string) string {
	if key != "" {
		return prefix + ", a write may have been accepted; retry with the same payload and the error's IdempotencyKey"
	}
	return prefix + ", a write may have been accepted; no idempotency key was sent, so check the outcome before retrying"
}

var errResponseTooLarge = errors.New("sooner: response exceeded 4 MiB")
var errInconsistentLength = errors.New("sooner: inconsistent response length")

// Known lengths need only one allocation, including a byte to verify EOF. Read
// to EOF even for small responses so the transport can reuse the connection.
func readResponse(body io.Reader, size int64) ([]byte, error) {
	if size <= 0 {
		// Uncompressed sizes are unknown for transparent gzip and chunked bodies.
		data, err := io.ReadAll(io.LimitReader(body, maxResponseBytes+1))
		if len(data) > maxResponseBytes {
			return nil, errResponseTooLarge
		}
		return data, err
	}
	if size > maxResponseBytes {
		return nil, errResponseTooLarge
	}
	buf := make([]byte, size+1)
	for offset := 0; offset < len(buf); {
		n, err := body.Read(buf[offset:])
		offset += n
		if err == io.EOF {
			if offset == int(size) {
				return buf[:offset], nil
			}
			return nil, errInconsistentLength
		}
		if err != nil {
			return nil, err
		}
	}
	return nil, errInconsistentLength
}

func (c *Client) attempt(ctx context.Context, method, path string, data []byte, hasBody bool, key string, result any, timeout time.Duration) error {
	var payload io.Reader
	if hasBody {
		payload = bytes.NewReader(data)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, payload)
	if err != nil {
		return &TransportError{Code: "invalid_request", message: "sooner: could not create request", cause: err}
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "sooner-go/"+Version)
	if hasBody {
		req.Header.Set("Content-Type", "application/json")
		// The default transport can replay bodies on a stale connection when
		// GetBody is set. Retries are decided here, with idempotency in mind.
		req.GetBody = nil
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	response, err := c.http.Do(req)
	if err != nil {
		return transportError(uncertain("sooner: request failed", key), err)
	}
	defer response.Body.Close()
	body, err := readResponse(response.Body, response.ContentLength)
	if err != nil {
		if err == errResponseTooLarge || err == errInconsistentLength {
			return &TransportError{Code: "invalid_response", message: err.Error()}
		}
		return transportError(uncertain("sooner: could not read response", key), err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		redact := func(value string) string { return strings.ReplaceAll(value, c.apiKey, "[redacted]") }
		requestID := response.Header.Get("X-Request-Id")
		if requestID == "" {
			requestID = response.Header.Get("Request-Id")
		}
		var failure struct {
			Name    string `json:"name"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &failure)
		if failure.Name == "" {
			failure.Name = "http_error"
		}
		if failure.Message == "" {
			failure.Message = http.StatusText(response.StatusCode)
		}
		name := redact(failure.Name)
		return &APIError{StatusCode: response.StatusCode, Code: name, Name: name, Message: redact(failure.Message),
			RetryAfter: redact(response.Header.Get("Retry-After")), RequestID: redact(requestID),
			Retryable: transientStatus(response.StatusCode, failure.Name)}
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return &TransportError{Code: "invalid_response", message: "sooner: expected a JSON object, a write outcome may be unknown"}
	}
	if err := json.Unmarshal(body, result); err != nil {
		return &TransportError{Code: "invalid_response", message: "sooner: invalid API response, a write outcome may be unknown", cause: err}
	}
	return nil
}
