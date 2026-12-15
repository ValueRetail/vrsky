# #967: fan-in into a node silently drops all but the first branch

Found in the #966 review. Also closes backlog 272 (nine destinations with
their own copy of the route rule).

## The bug

Every node of a pipeline publishes on the same subject, and every worker
reads all of it. A node decides which copies are its own from the envelope's
`_last_processed_by` (#435): a converter or filter stamps its own node id,
a source leaves it empty. The rule looks only at the node's *first*
incoming edge, in the order of the `edges` array. The server and the builder
accept any number of incoming edges, so:

- `conv1 → p1` and `conv2 → p1`: p1 writes conv1's copies and acks conv2's.
- `c1 → p1` and `conv → p1`: whichever edge is first wins.

No error, no DLQ copy. The same first-edge code sits in 13 places:

| where | component |
|---|---|
| `pkg/noderoute` (`To`) | Sitoo, Business Central, Visma, Front Systems, Brightpearl, SAP S/4HANA |
| `cmd/http-producer/main.go`, `cmd/db-producer/main.go`, `cmd/file-producer/main.go` | HTTP, database, file |
| `cmd/{kafka,rabbitmq,sftp,cloud-storage,salesforce}-producer/service.go` | Kafka, RabbitMQ, SFTP, cloud storage, Salesforce |
| `cmd/bifrost-catalogue-producer/service.go` | Bifrost catalogue and Retailhero catalogue report |
| `cmd/remote-agent/service.go` | remote agent destination (not in the issue's list, same code) |
| `cmd/data-converter/main.go`, `cmd/data-filter/main.go` | converters and filters: affected too |

So converters and filters have the bug as well: `c → fA → conv` plus
`c → fB → conv` converts only what came through fA.

## Semantics chosen

In one line: every node takes a copy from any of its incoming edges, and
the six vendor destinations are refused (at start, in the builder, and by
the worker) when they are fed through more than one branch.

Two rules, by kind of node.

**Converters, filters and the generic destinations** (HTTP, database, file,
Kafka, RabbitMQ, SFTP, cloud storage, Salesforce, Bifrost catalogue,
Retailhero report, remote agent) take a copy from **any** of their incoming
edges. An edge from a source stands for "a copy no node has processed yet"
(`_last_processed_by` empty); an edge from any other node for that node's
copies. A node with no incoming edge still takes everything.

Why: an edge on the canvas reads as "this node's output goes there", and a
node with two arrows into it reads as a merge. That is what Node-RED and
most flow tools do. `c1 → p1` plus `c1 → conv → p1` sends p1 the raw and the
converted copy; that is what the user drew, and for an HTTP endpoint, a
Kafka topic, a file folder or a table it is visible and harmless to repeat.
Refusing fan-in for these would break pipelines that work today when the
first edge happens to be the branch the user cares about, and refuse
legitimate merges (two filters with different rules into one webhook).

**The six vendor destinations** (Sitoo, Front Systems, Visma, Brightpearl,
Business Central, SAP S/4HANA, the `pkg/onenode` kinds) must be fed through
**one branch**. A vendor node is refused when it, or any node upstream of
it, takes copies from more than one place:

- at start, by `ValidateNodeConfigs` (400 `NodeConfigError` with the reason),
- in the builder on Deploy,
- on delivery, for a pipeline already running: the copies the node would
  take go to the DLQ on the first attempt with the reason, nothing is
  written, the rest are acked (the #945 pattern).

Why: these APIs create orders, journal lines and stock moves and mostly
can't tell a repeat from a new record (#945). Merging two branches into one
means the same source record is written once per branch; the
source-straight-in-plus-converter shape writes the raw page next to the
converted one, which is the double write #965 just removed. The upstream
part matters because converters and filters now merge: `c → fA → conv`,
`c → fB → conv → visma` would write a record that passes both filters
twice, though visma itself has one edge.

"More than one place" counts distinct values a node accepts, not edges:
two sources straight into one node both mean "empty `_last_processed_by`",
so that is one place. A pipeline with two sources feeding one Visma node
works today and keeps working. (With two sources, every node fed by a source
takes both sources' copies; that is older than this issue, see backlog.)

> Correction, 2026-12-15 (#973): "works today" was wrong for production. The
> orchestrator's graph check never let a pipeline with two sources start, so
> only docker-compose ran one. Since #973 a second source is refused at start
> and in the builder. The rule here still counts two sources as one place,
> which matters only for a pipeline that was already running.

### Considered and not chosen

- (a) for everything: re-opens the vendor double write.
- (b) for everything: refuses merges that are legitimate and visible for
  the generic destinations, and pipelines that run today.

## Acceptance criteria

1. One rule in `pkg/noderoute`: `Graph` (parsed nodes and edges), `Route`
   with `Accepts` true for a copy from any incoming edge, and `Merges`
   listing the nodes at or upstream of a node that take from more than one
   place. Every destination, the converter and the filter use it; no
   inline copy remains.
2. Single-edge pipelines behave as before: the existing noderoute table
   tests and every component's existing tests pass, assertions unchanged.
3. Fan-in into a generic destination, a converter or a filter: every
   branch's copy is taken. Harness test for the HTTP producer (two
   converters into one node, and source plus converter into one node);
   unit tests for the converter and filter matching.
4. Fan-in into a vendor destination (directly or upstream): the copies the
   node would take are dead-lettered on the first attempt, nothing is
   written, the others are acked. Harness test for Visma.
5. Start refused with the reason (`ValidateNodeConfigs`), builder flags it
   on Deploy (`validatePipelineConnections`), with tests on both. Two
   sources straight into one vendor node stay allowed.
6. Docs: building-a-pipeline (fan-in), filters-converters, and the six
   vendor pages. Backlog 272 struck.

## Packages and directories touched

- `src/pkg/noderoute`, `src/pkg/onenode`
- `src/pkg/managementapi/nodeconfig.go` (+ test)
- the six vendor producers: one call in `getConfig`, the refusal check in
  `Deliver` and `ServesConnection`
- `src/cmd/{http,db,file,kafka,rabbitmq,sftp,cloud-storage,salesforce,bifrost-catalogue}-producer`
- `src/cmd/remote-agent`, `src/cmd/data-converter`, `src/cmd/data-filter`
- `ui/src/utils/validation.ts` (+ test)
- `docs/guide/building-a-pipeline.md`, `docs/connectors/filters-converters.md`,
  `docs/connectors/{sitoo,front-systems,visma,brightpearl,business-central,sap-s4hana}.md`
- `plans/backlog.md`

No SDK interface or pipeline component contract changes. The envelope and
the `_last_processed_by` stamp stay as they are.

## Risks

- A running pipeline with fan-in into a generic destination, converter or
  filter starts receiving the branches it silently lost. That is the fix,
  but it is a behaviour change for those pipelines; called out in the PR.
- A running pipeline with fan-in into a vendor destination stops writing
  and dead-letters instead. Before #966 it double-wrote; since #966 it lost
  branches. Called out in the PR and the vendor docs.
- Test struct literals in five packages set `PredecessorID` /
  `PredIsConsumer` by hand. Those fields go (a single `Route` replaces them),
  so the literals change mechanically; no assertion changes. The remote
  agent's parse test read the two fields directly and now reads the route.

## How it is verified

- `pkg/noderoute` table tests: every fan-in shape, plus the existing ones.
- Per generic destination (Kafka, RabbitMQ, SFTP, cloud storage, Salesforce,
  database, file): the loader builds the route from every incoming edge.
  Backlog 272 asked for a route test per producer before moving it; these
  had none.
- Harness: HTTP producer with two converters into one node and with source
  plus converter into one node; Visma with fan-in directly and upstream.
- Converter and filter: entry matching with two predecessors.
- Management API start check and the builder: vitest + Go table tests.
- Mutation: revert `Route.Accepts` to first-edge-only and the `Merges`
  check to nothing; the new tests fail.
- `gofmt`, build, vet, golangci-lint, `go test -race`, lint-tenant,
  lint-connector; UI tsc, lint, build, vitest with coverage.

## Decisions made without asking

- Different rules for vendor and generic destinations, as above.
- The vendor rule looks upstream too, since converters and filters now
  merge.
- Count distinct accepted values, not edges, so two sources into one
  vendor node stay allowed.
- The remote agent destination moves too; it had the same first-edge code.
  The agent's allowed operations, folders and permission model are
  untouched: only which copies an output takes changes (`eligible` in
  `cmd/remote-agent/output.go`, the route in `parseRemoteNodes`), plus the
  session fingerprint, which now carries the route string.
- The refusal reuses `noderoute.SeveralNodes` (error + routes) so a vendor's
  `Deliver` acks a copy the node would not take, as with two nodes.
- An edge with an empty source is ignored; the validator refuses such an
  edge, and before, as the only edge, it meant "take everything", which an
  ignored edge still does.
