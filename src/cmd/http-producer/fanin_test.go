package main

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// An HTTP node with several incoming edges takes a copy from every one of
// them (#967). Before, only the first edge in the edges array counted, and
// the other branch's copies were acked without a request.
func TestFanIn_HTTPNodeTakesEveryBranch(t *testing.T) {
	type copyOf struct {
		lastBy  string // _last_processed_by; "" = straight from the source
		payload string
	}
	all := []copyOf{{"", `{"raw":1}`}, {"conv1", `{"conv1":1}`}, {"conv2", `{"conv2":1}`}}
	cases := []struct {
		name  string
		edges [][2]string
		want  []string // request bodies, sorted
	}{
		{
			name:  "two converters into the node",
			edges: [][2]string{{"c1", "conv1"}, {"c1", "conv2"}, {"conv1", "p1"}, {"conv2", "p1"}},
			want:  []string{`{"conv1":1}`, `{"conv2":1}`},
		},
		{
			name:  "source edge first, then a converter",
			edges: [][2]string{{"c1", "p1"}, {"c1", "conv1"}, {"conv1", "p1"}},
			want:  []string{`{"conv1":1}`, `{"raw":1}`},
		},
		{
			name:  "converter edge first, then the source",
			edges: [][2]string{{"c1", "conv1"}, {"conv1", "p1"}, {"c1", "p1"}},
			want:  []string{`{"conv1":1}`, `{"raw":1}`},
		},
		{
			name:  "one converter in front, as before",
			edges: [][2]string{{"c1", "conv1"}, {"conv1", "p1"}},
			want:  []string{`{"conv1":1}`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			allowLocalTarget(t)
			srv, bodies := bodyRecorder(t)
			nodes := []map[string]any{
				{"id": "c1", "type": "consumer", "config": map[string]any{"type": "http"}},
				{"id": "conv1", "type": "converter", "config": map[string]any{}},
				{"id": "conv2", "type": "converter", "config": map[string]any{}},
				{"id": "p1", "type": "producer", "config": map[string]any{"type": "http", "http": map[string]any{"url": srv.URL, "method": "POST"}}},
			}
			edges := make([]map[string]any, 0, len(tc.edges))
			for _, e := range tc.edges {
				edges = append(edges, map[string]any{"source": e[0], "target": e[1]})
			}
			h := harness.NewProducerHarness(t, &httpProducer{}, harness.Options{
				Name: "http-producer", DB: fanInDB(t, nodes, edges), Backoff: fastBackoff,
			})
			for _, c := range all {
				env := fanOutEnv("conn-fan-in")
				env.Payload = []byte(c.payload)
				if c.lastBy != "" {
					env.Metadata = map[string]interface{}{"_last_processed_by": c.lastBy}
				}
				h.Publish(t, env)
			}

			harness.Eventually(t, 5*time.Second, "the requests", func() bool { return len(bodies()) >= len(tc.want) })
			h.ExpectNoDLQ(t, time.Second) // also gives an extra request time to show up
			got := bodies()
			sort.Strings(got)
			if len(got) != len(tc.want) {
				t.Fatalf("p1 got %q, want %q", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("p1 got %q, want %q", got, tc.want)
					break
				}
			}
		})
	}
}

// bodyRecorder is an endpoint that answers 200 and records each request body.
func bodyRecorder(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), bodies...)
	}
}

// fanInDB serves one connection with the given nodes and edges for every
// config read.
func fanInDB(t *testing.T, nodes, edges []map[string]any) *sql.DB {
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
	for i := 0; i < 20; i++ {
		mock.ExpectQuery("FROM connections WHERE id").
			WillReturnRows(sqlmock.NewRows([]string{"nodes", "edges"}).AddRow(n, e))
	}
	return db
}
