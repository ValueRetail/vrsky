# Connector editor calls go through the API, and workers take them only from it (#753)

No open questions. Auth and tenant isolation: the PR carries
`agent:needs-human` and `security`, and needs an operator step before it is
merged (below).

## Goal

The pipeline builder's editors call worker aux ports straight from the
browser: two Test Connection buttons (`localhost:9300`, `localhost:9500`),
about 30 sample-data fetches (`localhost:92x0`, `93x0`, `9800`) and the
converter preview (`localhost:9600`). None of that works from the production
UI. The workers' `/test-connection/`, `/sample-data/` and `/schema/`
handlers have no auth, send CORS `*`, resolve stored secrets for any
`tenant_id` in the body and dial any host, and any pod in the cluster can
reach them.

## What the manifests say (read-only)

- The aux ports (9100-9900) are only on ClusterIP Services in
  `infrastructure/kubernetes/connectors/connectors.yaml`. No LoadBalancer or
  NodePort exposes them.
- The only Ingress paths to connector Services are `/webhook`
  (webhook-consumer:9100), the Sitoo, Front Systems and Brightpearl
  `/…/events` webhook ports, and `/agent`. `/test-connection/`,
  `/sample-data/`, `/schema/` and `/preview/` are on none of them.
- So the gap is in-cluster only: anything running in the cluster could call
  a worker with another tenant's `tenant_id`.

## Acceptance criteria

1. Every Test Connection, sample fetch and converter preview in `ui/src`
   goes through the management API with the session (`apiClient`). No
   `localhost:9x00` is left in `ui/src` outside dev-only code (the tunnel
   control base and `config/env.ts`, both gated on dev).
2. The API reaches workers through `workerAddrTemplate()` (as #844 did for
   NATS); the bare compose defaults and the `TEST_URL_*` variables are gone.
3. The API sets `tenant_id` from the session on every body it forwards, so
   tenant A cannot make a worker resolve tenant B's secret id.
4. The API refuses a draft whose URLs break the `pkg/safeurl` /
   `pkg/connectorurl` rules (the same checks as save and start) before any
   worker sees it.
5. Workers answer `/test-connection/`, `/sample-data/` and `/schema/` only
   when the request carries the shared internal token; without it they
   answer 401, and with no token configured they refuse every call (503)
   and log an error at start. CORS `*` is gone from those handlers.
6. db-consumer's test-connection, sample-data and schema handlers (and
   db-producer's test-connection) answer 400 `host required` for an empty
   host instead of letting lib/pq dial the pod's own :5432.
7. Tests: API auth (route needs the editor role), tenant override, refused
   private address, worker address from the template, token sent; worker
   middleware refuses missing/wrong/unset token; a guard test that every
   worker registers those three paths through the token check; db-consumer
   empty host; vitest for the editors calling the API and a guard for
   `localhost:9x00`. Mutation run on the token check.
8. Docs: operator page for the new secret, `docs/SECURITY.md`, the
   connector index, OpenAPI registry for the two new routes.

## Decisions

(a) Mechanism: a shared token, `WORKER_AUX_TOKEN`, sent by the API in
`X-Worker-Aux-Token` and checked with `crypto/subtle.ConstantTimeCompare`.
This copies the repo's existing service-to-service pattern (the
`X-Service-Token` that workers send the API for OAuth tokens,
`FILE_PRODUCER_AUTH_TOKEN` for `/files`), so there is one way of doing it.
I did not reuse `OAUTH_TOKEN_SERVICE_SECRET`: only four workers have it, it
authorises the other direction (worker to API) and grants every tenant's
OAuth access tokens, and a separate secret can be rotated on its own. A
NetworkPolicy would be defence in depth but is a manifest change; it goes
into the backlog, not this PR. mTLS between pods would need a CA and
certificates per worker, which is much more than this needs.

(b) Fail closed. A worker with no `WORKER_AUX_TOKEN` refuses every editor
call with 503 and logs one error at start naming the variable. The API with
no token answers `ok:false` with a message naming the variable and never
calls the worker. There is no "open in dev" mode; docker-compose sets a dev
default the way it does for `OAUTH_TOKEN_SERVICE_SECRET`.

(c) Where the check lives: a new package `pkg/workerauth` (env name,
header, `Require` middleware, `Set` for the client side), used by the SDK
and the API. The SDK gets `RegisterInternalHTTPHandler(pattern, h)`, which
wraps `h` in `workerauth.Require`; workers register `/test-connection/`,
`/sample-data/` and `/schema/` through it. Explicit per route, because the
same aux port also serves `/webhook/` (public through the Ingress),
`/upload/` and `/files` (their own tokens), and the SSE `/events/`.
`RegisterHTTPHandler` is unchanged, so this adds to the SDK and breaks
nothing. A guard test reads `src/cmd/*/` and fails if any of the three
paths is registered with plain `RegisterHTTPHandler`.

(d) webhook-consumer's `/sample-data/{connection}` returns a connection's
last webhook payload with no tenant check. Nothing calls it (the UI reads
`/api/v1/connections/{id}/sample-data`), so it goes behind the token too.

(e) Not in this PR: `/events/` (SSE, already proxied with a tenant check by
`worker_events_proxy.go`) and data-converter's `/preview/` (no credentials,
no outbound calls). Both would take the same token later; backlog item.

(f) Sample data gets its own route, `POST /api/v1/connector-sample/{source}`,
next to `POST /api/v1/schema-discovery/{source}`. Both use one forwarding
function. They differ only for `database` and `salesforce`, where discovery
asks `/schema/` and the sample asks `/sample-data/`. Editor role, like
discovery. The converter preview gets `POST /api/v1/converter-preview`,
forwarded to data-converter's `/preview/` (editor role).

(g) Worker auth failures are not passed through as 401: the UI treats a 401
as an expired session. The proxies answer 502 with the worker's message.

(h) The two DB editors keep their own Test button (the source editor turns
the returned table list into a table picker, which the shared
`TestConnectionButton` cannot do) and post the draft to
`/api/v1/connections/test` through a small helper, `testDraftConnection`,
next to `fetchConnectorSample` and `previewConversion` in
`ui/src/components/Pipeline/connectorSample.ts`. The bodies no longer send
`tenant_id`; the API sets it.

(i) URL rules: the draft check reuses the save-time checks in
`nodeconfig.go` (`validateConnectorURLs`, the API source's endpoint URLs,
Sitoo and Visma base URLs). Hosts for Postgres, SFTP, Kafka and RabbitMQ
have no private-address rule anywhere in the code today; adding one changes
what a saved pipeline may do, so it is a backlog item, not part of this PR.

(j) db-producer's test-connection had the same empty-host behaviour as
db-consumer's; it gets the same 400, since it is one line and the same bug.

## Operator step before merge

Production refuses every Test Connection, sample fetch and schema discovery
until this is done (that is the fail-closed part):

1. Create the secret once:
   `kubectl -n vrsky-platform create secret generic worker-aux-token --from-literal=token="$(openssl rand -hex 32)"`
2. Add to the management-api Deployment and to every connector Deployment
   that serves editor calls (db-consumer, db-producer, sftp-consumer,
   kafka-consumer, rabbitmq-consumer, nats-consumer, cloud-storage-consumer,
   file-consumer, api-consumer, salesforce-consumer, sitoo-consumer,
   business-central-consumer, visma-consumer, brightpearl-consumer,
   sap-s4hana-consumer, webhook-consumer):

   ```yaml
   - name: WORKER_AUX_TOKEN
     valueFrom:
       secretKeyRef:
         name: worker-aux-token
         key: token
   ```

The full steps are in `docs/operator/install.md`. Done by hand, the token
lives only in the cluster; backlog item 237 puts the Secret and the
`secretKeyRef`s into `deploy-connectors-azure.sh` and the manifests (the
`worker-file-api` pattern). This PR may not touch `infrastructure/`, so
that is a separate `agent:needs-human` PR, which should land with or
before this one.

(k) Out of scope, filed in `plans/backlog.md`: the NetworkPolicy (233),
the token on `/events/` and `/preview/` (234), a private-address rule for
Postgres/SFTP/Kafka/RabbitMQ hosts (235), the DB editor endpoints not
resolving `password_secret_id` (236), the token in the manifests (237) and
webhook-consumer's open `/tunnel/` routes (238), filed as #884-#889, and
salesforce-producer's own `instance_url` check (239). The operator step is
human item 15.

(l) The database editors moved from `PropertyEditor.tsx` to
`DatabaseConfigEditors.tsx` unchanged apart from the Test Connection call.
A test that renders `PropertyEditor` pulls its 4000 lines into coverage and
drops the global numbers below the thresholds; the moved editors can be
rendered on their own.

(m) After review: a worker's answer over the cap is refused with 502
instead of being cut into broken JSON under a 200, and samples get a 4 MiB
cap (file samples are up to 256 KB of file, JSON-escaped; discovery keeps
256 KiB). The API source's flat sample body is checked with its `path` and
`params`, since a full URL in `path` replaces `base_url`. Every key that
`encoding/json` would read as `tenant_id` (any case) is dropped before the
session's is set, rather than relying on key order.

(n) Second review round:

- Salesforce `instance_url` had no URL rule anywhere. salesforce-consumer
  sent the tenant's bearer token to whatever host the body named and quoted
  the answer in its error. The code has no allowlist to reuse: pkg/oauth
  only knows the login hosts. So `connectorurl.Salesforce` is new. It
  requires an https origin (no path, user name, query or fragment) on a
  host under `salesforce.com` or `force.com`. That covers My Domain
  (`example.my.salesforce.com`, and the sandbox, develop, scratch, demo,
  patch and trailblaze forms under `my.salesforce.com`), legacy instance
  hosts (`na1.salesforce.com`) and Lightning (`example.lightning.force.com`).
  Government Cloud and the Alibaba-hosted orgs use other domains and are
  left out until someone needs them. `ALLOW_PRIVATE_UPSTREAMS` also admits
  a literal IP or localhost, so a local mock works in tests and compose.
  The API applies the rule at start, for both Salesforce connectors, and
  on every editor call. salesforce-consumer applies it at start and before
  every request, so a nextRecordsUrl appended to it is covered too. Its
  error for a non-2xx answer is now the status plus Salesforce's
  `errorCode` (checked against `^[A-Z][A-Z0-9_]{0,63}$`), never the body.
  salesforce-producer gets no worker-side check here: a refused URL there
  is a delivery decision (backlog 239).
- The clients that call workers no longer follow redirects. net/http would
  forward `X-Worker-Aux-Token` to the new location.
- The URL rules read settings in any case, as the connectors' JSON decoding
  does, and refuse a setting spelled twice. `foldedBlock` and `jsonFold`
  mirror encoding/json's key folding.
- The guard test walks `src/cmd` recursively. It matches `HandleFunc` and
  `Handle` as well as the SDK calls, with or without the trailing slash,
  through package constants, and pins the count at 23.
- A warning is logged at start when `WORKER_AUX_TOKEN` is the compose dev
  value: by the API, and once per worker through `Require`.

## Packages and directories

- `src/pkg/workerauth` (new), `src/pkg/sdk/base.go`
- `src/pkg/managementapi`: `connection_test_endpoint.go`,
  `schema_discovery_proxy.go`, `handler.go`, `openapi_registry.go`, and
  `worker_editor_calls.go` (new: tenant override, draft URL check, refusal
  mapping)
- `src/cmd/*-consumer`, `src/cmd/db-producer`: registration and CORS lines
- `src/cmd/management-api`: start-up warning
- `ui/src/components/Pipeline/PropertyEditor.tsx`, new
  `connectorSample.ts`, tests
- `docker-compose.yml` (dev default), docs, `plans/backlog.md`

## Risks

- Merging before the operator step turns editor calls off in production.
  Schema discovery works there today and would stop until the secret is set.
- The API's draft URL check refuses literal private addresses unless
  `ALLOW_PRIVATE_UPSTREAMS` is set on the API, as saving does.

## Verification

`go build`, `go vet`, `golangci-lint`, `go test -race` on the touched
packages, `make lint-tenant`, `make lint-connector`; UI `tsc -b`, lint,
build, vitest with coverage. Mutation: make `Require` pass a wrong token,
confirm the tests fail, restore.
