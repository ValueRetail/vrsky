package main

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/messaging"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// Every node of a pipeline publishes on the same subject, so with a converter
// or filter in front of this destination the producer receives the source's
// raw copy as well as the converter's or filter's. It must write only the
// latter (#965). Before, the Front Systems target got both.
func TestFrontSystemsProducer_TakesOnlyItsPredecessorsCopy(t *testing.T) {
	type copyOf struct {
		lastBy  string // _last_processed_by; "" = straight from the source
		payload string
	}
	source := map[string]any{"id": "c1", "type": "consumer", "config": map[string]any{"type": "http"}}
	cases := []struct {
		name   string
		front  map[string]any // the node between the source and p1, nil for none
		copies []copyOf       // published in this order
		want   string         // the body of the one write
	}{
		{
			name:   "converter in front",
			front:  map[string]any{"id": "conv", "type": "converter", "config": map[string]any{}},
			copies: []copyOf{{"", `{"raw":true}`}, {"conv", `{"converted":true}`}},
			want:   `{"converted":true}`,
		},
		{
			name:   "filter in front",
			front:  map[string]any{"id": "filt", "type": "filter", "config": map[string]any{}},
			copies: []copyOf{{"", `{"raw":true}`}, {"filt", `{"filtered":true}`}},
			want:   `{"filtered":true}`,
		},
		{
			name:   "source straight in",
			copies: []copyOf{{"", `{"raw":true}`}},
			want:   `{"raw":true}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(safeurl.EnvAllowPrivate, "true") // the fake target is on 127.0.0.1
			srv, writes := writeRecorder(t)

			nodes := []map[string]any{source}
			edges := []map[string]any{}
			if tc.front != nil {
				nodes = append(nodes, tc.front)
				edges = append(edges, map[string]any{"source": "c1", "target": tc.front["id"]},
					map[string]any{"source": tc.front["id"], "target": "p1"})
			} else {
				edges = append(edges, map[string]any{"source": "c1", "target": "p1"})
			}
			nodes = append(nodes, map[string]any{"id": "p1", "type": "producer", "config": completeNode(srv.URL)})
			h := harness.NewProducerHarness(t, &frontSystemsProducer{}, harness.Options{
				Name: "front-systems-producer", DB: graphDB(t, nodes, edges), Backoff: dlBackoff,
			})

			for _, c := range tc.copies {
				env := envelope.New()
				env.IntegrationID, env.TenantID = "conn-route", "tenant-x"
				env.Payload = []byte(c.payload)
				if c.lastBy != "" {
					env.Metadata = map[string]interface{}{"_last_processed_by": c.lastBy}
				}
				h.Publish(t, env)
			}

			harness.Eventually(t, 5*time.Second, "the write", func() bool { return len(writes()) >= 1 })
			h.ExpectNoDLQ(t, time.Second) // also gives a second write time to show up
			got := writes()
			if len(got) != 1 || got[0] != tc.want {
				t.Errorf("Front Systems got writes %q, want exactly [%q]", got, tc.want)
			}
		})
	}
}

// With a converter in front of two Front Systems nodes (#945), the source's raw
// copy is acked as it is with one node, and only the converted copy goes to
// the DLQ, once. Dead-lettering the raw copy as well would let a replay from
// the DLQ go through the converter again and be written twice.
func TestFrontSystemsProducer_TwoNodesBehindAConverter(t *testing.T) {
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
	h := harness.NewProducerHarness(t, &frontSystemsProducer{}, harness.Options{
		Name: "front-systems-producer", DB: graphDB(t, nodes, edges), Backoff: dlBackoff,
	})

	raw := envelope.New()
	raw.IntegrationID, raw.TenantID = "conn-route-two", "tenant-x"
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

// writeRecorder is a fake Front Systems that answers token and CSRF requests and
// records the body of every write.
func writeRecorder(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":3600}`))
		case r.Method == http.MethodGet:
			w.Header().Set("X-CSRF-Token", "csrf")
			w.WriteHeader(http.StatusOK)
		default:
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			bodies = append(bodies, string(b))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), bodies...)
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
		mock.ExpectQuery("SELECT nodes, edges FROM connections WHERE id").
			WillReturnRows(sqlmock.NewRows([]string{"nodes", "edges"}).AddRow(n, e))
	}
	return db
}
