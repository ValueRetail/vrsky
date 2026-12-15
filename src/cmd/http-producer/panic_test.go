package main

import (
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/ValueRetail/vrsky/pkg/messaging"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// A node's send that panics (#836). The subscriber turns the panic into a
// retry (#811), so before #836 every attempt sent the message again to the
// nodes that had taken it: the skip set was only filled on an error return.
// Now the nodes that took it are remembered on a panic too, and the node
// that panicked is not, so it is tried again.

// panicky sends a request on, and then panics for the host in panicHost
// while panics is above zero: the target has had the request, but the send
// does not come back. Anything else goes through plainly.
type panicky struct {
	panicHost string
	panics    atomic.Int32
}

func (p *panicky) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	if r.URL.Host == p.panicHost && p.panics.Add(-1) >= 0 {
		if resp != nil {
			_ = resp.Body.Close()
		}
		panic("send blew up")
	}
	return resp, err
}

func TestFanOut_PanickingNodeDoesNotResendToNodesThatTookIt(t *testing.T) {
	cases := []struct {
		name string
		// withHealthy puts a healthy node before the panicking one;
		// without it the panicking node is the connection's only node.
		withHealthy bool
		panics      int32 // attempts on which the second node's send panics
		// dlq: the message runs out of attempts and is replayed from the
		// DLQ with the panic gone.
		dlq      bool
		wantHits int32 // requests the panicking node gets in all
	}{
		{name: "second node panics once", withHealthy: true, panics: 1, wantHits: 2},
		{name: "second node panics on every attempt, then the DLQ replay", withHealthy: true, panics: messaging.MaxDeliveryAttempts, dlq: true, wantHits: messaging.MaxDeliveryAttempts + 1},
		{name: "single node panics once", panics: 1, wantHits: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			allowLocalTarget(t)
			good := newCounter(t, http.StatusOK)
			bad := newCounter(t, http.StatusOK)
			u, err := url.Parse(bad.srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			rt := &panicky{panicHost: u.Host}
			rt.panics.Store(tc.panics)

			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			t.Cleanup(func() { _ = db.Close() })
			const connID = "conn-fanout-panic"
			nodes := [][2]string{{"bad", bad.srv.URL}}
			if tc.withHealthy {
				nodes = [][2]string{{"good", good.srv.URL}, {"bad", bad.srv.URL}}
			}
			mockFanOutRows(mock, connID, nodes)

			p := &httpProducer{}
			p.defaultOnce.Do(func() { p.defaultClient = &http.Client{Transport: rt} })
			h := harness.NewProducerHarness(t, p, harness.Options{Name: "http-producer", DB: db, Backoff: fastBackoff})
			env := fanOutEnv(connID)
			h.Publish(t, env)

			if tc.dlq {
				if got := h.ExpectDLQOnAttempt(t, 15*time.Second, messaging.MaxDeliveryAttempts); got.ID != env.ID {
					t.Fatalf("DLQ holds %s, want %s", got.ID, env.ID)
				}
				if n := p.sentSet().size(); n != 1 {
					t.Fatalf("skip set holds %d entries after the DLQ, want 1 (the healthy node)", n)
				}
				replayFromDLQ(t, h, env.TenantID, connID)
			}

			harness.Eventually(t, 10*time.Second, "the panicking node gets the message after its panics", func() bool {
				return bad.hits.Load() >= tc.wantHits
			})
			h.ExpectNoDLQ(t, 500*time.Millisecond)
			if n := bad.hits.Load(); n != tc.wantHits {
				t.Errorf("panicking node received %d requests, want %d", n, tc.wantHits)
			}
			wantGood := int32(0)
			if tc.withHealthy {
				wantGood = 1
			}
			if n := good.hits.Load(); n != wantGood {
				t.Errorf("healthy node received %d requests, want %d", n, wantGood)
			}
			harness.Eventually(t, 5*time.Second, "skip set empty once the message is delivered", func() bool {
				return p.sentSet().size() == 0
			})
		})
	}
}

// replayFromDLQ retries the connection's last dead-lettered message the way
// the UI does: the same envelope, published again under a new message id.
func replayFromDLQ(t *testing.T, h *harness.ProducerHarness, tenantID, connID string) {
	t.Helper()
	js, err := h.NATS().JetStream()
	if err != nil {
		t.Fatalf("jetstream: %v", err)
	}
	info, err := js.StreamInfo(messaging.DLQStreamName)
	if err != nil {
		t.Fatalf("dlq stream info: %v", err)
	}
	if err := messaging.RetryDLQ(js, tenantID, connID, info.State.LastSeq); err != nil {
		t.Fatalf("retry from the DLQ: %v", err)
	}
}
