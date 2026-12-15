# Refuse a webhook client CA until the mTLS edge is rolled out (#839)

The rollout of #796 (DNS for `mtls.vrsky.valueretail.no`, the edge
certificates, the CA bundle, the Ingress) is parked until a tenant needs
inbound mTLS (decided 2026-11-10). Until then a Webhook (HTTP) source with
`tls.client_ca_secret_id` saves, starts and answers 401 to every request
on the public host, with no explanation. This closes that trap.

## Acceptance criteria

1. A management API flag says whether client certificates on webhooks can
   be reached on this deployment: `WEBHOOK_MTLS_ENABLED`, on only when it
   is exactly `true` (the `OIDC_SSO_ENABLED` rule), logged once at boot.
   Off in `infrastructure/kubernetes/management-api/deployment.yaml`
   (written out as `"false"`), on in `docker-compose.yml`, on in tests
   that need it.
2. While it is off, saving (create, update) or starting a pipeline whose
   Webhook (HTTP) source has a client CA answers 400 with "client
   certificates for webhooks are not available on the hosted service yet;
   remove the client CA and use an HMAC signature (http.signature)
   instead". That is the issue's text plus "remove the client CA and": a
   signature next to the client CA is still refused. Save gives
   `DAGValidationError`, start gives `NodeConfigError`, both with the
   message in `details.errors`. A connection refused at start stays
   stopped.
3. With the flag on, nothing changes.
4. A table test in `src/pkg/managementapi` covers flag on and off, on
   create, update and start, through the handlers.
5. Builder: there is no client-CA field (#798 is open), so nothing to
   hide. The webhook source panel shows the same note statically.
6. Docs: `docs/connectors/http.md` (Mutual TLS) and
   `docs/operator/webhook-mtls.md` say the edge is off until rolled out
   and how to turn it on; turning the flag on is a rollout step. Human
   backlog item 13 names the step too.

## What counts as a client CA

The webhook consumer requires a client certificate when the resolved node
config has a non-empty `tls.client_ca` (`extractClientCA`). That value
comes from `tls.client_ca_secret_id` (the editor's form, resolved by
`crypto.ResolveNodeSecrets`) or from a PEM written into `tls.client_ca`.
Both are refused. Keys match without regard to case, as encoding/json and
the resolver read them. Only consumer nodes of type `http`: a producer's
`tls.client_ca` is the server CA it trusts, unrelated.

## Where

- `src/pkg/managementapi/webhook_mtls.go` (new): the env name, the
  message, `WebhookMTLSFromEnv`, `validateWebhookClientCA`.
- `src/pkg/managementapi/validator.go`: a field on `Validator` with a
  setter; `ValidateDAG` (save) calls the check.
- `src/pkg/managementapi/nodeconfig.go`: `ValidateNodeConfigs` (start)
  calls it.
- `src/cmd/management-api/main.go`: sets the flag from the env.
- `src/pkg/managementapi/webhook_mtls_test.go` (new): the table test, the
  env parsing, the key spellings.
- `src/pkg/managementapi/webhook_mtls_edge_guard_test.go`: the manifest
  writes the flag as `"false"`, Compose as `"true"`.
- `infrastructure/kubernetes/management-api/deployment.yaml`,
  `docker-compose.yml`.
- `ui/src/components/Pipeline/WebhookSignatureConfig.tsx` and a test.
- Docs above, `plans/backlog.md` (human item 13).

No endpoint changes, so no OpenAPI registry change.

## Decisions

- **Name `WEBHOOK_MTLS_ENABLED`**, not `VRSKY_WEBHOOK_MTLS_EDGE`. The
  management API's other on/off feature switch is `OIDC_SSO_ENABLED`
  (exactly `true`, logged at boot), and the webhook consumer's own env is
  `WEBHOOK_*`/`WORKER_*`. "Edge" would be wrong in Compose, where mTLS is
  the consumer's direct TLS port, not the ingress.
- **Explicit `"false"` in the manifest.** `OIDC_SSO_ENABLED` is left
  unset, but this flag has a rollout step that flips it, and a rebuild
  with `deploy-azure.sh` applies this file. A written-out `"false"` with a
  comment pointing at the rollout is the line to change. A guard test
  pins it, so turning it on is a deliberate change in the rollout PR.
  The deploy job rolls the management API by image only and never applies
  this file, so the running API won't have the variable after the merge.
  Unset also means off, so no hand step is needed and the refusal starts
  with the new image.
- **Existing connections are refused at start** with the same 400, the
  pattern of #945/#967 (checked in `ValidateNodeConfigs`, the connection
  stays stopped). A connection already running keeps running: nothing
  here stops it, and the workers restore running pipelines without the
  management API. It answered 401 to everything anyway. Saving such a
  connection (a rename included) is refused until the client CA is
  removed, as every save check does.
- **Builder note is static.** The field doesn't exist, and the UI has no
  general capabilities endpoint (only per-feature ones such as
  `/api/v1/auth/oidc/status`). A new endpoint is outside this change's
  scope. The note says "on the hosted service", which is true wherever
  the builder runs against it; #798 adds the field and should gate it on
  the flag then.

## Risks

- Production may already hold a connection with a client CA. It can't
  be queried from here. The operator check (read-only) is in the PR and
  in `docs/operator/webhook-mtls.md`.
- `resumeBillingStoppedPipelines` doesn't run `ValidateNodeConfigs`. In
  production (`ORCHESTRATOR_MODE=k8s`) the orchestrator's `StartPipeline`
  runs `ValidateDAG` with the same validator, so a client-CA pipeline
  stays stopped when a workspace is reactivated, but the reason only
  reaches the API log. Not changed; backlog 285.
- The builder shows only the top-level `message` of a refusal, not
  `details.errors`, so this reason doesn't reach a builder user yet
  (#964).

## Verification

From `src/`: `gofmt -l .`, `go build ./...`, `go vet ./...`,
`GOTOOLCHAIN=go1.26.3 golangci-lint run`,
`go test -race -count=1 ./pkg/managementapi/...`, `go test ./...`,
`make lint-tenant`, `make lint-connector`. UI: `npx tsc -b`,
`npm run lint`, `npm run build`, `npx vitest run --coverage`. Mutation:
remove the check from save, from start, and flip the env rule; list the
tests that fail.
