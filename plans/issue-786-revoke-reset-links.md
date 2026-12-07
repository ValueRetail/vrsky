# #786: a reset or a password change revokes the user's other reset links

## Goal

A successful password reset marked only the presented link as used, and a
password change touched no reset link at all. Any other unexpired link the
user had (requested twice, or one that leaked) could still set a new
password after the owner had reset or changed it.

## Acceptance criteria (from the issue)

- A successful reset revokes the user's other open reset links in the same
  transaction as the password write.
- `ChangeUserPassword` revokes them too, in the same transaction.
- Postgres tests (`src/pkg/testdb`): two links, use one, the other answers
  "already used"; change the password, an earlier link no longer works.
  Both fail on the old code (mutation run).
- The user-facing answers stay as they are; nothing tells the user whether
  other links existed.

## Touched

- `src/pkg/managementapi/repo_user.go`: `revokePasswordResetTokens`, called
  from `UsePasswordResetToken` and `ChangeUserPassword`; the reset locks the
  user row before the token row.
- `src/pkg/managementapi/password_reset_revoke_db_test.go` (new, Postgres).
- `src/pkg/managementapi/auth_race_sweep_db_test.go`: the "changes race a
  reset" case asserted the old behaviour, where a change that committed
  first left the reset link usable and the reset then overwrote it. Now a
  change that commits first revokes the link, so the case asserts exactly
  one writer among the reset and the changes, and the stored password is
  the winner's.
- `docs/SECURITY.md`: the "Concurrent requests on one credential" list.
- `docs/guide/troubleshooting.md` and its copy in `docs/llms-full.txt`,
  `docs/operator/mail.md`: other links stop working after a reset or a
  change.
- No `plans/backlog.md` line covers this issue.

## Design

Revoking is one statement, run inside the transaction that writes the
password:

```sql
UPDATE password_reset_tokens SET used_at = $now
WHERE user_id = $1 AND used_at IS NULL AND expires_at > $now
```

A revoked link looks exactly like a spent one, so it gets today's answer
for a spent link, `400 TokenUsed` "reset link already used". The success
answers of reset and change are unchanged.

### Lock order

With the revoke, two resets of one user with two different links would
deadlock under the old order: each holds its own token row (`FOR UPDATE`)
and the revoke then waits for the other's. So the reset now locks the user
row first (`FOR NO KEY UPDATE`, the lock its own password `UPDATE` takes
anyway), then the token row. Every writer of a user's reset tokens goes
user row first, token rows second:

- reset: user `FOR NO KEY UPDATE`, token `FOR UPDATE`, revoke.
- change: `UPDATE users` (same lock), sessions, revoke.
- account delete (#912): user `FOR UPDATE`, then deletes the tokens.

Of two resets with different links, the second waits on the user row,
then finds its link revoked and answers "already used". A change and a
reset queue on the user row the same way; whichever commits second is
refused (`409 PasswordChanged` or "already used"), as since #776.
`FOR NO KEY UPDATE` does not conflict with `FOR KEY SHARE`, so new
sessions and new reset links (foreign-key inserts) aren't blocked by it.

The user id is read from the token first without a lock, then the user
row is locked, then the token row is locked and checked as before. If the
user is gone by then, the token went with it (cascade), and the answer is
the usual invalid-link one.

## Decisions

- Expired, unused links are left alone. They already can't be used, and
  revoking them would change their answer from "expired" to "already
  used". The presented link is still marked by id, so a link that expires
  between the check and the write is spent all the same.
- Asking for a new reset link does not revoke the earlier ones.
  Forgot-password is unauthenticated: if issuing a link revoked the others,
  anyone who knows the address could cancel the link the owner is about to
  use. The leftover links are dealt with when one of them is used or the
  password changes, which is what this issue asks for.
- No migration, no API change.

## Verification

- New Postgres tests (`password_reset_revoke_db_test.go`):
  - two links, reset with one, the other answers `ErrTokenUsed` and the
    password stays the first reset's;
  - two links, change the password, both answer `ErrTokenUsed`, password
    stays the changed one; an expired link still answers `ErrTokenExpired`;
  - another user's link is untouched by either;
  - two links used at once (race, several rounds): one wins, the other
    gets `ErrTokenUsed`, no deadlock;
  - handler level: the second link gets `400 TokenUsed`, same body as a
    spent link.
- Mutation runs: revoke call removed from each path; lock order reverted
  (expect deadlock in the race test).
- `go build`, `go vet`, `golangci-lint`, `go test -race`, `make lint-tenant`.
