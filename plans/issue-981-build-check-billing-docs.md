# Count a waiting deploy as a build; a working way to add an operator (#981, #979)

Written 2026-12-15. Two small operator-tooling fixes in one PR.

## Acceptance criteria

#981:

1. `build-in-progress.sh` counts every build-push run on main that is not
   completed (`queued`, `in_progress`, `waiting`, `pending`, `requested`).
2. A `gh` failure still fails the step.
3. A guard test runs the script with a stubbed `gh` for each status.
4. Backlog 278 is struck.

#979:

5. `billing.md` describes a way that works on the running cluster
   (`kubectl set env`) and says to update the manifest in a PR.
6. No other page under `docs/` tells operators to apply a manifest that
   names a `ghcr.io` image the cluster can't pull.
7. A cheap guard test for that.

## #981: the query

One listing with the status in it, and `jq` counts what isn't `completed`:

```bash
runs=$(gh run list --repo "$GITHUB_REPOSITORY" --workflow build-push.yml --branch main -L 1000 --json status)
jq -e '[.[] | select(.status != "completed")] | length' <<<"$runs"
```

- Not one query per status: a run that goes from `in_progress` to `queued`
  between two queries could be missed by both, and that is this bug.
- An unknown or new status counts as unfinished. A wrong "in progress" skips
  one check; a wrong "nothing" can cost a deploy.
- `-L 1000` is the most the API returns for a filtered listing. Runs come
  newest first, so an unfinished run is missed only with 1000 newer ones.
  GitHub cancels a run after 35 days and allows a re-run for 30 days after
  the first one, so that takes 15 merges a day for 65 days; the last 65 days
  had 162. The 342 runs there are today take four requests, about 7 seconds.
- `jq -e` fails on an empty answer. The Gate compares with `!= 0`, so an
  empty string would read as "build in progress" and skip in silence.

### The callers (`drift-check.yml`, unchanged)

- Gate: not 0 means skip, green, with a notice. With a waiting deploy now
  counted it skips where it used to go on. A failing script fails the step
  (`bash -e`, plain assignment).
- Compare, after the five-minute wait: not 0 means no dispatch, a failure
  means no dispatch and red. A merge during the wait has its deploy queued
  behind this very job, which is the case the old query could miss. The Gate
  saw 0, so "A build started on main during the second look" is still true.
- No deadlock: the check holds the `production` group while it asks, sees
  the deploy waiting for it, exits, and the deploy starts.

### Can a forgotten run block the check for long?

From GitHub's documentation (Actions limits, read 2026-12-15):

- a job on a GitHub-hosted runner runs at most 6 hours;
- the 24-hour limit on queueing is documented for self-hosted runners only,
  which build-push doesn't use;
- a run waits at most 30 days on an environment approval. `production` has
  no protection rules, and with one the check would wait for approval
  itself, since it uses the same environment;
- a whole run is cancelled after 35 days, waiting included.

So in theory a hung `queued` run could keep the check off for 35 days: drift,
heartbeat and budget, with green runs. `in_progress` alone had a bound of
hours per job.

No bound was added. None of the 342 runs on main is stuck, the issue asks for
every unfinished run, and a bound in the script would bring back the wrong
answer it fixes. The operator page says what to do about the notice, and
backlog 300 has the real fix (the Gate shouldn't take the heartbeat and the
budget down with it), which is in the workflow.

## #979: the docs

What applies `infrastructure/kubernetes/management-api/deployment.yaml`,
read from the scripts:

| Path | Touches `PLATFORM_OPERATORS`? |
|---|---|
| deploy job, Catch up, `deploy-core-azure.sh` | No, `kubectl set image` only |
| `deploy-azure.sh` → `deploy-vrsky-platform.sh` | Yes, `kubectl apply -f deployment.yaml` from a copy with the image rewritten |
| `deploy-vrsky-platform.sh` on k3d | Yes |

`kubectl apply` writes every value in the file that differs from the live
one, so it replaces a `set env` even if the file never changed. Neither script
may be run on production (`docs/DEPLOYMENT_GUIDE.md`), so in practice the
manifest's list matters when a cluster is built again.

- `billing.md`: read the live list, `set env` with the whole new list, then
  the PR. Example addresses only.
- `DEPLOYMENT_GUIDE.md`: the k3d section says to apply
  `infrastructure/kubernetes/ui/` "yourself"; now it says on k3d, never AKS.
- The rest of `docs/` is fine. `TIER3_VALIDATION.md` applies
  `cnpg-cluster.yaml`, whose `ghcr.io/cloudnative-pg/` image is public (an
  anonymous request for its manifest answers 200).

The guard reads every `kubectl apply` with a path under
`infrastructure/kubernetes` in `docs/`, opens the manifest (or every one in
the directory) and fails on a `ghcr.io` image, with `ghcr.io/cloudnative-pg/`
excepted. In a code block every command counts; in prose one that the
sentence says not to run is allowed. It doesn't see relative paths or a
manifest piped through `sed`; no page has the first, and the one that pipes
(`cost-parking.md`) uses an image from Microsoft's registry.

## Files

- `infrastructure/azure/build-in-progress.sh`
- `docs/operator/billing.md`, `docs/operator/deploy.md`,
  `docs/DEPLOYMENT_GUIDE.md`
- `src/pkg/managementapi/build_in_progress_script_test.go` (new): the script
  and the Gate step against a `gh` stub that filters and cuts like gh
- `src/pkg/managementapi/docs_manifest_apply_guard_test.go` (new)
- `src/pkg/managementapi/nodeconfig_test.go`: `TestDriftCheckWorkflow` pinned
  the old query; `TestDriftCompareStep`'s stub answered a ready-made count and
  now answers a list of runs, with two new cases for a waiting deploy
- `plans/backlog.md`: 278 struck, 300 to 302 added

Not touched: `.github/workflows/`, the management API manifest (#978 has it
open), Go code outside tests.

## Risks

- The Production check skips a little more often, for the minutes a deploy
  waits. The next scheduled run looks again (every half hour on paper, two
  or three times a day in practice, see #948).
- A hung run, above.
