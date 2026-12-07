package safeurl

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"syscall"
	"testing"
)

// retriable stands for a wrapper like sdk.Retriable: its text is the cause's.
type retriable struct{ cause error }

func (e *retriable) Error() string { return e.cause.Error() }
func (e *retriable) Unwrap() error { return e.cause }

// TenantText is the text a dead-lettered message's X-Vrsky-Last-Error header,
// an activity event and a test or sample-data answer show (#819). The
// caller's own words stay, the transport error becomes its fixed text, and
// no row may leak the key, the resolved address or the resolver.
func TestTenantText(t *testing.T) {
	credURL := "https://apikey:" + leakSecret + "@api.example.com/v1?api_key=" + leakSecret
	refused := &url.Error{Op: "Post", URL: credURL, Err: &net.OpError{Op: "dial", Net: "tcp",
		Addr: &net.TCPAddr{IP: net.ParseIP(leakIP), Port: 443}, Err: &net.OpError{Op: "connect", Err: syscall.ECONNREFUSED}}}
	dns := &url.Error{Op: "Get", URL: credURL, Err: &net.OpError{Op: "dial", Net: "tcp",
		Err: &net.DNSError{Err: "no such host", Name: "api.example.com", Server: leakResolver, IsNotFound: true}}}
	bareDial := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP(leakIP), Port: 9092},
		Err: &net.OpError{Op: "connect", Err: syscall.ECONNREFUSED}}
	v6Dial := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP("fd00::1"), Port: 5432},
		Err: io.ErrUnexpectedEOF}

	tests := []struct {
		name string
		err  error
		want string
	}{
		{"bare url error", refused, "connection refused"},
		{"wrapped with %w keeps the caller's words", fmt.Errorf("visma post invoice: %w", refused),
			"visma post invoice: connection refused"},
		{"wrapped twice and in an sdk-style wrapper", &retriable{fmt.Errorf("deliver: %w", fmt.Errorf("sitoo put: %w", dns))},
			"deliver: sitoo put: host name could not be resolved"},
		{"timeout", fmt.Errorf("brightpearl: %w", &url.Error{Op: "Get", URL: credURL, Err: context.DeadlineExceeded}),
			"brightpearl: request timed out"},
		{"refused dial", fmt.Errorf("transport: %w", &url.Error{Op: "Get", URL: credURL, Err: &net.OpError{Op: "dial", Net: "tcp", Err: &blockedError{addr: leakIP}}}),
			"transport: target address not allowed"},
		{"dial without a url (kafka, sftp, postgres)", fmt.Errorf("failed to dial: failed to open connection to %s:9092: %w", leakIP, bareDial),
			"failed to dial: failed to open connection to [address]: connection refused"},
		{"ipv6 dial", fmt.Errorf("pq: %w", v6Dial), "pq: connection failed"},
		{"bare dns error", &net.DNSError{Err: "server misbehaving", Name: "db.example.com", Server: leakResolver},
			"host name could not be resolved"},
		{"parse error quoting the url", fmt.Errorf("amqp dial: %w", &url.Error{Op: "parse", URL: "amqp://user:" + leakSecret + "@host:x/", Err: errors.New(`invalid port ":x/" after host`)}),
			"amqp dial: URL is not valid"},
		{"joined errors", errors.Join(fmt.Errorf("first: %w", refused), fmt.Errorf("second: %w", dns)),
			"first: connection refused\nsecond: host name could not be resolved"},
		{"reworded cause: fixed text only", &reworded{refused}, "connection refused"},
		{"flattened with %v: url and address scrubbed", fmt.Errorf("%v: timed out after 30s: %w", refused, context.DeadlineExceeded),
			`Post "https://xxxxx@api.example.com/v1": dial tcp [address]: connect: connection refused: timed out after 30s: context deadline exceeded`},
		{"flattened dns text", errors.New("lookup api.example.com on " + leakResolver + ": no such host"),
			"lookup api.example.com on [address]: no such host"},
		{"plain error unchanged", errors.New("sitoo 404 Not Found: no such account"), "sitoo 404 Not Found: no such account"},
		{"http status with a url keeps the path", errors.New("GET https://api.example.com/v1/items?key=" + leakSecret + " returned 500"),
			"GET https://api.example.com/v1/items returned 500"},
		{"address without a port", fmt.Errorf("kafka: %w", &net.AddrError{Err: "missing port in address", Addr: "broker.example.com"}),
			"kafka: address is not valid: missing port in address"},
		{"flattened ipv6 with a zone", errors.New("lookup db on [fe80::1%eth0]:53: no such host"),
			"lookup db on [address]: no such host"},
		{"a query ending the sentence keeps its colon", errors.New("GET https://api.example.com/v1?key=" + leakSecret + ": 500"),
			"GET https://api.example.com/v1: 500"},
		{"brackets that are not an address", errors.New("field [a:b] is not valid"), "field [a:b] is not valid"},
		{"nil", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := TenantText(tt.err)
			if got != tt.want {
				t.Errorf("TenantText = %q\nwant          %q", got, tt.want)
			}
			for _, leak := range []string{leakIP, leakResolver, leakSecret, "fd00::1", "api_key"} {
				if strings.Contains(got, leak) {
					t.Errorf("TenantText = %q leaks %q", got, leak)
				}
			}
		})
	}
}

// reworded wraps a cause without quoting it.
type reworded struct{ cause error }

func (e *reworded) Error() string { return "the upstream call did not work" }
func (e *reworded) Unwrap() error { return e.cause }

// The errors the real client returns, end to end: a closed port behind a URL
// with a key in it, wrapped as a producer wraps it.
func TestTenantText_RealClient(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	resp, err := NewClient(0, true).Get("http://" + addr + "/v1?api_key=" + leakSecret)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("connected to a closed port")
	}
	got := TenantText(fmt.Errorf("http-producer post: %w", err))
	if got != "http-producer post: connection refused" {
		t.Errorf("TenantText = %q", got)
	}
	for _, leak := range []string{"127.0.0.1", leakSecret} {
		if strings.Contains(got, leak) {
			t.Errorf("TenantText = %q leaks %q", got, leak)
		}
	}
}

// LogURL is the URL a server log names: the key in the query does not belong
// there either.
func TestLogURL(t *testing.T) {
	tests := []struct{ in, want string }{
		{"https://api.example.com/v1/items?api_key=" + leakSecret, "https://api.example.com/v1/items"},
		{"https://apikey:" + leakSecret + "@api.example.com/v1#t=" + leakSecret, "https://xxxxx@api.example.com/v1"},
		{"https://api.example.com/v1", "https://api.example.com/v1"},
		{"http://host:80/%zz?k=" + leakSecret, "[invalid URL]"},
	}
	for _, tt := range tests {
		if got := LogURL(tt.in); got != tt.want {
			t.Errorf("LogURL(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// TenantTextLogged logs the detail (with the address, without the key) and
// returns the tenant's text.
func TestTenantTextLogged(t *testing.T) {
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	err := fmt.Errorf("kafka: %w", &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP(leakIP), Port: 9092},
		Err: &net.OpError{Op: "connect", Err: syscall.ECONNREFUSED}})
	if got := TenantTextLogged(logger, "test connection failed", err); got != "kafka: connection refused" {
		t.Errorf("TenantTextLogged = %q", got)
	}
	if !strings.Contains(logs.String(), leakIP) || !strings.Contains(logs.String(), "test connection failed") {
		t.Errorf("log = %q, want the message and the address", logs.String())
	}
	if got := TenantTextLogged(nil, "x", err); got != "kafka: connection refused" {
		t.Errorf("TenantTextLogged with no logger = %q", got)
	}
}

// A typed nil in the chain (a nil *url.Error returned as an error) panics in
// Error or Unwrap. TenantText, Detail and UserMessage run in the subscriber's
// dispatch loop, outside the handler's recover, so none may panic: one such
// error would crash the worker on every redelivery (#819 review).
func TestTypedNilErrorsDoNotPanic(t *testing.T) {
	var (
		nilURL  *url.Error
		nilOp   *net.OpError
		nilDNS  *net.DNSError
		nilCert *tls.CertificateVerificationError
	)
	tests := []struct {
		name string
		err  error
		want string // TenantText
	}{
		{"wrapped nil *url.Error", fmt.Errorf("x: %w", nilURL), "x: <nil>"},
		{"wrapped nil *net.OpError", fmt.Errorf("x: %w", nilOp), "x: <nil>"},
		{"wrapped nil *net.DNSError", fmt.Errorf("x: %w", nilDNS), "x: <nil>"},
		{"wrapped nil TLS error", fmt.Errorf("x: %w", nilCert), "x: <nil>"},
		{"url error around a nil *net.OpError", fmt.Errorf("x: %w", &url.Error{Op: "Get", URL: "https://h/p?k=" + leakSecret, Err: nilOp}), "x: request failed"},
		{"bare nil *url.Error", nilURL, "request failed"},
		// *net.OpError and *net.DNSError print "<nil>" for a nil receiver.
		{"bare nil *net.OpError", nilOp, "<nil>"},
		{"joined with a nil *url.Error", errors.Join(errors.New("first"), nilURL), "request failed"},
		{"joined with a nil *net.DNSError", errors.Join(fmt.Errorf("a: %w", nilDNS), errors.New("b")), "a: <nil>\nb"},
		{"nil", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := TenantText(tt.err); got != tt.want {
				t.Errorf("TenantText = %q, want %q", got, tt.want)
			}
			if got := TenantTextLogged(slog.New(slog.DiscardHandler), "x", tt.err); got != tt.want {
				t.Errorf("TenantTextLogged = %q, want %q", got, tt.want)
			}
			if d := Detail(tt.err); strings.Contains(d, leakSecret) {
				t.Errorf("Detail = %q leaks the key", d)
			}
			_, _ = UserMessage(tt.err)
		})
	}
}
