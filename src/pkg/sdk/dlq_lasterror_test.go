package sdk_test

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
	"github.com/ValueRetail/vrsky/pkg/sdk"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// #819: a dead-lettered message's X-Vrsky-Last-Error header is shown to the
// tenant (DLQ view, alert responder). Producers return the raw http.Client
// error, wrapped in their own words, and that text names the request URL with
// its query (keys live there), the resolved address of the target and, for a
// DNS failure, the cluster resolver. The subscriber's dead-letter path turns
// the transport part into a fixed text for every producer at once; the
// producer's own words stay.
func TestProducer_DLQLastErrorHidesURLsAndAddresses(t *testing.T) {
	const (
		secret   = "s3cr3t-key"
		resolver = "10.0.0.10:53"
		addr     = "10.1.2.3"
	)
	keyURL := "https://apikey:" + secret + "@api.example.com/v1/invoices?api_key=" + secret

	// A closed port on loopback: the real client's refusal, as a producer
	// sees it.
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().String()
	_ = l.Close()
	_, realErr := safeurl.NewClient(2*time.Second, true).Get("http://" + closed + "/v1?api_key=" + secret)
	if realErr == nil {
		t.Fatal("connected to a closed port")
	}

	tests := []struct {
		name  string
		err   error
		want  string   // the whole header
		leaks []string // beyond the shared ones
	}{
		{"real client refusal, wrapped and retriable",
			sdk.Retriable(fmt.Errorf("visma post invoice: %w", realErr)),
			"visma post invoice: connection refused", []string{"127.0.0.1", closed}},
		{"dns failure naming the resolver",
			fmt.Errorf("sitoo put order: %w", &url.Error{Op: "Put", URL: keyURL, Err: &net.OpError{Op: "dial", Net: "tcp",
				Err: &net.DNSError{Err: "no such host", Name: "api.example.com", Server: resolver, IsNotFound: true}}}),
			"sitoo put order: host name could not be resolved", nil},
		{"unreachable address",
			fmt.Errorf("brightpearl: %w", &url.Error{Op: "Post", URL: keyURL, Err: &net.OpError{Op: "dial", Net: "tcp",
				Addr: &net.TCPAddr{IP: net.ParseIP(addr), Port: 443}, Err: errors.New("connect: no route to host")}}),
			"brightpearl: connection failed", nil},
		{"broker dial without a url",
			fmt.Errorf("kafka write: %w", &net.OpError{Op: "dial", Net: "tcp",
				Addr: &net.TCPAddr{IP: net.ParseIP(addr), Port: 9092}, Err: errors.New("connect: connection reset")}),
			"kafka write: connection failed", nil},
		{"text flattened with %v before it got here",
			fmt.Errorf("%v: timed out after 30s", &url.Error{Op: "Post", URL: keyURL, Err: &net.OpError{Op: "dial", Net: "tcp",
				Addr: &net.TCPAddr{IP: net.ParseIP(addr), Port: 443}, Err: errors.New("i/o timeout")}}),
			`Post "https://xxxxx@api.example.com/v1/invoices": dial tcp [address]: i/o timeout: timed out after 30s`, nil},
		{"a plain error is left as it is",
			errors.New("front systems answered 422: unknown store"),
			"front systems answered 422: unknown store", nil},
	}
	backoff := []time.Duration{20 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := &failingProducer{fail: func(string) error { return tt.err }}
			h := harness.NewProducerHarness(t, p, harness.Options{Name: fmt.Sprintf("test-producer-dlq-text-%d", i), Backoff: backoff})
			js, err := h.NATS().JetStream()
			if err != nil {
				t.Fatalf("jetstream: %v", err)
			}
			env := envelope.New()
			env.TenantID, env.IntegrationID = "tenant-a", "conn-a"
			env.Payload = []byte(`{"n":1}`)
			h.Publish(t, env)

			var last *nats.RawStreamMsg
			for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
				if n, m := dlqCopies(t, js, "tenant-a", "conn-a"); n > 0 {
					last = m
					break
				}
			}
			if last == nil {
				t.Fatal("the message never reached the DLQ")
			}
			got := last.Header.Get("X-Vrsky-Last-Error")
			if got != tt.want {
				t.Errorf("X-Vrsky-Last-Error = %q\nwant                 %q", got, tt.want)
			}
			for _, leak := range append([]string{secret, "api_key", resolver, addr, "lookup", "dial tcp 1"}, tt.leaks...) {
				if strings.Contains(got, leak) {
					t.Errorf("X-Vrsky-Last-Error = %q leaks %q", got, leak)
				}
			}
		})
	}
}
