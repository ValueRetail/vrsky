package sdk

import (
	"errors"
	"time"

	"github.com/ValueRetail/vrsky/pkg/configread"
	"github.com/ValueRetail/vrsky/pkg/messaging"
)

// Error classification for connector Deliver/Evaluate/Convert results. The SDK
// runner maps these onto the underlying messaging (NAK / retry / DLQ)
// semantics so connector authors express intent, not transport mechanics:
//
//   - nil               → ack (success)
//   - Retriable(err)    → NAK; redelivered after 1 s, 5 s, 30 s and 2 min
//                         (messaging.DefaultBackoff), then DLQs
//   - Permanent(err)    → ack + log (poison message; retrying can't help).
//                         Counted in vrsky_messages_dropped_total. Wins over
//                         DeadLetter and RateLimited, whichever wraps the other
//   - DeadLetter(err)   → copied to the DLQ on this attempt, then acked: the
//                         message is kept for a replay, but retrying it as it
//                         is can't help (a node setting missing, a 401/403).
//                         Wins over Retriable and RateLimited. In an
//                         errors.Join only if every branch is DeadLetter
//   - RateLimited(err, d) → like Retriable, but each wait is at least d
//                         (d kept between 1 s and the largest step, 2 min)
//   - any other error   → Retriable by default (safer than dropping)
//   - ConfigUnavailable(err) → NAK like Retriable, plus an Error log line with
//                         the connection id (see ErrConfigUnavailable)
//
// Use errors.Is/As — the wrappers preserve the cause.

type retriableError struct{ cause error }

func (e *retriableError) Error() string { return e.cause.Error() }
func (e *retriableError) Unwrap() error { return e.cause }

type permanentError struct{ cause error }

func (e *permanentError) Error() string { return e.cause.Error() }
func (e *permanentError) Unwrap() error { return e.cause }

type deadLetterError struct{ cause error }

func (e *deadLetterError) Error() string { return e.cause.Error() }
func (e *deadLetterError) Unwrap() error { return e.cause }

// DeadLetterNow is how pkg/messaging reads it (messaging.IsDeadLetterNow).
func (e *deadLetterError) DeadLetterNow() bool { return true }

type rateLimitedError struct {
	cause error
	after time.Duration
}

func (e *rateLimitedError) Error() string { return e.cause.Error() }
func (e *rateLimitedError) Unwrap() error { return e.cause }

// RetryDelay is how pkg/messaging reads the delay: the message waits the
// larger of it (clamped to 1 s .. the largest backoff step) and the backoff
// step for the attempt (#721, #794).
func (e *rateLimitedError) RetryDelay() time.Duration { return e.after }

// Retriable marks an error as transient — the SDK will NAK so the message is
// redelivered (and eventually DLQ'd if it keeps failing).
func Retriable(err error) error {
	if err == nil {
		return nil
	}
	return &retriableError{cause: err}
}

// Permanent marks an error as unrecoverable — retrying the same message will
// never succeed (validation failure, malformed payload). The SDK acks + logs
// rather than burning the retry budget, and the message is gone. For an error
// in the node's own config or credential, where the same message goes through
// once the node is fixed, use DeadLetter instead.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{cause: err}
}

// DeadLetter marks an error that no retry of the same message can get past,
// though the message itself is fine: a node with a setting missing, a
// credential the target refuses (401/403). The message is copied to the DLQ
// on the attempt that returned it, with the error in X-Vrsky-Last-Error, and
// acked, instead of failing the same way on every attempt first (#825). Once
// the node is fixed, a retry from the DLQ delivers it. Permanent wins if
// either wraps the other (the message is dropped); DeadLetter wins over
// Retriable and RateLimited. In an errors.Join the message is dead-lettered
// now only if every joined error is DeadLetter; otherwise it is retried as
// usual, so a transient failure next to it still gets its retries.
func DeadLetter(err error) error {
	if err == nil {
		return nil
	}
	return &deadLetterError{cause: err}
}

// RateLimited marks an error caused by downstream throttling; `after` is how
// long to wait before retrying. The SDK NAKs the message so that it comes back
// after the larger of `after` and the backoff step for the attempt (1 s, 5 s,
// 30 s, 2 min), with `after` first raised to at least 1 s and cut to the
// largest step (2 min). So the wait is never shorter than the clamped delay.
// Each redelivery counts toward the five attempts, and the fifth failure
// dead-letters the message, as for Retriable. Wrapped in Permanent (or
// wrapping it), the error is permanent. In an errors.Join the largest delay
// wins. A subscriber holding too many waiting messages retries at once
// instead (messaging.SubscriberOpts.MaxDelayed).
func RateLimited(err error, after time.Duration) error {
	if err == nil {
		return nil
	}
	return &rateLimitedError{cause: err, after: after}
}

// IsPermanent reports whether err (or anything it wraps) was marked Permanent.
func IsPermanent(err error) bool {
	var pe *permanentError
	return errors.As(err, &pe)
}

// IsDeadLetter reports whether err sends its message to the DLQ on this
// attempt: err, or something it wraps, was marked DeadLetter (in an
// errors.Join, every branch). It does not check Permanent, which wins.
func IsDeadLetter(err error) bool { return messaging.IsDeadLetterNow(err) }

// RetryAfter returns the delay from a RateLimited error, or (0, false).
func RetryAfter(err error) (time.Duration, bool) {
	var rl *rateLimitedError
	if errors.As(err, &rl) {
		return rl.after, true
	}
	return 0, false
}

// ErrConfigUnavailable means a worker could not read a connection's config or
// secrets: the database query failed (not "no rows"), or a secret could not be
// fetched or decrypted. It is not an answer to "is this connection mine?". A
// worker that gets it must not ack the message: Deliver returns it (the SDK
// NAKs, logs at Error with the connection id, and the message goes to the DLQ
// once the retries are spent) and ServesConnection answers true so Deliver
// runs. A connection that does not exist, or has no node of the worker's type,
// is a definite "not mine" and still acks. It is configread.ErrUnavailable.
var ErrConfigUnavailable = configread.ErrUnavailable

// ConfigUnavailable wraps a failed config or secret read so errors.Is matches
// both ErrConfigUnavailable and err. It is retriable, never Permanent.
func ConfigUnavailable(err error) error { return configread.Unavailable(err) }

// IsConfigUnavailable reports whether err (or anything it wraps) is a failed
// config or secret read.
func IsConfigUnavailable(err error) bool { return configread.IsUnavailable(err) }

// ConfigReadError classifies the error from reading a connection's row:
// sql.ErrNoRows means the connection is gone, a definite "not mine", and is
// returned as a plain error; any other failure is ConfigUnavailable.
func ConfigReadError(err error) error { return configread.ReadError(err) }
