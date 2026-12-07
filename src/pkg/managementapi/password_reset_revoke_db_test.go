package managementapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/ValueRetail/vrsky/pkg/auth"
)

// A reset or a password change revokes the user's other open reset links
// (#786): once the password has been set, no earlier link can set another.
// Against a real Postgres. Helpers (newSweepRepo, sweepUser, storedHash,
// tokenRaceContext, raceTokenUse, oneWinner) are in the other *_db_test.go
// files. Skipped without VRSKY_TEST_POSTGRES_URL; CI sets it.

// resetLink stores a reset link for userID that expires at expiresAt and
// returns its hash, as the repository sees it.
func resetLink(t *testing.T, ctx context.Context, repo *PostgresRepository, userID string, expiresAt time.Time) string {
	t.Helper()
	_, hashed, err := auth.GeneratePasswordResetToken()
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.CreatePasswordResetToken(ctx, userID, hashed, expiresAt); err != nil {
		t.Fatal(err)
	}
	return hashed
}

func linkUsed(t *testing.T, ctx context.Context, db *sql.DB, hashed string) bool {
	t.Helper()
	var usedAt sql.NullTime
	if err := db.QueryRowContext(ctx, `SELECT used_at FROM password_reset_tokens WHERE token_hash = $1`, hashed).Scan(&usedAt); err != nil {
		t.Fatal(err)
	}
	return usedAt.Valid
}

func TestResetRevokeDB_SpendsTheUsersOtherLinks(t *testing.T) {
	cases := []struct {
		name string
		// spend sets a new password for user: a reset with the first link, or
		// a change from the seed password.
		spend func(ctx context.Context, repo *PostgresRepository, user *User, first string) error
		// want is the stored hash afterwards.
		want string
	}{
		{
			name: "reset with one link",
			spend: func(ctx context.Context, repo *PostgresRepository, _ *User, first string) error {
				return repo.UsePasswordResetToken(ctx, first, "reset-hash")
			},
			want: "reset-hash",
		},
		{
			name: "password change",
			spend: func(ctx context.Context, repo *PostgresRepository, user *User, _ string) error {
				return repo.ChangeUserPassword(ctx, user.ID, user.PasswordHash, "changed-hash")
			},
			want: "changed-hash",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, repo := newSweepRepo(t, 2)
			ctx := tokenRaceContext(t)
			user := sweepUser(t, repo, "owner@example.com")
			other := sweepUser(t, repo, "other@example.com")

			first := resetLink(t, ctx, repo, user.ID, time.Now().Add(time.Hour))
			second := resetLink(t, ctx, repo, user.ID, time.Now().Add(2*time.Hour))
			expired := resetLink(t, ctx, repo, user.ID, time.Now().Add(-time.Minute))
			othersLink := resetLink(t, ctx, repo, other.ID, time.Now().Add(time.Hour))

			if err := c.spend(ctx, repo, user, first); err != nil {
				t.Fatal(err)
			}

			// Every open link of the user is spent, the first one included
			// in the change case.
			for _, l := range []struct{ name, hash string }{{"first", first}, {"second", second}} {
				if err := repo.UsePasswordResetToken(ctx, l.hash, "late-hash"); !errors.Is(err, auth.ErrTokenUsed) {
					t.Fatalf("%s link after the %s: %v, want %v", l.name, c.name, err, auth.ErrTokenUsed)
				}
			}
			if got := storedHash(t, ctx, db, user.ID); got != c.want {
				t.Fatalf("stored hash %q, want %q: a revoked link set a password", got, c.want)
			}
			// An expired link keeps its own answer.
			if linkUsed(t, ctx, db, expired) {
				t.Fatal("the expired link was marked used; it should keep answering expired")
			}
			if err := repo.UsePasswordResetToken(ctx, expired, "late-hash"); !errors.Is(err, auth.ErrTokenExpired) {
				t.Fatalf("expired link: %v, want %v", err, auth.ErrTokenExpired)
			}
			// Another user's link is not touched.
			if linkUsed(t, ctx, db, othersLink) {
				t.Fatal("another user's link was revoked")
			}
			if err := repo.UsePasswordResetToken(ctx, othersLink, "other-new-hash"); err != nil {
				t.Fatalf("another user's link: %v", err)
			}
		})
	}
}

// A failed password change leaves the links open: the revoke is part of the
// change's transaction, not a step before it.
func TestResetRevokeDB_RefusedChangeKeepsTheLinks(t *testing.T) {
	db, repo := newSweepRepo(t, 2)
	ctx := tokenRaceContext(t)
	user := sweepUser(t, repo, "owner@example.com")
	link := resetLink(t, ctx, repo, user.ID, time.Now().Add(time.Hour))

	// Checked against a hash that is no longer stored: refused, nothing written.
	if err := repo.ChangeUserPassword(ctx, user.ID, "stale-hash", "changed-hash"); !errors.Is(err, ErrPasswordChanged) {
		t.Fatalf("change with a stale hash: %v, want %v", err, ErrPasswordChanged)
	}
	if linkUsed(t, ctx, db, link) {
		t.Fatal("a refused change revoked the link")
	}

	// A change that fails before the revoke leaves the links open.
	drop := refuseUpdates(t, db, "sessions")
	if err := repo.ChangeUserPassword(ctx, user.ID, user.PasswordHash, "changed-hash"); err == nil || errors.Is(err, ErrPasswordChanged) {
		t.Fatalf("change with the session write refused: %v, want a database error", err)
	}
	drop()
	if linkUsed(t, ctx, db, link) {
		t.Fatal("a failed change revoked the link")
	}

	// A change whose revoke fails is refused as a whole: the password and
	// the sessions stay as they were. Likewise for a reset.
	if err := repo.CreateSession(ctx, sweepSession(user.ID)); err != nil {
		t.Fatal(err)
	}
	drop = refuseUpdates(t, db, "password_reset_tokens")
	if err := repo.ChangeUserPassword(ctx, user.ID, user.PasswordHash, "changed-hash"); err == nil || errors.Is(err, ErrPasswordChanged) {
		t.Fatalf("change with the revoke refused: %v, want a database error", err)
	}
	if err := repo.UsePasswordResetToken(ctx, link, "reset-hash"); err == nil || errors.Is(err, auth.ErrTokenUsed) {
		t.Fatalf("reset with the token writes refused: %v, want a database error", err)
	}
	drop()
	if got := storedHash(t, ctx, db, user.ID); got != user.PasswordHash {
		t.Fatalf("stored hash %q after the refused revokes, want %q kept", got, user.PasswordHash)
	}
	if n := activeSessions(t, ctx, db, user.ID); n != 1 {
		t.Fatalf("%d active sessions after the refused revokes, want 1", n)
	}

	if err := repo.UsePasswordResetToken(ctx, link, "reset-hash"); err != nil {
		t.Fatalf("link after the failed writes: %v", err)
	}
}

// Two different links of one user used at once: one sets the password, the
// other is told its link was already used, and neither deadlocks. The reset
// locks the user row before the token row; with the token row first, each
// would hold its own link and wait for the other's in the revoke.
func TestResetRevokeDB_TwoLinksAtOnce(t *testing.T) {
	const workers = 4
	db, repo := newSweepRepo(t, workers)
	ctx := tokenRaceContext(t)
	user := sweepUser(t, repo, "owner@example.com")
	for round := range tokenRaceRounds {
		links := make([]string, workers)
		hashes := make([]string, workers)
		for i := range links {
			links[i] = resetLink(t, ctx, repo, user.ID, time.Now().Add(time.Hour))
			hashes[i] = fmt.Sprintf("hash-round-%d-worker-%d", round, i)
		}
		errs := raceTokenUse(workers, func(i int) error {
			return repo.UsePasswordResetToken(ctx, links[i], hashes[i])
		})
		winner := oneWinner(t, round, errs)
		if got := storedHash(t, ctx, db, user.ID); got != hashes[winner] {
			t.Fatalf("round %d: stored hash %q, want the winner's %q", round, got, hashes[winner])
		}
		for i, l := range links {
			if !linkUsed(t, ctx, db, l) {
				t.Fatalf("round %d: link %d is still open", round, i)
			}
		}
	}
}

// Through the handlers: a revoked link gets exactly the answer a spent link
// gets, so nothing tells the caller whether other links existed, and the
// success answers are the ones from before.
func TestResetRevokeDB_HandlersAnswerAsForASpentLink(t *testing.T) {
	e := newAuthEventsEnv(t)
	e.h.SetAuthLimits(newAuthLimits(0, 0))

	reset := func(raw, password string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(ResetPasswordRequest{Token: raw, NewPassword: password})
		rec := httptest.NewRecorder()
		e.h.ResetPassword(rec, e.request(http.MethodPost, "/api/v1/auth/reset-password", body))
		return rec
	}
	wantBody := func(rec *httptest.ResponseRecorder, code int, want string) {
		t.Helper()
		if rec.Code != code || strings.TrimSpace(rec.Body.String()) != strings.TrimSpace(want) {
			t.Fatalf("answer %d %s, want %d %s", rec.Code, rec.Body.String(), code, want)
		}
	}

	first := e.resetToken(time.Now().Add(time.Hour))
	second := e.resetToken(time.Now().Add(time.Hour))
	ok := reset(first, "brand new password 1")
	wantBody(ok, http.StatusOK,
		`{"success":true,"message":"Password reset successful. Please login with your new password."}`)
	spent := reset(first, "brand new password 2")
	if spent.Code != http.StatusBadRequest {
		t.Fatalf("spent link answered %d, want 400", spent.Code)
	}
	wantBody(reset(second, "brand new password 3"), spent.Code, spent.Body.String())

	// A change through the handler revokes a link issued before it.
	third := e.resetToken(time.Now().Add(time.Hour))
	if _, err := e.db.ExecContext(e.ctx, `UPDATE users SET password_hash = $1 WHERE id = $2`,
		e.user.PasswordHash, e.user.ID); err != nil {
		t.Fatal(err)
	}
	raw, _ := e.session(t)
	body, _ := json.Marshal(ChangePasswordRequest{CurrentPassword: "old password 12345", NewPassword: "changed password 12345"})
	req := e.request(http.MethodPost, "/api/v1/auth/change-password", body)
	req.Header.Set("Authorization", "Bearer "+raw)
	rec := httptest.NewRecorder()
	e.h.ChangePassword(rec, req)
	wantBody(rec, http.StatusOK,
		`{"success":true,"message":"Password changed. You've been logged out everywhere. Please login again."}`)
	wantBody(reset(third, "brand new password 4"), spent.Code, spent.Body.String())
}
