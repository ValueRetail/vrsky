# Plans and billing

VRSky is open to sign up and not free to keep using. This page is how that
works day to day. The design is `plans/paid-plans.md`.

## The flow

1. **Sign-up** creates a workspace on the **trial** plan with a 14-day clock
   (`tenants.trial_ends_at`). A banner counts down.
2. **The trial ends.** The billing sweep (hourly, one API replica at a time)
   marks the workspace **suspended**, stops its running pipelines and
   remembers which, writes a connection event per pipeline, and raises a
   `TrialExpired` alert to the platform notification targets — Teams, if one
   is flagged *platform*. The banner turns red. Configuration, secrets and
   history are untouched; reading and editing keep working. Starting or
   creating a pipeline, data ingest and connection requests answer
   `402 PlanRequired`.
3. **The customer asks.** Settings → Plan → *Request the Paid plan* (or
   Enterprise), with a message. One open request per workspace. You get a
   `PlanRequested` alert with the workspace, owner email and message.
4. **You invoice, then activate** under Platform → Workspaces: pick the plan,
   Save. That copies the tier's limits into the workspace's quotas, sets the
   billing status, closes the request, and starts the pipelines the
   suspension stopped. Pipelines the customer had stopped themselves stay
   stopped.

Payments are outside the product; there is no card entry and no Stripe.

## The tiers

`plan_limits` holds them; 0 means unlimited. Change a tier with one UPDATE —
workspaces already on it keep their copied limits until the plan is set again.

| Plan | Integrations | Throughput | Storage | Messages/month (shown, not enforced) |
|---|---|---|---|---|
| trial | 2 | 25 msg/s | 1 GiB | 100 k |
| paid | 20 | 200 msg/s | 100 GiB | 10 M |
| enterprise | unlimited | unlimited | unlimited | — |

Workspaces that existed before paid plans shipped were grandfathered as
**paid** by the migration.

## Being the operator

`PLATFORM_OPERATORS` on the management API is a comma-separated list of user
emails. Those users see Platform → Workspaces and may call the `/api/v1/platform/*`
routes and the two legacy writes (`PUT …/quotas`, `PUT …/plan`). Nobody else
can, whatever their workspace role — an owner can no longer raise their own
limits. An empty list means nobody can.

Adding an operator takes two steps: change the running deployment, and
change the manifest in a PR so the two don't drift.

First read the live list. The new value replaces it, so it has to name
everyone who should stay an operator:

```bash
kubectl -n vrsky-platform get deploy vrsky-management-api \
  -o jsonpath='{.spec.template.spec.containers[?(@.name=="management-api")].env[?(@.name=="PLATFORM_OPERATORS")].value}{"\n"}'
kubectl -n vrsky-platform set env deploy/vrsky-management-api -c management-api \
  PLATFORM_OPERATORS=first@example.com,second@example.com
kubectl -n vrsky-platform rollout status deploy/vrsky-management-api
```

`set env` rolls the API with the image it already runs. The new operator
reloads the page to see Platform → Workspaces.

Then open a PR that puts the same list in
`infrastructure/kubernetes/management-api/deployment.yaml`. Merging it does
not change the live value: the deploy job, Catch up and
`deploy-core-azure.sh` only set the image. The file's list does replace the
live one whenever the file is applied, even if the file hasn't changed since
the last apply. The scripts that apply it are
`infrastructure/azure/deploy-azure.sh` and the `deploy-vrsky-platform.sh` it
wraps, which build a new cluster and must not be run on production (see the
[Deployment guide](../DEPLOYMENT_GUIDE.md)). If the manifest was never
updated, the operators you added are gone after such a rebuild. A test keeps
the file's list non-empty.

Don't `kubectl apply -f` the manifest file for this: it names the `ghcr.io`
image, which this cluster can't pull, so the new pod ends up in
`ImagePullBackOff` and the rollout hangs
([install](install.md) has the same warning).

### Extending a trial

Platform → Workspaces → plan **Trial**, pick a new end date, Save. A
suspended workspace comes back the same way.

### Overriding one workspace's limits

Settings → Usage & quotas shows the quota form to operators only. Changes are
audited (`quota.update`). Setting the plan again resets them to the tier.

## Where to look

- `kubectl logs deploy/vrsky-management-api | grep "billing"` — suspensions
  ("workspace suspended", with the pipeline count) and failures.
- Audit log: `plan.request` (in the workspace's log, with the owner who
  asked as actor), `platform.plan.set`. The operator's plan and quota
  changes (`platform.plan.set`, `tenant.plan.update`, `quota.update`) are
  filed in the changed workspace's own log with the operator as actor, not
  in the operator's selected workspace, and whether or not one is selected.
  A refused call to these routes by a non-operator is not logged anywhere.
- Connection events: `stopped` with `reason: trial ended`; `started` with
  `reason: plan activated`.
- Alerts `PlanRequested` and `TrialExpired` go to platform targets only.
