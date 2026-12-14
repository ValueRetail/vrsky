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

Rollable drift dispatches Catch up as today. A core service still missing
after a second look fails the run, and dispatches Catch up at most once in
six hours.

- The Compare step splits `drift.txt` on the `absent:` marker: lines Catch
  up can roll (a running digest other than `:latest`) and absent lines.
- Any absent line: read the running digests once more, five minutes later,
  and compare again. A pod that was only starting is running by then and
  the run goes on as if it had been there all along.
- Rollable lines left: dispatch Catch up as today, connectors flag from
  those lines only (absent names are core, so the flag is the same).
- Absent lines left after the second look: red (`::error`, exit 1), so the
  CI failure alert opens its issue. With no rollable lines, also dispatch
  Catch up with connectors=false, unless a `catch-up.yml` run was created
  in the last six hours (`gh run list --workflow catch-up.yml --json
  createdAt`, filtered with jq on the runner). Catch up does fix two
  common causes: pods still pulling after `az aks start` (ephemeral OS
  disks, every image is pulled again: `deploy-azure.sh`,
  `minio-images-acr.sh`) and a stale `acr-pull` copy in `vrsky-ui` after a
  password rotation (#497). The six hours stop the every-run loop the issue
  is about while keeping that self-healing.
- After the wait and before any dispatch, the Gate's build check runs
  again (`infrastructure/azure/build-in-progress.sh`, now shared by the
  Gate and the Compare step). A build in progress on main cancels the
  dispatch: its deploy job queues on the `production` group, which keeps
  one pending run, so a Catch up queued there would cancel it. That build's
  deploy rolls main anyway. Absent lines still fail the run.

Fail-safe paths, all logged:

- The second look fails (`in-cluster.sh` exits non-zero): go on with the
  first look. Its rollable lines are still dispatched; its absent lines
  fail the run, with no dispatch for them.
- `gh run list` for Catch up fails or returns nothing usable: no dispatch
  for absent lines, `::warning`, still red.
- The build check after the wait fails: no dispatch, `::error title=Build
  check failed`, red.

Mixed drift dispatches and fails. The stale digests are real work for Catch
up; the absent service survived a five-minute second look.

### Why not the other options

- Fail when every line is absent, no dispatch: loses the self-healing after
  a start (slow pulls) and after an ACR password rotation. That was round 1;
  the reviewer pointed out both cases.
- Dispatch once per cluster start: nothing in the run knows when the
  cluster started (`az aks show` gives the power state, not a start time).
  Six hours since the last Catch up is the nearest thing the run can read.
- Dispatch at most once per digest set: needs state across runs (an
  artifact or a cache).

### Parked and starting clusters

- Parked: the Gate reads `powerState.code` and skips everything when it
  isn't `Running`. Unchanged, green.
- Build in progress on main: Gate skips. Unchanged, green.
- Just started: the schedule is `*/30` but over the last 60 runs GitHub ran
  the check two or three times a day, at random minutes. A run that lands
  while pods are still pulling can see them absent at both looks: red once,
  and a Catch up (the previous one is normally from the day before). The
  next run is green and closes the issue. Before this change the same run
  dispatched Catch up and stayed green, unless monitoring wasn't up yet.

## Files

- `.github/workflows/drift-check.yml`: the Compare step, the Gate's build
  query (now the script), `!cancelled()` on the Monitoring verdict.
- `infrastructure/azure/build-in-progress.sh` (new): the build query.
- `src/pkg/managementapi/nodeconfig_test.go`: `TestDriftCompareStep` runs
  the Compare step's own script, under `bash -e` (GitHub's default with no
  `shell:`) and `bash --noprofile --norc -eo pipefail`, with stubs for
  `in-cluster.sh`, `gh` and `sleep`. `TestDriftCheckWorkflow` checks the
  Gate uses the script and the verdict has `!cancelled()`.
- `docs/operator/deploy.md`, `docs/operator/cost-parking.md`.
- `drift.sh` and `running-digests.sh` are unchanged.

## Risks

- While something is absent the check holds the `production` group five
  minutes longer. The build check after the wait covers a deploy; a Park
  run queued in that window can still be replaced by the dispatch (Park
  runs again every half hour in the evening).
- After a start with slow pulls, one red run and one issue that closes on
  the next run.
- While the issue is open, each red run adds a "Failed again" comment, and
  a parked run (green, skipped) closes it (backlog 277).

## Verification

- `TestDriftCompareStep`: 17 cases under two shells, see the PR.
- Mutations: rate limit ignored, never dispatch absent-only, the build
  answer ignored, a failed build check ignored, a failed second look
  aborting, no `exit 1`, no second look. Each fails cases.
- From `src/`: gofmt, build, vet, golangci-lint, `go test -race -count=1
  -run TestDrift ./pkg/managementapi/`, a full run of the package, `make
  lint-tenant`. actionlint, shellcheck and mkdocs are not installed.
