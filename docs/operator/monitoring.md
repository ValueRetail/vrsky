# Monitoring

VRSky emits metrics (Prometheus), traces (OpenTelemetry → Tempo), and structured
logs (JSON → Loki). All three are provisioned in Grafana
(`http://localhost:3001` locally).

## Metrics (Prometheus)

Scraped from every worker's `/metrics` (port 8080) and the management API
(`:3000/metrics`). Key series:

- `vrsky_messages_published_total{tenant_id}` — throughput per tenant
- `vrsky_connection_deploys_total{tenant_id}` — deploys per tenant
- `vrsky_dlq_messages_total` — dead-lettered messages
- `vrsky_messages_dropped_total{connector,reason}` — messages acked without
  being delivered and not kept: `reason` is `permanent` (`sdk.Permanent`) or
  `unparseable_envelope`. No alert yet; a dropped message has no replay
- `vrsky_dlq_publish_failed_total{pipeline_id,worker}` — messages whose last
  delivery failed and whose copy to the DLQ failed too (the sixth delivery);
  they stay only in `VRSKY_DATA`. `connector` is added by the PodMonitor.
  `DLQCopyFailed` fires on any increase, and on a new series already above
  0; recovery is in
  [troubleshooting](troubleshooting.md#a-message-that-could-not-be-dead-lettered)
- `vrsky_message_processing_seconds` — processing latency histogram
- `vrsky_retailhero_report_conflicts_total{connector,exported_connector}` —
  409 answers Retailhero gave to Bifrost catalogue reports (a lost or
  replaced Bifrost report log). It counts answers, so a report sent again
  and refused again counts twice. `connector` is the pod's app label
  (`vrsky-bifrost-catalogue-producer`) from the `vrsky-connectors`
  PodMonitor; the worker's own label, `bifrost-catalogue-producer`, comes
  out as `exported_connector`. `RetailheroReportConflict` fires on any
  increase, and on a new series that is already above 0 (409s handled
  before the pod's first scrape); what to do is on the
  [Bifrost catalogue page](../connectors/bifrost-catalogue.md#when-retailhero-answers-409)
- `vrsky_mgmtapi_http_request_duration_seconds`, `..._requests_total` — API SLIs
- `vrsky_tls_cert_expiry_timestamp_seconds{path}` — cert-expiry gauge
- `webhook_signature_failures_total`, `webhook_client_cert_failures_total` — auth rejections

Alert rules + Alertmanager routing live in `infrastructure/prometheus-rules.yml`
and feed the per-tenant notification targets (#84). The deploy job's smoke
check fails on the same rules (the `vrsky-*` groups, above `info`) and on
anything `critical`; stock warnings such as `KubeClientErrors` reach Teams
as before but do not turn a rollout red (`infrastructure/azure/smoke-alerts.sh`).

**Who watches the monitoring.** Every alert goes Prometheus → Alertmanager
→ management-api → Teams, so a dead Prometheus looks like a quiet day. The
**Production check** workflow (every half hour while the cluster runs)
asks Prometheus whether the chart's always-firing `Watchdog` is firing and
Alertmanager whether it holds it (`infrastructure/azure/monitoring-alive.sh`);
a miss fails the run and the CI failure alert opens the issue "CI red on
main: Production check", closed again by the next green run. A parked
cluster raises nothing. The webhook and the Teams target are not
exercised; `/readyz` in the smoke check and `MgmtAPIErrorRate` cover the
API.

## Postgres server certificate

Every service connects to Postgres with `sslmode=verify-full`, so an expired
server certificate stops all of them at once (#453). cert-manager renews it 90
days before the end (`infrastructure/kubernetes/postgresql/tls.yaml`). Two
alerts watch that it does (#729):

| Alert | Fires when | Severity |
|---|---|---|
| `PostgresCertExpiring` | under 14 days left, for an hour | warning |
| `PostgresCertExpiring` | under 3 days left (or expired), for 10 minutes; replaces the warning | critical |
| `PostgresCertMetricsAbsent` | no expiry metric for the certificate for an hour, so the alert above cannot fire | warning |

They read `certmanager_certificate_expiration_timestamp_seconds{namespace="vrsky-database", name="postgresql-tls"}`,
which the PodMonitor `cert-manager` (`infrastructure/kubernetes/monitoring/podmonitors.yaml`)
scrapes from the cert-manager controller (port `http-metrics`, 9402). It uses
`honorLabels`, so `namespace` is the Certificate's; without it the label would
arrive as `exported_namespace`. The labels and port are the ones the v1.13.3
chart that `install-cert-manager.sh` pins renders; `TestCertManagerPodMonitor`
fails when that version changes, as a reminder to check them.

The metric is cert-manager's view of the Secret. Postgres serves the copy it
made when it last started, so a renewed Secret with a Postgres that has not
restarted since is not this alert's to catch: `postgres-tls.sh check` says
"Postgres has an OLDER certificate" and a restart fixes it. Production
restarts it at every cluster start.

When `PostgresCertExpiring` fires: `kubectl describe certificate postgresql-tls -n vrsky-database`
and the cert-manager logs say why the renewal fails. After it renews, restart
Postgres (`kubectl rollout restart statefulset/postgresql -n vrsky-database`,
a minute or more without a database).

When `PostgresCertMetricsAbsent` fires: in Prometheus (Status → Targets) the
`podMonitor/vrsky-monitoring/cert-manager` target should be up. If there is
none, compare the controller pod's labels and ports with the PodMonitor:
`kubectl get pods -n cert-manager -l app.kubernetes.io/component=controller --show-labels`.

Both are in the `vrsky-platform` group, so while one fires the deploy's smoke
check fails too, like `CertExpirySoon`.

## Traces (Tempo)

Each message is a trace spanning consumer → producer (and the external call).
Explore → Tempo → Search, or click a trace ID in a log line. See
[Tracing](../TRACING.md) for sampling configuration.

## Logs (Loki)

Structured JSON logs with `service`, `tenant_id`, `connection_id`, `level`
promoted to labels. Example query: `{service="http-producer"} | level="error"`.
See [Observability](../OBSERVABILITY.md).

## Health & readiness

Every service serves `/healthz` (liveness) and `/readyz` (readiness — reports
NATS + DB and flips to not-ready during graceful drain). Wire these into your
orchestrator's probes.

## Usage & billing

Per-tenant message/deploy/storage usage is rolled up daily and shown under
**Settings → Usage & quotas**, exportable as CSV for invoicing (#92).

## CPU requests versus use

A request is what the scheduler *reserves* for a pod, not what the pod may
use; limits cap use. On 2026-10-14 the production nodes were 81% reserved
and 2% busy, because every request had been set by guess. They were then
sized at twice each workload's 7-day peak (`plans/cpu-request-headroom.md`),
limits untouched, and two guards keep it that way:

- `NodeCPURequestsHigh` fires when a node's reservations exceed 85% of its
  allocatable CPU for an hour. The fix is to right-size the biggest
  requests on that node (`kubectl describe node` lists them); a third node
  is the answer only when *use* is high too (`kubectl top nodes`).
- `TestCPURequestsStayWithinBudget` fails the build when the requests in
  the repo's manifests add up to more than 2000m, naming the largest.

The AKS add-ons (Container Insights, metrics-server, Azure Policy, CoreDNS)
reserve about 1.4 cores between them and are Azure's to size.

## Grafana restarts on every upgrade

Grafana's data disk attaches to one node at a time, so its Deployment uses
the `Recreate` strategy: the old pod stops before the new one starts, and
Grafana is away for a few seconds during `install-monitoring.sh`. (With a
rolling update the new pod could land on the other node and hang on
"Multi-Attach error" until someone scaled the Deployment to zero and back.)

