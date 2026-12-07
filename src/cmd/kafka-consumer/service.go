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

// refetchBackoff is the pause after a transient fetch/publish error before the
// loop tries again, so a broker hiccup doesn't spin hot.
const refetchBackoff = 2 * time.Second

// kafkaConsumer subscribes to a Kafka topic per active connection and publishes
// each message into the pipeline, committing the group offset only after a
// successful publish. SDK Consumer: Configure wires deps, Run subscribes to
// command subjects and blocks, Stop cancels the per-connection loops.
type kafkaConsumer struct {
	sdk.BaseConsumer

	db      *sql.DB
	nc      *nats.Conn
	publish sdk.PublishFunc
	logger  *slog.Logger

	// newReader opens a consumer-group reader. Defaulted to realReader in
	// Configure; tests inject a fake so the loop runs without a broker.
	newReader readerFactory
	// ping checks broker reachability for the connection-test endpoint.
	// Defaulted to realKafkaPing in Configure; tests inject a stub.
	ping func(ctx context.Context, cfg *KafkaConfig) (int, error)
	// sample peeks the earliest available message on the topic for the
	// schema-preview endpoint (#144). Defaulted to realKafkaSample; tests stub.
	sample func(ctx context.Context, cfg *KafkaConfig) ([]byte, error)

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

// KafkaConfig is the per-node configuration (config.kafka). Password and
// ClientKey are resolved from *_secret_id references before use.
type KafkaConfig struct {
	Brokers       []string `json:"brokers"`
	Topic         string   `json:"topic"`
	ConsumerGroup string   `json:"consumer_group"`
	AuthType      string   `json:"auth_type"` // none|sasl-plain|sasl-scram-256|sasl-scram-512|mtls
	Username      string   `json:"username"`
	Password      string   `json:"password"`    // resolved from password_secret_id
	CACert        string   `json:"ca_cert"`     // PEM (public)
	ClientCert    string   `json:"client_cert"` // PEM (public)
	ClientKey     string   `json:"client_key"`  // resolved from client_key_secret_id
}

type nodeConfig struct {
	Type  string       `json:"type"`
	Kafka *KafkaConfig `json:"kafka"`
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
func (k *kafkaConsumer) Configure(ctx context.Context, res *sdk.Resources) error {
	if res.DB == nil {
		return errors.New("kafka-consumer requires DATABASE_URL (per-connection config lives in the connections table)")
	}
	k.db = res.DB
	k.nc = res.NATS
	k.logger = res.Logger
	k.active = make(map[string]context.CancelFunc)
	if k.newReader == nil {
		k.newReader = realReader
	}
	if k.ping == nil {
		k.ping = realKafkaPing
	}
	if k.sample == nil {
		k.sample = realKafkaSample
	}
	k.RegisterInternalHTTPHandler("/test-connection/", k.handleTestConnection())
	k.RegisterInternalHTTPHandler("/sample-data/", k.handleSampleData())
	res.Health.SetReady(true)
	return nil
}

// Run subscribes to the connection command subjects and blocks until ctx is
// cancelled. Per-connection consume loops are driven from the handlers.
func (k *kafkaConsumer) Run(ctx context.Context, publish sdk.PublishFunc) error {
	k.publish = publish

	startSub, err := k.nc.Subscribe("vrsky.commands.*.connection.start", k.handleStartCommand)
	if err != nil {
		return fmt.Errorf("subscribe start commands: %w", err)
	}
	k.startSub = startSub

	stopSub, err := k.nc.Subscribe("vrsky.commands.*.connection.stop", k.handleStopCommand)
	if err != nil {
		return fmt.Errorf("subscribe stop commands: %w", err)
	}
	k.stopSub = stopSub

	k.logger.Info("Subscribed to NATS command topics")
	// Bring back what the database says is running: start/stop are NATS commands
	// and are not persisted, so without this a restart silently stopped every
	// pipeline on this service until someone redeployed it.
	sdk.RestoreRunning(ctx, k.db, k.logger, "kafka", k.startConnection)

	<-ctx.Done()
	return nil
}

// Stop cancels all consume loops. The SDK runner calls this after Run returns.
func (k *kafkaConsumer) Stop(ctx context.Context) error {
	if k.startSub != nil {
		_ = k.startSub.Unsubscribe()
	}
	if k.stopSub != nil {
		_ = k.stopSub.Unsubscribe()
	}
	k.mu.Lock()
	for id, cancel := range k.active {
		k.logger.Info("Stopping Kafka consumer", "connection_id", id)
		cancel()
	}
	k.active = make(map[string]context.CancelFunc)
	// A start still in flight must not leave a poller nobody will cancel.
	k.starts.StopAllLocked()
	k.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
	}
	return nil
}

func (k *kafkaConsumer) handleStartCommand(msg *nats.Msg) {
	var cmd commandMessage
	if err := json.Unmarshal(msg.Data, &cmd); err != nil {
		k.logger.Error("parse start command", "error", err)
		return
	}
	k.startConnection(context.Background(), cmd.ConnectionID, cmd.TenantID)
}

// startConnection is the start command's work, also what RestoreRunning calls on
// boot for every pipeline the database says is running (plans/stable-connections.md).
// A start that fails for a reason that passes (the management database not
// answering) is retried in the background (#725).
func (k *kafkaConsumer) startConnection(ctx context.Context, connectionID, tenantID string) {
	k.starts.StartRetrying(ctx, sdk.RetryOptions{Mu: &k.mu, DB: k.db, Logger: k.logger, Policy: k.retryPolicy}, tenantID, connectionID,
		func(ctx context.Context) error { return k.tryStart(ctx, connectionID, tenantID) })
}

// tryStart is one start attempt. It returns nil unless the start failed; a
// failure marked sdk.TransientStart is retried, any other is not.
func (k *kafkaConsumer) tryStart(ctx context.Context, connectionID, tenantID string) error {
	logger := k.logger.With("connection_id", connectionID, "tenant_id", tenantID)

	// Restore and the start-command handler call this on different goroutines.
	// The check and the claim are one critical section, so a second start for
	// the same connection stops here instead of starting a second poller (#397).
	// A start refused while another is in flight is not lost: it runs again if
	// that one gives up without activating (#424). The refused call returns
	// right away, so the retry gets its caller's ctx, before any reassignment.
	claim, ok := k.starts.ReserveOrRetryContext(ctx, &k.mu, tenantID, connectionID, func() bool { _, ok := k.active[connectionID]; return ok },
		func() { k.startConnection(ctx, connectionID, tenantID) })
	if !ok {
		logger.Warn("Kafka consumer already running or starting")
		return nil
	}
	// Frees the claim on every early return below; a no-op once active.
	defer claim.Release()

	cfg, ok, err := k.loadKafkaConfig(connectionID, tenantID)
	if err != nil {
		return sdk.TransientIfDBDown(err)
	}
	if !ok {
		logger.Debug("Not a Kafka consumer for this connection, ignoring")
		return nil
	}
	if len(cfg.Brokers) == 0 || cfg.Topic == "" || cfg.ConsumerGroup == "" {
		claim.Refuse(k.db, logger, "kafka config incomplete (need brokers, topic, consumer_group)", nil)
		return errors.New("kafka config incomplete (need brokers, topic, consumer_group)")
	}

	ctx, cancel := context.WithCancel(context.Background())
	// A stop that arrived during the work above has taken the claim back and wins.
	if !claim.Activate(func() { k.active[connectionID] = cancel }) {
		cancel()
		logger.Info("Start abandoned: a stop arrived while it was in progress")
		return nil
	}
	// Through the guard's status order: a stop that cancelled the connection
	// since Activate and wrote "stopped" first makes this a no-op (#423).
	claim.RunningStatus().Write(func() { _ = k.updateConnectionStatus(connectionID, tenantID, "running") })

	logger.Info("Starting Kafka consumer", "brokers", cfg.Brokers, "topic", cfg.Topic, "group", cfg.ConsumerGroup, "auth", cfg.AuthType)
	go k.consumeLoop(ctx, connectionID, tenantID, cfg, logger)
	return nil
}

func (k *kafkaConsumer) handleStopCommand(msg *nats.Msg) {
	var cmd commandMessage
	if err := json.Unmarshal(msg.Data, &cmd); err != nil {
		k.logger.Error("parse stop command", "error", err)
		return
	}
	k.mu.Lock()
	// The stop must name the tenant the connection is starting or active for,
	// in its payload and on its subject; one naming another tenant changes
	// nothing (#498). A start still in progress gives up instead of finishing
	// after the stop (#397).
	starting, err := k.starts.StopForTenantLocked(msg.Subject, cmd.TenantID, cmd.ConnectionID)
	if err != nil {
		k.mu.Unlock()
		k.logger.Warn("Ignoring stop command for another tenant", "connection_id", cmd.ConnectionID, "error", err)
		return
	}
	cancel, exists := k.active[cmd.ConnectionID]
	if exists {
		cancel()
		delete(k.active, cmd.ConnectionID)
	}
	// Taken with the stop, and only when there is something to write: of this
	// "stopped" write and a start's "running" write, only the one for the later
	// of the stop and the start's Activate is left standing, whichever reaches
	// the database first (#423).
	var stopped sdk.StatusWrite
	if exists {
		stopped = k.starts.StopStatusLocked(cmd.TenantID, cmd.ConnectionID)
	}
	k.mu.Unlock()
	if starting {
		k.logger.Info("Stop arrived while the connection was starting; the start is abandoned", "connection_id", cmd.ConnectionID)
	}
	if exists {
		stopped.Write(func() { _ = k.updateConnectionStatus(cmd.ConnectionID, cmd.TenantID, "stopped") })
		k.logger.Info("Kafka consumer stopped", "connection_id", cmd.ConnectionID)
	}
}

// consumeLoop fetches messages and publishes each into the pipeline, committing
// the offset only after a successful publish (acceptance criterion #1).
func (k *kafkaConsumer) consumeLoop(ctx context.Context, connID, tenantID string, cfg *KafkaConfig, logger *slog.Logger) {
	reader, err := k.newReader(cfg)
	if err != nil {
		logger.Error("Kafka reader init failed", "error", err)
		return
	}
	defer reader.Close()

	for {
		if ctx.Err() != nil {
			return
		}
		msg, err := reader.Fetch(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return // shutdown
			}
			logger.Error("Kafka fetch failed", "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(refetchBackoff):
			}
			continue
		}

		if err := k.publishMessage(ctx, connID, tenantID, msg); err != nil {
			// Do NOT commit — the message will be re-fetched and retried.
			logger.Error("publish failed; offset not committed", "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(refetchBackoff):
			}
			continue
		}

		if err := msg.commit(ctx); err != nil && ctx.Err() == nil {
			// Publish succeeded but commit failed — the message may be
			// re-delivered (at-least-once); downstream dedup handles it.
			logger.Warn("offset commit failed after publish", "error", err)
		}
	}
}

func (k *kafkaConsumer) publishMessage(ctx context.Context, connID, tenantID string, msg *fetchedMessage) error {
	env := envelope.New()
	env.TenantID = tenantID
	env.IntegrationID = connID
	env.ContentType = detectContentType(msg.Value)
	env.Source = "kafka-consumer"
	env.Payload = msg.Value
	env.PayloadSize = int64(len(msg.Value))
	env.StepHistory = []string{"kafka-consumer"}
	env.Metadata = map[string]interface{}{}
	if len(msg.Key) > 0 {
		env.Metadata["kafka_key"] = string(msg.Key)
	}
	return k.publish(ctx, env)
}

// --- DB helpers ---

// getKafkaConfig loads the connection, resolves *_secret_id references, and
// extracts the Kafka consumer node config.
func (k *kafkaConsumer) getKafkaConfig(connectionID, tenantID string) (*KafkaConfig, bool) {
	cfg, ok, _ := k.loadKafkaConfig(connectionID, tenantID)
	return cfg, ok
}

// loadKafkaConfig is getKafkaConfig that also returns the error behind a
// failed load (the connection read or the secret lookup), so a start can tell
// the database not answering from a connection that is simply not a Kafka
// consumer (#725). ok is false on every error.
// lint:tenant-ok — lookup is scoped by (id, tenant_id).
func (k *kafkaConsumer) loadKafkaConfig(connectionID, tenantID string) (*KafkaConfig, bool, error) {
	var nodesJSON json.RawMessage
	err := k.db.QueryRow(
		`SELECT nodes FROM connections WHERE id = $1 AND tenant_id = $2`,
		connectionID, tenantID,
	).Scan(&nodesJSON)
	if err != nil {
		k.logger.Debug("connection not found", "error", err, "connection_id", connectionID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, err
	}

	var nodes []node
	if err := json.Unmarshal(nodesJSON, &nodes); err != nil {
		k.logger.Warn("parse nodes", "error", err, "connection_id", connectionID)
		return nil, false, nil
	}
	for _, n := range nodes {
		var kind struct {
			Type string `json:"type"`
		}
		if n.Type != "consumer" || json.Unmarshal(n.Config, &kind) != nil || kind.Type != "kafka" {
			continue
		}
		// Secrets of our own node only, and only in its credential fields
		// (#853).
		resolved, err := crypto.ResolveNodeSecrets(context.Background(), crypto.NewSQLSecretReader(k.db), tenantID, n.Config)
		if err != nil {
			k.logger.Error("resolve secrets", "error", err, "connection_id", connectionID)
			return nil, false, err
		}
		var nc nodeConfig
		if err := json.Unmarshal(resolved, &nc); err != nil {
			continue
		}
		if nc.Type == "kafka" && nc.Kafka != nil {
			return nc.Kafka, true, nil
		}
	}
	return nil, false, nil
}

func (k *kafkaConsumer) updateConnectionStatus(connectionID, tenantID, status string) error {
	var query string
	if status == "running" {
		query = `UPDATE connections SET status = $1, started_at = NOW(), updated_at = NOW() WHERE id = $2 AND tenant_id = $3`
	} else {
		query = `UPDATE connections SET status = $1, stopped_at = NOW(), updated_at = NOW() WHERE id = $2 AND tenant_id = $3`
	}
	_, err := k.db.Exec(query, status, connectionID, tenantID)
	return err
}

// detectContentType is a light sniff for the envelope content type.
func detectContentType(data []byte) string {
	if len(data) > 0 && (data[0] == '{' || data[0] == '[') {
		return "application/json"
	}
	return "application/octet-stream"
}
