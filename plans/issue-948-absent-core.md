# A core service that never starts loops Catch up, silently (#948)

Written 2026-12-14. Depends on #947 (merged).

## Goal

Since #947, `drift.sh` reports a core service with no running pod as
`name absent:not-running <latest digest>`, and the Compare step in
`drift-check.yml` dispatches Catch up for it like any other drift. When the
pod can't start for a reason Catch up doesn't touch (alert-responder Pending
on a node out of CPU), every Production check dispatches Catch up again,
stays green, and nobody hears about it: Catch up is not in
`ci-failure-alert.yml`'s list.

## Acceptance criteria (from the issue)

1. A core service that stays missing makes the Production check red within
   one run, and Catch up is not dispatched again and again.
2. A real digest drift still dispatches Catch up as today.
3. Guard test in `nodeconfig_test.go` for the Compare step's handling.

Added by the orchestrator: a parked cluster, or one just started with pods
still coming up, must not flap red.

## Design

One rule: rollable drift dispatches Catch up, a core service that is still
not running fails the run.

- The Compare step splits `drift.txt` on the `absent:` marker: lines Catch
  up can roll (a running digest other than `:latest`) and absent lines.
- Any absent line: read the running digests once more, five minutes later,
  and compare again. A pod that was only starting (a cluster just started, a
  pod rescheduled) is running by then and the run goes on as if it had been
  there all along.
- Rollable lines left: dispatch Catch up as today, connectors flag computed
  from those lines only (absent names are core, so the flag is the same).
- Absent lines left after the second look: write them in the summary, an
  `::error`, exit 1. The CI failure alert opens its issue. Catch up is not
  dispatched for them.

Mixed drift (stale digests plus an absent service) does both: dispatch and
fail. The stale digests are real work for Catch up; the absent service
survived a five-minute second look, so it is not just starting.

### Why not the other options

- Fail when every line is absent, with no second look: a run that lands
  while pods are still coming up after `az aks start` goes red and the next
  run closes the issue again. That is the flap.
- Dispatch once, then fail: needs to know whether this run's Catch up was
  the first one for this cluster start. Nothing in the run knows when the
  cluster started (`az aks show` gives the power state, not a start time),
  and a Catch up from yesterday doesn't count. It needs state across runs.
- Dispatch at most once per digest set: also state across runs (an
  artifact or a cache keyed on the digest set). More moving parts for the
  same outcome as the second look.

### Parked and starting clusters

- Parked: the Gate step reads `powerState.code` and skips everything when
  it isn't `Running`. Unchanged, green.
- Build in progress on main: Gate skips. Unchanged, green.
- Just started: the schedule is `*/30` but GitHub drops most runs here;
  over the last 60 runs the check landed two or three times a day, at
  random minutes. A run can land in the minutes after a start. Before this
  change, if monitoring was not up yet it was already red (Monitoring
  alive has no grace), and an absent core pod dispatched Catch up. Now an
  absent pod gets five more minutes before it counts.

## Files

- `.github/workflows/drift-check.yml`: the Compare step only.
- `src/pkg/managementapi/nodeconfig_test.go`: `TestDriftCompareStep` runs
  the Compare step's own script with a stub `in-cluster.sh`, `gh` and
  `sleep`.
- `docs/operator/deploy.md`: what a red run for a service that isn't
  running means, and what to look at.
- `drift.sh` and `running-digests.sh` are unchanged: the `absent:` marker
  is already the contract the step keys on.

## Risks

- While something is absent the check holds the `production` concurrency
  group five minutes longer. A deploy queued behind it waits; a second
  pending run in the group cancels the first pending one (GitHub keeps one
  pending run per group). The next Production check catches up on a
  cancelled deploy.
- A service whose pod can't start because its spec points at a digest the
  registry no longer has (ImagePullBackOff is Pending) would be fixed by
  Catch up, and now isn't dispatched for. The run goes red and says so; a
  human runs Catch up. Rare: the deploy job pins to digests that exist.
- While the issue is open, each red run adds a "Failed again" comment, and
  a parked run (green, skipped) closes it. Both are how the alert already
  treats the monitoring heartbeat.

## Verification

- `TestDriftCompareStep` cases: no drift; real drift (core and connector);
  all absent and still absent after the second look (red, no dispatch);
  absent at first look and running at the second (green, no dispatch);
  mixed (dispatch and red); mixed where the absent pod comes up (dispatch,
  green).
- Mutations: drop the `exit 1`, drop the second look, dispatch on absent
  lines. Each must fail a case.
- From `src/`: gofmt, build, vet, golangci-lint, `go test -race -count=1
  ./pkg/managementapi/`, `make lint-tenant`; actionlint and shellcheck if
  installed.
