# #825: dead-letter on the first attempt, and count Permanent drops

Backlog items 201 and 202. Checked against `main` at `492f7e5a` (after #925
concurrent dispatch and #930 tenant error text).

## Goal

1. A config or credential error (an incomplete node, a `401`/`403`) can never
   work on retry, yet since #734 it spends all five attempts (about 156 s
   with the default backoff, and a `MaxAckPending` slot meanwhile) before it
   reaches the DLQ. Give connectors `sdk.DeadLetter(err)`: the message goes
   to the DLQ on the attempt that returned it.
2. `sdk.Permanent` drops show up only in a Warn log line. Add
   `vrsky_messages_dropped_total{connector,reason}`.

## Acceptance criteria

- `sdk.DeadLetter(err)` / `sdk.IsDeadLetter(err)`. The runner and
  `pkg/messaging` copy such a message to the DLQ on the attempt that returned
  it, with the usual `X-Vrsky-Last-Error` (through `safeurl.TenantText`),
  `X-Vrsky-Delivered` (the attempt, so `1`), `X-Vrsky-Worker`, and
  `vrsky_dlq_messages_total`, then ack it.
- `Permanent` wins when both wrap the error (dropped, not dead-lettered).
- A plain error still retries to `MaxDeliver`.
- A dead-letter-now message stops its heartbeat, frees its lane and never
  enters the delayed-NAK set.
- Harness test on the embedded server: one delivery then the DLQ; Permanent
  precedence; plain error five deliveries. Mutation (DeadLetter retried as
  usual) fails it.
- The producers changed in #824 (HTTP, Kafka, RabbitMQ, SFTP, cloud storage,
  Salesforce) return it for their config and credential errors; one test per
  producer shows one attempt, then the DLQ.
- `vrsky_messages_dropped_total` counted on every `sdk.Permanent` drop, with
  a bounded `reason`; exported on the worker's `/metrics`; documented; tested.
- Docs: `AGENTS.md`, `docs/NATS_ARCHITECTURE.md`,
  `docs/operator/troubleshooting.md`, `docs/operator/monitoring.md`, the six
  connector pages where they say "five attempts".

## Change

`src/pkg/messaging`

- `retry.go`: `IsDeadLetterNow(err)`. An error in the tree with a method
  `DeadLetterNow() bool` that returns true asks for it (same duck-typing as
  `RetryDelay`, so messaging does not import the SDK). Typed nils are skipped
  as in `retryHint` (#930). In an `errors.Join` every branch has to ask for
  it; one that does not keeps the normal retries (see decisions).
- `subscriber.go` `dispatch`: the DLQ branch runs on the last delivery or
  when `IsDeadLetterNow(err)`. Nothing else in dispatch or the lanes changes.
  `deadLetter` already stops the heartbeat and acks; the lane goroutine
  moves on when dispatch returns; `retry` (the delayed set) is not reached.
- `deadLetter`: when every DLQ publish fails on an attempt before the last
  (only possible for dead-letter-now), the message is NAK'd through `retry`
  on the normal backoff instead of being left unacked: it is not at
  `MaxDeliver`, so it would come back anyway when its ack wait ran out, and
  `vrsky_dlq_publish_failed_total` ("remains only in the data stream") would
  be wrong. The next attempt tries the DLQ again; on the fifth the #811 path
  applies.

`src/pkg/sdk`

- `errors.go`: `DeadLetter`, `IsDeadLetter` (delegates to
  `messaging.IsDeadLetterNow` so the two can't disagree). Doc table updated.
- `lifecycle.go`: the `IsPermanent` branch counts the drop; the unparseable
  envelope drop counts too (`reason="unparseable_envelope"`).
- `metrics.go` (new): `vrsky_messages_dropped_total{connector,reason}`,
  registered on the default registry the worker's `/metrics` serves (as
  `pkg/messaging`'s are). `connector` is the runner's name (the durable,
  e.g. `http-producer`); `reason` is `permanent` or `unparseable_envelope`.

Producers (`src/cmd/...`)

| Producer | `sdk.DeadLetter` | stays a normal retry |
|---|---|---|
| HTTP | `401`/`403` (after the OAuth refresh), no `url`, URL no request can be built from, mTLS cert/key that doesn't parse, bearer token that can't be used | transport, `5xx`, `429`, refused address (#660), `401` on a streamed body |
| Kafka | no `brokers`/`topic` | connect/write |
| RabbitMQ | no `url`, or neither exchange nor queue | dial/publish |
| SFTP | no `host`/`username`/`remote_dir`, no password or key, `filename_template` that can't be parsed or rendered | dial/write |
| Cloud storage | no `bucket` | connect/write |
| Salesforce | no `object`, upsert with no `external_id_field` | `401`/`403` (see decisions), `429`, `5xx` |

Kafka, RabbitMQ, SFTP and cloud storage kept only the first node's error.
They now join every node's error (as HTTP and Salesforce already did), so a
fan-out where one node has a config error and another a transient one is
still retried.

## Decisions made without asking

- Name `sdk.DeadLetter`, matching `sdk.Permanent`/`sdk.Retriable`.
- Precedence: `Permanent` > `DeadLetter` > `RateLimited`/`Retriable`/plain.
  `Retriable(DeadLetter(e))` dead-letters now: the producers wrap their
  aggregate error in `Retriable`, and a caller that writes `DeadLetter`
  means it.
- `errors.Join`: dead-letter now only if every branch asks for it. With one
  node failing on config and another on a transient error, the transient
  one still gets its retries (the config one waits with it, as today).
  `Permanent` in any branch still wins, as before.
- If the early DLQ copy fails three times the message is NAK'd for a normal
  retry (above), not stranded.
- Salesforce `401`/`403` stay retried: Salesforce answers `403` for
  `REQUEST_LIMIT_EXCEEDED`, the org's API limit, which passes. Only the
  node's own missing settings dead-letter now there.
- HTTP's refused address (`safeurl.CheckRequestURL`, #660) stays retried:
  not one of #824's errors, and it depends on the worker's
  `allowPrivate` setting as much as on the node.
- The counter's labels are `connector` and `reason` as the issue says, no
  `connection_id`: a drop is a per-message event and the tenant view
  already has the log line. The HTTP destination's other `4xx` (acked per
  node, not `Permanent`) is not counted; that needs a per-node hook
  (backlog).
- `reason="unparseable_envelope"` counted as well: it is the other drop in
  the same handler, and leaving it out would make the counter under-report.
- No alert rule added (none asked for); `promtool` not needed.

## Risks

- A `401`/`403` that was actually passing (an IdP blip, a WAF rule changed a
  minute later) now goes to the DLQ at once instead of after 2.5 min of
  retries. The DLQ keeps it for a replay; this is the trade the issue asks
  for.
- The HTTP fan-out: a node that dead-letters now no longer gets the
  sibling resends of attempts 2-5, so fewer duplicates for Kafka/RabbitMQ/
  SFTP/cloud siblings (the #824 trade-off shrinks).

## Verification

- `pkg/messaging`: `TestIsDeadLetterNow` (table), `TestDeadLetterNow`
  (serial and concurrent: one attempt, DLQ copy with `Delivered: 1`, the
  connection's next message handled, nothing in the delayed set, nothing
  unacked), `TestDeadLetterNowFallsBackToRetry` (DLQ refuses three times:
  retried, copied on attempt 2, no `dlq_publish_failed`).
- `pkg/sdk`: harness test on the embedded server for DeadLetter,
  Permanent precedence, Join, plain error, plus the drop counter and the
  DLQ counter.
- Per-producer `replay_test.go` cases: config/credential cases now expect one
  attempt (one request for HTTP `401`/`403`).
- Mutation: `IsDeadLetterNow` returning false fails the messaging, SDK and
  producer tests; dropping the counter increment fails the counter test.
- `go build`, `go vet`, `gofmt -l`, `golangci-lint`, `go test -race` on
  `pkg/messaging`, `pkg/sdk/...` and the six producers, `make lint-tenant`,
  `make lint-connector`.

## Review round 2

- An HTTP `401`/`403` that says the target is throttling is `sdk.RateLimited`,
  not `DeadLetter` (`src/cmd/http-producer/throttle.go`). The signs are
  `Retry-After` (seconds or a date), `X-RateLimit-Remaining: 0` (the wait
  comes from `X-RateLimit-Reset`), or a `403` whose first 4 KiB of body (the
  activity-feed preview the producer already reads) names `rateLimitExceeded`.
  Without a stated wait it is 5 s. The body is never logged. The `429` path
  is unchanged.
- Mixed-node tests for SFTP, RabbitMQ and cloud storage, like Kafka's.
- Docs: the 5-minute config cache also catches new messages after a fix; a
  JWT `nbf` clock-skew `401`; the DLQ-copy fallback does enter the delayed set.
