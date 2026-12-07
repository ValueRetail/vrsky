package managementapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ValueRetail/vrsky/pkg/auth"
)

// ============================================
// User Repository Methods
// ============================================

// CreateUser creates a new user in the database
func (r *PostgresRepository) CreateUser(ctx context.Context, user *User) error {
	query := `
		INSERT INTO users (
			id, email, password_hash, full_name, status, 
			email_verified, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`

	// lint:tenant-ok — primary-key lookup; tenant ownership verified by caller.
	_, err := r.db.ExecContext(
		ctx, query,
		user.ID, user.Email, user.PasswordHash, user.FullName, user.Status,
		user.EmailVerified, user.CreatedAt, user.UpdatedAt,
	)

	if err != nil {
		// Check for unique constraint violation (email already exists)
		if isDuplicateKeyError(err) {
			return auth.ErrEmailExists
		}
		return fmt.Errorf("failed to create user: %w", err)
	}

	return nil
}

// GetUserByID retrieves a user by ID
func (r *PostgresRepository) GetUserByID(ctx context.Context, id string) (*User, error) {
	query := `
		SELECT id, email, password_hash, full_name, status,
			email_verified, email_verified_at, 
			created_at, updated_at, last_login_at, deleted_at
		FROM users
		WHERE id = $1 AND deleted_at IS NULL
	`

	user := &User{}
	// lint:tenant-ok — primary-key lookup; tenant ownership verified by caller.
	err := r.db.QueryRowContext(ctx, query, id).Scan(
		&user.ID, &user.Email, &user.PasswordHash, &user.FullName, &user.Status,
		&user.EmailVerified, &user.EmailVerifiedAt,
		&user.CreatedAt, &user.UpdatedAt, &user.LastLoginAt, &user.DeletedAt,
	)

	if err == sql.ErrNoRows {
		return nil, auth.ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get user: %w", err)
	}

	return user, nil
}

// GetUserByEmail retrieves a user by email
func (r *PostgresRepository) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	query := `
		SELECT id, email, password_hash, full_name, status,
			email_verified, email_verified_at, 
			created_at, updated_at, last_login_at, deleted_at
		FROM users
		WHERE email = $1 AND deleted_at IS NULL
	`

	user := &User{}
	// lint:tenant-ok — primary-key lookup; tenant ownership verified by caller.
	err := r.db.QueryRowContext(ctx, query, email).Scan(
		&user.ID, &user.Email, &user.PasswordHash, &user.FullName, &user.Status,
		&user.EmailVerified, &user.EmailVerifiedAt,
		&user.CreatedAt, &user.UpdatedAt, &user.LastLoginAt, &user.DeletedAt,
	)

	if err == sql.ErrNoRows {
		return nil, auth.ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get user by email: %w", err)
	}

	return user, nil
}

// UpdateUserLastLogin updates the last login timestamp
func (r *PostgresRepository) UpdateUserLastLogin(ctx context.Context, userID string) error {
	query := `UPDATE users SET last_login_at = $1 WHERE id = $2`
	// lint:tenant-ok — primary-key lookup; tenant ownership verified by caller.
	_, err := r.db.ExecContext(ctx, query, time.Now().UTC(), userID)
	if err != nil {
		return fmt.Errorf("failed to update last login: %w", err)
	}
	return nil
}

// execer is what the user writes below need: *sql.DB, or *sql.Tx when they
// run in the same transaction that spends a one-time token.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// UpdateUserPassword updates a user's password hash
func (r *PostgresRepository) UpdateUserPassword(ctx context.Context, userID, passwordHash string) error {
	return updateUserPassword(ctx, r.db, userID, passwordHash)
}

func updateUserPassword(ctx context.Context, db execer, userID, passwordHash string) error {
	query := `UPDATE users SET password_hash = $1, updated_at = $2 WHERE id = $3`
	// lint:tenant-ok — primary-key lookup; tenant ownership verified by caller.
	_, err := db.ExecContext(ctx, query, passwordHash, time.Now().UTC(), userID)
	if err != nil {
		return fmt.Errorf("failed to update password: %w", err)
	}
	return nil
}

// ErrPasswordChanged means the user's password hash is no longer the one the
// caller checked: another change or a reset got there first (#776).
var ErrPasswordChanged = errors.New("password was changed by another request")

// ChangeUserPassword replaces the password hash and ends every session of the
// user, in one transaction, but only while the stored hash is still
// currentHash, the one the caller verified the current password against. Of
// two requests that checked the same password, or a change that checked it
// before a reset committed, only the first writes; the other gets
// ErrPasswordChanged and changes nothing (#776).
func (r *PostgresRepository) ChangeUserPassword(ctx context.Context, userID, currentHash, newHash string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin password change: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// lint:tenant-ok — primary-key lookup; users are not tenant-scoped.
	res, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = $1, updated_at = $2 WHERE id = $3 AND password_hash = $4`,
		newHash, time.Now().UTC(), userID, currentHash)
	if err != nil {
		return fmt.Errorf("failed to update password: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to update password: %w", err)
	}
	if n == 0 {
		return ErrPasswordChanged
	}
	if err := invalidateAllUserSessions(ctx, tx, userID); err != nil {
		return err
	}
	if err := revokePasswordResetTokens(ctx, tx, userID, time.Now().UTC()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit password change: %w", err)
	}
	return nil
}

// VerifyUserEmail marks a user's email as verified and activates the account
func (r *PostgresRepository) VerifyUserEmail(ctx context.Context, userID string) error {
	return verifyUserEmail(ctx, r.db, userID)
}

func verifyUserEmail(ctx context.Context, db execer, userID string) error {
	now := time.Now().UTC()
	query := `
		UPDATE users 
		SET email_verified = true, email_verified_at = $1, status = $2, updated_at = $3 
		WHERE id = $4
	`
	// lint:tenant-ok — primary-key lookup; tenant ownership verified by caller.
	_, err := db.ExecContext(ctx, query, now, UserStatusActive, now, userID)
	if err != nil {
		return fmt.Errorf("failed to verify email: %w", err)
	}
	return nil
}

// DeleteUser hard-deletes a user, so the email can be used again, together
// with the workspaces they created (tenants.owner_id). It runs in one
// transaction: a failure anywhere leaves the account as it was. It refuses
// with ErrLastOwner, deleting nothing, while the user is the only owner of a
// live workspace somebody else created, which would otherwise be left with
// no owner (#912).
func (r *PostgresRepository) DeleteUser(ctx context.Context, userID string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin account deletion: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := deleteUser(ctx, tx, userID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit account deletion: %w", err)
	}
	return nil
}

// accountTenant is a workspace an account deletion touches: one the user is
// a member of, created, or both.
type accountTenant struct {
	id      string
	created bool // tenants.owner_id is the user: deleted with the account
	live    bool // not soft-deleted
}

func deleteUser(ctx context.Context, tx *sql.Tx, userID string) error {
	// Lock the user first. A new membership for this user needs FOR KEY
	// SHARE on this row (the foreign key), so none can appear between the
	// guard below and the commit.
	var id string
	// lint:tenant-ok — primary-key lookup; users are not tenant-scoped.
	err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id = $1 FOR UPDATE`, userID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return auth.ErrUserNotFound
	}
	if err != nil {
		return fmt.Errorf("failed to lock user: %w", err)
	}

	tenants, err := accountTenants(ctx, tx, userID)
	if err != nil {
		return err
	}
	// The same per-workspace lock as SetTenantMemberRole and
	// RemoveTenantMember, so a demote or removal on the same workspace
	// queues behind this deletion or the other way round. Workspaces are
	// taken in tenant id order, so two account deletions never deadlock.
	for _, t := range tenants {
		roles, err := lockTenantRoles(ctx, tx, t.id)
		if err != nil {
			return fmt.Errorf("failed to lock workspace members: %w", err)
		}
		if !t.created && t.live && roles[userID] == "owner" && otherOwners(roles, userID) == 0 {
			return ErrLastOwner
		}
	}

	if err := invalidateAllUserSessions(ctx, tx, userID); err != nil {
		return err
	}
	// lint:tenant-ok — keyed by user; tokens are not tenant-scoped.
	if _, err := tx.ExecContext(ctx, `DELETE FROM email_verification_tokens WHERE user_id = $1`, userID); err != nil {
		return fmt.Errorf("failed to delete verification tokens: %w", err)
	}
	// lint:tenant-ok — keyed by user; tokens are not tenant-scoped.
	if _, err := tx.ExecContext(ctx, `DELETE FROM password_reset_tokens WHERE user_id = $1`, userID); err != nil {
		return fmt.Errorf("failed to delete password reset tokens: %w", err)
	}
	// Invites of the created workspaces go first, in their own statement.
	// AcceptInvite locks the invite and then the workspace row; letting the
	// workspace delete cascade to its invites would take the two the other
	// way round and could deadlock with it.
	// lint:tenant-ok — scoped to the workspaces this user created.
	if _, err := tx.ExecContext(ctx, `DELETE FROM tenant_invites
		WHERE tenant_id IN (SELECT id FROM tenants WHERE owner_id = $1)`, userID); err != nil {
		return fmt.Errorf("failed to delete invites of owned workspaces: %w", err)
	}
	// lint:tenant-ok — the workspaces this user created.
	if _, err := tx.ExecContext(ctx, `DELETE FROM tenants WHERE owner_id = $1`, userID); err != nil {
		return fmt.Errorf("failed to delete owned workspaces: %w", err)
	}
	// The remaining memberships, already locked above, go with the user
	// (ON DELETE CASCADE).
	// lint:tenant-ok — primary-key delete; users are not tenant-scoped.
	result, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = $1`, userID)
	if err != nil {
		return fmt.Errorf("failed to delete user: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to delete user: %w", err)
	}
	if rows == 0 {
		return auth.ErrUserNotFound
	}
	return nil
}

// accountTenants lists the workspaces the user is a member of or created,
// in tenant id order.
func accountTenants(ctx context.Context, tx *sql.Tx, userID string) ([]accountTenant, error) {
	// lint:tenant-ok — every workspace of one user, by membership or creation.
	rows, err := tx.QueryContext(ctx, `
		SELECT id, owner_id = $1, deleted_at IS NULL FROM tenants
		WHERE owner_id = $1
		   OR id IN (SELECT tenant_id FROM user_tenant_roles WHERE user_id = $1)
		ORDER BY id
	`, userID)
	if err != nil {
		return nil, fmt.Errorf("failed to list the user's workspaces: %w", err)
	}
	defer rows.Close()
	var out []accountTenant
	for rows.Next() {
		var t accountTenant
		if err := rows.Scan(&t.id, &t.created, &t.live); err != nil {
			return nil, fmt.Errorf("failed to list the user's workspaces: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to list the user's workspaces: %w", err)
	}
	return out, nil
}

// ============================================
// Session Repository Methods
// ============================================

// CreateSession creates a new session in the database
func (r *PostgresRepository) CreateSession(ctx context.Context, session *Session) error {
	return createSession(ctx, r.db, session)
}

// CreateSessionForPassword creates a session for a login that verified the
// password against passwordHash, only while that is still the user's hash.
// The user row is locked FOR SHARE first, in the same transaction as the
// insert: a reset or change that already holds the row makes the login wait
// and then refuses it with auth.ErrInvalidCredentials, and one that comes
// after waits for the insert and then ends the new session with the others.
// Either way no session from the old password outlives the change (#776).
func (r *PostgresRepository) CreateSessionForPassword(ctx context.Context, session *Session, passwordHash string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin session: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var id string
	// lint:tenant-ok — primary-key lookup; users are not tenant-scoped.
	err = tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id = $1 AND password_hash = $2 FOR SHARE`,
		session.UserID, passwordHash).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return auth.ErrInvalidCredentials
	}
	if err != nil {
		return fmt.Errorf("failed to check password for session: %w", err)
	}
	if err := createSession(ctx, tx, session); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit session: %w", err)
	}
	return nil
}

func createSession(ctx context.Context, db execer, session *Session) error {
	query := `
		INSERT INTO sessions (
			id, user_id, token_hash, ip_address, user_agent,
			created_at, expires_at, last_activity, is_active
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
	`

	// lint:tenant-ok — primary-key lookup; tenant ownership verified by caller.
	_, err := db.ExecContext(
		ctx, query,
		session.ID, session.UserID, session.TokenHash, session.IPAddress, session.UserAgent,
		session.CreatedAt, session.ExpiresAt, session.LastActivity, session.IsActive,
	)

	if err != nil {
		return fmt.Errorf("failed to create session: %w", err)
	}

	return nil
}

// GetSessionByTokenHash retrieves a session by token hash
func (r *PostgresRepository) GetSessionByTokenHash(ctx context.Context, tokenHash string) (*Session, error) {
	query := `
		SELECT id, user_id, token_hash, ip_address, user_agent,
			created_at, expires_at, last_activity, is_active
		FROM sessions
		WHERE token_hash = $1
	`

	session := &Session{}
	// lint:tenant-ok — primary-key lookup; tenant ownership verified by caller.
	err := r.db.QueryRowContext(ctx, query, tokenHash).Scan(
		&session.ID, &session.UserID, &session.TokenHash, &session.IPAddress, &session.UserAgent,
		&session.CreatedAt, &session.ExpiresAt, &session.LastActivity, &session.IsActive,
	)

	if err == sql.ErrNoRows {
		return nil, auth.ErrSessionInvalid
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get session: %w", err)
	}

	return session, nil
}

// ValidateSession checks if a session is valid and returns the user
func (r *PostgresRepository) ValidateSession(ctx context.Context, tokenHash string) (*Session, *User, error) {
	session, err := r.GetSessionByTokenHash(ctx, tokenHash)
	if err != nil {
		return nil, nil, err
	}

	// Check if session is active
	if !session.IsActive {
		return nil, nil, auth.ErrSessionInvalid
	}

	// Check if session is expired
	if time.Now().UTC().After(session.ExpiresAt) {
		return nil, nil, auth.ErrSessionExpired
	}

	// Get the user
	user, err := r.GetUserByID(ctx, session.UserID)
	if err != nil {
		return nil, nil, err
	}

	// Update last activity
	_ = r.UpdateSessionActivity(ctx, session.ID)

	return session, user, nil
}

// UpdateSessionActivity updates the last activity timestamp for a session
func (r *PostgresRepository) UpdateSessionActivity(ctx context.Context, sessionID string) error {
	query := `UPDATE sessions SET last_activity = $1 WHERE id = $2`
	// lint:tenant-ok — primary-key lookup; tenant ownership verified by caller.
	_, err := r.db.ExecContext(ctx, query, time.Now().UTC(), sessionID)
	if err != nil {
		return fmt.Errorf("failed to update session activity: %w", err)
	}
	return nil
}

// InvalidateSession marks a session as inactive (logout)
func (r *PostgresRepository) InvalidateSession(ctx context.Context, tokenHash string) error {
	query := `UPDATE sessions SET is_active = false WHERE token_hash = $1`
	// lint:tenant-ok — primary-key lookup; tenant ownership verified by caller.
	_, err := r.db.ExecContext(ctx, query, tokenHash)
	if err != nil {
		return fmt.Errorf("failed to invalidate session: %w", err)
	}
	return nil
}

// InvalidateAllUserSessions invalidates all sessions for a user
func (r *PostgresRepository) InvalidateAllUserSessions(ctx context.Context, userID string) error {
	return invalidateAllUserSessions(ctx, r.db, userID)
}

func invalidateAllUserSessions(ctx context.Context, db execer, userID string) error {
	query := `UPDATE sessions SET is_active = false WHERE user_id = $1`
	_, err := db.ExecContext(ctx, query, userID)
	if err != nil {
		return fmt.Errorf("failed to invalidate user sessions: %w", err)
	}
	return nil
}

// ============================================
// Email Verification Token Repository Methods
// ============================================

// CreateEmailVerificationToken creates a new email verification token
func (r *PostgresRepository) CreateEmailVerificationToken(ctx context.Context, userID, tokenHash string, expiresAt time.Time) error {
	query := `
		INSERT INTO email_verification_tokens (id, user_id, token_hash, created_at, expires_at)
		VALUES (gen_random_uuid(), $1, $2, $3, $4)
	`
	// lint:tenant-ok — primary-key lookup; tenant ownership verified by caller.
	_, err := r.db.ExecContext(ctx, query, userID, tokenHash, time.Now().UTC(), expiresAt)
	if err != nil {
		return fmt.Errorf("failed to create email verification token: %w", err)
	}
	return nil
}

// GetEmailVerificationToken retrieves a token by its hash and validates it
func (r *PostgresRepository) GetEmailVerificationToken(ctx context.Context, tokenHash string) (*EmailVerificationToken, error) {
	query := `
		SELECT id, user_id, token_hash, created_at, expires_at, used_at
		FROM email_verification_tokens
		WHERE token_hash = $1
	`

	token := &EmailVerificationToken{}
	// lint:tenant-ok — primary-key lookup; tenant ownership verified by caller.
	err := r.db.QueryRowContext(ctx, query, tokenHash).Scan(
		&token.ID, &token.UserID, &token.TokenHash, &token.CreatedAt, &token.ExpiresAt, &token.UsedAt,
	)

	if err == sql.ErrNoRows {
		return nil, auth.ErrInvalidToken
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get email verification token: %w", err)
	}

	return token, nil
}

// UseEmailVerificationToken marks a token as used and verifies the user's
// email, in one transaction. The token row is locked first, so of several
// requests with the same link exactly one gets past the used check; the others
// wait for it and then get ErrTokenUsed (#767).
func (r *PostgresRepository) UseEmailVerificationToken(ctx context.Context, tokenHash string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin email verification: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var id, userID string
	var expiresAt time.Time
	var usedAt *time.Time
	// lint:tenant-ok — lookup by unique token hash; users are not tenant-scoped.
	err = tx.QueryRowContext(ctx, `
		SELECT id, user_id, expires_at, used_at
		FROM email_verification_tokens
		WHERE token_hash = $1
		FOR UPDATE
	`, tokenHash).Scan(&id, &userID, &expiresAt, &usedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return auth.ErrInvalidToken
	}
	if err != nil {
		return fmt.Errorf("failed to get email verification token: %w", err)
	}
	if usedAt != nil {
		return auth.ErrTokenUsed
	}
	if time.Now().UTC().After(expiresAt) {
		return auth.ErrTokenExpired
	}

	// lint:tenant-ok — primary-key lookup; tenant ownership verified by caller.
	if _, err := tx.ExecContext(ctx, `UPDATE email_verification_tokens SET used_at = $1 WHERE id = $2`,
		time.Now().UTC(), id); err != nil {
		return fmt.Errorf("failed to mark token as used: %w", err)
	}
	if err := verifyUserEmail(ctx, tx, userID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit email verification: %w", err)
	}
	return nil
}

// ============================================
// Password Reset Token Repository Methods
// ============================================

// CreatePasswordResetToken creates a new password reset token
func (r *PostgresRepository) CreatePasswordResetToken(ctx context.Context, userID, tokenHash string, expiresAt time.Time) error {
	query := `
		INSERT INTO password_reset_tokens (id, user_id, token_hash, created_at, expires_at)
		VALUES (gen_random_uuid(), $1, $2, $3, $4)
	`
	// lint:tenant-ok — primary-key lookup; tenant ownership verified by caller.
	_, err := r.db.ExecContext(ctx, query, userID, tokenHash, time.Now().UTC(), expiresAt)
	if err != nil {
		return fmt.Errorf("failed to create password reset token: %w", err)
	}
	return nil
}

// GetPasswordResetToken retrieves a password reset token by its hash
func (r *PostgresRepository) GetPasswordResetToken(ctx context.Context, tokenHash string) (*PasswordResetToken, error) {
	query := `
		SELECT id, user_id, token_hash, created_at, expires_at, used_at
		FROM password_reset_tokens
		WHERE token_hash = $1
	`

	token := &PasswordResetToken{}
	// lint:tenant-ok — primary-key lookup; tenant ownership verified by caller.
	err := r.db.QueryRowContext(ctx, query, tokenHash).Scan(
		&token.ID, &token.UserID, &token.TokenHash, &token.CreatedAt, &token.ExpiresAt, &token.UsedAt,
	)

	if err == sql.ErrNoRows {
		return nil, auth.ErrInvalidToken
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get password reset token: %w", err)
	}

	return token, nil
}

// UsePasswordResetToken spends a password reset token, sets the new password,
// ends the user's sessions and revokes the user's other open reset links, in
// one transaction: a failed write leaves the token unused, and a spent token
// never sets a password. The user row is locked first, then the token row,
// so of several requests with the same link exactly one gets past the used
// check; the others wait for it and then get ErrTokenUsed (#767). Requests
// with two different links of one user queue the same way, and the second
// finds its link revoked (#786).
func (r *PostgresRepository) UsePasswordResetToken(ctx context.Context, tokenHash, newPasswordHash string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin password reset: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Whose link it is, unlocked: the user row must be locked before the
	// token row. Every update or delete of a user's reset tokens (this, a
	// password change, an account deletion) takes the user row first; a
	// new link's insert locks nothing another reset waits on. So revoking
	// the other links can't wait on a token row another reset holds.
	var userID string
	// lint:tenant-ok — lookup by unique token hash; users are not tenant-scoped.
	err = tx.QueryRowContext(ctx, `SELECT user_id FROM password_reset_tokens WHERE token_hash = $1`,
		tokenHash).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return auth.ErrInvalidToken
	}
	if err != nil {
		return fmt.Errorf("failed to get password reset token: %w", err)
	}
	// FOR NO KEY UPDATE is the lock the password write below takes anyway;
	// it doesn't block inserts that reference the user (sessions, links).
	// lint:tenant-ok — primary-key lookup; users are not tenant-scoped.
	err = tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id = $1 FOR NO KEY UPDATE`, userID).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		// The account was deleted meanwhile, and its links with it.
		return auth.ErrInvalidToken
	}
	if err != nil {
		return fmt.Errorf("failed to lock user for password reset: %w", err)
	}

	var id string
	var expiresAt time.Time
	var usedAt *time.Time
	// lint:tenant-ok — lookup by unique token hash; users are not tenant-scoped.
	err = tx.QueryRowContext(ctx, `
		SELECT id, expires_at, used_at
		FROM password_reset_tokens
		WHERE token_hash = $1
		FOR UPDATE
	`, tokenHash).Scan(&id, &expiresAt, &usedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return auth.ErrInvalidToken
	}
	if err != nil {
		return fmt.Errorf("failed to get password reset token: %w", err)
	}
	if usedAt != nil {
		return auth.ErrTokenUsed
	}
	now := time.Now().UTC()
	if now.After(expiresAt) {
		return auth.ErrTokenExpired
	}

	// lint:tenant-ok — primary-key lookup; tenant ownership verified by caller.
	if _, err := tx.ExecContext(ctx, `UPDATE password_reset_tokens SET used_at = $1 WHERE id = $2`,
		now, id); err != nil {
		return fmt.Errorf("failed to mark token as used: %w", err)
	}
	if err := updateUserPassword(ctx, tx, userID, newPasswordHash); err != nil {
		return err
	}
	// Invalidate all sessions for security
	if err := invalidateAllUserSessions(ctx, tx, userID); err != nil {
		return err
	}
	if err := revokePasswordResetTokens(ctx, tx, userID, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit password reset: %w", err)
	}
	return nil
}

// revokePasswordResetTokens spends every open reset link of the user, so
// that once the password is reset or changed no earlier link can set
// another one (#786). A revoked link answers like a used one. Expired links
// are left as they are and keep answering "expired". The caller holds the
// user row, and runs this in the transaction that writes the password.
func revokePasswordResetTokens(ctx context.Context, db execer, userID string, now time.Time) error {
	// lint:tenant-ok — keyed by user id; users are not tenant-scoped.
	if _, err := db.ExecContext(ctx, `
		UPDATE password_reset_tokens SET used_at = $1
		WHERE user_id = $2 AND used_at IS NULL AND expires_at > $1
	`, now, userID); err != nil {
		return fmt.Errorf("failed to revoke password reset links: %w", err)
	}
	return nil
}

// ============================================
// Auth Audit Log Repository Methods
// ============================================

// CreateAuthAuditLog creates an auth audit log entry
func (r *PostgresRepository) CreateAuthAuditLog(ctx context.Context, log *AuthAuditLog) error {
	query := `
		INSERT INTO auth_audit_log (id, user_id, email, event_type, status, error_reason, ip_address, user_agent, created_at)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7, $8)
	`
	// lint:tenant-ok — primary-key lookup; tenant ownership verified by caller.
	_, err := r.db.ExecContext(
		ctx, query,
		log.UserID, log.Email, log.EventType, log.Status, log.ErrorReason, log.IPAddress, log.UserAgent, time.Now().UTC(),
	)
	if err != nil {
		// Don't fail operations because of audit log failures - just log it
		return fmt.Errorf("failed to create auth audit log: %w", err)
	}
	return nil
}

// HasLoginSucceededFrom is what lets a known address through a blocked
// account (auth_limit.go). Only successful logins count, and only from inside
// the given network; the audit row is written by LoginUser itself.
func (r *PostgresRepository) HasLoginSucceededFrom(ctx context.Context, email, network string, since time.Time) (bool, error) {
	var ok bool
	// lint:tenant-ok — users and their sign-ins are not tenant-scoped.
	err := r.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM auth_audit_log
			WHERE email = $1 AND event_type = 'login' AND status = 'success'
			  AND ip_address <<= $2::inet AND created_at > $3)`,
		email, network, since).Scan(&ok)
	return ok, err
}

// ============================================
// Helper Functions
// ============================================

// isDuplicateKeyError checks if an error is a PostgreSQL unique constraint violation
func isDuplicateKeyError(err error) bool {
	if err == nil {
		return false
	}
	// PostgreSQL error code 23505 is unique_violation
	return strings.Contains(err.Error(), "23505") || strings.Contains(err.Error(), "unique constraint")
}
