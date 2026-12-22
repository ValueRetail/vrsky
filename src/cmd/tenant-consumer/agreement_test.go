package main

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"

	"github.com/ValueRetail/vrsky/pkg/claimcheck"
	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/messaging"
	"github.com/ValueRetail/vrsky/pkg/noderoute"
	"github.com/ValueRetail/vrsky/pkg/objectstore"
	"github.com/ValueRetail/vrsky/pkg/sdk"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// A bridge carries what its data-sharing agreement says and nothing else.
//
// These tests start the real bridge through startConnection on an embedded
// JetStream, with a real receiving node behind it: an SDK producer whose route
// comes from the receiving pipeline's graph. They look at what that node gets
// to send. The database is agDB, whose agreement a test can change while the
// bridge runs; agreement_pg_test.go runs the statements on Postgres.

const (
	agRecheck = 150 * time.Millisecond
	agQuiet   = 400 * time.Millisecond // how long "nothing comes" is watched
	agCanary  = "canary-7f3a"          // content that must not show up anywhere
)

// --- database ---

type agDB struct {
	mu        sync.Mutex
	nodes     string
	agreement *agreement // nil: no active agreement
	readErr   error      // the agreement cannot be read
	reads     int
	cached    map[string][]byte // last_payload by pipeline of the source workspace
	// graphs holds the nodes and edges of the source workspace's pipelines;
	// one not listed is source -> destination (#984). stopped lists the ones
	// whose status is not running. graphErr fails the read; graphReads
	// counts the reads.
	graphs     map[string][2]string
	stopped    map[string]bool
	graphErr   error
	graphReads int
	status     string
	reason     string
}

func (d *agDB) set(f func(*agDB)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f(d)
}

func (d *agDB) state() (status, reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.status, d.reason
}

func (d *agDB) Connect(context.Context) (driver.Conn, error) { return agConn{d}, nil }
func (d *agDB) Driver() driver.Driver                        { return nil }

type agConn struct{ d *agDB }

func (agConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (agConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }
func (agConn) Close() error                        { return nil }

func (c agConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if !strings.Contains(q, "UPDATE connections SET status") {
		return nil, fmt.Errorf("unexpected statement: %s", q)
	}
	c.d.set(func(d *agDB) {
		d.status = args[0].Value.(string)
		if len(args) > 3 {
			d.reason = args[3].Value.(string)
		}
	})
	return driver.RowsAffected(1), nil
}

func (c agConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	d := c.d
	d.mu.Lock()
	defer d.mu.Unlock()
	arg := func(i int) string { return args[i].Value.(string) }
	switch {
	case strings.Contains(q, "FROM tenant_data_connections"):
		d.reads++
		if d.readErr != nil {
			return nil, d.readErr
		}
		a := d.agreement
		if a == nil || arg(0) != srTenant || arg(1) != srSourceTenant || (arg(2) != "" && arg(2) != a.ID) {
			return &agRows{cols: 5}, nil
		}
		list := func(v []string) driver.Value { b, _ := json.Marshal(v); return b }
		return &agRows{cols: 5, rows: [][]driver.Value{{a.ID, a.PermissionType, list(a.AllowedFields), list(a.DeniedFields), list(a.SharedConnectionIDs)}}}, nil
	case strings.Contains(q, "SELECT id, tenant_id, name, nodes, edges"):
		return &agRows{cols: 5, rows: [][]driver.Value{{srConn, srTenant, "receiving", []byte(d.nodes), []byte(`[]`)}}}, nil
	case strings.Contains(q, "SELECT nodes, edges, status FROM connections"):
		d.graphReads++
		if d.graphErr != nil {
			return nil, d.graphErr
		}
		if arg(1) != srSourceTenant {
			return &agRows{cols: 3}, nil
		}
		g, ok := d.graphs[arg(0)]
		if !ok {
			g = [2]string{`[{"id":"src","type":"consumer"},{"id":"dst","type":"producer"}]`, `[{"source":"src","target":"dst"}]`}
		}
		status := "running"
		if d.stopped[arg(0)] {
			status = "stopped"
		}
		return &agRows{cols: 3, rows: [][]driver.Value{{[]byte(g[0]), []byte(g[1]), status}}}, nil
	case strings.Contains(q, "SELECT last_payload"):
		if p := d.cached[arg(0)]; p != nil && arg(1) == srSourceTenant {
			return &agRows{cols: 1, rows: [][]driver.Value{{p}}}, nil
		}
		return &agRows{cols: 1}, nil
	}
	return nil, fmt.Errorf("unexpected query: %s", q)
}

type agRows struct {
	cols int
	rows [][]driver.Value
}

func (r *agRows) Columns() []string { return make([]string, r.cols) }
func (r *agRows) Close() error      { return nil }
func (r *agRows) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		return io.EOF
	}
	copy(dest, r.rows[0])
	r.rows = r.rows[1:]
	return nil
}

// --- the receiving node ---

// agNode is a destination node fed by the tenant source.
type agNode struct {
	sdk.BaseProducer
	route noderoute.Route
	mu    sync.Mutex
	sent  []string
}

func (n *agNode) Configure(context.Context, *sdk.Resources) error { return nil }
func (n *agNode) Deliver(_ context.Context, e *envelope.Envelope) error {
	if e.TenantID != srTenant || e.IntegrationID != srConn || !n.route.Accepts(e) {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sent = append(n.sent, string(e.Payload))
	return nil
}

func (n *agNode) got() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Sorted(slices.Values(n.sent))
}

// --- fixture ---

type agDLQ struct {
	subject, reason string
	body            []byte
	headers         string
}

type agFixture struct {
	t    *testing.T
	nc   *nats.Conn
	js   nats.JetStreamContext
	db   *agDB
	c    *tenantConsumer
	node *agNode

	mu       sync.Mutex
	dlq      []agDLQ
	triggers []string // pipelines asked to run again
}

// agNodes is the receiving pipeline's tenant source, reading pipeline, or
// every shared one when that is empty.
func agNodes(pipeline string) string {
	return fmt.Sprintf(`[{"id":"c1","type":"consumer","config":{"type":"tenant","tenant":{"connection_id":"agreement-1","source_tenant_id":%q,"source_connection_id":%q}}}]`,
		srSourceTenant, pipeline)
}

func newAgFixture(t *testing.T, pipeline string, a *agreement) *agFixture {
	t.Helper()
	nc, js, cleanup := harness.StartEmbeddedJetStream(t)
	t.Cleanup(cleanup)
	if err := messaging.EnsureStreams(js); err != nil {
		t.Fatalf("ensure streams: %v", err)
	}
	if a != nil {
		a.ID, a.PermissionType = "agreement-1", "receive"
	}
	f := &agFixture{t: t, nc: nc, js: js, db: &agDB{nodes: agNodes(pipeline), agreement: a, cached: map[string][]byte{}}}
	f.useDB(sql.OpenDB(f.db))

	if _, err := nc.Subscribe("vrsky.dlq.>", func(m *nats.Msg) {
		h, _ := json.Marshal(m.Header)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.dlq = append(f.dlq, agDLQ{m.Subject, m.Header.Get("X-Vrsky-Last-Error"), m.Data, string(h)})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := nc.Subscribe("vrsky.commands."+srSourceTenant+".connection.start", func(m *nats.Msg) {
		var cmd CommandMessage
		_ = json.Unmarshal(m.Data, &cmd)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.triggers = append(f.triggers, cmd.ConnectionID)
	}); err != nil {
		t.Fatal(err)
	}

	f.node = &agNode{route: noderoute.To("p1",
		[]byte(`[{"id":"c1","type":"consumer"},{"id":"p1","type":"producer"}]`), []byte(`[{"source":"c1","target":"p1"}]`))}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = sdk.RunProducer(ctx, "receiving-node", f.node, sdk.WithNATSConn(nc), sdk.WithoutHealthServer())
	}()
	t.Setenv("SHUTDOWN_DRAIN_SECONDS", "0")
	t.Cleanup(func() { cancel(); <-done })
	return f
}

// useDB builds the consumer on db, with the publish path a real one has.
func (f *agFixture) useDB(db *sql.DB) {
	f.t.Cleanup(func() { _ = db.Close() })
	pub := messaging.NewPublisher(f.js)
	f.c = &tenantConsumer{
		db: db, nc: f.nc,
		logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		activeBridges: map[string]*activeConn{},
		recheckEvery:  agRecheck,
		publish: func(ctx context.Context, e *envelope.Envelope) error {
			body, err := envelope.Marshal(e)
			if err != nil {
				return err
			}
			return pub.Publish(ctx, e.TenantID, e.IntegrationID, e.ID, body)
		},
	}
}

func (f *agFixture) start() {
	f.t.Helper()
	f.c.startConnection(context.Background(), srConn, srTenant)
	f.t.Cleanup(f.stop)
}

// stop stops the bridge the way the service shuts down, and waits for its
// subscriptions to let go.
func (f *agFixture) stop() {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	for id, ac := range f.c.activeBridges {
		ac.cancel()
		delete(f.c.activeBridges, id)
	}
}

// publish puts a copy on a pipeline of the source workspace.
func (f *agFixture) publish(pipeline, payload string) {
	f.t.Helper()
	f.publishEnv(pipeline, &envelope.Envelope{Payload: []byte(payload), PayloadSize: int64(len(payload))})
}

func (f *agFixture) publishEnv(pipeline string, env *envelope.Envelope) {
	f.t.Helper()
	env.ID, env.TenantID, env.IntegrationID = uuid.NewString(), srSourceTenant, pipeline
	body, err := envelope.Marshal(env)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.js.Publish(messaging.DataSubject(srSourceTenant, pipeline), body); err != nil {
		f.t.Fatalf("publish: %v", err)
	}
}

// wantSent waits until the receiving node has sent exactly want, and then
// watches that nothing more comes.
func (f *agFixture) wantSent(want ...string) {
	f.t.Helper()
	slices.Sort(want)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && len(f.node.got()) < len(want) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(agQuiet)
	if got := f.node.got(); !slices.Equal(got, want) {
		f.t.Errorf("the receiving node sent %q, want %q", got, want)
	}
}

func (f *agFixture) wantEnded(status string, reason error) {
	f.t.Helper()
	harness.Eventually(f.t, 10*time.Second, "the bridge to end with "+status, func() bool {
		s, _ := f.db.state()
		return s == status
	})
	if _, got := f.db.state(); got != reason.Error() {
		f.t.Errorf("reason = %q, want %q", got, reason)
	}
	f.c.mu.RLock()
	defer f.c.mu.RUnlock()
	if len(f.c.activeBridges) != 0 {
		f.t.Error("the ended bridge is still active")
	}
}

func (f *agFixture) deadLettered() []agDLQ {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.dlq)
}

func (f *agFixture) triggered() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.triggers)
}

// wantRefused waits for n entries in the receiving connection's dead-letter
// queue and checks that each names the reason and carries no content.
func (f *agFixture) wantRefused(n int, reason string) {
	f.t.Helper()
	harness.Eventually(f.t, 10*time.Second, "the refused copies in the DLQ", func() bool { return len(f.deadLettered()) >= n })
	got := f.deadLettered()
	if len(got) != n {
		f.t.Errorf("%d dead-lettered, want %d", len(got), n)
	}
	for _, d := range got {
		if want := messaging.DLQSubject(srTenant, srConn); d.subject != want {
			f.t.Errorf("dead-lettered on %s, want the receiving connection's %s", d.subject, want)
		}
		if !strings.Contains(d.reason, reason) {
			f.t.Errorf("reason = %q, want it to contain %q", d.reason, reason)
		}
		var env envelope.Envelope
		if err := json.Unmarshal(d.body, &env); err != nil {
			f.t.Fatalf("entry is not an envelope: %v", err)
		}
		if len(env.Payload) != 0 || env.PayloadRef != "" {
			f.t.Errorf("the entry carries a payload: %s", d.body)
		}
		if strings.Contains(string(d.body)+d.headers, agCanary) {
			f.t.Errorf("the entry carries content: %s %s", d.headers, d.body)
		}
	}
}

// --- 1. the shared list ---

func TestAgreement_BridgeCarriesThePipelinesItNames(t *testing.T) {
	cases := []struct {
		name     string
		pipeline string // the one the node names
		want     []string
		durables []string
	}{
		{"all shared pipelines", "", []string{`{"a":1}`, `{"b":1}`},
			[]string{"tenant-bridge-" + srConn + "-pipe-a", "tenant-bridge-" + srConn + "-pipe-b"}},
		{"one shared pipeline", "pipe-a", []string{`{"a":1}`}, []string{"tenant-bridge-" + srConn}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAgFixture(t, tc.pipeline, &agreement{SharedConnectionIDs: []string{"pipe-a", "pipe-b"}})
			f.publish("pipe-a", `{"a":1}`)
			f.publish("pipe-b", `{"b":1}`)
			f.publish("pipe-c", `{"c":1}`)
			f.start()
			f.wantSent(tc.want...)

			var durables []string
			for ci := range f.js.Consumers(messaging.MainStreamName) {
				if strings.HasPrefix(ci.Name, "tenant-bridge-") {
					durables = append(durables, ci.Name)
					if strings.ContainsAny(ci.Config.FilterSubject, "*>") {
						t.Errorf("%s reads %s, want one pipeline", ci.Name, ci.Config.FilterSubject)
					}
				}
			}
			slices.Sort(durables)
			if !slices.Equal(durables, tc.durables) {
				t.Errorf("durables = %q, want %q", durables, tc.durables)
			}
		})
	}
}

func TestAgreement_BridgeWithNothingToCarryEndsWithTheReason(t *testing.T) {
	cases := []struct {
		name      string
		pipeline  string
		agreement *agreement
		reason    error
	}{
		{"empty list, all pipelines", "", &agreement{}, errNothingShared},
		{"empty list, a named pipeline", "pipe-a", &agreement{}, errNothingShared},
		{"a pipeline outside the list", "pipe-c", &agreement{SharedConnectionIDs: []string{"pipe-a", "pipe-b"}}, errNotShared},
		{"no agreement", "pipe-a", nil, errNoAgreement},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAgFixture(t, tc.pipeline, tc.agreement)
			for _, p := range []string{"pipe-a", "pipe-c"} {
				f.publish(p, `{"x":1}`)
				f.db.set(func(d *agDB) { d.cached[p] = []byte(`{"id":"e","payload":"eyJ4IjoxfQ=="}`) })
			}
			f.start()
			f.wantEnded("error", tc.reason)
			f.wantSent()
			if got := f.triggered(); len(got) != 0 {
				t.Errorf("asked %q to run again", got)
			}
		})
	}
}

// The bridge finds a durable with another filter, which holds copies of more
// pipelines: one acked, one delivered and never acked, two not delivered yet.
func TestAgreement_UpgradeKeepsThePositionAndDropsTheRest(t *testing.T) {
	for _, tc := range []struct{ name, pipeline string }{{"all shared pipelines", ""}, {"one shared pipeline", "pipe-a"}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAgFixture(t, tc.pipeline, &agreement{SharedConnectionIDs: []string{"pipe-a"}})
			wide := "vrsky.data." + srSourceTenant + ".pipeline.>"
			old := "tenant-bridge-" + srConn
			if _, err := f.js.AddConsumer(messaging.MainStreamName, &nats.ConsumerConfig{
				Durable: old, AckPolicy: nats.AckExplicitPolicy, FilterSubject: wide, AckWait: time.Second, MaxAckPending: 32,
			}); err != nil {
				t.Fatal(err)
			}
			f.publish("pipe-a", `{"a":"already carried"}`)
			f.publish("pipe-c", `{"c":"pending"}`)
			f.publish("pipe-a", `{"a":"new"}`)
			f.publish("pipe-c", `{"c":"new"}`)
			sub, err := f.js.PullSubscribe(wide, "", nats.Bind(messaging.MainStreamName, old))
			if err != nil {
				t.Fatal(err)
			}
			msgs, err := sub.Fetch(2, nats.MaxWait(5*time.Second))
			if err != nil || len(msgs) != 2 {
				t.Fatalf("fetch: %d messages, %v", len(msgs), err)
			}
			if err := msgs[0].AckSync(); err != nil {
				t.Fatal(err)
			}
			_ = sub.Unsubscribe()

			f.start()
			f.wantSent(`{"a":"new"}`)
			if tc.pipeline == "" {
				return
			}
			// Same durable: what it held for other pipelines is settled.
			harness.Eventually(t, 15*time.Second, "the old durable to settle its copies", func() bool {
				ci, err := f.js.ConsumerInfo(messaging.MainStreamName, old)
				return err == nil && ci.NumAckPending == 0 && ci.NumPending == 0
			})
			f.wantSent(`{"a":"new"}`)
		})
	}
}

// --- 2. field rules and large payloads ---

func TestAgreement_FieldRules(t *testing.T) {
	city := agCanary
	passes := []struct {
		name, in, want  string
		allowed, denied []string
	}{
		{"an object", `{"id":1,"city":"` + city + `"}`, `{"id":1}`, nil, []string{"city"}},
		{"an array of objects", `[{"id":1,"city":"` + city + `"},{"id":2}]`, `[{"id":1},{"id":2}]`, nil, []string{"city"}},
		{"below the top level", `[{"id":1,"to":{"city":"` + city + `","zip":2}}]`, `[{"id":1,"to":{"zip":2}}]`, nil, []string{"city"}},
		{"allowed names", `[{"id":1,"city":"` + city + `"}]`, `[{"id":1}]`, []string{"id"}, nil},
		{"the automatic patterns", `[{"id":1,"lines":[{"unit_price":"` + city + `"}]}]`, `[{"id":1,"lines":[{}]}]`, nil, []string{"other"}},
		{"no rules, not JSON", "id,price\n1,2\n", "id,price\n1,2\n", nil, nil},
		{"no rules, an unsafe name", `{"unit_price":2}`, `{"unit_price":2}`, nil, nil},
	}
	for _, tc := range passes {
		t.Run(tc.name, func(t *testing.T) {
			f := newAgFixture(t, "pipe-a", &agreement{SharedConnectionIDs: []string{"pipe-a"}, AllowedFields: tc.allowed, DeniedFields: tc.denied})
			f.start()
			f.publish("pipe-a", tc.in)
			f.wantSent(tc.want)
			if got := f.deadLettered(); len(got) != 0 {
				t.Errorf("dead-lettered %d", len(got))
			}
		})
	}

	t.Run("a payload the rules cannot be applied to", func(t *testing.T) {
		f := newAgFixture(t, "pipe-a", &agreement{SharedConnectionIDs: []string{"pipe-a"}, DeniedFields: []string{"city"}})
		f.start()
		unfit := []string{"id,city\n1," + agCanary, "<r>" + agCanary + "</r>", "\x89PNG" + agCanary, `"` + agCanary + `"`, `["` + agCanary + `"]`}
		for _, p := range unfit {
			f.publishEnv("pipe-a", &envelope.Envelope{Payload: []byte(p), Metadata: map[string]interface{}{"filename": agCanary}})
		}
		f.publish("pipe-a", `{"id":1}`)
		f.wantSent(`{"id":1}`)
		f.wantRefused(len(unfit), "field rules")

		// Retrying an entry puts it back on the receiving pipeline. It has no
		// payload, so the node must not send it.
		entries, err := messaging.ListDLQ(f.js, srTenant, srConn, 10, 0)
		if err != nil || len(entries) != len(unfit) {
			t.Fatalf("ListDLQ: %d entries, %v", len(entries), err)
		}
		if err := messaging.RetryDLQ(f.js, srTenant, srConn, entries[0].Sequence); err != nil {
			t.Fatal(err)
		}
		f.publish("pipe-a", `{"id":2}`)
		f.wantSent(`{"id":1}`, `{"id":2}`)
	})
}

type agStore struct {
	objectstore.ObjectStore
	mu      sync.Mutex
	objects map[string][]byte
	err     error
}

func (s *agStore) PutStream(_ context.Context, key string, body io.Reader, _ string) error {
	b, err := io.ReadAll(body)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key] = b
	return err
}

func (s *agStore) GetStream(_ context.Context, key string) (io.ReadCloser, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, "", s.err
	}
	b, ok := s.objects[key]
	if !ok {
		return nil, "", errors.New("no such object")
	}
	return io.NopCloser(bytes.NewReader(b)), "", nil
}

func TestAgreement_LargePayloadIsLoadedAndFiltered(t *testing.T) {
	store := &agStore{objects: map[string][]byte{}}
	large := func(t *testing.T, owner string, payload string) *envelope.Envelope {
		t.Helper()
		env := &envelope.Envelope{ID: uuid.NewString(), TenantID: owner, IntegrationID: "pipe-a", Payload: []byte(payload)}
		if ok, err := claimcheck.OffloadIfLarge(context.Background(), store, env, 1, slog.Default()); !ok || err != nil {
			t.Fatalf("offload: %v %v", ok, err)
		}
		return env
	}
	setup := func(t *testing.T) *agFixture {
		f := newAgFixture(t, "pipe-a", &agreement{SharedConnectionIDs: []string{"pipe-a"}, DeniedFields: []string{"city"}})
		f.c.spill, f.c.rehydrateMax = store, 100
		f.start()
		return f
	}
	t.Run("carried", func(t *testing.T) {
		f := setup(t)
		f.publishEnv("pipe-a", large(t, srSourceTenant, `[{"id":1,"city":"x"}]`))
		f.wantSent(`[{"id":1}]`)
	})
	t.Run("over the cap", func(t *testing.T) {
		f := setup(t)
		f.publishEnv("pipe-a", large(t, srSourceTenant, `{"id":"`+strings.Repeat(agCanary, 20)+`"}`))
		f.wantRefused(1, "larger than")
		f.wantSent()
	})
	t.Run("stored for another workspace", func(t *testing.T) {
		f := setup(t)
		f.publishEnv("pipe-a", large(t, "tenant-third", `{"id":1}`))
		f.wantRefused(1, "not stored under the source workspace")
		f.wantSent()
	})
}

func TestAgreement_PayloadCap(t *testing.T) {
	for configured, want := range map[int64]int64{0: maxPayload, -1: maxPayload, 1 << 20: 1 << 20, 128 << 20: maxPayload} {
		if got := payloadCap(configured); got != want {
			t.Errorf("payloadCap(%d) = %d, want %d", configured, got, want)
		}
	}
}

// --- 3. the agreement while a bridge runs ---

func TestAgreement_RunningBridgeFollowsIt(t *testing.T) {
	base := func() *agreement {
		return &agreement{ID: "agreement-1", PermissionType: "receive", DeniedFields: []string{"city"}, SharedConnectionIDs: []string{"pipe-a", "pipe-b"}}
	}
	cases := []struct {
		name   string
		change func(*agreement) *agreement
		reason error
	}{
		{"revoked, no stop command", func(*agreement) *agreement { return nil }, errAgreementEnded},
		{"replaced by another one", func(a *agreement) *agreement { a.ID = "agreement-2"; return a }, errAgreementEnded},
		{"a pipeline taken off the list", func(a *agreement) *agreement { a.SharedConnectionIDs = []string{"pipe-a"}; return a }, errAgreementChanged},
		{"a denied field added", func(a *agreement) *agreement { a.DeniedFields = append(a.DeniedFields, "id"); return a }, errAgreementChanged},
		{"an allowed list added", func(a *agreement) *agreement { a.AllowedFields = []string{"x"}; return a }, errAgreementChanged},
		{"the permission changed", func(a *agreement) *agreement { a.PermissionType = "both"; return a }, errAgreementChanged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAgFixture(t, "", base())
			f.start()
			f.publish("pipe-a", `{"id":"before"}`)
			f.wantSent(`{"id":"before"}`)

			next := tc.change(base())
			f.db.set(func(d *agDB) { d.agreement = next })
			time.Sleep(agRecheck) // the longest the old reading may count
			f.publish("pipe-a", `{"id":"after"}`)
			f.publish("pipe-b", `{"id":"after"}`)
			f.wantEnded("stopped", tc.reason)
			f.wantSent(`{"id":"before"}`)
		})
	}

	t.Run("unchanged", func(t *testing.T) {
		f := newAgFixture(t, "", base())
		f.start()
		time.Sleep(5 * agRecheck)
		f.publish("pipe-a", `{"id":"later"}`)
		f.wantSent(`{"id":"later"}`)
		if s, _ := f.db.state(); s != "running" {
			t.Errorf("status = %q, want running", s)
		}
	})
}

// While the agreement cannot be read a message waits. It is not passed on, not
// dead-lettered, and it is carried once the read works again.
func TestAgreement_MessagesWaitWhileItCannotBeRead(t *testing.T) {
	f := newAgFixture(t, "pipe-a", &agreement{SharedConnectionIDs: []string{"pipe-a"}})
	f.start()
	f.publish("pipe-a", `{"id":1}`)
	f.wantSent(`{"id":1}`)

	f.db.set(func(d *agDB) { d.readErr = errors.New("connection refused") })
	time.Sleep(agRecheck)
	f.publish("pipe-a", `{"id":2}`)
	time.Sleep(agreementRetryWait)
	f.wantSent(`{"id":1}`)

	f.db.set(func(d *agDB) { d.readErr = nil })
	f.wantSent(`{"id":1}`, `{"id":2}`)
	if got := f.deadLettered(); len(got) != 0 {
		t.Errorf("dead-lettered %d", len(got))
	}
}

// The copy a handler holds is checked too, not only the timer: here nothing
// but the handler reads the agreement.
func TestAgreement_HandlerChecksBeforeItPassesOn(t *testing.T) {
	f := newAgFixture(t, "pipe-a", &agreement{SharedConnectionIDs: []string{"pipe-a"}})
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
	f.publish("pipe-a", `{"id":"before"}`)
	f.wantSent(`{"id":"before"}`)
	f.db.set(func(d *agDB) { d.agreement = nil })
	f.publish("pipe-a", `{"id":"after"}`)
	f.wantSent(`{"id":"before"}`)
	if cause := context.Cause(ctx); !errors.Is(cause, errAgreementEnded) {
		t.Errorf("the bridge's end = %v, want %v", cause, errAgreementEnded)
	}
}

// --- 5. replay ---

func TestAgreement_Replay(t *testing.T) {
	cached := func(payload string) []byte {
		b, _ := json.Marshal(envelope.Envelope{ID: "e1", Payload: []byte(payload)})
		return b
	}
	t.Run("the field rules apply", func(t *testing.T) {
		f := newAgFixture(t, "pipe-a", &agreement{SharedConnectionIDs: []string{"pipe-a"}, DeniedFields: []string{"city"}})
		f.db.cached["pipe-a"] = cached(`[{"id":1,"city":"x"}]`)
		f.start()
		f.wantSent(`[{"id":1}]`)
	})
	t.Run("a payload the rules cannot be applied to", func(t *testing.T) {
		f := newAgFixture(t, "pipe-a", &agreement{SharedConnectionIDs: []string{"pipe-a"}, DeniedFields: []string{"city"}})
		f.db.cached["pipe-a"] = cached("id,city\n1," + agCanary)
		f.start()
		f.wantRefused(1, "field rules")
		f.wantSent()
	})
	t.Run("only the pipeline's own payload", func(t *testing.T) {
		f := newAgFixture(t, "pipe-a", &agreement{SharedConnectionIDs: []string{"pipe-a", "pipe-b"}})
		f.db.cached["pipe-b"] = cached(`{"b":1}`)
		f.db.cached["pipe-c"] = cached(`{"c":1}`)
		f.start()
		harness.Eventually(t, 10*time.Second, "pipe-a to be asked to run", func() bool { return len(f.triggered()) > 0 })
		f.wantSent()
		if got := f.triggered(); !slices.Equal(got, []string{"pipe-a"}) {
			t.Errorf("asked %q to run again, want pipe-a", got)
		}
	})
	t.Run("every shared pipeline and no other", func(t *testing.T) {
		f := newAgFixture(t, "", &agreement{SharedConnectionIDs: []string{"pipe-a", "pipe-b"}})
		f.db.cached["pipe-a"] = cached(`{"a":1}`)
		f.db.cached["pipe-b"] = cached(`{"b":1}`)
		f.db.cached["pipe-c"] = cached(`{"c":1}`)
		f.start()
		f.wantSent(`{"a":1}`, `{"b":1}`)
	})
}
