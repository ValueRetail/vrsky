# VRSky Security

This document covers the platform's security posture for credentials,
configuration secrets, and the master encryption key that wraps them.

## Secrets at rest (issue #66 — Phase 1A)

Every credential a connector needs — DB passwords, HTTP bearer tokens,
basic-auth passwords, API keys, HMAC signing secrets, OAuth refresh tokens —
is stored encrypted in the `secrets` table in the management Postgres
database. Plaintext is never written to disk by the application.

### Cipher

- **Algorithm:** AES-256-GCM with a random 96-bit nonce per ciphertext.
- **Wire format:** `aes256:` + base64( nonce || ciphertext )
- **Key:** 32 bytes (256 bits), provided as 64 hex characters via the
  `ENCRYPTION_KEY` environment variable. The management-api refuses to start
  without it.
- Reference implementation lives in `src/pkg/crypto/secretbox.go`.

### Reference model

Connector configs hold references — never plaintext:

```jsonc
{
  "password_secret_id": "f0e0a3c2-…"  // resolved at worker startup
}
```

An HTTP header value, the one setting that is a longer string with a
credential inside and goes only to the target, can carry the secret inline
as a placeholder instead:

```
"Authorization": "Bearer {secret:f0e0a3c2-…}"
```

Workers call `crypto.ResolveNodeSecrets` (or `ResolveBlockSecrets` for a
test or preview request) in `src/pkg/crypto/resolver.go` after loading a
connection from the management DB, and the value is decrypted in-process;
nothing leaves the worker boundary in cleartext form.

### Where a secret may be referenced

Only in a credential setting (#853). A connector checks its settings and
quotes them in errors (`auth_type "…" is not one of …`), and some it sends
on to the target as data (a header, a file name, an exchange). If any
setting could hold a secret, anyone who may edit a pipeline could put one
in such a setting and read any of the workspace's secrets back from Test
Connection, the activity feed, a connection's last error or the DLQ copy's
`X-Vrsky-Last-Error`. So, per connector type:

- `<field>_secret_id` is resolved only when `<field>` is in the table
  below. Anywhere else it is ignored, as if it were not there.
- A `{secret:<uuid>}` placeholder is expanded only where the table says
  "inline". Anywhere else, in a credential setting too, the node is
  refused: on save, on start, by Test Connection and schema discovery,
  and by the connector itself for a node stored earlier (a destination
  retries the message and then dead-letters it). The error names the
  setting, never a value.

Paths are relative to the node config; `*` is any header name or list
item. Keys match in any case, the way the connectors read them.

| Type | Credential settings | Inline `{secret:}` |
|---|---|---|
| `http` (webhook source, HTTP destination) | `http.headers.*` | yes |
| | `http.token`, `http.signature.secret`, `tls.client_ca`, `tls.cert`, `tls.key` | no |
| `api` | `api.endpoints.*.auth_value` | no |
| `database` | `database.password` | no |
| `sftp` | `sftp.password`, `sftp.private_key` | no |
| `kafka` | `kafka.password`, `kafka.client_cert`, `kafka.client_key` | no |
| `rabbitmq` | `rabbitmq.password` | no |
| `cloud_storage` | `cloud_storage.secret_access_key`, `cloud_storage.account_key`, `cloud_storage.connection_string`, `cloud_storage.credentials_json` | no |
| `sitoo` | `sitoo.api_password` | no |
| `front_systems` | `front_systems.subscription_key`, `front_systems.api_key` | no |
| `business_central` | `business_central.client_secret` | no |
| `visma` | `visma.client_secret` | no |
| `brightpearl` | `brightpearl.staff_token` | no |
| `sap_s4hana` | `sap_s4hana.password`, `sap_s4hana.client_secret` | no |
| `nats` | `nats.password`, `nats.creds`, `nats.nkey_seed`, `nats.ca_cert` | no |
| `bifrost_catalogue` | `bifrost_catalogue.token` | no |
| `retailhero_catalogue_report` | `retailhero_catalogue_report.token` | no |

The Azure connection string takes only a reference: its `AccountName`,
`BlobEndpoint` and `EndpointSuffix` become the service URL, and transport
and DNS errors quote that URL, so an inline placeholder there would come
back in the error. Kafka's `ca_cert` is not on the list on purpose: it is a
public PEM certificate and the editor stores it as typed.

Other types (file, remote agent, Salesforce, tenant) have no credential
settings. The list lives in `src/pkg/crypto/secretfields.go`; keep this
table in step with it.

What this does not stop: an editor can still point a credential setting at
a host they control (a header on an HTTP destination, a database host), or
a header at any public service that echoes requests, and receive any of the
workspace's secrets there. Secrets belong to the workspace, not to one
connection (#869).

### Tenant isolation

The `secrets` table has a `tenant_id` column and every read/write filters
on it. The HTTP handlers in `src/pkg/managementapi/secrets_handler.go`
additionally verify ownership at the application layer:

- Tenant A's API key cannot fetch tenant B's secret (returns 404, not 403,
  to avoid confirming existence).
- Deleting a secret refuses with 409 if any connection in the same tenant
  references it.

## Generating an ENCRYPTION_KEY

```
openssl rand -hex 32
```

Store the output in your secrets manager (Doppler, AWS SSM, Vault, ...) and
inject as `ENCRYPTION_KEY` into the management-api container and every
worker that needs to decrypt credentials.

## Rotating the master key

There are two flavours of rotation:

### Re-wrap a single secret

A user-triggered operation that keeps the same plaintext but generates a
fresh nonce (defence against nonce-reuse attacks if a leak is suspected):

```
POST /api/v1/secrets/{id}/rotate
```

### Rotate the master key itself

Done out-of-band when the master key may have been compromised. The
high-level procedure:

1. Generate a new 64-hex-character key. Call it `NEW_KEY`.
   ```
   openssl rand -hex 32
   ```
2. Back up `secrets` before touching it, and keep `OLD_KEY` somewhere you can
   still reach — until step 5 it is the only thing that can read the table.
3. Preview the rewrap. It reports what it would change and writes nothing:
   ```
   ENCRYPTION_KEY_PREVIOUS=$OLD_KEY ENCRYPTION_KEY=$NEW_KEY \
     go run ./cmd/migrate-secrets --rewrap --dry-run
   ```
   A row that neither key can decrypt aborts the run with no changes written.
   Resolve that before continuing — it means material sealed under a third,
   unknown key.
4. Run it for real. Every row moves in one transaction, so the table is never
   half-rotated; re-running after an interruption skips what already moved:
   ```
   ENCRYPTION_KEY_PREVIOUS=$OLD_KEY ENCRYPTION_KEY=$NEW_KEY \
     go run ./cmd/migrate-secrets --rewrap
   ```
5. Roll out the new `ENCRYPTION_KEY` to management-api and every connector.
   Do this *after* the rewrap, not before: a service holding `NEW_KEY` cannot
   read rows still sealed with the old one, and services still holding
   `OLD_KEY` cannot read rows after it. Some decryption failure during the
   rollout window is expected.

Only `secrets.ciphertext` is rotated, and that is sufficient: every other
credential column in the schema (`oauth_grants.access_token_secret_id`,
`oauth_providers.client_secret_id`, `notification_targets.secret_id`, the
`<field>_secret_id` refs inside `connections.nodes`) stores a UUID pointing at
a row in `secrets`, not ciphertext of its own.

**What rotation does not cover:** `vrsky-cli backup` seals its archives with
the master key too. Archives taken before a rotation are readable only with
`OLD_KEY`, so retain it until those backups have aged out of your retention
window — deleting it strands them.

Audit-trail entries for rotation events will be added when issue #72
(audit log) lands.

## RBAC (issue #69 — Phase 1D)

Every member of a tenant has one of four roles. Roles are ordered:
`viewer < editor < admin < owner`. The server enforces a minimum role on
each route; the UI hides controls it knows are denied but always
re-checks server-side.

### Permission matrix

| Operation                                            | Min role |
|------------------------------------------------------|----------|
| List / read connections, secrets metadata, audit log | viewer   |
| Create / update / start / stop a pipeline            | editor   |
| Create / update / rotate a secret                    | editor   |
| Retry / discard a DLQ message                        | editor   |
| Send test data through a pipeline                    | editor   |
| Delete a connection                                  | admin    |
| Delete a secret                                      | admin    |
| Read / update / delete tenant's OIDC config          | admin    |
| Change another member's role                         | owner    |
| Remove another member                                | owner    |
| Approve / deny / revoke cross-tenant data connection | owner    |
| Rotate the tenant API key                            | owner    |
| Delete the tenant                                    | owner    |

### Authentication

Two ways to authenticate against mutating endpoints:

- **Session token** (issued by `/auth/login` or OIDC callback) — present as
  `Authorization: Bearer <token>` or via the `vrsky_session` cookie. The
  server looks up the user's role in the tenant from `X-Tenant-ID`.
  A session the server rejects (unknown token, revoked, expired, or its user
  gone) answers `401`. If the lookup itself fails (the database is down or
  slow) the answer is `503 ServiceUnavailable` with a fixed message, and the
  error goes to the log, not to the client. The UI signs a user out on a
  `401` and keeps the session on a `503`, so a database blip does not end
  anyone's session.
- **Tenant API key** — opaque token bound to one tenant. Treated as
  effective role **admin**: enough to deploy / manage resources, but
  cannot transfer ownership or change tenant-wide settings.
  The same split applies: a key the server rejects (unknown, rotated away,
  revoked, or its workspace deleted) answers `401`. If the lookup itself
  fails (the database is down or slow) the answer is `503
  ServiceUnavailable` with a fixed message and the error goes to the log,
  never the key or its hash. A client should retry a `503` and fix its key
  on a `401`.

### Last-owner protection

Every tenant must keep at least one `owner`. The server refuses with 409
when a role change or member removal would leave zero owners. The UI
disables the relevant controls when the row is the sole owner. The check
locks the tenant's membership rows first, so two owners who demote or
remove each other at the same moment cannot both succeed (#776).

### Concurrent requests on one credential

Each one-time or check-then-write step decides in the database, under a row
lock or a conditional update, not in Go between two statements (#767,
#776):

- A password-reset or email-verification link is spent once; the other
  requests get "already used".
- A password reset or change also spends every other open reset link of
  the user, in the same transaction (#786). Those links get the same
  "already used" answer, so the answer doesn't say whether other links
  existed. Expired links keep answering "expired". Asking for a new link
  leaves the older ones open: forgot-password needs no sign-in, so
  revoking there would let anyone cancel a link the owner is about to use.
- Change-password writes only if the stored password is still the one it
  checked. If a reset or another change got there first it answers `409
  PasswordChanged` and changes nothing.
- A login stores its session only if the password is still the one it
  verified. A reset or change that commits meanwhile either refuses the
  login (`401`, as a wrong password) or ends the new session with the
  others. Such a refused login does not count as a failed attempt for the
  sign-in limits: the password it sent was right when checked.
- An invite is acted on once. When an accept meets a revoke, a resend or
  another accept, the one that comes second gets the answer it would get
  afterwards (`409`, `404` or `410`), and a revoked invite never grants a
  membership.

### Audit

Every role change / member removal emits an audit_log row (#72). The
middleware auto-captures the request; `member.role_change` and
`member.remove` actions include `target_user_id` and (for role changes)
`new_role` in the details column.

Sign-in events go to a separate security log, the `auth_audit_log` table:
one row per event with the user (where known), email, event type, status,
a reason on failure, the client address and the user agent. Never a token,
a session id or a password, nor their hashes. Client-supplied text is made
to fit before the insert (email cut to 255 characters, user agent to 500,
NUL removed, invalid UTF-8 replaced), so an odd value cannot cost an event
its row. A row that still cannot be written (the database is down) logs
`auth audit row not written` with the event type and the error, and the
request goes on.

| Event type | Written by | Status |
|---|---|---|
| `registration` | sign-up | `success`, `failed` |
| `tenant_creation`, `auto_verify` | sign-up | `failed` |
| `login` | password login | `success`, `failed` |
| `oidc_login` | OIDC callback | `success`, `failed`, `denied` |
| `password_reset_requested` | forgot-password | `success`, `not_found`, `send_failed` |
| `password_reset` | reset-password (using the link) | `success`, `failed` |
| `password_changed` / `password_change` | change-password | `success` / `failed` |
| `email_verified` | the verification link | `success`, `failed` |
| `logout` | logout | `success`, `failed` |
| `account_deleted` | account deletion | `success`, `failed` (the last owner of a workspace) |
| `login`, `signup`, `forgot_password`, `change_password` | the failed-attempt limits | `blocked` (once, when a block starts) |

A failed `password_reset` or `email_verified` row says why (`invalid token`,
`token already used`, `token expired`) and names the user when the token
was a real one. Logout runs behind the session check, so it always names
the user: it ends the session the request authenticated with (the
`vrsky_session` cookie first, then the `Authorization` header), and an
unknown or expired session is a `401` with no row.

## Failed-attempt limits on the auth routes

`POST /api/v1/auth/login` and `POST /api/v1/auth/register` are the two
unauthenticated routes that do real work per request: a bcrypt check or hash
(cost 12) and a database round trip. Both are limited
(`pkg/managementapi/auth_limit.go`, plan in `plans/login-rate-limit.md`); the
remote-agent gateway limits `/agent/v1/register` the same way, with the same
bucket (`pkg/failurelimit`).

| Route | Keyed on | Allowance | Counts |
|---|---|---|---|
| login | client address | 10, then 1/min | failures only |
| login | submitted email | 10, then 1/5 min | failures only |
| sign-up | client address | 5, then 1/10 min | every request |
| verify-email | client address | 10, then 1/min | failures only |
| reset-password | client address | 10, then 1/min | failures only |
| SSO start and callback (one bucket) | client address | 10, then 1/min | failures only |

- **Failures only** means an attempt is spent before anything is looked up
  and handed back once the password proved right, so genuine use is never
  slowed and a burst of simultaneous guesses still stops at the allowance.
- **The account key is the submitted email, registered or not**, and the 429
  body is the same for both scopes, so the limit does not reveal who has an
  account.
- **A blocked account still admits an address that has logged in to it in
  the last 30 days** (read from `auth_audit_log`), so an attacker spending
  the account's attempts does not keep its owner out from their usual place.
- **The client address** is the first public hop reading `X-Forwarded-For`
  from the right, skipping our own proxies (private, loopback, link-local).
  A client-supplied entry only ever lands further left, so it cannot choose
  its key. Audit rows use the same address. Putting a proxy with a public
  address in front of ingress-nginx would make everyone one address;
  `TestClientAddr` documents the chains that are handled.
- Past the limit the answer is `429 RateLimited` with `Retry-After`; the
  block is logged and audited once when it starts, and refusals are counted
  in `vrsky_auth_limited_total{endpoint,scope}`.
- Knobs: `AUTH_LOGIN_MAX_FAILURES` (login, change-password, and the
  verify-email, reset-password and SSO rows), `AUTH_SIGNUP_MAX_ATTEMPTS` (sign-up and
  forgot-password per address); 0 = off. Counters are in memory per replica.

Forgot-password is limited per address (the sign-up numbers) and per
submitted email (3, then one per 10 minutes): it sends mail. Change-password
is limited per user like a login account (10 wrong current passwords, one
back per 5 minutes; a right one is handed back), so a stolen session cannot
grind the password out of it. Both answer 429 and count in the same metric
(`endpoint="forgot_password"` / `"change_password"`).

Verify-email, reset-password and SSO sign-in (`GET
/api/v1/auth/oidc/{slug}/login` and `GET /api/v1/auth/oidc/callback`) are
limited per address on the login-address numbers (#770,
`plans/auth-route-rate-limit.md`). Their tokens are random, so guessing is
not the worry: every failed request writes an `auth_audit_log` row, and
without a limit anyone could fill the security log with junk links or forged
callbacks. The attempt is spent before the token, body or state cookie is
read, so every failure path counts, including the callback's state and
nonce checks and the ones that write no row; a verified address, a finished
reset or a completed SSO sign-in hands it back, so an office signing in
through SSO at once is not blocked by its own successes. N junk requests
from one address write at most 10 failure rows and one `blocked` row, then
one of each per minute. The block row's `event_type` is the metric's
endpoint: `verify_email`, `reset_password` or `oidc_login`. The provider's
`error=` value on the callback goes into the row cut to 64 characters, and
every `error_reason` is cut to 512 (an identity provider's error body, which
a workspace owner's own provider controls, used to go in whole).

Not limited: `GET /api/v1/auth/oidc/{slug}/available` (writes no row),
API-key and session-token checks (random secrets; guessing is not a
realistic attack).

## OIDC / SSO (issue #68 — Phase 1C)

Each tenant can configure one OIDC provider. The client secret is stored
encrypted in the `secrets` table (#66); only the UUID reference lives on
`oidc_config`. The flow is auth-code with PKCE (S256), nonce, and state.

### Switching SSO on: `OIDC_SSO_ENABLED`

SSO is off unless the management API's environment has
`OIDC_SSO_ENABLED=true` (exactly that value; anything else, or unset, means
off). SSO is off on the hosted service for now. At startup the API logs one line
saying whether SSO is enabled.

While it is off:

- `GET /api/v1/auth/oidc/{slug}/available`, `GET
  /api/v1/auth/oidc/{slug}/login` and `GET /api/v1/auth/oidc/callback`
  answer 403 `SSODisabled`, "single sign-on is not enabled on this
  service". The refusal comes before any other work: it writes no
  `auth_audit_log` row and spends no attempt from the per-address limit
  below, because there is nothing for that limit to protect.
- `PUT /api/v1/tenants/{tenant_id}/oidc` answers the same, so no config
  can be created or changed. `GET` and `DELETE` on that path still work,
  so an admin can read and remove an old config.
- `GET /api/v1/auth/oidc/status` answers `{"enabled": false}`. The login
  page asks it and hides the SSO section unless it says `true`.

### Tenant configuration

Admins of a tenant call `PUT /api/v1/tenants/{tenant_id}/oidc` with:

```json
{
  "issuer_url": "https://accounts.google.com",
  "client_id": "...",
  "client_secret": "...",
  "redirect_url": "https://app.vrsky.example/api/v1/auth/oidc/callback",
  "scopes": ["openid", "email", "profile"],
  "allowed_domains": ["acme.com"],
  "default_role": "viewer",
  "provider_label": "Acme SSO"
}
```

The same `redirect_url` must be registered with the IdP. `allowed_domains`
is enforced server-side: a user whose email domain is not in the list is
denied at callback time, before any session is minted.

### Sign-in flow

1. UI → `GET /api/v1/auth/oidc/{slug}/login` (slug = tenant slug)
2. Management-API → redirect to IdP (state + PKCE + nonce in cookies)
3. IdP → `GET /api/v1/auth/oidc/callback?code=…&state=…`
4. Management-API validates state / exchanges code / verifies ID-token /
   matches nonce / checks allowed_domains / finds or auto-provisions the
   user / mints a session / sets `vrsky_session` cookie
5. Browser is redirected to `/`

### How OIDC accounts are linked

An OIDC identity is the pair (issuer URL, `sub`). The callback finds the
user linked to that pair and signs them in; the `email` claim plays no part
in finding an existing account.

- No user is linked to the pair, and a user with the token's email
  already exists: the sign-in is refused (403 `AccountExists`, "an account
  with this email already exists; sign in with your password"). The
  account is not linked or changed and no session is created. There is no
  flow yet for linking SSO to an existing account.
- No user has the pair or the email: a new user is created and linked,
  but only when the ID token has `email_verified: true` (the JSON boolean,
  or the string `"true"`, which some IdPs send). Otherwise the sign-in is
  refused (403 `EmailNotVerified`).
- Creating a user through SSO adds no workspace membership; the user joins
  a workspace through an invite or member-add as usual.

Both refusals are written to `auth_audit_log` as `oidc_login` / `denied`.

**Operators: new SSO users need `email_verified`.** Configure the IdP to
send `email_verified: true` in the ID token, or users who have never
signed in through SSO can't get an account that way. Users already linked
by subject are unaffected and keep signing in whether or not the claim is
sent. Microsoft Entra ID may not send `email_verified` by default (not
verified against a live tenant); it has its own verified-domain signal,
which VRSky doesn't read yet.

### Local development with Keycloak

The reference dev setup is Keycloak in compose:

```yaml
keycloak:
  image: quay.io/keycloak/keycloak:24.0
  command: start-dev
  environment:
    KEYCLOAK_ADMIN: admin
    KEYCLOAK_ADMIN_PASSWORD: admin
  ports: ["8081:8080"]
```

Create a realm `vrsky-dev`, a confidential client `vrsky-app` with redirect
URI `http://localhost:3000/api/v1/auth/oidc/callback`, then point the
tenant's OIDC config at `http://localhost:8081/realms/vrsky-dev`.

Note: `redirect_url` must use `https://` in production. `http://localhost*`
is allowed as a special case for local dev.

### Audit

Every OIDC login attempt — success, failure, denial (by domain, by an
existing account with the email, or by an unverified email) — emits a row
in `auth_audit_log` with event type `oidc_login`. The general audit log
(#72) records the callback hit as `oauth.write`.

## Outbound URLs taken from tenant config (#616)

A connector that builds a request URL from a node's config and sends a
credential with it can be aimed at the cluster network or the cloud metadata
service. `pkg/safeurl` is the guard: `CheckBaseURL` gives an early error
(https only, no userinfo, query or fragment, no literal private IP), and
`NewClient` returns an HTTP client that refuses loopback, private, link-local,
CGNAT, multicast and the Azure platform address at dial time, on the address
actually connected to, so a hostname that resolves to one is refused and DNS
rebinding cannot swap it in. It ignores proxy environment variables and does
not follow redirects, unless the connector asks for same-host redirects
(`NewClientWith`): up to five, never to another host or from https to http.

What a tenant sees of a failed request is fixed text (#717). A transport
error's own text names the resolver (`lookup x on 10.0.0.10:53`), the resolved
address and the request URL with its query, so it must not reach the activity
feed, a sample-data response or a dead-lettered message's `X-Vrsky-Last-Error`
header. A refused dial carries only "connection to a private, loopback or
link-local address refused"; the address goes to the server log
(`safeurl.Detail`, which also cuts every request URL in the error down to
scheme, host and path, so a key in the query stays out of the log too).
`safeurl.UserMessage(err)` maps a transport error to one of "target address
not allowed", "host name could not be resolved", "request timed out",
"request cancelled", "connection refused", "connection failed", "TLS
certificate could not be verified" or "request failed". A refused redirect
keeps its own text: "redirect from https to http refused (URL)", "redirect
refused: url URL must use http or https" or "... points at a private,
loopback or link-local address", "redirect to another host refused (host to
host)" and "stopped after 5 redirects", where URL is scheme, host and path
only (userinfo as `xxxxx`, no query or fragment). The sample-data handlers of
the Sitoo, API, Visma, Brightpearl, SAP S/4HANA and Business Central
consumers use it, and each is tested against the same failures
(`pkg/safeurl/safeurltest`). `RedactURL` also shows nothing for a URL like `http://apikey:1234?secret@host`
(an "@" in the query with no path before it), since a password with "?" in it
parses that way; with a path (`/x?email=a@b`) the query is shown.

In the places listed below, an error that reaches a tenant as text goes
through `safeurl.TenantText(err)` (#819). It keeps the connector's own words and
replaces each transport error in the chain (`*url.Error`, `*net.OpError`,
`*net.DNSError`, a TLS certificate error), wrapped with `%w` at any depth or
in an `errors.Join`, by its `UserMessage` text: "visma post invoice:
connection refused". A `*url.Error` from parsing becomes "URL is not valid",
since it quotes the URL, password included, and a `*net.AddrError` "address
is not valid: missing port in address" (the library's reason, not the
address). If a wrapper rewords its cause so
the cause's text is not in the message, only the fixed texts are shown. As a
backstop for text flattened with `%v` before it got there, any URL left in
the message keeps scheme, host and path (userinfo as `xxxxx`, no query or
fragment) and any IPv4 address, or IPv6 address in brackets, becomes
`[address]`. A host name the tenant
configured stays, since it is theirs. None of these functions panics on a
typed nil in the chain (a nil `*url.Error` returned as an error): the
dead-letter path calls them outside the handler's recover. The server log gets `safeurl.Detail`
(`TenantTextLogged` does both). Where it applies:

- A dead-lettered message's `X-Vrsky-Last-Error` header, for every producer,
  filter and converter at once: `pkg/messaging` builds the header from
  `TenantText` on the last delivery's error, and logs the detail, as its
  retry log lines do (`pkg/sdk/dlq_lasterror_test.go`). The HTTP producer's
  own error text names the URL without its query. Copies dead-lettered
  before #819 keep the raw header until they are purged or age out.
- The error events of the HTTP producer, the DB producer and the database
  consumer.
- The test-connection, sample-data and schema-discovery answers of the
  cloud-storage, database, Kafka, RabbitMQ, SFTP and Salesforce consumers,
  and the DB producer's test connection.
  Their dial errors name the address a host resolved to, an AMQP URL that
  does not parse comes back quoted with its password, and a failed token
  fetch names this platform's own token service.

The poll loops of the Sitoo, API, Visma, Brightpearl, SAP S/4HANA and Business
Central consumers write a failed fetch to the server log only (no connection
status or event), with `safeurl.Detail`; the API consumer also names its
endpoint with `safeurl.LogURL` (scheme, host and path).

Errors from the Azure and Google object stores and from event mode's Azure
queue are cleaned where they are made (`pkg/objectstore`, #872), so the
cloud-storage workers' logs, the DLQ header, the editor's answers and `vrsky-cli
backup` all get the same safe text. With a SAS connection string the request
URL's query is the credential. The error names scheme, host and path only, and
for an answer also the status, the error code or reason and Azure's request id.
For Azure, everything else an answer says is left out, since it can repeat the
request in any form; where Go's HTTP client quotes an answer it can't read, the
error says "text left out" and the type. Google errors keep a few texts made
from the answer, such as a JSON decode error on an upload's last answer
(backlog 313). Network errors (refused, DNS, timeouts) and typed TLS and
certificate errors keep their text; other TLS texts become "text left out". The error is a rebuilt copy, so unwrapping it does not bring the
query back; `errors.Is` and `errors.As` still find the context errors,
`*url.Error`, `*azcore.ResponseError` and `*googleapi.Error`. The Azure clients
don't follow redirects, which would send the URL along in the `Referer` header.
Google's resumable uploads have the same problem with `upload_id`. S3 signs in
headers, and its errors hold no credential. New code that calls an Azure client
uses `objectstore.AzureClientOptions`, `CheckAzureEndpoint` and `CleanErr`.

If a SAS token has been in a log or a message, a new token is not enough: the
old one works until it expires. Cancel it by rotating the storage account key
that signed it (this ends every token signed with that key, and every client
that uses the key) or, if it was made from a stored access policy, by removing
that policy. Only a token that expires soon can be left to run out.

Not yet covered: the data-converter, data-filter and remote-agent error
events (backlog 260).

Used so far:

- The Sitoo consumer and producer ([Sitoo](connectors/sitoo.md#the-base-url)),
  https only; the management API also checks the Sitoo `base_url` when a
  connection is started.
- The API consumer (#639, [REST API polling](connectors/api.md#which-addresses-it-will-call)),
  which allows public `http` too because its URL is free-form and public APIs
  use it, follows same-host redirects, and is checked by the management API at
  start the same way.
- The Visma consumer and producer (#661, [Visma.net](connectors/visma.md#which-addresses-it-will-call)),
  https only for both `base_url` and `token_url`, no redirects, and checked by
  the management API at start the same way.

- The HTTP producer (#660, [HTTP & Webhooks](connectors/http.md#which-addresses-it-will-call)),
  on the same terms as the API consumer (public `http` allowed, same-host
  redirects). Its mTLS client is built on the same checked dialer
  (`Options.TLSConfig`). A refused delivery is retried and then dead-lettered,
  not dropped.
- The Brightpearl consumer and producer (#667,
  [Brightpearl](connectors/brightpearl.md#the-base-url)), https only; the
  derived URL's `datacenter` and `account_code` are checked too. The check
  runs in the connectors (consumer start, sample data, every delivery) and in
  the management API at start (#708).

- The Front Systems consumer and producer (#677,
  [Front Systems](connectors/front-systems.md#the-base-url)), https only: `base_url` is
  checked when the consumer registers webhooks and on every delivery, and
  every call goes through the checked client. The management API checks it at
  start too (#708), on the same terms. `callback_url` is not checked: Front
  Systems calls it, the connector never does.

- The SAP S/4HANA consumer and producer (#678,
  [SAP S/4HANA](connectors/sap-s4hana.md#which-addresses-it-will-call)),
  https only; `host` must be a bare host name with an optional port, and the
  OAuth2 token URL is checked too. Pagination links never take the
  credential off the configured origin. The check runs in the connectors
  (consumer start, sample data, every delivery) and in the management API at
  start (#708).

- The Business Central consumer and producer (#686,
  [Business Central](connectors/business-central.md#which-addresses-it-will-call)),
  https only; `api_base_url` and `token_url` (or their defaults) are checked,
  and `@odata.nextLink` never takes the token off the configured origin. The
  check runs in the connectors (consumer start, sample data, every delivery)
  and in the management API at start (#708).

Every connector that sends a credential to a tenant-supplied host is on it now
(#639). Where the management API checks at start, it calls the same function
as the connector (`pkg/vismaurl` for Visma, `pkg/connectorurl` for
Brightpearl, Front Systems, SAP S/4HANA and Business Central), so the two
cannot drift.

For local development with a mock upstream, the operator can set
`ALLOW_PRIVATE_UPSTREAMS=true` on the service to allow private addresses (and
`http` for the connectors that are https only), and on `management-api` for
the start check. `docker-compose.yml` sets it to true on `management-api` and
the connectors that have a mock (the dev stack only, #720); nothing under
`infrastructure/` sets it. A node cannot set it, and it must stay off in
production.

## Connector editor endpoints (#753)

The builder tests and previews a draft node before it is saved: Test
Connection, sample data, schema discovery, the converter's Test Transform.
The connectors serve these on their auxiliary port (`/test-connection/`,
`/sample-data/`, `/schema/`). Those handlers dial the host the body names,
with the credentials in the body, and several resolve stored secrets for the
`tenant_id` in the body, the database connectors' among them (#887). The
ports are ClusterIP Services on no Ingress, so the internet cannot reach
them, but every pod in the cluster can.

- The browser calls the management API (`POST /api/v1/connections/test`,
  `/api/v1/connector-sample/{source}`, `/api/v1/schema-discovery/{source}`,
  `/api/v1/converter-preview`), never a worker port. Each needs a session
  with the editor role in the workspace.
- The API sets `tenant_id` from the session on every body it forwards,
  replacing whatever the draft sent, so a draft cannot have a connector
  resolve another workspace's secret.
- A stored secret is resolved with the same list and rules as when the
  pipeline runs ("Where a secret may be referenced" above), and goes to the
  host in the draft, as it does when a node with that host is started (#869).
  The database connectors refuse a reference in a body without a
  `tenant_id`, and answer the same for an unknown id and another
  workspace's, without dialling anything.
- The API applies the URL rules a start applies (`pkg/safeurl`,
  `pkg/connectorurl`) before the connector is called. The connectors check
  again at dial time. The rules read a setting in any case
  (`API_BASE_URL` is `api_base_url`), as the connectors' JSON decoding
  does, and refuse a setting spelled twice.
- Salesforce's `instance_url` gets the bearer token from the tenant's
  OAuth grant, so it must be an https origin on a Salesforce domain: a host
  under `salesforce.com` or `force.com` (My Domain, sandbox, developer and
  scratch orgs, legacy instances, Lightning). The API checks it at start
  and on every editor call, for both Salesforce connectors;
  salesforce-consumer checks it again before every request. When
  Salesforce answers with an error, the consumer reports the status and
  Salesforce's error code, never the body. With `ALLOW_PRIVATE_UPSTREAMS`
  a literal IP address or localhost is accepted too, for a local mock.
  Government Cloud and China-hosted orgs are not on the list.
- The connectors answer only a request carrying `WORKER_AUX_TOKEN` in
  `X-Worker-Aux-Token`, compared in constant time (`pkg/workerauth`). Without
  it they answer 401; with no token configured they refuse every call (503)
  and log it at start. They send no CORS headers. The API and the
  connectors log a warning at start when the token is docker-compose's dev
  value.
- The upstream address is built from the API's own tables and
  `WORKER_ADDR_TEMPLATE`, never from the request. The API does not follow a
  redirect from a worker, since net/http would forward the token header to
  the new location.

Not covered yet: salesforce-producer does not check `instance_url` itself
(the API does, at start). Postgres, SFTP, Kafka and RabbitMQ hosts have no
private-address rule, at test time or at run time, and the SSE `/events/`
streams and data-converter's `/preview/` do not check the token (the API
proxies them; the preview dials nothing and resolves no secret).
webhook-consumer's `/tunnel/` routes (start a cloudflared quick tunnel,
register a webhook URL) are a dev tool the builder uses only in dev, but
they are registered and open on every pod. A NetworkPolicy that lets only
the management API reach the aux ports would add a second layer; that is a
manifest change. All three are in `plans/backlog.md`.

## Threat model

In scope:
- Database dump leak → all credentials remain encrypted, requiring the
  master key to recover.
- Casual read access to the DB → no plaintext visible.
- A misconfigured backup that includes Postgres but not the secret
  manager → same as above.

Out of scope (planned for later phases):
- Compromise of a service host (the master key is in memory).
- KMS/HSM-managed master key. The env-var design is intentional first
  step; envelope encryption against a cloud KMS is tracked separately as
  part of Phase 5.

## Verification

After deploying:

```bash
# 1. Management-api refuses to start without the key.
ENCRYPTION_KEY="" docker compose up management-api  # expect Fatal

# 2. Create a secret.
curl -X POST localhost:3000/api/v1/secrets \
  -H "X-Tenant-ID: $TENANT" -H "Authorization: Bearer $API_KEY" \
  -d '{"name":"pg-pwd","value":"hunter2"}'

# 3. Read it back — value must NOT appear in the response.
curl localhost:3000/api/v1/secrets/$ID \
  -H "X-Tenant-ID: $TENANT" -H "Authorization: Bearer $API_KEY"

# 4. Verify the database holds ciphertext only.
psql -c "SELECT ciphertext FROM secrets WHERE id = '$ID'"
# expected: aes256:<base64...>
```

## Gateway rate limiting (Phase 3G, #90)

Application quotas (#74) protect downstream resources, but they run *inside* the
management API — a misbehaving client can still saturate the API before a quota
check executes. The **gateway** (Traefik) adds edge protection: it rejects
excess traffic with **429 + `Retry-After` before the request ever reaches the
app**.

### Model
- **Per-tenant, per-plan.** Three rate-limit middlewares — `rl-free`, `rl-pro`,
  `rl-enterprise` — with increasing `average` (sustained req/s) and `burst`.
- **Keyed off `X-Tenant-ID`** (`sourceCriterion.requestHeaderName`), so every
  tenant gets an **independent token bucket** — one tenant being throttled never
  affects another. We key on the tenant id (not the raw API key) because the
  platform stores only API-key *hashes*; `X-Tenant-ID` is non-secret and the
  management API already requires it, so per-plan routing needs no secret
  material. (`X-API-Key` keying remains available for the API-key data path.)
- **429 + `Retry-After` come from Traefik**, not the app.

### How a plan change propagates (< 30s, no restart)
`PUT /api/v1/tenants/{id}/plan` (owner-only) updates `subscription_plan`, then
the management API **regenerates the Traefik dynamic config**
(`tenants.yml`, one router per tenant matched on `X-Tenant-ID` → the plan's
middleware) and writes it **atomically** (temp + rename) into the file-provider
directory it shares with Traefik. Traefik's file watcher hot-reloads in ~1–2s —
no restart. Seeded from all tenants' plans on management-API startup. Writes are
**env-gated** on `TRAEFIK_DYNAMIC_DIR`, so deployments without a gateway are
unaffected.

- Compose: `traefik` fronts the API on host `:8090`; base config in
  `infrastructure/traefik/`; the shared dir is `infrastructure/traefik/dynamic/`.
- Kubernetes: `Middleware` CRDs in `infrastructure/kubernetes/traefik/`; the same
  generated `tenants.yml` is written to a shared file-provider volume. These
  manifests aren't wired up: no script applies them, and the Kubernetes
  management-api manifests don't set `TRAEFIK_DYNAMIC_DIR`. Production (AKS)
  runs ingress-nginx, not Traefik, so it has no per-plan gateway rate limit.
  The limits in the services themselves still apply there: the application
  quotas, the failed-attempt limits on login and sign-up (on by default,
  `src/pkg/managementapi/auth_limit.go`), the failed-attempt limit on
  remote-agent registration (`src/cmd/remote-agent/register.go`), and the
  per-connection rate limit on the tenant data endpoint
  (`ConnectionRateLimiter`, `src/pkg/managementapi/rate_limiter.go`).

### Observability
Traefik exposes Prometheus metrics (scrape job `traefik` →
`traefik_service_requests_total`, `traefik_service_request_duration_seconds`,
rate-limit drops), visible in Grafana alongside the app metrics (#84).

### Verify (hosted)

See [`docs/operator/webhook-mtls.md`](operator/webhook-mtls.md): the rollout,
curl checks with and without a certificate, a forged `ssl-client-cert`, and
the rollback.

### Verify (compose)
```bash
docker compose up -d traefik management-api postgres-management nats prometheus
# Free tier is intentionally low for the demo (avg 5 / burst 10). Burst past it:
for i in $(seq 1 30); do
  curl -s -o /dev/null -w "%{http_code} " \
    -H "X-Tenant-ID: tenant-A" http://localhost:8090/api/v1/health
done            # expect a run of 200s then 429s
# A 429 response carries Retry-After and Server: traefik. A different
# X-Tenant-ID (tenant-B) is unaffected — independent buckets.
```

## Mutual TLS for HTTP connectors (Phase 3F, #89)

High-security integrations (banking, public sector) require mutual TLS: the
inbound **webhook consumer** must reject callers that do not present a valid
client certificate, and the outbound **http producer** must present a client
certificate to mTLS-required endpoints. mTLS is opt-in per connection, keyed off
cert material stored as tenant secrets — no new secret plumbing (it reuses the
`*_secret_id` resolution from #66).

### Config surface

Add a `tls` block to the connector node's `config` (alongside `http`). Each
field is a reference to a secret holding PEM text; the worker resolves it to
plaintext at connection-start / send time (the resolver replaces a `*_secret_id`
key with the de-suffixed key, e.g. `cert_secret_id` → `cert`):

| Field                 | Consumer (webhook)                          | Producer (http)                                   |
|-----------------------|---------------------------------------------|---------------------------------------------------|
| `client_ca_secret_id` | **required** — CA that signs accepted client certs | optional — server CA to trust (empty → system roots) |
| `cert_secret_id`      | n/a (listener cert comes from env)          | **required** — client cert presented to the endpoint |
| `key_secret_id`       | n/a                                         | **required** — private key for `cert`             |

Example consumer node config (after the CA secret is stored):

```json
{ "type": "http", "tls": { "client_ca_secret_id": "<secret-uuid>" } }
```

The `tls` block is settable today via the connections API; UI cert pickers are a
follow-up. On the hosted service a consumer `client_ca_secret_id` is refused
(400, on save and on start) until the mTLS edge is rolled out: the management
API takes it only with `WEBHOOK_MTLS_ENABLED=true` (#839,
[`docs/operator/webhook-mtls.md`](operator/webhook-mtls.md)). The webhook consumer's own server identity comes from
`WEBHOOK_TLS_CERT_FILE` / `WEBHOOK_TLS_KEY_FILE`; if unset it generates a
self-signed cert (dev only) — mTLS security here comes from verifying the
**client** cert, not from the client trusting the server cert.

### Behaviour

- **Consumer, hosted (edge, #454):** the client certificate is checked at
  ingress-nginx and again in the worker. The Ingress `vrsky-webhooks-mtls`
  (`infrastructure/kubernetes/ingress/webhooks-mtls-ingress.yaml`) serves its
  own host, because `auth-tls-*` applies per host and the UI host must not ask
  browsers for certificates. It sets `auth-tls-verify-client: "on"` against the
  CA bundle in the Secret `webhook-client-ca` (every tenant's webhook client
  CA) and `auth-tls-pass-certificate-to-upstream`, so nginx writes the
  verified leaf into `ssl-client-cert` and `SUCCESS` into `ssl-client-verify`,
  replacing any copy the caller sent. It proxies to the worker's edge port
  (`WORKER_MTLS_EDGE_PORT`, 9102) over TLS, presenting its own client
  certificate (`proxy-ssl-secret`, from a private CA cert-manager runs:
  `webhook-edge-tls.yaml`). That listener requires and verifies that
  certificate (`RequireAndVerifyClientCert`, client-auth EKU), so nothing else
  in the cluster can set the header; an optional NetworkPolicy also limits the
  port to ingress-nginx. The handler then requires exactly one
  `ssl-client-verify: SUCCESS` and exactly one `ssl-client-cert`, URL-decodes
  it, accepts exactly one PEM `CERTIFICATE` and nothing else, parses it and
  verifies it against the **connection's own** CA. `SUCCESS` alone is never
  enough: the bundle holds every tenant's CA. Only the subject and SHA-256
  fingerprint are logged. No other port reads the header, and no other
  Ingress may route to 9102: on a host without `auth-tls` nginx passes a
  caller's `ssl-client-cert` through. Guard tests in
  `src/pkg/managementapi/webhook_mtls_edge_guard_test.go` pin the annotations,
  the routes, the certificate usages and the deployment wiring.
- **Consumer, direct (compose):** when `WORKER_MTLS_PORT` is set (9101 in compose) the worker runs
  a dedicated TLS listener that demands *a* client cert at the handshake
  (`RequireAnyClientCert`) — a caller that presents none is refused at the TLS
  layer (no HTTP response). For a connection with `tls.client_ca`, the handler
  then verifies the presented cert chains to that per-connection CA (client-auth
  EKU only) and rejects with **401** if it does not. The same check also runs on
  the plain aux port (9100), where `r.TLS == nil` counts as "no cert" → **401** —
  so an mTLS connection cannot be reached unauthenticated over plain HTTP. This
  port reads the certificate from the TLS connection only, never from a
  header. Production does not set `WORKER_MTLS_PORT` (a guard test checks).
- **Producer:** when a node has a `tls` block with a resolved `cert`/`key`, the
  worker builds a dedicated `http.Client` that presents that client cert (and
  trusts `client_ca` as the server root if supplied), reused for every send.
- A connection with no `tls` block behaves exactly as before.
- Rejections increment `webhook_client_cert_failures_total{connection_id,reason}`
  (`reason` = `missing_cert` | `untrusted_cert` | `malformed_cert` |
  `untrusted_edge`; the last two only on the edge port).
- A tenant's certificate opens only connections whose CA it chains to. Two
  tenants who configure the same CA can reach each other's mTLS webhooks
  (#797 adds a per-connection pin).

### Verify (compose)

```bash
# 1. Throwaway CA + server + client certs.
openssl ecparam -genkey -name prime256v1 -out ca.key
openssl req -x509 -new -key ca.key -sha256 -days 1 -subj "/CN=test-ca" -out ca.crt
openssl ecparam -genkey -name prime256v1 -out client.key
openssl req -new -key client.key -subj "/CN=client" -out client.csr
openssl x509 -req -in client.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 1 -out client.crt

# 2. Store ca.crt as a tenant secret and put its id in the consumer node's
#    tls.client_ca_secret_id, then start a webhook→http connection.

# 3. No client cert → TLS handshake refused (RequireAnyClientCert, no HTTP
#    response — curl exits 35/56); valid client cert → 202.
curl -k https://localhost:9101/webhook/<conn-id> -d '{"x":1}'                       # handshake refused
curl -k --cert client.crt --key client.key https://localhost:9101/webhook/<conn-id> -d '{"x":1}'  # 202
# A cert signed by a different CA completes the handshake but fails app-layer
# verification → 401. (macOS system curl uses LibreSSL, which mishandles EC
# client keys with "bad decrypt"; use an OpenSSL-based curl to test.)
```
