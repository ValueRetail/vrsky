# Visma.net

The Visma connector (`visma`) integrates with [Visma.net](https://docs.vismasoftware.no/vismanetapi/)
— a Nordic cloud ERP. Visma.net is **multi-service**: each API has its own host
(e.g. `https://salesorder.visma.net`, the Financials API host, …), so `base_url`
is set per connection. Auth is OAuth 2.0 **client-credentials** via Visma
Connect.

> **Authentication — OAuth 2.0 client-credentials (Visma Connect).** Register an
> application at the [Visma Developer Portal](https://oauth.developers.visma.com)
> and configure:
>
> - `client_id` — the application id.
> - `client_secret_secret_id` — a secrets-vault reference to the client secret.
> - `scope` — the per-service scope (required; from the developer portal).
> - `token_url` — defaults to `https://connect.visma.com/connect/token`.
>
> The connector fetches and caches a bearer token (shared `pkg/oauthcc`). The
> **company context** is sent as the `ipp-company-id` header when `company_id`
> is set (required by the Financials API).

## Which addresses it will call

`base_url` and `token_url` are your configuration, and the connector sends the
client secret to `token_url` and the bearer token to `base_url`. So both must
be `https` URLs without a user name, password, query string or fragment, and
neither may point at a private, loopback, link-local or cloud-metadata
address (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `127.0.0.0/8`,
`169.254.0.0/16`, `168.63.129.16`, and the IPv6 equivalents).

- The management API refuses such a URL when the connection is started, with
  the reason in the error.
- The connector checks again at start. A consumer that is refused does not
  start and logs why. A producer sends nothing; the message is retried and
  then dead-lettered with its payload, so it can be replayed once the URL is
  fixed.
- Every request (token and API) is also checked when the connection is made,
  on the address actually connected to, so a hostname that resolves to a
  private address is refused too.
- Redirects are not followed.
- The real Visma hosts and the default `token_url` are unaffected.

If you have a connection with an `http` or private `base_url` or `token_url`,
it stops working after this change and needs a real Visma URL. For local
development with a mock upstream the operator can set
`ALLOW_PRIVATE_UPSTREAMS=true` on the service; a node cannot set it, and it
must stay off in production.

## As a source (consumer)

A consumer node polls a configured `resource` under `base_url` on
`poll_interval_seconds` and emits the response as a message.

- `base_url` — the per-service host + version path, e.g.
  `https://salesorder.visma.net/api/v3` (required).
- `resource` — the resource under `base_url`, e.g. `SalesOrders`, `customer`.
- `query` — optional query string for service-specific paging/filtering.
- `company_id` — sent as `ipp-company-id`.
- `poll_interval_seconds` — poll cadence.

```json
{
  "type": "visma",
  "visma": {
    "base_url": "https://salesorder.visma.net/api/v3",
    "scope": "<service-scope>",
    "client_id": "<app-id>",
    "client_secret_secret_id": "<secret-uuid>",
    "company_id": "<company-id>",
    "resource": "SalesOrders",
    "poll_interval_seconds": 300
  }
}
```

A JSON-array response is published as-is; a single-object response is wrapped in
a one-element array so downstream steps always see a list.

## As a destination (producer)

A producer node writes each message to a Visma resource (`POST`/`PUT`/`PATCH`).
The producer writes only what its predecessor in the pipeline sends: with a
converter or filter in front, the source's raw copy (which every node sees)
is skipped and the converted one is written (#965).

- `base_url` / `scope` / `client_id` / `client_secret_secret_id` — as above.
- `resource` — the write target, e.g. `SalesOrders`.
- `method` — `POST` (default), `PUT`, or `PATCH`.

```json
{
  "type": "visma",
  "visma": {
    "base_url": "https://salesorder.visma.net/api/v3",
    "scope": "<service-scope>",
    "client_id": "<app-id>",
    "client_secret_secret_id": "<secret-uuid>",
    "company_id": "<company-id>",
    "resource": "SalesOrders",
    "method": "POST"
  }
}
```

Delivery failures are classified for correct retry behaviour: `2xx` acks; `429`
and `503`/`5xx`/network errors retry, and go to the DLQ once the retries are
used up. A failure to get a token is retried too. A `401`/`403` (the client,
its scope or the company is refused) and an incomplete node config (no
`base_url`, `scope`, `client_id`, client secret or `resource`) go to the DLQ
on the first attempt, with the error in `X-Vrsky-Last-Error` (#827). The token
is fetched for every delivery, so a `401` was given to a fresh token and is
not retried with another. Fix the node, wait 5 minutes (workers keep a connection's config that
long), then retry the messages from the DLQ.
A `401`/`403` that says the API is throttling (a `Retry-After` header,
`X-RateLimit-Remaining: 0`, or `rateLimitExceeded` in a `403`'s body) is
retried after the wait it asks for, then goes to the DLQ.
Other `4xx` answers and a payload that is not JSON are permanent: the message
is logged and dropped, not retried and not dead-lettered.

### One Visma destination per pipeline

A pipeline can have one Visma destination node. The Visma API creates
records and mostly does not tell a repeat from a new one, so VRSky does not
fan a message out to two Visma nodes: a retry after one of them failed
could write it twice to the other (#945). To write to two Visma systems or
resources, build a pipeline for each. Before #945 the second node silently
got nothing.

The builder flags a second Visma output on Deploy, and starting a pipeline
with two is refused with the reason (`NodeConfigError`). A pipeline already
running with two sends each message to the DLQ on its first attempt, with
nothing written to either node and the reason in `X-Vrsky-Last-Error`.
With a converter or filter in front of the Visma nodes, only the copy they
would take goes to the DLQ. The source's raw copy is acked as usual, unless
one of the nodes takes the source directly: then the raw copy is in the DLQ
too. Stop the pipeline, remove the extra node, start it again, then retry the
messages from the DLQ. If the node you kept sits behind the converter or
filter, retry only the copies whose `_last_processed_by` names that converter
or filter; a retried raw copy goes through it again and would write twice.

A retry from the DLQ is published to the whole pipeline again, not to the
Visma node alone. If the pipeline has other destinations as well (an HTTP
node next to the two Visma nodes, say), they took the message the first time
and get it a second time. Retry only if those targets can take a repeat.
Otherwise discard the messages from the DLQ and send them to Visma through a
pipeline whose only destination is the Visma node.

### One branch into the Visma node

The Visma node must be fed through one branch: one incoming arrow, and no
converter or filter above it with two (#967). A node takes a copy from every
arrow into it, so with two branches Visma would get each record once per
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
whose `_last_processed_by` names the node now in front of the Visma node (empty
if that is the source); the rest came through a branch you removed. When the
merge was in a converter or filter above the node, every copy names that same
converter or filter, and a record that came down both branches is in the DLQ
twice: drop the repeats before you retry.

## Notes & roadmap

- **Per-service paging** — Visma's paging differs across services (Financials
  uses `pageNumber`/`numberToRead`; newer services differ). Use `query` to drive
  it; automatic multi-page fetch per service is a follow-up.
- **Business NXT** — Visma also offers the Business NXT API (same Visma Connect
  OAuth); point `base_url`/`scope` at it to reuse this connector.
- **UI source-type wiring** — config is API-settable today.

Uses the same OAuth2 client-credentials token source (`pkg/oauthcc`) as the
Business Central connector.
