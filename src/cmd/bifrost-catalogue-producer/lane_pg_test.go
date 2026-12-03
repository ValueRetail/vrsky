package main

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/lib/pq"

	"github.com/ValueRetail/vrsky/pkg/testdb"
)

// The report lane on a real Postgres (#898): kept in
// connection_node_checkpoints, held for the duration of a delivery, scoped by
// tenant. Skipped without VRSKY_TEST_POSTGRES_URL.

func lanePG(t *testing.T) (*sql.DB, laneKey) {
	t.Helper()
	db, err := sql.Open("postgres", testdb.Fresh(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	tenant := laneTenant(t, db)
	return db, laneKey{tenantID: tenant, connectionID: laneConnection(t, db, tenant), nodeID: "r1"}
}

func laneTenant(t *testing.T, db *sql.DB) string {
	t.Helper()
	ctx := context.Background()
	var owner, tenant string
	if err := db.QueryRowContext(ctx, `INSERT INTO users (email, password_hash, status)
		VALUES ('lane-'||gen_random_uuid()||'@example.com', 'x', 'active') RETURNING id`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `INSERT INTO tenants (name, slug, owner_id)
		VALUES ('lane', 'lane-'||gen_random_uuid(), $1) RETURNING id`, owner).Scan(&tenant); err != nil {
		t.Fatal(err)
	}
	return tenant
}

// laneConnection makes a connection in tenant.
func laneConnection(t *testing.T, db *sql.DB, tenant string) string {
	t.Helper()
	conn := uuid.NewString()
	if _, err := db.Exec(`INSERT INTO connections (id, tenant_id, name, status, nodes, edges)
		VALUES ($1, $2, $3, 'running', '[]'::jsonb, '[]'::jsonb)`, conn, tenant, "lane-"+conn); err != nil {
		t.Fatal(err)
	}
	return conn
}

func TestPGLanes_KeepsStateAcrossInstances(t *testing.T) {
	db, k := lanePG(t)
	ctx := context.Background()
	if err := (pgLanes{db}).with(ctx, k, func(st laneState) (laneState, error) {
		if st != (laneState{}) {
			t.Errorf("a new lane = %+v", st)
		}
		return laneState{StoreID: "S-1", Seq: 4, BlockedSince: 99}, nil
	}); err != nil {
		t.Fatal(err)
	}
	// A failed delivery still saves what it changed, and its error comes back.
	boom := errors.New("retailhero answered 503")
	if err := (pgLanes{db}).with(ctx, k, func(st laneState) (laneState, error) {
		if st != (laneState{StoreID: "S-1", Seq: 4, BlockedSince: 99}) {
			t.Errorf("state = %+v", st)
		}
		st.Seq = 5
		return st, boom
	}); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	var got laneState
	if err := (pgLanes{db}).with(ctx, k, func(st laneState) (laneState, error) { got = st; return st, nil }); err != nil {
		t.Fatal(err)
	}
	if got.Seq != 5 {
		t.Errorf("state after a failed delivery = %+v, want seq 5", got)
	}
	var tenant string
	if err := db.QueryRow(`SELECT tenant_id FROM connection_node_checkpoints WHERE connection_id = $1 AND node_id = $2`,
		k.connectionID, k.nodeID).Scan(&tenant); err != nil || tenant != k.tenantID {
		t.Errorf("row tenant = %q (%v), want %q", tenant, err, k.tenantID)
	}
}

// Two deliveries for one lane (two pods in a rolling update) take turns: the
// second sees what the first saved, never the state from before it.
func TestPGLanes_OneDeliveryPerLaneAtATime(t *testing.T) {
	db, k := lanePG(t)
	ctx := context.Background()
	inFirst := make(chan struct{})
	release := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = (pgLanes{db}).with(ctx, k, func(st laneState) (laneState, error) {
			close(inFirst)
			<-release
			return laneState{StoreID: "S-1", Seq: st.Seq + 1}, nil
		})
	}()
	<-inFirst

	secondSaw := make(chan laneState, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = (pgLanes{db}).with(ctx, k, func(st laneState) (laneState, error) {
			secondSaw <- st
			return laneState{StoreID: "S-1", Seq: st.Seq + 1}, nil
		})
	}()
	select {
	case st := <-secondSaw:
		t.Fatalf("the second delivery ran while the first held the lane (saw %+v)", st)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	if st := <-secondSaw; st.Seq != 1 {
		t.Errorf("the second delivery saw seq %d, want 1 (the first one's)", st.Seq)
	}

	// Another node of the same connection is not held by this one.
	other := k
	other.nodeID = "r2"
	if err := (pgLanes{db}).with(ctx, other, func(st laneState) (laneState, error) {
		if st.Seq != 0 {
			t.Errorf("another node's lane = %+v", st)
		}
		return st, nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A lane is the tenant's: another tenant naming the same connection and node
// (which Deliver never lets through: getNodes reads the connection by id and
// tenant) neither reads nor changes it.
func TestPGLanes_TenantScoped(t *testing.T) {
	db, k := lanePG(t)
	ctx := context.Background()
	if err := (pgLanes{db}).with(ctx, k, func(laneState) (laneState, error) {
		return laneState{StoreID: "S-1", Seq: 9}, nil
	}); err != nil {
		t.Fatal(err)
	}
	stranger := k
	stranger.tenantID = laneTenant(t, db)
	err := (pgLanes{db}).with(ctx, stranger, func(st laneState) (laneState, error) {
		if st.Seq != 0 {
			t.Errorf("another tenant read the lane: %+v", st)
		}
		return laneState{StoreID: "S-X", Seq: 1}, nil
	})
	if err != nil {
		t.Logf("other tenant: %v", err)
	}
	var seq string
	if err := db.QueryRow(`SELECT state->>'seq' FROM connection_node_checkpoints WHERE tenant_id = $1 AND connection_id = $2 AND node_id = $3`,
		k.tenantID, k.connectionID, k.nodeID).Scan(&seq); err != nil || seq != "9" {
		t.Errorf("the tenant's lane = %q (%v), want seq 9", seq, err)
	}
}

// Deleting the connection deletes its lanes.
func TestPGLanes_GoWithTheConnection(t *testing.T) {
	db, k := lanePG(t)
	if err := (pgLanes{db}).with(context.Background(), k, func(laneState) (laneState, error) {
		return laneState{StoreID: "S-1", Seq: 1}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM connections WHERE id = $1 AND tenant_id = $2`, k.connectionID, k.tenantID); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM connection_node_checkpoints WHERE connection_id = $1`, k.connectionID).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d lane rows left (%v)", n, err)
	}
}
