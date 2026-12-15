package objectstore

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"google.golang.org/api/googleapi"

	"github.com/ValueRetail/vrsky/pkg/safeurl"
)

// Tests for #872: an error that leaves a store holds no credential, neither in
// its own text nor in that of any error a caller can unwrap from it.

// A made-up SAS token. The signature has characters that are escaped in a URL,
// so both spellings are looked for.
const (
	testSig    = "MADEUPsig+abcDEF="
	testSigEsc = "MADEUPsig%2BabcDEF%3D"
	testSAS    = "sv=2024-11-04&ss=bfqt&srt=sco&sp=rwdlac&st=2030-12-31T00%3A00%3A00Z&se=2031-01-01T00%3A00%3A00Z&spr=https&sig=" + testSigEsc
)

// sasLeaks are the pieces that must not be anywhere in an error.
var sasLeaks = []string{
	"MADEUP", testSig, testSigEsc, url.QueryEscape(testSigEsc),
	"sig%3D", "sv%3D", "sig=", "sv=", "ss=", "srt=", "sp=", "st=", "se=", "spr=",
	"2024-11-04", "rwdlac", "2031-01-01", "2030-12-31",
}

// errorTree is err and everything errors.Is and errors.As would visit.
func errorTree(err error) []error {
	if err == nil {
		return nil
	}
	out := []error{err}
	switch w := err.(type) {
	case interface{ Unwrap() []error }:
		for _, c := range w.Unwrap() {
			out = append(out, errorTree(c)...)
		}
	case interface{ Unwrap() error }:
		out = append(out, errorTree(w.Unwrap())...)
	}
	return out
}

// assertNoLeak prints every error in the tree every way a caller might, and
// what the platform's own error texts make of it, and looks for leaks in all.
func assertNoLeak(t *testing.T, err error, leaks []string) {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	texts := map[string]string{
		"TenantText": safeurl.TenantText(err),
		"Detail":     safeurl.Detail(err),
	}
	for i, e := range errorTree(err) {
		at := fmt.Sprintf("[%d] %T ", i, e)
		texts[at+"Error()"] = e.Error()
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
			texts[at+verb] = fmt.Sprintf(verb, e)
		}
		// What errors.As hands out is read field by field as well.
		if re, ok := e.(*azcore.ResponseError); ok && re.RawResponse != nil {
			texts[at+"headers"] = fmt.Sprintf("%v", re.RawResponse.Header)
			texts[at+"status"] = re.RawResponse.Status
			body, _ := io.ReadAll(re.RawResponse.Body)
			texts[at+"body"] = string(body)
			if r := re.RawResponse.Request; r != nil {
				texts[at+"request"] = fmt.Sprintf("%s %v", r.URL, r.Header)
			}
		}
	}
	for where, text := range texts {
		for _, leak := range leaks {
			if strings.Contains(text, leak) {
				t.Errorf("%s holds %q: %s", where, leak, text)
			}
		}
	}
}

// storeOp is one method of the store, on the keys in/a.csv and out/a.csv.
type storeOp struct {
	method string
	run    func(context.Context, ObjectStore) error
}

var storeOps = []storeOp{
	{"List", func(ctx context.Context, s ObjectStore) error { _, err := s.List(ctx, "in/"); return err }},
	{"Get", func(ctx context.Context, s ObjectStore) error { _, _, err := s.Get(ctx, "in/a.csv"); return err }},
	{"GetStream", func(ctx context.Context, s ObjectStore) error {
		rc, _, err := s.GetStream(ctx, "in/a.csv")
		if err == nil {
			_ = rc.Close()
		}
		return err
	}},
	{"Put", func(ctx context.Context, s ObjectStore) error {
		return s.Put(ctx, "in/a.csv", []byte("x"), "text/csv")
	}},
	{"PutStream", func(ctx context.Context, s ObjectStore) error {
		return s.PutStream(ctx, "in/a.csv", strings.NewReader("x"), "text/csv")
	}},
	{"Stat", func(ctx context.Context, s ObjectStore) error { _, err := s.Stat(ctx, "in/a.csv"); return err }},
	{"Delete", func(ctx context.Context, s ObjectStore) error { return s.Delete(ctx, "in/a.csv") }},
	{"Copy", func(ctx context.Context, s ObjectStore) error { return s.Copy(ctx, "in/a.csv", "out/a.csv") }},
	{"DeleteIf", func(ctx context.Context, s ObjectStore) error {
		return s.(Conditional).DeleteIf(ctx, "in/a.csv", "1")
	}},
	{"CopyIf", func(ctx context.Context, s ObjectStore) error {
		return s.(Conditional).CopyIf(ctx, "in/a.csv", "out/a.csv", "1")
	}},
}

// A method added to the store has to be added to storeOps, so it is tested.
func TestStoreOpsCoverEveryMethod(t *testing.T) {
	have := map[string]bool{"Close": true} // makes no request
	for _, op := range storeOps {
		have[op.method] = true
	}
	for _, typ := range []reflect.Type{reflect.TypeFor[ObjectStore](), reflect.TypeFor[Conditional]()} {
		for i := range typ.NumMethod() {
			if name := typ.Method(i).Name; !have[name] {
				t.Errorf("%s.%s has no entry in storeOps", typ.Name(), name)
			}
		}
	}
}

func sasConnString(endpoint string) string {
	return "BlobEndpoint=" + endpoint + "/acct;SharedAccessSignature=" + testSAS
}

// noRetryAzureStore is newAzureStore without the SDK's retries, which take
// about nine seconds against a closed port.
func noRetryAzureStore(t *testing.T, endpoint string) ObjectStore {
	t.Helper()
	client, err := azblob.NewClientFromConnectionString(sasConnString(endpoint), &azblob.ClientOptions{
		ClientOptions: policy.ClientOptions{
			Transport: AzureClientOptions().Transport,
			Retry:     policy.RetryOptions{MaxRetries: -1},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &azureStore{client: client, container: "cont"}
}

// closedPort is an address nothing listens on.
func closedPort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func TestAzureErrors_TransportHidesSAS(t *testing.T) {
	refused := closedPort(t)
	// An answer that is not HTTP: the connection works and the request fails.
	garbage := rawServer(t, func(*http.Request) string { return "garbage\r\n\r\n" })

	for _, target := range []struct {
		name, host string
		is         error
	}{
		{"connection refused", refused, syscall.ECONNREFUSED},
		{"not http", garbage, nil},
	} {
		for _, op := range storeOps {
			t.Run(target.name+"/"+op.method, func(t *testing.T) {
				t.Parallel()
				err := op.run(context.Background(), noRetryAzureStore(t, "http://"+target.host))
				assertNoLeak(t, err, sasLeaks)
				if !strings.Contains(err.Error(), "http://"+target.host+"/acct/cont") {
					t.Errorf("error %q lost the host and path", err)
				}
				if op.method != "List" && !strings.Contains(err.Error(), "a.csv") {
					t.Errorf("error %q lost the key", err)
				}
				var ue *url.Error
				if !errors.As(err, &ue) {
					t.Fatalf("no *url.Error in %v", err)
				}
				if !strings.HasPrefix(ue.URL, "http://"+target.host+"/acct/cont") {
					t.Errorf("url.Error.URL = %q, want host and path", ue.URL)
				}
				if target.is != nil && !errors.Is(err, target.is) {
					t.Errorf("errors.Is(err, %v) = false for %v", target.is, err)
				}
				if errors.Is(err, ErrNotFound) || errors.Is(err, ErrVersionChanged) {
					t.Errorf("a transport error reads as missing or changed: %v", err)
				}
			})
		}
	}
}

// hangUp at the end of an answer closes the connection after it.
const hangUp = "\x00"

// rawServer answers each request with the bytes answer returns, and returns its
// host:port. It leaves closing the connection to the client, since a close that
// meets the end of the client's write becomes the client's error.
func rawServer(t *testing.T, answer func(r *http.Request) string) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	serve := func(c net.Conn) {
		defer func() { _ = c.Close() }()
		in := bufio.NewReader(c)
		for {
			r, err := http.ReadRequest(in)
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			text, last := strings.CutSuffix(answer(r), hangUp)
			if _, err := io.WriteString(c, text); err != nil || last {
				return
			}
		}
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	return l.Addr().String()
}

// echoes are the ways an answer may repeat the request.
var echoes = []struct {
	name string
	text func(r *http.Request) string
}{
	{"as sent", func(r *http.Request) string { return r.RequestURI }},
	{"encoded", func(r *http.Request) string { return url.QueryEscape(r.RequestURI) }},
	{"values only", func(*http.Request) string { return testSig + " " + testSigEsc + " 2024-11-04 rwdlac" }},
}

// Go's HTTP client and the SDK quote an answer they can't read. The quote has
// no scheme in front of it, and may be encoded or in pieces.
func TestAzureErrors_MalformedAnswerHidesSAS(t *testing.T) {
	success := func(r *http.Request) string {
		switch r.Method {
		case http.MethodPut:
			return "HTTP/1.1 201 Created\r\n"
		case http.MethodDelete:
			return "HTTP/1.1 202 Accepted\r\n"
		}
		return "HTTP/1.1 200 OK\r\n"
	}
	for _, tc := range []struct {
		name   string
		answer func(r *http.Request, echo string) string
		parsed bool // the HTTP client accepts it, so there is no *url.Error
	}{
		{"request line sent back", func(r *http.Request, echo string) string {
			return r.Method + " " + echo + " HTTP/1.1\r\nHost: x\r\n\r\n"
		}, false},
		{"status code", func(_ *http.Request, echo string) string { return "HTTP/1.1 " + echo + "\r\n\r\n" }, false},
		{"header line", func(r *http.Request, echo string) string {
			return success(r) + strings.ReplaceAll(echo, ":", "") + "\r\n\r\n"
		}, false},
		{"Content-Length", func(r *http.Request, echo string) string {
			return success(r) + "Content-Length: " + echo + "\r\n\r\n"
		}, false},
		{"Transfer-Encoding", func(r *http.Request, echo string) string {
			return success(r) + "Transfer-Encoding: " + echo + "\r\n\r\n"
		}, false},
		{"Location", func(_ *http.Request, echo string) string {
			return "HTTP/1.1 302 Found\r\nLocation: /%zz" + echo + "\r\nContent-Length: 0\r\n\r\n"
		}, false},
		{"dates", func(r *http.Request, echo string) string {
			return success(r) + "Date: " + echo + "\r\nLast-Modified: " + echo + "\r\nContent-Length: 0\r\n\r\n"
		}, true},
	} {
		for _, echo := range echoes {
			host := rawServer(t, func(r *http.Request) string { return tc.answer(r, echo.text(r)) })
			for _, op := range storeOps {
				t.Run(tc.name+"/"+echo.name+"/"+op.method, func(t *testing.T) {
					t.Parallel()
					err := op.run(context.Background(), noRetryAzureStore(t, "http://"+host))
					assertNoLeak(t, err, sasLeaks)
					if !strings.Contains(err.Error(), "text left out") {
						t.Errorf("error %q does not say that something is left out", err)
					}
					var ue *url.Error
					if got := errors.As(err, &ue); got == tc.parsed {
						t.Fatalf("errors.As(*url.Error) = %v for %v", got, err)
					}
					if !tc.parsed && !strings.Contains(err.Error(), "http://"+host+"/acct/cont") {
						t.Errorf("error %q lost the host and path", err)
					}
				})
			}
		}
	}
}

// A listing whose entries can't be read: the SDK flattens the reason to text.
func TestAzureErrors_BadListingHidesSAS(t *testing.T) {
	host := rawServer(t, func(r *http.Request) string {
		body := "<EnumerationResults><Blobs><Blob><Name>a</Name><Properties><Last-Modified>" +
			url.QueryEscape(r.RequestURI) + "</Last-Modified></Properties></Blob></Blobs></EnumerationResults>"
		return fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/xml\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	})
	_, err := noRetryAzureStore(t, "http://"+host).List(context.Background(), "")
	assertNoLeak(t, err, sasLeaks)
}

// The body of a blob can fail after Get has begun, and its trailer is quoted.
func TestAzureErrors_BodyHidesSAS(t *testing.T) {
	for _, echo := range echoes {
		host := rawServer(t, func(r *http.Request) string {
			if r.Method != http.MethodGet {
				return "HTTP/1.1 201 Created\r\nContent-Length: 0\r\n\r\n"
			}
			return "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nTrailer: X-T\r\n\r\n1\r\nx\r\n0\r\n" +
				strings.ReplaceAll(echo.text(r), ":", "") + "\r\n\r\n"
		})
		for _, op := range storeOps {
			switch op.method {
			case "Get", "Copy", "CopyIf":
			case "GetStream":
				op.run = func(ctx context.Context, s ObjectStore) error {
					rc, _, err := s.GetStream(ctx, "in/a.csv")
					if err != nil {
						t.Fatalf("GetStream = %v, want its body to fail", err)
					}
					defer rc.Close()
					_, err = io.ReadAll(rc)
					return err
				}
			default:
				continue
			}
			t.Run(echo.name+"/"+op.method, func(t *testing.T) {
				assertNoLeak(t, op.run(context.Background(), noRetryAzureStore(t, "http://"+host)), sasLeaks)
			})
		}
	}
}

// A body that is cut off still reads as that.
func TestAzureGetStream_CutOffBody(t *testing.T) {
	host := rawServer(t, func(*http.Request) string { return "HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\nabc" + hangUp })
	rc, _, err := noRetryAzureStore(t, "http://"+host).GetStream(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if body, err := io.ReadAll(rc); string(body) != "abc" || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("read %q, %v; want abc and an unexpected EOF", body, err)
	}
}

// A redirect is the answer. Following it would send the URL along as Referer,
// and the next error would name an address the answer chose.
func TestAzureErrors_RedirectIsNotFollowed(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(other.Close)
	host := rawServer(t, func(r *http.Request) string {
		return "HTTP/1.1 302 Found\r\nLocation: " + other.URL + "/" + url.PathEscape(r.RequestURI) + "\r\nContent-Length: 0\r\n\r\n"
	})
	s, err := New(context.Background(), &Config{Provider: ProviderAzure, Bucket: "cont", ConnectionString: sasConnString("http://" + host)})
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range storeOps {
		err := op.run(context.Background(), s)
		assertNoLeak(t, err, sasLeaks)
		var re *azcore.ResponseError
		if !errors.As(err, &re) || re.StatusCode != http.StatusFound {
			t.Errorf("%s = %v, want the 302 as a ResponseError", op.method, err)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("the other server got %d requests", n)
	}
}

// What a caller's own body fails with is the caller's, and stays readable.
func TestAzurePutStream_KeepsTheCallersError(t *testing.T) {
	host := rawServer(t, func(*http.Request) string { return "HTTP/1.1 201 Created\r\nContent-Length: 0\r\n\r\n" })
	for _, tc := range []struct {
		err  error
		want string
	}{
		{errors.New("source file is locked"), "source file is locked"},
		{fmt.Errorf("upstream https://h.example/x?%s failed", testSAS), "upstream https://h.example/x failed"},
	} {
		err := noRetryAzureStore(t, "http://"+host).PutStream(context.Background(), "a", io.MultiReader(strings.NewReader("x"), iotest.ErrReader(tc.err)), "")
		assertNoLeak(t, err, sasLeaks)
		if !errors.Is(err, tc.err) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("PutStream = %v, want the caller's error as %q", err, tc.want)
		}
	}
}

// New's store has the SDK's retries on; a cancelled or timed-out call ends
// them, and callers tell the two apart.
func TestAzureErrors_ContextStillRecognised(t *testing.T) {
	hang := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(hang.Close)
	for _, tc := range []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		want error
	}{
		{"timeout", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 100*time.Millisecond)
		}, context.DeadlineExceeded},
		{"cancelled", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(100*time.Millisecond, cancel)
			return ctx, cancel
		}, context.Canceled},
	} {
		for _, op := range storeOps {
			t.Run(tc.name+"/"+op.method, func(t *testing.T) {
				t.Parallel()
				s, err := New(context.Background(), &Config{Provider: ProviderAzure, Bucket: "cont", ConnectionString: sasConnString(hang.URL)})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := tc.ctx()
				defer cancel()
				err = op.run(ctx, s)
				assertNoLeak(t, err, sasLeaks)
				if !errors.Is(err, tc.want) {
					t.Errorf("errors.Is(err, %v) = false for %v", tc.want, err)
				}
			})
		}
	}
}

const testRequestID = "0f8fad5b-d9cb-469f-a165-70867728950e"

// echoAzure answers every request with status and code, and repeats the
// request wherever a service or a proxy could: the body, a header, the reason,
// and without a requestID there too.
func echoAzure(t *testing.T, status int, code, requestID string) (endpoint string) {
	t.Helper()
	return "http://" + rawServer(t, func(r *http.Request) string {
		body := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?><Error><Code>%s</Code><Message>m</Message><AuthenticationErrorDetail>%s %s http://%s%s sig=%s</AuthenticationErrorDetail></Error>`,
			code, r.URL.RawQuery, testSig, r.Host, r.URL, testSig)
		if r.Method == http.MethodHead {
			body = ""
		}
		id := requestID
		if id == "" {
			id = r.URL.RawQuery
		}
		return fmt.Sprintf("HTTP/1.1 %d refused %s\r\nX-Ms-Error-Code: %s\r\nX-Ms-Request-Id: %s\r\nX-Echo: %s\r\nContent-Type: application/xml\r\nContent-Length: %d\r\n\r\n%s",
			status, r.URL.RawQuery, code, id, r.URL.RawQuery, len(body), body)
	})
}

func TestAzureErrors_ResponseHidesSAS(t *testing.T) {
	// The operations that say which object is missing or has changed.
	reads := map[string]bool{"Get": true, "GetStream": true, "Stat": true, "Copy": true, "DeleteIf": true, "CopyIf": true}
	conditional := map[string]bool{"DeleteIf": true, "CopyIf": true}
	for _, tc := range []struct {
		status int
		code   string
		is     error           // what callers look for
		isFor  map[string]bool // on these operations
	}{
		{403, "AuthenticationFailed", nil, nil},
		{404, "BlobNotFound", ErrNotFound, reads},
		{404, "ContainerNotFound", nil, nil},
		{412, "ConditionNotMet", ErrVersionChanged, conditional},
	} {
		endpoint := echoAzure(t, tc.status, tc.code, testRequestID)
		for _, op := range storeOps {
			t.Run(fmt.Sprintf("%d %s/%s", tc.status, tc.code, op.method), func(t *testing.T) {
				t.Parallel()
				s, err := New(context.Background(), &Config{Provider: ProviderAzure, Bucket: "cont", ConnectionString: sasConnString(endpoint)})
				if err != nil {
					t.Fatal(err)
				}
				err = op.run(context.Background(), s)
				assertNoLeak(t, err, sasLeaks)

				// What an operator needs to act on it.
				for _, want := range []string{endpoint + "/acct/cont", fmt.Sprint(tc.status), tc.code, testRequestID} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q lacks %q", err, want)
					}
				}
				var re *azcore.ResponseError
				if !errors.As(err, &re) {
					t.Fatalf("no *azcore.ResponseError in %v", err)
				}
				if re.StatusCode != tc.status || re.ErrorCode != tc.code || re.RawResponse.StatusCode != tc.status {
					t.Errorf("ResponseError = %d %q, want %d %q", re.StatusCode, re.ErrorCode, tc.status, tc.code)
				}
				for _, sentinel := range []error{ErrNotFound, ErrVersionChanged} {
					want := tc.is == sentinel && tc.isFor[op.method]
					if got := errors.Is(err, sentinel); got != want {
						t.Errorf("errors.Is(err, %q) = %v, want %v", sentinel, got, want)
					}
				}
			})
		}
	}
}

// An error code or a request id that is none is dropped: the service chose it.
func TestAzureErrors_OddCodeAndRequestIDAreDropped(t *testing.T) {
	endpoint := echoAzure(t, 403, testSAS, "")
	s, err := New(context.Background(), &Config{Provider: ProviderAzure, Bucket: "cont", ConnectionString: sasConnString(endpoint)})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.List(context.Background(), "")
	assertNoLeak(t, err, sasLeaks)
}

func TestAzureErrors_OnlyAPlainRequestID(t *testing.T) {
	for id, want := range map[string]bool{
		testRequestID:                          true,
		strings.ToUpper(testRequestID):         true,
		"":                                     false,
		testSigEsc:                             false,
		"sig=" + testRequestID:                 false,
		testRequestID + " sig=x":               false,
		"2024-11-04":                           false,
		"deadbeefdeadbeefdeadbeefdeadbeef":     false, // hex, but no UUID
		"0f8fad5b-d9cb-469f-a165-70867728950g": false,
	} {
		err := cleanResponseError(&azcore.ResponseError{StatusCode: 403, RawResponse: &http.Response{
			StatusCode: 403, Header: http.Header{"X-Ms-Request-Id": {id}}, Body: http.NoBody,
		}})
		if got := strings.Contains(err.Error(), "request id"); got != want {
			t.Errorf("request id %q shown = %v, want %v", id, got, want)
		}
	}
}

// A connection string that does not work: whether it fails on open or at the
// first request, the error does not repeat it.
func TestAzureErrors_BadConnectionString(t *testing.T) {
	const key = "AccountKey=MADEUPkey!notbase64"
	for _, tc := range []struct {
		name, cs, bucket string
		wantOpen         string // in New's error; empty = New works, List fails
		wantList         string
	}{
		{name: "the SAS alone", cs: testSAS, wantOpen: "needs either AccountName or BlobEndpoint"},
		{name: "no separator", cs: "MADEUP;" + testSAS, wantOpen: "malformed"},
		{name: "no endpoint", cs: "SharedAccessSignature=" + testSAS, wantOpen: "needs either AccountName or BlobEndpoint"},
		{name: "SAS URL as the endpoint", cs: "BlobEndpoint=https://h.example/?" + testSAS, wantOpen: "needs either AccountKey or SharedAccessSignature"},
		{name: "key is not base64", cs: "AccountName=acct;" + key, wantOpen: "decode account key"},
		{name: "SAS in the port", cs: "BlobEndpoint=https://h.example:" + testSAS + ";SharedAccessSignature=" + testSAS, wantOpen: "not a valid service URL"},
		{name: "SAS in the host", cs: "BlobEndpoint=https://h.example&" + testSAS + ";SharedAccessSignature=" + testSAS, wantOpen: "not a valid service URL"},
		{name: "SAS in the host, nothing escaped", cs: "BlobEndpoint=https://h.example&sig=MADEUP;SharedAccessSignature=" + testSAS, wantOpen: "not a valid service URL"},
		{name: "SAS in the path", cs: "BlobEndpoint=https://h.example/" + testSAS + ";SharedAccessSignature=" + testSAS, wantOpen: "not a valid service URL"},
		{name: "SAS in the account name", cs: "AccountName=acct&sig=MADEUP;SharedAccessSignature=" + testSAS, wantOpen: "not a valid service URL"},
		{name: "password in the endpoint", cs: "BlobEndpoint=https://user:MADEUP@h.example/;SharedAccessSignature=" + testSAS, wantOpen: "not a valid service URL"},
		{name: "password with a slash", cs: "BlobEndpoint=https://user:12/MADEUP@h.example/;SharedAccessSignature=" + testSAS, wantOpen: "not a valid service URL"},
		{name: "no scheme", cs: "BlobEndpoint=h.example;SharedAccessSignature=" + testSAS, wantOpen: "not a valid service URL"},
		{name: "no host", cs: "BlobEndpoint=https:///x;SharedAccessSignature=" + testSAS, wantOpen: "not a valid service URL"},
		{name: "control character", cs: "BlobEndpoint=https://h\x7f.example/;SharedAccessSignature=" + testSAS, wantOpen: "not a valid service URL"},
		{name: "not http", cs: "DefaultEndpointsProtocol=ftp;AccountName=acct;SharedAccessSignature=" + testSAS, wantOpen: "not a valid service URL"},
		// The container name is not escaped, and the SDK parses the whole URL.
		{name: "container name breaks the URL", cs: "BlobEndpoint=http://127.0.0.1:1;SharedAccessSignature=" + testSAS, bucket: "c\x7f", wantList: "do not make a valid URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bucket := tc.bucket
			if bucket == "" {
				bucket = "cont"
			}
			s, err := New(context.Background(), &Config{Provider: ProviderAzure, Bucket: bucket, ConnectionString: tc.cs})
			want := tc.wantOpen
			if want == "" {
				if err != nil {
					t.Fatalf("New = %v, want it to work", err)
				}
				_, err = s.List(context.Background(), "")
				want = tc.wantList
			}
			// The SDK's own help text names AccountKey=<accountKey>.
			assertNoLeak(t, err, append([]string{"notbase64"}, sasLeaks...))
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q, want it to say %q", err, want)
			}
		})
	}
}

// The endpoint check lets through what worked before it.
func TestAzureEndpoint_ValidOnesOpen(t *testing.T) {
	for _, cfg := range []Config{
		{ConnectionString: "DefaultEndpointsProtocol=https;AccountName=acct;AccountKey=Zm9v;EndpointSuffix=core.windows.net"},
		{ConnectionString: "DefaultEndpointsProtocol=http;AccountName=devstoreaccount1;AccountKey=Zm9v;BlobEndpoint=http://127.0.0.1:10000/devstoreaccount1;"},
		{ConnectionString: "BlobEndpoint=https://acct.blob.core.windows.net/;QueueEndpoint=https://acct.queue.core.windows.net/;SharedAccessSignature=" + testSAS},
		{ConnectionString: "BlobEndpoint=https://acct.blob.core.windows.net;SharedAccessSignature=?" + testSAS},
		{ConnectionString: "BlobEndpoint=http://[::1]:10000/acct;SharedAccessSignature=" + testSAS},
		{ConnectionString: "BlobEndpoint=https://cdn.example.com;AccountName=acct;AccountKey=Zm9v"},
		{AccountName: "acct", AccountKey: "Zm9v"},
	} {
		cfg.Provider, cfg.Bucket = ProviderAzure, "cont"
		if _, err := New(context.Background(), &cfg); err != nil {
			t.Errorf("New(%q) = %v", cfg.ConnectionString, err)
		}
	}
}

// The URL of a resumable upload's session holds upload_id, which is enough to
// write to it. The SDK quotes that URL when a chunk fails. The first chunk
// fails while the body is written, the last one when the writer is closed.
func TestGCSErrors_HideTheUploadSession(t *testing.T) {
	const session, chunk = "MADEUPsession", 16 << 20
	body := make([]byte, chunk+1)
	puts := map[string]func(ObjectStore) error{
		"Put": func(s ObjectStore) error { return s.Put(context.Background(), "in/a.bin", body, "") },
		"PutStream": func(s ObjectStore) error {
			return s.PutStream(context.Background(), "in/a.bin", bytes.NewReader(body), "")
		},
	}
	for _, failAt := range []int32{1, 2} {
		for name, put := range puts {
			t.Run(fmt.Sprintf("%s/chunk %d", name, failAt), func(t *testing.T) {
				var chunks atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					if r.URL.Query().Get("upload_id") == "" {
						w.Header().Set("Location", "http://"+r.Host+"/upload/session?uploadType=resumable&upload_id="+session)
						return
					}
					if chunks.Add(1) < failAt {
						w.Header().Set("X-Http-Status-Code-Override", "308")
						w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", chunk-1))
						return
					}
					c, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						return
					}
					_, _ = io.WriteString(c, "garbage\r\n\r\n") // not retried by the SDK
					_ = c.Close()
				}))
				t.Cleanup(srv.Close)
				s, err := New(context.Background(), &Config{Provider: ProviderGCS, Bucket: "b", Endpoint: srv.URL + "/storage/v1/"})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close() })
				err = put(s)
				if got := chunks.Load(); got != failAt {
					t.Fatalf("%d chunks sent, want %d: %v", got, failAt, err)
				}
				assertNoLeak(t, err, []string{session, "upload_id"})
				if !strings.Contains(err.Error(), srv.URL+"/upload/session") {
					t.Errorf("error %q lost the host and path", err)
				}
			})
		}
	}
}

// Google's answer to a chunk, and an answer that is not HTTP, may repeat the
// session's URL; X-Guploader-Uploadid is its id.
func TestGCSErrors_AnswerHidesTheUploadSession(t *testing.T) {
	const session = "MADEUPsession"
	leaks := []string{session, "upload_id", "Uploadid"}
	for _, tc := range []struct {
		name   string
		answer func(r *http.Request) string
		want   string // in the text of the *googleapi.Error; empty = no answer
	}{
		{"text", func(r *http.Request) string { return "no such upload " + r.RequestURI }, "Forbidden"},
		{"json", func(r *http.Request) string {
			return fmt.Sprintf(`{"error":{"code":403,"message":"no %s","details":[{"url":%q}],"errors":[{"reason":"forbidden","message":"no %s"},{"reason":%q}]}}`,
				r.RequestURI, r.RequestURI, r.RequestURI, r.RequestURI)
		}, "forbidden"},
		{"not http", func(r *http.Request) string { return "POST " + r.RequestURI + " HTTP/1.1\r\n\r\n" }, ""},
		{"not http, id alone", func(*http.Request) string { return "HTTP/1.1 " + session + "\r\n\r\n" }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := rawServer(t, func(r *http.Request) string {
				if r.URL.Query().Get("upload_id") == "" {
					return "HTTP/1.1 200 OK\r\nLocation: http://" + r.Host + "/upload/session?uploadType=resumable&upload_id=" + session + "\r\nContent-Length: 0\r\n\r\n"
				}
				body := tc.answer(r)
				if tc.want == "" {
					return body
				}
				return fmt.Sprintf("HTTP/1.1 403 Forbidden\r\nContent-Type: application/json\r\nX-Guploader-Uploadid: %s\r\nContent-Length: %d\r\n\r\n%s", session, len(body), body)
			})
			s, err := New(context.Background(), &Config{Provider: ProviderGCS, Bucket: "b", Endpoint: "http://" + host + "/storage/v1/"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			err = s.PutStream(context.Background(), "in/a.bin", bytes.NewReader(make([]byte, 17<<20)), "")
			assertNoLeak(t, err, leaks)
			var ge *googleapi.Error
			if got := errors.As(err, &ge); got != (tc.want != "") {
				t.Fatalf("errors.As(*googleapi.Error) = %v for %v", got, err)
			}
			if ge != nil && (ge.Code != 403 || !strings.Contains(ge.Error(), "403") || !strings.Contains(ge.Error(), tc.want)) {
				t.Errorf("googleapi.Error = %d %q, want 403 and %q", ge.Code, ge, tc.want)
			}
		})
	}
}

// Service-account JSON that does not parse or does not hold a usable key.
func TestGCSErrors_BadCredentialsJSON(t *testing.T) {
	for _, creds := range []string{
		"MADEUPkey",
		`{"type":"service_account","private_key":"MADEUPkey"`,
		`{"type":"service_account","client_email":"a@b.example","private_key":"MADEUPkey"}`,
		`{"type":"service_account","client_email":"a@b.example","private_key":["MADEUPkey"]}`,
		`{"type":"service_account","client_email":"a@b.example","private_key":"-----BEGIN PRIVATE KEY-----\nTUFERVVQa2V5\n-----END PRIVATE KEY-----\n"}`,
		`{"type":"authorized_user","client_id":"c","client_secret":"MADEUPkey","refresh_token":["MADEUPkey"]}`,
	} {
		s, err := New(context.Background(), &Config{Provider: ProviderGCS, Bucket: "b", CredentialsJSON: creds})
		if err == nil {
			_, err = s.List(context.Background(), "")
			_ = s.Close()
		}
		assertNoLeak(t, err, []string{"MADEUP", "TUFERVVQ"})
	}
}

// S3 signs with headers and the store makes no presigned URLs, so its errors
// hold no credential and need no cleaning. This pins that.
func TestS3Errors_HoldNoCredential(t *testing.T) {
	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		// S3 repeats the key id and the signature, as it does here.
		_, _ = fmt.Fprintf(w, `<Error><Code>SignatureDoesNotMatch</Code><Message>m</Message><AWSAccessKeyId>AKMADEUP</AWSAccessKeyId><StringToSign>%s</StringToSign></Error>`,
			r.Header.Get("Authorization"))
	}))
	t.Cleanup(denied.Close)
	leaks := []string{"MADEUP", "X-Amz-", "Signature=", "Credential="}
	for name, endpoint := range map[string]string{"refused": "http://" + closedPort(t), "denied": denied.URL} {
		for _, op := range storeOps {
			t.Run(name+"/"+op.method, func(t *testing.T) {
				t.Parallel()
				s, err := New(context.Background(), &Config{
					Provider: ProviderS3, Bucket: "b", Region: "us-east-1", Endpoint: endpoint,
					AccessKeyID: "AKMADEUP", SecretAccessKey: "MADEUPsecret",
				})
				if err != nil {
					t.Fatal(err)
				}
				assertNoLeak(t, op.run(context.Background(), s), leaks)
			})
		}
	}
}

// sentinelWrap matches its own sentinel and wraps another error, like the
// Google client's retry error does with the context's error.
type sentinelWrap struct {
	is    error
	cause error
}

func (e sentinelWrap) Error() string        { return "retry failed; last error: " + e.cause.Error() }
func (e sentinelWrap) Unwrap() error        { return e.cause }
func (e sentinelWrap) Is(target error) bool { return target == e.is }

// rewordWrap does not repeat its cause's text.
type rewordWrap struct{ cause error }

func (e rewordWrap) Error() string { return "could not call the service with sig=MADEUP" }
func (e rewordWrap) Unwrap() error { return e.cause }

// emptyWrap has an Unwrap with nothing behind it.
type emptyWrap struct{ text string }

func (e emptyWrap) Error() string { return e.text }
func (e emptyWrap) Unwrap() error { return nil }

// uncomparable panics when compared with ==.
type uncomparable []string

func (e uncomparable) Error() string { return strings.Join(e, " ") }

func TestCleanPlain(t *testing.T) {
	const raw = "https://h.example/c/a@b.csv?" + testSAS + "#frag"
	const shown = "https://h.example/c/a@b.csv"
	transport := func() error { return &url.Error{Op: "Get", URL: raw, Err: context.DeadlineExceeded} }
	plain := errors.New("plain")

	for _, tc := range []struct {
		name string
		in   error
		want string
		is   []error
	}{
		{"bare", transport(), `Get "` + shown + `": context deadline exceeded`, []error{context.DeadlineExceeded}},
		{"wrapped", fmt.Errorf("step: %w", transport()), `step: Get "` + shown + `": context deadline exceeded`, []error{context.DeadlineExceeded}},
		{"wrapped twice", fmt.Errorf("a: %w", fmt.Errorf("b: %w", transport())), `a: b: Get "` + shown + `": context deadline exceeded`, []error{context.DeadlineExceeded}},
		{"two causes", fmt.Errorf("%w: %w", ErrNotFound, transport()), ErrNotFound.Error() + `: Get "` + shown + `": context deadline exceeded`, []error{ErrNotFound, context.DeadlineExceeded}},
		{"joined", errors.Join(plain, transport()), "plain\n" + `Get "` + shown + `": context deadline exceeded`, []error{plain, context.DeadlineExceeded}},
		{"nested url errors", &url.Error{Op: "Post", URL: raw, Err: transport()}, `Post "` + shown + `": Get "` + shown + `": context deadline exceeded`, []error{context.DeadlineExceeded}},
		{"wrapper with its own Is", sentinelWrap{context.Canceled, transport()}, `retry failed; last error: Get "` + shown + `": context deadline exceeded`, []error{context.Canceled, context.DeadlineExceeded}},
		{"wrapper with other words", rewordWrap{transport()}, `Get "` + shown + `": context deadline exceeded`, []error{context.DeadlineExceeded}},
		{"flattened text", fmt.Errorf("upload to %s not sent", raw), "upload to " + shown + " not sent", nil},
		{"flattened path alone", fmt.Errorf("bad answer \"/c/a?%s\"", testSAS), `bad answer "/c/a"`, nil},
		{"flattened text with an empty Unwrap", emptyWrap{"upload to " + raw + ": not sent"}, "upload to " + shown + ": not sent", nil},
		{"flattened next to a cause", fmt.Errorf("GET %s: %w", raw, transport()), "GET " + shown + `: Get "` + shown + `": context deadline exceeded`, []error{context.DeadlineExceeded}},
		{"flattened next to a clean cause", fmt.Errorf("GET %s: %w", raw, io.ErrUnexpectedEOF), "GET " + shown + ": unexpected EOF", []error{io.ErrUnexpectedEOF}},
		{"user name and password", &url.Error{Op: "Get", URL: "https://MADEUP:pw@h.example/c", Err: plain}, `Get "https://xxxxx@h.example/c": plain`, []error{plain}},
		{"parse", &url.Error{Op: "parse", URL: "https://h:" + testSAS, Err: fmt.Errorf("invalid port %q after host", ":"+testSAS)}, `parse "invalid-URL": ` + errNotAURL.Error(), nil},
		{"not parsable", &url.Error{Op: "Get", URL: "https://h\x7f/?" + testSAS, Err: plain}, `Get "invalid-URL": plain`, []error{plain}},
		{"next to an uncomparable one", errors.Join(uncomparable{"x"}, transport()), "x\n" + `Get "` + shown + `": context deadline exceeded`, []error{context.DeadlineExceeded}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := cleanPlain(tc.in)
			assertNoLeak(t, got, append([]string{"#frag"}, sasLeaks...))
			if got.Error() != tc.want {
				t.Errorf("text = %q\nwant   %q", got, tc.want)
			}
			for _, target := range tc.is {
				if !errors.Is(got, target) {
					t.Errorf("errors.Is(err, %v) = false", target)
				}
			}
			if errors.Is(got, io.EOF) || errors.Is(got, uncomparable{"x"}) {
				t.Error("errors.Is matches an error that is not there")
			}
			if again := cleanPlain(got); again.Error() != got.Error() {
				t.Errorf("a second pass changes the text to %q", again)
			}
		})
	}

	var ne net.Error
	if !errors.As(cleanPlain(fmt.Errorf("x: %w", transport())), &ne) || !ne.Timeout() {
		t.Error("the cleaned error is no longer a net.Error with Timeout")
	}
	// A caller that kept the original finds it.
	flat := fmt.Errorf("upload to %s not sent", raw)
	if !errors.Is(cleanPlain(flat), flat) {
		t.Error("errors.Is does not match the original")
	}
}

// What holds no query comes back as the same value.
func TestCleanPlain_LeavesOthersAlone(t *testing.T) {
	var nilURL *url.Error
	var nilResp *azcore.ResponseError
	var nilOp *net.OpError
	for _, err := range []error{
		nil, context.Canceled, io.ErrUnexpectedEOF, ErrNotFound,
		fmt.Errorf("a: %w", io.EOF), errors.Join(io.EOF, context.Canceled),
		errors.New("no such file /a/b?"), &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED},
		nilURL, nilResp, nilOp, fmt.Errorf("x: %w", nilURL),
	} {
		if got := cleanPlain(err); got != err {
			t.Errorf("cleanPlain(%T) = %T, want the same value", err, got)
		}
	}
	bare := &azcore.ResponseError{StatusCode: 500, ErrorCode: "InternalError"}
	var re *azcore.ResponseError
	if !errors.As(cleanPlain(bare), &re) || re.StatusCode != 500 || re.ErrorCode != "InternalError" || re.RawResponse != nil {
		t.Errorf("a ResponseError without a response = %+v", re)
	}
}

// slowErr is a timeout that names the request, as http.Client's can.
type slowErr struct{ text string }

func (e slowErr) Error() string   { return e.text }
func (e slowErr) Timeout() bool   { return true }
func (e slowErr) Temporary() bool { return true }

func TestCleanErr(t *testing.T) {
	const left = "text left out, it may repeat the request "
	echo := errors.New("malformed " + testSAS)
	for _, tc := range []struct {
		name string
		in   error
		want string
		is   []error
	}{
		{"plain", echo, left + "(*errors.errorString)", []error{echo}},
		{"wrapped", fmt.Errorf("%s: %w", testSAS, io.ErrUnexpectedEOF), "unexpected EOF", []error{io.ErrUnexpectedEOF}},
		{"joined", errors.Join(echo, context.Canceled), left + "(*errors.errorString); context canceled", []error{echo, context.Canceled}},
		{"in a url error", &url.Error{Op: "Get", URL: "https://h.example/c?" + testSAS, Err: echo}, `Get "https://h.example/c": ` + left + "(*errors.errorString)", []error{echo}},
		{"in an op error", &net.OpError{Op: "read", Net: "tcp", Err: echo}, "read tcp: " + left + "(*errors.errorString)", []error{echo}},
		{"deadline", &url.Error{Op: "Get", URL: "https://h.example/c", Err: context.DeadlineExceeded}, `Get "https://h.example/c": context deadline exceeded`, []error{context.DeadlineExceeded}},
		{"own Is", sentinelWrap{context.Canceled, echo}, left + "(*errors.errorString)", []error{context.Canceled, echo}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := CleanErr(tc.in)
			assertNoLeak(t, got, sasLeaks)
			if got.Error() != tc.want {
				t.Errorf("text = %q\nwant   %q", got, tc.want)
			}
			for _, target := range tc.is {
				if !errors.Is(got, target) {
					t.Errorf("errors.Is(err, %v) = false", target)
				}
			}
			if again := CleanErr(got); again.Error() != got.Error() {
				t.Errorf("a second pass changes the text to %q", again)
			}
		})
	}

	var ue *url.Error
	slow := &url.Error{Op: "Get", URL: "https://h.example/c", Err: slowErr{testSAS}}
	if err := CleanErr(slow); !errors.As(err, &ue) || !ue.Timeout() {
		t.Errorf("%v is no longer a timeout", err)
	}

	// Errors with no room for an answer's text come back as they are, so the
	// usual network failures stay readable.
	var nilURL *url.Error
	for _, err := range []error{
		nil, nilURL, io.EOF, io.ErrUnexpectedEOF, context.Canceled, context.DeadlineExceeded, net.ErrClosed,
		http.ErrSchemeMismatch, syscall.ECONNRESET, tls.AlertError(40),
		&net.DNSError{Err: "no such host", Name: "h.example"},
		&net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)},
		x509.HostnameError{Certificate: &x509.Certificate{}, Host: "h.example"},
		&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}},
	} {
		if got := CleanErr(err); got != err {
			t.Errorf("CleanErr(%T) = %v, want the same value", err, got)
		}
	}
}
