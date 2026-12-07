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
- `src/pkg/managementapi`: `Repository.MarkConnectionRunning`, its Postgres
  implementation, `StartConnection`; mock in `handler_test.go`; new DB test
  `start_status_db_test.go`.
- `src/pkg/sdk/startrefused.go`: `StartClaim.Refuse`, `MarkStartRefused`
  (new file; no dispatch or guard logic changed).
- `src/cmd/*-consumer/service.go` for sftp, api, db, file, kafka, rabbitmq,
  salesforce, brightpearl, business-central, sap-s4hana, sitoo, visma;
  cloud-storage's `refuseStart` now delegates.
- `docs/operator/troubleshooting.md`.

## Decisions
- No schema change. The conditional update compares `updated_at`: every
  status write moves it, so `status = 'error' AND updated_at > <updated_at the
  start read>` is a worker's refusal of this start. An error from an earlier
  run has `updated_at <=` that value and is replaced, as a restart should. The
  check and the write are one UPDATE.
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
- `updated_at` is the API's `time.Now()` on its writes and the database's
  `NOW()` on workers'; the comparison is against the value read from the
  database, so clock skew between pods does not enter.

## Verification
Postgres tests (repo method, handler with a worker refusing mid-deploy),
sqlmock tests per consumer and for `Refuse`; mutation runs (unconditional
write, `Refuse` writes nothing, reason without `TenantText`).
