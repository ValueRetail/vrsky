package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azqueue"

	"github.com/ValueRetail/vrsky/pkg/objectstore"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
)

// Tests for #872: the queue client of event mode takes the same connection
// string as the store, and the event loop logs its errors as they come.

const queueSAS = "sv=2024-11-04&ss=q&srt=sco&sp=rwdlup&se=2031-01-01T00%3A00%3A00Z&sig=MADEUPsig%2BabcDEF%3D"

func assertNoQueueSAS(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	texts := []string{safeurl.TenantText(err), safeurl.Detail(err)}
	var walk func(error)
	walk = func(e error) {
		if e == nil {
			return
		}
		texts = append(texts, e.Error(), fmt.Sprintf("%+v", e), fmt.Sprintf("%#v", e))
		switch w := e.(type) {
		case interface{ Unwrap() []error }:
			for _, c := range w.Unwrap() {
				walk(c)
			}
		case interface{ Unwrap() error }:
			walk(w.Unwrap())
		}
	}
	walk(err)
	for _, text := range texts {
		for _, leak := range []string{"MADEUP", "sig=", "sig%3D", "sv=", "se=", "sp=", "2024-11-04", "2031-01-01", "rwdlup"} {
			if strings.Contains(text, leak) {
				t.Errorf("error holds %q: %s", leak, text)
			}
		}
	}
}

// sasQueue is the source newAzureQueueEventSource builds from a SAS connection
// string, aimed at endpoint (the SDK allows only Azure's own host there) and
// without retries.
func sasQueue(t *testing.T, endpoint string) *azureQueueEventSource {
	t.Helper()
	opts := azureQueueOptions()
	opts.Retry.MaxRetries = -1
	client, err := azqueue.NewQueueClientWithNoCredential(endpoint+"/acct/events?"+queueSAS, opts)
	if err != nil {
		t.Fatal(err)
	}
	return &azureQueueEventSource{client: client}
}

func TestAzureQueueErrors_HideSAS(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := "http://" + l.Addr().String()
	_ = l.Close()
	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Ms-Error-Code", "AuthenticationFailed")
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprintf(w, "<Error><Code>AuthenticationFailed</Code><Detail>%s</Detail></Error>", r.URL.RawQuery)
	}))
	t.Cleanup(denied.Close)
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = io.WriteString(c, r.Method+" "+r.RequestURI+" HTTP/1.1\r\n\r\n")
		_ = c.Close()
	}))
	t.Cleanup(echo.Close)

	for _, target := range []struct{ name, endpoint, want string }{
		{"connection refused", refused, "connection refused"},
		{"denied", denied.URL, "AuthenticationFailed"},
		{"not http", echo.URL, "text left out"},
	} {
		for _, op := range []struct {
			name string
			run  func(*azureQueueEventSource) error
		}{
			{"Receive", func(q *azureQueueEventSource) error { _, err := q.Receive(context.Background()); return err }},
			{"Ack", func(q *azureQueueEventSource) error { return q.Ack(context.Background(), `{"id":"m1","pr":"p1"}`) }},
		} {
			t.Run(target.name+"/"+op.name, func(t *testing.T) {
				err := op.run(sasQueue(t, target.endpoint))
				assertNoQueueSAS(t, err)
				for _, want := range []string{target.endpoint + "/acct/events/messages", target.want} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q lacks %q", err, want)
					}
				}
				if target.endpoint == refused && !errors.Is(err, syscall.ECONNREFUSED) {
					t.Errorf("errors.Is(err, ECONNREFUSED) = false for %v", err)
				}
			})
		}
	}
}

// A queue client that can't work is refused on open, without quoting why.
func TestAzureQueue_BadConnectionString(t *testing.T) {
	for _, tc := range []struct{ name, cs, want string }{
		{"account name is no host name", "AccountName=my acct;SharedAccessSignature=" + queueSAS, "queue endpoint is not a valid service URL"},
		{"SAS in the account name", "AccountName=acct&sig=MADEUP;SharedAccessSignature=" + queueSAS, "queue endpoint is not a valid service URL"},
		{"SAS in the endpoint", "AccountName=acct;AccountKey=Zm9v;QueueEndpoint=https://h.example/" + queueSAS, "queue endpoint is not a valid service URL"},
		{"endpoints and SAS only", "QueueEndpoint=https://h.example/;SharedAccessSignature=" + queueSAS, "missing AccountName"},
		{"no separator", "MADEUP;" + queueSAS, "malformed"},
		{"key is not base64", "AccountName=acct;AccountKey=MADEUP!", "base64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newAzureQueueEventSource(context.Background(), &cloudConfig{
				Config: objectstore.Config{ConnectionString: tc.cs}, EventQueueName: "events"})
			assertNoQueueSAS(t, err)
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q, want it to say %q", err, tc.want)
			}
		})
	}
	for _, cfg := range []cloudConfig{
		{Config: objectstore.Config{ConnectionString: "AccountName=acct;SharedAccessSignature=" + queueSAS}},
		{Config: objectstore.Config{ConnectionString: "AccountName=devstoreaccount1;AccountKey=Zm9v;QueueEndpoint=http://127.0.0.1:10001/devstoreaccount1"}},
		{Config: objectstore.Config{AccountName: "acct", AccountKey: "Zm9v"}},
		{Config: objectstore.Config{AccountName: "acct", AccountKey: "Zm9v"}, EventEndpoint: "http://azurite:10001/acct/"},
	} {
		cfg.EventQueueName = "events"
		if _, err := newAzureQueueEventSource(context.Background(), &cfg); err != nil {
			t.Errorf("a good config is refused: %v", err)
		}
	}
}

// As in the store: a redirect would carry the URL, token included, elsewhere.
func TestAzureQueue_RedirectIsNotFollowed(t *testing.T) {
	hit := make(chan string, 10)
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { hit <- r.Referer() }))
	t.Cleanup(other.Close)
	srv := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusFound))
	t.Cleanup(srv.Close)
	for name, cfg := range map[string]*cloudConfig{
		"account key": {Config: objectstore.Config{AccountName: "acct", AccountKey: "Zm9v"}, EventEndpoint: srv.URL + "/acct"},
		"connection string": {Config: objectstore.Config{
			ConnectionString: "AccountName=acct;AccountKey=Zm9v;QueueEndpoint=" + srv.URL + "/acct"}},
	} {
		cfg.EventQueueName = "events"
		src, err := newAzureQueueEventSource(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		_, err = src.Receive(context.Background())
		var re *azcore.ResponseError
		if !errors.As(err, &re) || re.StatusCode != http.StatusFound {
			t.Errorf("%s: Receive = %v, want the 302", name, err)
		}
	}
	if len(hit) != 0 {
		t.Errorf("the redirect was followed, Referer %q", <-hit)
	}
}
