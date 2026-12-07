package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/ValueRetail/vrsky/pkg/sdk"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// Review of #825: a 401/403 that is the target throttling is retried after
// the wait it asks for, not sent to the DLQ at once.
func TestThrottled(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	const google = `{"error":{"code":403,"errors":[{"reason":"rateLimitExceeded"}]}}`
	tests := []struct {
		name     string
		status   int
		headers  map[string]string
		preview  string
		wantWait time.Duration
		want     bool
	}{
		{name: "plain 403", status: 403},
		{name: "plain 401", status: 401},
		{name: "403 with a reason that is not a limit", status: 403, preview: `{"reason":"forbidden"}`},
		{name: "Retry-After seconds", status: 403, headers: map[string]string{"Retry-After": "7"}, wantWait: 7 * time.Second, want: true},
		{name: "Retry-After on a 401", status: 401, headers: map[string]string{"Retry-After": "3"}, wantWait: 3 * time.Second, want: true},
		{name: "Retry-After zero", status: 403, headers: map[string]string{"Retry-After": "0"}, wantWait: 0, want: true},
		{name: "Retry-After HTTP date", status: 403, headers: map[string]string{"Retry-After": now.Add(40 * time.Second).Format(http.TimeFormat)}, wantWait: 40 * time.Second, want: true},
		{name: "Retry-After date in the past", status: 403, headers: map[string]string{"Retry-After": now.Add(-time.Minute).Format(http.TimeFormat)}, wantWait: 0, want: true},
		{name: "Retry-After unreadable", status: 403, headers: map[string]string{"Retry-After": "soon"}, wantWait: defaultThrottleWait, want: true},
		{name: "GitHub: remaining 0 with reset", status: 403, headers: map[string]string{"x-ratelimit-remaining": "0", "x-ratelimit-reset": strconv.FormatInt(now.Add(30*time.Second).Unix(), 10)}, wantWait: 30 * time.Second, want: true},
		{name: "remaining 0, reset passed", status: 403, headers: map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": strconv.FormatInt(now.Add(-time.Second).Unix(), 10)}, wantWait: defaultThrottleWait, want: true},
		{name: "remaining 0, no reset", status: 403, headers: map[string]string{"X-RateLimit-Remaining": "0"}, wantWait: defaultThrottleWait, want: true},
		{name: "remaining left", status: 403, headers: map[string]string{"X-RateLimit-Remaining": "42"}},
		{name: "Google rateLimitExceeded", status: 403, preview: google, wantWait: defaultThrottleWait, want: true},
		{name: "Google userRateLimitExceeded", status: 403, preview: `{"reason":"userRateLimitExceeded"}`, wantWait: defaultThrottleWait, want: true},
		{name: "rateLimitExceeded in a 401 body", status: 401, preview: google},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{}
			for k, v := range tt.headers {
				h.Set(k, v)
			}
			wait, ok := throttled(tt.status, h, tt.preview, now)
			if ok != tt.want || wait != tt.wantWait {
				t.Errorf("throttled = (%v, %v), want (%v, %v)", wait, ok, tt.wantWait, tt.want)
			}
		})
	}
}

// What Deliver returns for each answer, through the real request path.
func TestDeliver_ThrottlingCredentialAnswerIsRateLimited(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		header    [2]string
		body      string
		wantDelay time.Duration // 0: not RateLimited
	}{
		{name: "plain 403", status: http.StatusForbidden},
		{name: "plain 401", status: http.StatusUnauthorized},
		{name: "403 with Retry-After", status: http.StatusForbidden, header: [2]string{"Retry-After", "7"}, wantDelay: 7 * time.Second},
		{name: "401 with Retry-After", status: http.StatusUnauthorized, header: [2]string{"Retry-After", "2"}, wantDelay: 2 * time.Second},
		{name: "403 with no requests left", status: http.StatusForbidden, header: [2]string{"X-RateLimit-Remaining", "0"}, wantDelay: defaultThrottleWait},
		{name: "403 rateLimitExceeded", status: http.StatusForbidden, body: `{"error":{"errors":[{"reason":"rateLimitExceeded"}]}}`, wantDelay: defaultThrottleWait},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			allowLocalTarget(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.header[0] != "" {
					w.Header().Set(tc.header[0], tc.header[1])
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)
			const connID = "conn-http-throttle"
			p := newBearerProducer(throttleDB(t, connID, srv.URL, 1), io.Discard)

			err := p.Deliver(context.Background(), fanOutEnv(connID))
			if err == nil || sdk.IsPermanent(err) {
				t.Fatalf("Deliver = %v, want a kept error", err)
			}
			delay, limited := sdk.RetryAfter(err)
			if tc.wantDelay == 0 {
				if limited || !sdk.IsDeadLetter(err) {
					t.Errorf("Deliver = %v: RateLimited %v, DeadLetter %v; want DeadLetter only", err, limited, sdk.IsDeadLetter(err))
				}
				return
			}
			if !limited || delay != tc.wantDelay || sdk.IsDeadLetter(err) {
				t.Errorf("Deliver = %v: RateLimited %v (%v), DeadLetter %v; want RateLimited %v, not DeadLetter",
					err, limited, delay, sdk.IsDeadLetter(err), tc.wantDelay)
			}
		})
	}
}

// On the embedded server: a 403 with Retry-After is retried until the
// attempts run out; a plain 403 is in the DLQ after one request.
func TestHTTPProducer_ThrottlingForbiddenIsRetried(t *testing.T) {
	for _, tc := range []struct {
		name       string
		retryAfter string
		attempts   int
	}{
		{"403 with Retry-After", "1", 5},
		{"plain 403", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allowLocalTarget(t)
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(http.StatusForbidden)
			}))
			t.Cleanup(srv.Close)
			const connID = "conn-http-throttle-dlq"
			// The test backoff (50 ms) caps the 1 s Retry-After, so five
			// attempts still take well under a second.
			h := harness.NewProducerHarness(t, &httpProducer{}, harness.Options{
				Name: "http-producer", DB: throttleDB(t, connID, srv.URL, 5), Backoff: fastBackoff,
			})
			env := fanOutEnv(connID)
			h.Publish(t, env)
			if got := h.ExpectDLQOnAttempt(t, 15*time.Second, tc.attempts); got.ID != env.ID {
				t.Fatalf("DLQ holds %s, want %s", got.ID, env.ID)
			}
			if n := hits.Load(); n != int32(tc.attempts) {
				t.Errorf("target received %d requests, want %d", n, tc.attempts)
			}
		})
	}
}

// throttleDB serves one HTTP node at url for up to reads config reads.
func throttleDB(t *testing.T, connID, url string, reads int) *sql.DB {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	nodes := fmt.Sprintf(`[{"id":"prod1","type":"producer","config":{"type":"http","http":{"url":%q,"method":"POST"}}}]`, url)
	mock.MatchExpectationsInOrder(false)
	for i := 0; i < reads; i++ {
		mock.ExpectQuery("FROM connections WHERE id").
			WithArgs(connID).
			WillReturnRows(sqlmock.NewRows([]string{"nodes", "edges"}).AddRow([]byte(nodes), []byte(`[]`)))
	}
	return db
}
