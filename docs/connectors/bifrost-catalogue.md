# Bifrost catalogue

The Bifrost catalogue connector (`bifrost_catalogue`) delivers catalogue items
(articles and prices) to the catalogue-api of Bifrost, the POS and basket
platform. It is a destination only. It uses Bifrost's staged import, so a full
price list lands atomically and Bifrost's shrink guard applies. The contract is
`docs/catalogue-doors.md` in the Bifrost repository.

For a handful of changed prices, the [HTTP producer](http.md) can already call
`PUT /v1/catalogue/items` one message at a time. This connector is for the
cases that endpoint can't cover: a whole list that must replace the catalogue
in one step, or a delta of many rows.

## How an import runs

For each message the connector runs one import against Bifrost:

1. `POST /v1/catalogue/imports` with `{"kind": "full" | "delta"}` opens it.
2. `POST /v1/catalogue/imports/{id}/items` sends the items in batches of
   `batch_size`. Each request has an `Idempotency-Key` (`<message id>-<batch
   number>`).
3. `POST /v1/catalogue/imports/{id}/commit` makes it visible.
4. On any failure after step 1, `DELETE /v1/catalogue/imports/{id}` abandons it.

Nothing a till sees changes before the commit. A connection that dies at batch
23 of 40 leaves an import that never commits and is abandoned (Bifrost also
drops an untouched import after an hour, and allows 32 open at once).

**One message is one import.** The window is the message, not a time span: the
message must hold everything the import should contain. In `full` mode that is
the whole catalogue, as a JSON array (or `{"items": [...]}`). A source that
emits one message per page or per article must not feed a `full` node, since
every message would replace the catalogue with its page. A bare object is
refused in `full` mode for that reason. Collect the list into one message
first, or use `delta`.

## Configuration

```json
{
  "type": "bifrost_catalogue",
  "bifrost_catalogue": {
    "base_url": "https://catalogue.example.com",
    "token_secret_id": "<secret-uuid>",
    "mode": "full",
    "batch_size": 1000
  }
}
```

- `base_url` (required) — the origin of the catalogue-api. `https`, no user
  name, query string or fragment; private, loopback and link-local addresses
  are refused, like in the other connectors. Bifrost itself runs without TLS,
  so it needs a TLS-terminating proxy in front.
- `token_secret_id` (required) — secret holding the tenant's bearer token. It
  needs the permission `catalogue.import` in Bifrost's credentials. Never put
  the raw token on the node. This is the only setting read from the secrets
  store: other `*_secret_id` keys are ignored, and a `{secret:<id>}`
  placeholder in any setting makes the node fail as misconfigured (retried,
  then the DLQ). The error names the setting, not its value. Since #853 the
  same holds for every connector, and saving or starting such a node is
  refused too ([SECURITY.md](../SECURITY.md#where-a-secret-may-be-referenced)).
- `tenant_id` — Bifrost's tenant ID (the one in its credentials file), not
  VRSky's, sent as `X-Tenant-Id`. Optional: Bifrost takes the tenant from the
  credential and answers 403 if the header names another one.
- `mode` — `delta` (default) upserts the items. `full` makes the items the
  whole catalogue: articles not in the list are removed. The default is the
  safe one on purpose.
- `batch_size` — items per request, 1 to 10000, default 1000. A request is also
  split at about 4 MiB.
- `allow_shrink_reason` — overrides Bifrost's shrink guard for every import of
  this node and is recorded there with the reason. Leave it out. The guard is
  what stops a failed export from emptying the tills; set it only for a run
  where the catalogue is meant to shrink, and remove it afterwards.

## Message payload

A JSON array of item objects, or an object `{"items": [...]}`. In `delta` mode
a single item object is accepted. The items are passed on exactly as they
arrive, field for field, so prices stay the strings the source wrote
(`"24.90"`, never a float) and fields Bifrost adds later pass through.
Bifrost validates the items. The fields it knows today include `article_no`,
`name`, `gtin`, `price_ex_vat`, `vat_code`, `unit`, `category`, `min_age`,
`alcohol` and `effective_from`. Bifrost is adding a VAT-inclusive shelf price
(`price_incl_vat` with `vat_rate`, Bifrost#249); build the item in the
converter in front of this node. Use `.` as the decimal separator: Bifrost
refuses commas.

An empty list, a payload that isn't JSON and an item that isn't an object are
refused without contacting Bifrost.

### Sequence

The object form can carry a `sequence` beside the items:

```json
{"items": [ ... ], "sequence": "2026-11-11T12:00:00.123Z"}
```

It is sent on `begin` as Bifrost's ordering guard (see
[Retries are safe](#retries-are-safe)). It is either:

- a whole number from 1, sent as it is; or
- an RFC 3339 timestamp, sent as its Unix time in milliseconds. This is for a
  source event's own time: a converter can copy a timestamp but can't turn it
  into a number.

It has to grow from one message to the next for the same Bifrost tenant. Use
the source's own time or counter, not a VRSky stream sequence: a stream that
is rebuilt (a DR restore) starts counting again, and Bifrost would then refuse
every later import. Two messages with the same value are one delivery to
Bifrost, so the second is dropped and its rows are lost. A source that can
send two lists in the same millisecond needs a counter instead, and so does a
source whose clock can step backwards. A number that passes through a
converter is read as a floating-point number, so keep it below 2^53
(9007199254740992); a timestamp is the safe form.

Without `sequence` (or with `null`) the import is sent unnumbered, as before:
Bifrost applies it and keeps the highest sequence it already has. A list
payload, or a single item in `delta` mode, has no sequence. A `sequence` that
is neither of the two forms (a fraction, a negative number, `0`, a string that
isn't a timestamp) is refused without contacting Bifrost, like a bad payload.

## What happens on failure

| What went wrong | Result |
|---|---|
| Network error, timeout, 5xx, 3xx | Retried (1 s, 5 s, 30 s, 2 min), then the DLQ. The import is abandoned each time and starts over. |
| 429 (too many imports open) | Retried after `Retry-After`. |
| 401, 403 | Retried, then the DLQ. The token, its `catalogue.import` permission or `tenant_id` is wrong. Fix the node, then replay the message from the DLQ. |
| 413, or 400 on items | Retried, then the DLQ. Either a proxy in front of Bifrost refuses the request size (ingress-nginx defaults to 1 MiB; lower `batch_size`) or an item isn't valid UTF-8/JSON (fix the source). Then replay from the DLQ (with a `sequence`, see [Replaying from the DLQ](#retries-are-safe)). |
| 404 | Retried: the import expired or Bifrost restarted (imports live in its memory). On the first call it can also mean `base_url` isn't the catalogue-api. |
| 200 that isn't Bifrost's (an HTML page from a proxy, an items answer without `total_so_far`, or one whose count differs from what was sent) | Retried, then the DLQ. The import is abandoned. |
| 409 at commit, for a message with a `sequence` | Dropped, not retried or dead-lettered: Bifrost already has this import or a newer one. In `full` mode, when the tenant gets only full lists, nothing is lost (a newer whole list is live) and it is logged as a warning. In `delta` mode the message's rows are lost unless a later import carried the same articles, so it is logged as an error (see [Retries are safe](#retries-are-safe)). |
| Other 4xx (the shrink guard, a file that is mostly bad rows, validation, a 409 for a message without a `sequence`) | Dropped, not retried. The same list would be refused again. Bifrost's reason is in the log and in the error text. |
| The node's settings are missing or wrong | Retried, then the DLQ, for a replay after the fix (with a `sequence`, see [Replaying from the DLQ](#retries-are-safe)). |
| The payload isn't a list of items, or its `sequence` can't be used | Dropped. |

Error texts carry Bifrost's own reason (its `{"error": "..."}` body, cut at 300
characters) and never the token or a network address.

A commit answered 200 whose report can't be parsed counts as done only when
the body starts with `{` (if it was cut off by the 1 MiB read limit, the
rejected count is unknown and logged as such). Any other body is retried.

Rows Bifrost rejects while still accepting the import (it takes an import with
a few bad rows) are logged as warnings with their row number, article number
and reason, ten at most per import. They are not retried.

## Retries are safe

A retry never commits a half-filled import: every attempt opens a new import,
and an attempt that fails abandons its own. A message that was committed but
whose acknowledgement was lost (a crash between the commit and the ack) is
delivered again: a `full` import of the same list replaces the catalogue with
the same list, and a `delta` upserts the same rows. On its own that ends in the
same catalogue.

**Ordering needs a sequence.** The connector runs as one pod, and a pod
delivers one message of a connection at a time (other connections run
beside it, #778), so a pipeline's messages that go through on the first
attempt commit in the order they were published. Two pipelines feeding the
same catalogue are not ordered against each other. Two things break the
order even within one pipeline:

- A retry can arrive late (retries wait up to 2 minutes). If an older message
  is retried after a newer one has committed, the older list would commit last
  and win, delta or full.
- A rolling update briefly runs the old and the new pod side by side, and both
  can be running an import at the same moment.

A message with a [`sequence`](#sequence) closes both. Bifrost refuses the
commit with 409 when the tenant already has an import with that sequence or a
higher one (Bifrost#253, `docs/catalogue-doors.md` there), and the connector
drops that delivery and logs it. The same answer covers the redelivery after a
lost ack: the list is already there. Messages without a sequence keep the old
behaviour, so a source that has no growing number or time still has the
retry case open.

**What the guard costs in `delta` mode.** Bifrost keeps one sequence per
tenant, not one per article. So when delta N fails for a while (a 5xx, a
timeout, a Bifrost restart) and delta N+1 commits before N's retry, N is
refused and dropped, even if N+1 held other articles. N's rows then reach the
tills only when a later import carries them. Without the sequence, N would
have committed late and overwritten any article N+1 also held with an older
price. The connector logs such a drop as an error
(`dropped the delivery; its rows reach the tills only if a later import
carries them`); alert on it. To recover, send the articles again with a newer
sequence, or load the whole catalogue in `full` mode (#856).

**Replaying from the DLQ.** A message with a `sequence` that waited in the DLQ
(a bad token, a missing setting) is usually older than what committed while
it waited. Replayed, it is refused with 409 and dropped, as above. Send the
articles again with a newer sequence instead, or replay a copy without
`sequence`.

The connector is kept at one replica on purpose. Two pods would run messages
N and N+1 at the same time, so the older list could commit last even without a
retry, and would use twice as many of Bifrost's 32 open imports, which every
client of that Bifrost shares.

Limits worth knowing:

- If Bifrost accepts the begin but the answer is lost, the connector has no id
  to abandon. That import sits unused until Bifrost expires it after an hour.
- With several Bifrost nodes on one connection, each gets the list. If one
  fails, the message is retried and the others import again, which changes
  nothing.
- The message is held in memory while it is delivered, and a delivery may take
  at most 20 minutes. The payload size is bounded by the platform's claim-check
  limit (128 MiB by default).

## Reports back to Retailhero

Bifrost writes a catalogue report for every committed import and for every
till that loaded a catalogue version, one JSON line each in its
`reports.jsonl` (ValueRetail/Bifrost#1238). The destination
`retailhero_catalogue_report`, served by the same worker, carries those lines
to Retailhero, which shows them on the publication page
(ValueRetail/Retailhero#3946). VRSky reads none of the report's fields except
`seq` and makes up nothing: the line goes as Bifrost wrote it.

**Not usable end to end yet.** How VRSky reads `reports.jsonl` from Bifrost
(a poll of catalogue-api, or a push like Basket's) is open in Bifrost#1238.
Until a source exists the destination can be configured and tested, but
nothing feeds it. What VRSky asked Bifrost for is on #898.

```json
{
  "type": "retailhero_catalogue_report",
  "retailhero_catalogue_report": {
    "url": "https://retailhero.example.com/api/v1/pos-publication/catalogue-reports",
    "token_secret_id": "<secret-uuid>",
    "store_id": "D1-store-5"
  }
}
```

- `url` (required): Retailhero's report intake. `https`, no user name, query
  string or fragment, not a private address (the same rule as `base_url`).
- `token_secret_id` (required): the tenant workload bearer Retailhero issued
  for its POS intake, the same credential the
  [Bifrost sales template](bifrost-sales-to-retailhero.md) stores as
  `http.token_secret_id`. Sent as `Authorization: Bearer`. A token inline on
  the node is refused.
- `store_id` (required): the Retailhero store this Bifrost catalogue serves.
  One pipeline serves one catalogue-api, so one store.

Each message is one report line, a JSON object with a whole-number `seq` from
1. The destination posts `{"storeId": "<store_id>", "report": <the line>}`,
with the line byte for byte (only the newline around it trimmed).

Retailhero's answers follow its contract ("Reports (#3946)" in Retailhero's
`docs/contracts/pos-publication-bifrost-catalogue.md`, #968):

| Retailhero answers | Result | Next report of the store |
|---|---|---|
| 201 `recorded`, 200 `repeated` (the same store and seq with the same content) | Done. | Goes ahead. |
| 409 `intent-conflict` (the same store and seq with other content) | The DLQ on the first attempt, an error log, `vrsky_retailhero_report_conflicts_total` and the `RetailheroReportConflict` alert. See [When Retailhero answers 409](#when-retailhero-answers-409). | Goes ahead. |
| 400 `request-invalid`, `body-too-large` | The DLQ on the first attempt. The reason names the offending members as JSON pointers (`/report/...`). A U+0000 anywhere in the line is one of these. Bifrost has to fix the line; a retry sends the same line. | Goes ahead. |
| 403 `action-not-granted` | The DLQ on the first attempt. The node's credential has no `pos-publication.report` grant, or no active Bifrost catalogue target serves `store_id` in its tenant. Fix that in Retailhero, then retry the messages from the DLQ, oldest first. | Goes ahead, and gets the same 403 until it is fixed. |
| 401 | Retried, then the DLQ: check the credential. | Waits (see below). |
| 429 | Retried after `Retry-After`. | Waits. |
| 408, 425, 5xx (503 included), network error, redirect | Retried (1 s, 5 s, 30 s, 2 min), then the DLQ. | Waits. |
| Another 4xx (404, 422, …; not in the contract, so a wrong `url` or a proxy) | Retried, then the DLQ. | Goes ahead. |

Every DLQ entry's last error (`X-Vrsky-Last-Error`) names the store and the
seq, with Retailhero's code, the JSON pointers of a 400 and the correlation
id Retailhero can look the request up by.

A 403 doesn't hold the next report because it can't be about one report:
every later report of the store gets it too. Holding them would only delay
them by the 2-minute gap wait, use the worker's delayed slots meanwhile,
and put some of them in the DLQ as "waits for report N" instead of the real
reason. A report that arrives after the grant is fixed can reach Retailhero
before the replayed ones. That changes nothing on Retailhero's side: it keys
reports on store and seq, and joins a `till-loaded` to its
`import-committed` by `version` when it reads them.

If a message reaches two report nodes and one of them gets a 409, 400 or 403
while the other is only retried (a 503, say), the message is retried for the
other node. The first node has already moved its lane past the report, so
on each retry it sends it again and gets the same answer. Once the other node has the report, the
message goes to the DLQ with the first node's reason. If the other node never
gets it, the message goes there after the fifth attempt with both reasons.
The DLQ's last-error header is capped at 512 bytes, so the second node's
reason may be cut short there; the worker's log has the whole text.

A message that is not a report (not a JSON object, no usable `seq`), or a node
with a setting missing, is retried and kept in the DLQ too: a report is never
dropped. No error text carries the URL or the credential.

### When Retailhero answers 409

A 409 means Retailhero already holds a report under this store and seq with
other content. Bifrost numbers its report lines once and never reuses a
`seq`, so the usual cause is a lost or replaced Bifrost report log (a
recreated `reports.jsonl`, a restored backup, a catalogue-api moved to new
storage) that started counting from 1 again. Retailhero keeps what it has and
records nothing over it.

1. Find the store and seq in the DLQ entry's "Last error" (the pipeline's
   DLQ panel in the builder, or the connection's events).
2. Compare the line in the DLQ entry with Retailhero's record for that store
   and seq (the publication page, or ask Retailhero with the correlation id
   from the error). If they are the same report with a field that differs
   in form only, say so to Retailhero; nothing is lost.
3. If they are different reports, Bifrost's log has started over. Stop and
   agree with Bifrost and Retailhero what the new log means before anything
   is recorded under those numbers. Don't retry the DLQ entries until then:
   each retry gets the same 409.
4. Once Retailhero's records for the store are cleared, reset the lane
   here as described below, then retry the DLQ entries oldest first.

One lost log gives a 409 for every report up to where the old log ended, so
expect many DLQ entries and a single alert.

### Order and duplicates

Retailhero takes one report per call, in `seq` order per store, and keys them
on (store, seq). The destination keeps a lane per node in
`connection_node_checkpoints` (removed with the connection): the highest `seq`
it is done with. The lane is locked while a report is sent, so even two pods
in a rolling update send one report of a store at a time.

- The first report a lane sees is its start.
- The next `seq` is sent. Delivered, or refused for good (409, 400, 403,
  another 4xx), moves the lane on.
- A later `seq` while the one before it is not done waits: it is retried
  without being sent. If the gap has not closed after 2 minutes it is sent
  anyway and logged as a warning (`Sent a catalogue report past a gap`). The
  2 minutes count from the first failure of the report it waits for, on the
  wall clock of the pod that saw it, so clock skew between pods moves it.
- Waiting means being retried, and a retry waits out its delay only while
  the worker has a delayed slot for it: 4 per connection and 8 per pod. The
  report being retried takes one, so up to three reports can wait behind it.
  If that report goes through, they go out on their next retry. If it keeps
  failing, they go out on their last attempt (about 2 min 36 s after their
  first), after the 2 minutes, rather than into the DLQ; a report still on
  its last retry can then be overtaken by the one after it. Every report beyond the
  slots is retried at once, uses its 5 attempts in milliseconds and lands in
  the DLQ (logged as `Handler error, retrying at once`). So if Retailhero is
  down while many reports queue up, most of them are in the DLQ within
  seconds. Nothing is lost: replay the DLQ oldest first once Retailhero is
  back. The reader of Bifrost's reports, when it comes, sends one report per
  store at a time, so a queue like that forms only after a restart or a lost
  message.
- A `seq` the lane already passed (a redelivery, a lost answer, a replay from
  the DLQ) is sent again with the same body. Retailhero answers it as a
  repeat, so nothing is recorded twice.

So reports reach Retailhero in order whenever each one goes through within its
retries. A report that is still being retried after its successor gave up
waiting, or one replayed from the DLQ later, arrives after the reports behind
it; Retailhero records it under its own seq all the same. To keep the order
strict when Retailhero has been down, replay the DLQ oldest first.

The body is built when the report is sent, from the node's `store_id` at that
moment. Change `store_id` only when nothing is being retried or waiting in the
DLQ, or those reports are recorded under the new store.

If Bifrost starts its `seq` over (its report log recreated), every report
fails with 409 ([above](#when-retailhero-answers-409)): the lane takes the low numbers for repeats and sends them,
and Retailhero already holds other reports under those numbers. Bifrost
must not reuse a `seq`. If it happened anyway, Retailhero's records for the
store have to be cleared on Retailhero's side, and the lane reset here.
There is no reset button: in the builder, delete the report node, add a new
one with the same settings, and save. The new node has a new id, so it gets
a fresh lane that starts at the next report it sees. Then replay the DLQ
oldest first.

Things to know when running it:

- Waiting reports use the delayed slots above for up to the 2 minutes.
  While they do, other messages on the same connection (a catalogue
  delivery that fails, say) and other tenants' messages on the same pod can
  find no slot. They are then retried at once instead of on the backoff,
  and one that keeps failing reaches the DLQ within seconds.
- The worker delivers one message per connection at a time, and up to four
  connections at once (`WORKER_DISPATCH_CONCURRENCY`). A Retailhero that
  accepts the call and never answers holds its connection, and one of the
  four, for up to 30 s per report, the same as a hung Bifrost does on the
  catalogue path.

A message that reaches both a `bifrost_catalogue` node and a report node is a
catalogue delivery: the report node is skipped and an error logged. A report
never decides whether a catalogue import succeeded, and a report node whose
credential can't be read holds only the reports. Give the report node its own
source: on a shared one the report lines go to the catalogue node instead.
