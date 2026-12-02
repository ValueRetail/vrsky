package main

import (
	"context"
	"crypto/tls"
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
	"github.com/ValueRetail/vrsky/pkg/idempotency"
	"github.com/ValueRetail/vrsky/pkg/sdk"
	"github.com/ValueRetail/vrsky/pkg/tlsconfig"
	"github.com/nats-io/nats.go"
)

// webhookConsumer receives inbound HTTP webhooks per active connection and
// publishes their bodies into the pipeline. It is an SDK Consumer: the runner
// provides NATS/DB/health/lifecycle; this type implements Configure (wire deps
// + register HTTP handlers), Run (subscribe to command subjects, block), and
// Stop (cancel connections, kill the tunnel).
type webhookConsumer struct {
	sdk.BaseConsumer

	db      *sql.DB
	nc      *nats.Conn
	publish sdk.PublishFunc // injected by the runner; the one data-emit path
	logger  *slog.Logger

	// keys remembers each connection's Idempotency-Key values so a sender's
	// retry is acknowledged without a second publish
	// (plans/webhook-idempotency.md). Postgres in production; tests inject
	// the memory store before Configure runs.
	keys idempotency.Store

	// auxPort is the SDK auxiliary HTTP port (WORKER_HTTP_PORT) that /webhook is
	// served on; the cloudflared tunnel forwards to it.
	auxPort string

	// mTLS (#89): a dedicated TLS listener for high-security connections that
	// require an inbound client certificate. Empty mtlsPort disables it. The
	// listener demands *a* client cert at the handshake (RequireAnyClientCert);
	// handleWebhook then verifies the cert chains to the per-connection client CA.
	mtlsPort   string
	mtlsServer *http.Server

	// Edge mTLS (#454): production checks the caller's client certificate at
	// ingress-nginx (auth-tls-*) and forwards it in the ssl-client-cert header.
	// edgePort (WORKER_MTLS_EDGE_PORT) is the only listener that reads that
	// header, and it accepts only a TLS client presenting the ingress's own
	// certificate from the edge CA. Empty edgePort disables it. edgeAddr is the
	// bound address once listening (tests use port 0).
	edgePort   string
	edgeServer *http.Server
	edgeAddr   string

	// Active connections: connectionId → connection info
	activeConnections map[string]*ActiveConnection
	mu                sync.RWMutex

	// starts keeps two starts of one connection (boot restore and a start
	// command, say) from both registering it, and lets a stop that arrives
	// mid-start win (#397, #429). It works under mu.
	starts sdk.StartGuard
	// retryPolicy times the retries of a failed start (#725); the zero value
	// is the SDK default. Tests shorten it.
	retryPolicy sdk.RetryPolicy

	// tunnel tracks the on-demand cloudflared quick tunnel.
	tunnel tunnelState

	startSub *nats.Subscription
	stopSub  *nats.Subscription
}

// ActiveConnection tracks a registered webhook connection
type ActiveConnection struct {
	ConnectionID string
	TenantID     string
	Cancel       context.CancelFunc

	// Signature, when non-nil, makes the webhook reject any request whose
	// HMAC signature header does not match cfg.Secret. Populated at start
	// time from the connection's http.signature config (#67 / Phase 1B).
	Signature *signatureConfig

	// ClientCA, when non-empty, makes the webhook require a client certificate
	// that chains to this CA (PEM). Populated at start time from the
	// connection's tls.client_ca config (#89 / Phase 3F). Requests that present
	// no client cert — or one signed by a different CA — are rejected 401.
	ClientCA []byte
}

// Configure wires dependencies and registers the HTTP endpoints the UI uses
// (served on the SDK auxiliary HTTP port, WORKER_HTTP_PORT/9100). Called once
// before Run.
func (s *webhookConsumer) Configure(ctx context.Context, res *sdk.Resources) error {
	if res.DB == nil {
		return errors.New("webhook-consumer requires DATABASE_URL")
	}
	s.db = res.DB
	s.nc = res.NATS
	s.logger = res.Logger
	s.activeConnections = make(map[string]*ActiveConnection)
	s.auxPort = envOr("WORKER_HTTP_PORT", "9100")
	s.mtlsPort = os.Getenv("WORKER_MTLS_PORT")      // empty → mTLS listener disabled
	s.edgePort = os.Getenv("WORKER_MTLS_EDGE_PORT") // empty → edge listener disabled
	if s.keys == nil {
		s.keys = idempotency.NewPostgresStore(res.DB)
	}

	s.RegisterHTTPHandler("/webhook/", s.handleWebhook())
	s.RegisterInternalHTTPHandler("/sample-data/", s.handleSampleData())
	s.RegisterHTTPHandler("/tunnel/start", s.handleTunnelStart())
	s.RegisterHTTPHandler("/tunnel/stop", s.handleTunnelStop())
	s.RegisterHTTPHandler("/tunnel/status", s.handleTunnelStatus())
	s.RegisterHTTPHandler("/tunnel/register", s.handleTunnelRegister())

	res.Health.SetReady(true)
	return nil
}

// Run subscribes to the connection command subjects and blocks until the runner
// cancels ctx. Webhook delivery is driven by inbound HTTP requests.
func (s *webhookConsumer) Run(ctx context.Context, publish sdk.PublishFunc) error {
	s.publish = publish
	s.logger.Info("Starting Webhook Consumer Service")

	if err := s.startMTLSListener(); err != nil {
		return fmt.Errorf("failed to start mTLS listener: %w", err)
	}
	// A broken edge setup must not take every other webhook down with it: the
	// edge listener stays off (so mTLS connections stay unreachable, as before
	// #454) and the reason is logged as an error. The deploy sets the port
	// before a human has created the edge certificates.
	if err := s.startEdgeListener(); err != nil {
		s.logger.Error("Edge mTLS listener not started; webhook connections that require a client certificate are unreachable through the ingress",
			"port", s.edgePort, "error", err)
	}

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
	go s.expireKeys(ctx)
	// Bring back what the database says is running: start/stop are NATS commands
	// and are not persisted, so without this a restart silently stopped every
	// pipeline on this service until someone redeployed it.
	sdk.RestoreRunning(ctx, s.db, s.logger, "http", s.startConnection)

	<-ctx.Done()
	return nil
}

// expireKeys forgets idempotency keys older than the retention, hourly. Both
// replicas may run it; a delete of old rows is idempotent.
func (s *webhookConsumer) expireKeys(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		n, err := s.keys.Expire(ctx, time.Now().Add(-idempotency.Retention))
		if err != nil && ctx.Err() == nil {
			s.logger.Warn("Idempotency key expiry failed", "error", err)
		} else if n > 0 {
			s.logger.Info("Expired idempotency keys", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Stop unregisters all webhooks and kills the cloudflared tunnel. The SDK runner
// calls this after Run returns; it also shuts down the aux HTTP server it owns.
func (s *webhookConsumer) Stop(ctx context.Context) error {
	s.logger.Info("Stopping Webhook Consumer Service")

	if s.startSub != nil {
		_ = s.startSub.Unsubscribe()
	}
	if s.stopSub != nil {
		_ = s.stopSub.Unsubscribe()
	}

	s.mu.Lock()
	for connId, ac := range s.activeConnections {
		s.logger.Info("Unregistering webhook", "connection_id", connId)
		ac.Cancel()
	}
	s.activeConnections = make(map[string]*ActiveConnection)
	// A start still in flight must not register a webhook after shutdown.
	s.starts.StopAllLocked()
	s.mu.Unlock()

	s.stopTunnel()

	if s.mtlsServer != nil {
		_ = s.mtlsServer.Shutdown(ctx)
	}
	if s.edgeServer != nil {
		_ = s.edgeServer.Shutdown(ctx)
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Second):
		return nil
	}
}

// startMTLSListener brings up a dedicated TLS listener on WORKER_MTLS_PORT that
// serves /webhook and demands a client certificate at the handshake
// (RequireAnyClientCert). Per-connection client-CA enforcement happens in
// handleWebhook. No-op when WORKER_MTLS_PORT is unset. The server identity comes
// from WEBHOOK_TLS_CERT_FILE/_KEY_FILE, or a generated self-signed cert (dev).
func (s *webhookConsumer) startMTLSListener() error {
	if s.mtlsPort == "" {
		return nil
	}

	certPEM, keyPEM, err := s.loadServerCert()
	if err != nil {
		return fmt.Errorf("load mTLS server cert: %w", err)
	}
	tlsCfg, err := tlsconfig.ServerConfig(certPEM, keyPEM)
	if err != nil {
		return fmt.Errorf("build mTLS server config: %w", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/webhook/", s.handleWebhook())
	s.mtlsServer = &http.Server{Addr: ":" + s.mtlsPort, Handler: mux, TLSConfig: tlsCfg}

	ln, err := tls.Listen("tcp", s.mtlsServer.Addr, tlsCfg)
	if err != nil {
		return fmt.Errorf("listen on mTLS port %s: %w", s.mtlsPort, err)
	}
	go func() {
		s.logger.Info("mTLS webhook listener started", "port", s.mtlsPort)
		if serr := s.mtlsServer.Serve(ln); serr != nil && serr != http.ErrServerClosed {
			s.logger.Error("mTLS listener stopped", "error", serr)
		}
	}()
	return nil
}

// startEdgeListener brings up the TLS listener on WORKER_MTLS_EDGE_PORT that
// ingress-nginx proxies mTLS webhooks to (#454). The handshake demands a
// client certificate chaining to the edge CA (the ingress's proxy-ssl-secret);
// handleEdgeWebhook then reads the caller's certificate from the
// ssl-client-cert header and verifies it against the connection's own CA.
// No-op when WORKER_MTLS_EDGE_PORT is unset. Files come from
// WEBHOOK_EDGE_CERT_FILE, WEBHOOK_EDGE_KEY_FILE and WEBHOOK_EDGE_CA_FILE; there
// is no self-signed fallback, because without the edge CA anything could set
// the header.
func (s *webhookConsumer) startEdgeListener() error {
	if s.edgePort == "" {
		return nil
	}
	files := map[string]string{}
	for _, env := range []string{"WEBHOOK_EDGE_CERT_FILE", "WEBHOOK_EDGE_KEY_FILE", "WEBHOOK_EDGE_CA_FILE"} {
		path := os.Getenv(env)
		if path == "" {
			return fmt.Errorf("%s is not set", env)
		}
		b, err := os.ReadFile(path) //nolint:gosec // operator-set path to a mounted Secret
		if err != nil {
			return fmt.Errorf("read %s: %w", env, err)
		}
		files[env] = string(b)
	}
	tlsCfg, err := tlsconfig.EdgeServerConfig(
		[]byte(files["WEBHOOK_EDGE_CERT_FILE"]),
		[]byte(files["WEBHOOK_EDGE_KEY_FILE"]),
		[]byte(files["WEBHOOK_EDGE_CA_FILE"]))
	if err != nil {
		return fmt.Errorf("build edge TLS config: %w", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/webhook/", s.handleEdgeWebhook())
	srv := &http.Server{
		Handler:           mux,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	ln, err := tls.Listen("tcp", ":"+s.edgePort, tlsCfg)
	if err != nil {
		return fmt.Errorf("listen on edge port %s: %w", s.edgePort, err)
	}
	s.edgeServer = srv
	s.edgeAddr = ln.Addr().String()
	go func() {
		s.logger.Info("Edge mTLS webhook listener started", "addr", s.edgeAddr)
		if serr := srv.Serve(ln); serr != nil && serr != http.ErrServerClosed {
			s.logger.Error("Edge mTLS listener stopped", "error", serr)
		}
	}()
	return nil
}

// loadServerCert returns the mTLS listener's server cert/key as PEM. It reads
// WEBHOOK_TLS_CERT_FILE/_KEY_FILE when both are set; otherwise it generates a
// throwaway self-signed cert (dev fallback). mTLS security comes from verifying
// the inbound *client* cert, not from the client trusting this server cert.
func (s *webhookConsumer) loadServerCert() ([]byte, []byte, error) {
	certFile := os.Getenv("WEBHOOK_TLS_CERT_FILE")
	keyFile := os.Getenv("WEBHOOK_TLS_KEY_FILE")
	if certFile != "" && keyFile != "" {
		cert, err := os.ReadFile(certFile)
		if err != nil {
			return nil, nil, fmt.Errorf("read cert file: %w", err)
		}
		key, err := os.ReadFile(keyFile)
		if err != nil {
			return nil, nil, fmt.Errorf("read key file: %w", err)
		}
		return cert, key, nil
	}
	s.logger.Warn("WEBHOOK_TLS_CERT_FILE/_KEY_FILE not set; generating self-signed mTLS server cert (dev only)")
	return tlsconfig.SelfSignedServer("webhook-consumer")
}

// CommandMessage represents a start/stop command from NATS
type CommandMessage struct {
	ConnectionID string `json:"connection_id"`
	TenantID     string `json:"tenant_id"`
}

// handleStartCommand processes a start command from NATS
func (s *webhookConsumer) handleStartCommand(msg *nats.Msg) {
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
func (s *webhookConsumer) startConnection(ctx context.Context, connectionID, tenantID string) {
	s.starts.StartRetrying(ctx, sdk.RetryOptions{Mu: &s.mu, DB: s.db, Logger: s.logger, Policy: s.retryPolicy}, tenantID, connectionID,
		func(ctx context.Context) error { return s.tryStart(ctx, connectionID, tenantID) })
}

// tryStart is one start attempt. It returns nil unless the start failed; a
// failure marked sdk.TransientStart is retried, any other is not.
func (s *webhookConsumer) tryStart(ctx context.Context, connectionID, tenantID string) error {
	s.logger.Info("Received start command", "connection_id", connectionID, "tenant_id", tenantID)

	// Restore and the start-command handler call this on different goroutines.
	// The check and the claim are one critical section, so a second start for
	// the same connection stops here (#397, #429). A start refused while
	// another is in flight runs again if that one gives up without registering
	// (#424).
	claim, ok := s.starts.ReserveOrRetryContext(ctx, &s.mu, tenantID, connectionID,
		func() bool { _, ok := s.activeConnections[connectionID]; return ok },
		func() { s.startConnection(ctx, connectionID, tenantID) })
	if !ok {
		s.logger.Warn("Webhook already registered or registering", "connection_id", connectionID)
		return nil
	}
	// Frees the claim on every early return below; a no-op once registered.
	defer claim.Release()

	conn, err := s.getConnection(connectionID, tenantID)
	if err != nil {
		s.logger.Error("Failed to fetch connection", "error", err, "connection_id", connectionID)
		return sdk.TransientIfDBDown(err)
	}

	if !s.hasWebhookConsumer(conn) {
		s.logger.Debug("Not a webhook consumer, ignoring", "connection_id", connectionID)
		return nil
	}

	_, cancel := context.WithCancel(context.Background())

	// Extract optional HMAC signature config. resolveSecretsInNodes has already
	// turned <field>_secret_id refs into plaintext, so the secret is sitting in
	// node.config.http.signature.secret.
	sig := s.extractSignature(conn)

	// Extract optional per-connection mTLS client CA (#89). When set, the webhook
	// requires an inbound client cert that chains to it.
	clientCA := s.extractClientCA(conn)
	if len(clientCA) > 0 && s.mtlsServer == nil && s.edgeServer == nil {
		s.logger.Warn("Connection requires mTLS (tls.client_ca) but neither the edge listener (WORKER_MTLS_EDGE_PORT) nor the direct TLS listener (WORKER_MTLS_PORT) is running; the connection is unreachable, because plain-port requests are rejected as missing a client cert.",
			"connection_id", connectionID)
	}

	ac := &ActiveConnection{
		ConnectionID: connectionID,
		TenantID:     tenantID,
		Cancel:       cancel,
		Signature:    sig,
		ClientCA:     clientCA,
	}
	// A stop that arrived during the work above has taken the claim back and wins.
	if !claim.Activate(func() { s.activeConnections[connectionID] = ac }) {
		cancel()
		s.logger.Info("Start abandoned: a stop arrived while it was in progress", "connection_id", connectionID)
		return nil
	}
	// Through the guard's status order: a stop that unregistered the webhook
	// since Activate and wrote "stopped" first makes this a no-op (#423).
	claim.RunningStatus().Write(func() {
		if err := s.updateConnectionStatus(connectionID, tenantID, "running"); err != nil {
			s.logger.Error("Failed to update connection status", "error", err)
		}
	})

	s.logger.Info("Webhook registered",
		"connection_id", connectionID,
		"path", fmt.Sprintf("/webhook/%s", connectionID))
	return nil
}

// handleStopCommand processes a stop command from NATS
func (s *webhookConsumer) handleStopCommand(msg *nats.Msg) {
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
	ac, exists := s.activeConnections[cmd.ConnectionID]
	if exists {
		ac.Cancel()
		delete(s.activeConnections, cmd.ConnectionID)
	}
	// Taken with the stop, and only when there is something to write, so this
	// "stopped" and a start's "running" land in the order of the changes that
	// caused them (#423).
	var stopped sdk.StatusWrite
	if exists {
		stopped = s.starts.StopStatusLocked(cmd.TenantID, cmd.ConnectionID)
	}
	s.mu.Unlock()

	if starting {
		s.logger.Info("Stop arrived while the webhook was being registered; the start is abandoned", "connection_id", cmd.ConnectionID)
	}
	if !exists {
		if !starting {
			s.logger.Warn("Webhook not registered", "connection_id", cmd.ConnectionID)
		}
		return
	}

	stopped.Write(func() {
		if err := s.updateConnectionStatus(cmd.ConnectionID, cmd.TenantID, "stopped"); err != nil {
			s.logger.Error("Failed to update connection status", "error", err)
		}
	})

	s.logger.Info("Webhook unregistered", "connection_id", cmd.ConnectionID)
}

// getActiveConnection returns the active connection info for a given connection ID
func (s *webhookConsumer) getActiveConnection(connectionID string) *ActiveConnection {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.activeConnections[connectionID]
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
// its node configs to plaintext (e.g. the HMAC signing secret).
func (s *webhookConsumer) getConnection(connectionID, tenantID string) (*Connection, error) {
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

	resolved, rerr := s.resolveSecretsInNodes(conn.Nodes, tenantID)
	if rerr != nil {
		return nil, fmt.Errorf("resolve secrets: %w", rerr)
	}
	conn.Nodes = resolved
	return &conn, nil
}

// resolveSecretsInNodes parses nodes[], runs the resolver on the config of
// each webhook (http consumer) node, re-marshals. Returns the original bytes
// on parse failure.
func (s *webhookConsumer) resolveSecretsInNodes(nodesJSON json.RawMessage, tenantID string) (json.RawMessage, error) {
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
			json.Unmarshal(n["config"], &kind) != nil || kind.Type != "http" {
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

// Node represents a pipeline node
type Node struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config"`
}

// extractSignature returns the HMAC verification config for a webhook
// connection, or nil if the connection has no signature block configured.
// Reads from nodes[].config.http.signature; the shared secret has already been
// resolved to plaintext by resolveSecretsInNodes (see #66).
func (s *webhookConsumer) extractSignature(conn *Connection) *signatureConfig {
	var nodes []Node
	if err := json.Unmarshal(conn.Nodes, &nodes); err != nil {
		return nil
	}
	for _, node := range nodes {
		if node.Type != "consumer" {
			continue
		}
		var cfg struct {
			Type string `json:"type"`
			HTTP struct {
				Signature *struct {
					Header    string `json:"header"`
					Algorithm string `json:"algorithm"`
					Encoding  string `json:"encoding"`
					Prefix    string `json:"prefix"`
					Secret    string `json:"secret"` // resolved by crypto.ResolveNodeSecrets
				} `json:"signature"`
			} `json:"http"`
		}
		if err := json.Unmarshal(node.Config, &cfg); err != nil {
			continue
		}
		if cfg.Type != "http" || cfg.HTTP.Signature == nil {
			continue
		}
		sig := cfg.HTTP.Signature
		if sig.Header == "" || sig.Secret == "" {
			s.logger.Warn("Webhook signature block present but incomplete; skipping verification",
				"connection_id", conn.ID,
				"has_header", sig.Header != "",
				"has_secret", sig.Secret != "")
			return nil
		}
		return &signatureConfig{
			Header:    sig.Header,
			Algorithm: sig.Algorithm,
			Encoding:  sig.Encoding,
			Prefix:    sig.Prefix,
			Secret:    sig.Secret,
		}
	}
	return nil
}

// extractClientCA returns the per-connection mTLS client CA (PEM) for a webhook
// connection, or nil if the connection has no tls.client_ca configured. The CA
// has already been resolved to plaintext by resolveSecretsInNodes (#66). When
// set, handleWebhook requires inbound requests to present a client cert that
// chains to this CA.
func (s *webhookConsumer) extractClientCA(conn *Connection) []byte {
	var nodes []Node
	if err := json.Unmarshal(conn.Nodes, &nodes); err != nil {
		return nil
	}
	for _, node := range nodes {
		if node.Type != "consumer" {
			continue
		}
		var cfg struct {
			Type string `json:"type"`
			TLS  struct {
				ClientCA string `json:"client_ca"` // resolved by crypto.ResolveNodeSecrets
			} `json:"tls"`
		}
		if err := json.Unmarshal(node.Config, &cfg); err != nil {
			continue
		}
		if cfg.Type != "http" || cfg.TLS.ClientCA == "" {
			continue
		}
		return []byte(cfg.TLS.ClientCA)
	}
	return nil
}

// hasWebhookConsumer checks if the connection has an HTTP webhook consumer node
func (s *webhookConsumer) hasWebhookConsumer(conn *Connection) bool {
	var nodes []Node
	if err := json.Unmarshal(conn.Nodes, &nodes); err != nil {
		s.logger.Warn("Failed to parse nodes", "error", err)
		return false
	}

	for _, node := range nodes {
		if node.Type != "consumer" {
			continue
		}
		var config map[string]json.RawMessage
		if err := json.Unmarshal(node.Config, &config); err != nil {
			continue
		}
		if typeRaw, ok := config["type"]; ok {
			var configType string
			if json.Unmarshal(typeRaw, &configType) == nil && configType == "http" {
				return true
			}
		}
	}
	return false
}

// updateConnectionStatus updates the connection status in the database
func (s *webhookConsumer) updateConnectionStatus(connectionID, tenantID, status string) error {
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

// envOr returns the environment variable value or a default.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
