# #887: the database editor uses the stored password

Issue: ValueRetail/vrsky#887. Found in #753 (PR #883); builds on the secret
allowlist of #853 (PR #868).

## What is wrong

A saved database node holds `password_secret_id` and no `password`. The
running connector resolves the reference; the editor endpoints decode
`password` and nothing else, so they sign in with an empty password.

| Endpoint | Service | Builder call | Saved node today |
|---|---|---|---|
| `/test-connection/` | db-consumer | Test Connection, source | `pq: password authentication failed for user …` |
| `/sample-data/` | db-consumer | Fetch sample data, converter Test Transform | the same |
| `/schema/` | db-consumer | Discover schema (columns; the table list comes from Test Connection) | the same |
| `/test-connection/` | db-producer | Test Connection, destination | the same |

Those four are all the editor endpoints the two services have. `/events/` on
both resolves nothing and dials nothing.

There are two halves. The workers never look at the reference, and the
builder never sends it: both Test Connection bodies, Discover schema and the
Test Transform sample copy the settings field by field and leave
`password_secret_id` out. Only the filter's sample call sends the whole
block.

Both services speak PostgreSQL only (`sql.Open("postgres", …)`), so there is
no second database type to cover.

## What changes

- `withStoredPassword` in `src/cmd/db-consumer` and `src/cmd/db-producer`
  wraps each editor handler where it is registered. It resolves the body's
  references with `crypto.ResolveBlockSecrets(…, "database", …)`, the same
  allowlist and code the running connector uses, for the `tenant_id` the
  management API set, and hands the handler a body with `password` in it.
- The builder sends `password_secret_id` and `sslmode` along in the four
  calls. `sslmode` is not decoration: the editor has no field for it, so
  Test Connection used `disable` for a node saved with `verify-full`. With a
  stored password in play that would send it over a plain connection the
  running pipeline never makes.

No change to the management API: it already forwards the block as it is and
sets `tenant_id` from the session.

## Rules

- **Tenant.** Only the body's `tenant_id`, which the API overwrites from the
  checked session. A body with a reference and no tenant is refused before
  anything is dialled; a body with a typed password does not need one.
- **Precedence.** The stored reference wins over `password`, as in the
  running connector. Typing in the password box drops the reference from the
  node (`SecretInput`), so what is typed is what is tested.
- **Unknown id and another workspace's id** get the same answer, `stored
  secret not found`, and nothing is dialled.
- **The host.** The password goes to the host in the body, as it does for the
  other connectors whose editor calls resolve a stored secret, and as it does
  when a changed node is started. Same role (editor) for both. Binding a
  secret to its connection is #869.
- **Error texts** go through `safeurl.TenantTextLogged`.

## Acceptance criteria

- A node with `password_secret_id` and no `password` works in all four
  endpoints, through the routes the services register.
- Typed password only, with and without a tenant: as before.
- Both present: the stored one is used, in the endpoint and in the running
  connector.
- Another workspace's id is refused with the same answer as an unknown id,
  and no connection is opened.
- A reference without a tenant is refused, and no connection is opened.
- A `{secret:}` placeholder is refused, naming the setting.
- No password in any answer or log line.
- The builder sends the reference for a saved node and the typed value for
  an edited one, and the node's `sslmode`.

## Files

- `src/cmd/db-consumer/editor_secret.go`, `service.go`; tests
- `src/cmd/db-producer/editor_secret.go`, `main.go`; tests
- `src/pkg/managementapi/db_editor_secret_test.go` (test only)
- `ui/src/components/Pipeline/{DatabaseConfigEditors,PropertyEditor}.tsx`,
  `schemaDiscovery.ts`; tests
- `docs/connectors/database.md`, `docs/SECURITY.md`, `plans/backlog.md`

## Verification

The Go checks in `CLAUDE.md`, the two packages with `-race` against a scratch
Postgres 16, the UI checks, and mutations: tenant filter dropped, reference
not resolved, precedence swapped.
