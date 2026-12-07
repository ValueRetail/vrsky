package main

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// defaultThrottleWait is the wait for a throttling answer that does not say
// how long: the same 5 s the other destinations use.
const defaultThrottleWait = 5 * time.Second

// throttled reports whether a 401 or 403 is the target throttling rather than
// refusing the node's credential, and how long it asks to wait (review of
// #825). Some APIs throttle with these codes: GitHub answers 403 with
// Retry-After or X-RateLimit-Remaining: 0, Google's APIs 403 with the reason
// rateLimitExceeded or userRateLimitExceeded in the body. Such an answer
// passes, so it must not send the message to the DLQ at once.
//
// The signs: a Retry-After header (seconds or an HTTP date), an
// X-RateLimit-Remaining of 0, or, for a 403, preview (the first bytes of the
// body the activity feed already holds) naming rateLimitExceeded. The wait is
// Retry-After's, else X-RateLimit-Reset's (Unix seconds, GitHub), else
// defaultThrottleWait. The SDK keeps it between 1 s and its largest backoff
// step. Nothing here is logged.
func throttled(status int, h http.Header, preview string, now time.Time) (time.Duration, bool) {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
			return time.Duration(secs) * time.Second, true
		}
		if at, err := http.ParseTime(v); err == nil {
			return max(at.Sub(now), 0), true
		}
		// An unreadable Retry-After still says "throttled".
		return defaultThrottleWait, true
	}
	if strings.TrimSpace(h.Get("X-RateLimit-Remaining")) == "0" {
		if reset, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-RateLimit-Reset")), 10, 64); err == nil {
			if d := time.Unix(reset, 0).Sub(now); d > 0 {
				return d, true
			}
		}
		return defaultThrottleWait, true
	}
	// Covers userRateLimitExceeded too.
	if status == http.StatusForbidden && strings.Contains(preview, "ateLimitExceeded") {
		return defaultThrottleWait, true
	}
	return 0, false
}
