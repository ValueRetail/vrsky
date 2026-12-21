package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/ValueRetail/vrsky/pkg/sdk"
)

const (
	// agreementRecheck is how old a bridge's reading of its agreement may be:
	// a timer reads it again this often, and a message that finds an older
	// reading waits for a new one. So a bridge passes on nothing that it picks
	// up more than this long after the agreement was revoked or changed.
	agreementRecheck = 10 * time.Second

	// agreementReadTimeout bounds one read, agreementRetryWait the pause after
	// a read that failed.
	agreementReadTimeout = 5 * time.Second
	agreementRetryWait   = 2 * time.Second
)

// The reasons a bridge writes to its connection's last_error. The receiving
// workspace reads them.
var (
	errNoAgreement      = errors.New("no active data-sharing agreement lets this workspace receive from the source workspace")
	errNothingShared    = errors.New("the data-sharing agreement names no pipelines, so there is nothing to receive")
	errNotShared        = errors.New("the source pipeline is not part of the data-sharing agreement")
	errAgreementEnded   = errors.New("the data-sharing agreement is no longer active")
	errAgreementChanged = errors.New("the data-sharing agreement changed; start the pipeline again to use it as it is now")
)

// agreement is one active row of tenant_data_connections under which this
// workspace receives.
type agreement struct {
	ID                  string
	PermissionType      string
	AllowedFields       []string
	DeniedFields        []string
	SharedConnectionIDs []string

	// readAt is from before the read: the row may change right after it.
	readAt time.Time
}

// hasFieldRules reports whether payloads have to be filtered. The automatic
// name patterns (fieldfilter.UnsafeFieldPatterns) apply only then; the API
// adds them to the denied list of every agreement it approves.
func (a *agreement) hasFieldRules() bool {
	return len(a.AllowedFields) > 0 || len(a.DeniedFields) > 0
}

// pipelines is what a bridge may carry: the pipeline its node names, which
// the agreement has to share, or with none named every shared one. An
// agreement that names no pipelines shares none.
func (a *agreement) pipelines(named string) ([]string, error) {
	shared := make([]string, 0, len(a.SharedConnectionIDs))
	for _, id := range a.SharedConnectionIDs {
		if id != "" && !slices.Contains(shared, id) {
			shared = append(shared, id)
		}
	}
	switch {
	case len(shared) == 0:
		return nil, errNothingShared
	case named == "":
		return shared, nil
	case slices.Contains(shared, named):
		return []string{named}, nil
	}
	return nil, errNotShared
}

func (a *agreement) equal(b *agreement) bool {
	return a.ID == b.ID && a.PermissionType == b.PermissionType &&
		slices.Equal(a.AllowedFields, b.AllowedFields) &&
		slices.Equal(a.DeniedFields, b.DeniedFields) &&
		slices.Equal(a.SharedConnectionIDs, b.SharedConnectionIDs)
}

// readAgreement reads the agreement a bridge runs under, or errNoAgreement.
//
// An agreement has a direction. The requester asked to send, to receive or
// both, seen from its own side, and the target approved and named the
// pipelines, which have to be its own. So a workspace receives only as the
// requester of an agreement with 'receive' or 'both'.
//
// agreementID is the one the node names. A node saved without one gets the
// newest agreement that shares its pipeline, else the newest.
//
// The read does not follow the bridge's context, only its own time limit.
func (s *tenantConsumer) readAgreement(receiverTenantID, sourceTenantID, agreementID, pipelineID string) (*agreement, error) {
	ctx, cancel := context.WithTimeout(context.Background(), agreementReadTimeout)
	defer cancel()
	a := agreement{readAt: time.Now()}
	var allowed, denied, shared []byte
	err := s.db.QueryRowContext(ctx, `
		SELECT id::text, permission_type, allowed_fields, denied_fields, shared_connection_ids
		FROM tenant_data_connections
		WHERE requester_tenant_id = $1 AND target_tenant_id = $2
		  AND status = 'active' AND permission_type IN ('receive', 'both')
		  AND ($3::text = '' OR id::text = $3::text)
		ORDER BY shared_connection_ids @> to_jsonb($4::text) DESC, created_at DESC, id
		LIMIT 1
	`, receiverTenantID, sourceTenantID, agreementID, pipelineID).
		Scan(&a.ID, &a.PermissionType, &allowed, &denied, &shared)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNoAgreement
	}
	if err != nil {
		return nil, fmt.Errorf("read the data-sharing agreement: %w", err)
	}
	for _, f := range []struct {
		column string
		raw    []byte
		into   *[]string
	}{
		{"allowed_fields", allowed, &a.AllowedFields},
		{"denied_fields", denied, &a.DeniedFields},
		{"shared_connection_ids", shared, &a.SharedConnectionIDs},
	} {
		if len(f.raw) == 0 {
			continue
		}
		// A list that cannot be read is not an empty list.
		if err := json.Unmarshal(f.raw, f.into); err != nil {
			return nil, fmt.Errorf("data-sharing agreement %s: %s is not a list of names", a.ID, f.column)
		}
	}
	return &a, nil
}

// awaitAgreement is readAgreement for a bridge that starts: while the database
// does not answer it tries again until ctx ends.
func (s *tenantConsumer) awaitAgreement(ctx context.Context, receiverTenantID string, config *TenantConsumerConfig) (*agreement, error) {
	for {
		a, err := s.readAgreement(receiverTenantID, config.SourceTenantID, config.AgreementID, config.SourceConnectionID)
		if err == nil || !sdk.IsTransientDBError(err) {
			return a, err
		}
		s.logger.Warn("Could not read the data-sharing agreement; trying again", "error", err)
		if !sleep(ctx, agreementRetryWait) {
			return nil, err
		}
	}
}

// agreementWatch holds the agreement a running bridge started under and
// whether that still stands.
type agreementWatch struct {
	started *agreement
	read    func() (*agreement, error)
	maxAge  time.Duration

	mu     sync.Mutex
	readAt time.Time // of the last reading that matched started
	over   error     // errAgreementEnded or errAgreementChanged, for good
}

// check returns nil while the agreement stands as it was when the bridge
// started, going by a reading at most maxAge old. errAgreementEnded and
// errAgreementChanged are final; any other error means it could not be read.
func (w *agreementWatch) check() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.over != nil {
		return w.over
	}
	if time.Since(w.readAt) < w.maxAge {
		return nil
	}
	now, err := w.read()
	switch {
	case errors.Is(err, errNoAgreement):
		w.over = errAgreementEnded
	case err != nil:
		return err
	case !now.equal(w.started):
		w.over = errAgreementChanged
	default:
		w.readAt = now.readAt
	}
	return w.over
}

// isOver reports whether err from check is final.
func isOver(err error) bool {
	return errors.Is(err, errAgreementEnded) || errors.Is(err, errAgreementChanged)
}

// sleep waits for d and reports false if ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
