package managementapi

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ===== Types =====

// TenantMember is the joined projection of (user_tenant_roles, users) used
// by the members admin UI (#69).
type TenantMember struct {
	UserID    string     `json:"user_id"`
	TenantID  string     `json:"tenant_id"`
	Email     string     `json:"email"`
	FullName  string     `json:"full_name,omitempty"`
	Role      string     `json:"role"`
	InvitedAt time.Time  `json:"invited_at"`
	JoinedAt  *time.Time `json:"joined_at,omitempty"`
}

// ===== Repository surface =====

// ErrLastOwner indicates a role change or removal would leave the tenant
// with zero owners — the caller should refuse with 409.
var ErrLastOwner = errors.New("operation would leave the tenant without an owner")

// ErrAlreadyMember indicates the user is already a member of the tenant — the
// caller should refuse the add with 409.
var ErrAlreadyMember = errors.New("user is already a member of this tenant")

// AddTenantMember adds an existing user to a tenant with the given role. The
// user is joined immediately (invited_at = joined_at = now) since this is a
// direct add, not an email invite. Returns ErrAlreadyMember if the (user,
// tenant) membership already exists.
func (r *PostgresRepository) AddTenantMember(ctx context.Context, tenantID, userID, role string) error {
	return addTenantMember(ctx, r.db, tenantID, userID, role)
}

func addTenantMember(ctx context.Context, db execer, tenantID, userID, role string) error {
	res, err := db.ExecContext(ctx, `
		INSERT INTO user_tenant_roles (user_id, tenant_id, role, invited_at, joined_at)
		VALUES ($1, $2, $3, NOW(), NOW())
		ON CONFLICT (user_id, tenant_id) DO NOTHING
	`, userID, tenantID, role)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrAlreadyMember
	}
	return nil
}

// ListTenantMembers returns every (user, role) tuple for one tenant.
func (r *PostgresRepository) ListTenantMembers(ctx context.Context, tenantID string) ([]*TenantMember, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT utr.user_id, utr.tenant_id, u.email, COALESCE(u.full_name, ''),
		       utr.role, utr.invited_at, utr.joined_at
		FROM user_tenant_roles utr
		JOIN users u ON u.id = utr.user_id
		WHERE utr.tenant_id = $1 AND u.deleted_at IS NULL
		ORDER BY utr.invited_at ASC
	`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*TenantMember
	for rows.Next() {
		m := &TenantMember{}
		var joined sql.NullTime
		if err := rows.Scan(
			&m.UserID, &m.TenantID, &m.Email, &m.FullName,
			&m.Role, &m.InvitedAt, &joined,
		); err != nil {
			return nil, err
		}
		if joined.Valid {
			t := joined.Time
			m.JoinedAt = &t
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// lockTenantRoles locks every membership row of the tenant, in user_id
// order, and returns each member's role. The owner guard decides from these
// rows: a plain count under READ COMMITTED let two owners demote or remove
// each other at once, each still seeing the other, and leave the tenant
// with none (#776). A second guard on the same tenant waits here until the
// first commits and then reads its result; the fixed order means two of
// them never deadlock.
func lockTenantRoles(ctx context.Context, tx *sql.Tx, tenantID string) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT user_id, role FROM user_tenant_roles
		WHERE tenant_id = $1
		ORDER BY user_id
		FOR UPDATE
	`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	roles := map[string]string{}
	for rows.Next() {
		var userID, role string
		if err := rows.Scan(&userID, &role); err != nil {
			return nil, err
		}
		roles[userID] = role
	}
	return roles, rows.Err()
}

// otherOwners counts the owners in roles other than userID.
func otherOwners(roles map[string]string, userID string) int {
	n := 0
	for id, role := range roles {
		if id != userID && role == "owner" {
			n++
		}
	}
	return n
}

// SetTenantMemberRole changes a user's role in a tenant. Refuses if the
// change would leave the tenant with zero owners.
func (r *PostgresRepository) SetTenantMemberRole(ctx context.Context, tenantID, userID, newRole string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	roles, err := lockTenantRoles(ctx, tx, tenantID)
	if err != nil {
		return err
	}
	current, ok := roles[userID]
	if !ok {
		return errors.New("user is not a member of this tenant")
	}
	if current == newRole {
		return nil
	}
	// If demoting away from owner, ensure another owner exists.
	if current == "owner" && newRole != "owner" && otherOwners(roles, userID) == 0 {
		return ErrLastOwner
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE user_tenant_roles SET role = $3
		WHERE tenant_id = $1 AND user_id = $2
	`, tenantID, userID, newRole); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveTenantMember deletes the (user, tenant) row. Refuses if it would
// leave zero owners.
func (r *PostgresRepository) RemoveTenantMember(ctx context.Context, tenantID, userID string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	roles, err := lockTenantRoles(ctx, tx, tenantID)
	if err != nil {
		return err
	}
	current, ok := roles[userID]
	if !ok {
		return nil // already gone — idempotent
	}
	if current == "owner" && otherOwners(roles, userID) == 0 {
		return ErrLastOwner
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM user_tenant_roles WHERE tenant_id = $1 AND user_id = $2
	`, tenantID, userID); err != nil {
		return err
	}
	return tx.Commit()
}
