# SAP S/4HANA

The SAP connector (`sap_s4hana`) integrates with [SAP S/4HANA](https://api.sap.com/products/SAPS4HANACloud/apis/ODATA)
OData APIs — S/4HANA Cloud (public and private edition) and on-premise S/4HANA
via an exposed OData gateway. It speaks both **OData v2** (the majority of
`API_*` services, the default) and **OData v4**, and supports Basic
authentication with a communication user or OAuth 2.0 client credentials.

> **Authentication — two modes, selected with `auth_type`.**
>
> **`basic` (default)** — an S/4HANA Cloud *communication user*, created through
> a Communication Arrangement for the API you intend to use:
>
> - `username` — the communication user.
> - `password_secret_id` — a secrets-vault reference to its password.
>
> **`oauth2`** — client credentials against the SAP OAuth token endpoint:
>
> - `client_id`
> - `client_secret_secret_id`
> - `token_url` — optional; defaults to `https://{host}/sap/bc/sec/oauth2/token`.
> - `scope` — optional.
>
> `sap_client` (the mandt, e.g. `100`) is optional and, when set, is sent as the
> `sap-client` query parameter — normally needed only for on-premise systems.

## Addressing a service

A node targets one OData **entity set** inside one **service**:

- `host` — e.g. `my347623.s4hana.ondemand.com`: a host name, optionally with
  `:port`, and nothing else (no scheme, path or user name).
- `service` — the OData service, e.g. `API_SALES_ORDER_SRV`.
- `entity_set` — the entity set within it, e.g. `A_SalesOrder`.
- `odata_version` — `v2` (default) or `v4`.

For on-premise gateways or non-standard routes, set `api_base_url` to the full
service root instead of `host` + `service`; `entity_set` is appended to it.
Both are checked before anything is called; see
[Which addresses it will call](#which-addresses-it-will-call).

## As a source (consumer)

A consumer node polls the entity set on `poll_interval_seconds`, follows the
version-appropriate pagination cursor (`d.__next` on v2, `@odata.nextLink` on
v4 — both opaque `$skiptoken` cursors), and emits each page as a JSON-array
message. The connector requests JSON explicitly, since OData v2 services return
Atom/XML by default.

A poll follows at most 10 000 pages. If the service is still returning next
links after that, the poll stops with a warning that names the connection and
the cap. The pages already read stay published; the records past the cap
are not read. Use `filter` to narrow the read.

- `filter` — optional OData `$filter`, e.g. `LastChangeDate gt datetime'2026-01-01T00:00:00'`.
- `poll_interval_seconds` — poll cadence.

```json
{
  "type": "sap_s4hana",
  "sap_s4hana": {
    "host": "my347623.s4hana.ondemand.com",
    "service": "API_SALES_ORDER_SRV",
    "entity_set": "A_SalesOrder",
    "odata_version": "v2",
    "auth_type": "basic",
    "username": "COMM_USER",
    "password_secret_id": "<secret-uuid>",
    "filter": "SalesOrderType eq 'OR'",
    "poll_interval_seconds": 300
  }
}
```

**Live schema preview** — the consumer serves `POST /sample-data/` on its
auxiliary HTTP port (9290 in dev compose). The builder reaches it through
`POST /api/v1/schema-discovery/sap_s4hana` rather than calling the port
directly, so the request is authenticated and the workspace comes from the
session. The endpoint exists so the pipeline builder can show the
real record shape *before* the connection is deployed. See
[schema discovery](index.md#conventions).

## As a destination (producer)

A producer node writes each message to the entity set (create with `POST`,
update with `PATCH`).
The producer writes only what its predecessor in the pipeline sends: with a
converter or filter in front, the source's raw copy (which every node sees)
is skipped and the converted one is written (#965).

- `method` — `POST` (default) or `PATCH`.

SAP's OData gateway requires **CSRF protection** on writes: before each write
the producer fetches a token with `X-CSRF-Token: Fetch`, then sends the write
with that token. If SAP answers `403` with `X-CSRF-Token: Required` — the token
or session expired — the producer re-fetches once and retries transparently.

Each delivery runs in an SAP session of its own: the session cookies SAP sets
on the fetch (`SAP_SESSIONID_*`, `MYSAPSSO2`) are kept only for that
delivery's fetch, write and OAuth2 token call, then dropped. Two connections,
or two tenants, writing to the same SAP host never send each other's session
(#682).

When a delivery ends, success or failure, the producer logs that session off
with `GET /sap/public/bc/icf/logoff` on the service's own host (with
`sap-client` when set), sending only the session cookie. This keeps sessions
from piling up per technical user until SAP's idle timeout (#736). It is
best-effort: it waits at most 5 seconds, it is skipped when SAP set no
`SAP_SESSIONID_*` cookie, and an error or a `404` (a gateway without the ICF
logoff service) is logged at debug level and never changes the delivery's
result. There is no setting for it.

```json
{
  "type": "sap_s4hana",
  "sap_s4hana": {
    "host": "my347623.s4hana.ondemand.com",
    "service": "API_SALES_ORDER_SRV",
    "entity_set": "A_SalesOrder",
    "auth_type": "oauth2",
    "client_id": "<client-id>",
    "client_secret_secret_id": "<secret-uuid>",
    "method": "POST"
  }
}
```

Delivery failures are classified for correct retry behaviour: `2xx` acks; `429`
and `503`/`5xx`/network errors retry with backoff and go to the DLQ once the
retries are used up. A `401`/`403` and an incomplete node config go to the DLQ
on the first attempt, with the error in `X-Vrsky-Last-Error` (#827). That
covers the CSRF token fetch, where a rejected login shows up first
(`csrf fetch auth 401`), and the write. A `403` that still asks for a CSRF
token after the one re-fetch is different: the fetch with the same credential
just worked, so it is retried, then goes to the DLQ. The usual cause is SAP
app servers behind a web dispatcher or load balancer without session affinity,
so the fetch and the write land on different servers; a retry opens a new
session. If those messages keep reaching the DLQ, check the affinity. With `oauth2` the token is fetched for every delivery, so
a `401` was given to a fresh token and is not retried with another.
Fix the node, wait 5 minutes (workers keep a connection's config that
long), then retry the messages from the DLQ.
A `401`/`403` that says the API is throttling (a `Retry-After` header,
`X-RateLimit-Remaining: 0`, or `rateLimitExceeded` in a `403`'s body) is
retried after the wait it asks for, then goes to the DLQ.
Any other non-`2xx` on the token fetch is retried and dead-lettered like a
network error. Other `4xx` answers to the write are permanent: the message is
acked and dropped (the error is logged), not retried and not dead-lettered.
So is a payload that is not JSON.
An address the connector refuses (below) is
retried like a network error and then goes to the DLQ with its payload, so it
can be replayed once the node is fixed. Its error says the address was refused
but not which address a name resolved to.

### One SAP S/4HANA destination per pipeline

A pipeline can have one SAP S/4HANA destination node. The SAP S/4HANA API creates
records and mostly does not tell a repeat from a new one, so VRSky does not
fan a message out to two SAP S/4HANA nodes: a retry after one of them failed
could write it twice to the other (#945). To write to two SAP S/4HANA systems or
resources, build a pipeline for each. Before #945 the second node silently
got nothing.

The builder flags a second SAP S/4HANA output on Deploy, and starting a pipeline
with two is refused with the reason (`NodeConfigError`). A pipeline already
running with two sends each message to the DLQ on its first attempt, with
nothing written to either node and the reason in `X-Vrsky-Last-Error`.
With a converter or filter in front of the SAP S/4HANA nodes, only the copy they
would take goes to the DLQ. The source's raw copy is acked as usual, unless
one of the nodes takes the source directly: then the raw copy is in the DLQ
too. Stop the pipeline, remove the extra node, start it again, then retry the
messages from the DLQ. If the node you kept sits behind the converter or
filter, retry only the copies whose `_last_processed_by` names that converter
or filter; a retried raw copy goes through it again and would write twice.

A retry from the DLQ is published to the whole pipeline again, not to the
SAP S/4HANA node alone. If the pipeline has other destinations as well (an HTTP
node next to the two SAP S/4HANA nodes, say), they took the message the first time
and get it a second time. Retry only if those targets can take a repeat.
Otherwise discard the messages from the DLQ and send them to SAP S/4HANA through a
pipeline whose only destination is the SAP S/4HANA node.

### One branch into the SAP S/4HANA node

The SAP S/4HANA node must be fed through one branch: one incoming arrow, and no
converter or filter above it with two (#967). A node takes a copy from every
arrow into it, so with two branches SAP S/4HANA would get each record once per
branch, and with the source drawn straight in next to a converter it would
get the raw page as well as the converted one. A second source can't feed the
node either: a pipeline has one source (#973). Before #967 the node took the
first arrow's copies and acked the rest without a word.

The builder flags it on Deploy, and starting the pipeline is refused with the
reason (`NodeConfigError`), naming each node that merges and what feeds it. A
pipeline already running that way sends the copies the node would take to
the DLQ on their first attempt, with nothing written and the reason in
`X-Vrsky-Last-Error`; the other copies are acked. Stop the pipeline, remove
the extra arrows, start it again, then retry from the DLQ only the copies
whose `_last_processed_by` names the node now in front of the SAP S/4HANA node (empty
if that is the source); the rest came through a branch you removed. When the
merge was in a converter or filter above the node, every copy names that same
converter or filter, and a record that came down both branches is in the DLQ
twice: drop the repeats before you retry.

## Which addresses it will call

Every request carries the node's SAP credential (the communication user's
password, or the OAuth2 client secret on the token call and the bearer token
after it), and the URLs come from the node, so the connector only calls
addresses it can trust (#678):

- `host` must be one host name with an optional numeric port, so it cannot
  carry a scheme, a path, a user name or a query that changes where the
  request goes. It is checked wherever it is used: when there is no
  `api_base_url`, and for OAuth2 when there is no `token_url`.
- The service root (`api_base_url`, or the one built from `host`) and the
  OAuth2 token URL (`token_url`, or `https://{host}/sap/bc/sec/oauth2/token`)
  must be `https`, with a host, and no user name, query string or fragment.
- The connector will not connect to loopback, private (10/8, 172.16/12,
  192.168/16, fc00::/7), link-local (169.254/16, which includes the cloud
  metadata address 169.254.169.254, and fe80::/10), carrier-grade NAT
  (100.64/10), unspecified or multicast addresses, or to the Azure platform
  address 168.63.129.16. This is checked on the address it actually connects
  to, after the name is resolved, so a hostname that points at one of these is
  refused too. It applies to every call: the OData requests, the pagination
  links SAP returns, the CSRF fetch and the token call. Redirects are not
  followed.
- Pagination links (`d.__next`, `@odata.nextLink`) stay on the service
  root's scheme, host and port. A link to another host or port, or an `http`
  link where the root is `https` (a TLS-terminating web dispatcher may
  answer with one), is fetched from the configured root instead, with the
  link's path and query, as long as that path, with `.` and `..` resolved, is
  under the service root's path and holds no encoded dot or slash (`%2e`,
  `%2f`) and no backslash (`\` or `%5c`). A link anywhere else stops the
  poll with an error; the pages before it are already published. Relative
  links, which is what SAP and `mock-sap` send, are not affected.

Where it is checked: the management API refuses to start a connection that
breaks these rules, with the field and the reason in the answer (#708). The
connectors check again: a source refuses to start its poll (the error is in
the consumer's log), the "show data structure" preview answers with the
reason, and a destination retries the message and then sends it to the DLQ.

An `api_base_url` or `token_url` can still point at any public https host, so
only set one for a host you trust with the credential.

**Local development with mock-sap.** The operator (not the node) can set
`ALLOW_PRIVATE_UPSTREAMS=true` on `sap-s4hana-consumer` and
`sap-s4hana-producer`. That allows `http` and private addresses, which is what
`http://mock-sap:8099` needs. `docker-compose.yml` sets it on both services
(override with `ALLOW_PRIVATE_UPSTREAMS=false`), so the dev stack and the
nightly end-to-end keep working. To start a mock-sap connection through the
management API (the UI's Start), set it on `management-api` too; the compose
file does not. The Kubernetes manifests do not set it; never set it in
production. It does not loosen the `host` shape check.

**Existing connections.** A node whose `api_base_url` or `token_url` is
`http://` or points at a private address, or whose `host` carries more than a
host name and port, stops working when this change is deployed: a running
source keeps polling until its next restart, then refuses to start; a
destination refuses the next delivery. Fix the field. An on-premise gateway
has to be reachable on a public https address.

## Validation

Validated end to end in the TEST (docker-compose) environment on 2026-09-04
against `mock-sap`, with a `sap_s4hana` source feeding a `sap_s4hana`
destination — both pointed at the mock's service root via `api_base_url`:

- **OData v2 pagination** — the consumer read page 1, followed the relative
  `d.__next` cursor, and read page 2 (3 sales orders total).
- **Basic auth** — `username` + `password_secret_id`, with the password
  resolved from the secrets vault at claim time.
- **CSRF handshake** — the producer fetched a token (`X-CSRF-Token: Fetch`)
  before each write and reused it.
- **Delivery** — both pages written back with `POST`, `201` on all four calls,
  no DLQ entries.

One thing worth knowing before configuring a node: with `auth_type: basic`, a
`username` alone is not enough. The connector refuses the connection with

```
SAP S/4HANA config incomplete: basic auth needs username + password (from password_secret_id)
```

which is a loud, logged failure rather than a silent one — but it happens at
claim time, not at save time, so check the consumer's logs if a SAP connection
starts and no polling appears.

To reproduce:

```bash
docker compose up -d nats postgres-management management-api mock-sap \
  sap-s4hana-consumer sap-s4hana-producer
```

then create a connection whose nodes set
`api_base_url: http://mock-sap:8099/sap/opu/odata/sap/API_SALES_ORDER_SRV` and
`entity_set: A_SalesOrder`, and watch `docker logs vrsky-mock-sap`. This needs
`ALLOW_PRIVATE_UPSTREAMS=true` on both SAP services, which `docker-compose.yml`
sets by default.

Both services are deployed to prod as of this validation
(`infrastructure/azure/deploy-connectors-azure.sh`).

## Notes & roadmap

- **Which OData version?** Most `API_*` S/4HANA Cloud services are v2 — keep the
  default unless the SAP API Business Hub page for your service says v4.
- **Communication Arrangement** — in S/4HANA Cloud, each API needs an arrangement
  (with a communication system, user, and the relevant scenario, e.g.
  `SAP_COM_0109` for sales orders) before it will answer.
- **Incremental polling** — use `filter` on the entity's change-date field for
  high-volume entity sets. Cursor persistence across restarts is a follow-up;
  today each poll cycle restarts from the filter.
- **Deep inserts** — writing an order with nested items in one call works if the
  payload matches the service's deep-insert shape; the connector sends the
  message body through unchanged.
- **On-premise** — set `api_base_url` to the gateway service root and, usually,
  `sap_client`.
