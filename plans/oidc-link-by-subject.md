# SSO off by default, and no linking by email

A P0 auth fix, tracked privately rather than in a public issue. This is a
partial fix: it switches SSO off by default and removes linking by email.
More SSO work follows in another PR; SSO stays off on the hosted service
for now. No production workspace uses SSO (owner decision, 2026-12-03).

## Goal

The OIDC callback must not attach an existing VRSky account to a
workspace-configured identity provider because the IdP asserts the same
email. An account is found by `(oidc_provider, oidc_subject)` and nothing
else. New accounts are only created for an email the IdP says it verified.
And SSO as a whole is off unless the operator switches it on.

## Acceptance criteria

1. No user has the IdP's `(issuer, sub)` and a user with the asserted email
   exists: the callback refuses with 403 `AccountExists` and the fixed
   message "an account with this email already exists; sign in with your
   password". It writes an `oidc_login` / `denied` audit row with a fixed
   reason, mints no session, and leaves the user row (including
   `oidc_provider` / `oidc_subject`) unchanged. This holds for password
   accounts and for SSO-only accounts (no password) linked to another IdP.
2. No user has the `(issuer, sub)`, no user has the email, and the ID token
   lacks `email_verified: true` (JSON `true` or exactly the string
   `"true"`): refused with 403 `EmailNotVerified`, `denied` audit row, no
   user created.
3. A user already linked to `(issuer, sub)` signs in as before, whatever the
   token says about `email_verified`.
4. First sign-in with a verified, unused email: a user is created and
   linked, a session is minted. The callback adds no tenant membership (see
   below); the test asserts the new user is in no workspace other than the
   config's own.
5. docs/SECURITY.md says how OIDC accounts are linked, and tells operators
   that new SSO users need the IdP to send `email_verified: true`.
6. `OIDC_SSO_ENABLED` (management API), off unless exactly `"true"`. While
   off: the availability, login and callback routes answer 403
   `SSODisabled` ("single sign-on is not enabled on this service"); `PUT
   /api/v1/tenants/{tenant_id}/oidc` answers the same; `GET` and `DELETE`
   on that path still work; no user, session or audit row is written. One
   startup log line says whether SSO is on. The login page hides its SSO
   section unless the API says SSO is on. With it on, everything above
   behaves as before.

## Touched

- `src/pkg/managementapi/auth_oidc.go`: `findOrProvisionOIDCUser` drops the
  email fallback and checks `email_verified` before creating a user; the
  callback maps the two refusals to 403s with audit rows.
- `src/pkg/managementapi/auth_oidc_db_test.go` (new): callback tests against
  Postgres (`testdb`) and the fake IdP from #896's
  `auth_route_limit_db_test.go`, which gains `setClaims` so a test can pick
  `sub`, `email` and `email_verified`.
- `src/pkg/managementapi/auth_oidc.go` also: `OIDC_SSO_ENABLED`,
  `OIDCEnabledFromEnv`, `SetOIDCEnabled`, the `refuseOIDCDisabled` gate and
  a new public `GET /api/v1/auth/oidc/status`; `oidc_admin_handler.go` gates
  the upsert; `handler.go` (field and route), `openapi_registry.go`,
  `cmd/management-api/main.go` (`configureSSO`, called by `setupServer`,
  reads the setting and logs the line; `sso_wiring_test.go` pins it).
- `src/pkg/managementapi/auth_oidc_disabled_db_test.go` (new), a unit test
  in `auth_oidc_test.go`; the existing OIDC DB tests switch SSO on.
- `ui/src/pages/LoginPage.tsx` and its test.
- `docs/SECURITY.md`, `docs/operator/troubleshooting.md`,
  `docs/guide/getting-started.md`, `docs/llms-full.txt` (rebuilt from
  `docs/guide/`, which also picks up earlier guide changes it had missed),
  `plans/backlog.md`.

## Decisions made without asking

- Refuse rather than link. There is no "link SSO to my signed-in account"
  flow today (no route or UI for it), so the message points at password
  sign-in and the flow goes to the backlog (item 243).
- `email_verified` is required only on the create path. A user already
  linked by subject is identified by the subject; requiring the claim there
  would lock out linked users of IdPs that don't send it, for no gain.
- `findOrProvisionOIDCUser` loses its unused `cfg` parameter and gains
  `emailVerified`.
- The existing-email check runs before the `email_verified` check, so the
  audit reason names the real cause.
- Auto-provisioning stays, without the `allowed_domains` gate. The admin
  who sets up the IdP also sets `allowed_domains`, and nothing verifies
  that the workspace owns those domains, so requiring a non-empty list
  would not stop a hostile admin. It would break workspaces that use SSO
  without the list. Tightening auto-provisioning properly (domain
  verification or invite-bound provisioning) is backlog item 244.
- Tenant membership: the callback creates the user and grants no
  membership in any workspace; `default_role` is stored but unused. That is
  unchanged here (a new user joins through an invite or member-add, as
  before). Backlog item 245.
- The refusal tells the caller that an account with the email exists. Any
  workspace admin can already learn that through member-add, so this adds
  no new disclosure.
- `email_verified` is decoded as any JSON value and counts only when it is
  `true` or exactly the string `"true"`. On main it was a Go bool, so a
  string claim made `Claims()` fail and the whole sign-in answered 401,
  linked users included. Accepting the string was a two-line change; any
  other value (`"TRUE"`, `"false"`, a number) counts as unverified.
  Linked users don't depend on the claim, so a string claim no longer
  blocks them either.
- Status codes: 403 for both refusals, same as the existing
  `DomainNotAllowed` denial.
- SSO switch: a field on the handler, off in `NewHandler`; only main turns
  it on, from `OIDC_SSO_ENABLED == "true"` (not trimmed, not
  case-folded). No Kubernetes manifest sets it, so production is off with
  no deploy change.
- The gate runs first in each handler, before #896's limiter: a refusal
  does no work, writes no audit row and spends no attempt. There is nothing
  for the limit to protect, and writing a row per refusal would bring back
  the log flood #770 limits.
- 403 `SSODisabled` for the config upsert too (the brief allowed 409 or
  403); one code and message everywhere is simpler for the UI and for
  operators.
- The UI learns the switch from a new public `GET
  /api/v1/auth/oidc/status` (`{"enabled": bool}`, no database work). The
  per-slug availability route can't say it before a slug is typed. The
  login page hides the whole SSO section unless the answer is `true`,
  including when the request fails. There is no SSO settings form in the
  UI today (config is API-only), so there was none to hide.

## Risks

- IdPs that don't send `email_verified` can no longer create new users
  through SSO; already linked users are unaffected. Microsoft Entra ID may
  not send the claim by default; not checked against a live tenant.
  Backlog item 246 covers Entra's own verified-domain claim.
- A user who used to sign in by SSO through the email fallback and was
  linked that way keeps working (they are linked by subject now). A
  password user who never signed in by SSO can't start using SSO until the
  link flow exists.
- #896 (rate limits) landed first and is rebased under this change. Its
  limiter calls are untouched. The two new refusals return before the
  session is minted, so they spend the callback's per-address allowance
  like every other failure there; only a session refunds it.

## Verification

From `src/`: `go build ./...`, `go vet ./...`, `golangci-lint run`,
`make lint-tenant`, `make lint-connector`, and
`go test -race -count=1 ./pkg/managementapi/...` with
`VRSKY_TEST_POSTGRES_URL` pointing at a throwaway `postgres:16-alpine`
container. Mutation: restore the email fallback and confirm the takeover
test fails; remove each SSO gate (all, callback only, upsert only), move
the login gate after the limiter, and fold the env value's case, and
confirm a test fails each time. UI: `npx tsc -b`, `npm run lint`,
`npm run build`, `npx vitest run --coverage`, plus a mutation that always
shows the SSO section.
