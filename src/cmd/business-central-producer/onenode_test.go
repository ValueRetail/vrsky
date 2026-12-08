package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/messaging"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// A pipeline takes one Business Central destination node (#945). Before, the producer
// wrote to the first one and the second got nothing, in silence. Now two of
// them send the message to the DLQ on its first attempt with the reason, and
// nothing reaches the target: no token, no write. One node, alone or next to
// another kind of destination, still delivers.
func TestBusinessCentralProducer_OneNodePerPipeline(t *testing.T) {
	const name = "business-central-producer"
	cases := []struct {
		name    string
		nodes   func(url string) []map[string]any
		refused bool  // dead-lettered on attempt 1
		writes  int32 // write requests the target receives
	}{
		{name: "one node", writes: 1, nodes: func(url string) []map[string]any {
			return []map[string]any{completeNode(url)}
		}},
		{name: "one node next to an http destination", writes: 1, nodes: func(url string) []map[string]any {
			return []map[string]any{completeNode(url), {"type": "http", "http": map[string]any{"url": url + "/hook"}}}
		}},
		{name: "two nodes", refused: true, nodes: func(url string) []map[string]any {
			return []map[string]any{completeNode(url), completeNode(url)}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(safeurl.EnvAllowPrivate, "true") // the fake target is on 127.0.0.1
			var requests, writes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				switch {
				case r.URL.Path == "/token":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":3600}`))
				case r.Method == http.MethodGet:
					w.Header().Set("X-CSRF-Token", "csrf")
					w.WriteHeader(http.StatusOK)
				default:
					writes.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{}`))
				}
			}))
			t.Cleanup(srv.Close)

			h := harness.NewProducerHarness(t, &bcProducer{}, harness.Options{
				Name: name, DB: dlDB(t, tc.nodes(srv.URL)...), Backoff: dlBackoff,
			})
			lastErr := dlLastError(t, h.NATS())

			env := envelope.New()
			env.IntegrationID = "conn-business-central-two"
			env.TenantID = "tenant-x"
			env.Payload = []byte(`{"order":42}`)
			h.Publish(t, env)

			if tc.refused {
				got := h.ExpectDLQOnAttempt(t, 15*time.Second, 1)
				if got.ID != env.ID || string(got.Payload) != `{"order":42}` {
					t.Fatalf("DLQ holds %s %q, want %s with its payload", got.ID, got.Payload, env.ID)
				}
				select {
				case e := <-lastErr:
					for _, want := range []string{"2 Business Central destination nodes", "p1, p2"} {
						if !strings.Contains(e, want) {
							t.Errorf("X-Vrsky-Last-Error = %q, want it to contain %q", e, want)
						}
					}
				case <-time.After(5 * time.Second):
					t.Fatal("no X-Vrsky-Last-Error on the DLQ copy")
				}
				if n := requests.Load(); n != 0 {
					t.Errorf("target received %d requests for a refused pipeline, want none", n)
				}
			} else {
				harness.Eventually(t, 5*time.Second, "the write", func() bool { return writes.Load() >= tc.writes })
				h.ExpectNoDLQ(t, time.Second)
			}
			if n := writes.Load(); n != tc.writes {
				t.Errorf("target received %d writes, want %d", n, tc.writes)
			}
		})
	}
}

// completeNode is a complete Business Central destination node writing to url.
func completeNode(url string) map[string]any { return bcNode(url, false, false) }

// With a converter in front of both nodes, the source's raw copy (no
// _last_processed_by) is acked, as it is with one node: only the converted
// copy, which the nodes would take, goes to the DLQ. Dead-lettering the raw
// copy too would let a replay from the DLQ run it through the converter again
// and write it twice once the pipeline is fixed (#945 review).
func TestBusinessCentralProducer_TwoNodesBehindAConverter(t *testing.T) {
	t.Setenv(safeurl.EnvAllowPrivate, "true")
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(srv.Close)

	nodes := []map[string]any{
		{"id": "c1", "type": "consumer", "config": map[string]any{"type": "http"}},
		{"id": "conv", "type": "converter", "config": map[string]any{}},
		{"id": "p1", "type": "producer", "config": completeNode(srv.URL)},
		{"id": "p2", "type": "producer", "config": completeNode(srv.URL)},
	}
	edges := []map[string]any{
		{"source": "c1", "target": "conv"}, {"source": "conv", "target": "p1"}, {"source": "conv", "target": "p2"},
	}
	h := harness.NewProducerHarness(t, &bcProducer{}, harness.Options{
		Name: "business-central-producer", DB: graphDB(t, nodes, edges), Backoff: dlBackoff,
	})

	raw := envelope.New()
	raw.IntegrationID, raw.TenantID = "conn-business-central-conv", "tenant-x"
	raw.Payload = []byte(`{"raw":true}`)
	h.Publish(t, raw)

	converted := envelope.New()
	converted.IntegrationID, converted.TenantID = raw.IntegrationID, raw.TenantID
	converted.Payload = []byte(`{"order":42}`)
	converted.Metadata = map[string]interface{}{"_last_processed_by": "conv"}
	h.Publish(t, converted)

	got := h.ExpectDLQOnAttempt(t, 15*time.Second, 1)
	if got.ID != converted.ID {
		t.Fatalf("DLQ holds %s, want the converted copy %s (the raw copy is %s)", got.ID, converted.ID, raw.ID)
	}
	h.ExpectNoDLQ(t, time.Second) // the raw copy was acked, not dead-lettered
	if n := requests.Load(); n != 0 {
		t.Errorf("target received %d requests, want none", n)
	}
}

// graphDB serves one connection with the given nodes and edges for every
// config read.
func graphDB(t *testing.T, nodes, edges []map[string]any) *sql.DB {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	n, err := json.Marshal(nodes)
	if err != nil {
		t.Fatalf("nodes: %v", err)
	}
	e, err := json.Marshal(edges)
	if err != nil {
		t.Fatalf("edges: %v", err)
	}
	mock.MatchExpectationsInOrder(false)
	for i := 0; i < 8*messaging.MaxDeliveryAttempts; i++ {
		mock.ExpectQuery("FROM connections WHERE id").
			WillReturnRows(sqlmock.NewRows([]string{"nodes", "edges"}).AddRow(n, e))
	}
	return db
}
