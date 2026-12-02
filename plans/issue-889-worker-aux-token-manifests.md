# #889: WORKER_AUX_TOKEN in the manifests and deploy script

Issue: ValueRetail/vrsky#889 (backlog agent item 237 on #883's branch).
Lands with or before #753 (PR #883), which makes the workers' editor
endpoints (Test Connection, sample data, schema discovery) answer only a
request carrying `X-Worker-Aux-Token` equal to `WORKER_AUX_TOKEN`, and
refuse every call when the variable is unset. Nothing in git sets it yet.

This PR stands alone: it only adds an env entry the current code ignores, so
it is safe to merge before #883, and once #883 is in it is what keeps the
editors working.

## Acceptance criteria

1. `deploy-connectors-azure.sh` has `ensure_worker_aux_secret`, modelled on
   `ensure_file_api_secret`: creates `worker-aux-token` (key `token`) in
   `vrsky-platform` once, from `openssl rand -hex 32`; never prints the
   value; never touches an existing Secret. It runs before the connector
   manifest is applied.
2. Every connector Deployment that registers an editor route
   (`/test-connection/`, `/sample-data/`, `/schema/`, through
   `RegisterHTTPHandler` today or `RegisterInternalHTTPHandler` after #883)
   gets `WORKER_AUX_TOKEN` from a `secretKeyRef` to `worker-aux-token/token`;
   no other connector does. The 16, from the code: api-, brightpearl-,
   business-central-, cloud-storage-, db-, file-, kafka-, nats-, rabbitmq-,
   salesforce-, sap-s4hana-, sftp-, sitoo-, visma-, webhook-consumer and
   db-producer. Same list as #883's `docs/operator/install.md`.
3. `infrastructure/kubernetes/management-api/deployment.yaml` gets the same
   env entry.
4. The rebuild path (`deploy-azure.sh`, which applies the management-api
   manifest before any connector deploy) creates the Secret before it
   applies that manifest.
5. Guard tests in `src/pkg/managementapi/nodeconfig_test.go` fail if an
   editor connector or management-api lacks the entry, if a non-editor
   connector gets it, if the script stops creating the Secret before the
   apply, if it prints the token, recreates an existing Secret, or creates
   one with a bad token.
6. `docs/operator/install.md` has a short operator note on the Secret.

## Where things roll (read from the repo)

- Connector path: `build-push.yml`'s deploy job and `catch-up.yml` run
  `deploy-connectors-azure.sh` in-cluster when the script or
  `connectors.yaml` changed (`affected.sh`: `connectors-manifest`). This PR
  changes both, so its merge runs the script: Secret first, then the apply
  and restart.
- Core path: the deploy job's "Roll core services by digest" runs
  `deploy-core-azure.sh`, which only does `kubectl set image` on the live
  Deployment. It never applies `management-api/deployment.yaml`, so the env
  entry added here does not reach the running management API through the
  pipeline. The manifest is applied by `deploy-azure.sh` (rebuild, via
  `deploy-vrsky-platform.sh`) or by hand.
- No workflow file needs to change: the Secret is created by a script the
  deploy job already runs.

## Decisions made without asking

- `optional: true` on every `secretKeyRef` to `worker-aux-token`. The token
  gates only the builder's editor calls; pipelines don't use it. With a
  required ref, a missing Secret leaves every editor connector (16 of the
  fleet, pipelines included) in `CreateContainerConfigError`, and the
  management API too. With optional, a pod starts and #883's code fails
  closed with a clear log line (`WORKER_AUX_TOKEN is not set: ...`) and a
  503 to the builder. Nothing opens up: the code side refuses without a
  token. This differs from `worker-file-api`, which is required because an
  unset file token there meant "allow all". Same as the existing optional
  refs (`oauth-token-service`, `smtp-credentials`, `graph-mail`). It also
  keeps the shared management-api manifest usable on the local k3d path,
  where nobody creates this Secret.
- Only the editor connectors get the token. Anything holding it can call
  every worker's editor endpoints, which resolve tenant secrets, so the
  other connectors stay without it. The script keeps the list in
  `EDITOR_CONNECTORS`; the guard test derives the list from the code and
  fails on drift either way.
- `ensure_worker_aux_secret` reads the token into a variable and checks it
  is 64 hex characters before `kubectl create`. In `--from-literal=x="$(…)"`
  a failed substitution does not stop `set -e`, so a missing openssl would
  create a Secret with an empty token that the "never rotate" rule then
  keeps forever. Whether the `az aks command invoke` runtime has openssl is
  not verified (it has no sed); if it lacks it, the script now stops with a
  clear line instead.
- `deploy-azure.sh` creates the Secret with an inline block (same name, key
  and generator) before step 4 rather than sourcing a new helper file. It
  runs on an operator's machine; four lines didn't justify a new lib.
- The live management API is not changed by any pipeline step (see above).
  The operator note gives the one-time `kubectl patch` that adds the env
  entry to the running Deployment without touching its image; applying the
  manifest file directly would also reset the image to the `ghcr.io` name
  that `deploy-core-azure.sh` says this cluster cannot pull.

## Review round 1

- Token generation no longer depends on openssl. `token-lib.sh` has
  `gen_hex_token <var>`: openssl if on PATH (its output must be 64 hex or
  the deploy stops), else `od` over `/dev/urandom`, else bash 5.1+'s
  `$SRANDOM`, else a clear failure before any create or apply. The
  in-cluster runtime is only known to have bash, curl, jq, kubectl, helm,
  awk and grep. Used by `ensure_worker_aux_secret`, `deploy-azure.sh` and
  now `ensure_file_api_secret` too (the script half of #892).
- Values go to kubectl on stdin (`--from-file=token=/dev/stdin`,
  `--from-env-file=/dev/stdin` for the two file tokens), not argv.
- The one-time management-api patch is idempotent (jsonpath + `grep -qw`
  guard) and starts with a JSON-patch `test` on the container name.
- Docs and PR say when the script runs (deploy job on a connector-manifest
  merge, Catch up with "connectors" ticked; nothing while parked) and that
  it restarts every connector.
- Tests run the connector deploy in a PATH shaped like the runtime (bash,
  awk, grep, cat, dirname, mkdir, the stub kubectl), with and without a
  fake openssl and od. The `$SRANDOM` case runs where bash is 5.1+ (CI);
  on bash 3.2 (macOS) the same case expects the clear failure instead.

## Files

- `infrastructure/azure/deploy-connectors-azure.sh`: `ensure_worker_aux_secret`,
  `EDITOR_CONNECTORS`, env entry in `emit`, call before the apply.
- `infrastructure/kubernetes/connectors/connectors.yaml`: regenerated with
  `GENERATE_ONLY=1`.
- `infrastructure/kubernetes/management-api/deployment.yaml`: env entry.
- `infrastructure/azure/deploy-azure.sh`: create the Secret before step 4.
- `src/pkg/managementapi/nodeconfig_test.go`: guard tests; the shared stub
  kubectl learns a `missing-secret-<name>` switch.
- `docs/operator/install.md`: operator note.
- `plans/backlog.md`: two findings.

## Risks

- First deploy after merge: the script creates the Secret in production and
  restarts the 16 editor connectors with the token (they already restart on
  every manifest deploy). Before #883 the code ignores it.
- The management API gets the token only after the one-time patch (or a
  rebuild). Until then, with #883 merged, editor calls are refused with a
  clear message; pipelines are unaffected.
- If openssl is missing in-cluster, the connector deploy stops before the
  apply on a cluster without the Secret. Production gets the Secret on the
  first run; if that run stops, a human creates it with the command in the
  operator note and re-runs.

## Verification

- `GENERATE_ONLY=1 bash infrastructure/azure/deploy-connectors-azure.sh`,
  committed manifest equals the render (`TestPollingConsumersRecreate`).
- `go test -count=1 ./pkg/managementapi/ -run 'WorkerAux|PollingConsumers|InClusterScripts|Connector'`,
  then the whole package; `go build`, `go vet`, `golangci-lint run`.
- `bash -n` on both scripts; shellcheck if present.
- Mutation: drop one connector from `EDITOR_CONNECTORS`, drop the
  management-api entry, move the call after the apply, echo the token;
  each must fail a test.
