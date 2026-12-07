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

// #819: the test-connection and sample-data answers are read by the tenant.
// A dial error names the address the host name resolved to (and a DNS error
// the cluster resolver); the answer says what failed without it, and the
// server log keeps the detail. "localhost" stands for a name that resolves to
// an address the tenant never typed.
func TestEditorEndpoints_DialErrorsHideAddresses(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close() // nothing listens: connection refused
	body := `{"url":"amqp://localhost:` + strconv.Itoa(port) + `/","username":"u","password":"s3cr3t","queue":"q"}`
	for _, ep := range []struct {
		name    string
		handler func(*rabbitConsumer) http.HandlerFunc
	}{
		{"test connection", (*rabbitConsumer).handleTestConnection},
		{"sample data", (*rabbitConsumer).handleSampleData},
	} {
		t.Run(ep.name, func(t *testing.T) {
			var logs strings.Builder
			c := &rabbitConsumer{logger: slog.New(slog.NewTextHandler(&logs, nil)), dial: realDial, sample: realRabbitSample}
			w := httptest.NewRecorder()
			ep.handler(c)(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
			out := w.Body.String()
			// "localhost" may be dialled on ::1 first; where lo has no IPv6
			// that fails as "connection failed".
			if !strings.Contains(out, `"ok":false`) || (!strings.Contains(out, "connection refused") && !strings.Contains(out, "connection failed")) {
				t.Errorf("answer = %s, want ok=false and the refusal", out)
			}
			for _, leak := range []string{"127.0.0.1", "[::1]", "dial tcp"} {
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

// An AMQP URL that does not parse comes back as a *url.Error quoting it,
// password included; the answer says only that the URL is not valid.
func TestTestConnection_BadURLHidesPassword(t *testing.T) {
	c := &rabbitConsumer{logger: slog.New(slog.DiscardHandler), dial: realDial, sample: realRabbitSample}
	w := httptest.NewRecorder()
	c.handleTestConnection()(w, httptest.NewRequest(http.MethodPost, "/",
		strings.NewReader(`{"url":"amqp://u:s3cr3t@rabbit.example.com:notaport/","queue":"q"}`)))
	if out, want := w.Body.String(), `"error":"amqp dial: URL is not valid"`; !strings.Contains(out, want) || strings.Contains(out, "s3cr3t") {
		t.Errorf("answer = %s, want %s and no password", out, want)
	}
}
