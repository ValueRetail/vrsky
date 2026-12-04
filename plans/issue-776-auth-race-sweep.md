# #776: other check-then-write auth paths (follow-up to #767)

## Goal

#767 made spending a password-reset or email-verification token atomic.
Sweep the rest of the auth code for the same shape: read a row, check it in
Go, then write in a separate statement, so two requests at once can both
pass the check. Make each such path atomic, in the style of #775.

## Acceptance criteria (from the issue)

- The PR lists every path checked, with a note on whether it is racy.
- Each racy path is atomic: a conditional `UPDATE` that checks rows
  affected, or `SELECT ... FOR UPDATE` in one transaction.
- Each fix has a Postgres test through `src/pkg/testdb` that fires
  concurrent requests behind a start barrier and checks the outcome, and the
  test fails on the old code (checked by putting the old code back).

## Paths to audit

`src/pkg/managementapi` and what it calls, plus the remote-agent gateway
(`src/cmd/remote-agent`), which owns the registration-token exchange:

- change password; login (session creation after the password check)
- password reset and email verification (#767, re-checked)
- invite accept, resend, revoke, create
- member role change and removal (the "last owner" guard), member add
- registration tokens and the agent credential flow (register, revoke,
  announce, credential lookup)
- OIDC login: state and nonce, user lookup or auto-provision, linking
- connector OAuth: state, grant revoke, token refresh
- tenant API key rotation; session validation, logout, revoke-all
- data-sharing request approve and connection revoke
- account deletion, tenant creation

## Findings that need a fix

1. **Change password.** The handler checks the current password against the
   hash read with the session, then writes the new hash and ends sessions in
   two more statements. A reset or another change in between is overwritten.
   Fix: `ChangeUserPassword` writes the hash only `WHERE password_hash =` the
   hash that was checked, and ends the sessions in the same transaction.
   No row: `ErrPasswordChanged`, answered 409.
2. **Login.** The password is checked, then a session is inserted. A reset
   or change that commits in between ends the user's sessions but not the
   one about to be inserted. Fix: `CreateSessionForPassword` locks the user
   row `FOR SHARE` where the hash is still the one checked, then inserts the
   session in the same transaction. A reset either waits for the login and
   then ends its session, or commits first and the login is refused
   (401, as a wrong password).
3. **Invite accept.** The handler reads the invite, checks pending and
   expiry, adds the member, then marks the invite accepted with no status
   condition. A revoke (or resend) in between still grants membership, and
   the accepted mark overwrites `revoked`. Fix: `AcceptInvite` locks the
   invite row by token `FOR UPDATE`, re-checks pending and expiry, adds the
   member and marks it accepted in one transaction. `MarkInviteAccepted`
   goes away (only the accept handler used it).
4. **Last owner.** `SetTenantMemberRole` and `RemoveTenantMember` run in a
   transaction but count owners with a plain `SELECT` under READ COMMITTED.
   Two owners demoting or removing each other both see two owners and the
   tenant ends with none. Fix: lock the tenant's membership rows
   (`SELECT ... FOR UPDATE`, ordered by user id so two of these never
   deadlock), then decide from what the lock returned.

Everything else on the list is atomic already or has no stored state to
race on; the PR body gives one line per path.

## Packages touched

- `src/pkg/managementapi`: `repo_user.go`, `repo_invites.go`,
  `repo_members.go`, `repository.go`, `auth_handler.go`,
  `invites_handler.go`; test fakes in `handler_test.go`,
  `auth_limit_test.go`, `auth_reset_test.go`, `invites_handler_test.go`;
  new `auth_race_sweep_db_test.go`.
- `plans/backlog.md`: out-of-scope findings.

No migration, no schema change, no change to public HTTP routes. Two new
answers in rare races: 409 `PasswordChanged` from change-password, and the
existing 409/410 invite answers from accept when the invite changed under it.

## Decisions made without asking

- `FOR UPDATE` on the invite (as #775) rather than a conditional `UPDATE`,
  so the waiting request can say which state it found.
- For the owner guard, lock all of the tenant's membership rows rather than
  the tenant row: a `FOR UPDATE` on `tenants` would also block inserts into
  every table with a foreign key to it. Membership lists are small.
- Change-password now fails as a whole if ending the sessions fails (it
  ignored that error before). Same rule as #775's reset.
- Login refused by the guard answers as a wrong password (401) and writes a
  failed row with reason "password changed during login".
- The per-request role check in the tenant middleware (an owner demoted
  while their request is in flight) is not changed: every endpoint
  authorises at request start, and re-checking inside each write is a
  different change.

## Risks

- Lock waits are bounded by short transactions; bcrypt runs before any of
  them, never while a lock is held.
- `FOR SHARE` on the user row during login blocks a concurrent password
  write for one insert; the reverse makes the login wait for the reset.

## Verification

From `src/`: `go build ./...`, `go vet ./...`, `golangci-lint run` on the
package, `go test -race -count=1 ./pkg/managementapi/... ./cmd/remote-agent/...`
with `VRSKY_TEST_POSTGRES_URL` on a throwaway `postgres:16-alpine`,
`make lint-tenant`, `make lint-connector`. Mutation: put each old body back,
run its race test, see it fail, restore.
