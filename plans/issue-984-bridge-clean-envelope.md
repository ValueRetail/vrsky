# A bridged copy starts clean and carries what the shared pipeline delivers (#984)

A tenant bridge (`src/cmd/tenant-consumer/bridge.go`) reads every copy a shared
pipeline puts on its subject and publishes it into the receiving pipeline. Two
things change:

- It carries only the copies the shared pipeline's own destinations take.
  Decided by Ludvik on 2026-12-15: with a converter or filter in the shared
  pipeline, the receiving workspace gets the converted or filtered records,
  once per record, and not the raw copy as well.
- A bridged envelope starts with clean metadata: no routing or state keys from
  the source pipeline, and only the keys on an allowlist.

Builds on the data-sharing agreement work (`plans/tenant-agreement.md`, #992).

## Acceptance criteria

1. A bridged envelope has no `_last_processed_by` or any other routing or state
   key from the source pipeline, and keeps only metadata keys on an explicit
   allowlist (table below).
2. The bridge carries the copies the shared pipeline's destinations take
   (rule below), and `docs/connectors/tenant.md` says so.
3. Embedded-NATS test: a shared pipeline with a converter, bridged to an HTTP
   destination in another workspace, delivers the converted record once per
   record and never the raw copy; a pipeline without a converter still
   delivers once. Asserted at an `httptest` server. Table-driven unit tests
   for the allowlist. Mutation run on the allowlist, the routing-key reset and
   the copy selection.
4. The PR says what changes for running bridges and gives a read-only query
   that finds the bridges affected.

## Which copies a bridge carries

How a pipeline routes today (`src/pkg/noderoute`): every node of a pipeline
publishes on the same subject. A source leaves `_last_processed_by` empty; a
converter or filter stamps its node id there. A node's route is one accepted
value per incoming edge (`""` for an edge from a source), and a node with no
incoming edge takes everything. Every destination (`type: producer`) delivers
exactly the copies its route takes.

The bridge reads the shared pipeline's `nodes` and `edges` (scoped to the
source workspace) and builds the same routes:

- **The pipeline has destinations.** A copy is carried when at least one
  destination's route takes it. Once, however many destinations take it.
  - Source → destination: the raw copies. Same as before.
  - Source → converter or filter → destination: that node's copies only.
  - Several branches into destinations (source → converter A → destination 1,
    source → converter B → destination 2): A's and B's copies, so one copy per
    branch per record. Two destinations on the same branch count once.
  - Source → destination 1 and source → converter → destination 2: the raw and
    the converted copy, because each is delivered by a destination.
  - A destination with no incoming edge takes everything, so the bridge
    carries everything. Pipelines saved without edges are the case here
    (noderoute's fallback since #435).
- **The pipeline has no destination.** Ambiguous, since there are no
  destinations to copy. Chosen: the copies its end nodes put out. An end node
  is a source, converter or filter with no outgoing edge. A source-only
  pipeline therefore still bridges its raw copies, as it does today, and
  source → converter bridges the converted copies.
- **The pipeline no longer exists, or its nodes can't be read:** nothing is
  carried (its destinations deliver nothing either), with a warning in the log.
- **The database doesn't answer:** the copy waits and is carried once the
  pipeline can be read, like a copy waiting for the agreement.
- The reading is kept for the agreement's recheck interval (10 s), so an edit
  to the shared pipeline counts within 10 s.
- **Replay at start.** `last_payload` is written by the source only, so it is
  always a raw copy. It is replayed only when the bridge would carry it;
  otherwise the pipeline is asked to run, as when there is no cached payload,
  and only when its stored status is `running`.
- The route is the pipeline's graph when the bridge handles a copy, not when
  the copy was published: copies waiting in the durable follow an edit.
- A copy that waited for the pipeline read is checked against the agreement
  again right before it is published, so the wait can't stretch the 10 s
  limit from #992. Replay does the same before it forwards or asks the
  pipeline to run.
- The read follows the bridge's context, and the cache lock is not held
  across it.

A copy the bridge does not carry is acked and logged at debug level.

## Metadata: what crosses

The bridge builds the new envelope's metadata from an allowlist; every other
key is dropped. `_last_processed_by` is not on it, so the receiving pipeline
sees a fresh source copy.

Every key the source side can set (from `Metadata[...] =` and metadata
literals under `src/cmd` and `src/pkg`):

| Key | Set by | Crosses | Why |
|---|---|---|---|
| `filename` | file, sftp, cloud-storage, db, salesforce, business-central (pictures), remote-agent sources | yes, base name only | file, cloud-storage and agent destinations and the converter name their output from it; anything before the last `/` or `\`, a drive (`C:`), control characters and invalid UTF-8 are dropped, and it is cut to 255 bytes on a character boundary |
| `_converted` | data-converter | yes, only `true` | tells a file or agent destination that `filename`'s extension is from before the conversion |
| `record_count` | data-converter, business-central, sap-s4hana, salesforce, sitoo, visma | yes, only a number | describes the payload |
| `_last_processed_by` | data-converter, data-filter, tenant-consumer (refused entries) | no | routing in the source pipeline |
| `_source_envelope_id` | data-converter, data-filter | no | an id from the source pipeline |
| `_output_format`, `_split_index`, `_split_count` | data-converter | no | the source converter's state; nothing reads them, the content type says the format |
| `columns`, `row_count` | db-consumer | no | the source query's columns and count |
| `object_key`, `bucket` | cloud-storage-consumer | no | the source workspace's storage layout |
| `agent_id`, `directory` | remote-agent | no | the source workspace's agent and folder |
| `nats_subject`, `nats_stream`, `nats_stream_seq`, `nats_msg_id` | nats-consumer | no | the source workspace's broker |
| `kafka_key` | kafka-consumer | no | the source broker's message key |
| `idempotency_key` | webhook-consumer | no | the source caller's key |
| `mode`, `event_type`, `dereferenced`, `resource` | sitoo, brightpearl, front-systems, visma sources | no | how the source connector is set up |
| `entity`, `record_id`, `marker`, `picture_id`, `width`, `height`, `number`, `display_name` | business-central-consumer | no | source system ids and record values |
| `service`, `entity_set` | sap-s4hana-consumer | no | the source system's setup |
| `operation`, `schema`, `table`, `timestamp`, `transaction_id`, `lsn` | postgres-consumer (CDC) | no | the source database's layout |
| `consumer_id`, `endpoint`, `pagination_type` | `pkg/io` API input | no | the source connector's setup and URL |
| `sequence` | example-connector | no | example only |
| anything else | | no | not on the list |

Consequence: a receiving Kafka destination no longer gets the source's
`kafka_key`, and a CDC writer (`pkg/io` Postgres output, not offered in the
builder) can't write bridged change records, which need `table`.

The envelope fields outside `metadata` were already rebuilt by the bridge
(new id, the receiving workspace and connection, `source` naming the source
workspace, a fresh step history) and stay as they are. `content_type` is
still copied.

## What changes for running bridges

- A bridge from a pipeline with a converter or filter in front of its
  destination now delivers the converted or filtered records. Before, the
  converted copies were acked unsent and only the raw copy arrived. Receivers
  may have to change their mappings.
- A bridge from a pipeline with a converter but where a destination also takes
  the raw copy: unchanged for the raw copy, and the converted copy now
  arrives too.
- Bridged envelopes lose every metadata key except the three above.
- Production on 2026-12-21 (queried by Ludvik): 1 active agreement and 0
  bridges, so nothing running changes.

Read-only query for operators, tested on Postgres in
`src/cmd/tenant-consumer/affected_bridges_pg_test.go`: see the PR. It lists
only bridges an active agreement lets read the pipeline (the one the node
names, or any between the two workspaces when it names none).

## Packages

- `src/cmd/tenant-consumer`: `copies.go` (new: the route of a shared pipeline
  and the metadata allowlist), `bridge.go` (handle, forward, replay), tests.
- `docs/connectors/tenant.md`.
- `plans/backlog.md`: strike 305.

No change to `pkg/noderoute`: the bridge uses `Parse`, `To`, `After` and
`Takes` as they are.

## Verification

From `src/`: `gofmt -l .`, `go build ./...`, `go vet ./...`,
`GOTOOLCHAIN=go1.26.3 golangci-lint run`,
`go test -race -count=1 ./cmd/tenant-consumer/...`, `go test ./...`,
`make lint-tenant`, `make lint-connector`. The Postgres tests run against a
throwaway local Postgres through `src/pkg/testdb`.
