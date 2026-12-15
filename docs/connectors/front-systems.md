# Front Systems

The Front Systems connector (`front_systems`) integrates with [Front
Systems](https://developer.frontsystems.com/) — a Nordic mobile/omnichannel POS
(part of EG). Front Systems is **webhook-first**: it pushes events to a
registered callback URL.

> **Credentials — two keys.** The Front Systems API sits behind Azure API
> Management and requires **two** headers:
>
> - `Ocp-Apim-Subscription-Key` — the APIM subscription key (developer-portal
>   signup).
> - `x-api-key` — a per-integration key (Front Systems Backoffice → Admin →
>   Integration users; shown once).
>
> Store both as secrets and reference them as `subscription_key_secret_id` and
> `api_key_secret_id`; the platform decrypts them at connection time.
>
> **Base URL** is the per-partner Azure APIM host you receive at onboarding — set
> it as `base_url` (there is no public default). See [The base URL](#the-base-url)
> for what is accepted.

## As a source (consumer) — webhooks

Front Systems POSTs events to the connector's aux HTTP endpoint:

```
POST /frontsystems/events/{connectionID}
```

served on `WORKER_HTTP_PORT` (9270 in compose). Each event body is published as a
message and the handler returns `202`. Front Systems counts only a 2xx as
delivered and does not resend on its own: a failed event stays in its event log
(`GET /api/WebhooksEvents/{webhookId}?success=false`) until someone resends it.

Events are published only while the connection is running. Otherwise nothing is
published and the handler answers:

| Status | When |
|---|---|
| `404` | No connection with that id. |
| `410` | The connection exists but is stopped, or its start failed for good (status `error`). |
| `503` | The connection is starting, or its start failed for a reason that passes and is waiting to retry; or the connector is starting up and hasn't restored its running connections yet, or is shutting down. |

A start that fails for a reason that passes is retried: the database not
answering, or Front Systems answering 5xx, 408 or 429, or not answering at
all. The first retry comes after about 5 seconds, then the wait doubles up to
5 minutes, with some jitter. Retries stop when the pipeline is stopped or
deleted, when its status is no longer `running`, or after 6 hours, when the
status becomes `error`. A start that fails in a way no retry fixes (Front
Systems refusing the registration with another 4xx such as 401 or 403, a
missing or refused `base_url` (see [The base URL](#the-base-url)), Front Systems refusing the keys
on the first webhook list with 401 or 403, a secret that can't be read) is not retried: the
pipeline's status becomes `error` and its last error names the cause. Fix it
and start the pipeline again.

Events refused with `503` are not replayed once the pipeline is running; they
stay in Front Systems' failed-events log until someone resends them.

The route has no authentication of its own (Front Systems documents no
signature): the connection id in the URL is the secret. The event is published
for the tenant that owns the connection, and only if that is the tenant the
connection was started for.

If `callback_url` + `events` are configured, the connector **auto-registers** its
callback for those event types on connection-start via `POST /api/webhooks`.
It lists the existing webhooks first (`GET /api/webhooks`) and reuses any with
the same event and URL, so restarts don't register the callback twice. On
connection-stop it deletes them again (`DELETE /api/webhooks/{id}`). That is best
effort: a failed delete is logged and the pipeline stops anyway, and the next
start reuses the leftover registration. A restart of the connector itself (deploy,
cluster start) keeps the registrations. If `callback_url` is not set, register
the webhook out of band; the connector then neither registers nor deletes
anything, but still refuses events while the connection is stopped.

- `base_url` — per-partner Azure APIM host as a URL, `https://<partner-apim-host>`
  (required when `callback_url` and `events` are set). A bare host, `http://` or a private
  address is refused at start and the pipeline goes to `error`; see
  [The base URL](#the-base-url).
- `subscription_key_secret_id` / `api_key_secret_id` — the two auth keys.
- `events` — event types to register, e.g. `SaleCreated`, `StockMovementCreated`,
  `POSSettlementCreated`, `DeliveryItemsReceived`, `ProductTransferCreated`,
  `StockReservationCreated`, `DeliveryCompleted`, `OmniChannelEndlessAisleOrderCreated`.
- `callback_url` — the publicly reachable URL Front Systems should call (your
  ingress → `/frontsystems/events/{connectionID}`). The connector never calls
  it: it hands it to Front Systems in the registration, so the base URL rules
  below don't apply to it.

```json
{
  "type": "front_systems",
  "front_systems": {
    "base_url": "https://<partner-apim-host>",
    "subscription_key_secret_id": "<secret-uuid>",
    "api_key_secret_id": "<secret-uuid>",
    "events": ["SaleCreated", "StockMovementCreated"],
    "callback_url": "https://<your-ingress>/frontsystems/events/<connectionID>"
  }
}
```

## As a destination (producer) — master data

A `front_systems` producer node writes master data (products, prices) into
Front Systems with the two auth headers.
The producer writes only what its predecessor in the pipeline sends: with a
converter or filter in front, the source's raw copy (which every node sees)
is skipped and the converted one is written (#965).

- `resource` — the target path (default `/api/Products/bulk-upsert`; also
  `/api/Products`, `/api/PriceListV2`). Bulk payloads are capped at 2 MB.
- `method` — `POST` (default) or `PUT`.

```json
{
  "type": "front_systems",
  "front_systems": {
    "base_url": "https://<partner-apim-host>",
    "subscription_key_secret_id": "<secret-uuid>",
    "api_key_secret_id": "<secret-uuid>",
    "resource": "/api/Products/bulk-upsert"
  }
}
```

Delivery failures are classified for correct retry behaviour: `2xx` acks; `429`
and `5xx`/network errors retry on the usual backoff and go to the DLQ once
the retries are used up. A `401`/`403` (a wrong or revoked subscription key or
API key) and an incomplete node config (no `base_url` or a key missing) go to
the DLQ on the first attempt, with the error in `X-Vrsky-Last-Error` (#827).
Fix the node, wait 5 minutes (workers keep a connection's config that
long), then retry the messages from the DLQ.
Front Systems sits behind Azure API Management: when the call quota is used
up it answers `403` with `Retry-After`. That `403`, and any `401`/`403` with
`X-RateLimit-Remaining: 0` or `rateLimitExceeded` in its body, is retried
after the wait it asks for, then goes to the DLQ. Other `4xx` answers are
poison: the message is acked and dropped, not dead-lettered. A payload that is
not JSON is dropped the same way. A `base_url` the connector refuses
(see below) sends nothing; the message is retried and
then dead-lettered with its payload, so it can be replayed once the URL is
fixed. The error on the dead-lettered message says the target address is not
allowed without naming the address the host resolved to; the connector's log
has it.

### One Front Systems destination per pipeline

A pipeline can have one Front Systems destination node. The Front Systems API creates
records and mostly does not tell a repeat from a new one, so VRSky does not
fan a message out to two Front Systems nodes: a retry after one of them failed
could write it twice to the other (#945). To write to two Front Systems systems or
resources, build a pipeline for each. Before #945 the second node silently
got nothing.

The builder flags a second Front Systems output on Deploy, and starting a pipeline
with two is refused with the reason (`NodeConfigError`). A pipeline already
running with two sends each message to the DLQ on its first attempt, with
nothing written to either node and the reason in `X-Vrsky-Last-Error`.
With a converter or filter in front of the Front Systems nodes, only the copy they
would take goes to the DLQ. The source's raw copy is acked as usual, unless
one of the nodes takes the source directly: then the raw copy is in the DLQ
too. Stop the pipeline, remove the extra node, start it again, then retry the
messages from the DLQ. If the node you kept sits behind the converter or
filter, retry only the copies whose `_last_processed_by` names that converter
or filter; a retried raw copy goes through it again and would write twice.

A retry from the DLQ is published to the whole pipeline again, not to the
Front Systems node alone. If the pipeline has other destinations as well (an HTTP
node next to the two Front Systems nodes, say), they took the message the first time
and get it a second time. Retry only if those targets can take a repeat.
Otherwise discard the messages from the DLQ and send them to Front Systems through a
pipeline whose only destination is the Front Systems node.

### One branch into the Front Systems node

The Front Systems node must be fed through one branch: one incoming arrow, and no
converter or filter above it with two (#967). A node takes a copy from every
arrow into it, so with two branches Front Systems would get each record once per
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
whose `_last_processed_by` names the node now in front of the Front Systems node (empty
if that is the source); the rest came through a branch you removed. When the
merge was in a converter or filter above the node, every copy names that same
converter or filter, and a record that came down both branches is in the DLQ
twice: drop the repeats before you retry.

## The base URL

Both keys go with every request to `base_url`, so both the consumer and the
producer check it before calling it:

- It must be `https://` with a host, and carry no user name, password, query
  string or fragment.
- The HTTP client refuses to connect to loopback, private (10/8, 172.16/12,
  192.168/16, fc00::/7), link-local (including the cloud metadata service at
  169.254.169.254), CGNAT, multicast addresses and Azure's 168.63.129.16. This
  is checked on the address actually dialled, so a host name that resolves to
  one is refused too.
- Redirects are not followed.

The management API checks it when the connection is started and refuses the
start with the reason (#708): for a source only when it registers webhooks
(`callback_url` and `events` set), for a destination always, so an empty
`base_url` on a destination is refused too. The connectors check again. The
consumer checks it at connection start, only when it registers webhooks; a
webhook-only connection never calls Front Systems. A refusal is not retried:
the pipeline goes to `error` with the reason in its last error. The producer
checks it on every delivery.

For local development against a mock on `http://localhost` or a private
address, the operator sets `ALLOW_PRIVATE_UPSTREAMS=true` on
`front-systems-consumer`, `front-systems-producer` and `management-api`. It allows
`http://` and private addresses; it is off in production.

After this change rolled out, a connection whose `base_url` is `http://`, a
private address or a host that resolves to one stops working: consumer starts
go to `error`, producer messages go to the DLQ. Webhooks registered at Front
Systems under such a URL before the change stay registered after the pipeline
is stopped, because the connector no longer calls that URL to delete them.
Delete them at Front Systems by hand (`DELETE /api/webhooks/{id}`).

## Notes & roadmap

- **Missed-event reconciliation** — Front Systems exposes
  `GET /api/WebhooksEvents/{webhookId}?success=false&from=&to=` plus a resend
  endpoint. Replaying the events refused with `503` above after a start is
  backlog item 136; it needs the event id as an idempotency key so an event
  whose `202` got lost isn't published twice.
- **Webhook signature verification** — no HMAC scheme is documented; confirm
  with Front Systems and add verification if one exists (today the callback
  relies on URL secrecy + the `x-api-key`).
- **UI source-type wiring** — config is API-settable today.
