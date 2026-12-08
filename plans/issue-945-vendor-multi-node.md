# #945: the vendor destinations take one node per connection, and say so

Backlog item 268, found in #827. Follows #943.

## The bug

Sitoo, Front Systems, Visma, Brightpearl, Business Central and SAP S/4HANA
each read the connection's nodes and return at the first producer node of
their kind (`getConfig` / `getSitooConfig`). A second node of the same kind is
never sent anything, with no error, no DLQ copy and no log above Debug. The
HTTP, Kafka, RabbitMQ, SFTP, cloud-storage, database and Salesforce
destinations fan out to every node.

## The choice: refuse a second node, don't fan out

The issue leaves two options open: fan out with joined errors and a skip set,
or refuse a second node of the same kind. This change refuses.

Why:

- These APIs create orders, products, stock moves and journal entries, and
  most are not idempotent. Fanning out means a message can fail on node B
  after node A took it, and then the redelivery must not write to A again.
- The skip set the HTTP destination has (`src/cmd/http-producer/sent.go`,
  #730) lives in memory. Its own comment says so: a redelivery handled by
  another process (a restart, the new pod of a rolling deploy) sends to every
  node again. Every merge to main is a rolling deploy here. The SFTP,
  RabbitMQ and cloud-storage producers have no skip set at all and resend to
  every node on each retry. So option (a) could double-write an order in
  normal operation, and the brief says a duplicate is worse than a refused
  start.
- Refusing cannot double-write: nothing is sent to any node of that kind
  until the pipeline has one.
- Two destinations of the same vendor in one pipeline is a rare shape. Two
  pipelines from the same source do the same job, each with its own DLQ and
  status.

## Where it is refused

1. On start, in the management API. `ValidateNodeConfigs` (runs in
   `StartConnection`, the existing hook for "a start is a promise that it
   works", #212) reports each of the six kinds that appears on more than one
   producer node. The start answers 400 `NodeConfigError` with the reason in
   `details.errors`, and the connection stays stopped. Not on save:
   `ValidateDAG` runs on save too, and a canvas mid-edit must stay saveable.
2. In the builder. `validatePipelineConnections` gets the same rule, so Deploy
   shows the reason in the canvas's validation list before anything is sent.
   (The builder's "saved, not started" toast only shows the API's top-level
   message, not `details.errors`, so without this the user would read
   "pipeline is not fully configured" and nothing else.)
3. In each producer, on delivery. A connection can be running with two such
   nodes already: started before this change and kept running since (the
   API refuses to update a running connection, and a worker restart restores
   it through `pkg/sdk/restore.go`, not through the API's start check). There the producer returns `sdk.DeadLetter` with the reason: the
   message goes to the DLQ on its first attempt, nothing is written to any
   node, and it can be replayed once the pipeline has one node of the kind.
   `ServesConnection` answers true for such a connection, so the dispatch
   loop hands the message to `Deliver` instead of acking it.

`sdk.StartClaim.Refuse` (#935) is a consumer's tool: a claim is taken by the
source's worker when it starts a connection. The destinations never see a
start, and the source can be any of 20 consumers, so the refusal at start
lives in the API's start check rather than in every consumer.

## Shared code

`src/pkg/onenode` (modelled on `pkg/httpthrottle`): the six kinds, the
sentinel `ErrSeveral`, the tenant-facing reason text, and `Several(kind,
nodeIDs)`, which returns nil for zero or one node and an error wrapping
`ErrSeveral` otherwise. It does not import `pkg/sdk`: the management API
imports it, and `pkg/sdk` registers its Prometheus metrics at init, which the
API's `/metrics` should not grow. Each producer wraps the error in
`sdk.DeadLetter` itself (one line), and its own test checks that it does.

No SDK interface changes.

## Acceptance criteria

1. Each of the six producers, given a connection with two producer nodes of
   its kind, sends nothing to either and dead-letters the message on attempt
   1; `X-Vrsky-Last-Error` names the kind and both node ids.
2. With one node of its kind, alone or next to a producer node of another
   kind, each producer delivers as before (one write, no DLQ).
3. `ServesConnection` is true for a connection with two nodes of the kind.
4. `POST /connections/{id}/start` with two producer nodes of one of the six
   kinds answers 400 `NodeConfigError` with the reason in `details.errors`.
   Two HTTP destinations still start. Save is not affected.
5. The builder lists "only one <vendor> output per pipeline" on Deploy for
   two outputs of one of the six kinds, and not for two HTTP outputs.
6. A guard test keeps the API's list and the producers in step: every kind in
   `onenode` names a producer whose source calls `onenode.Several`, and every
   producer that calls it is in the list.
7. The six connector pages say a pipeline takes one destination node of that
   kind, and what happens to one that has two.

## Packages touched

- `src/pkg/onenode` (new)
- `src/cmd/{sitoo,front-systems,visma,brightpearl,business-central,sap-s4hana}-producer`
- `src/pkg/managementapi` (`nodeconfig.go`, tests)
- `ui/src/utils/validation.ts` and its test
- `docs/connectors/{sitoo,front-systems,visma,brightpearl,business-central,sap-s4hana}.md`
- `plans/backlog.md` (item 268 struck)

## Decisions made without asking

- Refuse rather than fan out (above).
- A producer refuses regardless of the message's route: with a converter in
  front, the source's raw copy is dead-lettered as well as the converted one.
  After the fix a replay of the raw copy is acked by the route check as
  before. Only a misconfigured pipeline pays the extra DLQ entry, and it
  keeps `getConfig` free of the envelope.
- The producers count the nodes they would claim (kind plus its settings
  block), the API counts by kind. A node of the kind without its block is
  refused at start anyway by `blockRequired`.
- The API check is on start only, not on save.

## Risks

- A running pipeline that has two nodes of one kind today goes from "writes
  to the first node" to "dead-letters every message" on deploy. That is the
  point (the second node was silently missing its data), and the messages are
  kept for a replay, but it is louder. The connector pages say what to do.

## Verification

From `src/`: `gofmt -l .`, `go build ./...`, `go vet ./...`,
`GOTOOLCHAIN=go1.26.3 golangci-lint run`, `go test -race` on the touched
packages, `make lint-tenant`, `make lint-connector`. In `ui/`: `npx tsc -b`,
`npm run lint`, `npm run build`, `npx vitest run --coverage`. Mutation: drop
the `sdk.DeadLetter` wrap / the `Several` check in a producer and the rule in
`ValidateNodeConfigs`, confirm the tests fail.
