# #833: alert when a message's last DLQ copy fails

Backlog item 207. Follows #811 (counter) and #832 (sixth delivery).

## What the counter means now (checked in the code, 2026-12-15)

`vrsky_dlq_publish_failed_total{pipeline_id, worker}`
(`src/pkg/messaging/metrics.go`). `pipeline_id` is the connection id,
`worker` the durable. Since #832 it is counted only on the sixth delivery,
the one that only tries the DLQ copy, when all three tries fail
(`deadLetter`, `default:` case). A failed copy on delivery 5 is not counted;
the message comes back. After the sixth, the server drops the message from
the durable and it lives only in `VRSKY_DATA` (72 h) until someone copies it
to the DLQ by hand. The issue text predates this.

## The rule

`DLQCopyFailed`, warning, no `for`, in a new group `dlq-recovery`.

```
sum by (pipeline_id, worker) (increase(vrsky_dlq_publish_failed_total[30m])) > 0
or
sum by (pipeline_id, worker) (
  vrsky_dlq_publish_failed_total
    unless last_over_time(vrsky_dlq_publish_failed_total[5m] offset 30m)
) > 0
```

The second branch is the normal path: the counter is not initialised to 0,
so a pod's first loss per pipeline and worker starts a new series at 1.
`increase()` catches the second and later losses on a series already
scraped. `last_over_time [5m]` keeps one failed scrape from making an old
series look new 30 minutes later.

Known limit: if a container restarts in place and loses a message again
within about five minutes, with the counter back at the same value, that
loss gets no alert of its own. If the earlier loss was under 30 minutes ago
the alert is already firing, and the error log line is written either way.

## Decisions

- Labels: the metric has no `connector` label, so the PodMonitor's
  `connector` (pod app label) stays `connector` and nothing is
  `exported_connector`. The alert keeps `pipeline_id` and `worker`
  (`DLQGrowing` keeps only `pipeline_id`) and sums away `pod` and `connector`.
- Resolves after the window: a series steady at 1 fires for 30 minutes
  after it first shows or last rises, then stops. The alert is a
  notification, not a gauge of unrecovered messages; the log line and the
  troubleshooting section are the record. Backlog 279 notes the gap.
- Warning, in a group not named `vrsky-*`: `smoke-alerts.sh` fails a
  deploy on `critical` from any group and on anything above info in a
  `vrsky-*` group. A deploy neither causes nor fixes a lost message, so it
  must not turn a rollout red (the reasoning behind `catalogue-reports`).
- Routing: no `tenant_id` label on the metric, so it goes to platform
  targets, as `DLQGrowing` does.
- Runbook link: in the description, as a repo path with the anchor
  `docs/operator/troubleshooting.md#a-message-that-could-not-be-dead-lettered`
  (the heading exists), as the other alerts do; none has a `runbook_url`.

## Files

- `infrastructure/prometheus-rules.yml`: the rule.
- `infrastructure/prometheus-rules-test.yml`: five groups (first sample
  already 1; 0 to 1 with a pod gone; steady at 1; stays 0; a failed scrape
  long after the loss).
- `infrastructure/prometheus-rules-test-legs.yml`: the groups, in leg 1/4.
- `docs/operator/troubleshooting.md`, `monitoring.md`,
  `docs/OBSERVABILITY.md`, `docs/NATS_ARCHITECTURE.md`.
- `plans/backlog.md`: 207 struck, 279, 289 and 290 added.

## Verification

`promtool check rules`, `promtool test rules` (the docker commands from
`build-push.yml`), `go test -count=1 ./pkg/managementapi/` (guards that read
the rules files and the legs file). Mutation: without the second branch the
first-sample group fails.
