package main

import (
	"context"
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
	body := `{"brokers":["localhost:` + strconv.Itoa(port) + `"],"topic":"orders"}`
	for _, ep := range []struct {
		name    string
		handler func(*kafkaConsumer) http.HandlerFunc
	}{
		{"test connection", (*kafkaConsumer).handleTestConnection},
		{"sample data", (*kafkaConsumer).handleSampleData},
	} {
		t.Run(ep.name, func(t *testing.T) {
			var logs strings.Builder
			c := &kafkaConsumer{logger: slog.New(slog.NewTextHandler(&logs, nil)), ping: realKafkaPing,
				// The real reader retries a refused broker and then reports
				// an empty topic, so the sample fails with the dial error
				// kafka-go's ping returns, as a reader that does surface it
				// would.
				sample: func(ctx context.Context, cfg *KafkaConfig) ([]byte, error) {
					_, err := realKafkaPing(ctx, cfg)
					return nil, err
				}}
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
