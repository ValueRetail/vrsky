package main

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// A start the consumer refuses for its config writes status "error" with a
// reason the tenant can read (#822), instead of leaving the connection
// "running" with nothing ingested.

// refusalReason matches the last_error of a refused start: it names the
// refusal and carries none of the forbidden texts.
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

func TestStart_RefusedConfigWritesErrorWithReason(t *testing.T) {
	tests := []struct {
		name   string
		nodes  string
		reason refusalReason
	}{
		{"incomplete", `[{"id":"c1","type":"consumer","config":{"type":"sftp","sftp":{"host":"sftp","username":"u","password":"p","remote_dir":""}}}]`, refusalReason{"sftp config incomplete", nil}},
		{"no credentials", `[{"id":"c1","type":"consumer","config":{"type":"sftp","sftp":{"host":"sftp","username":"u","remote_dir":"/in"}}}]`, refusalReason{"no credentials", nil}},
		{"move_dir is remote_dir", `[{"id":"c1","type":"consumer","config":{"type":"sftp","sftp":{"host":"sftp","username":"u","password":"p","remote_dir":"/in","after_action":"move","move_dir":"/in"}}}]`, refusalReason{"move_dir", nil}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSRFixture(t)
			f.nodes = tt.nodes
			f.expectLookup(nil)
			f.mock.ExpectExec("UPDATE connections SET status = 'error'").WithArgs(tt.reason, srConn, srTenant).
				WillReturnResult(sqlmock.NewResult(0, 1))

			f.c.startConnection(context.Background(), srConn, srTenant)

			if n := f.activeCount(); n != 0 {
				t.Fatalf("start not refused (%d active)", n)
			}
			if err := f.mock.ExpectationsWereMet(); err != nil {
				t.Errorf("status error with a reason not written: %v", err)
			}
		})
	}
}
