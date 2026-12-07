package messaging

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// A handler error holding a typed nil (a nil *url.Error returned as an
// error) panics in Error or Unwrap. The dead-letter path builds the header
// with safeurl.TenantText and logs safeurl.Detail outside runHandler's
// recover, so a panic there would crash the worker on every redelivery, for
// every tenant on it (#819 review). The message must reach the DLQ instead.
func TestDeadLetter_TypedNilErrorDoesNotCrash(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"wrapped nil *url.Error", fmt.Errorf("connector bug: %w", (*url.Error)(nil)), "connector bug: <nil>"},
		{"nil *url.Error in a join", errors.Join(errors.New("first"), (*url.Error)(nil)), "request failed"},
		{"url error around a nil *net.OpError", fmt.Errorf("x: %w", &url.Error{Op: "Get", URL: "https://h/p?k=s3cr3t", Err: (*net.OpError)(nil)}), "x: request failed"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, js, cleanup := startServer(t)
			defer cleanup()
			var attempts int32
			sub, err := Subscribe(js, SubscriberOpts{
				DurableName: fmt.Sprintf("test-typed-nil-%d", i),
				AckWait:     300 * time.Millisecond,
				Backoff:     []time.Duration{20 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond},
			}, func(context.Context, *nats.Msg) error {
				atomic.AddInt32(&attempts, 1)
				return tt.err
			})
			if err != nil {
				t.Fatalf("Subscribe: %v", err)
			}
			defer sub.Stop()
			if err := NewPublisher(js).Publish(context.Background(), "tenant-n", "conn-n", "m-1", []byte("x")); err != nil {
				t.Fatalf("publish: %v", err)
			}
			subj := DLQSubject("tenant-n", "conn-n")
			var last *nats.RawStreamMsg
			waitFor(t, func() bool {
				m, err := js.GetLastMsg(DLQStreamName, subj)
				if err != nil {
					return false
				}
				last = m
				return true
			}, 15*time.Second)
			if got := last.Header.Get("X-Vrsky-Last-Error"); got != tt.want {
				t.Errorf("X-Vrsky-Last-Error = %q, want %q", got, tt.want)
			}
		})
	}
}
