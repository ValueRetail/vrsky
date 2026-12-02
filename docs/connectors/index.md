# Connectors

A connector is a worker that implements one node kind in a pipeline. The kind is
set by `config.type` on the node. Sources are **consumers**, destinations are
**producers**; some types support both.

| Connector | Source | Destination | `config.type` |
|-----------|:------:|:-----------:|---------------|
| [HTTP & webhooks](http.md) | ✓ (webhook) | ✓ | `http` |
| [REST API polling](api.md) | ✓ | — | `api` |
| [Databases](database.md) | ✓ | ✓ | `database` |
| [Files](file.md) | ✓ | ✓ | `file` |
| [SFTP](sftp.md) | ✓ | ✓ | `sftp` |
| [Cloud storage](cloud-storage.md) | ✓ | ✓ | `cloud_storage` |
| [Apache Kafka](kafka.md) | ✓ | ✓ | `kafka` |
| [RabbitMQ](rabbitmq.md) | ✓ | ✓ | `rabbitmq` |
| [NATS JetStream (external)](nats.md) | ✓ | — | `nats` |
| [Published into VRSky](direct.md) | ✓ (outside publisher) | — | `direct` |
| [Salesforce](salesforce.md) | ✓ | ✓ | `salesforce` |
| [Sitoo (POS)](sitoo.md) | ✓ (poll + webhook) | ✓ | `sitoo` |
| [Front Systems (POS)](front-systems.md) | ✓ (webhook) | ✓ | `front_systems` |
| [Dynamics 365 Business Central](business-central.md) | ✓ | ✓ | `business_central` |
| [Visma.net](visma.md) | ✓ | ✓ | `visma` |
| [SAP S/4HANA](sap-s4hana.md) | ✓ | ✓ | `sap_s4hana` |
| [Brightpearl (OMS)](brightpearl.md) | ✓ (poll + webhook) | ✓ | `brightpearl` |
| [Bifrost catalogue](bifrost-catalogue.md) | — | ✓ | `bifrost_catalogue` |
| [Remote Agent](remote-agent.md) | ✓ | ✓ | `remote_agent` |
| [Tenant-to-tenant](tenant.md) | ✓ | — | `tenant` |
| [Filters & converters](filters-converters.md) | — | — | `filter` / `converter` |

## Conventions

- **Config shape** — each node carries `{ "type": "<kind>", "<kind>": { …options… } }`.
- **Credentials** — type them in the editor; at deploy they're minted into
  encrypted tenant secrets and stored as `<field>_secret_id` references (never
  plaintext). Workers resolve them at runtime.
- **Test connection** — most connectors expose a "Test connection" button that
  validates reachability/credentials before you deploy. It goes through
  `POST /api/v1/connections/test`; the pre-deploy "Show data structure" and
  "Fetch from Input" buttons go through `POST /api/v1/connector-sample/{source}`,
  and the converter's Test Transform through `POST /api/v1/converter-preview`.
  All three need the editor role. The API refuses a URL the pipeline could not
  be saved with (a private address, for example) before the connector is
  called.
- **OAuth** — HTTP, API, and Salesforce connectors can authenticate via an OAuth
  grant (`oauth_grant_id`); set providers up under Settings → OAuth providers.
- **Schema discovery** — "Discover fields" in the mapping UI goes through
  `POST /api/v1/schema-discovery/{source}`, which authenticates the request and
  forwards it to the connector that owns that source type. The workspace is
  taken from the session, so a connector always resolves stored secrets for the
  caller's own workspace.

    Connectors still serve `POST /sample-data/`, `/test-connection/` and
    (some) `/schema/` on their auxiliary port, and that is what the API
    forwards to. Since #753 they answer only a request carrying the
    management API's `WORKER_AUX_TOKEN` (header `X-Worker-Aux-Token`), and
    refuse every call when the token is not set, so they cannot be called
    from a browser or another pod. A new connector registers these routes
    with `RegisterInternalHTTPHandler`; a guard test fails if one uses plain
    `RegisterHTTPHandler`.

New connectors are built on the [connector SDK](../sdk/README.md) — see
[Build your first connector](../sdk/tutorial/first-connector.md).
