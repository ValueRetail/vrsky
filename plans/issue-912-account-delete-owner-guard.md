# #912: account deletion keeps the last-owner guard and runs in one transaction

## Goal

`DELETE /api/v1/auth/me` (`PostgresRepository.DeleteUser`) ran six
statements on the pool, outside a transaction, and ignored the errors of
four. It deleted all of the user's `user_tenant_roles` rows without the
last-owner check that member removal has. A user who was the only `owner`
of a workspace somebody else created could leave it with no owner, and a
failure partway left a half-deleted account (sessions ended, tokens and
memberships gone, user row still there).

## Acceptance criteria (from the issue)

- Deletion runs in one transaction; every statement's error is handled.
- It takes `lockTenantRoles` (#776) for each membership, in a fixed order,
  and refuses with 409 where the user is the last owner.
- Postgres tests through `src/pkg/testdb`: last owner refused and nothing
  deleted; a failure partway rolls back; a concurrent demote plus delete
  can't leave a workspace with no owner (deterministic, held-lock style).
  Mutation run on the guard.
- Backlog item 249 struck.

## Touched

- `src/pkg/managementapi/repo_user.go`: `DeleteUser` in one transaction.
- `src/pkg/managementapi/auth_handler.go`: `ErrLastOwner` is a 409
  `LastOwner`, with a failed `account_deleted` row in the security log.
- `src/pkg/managementapi/openapi_registry.go`: summary names the 409.
- Tests: `account_delete_db_test.go` (Postgres), a handler test for the 409.
- Docs: `docs/guide/workspaces-and-members.md`, `docs/llms-full.txt`,
  `docs/SECURITY.md` (event table).
- `plans/backlog.md`: strike 249, add new findings.

## Order inside the transaction

1. `SELECT … FROM users WHERE id = $1 FOR UPDATE`. No row: `ErrUserNotFound`.
   Holding the user row blocks any new membership for this user (the
   insert's foreign-key check needs `FOR KEY SHARE` on it), so the set of
   memberships read next can't grow before commit.
2. Read every workspace the user is a member of or created
   (`tenants.owner_id`), ordered by tenant id, and call `lockTenantRoles` on
   each in that order. Same per-tenant lock as `SetTenantMemberRole` and
   `RemoveTenantMember`, so a demote and a delete on the same workspace
   queue behind each other; the fixed tenant order means two account
   deletions never deadlock on each other's workspaces. Created workspaces
   are locked too, so the cascade later only deletes rows this transaction
   already holds.
3. For each workspace the user did not create: if they are an owner and no
   other member is, return `ErrLastOwner` (rolls back, nothing deleted).
4. End sessions, delete verification and reset tokens (errors handled).
5. Delete pending invites of created workspaces in their own statement,
   before the workspace itself. `AcceptInvite` locks the invite and then
   the workspace row (the membership insert's FK check); deleting the
   workspace first would take them in the opposite order and could deadlock
   (comment on #912 from the #911 review).
6. Delete the created workspaces, then the user. The user's other
   membership rows go with the user (`ON DELETE CASCADE`); the explicit
   `DELETE FROM user_tenant_roles` went away since the cascade does it and
   the rows are already locked.
7. Commit.

## Decisions made without asking

- Workspaces the user created (`tenants.owner_id`) are still deleted with
  the account, as before, whatever other members they have. That is the
  existing behaviour and changing it is a product call, not part of this
  bug: the guard is only for workspaces the user did not create, which are
  the ones that could be left ownerless. Logged as a backlog item for a
  human to decide.
- The 409 reuses `ErrLastOwner` and the `LastOwner` code from the member
  routes. The message says to promote another owner first; it doesn't name
  the workspace (a single generic message is enough for the one UI caller,
  which today swallows the error anyway, see backlog).
- The refused attempt writes an `account_deleted` row with status `failed`
  and reason `last owner of a workspace`, like a failed password change.
- `auth.ErrUserNotFound` from the repository stays a 500, as before (the
  session was valid a moment earlier, so this is a race with another
  delete and not worth a new code).
- The explicit deletes of verification and reset tokens are kept (with
  errors handled) even though the cascade covers them: minimal change.

## Risks

- A deadlock between an account deletion and an invite accept into a
  workspace the same user created, at the same instant, is still possible
  (the accept holds the invite and waits on the user row). Postgres aborts
  one side; the other succeeds. Not worth more locking.
- Deleting a created workspace still fails on tables that reference
  `tenants` without `ON DELETE CASCADE` (`provisioning_jobs`,
  `tenant_data_access_log`). Before, that left a half-deleted account; now
  the whole deletion rolls back with a 500. Fixing the foreign keys is a
  migration and out of scope; logged as a backlog item.

## Verification

- Postgres tests (`account_delete_db_test.go`): plain delete removes user,
  memberships, sessions and created workspace; last owner refused with
  nothing changed; a second owner present lets it through; a failure partway
  (a trigger that raises on the user delete) rolls back everything; a held
  demote of the other owner makes the delete wait and then refuse, and a
  held delete makes the demote wait and then refuse; an invite accept held
  open on a created workspace makes the delete wait, and both finish (with
  the invites-first statement removed this deadlocks); two owners deleting
  their accounts at once leave one owner.
- Handler test: `ErrLastOwner` is a 409 `LastOwner`.
- Mutation: drop the guard, the last-owner and concurrent tests fail.
- `go build`, `go vet`, `golangci-lint run`, `go test -race`,
  `make lint-tenant`, `make lint-connector`.
