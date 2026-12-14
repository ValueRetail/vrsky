# #832: a sixth delivery that only dead-letters

Checked in the code on 2026-12-14 (`main` at `32d9563b`). Backlog item 206.
Follows #811 (`plans/issue-811-last-delivery-dlq.md`, shipped in #838).

## Decision (from the issue, not reopened here)

Set the durable's `MaxDeliver` one higher than the attempts the subscriber
counts. Delivery 5 stays the last real attempt. Delivery 6 happens only
after a failed DLQ copy or a worker killed mid-attempt; it only dead-letters
and then acks. No advisory listener.

## What the code does today (verified)

- Every data-flow durable is made by `messaging.Subscribe` →
  `ensureConsumer` (`src/pkg/messaging/subscriber.go`), with
  `MaxDeliver: MaxDeliveryAttempts` (5), `BackOff` = the subscriber's
  schedule (`DefaultBackoff`, 4 steps, or the caller's) and
  `AckWait = BackOff[0]`. SDK workers, the remote-agent gateway's output
  durables and the tenant-consumer bridges all go through it. The only
  other consumer VRSky creates is the NATS source's durable on an external
  stream (`cmd/nats-consumer/source.go`, `MaxDeliver: -1`), untouched here.
- `ensureConsumer` compares every field it sets (`consumerDrift`) and calls
  `UpdateConsumer` in place on drift, keeping the position. So a changed
  `MaxDeliver` reaches an existing durable when its worker next starts. No
  manual step (see Rollout).
- nats-server (2.15.1 source; production runs 2.12, same code): `MaxDeliver`
  is updatable (`updateConfig` sets `o.maxdc`). A consumer is refused when
  `len(BackOff) > MaxDeliver` (`JSConsumerMaxDeliverBackoffErr`), on create
  and update. The ack wait of delivery `n` is `BackOff[min(n-1, len-1)]`, so
  delivery 5's (and 6's) is the last step, 2 min by default.
- `hasMaxDeliveries` drops a message from the durable once its delivery
  count reaches `MaxDeliver` and its ack wait runs out. A message the server
  already dropped is below the ack floor or out of `pending`; raising
  `MaxDeliver` later does not bring it back.
- `Subscriber.deadLetter` copies with `Msg-Id: <stream>-<sequence>`.
  `VRSKY_DLQ` had no `Duplicates` set, so the server's 2-minute default.

## The gap the dedup did not cover

The sixth delivery after a copy that was stored on the fifth but never
acked (worker killed between the publish and the ack) comes one ack wait
after the last heartbeat: 2 minutes in production, about the same as the
DLQ's 2-minute duplicate window, plus however long until a worker of that
durable fetches again (a pod restart). So the Msg-Id alone would not have
kept it to one copy. Raising `VRSKY_DLQ`'s window to 10 minutes covers the
2-minute ack wait plus 8 minutes for a worker to come back (a restart,
CrashLoopBackOff's 5-minute cap). A sixth delivery later than that, after
the fifth attempt's copy was stored and its ack lost, still makes a second
copy: visible, same `Nats-Msg-Id`, not a loss. The most likely way to get
there is parking the cluster (`az aks stop`, 16:00–07:00) with a worker
between its copy and its ack: the sixth delivery comes after the next
start, hours later.

Looking the copy up in the DLQ before publishing was the other option: the
DLQ has no index by Msg-Id, so it would mean scanning the connection's DLQ
subject from the message's time, which for a failing busy connection is a
lot of messages per sixth delivery. Not done.

## Change

`src/pkg/messaging`:

1. `ConsumerMaxDeliver = MaxDeliveryAttempts + 1` is the durable's
   `MaxDeliver`. `MaxDeliveryAttempts` stays 5 and keeps its meaning (the
   handler runs at most five times).
2. `dispatch`: a delivery with `NumDelivered > MaxDeliveryAttempts` does not
   run the handler, does not count as a redelivery
   (`vrsky_message_redelivery_total`) and observes no processing time. It
   goes straight to `deadLetter`.
3. `deadLetter`:
   - `X-Vrsky-Delivered` is `min(NumDelivered, MaxDeliveryAttempts)`, so 5
     on the sixth delivery.
   - On the fifth attempt, a copy that fails all three tries leaves the
     message unacked as before, but the log is a warning that it comes back
     once more, the handler error is kept in memory by stream sequence, and
     `vrsky_dlq_publish_failed_total` is not counted (it is not lost yet).
   - On the sixth delivery, `X-Vrsky-Last-Error` is the kept error when this
     process has it, else `ErrLastAttemptUnfinished` ("the last delivery
     attempt did not finish (the worker stopped, or could not reach the
     dead-letter queue); it may or may not have reached the target").
   - On the sixth delivery, a copy that fails all three tries is left
     unacked, logged at error level with the stream sequence and counted in
     `vrsky_dlq_publish_failed_total`: the #811 behaviour, one delivery
     later. The server drops it when its ack wait runs out.
   - On the sixth delivery, a copy the DLQ answers as a duplicate is
     counted in `vrsky_dlq_messages_total`, unless this process counted
     that stream sequence's copy on the fifth attempt (then it is acked
     with an info log). The fifth attempt's copy may have been stored with
     every answer lost (a timeout), so that attempt counted nothing; or it
     ran on another replica. A rare double count beats a copy that
     `DLQGrowing` never sees (review of #974).
4. The kept errors: at most `MaxAckPending` entries, each dropped after an
   hour or when the sixth delivery takes it. Past the cap the sixth delivery
   uses `ErrLastAttemptUnfinished`. The counted fifth-attempt copies are
   kept the same way, for one DLQ duplicate window; past the cap a
   duplicate is counted again.
5. `Publisher.publishToDLQ` returns the PubAck's `Duplicate`;
   `PublishToDLQ` is unchanged for its callers.
6. `EnsureStreams`: `VRSKY_DLQ` gets `Duplicates: DLQDuplicateWindow`
   (10 min), reconciled in place by the existing drift check.

Nothing else reads `MaxDeliver`: `IsDeadLetterNow` and the retry path see
only deliveries 1-5; the remote agent's `NumDelivered < MaxDeliveryAttempts`
check runs in a handler, which delivery 6 never calls; `ExpectDLQOnAttempt`
reads `X-Vrsky-Delivered`, which still says 5. #926 (per-connection
consumers) would create them through `Subscribe` too.

## Decisions made without asking

- Delivery 5's failed copy leaves the message unacked rather than NAK'd
  with a delay. The server brings it back one ack wait later either way;
  unacked is the same path a killed worker takes, and holds no place in the
  delayed set.
- If the copy fails on delivery 6, the message is left unacked, logged and
  counted (the #811 give-up). It is lost from the durable then, with the
  advisory. Nothing more can be done without another delivery.
- The counter `vrsky_dlq_publish_failed_total` counts only that final
  give-up, once per message. Its Help text is unchanged.
- The DLQ's duplicate window goes to 10 minutes (stream config; see above).
  Side effect: two workers that give up on the same message (fan-out) now
  collapse into one DLQ entry within 10 minutes instead of 2. That collapse
  was already documented and is what a retry wants (a retry goes to every
  destination); the troubleshooting text now says 10 minutes.
- The sixth delivery is not a redelivery in `vrsky_message_redelivery_total`
  and has no `vrsky_message_processing_seconds` sample.

## Rollout for existing durables

No manual step. Every worker reconciles its durable's `MaxDeliver` (5 → 6)
in place when it starts, before it binds, keeping the position; the deploy
restarts every worker because `pkg/messaging` is in every image. The first
service to start updates `VRSKY_DLQ`'s window. A durable whose owner has not
started since (an offline agent's output durable) stays at 5 until it does,
and delivers nothing meanwhile. During a rolling update a pod still on the
old code can get a sixth delivery and run its handler once more, and an old
pod that restarts mid-rollout sets 5 (and the 2-minute window) back until
the next new pod starts. Read-only checks are in
`docs/operator/troubleshooting.md` ("After the #832 deploy").

## Acceptance criteria

1. Embedded JetStream, table-driven (`TestSixthDeliveryOnlyDeadLetters`,
   `pkg/messaging`): worker killed during attempt 5 → one DLQ copy on
   delivery 6 by another worker, which runs no handler; DLQ refusing on
   attempt 5 and back for 6 → one copy with the fifth attempt's error
   (also with a panic on 5); copy stored on 5 and its ack lost → no second
   copy (counted twice, once per worker); every try on 5 stored but timed
   out → one copy, counted once, on 6; DLQ refusing on both → six publishes, no copy,
   counter up once, left unacked then dropped; success on attempt 3 →
   unaffected. Each: handler runs ≤ 5, `X-Vrsky-Delivered: 5`, payload still
   in `VRSKY_DATA`.
2. Through the SDK runner (`pkg/sdk`): `TestProducer_KilledOnTheLastAttemptReachesTheDLQ`,
   and the #811 table updated (two new cases, six publishes when the DLQ
   refuses throughout).
3. An old durable with `MaxDeliver` 5 is raised to 6 by `Subscribe` and
   replays nothing (`TestMaxDeliverRaisedInPlaceReplaysNothing`); a backoff
   of `ConsumerMaxDeliver` steps still subscribes; the DLQ window is
   reconciled and outlasts the last backoff step.
4. Mutation: `ConsumerMaxDeliver` back to 5 fails the new tests.
5. `docs/NATS_ARCHITECTURE.md`, `docs/operator/troubleshooting.md` and
   `AGENTS.md` say what happens.

## Packages touched

`src/pkg/messaging` (messaging, subscriber, publisher, metrics comment,
tests), `src/pkg/sdk` (test), `src/pkg/sdk/harness` (comment). Docs,
`plans/backlog.md`. Consumer config (`MaxDeliver`) and stream config (DLQ
duplicate window): `agent:needs-human`. Nothing deletes or recreates a
stream or consumer, and nothing replays acked messages.

## Risks

- A worker killed during the sixth delivery too, or the DLQ failing on both
  rounds, still loses the message from the durable (logged and counted in
  the second case, only the advisory in the first).
- A sixth delivery after a worker that delivered but was killed before the
  ack dead-letters a message the target has. The DLQ text says it may have
  reached the target; a retry from the DLQ would deliver it twice.
- The DLQ's dedup map holds up to 10 minutes of DLQ copies instead of 2.
  DLQ traffic is far below the data stream's, which keeps 5 minutes.
