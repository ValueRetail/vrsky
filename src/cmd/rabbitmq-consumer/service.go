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

	_ "github.com/lib/pq"
	"github.com/nats-io/nats.go"

	"github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/sdk"
)

const reconnectBackoff = 2 * time.Second

// rabbitConsumer consumes from a RabbitMQ queue per active connection and
// publishes each message into the pipeline, acking only after a successful
// publish. SDK Consumer: Configure wires deps, Run subscribes to command
// subjects and blocks, Stop cancels the per-connection loops.
type rabbitConsumer struct {
	sdk.BaseConsumer

	db      *sql.DB
	nc      *nats.Conn
	publish sdk.PublishFunc
	logger  *slog.Logger

	// dial opens an AMQP source. Defaulted to realDial in Configure; tests
	// inject a fake so the loop runs without a broker.
	dial dialFunc
	// sample peeks one message off the queue for the schema-preview endpoint
	// (#144). Defaulted to realRabbitSample in Configure; tests stub it.
	sample rabbitSampleFunc

	active map[string]context.CancelFunc
	mu     sync.RWMutex
	// starts holds the claim of each start in progress (#397); guarded by mu.
	starts sdk.StartGuard
	// retryPolicy times the retries of a failed start (#725); the zero value
	// is the SDK default. Tests shorten it.
	retryPolicy sdk.RetryPolicy

	startSub *nats.Subscription
	stopSub  *nats.Subscription
}

// RabbitMQConfig is the per-node configuration (config.rabbitmq). Password is
// resolved from password_secret_id before use.
type RabbitMQConfig struct {
	URL          string `json:"url"` // amqp://host:5672 (creds optional in URL)
	Username     string `json:"username"`
	Password     string `json:"password"` // resolved from password_secret_id
	Exchange     string `json:"exchange"`
	ExchangeType string `json:"exchange_type"` // default topic when exchange set
	Queue        string `json:"queue"`
	RoutingKey   string `json:"routing_key"`
}

type nodeConfig struct {
	Type     string          `json:"type"`
	RabbitMQ *RabbitMQConfig `json:"rabbitmq"`
}

type node struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config"`
}

type commandMessage struct {
	ConnectionID string `json:"connection_id"`
	TenantID     string `json:"tenant_id"`
}

// Configure wires dependencies. Called once before Run.
func (c *rabbitConsumer) Configure(ctx context.Context, res *sdk.Resources) error {
	if res.DB == nil {
		return errors.New("rabbitmq-consumer requires DATABASE_URL (per-connection config lives in the connections table)")
	}
	c.db = res.DB
	c.nc = res.NATS
	c.logger = res.Logger
	c.active = make(map[string]context.CancelFunc)
	if c.dial == nil {
		c.dial = realDial
	}
	if c.sample == nil {
		c.sample = realRabbitSample
	}
	c.RegisterInternalHTTPHandler("/test-connection/", c.handleTestConnection())
	c.RegisterInternalHTTPHandler("/sample-data/", c.handleSampleData())
	res.Health.SetReady(true)
	return nil
}

// Run subscribes to the connection command subjects and blocks until ctx is
// cancelled. Per-connection consume loops are driven from the handlers.
func (c *rabbitConsumer) Run(ctx context.Context, publish sdk.PublishFunc) error {
	c.publish = publish

	startSub, err := c.nc.Subscribe("vrsky.commands.*.connection.start", c.handleStartCommand)
	if err != nil {
		return fmt.Errorf("subscribe start commands: %w", err)
	}
	c.startSub = startSub

	stopSub, err := c.nc.Subscribe("vrsky.commands.*.connection.stop", c.handleStopCommand)
	if err != nil {
		return fmt.Errorf("subscribe stop commands: %w", err)
	}
	c.stopSub = stopSub

	c.logger.Info("Subscribed to NATS command topics")
	// Bring back what the database says is running: start/stop are NATS commands
	// and are not persisted, so without this a restart silently stopped every
	// pipeline on this service until someone redeployed it.
	sdk.RestoreRunning(ctx, c.db, c.logger, "rabbitmq", c.startConnection)

	<-ctx.Done()
	return nil
}

// Stop cancels all consume loops. The SDK runner calls this after Run returns.
func (c *rabbitConsumer) Stop(ctx context.Context) error {
	if c.startSub != nil {
		_ = c.startSub.Unsubscribe()
	}
	if c.stopSub != nil {
		_ = c.stopSub.Unsubscribe()
	}
	c.mu.Lock()
	for id, cancel := range c.active {
		c.logger.Info("Stopping RabbitMQ consumer", "connection_id", id)
		cancel()
	}
	c.active = make(map[string]context.CancelFunc)
	// A start still in flight must not leave a poller nobody will cancel.
	c.starts.StopAllLocked()
	c.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
	}
	return nil
}

func (c *rabbitConsumer) handleStartCommand(msg *nats.Msg) {
	var cmd commandMessage
	if err := json.Unmarshal(msg.Data, &cmd); err != nil {
		c.logger.Error("parse start command", "error", err)
		return
	}
	c.startConnection(context.Background(), cmd.ConnectionID, cmd.TenantID)
}

// startConnection is the start command's work, also what RestoreRunning calls on
// boot for every pipeline the database says is running (plans/stable-connections.md).
// A start that fails for a reason that passes (the management database not
// answering) is retried in the background (#725).
func (c *rabbitConsumer) startConnection(ctx context.Context, connectionID, tenantID string) {
	c.starts.StartRetrying(ctx, sdk.RetryOptions{Mu: &c.mu, DB: c.db, Logger: c.logger, Policy: c.retryPolicy}, tenantID, connectionID,
		func(ctx context.Context) error { return c.tryStart(ctx, connectionID, tenantID) })
}

// tryStart is one start attempt. It returns nil unless the start failed; a
// failure marked sdk.TransientStart is retried, any other is not.
func (c *rabbitConsumer) tryStart(ctx context.Context, connectionID, tenantID string) error {
	logger := c.logger.With("connection_id", connectionID, "tenant_id", tenantID)

	// Restore and the start-command handler call this on different goroutines.
	// The check and the claim are one critical section, so a second start for
	// the same connection stops here instead of starting a second poller (#397).
	// A start refused while another is in flight is not lost: it runs again if
	// that one gives up without activating (#424). The refused call returns
	// right away, so the retry gets its caller's ctx, before any reassignment.
	claim, ok := c.starts.ReserveOrRetryContext(ctx, &c.mu, tenantID, connectionID, func() bool { _, ok := c.active[connectionID]; return ok },
		func() { c.startConnection(ctx, connectionID, tenantID) })
	if !ok {
		logger.Warn("RabbitMQ consumer already running or starting")
		return nil
	}
	// Frees the claim on every early return below; a no-op once active.
	defer claim.Release()

	cfg, ok, err := c.loadConfig(connectionID, tenantID)
	if err != nil {
		return sdk.TransientIfDBDown(err)
	}
	if !ok {
		logger.Debug("Not a RabbitMQ consumer for this connection, ignoring")
		return nil
	}
	if cfg.URL == "" || cfg.Queue == "" {
		claim.Refuse(c.db, logger, "rabbitmq config incomplete (need url, queue)", nil)
		return errors.New("rabbitmq config incomplete (need url, queue)")
	}

	ctx, cancel := context.WithCancel(context.Background())
	// A stop that arrived during the work above has taken the claim back and wins.
	if !claim.Activate(func() { c.active[connectionID] = cancel }) {
		cancel()
		logger.Info("Start abandoned: a stop arrived while it was in progress")
		return nil
	}
	// Through the guard's status order: a stop that cancelled the connection
	// since Activate and wrote "stopped" first makes this a no-op (#423).
	claim.RunningStatus().Write(func() { _ = c.updateConnectionStatus(connectionID, tenantID, "running") })

	logger.Info("Starting RabbitMQ consumer", "queue", cfg.Queue, "exchange", cfg.Exchange)
	go c.consumeLoop(ctx, connectionID, tenantID, cfg, logger)
	return nil
}

func (c *rabbitConsumer) handleStopCommand(msg *nats.Msg) {
	var cmd commandMessage
	if err := json.Unmarshal(msg.Data, &cmd); err != nil {
		c.logger.Error("parse stop command", "error", err)
		return
	}
	c.mu.Lock()
	// The stop must name the tenant the connection is starting or active for,
	// in its payload and on its subject; one naming another tenant changes
	// nothing (#498). A start still in progress gives up instead of finishing
	// after the stop (#397).
	starting, err := c.starts.StopForTenantLocked(msg.Subject, cmd.TenantID, cmd.ConnectionID)
	if err != nil {
		c.mu.Unlock()
		c.logger.Warn("Ignoring stop command for another tenant", "connection_id", cmd.ConnectionID, "error", err)
		return
	}
	cancel, exists := c.active[cmd.ConnectionID]
	if exists {
		cancel()
		delete(c.active, cmd.ConnectionID)
	}
	// Taken with the stop, and only when there is something to write: of this
	// "stopped" write and a start's "running" write, only the one for the later
	// of the stop and the start's Activate is left standing, whichever reaches
	// the database first (#423).
	var stopped sdk.StatusWrite
	if exists {
		stopped = c.starts.StopStatusLocked(cmd.TenantID, cmd.ConnectionID)
	}
	c.mu.Unlock()
	if starting {
		c.logger.Info("Stop arrived while the connection was starting; the start is abandoned", "connection_id", cmd.ConnectionID)
	}
	if exists {
		stopped.Write(func() { _ = c.updateConnectionStatus(cmd.ConnectionID, cmd.TenantID, "stopped") })
		c.logger.Info("RabbitMQ consumer stopped", "connection_id", cmd.ConnectionID)
	}
}

// consumeLoop (re)connects and forwards deliveries, acking only after a
// successful publish (acceptance criterion #1). A dropped connection reconnects
// after a short backoff.
func (c *rabbitConsumer) consumeLoop(ctx context.Context, connID, tenantID string, cfg *RabbitMQConfig, logger *slog.Logger) {
	for {
		if ctx.Err() != nil {
			return
		}
		src, err := c.dial(cfg)
		if err != nil {
			logger.Error("RabbitMQ connect failed; retrying", "error", err)
			if !sleepCtx(ctx, reconnectBackoff) {
				return
			}
			continue
		}
		c.drain(ctx, connID, tenantID, src, logger)
		src.Close()
		if ctx.Err() != nil {
			return
		}
		// drain returned without ctx cancel → connection error; reconnect.
		if !sleepCtx(ctx, reconnectBackoff) {
			return
		}
	}
}

func (c *rabbitConsumer) drain(ctx context.Context, connID, tenantID string, src amqpSource, logger *slog.Logger) {
	for {
		d, err := src.Next(ctx)
		if err != nil {
			if ctx.Err() == nil {
				logger.Warn("RabbitMQ delivery error; will reconnect", "error", err)
			}
			return
		}
		if err := c.publishBody(ctx, connID, tenantID, d.Body); err != nil {
			logger.Error("publish failed; nacking for redelivery", "error", err)
			_ = d.nack()
			continue
		}
		if err := d.ack(); err != nil && ctx.Err() == nil {
			logger.Warn("ack failed after publish (message may redeliver)", "error", err)
		}
	}
}

func (c *rabbitConsumer) publishBody(ctx context.Context, connID, tenantID string, body []byte) error {
	env := envelope.New()
	env.TenantID = tenantID
	env.IntegrationID = connID
	env.ContentType = detectContentType(body)
	env.Source = "rabbitmq-consumer"
	env.Payload = body
	env.PayloadSize = int64(len(body))
	env.StepHistory = []string{"rabbitmq-consumer"}
	env.Metadata = map[string]interface{}{}
	return c.publish(ctx, env)
}

// --- DB helpers ---

// getConfig loads the connection, resolves *_secret_id references, and extracts
// the RabbitMQ consumer node config.
func (c *rabbitConsumer) getConfig(connectionID, tenantID string) (*RabbitMQConfig, bool) {
	cfg, ok, _ := c.loadConfig(connectionID, tenantID)
	return cfg, ok
}

// loadConfig is getConfig that also returns the error behind a failed load
// (the connection read or the secret lookup), so a start can tell the
// database not answering from a connection that is simply not a RabbitMQ
// consumer (#725). ok is false on every error.
// lint:tenant-ok — lookup is scoped by (id, tenant_id).
func (c *rabbitConsumer) loadConfig(connectionID, tenantID string) (*RabbitMQConfig, bool, error) {
	var nodesJSON json.RawMessage
	err := c.db.QueryRow(
		`SELECT nodes FROM connections WHERE id = $1 AND tenant_id = $2`,
		connectionID, tenantID,
	).Scan(&nodesJSON)
	if err != nil {
		c.logger.Debug("connection not found", "error", err, "connection_id", connectionID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, err
	}

	var nodes []node
	if err := json.Unmarshal(nodesJSON, &nodes); err != nil {
		c.logger.Warn("parse nodes", "error", err, "connection_id", connectionID)
		return nil, false, nil
	}
	for _, n := range nodes {
		var kind struct {
			Type string `json:"type"`
		}
		if n.Type != "consumer" || json.Unmarshal(n.Config, &kind) != nil || kind.Type != "rabbitmq" {
			continue
		}
		// Secrets of our own node only, and only in its credential fields
		// (#853).
		resolved, err := crypto.ResolveNodeSecrets(context.Background(), crypto.NewSQLSecretReader(c.db), tenantID, n.Config)
		if err != nil {
			c.logger.Error("resolve secrets", "error", err, "connection_id", connectionID)
			return nil, false, err
		}
		var nc nodeConfig
		if err := json.Unmarshal(resolved, &nc); err != nil {
			continue
		}
		if nc.Type == "rabbitmq" && nc.RabbitMQ != nil {
			return nc.RabbitMQ, true, nil
		}
	}
	return nil, false, nil
}

func (c *rabbitConsumer) updateConnectionStatus(connectionID, tenantID, status string) error {
	var query string
	if status == "running" {
		query = `UPDATE connections SET status = $1, started_at = NOW(), updated_at = NOW() WHERE id = $2 AND tenant_id = $3`
	} else {
		query = `UPDATE connections SET status = $1, stopped_at = NOW(), updated_at = NOW() WHERE id = $2 AND tenant_id = $3`
	}
	_, err := c.db.Exec(query, status, connectionID, tenantID)
	return err
}

// sleepCtx waits for d or ctx cancellation; returns false if ctx was cancelled.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func detectContentType(data []byte) string {
	if len(data) > 0 && (data[0] == '{' || data[0] == '[') {
		return "application/json"
	}
	return "application/octet-stream"
}
