package sdk

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/ValueRetail/vrsky/pkg/safeurl"
)

// refuseWriteTimeout bounds the status write of a refused start.
const refuseWriteTimeout = 10 * time.Second

// Refuse ends a start the consumer refuses for its config: it logs the
// refusal and marks the connection "error" with a reason, so the user sees it
// instead of a "running" connection that ingests nothing (#724, #822). Call
// it before Activate, where the consumer used to log and return an error; the
// consumer still returns that error, so StartRetrying treats it as permanent.
//
// reason is what the tenant reads in last_error. When cause is not nil its
// text follows ("reason: cause"), and with an empty reason the text is the
// cause alone. The cause goes through safeurl.TenantText, so a transport
// error does not carry an address, resolver or URL query to the tenant; the
// log gets safeurl.Detail(cause).
//
// The write takes the claim's place in the connection's status order through
// Activate (with nothing to insert: the connection is not active), so it
// cannot land over a newer start's "running". A stop that took the claim
// while this start was in flight wins: Activate fails and nothing is
// written, so the user's stop is not overwritten by "error".
//
// A claim without a tenant (taken through Reserve) writes nothing: the UPDATE
// is scoped by tenant.
func (c *StartClaim) Refuse(db *sql.DB, logger *slog.Logger, reason string, cause error) {
	if logger == nil {
		logger = slog.Default()
	}
	text := reason
	switch {
	case cause != nil && reason == "":
		text = safeurl.TenantText(cause)
		logger.Error("start refused", "reason", text, "error", safeurl.Detail(cause))
	case cause != nil:
		text = reason + ": " + safeurl.TenantText(cause)
		logger.Error(reason, "error", safeurl.Detail(cause))
	default:
		logger.Error(reason)
	}
	if c == nil || db == nil || c.tenantID == "" {
		return
	}
	if !c.Activate(func() {}) {
		logger.Info("Start refused after a stop arrived; leaving the status alone")
		return
	}
	connectionID, tenantID := c.connectionID, c.tenantID
	c.RunningStatus().Write(func() {
		if err := MarkStartRefused(context.Background(), db, tenantID, connectionID, text); err != nil {
			logger.Error("could not mark the refused start as error", "error", err)
		}
	})
}

// MarkStartRefused is the status write of Refuse: status "error" with reason
// as last_error, for the tenant's connection. Use Refuse from a start; this is
// for a consumer that keeps its own status order.
func MarkStartRefused(ctx context.Context, db *sql.DB, tenantID, connectionID, reason string) error {
	ctx, cancel := context.WithTimeout(ctx, refuseWriteTimeout)
	defer cancel()
	_, err := db.ExecContext(ctx,
		`UPDATE connections SET status = 'error', last_error = $1, stopped_at = NOW(), updated_at = NOW()
		 WHERE id = $2 AND tenant_id = $3`,
		reason, connectionID, tenantID)
	return err
}
