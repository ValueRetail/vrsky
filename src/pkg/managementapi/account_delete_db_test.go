package managementapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ValueRetail/vrsky/pkg/auth"
)

// Account deletion (#912) against a real Postgres: one transaction, and the
// last-owner guard of the member routes, under the same per-workspace lock.
// Skipped without VRSKY_TEST_POSTGRES_URL; CI sets it. Helpers (newSweepRepo,
// sweepUser, sweepSession, activeSessions, raceTokenUse) are in the #776
// race tests.

// deleteFixture is a user A with everything an account deletion touches:
// a workspace A created (with a pending invite), a workspace B created
// where A is a member, sessions and tokens.
type deleteFixture struct {
	db           *sql.DB
	repo         *PostgresRepository
	a, b         *User
	ownTenant    string // created by A
	othersTenant string // created by B, A is a member
}

func newDeleteFixture(t *testing.T, ctx context.Context, workers int, aRole, bRole string) *deleteFixture {
	t.Helper()
	db, repo := newSweepRepo(t, workers)
	f := &deleteFixture{db: db, repo: repo}
	f.a = sweepUser(t, repo, "a@example.com")
	f.b = sweepUser(t, repo, "b@example.com")
	own, err := repo.CreateTenant(ctx, f.a.ID, "A's", "a-own")
	if err != nil {
		t.Fatal(err)
	}
	others, err := repo.CreateTenant(ctx, f.b.ID, "B's", "b-own")
	if err != nil {
		t.Fatal(err)
	}
	f.ownTenant, f.othersTenant = own.ID, others.ID
	if _, err := repo.CreateInvite(ctx, f.ownTenant, "someone@example.com", "editor", f.a.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.AddTenantMember(ctx, f.othersTenant, f.a.ID, aRole); err != nil {
		t.Fatal(err)
	}
	if bRole != "owner" {
		// lint:tenant-ok — test fixture.
		if _, err := db.ExecContext(ctx, `UPDATE user_tenant_roles SET role = $3
			WHERE tenant_id = $1 AND user_id = $2`, f.othersTenant, f.b.ID, bRole); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.CreateSession(ctx, sweepSession(f.a.ID)); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateEmailVerificationToken(ctx, f.a.ID, "verify-hash", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreatePasswordResetToken(ctx, f.a.ID, "reset-hash", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	return f
}

// accountState is what an account deletion removes, counted for user A.
type accountState struct {
	users, sessions, verifyTokens, resetTokens, memberships, ownTenants, ownInvites int
}

func (f *deleteFixture) state(t *testing.T, ctx context.Context) accountState {
	t.Helper()
	var s accountState
	for _, q := range []struct {
		dst   *int
		query string
	}{
		{&s.users, `SELECT count(*) FROM users WHERE id = $1`},
		{&s.sessions, `SELECT count(*) FROM sessions WHERE user_id = $1 AND is_active`},
		{&s.verifyTokens, `SELECT count(*) FROM email_verification_tokens WHERE user_id = $1`},
		{&s.resetTokens, `SELECT count(*) FROM password_reset_tokens WHERE user_id = $1`},
		{&s.memberships, `SELECT count(*) FROM user_tenant_roles WHERE user_id = $1`},
		{&s.ownTenants, `SELECT count(*) FROM tenants WHERE owner_id = $1`},
		{&s.ownInvites, `SELECT count(*) FROM tenant_invites i JOIN tenants t ON t.id = i.tenant_id WHERE t.owner_id = $1`},
	} {
		if err := f.db.QueryRowContext(ctx, q.query, f.a.ID).Scan(q.dst); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func ownerCount(t *testing.T, ctx context.Context, db *sql.DB, tenantID string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM user_tenant_roles
		WHERE tenant_id = $1 AND role = 'owner'`, tenantID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// untouched is the fixture before any deletion: one membership in each
// workspace.
var untouched = accountState{users: 1, sessions: 1, verifyTokens: 1, resetTokens: 1, memberships: 2, ownTenants: 1, ownInvites: 1}

func TestDeleteUserDB(t *testing.T) {
	cases := []struct {
		name         string
		aRole, bRole string // in the workspace B created
		softDeleted  bool   // B's workspace is soft-deleted
		wantErr      error
		wantOwners   int // owners left in B's workspace
	}{
		{"member of another's workspace", "viewer", "owner", false, nil, 1},
		{"one of two owners of another's workspace", "owner", "owner", false, nil, 1},
		{"last owner of another's workspace is refused", "owner", "admin", false, ErrLastOwner, 1},
		{"last owner of a soft-deleted workspace", "owner", "admin", true, nil, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := tokenRaceContext(t)
			f := newDeleteFixture(t, ctx, 2, c.aRole, c.bRole)
			if c.softDeleted {
				if err := f.repo.DeleteTenant(ctx, f.othersTenant); err != nil {
					t.Fatal(err)
				}
			}
			err := f.repo.DeleteUser(ctx, f.a.ID)
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("DeleteUser: %v, want %v", err, c.wantErr)
			}
			want := accountState{}
			if c.wantErr != nil {
				want = untouched
			}
			if got := f.state(t, ctx); got != want {
				t.Fatalf("after DeleteUser: %+v, want %+v", got, want)
			}
			if got := ownerCount(t, ctx, f.db, f.othersTenant); got != c.wantOwners {
				t.Fatalf("B's workspace has %d owners, want %d", got, c.wantOwners)
			}
			var bUsers int
			if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE id = $1`, f.b.ID).Scan(&bUsers); err != nil {
				t.Fatal(err)
			}
			if bUsers != 1 {
				t.Fatal("deleting A removed B")
			}
		})
	}
}

// Workspaces the user created still go with the account, as before #912,
// even when they have another owner.
func TestDeleteUserDB_CreatedWorkspaceGoesWithTheAccount(t *testing.T) {
	ctx := tokenRaceContext(t)
	f := newDeleteFixture(t, ctx, 2, "viewer", "owner")
	if err := f.repo.AddTenantMember(ctx, f.ownTenant, f.b.ID, "owner"); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.DeleteUser(ctx, f.a.ID); err != nil {
		t.Fatal(err)
	}
	var tenants, bRows int
	if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM tenants WHERE id = $1`, f.ownTenant).Scan(&tenants); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM user_tenant_roles
		WHERE tenant_id = $1 AND user_id = $2`, f.ownTenant, f.b.ID).Scan(&bRows); err != nil {
		t.Fatal(err)
	}
	if tenants != 0 || bRows != 0 {
		t.Fatalf("A's workspace: %d rows, B's membership in it: %d, want both gone", tenants, bRows)
	}
}

func TestDeleteUserDB_UnknownUser(t *testing.T) {
	ctx := tokenRaceContext(t)
	_, repo := newSweepRepo(t, 1)
	if err := repo.DeleteUser(ctx, "00000000-0000-0000-0000-000000000000"); !errors.Is(err, auth.ErrUserNotFound) {
		t.Fatalf("DeleteUser of an unknown id: %v, want %v", err, auth.ErrUserNotFound)
	}
}

// A failure at the last statement rolls back everything before it. Before
// #912 the sessions, tokens and memberships were already gone by then.
func TestDeleteUserDB_FailurePartwayRollsBack(t *testing.T) {
	ctx := tokenRaceContext(t)
	f := newDeleteFixture(t, ctx, 2, "viewer", "owner")
	if _, err := f.db.ExecContext(ctx, `
		CREATE FUNCTION refuse_user_delete() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'user delete refused by test'; END $$;
		CREATE TRIGGER refuse_user_delete BEFORE DELETE ON users
		FOR EACH ROW EXECUTE FUNCTION refuse_user_delete();
	`); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.DeleteUser(ctx, f.a.ID); err == nil {
		t.Fatal("DeleteUser succeeded through a refusing trigger")
	}
	if got := f.state(t, ctx); got != untouched {
		t.Fatalf("after a failed DeleteUser: %+v, want %+v", got, untouched)
	}
}

// waitForLockWaiter returns once some backend in this database waits on a
// lock, and fails if done delivers first.
func waitForLockWaiter(t *testing.T, ctx context.Context, db *sql.DB, done <-chan error, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("%s finished without waiting: %v", what, err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never waited on the held lock", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A and B are the two owners of a workspace a third user C created, so
// neither deletion removes it. One side holds its change open; the other
// must wait for it and then see it, so the workspace keeps an owner
// whichever comes first.
func TestDeleteUserDB_DemoteAndDeleteKeepAnOwner(t *testing.T) {
	setup := func(t *testing.T, ctx context.Context) (*deleteFixture, string) {
		f := newDeleteFixture(t, ctx, 3, "viewer", "owner")
		c := sweepUser(t, f.repo, "c@example.com")
		tenant, err := f.repo.CreateTenant(ctx, c.ID, "C's", "c-own")
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range []*User{f.a, f.b} {
			if err := f.repo.AddTenantMember(ctx, tenant.ID, u.ID, "owner"); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.repo.SetTenantMemberRole(ctx, tenant.ID, c.ID, "viewer"); err != nil {
			t.Fatal(err)
		}
		return f, tenant.ID
	}

	t.Run("delete waits for a held demote", func(t *testing.T) {
		ctx := tokenRaceContext(t)
		f, tenantID := setup(t, ctx)
		demote, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = demote.Rollback() }()
		roles, err := lockTenantRoles(ctx, demote, tenantID)
		if err != nil {
			t.Fatal(err)
		}
		if otherOwners(roles, f.b.ID) == 0 {
			t.Fatal("fixture: B is the only owner")
		}
		// lint:tenant-ok — test: the write SetTenantMemberRole makes.
		if _, err := demote.ExecContext(ctx, `UPDATE user_tenant_roles SET role = 'viewer'
			WHERE tenant_id = $1 AND user_id = $2`, tenantID, f.b.ID); err != nil {
			t.Fatal(err)
		}

		done := make(chan error, 1)
		go func() { done <- f.repo.DeleteUser(ctx, f.a.ID) }()
		waitForLockWaiter(t, ctx, f.db, done, "the account deletion")
		if err := demote.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, ErrLastOwner) {
			t.Fatalf("delete after a held demote: %v, want %v", err, ErrLastOwner)
		}
		if got := ownerCount(t, ctx, f.db, tenantID); got != 1 {
			t.Fatalf("the workspace has %d owners, want 1", got)
		}
	})

	t.Run("demote waits for a held delete", func(t *testing.T) {
		ctx := tokenRaceContext(t)
		f, tenantID := setup(t, ctx)
		del, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = del.Rollback() }()
		if err := deleteUser(ctx, del, f.a.ID); err != nil {
			t.Fatal(err)
		}

		done := make(chan error, 1)
		go func() { done <- f.repo.SetTenantMemberRole(ctx, tenantID, f.b.ID, "viewer") }()
		waitForLockWaiter(t, ctx, f.db, done, "the demote")
		if err := del.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, ErrLastOwner) {
			t.Fatalf("demote after a held delete: %v, want %v", err, ErrLastOwner)
		}
		if got := ownerCount(t, ctx, f.db, tenantID); got != 1 {
			t.Fatalf("the workspace has %d owners, want 1", got)
		}
	})
}

// The two owners of a workspace a third user created delete their accounts
// at once: one goes, the other is refused, and the workspace keeps an owner.
func TestRaceSweepDB_OwnersDeleteTheirAccounts(t *testing.T) {
	const owners = 2
	db, repo := newSweepRepo(t, owners)
	ctx := tokenRaceContext(t)
	creator := sweepUser(t, repo, "creator@example.com")
	for round := range sweepRounds {
		tenant, err := repo.CreateTenant(ctx, creator.ID, "Race", fmt.Sprintf("race-del-%d", round))
		if err != nil {
			t.Fatal(err)
		}
		users := make([]*User, owners)
		for i := range users {
			users[i] = sweepUser(t, repo, fmt.Sprintf("owner%d-%d@example.com", round, i))
			if err := repo.AddTenantMember(ctx, tenant.ID, users[i].ID, "owner"); err != nil {
				t.Fatal(err)
			}
		}
		if err := repo.SetTenantMemberRole(ctx, tenant.ID, creator.ID, "viewer"); err != nil {
			t.Fatal(err)
		}
		errs := raceTokenUse(owners, func(i int) error {
			return repo.DeleteUser(ctx, users[i].ID)
		})
		if ok := tally(t, round, errs, ErrLastOwner); ok != owners-1 {
			t.Fatalf("round %d: %d of %d accounts deleted, want %d: %v", round, ok, owners, owners-1, errs)
		}
		var left int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM user_tenant_roles
			WHERE tenant_id = $1 AND role = 'owner'`, tenant.ID).Scan(&left); err != nil {
			t.Fatal(err)
		}
		if left != 1 {
			t.Fatalf("round %d: the workspace has %d owners, want 1", round, left)
		}
	}
}

// An invite accept into a workspace the user created, held open while the
// account deletion starts: the accept has the invite locked and still has
// to add the member (which needs the workspace row). The deletion takes the
// invites before the workspace, the order the accept uses, so it waits and
// both finish instead of deadlocking.
func TestDeleteUserDB_WaitsForAHeldInviteAccept(t *testing.T) {
	ctx := tokenRaceContext(t)
	f := newDeleteFixture(t, ctx, 3, "viewer", "owner")
	inv, err := f.repo.CreateInvite(ctx, f.ownTenant, f.b.Email, "editor", f.a.ID)
	if err != nil {
		t.Fatal(err)
	}

	accept, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = accept.Rollback() }()
	// lint:tenant-ok — test: the lock AcceptInvite takes by token.
	if _, err := accept.ExecContext(ctx, `SELECT id FROM tenant_invites WHERE token = $1 FOR UPDATE`, inv.Token); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- f.repo.DeleteUser(ctx, f.a.ID) }()
	waitForLockWaiter(t, ctx, f.db, done, "the account deletion")

	// The rest of AcceptInvite: the membership, then the invite.
	if err := addTenantMember(ctx, accept, f.ownTenant, f.b.ID, inv.Role); err != nil {
		t.Fatalf("accept's membership insert: %v", err)
	}
	// lint:tenant-ok — test: primary key of the row locked above.
	if _, err := accept.ExecContext(ctx, `UPDATE tenant_invites SET status = 'accepted', accepted_at = NOW()
		WHERE id = $1`, inv.ID); err != nil {
		t.Fatalf("accept's invite update: %v", err)
	}
	if err := accept.Commit(); err != nil {
		t.Fatalf("accept commit: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("DeleteUser after a held accept: %v", err)
	}
	if got := f.state(t, ctx); got != (accountState{}) {
		t.Fatalf("after DeleteUser: %+v, want everything gone", got)
	}
}

// A membership for the deleted user, added and committed while the deletion
// runs. The inserting transaction holds FOR KEY SHARE on the user row (the
// foreign key), so the deletion's FOR UPDATE on that row waits for it and
// then counts the owners it left behind. Without that lock the guard would
// read the workspace before the commit and delete an account that was the
// last owner.
func TestDeleteUserDB_WaitsForAHeldMembershipOnTheUserRow(t *testing.T) {
	ctx := tokenRaceContext(t)
	f := newDeleteFixture(t, ctx, 3, "viewer", "owner")
	c := sweepUser(t, f.repo, "c@example.com")
	u, err := f.repo.CreateTenant(ctx, c.ID, "C's", "c-own")
	if err != nil {
		t.Fatal(err)
	}
	// B is a second owner, then C steps down: B is the only owner left.
	if err := f.repo.AddTenantMember(ctx, u.ID, f.b.ID, "owner"); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.SetTenantMemberRole(ctx, u.ID, c.ID, "viewer"); err != nil {
		t.Fatal(err)
	}

	held, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Rollback() }()
	// A becomes an owner of U and B steps down, both uncommitted.
	if err := addTenantMember(ctx, held, u.ID, f.a.ID, "owner"); err != nil {
		t.Fatal(err)
	}
	// lint:tenant-ok — test: demote B inside the held transaction.
	if _, err := held.ExecContext(ctx, `UPDATE user_tenant_roles SET role = 'viewer'
		WHERE tenant_id = $1 AND user_id = $2`, u.ID, f.b.ID); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- f.repo.DeleteUser(ctx, f.a.ID) }()
	waitForLockWaiter(t, ctx, f.db, done, "the account deletion")

	if err := held.Commit(); err != nil {
		t.Fatalf("held commit: %v", err)
	}
	if err := <-done; !errors.Is(err, ErrLastOwner) {
		t.Fatalf("DeleteUser after a held membership: %v, want ErrLastOwner", err)
	}
	if n := ownerCount(t, ctx, f.db, u.ID); n != 1 {
		t.Fatalf("owners left in the shared workspace: %d, want 1", n)
	}
	var users int
	// lint:tenant-ok — test: users are not tenant-scoped.
	if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE id = $1`, f.a.ID).Scan(&users); err != nil {
		t.Fatal(err)
	}
	if users != 1 {
		t.Fatalf("user A rows after a refused deletion: %d, want 1", users)
	}
}
