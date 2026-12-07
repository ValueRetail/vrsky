package main

import (
	"context"
	"database/sql/driver"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// A watch directory outside the workspace's own files is refused, and the
// connection ends in status "error" with a reason that does not name the
// server's paths (#822).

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

func TestStart_RefusedWatchDirWritesErrorWithReason(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	base := t.TempDir()
	c := &fileConsumer{
		db:                db,
		logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		baseDir:           base,
		activeConnections: make(map[string]*ActiveConnection),
	}
	mock.ExpectQuery("SELECT id, tenant_id, name, nodes, edges FROM connections").WithArgs(raceConnID, raceTenant).
		WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "name", "nodes", "edges"}).
			AddRow(raceConnID, raceTenant, "File", []byte(nodesWithPath("/etc")), []byte(`[]`)))
	mock.ExpectExec("UPDATE connections SET status = 'error'").
		WithArgs(refusalReason{contains: "watch directory", never: []string{base, "/etc"}}, raceConnID, raceTenant).
		WillReturnResult(sqlmock.NewResult(0, 1))

	c.startConnection(context.Background(), raceConnID, raceTenant)

	c.mu.RLock()
	n := len(c.activeConnections)
	c.mu.RUnlock()
	if n != 0 {
		t.Fatalf("start not refused (%d active)", n)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("status error with a reason not written: %v", err)
	}
}
