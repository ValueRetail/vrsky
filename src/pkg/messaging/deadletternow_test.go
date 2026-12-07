package messaging

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Tests for #825: an error that asks to be dead-lettered now.

// nowErr asks for the DLQ when now is set, as sdk.DeadLetter's error does.
type nowErr struct {
	msg string
	now bool
}

func (e *nowErr) Error() string       { return e.msg }
func (e *nowErr) DeadLetterNow() bool { return e.now }

// multi is a multi-error with nil children, which errors.Join never builds.
type multi []error

func (m multi) Error() string   { return "multi" }
func (m multi) Unwrap() []error { return m }

func TestIsDeadLetterNow(t *testing.T) {
	dl := &nowErr{msg: "node has no url", now: true}
	var typedNil *url.Error
	var typedNilNow *nowErr
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain error", errors.New("target down"), false},
		{"asks", dl, true},
		{"has the method but says no", &nowErr{msg: "x"}, false},
		{"wrapped", fmt.Errorf("node a: %w", dl), true},
		{"wrapped twice", fmt.Errorf("deliver: %w", fmt.Errorf("node a: %w", dl)), true},
		{"a retry delay next to it in the chain", fmt.Errorf("x: %w", delayErr{time.Second}), false},
		{"join, every branch asks", errors.Join(dl, fmt.Errorf("node b: %w", &nowErr{msg: "401", now: true})), true},
		{"join, one branch does not ask", errors.Join(dl, errors.New("upstream 503")), false},
		{"join of one", errors.Join(dl), true},
		{"wrapped join", fmt.Errorf("deliver: %w", errors.Join(dl, dl)), true},
		{"nil children are skipped", multi{nil, dl, nil}, true},
		{"only nil children", multi{nil, nil}, false},
		{"no children", multi{}, false},
		// A typed nil panics in Unwrap or in the method: it ends the chain,
		// as in retryHint (#819 review).
		{"typed nil", typedNil, false},
		{"typed nil asker", typedNilNow, false},
		{"wrapped typed nil", fmt.Errorf("x: %w", typedNil), false},
		{"join with a typed nil", errors.Join(dl, typedNil), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsDeadLetterNow(tt.err); got != tt.want {
				t.Errorf("IsDeadLetterNow(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// A dead-letter-now error goes to the DLQ on the delivery that returned it:
// one attempt, the DLQ copy says so, the message is acked (so its heartbeat
// has stopped and its connection's next message runs), and it never enters
// the delayed set. Both the serial and the concurrent loop are checked.
func TestDeadLetterNow(t *testing.T) {
	ms := time.Millisecond
	for _, concurrency := range []int{1, 4} {
		t.Run(fmt.Sprintf("concurrency %d", concurrency), func(t *testing.T) {
			_, js, cleanup := startServer(t)
			defer cleanup()
			durable := fmt.Sprintf("dead-letter-now-%d", concurrency)
			conn := fmt.Sprintf("dl-now-%d", concurrency)
			opts := stopOpts(durable, conn, 32)
			opts.Concurrency = concurrency
			// Short steps: a retried message would be back within the wait
			// below, five times over.
			opts.Backoff = []time.Duration{50 * ms, 50 * ms, 50 * ms, 50 * ms}
			// Under the 50 ms ack wait, so a message waiting in its lane on a
			// slow runner is not redelivered.
			opts.HeartbeatInterval = 10 * ms
			var mu sync.Mutex
			calls := map[string]int{}
			sub, err := Subscribe(js, opts, func(_ context.Context, m *nats.Msg) error {
				mu.Lock()
				calls[string(m.Data)]++
				mu.Unlock()
				if strings.HasPrefix(string(m.Data), "now") {
					return fmt.Errorf("deliver: %w", &nowErr{msg: "http node has no url", now: true})
				}
				return nil
			})
			if err != nil {
				t.Fatalf("Subscribe: %v", err)
			}
			dlqBefore := testutil.ToFloat64(dlqCount.WithLabelValues(conn, durable))
			for _, body := range []string{"now-1", "after-1", "now-2", "after-2"} {
				if err := publishStop(js, conn, body+"-"+durable, body); err != nil {
					t.Fatalf("publish: %v", err)
				}
			}
			waitFor(t, func() bool { return dlqMsgs(t, js) == 2 }, 5*time.Second)
			time.Sleep(500 * ms) // a retried message would come back meanwhile
			ci := waitSettled(t, js, durable)
			timedStop(t, sub.Stop)

			mu.Lock()
			for body, n := range calls {
				if n != 1 {
					t.Errorf("%s handled %d times, want 1", body, n)
				}
			}
			if len(calls) != 4 {
				t.Errorf("handled %v, want each of the four messages once", calls)
			}
			mu.Unlock()
			if ci.NumRedelivered != 0 {
				t.Errorf("%d messages redelivered, want 0", ci.NumRedelivered)
			}
			if n := dlqMsgs(t, js); n != 2 {
				t.Errorf("the DLQ holds %d messages, want 2", n)
			}
			m, err := js.GetLastMsg(DLQStreamName, DLQSubject("tenant-stop", conn))
			if err != nil {
				t.Fatalf("DLQ last message: %v", err)
			}
			for h, want := range map[string]string{
				"X-Vrsky-Delivered":  "1",
				"X-Vrsky-Last-Error": "deliver: http node has no url",
				"X-Vrsky-Worker":     durable,
			} {
				if got := m.Header.Get(h); got != want {
					t.Errorf("%s = %q, want %q", h, got, want)
				}
			}
			if got := testutil.ToFloat64(dlqCount.WithLabelValues(conn, durable)) - dlqBefore; got != 2 {
				t.Errorf("vrsky_dlq_messages_total went up by %v, want 2", got)
			}
			if n := sub.delayed.len(); n != 0 {
				t.Errorf("%d messages counted as waiting out a retry delay, want 0", n)
			}
		})
	}
}

// refusingJS refuses the first refuse DLQ publishes.
type refusingJS struct {
	nats.JetStreamContext
	refuse       int32
	dlqPublishes atomic.Int32
}

func (r *refusingJS) PublishMsg(m *nats.Msg, opts ...nats.PubOpt) (*nats.PubAck, error) {
	if strings.HasPrefix(m.Subject, "vrsky.dlq.") && r.dlqPublishes.Add(1) <= r.refuse {
		return nil, errBlip
	}
	return r.JetStreamContext.PublishMsg(m, opts...)
}

// A dead-letter-now message whose DLQ copy fails every try is not at
// MaxDeliver, so it is retried on the backoff rather than left unacked, and
// not counted as stranded: the next attempt copies it.
func TestDeadLetterNowFallsBackToRetry(t *testing.T) {
	ms := time.Millisecond
	_, js, cleanup := startServer(t)
	defer cleanup()
	const durable, conn = "dead-letter-now-refused", "dl-now-refused"
	r := &refusingJS{JetStreamContext: js, refuse: DLQPublishAttempts}
	opts := stopOpts(durable, conn, 32)
	opts.Backoff = []time.Duration{50 * ms, 50 * ms, 50 * ms, 50 * ms}
	opts.HeartbeatInterval = 10 * ms // the DLQ tries outlast the 50 ms ack wait
	var attempts atomic.Int32
	sub, err := Subscribe(r, opts, func(context.Context, *nats.Msg) error {
		attempts.Add(1)
		return &nowErr{msg: "kafka node has no brokers or topic", now: true}
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Stop()
	failedBefore := testutil.ToFloat64(dlqPublishFailedCount.WithLabelValues(conn, durable))
	if err := publishStop(js, conn, "refused-1", "x"); err != nil {
		t.Fatalf("publish: %v", err)
	}
	// Three refused tries take 2.5 s, then the 50 ms step.
	waitFor(t, func() bool { return dlqMsgs(t, js) == 1 }, 8*time.Second)
	time.Sleep(300 * ms)
	if n := attempts.Load(); n != 2 {
		t.Errorf("delivered %d times, want 2: refused copy, then a retry that copied it", n)
	}
	m, err := js.GetLastMsg(DLQStreamName, DLQSubject("tenant-stop", conn))
	if err != nil {
		t.Fatalf("DLQ last message: %v", err)
	}
	if got := m.Header.Get("X-Vrsky-Delivered"); got != "2" {
		t.Errorf("X-Vrsky-Delivered = %q, want 2", got)
	}
	if got := testutil.ToFloat64(dlqPublishFailedCount.WithLabelValues(conn, durable)) - failedBefore; got != 0 {
		t.Errorf("vrsky_dlq_publish_failed_total went up by %v, want 0: the message was retried", got)
	}
	if n := r.dlqPublishes.Load(); n != DLQPublishAttempts+1 {
		t.Errorf("%d DLQ publishes, want %d", n, DLQPublishAttempts+1)
	}
}
