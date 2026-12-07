package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/oauthtoken"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
	"github.com/ValueRetail/vrsky/pkg/sdk"
	"github.com/nats-io/nats.go"
)

// apiConsumer polls external HTTP APIs per active connection and publishes the
// responses into the pipeline. It is an SDK Consumer: the runner provides
// NATS/DB/health/lifecycle; this type implements Configure (wire deps + build
// the OAuth token client + register HTTP handlers), Run (subscribe to command
// subjects, block), and Stop (cancel pollers).
type apiConsumer struct {
	sdk.BaseConsumer

	db      *sql.DB
	nc      *nats.Conn
	publish sdk.PublishFunc // injected by the runner; the one data-emit path
	logger  *slog.Logger

	pollTimeout         time.Duration
	defaultPollInterval time.Duration

	// OAuth token resolver (#75). Non-nil + Configured() when MGMT_API_URL +
	// OAUTH_TOKEN_SERVICE_SECRET are set; resolves access tokens for endpoints
	// with auth_type=oauth. Exported-for-tests via a field so a fake client can
	// be injected.
	oauthTokens *oauthtoken.Client

	// httpClient is what every outbound request goes through: built in
	// Configure with safeurl, which refuses private, loopback and link-local
	// addresses at dial time (#639). allowPrivate is the operator's dev switch
	// (ALLOW_PRIVATE_UPSTREAMS), never set by a node.
	httpClient   *http.Client
	allowPrivate bool

	// Active pipelines: connectionId → this start's entry
	activePipelines map[string]*activeConn
	mu              sync.RWMutex
	// starts holds the claim of each start in progress (#397); guarded by mu.
	starts sdk.StartGuard
	// retryPolicy times the retries of a failed start (#725); the zero value
	// is the SDK default. Tests shorten it.
	retryPolicy sdk.RetryPolicy

	startSub *nats.Subscription
	stopSub  *nats.Subscription
}

// Configure wires dependencies, builds the OAuth token client (if configured),
// and registers the /sample-data endpoint on the SDK auxiliary HTTP port
// (WORKER_HTTP_PORT, 9800). Called once before Run.
func (s *apiConsumer) Configure(ctx context.Context, res *sdk.Resources) error {
	if res.DB == nil {
		return errors.New("api-consumer requires DATABASE_URL")
	}
	s.db = res.DB
	s.nc = res.NATS
	s.logger = res.Logger
	s.activePipelines = make(map[string]*activeConn)

	s.pollTimeout = envDuration("API_CONSUMER_POLL_TIMEOUT", 30*time.Second)
	s.defaultPollInterval = envDuration("API_CONSUMER_DEFAULT_POLL_INTERVAL", 60*time.Second)

	s.allowPrivate = safeurl.AllowPrivateFromEnv()
	if s.allowPrivate {
		s.logger.Warn("ALLOW_PRIVATE_UPSTREAMS is on: private and loopback addresses are reachable. Never set this in production.")
	}
	if s.httpClient == nil {
		s.httpClient = s.newHTTPClient()
	}

	// OAuth token resolution (#75): wire the client when both env vars are set.
	if s.oauthTokens == nil {
		mgmtURL := os.Getenv("MGMT_API_URL")
		serviceToken := os.Getenv("OAUTH_TOKEN_SERVICE_SECRET")
		if mgmtURL != "" && serviceToken != "" {
			s.oauthTokens = oauthtoken.New(mgmtURL, serviceToken)
			s.logger.Info("OAuth token resolution enabled", "mgmt_api", mgmtURL)
		}
	}

	s.RegisterInternalHTTPHandler("/sample-data/", s.handleSampleData())

	res.Health.SetReady(true)
	return nil
}

// newHTTPClient builds the guarded client. A tenant may point the consumer at
// a public API over http or https, so the scheme is not restricted; the dial
// refuses blocked addresses either way. Redirects stay on the same host.
func (s *apiConsumer) newHTTPClient() *http.Client {
	return safeurl.NewClientWith(s.pollTimeout, safeurl.Options{
		AllowPrivate:      s.allowPrivate,
		SameHostRedirects: true,
	})
}

// client returns the guarded client. Configure sets it; a consumer that was
// not configured still gets the guarded one, never a plain http.Client.
func (s *apiConsumer) client() *http.Client {
	if s.httpClient != nil {
		return s.httpClient
	}
	return s.newHTTPClient()
}

// checkURLs refuses a config whose base_url or endpoint URLs the consumer
// must not call: not an absolute http(s) URL, or a literal private address.
// A hostname that resolves to one is caught at dial time, not here.
func (c *APIConsumerConfig) checkURLs(allowPrivate bool) error {
	for _, ep := range c.Endpoints {
		u := safeurl.EndpointURL(c.BaseURL, ep.Path, ep.Params)
		if err := safeurl.CheckRequestURL(u, allowPrivate); err != nil {
			return err
		}
	}
	return nil
}

// Run subscribes to the connection command subjects and blocks until the runner
// cancels ctx. Per-connection polling is driven from the command handlers.
func (s *apiConsumer) Run(ctx context.Context, publish sdk.PublishFunc) error {
	s.publish = publish
	s.logger.Info("Starting API Consumer Service")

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
	sdk.RestoreRunning(ctx, s.db, s.logger, "api", s.startConnection)

	<-ctx.Done()
	return nil
}

// Stop cancels all active pollers. The SDK runner calls this after Run returns;
// it also shuts down the aux HTTP server it owns.
func (s *apiConsumer) Stop(ctx context.Context) error {
	s.logger.Info("Stopping API Consumer Service")

	if s.startSub != nil {
		_ = s.startSub.Unsubscribe()
	}
	if s.stopSub != nil {
		_ = s.stopSub.Unsubscribe()
	}

	s.mu.Lock()
	for connId, ac := range s.activePipelines {
		s.logger.Info("Stopping pipeline", "connection_id", connId)
		ac.cancel()
	}
	s.activePipelines = make(map[string]*activeConn)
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

// CommandMessage represents a start/stop command from NATS
type CommandMessage struct {
	ConnectionID string `json:"connection_id"`
	TenantID     string `json:"tenant_id"`
}

// handleStartCommand processes a start command from NATS
func (s *apiConsumer) handleStartCommand(msg *nats.Msg) {
	var cmd CommandMessage
	if err := json.Unmarshal(msg.Data, &cmd); err != nil {
		s.logger.Error("Failed to parse start command", "error", err, "data", string(msg.Data))
		return
	}
	s.startConnection(context.Background(), cmd.ConnectionID, cmd.TenantID)
}

// startConnection is the start command's work, also what RestoreRunning calls on
// boot for every pipeline the database says is running (plans/stable-connections.md).
// A start that fails for a reason that passes (the management database not
// answering) is retried in the background (#725).
func (s *apiConsumer) startConnection(ctx context.Context, connectionID, tenantID string) {
	s.starts.StartRetrying(ctx, sdk.RetryOptions{Mu: &s.mu, DB: s.db, Logger: s.logger, Policy: s.retryPolicy}, tenantID, connectionID,
		func(ctx context.Context) error { return s.tryStart(ctx, connectionID, tenantID) })
}

// tryStart is one start attempt. It returns nil unless the start failed; a
// failure marked sdk.TransientStart is retried, any other is not.
func (s *apiConsumer) tryStart(ctx context.Context, connectionID, tenantID string) error {
	s.logger.Info("Received start command", "connection_id", connectionID, "tenant_id", tenantID)

	// Restore and the start-command handler call this on different goroutines.
	// The check and the claim are one critical section, so a second start for
	// the same connection stops here instead of starting a second poller (#397).
	// A start refused while another is in flight is not lost: it runs again if
	// that one gives up without activating (#424). The refused call returns
	// right away, so the retry gets its caller's ctx, before any reassignment.
	claim, ok := s.starts.ReserveOrRetryContext(ctx, &s.mu, tenantID, connectionID, func() bool { _, ok := s.activePipelines[connectionID]; return ok },
		func() { s.startConnection(ctx, connectionID, tenantID) })
	if !ok {
		s.logger.Warn("Pipeline already running or starting", "connection_id", connectionID)
		return nil
	}
	// Frees the claim on every early return below; a no-op once active.
	defer claim.Release()

	conn, err := s.getConnection(connectionID, tenantID)
	if err != nil {
		s.logger.Error("Failed to fetch connection", "error", err, "connection_id", connectionID)
		return sdk.TransientIfDBDown(err)
	}

	// Fleet worker: every consumer receives every start command. A connection
	// without an API consumer node simply isn't ours — ignore it quietly
	// (matches db-consumer/file-consumer), don't log an error.
	apiConfig, ok := s.extractAPIConsumerConfig(conn)
	if !ok {
		s.logger.Debug("Not an API consumer, ignoring", "connection_id", connectionID)
		return nil
	}

	// The readable early error. The dial check is what enforces it for a
	// hostname. Refused here, nothing polls and no credential is sent (#639).
	if err := apiConfig.checkURLs(s.allowPrivate); err != nil {
		claim.Refuse(s.db, s.logger.With("connection_id", connectionID), "API consumer URL refused; not starting", err)
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	ac := &activeConn{cancel: cancel}

	// A stop that arrived during the work above has taken the claim back and wins.
	if !claim.Activate(func() { s.activePipelines[connectionID] = ac }) {
		cancel()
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

	go s.pollConnection(ctx, ac, connectionID, tenantID, apiConfig)
	return nil
}

// activeConn is one start's entry in activePipelines. The poller gets the same
// pointer, so when it ends on its own it can tell whether the entry is still
// its own (#408).
type activeConn struct {
	cancel context.CancelFunc
}

// dropActive removes connectionID from activePipelines if the entry is still
// own. After a stop and a new start it belongs to the newer poller, and an old
// poller finishing must leave it alone, or the next start runs a second poller
// beside the new one (#408).
//
// It reports whether the entry was own. Only then may the poller write its
// final status; otherwise the newer start has written "running" and owns the
// status too (#456). The write goes through the returned StatusWrite, taken
// in the same critical section, so it cannot land over the "running" of a
// start that activates after the drop (#423).
func (s *apiConsumer) dropActive(connectionID, tenantID string, own *activeConn) (sdk.StatusWrite, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activePipelines[connectionID] != own {
		return sdk.StatusWrite{}, false
	}
	delete(s.activePipelines, connectionID)
	return s.starts.StopStatusLocked(tenantID, connectionID), true
}

// handleStopCommand processes a stop command from NATS
func (s *apiConsumer) handleStopCommand(msg *nats.Msg) {
	var cmd CommandMessage
	if err := json.Unmarshal(msg.Data, &cmd); err != nil {
		s.logger.Error("Failed to parse stop command", "error", err, "data", string(msg.Data))
		return
	}

	s.logger.Info("Received stop command", "connection_id", cmd.ConnectionID, "tenant_id", cmd.TenantID)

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
	ac, exists := s.activePipelines[cmd.ConnectionID]
	if exists {
		ac.cancel()
		delete(s.activePipelines, cmd.ConnectionID)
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

	if !exists {
		if starting {
			s.logger.Info("Stop arrived while the connection was starting; the start is abandoned", "connection_id", cmd.ConnectionID)
			return
		}
		s.logger.Warn("Pipeline not running", "connection_id", cmd.ConnectionID)
		return
	}

	stopped.Write(func() {
		if err := s.updateConnectionStatus(cmd.ConnectionID, cmd.TenantID, "stopped"); err != nil {
			s.logger.Error("Failed to update connection status", "error", err)
		}
	})

	s.logger.Info("Pipeline stopped", "connection_id", cmd.ConnectionID)
}

// Connection represents a pipeline connection from the database
type Connection struct {
	ID       string
	TenantID string
	Name     string
	Nodes    json.RawMessage
	Edges    json.RawMessage
}

// getConnection fetches a connection and resolves any *_secret_id references in
// its node configs to plaintext (e.g. an endpoint's auth_value_secret_id), so
// the typed config below sees a populated AuthValue.
func (s *apiConsumer) getConnection(connectionID, tenantID string) (*Connection, error) {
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

	resolved, err := s.resolveSecretsInNodes(conn.Nodes, tenantID)
	if err != nil {
		return nil, fmt.Errorf("resolve secrets: %w", err)
	}
	conn.Nodes = resolved
	return &conn, nil
}

// resolveSecretsInNodes walks the nodes[] array, runs the secrets resolver on
// this connector's own node (which recurses into the endpoints array and
// replaces auth_value_secret_id → auth_value), and re-marshals. Errors are fatal — we'd
// rather fail loud than poll with a missing credential.
func (s *apiConsumer) resolveSecretsInNodes(nodesJSON json.RawMessage, tenantID string) (json.RawMessage, error) {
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
			json.Unmarshal(n["config"], &kind) != nil || kind.Type != "api" {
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

// APIConsumerConfig represents the API Consumer node configuration
type APIConsumerConfig struct {
	BaseURL             string        `json:"base_url"`
	Endpoints           []APIEndpoint `json:"endpoints"`
	PollIntervalSeconds int           `json:"poll_interval_seconds"`
	OneTimeOnly         bool          `json:"one_time_only"` // If true, retrieve data once and stop (no polling)
}

// APIEndpoint represents a single API endpoint configuration
type APIEndpoint struct {
	Path         string `json:"path"`
	Params       string `json:"params"`         // Query parameters (e.g., "lat=59.9&lon=10.7")
	AuthType     string `json:"auth_type"`      // "none", "bearer", "api_key", "oauth"
	AuthValue    string `json:"auth_value"`     // Token or API key; resolved from auth_value_secret_id at deploy
	OAuthGrantID string `json:"oauth_grant_id"` // grant whose access token to inject (auth_type=oauth)
}

// Node represents a pipeline node
type Node struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Config  json.RawMessage `json:"config"`
	Enabled bool            `json:"enabled"`
}

// NodeConfig wraps the type-specific configuration: {"type":"api","api":{...}}
type NodeConfig struct {
	Type string             `json:"type"`
	API  *APIConsumerConfig `json:"api"`
}

// extractAPIConsumerConfig extracts API Consumer config from connection nodes.
// Secrets (auth_value) are already resolved to plaintext by getConnection.
// Returns ok=false when the connection has no API consumer node — that is not
// an error for a fleet worker, just a connection that belongs to a different
// consumer.
func (s *apiConsumer) extractAPIConsumerConfig(conn *Connection) (*APIConsumerConfig, bool) {
	var nodes []Node
	if err := json.Unmarshal(conn.Nodes, &nodes); err != nil {
		s.logger.Warn("Failed to parse nodes", "connection_id", conn.ID, "error", err)
		return nil, false
	}

	for _, node := range nodes {
		if node.Type != "consumer" {
			continue
		}

		var nodeConfig NodeConfig
		if err := json.Unmarshal(node.Config, &nodeConfig); err != nil {
			s.logger.Warn("Failed to parse node config", "node_id", node.ID, "error", err)
			continue
		}

		// Only pick up nodes explicitly typed as "api" — stale `api` blobs from
		// other consumer types (e.g. http/webhook) must be ignored.
		if nodeConfig.Type != "api" || nodeConfig.API == nil {
			continue
		}

		apiConfig := nodeConfig.API

		// Default to a single "/" endpoint if none configured
		if len(apiConfig.Endpoints) == 0 {
			apiConfig.Endpoints = []APIEndpoint{{Path: "/", AuthType: "none"}}
		}

		// Set default poll interval if not specified
		if apiConfig.PollIntervalSeconds <= 0 {
			apiConfig.PollIntervalSeconds = int(s.defaultPollInterval.Seconds())
		}

		return apiConfig, true
	}

	return nil, false
}

// updateConnectionStatus updates the connection status in the database
func (s *apiConsumer) updateConnectionStatus(connectionID, tenantID, status string) error {
	var query string
	if status == "running" {
		query = `UPDATE connections SET status = $1, started_at = NOW(), updated_at = NOW() WHERE id = $2 AND tenant_id = $3`
	} else {
		query = `UPDATE connections SET status = $1, stopped_at = NOW(), updated_at = NOW() WHERE id = $2 AND tenant_id = $3`
	}
	_, err := s.db.Exec(query, status, connectionID, tenantID)
	if err != nil {
		return fmt.Errorf("failed to update connection status: %w", err)
	}
	s.logger.Info("Updated connection status", "connection_id", connectionID, "status", status)
	return nil
}

// envDuration reads a time.Duration from env, falling back to def.
func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}
