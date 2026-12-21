# Brightpearl (OMS)

The Brightpearl connector (`brightpearl`) integrates with
[Brightpearl](https://api-docs.brightpearl.com/) — a retail order-management /
retail-ops platform (orders, inventory & warehouses, products, contacts). It
supports polling and webhooks.

> **Credentials — staff app token.** A private/staff app authenticates with two
> headers:
>
> - `brightpearl-app-ref` — your app reference.
> - `brightpearl-staff-token` — the staff auth token (revocable per staff
>   member).
>
> Store the token as a secret and reference it as `staff_token_secret_id`.
>
> **Base URL** is account- and datacenter-scoped:
> `https://{datacenter}.brightpearlconnect.com/public-api/{account_code}`
> ([Brightpearl's URI syntax](https://help.brightpearl.com/hc/en-us/articles/212645003-URI-syntax)).
> Set `datacenter` + `account_code`, or override `base_url`. Datacenters:
> `euw1` (EU) and `use1` (US East). Codes from the legacy
> `ws-{code}.brightpearl.com` hosts are still accepted: `eu1` means `euw1`,
> `use` means `use1`. US West (`usw`, `usw1`) has no documented
> `brightpearlconnect.com` name, so it keeps the legacy host
> `https://ws-usw.brightpearl.com/public-api/{account_code}`, which still
> serves the API.
> Both are checked before anything is called; see [The base URL](#the-base-url).

## As a source (consumer)

### Poll mode

A consumer node GETs a configured `resource` on `poll_interval_seconds` and
publishes the response. Brightpearl wraps most bodies in `{"response": …}`; the
connector unwraps and publishes the inner `response` value.

- `datacenter` / `account_code` — for the base URL (or set `base_url`).
- `app_ref` / `staff_token_secret_id` — the two auth values.
- `resource` — e.g. `/order-service/order-search`, `/warehouse-service/…`.
- `query` — optional query string (Brightpearl search paging/filters).
- `poll_interval_seconds` — poll cadence (set `0`/omit + no `resource` for
  webhook-only).

```json
{
  "type": "brightpearl",
  "brightpearl": {
    "datacenter": "euw1",
    "account_code": "youraccount",
    "app_ref": "yourapp",
    "staff_token_secret_id": "<secret-uuid>",
    "resource": "/order-service/order-search",
    "query": "orderTypeId=1&pageSize=100",
    "poll_interval_seconds": 300
  }
}
```

### Webhook mode

Point a Brightpearl webhook at the connector's aux HTTP endpoint:

```
POST /brightpearl/events/{connectionID}
```

served on `WORKER_HTTP_PORT` (9280 in compose). Each webhook body is published as
a message routed to the owning tenant/connection.

## As a destination (producer)

A producer node writes each message to a Brightpearl resource (`POST`/`PUT`/`PATCH`).
The producer writes only what its predecessor in the pipeline sends: with a
converter or filter in front, the source's raw copy (which every node sees)
is skipped and the converted one is written (#965).

- `resource` — the write target, e.g. `/order-service/order`.
- `method` — `POST` (default), `PUT`, or `PATCH`.

```json
{
  "type": "brightpearl",
  "brightpearl": {
    "datacenter": "euw1",
    "account_code": "youraccount",
    "app_ref": "yourapp",
    "staff_token_secret_id": "<secret-uuid>",
    "resource": "/order-service/order",
    "method": "POST"
  }
}
```

Delivery failures are classified for correct retry behaviour: `2xx` acks; `429`
and `503`/`5xx`/network errors retry (Brightpearl throttles with `503`), and
after the last attempt the message goes to the DLQ. A `401`/`403` (the app
ref or staff token is refused) and an incomplete node config (no `app_ref`,
staff token, base URL or `resource`) go to the DLQ on the first attempt, with
the error in `X-Vrsky-Last-Error` (#827). Fix the node, wait 5 minutes (workers keep a connection's config that
long), then retry the messages from the DLQ.
A `401`/`403` that says the API is throttling (a `Retry-After` header,
`X-RateLimit-Remaining: 0`, or `rateLimitExceeded` in a `403`'s body) is
retried after the wait it asks for, then goes to the DLQ.
Other `4xx` answers and a payload that is not JSON are permanent: the message
is logged and dropped, not dead-lettered. A base URL
the connector refuses (below) is retried like a network error, so those
messages end in the DLQ and can be retried from there once the node is fixed.

### One Brightpearl destination per pipeline

A pipeline can have one Brightpearl destination node. The Brightpearl API creates
records and mostly does not tell a repeat from a new one, so VRSky does not
fan a message out to two Brightpearl nodes: a retry after one of them failed
could write it twice to the other (#945). To write to two Brightpearl systems or
resources, build a pipeline for each. Before #945 the second node silently
got nothing.

The builder flags a second Brightpearl output on Deploy, and starting a pipeline
with two is refused with the reason (`NodeConfigError`). A pipeline already
running with two sends each message to the DLQ on its first attempt, with
nothing written to either node and the reason in `X-Vrsky-Last-Error`.
With a converter or filter in front of the Brightpearl nodes, only the copy they
would take goes to the DLQ. The source's raw copy is acked as usual, unless
one of the nodes takes the source directly: then the raw copy is in the DLQ
too. Stop the pipeline, remove the extra node, start it again, then retry the
messages from the DLQ. If the node you kept sits behind the converter or
filter, retry only the copies whose `_last_processed_by` names that converter
or filter; a retried raw copy goes through it again and would write twice.

A retry from the DLQ is published to the whole pipeline again, not to the
Brightpearl node alone. If the pipeline has other destinations as well (an HTTP
node next to the two Brightpearl nodes, say), they took the message the first time
and get it a second time. Retry only if those targets can take a repeat.
Otherwise discard the messages from the DLQ and send them to Brightpearl through a
pipeline whose only destination is the Brightpearl node.

### One branch into the Brightpearl node

The Brightpearl node must be fed through one branch: one incoming arrow, and no
converter or filter above it with two (#967). A node takes a copy from every
arrow into it, so with two branches Brightpearl would get each record once per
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
whose `_last_processed_by` names the node now in front of the Brightpearl node (empty
if that is the source); the rest came through a branch you removed. When the
merge was in a converter or filter above the node, every copy names that same
converter or filter, and a record that came down both branches is in the DLQ
twice: drop the repeats before you retry.

## The base URL

Every request carries the node's staff token, and the URL it goes to comes
from the node, so the connector only calls addresses it can trust (#667):

- A `base_url` override must be `https`, with a host, and no user name, query
  string or fragment.
- Without an override, `datacenter` must be a single host label (`euw1`,
  `use1`) and `account_code` may only hold letters, digits, `-` and `_`, so
  neither can move the request off `{datacenter}.brightpearlconnect.com`.
- The connector will not connect to loopback, private (10/8, 172.16/12,
  192.168/16, fc00::/7), link-local (169.254/16, which includes the cloud
  metadata address 169.254.169.254, and fe80::/10), carrier-grade NAT
  (100.64/10), unspecified or multicast addresses, or to the Azure platform
  address 168.63.129.16. This is checked on the address it actually connects
  to, after the name is resolved, so a hostname that points at one of these is
  refused too. Redirects are not followed.

Where it is checked: the management API refuses to start a connection that
breaks these rules, with the field and the reason in the answer (#708). The
connectors check again: a source refuses to start its poll (the error is in
the consumer's log), the "show data structure" preview answers with the
reason, and a destination retries the message until it ends in the DLQ. A
source is checked only when it polls (`poll_interval_seconds` above 0 and a
`resource`): in webhook mode it calls nothing, so these fields are not checked
and may be left empty.

A `base_url` can still point at any public https host, so only set one for a
host you trust with the staff token.

**Local development with a mock Brightpearl.** The operator (not the node) can
set `ALLOW_PRIVATE_UPSTREAMS=true` on `brightpearl-consumer`,
`brightpearl-producer` and `management-api`. That allows `http` and private addresses for
`base_url`. Never set it in production; it is off in `docker-compose.yml` and
the Kubernetes manifests.

**Existing connections.** A node whose `base_url` is `http://` or points at a
private address, or whose `datacenter` or `account_code` breaks the rules
above, stops working when this change is deployed: a running source keeps
polling until its next restart, then refuses to start; a destination refuses
from the next delivery, and those messages end in the DLQ. Fix the field, or
clear `base_url` to use the default, then retry them from the DLQ.

## Notes & roadmap

- **Per-endpoint paging** — Brightpearl search endpoints return a `metaData`
  block (`firstResult`/`lastResult`/`resultsAvailable`); drive paging via `query`
  today; automatic multi-page fetch is a follow-up.
- **OAuth (public apps)** — public/multi-account apps use OAuth2 Authorization
  Code instead of a staff token; that path can reuse the platform OAuth grants.
- **Webhook signing** — add signature verification if enabled for the account.
- **UI source-type wiring** — config is API-settable today.
