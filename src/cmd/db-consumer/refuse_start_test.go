package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// A start whose source database cannot be opened writes status "error" with a
// reason, and the reason does not carry the address the host resolved to
// (#822, #819).

type refusalReason struct {
	contains string
	never    []string
}

func (r refusalReason) Match(v driver.Value) bool {
	s, ok := v.(string)
	if !ok || !strings.Contains(s, r.contains) {
		return false
	}
	for _, bad := range r.never {
		if strings.Contains(s, bad) {
			return false
		}
	}
	return true
}

func TestStart_RefusedSourceWritesErrorWithReason(t *testing.T) {
	dialErr := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused"),
		Addr: &net.TCPAddr{IP: net.ParseIP("10.1.2.3"), Port: 5432}}
	f := newSRFixture(t)
	f.c.openSource = func(string) (*sql.DB, error) { return nil, dialErr }
	f.expectLookup(nil)
	f.mock.ExpectExec("UPDATE connections SET status = 'error'").
		WithArgs(refusalReason{contains: "Failed to open source database", never: []string{"10.1.2.3"}}, srConn, srTenant).
		WillReturnResult(sqlmock.NewResult(0, 1))

	f.c.startConnection(context.Background(), srConn, srTenant)

	if n := f.activeCount(); n != 0 {
		t.Fatalf("start not refused (%d active)", n)
	}
	if err := f.mock.ExpectationsWereMet(); err != nil {
		t.Errorf("status error with a reason not written: %v", err)
	}
}
