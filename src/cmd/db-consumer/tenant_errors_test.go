package main

import (
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// #819: test connection, sample data and schema discovery (the management
// API's schema-discovery proxy routes "database" here) answer the tenant. A
// dial error names the address the host name resolved to; the answer says
// what failed without it, the password never shows, and the server log keeps
// the detail. "localhost" stands for a name that resolves to an address the
// tenant never typed.
func TestEditorEndpoints_DialErrorsHideAddresses(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close() // nothing listens: connection refused
	body := `{"host":"localhost","port":` + strconv.Itoa(port) + `,"user":"u","password":"s3cr3t","database":"d","table":"items"}`

	var logs strings.Builder
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	for _, ep := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"test connection", handleTestConnection()},
		{"sample data", handleSampleData()},
		{"schema", handleSchema()},
	} {
		t.Run(ep.name, func(t *testing.T) {
			logs.Reset()
			w := httptest.NewRecorder()
			ep.handler(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
			out := w.Body.String()
			if !strings.Contains(out, `"ok":false`) || !strings.Contains(out, "connection refused") {
				t.Errorf("answer = %s, want ok=false and \"connection refused\"", out)
			}
			for _, leak := range []string{"127.0.0.1", "[::1]", "dial tcp", "s3cr3t"} {
				if strings.Contains(out, leak) {
					t.Errorf("answer %s leaks %q", out, leak)
				}
			}
			if !strings.Contains(logs.String(), strconv.Itoa(port)) {
				t.Errorf("server log should hold the detail, got %q", logs.String())
			}
		})
	}
}
