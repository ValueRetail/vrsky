package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/nats-io/nats.go"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/messaging"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// A 401/403 and an incomplete node are about the node's credential or config,
// not the message: they go to the DLQ on the first attempt, for a replay once
// the node is fixed (#734, #827). A 401/403 that says the target is throttling
// is retried after its wait and reaches the DLQ only when the attempts run out.
// Any other 4xx is the message itself: acked, not in the DLQ, and counted in
// vrsky_messages_dropped_total.
func TestBusinessCentralProducer_CredentialAndConfigErrors(t *testing.T) {
	const name = "business-central-producer"
	cases := []struct {
		name       string
		status     int       // the target's answer to the write
		header     [2]string // one header on that answer, if any
		incomplete bool      // the node lacks a company_id
		lookup     int       // with dedupe_fields: the answer to the existence lookup; 0: no dedupe_fields
		lookups    int32     // existence lookups the target receives
		dlqAttempt int       // the attempt the DLQ copy is made on; 0: none (dropped)
		lastErr    string    // in X-Vrsky-Last-Error
		writes     int32     // write requests the target receives
		dropped    float64
	}{
		{name: "401", status: http.StatusUnauthorized, dlqAttempt: 1, lastErr: "business central auth 401", writes: 1},
		{name: "403", status: http.StatusForbidden, dlqAttempt: 1, lastErr: "business central auth 403", writes: 1},
		{name: "403 with Retry-After", status: http.StatusForbidden, header: [2]string{"Retry-After", "1"},
			dlqAttempt: messaging.MaxDeliveryAttempts, lastErr: "throttling", writes: messaging.MaxDeliveryAttempts},
		{name: "401 with X-RateLimit-Remaining 0", status: http.StatusUnauthorized, header: [2]string{"X-RateLimit-Remaining", "0"},
			dlqAttempt: messaging.MaxDeliveryAttempts, lastErr: "throttling", writes: messaging.MaxDeliveryAttempts},
		{name: "403 rateLimitExceeded in the body", status: http.StatusForbidden, header: [2]string{"X-Body", `{"reason":"rateLimitExceeded"}`},
			dlqAttempt: messaging.MaxDeliveryAttempts, lastErr: "throttling", writes: messaging.MaxDeliveryAttempts},
		// The dedupe_fields lookup before a POST follows the write: a 401/403
		// there goes to the DLQ at once, and nothing is posted (#827).
		{name: "401 on the dedupe lookup", lookup: http.StatusUnauthorized, dlqAttempt: 1, lastErr: "business central dedupe lookup auth 401", writes: 0, lookups: 1},
		{name: "403 on the dedupe lookup", lookup: http.StatusForbidden, dlqAttempt: 1, lastErr: "business central dedupe lookup auth 403", writes: 0, lookups: 1},
		{name: "400 is dropped", status: http.StatusBadRequest, writes: 1, dropped: 1},
		{name: "422 is dropped", status: http.StatusUnprocessableEntity, writes: 1, dropped: 1},
		{name: "incomplete node", incomplete: true, dlqAttempt: 1, lastErr: "config incomplete", writes: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(safeurl.EnvAllowPrivate, "true") // the fake target is on 127.0.0.1
			var writes, lookups atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/token" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":3600}`))
					return
				}
				if r.Method == http.MethodGet {
					lookups.Add(1)
					w.WriteHeader(tc.lookup)
					_, _ = w.Write([]byte(`{"error":"refused"}`))
					return
				}
				writes.Add(1)
				body := `{"error":"refused"}`
				switch tc.header[0] {
				case "":
				case "X-Body":
					body = tc.header[1]
				default:
					w.Header().Set(tc.header[0], tc.header[1])
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(body))
			}))
			t.Cleanup(srv.Close)

			h := harness.NewProducerHarness(t, &bcProducer{}, harness.Options{
				Name: name, DB: dlDB(t, bcNode(srv.URL, tc.incomplete, tc.lookup != 0)), Backoff: dlBackoff,
			})
			lastErr := dlLastError(t, h.NATS())
			droppedBefore := dlDropped(t, name)

			env := envelope.New()
			env.IntegrationID = "conn-business-central-dlq"
			env.TenantID = "tenant-x"
			env.Payload = []byte(`{"order":42}`)
			h.Publish(t, env)

			if tc.dlqAttempt == 0 {
				harness.Eventually(t, 5*time.Second, "drop counted", func() bool {
					return dlDropped(t, name)-droppedBefore == tc.dropped
				})
				h.ExpectNoDLQ(t, time.Second)
			} else {
				got := h.ExpectDLQOnAttempt(t, 15*time.Second, tc.dlqAttempt)
				if got.ID != env.ID || string(got.Payload) != `{"order":42}` {
					t.Fatalf("DLQ holds %s %q, want %s with its payload", got.ID, got.Payload, env.ID)
				}
				select {
				case e := <-lastErr:
					if !strings.Contains(e, tc.lastErr) {
						t.Errorf("X-Vrsky-Last-Error = %q, want it to contain %q", e, tc.lastErr)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("no X-Vrsky-Last-Error on the DLQ copy")
				}
				if d := dlDropped(t, name) - droppedBefore; d != 0 {
					t.Errorf("vrsky_messages_dropped_total went up by %v for a kept message", d)
				}
			}
			if n := writes.Load(); n != tc.writes {
				t.Errorf("target received %d writes, want %d", n, tc.writes)
			}
			if n := lookups.Load(); n != tc.lookups {
				t.Errorf("target received %d existence lookups, want %d", n, tc.lookups)
			}
		})
	}
}

// bcNode is a Business Central destination node writing to url, with its
// token endpoint on the same server. With dedupe, a POST first looks up the
// payload's "order" field.
func bcNode(url string, incomplete, dedupe bool) map[string]any {
	b := map[string]any{
		"aad_tenant_id": "t1", "company_id": "GUID", "client_id": "cid", "client_secret": "sec", "entity": "items",
		"api_base_url": url, "token_url": url + "/token",
	}
	if incomplete {
		delete(b, "company_id")
	}
	if dedupe {
		b["dedupe_fields"] = []string{"order"}
	}
	return map[string]any{"type": "business_central", "business_central": b}
}

// dlBackoff gives the five attempts before the DLQ in well under a second. It
// also caps a throttling answer's wait (the SDK keeps it under the largest
// step).
var dlBackoff = []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond}

// dlDB serves one connection with the given producer node configs (node ids
// p1, p2, ...) for every config read (Deliver and ServesConnection, on each
// attempt).
func dlDB(t *testing.T, nodeConfigs ...map[string]any) *sql.DB {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var list []map[string]any
	for i, c := range nodeConfigs {
		list = append(list, map[string]any{"id": fmt.Sprintf("p%d", i+1), "type": "producer", "config": c})
	}
	nodes, err := json.Marshal(list)
	if err != nil {
		t.Fatalf("nodes: %v", err)
	}
	mock.MatchExpectationsInOrder(false)
	for i := 0; i < 4*messaging.MaxDeliveryAttempts; i++ {
		mock.ExpectQuery("FROM connections WHERE id").
			WillReturnRows(sqlmock.NewRows([]string{"nodes", "edges"}).AddRow(nodes, []byte(`[]`)))
	}
	return db
}

// dlLastError collects X-Vrsky-Last-Error of every dead-lettered message.
func dlLastError(t *testing.T, nc *nats.Conn) chan string {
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
	return ch
}

// dlDropped reads vrsky_messages_dropped_total{connector, reason="permanent"}
// from the default registry, which is what a worker serves on /metrics.
func dlDropped(t *testing.T, connector string) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Errorf("gather: %v", err)
		return 0
	}
	var sum float64
	for _, mf := range mfs {
		if mf.GetName() != "vrsky_messages_dropped_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			var conn, permanent bool
			for _, l := range m.GetLabel() {
				conn = conn || (l.GetName() == "connector" && l.GetValue() == connector)
				permanent = permanent || (l.GetName() == "reason" && l.GetValue() == "permanent")
			}
			if conn && permanent {
				sum += m.GetCounter().GetValue()
			}
		}
	}
	return sum
}
