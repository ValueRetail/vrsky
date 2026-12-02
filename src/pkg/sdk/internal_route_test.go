package sdk

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ValueRetail/vrsky/pkg/workerauth"
)

// RegisterInternalHTTPHandler serves the route behind the WORKER_AUX_TOKEN
// check (#753); RegisterHTTPHandler stays open, for /webhook/ and the like.
func TestRegisterInternalHTTPHandler(t *testing.T) {
	const token = "sdk-test-token-0123456789abcdef"
	t.Setenv(workerauth.EnvToken, token)

	var c BaseConsumer
	c.init("db-consumer", nil)
	reached := 0
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached++ })
	c.RegisterInternalHTTPHandler("/test-connection/", h)
	c.RegisterHTTPHandler("/webhook/", h)

	routes := c.httpRoutes()
	if len(routes) != 2 || routes[0].pattern != "/test-connection/" {
		t.Fatalf("routes = %+v", routes)
	}
	call := func(i int, sent string) int {
		req := httptest.NewRequest(http.MethodPost, routes[i].pattern, strings.NewReader(`{}`))
		if sent != "" {
			req.Header.Set(workerauth.Header, sent)
		}
		rec := httptest.NewRecorder()
		routes[i].handler.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := call(0, ""); code != http.StatusUnauthorized || reached != 0 {
		t.Fatalf("internal route without the token: status %d, handler reached %d times", code, reached)
	}
	if code := call(0, "wrong"); code != http.StatusUnauthorized || reached != 0 {
		t.Fatalf("internal route with a wrong token: status %d, handler reached %d times", code, reached)
	}
	if code := call(0, token); code != http.StatusOK || reached != 1 {
		t.Fatalf("internal route with the token: status %d, handler reached %d times", code, reached)
	}
	if code := call(1, ""); code != http.StatusOK || reached != 2 {
		t.Fatalf("plain route: status %d, handler reached %d times", code, reached)
	}
}
