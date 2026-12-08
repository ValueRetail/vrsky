# #965: Visma, Front Systems, Brightpearl and SAP skip copies meant for another node

Backlog item 271, found in the review of #945. Follows #949.

## The bug

Every node of a pipeline publishes on the same subject
(`messaging.DataSubject`), and every producer durable reads `vrsky.data.>`.
So with a converter or filter in front of a destination, the destination
gets the source's raw copy (no `_last_processed_by`) and then the converted
copy (`_last_processed_by` = the converter). It has to take only the copy
from the node feeding it. Sitoo and Business Central do (#435): `route`,
`routeTo`, `route.accepts`. Visma, Front Systems, Brightpearl and SAP S/4HANA
don't: `Deliver` goes from `getConfig` straight to `write`, and the vendor
gets both copies. A harness test on main counted two writes per message on
each of the four.

#949 made a pipeline with two nodes of one of these kinds go to the DLQ. In
Sitoo and BC that refusal follows the route too (`severalNodes`): with a
converter in front of both nodes, the raw copy is acked and only the
converted copy goes to the DLQ. In the other four both copies go to the DLQ,
and their docs say to retry only the copies with `_last_processed_by`.

## Acceptance criteria

1. Visma, Front Systems, Brightpearl and SAP S/4HANA use the same route
   check as Sitoo and BC. A copy their node wouldn't take is acked and never
   sent.
2. Harness test per producer: source → converter → producer, raw and
   converted copies published, exactly one write, with the converted body.
3. The same with a filter in front.
4. Plain source → producer still delivers once.
5. Two nodes behind a converter: the raw copy is acked, the converted copy is
   dead-lettered once, the target gets no request (as Sitoo and BC since
   #949).
6. The four connector pages drop the "retry only the copies with
   `_last_processed_by`" workaround; their retry advice matches Sitoo and BC.
7. Backlog 271 struck with "Now issue #965."

## The change

New package `src/pkg/noderoute`, laid out like `pkg/onenode`:

- `Route` and `Route.Accepts(env)`: the rule from Sitoo and BC, unchanged.
  The predecessor is a consumer: take copies with no `_last_processed_by`.
  Another node: take its copies only. No incoming edge: take everything.
- `To(nodeID, nodesJSON, edgesJSON)`: the node's route from
  `connections.nodes` and `connections.edges`, what `routeTo` did.
- `SeveralNodes`: the error for a pipeline with two or more nodes of one
  kind, wrapping `onenode`'s error with each node's route.
  `SeveralNodes.Accepts` is true when any node takes the copy.

The four producers read `nodes, edges` (one query, as Sitoo and BC), return
the route from `getConfig`, and in `Deliver`:

- a `SeveralNodes` that no node accepts: ack (return nil), as one node would;
- the node's route does not accept the copy: ack, nothing sent.

Sitoo and BC switch to the package. Their code was the same, line for line,
so this moves it without changing behaviour; their `route_test.go` and the
two-nodes-behind-a-converter test in `onenode_test.go` cover it and stay as
they are.

Packages touched: `pkg/noderoute` (new), `cmd/visma-producer`,
`cmd/front-systems-producer`, `cmd/brightpearl-producer`,
`cmd/sap-s4hana-producer`, `cmd/sitoo-producer`,
`cmd/business-central-producer`. Docs: `docs/connectors/{visma,front-systems,
brightpearl,sap-s4hana}.md`. `plans/backlog.md`.

No SDK interface change.

## Decisions made without asking

- A shared package instead of a fifth and sixth copy of `route`. It does
  not import `pkg/sdk` (only `pkg/envelope`), like `onenode`.
- `To` takes the raw `nodes` JSON rather than each producer's `node` type.
  The producers have already parsed it once by then; parsing id and type
  again is cheap and keeps the package free of their types.
- Sitoo and BC move to the package as well: a pure move, tested by their
  existing tests.
- Existing tests in the four producers that mock `SELECT nodes FROM
  connections` with one column now mock `nodes, edges`, because the query
  changed. No assertion changes; the edges they return are `[]`, which means
  "no incoming edge, take everything", the old behaviour.
- The ack of a skipped copy is not logged, as in Sitoo and BC: it happens for
  every message in a pipeline with a converter.

## Risks

- A pipeline stored without edges (older rows, `edges` NULL or `[]`) keeps
  the old behaviour: everything is taken. Same as Sitoo and BC.
- A copy acked by mistake would be lost. The rule is the one Sitoo, BC,
  HTTP, Kafka and DB have used since #435, and the tests cover consumer,
  converter, filter and no-edge predecessors.

## Verification

- `pkg/noderoute` unit tests, table-driven.
- Per producer, harness tests (`src/pkg/sdk/harness`): converter in front,
  filter in front, plain source, two nodes behind a converter.
- Mutation run: remove the route ack in one producer, confirm a test fails.
- From `src/`: `gofmt -l .`, `go build ./...`, `go vet ./...`,
  `GOTOOLCHAIN=go1.26.3 golangci-lint run`, `go test -race -count=1` on the
  touched packages, `go test ./...`, `make lint-tenant`, `make lint-connector`.
