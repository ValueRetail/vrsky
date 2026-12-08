# Production check misses the digest-pinned core services (#946)

Written 2026-12-08.

## Goal

The Production check (`drift-check.yml`) said "production is at main (34
running digests checked)" in run 48016194362 while management-api still ran
the 2026-12-02 image. Its running.txt held 34 connectors and none of the
five core services. Make the check see the core services again, and make a
core service it cannot see count as drift instead of passing.

## Cause

`running-digests.sh` keeps a container only when
`.status.containerStatuses[].image` contains `/vrsky/`. The deploy job sets
the core Deployments by digest (`…/vrsky/management-api@sha256:…`), and for
those the runtime most likely reports the status image as a bare
`sha256:…`, so every core pod is dropped. Connectors run `:latest` and keep
a readable status image. `drift.sh` only judges names that are in
running.txt, so a service that is missing looks the same as one at main.

## Acceptance criteria (from the issue)

1. With running.txt built from pods like today's production (core pinned by
   digest, status image `sha256:…`), the check reports management-api as
   behind.
2. A core service with no running pod is not reported as "at main".
3. Guard tests pass with `-count=1`.

## Change

- `infrastructure/azure/running-digests.sh`: the name comes from the pod
  spec container with the same name as the status entry; the status image
  is used only when the spec has no `/vrsky/` image for it (or no entry).
  The digest still comes from `status.imageID`. Output format unchanged
  ("name sha256:…", `sort -u`).
- `infrastructure/azure/drift.sh`: after the pair comparison, every name in
  `DRIFT_REQUIRED` with no line in running.txt is printed as
  `name absent:not-running <latest digest>` (or `(not in registry)` when the
  registry has no `:latest` for it either). `DRIFT_REQUIRED` unset means
  the core list, `management-api ui data-filter data-converter
  alert-responder`, the same as the Compare step's `case`. Set but empty
  means nothing is required (the old pure comparison).
- No change to `.github/workflows/drift-check.yml`.

## Decisions made without asking

- The required list lives in `drift.sh` as a default rather than as a new
  argument from the workflow, so the workflow file stays untouched (workers
  do not edit `.github/workflows/`). A guard test keeps that default equal
  to the Compare step's core list, so the two cannot drift apart.
- The marker is `absent:not-running`, one token. The Compare step reads
  lines with `read -r name _`, so the name still classifies as core and the
  connectors flag stays false. Its table prints `substr($2, 8, 12)` for the
  running column; `absent:` is seven characters like `sha256:`, so the
  table shows `not-running` there and the registry digest in its own column.
  A two-word marker like `(not running)` would have shifted the registry
  digest out of the table.
- A missing core service counts as drift and Catch up is dispatched for it
  (connectors false). If running.txt comes back empty while the cluster
  runs, all five are reported and Catch up redeploys core. That is the
  right outcome: nothing core is running.
- Existing `TestDriftDetection` cases test the pair comparison and use a
  registry fixture without all five core names, so they run with
  `DRIFT_REQUIRED=` (empty). Their expected output is unchanged. New cases
  run with the default list.
- A container whose `imageID` has no `@sha256:` (bare image ID, or empty
  before it starts) takes the spec's pinned digest; with a tag in the spec
  the line is dropped. It never prints `name null`: that never equals
  `:latest` and would dispatch Catch up, with a fleet restart for a
  connector, every half hour. A core service dropped this way is still
  reported, as absent (review round 2).

## Files

- `infrastructure/azure/running-digests.sh`
- `infrastructure/azure/drift.sh`
- `src/pkg/managementapi/nodeconfig_test.go` (`TestDriftDetection`, new
  `TestRunningDigests`, new core-list guard)
- `docs/operator/deploy.md` (one sentence on missing core services)

## Risks

- If the theory about `status.image` is wrong in some other way, the spec
  lookup still yields the right name: the spec image is what the deploy
  set, independent of what the runtime reports.
- Init containers and ephemeral containers are not covered, same as before.

## Verification

From `src/`: `gofmt -l .`, `go vet ./pkg/managementapi/...`,
`go test -count=1 -race ./pkg/managementapi/ -run 'Drift|Digest'`,
`go test ./pkg/managementapi/...`,
`GOTOOLCHAIN=go1.26.3 golangci-lint run ./pkg/managementapi/...`.
Mutation: revert the jq selection to the status image and confirm
`TestRunningDigests` fails; drop the required check and confirm the new
`TestDriftDetection` cases fail.
