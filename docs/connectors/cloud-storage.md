# Cloud storage (S3 / Azure / GCS)

The cloud storage connector reads from and writes to object stores. A single
connector kind (`cloud_storage`) covers Amazon S3, Azure Blob Storage, and
Google Cloud Storage; the `provider` field selects the backend and which
credential fields apply.

| Provider | Credential fields |
| -------- | ----------------- |
| `s3`     | `access_key_id` + `secret_access_key`. Unless both are set, the AWS default credential chain applies (environment, role). |
| `azure`  | `connection_string`, or `account_name` + `account_key`. |
| `gcs`    | `credentials_json` (service-account JSON). With an `endpoint` and no JSON, no credentials are sent (the emulator). |

## As a source (consumer)

A consumer node lists objects under `prefix` in the configured `bucket` and
downloads them as messages. By default it polls; set `mode` to `event` to
receive object-created notifications instead (S3 → SQS, Azure → Storage
Queue, GCS → Pub/Sub) for low-latency, event-driven ingestion (#106).

Config bullets (all under `cloud_storage`):

- `provider` — `s3` (default), `azure`, or `gcs`.
- `bucket` — the bucket (S3, GCS) or container (Azure) to read from.
  Required.
- `prefix` — key prefix to scope the listing (e.g. `incoming/`). Empty means
  the whole bucket. The listing is recursive: objects under deeper keys
  (`incoming/2026/a.csv`) are ingested too. In event mode it selects the
  keys a notification names, in the same way (see below).
- `region` — provider region (S3).
- `endpoint` — custom endpoint: MinIO or another S3-compatible store (path-style
  addressing is then used), or a private or emulated GCS endpoint.
- Credentials — per-provider, as in the table above.
- `mode` — `poll` (default) or `event` for notification-driven reads.
- `poll_interval_seconds` — poll mode: seconds between listings. `0` or
  unset means one listing, after which the connection shows as stopped. A new
  poll-mode source in the editor saves `60` here without you touching the
  field. A node saved before that change (#589) has no value and lists once:
  open it, press Save Configuration so it gets the `60`, and redeploy. Type
  `0` to choose one listing on purpose.
- `file_pattern` — glob matched against the object's base name (the part
  after the last `/`), e.g. `*.csv`. Empty means every object. Applies in
  both modes.
- `after_action` — what to do with an object once it is published: `none`
  (default, leave it), `delete`, or `move`. Applies in both modes. In poll
  mode, switching from `none` to `delete` or `move` also removes the objects
  already published and still under the prefix.
- `move_prefix` — where `move` puts the object: it is copied to
  `<move_prefix>/<base name>`, then deleted. Required with `move`; without
  it the consumer doesn't start. Moves keep only the base name, so
  `incoming/a/x.csv` and `incoming/b/x.csv` both land on
  `<move_prefix>/x.csv` and the second overwrites the first.

  Starting the connection returns a 400 that names the node when `move` has
  no `move_prefix`, or (poll mode) when `move_prefix` is inside what `prefix`
  lists (#724). The editor shows the rule under "Move to prefix". A config
  saved before that check, or restored on boot, is refused by the consumer,
  which sets the connection to `error` instead of leaving it `running`.

  In poll mode the start is also refused when `prefix` would select moved
  objects again (#567). The log says `invalid move_prefix` and names both
  values. Event mode starts anyway, with a warning (below). `prefix` is
  matched as text, not as a folder:
  - Starts: `prefix: incoming/` with `processed/`, `incoming-done/` or `.`
    (the bucket root); `prefix: incoming/a/` with `incoming` (one level
    up).
  - Refused: `move_prefix` equal to or under `prefix` (`incoming/`,
    `incoming/done/`); any `move_prefix` with an empty `prefix` (the whole
    bucket); `prefix: incoming` without the `/` and `incoming-done/`
    (`incoming` lists `incoming-done/…` too); `prefix: data/report_` with
    `data` (`data/report_1.csv` would move onto itself).

  For the bucket root use `.`, not `/`: a move keeps a leading slash, so
  `/` puts `x.csv` at the key `/x.csv`, which S3 and GCS keep as a
  separate key from `x.csv`. The check resolves `.` and `..` the way the
  move does but ignores leading slashes, so it may refuse a config with a
  leading `/` that would have worked on S3 or GCS. In both modes the
  consumer never moves an object onto its own key: that move fails with
  `after-action failed` in the log and the object stays where it is.

  In event mode a moved object sends a new notification, and `prefix` is
  what keeps it out. When the same rule finds `move_prefix` inside `prefix`
  (an empty `prefix` included), an event-mode connection still starts and
  logs a warning, `move_prefix is inside prefix; starting anyway in event
  mode`. A moved key is always `<move_prefix>/<base name>`, so if its
  notification reaches the queue the object is published once more, the move
  onto its own key is refused (`after-action failed`, `already in
  move_prefix`), and it stays in `move_prefix`: one duplicate, no loss, no
  loop. To avoid the duplicate, set a `prefix` with `move_prefix` outside
  it, or scope the bucket notification so moved objects don't reach the
  queue.

Event mode also reads:

- `event_queue_url` — S3: the SQS queue URL. Required.
- `event_queue_name` — Azure: the Storage Queue name. Required.
- `event_subscription` — GCS: the Pub/Sub subscription, as a full path or a
  bare name. Required.
- `event_project` — GCS: the GCP project ID. Required when
  `event_subscription` is a bare name.
- `event_endpoint` — optional endpoint for the queue or Pub/Sub service
  (LocalStack, Azurite, the Pub/Sub emulator). Not the object-store
  endpoint. On GCS it also turns off authentication and TLS for Pub/Sub, so
  use it only for the emulator. On Azure it is used only with
  `account_name` + `account_key`; with `connection_string` the queue
  address comes from the connection string.

In event mode `prefix` and `file_pattern` apply to the keys a notification
names, as in poll mode (#594). `prefix` is matched as text, so `in` also
selects `in-done/a.csv`; `file_pattern` is matched against the base name. A
key outside them is acknowledged and skipped: nothing is published, moved or
deleted for it and the message is not redelivered. The first skipped key of
each run of the connection is logged at Info level (`event key outside
prefix or file_pattern; skipped`, with the key, prefix and pattern), later
ones at Debug. Folder placeholders (keys ending in `/`, which the S3
console's "Create folder" writes) are skipped as in poll mode. Keys are
matched after decoding, so an S3 key `in+folder/a.csv` is matched as
`in folder/a.csv`. The editor shows File pattern in both modes. You can
still scope the bucket notification itself to cut the traffic, but you no
longer have to for correctness.

Only object-created events are ingested, on every provider: `BlobCreated` on
Azure, `OBJECT_FINALIZE` on GCS, and `ObjectCreated:*` on S3 (`Put`, `Post`,
`Copy` and `CompleteMultipartUpload`). MinIO's metadata events under
`ObjectCreated` (`PutTagging`, `DeleteTagging`, `PutRetention`,
`PutLegalHold`) are not creates. Other S3 records (removals, lifecycle,
restore, tagging) are acknowledged and skipped too. Before #594 the S3
consumer ingested every record in a notification, and an event-mode
connection ignored `prefix` and `file_pattern`; a connection that relied on
that now skips what its `prefix` or `file_pattern` does not select. That
includes a `file_pattern` saved while the connection was in poll mode,
which the editor used to hide in event mode: check it after the upgrade.

A notification can name several objects. The message is acknowledged once
every object in it is published or no longer in the bucket. If one object
fails, the message comes back from the queue, and the objects that were
already published (and deleted or moved by `after_action`) are not there any
more. Such an object is treated as already handled: the consumer logs
`event key no longer in the bucket; treated as already handled` at Info with
the key, publishes nothing and does not move or delete anything for it. Only
a "not found" answer counts. A denied or failed read still leaves the message
for redelivery. The same applies to an object someone else removed before the
consumer reached it: it is dropped with that Info line, since fetching it
again can't succeed. Before #609 such a message was redelivered until the
queue's retention dropped it.

On GCS this has a catch. The GCS client reports a 404 for a missing bucket as
a missing object too, so a mistyped or deleted `bucket` is not told apart from
a missing key. In event mode every message then gets acknowledged and its keys
are dropped, each with the Info line above, instead of failing at Error level
and coming back. If a GCS event-mode connection ingests nothing and logs only
`event key no longer in the bucket`, check the `bucket` name first. S3 and
Azure report a missing bucket or container as an error, so there the message
stays in the queue.

```json
{
  "type": "cloud_storage",
  "cloud_storage": {
    "provider": "s3",
    "bucket": "my-bucket",
    "prefix": "incoming/",
    "region": "us-east-1",
    "access_key_id": "AKIA...",
    "secret_access_key_secret_id": "sec_s3key_01",
    "mode": "event",
    "event_queue_url": "https://sqs.us-east-1.amazonaws.com/123456789012/vrsky-incoming",
    "after_action": "move",
    "move_prefix": "processed/"
  }
}
```

### Objects replaced while they are published

With `after_action` `delete` or `move`, in both modes, the consumer reads
the object's size, last-modified time and version (ETag on S3 and Azure,
generation on GCS) before it fetches it, and again right before the delete
or move (#707). If they changed, someone uploaded a new version under the
same key while the old one was being published. On GCS only the size and
the generation count: a metadata-only change (labels, content type) moves
the last-modified time but not the generation, so it is not a new version
(#718). The consumer leaves the new
version where it is and logs a warning. In poll mode it says `object
replaced since published; left for the next poll`: the object is not
counted as published, so the next poll publishes the new version, even one
with the same size and last-modified second. In event mode it says `left
for its own notification`, and that bucket notification brings it in. An object gone by then counts as done, and a
failed read counts as a failed after-action, retried as below.

So each object with `delete` or `move` takes two metadata reads (a HEAD on
S3) besides the fetch. The delete itself, and for a `move` the copy, then
names the version that was read, so the store refuses it if the object was
written again in between (#718): `If-Match` on the ETag on S3 and Azure
(for Azure on the copy's download), `ifGenerationMatch` and
`ifSourceGenerationMatch` on GCS. A refused delete or copy is handled like
the check above: the new version is left and logged as replaced. If a
`move`'s copy worked and only its delete is refused, the destination holds
the version that was published.

Not every S3-compatible store honours the condition. MinIO (checked against
the release in the dev stack) accepts `If-Match` on a delete and deletes
anyway, and a store that answers `501 NotImplemented` gets a plain delete or
copy. There, as before #718, a new version uploaded in the instant between
the second read and the delete can still be removed unpublished. MinIO does
honour the condition on the copy of a `move`. A store that answers `400` to
`If-Match` on a delete gets no fallback: every `delete` or `move` there fails
and backs off as a failed after-action. Nothing is lost, but the objects stay
in the bucket ([#791](https://github.com/ValueRetail/vrsky/issues/791)).

### What gets published, and when again (poll mode)

In poll mode the consumer remembers which objects it published, with the
size, last-modified time and version each had, in the connection's checkpoint (one
per tenant, connection and node). It survives restarts, deploys and the
nightly park, so with `after_action: "none"` an object left in the bucket is
published once, not again at every start (#538).

- **First start.** Every object already under the prefix is published. A
  start after the provider, endpoint, account, bucket or prefix was edited
  counts as a first start too.
- **Replaced object.** An object overwritten under the same key (its size,
  last-modified time or version changed; on GCS its size or generation) is
  published again, once. Objects published before #718 were saved without
  a version; they still count as published while their size and
  last-modified time stay the same, so the upgrade publishes nothing again.
- **Deleted, then added again.** An object that a poll finds gone from the
  listing is forgotten; if it comes back it is published again.
- **Failed after-action.** If `delete` or `move` fails, the object is still
  counted as published and is not published again. The consumer tries the
  `delete` or `move` again at later polls: one minute after the failure,
  then 2, 4, 8 minutes and so on, up to one hour between tries (#640).
  - Each try that fails logs one warning (`after-action failed`, with
    `failures` and `retry_in`); a try that works logs `after-action done on
    retry`.
  - An object someone else removes in the meantime is dropped from the
    retries.
  - After a restart the consumer tries every such object once at its first
    poll. A poll makes at most 20 tries, before it publishes anything, so a
    bucket full of leftovers is cleared over a few polls.
  - The object must still match `file_pattern`; one the pattern no longer
    selects is left alone.
  - Only an object that looks as it did when it was published is retried
    (same size, last-modified time and version). A replaced one is
    published again first, even one with the same size in the same second:
    its version differs (#718). Each retry reads the object's metadata once
    more and makes the delete or copy conditional, as on the first try. An
    object replaced after the poll listed the bucket logs `object replaced
    since published; left for the next poll` and is published again, by
    that poll or the next.
  - A `move` whose copy worked and whose delete failed copies over the same
    destination again before it deletes.
  - Event mode has no listing, so it keeps the failed keys in a small
    queue in memory (#672). The first failure logs `after-action failed;
    will retry in memory`; the consumer then tries the `delete` or `move`
    again after 1, 2, 4, 8, 16, 32 and 60 minutes and once more an hour
    later, which is eight retries in about three hours. It does not fetch
    or publish the object again. A retry that works logs `after-action done
    on retry`; an object that is gone counts as done. After the eighth
    failed retry, or when the queue is full (1000 keys per connection), the
    consumer logs an error with the bucket and key and gives up: the object
    stays in the bucket. The queue is lost when the connection stops or the
    pod restarts, and the object then stays too, so look for leftovers after
    a restart. Each retry first makes the same check as the first try
    (see [Objects replaced while they are published](#objects-replaced-while-they-are-published)):
    a replaced object is left for its own notification with `object replaced
    since published; left for its own notification`.
  - On S3, give the credentials `s3:ListBucket`. Without it a missing object
    reads as access denied, and its retry ends in a false error.
- **Checkpoint unreadable.** If the database can't be read at start, the
  consumer publishes nothing and logs `Could not read which objects were
  already published`. It tries again at every poll and carries on as normal
  once the read works. A one-shot connection (`poll_interval_seconds: 0`)
  ends with status `error` instead.
- **Two pollers at once.** During a deploy the old and the new pod can both
  poll the connection. Each notices the other's save and merges it before
  writing. If both save at the same instant, one of them can briefly keep
  saving where the other no longer reads. It checks again after at most 8
  saves or 5 minutes, whichever comes first, and writes the full list then. A
  restart before that can publish the objects from those saves once more
  (#723).
- **Checkpoint damaged.** If the saved list is there but can't be decoded (a
  hand edit, or another version's format), it counts as no saved list: the
  consumer logs one warning, `The saved list of published objects can't be
  decoded`, publishes every object under the prefix as on a first start, and
  replaces the row at its next save. Objects published before may go out
  once more; none is skipped. If only the small row of recent changes is
  damaged, the rest of the list is kept and only the objects published since
  the last full save go out again (#617).
- **Crash.** The list is saved every 32 objects and at the end of each poll,
  so a crash in the middle of a long poll publishes at most the objects since
  the last save again.

An object replaced with the same size within the same second (S3 keeps
last-modified times in whole seconds) is told apart by its version and
published again (#718). The exception is an object saved before #718, which
has no version in the list: it is compared by size and last-modified time
alone until it is published again. On S3 the version of most uploads is the
MD5 of the content, so the same bytes uploaded again in the same second
count as unchanged. Event mode doesn't use this list: there the queue's acknowledgement
decides what was handled.

During a deploy the old cloud-storage consumer stops before the new one
starts (#620), so only one ever lists a bucket and two can't both publish
the same object before `delete` or `move` removes it. For those few seconds
nothing is listing: objects that land then are published a little later, by
the new consumer's first polls. If the new one can't read its saved list at
start it publishes nothing until it can, so no object is skipped. In event
mode the queue keeps the messages meanwhile.

After the release that added this, each running poll-mode connection's first
start has no saved list yet, so it publishes what is under its prefix once
more, as every restart did before.

## As a destination (producer)

A producer node writes each incoming message as an object under `prefix` in
`bucket`. Server-side encryption can be set per node (#80) via the `sse`
block: `none`, `sse-s3` (S3-managed keys), or `sse-kms` (supply
`kms_key_id`).

Config bullets:

- `provider`, `bucket`, `prefix`, `region`, `endpoint` — as above.
- Credentials — per-provider.
- `sse.mode` — S3 only: `none` (default, the bucket's own setting),
  `sse-s3`, or `sse-kms`. Azure and GCS don't read it.
- `sse.kms_key_id` — on S3, the KMS key ID or ARN for `sse-kms`; without
  it, `sse-kms` uses the AWS-managed key. On Azure (an encryption scope
  name) and GCS (a Cloud KMS key name) it is applied whenever it is set,
  whatever `sse.mode` says, so clear it to go back to the bucket's
  default.
- `key_template` — Go template for the object key, rendered against the
  record when it is a JSON object plus `{{.timestamp}}` and `{{.uuid}}`
  (default `{{.uuid}}`). **Pictures and other media** (images, audio,
  video, PDF) that carry a `filename` ignore the template and are written
  as `<prefix>/<filename>` — the same rule as the file and remote-agent
  destinations, so `1896-S.jpg` stays `1896-S.jpg` next to the records.

```json
{
  "type": "cloud_storage",
  "cloud_storage": {
    "provider": "azure",
    "bucket": "my-container",
    "prefix": "outgoing/",
    "account_name": "mystorageacct",
    "account_key_secret_id": "sec_azkey_01",
    "sse": { "mode": "none" }
  }
}
```

## Notes

- **Secrets.** Credentials typed in the UI (`secret_access_key`,
  `connection_string`, `account_key`, `credentials_json`) are minted into
  encrypted tenant secrets at deploy and replaced with `<field>_secret_id`
  references — they never appear in plaintext in the stored connection.
  Non-secret fields like `access_key_id` and `account_name` are stored as-is.
  A `{secret:<id>}` placeholder typed into any setting, the connection
  string included, is refused: store the whole connection string as a
  secret instead
  ([SECURITY.md](../SECURITY.md#where-a-secret-may-be-referenced), #853).
- **Test connection.** The cloud-storage worker exposes a `/test-connection`
  endpoint; use the **Test connection** button in the editor to verify bucket
  access before deploying.
- **Failed uploads.** A destination without a `bucket` logs an error and fails
  each message, which goes to the DLQ on its first attempt with the error
  `cloud-storage node has no bucket` (#825). Set the bucket, deploy the connection
  again (that clears the worker's cached config) and retry the messages from
  the DLQ (#734). A failure to open the
  provider or to write the object (for example credentials refused or the
  network down) is retried and then dead-lettered. A `key_template` that
  cannot be rendered does not drop anything: the object is written under a
  generated key and a warning is logged.
  Duplicates: when one node of a fan-out has a config error, the other nodes of that producer get the message again on a DLQ replay, and on each of the 5 attempts if another node failed in a way that is retried, because this producer keeps no record of which node took it. Fix the node quickly or expect duplicates (skip set for these four: #758).
  See the
  [operator troubleshooting guide](../operator/troubleshooting.md#which-failed-messages-reach-the-dlq).
- **Azure errors.** An error from Azure names the request without its query,
  the status, the error code and the request id, for example `GET
  https://<account>.blob.core.windows.net/<container>/<key>`, `403 Forbidden`,
  `AuthenticationFailed`. The query is left out because it holds the SAS token,
  and Azure's longer explanation because it describes the signed request (#872).
  `AuthenticationFailed` with a SAS connection string usually means that the
  token has expired or is not valid yet, or that the storage account's key was
  rotated. `AuthorizationPermissionMismatch` means that the token lacks a
  permission: a source needs read and list, plus delete for `after_action`
  `delete` and delete, create and write for `move`; a destination needs create
  and write.
  `blob endpoint is not a valid service URL` means that the account name or the
  connection string's `BlobEndpoint` is wrong, often a SAS token pasted into the
  endpoint instead of `SharedAccessSignature` (`queue endpoint` in event mode
  is the same for the queue). A source then stops with status `error`; correct
  the secret and start it again. `text left out` means that what answered is not
  Azure storage, or a proxy changed the answer. A `302` or other `3xx` with
  `ERROR CODE UNAVAILABLE` means the same: Azure storage doesn't redirect, and
  the connector doesn't follow redirects.
- **Replacing a SAS token.** Making a new token does not cancel the old one. If
  a token may have been seen by someone else, rotate the storage account key
  that signed it, or remove its stored access policy
  ([SECURITY.md](../SECURITY.md)).
- **Google errors.** An error from Google names the status and the reason
  (`403: Forbidden, forbidden`), not Google's longer message (#872). `forbidden`
  means that the service account lacks a permission on the bucket.
- Object-format handling and any provider-specific options not listed here are
  configured via the in-app pipeline editor (Property panel).
