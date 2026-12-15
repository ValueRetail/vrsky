package main

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/nats-io/nats.go"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/messaging"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// A converter with several incoming edges converts a copy from every one of
// them (#967). Before, only the first edge in the edges array counted, and
// the other branch's copies were acked unconverted.
func TestConverter_FanInTakesEveryBranch(t *testing.T) {
	cases := []struct {
		name  string
		edges string
		want  []string // _last_processed_by of the inputs converted, sorted; "raw" for the source's copy
	}{
		{"two filters into the converter",
			`[{"source":"c1","target":"f1"},{"source":"c1","target":"f2"},{"source":"f1","target":"conv"},{"source":"f2","target":"conv"},{"source":"conv","target":"p1"}]`,
			[]string{"f1", "f2"}},
		{"the source and a filter into the converter",
			`[{"source":"c1","target":"conv"},{"source":"c1","target":"f1"},{"source":"f1","target":"conv"},{"source":"conv","target":"p1"}]`,
			[]string{"f1", "raw"}},
		{"one filter in front, as before",
			`[{"source":"c1","target":"f1"},{"source":"f1","target":"conv"},{"source":"conv","target":"p1"}]`,
			[]string{"f1"}},
	}
	const nodes = `[{"id":"c1","type":"consumer","config":{}},{"id":"f1","type":"filter","config":{}},
		{"id":"f2","type":"filter","config":{}},{"id":"conv","type":"converter","config":{"output_format":"csv"}},
		{"id":"p1","type":"producer","config":{"type":"http"}}]`
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nc, js, cleanup := harness.StartEmbeddedJetStream(t)
			defer cleanup()
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			defer func() { _ = db.Close() }()
			mock.ExpectQuery(`FROM connections`).WillReturnRows(sqlmock.NewRows([]string{"nodes", "edges"}).
				AddRow([]byte(nodes), []byte(tc.edges)))

			s := newTestConverterService(nil)
			s.db, s.nc, s.pub = db, nc, messaging.NewPublisher(js)
			s.pipelineCache = map[string]*ConverterPipelineInfo{}
			s.pipelineCacheTime = map[string]time.Time{}

			converted := convertedFrom(t, nc)
			sources := map[string]string{} // input envelope id -> its _last_processed_by
			for _, lastBy := range []string{"", "f1", "f2", "other"} {
				env := envelope.New()
				env.TenantID, env.IntegrationID, env.ContentType = "tenant-x", "conn-1", "application/json"
				env.Payload = []byte(`[{"id":1}]`)
				sources[env.ID] = "raw"
				if lastBy != "" {
					env.Metadata = map[string]interface{}{"_last_processed_by": lastBy}
					sources[env.ID] = lastBy
				}
				data, _ := json.Marshal(env)
				if err := s.handleMessage(context.Background(), &nats.Msg{Subject: "vrsky.data.tenant-x.pipeline.conn-1", Data: data}); err != nil {
					t.Fatalf("handleMessage(%q): %v", lastBy, err)
				}
			}

			harness.Eventually(t, 3*time.Second, "the conversions", func() bool { return len(converted()) >= len(tc.want) })
			time.Sleep(200 * time.Millisecond) // room for an extra one to show up
			var got []string
			for _, id := range converted() {
				got = append(got, sources[id])
			}
			sort.Strings(got)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("converted the copies from %q, want %q", got, tc.want)
			}
		})
	}
}

// convertedFrom collects _source_envelope_id of every envelope node conv
// publishes.
func convertedFrom(t *testing.T, nc *nats.Conn) func() []string {
	t.Helper()
	var mu sync.Mutex
	var ids []string
	sub, err := nc.Subscribe("vrsky.data.tenant-x.pipeline.conn-1", func(m *nats.Msg) {
		var env envelope.Envelope
		if json.Unmarshal(m.Data, &env) != nil || env.Metadata["_last_processed_by"] != "conv" {
			return
		}
		id, _ := env.Metadata["_source_envelope_id"].(string)
		mu.Lock()
		ids = append(ids, id)
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	if err := nc.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), ids...)
	}
}
