# #973: two sources in one pipeline

The issue asked for routing that tells two sources apart. The code says a
pipeline with two sources could never be started in production, so the first
question was whether VRSky should support the shape at all.

## Decision (2026-12-15)

**A pipeline has one source.** A second one is refused at start and in the
builder, with a reason that names the sources. Production has never been able
to start such a pipeline, so nothing that works there is taken away, and full
support is about 20 packages of work (option B below) for a shape nobody has
asked for. The issue's stamping criteria are replaced by the ones here.

### Acceptance criteria

1. Starting a pipeline with more than one source node answers 400
   `NodeConfigError` with one reason that names them, with the orchestrator on
   or off, and writes nothing.
2. Saving works as before. A connection that is already running is not
   touched; only its next start is refused.
3. The builder refuses the same on Deploy, before it stops a running
   connection, in the same words.
4. The docs say one source per pipeline, and #967's "two sources are fine" is
   corrected.

### What it does, case by case

- **An unconnected second source counts.** Its service would still publish,
  and the nodes fed by the other source would take the copies. `ValidateDAG`
  refuses to *save* one ("isolated", "orphaned"), as before. At start and in
  the builder there is one reason: the count. The builder leaves the inputs
  out of its "not connected" and "orphaned" lines when there are several, so
  it doesn't say "connect it" and "remove it" at once.
- **`direct` next to another source** is refused at start like any other. It
  needs no start, though: once saved, the workers process what its publisher
  sends. `docs/connectors/direct.md` says so.
- **An arrow into an input** (`b → a → p`) was the one shape the orchestrator
  let through. Only the API can save it. It is now refused.
- **Billing reactivation** calls the orchestrator directly, not this check. In
  production a two-source pipeline stays stopped, as before. Without the
  orchestrator it resumes. #978 adds that gap to the backlog as 285.
- **The tenant bridge's re-run request** doesn't use the start path: #985.
- **Workers starting up** restore what the row says is running, two sources or
  not.
- The server quotes the ids (`'a', 'b'`), one of the formats #982's
  `refusalReasons.ts` already turns into names. I ran that file on this text;
  it needs no change. "Source nodes" and "inputs" differ because the builder
  calls them inputs everywhere.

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

Sections 2 to 5 are what support for two sources would take. None of it was
built.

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

## The options

**A. Refuse two sources, clearly. Chosen.** A new file in
`src/pkg/managementapi` with one call from `nodeconfig.go`,
`ui/src/utils/validation.ts`, and the docs. No routing, SDK or worker change.
It doesn't stop a `direct` source beside another one or a pipeline that is
already running; the query above finds those.

**B. Support two sources. Rejected.** The stamp and rule in sections 2 to 5,
plus what they need to be true in production: an execution order that starts
from every source, a node id in 12 more connectors, either serving several
nodes of one kind or refusing them, and one status for two services. Roughly
20 packages, with `pkg/sdk`, `pkg/noderoute` and `pkg/orchestrator` among
them, for something production has never had. If someone asks for it, sections
2 to 5 are the starting point and A is the refusal to lift.

**C. The stamp alone, as the issue read. Rejected.** It fixes docker-compose
only. In production nothing changes, because the pipeline still doesn't start.

## How it is verified

- `TestStartConnection_OneSource`: eleven shapes through the real start
  handler, each with the real orchestrator and without it.
  `TestStartConnection_RunningWithTwoSourcesIsLeftAlone`.
- vitest: the builder's reasons for nine shapes, a vendor output with two
  inputs, and the builder page sending nothing on Deploy.
- Mutations: the check removed from `ValidateNodeConfigs`, and the rule
  removed from `validation.ts`.
