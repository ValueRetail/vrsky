package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"

	"github.com/ValueRetail/vrsky/pkg/sdk"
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

// A source that answers the ping with a refusal a retry does not fix (the
// login) ends the start in "error" with a reason. One that does not answer
// is retried and writes nothing (#822).
func TestStart_PingFailureWritesErrorOnlyWhenPermanent(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		transient bool
	}{
		{"login refused", &pq.Error{Code: "28P01", Message: `password authentication failed for user "u"`}, false},
		{"connection refused", &net.OpError{Op: "dial", Net: "tcp",
			Addr: &net.TCPAddr{IP: net.ParseIP("10.1.2.3"), Port: 5432},
			Err:  &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSRFixture(t)
			srcDB, src, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = srcDB.Close() })
			src.ExpectPing().WillReturnError(tc.err)
			f.c.openSource = func(string) (*sql.DB, error) { return srcDB, nil }
			f.expectLookup(nil)
			if tc.transient {
				// Sentinel: matches any status write. A retried start must
				// leave it for the manual write below.
				f.mock.ExpectExec("UPDATE connections SET status").
					WillReturnResult(sqlmock.NewResult(0, 1))
			} else {
				f.mock.ExpectExec("UPDATE connections SET status = 'error'").
					WithArgs(refusalReason{contains: "Cannot reach database"}, srConn, srTenant).
					WillReturnResult(sqlmock.NewResult(0, 1))
			}

			err = f.c.tryStart(context.Background(), srConn, srTenant)
			if err == nil {
				t.Fatal("start succeeded with a failing ping")
			}
			if got := sdk.IsTransientStart(err); got != tc.transient {
				t.Errorf("transient = %v, want %v", got, tc.transient)
			}
			if err := src.ExpectationsWereMet(); err != nil {
				t.Fatalf("source not pinged: %v", err)
			}
			if tc.transient {
				if err := f.c.updateConnectionStatus(srConn, srTenant, "error"); err != nil {
					t.Errorf("the retried start wrote a status: %v", err)
				}
			}
			if err := f.mock.ExpectationsWereMet(); err != nil {
				t.Errorf("db: %v", err)
			}
		})
	}
}
