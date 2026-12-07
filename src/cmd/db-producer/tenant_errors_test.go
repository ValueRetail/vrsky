package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// #819: the test-connection answer is the tenant's. A dial error names the
// address the host name resolved to; the answer says what failed without it,
// and never the password. "localhost" stands for a name that resolves to an
// address the tenant never typed.
func TestTestConnection_DialErrorHidesAddress(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close() // nothing listens: connection refused
	body := `{"host":"localhost","port":` + strconv.Itoa(port) + `,"user":"u","password":"s3cr3t","database":"d"}`

	rec := httptest.NewRecorder()
	testConnectionHandler()(rec, httptest.NewRequest(http.MethodPost, "/test-connection/", strings.NewReader(body)))
	out := rec.Body.String()
	// "localhost" may be dialled on ::1 first; where lo has no IPv6 that
	// fails as "connection failed".
	if !strings.Contains(out, `"ok":false`) || (!strings.Contains(out, "connection refused") && !strings.Contains(out, "connection failed")) {
		t.Errorf("answer = %s, want ok=false and the refusal", out)
	}
	for _, leak := range []string{"127.0.0.1", "[::1]", "dial tcp", "s3cr3t"} {
		if strings.Contains(out, leak) {
			t.Errorf("answer %s leaks %q", out, leak)
		}
	}
}
