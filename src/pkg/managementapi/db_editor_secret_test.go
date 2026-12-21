package managementapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The database editor's calls reach the worker with the node's
// password_secret_id and the session's workspace (#887). The worker resolves
// the one for the other, so a workspace the body names, in any spelling, must
// not get through.
func TestDatabaseEditorCalls_ReferenceAndSessionTenant(t *testing.T) {
	const block = `{"host":"db.example.com","user":"u","database":"d","table":"t","sslmode":"require",` +
		`"password_secret_id":"11111111-1111-4111-8111-111111111111","tenant_id":"victim","Tenant_ID":"victim","TENANT_ID":"victim"}`
	discover := func(t *testing.T, tenant, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/schema-discovery/database", strings.NewReader(body))
		req.SetPathValue("source", "database")
		rec := httptest.NewRecorder()
		(&Handler{}).DiscoverSchema(rec, req.WithContext(ContextWithTenantID(context.Background(), tenant)))
		return rec
	}
	for _, tc := range []struct {
		name, wantPath string
		call           func(t *testing.T)
	}{
		{"test connection, source", "/db-consumer/9300/test-connection/", func(t *testing.T) {
			postTestConnection(t, "tenant-a", `{"type":"database","role":"consumer","tenant_id":"victim","database":`+block+`}`)
		}},
		{"test connection, destination", "/db-producer/9500/test-connection/", func(t *testing.T) {
			postTestConnection(t, "tenant-a", `{"type":"database","role":"producer","tenant_id":"victim","database":`+block+`}`)
		}},
		{"sample data", "/db-consumer/9300/sample-data/", func(t *testing.T) { postSample(t, "tenant-a", "database", block) }},
		{"schema", "/db-consumer/9300/schema/", func(t *testing.T) { discover(t, "tenant-a", block) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeWorker(t)
			pointWorkersAt(t, f)
			tc.call(t)
			path, _, body := f.last(t)
			if path != tc.wantPath {
				t.Errorf("worker path = %q, want %q", path, tc.wantPath)
			}
			if body["password_secret_id"] != "11111111-1111-4111-8111-111111111111" || body["sslmode"] != "require" {
				t.Errorf("worker got %v, want the node's password_secret_id and sslmode", body)
			}
			for k, v := range body {
				if strings.EqualFold(k, "tenant_id") && (k != "tenant_id" || v != "tenant-a") {
					t.Errorf("worker got %s = %v, want only the session's workspace", k, v)
				}
			}
			if body["tenant_id"] != "tenant-a" {
				t.Errorf("worker got tenant_id %v, want tenant-a", body["tenant_id"])
			}
		})
	}
}
