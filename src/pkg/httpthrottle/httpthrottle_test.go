package httpthrottle

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The same table as the HTTP destination's TestThrottled (#825), so the two
// copies of the rule can't drift apart unnoticed, plus the preview limit.
func TestCredential(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	const google = `{"error":{"code":403,"errors":[{"reason":"rateLimitExceeded"}]}}`
	tests := []struct {
		name     string
		status   int
		headers  map[string]string
		body     string
		wantWait time.Duration
		want     bool
	}{
		{name: "plain 403", status: 403},
		{name: "plain 401", status: 401},
		{name: "403 with a reason that is not a limit", status: 403, body: `{"reason":"forbidden"}`},
		{name: "Retry-After seconds", status: 403, headers: map[string]string{"Retry-After": "7"}, wantWait: 7 * time.Second, want: true},
		{name: "Retry-After on a 401", status: 401, headers: map[string]string{"Retry-After": "3"}, wantWait: 3 * time.Second, want: true},
		{name: "Retry-After zero", status: 403, headers: map[string]string{"Retry-After": "0"}, wantWait: 0, want: true},
		{name: "Retry-After HTTP date", status: 403, headers: map[string]string{"Retry-After": now.Add(40 * time.Second).Format(http.TimeFormat)}, wantWait: 40 * time.Second, want: true},
		{name: "Retry-After date in the past", status: 403, headers: map[string]string{"Retry-After": now.Add(-time.Minute).Format(http.TimeFormat)}, wantWait: 0, want: true},
		{name: "Retry-After unreadable", status: 403, headers: map[string]string{"Retry-After": "soon"}, wantWait: DefaultWait, want: true},
		{name: "remaining 0 with reset", status: 403, headers: map[string]string{"x-ratelimit-remaining": "0", "x-ratelimit-reset": strconv.FormatInt(now.Add(30*time.Second).Unix(), 10)}, wantWait: 30 * time.Second, want: true},
		{name: "remaining 0, reset passed", status: 403, headers: map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": strconv.FormatInt(now.Add(-time.Second).Unix(), 10)}, wantWait: DefaultWait, want: true},
		{name: "remaining 0, no reset", status: 403, headers: map[string]string{"X-RateLimit-Remaining": "0"}, wantWait: DefaultWait, want: true},
		{name: "remaining left", status: 403, headers: map[string]string{"X-RateLimit-Remaining": "42"}},
		{name: "rateLimitExceeded", status: 403, body: google, wantWait: DefaultWait, want: true},
		{name: "userRateLimitExceeded", status: 403, body: `{"reason":"userRateLimitExceeded"}`, wantWait: DefaultWait, want: true},
		{name: "rateLimitExceeded in a 401 body", status: 401, body: google},
		{name: "rateLimitExceeded past the preview", status: 403, body: strings.Repeat(" ", PreviewLimit) + google},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{}
			for k, v := range tt.headers {
				h.Set(k, v)
			}
			wait, ok := Credential(tt.status, h, []byte(tt.body), now)
			if ok != tt.want || wait != tt.wantWait {
				t.Errorf("Credential = (%v, %v), want (%v, %v)", wait, ok, tt.wantWait, tt.want)
			}
		})
	}
}
