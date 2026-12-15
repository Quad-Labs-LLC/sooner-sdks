package sooner

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type recorded struct {
	at  time.Time
	key string
}

func scripted(t *testing.T, responses ...func(http.ResponseWriter)) (*httptest.Server, func() []recorded) {
	t.Helper()
	var mu sync.Mutex
	var history []recorded
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		history = append(history, recorded{time.Now(), r.Header.Get("Idempotency-Key")})
		index := len(history) - 1
		mu.Unlock()
		if index >= len(responses) {
			index = len(responses) - 1
		}
		responses[index](w)
	}))
	t.Cleanup(server.Close)
	return server, func() []recorded {
		mu.Lock()
		defer mu.Unlock()
		return append([]recorded(nil), history...)
	}
}

func reply(status int, body string, headers ...string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(body))
	}
}

func hangUp(w http.ResponseWriter) {
	connection, _, _ := w.(http.Hijacker).Hijack()
	connection.Close()
}

func fastClient(t *testing.T, url string, options Options) *Client {
	t.Helper()
	options.BaseURL = url
	if options.InitialRetryDelay == 0 {
		options.InitialRetryDelay = time.Millisecond
		options.MaxRetryDelay = 2 * time.Millisecond
	}
	client, err := New(testKey, options)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

var message = SendEmail{From: "a@example.com", To: []string{"b@example.com"}, Subject: "Hi", Text: "Hello"}

func TestRetryAfterIsHonoredWithOneGeneratedKey(t *testing.T) {
	server, calls := scripted(t,
		reply(429, `{"name":"rate_limit_exceeded","message":"Slow down"}`, "Retry-After", "1", "X-Request-Id", "req_1"),
		reply(200, `{"id":"email1"}`))
	client := fastClient(t, server.URL, Options{})
	result, err := client.Emails.Send(context.Background(), message, SendOptions{})
	if err != nil || result.ID != "email1" {
		t.Fatal(result, err)
	}
	if len(calls()) != 2 {
		t.Fatalf("got %d calls", len(calls()))
	}
	first, second := calls()[0], calls()[1]
	if second.at.Sub(first.at) < 950*time.Millisecond {
		t.Fatal("Retry-After was not honored")
	}
	if !strings.HasPrefix(first.key, "sooner-sdk-") || first.key != second.key {
		t.Fatalf("keys %q %q", first.key, second.key)
	}
}

func TestServerErrorsAndDisconnectsRetryWithCallerKey(t *testing.T) {
	server, calls := scripted(t,
		reply(500, `{"name":"internal_server_error","message":"Boom"}`),
		hangUp,
		reply(200, `{"data":[{"id":"email1"}]}`))
	client := fastClient(t, server.URL, Options{})
	if _, err := client.Emails.SendBatch(context.Background(), []SendEmail{message}, SendOptions{IdempotencyKey: "batch-7"}); err != nil {
		t.Fatal(err)
	}
	if len(calls()) != 3 {
		t.Fatalf("got %d calls", len(calls()))
	}
	for _, call := range calls() {
		if call.key != "batch-7" {
			t.Fatalf("key changed: %q", call.key)
		}
	}
}

func TestClientErrorsAreNotRetried(t *testing.T) {
	cases := []struct {
		status int
		name   string
	}{{422, "validation_error"}, {403, "invalid_api_key"}, {429, "daily_quota_exceeded"}, {409, "invalid_idempotent_request"}}
	for _, test := range cases {
		server, calls := scripted(t, reply(test.status, `{"name":"`+test.name+`","message":"No"}`, "Retry-After", "1"))
		client := fastClient(t, server.URL, Options{})
		_, err := client.Emails.Send(context.Background(), message, SendOptions{})
		var apiError *APIError
		if !errors.As(err, &apiError) || apiError.Name != test.name || apiError.Retryable || IsRetryable(err) {
			t.Fatalf("%s: %v", test.name, err)
		}
		if len(calls()) != 1 {
			t.Fatalf("%s retried", test.name)
		}
	}
}

func TestRetriesStopAtMaxRetries(t *testing.T) {
	server, calls := scripted(t, reply(503, `{"name":"internal_server_error","message":"Busy"}`, "X-Request-Id", "req_9"))
	client := fastClient(t, server.URL, Options{MaxRetries: 3})
	_, err := client.Emails.Get(context.Background(), "email1")
	var apiError *APIError
	if !errors.As(err, &apiError) || !apiError.Retryable || apiError.StatusCode != 503 || apiError.RequestID != "req_9" {
		t.Fatal(err)
	}
	if len(calls()) != 4 {
		t.Fatalf("got %d calls", len(calls()))
	}
	disabled, calls := scripted(t, reply(503, `{"name":"internal_server_error","message":"Busy"}`))
	client = fastClient(t, disabled.URL, Options{MaxRetries: -1})
	client.Emails.Get(context.Background(), "email1")
	if len(calls()) != 1 {
		t.Fatal("retried with retries disabled")
	}
}

func TestCancelIsOnlyRetriedWhenRefused(t *testing.T) {
	for _, failure := range []func(http.ResponseWriter){reply(500, `{"name":"internal_server_error","message":"Boom"}`), hangUp} {
		server, calls := scripted(t, failure, reply(200, `{"object":"email","id":"email1"}`))
		client := fastClient(t, server.URL, Options{})
		if _, err := client.Emails.Cancel(context.Background(), "email1"); err == nil {
			t.Fatal("expected failure")
		}
		if len(calls()) != 1 {
			t.Fatal("uncertain cancel was replayed")
		}
	}
	server, calls := scripted(t,
		reply(429, `{"name":"rate_limit_exceeded","message":"Slow"}`, "Retry-After", "0"),
		reply(200, `{"object":"email","id":"email1"}`))
	client := fastClient(t, server.URL, Options{})
	if _, err := client.Emails.Cancel(context.Background(), "email1"); err != nil || len(calls()) != 2 {
		t.Fatal(err, len(calls()))
	}
}

func TestLongRetryAfterAndCancellation(t *testing.T) {
	server, calls := scripted(t, reply(429, `{"name":"rate_limit_exceeded","message":"Slow"}`, "Retry-After", "3600"))
	client := fastClient(t, server.URL, Options{})
	_, err := client.Emails.Get(context.Background(), "email1")
	var apiError *APIError
	if !errors.As(err, &apiError) || apiError.RetryAfter != "3600" || len(calls()) != 1 {
		t.Fatal("long Retry-After should be returned", err)
	}

	slow, calls := scripted(t, reply(503, `{"name":"internal_server_error","message":"Busy"}`))
	client = fastClient(t, slow.URL, Options{InitialRetryDelay: 10 * time.Second, MaxRetryDelay: 10 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err = client.Emails.Get(ctx, "email1")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 2*time.Second || len(calls()) != 1 {
		t.Fatal("cancellation did not stop backoff", err)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Unix(4, 0)
	if delay, ok := ParseRetryAfter("2", now); !ok || delay != 2*time.Second {
		t.Fatal(delay)
	}
	if delay, ok := ParseRetryAfter(time.Unix(10, 0).UTC().Format(http.TimeFormat), now); !ok || delay != 6*time.Second {
		t.Fatal(delay)
	}
	for _, value := range []string{"", "soon", "Inf", "1e9", "-1"} {
		if _, ok := ParseRetryAfter(value, now); ok {
			t.Fatalf("accepted %q", value)
		}
	}
}

func TestErrorsCarryTheIdempotencyKeySent(t *testing.T) {
	server, calls := scripted(t, reply(503, `{"name":"internal_server_error","message":"Busy"}`))
	client := fastClient(t, server.URL, Options{})
	_, err := client.Emails.Send(context.Background(), message, SendOptions{})
	var apiError *APIError
	if !errors.As(err, &apiError) || !apiError.Retryable || len(calls()) != 3 {
		t.Fatal(err, len(calls()))
	}
	if !strings.HasPrefix(apiError.IdempotencyKey, "sooner-sdk-") || apiError.IdempotencyKey != calls()[0].key {
		t.Fatalf("key %q, sent %q", apiError.IdempotencyKey, calls()[0].key)
	}

	dropped, _ := scripted(t, hangUp)
	client = fastClient(t, dropped.URL, Options{})
	_, err = client.Emails.Send(context.Background(), message, SendOptions{IdempotencyKey: "order-9"})
	var transport *TransportError
	if !errors.As(err, &transport) || transport.IdempotencyKey != "order-9" || !strings.Contains(err.Error(), "IdempotencyKey") {
		t.Fatal(err)
	}
	client = fastClient(t, dropped.URL, Options{MaxRetries: -1})
	_, err = client.Emails.Send(context.Background(), message, SendOptions{})
	if !errors.As(err, &transport) || transport.IdempotencyKey != "" || !strings.Contains(err.Error(), "no idempotency key was sent") {
		t.Fatal(err)
	}
}

func TestRetryAfterAboveTenSecondsIsReturnedRetryable(t *testing.T) {
	server, calls := scripted(t, reply(429, `{"name":"rate_limit_exceeded","message":"Slow"}`, "Retry-After", "11"))
	client := fastClient(t, server.URL, Options{})
	started := time.Now()
	_, err := client.Emails.Send(context.Background(), message, SendOptions{})
	var apiError *APIError
	if !errors.As(err, &apiError) || !apiError.Retryable || apiError.RetryAfter != "11" || apiError.IdempotencyKey == "" {
		t.Fatal(err)
	}
	if len(calls()) != 1 || time.Since(started) > time.Second {
		t.Fatal("waited for a long Retry-After")
	}
}

func TestTotalTimeoutBoundsRetries(t *testing.T) {
	server, calls := scripted(t, reply(503, `{"name":"internal_server_error","message":"Busy"}`, "Retry-After", "4"))
	client := fastClient(t, server.URL, Options{MaxRetries: 10, TotalTimeout: 10 * time.Second})
	now := time.Unix(0, 0)
	var waits []time.Duration
	client.now = func() time.Time { return now }
	client.sleep = func(_ context.Context, delay time.Duration) error {
		waits = append(waits, delay)
		now = now.Add(delay)
		return nil
	}
	_, err := client.Emails.Get(context.Background(), "email1")
	if !IsRetryable(err) || len(calls()) != 3 || len(waits) != 2 {
		t.Fatal(err, len(calls()), waits)
	}
	if _, err := New(testKey, Options{TotalTimeout: -time.Second}); err == nil {
		t.Fatal("accepted a negative TotalTimeout")
	}
}
