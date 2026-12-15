package sooner

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestReadResponseBoundsAndEOF(t *testing.T) {
	for _, size := range []int64{-1, 0, 5} {
		stream := iotest.DataErrReader(iotest.OneByteReader(strings.NewReader("hello")))
		body, err := readResponse(stream, size)
		if err != nil || string(body) != "hello" {
			t.Fatalf("size %d: %q, %v", size, body, err)
		}
	}
	for _, size := range []int64{1, 7} {
		if _, err := readResponse(strings.NewReader("hello"), size); err != errInconsistentLength {
			t.Fatal("accepted inconsistent length", size, err)
		}
	}
	for _, size := range []int64{-1, maxResponseBytes + 1} {
		if _, err := readResponse(strings.NewReader(strings.Repeat("a", maxResponseBytes+1)), size); err != errResponseTooLarge {
			t.Fatal("accepted oversized response", size, err)
		}
	}
	// Don't ignore a transport failure returned after the expected bytes.
	stream := io.MultiReader(strings.NewReader("hello"), iotest.ErrReader(io.ErrUnexpectedEOF))
	if _, err := readResponse(stream, 5); err != io.ErrUnexpectedEOF {
		t.Fatal("lost transport failure", err)
	}
}

func TestNoSubmissionAfterDeadline(t *testing.T) {
	server, calls := scripted(t, reply(503, `{"name":"internal_server_error"}`))
	c := fastClient(t, server.URL, Options{})
	now := time.Unix(0, 0)
	c.now = func() time.Time { return now }
	c.sleep = func(context.Context, time.Duration) error { now = now.Add(2 * time.Minute); return nil }
	_, err := c.Emails.Send(context.Background(), message, SendOptions{})
	if !IsRetryable(err) || len(calls()) != 1 {
		t.Fatal(err, len(calls()))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	invalid := SendEmail{Template: &Template{Variables: map[string]any{"invalid": make(chan int)}}}
	if _, err := c.Emails.Send(ctx, invalid, SendOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatal("encoded canceled request", err)
	}
	if _, err := c.Emails.Send(context.Background(), message, SendOptions{IdempotencyKey: "   "}); err == nil || len(calls()) != 1 {
		t.Fatal("sent a blank key")
	}
}

func BenchmarkReadResponse(b *testing.B) {
	payload := strings.Repeat("a", 64*1024)
	for _, size := range []int64{-1, int64(len(payload))} {
		name := "unknown"
		if size > 0 {
			name = "known"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := readResponse(strings.NewReader(payload), size); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
