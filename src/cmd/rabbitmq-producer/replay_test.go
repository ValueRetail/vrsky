package main

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/nats-io/nats.go"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/messaging"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// A node with no url, or neither exchange nor queue, used to ack (drop) every
// message. It is kept in the DLQ, so the message can be replayed once the node
// is fixed (#734), and goes there on the first attempt (#825). A complete node
// still delivers once, with no DLQ copy.
func TestRabbitProducer_IncompleteNodeEndsInDLQ(t *testing.T) {
	cases := []struct {
		name    string
		rabbit  string // the node's rabbitmq block
		wantDLQ bool
	}{
		{name: "no url", rabbit: `{"exchange":"events"}`, wantDLQ: true},
		{name: "neither exchange nor queue", rabbit: `{"url":"amqp://rabbit:5672","routing_key":"k"}`, wantDLQ: true},
		{name: "exchange", rabbit: `{"url":"amqp://rabbit:5672","exchange":"events"}`},
		{name: "queue", rabbit: `{"url":"amqp://rabbit:5672","queue":"orders"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const connID = "rmq-replay"
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			t.Cleanup(func() { _ = db.Close() })
			mock.MatchExpectationsInOrder(false)
			nodes := `[{"id":"p1","type":"producer","config":{"type":"rabbitmq","rabbitmq":` + tc.rabbit + `}}]`
			for i := 0; i < 5; i++ {
				mock.ExpectQuery("FROM connections WHERE id").
					WithArgs(connID).
					WillReturnRows(sqlmock.NewRows([]string{"nodes", "edges"}).AddRow([]byte(nodes), []byte(`[]`)))
			}

			fake := &fakePublisher{}
			var dialled atomic.Int32
			p := &rabbitProducer{dial: func(*RabbitMQConfig) (amqpPublisher, error) {
				dialled.Add(1)
				return fake, nil
			}}
			h := harness.NewProducerHarness(t, p, harness.Options{Name: "rabbitmq-producer", DB: db, Backoff: fastBackoff})
			lastErr := dlqLastError(t, h.NATS())

			env := envelope.New()
			env.IntegrationID = connID
			env.TenantID = "tenant-x"
			env.Payload = []byte(`{"order":7}`)
			h.Publish(t, env)

			if !tc.wantDLQ {
				harness.Eventually(t, 5*time.Second, "message published", func() bool {
					fake.mu.Lock()
					defer fake.mu.Unlock()
					return len(fake.body) == 1
				})
				h.ExpectNoDLQ(t, time.Second)
				return
			}
			got := h.ExpectDLQOnAttempt(t, 15*time.Second, 1) // sdk.DeadLetter: no retries first (#825)
			if got.ID != env.ID || string(got.Payload) != `{"order":7}` {
				t.Fatalf("DLQ holds %s %q, want %s with its payload", got.ID, got.Payload, env.ID)
			}
			wantErrContains(t, lastErr, "no url, or neither exchange nor queue")
			if n := dialled.Load(); n != 0 {
				t.Errorf("dialled %d times for an incomplete node, want 0", n)
			}
		})
	}
}

// With two nodes, one incomplete and one whose broker is down, the message
// is retried, not dead-lettered at once: the broker may come back (#825).
func TestRabbitProducer_IncompleteNodeNextToADownOneIsRetried(t *testing.T) {
	const connID = "rmq-mixed"
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mock.MatchExpectationsInOrder(false)
	// The incomplete node first: with only the first node's error kept, the
	// message would go to the DLQ on attempt 1.
	nodes := `[{"id":"p1","type":"producer","config":{"type":"rabbitmq","rabbitmq":{"exchange":"events"}}},` +
		`{"id":"p2","type":"producer","config":{"type":"rabbitmq","rabbitmq":{"url":"amqp://rabbit:5672","exchange":"events"}}}]`
	for i := 0; i < 5; i++ {
		mock.ExpectQuery("FROM connections WHERE id").
			WithArgs(connID).
			WillReturnRows(sqlmock.NewRows([]string{"nodes", "edges"}).AddRow([]byte(nodes), []byte(`[]`)))
	}
	var dialled atomic.Int32
	p := &rabbitProducer{dial: func(*RabbitMQConfig) (amqpPublisher, error) {
		dialled.Add(1)
		return nil, errors.New("dial amqp: broker down")
	}}
	h := harness.NewProducerHarness(t, p, harness.Options{Name: "rabbitmq-producer", DB: db, Backoff: fastBackoff})
	lastErr := dlqLastError(t, h.NATS())

	env := envelope.New()
	env.IntegrationID = connID
	env.TenantID = "tenant-x"
	env.Payload = []byte(`{"order":8}`)
	h.Publish(t, env)

	if got := h.ExpectDLQOnAttempt(t, 15*time.Second, messaging.MaxDeliveryAttempts); got.ID != env.ID {
		t.Fatalf("DLQ holds %s, want %s", got.ID, env.ID)
	}
	select {
	case e := <-lastErr:
		for _, want := range []string{"no url, or neither exchange nor queue", "broker down"} {
			if !strings.Contains(e, want) {
				t.Errorf("X-Vrsky-Last-Error = %q, want it to contain %q", e, want)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no X-Vrsky-Last-Error on the DLQ copy")
	}
	if n := dialled.Load(); n != messaging.MaxDeliveryAttempts {
		t.Errorf("tried the down node %d times, want %d", n, messaging.MaxDeliveryAttempts)
	}
}

// fastBackoff gives the five attempts before the DLQ in well under a second.
var fastBackoff = []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond}

// dlqLastError collects X-Vrsky-Last-Error of every dead-lettered message.
func dlqLastError(t *testing.T, nc *nats.Conn) chan string {
	t.Helper()
	ch := make(chan string, 4)
	sub, err := nc.Subscribe("vrsky.dlq.>", func(m *nats.Msg) {
		select {
		case ch <- m.Header.Get("X-Vrsky-Last-Error"):
		default:
		}
	})
	if err != nil {
		t.Fatalf("subscribe dlq: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	if err := nc.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	return ch
}

func wantErrContains(t *testing.T, ch chan string, want string) {
	t.Helper()
	select {
	case e := <-ch:
		if !strings.Contains(e, want) {
			t.Errorf("X-Vrsky-Last-Error = %q, want it to contain %q", e, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no X-Vrsky-Last-Error on the DLQ copy")
	}
}
