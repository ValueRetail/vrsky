package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ValueRetail/vrsky/pkg/objectstore"
	"github.com/ValueRetail/vrsky/pkg/safeurl/safeurltest"
)

// failingStore fails List or Get with err, wrapped as the S3 backend wraps it.
type failingStore struct {
	objectstore.ObjectStore
	listErr, getErr error
}

func (f failingStore) List(_ context.Context, prefix string) ([]objectstore.Object, error) {
	if f.listErr != nil {
		return nil, fmt.Errorf("s3 list %q: %w", prefix, f.listErr)
	}
	return []objectstore.Object{{Key: "in/a.json"}}, nil
}

func (f failingStore) Get(_ context.Context, key string) ([]byte, string, error) {
	return nil, "", fmt.Errorf("s3 get %q: %w", key, f.getErr)
}

// #819: the test-connection and sample-data answers are read by the tenant.
// What the store SDKs return quotes the endpoint URL, the address the host
// resolved to and the resolver; the answer says what failed without them,
// and the server log keeps the detail.
func TestEditorEndpoints_ErrorsHideURLsAndAddresses(t *testing.T) {
	const body = `{"provider":"s3","bucket":"b","prefix":"in/"}`
	type step struct {
		name    string
		handler func(*cloudConsumer) http.HandlerFunc
		store   func(err error) (objectstore.ObjectStore, error)
	}
	steps := []step{
		{"test connection, open", (*cloudConsumer).handleTestConnection, func(err error) (objectstore.ObjectStore, error) { return nil, err }},
		{"test connection, list", (*cloudConsumer).handleTestConnection, func(err error) (objectstore.ObjectStore, error) { return failingStore{listErr: err}, nil }},
		{"sample data, open", (*cloudConsumer).handleSampleData, func(err error) (objectstore.ObjectStore, error) { return nil, err }},
		{"sample data, list", (*cloudConsumer).handleSampleData, func(err error) (objectstore.ObjectStore, error) { return failingStore{listErr: err}, nil }},
		{"sample data, read", (*cloudConsumer).handleSampleData, func(err error) (objectstore.ObjectStore, error) { return failingStore{getErr: err}, nil }},
	}
	for _, st := range steps {
		for _, tc := range safeurltest.Cases() {
			t.Run(st.name+"/"+tc.Name, func(t *testing.T) {
				var logs strings.Builder
				c := &cloudConsumer{
					logger: slog.New(slog.NewTextHandler(&logs, nil)),
					newStore: func(context.Context, *objectstore.Config) (objectstore.ObjectStore, error) {
						return st.store(tc.Err)
					},
				}
				w := httptest.NewRecorder()
				st.handler(c)(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
				out := w.Body.String()
				if !strings.Contains(out, `"ok":false`) || !strings.Contains(out, tc.Want) {
					t.Errorf("answer = %s, want ok=false and %q", out, tc.Want)
				}
				for _, leak := range []string{safeurltest.Resolver, safeurltest.Addr, safeurltest.Secret, "lookup", "dial tcp", "api_key"} {
					if strings.Contains(out, leak) {
						t.Errorf("answer %s leaks %q", out, leak)
					}
				}
				if tc.LogWants != "" && !strings.Contains(logs.String(), tc.LogWants) {
					t.Errorf("server log should hold %q, got %q", tc.LogWants, logs.String())
				}
			})
		}
	}

	// A store error that is not a transport error reads as before.
	c := &cloudConsumer{newStore: func(context.Context, *objectstore.Config) (objectstore.ObjectStore, error) {
		return nil, errors.New("s3: bucket is required")
	}}
	w := httptest.NewRecorder()
	c.handleTestConnection()(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
	if !strings.Contains(w.Body.String(), "s3: bucket is required") {
		t.Errorf("answer = %s, want the store's own text", w.Body.String())
	}
}
