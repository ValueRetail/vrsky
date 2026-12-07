package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sync"
)

// laneState is where one report node's lane stands (#898): the Retailhero
// store it serves, the highest report seq that is done with (delivered, or
// refused for good), and since when the lane has been waiting for the report
// after that one, in Unix milliseconds (0: not waiting). An empty StoreID is
// a lane that never saw a report.
type laneState struct {
	StoreID      string `json:"store_id"`
	Seq          uint64 `json:"seq"`
	BlockedSince int64  `json:"blocked_since,omitempty"`
}

// laneKey names a lane: one report node of one connection.
type laneKey struct {
	tenantID     string
	connectionID string
	nodeID       string
}

// laneStore keeps the lanes. with holds the lane for the whole of fn, so a
// second delivery for the same lane (another pod in a rolling update) waits
// until fn is done: one report per lane is in flight. It saves the state fn
// returns when it differs from the one fn was given, also when fn returns an
// error, and returns fn's error as it is.
type laneStore interface {
	with(ctx context.Context, k laneKey, fn func(laneState) (laneState, error)) error
}

// pgLanes keeps each lane in the node's connection_node_checkpoints row
// (state), which goes with the connection when it is deleted. The row is
// locked (SELECT … FOR UPDATE) for the duration of fn.
type pgLanes struct{ db *sql.DB }

// with: every query is scoped by (tenant_id, connection_id, node_id).
// lint:tenant-ok — each statement filters on tenant_id.
func (s pgLanes) with(ctx context.Context, k laneKey, fn func(laneState) (laneState, error)) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("report lane: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// The handler's context has no deadline, and a pod handles one message
	// of a connection at a time (#778): a lane held by another pod (a rolling
	// update) must not stall this connection for longer than a report call,
	// nor may a holder that
	// lost its network keep the lock until TCP times out. A timeout is an
	// ordinary retriable failure.
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '40s'`); err != nil {
		return fmt.Errorf("report lane: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SET LOCAL idle_in_transaction_session_timeout = '90s'`); err != nil {
		return fmt.Errorf("report lane: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO connection_node_checkpoints (tenant_id, connection_id, node_id, state, updated_at)
		 VALUES ($1, $2, $3, '{}'::jsonb, now())
		 ON CONFLICT (tenant_id, connection_id, node_id) DO NOTHING`,
		k.tenantID, k.connectionID, k.nodeID); err != nil {
		return fmt.Errorf("report lane: create: %w", err)
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx,
		`SELECT state FROM connection_node_checkpoints
		 WHERE tenant_id = $1 AND connection_id = $2 AND node_id = $3
		 FOR UPDATE`,
		k.tenantID, k.connectionID, k.nodeID).Scan(&raw); err != nil {
		return fmt.Errorf("report lane: read: %w", err)
	}
	var st laneState
	if err := json.Unmarshal(raw, &st); err != nil {
		// A state that can't be read is not a lane this code wrote: start
		// over, as for a new lane. The first report saves a readable one.
		st = laneState{}
	}

	next, ferr := fn(st)
	if next != st {
		body, err := json.Marshal(next)
		if err != nil {
			return fmt.Errorf("report lane: encode: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE connection_node_checkpoints SET state = $4, updated_at = now()
			 WHERE tenant_id = $1 AND connection_id = $2 AND node_id = $3`,
			k.tenantID, k.connectionID, k.nodeID, body); err != nil {
			return fmt.Errorf("report lane: save: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("report lane: commit: %w", err)
	}
	return ferr
}

// memLanes keeps lanes in memory, for tests that run the producer without a
// database. One lock for all lanes is enough there.
type memLanes struct {
	mu    sync.Mutex
	lanes map[laneKey]laneState
}

func (m *memLanes) with(_ context.Context, k laneKey, fn func(laneState) (laneState, error)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lanes == nil {
		m.lanes = map[laneKey]laneState{}
	}
	next, err := fn(m.lanes[k])
	m.lanes[k] = next
	return err
}

func (m *memLanes) get(k laneKey) laneState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lanes[k]
}
