# VRSky NATS Architecture Decision

**Date**: January 27, 2026  
**Status**: Approved — **partially implemented**, see the note below  
**Decision Type**: Architecture Design Record (ADR)

!!! warning "Per-tenant NATS instances are provisioned but not routed to (#209)"

    Everything in this document about the **platform** NATS is live. The
    **tenant-scoped** half is not, and the gap is invisible unless you look for
    it: instances are provisioned, connections are placed onto them in the
    database, and the autoscaler meters those placements — but no data reaches
    them. The services that move data are standing per-node-type deployments
    (ADR 0004) that dial the platform NATS from their own pod environment.

    So a connection "placed on" a dedicated instance still moves its traffic
    over the shared one. Nothing is broken today, because prod runs a single
    platform NATS. It becomes wrong the moment a tenant is told they have a
    dedicated instance.

    The "Worker Connection Strategy" section below describes per-connection
    worker pods that **no longer exist** — #201 and #205 replaced them. Read it
    as the original design, not as current behaviour.

    Before building any of this, [#209](https://github.com/ValueRetail/vrsky/issues/209)
    needs a product answer: is a dedicated instance sold as *performance
    isolation* or as *data isolation*? They have different implementations, and
    only one of them can be honestly claimed by a shared-broker design.

---

## Context

VRSky requires a messaging infrastructure that supports:

- High throughput (measured at ~15,000 msg/s sustained end-to-end on a single dev host — see [LOAD.md](LOAD.md))
- Multi-tenant isolation
- Ephemeral message transport (no long-term persistence in core platform)
- Reference-based messaging for large payloads
- Elastic scaling based on tenant demand

This document describes the **hybrid NATS architecture** chosen to meet these requirements.

---

## Decision

We will implement a **hybrid dual-NATS architecture**:

1. **Platform NATS Cluster** (Shared, HA)
   - 3-5 node HA cluster with JetStream enabled
   - Used for the data stream (`VRSKY_DATA`), its redeliveries and the
     dead-letter stream (`VRSKY_DLQ`)
   - Shared across all tenants (platform-wide infrastructure)

2. **Tenant-Scoped NATS Instances** (Ephemeral, NATS Core)
   - Single-node NATS Core per tenant (no JetStream)
   - Used for fast, ephemeral message transport
   - Horizontal scaling: Add new instances when capacity limits reached

---

## Architecture Diagram

```
┌─────────────────────────────────────────────────────────────┐
│              Platform NATS Cluster (HA)                     │
│  ┌─────────┐  ┌─────────┐  ┌─────────┐                     │
│  │ Node 1  │  │ Node 2  │  │ Node 3  │                     │
│  └─────────┘  └─────────┘  └─────────┘                     │
│                                                              │
│  JetStream streams:                                         │
│  ├─ VRSKY_DATA  vrsky.data.>  (72 h)                        │
│  └─ VRSKY_DLQ   vrsky.dlq.>   (7 days)                      │
└─────────────────────────────────────────────────────────────┘
                          ▲
                          │ (State tracking only)
                          │
        ┌─────────────────┼─────────────────┐
        │                 │                 │
        ▼                 ▼                 ▼
  ┌──────────┐      ┌──────────┐      ┌──────────┐
  │ Tenant A │      │ Tenant B │      │ Tenant C │
  ├──────────┤      ├──────────┤      ├──────────┤
  │ NATS-1   │      │ NATS-1   │      │ NATS-1   │
  │ (Core)   │      │ (Core)   │      │ (Core)   │
  │          │      │          │      │ NATS-2   │
  │ 50 integ │      │ 30 integ │      │ (Core)   │
  └──────────┘      └──────────┘      │          │
                                       │ 75 integ │
                                       └──────────┘
        ▲                 ▲                 ▲
        │                 │                 │
        │                 │                 │
   Integrations      Integrations      Integrations
   & Workers         & Workers         & Workers
```

---

## Component Specifications

### Platform NATS Cluster

**Purpose**: Durable state tracking and platform-wide operations

| Property        | Value                                        |
| --------------- | -------------------------------------------- |
| **Deployment**  | 3-5 node HA cluster (Kubernetes StatefulSet) |
| **NATS Mode**   | JetStream enabled + NATS KV                  |
| **Replication** | R3 (3-way replication for durability)        |
| **Resources**   | 4 CPU, 8GB RAM per node                      |
| **Storage**     | 100GB SSD per node (JetStream streams)       |
| **Uptime SLA**  | 99.9% (HA with automatic failover)           |

**Use Cases**:

- ✅ The data stream: every pipeline message, one durable consumer per worker
- ✅ Retries: JetStream redelivery of a message NAK'd with a delay, on the backoff schedule
- ✅ Dead letter queue: the `VRSKY_DLQ` stream (failed messages)
- ✅ Platform-wide events (tenant provisioning, etc.)
- ✅ Cross-tenant integrations (future feature)

The original design also had KV buckets for message state, integration
locks, a retry queue and a dead-letter queue. They were never built: retries
are JetStream redeliveries and the DLQ is a stream. What exists is in
`pkg/messaging` (`messaging.go`, `subscriber.go`, `dlq.go`):

| Stream       | Subjects       | Retention                    | Duplicate window |
| ------------ | -------------- | ---------------------------- | ---------------- |
| `VRSKY_DATA` | `vrsky.data.>` | 72 h, size caps, oldest out  | 5 min            |
| `VRSKY_DLQ`  | `vrsky.dlq.>`  | 7 days                       | default (2 min)  |

---

### Tenant-Scoped NATS Instances

**Purpose**: Fast, ephemeral message transport within tenant boundary

| Property       | Value                                       |
| -------------- | ------------------------------------------- |
| **Deployment** | Single-node NATS Core (Kubernetes Pod)      |
| **NATS Mode**  | Core only (no JetStream, no KV)             |
| **Resources**  | 2 CPU, 4GB RAM per instance                 |
| **Storage**    | None (ephemeral, in-memory only)            |
| **Uptime SLA** | 99% (Kubernetes auto-restart, 30s-2min gap) |

**Capacity Limits per Instance**:

- **Max Integrations**: 50-100 (scale at 50)
- **Max Throughput**: 100K-500K msgs/sec
- **Max Concurrent Connections**: 500-1000

**Scaling Triggers**:

```
if integrations >= 50:
    provision_new_nats_instance(tenant_id)
    assign_new_integrations_to_new_instance()

if msg_rate_sustained > 100K msgs/sec for 5 min:
    provision_new_nats_instance(tenant_id)
    rebalance_integrations()
```

**Naming Convention**:

```
nats-{tenant-id}-{instance-number}

Examples:
- nats-tenant-a-1
- nats-tenant-a-2
- nats-tenant-b-1
```

---

## Service Discovery & Worker Connectivity

### Internal DNS Registration

When a new NATS instance is provisioned:

1. **Kubernetes Service** created:

   ```yaml
   apiVersion: v1
   kind: Service
   metadata:
     name: nats-tenant-a-1
     namespace: vrsky-tenants
   spec:
     selector:
       app: nats
       tenant: tenant-a
       instance: "1"
     ports:
       - port: 4222
         name: client
   ```

2. **Internal DNS entry** auto-registered:

   ```
   nats-tenant-a-1.vrsky-tenants.svc.cluster.local:4222
   ```

3. **Control Plane tracking**:
   ```sql
   INSERT INTO nats_instances (tenant_id, instance_id, dns_name, status)
   VALUES ('tenant-a', 1, 'nats-tenant-a-1.vrsky-tenants.svc.cluster.local:4222', 'active');
   ```

### Worker Connection Strategy

!!! danger "Not implemented — describes deleted per-connection workers"

    The per-connection worker pods this section describes were removed in #201
    and #205. Nothing in the running system executes this strategy; the standing
    connector services dial one NATS URL from their pod environment. Kept as a
    record of the intended design, because it is one of the candidate answers to
    #209.

**Workers connect to ALL tenant NATS instances** for resilience:

```go
// Worker startup: Fetch all NATS instances for this tenant
tenantNATS := controlPlane.GetNATSInstances(tenantID)
// Returns: ["nats-tenant-a-1:4222", "nats-tenant-a-2:4222"]

// Connect to all instances (NATS client handles failover)
nc, err := nats.Connect(
    strings.Join(tenantNATS, ","),
    nats.Name("worker-converter-1"),
    nats.ReconnectWait(2*time.Second),
    nats.MaxReconnects(-1), // Infinite reconnects
)

// Workers subscribe to all relevant subjects
nc.Subscribe("tenant-a.webhook.*", processWebhook)
nc.Subscribe("tenant-a.convert.*", processConversion)
```

**Publishing Strategy**: Round-robin (NATS client handles automatically)

---

## Message Flow Architecture

### Standard Message Flow (Small Payloads <256KB)

```
1. Integration receives data
   └─> Publishes to Tenant NATS: "tenant-a.webhook.received"

2. Worker subscribes to Tenant NATS
   └─> Receives message on "tenant-a.webhook.received"

3. Worker tracks state in Platform NATS KV
   └─> KV.Put("msg-12345", {status: "processing", timestamp: ...})

4. Worker processes message
   └─> Convert, filter, route, etc.

5. Worker publishes result to Tenant NATS
   └─> "tenant-a.producer.send"

6. Producer consumes from Tenant NATS
   └─> Sends to external system

7. Worker updates state in Platform NATS KV
   └─> KV.Put("msg-12345", {status: "completed", timestamp: ...})
   └─> Auto-deleted after TTL (15min)
```

### Large Payload Flow (>256KB)

```
1. Integration receives large payload (e.g., 5MB file)

2. Integration stores in MinIO/S3
   └─> PUT /tenant-a/messages/msg-12345.bin
   └─> Returns: presigned URL (valid 15min)

3. Integration publishes reference to Tenant NATS
   └─> Payload: {
         message_id: "msg-12345",
         payload_ref: "s3://bucket/tenant-a/messages/msg-12345.bin",
         size: 5242880,
         ttl: 900 // 15min
       }

4. Worker fetches payload from storage
   └─> GET presigned URL
   └─> Process large file

5. Worker publishes result (small reference or direct)
   └─> Tenant NATS or storage depending on size

6. Cleanup job deletes from storage after TTL
   └─> DELETE /tenant-a/messages/msg-12345.bin
```

---

## Retry & Error Handling

### What a worker does with a message

There is no state store: the attempt count is JetStream's own delivery count
(`NumDelivered`) on the worker's durable consumer, which has the backoff
1 s, 5 s, 30 s, 2 min (`messaging.DefaultBackoff`). The handler runs at most
five times (`MaxDeliveryAttempts`). The durable's `MaxDeliver` is 6
(`ConsumerMaxDeliver`, #832): the sixth delivery only happens when the fifth
attempt ended without a DLQ copy, and it does not run the handler (see
[When the DLQ copy fails](#when-the-dlq-copy-fails-811-832)).
`Subscriber.dispatch` in `pkg/messaging/subscriber.go` runs the handler and
then:

```
handler returns nil                      → Ack
handler returns an error, delivery n < 5 → NakWithDelay, redelivered Backoff[n-1] later
  the error asks for a delay d           → the longer of Backoff[n-1] and d
                                           (sdk.RateLimited; d kept in 1 s .. 2 min)
  the subscriber already holds its cap   → Nak, redelivered at once
  of waiting messages
handler returns an error, delivery = 5   → copy to vrsky.dlq.<tenant>.pipeline.<conn>
                                           with X-Vrsky-Last-Error, X-Vrsky-Delivered
                                           and X-Vrsky-Worker, then Ack
  the DLQ publish fails                  → tried 3 times in all (500 ms, then 2 s apart),
                                           then left unacked: it comes back once more
delivery 6 (the fifth attempt's copy     → no handler: the same DLQ copy, with the fifth
  failed, or its worker stopped)           attempt's error if this worker has it
                                           (X-Vrsky-Delivered: 5), then Ack
  the DLQ publish fails                  → 3 tries, then left unacked, logged and counted
                                           (see "When the DLQ copy fails")
the error asks to be dead-lettered now,  → the same DLQ copy on this delivery
  any delivery (sdk.DeadLetter)            (X-Vrsky-Delivered: n), then Ack
  the DLQ publish fails before delivery 5 → NakWithDelay as for an error; the
                                           next delivery tries the DLQ again
handler panics                           → as for an error, on every delivery
                                           (X-Vrsky-Last-Error: "handler panicked: …")
```

SDK connectors don't call this directly. The SDK runner maps `Deliver`'s
result onto it: nil acks, `sdk.Permanent` acks and drops (logged, counted in
`vrsky_messages_dropped_total`, never dead-lettered), anything else is
returned and so NAK'd (`pkg/sdk/lifecycle.go`). `sdk.RateLimited(err, d)` is
the error that asks for a delay; in an `errors.Join` the largest delay wins.
`sdk.DeadLetter(err)` asks for the DLQ now (#825): the subscriber reads it
through `messaging.IsDeadLetterNow`, which looks for a `DeadLetterNow() bool`
method in the error's chain, and in an `errors.Join` needs every branch to
ask, so one node's transient failure keeps the message on its retries. The
order is `sdk.Permanent` (wins if either wraps the other), then
`sdk.DeadLetter`, then `sdk.RateLimited` and plain errors. A dead-letter-now
message is settled like a last delivery: its heartbeat stops and its lane
moves on. It takes no place among the waiting messages below, unless its
DLQ copy fails all three tries: then it is NAK'd with a delay like any
failed delivery, waits in that set, and the next attempt tries the DLQ again.

#### How the delay is sent (#794)

A plain NAK puts the message straight back on the redelivery queue: the
consumer's `BackOff` only applies when an ack wait runs out. Before #794 the
subscriber NAK'd that way, so five failed attempts took under a second.

`NakWithDelay(d)` makes nats-server stamp the message as if it had been
delivered at `now - AckWait + d`, and redeliver it once the step for its
redelivery count, `Backoff[n-1]`, has passed since that stamp. So delivery
`n` waits `d + Backoff[n-1] - AckWait`. The subscriber sends
`d = wait - Backoff[n-1] + AckWait` (`retryWait` in
`pkg/messaging/retry.go`); for a plain retry that is just `AckWait`, the
attempt's ack wait starting over. `processNak` and `checkPending` read the
same in nats-server 2.12.0 (production runs `nats:2.12-alpine`) and 2.15.1
(the embedded test server), and `TestProducer_RetriesFollowTheBackoff`
passes against both. The delay is written through `updateDelivered`, so it
survives a leader change or a restart. Every redelivery, delayed or not,
counts toward `MaxDeliver`.

#### Waiting messages hold slots (#794)

A message waiting out its delay is still pending on the server and keeps one
of the durable's `MaxAckPending` slots (32) from its first delivery until it
is acked or dead-lettered: about 156 s with the default schedule, and the sum
of the waits for a rate-limited one (up to 4 × 2 min = 8 min at the cap).
Once every slot is pending, the server serves redeliveries only, so nothing
new reaches the worker. Producer durables are shared by every connection of
a type, so without a limit one tenant's dead target would stall everyone.

Each subscriber therefore holds at most `SubscriberOpts.MaxDelayed` waiting
messages (default `MaxAckPending/4`, 8) and at most
`MaxDelayedPerConnection` of one connection (default half of that, 4). It
tracks them by stream sequence until they are dispatched again or due. A
failure over either cap is NAK'd without a delay, the old behaviour, and
counted in `vrsky_message_retry_undelayed_total`. With two replicas on a
durable, waiting messages hold at most 16 of the 32 slots, so in steady
state a message on a healthy connection waits for the deliveries queued
ahead of it, not for a retry timer
(`TestProducer_FailingConnectionDoesNotStallOthers`,
`TestProducer_ManyFailingConnectionsDoNotStallOthers`). The cost: past the
cap, a connection's failing messages reach the DLQ within seconds.

The caps are per process, not per durable. After a restart a replica may
admit up to its cap again while the server still holds delays from before,
and during a rolling update the old and the new pods count separately, so
together they can fill all 32 slots and stall the durable until the old
pods' delays run out. A durable-wide bound is #813; raising `MaxAckPending`
or moving retries to a delay stream are the alternatives
(`plans/issue-794-backoff-nak.md`).

#### When the DLQ copy fails (#811, #832)

nats-server makes no delivery past `MaxDeliver`. On the last delivery a
NAK, delayed or not, and an ack wait that runs out all end the same way:
the server drops the message from the durable's pending set and sends a
`$JS.EVENT.ADVISORY.CONSUMER.MAX_DELIVERIES` advisory (`getNextMsg` and
`checkPending` → `hasMaxDeliveries` in the 2.15.1 source). Until #811 a
failed copy on the fifth delivery was followed by a NAK, and a panic took
the retry path; until #832 `MaxDeliver` was 5, so a fifth attempt that ended
without a copy (the copy failed, or the worker was killed mid-attempt) lost
the message without a trace beyond a log line.

So the durable's `MaxDeliver` is one higher than the attempts
(`ConsumerMaxDeliver` = 6). A fifth delivery that ends in an ack the server
receives, a copy made or not, never comes back. `m.Ack()` is fire-and-forget,
so an ack lost on the way counts as no ack. The sixth comes only after a
fifth attempt that left the message unacked: its copy failed, or its worker
stopped (killed, OOM-killed, a lost connection) before the server had its
ack.

`Subscriber.deadLetter` (`pkg/messaging/subscriber.go`):

- Tries the copy up to `messaging.DLQPublishAttempts` (3) times, 500 ms and
  then 2 s apart, each try bounded by `DLQPublishTimeout` (2 s). The
  heartbeat keeps the message in flight meanwhile. The copy's `Msg-Id` is
  `<stream>-<sequence>`, and `VRSKY_DLQ` has a 10-minute duplicate window
  (`DLQDuplicateWindow`), so a try that was stored but whose answer got lost
  does not make a second copy, and neither does the sixth delivery after a
  copy whose ack was lost. The window has to outlast the fifth delivery's
  ack wait (2 min, the last backoff step) plus the time until a worker of
  that durable fetches again; the server default, 2 minutes, did not. Ten
  minutes covers a pod restart, CrashLoopBackOff's 5-minute cap included.
  It does not cover a parked cluster (`az aks stop`, 16:00–07:00): a worker
  killed between its copy and its ack when the cluster stops gets the sixth
  delivery hours later, past the window, and that makes a second DLQ copy
  with the same `Nats-Msg-Id`. Nothing is lost; retry only one of the two.
  The
  subscriber's Publisher counts the streams as ensured by `Subscribe`, so a
  try is one publish, with no stream probe first; a Publisher whose ensure
  failed tries it again on the next publish. The message's connection (or,
  on a serial subscriber, the whole loop) is held for this: 2.5 s when the
  DLQ refuses at once, about 8.5 s at worst, inside the SDK runner's 30 s
  shutdown grace.
- On the fifth delivery, if every try fails, it leaves the message unacked
  (no NAK, no term), keeps the handler error in memory by stream sequence,
  and logs `Could not copy the message to the DLQ; it is left unacked and
  comes back once more, only to be copied to the DLQ` at warn level. One
  ack wait later (2 min, from the last heartbeat) the server delivers it a
  sixth time.
- The sixth delivery runs no handler. It is not counted as an attempt or a
  redelivery, and its copy says `X-Vrsky-Delivered: 5`. Its
  `X-Vrsky-Last-Error` is the fifth attempt's error when the same worker
  process kept it; otherwise (a killed worker, another replica)
  `the last delivery attempt did not finish (the worker stopped, or could
  not reach the dead-letter queue); it may or may not have reached the
  target` (`messaging.ErrLastAttemptUnfinished`). A worker killed after its
  handler succeeded but before the ack is in that second group: the target
  got the message, and the DLQ entry says it may have. When the DLQ already
  held the copy, nothing new is stored. The worker still counts it in
  `vrsky_dlq_messages_total`, unless the same process counted that copy on
  the fifth attempt (then it logs `Message already in the DLQ; acked
  without a second copy`): the fifth attempt's tries may all have timed out
  with the copy stored, so nothing counted it, and a copy `DLQGrowing`
  never sees is worse than one counted twice.
- On the sixth delivery, if every try fails, it leaves the message
  unacked. It logs `Could not copy the message to the DLQ; it is left
  unacked and stays only in VRSKY_DATA` at error level with `stream_seq`,
  tenant, connection, worker, the last handler error and the DLQ error, and
  counts it in `vrsky_dlq_publish_failed_total{pipeline_id, worker}`, which
  the `DLQCopyFailed` alert watches. When its ack wait runs out the server
  drops it from the durable.

The message is then only in `VRSKY_DATA`, at the logged sequence, until the
stream's 72 h age limit or its size caps remove it. Recovering it is by hand
(see the [operator guide](operator/troubleshooting.md#a-message-that-could-not-be-dead-lettered)).
That takes two failed rounds of DLQ copies about two minutes apart, or a
worker killed on the fifth attempt and the DLQ failing on the sixth, or a
worker killed during the sixth delivery too: that last case leaves only the
`MAX_DELIVERIES` advisory and no log line. An advisory listener that copies
such messages was considered and not built (#832).

Durables pick up the new `MaxDeliver` on their own: `ensureConsumer`
updates an existing durable in place when its worker next subscribes, and
keeps its position, so nothing is replayed. `EnsureStreams` raises the DLQ's
duplicate window the same way. During a rolling update a pod still on the
old code can get a sixth delivery and runs the handler once more on it.

#### Several connections at once (#778)

An SDK worker handles up to `WORKER_DISPATCH_CONCURRENCY` messages at once
(default 4), for different connections. The messages of one connection
(tenant and connection, from the subject) still run one at a time, in the
order the worker received them, so whatever order a connection had before it
keeps. A slow delivery (a Salesforce Bulk poll, a 30 s HTTP timeout, a
streamed upload of up to 15 min) now holds its own connection and one of the
slots, not every tenant on the worker.

- Set `WORKER_DISPATCH_CONCURRENCY=1` on a worker's Deployment to go back to
  one message at a time. An invalid value logs a warning and uses 4.
- Each slot can hold a management-DB connection (the worker pool is 6, see
  `DB_MAX_OPEN_CONNS`), and the bifrost-catalogue report lane holds one for
  up to 30 s, so raise the two together.
- Offloaded payloads that a worker buffers in memory at once add up to no
  more than the rehydrate cap (`PAYLOAD_REHYDRATE_MAX_BYTES`, 128 MiB), the
  budget a worker had when it held one at a time. Each takes its declared
  size, so small ones run side by side and one near the cap runs alone; one
  of unknown size takes the whole budget. The budget is first come, first
  served, so while a large payload waits for room the smaller ones behind it
  wait too. They wait without a dispatch slot, so only offloaded payloads
  are held up, never inline messages of other connections. Inline payloads
  and streamed ones (`DeliverStream`) don't use it.
- Ack, retry, the delay caps above and the DLQ are what they were: each
  message is settled the same way, only on its connection's goroutine.
- What it does not change: the server hands out a durable's messages in
  stream order under one `MaxAckPending` (32). A connection with a backlog
  behind a slow delivery can still take every slot, and the next connection
  waits for slots to free. A consumer per connection would end that
  (`plans/issue-778-concurrent-dispatch.md`, option B).
- `Halt` stops fetching and returns at once. `Stop` returns once every
  message the worker already received is handled and settled.

The core services that call `messaging.Subscribe` themselves (data-filter,
data-converter, the tenant-consumer bridge, the remote-agent gateway) leave
`SubscriberOpts.Concurrency` at 0 and stay serial.

### AckWait, in-progress heartbeats & redelivery (#139)

The durable consumer's **AckWait** is the crash-recovery window — how long
JetStream waits for an ack before assuming the worker died and redelivering. It
is **not** the per-message time budget: from the moment the subscriber
receives a message until it is acked or NAK'd, it sends periodic
`InProgress()` heartbeats (every `AckWait/2`) that reset the server-side
timer, so a handler can legitimately run far longer than AckWait (slow
producer target, large payload, bulk API) **without** triggering a duplicate
delivery (`pkg/messaging/subscriber.go`).

A heartbeat error that may pass (a full reconnect buffer) skips that tick;
only one that cannot (the message settled, the connection closed or
draining) ends the heartbeat.

The heartbeat covers messages that wait their turn too (#778): the rest of a
fetched batch on a serial subscriber, and a connection's later messages
behind its slow one. Before, those waited unheartbeated. With one subscriber
on the durable that cost only time, but with two (data-filter and
data-converter run two replicas, and every worker has two pods for a moment
in a rolling update) a waiting message whose ack wait ran out went to the
other subscriber and was handled twice.

- JetStream stores `Backoff[0]` as the effective AckWait when a backoff schedule
  is set, so the two are always kept aligned to avoid the re-bind crash-loop in
  [#99]. AckWait is tunable per worker via the `WORKER_ACK_WAIT` env (a Go
  duration, e.g. `2m`); raising it on an existing durable reconciles the
  consumer in place (`UpdateConsumer`) rather than failing to re-bind.
- **Idempotency / dedup:** delivery is at-least-once. Producers publish with a
  stable `Msg-Id` (the envelope ID), and the main stream's **5-minute duplicate
  window** (`Duplicates: 5*time.Minute`) collapses re-published duplicates. The
  full redelivery-to-DLQ backoff schedule (≈156s) fits well inside that window,
  so a message that is NAK'd and retried across the whole schedule is still
  deduplicated. A rate-limited destination can take longer (up to 8 minutes
  at the 2 min cap), but a destination publishes nothing back to the stream,
  so the window does not apply to it. Downstream sinks should additionally treat writes as idempotent
  where the target allows it (e.g. upsert by key).

### Dead Letter Queue

A message that fails five deliveries (`MaxDeliveryAttempts`; redelivered after
1 s, 5 s, 30 s and 2 min, or at once over the cap above) is dead-lettered. So
is one whose error is `sdk.DeadLetter`, on the delivery that returned it: a
destination node with a setting missing, or a `401`/`403` from the HTTP
destination (#825). Either way:

1. The message is copied to the `VRSKY_DLQ` stream with the last error and
   the attempt count, and acked on the data stream. A handler that panics
   is dead-lettered the same way. If the copy fails three times on the
   fifth attempt, or that attempt's worker stops, the message comes back
   once more only to be copied. If that copy fails too, it is not acked and
   stays only in `VRSKY_DATA`
   ([When the DLQ copy fails](#when-the-dlq-copy-fails-811-832)).
2. `vrsky_dlq_messages_total` goes up, and the `DLQGrowing` alert fires
   when a pipeline dead-letters messages for 10 minutes. The metric has no
   tenant label, so the alert goes to the platform's notification targets,
   not the tenant's. Nothing is sent per message.
3. The message is kept for 7 days.
4. The connection's DLQ view in the UI lists the messages and can retry one
   (republished to the data stream, so every worker sees it again) or
   discard it.

A destination that returns `sdk.Permanent` is not retried at all: the message
is acked and dropped, and never reaches the DLQ.
`vrsky_messages_dropped_total{connector, reason}` counts those drops
(`reason="permanent"`) and the envelopes that don't parse
(`reason="unparseable_envelope"`). Which errors each destination marks
permanent, and which dead-letter at once, is in the
[operator troubleshooting guide](operator/troubleshooting.md#which-failed-messages-reach-the-dlq).

---

## Deployment & Operations

### Kubernetes Manifests

**Platform NATS** (StatefulSet):

```yaml
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: nats-platform
  namespace: vrsky-platform
spec:
  serviceName: nats-platform
  replicas: 3
  selector:
    matchLabels:
      app: nats-platform
  template:
    metadata:
      labels:
        app: nats-platform
    spec:
      containers:
        - name: nats
          image: nats:2.12-alpine
          args:
            - "-js"
            - "-c"
            - "/etc/nats/nats.conf"
          resources:
            requests:
              cpu: 2
              memory: 4Gi
            limits:
              cpu: 4
              memory: 8Gi
          volumeMounts:
            - name: config
              mountPath: /etc/nats
            - name: jetstream
              mountPath: /data/jetstream
  volumeClaimTemplates:
    - metadata:
        name: jetstream
      spec:
        accessModes: ["ReadWriteOnce"]
        resources:
          requests:
            storage: 100Gi
```

**Tenant NATS** (Deployment, dynamically created):

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: nats-tenant-a-1
  namespace: vrsky-tenants
spec:
  replicas: 1
  selector:
    matchLabels:
      app: nats
      tenant: tenant-a
      instance: "1"
  template:
    metadata:
      labels:
        app: nats
        tenant: tenant-a
        instance: "1"
    spec:
      containers:
        - name: nats
          image: nats:2.12-alpine
          args:
            - "-m"
            - "8222" # Monitoring port
          resources:
            requests:
              cpu: 1
              memory: 2Gi
            limits:
              cpu: 2
              memory: 4Gi
```

### Auto-Scaling Logic

```go
// Control Plane monitors tenant NATS instances
func monitorTenantCapacity(tenantID string) {
    instances := getNATSInstances(tenantID)

    for _, instance := range instances {
        metrics := getMetrics(instance)

        // Check integration count
        if metrics.IntegrationCount >= 50 {
            provisionNewNATSInstance(tenantID)
            log.Info("Scaling tenant NATS (integration limit)",
                "tenant", tenantID,
                "count", metrics.IntegrationCount)
        }

        // Check throughput
        if metrics.MsgRateSustained > 100_000 {
            provisionNewNATSInstance(tenantID)
            log.Info("Scaling tenant NATS (throughput limit)",
                "tenant", tenantID,
                "rate", metrics.MsgRateSustained)
        }
    }
}
```

---

## Monitoring & Observability

### Key Metrics

**Platform NATS**:

- JetStream stream size (GB)
- KV bucket size (GB)
- Message rate (msgs/sec)
- Consumer lag (messages)
- Node health (up/down)

**Tenant NATS**:

- Integration count per instance
- Message rate (msgs/sec)
- Connection count
- Memory usage (MB)
- CPU usage (%)

**Alerting Thresholds**:

```yaml
alerts:
  - name: TenantNATSHighLoad
    condition: msg_rate > 80K msgs/sec for 5min
    action: Provision new instance

  - name: TenantNATSMemoryHigh
    condition: memory > 3GB
    action: Alert + investigate

  - name: PlatformNATSKVFull
    condition: kv_size > 80GB
    action: Alert + increase retention

  # Built as DLQGrowing in infrastructure/prometheus-rules.yml; it goes to
  # the platform's targets, not the tenant's (see "Dead Letter Queue").
  - name: DLQGrowing
    condition: increase(vrsky_dlq_messages_total[10m]) > 0 for 10min
    action: Alert platform + investigate
```

---

## Security Considerations

### Authentication

**Platform NATS**:

- Service account credentials (control plane only)
- TLS encryption (in-cluster)
- No direct tenant access

**Tenant NATS**:

- Generated credentials per tenant
- Workers authenticate via JWT tokens
- Credentials rotated monthly

### Isolation

**Network Policies**:

```yaml
# Tenant NATS can only be accessed by tenant's workers
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: tenant-nats-isolation
spec:
  podSelector:
    matchLabels:
      app: nats
      tenant: tenant-a
  ingress:
    - from:
        - podSelector:
            matchLabels:
              tenant: tenant-a
```

---

## Cost Analysis

### Resource Usage (Example: 100 Tenants)

**Platform NATS** (shared):

- 3 nodes × 4 CPU × 8GB = 12 CPU, 24GB RAM
- Storage: 300GB SSD
- **Cost**: ~$200-300/month (AWS EKS)

**Tenant NATS** (100 tenants, avg 1.5 instances each):

- 150 instances × 2 CPU × 4GB = 300 CPU, 600GB RAM
- **Cost**: ~$2000-3000/month (AWS EKS)

**Total**: ~$2500/month for 100 tenants = **$25/tenant/month**

**Scaling Economics**:

- Adding 1 tenant = ~$25/month incremental cost
- Shared Platform NATS amortizes across all tenants
- Linear scaling (predictable cost model)

---

## Future Enhancements

### Phase 2 (Post-POC)

- [ ] Multi-region Platform NATS (geo-replication)
- [ ] NATS super-cluster for cross-tenant integrations
- [ ] Auto-scaling based on predictive load
- [ ] NATS KV → PostgreSQL archival pipeline

### Phase 3 (Enterprise)

- [ ] Dedicated Platform NATS per enterprise tenant
- [ ] Custom retention policies per tenant
- [ ] NATS leafnode support for edge deployments

---

## References

- [NATS Documentation](https://docs.nats.io/)
- [JetStream Design](https://docs.nats.io/nats-concepts/jetstream)
- [NATS KV Store](https://docs.nats.io/nats-concepts/jetstream/key-value-store)

---

## Decision History

| Date       | Version | Changes                                   |
| ---------- | ------- | ----------------------------------------- |
| 2026-01-27 | 1.0     | Initial hybrid NATS architecture approved |

---

**Status**: ✅ Approved - Ready for implementation

**Next Steps**:

1. Create GitHub issues for implementation tasks
2. Set up NATS Helm chart repository
3. Build control plane NATS provisioning API
4. Implement worker discovery service
5. Create monitoring dashboards
