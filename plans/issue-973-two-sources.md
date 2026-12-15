# #973: two sources in one pipeline

Status: **stopped before building, needs a decision.** The issue asks for
routing that tells two sources apart. The code says a pipeline with two
sources can't be started in production at all, so the first question is
whether VRSky should support the shape. Options at the bottom.

## 1. Can a two-source pipeline exist today?

It can be drawn and saved. In production it can't be started.

| step | answer | where |
|---|---|---|
| builder, Deploy | allowed | `ui/src/utils/validation.ts` ("at least 1 input"; test `allows multiple consumers`) |
| save (create, update) | allowed | `ValidateDAG`, `TestValidateDAG_AllowMultipleConsumers` |
| start, node checks | allowed | `ValidateNodeConfigs` never counts sources |
| start, orchestrator | **refused, 500** | `computeTopologicalOrder`, `src/pkg/orchestrator/graph.go` |

`BuildExecutionGraph` keeps one consumer id (the last in the nodes array),
walks the graph from it, and then fails if any node was not reached. The other
source never is. Run through `StartConnection` with the real validator and
orchestrator and a fake Kubernetes client:

| pipeline | save | start with `ORCHESTRATOR_MODE=k8s` | start without it |
|---|---|---|---|
| one source, two destinations | ok | 200 | 200 |
| `a → p1`, `b → p2` | ok | 500 | 200 |
| `a → p`, `b → p` | ok | 500 | 200 |
| `a → conv`, `b → conv`, `conv → p` | ok | 500 | 200 |
| `b → a → p`, b last in the array | ok | 200 | 200 |

The user gets `failed to deploy pipeline: TOPOLOGICAL_SORT_FAILED: node a is
not reachable from consumer (details: map[nodeID:a])`, after the builder said
the pipeline was valid. The last row needs an arrow into an input, which the
builder has no handle for; only the API can save it.

Production sets `ORCHESTRATOR_MODE=k8s`
(`infrastructure/kubernetes/management-api/deployment.yaml`). docker-compose
does not, so there the pipeline starts and the bug in the issue is real. The
check has been in `graph.go` since March 2026 and the mode has been on since
2026-07-20. I read the manifest, not the cluster: if the API had no
Kubernetes client it would log a warning and skip the check.

Ways past the check, all narrow:

- The tenant bridge publishes a start command for a shared source pipeline
  that has no cached payload (`triggerSourcePipeline`,
  `src/cmd/tenant-consumer/bridge.go`). That skips `StartConnection`.
- A `direct` source needs no start: the workers take whatever arrives on the
  subject, whatever the connection's status.
- A row that was already `running` before 2026-07-20 is restored by the
  workers on every boot. A running connection can't be edited, and the billing
  resume goes through the orchestrator, so neither adds new ones.

Where such a pipeline does run, it only partly works:

- Each source service takes the **first** node of its own kind and ignores the
  rest (`getConfig` and its variants, all 17 SDK source services). Two SFTP
  sources in one pipeline means one is never read, without a word. The remote
  agent is the exception and serves every input.
- Two sources of different kinds both run, in two processes that write the
  same `status` and `last_error`. One can write `running` over the other's
  `error`.

### Correction to #967

`plans/issue-967-fan-in.md` says a pipeline with two sources feeding one Visma
node "works today and keeps working", and building-a-pipeline.md and the six
vendor pages say two inputs straight into a vendor node are fine. The routing
rule allows it, but in production the pipeline can't start.

### Find connections with more than one source (read-only)

```sql
SELECT c.id, c.tenant_id, c.name, c.status,
       count(*) AS sources,
       string_agg(n.node->>'id' || ' (' || coalesce(n.node->'config'->>'type', '?') || ')', ', ') AS source_nodes
FROM connections c
CROSS JOIN LATERAL jsonb_array_elements(
       CASE WHEN jsonb_typeof(c.nodes) = 'array' THEN c.nodes ELSE '[]'::jsonb END) AS n(node)
WHERE n.node->>'type' = 'consumer'
GROUP BY c.id, c.tenant_id, c.name, c.status
HAVING count(*) > 1
ORDER BY c.status, c.name;
```

Run on a throwaway Postgres 18 with nodes that were JSON null, SQL null, an
object, a number, an empty array and an array holding a null: no error, and
only the two-source rows came back. Not run against production.

## 2. Where would a source stamp?

Every SDK source publishes through one closure, `publish` in `RunConsumer`
(`src/pkg/sdk/lifecycle.go`); `publishStream` and the webhook handlers in the
Sitoo, Brightpearl and Front Systems sources end there too. The closure can't
stamp by itself: it sees the connection id, not which node the copy came from.
The connector has to say, and 12 of 17 don't keep their node id today (webhook,
API, database, Kafka, RabbitMQ, Salesforce, NATS, tenant, Visma, Front
Systems, Brightpearl, SAP). Business Central, cloud storage, file, SFTP and
Sitoo do, and so does the remote agent per input.

Publishing without that path:

- `direct` sources: another system (Bifrost's Basket) writes the envelope. We
  can't stamp it.
- The test message and the test generator (`PublishTestMessage`,
  `src/pkg/managementapi/nats_publisher.go`): no source node at all.
- DLQ retry sends the stored bytes again, so a stamp would survive it.
- `pkg/io` (the old postgres-consumer) and `cmd/spill-e2e`: no source kind in
  the builder maps to them.

The tenant bridge copies the other workspace's metadata as it is, so there the
stamp has to overwrite, not fill in when empty. (It has a live bug of the same
sort, backlog 305.)

## 3. `_source_node`, not `_last_processed_by`

A new key. Filling `_last_processed_by` would lose messages: every worker
built before the change takes a source's copy only when that field is empty,
and acks the rest. Its readers are `noderoute.Route.Accepts` (all
destinations, converter, filter), the remote agent's `outputHandler`, and
`cmd/spill-e2e`; `docs/connectors/direct.md` promises "absent or empty" to
outside publishers, and the six vendor pages tell operators to read it when
retrying from the DLQ. The UI, usage counting and templates don't read it.
Nothing reads `_source_node` or uses that name today.

The rule would be: when `_last_processed_by` is empty, a node fed by source S
takes the copy if the stamp is S, is missing, or names a node that is not a
source in this pipeline. The last case covers messages in flight while a node
is replaced on the canvas. Converters and filters copy metadata, so the stamp
would follow the message, and is ignored once `_last_processed_by` is set.

## 4. Rolling deploy

Safe with a separate key. An old destination ignores it and behaves as today.
A new destination takes unstamped copies from an old source as today. No
envelope id, subject, stream or consumer changes, so nothing is dropped or
sent twice. Until both sides are new, a two-source pipeline keeps mixing.

## 5. Two sources straight into a vendor node

If two sources become supported: keep allowing it. The vendor rule stops one
record being written once per branch, and two sources carry different records.
`Merges` should go on counting them as one place, though the route would hold
two values. If two sources are refused, the question goes away.

## The choice

**A. Refuse two sources, clearly (recommended).** `ValidateNodeConfigs`
answers 400 `NodeConfigError`: "the pipeline has 2 sources (a, b); it can have
one. Give each source a pipeline of its own". The builder says the same on
Deploy. Saving stays allowed, as with the vendor rules. The docs say one
source per pipeline.

- Production loses nothing: these pipelines already fail there, with a worse
  message. Compose stops starting them, which is where the mixing happens.
- Touches `src/pkg/managementapi` (a new file plus one line in
  `nodeconfig.go`, which #978 also edits), `ui/src/utils/validation.ts`, and
  the docs. No routing, SDK or worker change.
- The vitest case `allows multiple consumers` states the opposite and has to
  change. `TestValidateDAG_AllowMultipleConsumers` stays, since save does.
- Does not stop a `direct` source beside another one, nor a pipeline that is
  already running. Run the query first.

**B. Support two sources.** Section 3's stamp and rule, plus what it needs to
be true in production: an execution order that starts from every source,
a node id in 12 more connectors, either serving several nodes of one kind or
refusing them, and one status for two services. This ships a feature
production has never had. Roughly 20 packages, with `pkg/sdk`,
`pkg/noderoute` and `pkg/orchestrator` among them.

**C. The stamp alone, as the issue reads.** Fixes compose only. In production
nothing changes, because the pipeline still doesn't start. Not recommended.

B can still follow A if someone asks for it; A is the refusal to lift.
