package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
	"github.com/ValueRetail/vrsky/pkg/testdb"
	"github.com/ValueRetail/vrsky/pkg/workerauth"
)

// Test Connection on a database destination signs in with a saved node's
// stored password (#887). The connector runs under the real SDK runner, and
// the calls go over HTTP to the route it registers, the way the management
// API makes them. Skipped without VRSKY_TEST_POSTGRES_URL.

const (
	edStored = `st0red pass'w\rd` // the target role's password, in tenant A's secret
	// The part of it that reads the same however often it is JSON-escaped.
	edStoredPart = "st0red pass"
	edWrong      = "typed-wrong-pa55"          // not the role's password
	edOther      = "the-other-workspace-pa55"  // tenant B's secret
	edToken      = "test-aux-token-0123456789" // WORKER_AUX_TOKEN
	edKey        = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

type editorEnv struct {
	*pgEnv
	base                       string // the aux server
	storedID, wrongID, otherID string
	target                     map[string]any // the node's settings, without a password
	logs                       *os.File       // everything the process logged
}

func newEditorEnv(t *testing.T) *editorEnv {
	t.Helper()
	pg := newPGEnv(t)
	e := &editorEnv{pgEnv: pg}
	// The role before the target database: cleanups run last-first.
	role := oddRole(t, edStored)
	e.target = dbConfig(t, testdb.Empty(t), "items", "insert")
	e.target["user"] = role
	delete(e.target, "password")

	t.Setenv(crypto.KeyEnvVar, edKey)
	var tenantB string
	if err := pg.mgmt.QueryRow(`INSERT INTO tenants (name, slug, owner_id)
		SELECT 'b', 'db-prod-b-'||gen_random_uuid(), owner_id FROM tenants WHERE id = $1 RETURNING id`, pg.tenant).Scan(&tenantB); err != nil {
		t.Fatal(err)
	}
	secret := func(tenant, name, value string) (id string) {
		ct, err := crypto.Encrypt(value, edKey)
		if err != nil {
			t.Fatal(err)
		}
		if err := pg.mgmt.QueryRow(`INSERT INTO secrets (tenant_id, name, ciphertext) VALUES ($1, $2, $3) RETURNING id`,
			tenant, name, ct).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	e.storedID = secret(pg.tenant, "stored", edStored)
	e.wrongID = secret(pg.tenant, "wrong", edWrong)
	e.otherID = secret(tenantB, "other", edOther)

	// The runner's logger writes to the os.Stdout it finds at start, and the
	// handler logs through slog's default: both into one file.
	var err error
	if e.logs, err = os.CreateTemp(t.TempDir(), "log"); err != nil {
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
	harness.NewProducerHarness(t, &dbProducer{}, harness.Options{Name: "db-producer", DB: pg.mgmt})
	harness.Eventually(t, 5*time.Second, "the aux server answers", func() bool {
		resp, err := http.Get(e.base + "/test-connection/")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusUnauthorized
	})
	os.Stdout = stdout
	return e
}

// body is the target's settings with over laid on top.
func (e *editorEnv) body(over map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range e.target {
		out[k] = v
	}
	for k, v := range over {
		out[k] = v
	}
	return out
}

// post calls Test Connection as the management API does and returns its
// answer, having checked that neither the answer nor the log so far holds a
// password or a secret's id.
func (e *editorEnv) post(t *testing.T, body map[string]any) (ok bool, errText, answer string) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, e.base+"/test-connection/", bytes.NewReader(raw))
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
	var got struct {
		OK    *bool  `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(out, &got); err != nil || got.OK == nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("answer %d %s, want 200 and {ok, …}", resp.StatusCode, out)
	}
	logged, err := os.ReadFile(e.logs.Name())
	if err != nil {
		t.Fatal(err)
	}
	for what, text := range map[string]string{"answer": string(out), "log": string(logged)} {
		for _, leak := range []string{edStoredPart, edWrong, edOther, "password=", e.storedID, e.wrongID, e.otherID} {
			if strings.Contains(text, leak) {
				t.Errorf("the %s holds %q: %s", what, leak, text)
			}
		}
	}
	return *got.OK, got.Error, string(out)
}

func TestEditorTestConnection_StoredPassword(t *testing.T) {
	e := newEditorEnv(t)
	const refused = "password authentication failed"
	for _, tt := range []struct {
		name    string
		over    map[string]any
		wantErr string // "": signs in
	}{
		{"stored only", map[string]any{"tenant_id": e.tenant, "password_secret_id": e.storedID}, ""},
		{"stored, with the empty password the builder sends", map[string]any{"tenant_id": e.tenant, "password": "", "password_secret_id": e.storedID}, ""},
		{"typed only", map[string]any{"tenant_id": e.tenant, "password": edStored}, ""},
		{"typed only, no tenant", map[string]any{"password": edStored}, ""},
		{"typed and wrong", map[string]any{"tenant_id": e.tenant, "password": edWrong}, refused},
		{"neither", map[string]any{"tenant_id": e.tenant}, refused},
		// The stored one wins, as when a message is delivered.
		{"both, the stored one right", map[string]any{"tenant_id": e.tenant, "password": edWrong, "password_secret_id": e.storedID}, ""},
		{"both, the typed one right", map[string]any{"tenant_id": e.tenant, "password": edStored, "password_secret_id": e.wrongID}, refused},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ok, errText, answer := e.post(t, e.body(tt.over))
			if ok != (tt.wantErr == "") || !strings.Contains(errText, tt.wantErr) {
				t.Errorf("answer %s, want error %q", answer, tt.wantErr)
			}
		})
	}
}

// A reference that may not be used is refused before the host is dialled, and
// the answer does not tell another workspace's secret from one that does not
// exist.
func TestEditorTestConnection_RefusedReferenceDialsNothing(t *testing.T) {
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

	const notFound = "could not read the stored credentials: resolve database.password_secret_id: stored secret not found"
	for _, tt := range []struct {
		name string
		over map[string]any
		want string
	}{
		{"unknown id", map[string]any{"tenant_id": e.tenant, "password_secret_id": uuid.NewString()}, notFound},
		{"another workspace's id", map[string]any{"tenant_id": e.tenant, "password_secret_id": e.otherID}, notFound},
		{"another workspace's id, with a typed password", map[string]any{"tenant_id": e.tenant, "password": edWrong, "password_secret_id": e.otherID}, notFound},
		{"no tenant", map[string]any{"password_secret_id": e.storedID}, "could not read the stored credentials: resolve database.password_secret_id: the request names no workspace"},
		{"a tenant that is not a string", map[string]any{"tenant_id": 7, "password_secret_id": e.storedID}, "could not read the stored credentials: resolve database.password_secret_id: the request names no workspace"},
		{"placeholder in the table", map[string]any{"tenant_id": e.tenant, "table": "{secret:" + e.storedID + "}"},
			"could not read the stored credentials: database.table holds a {secret:…} placeholder; only a credential setting may reference a stored secret (see docs/SECURITY.md)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.over["host"], tt.over["port"] = "127.0.0.1", l.Addr().(*net.TCPAddr).Port
			ok, errText, answer := e.post(t, e.body(tt.over))
			if ok || errText != tt.want {
				t.Errorf("answer %s, want error %q", answer, tt.want)
			}
		})
	}
	if n := dials.Load(); n != 0 {
		t.Errorf("the host was dialled %d times for a refused reference", n)
	}
}

// What the editor tests is what a delivery signs in with: with both settings
// present, the stored password, in both.
func TestEditorPrecedenceMatchesDelivery(t *testing.T) {
	e := newEditorEnv(t)
	connID := e.connection(node{id: "n1", cfg: e.body(map[string]any{"password": edWrong, "password_secret_id": e.storedID})})
	tcs, err := e.p.getTargetConnections(context.Background(), connID, e.tenant)
	if err != nil || len(tcs) != 1 {
		t.Fatalf("%d targets, %v", len(tcs), err)
	}
	if tcs[0].Config.Password != edStored {
		t.Fatal("a delivery would not use the stored password")
	}
}
