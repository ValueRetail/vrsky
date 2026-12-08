// Package httpthrottle tells a destination's throttling 401/403 from a refused
// credential. A refused credential goes to the DLQ at once (sdk.DeadLetter,
// #825); a throttling answer passes, so it is retried after the wait the
// target asks for (sdk.RateLimited). The rules are the HTTP destination's
// (src/cmd/http-producer/throttle.go), shared by the vendor destinations
// (#827).
package httpthrottle

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// DefaultWait is the wait for a throttling answer that does not say how long:
// the same 5 s the destinations use for a 429 without a hint.
const DefaultWait = 5 * time.Second

// PreviewLimit is how much of a response body Credential looks at.
const PreviewLimit = 4 << 10

// Credential reports whether a 401 or 403 is the target throttling rather
// than refusing the node's credential, and how long it asks to wait. Some
// APIs throttle with these codes: Azure API Management's quota policy answers
// 403 with Retry-After, GitHub 403 with Retry-After or X-RateLimit-Remaining:
// 0, Google's APIs 403 with rateLimitExceeded or userRateLimitExceeded in the
// body.
//
// The signs: a Retry-After header (seconds or an HTTP date), an
// X-RateLimit-Remaining of 0, or, for a 403, body naming rateLimitExceeded in
// its first PreviewLimit bytes. The wait is Retry-After's, else
// X-RateLimit-Reset's (Unix seconds), else DefaultWait. The SDK keeps it
// between 1 s and its largest backoff step. Nothing here is logged.
func Credential(status int, h http.Header, body []byte, now time.Time) (time.Duration, bool) {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
			return time.Duration(secs) * time.Second, true
		}
		if at, err := http.ParseTime(v); err == nil {
			return max(at.Sub(now), 0), true
		}
		// An unreadable Retry-After still says "throttled".
		return DefaultWait, true
	}
	if strings.TrimSpace(h.Get("X-RateLimit-Remaining")) == "0" {
		if reset, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-RateLimit-Reset")), 10, 64); err == nil {
			if d := time.Unix(reset, 0).Sub(now); d > 0 {
				return d, true
			}
		}
		return DefaultWait, true
	}
	if len(body) > PreviewLimit {
		body = body[:PreviewLimit]
	}
	// Covers userRateLimitExceeded too.
	if status == http.StatusForbidden && strings.Contains(string(body), "ateLimitExceeded") {
		return DefaultWait, true
	}
	return 0, false
}
