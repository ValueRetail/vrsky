package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The test-connection endpoint refuses a config with no host (#753): lib/pq
// would dial the pod's own :5432.
func TestTestConnectionRefusesEmptyHost(t *testing.T) {
	for _, body := range []string{`{"user":"u","database":"d"}`, `{"host":" ","user":"u"}`} {
		rec := httptest.NewRecorder()
		testConnectionHandler()(rec, httptest.NewRequest(http.MethodPost, "/test-connection/", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"host required"`) {
			t.Errorf("body %s: status %d answer %s, want 400 host required", body, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("sends CORS")
		}
	}
}
