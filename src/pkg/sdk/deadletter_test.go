package sdk_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/messaging"
	"github.com/ValueRetail/vrsky/pkg/sdk"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// #825: sdk.DeadLetter sends a message to the DLQ on the attempt that
// returned it, through the real runner and subscriber on the embedded server.
// sdk.Permanent still wins (dropped and counted), and anything else is
// retried until the attempts run out, as before.
func TestProducer_DeadLetterGoesToTheDLQAtOnce(t *testing.T) {
	cause := errors.New("http node has no url; set it on the node")
	const ms = time.Millisecond
	tests := []struct {
		name     string
		err      error
		attempts int  // deliveries the producer sees
		dlq      bool // a DLQ copy, on the last of them
		dropped  bool // counted in vrsky_messages_dropped_total
		lastErr  string
	}{
		{name: "DeadLetter", err: sdk.DeadLetter(cause), attempts: 1, dlq: true, lastErr: cause.Error()},
		{name: "wrapped DeadLetter", err: fmt.Errorf("node n1: %w", sdk.DeadLetter(cause)), attempts: 1, dlq: true, lastErr: "node n1: " + cause.Error()},
		{name: "Retriable around DeadLetter", err: sdk.Retriable(sdk.DeadLetter(cause)), attempts: 1, dlq: true, lastErr: cause.Error()},
		{name: "DeadLetter around Retriable", err: sdk.DeadLetter(sdk.Retriable(cause)), attempts: 1, dlq: true, lastErr: cause.Error()},
		// The delay would hold the message a minute; it goes now instead.
		{name: "RateLimited around DeadLetter", err: sdk.RateLimited(sdk.DeadLetter(cause), time.Minute), attempts: 1, dlq: true, lastErr: cause.Error()},
		{name: "every joined error is DeadLetter", err: sdk.Retriable(errors.Join(sdk.DeadLetter(cause), sdk.DeadLetter(errors.New("upstream 401")))), attempts: 1, dlq: true},
		{name: "Permanent around DeadLetter", err: sdk.Permanent(sdk.DeadLetter(cause)), attempts: 1, dropped: true},
		{name: "DeadLetter around Permanent", err: sdk.DeadLetter(sdk.Permanent(cause)), attempts: 1, dropped: true},
		{name: "Permanent", err: sdk.Permanent(cause), attempts: 1, dropped: true},
		// One node down next to one misconfigured: the down one gets its
		// retries.
		{name: "joined with a plain error", err: sdk.Retriable(errors.Join(sdk.DeadLetter(cause), errors.New("upstream 503"))), attempts: messaging.MaxDeliveryAttempts, dlq: true},
		{name: "plain error", err: errors.New("upstream 503"), attempts: messaging.MaxDeliveryAttempts, dlq: true, lastErr: "upstream 503"},
		{name: "Retriable", err: sdk.Retriable(cause), attempts: messaging.MaxDeliveryAttempts, dlq: true, lastErr: cause.Error()},
	}
	backoff := []time.Duration{20 * ms, 20 * ms, 20 * ms, 20 * ms}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			name := fmt.Sprintf("test-producer-dead-letter-%d", i)
			p := &failingProducer{fail: func(string) error { return tt.err }}
			h := harness.NewProducerHarness(t, p, harness.Options{Name: name, Backoff: backoff})
			js, err := h.NATS().JetStream()
			if err != nil {
				t.Fatalf("jetstream: %v", err)
			}
			droppedBefore := counterValue(t, "vrsky_messages_dropped_total", map[string]string{"connector": name, "reason": "permanent"})
			dlqLabels := map[string]string{"pipeline_id": "conn-a", "worker": name}
			dlqBefore := counterValue(t, "vrsky_dlq_messages_total", dlqLabels)
			env := envelope.New()
			env.TenantID, env.IntegrationID = "tenant-a", "conn-a"
			env.Payload = []byte(`{"n":1}`)
			h.Publish(t, env)

			if tt.dlq {
				h.ExpectDLQOnAttempt(t, 10*time.Second, tt.attempts)
			} else {
				harness.Eventually(t, 5*time.Second, "delivered", func() bool { return len(p.envAttempts(env.ID)) >= 1 })
			}
			// A retry would come back within a few steps of 20 ms.
			time.Sleep(300 * ms)
			if n := len(p.envAttempts(env.ID)); n != tt.attempts {
				t.Errorf("delivered %d times, want %d", n, tt.attempts)
			}
			n, last := dlqCopies(t, js, "tenant-a", "conn-a")
			if want := map[bool]int{true: 1}[tt.dlq]; n != want {
				t.Errorf("the DLQ holds %d copies, want %d", n, want)
			}
			if tt.dlq {
				if got := counterValue(t, "vrsky_dlq_messages_total", dlqLabels) - dlqBefore; got != 1 {
					t.Errorf("vrsky_dlq_messages_total went up by %v, want 1", got)
				}
				if last != nil && tt.lastErr != "" {
					if got := last.Header.Get("X-Vrsky-Last-Error"); got != tt.lastErr {
						t.Errorf("X-Vrsky-Last-Error = %q, want %q", got, tt.lastErr)
					}
				}
			}
			dropped := counterValue(t, "vrsky_messages_dropped_total", map[string]string{"connector": name, "reason": "permanent"}) - droppedBefore
			if want := map[bool]float64{true: 1}[tt.dropped]; dropped != want {
				t.Errorf("vrsky_messages_dropped_total{reason=permanent} went up by %v, want %v", dropped, want)
			}
		})
	}
}

// A message that is not an envelope at all is dropped too, and counted with
// its own reason.
func TestProducer_UnparseableEnvelopeIsCountedAsDropped(t *testing.T) {
	const name = "test-producer-unparseable"
	p := &failingProducer{fail: func(string) error { return nil }}
	h := harness.NewProducerHarness(t, p, harness.Options{Name: name})
	js, err := h.NATS().JetStream()
	if err != nil {
		t.Fatalf("jetstream: %v", err)
	}
	labels := map[string]string{"connector": name, "reason": "unparseable_envelope"}
	before := counterValue(t, "vrsky_messages_dropped_total", labels)
	if err := messaging.NewPublisher(js).Publish(context.Background(), "tenant-a", "conn-a", "garbage-1", []byte("not an envelope")); err != nil {
		t.Fatalf("publish: %v", err)
	}
	harness.Eventually(t, 5*time.Second, "drop counted", func() bool {
		return counterValue(t, "vrsky_messages_dropped_total", labels)-before == 1
	})
	if n, _ := dlqCopies(t, js, "tenant-a", "conn-a"); n != 0 {
		t.Errorf("the DLQ holds %d copies, want 0", n)
	}
	if n := len(p.attempts("conn-a")); n != 0 {
		t.Errorf("Deliver ran %d times, want 0", n)
	}
}

// counterValue reads a counter from the default registry, which is what a
// worker serves on /metrics. The series must carry every label in labels.
func counterValue(t *testing.T, name string, labels map[string]string) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Errorf("gather: %v", err)
		return 0
	}
	var sum float64
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			matched := 0
			for _, l := range m.GetLabel() {
				if v, ok := labels[l.GetName()]; ok && v == l.GetValue() {
					matched++
				}
			}
			if matched == len(labels) {
				sum += m.GetCounter().GetValue()
			}
		}
	}
	return sum
}
