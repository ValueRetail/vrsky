# #968: Retailhero's final answers to catalogue reports

Follows #904 (the `retailhero_catalogue_report` destination, plan
`plans/issue-898-catalogue-reports.md`). Retailhero's intake is merged
(ValueRetail/Retailhero#4134). Its contract, "Reports (#3946)" in
Retailhero's `docs/contracts/pos-publication-bifrost-catalogue.md`, settles
the answers. Path, body and auth already match; only the answer handling in
`src/cmd/bifrost-catalogue-producer/report.go` (`postReport`) changes.

## The contract against today

| Answer | Contract | Before this change |
|---|---|---|
| 201 `recorded`, 200 `repeated` | done | done |
| 409 `intent-conflict` (same store and seq, other content) | DLQ and alert | retried for the whole window, then DLQ; no alert |
| 400 `request-invalid` / `body-too-large` (a JSON pointer in `issue.fieldPaths`; a U+0000 anywhere in the line) | permanent | retried, then DLQ |
| 403 `action-not-granted` (no `pos-publication.report` grant, or no active Bifrost catalogue target serves the store in the tenant) | permanent | retried, lane waits, then DLQ |
| 401 `authentication-required` | permanent | retried, lane waits, then DLQ (unchanged, see below) |
| 503 | retry | retry |

Retailhero's refusals are D48 `error.response` bodies: the code is
`issue.code`, the pointer `issue.fieldPaths`, plus `correlationId`. The
reason reader looked only at top-level `error`, `code` and `message`, so
the DLQ header carried the raw JSON, cut at 300 characters.

## Acceptance criteria

1. 409 and 400 go to the DLQ on the first attempt (`sdk.DeadLetter`), and
   the lane moves on to the next seq.
2. A 409 increments `vrsky_retailhero_report_conflicts_total{connector}`.
   An alert rule fires on it, with a promtool unit test. The DLQ header
   (`X-Vrsky-Last-Error`) names the store and the seq.
3. 403 goes to the DLQ at once, and the reason names the missing
   `pos-publication.report` grant or the store not being served by this
   target.
4. 401, 408, 425, 429, 5xx, 3xx and network errors behave as before
   (retried; 429 waits for `Retry-After`; the lane waits).
5. A message whose report is dead-lettered on one node while another node
   of the same message is only retried is retried, not dead-lettered at
   once, and nothing is lost or recorded twice.
6. Tests: a table test per answer against a fake Retailhero (httptest)
   through the real runner on the embedded JetStream, checking the DLQ on
   attempt 1 for 409, 400 and 403, retries for 503, 429 and 5xx, and success
   for 200 and 201. A lane test where a 409 for seq N does not stop seq N+1.
   A mutation run that reverts the 409 `DeadLetter`.
7. Docs: the Bifrost connector page has the answers table and what an
   operator does on a 409. The #898 plan no longer says other 4xx are
   retried where that has changed.

## Decisions

### The lane moves on past a 403

A 403 means the credential has no `pos-publication.report` grant, or the
store has no active Bifrost catalogue target in the caller's tenant. Both
are about the node and the store, not this report: every later report of
the store gets the same 403 until someone fixes the grant or the target.
So holding the lane behind it buys nothing, and costs:

- Later reports would be held by being retried. Held reports take the
  subscriber's delayed-NAK slots (4 per connection, 8 per pod), so other
  tenants on the pod lose slots for up to the gap wait, and every report
  past the slots is dead-lettered with "waits for report N", which hides
  the real cause.
- After the 2-minute gap wait they are sent anyway and get the 403. The
  end state is the same as moving on, only slower and with worse texts.

Moving on, every report of the store goes to the DLQ at once with the real
reason. Once the grant or target is fixed, a DLQ replay sends them again
(the lane sends a seq it has passed as a repeat; Retailhero records the
first copy with 201). A report that arrives after the fix and before the
replay goes ahead of the replayed ones. That is fine here: Retailhero keys
reports on (store, seq) and matches `till-loaded` to `import-committed` by
`version` when it reads them, so arrival order does not change what it
shows. #904 held the lane on 401/403 because it assumed strict order
mattered more than it does.

Nothing is lost (every refused report is in the DLQ) and nothing is
recorded twice (Retailhero answers a repeat with 200, other content under
the same seq with 409).

### 401 stays as it was

The brief and the issue keep 401 as today: retried, lane waits, then DLQ.
A 401 can be a token that is being rotated, so retrying it is cheap
insurance. Retailhero's contract calls it permanent; switching it is a
one-line change if wanted later.

### Other 4xx stay as they were

The contract names only 400, 401, 403 and 409. A 404, 405, 413 or 422 would
mean a wrong `url` or a proxy in front, not something Retailhero said about
the report, so they keep the #904 handling: retried, then the DLQ, and the
lane moves on.

### DeadLetter inside the per-node join

`deliverReports` joins the errors of all report nodes of the message and
wraps the join in `sdk.Retriable`. `messaging.IsDeadLetterNow` sends the
message to the DLQ on this attempt only when every branch of the join asks
for it. So:

- one node, 409/400/403: the only branch is `DeadLetter`; DLQ on attempt 1.
- node A 409, node B 503: B's branch is not `DeadLetter`, so the message is
  retried. On the retry A's lane has passed the seq, so A sends it again as
  a repeat, gets the same 409 and asks for the DLQ again; B gets another go.
  Once B is recorded, A's branch is the only one left and the message goes
  to the DLQ. If B never recovers the message goes to the DLQ on the last
  attempt with both reasons. B's report is never cut short by A's refusal,
  and A's refusal is never lost.
- `RateLimited` on B (429) with `DeadLetter` on A: B is not `DeadLetter`,
  so the message waits for B's `Retry-After`, as above.

The 409 counter counts answers, so a 409 that is sent again on such a retry
counts again. The alert fires on any increase, so that only changes the
number, not whether it fires.

### The counter

`vrsky_retailhero_report_conflicts_total{connector}`, registered with
`promauto` next to the producer like `vrsky_bc_producer_skipped_existing_total`.
`connector` is the worker name (`bifrost-catalogue-producer`), as on
`vrsky_messages_dropped_total`. In production the `vrsky-connectors`
PodMonitor sets the target label `connector` from the pod's app label
(`vrsky-bifrost-catalogue-producer`) without `honorLabels`, so the
metric's own label is stored as `exported_connector`. The alert groups by
the scrape's `connector`, and the promtool tests use both labels as
production stores them. No tenant, connection or store label: the DLQ
header names the store and seq, and the DLQ entry its connection. It counts
409 answers, not reports. The series is created at 0 when the worker
starts, so `increase()` sees a 409 that comes after the first scrape.

### The alert

`RetailheroReportConflict`, severity `warning`, fires when the counter grew
in the last 30 minutes, or when a series shows up already above 0 and had
no sample 30 minutes earlier. The second branch is for 409s handled before
a series' first scrape (a burst right after a pod start, a rollout or a
cluster start): `increase()` has no earlier sample to compare with and
misses them (review of #969). A series that has sat at a non-zero value for
over 30 minutes is in the `offset` and drops out, so the alert resolves. It sits in its own group, `catalogue-reports`, not a
`vrsky-*` group, for the same reason as `backup`: `smoke-alerts.sh` fails a
deploy on any firing `vrsky-*` alert above `info`, and a lost Bifrost log is
neither caused nor fixed by a deploy. It still goes to Teams through
Alertmanager as a platform alert (no `tenant_id`).

A change to `prometheus-rules.yml` makes the deploy job run
`install-monitoring.sh` (`affected.sh` maps it to `monitoring`), so the rule
reaches Prometheus with the merge's deploy, or with the Catch up the
Production check dispatches if the cluster was parked (Catch up applies
the monitoring too). Nothing else in the monitoring
install changes.

### Retailhero's reason

The reason for an answer is read from the D48 body when there is one:
`issue.code`, the `issue.fieldPaths` (the JSON pointer for a 400) and the
`correlationId`, so an operator can quote it to Retailhero. Anything else
falls back to the old reader. The same cleaning applies (token cut out,
control characters dropped, 300 characters).

## Files

- `src/cmd/bifrost-catalogue-producer/report.go`: answer switch, the
  counter, the reason reader, comments.
- `src/cmd/bifrost-catalogue-producer/service.go`: create the counter's
  series in `Configure`.
- `src/cmd/bifrost-catalogue-producer/main.go`: the worker name as a
  constant, shared with the counter label.
- `src/cmd/bifrost-catalogue-producer/report_test.go`,
  `report_stub_test.go`: tests.
- `infrastructure/prometheus-rules.yml`, `prometheus-rules-test.yml`,
  `prometheus-rules-test-legs.yml`: the alert and its test group.
- `docs/connectors/bifrost-catalogue.md`, `docs/operator/monitoring.md`,
  `plans/issue-898-catalogue-reports.md`.

## Risks

- A 403 that is only momentary (a grant being changed while reports flow)
  now puts those reports in the DLQ at once instead of after the retries.
  They come back with a replay.
- With 403 moving the lane, a report that arrives after the fix goes to
  Retailhero ahead of the replayed ones. Retailhero's matching does not
  depend on the order.

## Verification

From `src/`: `gofmt -l .`, `go build ./...`, `go vet ./...`,
`GOTOOLCHAIN=go1.26.3 golangci-lint run`,
`go test -race -count=1 ./cmd/bifrost-catalogue-producer/... ./pkg/sdk/... ./pkg/messaging/...`,
`go test ./...`, `make lint-tenant`, `make lint-connector`. The alert rules
with promtool `check rules` and `test rules`, the docker command from
`build-push.yml`. Mutation: the 409 without `DeadLetter` must fail a test.
