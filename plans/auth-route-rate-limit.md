# Rate-limit the public auth routes that write the security log (#770)

## Goal

Every unauthenticated route that writes `auth_audit_log` goes through the
failed-attempt limiter, so nobody can fill the security log by sending junk.
Today `GET /api/v1/auth/verify-email` (since #766) and
`GET /api/v1/auth/oidc/callback` write one row per request with no limit,
against what `refuseLimited` says the limit is for ("the log is one of the
things the limit protects").

## Sweep: public routes that write `auth_audit_log`

Writers of the table: `logAuthEvent` (`auth_handler.go`) and `refuseLimited`
(`auth_limit.go`), called from `auth_handler.go` and `auth_oidc.go` only. The
public (no session) routes among their callers:

| Route | Rows on junk | Limited before | After this change |
|---|---|---|---|
| `POST /auth/register` | yes | per address, every request | unchanged |
| `POST /auth/login` | yes | per address + per account, failures | unchanged |
| `POST /auth/forgot-password` | yes | per address + per email | unchanged |
| `GET /auth/verify-email` | every junk token | **no** | per address, failures |
| `POST /auth/reset-password` | every junk token (after a bcrypt hash) | **no** | per address, failures |
| `GET /auth/oidc/callback` | `error=`, state mismatch, exchange and id_token failures | **no** | per address, failures |
| `GET /auth/oidc/{slug}/login` | provider discovery failure | **no** | per address, failures (shares the callback's bucket) |
| `GET /auth/oidc/{slug}/available` | none | no | unchanged (writes no rows) |

Reset-password and the OIDC login start are the same pattern as the two
routes the issue names (public, one row per junk request), so they are fixed
here too. Nothing is left over for the backlog from the sweep. The
connector OAuth callback (`GET /api/v1/oauth/callback`) and
`GET /api/v1/oauth/grants/{id}/token` are public but write no
`auth_audit_log` rows.

## Acceptance criteria

1. verify-email, reset-password, the OIDC callback and the OIDC login start
   take an attempt from a per-address bucket before doing anything, and hand
   it back on success. Past the allowance they answer `429 RateLimited` with
   `Retry-After` through `refuseLimited`, before any lookup or row.
2. A block writes one `blocked` row when it starts, not one per refused
   request (`refuseLimited`'s `first`).
3. N junk requests from one address write a bounded number of rows: the
   allowance (10) of `failed` rows plus one `blocked` row, whatever N is.
   Shown against Postgres through `src/pkg/testdb`, counting real rows.
4. A genuine use is never limited from a normal address: a valid verify
   link, a valid reset and a completed OIDC login hand their attempt back,
   so any number of them in a row go through. Shown in the tests, including
   an OIDC login against a fake IdP and real Postgres.
5. Every failure path of the OIDC callback is bounded, including the state
   and nonce checks and the paths that write no row.
6. Another address is not affected by a blocked one.
7. Mutation: with the limiter removed from a route, its test fails.

## How it works (decisions)

- **Same limiter, same helper, same shape as login.** `failurelimit.Limiter`
  buckets in `authLimits`, keyed by `clientAddr(r)`, refused through
  `refuseLimited`, attempt spent before work and refunded on success. No
  new mechanism.
- **Three new buckets, all on the login-address numbers** (10 failures,
  one back per minute, `AUTH_LOGIN_MAX_FAILURES` changes them, 0 turns them
  off): `verifyEmail`, `resetPassword`, `oidc` (login start and callback
  together, since one SSO sign-in is one trip through both). Separate from
  the login bucket, so junk on one route does not lock an address out of
  password login. Separate metric labels: `endpoint="verify_email"`,
  `"reset_password"`, `"oidc_login"`, scope `address`.
- **Failures only, not every request** (unlike sign-up). These routes are
  hit by many genuine users from one office address (SSO at 9 am); counting
  every request would block an office by its own successes. A junk request
  is always a failure, so the bound on rows is the same.
- **Per address only.** No per-account or per-token key: the token or the
  IdP subject is not known until after the work, and keying on anything
  the request supplies (an email, a slug) would let one person block
  another. The address key is the existing one, so no one can pick their
  key, and nobody can lock out a different address.
- **Client address.** `clientAddr` as for login: walk the hops from the
  right (`RemoteAddr`, then `X-Forwarded-For` from its last entry) and take
  the first public one, skipping ingress-nginx and the UI pod's nginx
  (private addresses). A client-supplied `X-Forwarded-For` only adds
  entries further left, so it cannot choose its bucket. IPv6 counts as its
  /64. Audit rows use the same address. Unchanged here.
- **Where the attempt is taken.** At the top of each handler, before the
  token is read, the body parsed or the state cookie checked, as login and
  sign-up do. So every failure path is bounded, including the ones that
  write no row (missing cookies, tenant config gone, nonce mismatch,
  missing `id_token` or email claim) and the ones that make an outbound
  call (token exchange, provider discovery). Refund sits right before the
  success row and response.
- **OIDC `error=` reason capped.** The callback put the provider's `error`
  query value into `error_reason` as sent, any length (the column is
  `TEXT`). It is now cut to 64 characters (`auditText`), enough for every
  OAuth error code; the row size is part of what an attacker could fill the
  log with.
- **Every `error_reason` capped at 512 characters** (`logAuthEvent`, from
  the review). Sign-up is open, so anyone can own a workspace and point its
  SSO at a server they run; the token exchange and discovery errors carry
  that server's response body (up to 1 MiB through oauth2), and the caller
  can set the login cookies itself. Ten such rows a minute per address
  would still be gigabytes a day.

## Risks

- **Shared address.** A whole office behind one address shares each bucket.
  Ten failed verifications (old or used links), resets or SSO attempts with
  no success in between block the office on that route for about a minute.
  Same trade as login. The knob exists if it misfires.
- **Concurrent SSO from one address.** The attempt is spent before the
  token exchange (a round trip to the IdP) and handed back after it, so more
  than ten SSO callbacks from one address in flight at the same instant
  would see 429 for the eleventh. Same as login; unlikely at our size.
- **A blocked address with a valid link is refused** until an attempt is
  earned back (a minute). The limit runs before the token is looked at, as
  login refuses a right password from a blocked address. A lookup first
  would cost a database read per refused request and make the route
  different from the others.
- Counters are in memory per replica (as for all auth limits): with two
  replicas the allowance is up to twice the number.
- Many addresses (a botnet) still write rows: 10 per address, then one per
  minute plus the block row. Past 50,000 tracked addresses new ones share
  one bucket (`failurelimit.DefaultMaxKeys`), which bounds that too.

## Files

- `src/pkg/managementapi/auth_limit.go`: the buckets, metric help.
- `src/pkg/managementapi/auth_handler.go`: verify-email, reset-password,
  the `error_reason` cap in `logAuthEvent`.
- `src/pkg/managementapi/auth_oidc.go`: OIDC login start and callback,
  `error=` cap.
- Tests: `src/pkg/managementapi/auth_route_limit_db_test.go` (new);
  `auth_token_race_db_test.go` turns the limits off for its race (200
  concurrent uses of one link from one address is a race test, not a limit
  test; its assertions are unchanged).
- Docs: `docs/SECURITY.md` (limits section), `docs/operator/troubleshooting.md`.
- `plans/backlog.md` item 242: the outbound SSO calls to a workspace
  owner's issuer have no body limit or address check (found in review, out
  of scope here).

## Verification

From `src/`: `go build ./...`, `go vet ./...`, `golangci-lint run`,
`go test -race ./pkg/managementapi/... ./pkg/failurelimit/...` with
`VRSKY_TEST_POSTGRES_URL` pointing at a throwaway Postgres 16,
`make lint-tenant`, `make lint-connector`. Mutation: remove the `Take` on
verify-email and on the OIDC callback in turn, and the refund on the OIDC
callback; the new tests must fail each time.
