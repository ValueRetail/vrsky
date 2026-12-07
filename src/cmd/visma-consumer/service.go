package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	_ "github.com/lib/pq"
	"github.com/nats-io/nats.go"

	"github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/oauthcc"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
	"github.com/ValueRetail/vrsky/pkg/sdk"
	"github.com/ValueRetail/vrsky/pkg/vismaurl"
)

const defaultTokenURL = vismaurl.DefaultTokenURL

// vismaConsumer polls a Visma.net resource per active connection and publishes
// the results. It is an SDK Consumer: Configure wires deps, Run subscribes to
// command subjects and blocks, Stop cancels pollers.
type vismaConsumer struct {
	sdk.BaseConsumer

	db      *sql.DB
	nc      *nats.Conn
	publish sdk.PublishFunc
	logger  *slog.Logger

	httpClient *http.Client
	// allowPrivate is the operator's dev switch (ALLOW_PRIVATE_UPSTREAMS): it
	// lets base_url and token_url be http or private, for a mock upstream.
	// Never set by a tenant.
	allowPrivate bool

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

// VismaConfig is the per-node configuration (config.visma). client_secret is
// stored as client_secret_secret_id and resolved to plaintext at start.
type VismaConfig struct {
	BaseURL      string `json:"base_url"`  // per-service host+version (required), e.g. https://salesorder.visma.net/api/v3
	TokenURL     string `json:"token_url"` // default https://connect.visma.com/connect/token
	Scope        string `json:"scope"`     // per-service scope (required)
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"` // from client_secret_secret_id
	CompanyID    string `json:"company_id"`    // sent as ipp-company-id header (Financials context)
	Resource     string `json:"resource"`      // e.g. SalesOrders, customer
	Query        string `json:"query"`         // optional query string appended (paging/filter, per service)

	PollIntervalSeconds int `json:"poll_interval_seconds"`
}

type nodeConfig struct {
	Type  string       `json:"type"`
	Visma *VismaConfig `json:"visma"`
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

func (c *vismaConsumer) Configure(ctx context.Context, res *sdk.Resources) error {
	if res.DB == nil {
		return errors.New("visma-consumer requires DATABASE_URL (per-connection config lives in the connections table)")
	}
	c.db = res.DB
	c.nc = res.NATS
	c.logger = res.Logger
	c.active = make(map[string]context.CancelFunc)
	c.allowPrivate = safeurl.AllowPrivateFromEnv()
	if c.httpClient == nil {
		// base_url and token_url are tenant config and both requests carry a
		// credential (#661): refuse private, loopback, link-local and metadata
		// addresses at dial time. The same client makes the token request.
		c.httpClient = safeurl.NewClient(60*time.Second, c.allowPrivate)
	}
	// Aux endpoint for the UI's pre-deploy "show data structure" preview.
	c.RegisterInternalHTTPHandler("/sample-data/", c.handleSampleData())
	res.Health.SetReady(true)
	return nil
}

func (c *vismaConsumer) Run(ctx context.Context, publish sdk.PublishFunc) error {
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
	sdk.RestoreRunning(ctx, c.db, c.logger, "visma", c.startConnection)

	<-ctx.Done()
	return nil
}

func (c *vismaConsumer) Stop(ctx context.Context) error {
	if c.startSub != nil {
		_ = c.startSub.Unsubscribe()
	}
	if c.stopSub != nil {
		_ = c.stopSub.Unsubscribe()
	}
	c.mu.Lock()
	for _, cancel := range c.active {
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

func (c *vismaConsumer) handleStartCommand(msg *nats.Msg) {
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
// answering while the config or its secrets are read) is retried in the
// background (#725).
func (c *vismaConsumer) startConnection(ctx context.Context, connectionID, tenantID string) {
	c.starts.StartRetrying(ctx, sdk.RetryOptions{Mu: &c.mu, DB: c.db, Logger: c.logger, Policy: c.retryPolicy}, tenantID, connectionID,
		func(ctx context.Context) error { return c.tryStart(ctx, connectionID, tenantID) })
}

// tryStart is one start attempt. It returns nil unless the start failed; a
// failure marked sdk.TransientStart is retried, any other is not.
func (c *vismaConsumer) tryStart(ctx context.Context, connectionID, tenantID string) error {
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
		return nil
	}
	// Frees the claim on every early return below; a no-op once active.
	defer claim.Release()
	cfg, err := c.getConfig(context.Background(), connectionID, tenantID)
	if err != nil {
		logger.Debug("Not a Visma consumer for this connection", "error", err)
		return sdk.TransientIfDBDown(err)
	}
	if cfg.BaseURL == "" || cfg.Scope == "" || cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.Resource == "" {
		claim.Refuse(c.db, logger, "visma config incomplete (need base_url, scope, resource, client_id, client_secret_secret_id)", nil)
		return errors.New("visma config incomplete")
	}
	if err := vismaurl.Check(cfg.BaseURL, cfg.TokenURL, c.allowPrivate); err != nil {
		claim.Refuse(c.db, logger, "Visma connection not started", err)
		return err
	}
	if cfg.PollIntervalSeconds <= 0 {
		claim.Refuse(c.db, logger, "visma consumer needs poll_interval_seconds > 0", nil)
		return errors.New("visma consumer needs poll_interval_seconds > 0")
	}

	ctx, cancel := context.WithCancel(context.Background())
	// A stop that arrived during the work above has taken the claim back and wins.
	if !claim.Activate(func() { c.active[connectionID] = cancel }) {
		cancel()
		logger.Info("Start abandoned: a stop arrived while it was in progress")
		return nil
	}

	logger.Info("Starting Visma poller", "resource", cfg.Resource, "interval", cfg.PollIntervalSeconds)
	go c.runPoller(ctx, connectionID, tenantID, cfg)
	return nil
}

func (c *vismaConsumer) handleStopCommand(msg *nats.Msg) {
	var cmd commandMessage
	if err := json.Unmarshal(msg.Data, &cmd); err != nil {
		return
	}
	c.mu.Lock()
	// The stop must name the tenant the connection is starting or active for,
	// in its payload and on its subject; one naming another tenant changes
	// nothing (#498). A start still in progress gives up instead of finishing
	// after the stop (#397).
	_, err := c.starts.StopForTenantLocked(msg.Subject, cmd.TenantID, cmd.ConnectionID)
	if err != nil {
		c.mu.Unlock()
		c.logger.Warn("Ignoring stop command for another tenant", "connection_id", cmd.ConnectionID, "error", err)
		return
	}
	if cancel, ok := c.active[cmd.ConnectionID]; ok {
		cancel()
		delete(c.active, cmd.ConnectionID)
	}
	c.mu.Unlock()
}

func (c *vismaConsumer) runPoller(ctx context.Context, connID, tenantID string, cfg *VismaConfig) {
	logger := c.logger.With("connection_id", connID)
	tok := oauthcc.New(cfg.effectiveTokenURL(), cfg.ClientID, cfg.ClientSecret, cfg.Scope).WithHTTPClient(c.httpClient)

	poll := func() {
		if err := c.fetchAndPublish(ctx, connID, tenantID, cfg, tok, logger); err != nil && ctx.Err() == nil {
			logger.Error("Visma fetch failed", "error", safeurl.Detail(err))
		}
	}
	poll()
	ticker := time.NewTicker(time.Duration(cfg.PollIntervalSeconds) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			poll()
		}
	}
}

// fetchAndPublish GETs the resource and publishes the response. Visma paging
// varies by service, so this publishes one envelope per poll; use `query` for
// service-specific paging/filtering. A JSON array body is published as-is; a
// single object body is wrapped in a one-element array for a consistent shape.
func (c *vismaConsumer) fetchAndPublish(ctx context.Context, connID, tenantID string, cfg *VismaConfig, tok *oauthcc.Client, logger *slog.Logger) error {
	body, err := c.get(ctx, cfg, tok)
	if err != nil {
		return err
	}
	var payload []byte
	var count int
	trimmed := strings.TrimSpace(string(body))
	if strings.HasPrefix(trimmed, "[") {
		var arr []json.RawMessage
		if err := json.Unmarshal(body, &arr); err != nil {
			return fmt.Errorf("parse Visma array: %w", err)
		}
		if len(arr) == 0 {
			logger.Info("Visma fetch complete", "resource", cfg.Resource, "records", 0)
			return nil
		}
		payload, count = body, len(arr)
	} else {
		// Wrap a single object so downstream always sees an array.
		payload = append(append([]byte("["), body...), ']')
		count = 1
	}

	env := envelope.New()
	env.TenantID = tenantID
	env.IntegrationID = connID
	env.ContentType = "application/json"
	env.Source = "visma-consumer"
	env.Payload = payload
	env.PayloadSize = int64(len(payload))
	env.StepHistory = []string{"visma-consumer"}
	env.Metadata = map[string]interface{}{"resource": cfg.Resource, "record_count": count}
	if err := c.publish(ctx, env); err != nil {
		return err
	}
	logger.Info("Visma fetch complete", "resource", cfg.Resource, "records", count)
	return nil
}

func (c *vismaConsumer) get(ctx context.Context, cfg *VismaConfig, tok *oauthcc.Client) ([]byte, error) {
	access, err := tok.Token(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.resourceURL(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Accept", "application/json")
	if cfg.CompanyID != "" {
		req.Header.Set("ipp-company-id", cfg.CompanyID)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("visma %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return body, nil
}

func (cfg *VismaConfig) effectiveTokenURL() string {
	if cfg.TokenURL != "" {
		return cfg.TokenURL
	}
	return defaultTokenURL
}

func (cfg *VismaConfig) resourceURL() string {
	u := strings.TrimRight(cfg.BaseURL, "/") + "/" + strings.TrimLeft(cfg.Resource, "/")
	if cfg.Query != "" {
		u += "?" + strings.TrimPrefix(cfg.Query, "?")
	}
	return u
}

// getConfig loads the connection, resolves *_secret_id references, and extracts
// its Visma consumer node config.
// lint:tenant-ok — lookup is scoped by (id, tenant_id).
func (c *vismaConsumer) getConfig(ctx context.Context, connectionID, tenantID string) (*VismaConfig, error) {
	var nodesJSON json.RawMessage
	if err := c.db.QueryRow(
		`SELECT nodes FROM connections WHERE id = $1 AND tenant_id = $2`,
		connectionID, tenantID,
	).Scan(&nodesJSON); err != nil {
		return nil, fmt.Errorf("connection not found: %w", err)
	}
	var nodes []node
	if err := json.Unmarshal(nodesJSON, &nodes); err != nil {
		return nil, fmt.Errorf("parse nodes: %w", err)
	}
	reader := crypto.NewSQLSecretReader(c.db)
	for _, n := range nodes {
		if n.Type != "consumer" {
			continue
		}
		// Only our own node: another connector's settings are not ours to
		// resolve, and a refusal there must not stop this one.
		var kind struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(n.Config, &kind) != nil || kind.Type != "visma" {
			continue
		}
		resolved, rerr := crypto.ResolveNodeSecrets(ctx, reader, tenantID, n.Config)
		if rerr != nil {
			return nil, fmt.Errorf("resolve secrets: %w", rerr)
		}
		var nc nodeConfig
		if err := json.Unmarshal(resolved, &nc); err != nil {
			continue
		}
		if nc.Type == "visma" && nc.Visma != nil {
			return nc.Visma, nil
		}
	}
	return nil, errors.New("no visma consumer node found")
}
