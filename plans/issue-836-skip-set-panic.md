# Skip sets miss the nodes that took a message when a later node panics (#836)

Written 2026-12-15. Found in review of #811 (PR #830). Related: #758 (one
shared skip-set package), #727 (a set that survives a restart).

## Problem

Producers that send one message to several nodes remember which nodes took
it when another node fails, so the redelivery skips them. They filled that
set only on the error return. When a later node's send panics, the subscriber
recovers it (`runHandler` in `src/pkg/messaging/subscriber.go`) and retries
the message like an error (#811). The nodes that had taken it were not
remembered, so every attempt sent the message to them again, and so did a
replay from the DLQ.

## Producers with a skip set

| Producer | Set | Keyed on |
| --- | --- | --- |
| http-producer | `sentSet` (`sent.go`) | envelope id, node, method and URL |
| db-producer | `writtenSet` (`written.go`) | envelope id, node, host/port/user/database/table |
| salesforce-producer | `writtenSet` (`written.go`) | envelope id, node, instance, object, operation, external id field, record index |
| remote-agent (output handler) | `writtenSet` (`written.go`) | stream sequence, envelope id, node, agent, folder, filename |

No other producer keeps one. Kafka, RabbitMQ, SFTP, cloud storage, file and
the vendor producers have none (grep for a per-message map or `.add`/`.has`
in `src/cmd/*-producer`); #758 says Kafka, RabbitMQ, SFTP and cloud storage
should get one when the set is shared. The Bifrost catalogue producer asks
Bifrost which imports landed and keeps nothing itself.

## Acceptance criteria

1. Every producer with a skip set records the nodes that took the message
   even when a later node panics.
2. The panic still reaches the subscriber, so the retry path, the DLQ and
   the panic counter (`status="panic"`) are unchanged.
3. A node whose send panics is not recorded, so it is tried again.
4. A DLQ replay after panics skips the nodes that took the message.
5. Per producer, a test on the embedded NATS server: node 1 takes the
   message, node 2 panics, the redelivery skips node 1 and retries node 2;
   and a single node that panics is retried as before.

## Approach

Each producer fills its set in a `defer` unless the delivery completed
(a `completed` flag set on the success path). There is no `recover`: the
deferred function runs while the panic unwinds, and the panic then goes on
to the subscriber unchanged. This also covers the error return, so the old
explicit `add` there is gone.

- http-producer, db-producer, salesforce-producer: the nodes (or records)
  that took the message are collected as before, each only after its send
  returned without an error. So a node that panicked, even after its request
  reached the target, is not recorded and is sent again: at least once per
  node, as today for a request whose answer is lost.
- remote-agent: the handler hands a file to every agent, then waits for the
  answers. A panic in between leaves deliveries in the agents' queues with
  nobody waiting. The `defer` treats a panic like a session that ended:
  withdraw what is still pending, then read the answers that came in and
  remember the targets that wrote the file. A target with no answer is not
  remembered; it is offered the file again. The set is not filled on the
  last attempt, as before: a retry from the DLQ has a new stream sequence
  and would not match. The set is cleared (and the skipped targets' old
  entries forgotten) only after the success events are out, so a panic
  there no longer loses them.

### The DLQ copy

The set is in memory in each worker; nothing about it travels in a header
(the only `X-Vrsky-*` headers on a DLQ copy are the error, the delivery
count and the worker). The http, db and salesforce keys use the envelope
id, which a DLQ retry keeps (`messaging.RetryDLQ` republishes the same
bytes), so the entries recorded on a panicking last attempt also cover the
replay. That is tested. A restart still loses the set (#727).

### Not a shared package yet

#758 wants one generic package for the four copies. This change is in the
callers' loops, not in the set, so a shared package would not have made it
smaller, and moving four implementations in a bug fix adds risk. Left to
#758.

## Files

- `src/cmd/http-producer/main.go`, `panic_test.go` (new)
- `src/cmd/db-producer/main.go` (Deliver only), `panic_test.go` (new)
- `src/cmd/salesforce-producer/service.go`, `panic_test.go` (new)
- `src/cmd/remote-agent/output.go`, `service.go` (a test seam,
  `beforeTarget`, next to the existing ones), `panic_test.go` (new)

## Verification

Build, vet, golangci-lint, `go test -race` on the four packages, the whole
suite, `make lint-tenant`, `make lint-connector`. A mutation run: record only
on the error return (the old code), record a node before its send, and for
the remote agent, not withdrawing pending deliveries. Each must fail a test.
