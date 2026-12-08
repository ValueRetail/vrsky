package main

import (
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// A Visma node fed through more than one branch would write a record once per
// branch, so it is refused instead (#967): the copies the node would take go
// to the DLQ on the first attempt with the reason, nothing is written, and
// the other copies are acked. Before, the node took its first edge's copies
// and acked the rest unsent. The same holds when the merge is in a converter
// or filter above the node.
func TestVismaProducer_FanInIsRefused(t *testing.T) {
	type copyOf struct {
		lastBy  string // _last_processed_by; "" = straight from the source
		payload string
	}
	all := []copyOf{{"", `{"raw":1}`}, {"conv1", `{"conv1":1}`}, {"conv2", `{"conv2":1}`}, {"f1", `{"f1":1}`}}
	cases := []struct {
		name   string
		edges  [][2]string
		dlq    []string // payloads dead-lettered, sorted
		reason string
	}{
		{
			name:   "two converters into the node",
			edges:  [][2]string{{"c1", "conv1"}, {"c1", "conv2"}, {"conv1", "p1"}, {"conv2", "p1"}},
			dlq:    []string{`{"conv1":1}`, `{"conv2":1}`},
			reason: "(p1 takes from conv1, conv2)",
		},
		{
			name:   "the source and a converter into the node",
			edges:  [][2]string{{"c1", "p1"}, {"c1", "conv1"}, {"conv1", "p1"}},
			dlq:    []string{`{"conv1":1}`, `{"raw":1}`},
			reason: "(p1 takes from c1, conv1)",
		},
		{
			name:   "two branches into the converter in front",
			edges:  [][2]string{{"c1", "f1"}, {"c1", "conv2"}, {"f1", "conv1"}, {"conv2", "conv1"}, {"conv1", "p1"}},
			dlq:    []string{`{"conv1":1}`},
			reason: "(conv1 takes from f1, conv2)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(safeurl.EnvAllowPrivate, "true") // the fake target is on 127.0.0.1
			srv, writes := writeRecorder(t)
			nodes := []map[string]any{
				{"id": "c1", "type": "consumer", "config": map[string]any{"type": "http"}},
				{"id": "f1", "type": "filter", "config": map[string]any{}},
				{"id": "conv1", "type": "converter", "config": map[string]any{}},
				{"id": "conv2", "type": "converter", "config": map[string]any{}},
				{"id": "p1", "type": "producer", "config": completeNode(srv.URL)},
			}
			edges := make([]map[string]any, 0, len(tc.edges))
			for _, e := range tc.edges {
				edges = append(edges, map[string]any{"source": e[0], "target": e[1]})
			}
			h := harness.NewProducerHarness(t, &vismaProducer{}, harness.Options{
				Name: "visma-producer", DB: graphDB(t, nodes, edges), Backoff: dlBackoff,
			})
			lastErr := dlLastError(t, h.NATS())

			for _, c := range all {
				env := envelope.New()
				env.IntegrationID, env.TenantID = "conn-fan-in", "tenant-x"
				env.Payload = []byte(c.payload)
				if c.lastBy != "" {
					env.Metadata = map[string]interface{}{"_last_processed_by": c.lastBy}
				}
				h.Publish(t, env)
			}

			var got []string
			for range tc.dlq {
				got = append(got, string(h.ExpectDLQOnAttempt(t, 15*time.Second, 1).Payload))
			}
			h.ExpectNoDLQ(t, time.Second) // the other copies were acked
			sort.Strings(got)
			if strings.Join(got, " ") != strings.Join(tc.dlq, " ") {
				t.Errorf("DLQ holds %q, want %q", got, tc.dlq)
			}
			select {
			case e := <-lastErr:
				for _, want := range []string{"the Visma destination node p1 is fed through more than one branch", tc.reason} {
					if !strings.Contains(e, want) {
						t.Errorf("X-Vrsky-Last-Error = %q, want it to contain %q", e, want)
					}
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no X-Vrsky-Last-Error on the DLQ copy")
			}
			if w := writes(); len(w) != 0 {
				t.Errorf("Visma got writes %q for a refused pipeline, want none", w)
			}
		})
	}
}
