# #898: carry Bifrost's catalogue reports to Retailhero

Issue: ValueRetail/vrsky#898. Linked: ValueRetail/Retailhero#3946 (the
publication page shows the reports), ValueRetail/Bifrost#1238 (Bifrost writes
them).

## What changed from the issue

The issue proposed that VRsky turn its own commit answer into a report. The
contract agreed across the three sessions on 2026-12-02 replaces that:

- Bifrost writes every report as one line of its `reports.jsonl`, two kinds:
  `import-committed` (seq, at, import_id, sequence, version, applied,
  rejected, refused …) and `till-loaded` (seq, at, version,
  till_instance_id, register, store_id). `seq` counts the lines of one
  catalogue-api.
- VRsky carries each line verbatim, one per call, to Retailhero:
  `POST /api/v1/pos-publication/catalogue-reports` with
  `{"storeId": "<Retailhero store id>", "report": <the line>}`, using the
  tenant workload bearer VRsky already sends to Retailhero's POS intake.
- Retailhero ties `import-committed` to its batch through `sequence` (the
  `fact.sequence` VRsky sent on begin) and `till-loaded` through `version`.
  VRsky makes up nothing.
- Retailhero answers 201 (recorded) or 200 (repeat of the same store and
  seq): success. 409 (same seq, other content): permanent, to the DLQ and
  visible. Other 4xx: permanent, to the DLQ. 503, other 5xx, network: retry.
- One report per call, in `seq` order per store, the next one only after the
  previous is acked.

So part 1 ("import committed") and part 2 ("till loaded") are one path in
VRsky; the kinds differ only on Bifrost's side.

## What is not decided: how VRsky reads reports.jsonl

Bifrost#1238 has not chosen the transport (polling catalogue-api with
`since=<seq>`, or a push like Basket's outbox into VRSKY_DATA). Nothing for it
is on Bifrost's main or on a branch yet (checked 2026-12-02). So this PR builds
everything after the reader and leaves the reader as the one missing piece.
What VRsky needs from Bifrost is posted on #898 and Bifrost#1238.

## Acceptance criteria (this PR)

1. A destination `retailhero_catalogue_report` takes one Bifrost report line
   per message and POSTs `{"storeId", "report"}` to the configured Retailhero
   URL with `Authorization: Bearer <token>`. The line goes byte for byte.
2. 200 and 201 ack the message. 409 and other 4xx are retried and end in the
   DLQ with a text that names the store, the seq and Retailhero's code, and
   are logged at error. 5xx, 429 and network errors are retried, then DLQ.
   (Changed by #968: 409, 400 and 403 go to the DLQ on the first attempt;
   see "Answer handling" below and `plans/issue-968-report-answers.md`.)
   No URL, token or response address in any text.
3. Ordered lane per (connection, node, store): a report whose predecessor has
   not been delivered (or given up on) is held, not sent. One report per lane
   is in flight at a time, across pods too.
4. Idempotent on (store, seq): a redelivered report is sent again with the
   same body (Retailhero answers 200); the lane is not moved twice.
5. A lane can never stall for good: a gap that does not close within
   `gapWait` (2 min) is passed, and logged. This holds for held reports
   that have a delayed-NAK slot (4 per connection, 8 per pod, the failing
   head included). Reports held beyond the slots do not wait: they are
   dead-lettered within seconds and recovered by a DLQ replay (see "Held
   reports and the delayed slots"). The reader (#905) keeps one report per
   lane in flight, so that only happens after a restart or a lost message.
6. The catalogue delivery's outcome never depends on a report: the two run on
   different messages, and a message that reaches both node types on one
   connection is delivered to the catalogue only.
7. The node type is known to the management API (rule, URL check at start)
   and offered in the builder, with the token stored as a secret.
8. Tests: the report path on the embedded NATS harness with a stub Retailhero
   and a stub report source; redelivery does not duplicate; an outage retries
   then dead-letters; the lane on a real Postgres; guard tests; a mutation
   run on the idempotency key (the lane's seq comparison).

The seam to the reader is the pipeline message: whichever transport Bifrost
picks, the reader ends by publishing each line as one message, in seq order.
The tests stand in for it with `reportSourceStub`, which does exactly that.

Not in this PR: the Bifrost reader, the onboarding template (it needs the
reader's source node), and the rehearsal (T07, D1-store-5) the issue's "done"
asks for. #898 stays open for those.

## Design

### Where it runs

In `bifrost-catalogue-producer`, as a second node type. A new worker would
need a Dockerfile, a manifest and the deploy script, which are hard-limit
files; the same binary already holds the secret handling and the URL rules
for Bifrost. It is an SDK producer, so retry (1 s, 5 s, 30 s, 2 min) and the
DLQ are the platform's own.

Config, `config.retailhero_catalogue_report`:

| Key | |
|---|---|
| `url` | Retailhero's intake URL, `https://<host>/api/v1/pos-publication/catalogue-reports`. Checked like every credentialed URL (`safeurl.CheckURL`). |
| `token_secret_id` | The tenant workload bearer, the one the sales template stores as `http.token_secret_id`. Inline `token` is refused. |
| `store_id` | The Retailhero store id this Bifrost catalogue serves. |

`store_id` is on the destination, not the source. The coordinator put it on
the report source, but there is no source yet, and a pushed transport (a
`direct` source) has no config at all. One pipeline serves one Bifrost
catalogue-api either way, so it is the same value in the same pipeline. When
the reader is built it can carry it in the message instead; the destination
would then prefer the message's.

### Payload

The envelope payload is the report line. It must be a JSON object with a
whole-number `seq` from 1. Anything else is retried and dead-lettered with the
reason (the evidence stays; there is no Retailhero answer to wait for). The
body sent is `{"storeId":<store_id>,"report":<payload, outer whitespace
trimmed>}`, built from the raw bytes so the line is not re-encoded.

### The lane

State per report node in `connection_node_checkpoints.state` (keyed by tenant,
connection, node; deleted with the connection):
`{"store_id": S, "seq": L, "blocked_since": T}`. L is the highest seq done
(delivered, or refused for good). A changed `store_id` starts a new lane.

For report seq s, under `SELECT … FOR UPDATE` on that row (held across the
POST, so two pods in a rolling update cannot both have the lane):

- A new lane takes the first report as its start: L = s − 1.
- s ≤ L (redelivery, DLQ replay): sent again; the answer decides ack or
  retry; L does not move.
- s = L + 1 (the head): sent. 2xx: L = s. 409, 400, 403 or another
  refusal: L = s (it will never go), and the error goes back so the message
  reaches the DLQ (409, 400 and 403 on this attempt, since #968); any
  retries take the s ≤ L path. 401, 429, 5xx, network: L stays,
  `blocked_since` is set, the error goes back.
- s > L + 1 (a gap): held with a retriable "waits for report L + 1" while the
  gap is younger than `gapWait`, 2 minutes. The gap's clock starts when the
  head first fails or the gap is first seen, and stops when the lane moves.
  2 minutes is short of the platform's whole retry window (about
  2 min 36 s), so a held report that has a delayed-NAK slot goes out on
  its last attempt instead of into the DLQ for waiting (one without a slot
  is dead-lettered at once; see "Held reports and the delayed slots"). The
  cost: a head still on its last retry step
  (about 2 min 36 s after its first failure, later if attempts time out) can
  be overtaken. Counting the head's attempts in the lane would close that,
  but then a successor waiting on a head that recovers late is
  dead-lettered for waiting, which costs an operator a replay; the records
  are the same either way. After that it is sent
  and, on success, L = s, logged as a warning naming the gap. A report that
  was in the gap and comes later (a DLQ replay) takes the s ≤ L path.

Why held reports return an error instead of waiting in Deliver: a producer
handles one message at a time, so waiting would stall every tenant.

### Held reports and the delayed slots (review of #904)

A held report waits by being retried. The subscriber NAKs a failed message
with a delay only while it has a slot: `MaxDelayedPerConnection` (4) per
connection and `MaxDelayed` (8) per pod, from `MaxAckPending` 32
(`pkg/messaging/subscriber.go`). Over that it NAKs with no delay, and the
message spends its 5 attempts in milliseconds and goes to the DLQ. So with
a failing head, the head and three held reports wait out the backoff; every
report after them is dead-lettered at once. The reviewer's probe: two 503s
then recovery, 12 lines, 4 recorded and 8 dead-lettered.

Decision (coordinator): no durable hold queue in this PR. Flow control
belongs in the reader (#905), which publishes the next report of a store
only after the previous one is recorded in the lane. Held reports then only
occur after a restart or a lost message. Until the reader exists the
documented recovery is a DLQ replay, oldest first, which keeps the records
and their order. `TestRunner_HeldReportsOverTheDelayedSlotsAreDeadLetteredAtOnce`
pins the split (4 recorded, 8 dead-lettered, before Retailhero sees a
second call), so a change to the NAK budget fails it.

What this does not guarantee: a predecessor still being retried after
`gapWait`, or replayed from the DLQ later, reaches Retailhero after its
successor. Retailhero records by (store, seq), so the records are the same;
only the arrival order differs. A strict lane needs the reader to send one
report at a time and wait for the lane to move, which is what is asked of it
below.

### Answer handling

Since #968 (Retailhero's merged contract, `plans/issue-968-report-answers.md`):

| Retailhero | Result | Lane |
|---|---|---|
| 200, 201 | ack | L = s (head or gap) |
| 409 `intent-conflict` | DLQ on the first attempt (`sdk.DeadLetter`); error log; `vrsky_retailhero_report_conflicts_total`, alert `RetailheroReportConflict` | L = s |
| 400 `request-invalid`, `body-too-large` | DLQ on the first attempt | L = s |
| 403 `action-not-granted` | DLQ on the first attempt; the reason names the `pos-publication.report` grant and the store | L = s |
| 401 | retried, DLQ; "check the node's token" | stays |
| 429 | retried after Retry-After | stays |
| other 4xx (not in the contract) | retried, DLQ; Retailhero's code | L = s |
| 408, 425, 5xx, network, 3xx | retried, DLQ | stays |

Before #968, 409, 400 and the other 4xx were retried and then dead-lettered,
and 401/403 held the lane.

Retailhero's reason is its D48 `issue.code`, with `issue.fieldPaths` and
`correlationId`, or else its JSON `error`, `code` or `message`, or the body,
with control characters dropped, the token cut out, capped at 300
characters.

### What VRsky needs from Bifrost (posted on #898 and Bifrost#1238)

- `seq`: a whole number from 1 per catalogue-api, contiguous, never reused,
  both kinds in one series. Each line a JSON object, at most 64 KiB.
- If polling: `GET /v1/catalogue/reports?since=<seq>&limit=<n>` returning
  lines with seq > since in seq order (`{"reports": [...], "next": <seq>}`),
  the same bearer credential with a read permission (e.g.
  `catalogue.reports.read`), and reports kept at least 30 days so a VRsky
  outage is covered.
- If pushed: a VRSky envelope per line into VRSKY_DATA as Basket does
  (ADR 0002), `Nats-Msg-Id` = `catalogue-report-<catalogue id>-<seq>`, in
  seq order, one in flight.

## Files

- `src/cmd/bifrost-catalogue-producer/report.go` (new): config, lane, POST,
  answer handling.
- `src/cmd/bifrost-catalogue-producer/lane.go` (new): the lane store
  (Postgres and in-memory).
- `src/cmd/bifrost-catalogue-producer/client.go`: Bifrost's reason text now
  comes from the shared `cleanReason`.
- `src/cmd/bifrost-catalogue-producer/service.go`: load both node types;
  route a message to the catalogue or the report nodes.
- `src/pkg/connectorurl`: `RetailheroCatalogueReport`.
- `src/pkg/managementapi/nodeconfig.go`, `connector_urls.go`: rule and URL
  check at start.
- `ui/src/components/Pipeline/RetailheroCatalogueReportConfigEditor.tsx`
  (new), `PropertyEditor.tsx`. `ui/src/types/nodeConfig.ts` (template keys)
  waits for the template.
- `src/pkg/crypto/secretfields.go`, `docs/SECURITY.md`: the token is a
  credential setting.
- Docs: `docs/connectors/bifrost-catalogue.md`,
  `docs/connectors/retailhero-to-bifrost.md`.

## Risks

- Holding a row lock across an HTTP call: bounded by the 30 s request
  timeout, and the waiter by `lock_timeout` (40 s) and
  `idle_in_transaction_session_timeout` (90 s); one lane per node, low
  volume.
- A report node's unreadable secret holds only the reports, never the
  connection's catalogue deliveries (review finding).
- The gap rule trades strict order for never stalling. Documented above.
- Held reports use the connection's and the pod's delayed-NAK slots for up
  to `gapWait`. Meanwhile a catalogue node on the same connection, or other
  tenants on the pod, can find no slot and be retried at once instead of on
  the backoff. Reports held beyond the slots go to the DLQ within seconds.
- A Retailhero that never answers holds the pod's serial dispatch for up to
  30 s per POST, the same shape as Bifrost's own catalogue path.
- `blocked_since` is each pod's wall clock; skew between pods shifts the
  gap wait.
- A Bifrost `seq` reset makes every report a 409 (the lane sends them as
  repeats, Retailhero holds other content there). Recovery: clear the
  store on Retailhero's side and replace the report node (new node id, new
  lane). Documented on the connector page.
- Retailhero's route is being built in parallel (Retailhero#3946); the
  answers above are the agreed contract, not a running system.

## Decisions made without asking

- Builder destination, not a separate worker (hard-limit deploy files).
- `store_id` on the destination (above).
- A report payload that is not an object with a `seq` goes to the DLQ, not
  dropped.
- 401/403 do not move the lane (the credential is wrong, not the report);
  every other 4xx does. (#968: a 403 moves it too, since it means a missing
  grant or an unserved store, which every later report would also get.)
- `gapWait` = 2 minutes (above).
- 408 and 425 are "not yet" (the lane waits), not refusals.
- Bifrost's own error text is still read from `error` only; Retailhero's
  from `error`, `code` or `message`.
- No onboarding template until the reader exists.

## Verification

From `src/`: `go build ./...`, `go vet ./...`, `golangci-lint run`,
`go test -race` on the producer, connectorurl and managementapi (guard tests
`-count=1`), with `VRSKY_TEST_POSTGRES_URL` for the lane tests,
`make lint-tenant`, `make lint-connector`. From `ui/`: `npx tsc -b`, lint,
`npm run build`, `npx vitest run --coverage`.
