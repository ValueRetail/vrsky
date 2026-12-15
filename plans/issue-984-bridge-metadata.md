# #984: what a tenant bridge passes on

Status: waiting for a decision on question 1. No code has been written.

## Open questions

1. **Which copies does a bridge carry?** `docs/connectors/tenant.md` says the
   connector lets a workspace "consume the output of a pipeline owned by
   another workspace" and that the node "receives the shared output". What
   arrives today is the source's raw copy. With a converter or filter in the
   shared pipeline those are different things, so writing "source copies only"
   into the docs takes back what the page says now.

   - **A, source copies only.** What receivers get today, done on purpose. No
     running bridge gets other data. The docs page has to be corrected, and
     owners told that a converter or filter in the shared pipeline doesn't
     change what they share.
   - **B, the pipeline's output.** The copies that the shared pipeline's
     destinations take. Matches the docs. Bridges on a pipeline with a
     converter or filter start getting other data than today, so receivers
     may have to change their mappings. `noderoute.Graph` already works out
     which copies a destination takes. Still open with B: pipelines with
     several branches, and the sample in the builder, which shows the raw copy.

2. **File names when the agreement has field rules.** See the metadata table.

What the code and the pages say about question 1:

| where | says |
|---|---|
| `docs/connectors/tenant.md` | "output of a pipeline", "the shared output" |
| `docs/guide/data-sharing.md` | "share a pipeline's data" |
| approve dialog (`ConnectionRequestsPage.tsx`) | "consume data from the connections you select" |
| node editor (`PropertyEditor.tsx`) | "Source Pipeline", nothing about which copies |
| builder sample (`GetSourceSampleData`) | shows `last_payload`, the raw copy |

## 1. What happens today

A throwaway test ran the real `runBridge` on embedded NATS. The receiving
node ran under `sdk.RunProducer`, with its route from `noderoute.To`.

| shared pipeline | bridge publishes | node fed by the tenant source sends |
|---|---|---|
| source → converter → destination | raw and converted | raw only |
| source → filter → destination | unfiltered and filtered | unfiltered only |
| source publishes an offloaded payload (over 256 KiB) | an envelope with no payload | an empty message |

The subject is the same for every node, so the bridge picks up all of the
shared pipeline's copies. With a converter behind the tenant source the route
is the same (read from the code, not run): the converter takes the raw copy,
stamps its own id over `_last_processed_by`, and the destination gets that one.
The other copies are acked by everyone.

The offloaded case is separate from the metadata: `handleSourceMessage` never
reads `PayloadRef`. It has to be fixed with this issue or right after it,
since the receiver gets an empty message instead of the record.

## 2. Copies to carry

Waits for question 1. In either case the bridge acks the copies it doesn't
carry without publishing them, so every published copy has a taker.

## 3. Metadata

The new envelope starts with an empty map and gets only the keys marked kept.

| key | written by | read in the receiving pipeline by | proposal |
|---|---|---|---|
| `_last_processed_by` | converter, filter | every route check | drop: names a node of the other pipeline |
| `_source_envelope_id` | converter, filter | nobody | drop |
| `_output_format`, `_split_index`, `_split_count` | converter | nobody | drop |
| `_converted` | converter | file and remote agent destinations (file extension) | A: drop, a source copy never has it. B: keep |
| `filename` | file, SFTP, cloud storage, database, Salesforce, remote agent, BC pictures | file, cloud storage and remote agent destinations | keep without field rules, drop with them: a BC picture is named after the item number |
| `kafka_key` | Kafka | Kafka destination (message key) | drop: usually a business id. The receiver's Kafka records lose their key |
| `operation`, `table` | `pkg/io` Postgres input | `pkg/io` Postgres output | drop: names the other workspace's table |
| `schema`, `timestamp`, `transaction_id`, `lsn` | `pkg/io` Postgres input | nobody | drop |
| `record_count` | BC, Salesforce, Visma, Sitoo, SAP | converter, when it splits; no effect | drop |
| `columns`, `row_count` | database | nobody | drop: lists denied columns by name |
| `entity`, `record_id`, `picture_id`, `number`, `display_name`, `width`, `height`, `marker` | BC | nobody | drop: record fields |
| `resource`, `service`, `entity_set`, `mode`, `event_type`, `dereferenced` | Visma, Sitoo, Brightpearl, Front Systems, SAP | nobody | drop |
| `object_key`, `bucket` | cloud storage | nobody | drop: the other workspace's storage |
| `nats_subject`, `nats_stream`, `nats_stream_seq`, `nats_msg_id` | NATS | nobody | drop |
| `agent_id`, `directory` | remote agent | nobody | drop |
| `idempotency_key` | webhook | nobody | drop |
| `consumer_id`, `endpoint`, `pagination_type` | `pkg/io` API input | nobody | drop |
| `sequence` | example connector | nobody | drop |

## 4. Cache and replay

`replayOrTrigger` sends the cached envelope through `handleSourceMessage`, so
it gets the same copy check and the same metadata rules. `last_payload` is
written only by the SDK's consumer publish path, so it holds a raw copy. With B
the replay can't use it for a pipeline with a converter or filter.

A replay runs on every start of the bridge, so the last record arrives again
after each restart (seen in the test).

## 5. Delivery

Confirmed: a publish that is stored but whose answer is lost makes the next
attempt store a second copy, because each attempt gets a new uuid. Small fix,
to be done here: derive the id from the source envelope's id and the receiving
connection (`uuid.NewSHA1`, as the converter does for split parts), and a fresh
uuid when the source envelope has none. JetStream then drops the second copy
inside its 5-minute window. It doesn't help a replay after that window.

## Affected files

`src/cmd/tenant-consumer/bridge.go` and new tests beside it,
`docs/connectors/tenant.md`, this plan. No stream or consumer configuration.

## Verification

Tests on embedded NATS through the real bridge and a receiving route: each row
in section 1, once per record, a dropped key absent and a kept key present on
the receiving side, replay under the same rules, a lost publish answer giving
one copy. Mutations: metadata passed on whole, and the copy check removed.
