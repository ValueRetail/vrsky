package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
	"github.com/ValueRetail/vrsky/pkg/testdb"
	"github.com/ValueRetail/vrsky/pkg/workerauth"
)

// The editor endpoints sign in with a saved node's stored password (#887).
// The connector runs under the real SDK runner, and the calls go over HTTP to
// the routes it registers, the way the management API makes them. The
// management database and the source are databases on VRSKY_TEST_POSTGRES_URL
// (skipped without it).

const (
	edStored = `st0red pass'w\rd`          // the source role's password, in tenant A's secret
	edWrong  = "typed-wrong-pa55"          // not the role's password
	edOther  = "the-other-workspace-pa55"  // tenant B's secret
	edToken  = "test-aux-token-0123456789" // WORKER_AUX_TOKEN
	edKey    = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

var edEndpoints = []string{"test-connection", "sample-data", "schema"}

type editorEnv struct {
	t                          *testing.T
	c                          *dbConsumer
	mgmt                       *sql.DB
	base                       string // the aux server
	tenantA, tenantB           string
	storedID, wrongID, otherID string
	source                     map[string]any // host, port, user, database, table; no password
	logs                       *os.File       // everything the process logged
}

func newEditorEnv(t *testing.T) *editorEnv {
	t.Helper()
	// Cleanups run last-first, so the role outlives the databases.
	mgmtURL := testdb.Fresh(t)
	e := &editorEnv{t: t, mgmt: openPG(t, mgmtURL)}
	role := "dbcons_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	admin := openPG(t, os.Getenv(testdb.EnvVar))
	mustExec(t, admin, `CREATE ROLE `+pq.QuoteIdentifier(role)+` LOGIN PASSWORD `+pq.QuoteLiteral(edStored))
	t.Cleanup(func() { _, _ = admin.Exec(`DROP ROLE IF EXISTS ` + pq.QuoteIdentifier(role)) })

	srcURL := testdb.Empty(t)
	src := openPG(t, srcURL)
	mustExec(t, src, `CREATE TABLE widgets (id int, name text)`)
	mustExec(t, src, `INSERT INTO widgets VALUES (1, 'alpha')`)
	mustExec(t, src, `GRANT SELECT ON widgets TO `+pq.QuoteIdentifier(role))
	u, err := url.Parse(srcURL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(u.Port())
	e.source = map[string]any{"host": u.Hostname(), "port": port, "user": role,
		"database": strings.TrimPrefix(u.Path, "/"), "table": "widgets"}

	t.Setenv(crypto.KeyEnvVar, edKey)
	e.tenantA, e.tenantB = e.tenant("a"), e.tenant("b")
	e.storedID = e.secret(e.tenantA, "stored", edStored)
	e.wrongID = e.secret(e.tenantA, "wrong", edWrong)
	e.otherID = e.secret(e.tenantB, "other", edOther)

	// The runner's logger writes to the os.Stdout it finds at start, and the
	// handlers log through slog's default: both into one file.
	e.logs, err = os.CreateTemp(t.TempDir(), "log")
	if err != nil {
		t.Fatal(err)
	}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	t.Setenv("LOG_LEVEL", "debug")
	t.Setenv(workerauth.EnvToken, edToken)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e.base = "http://" + l.Addr().String()
	t.Setenv("WORKER_HTTP_PORT", strconv.Itoa(l.Addr().(*net.TCPAddr).Port))
	_ = l.Close()
	stdout := os.Stdout
	os.Stdout = e.logs
	e.c = &dbConsumer{}
	harness.NewConsumerHarness(t, e.c, harness.Options{Name: "db-consumer", DB: e.mgmt})
	harness.Eventually(t, 5*time.Second, "the aux server answers", func() bool {
		resp, err := http.Get(e.base + "/schema/")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusUnauthorized
	})
	os.Stdout = stdout
	return e
}

func openPG(t *testing.T, dbURL string) *sql.DB {
	t.Helper()
	db, err := sql.Open("postgres", dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func (e *editorEnv) tenant(name string) (id string) {
	e.t.Helper()
	var owner string
	if err := e.mgmt.QueryRow(`INSERT INTO users (email, password_hash, status)
		VALUES ('ed-'||gen_random_uuid()||'@example.com', 'x', 'active') RETURNING id`).Scan(&owner); err != nil {
		e.t.Fatal(err)
	}
	if err := e.mgmt.QueryRow(`INSERT INTO tenants (name, slug, owner_id)
		VALUES ($1, 'ed-'||gen_random_uuid(), $2) RETURNING id`, name, owner).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *editorEnv) secret(tenant, name, value string) (id string) {
	e.t.Helper()
	ct, err := crypto.Encrypt(value, edKey)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.mgmt.QueryRow(`INSERT INTO secrets (tenant_id, name, ciphertext) VALUES ($1, $2, $3) RETURNING id`,
		tenant, name, ct).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

// body is the source's settings with over laid on top.
func (e *editorEnv) body(over map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range e.source {
		out[k] = v
	}
	for k, v := range over {
		out[k] = v
	}
	return out
}

// post calls an endpoint as the management API does and returns its answer,
// having checked that neither the answer nor the log so far holds a password.
func (e *editorEnv) post(t *testing.T, endpoint string, body map[string]any) (status int, answer string) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, e.base+"/"+endpoint+"/", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(workerauth.Header, edToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	logged, err := os.ReadFile(e.logs.Name())
	if err != nil {
		t.Fatal(err)
	}
	for what, text := range map[string]string{"answer": string(out), "log": string(logged)} {
		for _, leak := range []string{edStored, jsonText(edStored), edWrong, edOther, "password="} {
			if strings.Contains(text, leak) {
				t.Errorf("the %s holds %q: %s", what, leak, text)
			}
		}
	}
	return resp.StatusCode, string(out)
}

// jsonText is s as it looks inside a JSON string.
func jsonText(s string) string {
	b, _ := json.Marshal(s)
	return strings.Trim(string(b), `"`)
}

// wantWidgets checks an ok answer by what the endpoint read from the source.
func wantWidgets(t *testing.T, endpoint string, status int, answer string) {
	t.Helper()
	want := map[string]string{
		"test-connection": `"tables":["widgets"]`,
		"sample-data":     `"rows":[{"id":1,"name":"alpha"}]`,
		"schema":          `"fields":[{"name":"id","type":"integer","nullable":true},{"name":"name","type":"text","nullable":true}]`,
	}[endpoint]
	if status != http.StatusOK || !strings.Contains(answer, `"ok":true`) || !strings.Contains(answer, want) {
		t.Errorf("answer %d %s, want ok and %s", status, answer, want)
	}
}

func TestEditorEndpoints_StoredPassword(t *testing.T) {
	e := newEditorEnv(t)
	tests := []struct {
		name    string
		over    map[string]any
		wantErr string // "": the endpoint reads the source
	}{
		{"stored only", map[string]any{"tenant_id": e.tenantA, "password_secret_id": e.storedID}, ""},
		{"stored, with the empty password the builder sends", map[string]any{"tenant_id": e.tenantA, "password": "", "password_secret_id": e.storedID}, ""},
		{"typed only", map[string]any{"tenant_id": e.tenantA, "password": edStored}, ""},
		{"typed only, no tenant", map[string]any{"password": edStored}, ""},
		{"typed and wrong", map[string]any{"tenant_id": e.tenantA, "password": edWrong}, "password authentication failed"},
		{"neither", map[string]any{"tenant_id": e.tenantA}, "password authentication failed"},
		// The stored one wins, as when the connection runs.
		{"both, the stored one right", map[string]any{"tenant_id": e.tenantA, "password": edWrong, "password_secret_id": e.storedID}, ""},
		{"both, the typed one right", map[string]any{"tenant_id": e.tenantA, "password": edStored, "password_secret_id": e.wrongID}, "password authentication failed"},
		// Only the password is a credential here (#853).
		{"a reference for another setting is dropped", map[string]any{"tenant_id": e.tenantA, "password_secret_id": e.storedID, "sslmode_secret_id": e.storedID}, ""},
	}
	for _, tt := range tests {
		for _, ep := range edEndpoints {
			t.Run(tt.name+"/"+ep, func(t *testing.T) {
				status, answer := e.post(t, ep, e.body(tt.over))
				if tt.wantErr == "" {
					wantWidgets(t, ep, status, answer)
					return
				}
				if status != http.StatusOK || !strings.Contains(answer, `"ok":false`) || !strings.Contains(answer, tt.wantErr) {
					t.Errorf("answer %d %s, want ok:false and %q", status, answer, tt.wantErr)
				}
			})
		}
	}
}

// A reference that may not be used is refused before the host is dialled, and
// the answer does not tell another workspace's secret from one that does not
// exist.
func TestEditorEndpoints_RefusedReferenceDialsNothing(t *testing.T) {
	e := newEditorEnv(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	var dials atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			_ = c.Close()
		}
	}()
	here := func(over map[string]any) map[string]any {
		over["host"], over["port"] = "127.0.0.1", l.Addr().(*net.TCPAddr).Port
		return e.body(over)
	}

	const notFound = "could not read the stored credentials: resolve database.password_secret_id: stored secret not found"
	tests := []struct {
		name string
		over map[string]any
		want string
	}{
		{"unknown id", map[string]any{"tenant_id": e.tenantA, "password_secret_id": uuid.NewString()}, notFound},
		{"another workspace's id", map[string]any{"tenant_id": e.tenantA, "password_secret_id": e.otherID}, notFound},
		{"another workspace's id, with a typed password", map[string]any{"tenant_id": e.tenantA, "password": edWrong, "password_secret_id": e.otherID}, notFound},
		{"no tenant", map[string]any{"password_secret_id": e.storedID}, "no workspace"},
		{"empty tenant", map[string]any{"tenant_id": "", "password_secret_id": e.storedID}, "no workspace"},
		{"a tenant that is not a string", map[string]any{"tenant_id": 7, "password_secret_id": e.storedID}, "no workspace"},
		{"placeholder as the password", map[string]any{"tenant_id": e.tenantA, "password": "{secret:" + e.storedID + "}"}, "database.password holds a {secret:…} placeholder"},
		{"placeholder in the user", map[string]any{"tenant_id": e.tenantA, "user": "{secret:" + e.storedID + "}"}, "database.user holds a {secret:…} placeholder"},
	}
	for _, tt := range tests {
		for _, ep := range edEndpoints {
			t.Run(tt.name+"/"+ep, func(t *testing.T) {
				status, answer := e.post(t, ep, here(tt.over))
				var got struct {
					OK    *bool  `json:"ok"`
					Error string `json:"error"`
				}
				if err := json.Unmarshal([]byte(answer), &got); err != nil || got.OK == nil || *got.OK || status != http.StatusOK {
					t.Fatalf("answer %d %s, want ok:false", status, answer)
				}
				if tt.want == notFound && got.Error != notFound || !strings.Contains(got.Error, tt.want) {
					t.Errorf("error = %q, want %q", got.Error, tt.want)
				}
				for _, id := range []string{e.storedID, e.otherID} {
					if strings.Contains(answer, id) {
						t.Errorf("the answer names a secret id: %s", answer)
					}
				}
			})
		}
	}
	if n := dials.Load(); n != 0 {
		t.Errorf("the host was dialled %d times for a refused reference", n)
	}
}

// What the editor tests is what the running connector signs in with: with
// both settings present, the stored password, in both.
func TestEditorPrecedenceMatchesRunningConnector(t *testing.T) {
	e := newEditorEnv(t)
	block, _ := json.Marshal(e.body(map[string]any{"password": edWrong, "password_secret_id": e.storedID}))
	var connID string
	if err := e.mgmt.QueryRow(`INSERT INTO connections (tenant_id, name, nodes, edges, status)
		VALUES ($1, 'both', $2, '[]', 'stopped') RETURNING id`, e.tenantA,
		`[{"id":"src","type":"consumer","config":{"type":"database","database":`+string(block)+`}}]`).Scan(&connID); err != nil {
		t.Fatal(err)
	}
	conn, err := e.c.getConnection(connID, e.tenantA)
	if err != nil {
		t.Fatal(err)
	}
	cfg, ok := e.c.extractDBConfig(conn)
	if !ok || cfg.Password != edStored {
		t.Fatalf("the running connector would not use the stored password (found its node: %v)", ok)
	}
}
