package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/pgdsn"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
	"github.com/ValueRetail/vrsky/pkg/sdk"
	"github.com/google/uuid"
	_ "github.com/lib/pq"
	"github.com/nats-io/nats.go"
)

// dbConsumer polls external source databases per active connection and publishes
// the resulting rows into the pipeline. It is an SDK Consumer: the runner
// provides NATS/DB/health/lifecycle; this type implements Configure (wire deps +
// register HTTP handlers), Run (subscribe to command subjects, block), and Stop
// (cancel pollers, close source pools).
type dbConsumer struct {
	sdk.BaseConsumer

	db      *sql.DB // management DB
	nc      *nats.Conn
	publish sdk.PublishFunc // injected by the runner; the one data-emit path
	logger  *slog.Logger

	// openSource dials a source database from a DSN. Defaulted to a real
	// postgres opener in Configure; tests inject a mock to avoid Docker.
	openSource func(connStr string) (*sql.DB, error)

	activeConnections map[string]*ActiveDBConnection
	mu                sync.RWMutex
	// starts holds the claim of each start in progress (#397); guarded by mu.
	starts sdk.StartGuard
	// retryPolicy times the retries of a failed start (#725); the zero value
	// is the SDK default. Tests shorten it.
	retryPolicy sdk.RetryPolicy

	// SSE event subscribers
	eventSubs   map[string][]chan DBEvent
	eventSubsMu sync.RWMutex

	startSub *nats.Subscription
	stopSub  *nats.Subscription
}

// Configure wires dependencies and registers the HTTP endpoints the UI uses
// (served on the SDK auxiliary HTTP port). Called once before Run.
func (s *dbConsumer) Configure(ctx context.Context, res *sdk.Resources) error {
	if res.DB == nil {
		return errors.New("db-consumer requires DATABASE_URL")
	}
	s.db = res.DB
	s.nc = res.NATS
	s.logger = res.Logger
	s.activeConnections = make(map[string]*ActiveDBConnection)
	s.eventSubs = make(map[string][]chan DBEvent)
	if s.openSource == nil {
		s.openSource = func(connStr string) (*sql.DB, error) { return sql.Open("postgres", connStr) }
	}

	s.RegisterHTTPHandler("/events/", s.handleEvents())
	s.RegisterInternalHTTPHandler("/test-connection/", withStoredPassword(s.db, handleTestConnection()))
	s.RegisterInternalHTTPHandler("/sample-data/", withStoredPassword(s.db, handleSampleData()))
	s.RegisterInternalHTTPHandler("/schema/", withStoredPassword(s.db, handleSchema()))

	res.Health.SetReady(true)
	return nil
}

// Run subscribes to the connection command subjects and blocks until the runner
// cancels ctx. Per-connection polling is driven from the command handlers.
func (s *dbConsumer) Run(ctx context.Context, publish sdk.PublishFunc) error {
	s.publish = publish
	s.logger.Info("Starting DB Consumer Service")

	startSub, err := s.nc.Subscribe("vrsky.commands.*.connection.start", s.handleStartCommand)
	if err != nil {
		return fmt.Errorf("failed to subscribe to start commands: %w", err)
	}
	s.startSub = startSub

	stopSub, err := s.nc.Subscribe("vrsky.commands.*.connection.stop", s.handleStopCommand)
	if err != nil {
		return fmt.Errorf("failed to subscribe to stop commands: %w", err)
	}
	s.stopSub = stopSub

	s.logger.Info("Subscribed to NATS command topics")
	// Bring back what the database says is running: start/stop are NATS commands
	// and are not persisted, so without this a restart silently stopped every
	// pipeline on this service until someone redeployed it.
	sdk.RestoreRunning(ctx, s.db, s.logger, "database", s.startConnection)

	<-ctx.Done()
	return nil
}

// Stop cancels all pollers and closes source DB pools. The SDK runner calls
// this after Run returns.
func (s *dbConsumer) Stop(ctx context.Context) error {
	s.logger.Info("Stopping DB Consumer Service")

	if s.startSub != nil {
		_ = s.startSub.Unsubscribe()
	}
	if s.stopSub != nil {
		_ = s.stopSub.Unsubscribe()
	}

	s.mu.Lock()
	for connId, ac := range s.activeConnections {
		s.logger.Info("Stopping db consumer", "connection_id", connId)
		ac.Cancel()
		if ac.SourceDB != nil {
			ac.SourceDB.Close()
		}
	}
	s.activeConnections = make(map[string]*ActiveDBConnection)
	// A start still in flight must not leave a poller nobody will cancel.
	s.starts.StopAllLocked()
	s.mu.Unlock()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Second):
		return nil
	}
}

type DBEvent struct {
	Type    string `json:"type"` // "connected", "query", "rows", "error", "disconnected"
	Message string `json:"message,omitempty"`
	Count   int    `json:"count,omitempty"`
	Time    string `json:"time"`
}

type ActiveDBConnection struct {
	ConnectionID string
	TenantID     string
	SourceDB     *sql.DB
	Cancel       context.CancelFunc
	DBConfig     SourceDBConfig
}

// sourceConnectTimeout bounds connecting to a source database, in seconds,
// so a host that drops packets fails the start in seconds, not minutes.
const sourceConnectTimeout = 10

type SourceDBConfig struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"`
	Database string `json:"database"`
	SSLMode  string `json:"sslmode"`
	Query    string `json:"query"`
	Table    string `json:"table"`
	Interval int    `json:"poll_interval_seconds"` // 0 = one-shot
}

type CommandMessage struct {
	ConnectionID string `json:"connection_id"`
	TenantID     string `json:"tenant_id"`
}

func (s *dbConsumer) handleStartCommand(msg *nats.Msg) {
	var cmd CommandMessage
	if err := json.Unmarshal(msg.Data, &cmd); err != nil {
		s.logger.Error("Failed to parse start command", "error", err)
		return
	}
	s.startConnection(context.Background(), cmd.ConnectionID, cmd.TenantID)
}

// startConnection is the start command's work, also what RestoreRunning calls on
// boot for every pipeline the database says is running (plans/stable-connections.md).
// A start that fails for a reason that passes (the management database or
// the source database not answering) is retried in the background (#725).
func (s *dbConsumer) startConnection(ctx context.Context, connectionID, tenantID string) {
	s.starts.StartRetrying(ctx, sdk.RetryOptions{Mu: &s.mu, DB: s.db, Logger: s.logger, Policy: s.retryPolicy}, tenantID, connectionID,
		func(ctx context.Context) error { return s.tryStart(ctx, connectionID, tenantID) })
}

// tryStart is one start attempt. It returns nil unless the start failed; a
// failure marked sdk.TransientStart is retried, any other is not.
func (s *dbConsumer) tryStart(ctx context.Context, connectionID, tenantID string) error {
	s.logger.Info("Received start command", "connection_id", connectionID, "tenant_id", tenantID)

	// Restore and the start-command handler call this on different goroutines.
	// The check and the claim are one critical section, so a second start for
	// the same connection stops here instead of starting a second poller (#397).
	// A start refused while another is in flight is not lost: it runs again if
	// that one gives up without activating (#424). The refused call returns
	// right away, so the retry gets its caller's ctx, before any reassignment.
	claim, ok := s.starts.ReserveOrRetryContext(ctx, &s.mu, tenantID, connectionID, func() bool { _, ok := s.activeConnections[connectionID]; return ok },
		func() { s.startConnection(ctx, connectionID, tenantID) })
	if !ok {
		s.logger.Warn("DB consumer already active or starting", "connection_id", connectionID)
		return nil
	}
	// Frees the claim on every early return below; a no-op once active.
	defer claim.Release()

	conn, err := s.getConnection(connectionID, tenantID)
	if err != nil {
		s.logger.Error("Failed to fetch connection", "error", err)
		return sdk.TransientIfDBDown(err)
	}

	dbConfig, ok := s.extractDBConfig(conn)
	if !ok {
		s.logger.Debug("Not a database consumer, ignoring", "connection_id", connectionID)
		return nil
	}

	// Build connection string for source database
	if dbConfig.Port == 0 {
		dbConfig.Port = 5432
	}
	if dbConfig.SSLMode == "" {
		dbConfig.SSLMode = "disable"
	}

	connStr := pgdsn.Build(pgdsn.Config{
		Host: dbConfig.Host, Port: dbConfig.Port, User: dbConfig.User, Password: dbConfig.Password,
		Database: dbConfig.Database, SSLMode: dbConfig.SSLMode, ConnectTimeout: sourceConnectTimeout,
	})

	sourceDB, err := s.openSource(connStr)
	if err != nil {
		claim.Refuse(s.db, s.logger.With("connection_id", connectionID), "Failed to open source database", err)
		// The event stream is the tenant's: a dial error names the address
		// the host resolved to and the resolver (#819).
		s.emitEvent(connectionID, DBEvent{
			Type: "error", Message: "Failed to connect: " + safeurl.TenantText(err),
			Time: time.Now().UTC().Format(time.RFC3339),
		})
		return err
	}

	if err := sourceDB.Ping(); err != nil {
		s.logger.Error("Failed to ping source database", "error", safeurl.Detail(err))
		sourceDB.Close()
		s.emitEvent(connectionID, DBEvent{
			Type: "error", Message: "Cannot reach database: " + safeurl.TenantText(err),
			Time: time.Now().UTC().Format(time.RFC3339),
		})
		// A source that does not answer may come back; one that refuses the
		// login or the database name will not.
		perr := sdk.TransientIfDBDown(err)
		if !sdk.IsTransientStart(perr) {
			claim.Refuse(s.db, s.logger.With("connection_id", connectionID), "Cannot reach database", err)
		}
		return perr
	}

	ctx, cancel := context.WithCancel(context.Background())

	ac := &ActiveDBConnection{
		ConnectionID: connectionID,
		TenantID:     tenantID,
		SourceDB:     sourceDB,
		Cancel:       cancel,
		DBConfig:     dbConfig,
	}

	// A stop that arrived during the work above has taken the claim back and wins.
	if !claim.Activate(func() { s.activeConnections[connectionID] = ac }) {
		cancel()
		sourceDB.Close()
		s.logger.Info("Start abandoned: a stop arrived while it was in progress", "connection_id", connectionID)
		return nil
	}

	// Through the guard's status order: a stop that cancelled the connection
	// since Activate and wrote "stopped" first makes this a no-op (#423).
	claim.RunningStatus().Write(func() {
		if err := s.updateConnectionStatus(connectionID, tenantID, "running"); err != nil {
			s.logger.Error("Failed to update connection status", "error", err)
		}
	})

	s.emitEvent(connectionID, DBEvent{
		Type: "connected", Message: fmt.Sprintf("Connected to %s@%s:%d/%s", dbConfig.User, dbConfig.Host, dbConfig.Port, dbConfig.Database),
		Time: time.Now().UTC().Format(time.RFC3339),
	})

	go s.runConsumer(ctx, ac)

	s.logger.Info("DB consumer started", "connection_id", connectionID, "host", dbConfig.Host, "database", dbConfig.Database)
	return nil
}

func (s *dbConsumer) handleStopCommand(msg *nats.Msg) {
	var cmd CommandMessage
	if err := json.Unmarshal(msg.Data, &cmd); err != nil {
		s.logger.Error("Failed to parse stop command", "error", err)
		return
	}

	s.mu.Lock()
	// The stop must name the tenant the connection is starting or active for,
	// in its payload and on its subject; one naming another tenant changes
	// nothing (#498). A start still in progress gives up instead of finishing
	// after the stop (#397).
	starting, err := s.starts.StopForTenantLocked(msg.Subject, cmd.TenantID, cmd.ConnectionID)
	if err != nil {
		s.mu.Unlock()
		s.logger.Warn("Ignoring stop command for another tenant", "connection_id", cmd.ConnectionID, "error", err)
		return
	}
	ac, exists := s.activeConnections[cmd.ConnectionID]
	if exists {
		ac.Cancel()
		if ac.SourceDB != nil {
			ac.SourceDB.Close()
		}
		delete(s.activeConnections, cmd.ConnectionID)
	}
	// Taken with the stop, and only when there is something to write: of this
	// "stopped" write and a start's "running" write, only the one for the later
	// of the stop and the start's Activate is left standing, whichever reaches
	// the database first (#423).
	var stopped sdk.StatusWrite
	if exists {
		stopped = s.starts.StopStatusLocked(cmd.TenantID, cmd.ConnectionID)
	}
	s.mu.Unlock()
	if starting {
		s.logger.Info("Stop arrived while the connection was starting; the start is abandoned", "connection_id", cmd.ConnectionID)
	}

	if !exists {
		return
	}

	s.emitEvent(cmd.ConnectionID, DBEvent{
		Type: "disconnected", Message: "Stopped",
		Time: time.Now().UTC().Format(time.RFC3339),
	})

	stopped.Write(func() {
		if err := s.updateConnectionStatus(cmd.ConnectionID, cmd.TenantID, "stopped"); err != nil {
			s.logger.Error("Failed to update connection status", "error", err)
		}
	})
}

func (s *dbConsumer) runConsumer(ctx context.Context, ac *ActiveDBConnection) {
	logger := s.logger.With("connection_id", ac.ConnectionID)

	query := ac.DBConfig.Query
	if query == "" && ac.DBConfig.Table != "" {
		query = fmt.Sprintf("SELECT * FROM %s", ac.DBConfig.Table)
	}
	if query == "" {
		s.emitEvent(ac.ConnectionID, DBEvent{
			Type: "error", Message: "No query or table specified",
			Time: time.Now().UTC().Format(time.RFC3339),
		})
		return
	}

	// Run query immediately
	s.executeAndPublish(ctx, ac, query, logger)

	// If polling, repeat on interval
	interval := ac.DBConfig.Interval
	if interval <= 0 {
		return // one-shot
	}

	ticker := time.NewTicker(time.Duration(interval) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.executeAndPublish(ctx, ac, query, logger)
		}
	}
}

func (s *dbConsumer) executeAndPublish(ctx context.Context, ac *ActiveDBConnection, query string, logger *slog.Logger) {
	s.emitEvent(ac.ConnectionID, DBEvent{
		Type: "query", Message: "Executing query...",
		Time: time.Now().UTC().Format(time.RFC3339),
	})

	rows, err := ac.SourceDB.QueryContext(ctx, query)
	if err != nil {
		logger.Error("Query failed", "error", err)
		s.emitEvent(ac.ConnectionID, DBEvent{
			Type: "error", Message: "Query failed: " + safeurl.TenantText(err),
			Time: time.Now().UTC().Format(time.RFC3339),
		})
		return
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		logger.Error("Failed to get columns", "error", err)
		return
	}

	// Collect all rows into a single array
	var allRows []map[string]interface{}
	for rows.Next() {
		values := make([]interface{}, len(columns))
		valuePtrs := make([]interface{}, len(columns))
		for i := range values {
			valuePtrs[i] = &values[i]
		}

		if err := rows.Scan(valuePtrs...); err != nil {
			logger.Error("Failed to scan row", "error", err)
			continue
		}

		rowMap := make(map[string]interface{})
		for i, col := range columns {
			val := values[i]
			if b, ok := val.([]byte); ok {
				rowMap[col] = string(b)
			} else {
				rowMap[col] = val
			}
		}
		allRows = append(allRows, rowMap)
	}

	// A driver error mid-iteration (e.g. the source connection drops) makes
	// rows.Next() return false with no panic; without this check the partial
	// result set would be published downstream and cached as authoritative.
	if err := rows.Err(); err != nil {
		logger.Error("Row iteration failed; not publishing partial result", "error", err)
		s.emitEvent(ac.ConnectionID, DBEvent{
			Type: "error", Message: "Query failed mid-read: " + safeurl.TenantText(err),
			Time: time.Now().UTC().Format(time.RFC3339),
		})
		return
	}

	if len(allRows) == 0 {
		logger.Info("Query returned 0 rows")
		s.emitEvent(ac.ConnectionID, DBEvent{
			Type: "rows", Message: "Query returned 0 rows", Count: 0,
			Time: time.Now().UTC().Format(time.RFC3339),
		})
		return
	}

	// Marshal all rows as a single JSON array
	payload, err := json.MarshalIndent(allRows, "", "  ")
	if err != nil {
		logger.Error("Failed to marshal rows", "error", err)
		return
	}

	// Determine filename from table or query
	filename := ac.DBConfig.Table
	if filename == "" {
		filename = "query_result"
	}
	filename += ".json"

	env := &envelope.Envelope{
		ID:            uuid.New().String(),
		TenantID:      ac.TenantID,
		IntegrationID: ac.ConnectionID,
		Payload:       payload,
		PayloadSize:   int64(len(payload)),
		ContentType:   "application/json",
		Source:        fmt.Sprintf("db:%s/%s", ac.DBConfig.Host, ac.DBConfig.Database),
		CurrentStep:   0,
		StepHistory:   []string{"db-consumer"},
		CreatedAt:     time.Now().UTC(),
		Metadata:      map[string]interface{}{"columns": columns, "row_count": len(allRows), "filename": filename},
	}

	if err := s.publish(ctx, env); err != nil {
		logger.Error("Failed to publish to JetStream", "error", err)
		return
	}
	// last_payload (the UI's data-structure preview) is written by the SDK's
	// publish closure: tenant-scoped, one write per connection per 30 s.

	logger.Info("Query executed", "rows", len(allRows))
	s.emitEvent(ac.ConnectionID, DBEvent{
		Type: "rows", Message: fmt.Sprintf("Published %d rows in 1 file", len(allRows)), Count: len(allRows),
		Time: time.Now().UTC().Format(time.RFC3339),
	})
}

// --- Event broadcasting ---

func (s *dbConsumer) subscribeEvents(connectionID string) (chan DBEvent, func()) {
	ch := make(chan DBEvent, 50)
	s.eventSubsMu.Lock()
	s.eventSubs[connectionID] = append(s.eventSubs[connectionID], ch)
	s.eventSubsMu.Unlock()

	return ch, func() {
		s.eventSubsMu.Lock()
		defer s.eventSubsMu.Unlock()
		subs := s.eventSubs[connectionID]
		for i, sub := range subs {
			if sub == ch {
				s.eventSubs[connectionID] = append(subs[:i], subs[i+1:]...)
				close(ch)
				break
			}
		}
	}
}

func (s *dbConsumer) emitEvent(connectionID string, event DBEvent) {
	s.eventSubsMu.RLock()
	defer s.eventSubsMu.RUnlock()
	for _, ch := range s.eventSubs[connectionID] {
		select {
		case ch <- event:
		default:
		}
	}
}

// --- DB helpers ---

type Connection struct {
	ID       string
	TenantID string
	Name     string
	Nodes    json.RawMessage
	Edges    json.RawMessage
}

type Node struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config"`
}

func (s *dbConsumer) getConnection(connectionID, tenantID string) (*Connection, error) {
	var conn Connection
	err := s.db.QueryRow(
		`SELECT id, tenant_id, name, nodes, edges FROM connections WHERE id = $1 AND tenant_id = $2`,
		connectionID, tenantID,
	).Scan(&conn.ID, &conn.TenantID, &conn.Name, &conn.Nodes, &conn.Edges)

	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("connection not found: %s", connectionID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query connection: %w", err)
	}

	// Resolve any *_secret_id references in node configs to plaintext so
	// the downstream extractDBConfig path sees a regular DSN string.
	resolved, err := s.resolveSecretsInNodes(conn.Nodes, tenantID)
	if err != nil {
		return nil, fmt.Errorf("resolve secrets: %w", err)
	}
	conn.Nodes = resolved
	return &conn, nil
}

// resolveSecretsInNodes walks the nodes[] array, runs the resolver on this
// connector's own node, and re-marshals. Errors here are fatal — we'd rather
// fail loud than connect with the wrong password.
func (s *dbConsumer) resolveSecretsInNodes(nodesJSON json.RawMessage, tenantID string) (json.RawMessage, error) {
	if len(nodesJSON) == 0 {
		return nodesJSON, nil
	}
	var nodes []map[string]json.RawMessage
	if err := json.Unmarshal(nodesJSON, &nodes); err != nil {
		return nodesJSON, err
	}
	reader := crypto.NewSQLSecretReader(s.db)
	for _, n := range nodes {
		// Only our own node, and in it only the credential fields (#853):
		// another connector's settings are not ours to resolve.
		var role string
		var kind struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(n["type"], &role) != nil || role != "consumer" ||
			json.Unmarshal(n["config"], &kind) != nil || kind.Type != "database" {
			continue
		}
		resolved, err := crypto.ResolveNodeSecrets(context.Background(), reader, tenantID, n["config"])
		if err != nil {
			return nodesJSON, err
		}
		n["config"] = resolved
	}
	return json.Marshal(nodes)
}

func (s *dbConsumer) extractDBConfig(conn *Connection) (SourceDBConfig, bool) {
	var nodes []Node
	if err := json.Unmarshal(conn.Nodes, &nodes); err != nil {
		return SourceDBConfig{}, false
	}
	for _, node := range nodes {
		if node.Type != "consumer" {
			continue
		}
		var config struct {
			Type     string         `json:"type"`
			Database SourceDBConfig `json:"database"`
		}
		if err := json.Unmarshal(node.Config, &config); err != nil {
			continue
		}
		if config.Type == "database" {
			return config.Database, true
		}
	}
	return SourceDBConfig{}, false
}

func (s *dbConsumer) updateConnectionStatus(connectionID, tenantID, status string) error {
	var query string
	if status == "running" {
		query = `UPDATE connections SET status = $1, started_at = NOW(), updated_at = NOW() WHERE id = $2 AND tenant_id = $3`
	} else {
		query = `UPDATE connections SET status = $1, stopped_at = NOW(), updated_at = NOW() WHERE id = $2 AND tenant_id = $3`
	}
	_, err := s.db.Exec(query, status, connectionID, tenantID)
	return err
}
