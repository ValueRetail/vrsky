package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// The editor endpoints take instance_url from the request body and send the
// tenant's Salesforce bearer token there (#753). A URL that is not a
// Salesforce org is refused before the token is fetched or anything is sent.
func TestEditorEndpointsRefuseNonSalesforceInstance(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"done":true,"records":[]}`))
	}))
	t.Cleanup(srv.Close)

	var tokens atomic.Int32
	c := &salesforceConsumer{
		httpClient: srv.Client(),
		logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		resolveToken: func(context.Context, string, string, bool) (string, error) {
			tokens.Add(1)
			return "fake-token", nil
		},
		// allowPrivate false: production.
	}
	handlers := map[string]http.HandlerFunc{"schema": c.handleSchema(), "sample-data": c.handleSampleData()}
	for _, u := range []string{
		"http://postgres.vrsky-platform.svc/x?y=",
		"https://vrsky-management-api.vrsky-platform.svc.cluster.local",
		"https://10.0.0.5",
		"https://example.com",
		srv.URL, // a local server, without the dev switch
		"https://acme.my.salesforce.com@evil.example",
	} {
		for name, h := range handlers {
			body, _ := json.Marshal(map[string]string{
				"tenant_id": "t", "instance_url": u, "oauth_grant_id": "g1", "soql": "SELECT Id FROM Account",
			})
			rec := httptest.NewRecorder()
			h(rec, httptest.NewRequest(http.MethodPost, "/"+name+"/", strings.NewReader(string(body))))
			var out struct {
				OK    bool   `json:"ok"`
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("%s %s: answer is not JSON: %q", name, u, rec.Body.String())
			}
			if out.OK || !strings.Contains(out.Error, "instance_url") {
				t.Errorf("%s %s: answer %+v, want ok:false naming instance_url", name, u, out)
			}
		}
	}
	if hits.Load() != 0 || tokens.Load() != 0 {
		t.Fatalf("server hit %d times, token resolved %d times; want neither", hits.Load(), tokens.Load())
	}
}

// A non-2xx answer is described by its status and Salesforce's error code,
// never by the body: the editor endpoints relay the text to the browser.
func TestErrorAnswerIsNotEchoed(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"salesforce error list", `[{"message":"internal-secret-text","errorCode":"MALFORMED_QUERY"}]`, "salesforce answered 400 Bad Request (MALFORMED_QUERY)"},
		{"not salesforce", `internal-secret-text`, "salesforce answered 400 Bad Request"},
		{"odd error code", `[{"message":"x","errorCode":"internal-secret-text"}]`, "salesforce answered 400 Bad Request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)
			c := &salesforceConsumer{
				httpClient:   srv.Client(),
				allowPrivate: true, // srv is a local mock
				logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
				resolveToken: func(context.Context, string, string, bool) (string, error) { return "fake-token", nil },
			}
			body, _ := json.Marshal(map[string]string{
				"tenant_id": "t", "instance_url": srv.URL, "oauth_grant_id": "g1", "soql": "SELECT Id FROM Account",
			})
			rec := httptest.NewRecorder()
			c.handleSampleData()(rec, httptest.NewRequest(http.MethodPost, "/sample-data/", strings.NewReader(string(body))))
			if strings.Contains(rec.Body.String(), "internal-secret-text") {
				t.Fatalf("the answer quotes the upstream body: %s", rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("answer %s, want it to contain %q", rec.Body.String(), tc.want)
			}
		})
	}
}
