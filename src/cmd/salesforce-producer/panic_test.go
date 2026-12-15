package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/messaging"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// A record whose write panics (#836). The subscriber turns the panic into a
// retry (#811), so before #836 every attempt posted the records that had gone
// in again, and an insert made duplicates of them: the skip set was only
// filled on an error return. Now they are remembered on a panic too, and the
// record that panicked is not, so it is sent again.

// sfWrites counts the writes each instance got, by instance and record name
// ("good/A").
type sfWrites struct {
	mu sync.Mutex
	n  map[string]int
}

func (w *sfWrites) server(t *testing.T, instance string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var rec struct{ Name string }
		_ = json.NewDecoder(r.Body).Decode(&rec)
		w.mu.Lock()
		w.n[instance+"/"+rec.Name]++
		w.mu.Unlock()
		rw.WriteHeader(http.StatusCreated)
		_, _ = rw.Write([]byte(`{"id":"001","success":true}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (w *sfWrites) snapshot() map[string]int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return maps.Clone(w.n)
}

// panicTransport sends every write on, and then panics for the ones on
// matches while panics is above zero: Salesforce has the record, but the
// request never comes back.
type panicTransport struct {
	on     func(url string, body []byte) bool
	panics atomic.Int32
}

func (p *panicTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	resp, err := http.DefaultTransport.RoundTrip(r)
	if p.on(r.URL.String(), body) && p.panics.Add(-1) >= 0 {
		if resp != nil {
			_ = resp.Body.Close()
		}
		panic("write blew up")
	}
	return resp, err
}

func TestDeliver_PanickingWriteDoesNotResendWhatWentIn(t *testing.T) {
	onRecord := func(name string) func(url string, body []byte) bool {
		return func(_ string, body []byte) bool { return bytes.Contains(body, []byte(`"`+name+`"`)) }
	}
	cases := []struct {
		name    string
		targets []string // instances, in node order
		payload string
		panicOn func(url string, body []byte) bool // nil: writes to the second instance
		panics  int32
		// dlq: the message runs out of attempts and is replayed from the
		// DLQ with the panic gone.
		dlq  bool
		want map[string]int
	}{
		{
			name: "second target panics once", targets: []string{"good", "bad"}, payload: `[{"Name":"A"}]`,
			panics: 1, want: map[string]int{"good/A": 1, "bad/A": 2},
		},
		{
			name: "second record panics once", targets: []string{"good"}, payload: `[{"Name":"A"},{"Name":"B"}]`,
			panicOn: onRecord("B"), panics: 1, want: map[string]int{"good/A": 1, "good/B": 2},
		},
		{
			name: "second record panics on every attempt, then the DLQ replay", targets: []string{"good"}, payload: `[{"Name":"A"},{"Name":"B"}]`,
			panicOn: onRecord("B"), panics: messaging.MaxDeliveryAttempts, dlq: true,
			want: map[string]int{"good/A": 1, "good/B": messaging.MaxDeliveryAttempts + 1},
		},
		{
			name: "single record panics once", targets: []string{"good"}, payload: `[{"Name":"A"}]`,
			panicOn: onRecord("A"), panics: 1, want: map[string]int{"good/A": 2},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writes := &sfWrites{n: map[string]int{}}
			var nodes []string
			panicOn := tc.panicOn
			for i, name := range tc.targets {
				srv := writes.server(t, name)
				nodes = append(nodes, fmt.Sprintf(`{"id":%q,"type":"producer","config":{"type":"salesforce","salesforce":{"instance_url":%q,"oauth_grant_id":"g1","object":"Account","operation":"insert"}}}`, name, srv.URL))
				if i == 1 && panicOn == nil {
					panicOn = func(url string, _ []byte) bool { return strings.HasPrefix(url, srv.URL+"/") }
				}
			}
			rt := &panicTransport{on: panicOn}
			rt.panics.Store(tc.panics)

			const connID = "sfp-panic"
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			t.Cleanup(func() { _ = db.Close() })
			mock.MatchExpectationsInOrder(false)
			for i := 0; i < 5; i++ {
				mock.ExpectQuery("FROM connections WHERE id").
					WithArgs(connID).
					WillReturnRows(sqlmock.NewRows([]string{"nodes", "edges"}).AddRow([]byte("["+strings.Join(nodes, ",")+"]"), []byte(`[]`)))
			}

			p := &salesforceProducer{
				httpClient:   &http.Client{Transport: rt},
				resolveToken: func(context.Context, string, string, bool) (string, error) { return "tok", nil },
			}
			fast := []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond}
			h := harness.NewProducerHarness(t, p, harness.Options{Name: "salesforce-producer", DB: db, Backoff: fast})

			env := envelope.New()
			env.IntegrationID = connID
			env.TenantID = "tenant-1"
			env.ContentType = "application/json"
			env.Payload = []byte(tc.payload)
			h.Publish(t, env)

			if tc.dlq {
				if got := h.ExpectDLQOnAttempt(t, 15*time.Second, messaging.MaxDeliveryAttempts); got.ID != env.ID {
					t.Fatalf("DLQ holds %s, want %s", got.ID, env.ID)
				}
				if n := p.written.size(); n != 1 {
					t.Fatalf("skip set holds %d entries after the DLQ, want 1 (the record that went in)", n)
				}
				// Retried the way the UI does: the same envelope under a new
				// message id.
				js, err := h.NATS().JetStream()
				if err != nil {
					t.Fatalf("jetstream: %v", err)
				}
				info, err := js.StreamInfo(messaging.DLQStreamName)
				if err != nil {
					t.Fatalf("dlq stream info: %v", err)
				}
				if err := messaging.RetryDLQ(js, env.TenantID, connID, info.State.LastSeq); err != nil {
					t.Fatalf("retry from the DLQ: %v", err)
				}
			}

			harness.Eventually(t, 10*time.Second, "every record written after the panics", func() bool {
				got := writes.snapshot()
				for k, n := range tc.want {
					if got[k] < n {
						return false
					}
				}
				return true
			})
			h.ExpectNoDLQ(t, 500*time.Millisecond)
			if got := writes.snapshot(); !maps.Equal(got, tc.want) {
				t.Errorf("writes = %v, want %v", got, tc.want)
			}
			harness.Eventually(t, 5*time.Second, "skip set empty once the message is delivered", func() bool {
				return p.written.size() == 0
			})
		})
	}
}
