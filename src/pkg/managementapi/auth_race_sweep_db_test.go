package managementapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/lib/pq"

	"github.com/ValueRetail/vrsky/pkg/auth"
	"github.com/ValueRetail/vrsky/pkg/testdb"
)

// The other check-then-write auth paths (#776, after #767): requests fired at
// once behind a start barrier, against a real Postgres, since each bug lives
// between two statements. Helpers (raceTokenUse, warmPool, tokenRaceContext)
// are in auth_token_race_db_test.go. Skipped without VRSKY_TEST_POSTGRES_URL;
// CI sets it.

const sweepRounds = 25

func newSweepRepo(t *testing.T, workers int) (*sql.DB, *PostgresRepository) {
	t.Helper()
	db, err := sql.Open("postgres", testdb.Fresh(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	warmPool(t, db, workers)
	return db, NewPostgresRepository(db)
}

func sweepUser(t *testing.T, repo *PostgresRepository, email string) *User {
	t.Helper()
	u := NewUser(email, "seed-hash", "Sweep")
	if err := repo.CreateUser(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	return u
}

// tally counts the nil errors and fails on any error that is not want.
func tally(t *testing.T, round int, errs []error, want error) (ok int) {
	t.Helper()
	for i, err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, want):
			t.Fatalf("round %d: worker %d got %v, want nil or %v", round, i, err, want)
		}
	}
	return ok
}

// Several owners demote or remove each other at once: all but one succeed,
// the last gets ErrLastOwner, and the tenant keeps exactly one owner.
func TestRaceSweepDB_LastOwnerSurvives(t *testing.T) {
	const owners = 6
	cases := []struct {
		name string
		op   func(repo *PostgresRepository, ctx context.Context, tenantID, userID string, i int) error
	}{
		{"demote", func(repo *PostgresRepository, ctx context.Context, tenantID, userID string, _ int) error {
			return repo.SetTenantMemberRole(ctx, tenantID, userID, "admin")
		}},
		{"remove", func(repo *PostgresRepository, ctx context.Context, tenantID, userID string, _ int) error {
			return repo.RemoveTenantMember(ctx, tenantID, userID)
		}},
		{"demote and remove", func(repo *PostgresRepository, ctx context.Context, tenantID, userID string, i int) error {
			if i%2 == 0 {
				return repo.SetTenantMemberRole(ctx, tenantID, userID, "viewer")
			}
			return repo.RemoveTenantMember(ctx, tenantID, userID)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, repo := newSweepRepo(t, owners)
			ctx := tokenRaceContext(t)
			users := make([]*User, owners)
			for i := range users {
				users[i] = sweepUser(t, repo, fmt.Sprintf("owner%d@example.com", i))
			}
			for round := range sweepRounds {
				tenant, err := repo.CreateTenant(ctx, users[0].ID, "Race", fmt.Sprintf("race-%d", round))
				if err != nil {
					t.Fatal(err)
				}
				for _, u := range users[1:] {
					if err := repo.AddTenantMember(ctx, tenant.ID, u.ID, "owner"); err != nil {
						t.Fatal(err)
					}
				}
				errs := raceTokenUse(owners, func(i int) error {
					return c.op(repo, ctx, tenant.ID, users[i].ID, i)
				})
				if ok := tally(t, round, errs, ErrLastOwner); ok != owners-1 {
					t.Fatalf("round %d: %d of %d owners demoted or removed, want %d: %v", round, ok, owners, owners-1, errs)
				}
				var left int
				if err := db.QueryRowContext(ctx, `SELECT count(*) FROM user_tenant_roles
					WHERE tenant_id = $1 AND role = 'owner'`, tenant.ID).Scan(&left); err != nil {
					t.Fatal(err)
				}
				if left != 1 {
					t.Fatalf("round %d: the tenant has %d owners, want 1", round, left)
				}
			}
		})
	}
}

// One invite, several requests at once: accepts by the invitee, and in some
// cases a revoke by an owner. Exactly one of them acts on the invite, and the
// stored state agrees with it: accepted with the membership, or revoked
// without one.
func TestRaceSweepDB_InviteSpentOnce(t *testing.T) {
	cases := []struct {
		name             string
		accepts, revokes int
		rounds           int
	}{
		{"accepts race each other", 8, 0, sweepRounds},
		{"an accept races a revoke", 1, 1, 4 * sweepRounds},
		{"accepts race a revoke", 7, 1, sweepRounds},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			workers := c.accepts + c.revokes
			db, repo := newSweepRepo(t, workers)
			ctx := tokenRaceContext(t)
			h := NewHandler(repo, NewValidator())
			owner := sweepUser(t, repo, "owner@example.com")
			invitee := sweepUser(t, repo, "invitee@example.com")
			asInvitee := context.WithValue(ctx, UserContextKey, invitee)

			for round := range c.rounds {
				tenant, err := repo.CreateTenant(ctx, owner.ID, "Race", fmt.Sprintf("race-%d", round))
				if err != nil {
					t.Fatal(err)
				}
				inv, err := repo.CreateInvite(ctx, tenant.ID, invitee.Email, "editor", owner.ID)
				if err != nil {
					t.Fatal(err)
				}
				body, _ := json.Marshal(acceptInviteRequest{Token: inv.Token})
				codes := make([]int, workers)
				raceTokenUse(workers, func(i int) error {
					rec := httptest.NewRecorder()
					if i < c.accepts {
						req := httptest.NewRequest(http.MethodPost, "/api/v1/invites/accept", bytes.NewReader(body)).WithContext(asInvitee)
						h.HandleAcceptInvite(rec, req)
					} else {
						req := httptest.NewRequest(http.MethodDelete, "/", nil).WithContext(ctx)
						req.SetPathValue("tenant_id", tenant.ID)
						req.SetPathValue("invite_id", inv.ID)
						h.HandleRevokeInvite(rec, req)
					}
					codes[i] = rec.Code
					return nil
				})

				won := -1
				for i, code := range codes {
					lost := http.StatusConflict // accept: already accepted or revoked
					if i >= c.accepts {
						lost = http.StatusNotFound // revoke: no pending invite
					}
					switch {
					case code == http.StatusOK && won >= 0:
						t.Fatalf("round %d: requests %d and %d both acted on the invite: %v", round, won, i, codes)
					case code == http.StatusOK:
						won = i
					case code != lost:
						t.Fatalf("round %d: request %d answered %d, want 200 or %d: %v", round, i, code, lost, codes)
					}
				}
				if won < 0 {
					t.Fatalf("round %d: no request acted on the invite: %v", round, codes)
				}

				var status string
				if err := db.QueryRowContext(ctx, `SELECT status FROM tenant_invites WHERE tenant_id = $1 AND id = $2`,
					tenant.ID, inv.ID).Scan(&status); err != nil {
					t.Fatal(err)
				}
				var members int
				if err := db.QueryRowContext(ctx, `SELECT count(*) FROM user_tenant_roles WHERE tenant_id = $1 AND user_id = $2`,
					tenant.ID, invitee.ID).Scan(&members); err != nil {
					t.Fatal(err)
				}
				wantStatus, wantMembers := "accepted", 1
				if won >= c.accepts {
					wantStatus, wantMembers = "revoked", 0
				}
				if status != wantStatus || members != wantMembers {
					t.Fatalf("round %d: request %d won, invite %s with %d memberships, want %s with %d",
						round, won, status, members, wantStatus, wantMembers)
				}
			}
		})
	}
}

// An accept that arrives while a revoke holds the invite row must wait for
// it and then see the invite revoked. Deterministic: the revoke's UPDATE is
// held open in its own transaction until the accept is seen waiting on a
// lock, and only then committed (#776 review).
func TestRaceSweepDB_AcceptWaitsForAHeldRevoke(t *testing.T) {
	db, repo := newSweepRepo(t, 2)
	ctx := tokenRaceContext(t)
	owner := sweepUser(t, repo, "owner@example.com")
	invitee := sweepUser(t, repo, "invitee@example.com")
	tenant, err := repo.CreateTenant(ctx, owner.ID, "Race", "race-held")
	if err != nil {
		t.Fatal(err)
	}
	inv, err := repo.CreateInvite(ctx, tenant.ID, invitee.Email, "editor", owner.ID)
	if err != nil {
		t.Fatal(err)
	}

	revoke, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = revoke.Rollback() }()
	if _, err := revoke.ExecContext(ctx, `UPDATE tenant_invites SET status = 'revoked'
		WHERE tenant_id = $1 AND id = $2 AND status = 'pending'`, tenant.ID, inv.ID); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := repo.AcceptInvite(ctx, inv.Token, invitee.ID)
		done <- err
	}()

	// Wait until some other backend in this database waits on a lock: the
	// accept, blocked behind the revoke.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("the accept finished while the revoke held the invite: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the accept never waited on the revoke's lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := revoke.Commit(); err != nil {
		t.Fatal(err)
	}

	if err := <-done; !errors.Is(err, ErrInviteNotPending) {
		t.Fatalf("accept after a held revoke: %v, want %v", err, ErrInviteNotPending)
	}
	var status string
	var members int
	if err := db.QueryRowContext(ctx, `SELECT status FROM tenant_invites WHERE tenant_id = $1 AND id = $2`,
		tenant.ID, inv.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM user_tenant_roles WHERE tenant_id = $1 AND user_id = $2`,
		tenant.ID, invitee.ID).Scan(&members); err != nil {
		t.Fatal(err)
	}
	if status != "revoked" || members != 0 {
		t.Fatalf("invite %s with %d memberships, want revoked with none", status, members)
	}
}

// sweepSession is an active session for userID, as login stores it.
func sweepSession(userID string) *Session {
	now := time.Now().UTC()
	id := uuid.New().String()
	return &Session{
		ID: id, UserID: userID, TokenHash: auth.HashToken(id),
		CreatedAt: now, ExpiresAt: now.Add(time.Hour), LastActivity: now, IsActive: true,
	}
}

func activeSessions(t *testing.T, ctx context.Context, db *sql.DB, userID string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE user_id = $1 AND is_active`, userID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func storedHash(t *testing.T, ctx context.Context, db *sql.DB, userID string) string {
	t.Helper()
	var h string
	if err := db.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id = $1`, userID).Scan(&h); err != nil {
		t.Fatal(err)
	}
	return h
}

// Password changes that all checked the same current password, alone or
// against a reset: exactly one of them writes (a change that commits before
// the reset revokes its link, #786), the stored password is the winner's,
// and no session from before survives.
func TestRaceSweepDB_PasswordChangedOnce(t *testing.T) {
	const workers = 8
	cases := []struct {
		name  string
		reset bool // worker 0 spends a reset token instead of changing
	}{
		{"changes race each other", false},
		{"changes race a reset", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, repo := newSweepRepo(t, workers)
			ctx := tokenRaceContext(t)
			user := sweepUser(t, repo, "changer@example.com")
			for round := range sweepRounds {
				old := fmt.Sprintf("old-%d", round)
				if _, err := db.ExecContext(ctx, `UPDATE users SET password_hash = $1 WHERE id = $2`, old, user.ID); err != nil {
					t.Fatal(err)
				}
				if err := repo.CreateSession(ctx, sweepSession(user.ID)); err != nil {
					t.Fatal(err)
				}
				token := auth.HashToken(fmt.Sprintf("reset-%d", round))
				if err := repo.CreatePasswordResetToken(ctx, user.ID, token, time.Now().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				hashes := make([]string, workers)
				for i := range hashes {
					hashes[i] = fmt.Sprintf("new-%d-%d", round, i)
				}
				errs := raceTokenUse(workers, func(i int) error {
					if c.reset && i == 0 {
						return repo.UsePasswordResetToken(ctx, token, hashes[0])
					}
					return repo.ChangeUserPassword(ctx, user.ID, old, hashes[i])
				})

				stored := storedHash(t, ctx, db, user.ID)
				if c.reset {
					// Whichever commits first wins: the reset, after which
					// every change finds a new hash, or a change, which
					// revokes the reset link (#786) and leaves the other
					// changes a new hash. Exactly one writes.
					resetOK := 0
					if errs[0] == nil {
						resetOK = 1
					} else if !errors.Is(errs[0], auth.ErrTokenUsed) {
						t.Fatalf("round %d: the reset got %v, want nil or %v", round, errs[0], auth.ErrTokenUsed)
					}
					if ok := tally(t, round, errs[1:], ErrPasswordChanged); ok+resetOK != 1 {
						t.Fatalf("round %d: %d writers (reset %d), want exactly 1: %v", round, ok+resetOK, resetOK, errs)
					}
					won := -1
					for i, err := range errs {
						if err == nil {
							won = i
						}
					}
					if stored != hashes[won] {
						t.Fatalf("round %d: stored password %q, want the winner's %q", round, stored, hashes[won])
					}
				} else {
					if ok := tally(t, round, errs, ErrPasswordChanged); ok != 1 {
						t.Fatalf("round %d: %d changes wrote a password, want 1: %v", round, ok, errs)
					}
					won := -1
					for i, err := range errs {
						if err == nil {
							won = i
						}
					}
					if stored != hashes[won] {
						t.Fatalf("round %d: stored password %q, want the winner's %q", round, stored, hashes[won])
					}
				}
				if n := activeSessions(t, ctx, db, user.ID); n != 0 {
					t.Fatalf("round %d: %d sessions still active after the change", round, n)
				}
			}
		})
	}
}

// Logins that verified the old password race a reset or a change: whatever
// the order, no session made from the old password is active afterwards.
// Each login is refused with ErrInvalidCredentials or its session is ended
// with the others.
func TestRaceSweepDB_LoginSessionDoesNotOutliveAPasswordChange(t *testing.T) {
	const workers = 8
	cases := []struct {
		name   string
		change func(repo *PostgresRepository, ctx context.Context, userID, old, token, next string) error
	}{
		{"reset", func(repo *PostgresRepository, ctx context.Context, _, _, token, next string) error {
			return repo.UsePasswordResetToken(ctx, token, next)
		}},
		{"change", func(repo *PostgresRepository, ctx context.Context, userID, old, _, next string) error {
			return repo.ChangeUserPassword(ctx, userID, old, next)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, repo := newSweepRepo(t, workers)
			ctx := tokenRaceContext(t)
			user := sweepUser(t, repo, "login@example.com")
			for round := range sweepRounds {
				old := fmt.Sprintf("old-%d", round)
				if _, err := db.ExecContext(ctx, `UPDATE users SET password_hash = $1 WHERE id = $2`, old, user.ID); err != nil {
					t.Fatal(err)
				}
				token := auth.HashToken(fmt.Sprintf("reset-%d", round))
				if err := repo.CreatePasswordResetToken(ctx, user.ID, token, time.Now().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				next := fmt.Sprintf("new-%d", round)
				// Worker 0 changes the password. The others are logins that
				// checked old before the race started; they keep storing
				// sessions until the change is done, and once more after, so
				// some land before, some during and some after it.
				done := make(chan struct{})
				errs := raceTokenUse(workers, func(i int) error {
					if i == 0 {
						defer close(done)
						return c.change(repo, ctx, user.ID, old, token, next)
					}
					for {
						last := false
						select {
						case <-done:
							last = true
						default:
						}
						err := repo.CreateSessionForPassword(ctx, sweepSession(user.ID), old)
						if err != nil && !errors.Is(err, auth.ErrInvalidCredentials) {
							return err
						}
						if last {
							return nil
						}
					}
				})
				for i, err := range errs {
					if err != nil {
						t.Fatalf("round %d: worker %d: %v", round, i, err)
					}
				}
				if n := activeSessions(t, ctx, db, user.ID); n != 0 {
					t.Fatalf("round %d: %d sessions from the old password outlived the %s", round, n, c.name)
				}
			}
		})
	}
}
