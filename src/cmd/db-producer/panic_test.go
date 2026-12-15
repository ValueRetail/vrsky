package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/messaging"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// A target whose write panics (#836). The subscriber turns the panic into a
// retry (#811), so before #836 every attempt wrote the rows again to the
// targets that had committed them: the skip set was only filled on an error
// return. Now they are remembered on a panic too, and the target that
// panicked is not, so it is written again.

// fakeTarget is a target database that counts the rows committed to it. The
// first panics inserts panic inside the driver, in the middle of the
// transaction.
type fakeTarget struct {
	rows   atomic.Int32
	panics atomic.Int32
}

func (f *fakeTarget) open() *sql.DB { return sql.OpenDB(fakeConnector{f}) }

type fakeConnector struct{ f *fakeTarget }

func (c fakeConnector) Connect(context.Context) (driver.Conn, error) { return &fakeConn{f: c.f}, nil }
func (c fakeConnector) Driver() driver.Driver                        { return fakeDriver{} }

type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) { return nil, errors.New("opened by name") }

type fakeConn struct {
	f       *fakeTarget
	pending int32 // rows inserted in the open transaction
}

func (c *fakeConn) Prepare(string) (driver.Stmt, error) { return fakeStmt{c}, nil }
func (c *fakeConn) Close() error                        { return nil }
func (c *fakeConn) Begin() (driver.Tx, error)           { c.pending = 0; return fakeTx{c}, nil }

type fakeTx struct{ c *fakeConn }

func (t fakeTx) Commit() error   { t.c.f.rows.Add(t.c.pending); t.c.pending = 0; return nil }
func (t fakeTx) Rollback() error { t.c.pending = 0; return nil }

type fakeStmt struct{ c *fakeConn }

func (fakeStmt) Close() error  { return nil }
func (fakeStmt) NumInput() int { return -1 }
func (s fakeStmt) Exec([]driver.Value) (driver.Result, error) {
	if s.c.f.panics.Add(-1) >= 0 {
		panic("insert blew up")
	}
	s.c.pending++
	return driver.RowsAffected(1), nil
}
func (fakeStmt) Query([]driver.Value) (driver.Rows, error) { return nil, errors.New("no queries here") }

func TestDeliver_PanickingTargetDoesNotRewriteTargetsThatTookIt(t *testing.T) {
	cases := []struct {
		name        string
		withHealthy bool  // a healthy target before the panicking one
		panics      int32 // inserts that panic
		// dlq: the message runs out of attempts and is replayed from the
		// DLQ with the panic gone.
		dlq bool
	}{
		{name: "second target panics once", withHealthy: true, panics: 1},
		{name: "second target panics on every attempt, then the DLQ replay", withHealthy: true, panics: messaging.MaxDeliveryAttempts, dlq: true},
		{name: "single target panics once", panics: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			good, bad := &fakeTarget{}, &fakeTarget{}
			bad.panics.Store(tc.panics)

			mgmtDB, mgmtMock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock mgmt: %v", err)
			}
			t.Cleanup(func() { _ = mgmtDB.Close() })
			const connID = "conn-db-panic"
			const node = `{"id":"NAME","type":"producer","config":{"type":"database","database":{"host":"NAME.test","table":"items","mode":"insert"}}}`
			nodes := strings.ReplaceAll(node, "NAME", "bad")
			if tc.withHealthy {
				nodes = strings.ReplaceAll(node, "NAME", "good") + "," + nodes
			}
			mgmtMock.MatchExpectationsInOrder(false)
			for i := 0; i < 5; i++ {
				mgmtMock.ExpectQuery("FROM connections WHERE id").
					WithArgs(connID).
					WillReturnRows(sqlmock.NewRows([]string{"nodes", "edges"}).AddRow([]byte("["+nodes+"]"), []byte(`[]`)))
			}

			p := &dbProducer{openTarget: func(dsn string) (*sql.DB, error) {
				switch {
				case strings.Contains(dsn, "good.test"):
					return good.open(), nil
				case strings.Contains(dsn, "bad.test"):
					return bad.open(), nil
				default:
					return nil, errors.New("unexpected target")
				}
			}}
			h := harness.NewProducerHarness(t, p, harness.Options{
				Name: "db-producer", DB: mgmtDB,
				Backoff: []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond},
			})

			env := envelope.New()
			env.ID = "db-panic-1"
			env.IntegrationID = connID
			env.TenantID = "tenant-1"
			env.ContentType = "application/json"
			env.Payload = []byte(`{"id":1,"name":"widget"}`)
			h.Publish(t, env)

			if tc.dlq {
				if got := h.ExpectDLQOnAttempt(t, 15*time.Second, messaging.MaxDeliveryAttempts); got.ID != env.ID {
					t.Fatalf("DLQ holds %s, want %s", got.ID, env.ID)
				}
				if n := bad.rows.Load(); n != 0 {
					t.Fatalf("panicking target has %d rows before the replay, want 0", n)
				}
				if n := p.writtenSet().size(); n != 1 {
					t.Fatalf("skip set holds %d entries after the DLQ, want 1 (the healthy target)", n)
				}
				// Retried the way the UI does: the same envelope under a new
				// message id.
				js, err := h.NATS().JetStream()
				if err != nil {
					t.Fatalf("jetstream: %v", err)
				}
				info, err := js.StreamInfo(messaging.DLQStreamName)
				if err != nil {
					t.Fatalf("dlq stream info: %v", err)
				}
				if err := messaging.RetryDLQ(js, env.TenantID, connID, info.State.LastSeq); err != nil {
					t.Fatalf("retry from the DLQ: %v", err)
				}
			}

			harness.Eventually(t, 10*time.Second, "the panicking target gets the row after its panics", func() bool {
				return bad.rows.Load() > 0
			})
			h.ExpectNoDLQ(t, 500*time.Millisecond)
			if n := bad.rows.Load(); n != 1 {
				t.Errorf("panicking target has %d rows, want 1", n)
			}
			wantGood := int32(0)
			if tc.withHealthy {
				wantGood = 1
			}
			if n := good.rows.Load(); n != wantGood {
				t.Errorf("healthy target has %d rows, want %d", n, wantGood)
			}
			harness.Eventually(t, 5*time.Second, "skip set empty once the message is delivered", func() bool {
				return p.writtenSet().size() == 0
			})
		})
	}
}
