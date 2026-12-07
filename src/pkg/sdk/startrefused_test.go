package sdk

import (
	"database/sql/driver"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

type reasonMatcher struct {
	contains []string
	never    []string
}

func (r reasonMatcher) Match(v driver.Value) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	for _, c := range r.contains {
		if !strings.Contains(s, c) {
			return false
		}
	}
	for _, n := range r.never {
		if strings.Contains(s, n) {
			return false
		}
	}
	return true
}

func TestRefuse_WritesErrorWithTenantSafeReason(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	g := &StartGuard{}
	mu := &sync.Mutex{}
	claim, _ := g.ReserveOrRetry(mu, "tenant-1", "conn-1", func() bool { return false }, nil)
	defer claim.Release()

	cause := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused"),
		Addr: &net.TCPAddr{IP: net.ParseIP("10.9.8.7"), Port: 22}}
	mock.ExpectExec("UPDATE connections SET status = 'error'").
		WithArgs(reasonMatcher{contains: []string{"cannot connect"}, never: []string{"10.9.8.7"}}, "conn-1", "tenant-1").
		WillReturnResult(sqlmock.NewResult(0, 1))

	claim.Refuse(db, slog.New(slog.NewTextHandler(io.Discard, nil)), "cannot connect", cause)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("no error status with a safe reason: %v", err)
	}
}

func TestRefuse_ReasonFromTheCauseAlone(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	g := &StartGuard{}
	mu := &sync.Mutex{}
	claim, _ := g.ReserveOrRetry(mu, "tenant-1", "conn-1", func() bool { return false }, nil)
	defer claim.Release()
	mock.ExpectExec("UPDATE connections SET status = 'error'").
		WithArgs("base_url must be https", "conn-1", "tenant-1").WillReturnResult(sqlmock.NewResult(0, 1))

	claim.Refuse(db, nil, "", errors.New("base_url must be https"))

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// A stop that took the claim while the start was in flight wins: nothing is
// written over the user's stop.
func TestRefuse_AStopThatTookTheClaimWins(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	g := &StartGuard{}
	mu := &sync.Mutex{}
	claim, _ := g.ReserveOrRetry(mu, "tenant-1", "conn-1", func() bool { return false }, nil)
	defer claim.Release()
	mock.ExpectExec("UPDATE connections SET status = 'error'").WillReturnResult(sqlmock.NewResult(0, 1))

	mu.Lock()
	g.StopLocked("conn-1")
	mu.Unlock()
	claim.Refuse(db, nil, "refused", nil)

	if err := mock.ExpectationsWereMet(); err == nil {
		t.Error("the refused start wrote error after a stop took its claim")
	}
}

// Without a tenant the UPDATE would be unscoped, so nothing is written.
func TestRefuse_NoTenantWritesNothing(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	g := &StartGuard{}
	mu := &sync.Mutex{}
	claim, _ := g.Reserve(mu, "conn-1", func() bool { return false })
	defer claim.Release()
	mock.ExpectExec("UPDATE connections SET status = 'error'").WillReturnResult(sqlmock.NewResult(0, 1))

	claim.Refuse(db, nil, "refused", nil)

	if err := mock.ExpectationsWereMet(); err == nil {
		t.Error("a claim without a tenant wrote a status")
	}
}
