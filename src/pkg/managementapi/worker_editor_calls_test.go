package managementapi

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/ValueRetail/vrsky/pkg/workerauth"
)

// The builder's editor calls to the workers (#753): Test Connection, sample
// data, schema discovery and the converter preview go through this API, which
// sets the tenant from the session, applies the URL rules, and sends the
// internal token the workers require.

const testAuxToken = "test-aux-token-0123456789abcdef"

// fakeWorker records what the API sent and answers with reply.
type fakeWorker struct {
	mu     sync.Mutex
	paths  []string
	tokens []string
	bodies []map[string]any
	status int
	reply  string
	srv    *httptest.Server
}

func newFakeWorker(t *testing.T) *fakeWorker {
	t.Helper()
	f := &fakeWorker{status: http.StatusOK, reply: `{"ok":true,"data":[{"a":1}]}`}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.paths = append(f.paths, r.URL.Path)
		f.tokens = append(f.tokens, r.Header.Get(workerauth.Header))
		f.bodies = append(f.bodies, body)
		status, reply := f.status, f.reply
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeWorker) hits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.paths)
}

func (f *fakeWorker) last(t *testing.T) (path, token string, body map[string]any) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.paths) == 0 {
		t.Fatal("the worker was not called")
	}
	n := len(f.paths) - 1
	return f.paths[n], f.tokens[n], f.bodies[n]
}

// pointWorkersAt sends every worker address the API builds to srv, with the
// service and port as the first two path segments, the way
// WORKER_ADDR_TEMPLATE does in AKS with a host name. It also sets the token
// and turns the dev escape hatch for private addresses off.
func pointWorkersAt(t *testing.T, f *fakeWorker) {
	t.Helper()
	t.Setenv(workerAddrTemplateEnv, f.srv.URL+"/%s/%d")
	t.Setenv(workerauth.EnvToken, testAuxToken)
	t.Setenv("ALLOW_PRIVATE_UPSTREAMS", "")
}

func postTestConnection(t *testing.T, tenantID, body string) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/connections/test", strings.NewReader(body))
	req = req.WithContext(ContextWithTenantID(req.Context(), tenantID))
	rec := httptest.NewRecorder()
	(&Handler{}).TestConnection(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return out
}

func postSample(t *testing.T, tenantID, source, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/connector-sample/"+source, strings.NewReader(body))
	req.SetPathValue("source", source)
	req = req.WithContext(ContextWithTenantID(context.Background(), tenantID))
	rec := httptest.NewRecorder()
	(&Handler{}).ConnectorSample(rec, req)
	return rec
}

// Every type Test Connection supports reaches its worker through
// WORKER_ADDR_TEMPLATE (not a bare compose name), with the token, and with
// the session's tenant even when the draft names another one.
func TestTestConnection_WorkerAddressTokenAndTenant(t *testing.T) {
	cases := []struct {
		name, body, wantPath string
	}{
		{"database consumer", `{"type":"database","database":{"host":"db.example.com","tenant_id":"victim"}}`, "/db-consumer/9300/test-connection/"},
		{"database producer", `{"type":"database","role":"producer","database":{"host":"db.example.com","tenant_id":"victim"}}`, "/db-producer/9500/test-connection/"},
		{"sftp", `{"type":"sftp","sftp":{"host":"sftp.example.com","password_secret_id":"b-secret","tenant_id":"victim"}}`, "/sftp-consumer/9210/test-connection/"},
		{"kafka", `{"type":"kafka","kafka":{"brokers":"k.example.com:9092","tenant_id":"victim"}}`, "/kafka-consumer/9220/test-connection/"},
		{"rabbitmq", `{"type":"rabbitmq","rabbitmq":{"url":"amqps://mq.example.com","tenant_id":"victim"}}`, "/rabbitmq-consumer/9230/test-connection/"},
		{"nats", `{"type":"nats","nats":{"servers":["tls://n.example.com:4222"],"password_secret_id":"b-secret","tenant_id":"victim"}}`, "/nats-consumer/9340/test-connection/"},
		{"cloud storage", `{"type":"cloud_storage","cloud_storage":{"bucket":"b","tenant_id":"victim"}}`, "/cloud-storage-consumer/9240/test-connection/"},
		{"file", `{"type":"file","file":{"path":"/data/in"}}`, "/file-consumer/9200/sample-data/"},
		{"api", `{"type":"api","api":{"base_url":"https://api.example.com","endpoints":[{"path":"/v1"}]}}`, "/api-consumer/9800/sample-data/"},
		{"salesforce", `{"type":"salesforce","salesforce":{"instance_url":"https://x.my.salesforce.com","oauth_grant_id":"g","soql":"SELECT Id FROM Account"}}`, "/salesforce-consumer/9250/schema/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeWorker(t)
			pointWorkersAt(t, f)
			out := postTestConnection(t, "tenant-a", tc.body)
			if out["ok"] != true {
				t.Fatalf("answer = %v, want the worker's ok:true", out)
			}
			path, token, body := f.last(t)
			if path != tc.wantPath {
				t.Errorf("worker path = %q, want %q", path, tc.wantPath)
			}
			if token != testAuxToken {
				t.Errorf("worker got token %q, want the configured one", token)
			}
			if body["tenant_id"] != "tenant-a" {
				t.Errorf("worker got tenant_id %v, want the session's tenant-a: a draft must not name "+
					"another workspace whose secrets the worker would resolve", body["tenant_id"])
			}
		})
	}
}

// A draft whose URL breaks the save-time rules is refused before any worker
// is called.
func TestTestConnection_RefusesPrivateAddress(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{"api metadata service", `{"type":"api","api":{"base_url":"http://169.254.169.254","endpoints":[{"path":"/latest"}]}}`, "private, loopback or link-local"},
		{"api cluster address", `{"type":"api","api":{"base_url":"http://10.0.0.5:8080"}}`, "private, loopback or link-local"},
		{"nats private server", `{"type":"nats","nats":{"servers":["tls://10.1.2.3:4222"]}}`, ""},
		{"salesforce in-cluster instance", `{"type":"salesforce","salesforce":{"instance_url":"https://vrsky-management-api.vrsky-platform.svc.cluster.local","oauth_grant_id":"g","soql":"SELECT Id FROM Account"}}`, "must be a Salesforce address"},
		{"salesforce over http", `{"type":"salesforce","salesforce":{"instance_url":"http://acme.my.salesforce.com","oauth_grant_id":"g","soql":"SELECT Id FROM Account"}}`, "must use https"},
		{"salesforce private address", `{"type":"salesforce","salesforce":{"instance_url":"https://10.0.0.5","oauth_grant_id":"g","soql":"SELECT Id FROM Account"}}`, "private, loopback or link-local"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeWorker(t)
			pointWorkersAt(t, f)
			out := postTestConnection(t, "tenant-a", tc.body)
			msg, _ := out["error"].(string)
			if out["ok"] != false || msg == "" {
				t.Fatalf("answer = %v, want ok:false with the rule's message", out)
			}
			if tc.want != "" && !strings.Contains(msg, tc.want) {
				t.Errorf("error %q, want it to contain %q", msg, tc.want)
			}
			if strings.Contains(msg, "node draft") {
				t.Errorf("error %q names the placeholder node id", msg)
			}
			if f.hits() != 0 {
				t.Errorf("the worker was called %d times for a refused address", f.hits())
			}
		})
	}
}

// Without a token on the API the call is not made: the worker would refuse it.
func TestTestConnection_NoTokenNoCall(t *testing.T) {
	f := newFakeWorker(t)
	pointWorkersAt(t, f)
	t.Setenv(workerauth.EnvToken, "")
	out := postTestConnection(t, "tenant-a", `{"type":"sftp","sftp":{"host":"sftp.example.com"}}`)
	if out["ok"] != false || !strings.Contains(out["error"].(string), workerauth.EnvToken) {
		t.Fatalf("answer = %v, want ok:false naming %s", out, workerauth.EnvToken)
	}
	if f.hits() != 0 {
		t.Fatalf("the worker was called without a token")
	}
}

// A worker that refuses the token is reported as a token mismatch, not as
// the worker's bare 401 text.
func TestTestConnection_WorkerRefusesToken(t *testing.T) {
	f := newFakeWorker(t)
	pointWorkersAt(t, f)
	f.status, f.reply = http.StatusUnauthorized, `{"ok":false,"error":"`+workerauth.MsgUnauthorized+`"}`
	out := postTestConnection(t, "tenant-a", `{"type":"kafka","kafka":{"brokers":"k.example.com:9092"}}`)
	if out["ok"] != false || out["error"] != msgTokenMismatch {
		t.Fatalf("answer = %v, want the token-mismatch message", out)
	}
}

// Sample data goes to each source's /sample-data/ (database and Salesforce
// included, which discovery sends to /schema/), with the token and the
// session's tenant.
func TestConnectorSample_ForwardsWithTokenAndSessionTenant(t *testing.T) {
	cases := []struct{ source, body, wantPath string }{
		{"database", `{"host":"db.example.com","table":"t","limit":5,"tenant_id":"victim"}`, "/db-consumer/9300/sample-data/"},
		{"salesforce", `{"instance_url":"https://x.my.salesforce.com","oauth_grant_id":"g","soql":"SELECT Id FROM Account","tenant_id":"victim"}`, "/salesforce-consumer/9250/sample-data/"},
		{"kafka", `{"brokers":"k.example.com:9092","topic":"t","tenant_id":"victim"}`, "/kafka-consumer/9220/sample-data/"},
		{"business_central", `{"client_id":"c","client_secret_secret_id":"b-secret","tenant_id":"victim"}`, "/business-central-consumer/9310/sample-data/"},
		// encoding/json on the worker matches keys without regard to case.
		{"rabbitmq", `{"url":"amqp://mq.example.com","queue":"q","Tenant_ID":"victim","TENANT_ID":"victim"}`, "/rabbitmq-consumer/9230/sample-data/"},
	}
	for _, tc := range cases {
		t.Run(tc.source, func(t *testing.T) {
			f := newFakeWorker(t)
			pointWorkersAt(t, f)
			rec := postSample(t, "tenant-a", tc.source, tc.body)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
				t.Fatalf("status %d body %s, want the worker's answer", rec.Code, rec.Body.String())
			}
			path, token, body := f.last(t)
			if path != tc.wantPath {
				t.Errorf("worker path = %q, want %q", path, tc.wantPath)
			}
			if token != testAuxToken {
				t.Errorf("worker got token %q, want the configured one", token)
			}
			if body["tenant_id"] != "tenant-a" {
				t.Errorf("worker got tenant_id %v, want the session's", body["tenant_id"])
			}
			for k := range body {
				if k != "tenant_id" && strings.EqualFold(k, "tenant_id") {
					t.Errorf("worker got a second tenant key %q", k)
				}
			}
		})
	}
}

// A worker that answers with a redirect does not get the token passed on:
// net/http would forward X-Worker-Aux-Token to the new location, whatever
// the host.
func TestEditorCalls_DoNotFollowRedirects(t *testing.T) {
	var mu sync.Mutex
	var leaked []string
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		leaked = append(leaked, r.Header.Get(workerauth.Header))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(elsewhere.Close)

	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		f := newFakeWorker(t)
		pointWorkersAt(t, f)
		f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere.URL+"/collect", status)
		})

		out := postTestConnection(t, "tenant-a", `{"type":"kafka","kafka":{"brokers":"k.example.com:9092","topic":"t"}}`)
		if out["ok"] != false || out["error"] != msgRedirect {
			t.Errorf("test connection, worker %d: answer %v, want ok:false and the redirect message", status, out)
		}
		rec := postSample(t, "tenant-a", "kafka", `{"brokers":"k.example.com:9092","topic":"t"}`)
		if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), msgRedirect) {
			t.Errorf("sample, worker %d: status %d body %s, want 502 and the redirect message", status, rec.Code, rec.Body.String())
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(leaked) != 0 {
		t.Fatalf("the redirect was followed %d times, carrying tokens %q", len(leaked), leaked)
	}
}

// An answer over the cap is refused, not cut short into broken JSON under a
// 200; a sample up to the cap gets through.
func TestConnectorSample_AnswerSize(t *testing.T) {
	f := newFakeWorker(t)
	pointWorkersAt(t, f)
	pad := strings.Repeat("x", 1<<20) // well past the discovery cap, under the sample cap
	f.reply = `{"ok":true,"data":"` + pad + `"}`
	rec := postSample(t, "tenant-a", "file", `{"path":"/in"}`)
	if rec.Code != http.StatusOK || rec.Body.Len() != len(f.reply) {
		t.Fatalf("1 MiB sample: status %d, %d bytes; want 200 and the whole answer", rec.Code, rec.Body.Len())
	}

	f.reply = `{"ok":true,"data":"` + strings.Repeat("x", maxSampleAnswer) + `"}`
	rec = postSample(t, "tenant-a", "file", `{"path":"/in"}`)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "larger than") {
		t.Fatalf("oversize sample: status %d body %.200s, want 502", rec.Code, rec.Body.String())
	}
}

func TestConnectorSample_RefusesPrivateAddressAndUnknownSource(t *testing.T) {
	f := newFakeWorker(t)
	pointWorkersAt(t, f)

	rec := postSample(t, "tenant-a", "api", `{"base_url":"http://192.168.1.10","path":"/"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "private, loopback or link-local") {
		t.Fatalf("private base_url: status %d body %s, want 400 with the rule's message", rec.Code, rec.Body.String())
	}
	// The API source's path may be a full URL, which replaces base_url.
	rec = postSample(t, "tenant-a", "api", `{"base_url":"https://api.example.com","path":"http://169.254.169.254/latest/meta-data/"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "private, loopback or link-local") {
		t.Fatalf("private path URL: status %d body %s, want 400 with the rule's message", rec.Code, rec.Body.String())
	}
	// Salesforce: the worker would send the tenant's bearer token to
	// instance_url and relay the answer, for the sample and for discovery.
	for _, u := range []string{"http://postgres.vrsky-platform.svc/x?y=", "https://vrsky-management-api.vrsky-platform.svc.cluster.local", "https://10.0.0.5"} {
		rec = postSample(t, "tenant-a", "salesforce", `{"instance_url":"`+u+`","oauth_grant_id":"g","soql":"SELECT Id FROM Account"}`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "instance_url") {
			t.Fatalf("salesforce sample %s: status %d body %s, want 400 naming instance_url", u, rec.Code, rec.Body.String())
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/schema-discovery/salesforce",
			strings.NewReader(`{"instance_url":"`+u+`","oauth_grant_id":"g","soql":"SELECT Id FROM Account"}`))
		req.SetPathValue("source", "salesforce")
		req = req.WithContext(ContextWithTenantID(context.Background(), "tenant-a"))
		drec := httptest.NewRecorder()
		(&Handler{}).DiscoverSchema(drec, req)
		if drec.Code != http.StatusBadRequest {
			t.Fatalf("salesforce discovery %s: status %d body %s, want 400", u, drec.Code, drec.Body.String())
		}
	}
	rec = postSample(t, "tenant-a", "sitoo", `{"base_url":"https://10.0.0.1/api","api_id":"x"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("private sitoo base_url: status %d body %s, want 400", rec.Code, rec.Body.String())
	}
	rec = postSample(t, "tenant-a", "../../etc", `{}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown source: status %d, want 404", rec.Code)
	}
	rec = postSample(t, "tenant-a", "kafka", `null`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("null body: status %d, want 400", rec.Code)
	}
	if f.hits() != 0 {
		t.Fatalf("the worker was called %d times", f.hits())
	}
}

// A worker's 401 must not reach the browser as 401: the UI reads that as an
// expired session and logs the user out.
func TestConnectorSample_WorkerRefusalIsNot401(t *testing.T) {
	for _, tc := range []struct {
		status int
		reply  string
		want   string
	}{
		{http.StatusUnauthorized, `{"ok":false,"error":"` + workerauth.MsgUnauthorized + `"}`, msgTokenMismatch},
		{http.StatusServiceUnavailable, `{"ok":false,"error":"` + workerauth.MsgNotConfigured + `"}`, workerauth.MsgNotConfigured},
	} {
		f := newFakeWorker(t)
		pointWorkersAt(t, f)
		f.status, f.reply = tc.status, tc.reply
		rec := postSample(t, "tenant-a", "kafka", `{"brokers":"k.example.com:9092","topic":"t"}`)
		if rec.Code != http.StatusBadGateway {
			t.Errorf("worker %d: API answered %d, want 502", tc.status, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("worker %d: body %s, want %q", tc.status, rec.Body.String(), tc.want)
		}
	}

	// The API without a token answers 503 and calls nothing.
	f := newFakeWorker(t)
	pointWorkersAt(t, f)
	t.Setenv(workerauth.EnvToken, "")
	rec := postSample(t, "tenant-a", "kafka", `{"brokers":"k.example.com:9092","topic":"t"}`)
	if rec.Code != http.StatusServiceUnavailable || f.hits() != 0 {
		t.Fatalf("no token: status %d, worker hits %d; want 503 and no call", rec.Code, f.hits())
	}
}

func TestConverterPreview_Forwards(t *testing.T) {
	f := newFakeWorker(t)
	pointWorkersAt(t, f)
	f.reply = `{"result":{"x":1}}`
	body := `{"mappings":[{"source":"a","target":"x"}],"sample_data":"{\"a\":1}"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/converter-preview", strings.NewReader(body))
	req = req.WithContext(ContextWithTenantID(req.Context(), "tenant-a"))
	rec := httptest.NewRecorder()
	(&Handler{}).ConverterPreview(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"result"`) {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	path, token, got := f.last(t)
	if path != "/data-converter/9600/preview/" {
		t.Errorf("path = %q", path)
	}
	if token != "" {
		t.Errorf("the preview sent the internal token to an endpoint that does not check it")
	}
	if got["sample_data"] != `{"a":1}` {
		t.Errorf("body not forwarded as sent: %v", got)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/v1/converter-preview", strings.NewReader(`not json`))
	req = req.WithContext(ContextWithTenantID(req.Context(), "tenant-a"))
	rec = httptest.NewRecorder()
	(&Handler{}).ConverterPreview(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid JSON: status %d, want 400", rec.Code)
	}
}

// The editor routes need a session with the editor role in the X-Tenant-ID
// workspace: no session, a viewer, and a member of another workspace are all
// refused before anything is forwarded.
func TestEditorCallRoutes_RequireEditorInTheTenant(t *testing.T) {
	f := newFakeWorker(t)
	pointWorkersAt(t, f)

	repo := newRBACMock()
	repo.addUserSession("tok-editor", "user-ed", tenantA, "editor")
	repo.addUserSession("tok-viewer", "user-view", tenantA, "viewer")
	repo.addUserSession("tok-other", "user-b", tenantB, "editor")
	h := NewHandler(repo, NewValidator())

	routes := []struct{ path, body string }{
		{"/api/v1/connections/test", `{"type":"kafka","kafka":{"brokers":"k.example.com:9092"}}`},
		{"/api/v1/connector-sample/kafka", `{"brokers":"k.example.com:9092","topic":"t"}`},
		{"/api/v1/schema-discovery/kafka", `{"brokers":"k.example.com:9092","topic":"t"}`},
		{"/api/v1/converter-preview", `{"mappings":[],"sample_data":"{}"}`},
	}
	for _, rt := range routes {
		var body any
		_ = json.Unmarshal([]byte(rt.body), &body)
		before := f.hits()
		for _, bearer := range []string{"", "tok-viewer", "tok-other"} {
			w := runHTTPAs(t, h, http.MethodPost, rt.path, tenantA, bearer, body)
			if w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden {
				t.Errorf("POST %s as %q: status %d, want 401/403", rt.path, bearer, w.Code)
			}
		}
		if n := f.hits() - before; n != 0 {
			t.Fatalf("POST %s: a refused caller reached the worker (%d calls)", rt.path, n)
		}
		w := runHTTPAs(t, h, http.MethodPost, rt.path, tenantA, "tok-editor", body)
		if w.Code != http.StatusOK || f.hits() != before+1 {
			t.Errorf("POST %s as editor: status %d (%s), worker calls %d; want 200 and one call",
				rt.path, w.Code, w.Body.String(), f.hits()-before)
		}
	}
}

// TestSampleSourcesMatchUI pins sampleSources to the source types the
// builder fetches samples for, like TestSchemaSourcesMatchUI does for
// discovery.
func TestSampleSourcesMatchUI(t *testing.T) {
	src, err := readRepoFile("ui", "src", "components", "Pipeline", "PropertyEditor.tsx")
	if err != nil {
		t.Skipf("UI source not available (%v)", err)
	}
	ui := map[string]bool{}
	for _, m := range regexp.MustCompile(`fetchConnectorSample\('([a-z0-9_]+)'`).FindAllStringSubmatch(src, -1) {
		ui[m[1]] = true
	}
	if len(ui) == 0 {
		t.Fatal("parsed no fetchConnectorSample calls from PropertyEditor.tsx; update this test")
	}
	for name := range ui {
		if _, ok := sampleSources[name]; !ok {
			t.Errorf("the builder samples %q, which is not on the API allowlist", name)
		}
	}
	for name := range sampleSources {
		if !ui[name] {
			t.Errorf("the API samples %q, which the builder never asks for", name)
		}
	}
}

// TestUIHasNoWorkerPorts: the shipped UI calls no worker port. The workers
// answer only this API, so a fetch at http://localhost:9x00 works nowhere
// (#753). Two stay, both dev only: config/env.ts's dev default for the
// webhook ingress (plus a comment quoting the old bug) and the webhook tunnel
// control in PropertyEditor, gated on appConfig.isDev. Run with -count=1.
func TestUIHasNoWorkerPorts(t *testing.T) {
	root := filepath.Join("..", "..", "..", "ui", "src")
	if _, err := os.Stat(root); err != nil {
		t.Skipf("UI source not available (%v)", err)
	}
	allowed := map[string]int{
		filepath.Join("config", "env.ts"):                             3,
		filepath.Join("components", "Pipeline", "PropertyEditor.tsx"): 1,
	}
	port := regexp.MustCompile("['\"`]http://localhost:9\\d{3}")
	files := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name := d.Name()
		if !(strings.HasSuffix(name, ".ts") || strings.HasSuffix(name, ".tsx")) || strings.Contains(name, ".test.") {
			return nil
		}
		files++
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if n := len(port.FindAllIndex(b, -1)); n > allowed[rel] {
			t.Errorf("%s has %d hardcoded http://localhost:9x00 URLs (allowed %d): call the management API instead",
				rel, n, allowed[rel])
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 50 {
		t.Fatalf("read only %d UI files; the walk is broken", files)
	}
}

func TestWithTenant(t *testing.T) {
	for _, tc := range []struct {
		in      string
		wantErr bool
	}{
		{`{"a":1,"tenant_id":"victim"}`, false},
		{`{"a":1,"Tenant_ID":"victim","tenant_ID":"victim"}`, false},
		{``, false},
		{`null`, false},
		{`[1]`, true},
		{`"x"`, true},
	} {
		out, err := withTenant([]byte(tc.in), "tenant-a")
		if (err != nil) != tc.wantErr {
			t.Errorf("withTenant(%q) err = %v, wantErr %v", tc.in, err, tc.wantErr)
			continue
		}
		if err != nil {
			continue
		}
		var m map[string]any
		if json.Unmarshal(out, &m) != nil || m["tenant_id"] != "tenant-a" {
			t.Errorf("withTenant(%q) = %s, want tenant_id tenant-a", tc.in, out)
		}
		for k := range m {
			if k != "tenant_id" && strings.EqualFold(k, "tenant_id") {
				t.Errorf("withTenant(%q) = %s, kept %q", tc.in, out, k)
			}
		}
	}
}
