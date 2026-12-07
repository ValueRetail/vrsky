package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ValueRetail/vrsky/pkg/safeurl/safeurltest"
)

// #819: schema discovery (the management API's schema-discovery proxy routes
// "salesforce" here) and the sample-data preview answer the tenant. A
// transport error quotes the request URL and the address it dialled, and one
// from the token service names this platform's own service; the answer says
// what failed without them, and the server log keeps the detail.
func TestEditorEndpoints_ErrorsHideURLsAndAddresses(t *testing.T) {
	const body = `{"tenant_id":"tenant-x","instance_url":"https://acme.my.salesforce.com","oauth_grant_id":"g1","soql":"SELECT Id FROM Account"}`
	for _, ep := range []struct {
		name    string
		handler func(*salesforceConsumer) http.HandlerFunc
	}{
		{"schema", (*salesforceConsumer).handleSchema},
		{"sample data", (*salesforceConsumer).handleSampleData},
	} {
		t.Run(ep.name+"/request", func(t *testing.T) {
			safeurltest.CheckSampleData(t, body, func(client *http.Client, logger *slog.Logger) http.HandlerFunc {
				return ep.handler(&salesforceConsumer{
					httpClient:   client,
					logger:       logger,
					resolveToken: func(context.Context, string, string, bool) (string, error) { return "fake-token", nil },
				})
			})
		})
		t.Run(ep.name+"/token service", func(t *testing.T) {
			for _, tc := range safeurltest.Cases() {
				t.Run(tc.Name, func(t *testing.T) {
					c := &salesforceConsumer{
						httpClient: &http.Client{Transport: safeurltest.FailingTransport{Err: tc.Err}},
						logger:     slog.New(slog.DiscardHandler),
						resolveToken: func(context.Context, string, string, bool) (string, error) {
							return "", fmt.Errorf("oauth token service: %w", tc.Err)
						},
					}
					out := post(t, ep.handler(c), body)
					if !strings.Contains(out, `"ok":false`) || !strings.Contains(out, tc.Want) {
						t.Errorf("answer = %s, want ok=false and %q", out, tc.Want)
					}
					for _, leak := range []string{safeurltest.Resolver, safeurltest.Addr, safeurltest.Secret, "dial tcp", "lookup"} {
						if strings.Contains(out, leak) {
							t.Errorf("answer %s leaks %q", out, leak)
						}
					}
				})
			}
		})
	}
}

func post(t *testing.T, h http.HandlerFunc, body string) string {
	t.Helper()
	w := httptest.NewRecorder()
	h(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
	return w.Body.String()
}
