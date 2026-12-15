package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// What withStoredPassword hands on and what it stops, without a server (#887).
// editor_secret_pg_test.go has the sign-ins.
func TestWithStoredPassword(t *testing.T) {
	const tenant = `"tenant_id":"t1"`
	ref := `"password_secret_id":"` + harness.LeakSecretID + `"`
	tests := []struct {
		name, method, body string
		status             int
		next               string // what the handler gets; "": it never runs
		answer             string // in the refusal
	}{
		{"reference", http.MethodPost, `{"host":"h",` + tenant + `,` + ref + `}`, 200,
			`{"host":"h","password":"` + harness.LeakSecret + `","tenant_id":"t1"}`, ""},
		{"typed password goes through untouched", http.MethodPost, `{"port":5432,"password":"typed"}`, 200,
			`{"port":5432,"password":"typed"}`, ""},
		{"reference without a tenant", http.MethodPost, `{"host":"h",` + ref + `}`, 200, "", "names no workspace"},
		{"placeholder in another setting", http.MethodPost, `{"query":"` + harness.LeakPlaceholder + `",` + tenant + `}`, 200, "", "database.query holds"},
		{"not JSON", http.MethodPost, `{"host":`, 400, "", "invalid JSON"},
		{"two values", http.MethodPost, `{"host":"h"} {` + ref + `}`, 400, "", "invalid JSON"},
		{"empty", http.MethodPost, ``, 400, "", "invalid JSON"},
		{"too large", http.MethodPost, `{"query":"` + strings.Repeat("x", maxEditorBody) + `"}`, 400, "", "invalid JSON"},
		{"GET", http.MethodGet, `{"host":"h"}`, 405, "", "not allowed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, _ := harness.LeakSecretsDB(t)
			var got string
			h := withStoredPassword(db, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				got = string(raw)
				if r.ContentLength != int64(len(raw)) {
					t.Errorf("Content-Length %d for %d bytes", r.ContentLength, len(raw))
				}
			}))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tt.method, "/", strings.NewReader(tt.body)))
			if rec.Code != tt.status || got != tt.next || !strings.Contains(rec.Body.String(), tt.answer) {
				t.Errorf("status %d, handler got %q, answer %s; want %d, %q and %q", rec.Code, got, rec.Body.String(), tt.status, tt.next, tt.answer)
			}
			if strings.Contains(rec.Body.String(), harness.LeakSecret) {
				t.Errorf("the answer holds the secret: %s", rec.Body.String())
			}
		})
	}
}
