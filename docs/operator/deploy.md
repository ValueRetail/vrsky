# Deploying to production

Production deploys itself. A merge to `main` runs every test job on the
merge commit; when all are green, the **Deploy to production** job in
`.github/workflows/build-push.yml` builds the images the merge touched in
the Azure Container Registry, rolls the matching deployments by digest with
the same scripts an operator runs by hand, and finishes with a smoke check.
Red stays red: a failed build, rollout or smoke check fails the run, and the
*CI failure alert* workflow posts it to Teams.

## What a merge deploys

`infrastructure/azure/affected.sh` maps the merge's changed paths to targets:

| Changed | Deployed |
|---|---|
| `ui/**` | the UI image and Deployment |
| `src/cmd/<service>/**` | that service's image; a core service is rolled by digest, a connector is restarted |
| `infrastructure/migrations/**`, `src/cmd/vrsky-agent/**` | the management API image and rollout (it runs the migrations at start and serves the Windows agent) |
| `src/pkg/**`, `src/internal/**`, `src/go.mod`, `src/go.sum`, any `src/cmd/*/Dockerfile` | every Go image, core and connectors |
| `infrastructure/prometheus-rules.yml`, `infrastructure/kubernetes/monitoring/**` | `install-monitoring.sh` (values and alert rules) |
| `infrastructure/azure/deploy-connectors-azure.sh`, `infrastructure/kubernetes/connectors/**` | the full connector manifest and a fleet restart |
| `*_test.go` and `testdata/**` under `src/`, on their own | nothing (#410); a rename counts both paths, so moving code into a `_test.go` file still deploys |
| anything else (docs, plans, workflows) | nothing; the job runs and reports "no targets" |

Not deployed automatically, and still done by hand as before: environment
variables and secrets on the management API (`kubectl set env` / a patch,
see [mail](mail.md) and [billing](billing.md)), node pools and other Azure
resources. Database migrations run when the management API starts, so they
ride along with its image as they always have.

Before anything rolls, every deploy that reaches a running cluster copies
`acr-pull` from `vrsky-platform` into `vrsky-database` and `vrsky-ui`
(`copy-acr-pull.sh`), and so does every Catch up. After an ACR password
rotation you update `acr-pull` by hand in `vrsky-platform` and in
`vrsky-storage` (MinIO has its own, not a copy); the next deploy or Catch
up carries `vrsky-platform`'s over before the first pod pulls, so the backup
Job and the UI keep pulling. The copy skips a namespace that doesn't exist
yet and touches only the two copies ([backup](backup.md)). A failed copy fails
the run before the rollout. The log says which namespace and the exit
code, and nothing else: kubectl's
own error can contain the Secret, and the deploy log is readable by anyone
with repo access. To see kubectl's reason, run the apply yourself in your
own terminal.

The whole rotation, with a check that every namespace pulls again, is in
[Rotating the ACR password](acr-rotation.md).

Connectors restart on their own and restore their running pipelines on boot,
so a rollout needs no redeploy from the builder afterwards.

Most connectors roll: the new pod starts before the old one stops. Three
don't: the file consumer (#425), the SFTP consumer and the cloud-storage
consumer (#620). They use the `Recreate` strategy, so the old pod stops
first and nothing watches the folders or the bucket for the few seconds
until the new one is up. Files that land in that gap are published by the
new pod's first checks; uploads from the file editor fail until its pod is
up. With a rolling update both pods watched the same source for a moment,
and a file could be published twice (with `after_action: delete` or `move`
on SFTP and cloud storage, both could publish it before either removed
it). As a safeguard, `deploy-connectors-azure.sh` switches a live
Deployment that is still on RollingUpdate before it applies the manifest.
A plain `kubectl apply` handles the switch on its own; the patch is the one
Grafana needed under helm (see [monitoring](monitoring.md)) and does
nothing once the Deployment is Recreate.

The SFTP and cloud-storage change (#620) reaches the cluster only through
a full connector apply: the deploy of a merge that touches
`deploy-connectors-azure.sh` or `connectors.yaml`, or Catch up with
*connectors* ticked. An image-only deploy does not apply the manifest. If
the cluster is parked when the change merges, run Catch up with
*connectors* ticked after the next start; until then the two consumers
still roll.

One case loses a file that a rolling update would have caught, and only for
the file consumer: a file that
lands in the gap while the new pod can't read the saved list of published
files at start (a database error, logged at Error). It counts as already
there and is never published.

## How the images are built

The *Build … in ACR* jobs build on the GitHub runner, not in ACR Tasks
(#628). Each job checks out the full history, signs in with the same
OpenID Connect identity, runs `az acr login --name vrskyprodacr`, and builds
with Docker Buildx (`docker/build-push-action`): the image's own Dockerfile,
the repo root as context, `linux/amd64`, pushed as
`vrskyprodacr.azurecr.io/vrsky/<image>:latest`. management-api gets
`AGENT_VERSION` from `git describe`, as before. When the `DOCKERHUB_USERNAME`
and `DOCKERHUB_TOKEN` secrets exist, the job logs in to Docker Hub first, for
anything that still pulls from there (the base images do not; see below). Provenance
and SBOM attestations are off, so `:latest` stays a plain single-platform
manifest, as `az acr build` left it, with no untagged attestation manifests
next to it. The deploy job and Catch up read its digest with `az acr
repository show`, unchanged. The runner minutes of a public repository are free; ACR
Tasks bill for every minute (433 minutes for 159 builds on 2026-10-29).

Base images come from `mirror.gcr.io`, Google's public cache of Docker Hub,
not from Docker Hub itself: every Dockerfile says
`FROM mirror.gcr.io/library/<image>:<tag>`, and setup-buildx runs BuildKit
from `mirror.gcr.io/moby/buildkit:buildx-stable-1`. Docker Hub limits pulls
even with the login, and on 2026-11-03 nine builds on main got
`429 Too Many Requests` and the deploy was skipped (#692). The mirror serves
the same images under the same tags (same digests). A tag nobody has pulled
through it yet can be missing for a while; check with
`docker buildx imagetools inspect mirror.gcr.io/library/<image>:<tag>` before
bumping one. `TestDockerfilesPullBaseImagesFromTheMirror` in
`src/pkg/managementapi/nodeconfig_test.go` fails on a `FROM` that would pull
from Docker Hub. The CI service containers and the `golang`/`busybox` runs in
`integration.yml` and `e2e-nightly.yml` use the mirror too, as do the official
images in `docker-compose.yml`, the brokers integration.yml starts from it
(MinIO, fake-gcs, SFTP, Kafka, RabbitMQ) and promtool's `prom/prometheus`.
Third-party images go through the mirror without `library/`, e.g.
`mirror.gcr.io/apache/kafka:3.7.0`.

The guard is an allowlist of registries, not a ban on Docker Hub: `mirror.gcr.io/`,
`mcr.microsoft.com/` (Azurite), `ghcr.io/` and `localhost`, matched as a prefix
with the slash, so `mirror.gcr.io.example.com/` fails. Besides `FROM`, it
checks workflow `services:`, `container:` and `docker://` images, every
`docker run`/`pull`/`create` in a workflow script, and the images of the
`docker-compose.yml` services a workflow starts (with what they depend on).
`vrsky-cli:drill`, which `dr-drill.yml` builds itself, is the one explicit
exception (`TestWorkflowAndComposeImagesPullFromTheMirror`, #720).

Layers are cached in the GitHub Actions cache: one scope for all Go images
(they share the Go base image, the `go mod download` layer and the copy of
`src/`), one for the UI. Every job reads the cache; only the `data-filter` and
`ui` jobs write it, so 35 jobs do not each export their own builder layer into
the repository's shared 10 GB Actions cache (a merge that does not rebuild
those two leaves the cache as it was). The cache is only a speed-up: old
entries get evicted, a miss means a slower build, and a cache error does not
fail the job (`ignore-error`). The compiled packages are not
shared between images: each Dockerfile compiles in its own `RUN`, and a
BuildKit cache mount would not survive the runner anyway.

`infrastructure/azure/build-push-acr.sh`, the by-hand path, still uses
`az acr build`: it needs no Docker on the machine, and it bills only when
someone runs it. To roll back the CI change, revert the PR that introduced
it.

## Watching a deploy

GitHub → Actions → the run for the merge. The *Plan the rollout* job lists
the changed paths and the targets; *Build … in ACR* builds one image per
runner and pushes it; *Deploy to production* shows each rollout and the smoke output.
About four minutes for a UI change, ten for a change under `src/pkg`.

Browser tabs left open across a UI deploy keep running the old bundle.
Within about six minutes, or when the tab is focused again, they show a
"A new version of VRSky is available" banner with a Reload button; nothing
reloads by itself (#551). The tab compares the hashed `/assets/` names in
its own page with a fresh `index.html`, so a deploy that leaves the built
UI unchanged shows no banner. The banner appears only after two checks at
least 30 seconds apart have seen the same new set, which is why it can lag
a minute behind the first new pod: during a rolling update old and new UI
pods answer side by side, and a reload that gets a new `index.html` but an
old pod for its script (404, served as HTML) would show a blank page
(#600). If that still happens, `index.html` carries a small inline guard:
when a `/assets/` script fails to load it reloads the page once after two
seconds. A `sessionStorage` flag keeps it to one try per tab, and the app
clears the flag when it starts.

`infrastructure/azure/smoke-prod.sh [deployment …]` is the same check run
by hand: `/readyz` and the UI answer 200, each named consumer logged
*Restored running pipelines*, and nothing that matters is firing. Only the
pods of the deployment's current ReplicaSet count; an old pod still
terminating after the rollout is not read (#741). What
matters is VRSky's own alerts (the `vrsky-*` rule groups) above `info`
and anything `critical` from any group; a stock warning that a fleet
restart produces by itself, such as `KubeClientErrors`, does not fail a
deploy (`smoke-alerts.sh`, table-tested). An alert that counts is re-read
every 15 seconds for up to two minutes before the check fails: a merge that
fixes a firing alert applies the new rule seconds before the check, and
Prometheus serves the old rule until it reloads. A clean run reads once.

## While the cluster is parked

The cluster is stopped between working sessions (`az aks stop`,
[cost parking](cost-parking.md)). A merge while it is stopped still builds
its images; the deploy job then reads the cluster's power state, deploys
nothing, and finishes **green** with a notice and a summary listing the
images waiting in the registry. After `az aks start`, one click brings
production to `main`:

**Actions → Catch up → Run workflow.** It refreshes the `acr-pull` copies
in `vrsky-database` and `vrsky-ui`, rolls every core service to its
current `:latest` digest (a no-op for anything already there), restarts
the connector fleet so it picks up its images (untick *connectors* to
skip that), applies the monitoring values and rules, and runs the smoke
check. Nothing is rebuilt. It refuses to run against a stopped cluster,
and it queues behind a deploy rather than interleaving with one.

You do not have to remember the click. **Production check**
(`drift-check.yml`) runs every half hour: while the cluster is running and
no build is in progress on `main`, it first checks the month's spend
against the budget and that the monitoring is alive (see
[cost parking](cost-parking.md) and [Monitoring](monitoring.md)), then
reads the digest every container actually runs
(`running-digests.sh`, in-cluster), compares it with the registry's
`:latest` (`drift.sh`), and when anything differs dispatches Catch up
itself, with the fleet restart only when a connector drifted. A core
service (management-api, ui, data-filter, data-converter, alert-responder)
with no running pod shows as `not-running` in the summary (see *A core
service is not running* below). The run's summary lists the drifted
services; a clean run says "production is at main". It writes nothing
else. GitHub pauses scheduled workflows after sixty days without a commit,
which this repository has never gone.

A build counts as in progress until its run on `main` is completed, also
while its deploy job is only waiting to start (#981). The check then skips
everything, the budget and monitoring checks included: the run is green with
the notice *Build in progress on main*.

### A build run is stuck

A build that still isn't finished 24 hours after it started turns the check
**red** with *Build run … is stuck*, and the CI failure alert opens its issue.
Until that run is gone every check stays red and skips the rest, and Catch
up is not dispatched. The error names the run. See what it waits for, and
cancel it if it is stuck:

```bash
gh run view <run id>
gh run cancel <run id>
gh run cancel --force <run id>   # if it is still there a few minutes later
```

`--force` also ends a run that ignores the normal cancel. The next check
goes on by itself, and dispatches Catch up if the cancelled run left
production behind on an image. A change that is only in the connector
manifest, the monitoring setup or the backup job shows no digest drift:
start Catch up by hand for those, with *connectors* ticked for the manifest.

### A core service is not running

When a core service has no running pod, the check looks again five
minutes later. If it is still missing, the run goes **red** with *Core
service not running* and the CI failure alert opens its issue. Every red
run adds a comment there until the pod runs; a run while the cluster is
parked is green and closes it.

A core service whose Deployment is set to 0 replicas is switched off on
purpose and is not reported: the run notes it as *Switched off* and stays
green. The alert-responder runs this way today. To switch one back on:
`kubectl -n vrsky-platform scale deploy <name> --replicas=1`.

The same run also dispatches Catch up (connectors only when a connector
drifted), but only if no Catch up has started in the last six hours.
Catch up fixes two of the common causes by itself: pods still pulling
their images after a start (the node has an ephemeral OS disk, so every
image is pulled again after `az aks start`), and a stale `acr-pull` copy
in `vrsky-ui` after the registry password rotated (#497), which leaves the
ui in `ImagePullBackOff`. If that Catch up didn't help, the check stays
red without dispatching again until six hours have passed. Digest drift in
the same run is dispatched as always. If a build started on main during
the five minutes, nothing is dispatched: that build's deploy rolls main.

To see why the pod isn't running, read-only, from a laptop with `az`
signed in (the API server doesn't accept other addresses, see
[How the job reaches Azure](#how-the-job-reaches-azure)):

```bash
infrastructure/azure/in-cluster.sh infrastructure/azure "kubectl get pods -n vrsky-platform -o wide"   # vrsky-ui for the ui
infrastructure/azure/in-cluster.sh infrastructure/azure "kubectl describe pod -n vrsky-platform <pod>" # Events
infrastructure/azure/in-cluster.sh infrastructure/azure "kubectl describe nodes"                       # Allocated resources
infrastructure/azure/in-cluster.sh infrastructure/azure "kubectl top nodes"
```

- `FailedScheduling` with `Insufficient cpu` (or memory): the requests on
  the node add up to more than it has. Lower a request, scale something
  down or add capacity. Catch up can't fix this.
- `ImagePullBackOff` with `401` or `unauthorized`: the `acr-pull` copy is
  stale. Catch up refreshes it before it rolls anything; run it by hand
  if the check's own dispatch was more than six hours ago or didn't run.
- `ImagePullBackOff` on a digest the registry no longer has: Catch up rolls
  the service to the current `:latest`.
- Pulling, or `ContainerCreating`, shortly after a start: wait for the next
  run.

## Rolling back

Revert the merge (`git revert`, open a PR, merge): the revert deploys like
any other change. For a single service in a hurry, an operator can still run
`infrastructure/azure/build-push-acr.sh` and `deploy-core-azure.sh` from the
previous commit; the deploy job and the scripts share the registry and the
digest discipline, so nothing fights.

## Pausing

GitHub → Settings → Environments → `production`: adding yourself as a
*required reviewer* turns every deploy into a click; disabling the workflow
stops them entirely. Both are settings, not code.

## How the job reaches Azure

OpenID Connect federation: an Entra app registration **VRSky deploy** trusts
tokens GitHub issues for this repository's `main` branch and for its
`production` environment (a job bound to an environment presents the
environment subject), so no password or secret is stored anywhere.

The cluster's API server accepts connections from a few approved addresses
only, and a GitHub runner is never one of them. So the job never talks to
the API server itself: every `kubectl` and `helm` runs **inside the
cluster** through Azure's command runner (`az aks command invoke`),
wrapped by `infrastructure/azure/in-cluster.sh`. The runner resolves image
digests (it has `az`; the in-cluster runtime does not), stages the deploy
scripts, manifests and monitoring values with their paths intact, uploads
them, and runs the same scripts an operator runs by hand. The in-cluster
runtime has bash, awk, grep, curl, jq, kubectl and helm 3, and **no sed,
python or envsubst**; `TestInClusterScriptsUseOnlyRuntimeTools` keeps the
scripts the jobs run in-cluster inside that set.

Roles the app holds: `AcrPush` and `Contributor` on `vrskyprodacr` (`AcrPush`
is what the image push needs; `Contributor` is for the registry reads and for
`az acr build` in the by-hand script);
`Contributor` on `vrsky-prod` (the command runner). One-time setup, by a
subscription Owner:

```bash
APP=$(az ad app create --display-name "VRSky deploy" --query appId -o tsv)
az ad sp create --id "$APP" >/dev/null
for SUBJECT in "repo:ValueRetail/vrsky:ref:refs/heads/main" "repo:ValueRetail/vrsky:environment:production"; do
  az ad app federated-credential create --id "$APP" --parameters "{\"name\":\"github-$(echo $SUBJECT | tr ':/' '--')\",\"issuer\":\"https://token.actions.githubusercontent.com\",\"subject\":\"$SUBJECT\",\"audiences\":[\"api://AzureADTokenExchange\"]}"
done
SP=$(az ad sp show --id "$APP" --query id -o tsv)
ACR=$(az acr show -n vrskyprodacr --query id -o tsv); AKS=$(az aks show -g vrsky-prod -n vrsky-prod --query id -o tsv)
az role assignment create --assignee-object-id "$SP" --assignee-principal-type ServicePrincipal --role AcrPush --scope "$ACR"
az role assignment create --assignee-object-id "$SP" --assignee-principal-type ServicePrincipal --role Contributor --scope "$ACR"
az role assignment create --assignee-object-id "$SP" --assignee-principal-type ServicePrincipal --role Contributor --scope "$AKS"
```

Then in GitHub → Settings → Secrets and variables → Actions → **Variables**
(none of these are secret): `AZURE_CLIENT_ID` (the app id), `AZURE_TENANT_ID`,
`AZURE_SUBSCRIPTION_ID`, `AKS_RESOURCE_GROUP`. And Settings → Environments →
New environment → `production`.

`in-cluster.sh <dir> <command…>` also works from a laptop with `az` signed
in and Contributor on the cluster: `infrastructure/azure/in-cluster.sh
stage "bash infrastructure/azure/smoke-prod.sh"`.
