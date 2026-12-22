package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/messaging"
	"github.com/ValueRetail/vrsky/pkg/noderoute"
	"github.com/ValueRetail/vrsky/pkg/sdk"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// Which copies a bridge carries and what of their metadata (#984).

// Shared pipelines of the source workspace, as nodes and edges columns.
var (
	plainGraph = [2]string{
		`[{"id":"src","type":"consumer"},{"id":"dst","type":"producer"}]`,
		`[{"source":"src","target":"dst"}]`}
	converterGraph = [2]string{
		`[{"id":"src","type":"consumer"},{"id":"conv","type":"converter"},{"id":"dst","type":"producer"}]`,
		`[{"source":"src","target":"conv"},{"source":"conv","target":"dst"}]`}
	filterGraph = [2]string{
		`[{"id":"src","type":"consumer"},{"id":"flt","type":"filter"},{"id":"dst","type":"producer"}]`,
		`[{"source":"src","target":"flt"},{"source":"flt","target":"dst"}]`}
)

// --- the receiving HTTP destination ---

// httpNode stands in for http-producer in the receiving workspace: an SDK
// producer that takes what its route from the receiving pipeline's graph
// takes, as http-producer's eligibleConfigs does, and POSTs the payload. The
// envelope's metadata goes along in a header so the server sees it too.
type httpNode struct {
	sdk.BaseProducer
	url   string
	route noderoute.Route
}

func (n *httpNode) Configure(context.Context, *sdk.Resources) error { return nil }
func (n *httpNode) Deliver(ctx context.Context, e *envelope.Envelope) error {
	if e.TenantID != srTenant || e.IntegrationID != srConn || !n.route.Accepts(e) {
		return nil
	}
	meta, _ := json.Marshal(e.Metadata)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader(e.Payload))
	if err != nil {
		return err
	}
	req.Header.Set("X-Test-Metadata", string(meta))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

type received struct {
	body string
	meta map[string]interface{}
}

type httpSink struct {
	mu  sync.Mutex
	got []received
}

func (s *httpSink) all() []received {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.got)
}

func (s *httpSink) bodies() []string {
	var out []string
	for _, r := range s.all() {
		out = append(out, r.body)
	}
	slices.Sort(out)
	return out
}

// withHTTPDestination starts the receiving workspace's HTTP destination, fed
// by the tenant source, and the server it posts to.
func withHTTPDestination(t *testing.T, f *agFixture) *httpSink {
	t.Helper()
	sink := &httpSink{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var meta map[string]interface{}
		_ = json.Unmarshal([]byte(r.Header.Get("X-Test-Metadata")), &meta)
		sink.mu.Lock()
		sink.got = append(sink.got, received{string(b), meta})
		sink.mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	node := &httpNode{url: srv.URL, route: noderoute.To("h1",
		[]byte(`[{"id":"c1","type":"consumer"},{"id":"h1","type":"producer"}]`), []byte(`[{"source":"c1","target":"h1"}]`))}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = sdk.RunProducer(ctx, "receiving-http", node, sdk.WithNATSConn(f.nc), sdk.WithoutHealthServer())
	}()
	t.Cleanup(func() { cancel(); <-done })
	return sink
}

// wantPosted waits until the server has got exactly want, once each, and
// watches that nothing more comes.
func wantPosted(t *testing.T, sink *httpSink, want ...string) {
	t.Helper()
	slices.Sort(want)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && len(sink.all()) < len(want) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(agQuiet)
	if got := sink.bodies(); !slices.Equal(got, want) {
		t.Errorf("the HTTP server got %q, want %q", got, want)
	}
}

// sourceCopy is a source's raw copy, with the metadata a file source sets.
func sourceCopy(payload string) *envelope.Envelope {
	return &envelope.Envelope{Payload: []byte(payload), ContentType: "application/json",
		Metadata: map[string]interface{}{"filename": "in/orders.csv", "record_count": 2}}
}

// processedCopy is a converter's copy of origID, with the
// metadata data-converter (main.go) sets on a split.
func processedCopy(nodeID, origID, payload string, index, count int) *envelope.Envelope {
	return &envelope.Envelope{Payload: []byte(payload), ContentType: "application/json",
		Metadata: map[string]interface{}{
			"filename": "in/orders.csv", "record_count": 1,
			"_last_processed_by": nodeID, "_converted": true, "_source_envelope_id": origID,
			"_output_format": "json", "_split_index": index, "_split_count": count,
		}}
}

// filteredCopy is a filter's copy of origID: the source's metadata and what
// data-filter (main.go) adds.
func filteredCopy(nodeID, origID, payload string) *envelope.Envelope {
	env := sourceCopy(payload)
	env.Metadata["_last_processed_by"], env.Metadata["_source_envelope_id"] = nodeID, origID
	return env
}

func TestCopies_BridgeDeliversWhatTheSharedPipelineDelivers(t *testing.T) {
	cases := []struct {
		name  string
		graph [2]string
		// published on the shared pipeline, in order
		copies []*envelope.Envelope
		want   []string
	}{
		{"with a converter: the converted records, not the raw copies", converterGraph, []*envelope.Envelope{
			sourceCopy("id,qty\n1,2\n"), processedCopy("conv", "raw-1", `{"id":1,"qty":2}`, 0, 1),
			sourceCopy("id,qty\n2,3\n3,4\n"),
			processedCopy("conv", "raw-2", `{"id":2,"qty":3}`, 0, 2), processedCopy("conv", "raw-2", `{"id":3,"qty":4}`, 1, 2),
		}, []string{`{"id":1,"qty":2}`, `{"id":2,"qty":3}`, `{"id":3,"qty":4}`}},
		{"with a filter: the records it passes", filterGraph, []*envelope.Envelope{
			sourceCopy(`[{"id":1},{"id":2}]`), filteredCopy("flt", "raw-1", `[{"id":2}]`),
		}, []string{`[{"id":2}]`}},
		{"no converter: the raw copies", plainGraph, []*envelope.Envelope{
			sourceCopy(`{"id":1}`), sourceCopy(`{"id":2}`),
		}, []string{`{"id":1}`, `{"id":2}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAgFixture(t, "pipe-a", &agreement{SharedConnectionIDs: []string{"pipe-a"}})
			f.db.graphs = map[string][2]string{"pipe-a": tc.graph}
			sink := withHTTPDestination(t, f)
			f.start()
			for _, c := range tc.copies {
				f.publishEnv("pipe-a", c)
			}
			wantPosted(t, sink, tc.want...)

			// Each arrives as a fresh copy of the tenant source.
			want := map[string]interface{}{"filename": "orders.csv", "record_count": float64(2)}
			if tc.graph == converterGraph {
				want = map[string]interface{}{"filename": "orders.csv", "record_count": float64(1), "_converted": true}
			}
			for _, r := range sink.all() {
				if !reflect.DeepEqual(r.meta, want) {
					t.Errorf("%s arrived with metadata %v, want %v", r.body, r.meta, want)
				}
			}
		})
	}
}

// Replay at start: the cached payload is always the source's raw copy. It is
// replayed when the bridge carries it. Otherwise the pipeline is asked to
// run, and only when it is running.
func TestCopies_ReplayFollowsTheRule(t *testing.T) {
	raw, _ := json.Marshal(sourceCopy(`{"id":1}`))
	cases := []struct {
		name      string
		graph     [2]string
		cached    bool
		stopped   bool
		want      []string
		triggered bool
	}{
		{"no converter: replayed", plainGraph, true, false, []string{`{"id":1}`}, false},
		{"no converter, stopped: replayed", plainGraph, true, true, []string{`{"id":1}`}, false},
		{"with a converter: asked to run", converterGraph, true, false, nil, true},
		{"with a converter, stopped: nothing", converterGraph, true, true, nil, false},
		{"nothing cached: asked to run", plainGraph, false, false, nil, true},
		{"nothing cached, stopped: nothing", plainGraph, false, true, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAgFixture(t, "pipe-a", &agreement{SharedConnectionIDs: []string{"pipe-a"}})
			f.db.graphs = map[string][2]string{"pipe-a": tc.graph}
			f.db.stopped = map[string]bool{"pipe-a": tc.stopped}
			if tc.cached {
				f.db.cached["pipe-a"] = raw
			}
			sink := withHTTPDestination(t, f)
			f.start()
			if tc.triggered {
				harness.Eventually(t, 10*time.Second, "pipe-a to be asked to run", func() bool { return len(f.triggered()) > 0 })
			} else {
				harness.Eventually(t, 10*time.Second, "pipe-a to be read", func() bool {
					f.db.mu.Lock()
					defer f.db.mu.Unlock()
					return f.db.graphReads > 0
				})
			}
			wantPosted(t, sink, tc.want...)
			if got := len(f.triggered()) > 0; got != tc.triggered {
				t.Errorf("asked to run = %v, want %v", got, tc.triggered)
			}
		})
	}
}

// A copy that waited for the shared pipeline is checked against the
// agreement again before it is passed on: here the agreement is revoked
// while the pipeline cannot be read, and nothing but the handler reads the
// agreement.
func TestCopies_AgreementCheckedAgainAfterTheWait(t *testing.T) {
	f := newAgFixture(t, "pipe-a", &agreement{SharedConnectionIDs: []string{"pipe-a"}})
	f.db.graphs = map[string][2]string{"pipe-a": converterGraph}
	sink := withHTTPDestination(t, f)
	started := *f.db.agreement
	ctx, end := context.WithCancelCause(context.Background())
	b := &bridge{
		s: f.c, connectionID: srConn, tenantID: srTenant, sourceTenantID: srSourceTenant, agreement: &started,
		watch: &agreementWatch{started: &started, read: func() (*agreement, error) {
			return f.c.readAgreement(srTenant, srSourceTenant, started.ID, "pipe-a")
		}},
		carries: map[string]bool{messaging.DataSubject(srSourceTenant, "pipe-a"): true},
		dlq:     messaging.NewPublisher(f.js), logger: f.c.logger, ctx: ctx, end: end, halted: make(chan struct{}),
	}
	close(b.halted)
	sub, err := messaging.Subscribe(f.js, messaging.SubscriberOpts{DurableName: "handler-only", FilterSubject: messaging.DataSubject(srSourceTenant, "pipe-a")},
		func(ctx context.Context, m *nats.Msg) error { return b.handle(ctx, m, 0) })
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Stop()
	defer end(nil)

	f.publishEnv("pipe-a", processedCopy("conv", "raw-1", `{"id":"before"}`, 0, 1))
	wantPosted(t, sink, `{"id":"before"}`)

	f.db.set(func(d *agDB) { d.graphErr, d.graphReads = errors.New("connection refused"), 0 })
	f.publishEnv("pipe-a", processedCopy("conv", "raw-2", `{"id":"after"}`, 0, 1))
	harness.Eventually(t, 10*time.Second, "the handler to wait for the pipeline", func() bool {
		f.db.mu.Lock()
		defer f.db.mu.Unlock()
		return f.db.graphReads > 0
	})
	f.db.set(func(d *agDB) { d.agreement, d.graphErr = nil, nil })
	harness.Eventually(t, 10*time.Second, "the bridge to end", func() bool { return ctx.Err() != nil })
	wantPosted(t, sink, `{"id":"before"}`)
	if cause := context.Cause(ctx); !errors.Is(cause, errAgreementEnded) {
		t.Errorf("the bridge's end = %v, want %v", cause, errAgreementEnded)
	}
}

// Replay checks the agreement again after waiting for the shared pipeline:
// revoked during the wait, nothing is replayed and nothing is asked to run.
// No timer reads the agreement here, only replayOrTrigger.
func TestCopies_ReplayChecksTheAgreementAfterTheWait(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cached bool
	}{{"cached data", true}, {"nothing cached", false}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAgFixture(t, "pipe-a", &agreement{SharedConnectionIDs: []string{"pipe-a"}})
			if tc.cached {
				raw, _ := json.Marshal(sourceCopy(`{"id":1}`))
				f.db.cached["pipe-a"] = raw
			}
			f.db.graphErr = errors.New("connection refused")
			sink := withHTTPDestination(t, f)
			started := *f.db.agreement
			ctx, end := context.WithCancelCause(context.Background())
			defer end(nil)
			b := &bridge{
				s: f.c, connectionID: srConn, tenantID: srTenant, sourceTenantID: srSourceTenant, agreement: &started,
				watch: &agreementWatch{started: &started, read: func() (*agreement, error) {
					return f.c.readAgreement(srTenant, srSourceTenant, started.ID, "pipe-a")
				}},
				dlq: messaging.NewPublisher(f.js), logger: f.c.logger, ctx: ctx, end: end, halted: make(chan struct{}),
			}
			done := make(chan struct{})
			go func() { defer close(done); b.replayOrTrigger("pipe-a") }()
			harness.Eventually(t, 10*time.Second, "replay to wait for the pipeline", func() bool {
				f.db.mu.Lock()
				defer f.db.mu.Unlock()
				return f.db.graphReads > 0
			})
			f.db.set(func(d *agDB) { d.agreement, d.graphErr = nil, nil })
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("replay did not return")
			}
			wantPosted(t, sink)
			if got := f.triggered(); len(got) != 0 {
				t.Errorf("asked %q to run", got)
			}
		})
	}
}

// While the shared pipeline can't be read the copy waits, and is carried
// once it can.
func TestCopies_CopyWaitsWhileThePipelineCannotBeRead(t *testing.T) {
	f := newAgFixture(t, "pipe-a", &agreement{SharedConnectionIDs: []string{"pipe-a"}})
	f.db.graphs = map[string][2]string{"pipe-a": converterGraph}
	f.db.graphErr = errors.New("connection refused")
	sink := withHTTPDestination(t, f)
	f.start()
	f.publishEnv("pipe-a", processedCopy("conv", "raw-1", `{"id":1}`, 0, 1))
	time.Sleep(agreementRetryWait)
	wantPosted(t, sink)
	f.db.set(func(d *agDB) { d.graphErr = nil })
	wantPosted(t, sink, `{"id":1}`)
	if got := f.deadLettered(); len(got) != 0 {
		t.Errorf("dead-lettered %d", len(got))
	}
}

func TestCopies_RouteOf(t *testing.T) {
	cases := []struct {
		name         string
		nodes, edges string
		carried      []string // _last_processed_by values carried
		dropped      []string
	}{
		{"source to destination", plainGraph[0], plainGraph[1], []string{""}, []string{"conv", "x"}},
		{"converter in front", converterGraph[0], converterGraph[1], []string{"conv"}, []string{"", "x"}},
		{"filter in front", filterGraph[0], filterGraph[1], []string{"flt"}, []string{""}},
		{"two branches into two destinations",
			`[{"id":"src","type":"consumer"},{"id":"a","type":"converter"},{"id":"b","type":"converter"},{"id":"d1","type":"producer"},{"id":"d2","type":"producer"}]`,
			`[{"source":"src","target":"a"},{"source":"src","target":"b"},{"source":"a","target":"d1"},{"source":"b","target":"d2"}]`,
			[]string{"a", "b"}, []string{""}},
		{"raw to one destination, converted to another",
			`[{"id":"src","type":"consumer"},{"id":"conv","type":"converter"},{"id":"d1","type":"producer"},{"id":"d2","type":"producer"}]`,
			`[{"source":"src","target":"d1"},{"source":"src","target":"conv"},{"source":"conv","target":"d2"}]`,
			[]string{"", "conv"}, []string{"x"}},
		{"a converter feeding nothing beside a destination",
			`[{"id":"src","type":"consumer"},{"id":"conv","type":"converter"},{"id":"dst","type":"producer"}]`,
			`[{"source":"src","target":"dst"},{"source":"src","target":"conv"}]`,
			[]string{""}, []string{"conv"}},
		{"no edges: the destination takes everything",
			converterGraph[0], `[]`, []string{"", "conv", "x"}, nil},
		{"no destination, source only", `[{"id":"src","type":"consumer"}]`, `[]`, []string{""}, []string{"conv"}},
		{"no destination, source to converter",
			`[{"id":"src","type":"consumer"},{"id":"conv","type":"converter"}]`, `[{"source":"src","target":"conv"}]`,
			[]string{"conv"}, []string{""}},
		{"no nodes", `[]`, `[]`, nil, []string{"", "conv"}},
		{"the bridge's refused entries", plainGraph[0], plainGraph[1], nil, []string{refusedBy}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := routeOf([]byte(tc.nodes), []byte(tc.edges))
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range tc.carried {
				if !r.takes(v) {
					t.Errorf("a copy processed by %q is not carried", v)
				}
			}
			for _, v := range tc.dropped {
				if r.takes(v) {
					t.Errorf("a copy processed by %q is carried", v)
				}
			}
		})
	}
	if r, err := routeOf([]byte(`{"not":"a list"}`), nil); err == nil || r.takes("") {
		t.Errorf("unreadable nodes: err = %v, carries a raw copy = %v; want an error and nothing", err, r.takes(""))
	}
}

func TestCopies_CarriedMetadata(t *testing.T) {
	kept := []struct {
		name string
		in   map[string]interface{}
		want map[string]interface{}
	}{
		{"filename", map[string]interface{}{"filename": "orders.csv"}, map[string]interface{}{"filename": "orders.csv"}},
		{"filename, a path", map[string]interface{}{"filename": "out/2026/orders.csv"}, map[string]interface{}{"filename": "orders.csv"}},
		{"filename, a Windows path", map[string]interface{}{"filename": `C:\data\orders.csv`}, map[string]interface{}{"filename": "orders.csv"}},
		{"filename, a drive", map[string]interface{}{"filename": "C:orders.csv"}, map[string]interface{}{"filename": "orders.csv"}},
		{"filename, a lower-case drive", map[string]interface{}{"filename": "d:orders.csv"}, map[string]interface{}{"filename": "orders.csv"}},
		{"filename, control characters", map[string]interface{}{"filename": "ord\x00er\ns\t.csv\x7f"}, map[string]interface{}{"filename": "orders.csv"}},
		{"filename, invalid UTF-8", map[string]interface{}{"filename": "ord\xffers.csv"}, map[string]interface{}{"filename": "orders.csv"}},
		{"filename, too long", map[string]interface{}{"filename": strings.Repeat("a", 300) + ".csv"}, map[string]interface{}{"filename": strings.Repeat("a", 255)}},
		{"filename, too long, cut on a character", map[string]interface{}{"filename": strings.Repeat("a", 254) + "æøå.csv"}, map[string]interface{}{"filename": strings.Repeat("a", 254)}},
		{"filename, exactly 255 bytes", map[string]interface{}{"filename": strings.Repeat("a", 251) + ".csv"}, map[string]interface{}{"filename": strings.Repeat("a", 251) + ".csv"}},
		{"_converted", map[string]interface{}{"_converted": true}, map[string]interface{}{"_converted": true}},
		{"record_count", map[string]interface{}{"record_count": float64(3)}, map[string]interface{}{"record_count": float64(3)}},
		{"record_count, an int", map[string]interface{}{"record_count": 3}, map[string]interface{}{"record_count": 3}},
	}
	for _, tc := range kept {
		t.Run("kept: "+tc.name, func(t *testing.T) {
			if got := carriedMetadata(tc.in); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}

	// Every other key the source side sets (see the plan's table), and the
	// allowed keys in a form that isn't allowed.
	dropped := map[string]interface{}{
		"_last_processed_by": "conv", "_source_envelope_id": "e1", "_output_format": "json",
		"_split_index": 0, "_split_count": 2, "columns": []string{"a"}, "row_count": 2,
		"object_key": "a/b.csv", "bucket": "b", "agent_id": "a1", "directory": `C:\x`,
		"nats_subject": "s", "nats_stream": "S", "nats_stream_seq": 1, "nats_msg_id": "m",
		"kafka_key": "k", "idempotency_key": "i", "mode": "webhook", "event_type": "e",
		"dereferenced": true, "resource": "r", "entity": "items", "record_id": "r1",
		"marker": "no-picture", "picture_id": "p", "width": 1, "height": 1, "number": "1",
		"display_name": "d", "service": "s", "entity_set": "e", "operation": "INSERT",
		"schema": "public", "table": "t", "timestamp": "now", "transaction_id": 1, "lsn": 1,
		"consumer_id": "c", "endpoint": "https://example.test/api", "pagination_type": "page",
		"sequence": 1, "anything": "else",
	}
	for k, v := range dropped {
		t.Run("dropped: "+k, func(t *testing.T) {
			if got := carriedMetadata(map[string]interface{}{k: v}); got != nil {
				t.Errorf("got %v, want nothing", got)
			}
		})
	}
	badForm := []struct {
		name string
		in   map[string]interface{}
	}{
		{"filename not a string", map[string]interface{}{"filename": 7}},
		{"filename empty", map[string]interface{}{"filename": ""}},
		{"filename only a folder", map[string]interface{}{"filename": "out/"}},
		{"filename ..", map[string]interface{}{"filename": "a/.."}},
		{"filename only a drive", map[string]interface{}{"filename": "C:"}},
		{"filename only control characters", map[string]interface{}{"filename": "\x00\n"}},
		{"_converted false", map[string]interface{}{"_converted": false}},
		{"_converted not a bool", map[string]interface{}{"_converted": "yes"}},
		{"record_count not a number", map[string]interface{}{"record_count": "3"}},
	}
	for _, tc := range badForm {
		t.Run("dropped: "+tc.name, func(t *testing.T) {
			if got := carriedMetadata(tc.in); got != nil {
				t.Errorf("got %v, want nothing", got)
			}
		})
	}
	if got := carriedMetadata(nil); got != nil {
		t.Errorf("nil metadata: got %v", got)
	}
}
