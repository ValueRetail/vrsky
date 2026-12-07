# #778: one slow delivery holds up every other message on a worker

Checked in the code on 2026-12-07 (`main` at `933d513a`). Scope includes the
review notes from #777 (messages waiting in a fetched batch get no
heartbeat) and #806 (a streamed HTTP upload can hold the http-producer for
up to 15 minutes).

## Open question for Ludvik

This changes SDK delivery semantics, so the PR is `agent:needs-human`. What
needs a yes:

- Every SDK producer now handles up to 4 messages at once, for different
  connections (`WORKER_DISPATCH_CONCURRENCY`, default 4; `1` brings back
  serial dispatch without a deploy of new code). One connection's messages
  stay one at a time and in order.
- Two connections that feed the same outside system are no longer ordered
  against each other (only matters for two pipelines into one Bifrost
  catalogue; see "Who relies on order").
- The per-tenant or per-connection split is the full fix but needs new
  consumers, which this issue may not touch. Backlog item 257.

## Problem

`messaging.Subscriber.loop` fetches up to `MaxAckPending` (32) messages and
calls the handler on them one by one. Every producer durable is shared by all
connections of its type, across tenants, and the producers run one replica.
So a delivery that takes long holds every other tenant's messages on that
worker:

| Slow delivery | How long one attempt may take |
|---|---|
| Salesforce Bulk job, polled | up to 2 min |
| HTTP target that answers slowly | 30 s (`defaultRequestTimeout`, #763) |
| Streamed HTTP upload | up to 15 min (`maxStreamTime`, #774/#806) |
| Bifrost catalogue or Retailhero report call | 30 s |
| DLQ copy that keeps failing | about 8.5 s (#811) |

## What a waiting batch message costs today (the #777 claim)

The #777 reviewer said messages 2..32 of a batch get no in-progress heartbeat
while message 1 runs, and that this costs time, not duplicates, because no
pull request is open while the loop dispatches.

Measured on the embedded server (nats-server 2.15.1), two messages in one
batch, the first held for 3 s, ack wait 1 s (the default first step):

| Subscribers on the durable | What happened to the waiting message |
|---|---|
| one | handled once, `NumDelivered` 1, `NumRedelivered` 0 |
| two | the second subscriber got it at `NumDelivered` 2 while the first still held it, and both handled it |

So the claim holds for a durable with one subscriber, and it is wrong for a
durable with two:

- One subscriber. The waiting message's ack wait runs out and nats-server
  queues it for redelivery. No pull request is open, so it is not sent
  anywhere. The loop acks it before it fetches again, the ack removes it
  from pending and from the redelivery queue, and no attempt is counted.
  Time only.
- Two subscribers. The other subscriber's pull request is open, so the
  server redelivers there. The message is handled twice, and the second
  delivery counts as an attempt.
  - `data-filter` and `data-converter` always run two replicas on one durable.
  - Every worker has two pods on one durable for a moment during a rolling
    update.
  - A filter or converter republishes with a fresh envelope ID, so the
    stream's duplicate window does not catch the copy downstream.

Concurrent dispatch makes it worse even with one subscriber. The loop keeps
fetching while handlers run, so its own next pull request is open. The
harness test caught this when the heartbeat was moved back to handler start:
`slow-1` was delivered twice by one worker.

Fix, for both loops: the heartbeat starts when the message is received, not
when its handler starts, and runs until it is settled
(`Subscriber.receive`). Covered by `TestWaitingMessageIsNotHandledTwice`
(serial and concurrent).

## Who relies on per-connection order

The order the serial loop gives is, per worker process, stream order for
first deliveries. Retries were already out of order (a NAK'd message comes
back up to 2 minutes later), and so were rolling updates and two-replica
durables.

| Connector | Relies on order? | Key it needs | Notes |
|---|---|---|---|
| bifrost-catalogue producer, catalogue imports | yes | one Bifrost catalogue | `docs/connectors/bifrost-catalogue.md`: "a pod delivers one message at a time" is what keeps first-attempt imports in order. A pipeline is one catalogue, so per connection is enough. Two pipelines into one catalogue were ordered by the serial pod and no longer are. |
| bifrost-catalogue producer, Retailhero report lane | yes | report node | The lane is also locked in Postgres (`SELECT … FOR UPDATE`), so it is safe across pods too. |
| retailhero-to-bifrost template | yes | its pipeline | "The producer runs as one replica and handles one message at a time" (`docs/connectors/retailhero-to-bifrost.md`). |
| kafka-producer | implicitly | connection to topic | Kafka keeps the order of one writer's messages, so per connection is enough. |
| salesforce-producer | no | n/a | The docs said the node handles nothing else while a Bulk job is polled. Now only its own connection waits. |
| http, file, sftp, cloud-storage, db, rabbitmq, BC, Visma, Sitoo, Front Systems, Brightpearl, SAP producers | no | n/a | |
| remote-agent gateway, tenant-consumer bridge, data-filter, data-converter | not changed | n/a | They call `messaging.Subscribe` themselves and keep `Concurrency` 0 (serial). |

So the lane key is tenant plus connection, from the subject
(`vrsky.data.<tenant>.pipeline.<connection>`). That is the same key the
producers' caches and the delayed-NAK caps use.

## Options

### A. Bounded concurrent dispatch per worker, one lane per connection (chosen)

The subscriber keeps fetching while handlers run, up to `MaxAckPending`
messages held. Each message goes to its connection's lane. A lane runs its
messages one at a time in the order received. At most `Concurrency` lanes run
at once.

- Ack and redelivery are unchanged. Each message is settled by the same
  `dispatch` as before (ack, delayed NAK or plain NAK, DLQ on the fifth
  failure). Only the goroutine that does it changes.
- Ack wait and heartbeat. A held message waits in its lane while the next
  pull request is open, so it must be heartbeated from receipt (see above).
  It is, on both loops. A message still sits up to one poll (150 ms, or a
  quarter of the shortest ack wait) unheartbeated before the fetch returns,
  as before (`poll`).
- Delayed-NAK budget (`MaxDelayed` 8 per pod, `MaxDelayedPerConnection` 4).
  - The set is shared by every lane, so it now has a mutex (`delayedMu`).
  - The caps count messages waiting out a delay, not handlers. Concurrency
    changes how fast they can fill when many connections fail at once, but
    not what they protect: at most 8 of the 32 slots per pod hold delays.
  - One connection's failures are still serial within its lane.
  - A message back from its delay leaves the set when it is received, not
    when its handler starts, so it does not keep a cap slot while it waits
    in its lane.
- MaxDeliver and DLQ are unchanged. The DLQ copy's retries (up to about 8.5
  s) now hold only that message's lane and one dispatch slot.
- Shutdown and drain. `Halt` stops fetching, as before. Every received
  message is still handled. The loop waits for all lanes to drain before
  `Stop` returns (`handlers.Wait`), and `Stop` then drains the subscription
  as before.
  - A stop takes as long as the longest lane, never longer than the serial
    loop took for the same batch.
  - The SDK runner's 30 s shutdown grace still applies. Messages unhandled
    when it runs out come back after their ack wait with an attempt spent,
    as before.
- Goroutine lifetime.
  - One goroutine per lane that has messages. It ends when its queue is
    empty, and leaves the map under the lock that `enqueue` appends under.
  - One heartbeat goroutine per held message, at most `MaxAckPending`.
  - The loop's `handlers` WaitGroup covers the lanes; heartbeats stop inside
    `dispatch`.
  - Handlers still get `context.Background()`. Their cancellation is
    unchanged and is the handler's own business.
- What it does not fix: the server still hands out messages in stream order
  under one `MaxAckPending` for the whole durable. A connection with a
  backlog behind a slow delivery holds up to 32 slots, and another
  connection's message waits until slots free up. Today the same backlog
  waits behind it anyway. Only option B removes this.

### B. A consumer per tenant or per connection

Each connection, or each tenant, gets its own pull subscription with a
narrower filter, so the server keeps a separate ack-pending count and a
separate redelivery queue for each.

- Ack and redelivery are per consumer. One connection's backlog or dead
  target can't take another's slots. The #794 caps and #813 become
  unnecessary.
- Heartbeat: the same need as option A, because fetches run in parallel.
- Delayed-NAK budget and MaxDeliver: per consumer. The DLQ path is unchanged.
- Shutdown and drain: one halt and drain per consumer. Consumers must be
  created and deleted as connections come and go.
  - Producers do not know which connections exist until a message arrives,
    so a management-API feed or a create-on-first-message scheme is needed.
  - Deleted connections leave durables that `InactiveThreshold` reaps after
    a week.
  - The number of consumers grows with connections times producer types.
- Goroutines: one fetch loop per consumer, idle ones polling (one pull
  request per 150 ms each).
- It needs new JetStream consumers and filter subjects. This issue may not
  change those, so this is backlog item 257.

### C. More replicas of each producer

More replicas spread messages over pods but still serialise a pod behind a
slow delivery. Before this PR, more replicas also turned waiting batch
messages into duplicates (above). It also needs manifest changes. Rejected.

## Change

`src/pkg/messaging`

- `SubscriberOpts.Concurrency`: 0 or 1 runs the serial `loop`, unchanged
  apart from the heartbeat. More than 1 runs `loopConcurrent`. It is capped
  at `MaxAckPending`.
- `receive` starts the heartbeat and clears the delayed entry. `dispatch`
  takes the held message.
- `loopConcurrent`, `enqueue`, `runLane`, `laneKey`, `heldCount`.
  `fetchFailed` is the old loop's error handling moved into a function both
  loops share. `fetch(batch)` fetches up to `MaxAckPending` minus what is
  held, and waits for a settle when nothing is left.
- `delayedMu` guards `delayedSet`.

`src/pkg/sdk`

- `subscribeDispatch` passes `Concurrency`. It comes from
  `WithDispatchConcurrency`, else `WORKER_DISPATCH_CONCURRENCY`, else 4.
- `dispatchEnvelope` keeps the offloaded payloads buffered at once within
  the rehydrate cap (`Resources.buffered`, a byte budget,
  `semaphore.Weighted` from `golang.org/x/sync`, already a direct
  dependency).
  - The 128 MiB cap is sized for a 512 MiB pod holding one such payload, and
    four at once could OOM it.
  - Each payload takes its declared `PayloadSize` (our own offload sets it
    from the bytes). One of unknown size takes the whole budget.
  - Small offloaded payloads run side by side, and one near the cap runs
    alone.
  - The budget is first come, first served (`Weighted` lets no later
    waiter jump ahead), so smaller payloads queue behind one that waits for
    room. A message waits for the budget outside its dispatch slot
    (`messaging.WaitOutsideSlot`), so budget waiters never hold slots that
    inline messages of other connections need. It keeps its place in its
    lane and its heartbeat meanwhile.
  - Inline and streamed payloads don't use it.
  - The first version admitted one offloaded payload at a time. The reviewer
    pointed out that three slow ones waiting for it would fill every slot,
    the #778 stall again, so it became a budget.
- `harness.Options.DispatchConcurrency`. `ProducerHarness.Stop` is now
  idempotent, so a test can stop it itself.

Not changed: any stream or consumer configuration (`MaxAckPending`,
`AckWait`, `BackOff`, `MaxDeliver`, subjects), the remote agent, the
tenant-consumer bridge, data-filter and data-converter (they get only the
heartbeat fix).

## Why 4

- The worker DB pool is 6 open connections (`openDB`). The bifrost report
  lane holds one for up to 30 s per report, so 4 lanes leave 2 for config
  reads and the readiness ping.
- It is small enough that a 512 MiB pod stays inside its memory with inline
  payloads (each is 256 KiB at most), with offloaded payloads taking turns.
- One stuck target leaves three slots for everyone else. Four stuck
  targets at once still stall the pod, which is what `1` did with one.

## Acceptance criteria

- [x] This design note, covering ack, redelivery, the heartbeat, the delayed
  NAK budget, MaxDeliver and the DLQ, shutdown and goroutine lifetime, for A
  and B. The #777 claim is confirmed for one subscriber and refuted for two.
- [x] Connectors that rely on order: the table above.
- [x] The fix, with no stream or consumer config change.
- [x] Harness tests (`src/pkg/sdk/harness/dispatch_test.go`):
  - A stuck connection, with and without a backlog, delays another
    connection's message by under 1 s (the stated bound: one poll plus a
    free slot, with room for `-race`).
  - Per-connection order holds while connections overlap.
  - A failing message is delivered 5 times and dead-lettered while others
    are delivered once.
  - A message that waited past its ack wait is delivered once.
  - Concurrency 1 is serial.
  - A stop with deliveries in flight finishes them and leaves no goroutine.
- [x] Messaging tests (`src/pkg/messaging/concurrent_test.go`):
  - A waiting batch message is not handled twice with two subscribers, in
    both loops.
  - The concurrency bound holds.
  - Concurrent failures keep the retry and DLQ counts, with the shared
    delayed set under `-race`.
  - Halt with lanes in flight finishes everything and leaves no goroutine.
  - `TestHaltRaceWithPublish` also runs the concurrent loop.
- [x] Mutation runs (below).
- [x] Docs: `docs/NATS_ARCHITECTURE.md`, `docs/sdk/interfaces.md`,
  `docs/connectors/{bifrost-catalogue,retailhero-to-bifrost,salesforce}.md`.
- [x] Backlog: no existing item matched; out-of-scope findings added.

## Verification

- `go test -race -count=3` on `pkg/messaging`, `pkg/sdk/...`.
- `go test -race ./...`, `go build`, `go vet`, `golangci-lint`,
  `make lint-tenant`, `make lint-connector` (results in the PR).

Each mutation was applied, run and restored:

| Mutation | Failing test |
|---|---|
| dispatch serial again (`loopConcurrent` never used) | `TestDispatch_SlowConnectionDoesNotHoldOthers` (5.1 s, bound 1 s), `TestDispatch_PerConnectionOrderKept` (no overlap) |
| a lane per message instead of per connection | `TestDispatch_PerConnectionOrderKept` (all four connections out of order) |
| heartbeat from handler start, as before | `TestDispatch_AckSemanticsUnchanged` (`slow-1` delivered twice); `TestWaitingMessageIsNotHandledTwice` (`[B:2 A:1]` serial, `[A:1 A:2]` concurrent) |
| no lock on the delayed set | `TestConcurrentFailuresKeepRetrySemantics` under `-race`: DATA RACE |
| `Stop` not waiting for the lanes | `TestConcurrentStopFinishesHeldAndLeavesNoGoroutines` (messages never handled) |
| budget waited for inside the dispatch slot | `TestDispatch_BudgetWaitersDoNotHoldSlots` (inline delivered after 4.8 s, bound 1 s) |
| heartbeat stops on any error | `TestHeartbeatOutlivesTransientErrors` (1 heartbeat after a transient error) |
| no `settled` wake from `runLane` | `TestConcurrentLoopWakesWhenFull` (4 of 6 handled) |
| no byte budget (every payload weighs 1) | `TestDispatchEnvelope_BufferedPayloadsStayWithinTheCap` (4 at once, want 2 and want 1) |
| a lane goroutine that never ends | `TestDispatch_ShutdownFinishesHeldAndLeaksNothing` (3 worker goroutines left) |

## Decisions made without asking

- Option A, with 4 as the default for SDK workers only. Callers of
  `messaging.Subscribe` outside the SDK stay serial.
- The heartbeat moved to receipt in both loops. This is the #777 duplicate
  fix for data-filter and data-converter.
- Buffered offloaded payloads share a byte budget equal to the rehydrate
  cap. This keeps the memory bound as it was. One large payload in a slow
  delivery (a 100 MiB Bulk job, say) makes every later offloaded payload
  wait, whatever its size, until it is done. They wait without a dispatch
  slot, so only offloaded payloads are held up, not inline messages.
- Duplicate stream sequences in one lane are not deduplicated. With the
  heartbeat from receipt they need a lost heartbeat (a broken connection),
  which is the at-least-once case that existed before.
- No goleak. It is not a dependency, and the goroutine-count check already
  used in `stop_test.go` does the job.

## Review

A fresh Opus reviewer traced the lanes, the wakeup, the shutdown order, the
heartbeat lifetime and the delayed-set locking, and found them sound. It
raised these, all addressed:

- The harness shutdown test was flaky. The goroutine baseline was taken
  before `os/signal` had started its goroutine, and the embedded server's
  drain could outlast the deadline. It now counts only goroutines running
  `pkg/messaging` or `pkg/sdk` code. It also waits until every message is
  with the worker before stopping, and so does the messaging test.
- One offloaded payload at a time could fill every slot. Replaced by the
  byte budget (above).
- Doc wording: `Halt` returns at once and only `Stop` waits; the `Halt`
  comment now covers messages waiting in lanes.
- The buffer test's peak depended on scheduling. It now holds each delivery
  until the expected number run at once.

Round 2 (a second Opus reviewer approved it, with one should-fix and two
nits, all fixed):

- The budget was waited for inside the dispatch slot. With A holding
  100 MiB through a 2-minute job, B's 60 MiB waiting, and C's and D's 1 MiB
  queued behind B (the budget is FIFO), all four slots were taken and every
  inline message waited the 2 minutes. Now the wait happens outside the
  slot (`messaging.WaitOutsideSlot`). `TestDispatch_BudgetWaitersDoNotHoldSlots`
  reproduces that (with C and D too large to fit beside A, so all three wait
  whichever lane reaches the budget first; with 1 kB they sometimes slipped
  in ahead of B), and fails (4.8 s against the 1 s bound) when the wait is
  put back inside the slot.
- The heartbeat goroutine stopped for good on any `InProgress()` error. A
  transient one (a full reconnect buffer) would leave a message waiting in
  its lane without a heartbeat, to be redelivered into the subscriber's own
  fetch and handled twice. It now stops only on errors that cannot pass
  (settled message, closed or draining connection, unbound message) and
  skips the tick otherwise. Tested by `TestHeartbeatOutlivesTransientErrors`,
  which fails when any error stops it.
- The full-subscriber wake path (`settled`) had only harness coverage.
  `TestConcurrentLoopWakesWhenFull` (MaxAckPending 4, Concurrency 2, six
  messages on one connection, in order) covers it, and stops at four
  messages when the wake is removed.

## Risks

- Connector handlers now run concurrently for different connections. An
  audit of all 15 SDK producers found no unprotected shared state; the
  `-race` suite ran with the new default. These remain:
  - `pkg/oauthtoken` keys its token cache by grant only. Two connections on
    one grant can overwrite a fresh token with an older one, which costs a
    401 and a refresh.
  - db-producer `create_insert`: two connections creating the same table at
    once give one retriable "already exists".
  - file-producer: two connections whose names sanitise to the same folder,
    writing a fixed file name, can tear the file. This was already possible
    across replicas.
  Backlog items 258 and 259 cover the first two.
- DB pool pressure if `WORKER_DISPATCH_CONCURRENCY` is raised above about
  5 on the bifrost-catalogue producer. Documented next to the knob.
