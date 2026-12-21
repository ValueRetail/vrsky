package managementapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/lib/pq"
	"github.com/nats-io/nats.go"

	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
	"github.com/ValueRetail/vrsky/pkg/testdb"
)

// What a data-sharing agreement lets a workspace read through the API, and
// what revoking it stops, on a real Postgres.

type agreementDB struct {
	t                *testing.T
	db               *sql.DB
	h                *Handler
	receiver, source string
	owner            string
}

func newAgreementDB(t *testing.T) *agreementDB {
	t.Helper()
	db, err := sql.Open("postgres", testdb.Fresh(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	e := &agreementDB{t: t, db: db}
	e.scan(&e.owner, `INSERT INTO users (email, password_hash, status) VALUES ('owner@example.com', 'x', 'active') RETURNING id`)
	repo := NewPostgresRepository(db)
	for _, into := range []*string{&e.receiver, &e.source} {
		ten, err := repo.CreateTenant(context.Background(), e.owner, "Shop", "shop-"+uuid.NewString()[:8])
		if err != nil {
			t.Fatal(err)
		}
		*into = ten.ID
	}
	e.h, _ = setupTestHandler()
	e.h.repo = repo
	e.h.SetDB(db)
	return e
}

func (e *agreementDB) scan(into *string, q string, args ...any) {
	e.t.Helper()
	if err := e.db.QueryRow(q, args...).Scan(into); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
}

// agree adds an agreement; age is how long ago it was approved.
func (e *agreementDB) agree(requester, target, permission, status string, denied, shared []string, age time.Duration) string {
	e.t.Helper()
	var req, id string
	e.scan(&req, `INSERT INTO tenant_connection_requests (requester_tenant_id, target_tenant_id, permission_type, status)
		VALUES ($1, $2, $3, 'approved') RETURNING id`, requester, target, permission)
	d, _ := json.Marshal(denied)
	s, _ := json.Marshal(append([]string{}, shared...))
	e.scan(&id, `INSERT INTO tenant_data_connections (request_id, requester_tenant_id, target_tenant_id, permission_type, status, denied_fields, shared_connection_ids, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NOW() - $8 * interval '1 second') RETURNING id`,
		req, requester, target, permission, status, d, s, age.Seconds())
	return id
}

// pipeline adds a pipeline whose last payload is payload.
func (e *agreementDB) pipeline(tenant, status, nodes, payload string) string {
	e.t.Helper()
	var last any
	if payload != "" {
		last = storedEnvelope(e.t, []byte(payload))
	}
	var id string
	e.scan(&id, `INSERT INTO connections (id, tenant_id, name, description, nodes, edges, status, last_payload)
		VALUES (gen_random_uuid(), $1, 'p-'||gen_random_uuid(), '', $2, '[]', $3, $4) RETURNING id`, tenant, nodes, status, last)
	return id
}

func (e *agreementDB) sample(pipeline string) (int, map[string]any) {
	e.t.Helper()
	q := "?source_tenant_id=" + e.source
	if pipeline != "" {
		q += "&source_connection_id=" + pipeline
	}
	r := httptest.NewRequest("GET", "/api/v1/sample-data/source"+q, nil)
	w := httptest.NewRecorder()
	e.h.GetSourceSampleData(w, r.WithContext(contextWithTenant(e.receiver)))
	return w.Code, decodeBody(e.t, w)
}

func TestSourceSample_SharedPipelinesOnly(t *testing.T) {
	e := newAgreementDB(t)
	a := e.pipeline(e.source, "running", "[]", `{"a":1}`)
	b := e.pipeline(e.source, "running", "[]", `{"b":1}`)
	empty := e.pipeline(e.source, "running", "[]", "")
	other := e.pipeline(e.source, "running", "[]", `{"other":1}`) // changed last
	e.agree(e.receiver, e.source, "receive", "active", nil, []string{a, b, empty}, 0)

	for name, tc := range map[string]struct {
		pipeline string
		code     int
		data     string
	}{
		"a shared one":            {a, 200, `{"a":1}`},
		"none named":              {"", 200, `{"b":1}`},
		"one without a payload":   {empty, 200, `null`},
		"one that is not shared":  {other, 403, `null`},
		"one that does not exist": {uuid.NewString(), 403, `null`},
		"not an id":               {"x", 403, `null`},
	} {
		code, body := e.sample(tc.pipeline)
		data, _ := json.Marshal(body["data"])
		if code != tc.code || string(data) != tc.data {
			t.Errorf("%s: %d %s, want %d %s", name, code, data, tc.code, tc.data)
		}
	}
}

func TestSourceSample_FieldRules(t *testing.T) {
	for name, tc := range map[string]struct {
		denied        []string
		payload, data string
		ok            bool
	}{
		"object":           {[]string{"city"}, `{"id":1,"city":"x","to":{"city":"y"}}`, `{"id":1,"to":{}}`, true},
		"array":            {[]string{"city"}, `[{"id":1,"city":"x","unit_price":2}]`, `[{"id":1}]`, true},
		"not filterable":   {[]string{"city"}, "id,city\n1,secretcity", `null`, false},
		"no rules, text":   {nil, "id,city\n1,x", `"id,city\n1,x"`, true},
		"no rules, object": {nil, `{"unit_price":2}`, `{"unit_price":2}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAgreementDB(t)
			p := e.pipeline(e.source, "running", "[]", tc.payload)
			e.agree(e.receiver, e.source, "receive", "active", tc.denied, []string{p}, 0)
			code, body := e.sample(p)
			data, _ := json.Marshal(body["data"])
			if code != 200 || body["ok"] != tc.ok || string(data) != tc.data {
				t.Errorf("%d ok=%v %s, want 200 ok=%v %s", code, body["ok"], data, tc.ok, tc.data)
			}
			if !tc.ok && strings.Contains(fmt.Sprint(body), "secretcity") {
				t.Errorf("the answer carries content: %v", body)
			}
		})
	}
}

// Which agreement counts: the caller asked for it, it lets data come its way,
// and it is active.
func TestSourceSample_Agreement(t *testing.T) {
	for name, tc := range map[string]struct {
		permission, status string
		reverse            bool
		code               int
	}{
		"receive":                {"receive", "active", false, 200},
		"both":                   {"both", "active", false, 200},
		"send":                   {"send", "active", false, 403},
		"revoked":                {"receive", "revoked", false, 403},
		"paused":                 {"receive", "paused", false, 403},
		"the other way, both":    {"both", "active", true, 403},
		"the other way, send":    {"send", "active", true, 403},
		"the other way, receive": {"receive", "active", true, 403},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAgreementDB(t)
			p := e.pipeline(e.source, "running", "[]", `{"a":1}`)
			from, to := e.receiver, e.source
			if tc.reverse {
				from, to = to, from
			}
			e.agree(from, to, tc.permission, tc.status, nil, []string{p}, 0)
			if code, body := e.sample(p); code != tc.code {
				t.Errorf("status = %d (%v), want %d", code, body, tc.code)
			}
		})
	}

	t.Run("the one that shares the pipeline wins over a newer one", func(t *testing.T) {
		e := newAgreementDB(t)
		p := e.pipeline(e.source, "running", "[]", `{"a":1,"city":"x"}`)
		e.agree(e.receiver, e.source, "receive", "active", []string{"city"}, []string{p}, time.Hour)
		e.agree(e.receiver, e.source, "receive", "active", nil, nil, 0)
		code, body := e.sample(p)
		if data, _ := json.Marshal(body["data"]); code != 200 || string(data) != `{"a":1}` {
			t.Errorf("%d %s, want 200 {\"a\":1}", code, data)
		}
	})

	t.Run("a list that cannot be read is an error", func(t *testing.T) {
		e := newAgreementDB(t)
		p := e.pipeline(e.source, "running", "[]", `{"a":1}`)
		id := e.agree(e.receiver, e.source, "receive", "active", nil, []string{p}, 0)
		if _, err := e.db.Exec(`UPDATE tenant_data_connections SET denied_fields = '{"city":true}' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		if code, _ := e.sample(p); code != 500 {
			t.Errorf("status = %d, want 500", code)
		}
	})
}

// Revoking stops the requester's running pipelines that read through the
// agreement, in the database and with a stop command, and no others.
func TestRevokeDataConnection_StopsTheReadersOfIt(t *testing.T) {
	e := newAgreementDB(t)
	nc, _, stop := harness.StartEmbeddedJetStream(t)
	defer stop()
	e.h.publisher = NewNATSPublisher(nc, nil)
	stops := make(chan ConnectionCommand, 10)
	if _, err := nc.Subscribe("vrsky.commands.*.connection.stop", func(m *nats.Msg) {
		var cmd ConnectionCommand
		_ = json.Unmarshal(m.Data, &cmd)
		stops <- cmd
	}); err != nil {
		t.Fatal(err)
	}

	revoked := e.agree(e.receiver, e.source, "receive", "active", nil, nil, 0)
	kept := e.agree(e.receiver, e.source, "receive", "active", nil, nil, 0)
	reads := func(id string) string {
		return fmt.Sprintf(`[{"id":"c","type":"consumer","config":{"type":"tenant","tenant":{"connection_id":%q}}}]`, id)
	}
	want := []string{
		e.pipeline(e.receiver, "running", reads(revoked), ""),
		e.pipeline(e.receiver, "running", `[{"id":"x","type":"filter"},`+reads(revoked)[1:], ""),
	}
	untouched := map[string]string{
		e.pipeline(e.receiver, "stopped", reads(revoked), ""): "stopped",
		e.pipeline(e.receiver, "running", reads(kept), ""):    "running",
		e.pipeline(e.receiver, "running", `[]`, ""):           "running",
		e.pipeline(e.source, "running", reads(revoked), ""):   "running",
	}

	// The sharing side revokes.
	r := httptest.NewRequest("DELETE", "/", nil)
	r.SetPathValue("connection_id", revoked)
	r = r.WithContext(context.WithValue(r.Context(), TenantKey, &Tenant{ID: e.source}))
	w := httptest.NewRecorder()
	e.h.RevokeDataConnection(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("revoke: %d %s", w.Code, w.Body)
	}

	var got []string
	for range want {
		select {
		case cmd := <-stops:
			if cmd.TenantID != e.receiver {
				t.Errorf("stop command for tenant %s, want %s", cmd.TenantID, e.receiver)
			}
			got = append(got, cmd.ConnectionID)
		case <-time.After(5 * time.Second):
			t.Fatalf("stop commands for %q only, want %q", got, want)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("stop commands for %q, want %q", got, want)
	}
	for _, id := range want {
		if status, reason := rowStatus(t, e.db, id); status != "stopped" || reason == nil {
			t.Errorf("a reader is %s (%v), want stopped with a reason", status, reason)
		}
	}
	for id, status := range untouched {
		if s, _ := rowStatus(t, e.db, id); s != status {
			t.Errorf("another pipeline is %s, want %s", s, status)
		}
	}
	select {
	case cmd := <-stops:
		t.Errorf("a stop command for %s too", cmd.ConnectionID)
	case <-time.After(200 * time.Millisecond):
	}
}

// failingPause is a repository whose pause fails.
type failingPause struct{ *MockRepository }

func (failingPause) GetDataConnectionByID(_ context.Context, id string) (*TenantDataConnection, error) {
	return &TenantDataConnection{ID: id, RequesterTenantID: "receiver", TargetTenantID: "source"}, nil
}

func (failingPause) PauseConnectionsByDataConnection(context.Context, string, string) ([]string, error) {
	return nil, sql.ErrConnDone
}

// A pause that fails leaves the agreement revoked, and is logged.
func TestRevokeDataConnection_PauseErrorIsLogged(t *testing.T) {
	h, repo := setupTestHandler()
	h.repo = failingPause{repo}
	var log strings.Builder
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(was)

	r := httptest.NewRequest("DELETE", "/", nil)
	r.SetPathValue("connection_id", "agreement-1")
	w := httptest.NewRecorder()
	h.RevokeDataConnection(w, r.WithContext(context.WithValue(r.Context(), TenantKey, &Tenant{ID: "source"})))
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
	if !strings.Contains(log.String(), "agreement-1") || !strings.Contains(log.String(), sql.ErrConnDone.Error()) {
		t.Errorf("the failed pause is not in the log: %q", log.String())
	}
}

// sharingRepo has one active agreement.
type sharingRepo struct {
	*MockRepository
	conn *TenantDataConnection
}

func (r sharingRepo) GetActiveDataConnection(context.Context, string, string) (*TenantDataConnection, error) {
	return r.conn, nil
}

func TestTenantDataIngestion_FieldRules(t *testing.T) {
	for name, tc := range map[string]struct {
		denied     []string
		body, want string
		code       int
	}{
		"array of objects":          {[]string{"city"}, `[{"id":1,"city":"x"}]`, `[{"id":1}]`, 202},
		"not filterable":            {[]string{"city"}, "id,city\n1,x", "", 422},
		"no rules, not filterable":  {nil, "id,city\n1,x", "id,city\n1,x", 202},
		"no rules, an unsafe field": {nil, `{"id":1,"password":"x"}`, `{"id":1}`, 202},
	} {
		t.Run(name, func(t *testing.T) {
			nc, _, stop := harness.StartEmbeddedJetStream(t)
			defer stop()
			sub, err := nc.SubscribeSync("tenant.agreement-1.data")
			if err != nil {
				t.Fatal(err)
			}
			h, repo := setupTestHandler()
			h.repo = sharingRepo{repo, &TenantDataConnection{ID: "agreement-1", PermissionType: "send", DeniedFields: tc.denied}}
			h.publisher = NewNATSPublisher(nc, nil)
			r := httptest.NewRequest("POST", "/", strings.NewReader(tc.body))
			r.SetPathValue("tenant_id", "target")
			w := httptest.NewRecorder()
			h.HandleTenantDataIngestion(w, r.WithContext(context.WithValue(r.Context(), requestingTenantKey, &Tenant{ID: "sender"})))
			if w.Code != tc.code {
				t.Fatalf("status = %d (%s), want %d", w.Code, w.Body, tc.code)
			}
			m, err := sub.NextMsg(500 * time.Millisecond)
			if tc.want == "" {
				if err == nil {
					t.Errorf("published %s", m.Data)
				}
				return
			}
			if err != nil || string(m.Data) != tc.want {
				t.Errorf("published %v (%v), want %s", m, err, tc.want)
			}
		})
	}
}
