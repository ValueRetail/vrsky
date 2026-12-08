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

// A filter with several incoming edges filters a copy from every one of
// them (#967). Before, only the first edge in the edges array counted, and
// the other branch's copies were acked unfiltered.
func TestFilter_FanInTakesEveryBranch(t *testing.T) {
	cases := []struct {
		name  string
		edges string
		want  []string // _last_processed_by of the inputs filtered, sorted; "raw" for the source's copy
	}{
		{"two converters into the filter",
			`[{"source":"c1","target":"cv1"},{"source":"c1","target":"cv2"},{"source":"cv1","target":"filt"},{"source":"cv2","target":"filt"},{"source":"filt","target":"p1"}]`,
			[]string{"cv1", "cv2"}},
		{"the source and a converter into the filter",
			`[{"source":"c1","target":"filt"},{"source":"c1","target":"cv1"},{"source":"cv1","target":"filt"},{"source":"filt","target":"p1"}]`,
			[]string{"cv1", "raw"}},
		{"one converter in front, as before",
			`[{"source":"c1","target":"cv1"},{"source":"cv1","target":"filt"},{"source":"filt","target":"p1"}]`,
			[]string{"cv1"}},
	}
	const nodes = `[{"id":"c1","type":"consumer","config":{}},{"id":"cv1","type":"converter","config":{}},
		{"id":"cv2","type":"converter","config":{}},{"id":"filt","type":"filter","config":{}},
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

			s := newTestFilterService(nil)
			s.db, s.nc, s.pub = db, nc, messaging.NewPublisher(js)
			s.pipelineCache = map[string]*PipelineInfo{}
			s.pipelineCacheTime = map[string]time.Time{}

			filtered := filteredFrom(t, nc)
			sources := map[string]string{} // input envelope id -> its _last_processed_by
			for _, lastBy := range []string{"", "cv1", "cv2", "other"} {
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

			harness.Eventually(t, 3*time.Second, "the filtered copies", func() bool { return len(filtered()) >= len(tc.want) })
			time.Sleep(200 * time.Millisecond) // room for an extra one to show up
			var got []string
			for _, id := range filtered() {
				got = append(got, sources[id])
			}
			sort.Strings(got)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("filtered the copies from %q, want %q", got, tc.want)
			}
		})
	}
}

// filteredFrom collects _source_envelope_id of every envelope node filt
// publishes.
func filteredFrom(t *testing.T, nc *nats.Conn) func() []string {
	t.Helper()
	var mu sync.Mutex
	var ids []string
	sub, err := nc.Subscribe("vrsky.data.tenant-x.pipeline.conn-1", func(m *nats.Msg) {
		var env envelope.Envelope
		if json.Unmarshal(m.Data, &env) != nil || env.Metadata["_last_processed_by"] != "filt" {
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
