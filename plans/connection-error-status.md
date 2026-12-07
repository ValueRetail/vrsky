# Connection status: a worker's early refusal stays `error` (#822)

## Goal
A start a worker refuses shows as `error` with a reason, not `running`. Two
gaps from the review of #724 (PR #820):
1. The API's `running` write in `StartConnection` can overwrite a worker's
   `error` for the same start.
2. Command-driven consumers other than cloud-storage return early from a
   refused start and write nothing.

## Acceptance criteria
- `StartConnection`'s `running` write is conditional and tenant-scoped; a
  worker's `error` written after the API read the row survives it. A normal
  start, and a restart from an old `error`, still end `running`.
- Every command-driven consumer that refuses a config writes `error` with a
  reason (shared helper), one test each. Reasons carry no raw transport error
  (`safeurl.TenantText`).
- `docs/operator/troubleshooting.md` describes the `error` status.

## Touched
- `src/pkg/managementapi`: `Repository.BeginConnectionStart` and
  `Repository.MarkConnectionRunning`, their Postgres implementations,
  `StartConnection`; mock in `handler_test.go`; new DB test
  `start_status_db_test.go`.
- `src/cmd/remote-agent/service.go`: `markError` sets `stopped_at`.
- `src/pkg/sdk/startrefused.go`: `StartClaim.Refuse`, `MarkStartRefused`
  (new file; no dispatch or guard logic changed).
- `src/cmd/*-consumer/service.go` for sftp, api, db, file, kafka, rabbitmq,
  salesforce, brightpearl, business-central, sap-s4hana, sitoo, visma;
  cloud-storage's `refuseStart` now delegates.
- `docs/operator/troubleshooting.md`.

## Decisions
- No schema change. The start reads the database clock (`SELECT NOW()`,
  `Repository.BeginConnectionStart`) before it places or deploys anything,
  and the `running` write skips a row with `status = 'error' AND stopped_at
  >= <that time>`. Every worker's `error` write sets `stopped_at = NOW()`
  (the consumers' status writes, `sdk.MarkStartRefused`, and the
  remote-agent gateway's `markError`, which gained it in review round 2),
  and nothing in the API writes `stopped_at`. An error from an earlier run
  has an older `stopped_at` and is replaced, as a restart should. The check
  and the write are one UPDATE.
- Review round 2: the first version compared `updated_at` with the value
  the start read. `updated_at` also moves for writes that are not a
  worker's error: the start's own NATS placement (`AssignConnectionInstance`)
  and a config save while the start runs. A restart from an old `error`
  then stayed `error`. `last_error` changing was considered and dropped: a
  restart of a config that is still wrong gets the same reason again, and
  that refusal must stick.
- When the write is skipped the handler re-reads the row and answers with it
  (status `error`, `last_error`), still emits the `started` event and
  counts the deploy (the pipeline was deployed).
- Today the API publishes the start command after the `running` write, so the
  race needs a worker that acts before that (an orchestrator-launched worker
  restoring, or a slow write). The conditional write closes it either way.
- The poller's end-of-run `error` (sftp one-shot, cloud-storage) goes through
  the guard's status order already; the API-side condition covers its gap
  with the API's `running`. They write no reason; left as is.
- `StartClaim.Refuse` is `refuseStart` lifted into the SDK: logs, takes the
  claim's place in the status order through `Activate`, and writes `error` +
  `last_error` only if no stop took the claim. A claim without a tenant
  writes nothing (the UPDATE is tenant-scoped).
- Refusals are wired at each place that returns a permanent start error and
  logged-and-returned before. Not a blanket "any error" hook: a database
  read error would put raw SQL text in front of the tenant.
- Reason text: fixed wording for config-incomplete; for an error with a cause,
  `reason: safeurl.TenantText(cause)`. File consumer refusals give no cause
  (they name the server's base path).
- Not changed: nats (already writes `error` with reason, #725) and front
  systems (`afterAttempt` marks `error`, #503); tenant and webhook consumers
  have no config refusal on their start path.
- cloud-storage tests' `error` expectations now include the reason argument
  (the write carries `last_error` and `stopped_at` through the shared helper).

## Risks
- A consumer's refusal now writes `error` for a connection a user has just
  edited and not restarted (restore on boot). Intended: it was `running` with
  nothing ingesting.
- Clocks: `updated_at` is the API pod's `time.Now()` on some writes and the
  database's `NOW()` on others, so comparing it mixed two clocks (an API pod
  running ahead made a worker's refusal look older than the start). Both
  sides of the comparison are now the database's `NOW()`: the start's
  begin time and the worker's `stopped_at`.
- A future worker `error` write that does not set `stopped_at` would be
  overwritten by a start in flight. The `MarkConnectionRunning` comment says
  so.

## Verification
Postgres tests (repo methods; the handler with NATS placement, a config
save and a worker refusing mid-deploy, from `stopped` and from an old
`error`, and with an API pod's clock ahead), sqlmock tests per consumer and
for `Refuse`; mutation runs (unconditional write, the round-1 `updated_at`
comparison, `Refuse` writes nothing, `Refuse` ignoring a stop, reason
without `TenantText`, db-consumer refusing a transient ping failure).
