package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The editor endpoints refuse a config with no host (#753). lib/pq reads an
// empty host as "the default", which in the pod is its own :5432: the call
// would test, sample or describe whatever listens there, not the tenant's
// database.
func TestEditorEndpointsRefuseEmptyHost(t *testing.T) {
	handlers := map[string]http.HandlerFunc{
		"test-connection": handleTestConnection(),
		"sample-data":     handleSampleData(),
		"schema":          handleSchema(),
	}
	bodies := map[string]string{
		"missing":    `{"port":5432,"user":"u","database":"d","table":"t"}`,
		"empty":      `{"host":"","user":"u","database":"d","table":"t"}`,
		"whitespace": `{"host":"  ","user":"u","database":"d","table":"t"}`,
	}
	for name, h := range handlers {
		for bname, body := range bodies {
			t.Run(name+"/"+bname, func(t *testing.T) {
				rec := httptest.NewRecorder()
				h(rec, httptest.NewRequest(http.MethodPost, "/"+name+"/", strings.NewReader(body)))
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
				}
				var out map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
					t.Fatalf("answer is not JSON: %q", rec.Body.String())
				}
				if out["ok"] != false || out["error"] != "host required" {
					t.Fatalf("answer = %v, want ok:false and \"host required\"", out)
				}
			})
		}
	}
}

// No CORS on the editor endpoints: only the management API calls them.
func TestEditorEndpointsSendNoCORS(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"test-connection": handleTestConnection(),
		"sample-data":     handleSampleData(),
		"schema":          handleSchema(),
	} {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodPost, "/"+name+"/", strings.NewReader(`{"host":""}`)))
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%s sends Access-Control-Allow-Origin %q", name, got)
		}
	}
}
