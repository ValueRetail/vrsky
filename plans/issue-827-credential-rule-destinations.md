# #827: the 401/403 and incomplete-node rule for the remaining destinations

Backlog item 204. Follows #734 (PR #824) and #825 (PR #939).

## Goal

Sitoo, Front Systems, Visma, Brightpearl, Business Central and SAP S/4HANA
mark a `401`/`403` and an incomplete node `sdk.Permanent`, so the message is
acked and gone. Ludvik's rule on #734: a node's config or credential error is
kept for a replay. #825 added `sdk.DeadLetter`, which sends the message to the
DLQ on the attempt that returned it. These six now use it, the way #939 did for
HTTP, Kafka, RabbitMQ, SFTP, cloud storage and Salesforce.

## Acceptance criteria

1. In each of the six producers, a `401`/`403` from the target and an
   incomplete node return `sdk.DeadLetter`: the DLQ on attempt 1, with the
   error in `X-Vrsky-Last-Error`, replayable once the node is fixed.
2. A `401`/`403` that says the target is throttling is `sdk.RateLimited`
   (retried after the wait, then the DLQ), with #939's signs: `Retry-After`
   (seconds or an HTTP date), `X-RateLimit-Remaining: 0` (wait from
   `X-RateLimit-Reset`), or a `403` whose body names `rateLimitExceeded`.
3. Other `4xx` stay `sdk.Permanent`: acked, dropped, counted in
   `vrsky_messages_dropped_total{reason="permanent"}`.
4. A harness test per producer on the embedded server: 401 and 403 → DLQ on
   attempt 1 with the error text; a throttled 403 → retried to attempt 5; a
   400 → no DLQ, one request, the drop counted; an incomplete node → DLQ on
   attempt 1 with nothing sent. Mutation runs.
5. `docs/operator/troubleshooting.md` (the paragraph and the table rows) and
   the six connector pages say so.

## Per-vendor decisions

| Destination | 401/403 | Throttle signs in a 401/403 | Incomplete node |
|---|---|---|---|
| Sitoo | DeadLetter | #939's, plus Sitoo's own `X-Rate-Limit-Remaining: 0` (the producer already reads `X-Rate-Limit-Reset` for its 429 wait). Sitoo's documented throttle is `429` | DeadLetter |
| Front Systems | DeadLetter | #939's. It sits behind Azure API Management, whose `quota` policy answers `403` with `Retry-After` when the call quota is used up: that one is retried, not dead-lettered. A wrong subscription key is a `401` without `Retry-After` | DeadLetter |
| Visma | DeadLetter | #939's. Visma.net throttles with `429` | DeadLetter |
| Brightpearl | DeadLetter | #939's. Brightpearl throttles with `503` (already `RateLimited`) | DeadLetter |
| Business Central | DeadLetter, on the write and on the `dedupe_fields` lookup | #939's. BC throttles with `429`/`503` | DeadLetter |
| SAP S/4HANA | DeadLetter, on the write and on the CSRF token fetch (a wrong password shows up there first; before, it was retried as "csrf fetch 401" and then dead-lettered after 5 attempts). A `403` on the write is now included (before, only `401` was named; a `403` fell in the other-4xx branch). A `403` with `X-CSRF-Token: Required` is still re-fetched once; if the write still gets it, it is retried, then the DLQ (review round 2: the fetch with the same credential just worked, and the usual cause is app servers without session affinity, which a new session on the retry gets past) | #939's | DeadLetter |

The throttle check is shared in a new `pkg/httpthrottle` (same rules and
wait as `src/cmd/http-producer/throttle.go`). The HTTP producer keeps its own
copy: moving it is a refactor outside this issue (backlog line added).

## OAuth refresh

Visma, Business Central and SAP (oauth2) build a new `oauthcc.Client` in every
`Deliver`, so every delivery already fetches a fresh token: nothing is cached
across deliveries, and `oauthcc` has no invalidate. A `401` was answered to a
token minted moments before. There is no refresh path to use, and the brief
says not to invent one, so a `401` goes to the DLQ at once. A token endpoint
that refuses the client (`acquire token: …`) stays retried, as in the HTTP
destination (#939 left its OAuth token failure retried too).

## Fan-out

None of the six is a fan-out producer: each takes the first node of its type
on the connection (`getConfig` returns at the first match) and makes one
write. There is no error to join and no mixed-node case to test. A second
node of the same type is never delivered to; that is a finding for the
orchestrator, not changed here.

## Not changed

- A request that cannot be built (`http.NewRequest` fails) stays Permanent.
  The base URL is checked before, so it is close to unreachable.
- A refused URL or address stays Retriable (#661, #667, #677, #678, #686,
  #721), as #939 kept HTTP's refused address.
- `pkg/messaging` and `pkg/sdk` are not touched.

## Packages touched

- `src/pkg/httpthrottle` (new)
- `src/cmd/{sitoo,front-systems,visma,brightpearl,business-central,sap-s4hana}-producer`
- `docs/operator/troubleshooting.md`, `docs/connectors/{sitoo,front-systems,visma,brightpearl,business-central,sap-s4hana}.md`
- `plans/backlog.md`

## Risks

- A passing auth blip (a WAF rule, a rotated key mid-flight) now lands in the
  DLQ after one attempt instead of being dropped. That is the trade #825
  chose, and the message can be replayed.
- A `401`/`403` that carries `Retry-After` but is really a lockout is retried
  5 times, then dead-lettered: the same accepted trade-off as #939.

## Verification

From `src/`: `go build ./...`, `go vet ./...`, `gofmt -l .`,
`GOTOOLCHAIN=go1.26.3 golangci-lint run ./...`, `make lint-tenant`,
`make lint-connector`, `go test -race -count=1` on the six producers and
`pkg/httpthrottle`. Mutation runs listed in the PR.
