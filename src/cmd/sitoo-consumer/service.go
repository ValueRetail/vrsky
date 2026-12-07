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
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/lib/pq"
	"github.com/nats-io/nats.go"

	"github.com/ValueRetail/vrsky/pkg/checkpoint"
	"github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
	"github.com/ValueRetail/vrsky/pkg/sdk"
)

const (
	defaultBaseURL  = "https://api.mysitoo.com/v2"
	defaultResource = "transactions" // Sitoo orders/receipts
	defaultPageSize = 1000           // Sitoo `num`; batch 1000–5000 is optimal
	maxRateRetries  = 5              // bounded retries on HTTP 429
)

// sitooConsumer polls the Sitoo REST API per active connection (and/or receives
// SPI Event webhooks) and publishes the results into the pipeline. It is an SDK
// Consumer: Configure wires deps, Run subscribes to command subjects and blocks,
// Stop cancels pollers.
type sitooConsumer struct {
	sdk.BaseConsumer

	db      *sql.DB
	nc      *nats.Conn
	publish sdk.PublishFunc
	logger  *slog.Logger

	httpClient *http.Client

	// allowPrivate is the operator's dev switch (ALLOW_PRIVATE_UPSTREAMS): it
	// lets base_url be http or point at a private address, for a mock Sitoo.
	// Off in production; a tenant cannot set it.
	allowPrivate bool

	// checkpoints keeps the incremental cursor per (tenant, connection, node).
	// Defaulted in Configure to the Postgres store; tests inject their own.
	checkpoints checkpoint.Store

	// loadConfig loads a connection's Sitoo config. A field for the same reason
	// as resolveTenant below: the webhook path needs it, and a test driving
	// handleWebhook has no database.
	loadConfig func(ctx context.Context, connectionID, tenantID string) (*SitooConfig, error)

	// resolveTenant maps a connection id to its owning tenant (webhook routing).
	// Defaulted in Configure to the DB lookup; tests inject a stub.
	resolveTenant func(connID string) (string, error)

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

// SitooConfig is the per-node configuration (config.sitoo). The API password is
// stored as `api_password_secret_id` (a secrets-vault reference); the resolver
// replaces it with the plaintext `api_password` at connection-start time.
type SitooConfig struct {
	AccountID           int64  `json:"account_id"`
	SiteID              int64  `json:"site_id"`
	APIID               string `json:"api_id"`
	APIPassword         string `json:"api_password"` // resolved from api_password_secret_id
	BaseURL             string `json:"base_url"`     // optional; default https://api.mysitoo.com/v2
	Resource            string `json:"resource"`     // e.g. transactions, warehouseitems, products
	PollIntervalSeconds int    `json:"poll_interval_seconds"`
	PageSize            int    `json:"page_size"` // Sitoo `num`; default 1000

	// WebhookRawEvent forwards an SPI event body verbatim instead of fetching
	// the resource it refers to. Off by default — see dereferenceEvent.
	WebhookRawEvent bool `json:"webhook_raw_event"`
	// WebhookIDField overrides the event field holding the resource id. Empty
	// means the convention below: "transactions" -> "transactionid".
	WebhookIDField string `json:"webhook_id_field"`

	// Incremental makes each poll read only orders not yet published (the
	// `orders` resource only). Off by default: turning it on changes what a
	// running pipeline delivers. See incremental.go and
	// plans/issue-457-sitoo-incremental.md.
	Incremental bool `json:"incremental"`
	// CursorOverlap is how far back, in orderids, each incremental poll
	// re-reads. nil means defaultCursorOverlap.
	CursorOverlap *int64 `json:"cursor_overlap"`

	// NodeID keys the checkpoint. It comes from the connection's node, not
	// from the node's own config, so it is never carried in the stored JSON.
	NodeID string `json:"-"`
}

// eventIDField is the event field expected to carry the resource id.
//
// Sitoo names these by singular resource — a transactions event carries
// "transactionid" — so the convention is resource minus its trailing "s", plus
// "id". It is a convention, not something the API guarantees, which is why
// WebhookIDField exists to override it without a code change.
func (c *SitooConfig) eventIDField() string {
	if c.WebhookIDField != "" {
		return c.WebhookIDField
	}
	return strings.TrimSuffix(c.effectiveResource(), "s") + "id"
}

// resourceURL builds the single-resource URL for an id, mirroring the
// collection URL the poller uses.
func (c *SitooConfig) resourceURL(id string) string {
	// The id comes from a webhook body, so it is escaped: an id with "/", "..",
	// "?" or "#" must not change which URL is fetched (#616).
	return fmt.Sprintf("%s/accounts/%d/sites/%d/%s/%s",
		c.effectiveBaseURL(), c.AccountID, c.SiteID, c.effectiveResource(), url.PathEscape(id))
}

type nodeConfig struct {
	Type  string       `json:"type"`
	Sitoo *SitooConfig `json:"sitoo"`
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
func (s *sitooConsumer) Configure(ctx context.Context, res *sdk.Resources) error {
	if res.DB == nil {
		return errors.New("sitoo-consumer requires DATABASE_URL (per-connection config lives in the connections table)")
	}
	s.db = res.DB
	s.nc = res.NATS
	s.logger = res.Logger
	s.active = make(map[string]context.CancelFunc)
	if s.checkpoints == nil {
		s.checkpoints = checkpoint.NewPostgresStore(res.DB)
	}
	s.allowPrivate = safeurl.AllowPrivateFromEnv()
	if s.httpClient == nil {
		// base_url is tenant config and every request carries the Sitoo
		// Basic-auth credential, so the client refuses private, loopback and
		// link-local addresses at dial time (#616). It does not follow
		// redirects either: Go would forward the credential on a same-host
		// one, and we only ever call the configured host.
		s.httpClient = safeurl.NewClient(60*time.Second, s.allowPrivate)
	}

	if s.resolveTenant == nil {
		s.resolveTenant = s.getConnectionTenant
	}
	if s.loadConfig == nil {
		s.loadConfig = s.getSitooConfig
	}

	// Real-time SPI Events (webhook mode): Sitoo POSTs event notifications to
	// /sitoo/events/{connectionID} on the SDK auxiliary HTTP port.
	s.RegisterHTTPHandler("/sitoo/events/", s.handleWebhook())
	s.RegisterInternalHTTPHandler("/sample-data/", s.handleSampleData())

	res.Health.SetReady(true)
	return nil
}

// Run subscribes to the connection command subjects and blocks until ctx is
// cancelled. Per-connection polling is driven from the command handlers.
func (s *sitooConsumer) Run(ctx context.Context, publish sdk.PublishFunc) error {
	s.publish = publish

	startSub, err := s.nc.Subscribe("vrsky.commands.*.connection.start", s.handleStartCommand)
	if err != nil {
		return fmt.Errorf("subscribe start commands: %w", err)
	}
	s.startSub = startSub

	stopSub, err := s.nc.Subscribe("vrsky.commands.*.connection.stop", s.handleStopCommand)
	if err != nil {
		return fmt.Errorf("subscribe stop commands: %w", err)
	}
	s.stopSub = stopSub

	s.logger.Info("Subscribed to NATS command topics")
	// Bring back what the database says is running: start/stop are NATS commands
	// and are not persisted, so without this a restart silently stopped every
	// pipeline on this service until someone redeployed it.
	sdk.RestoreRunning(ctx, s.db, s.logger, "sitoo", s.startConnection)

	<-ctx.Done()
	return nil
}

// Stop cancels all pollers. The SDK runner calls this after Run returns.
func (s *sitooConsumer) Stop(ctx context.Context) error {
	if s.startSub != nil {
		_ = s.startSub.Unsubscribe()
	}
	if s.stopSub != nil {
		_ = s.stopSub.Unsubscribe()
	}
	s.mu.Lock()
	for id, cancel := range s.active {
		s.logger.Info("Stopping Sitoo poller", "connection_id", id)
		cancel()
	}
	s.active = make(map[string]context.CancelFunc)
	// A start still in flight must not leave a poller nobody will cancel.
	s.starts.StopAllLocked()
	s.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
	}
	return nil
}

func (s *sitooConsumer) handleStartCommand(msg *nats.Msg) {
	var cmd commandMessage
	if err := json.Unmarshal(msg.Data, &cmd); err != nil {
		s.logger.Error("parse start command", "error", err)
		return
	}
	s.startConnection(context.Background(), cmd.ConnectionID, cmd.TenantID)
}

// startConnection is the start command's work, also what RestoreRunning calls on
// boot for every pipeline the database says is running (plans/stable-connections.md).
// A start that fails for a reason that passes (the management database not
// answering while the config or its secrets are read) is retried in the
// background (#725).
func (s *sitooConsumer) startConnection(ctx context.Context, connectionID, tenantID string) {
	s.starts.StartRetrying(ctx, sdk.RetryOptions{Mu: &s.mu, DB: s.db, Logger: s.logger, Policy: s.retryPolicy}, tenantID, connectionID,
		func(ctx context.Context) error { return s.tryStart(ctx, connectionID, tenantID) })
}

// tryStart is one start attempt. It returns nil unless the start failed; a
// failure marked sdk.TransientStart is retried, any other is not.
func (s *sitooConsumer) tryStart(ctx context.Context, connectionID, tenantID string) error {
	logger := s.logger.With("connection_id", connectionID, "tenant_id", tenantID)

	// Restore and the start-command handler call this on different goroutines.
	// The check and the claim are one critical section, so a second start for
	// the same connection stops here instead of starting a second poller (#397).
	// The claim carries the tenant so a stop naming another tenant is refused
	// (#498); no retry, as before.
	claim, ok := s.starts.ReserveOrRetryContext(ctx, &s.mu, tenantID, connectionID, func() bool { _, ok := s.active[connectionID]; return ok }, nil)
	if !ok {
		logger.Warn("Sitoo poller already running or starting")
		return nil
	}
	// Frees the claim on every early return below; a no-op once active.
	defer claim.Release()

	cfg, err := s.getSitooConfig(context.Background(), connectionID, tenantID)
	if err != nil {
		logger.Debug("Not a Sitoo consumer for this connection", "error", err)
		return sdk.TransientIfDBDown(err)
	}
	if cfg.AccountID == 0 || cfg.SiteID == 0 || cfg.APIID == "" || cfg.APIPassword == "" {
		claim.Refuse(s.db, logger, "sitoo config incomplete (need account_id, site_id, api_id, api_password_secret_id)", nil)
		return errors.New("sitoo config incomplete")
	}
	// Poll interval <= 0 means webhook-only (no polling) — a valid mode.
	if cfg.PollIntervalSeconds <= 0 {
		logger.Info("Sitoo connection is webhook-only (no poll interval configured)")
		return nil
	}
	if err := cfg.checkResource(); err != nil {
		claim.Refuse(s.db, logger, "Sitoo resource invalid", err)
		return err
	}
	if err := cfg.checkBaseURL(s.allowPrivate); err != nil {
		claim.Refuse(s.db, logger, "Sitoo base_url refused", err)
		return err
	}
	if cfg.Incremental {
		if err := cfg.checkIncremental(); err != nil {
			claim.Refuse(s.db, logger, "Sitoo incremental polling refused", err)
			return err
		}
		if cfg.overlapWiderThanAPoll() {
			logger.Warn("Sitoo cursor_overlap is more than one poll can re-read; lower it or raise page_size",
				"cursor_overlap", cfg.overlap(), "page_size", cfg.incrementalPageSize(), "pages_per_poll", maxPagesPerPoll)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	// A stop that arrived during the work above has taken the claim back and wins.
	if !claim.Activate(func() { s.active[connectionID] = cancel }) {
		cancel()
		logger.Info("Start abandoned: a stop arrived while it was in progress")
		return nil
	}

	logger.Info("Starting Sitoo poller", "resource", cfg.effectiveResource(), "interval", cfg.PollIntervalSeconds)
	go s.runPoller(ctx, connectionID, tenantID, cfg)
	return nil
}

func (s *sitooConsumer) handleStopCommand(msg *nats.Msg) {
	var cmd commandMessage
	if err := json.Unmarshal(msg.Data, &cmd); err != nil {
		s.logger.Error("parse stop command", "error", err)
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
	cancel, exists := s.active[cmd.ConnectionID]
	if exists {
		cancel()
		delete(s.active, cmd.ConnectionID)
	}
	s.mu.Unlock()
	if starting {
		s.logger.Info("Stop arrived while the connection was starting; the start is abandoned", "connection_id", cmd.ConnectionID)
	}
	if exists {
		s.logger.Info("Sitoo poller stopped", "connection_id", cmd.ConnectionID)
	}
}

func (s *sitooConsumer) runPoller(ctx context.Context, connID, tenantID string, cfg *SitooConfig) {
	logger := s.logger.With("connection_id", connID)
	if err := s.fetchAndPublish(ctx, connID, tenantID, cfg, logger); err != nil && ctx.Err() == nil {
		logger.Error("Sitoo fetch failed", "error", safeurl.Detail(err))
	}
	ticker := time.NewTicker(time.Duration(cfg.PollIntervalSeconds) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.fetchAndPublish(ctx, connID, tenantID, cfg, logger); err != nil && ctx.Err() == nil {
				logger.Error("Sitoo fetch failed", "error", safeurl.Detail(err))
			}
		}
	}
}

// sitooCollection is the envelope-based list response: a totalcount plus the
// page of items. (Exact item field names vary per resource; we pass items
// through as raw JSON.)
type sitooCollection struct {
	TotalCount int               `json:"totalcount"`
	Items      []json.RawMessage `json:"items"`
}

// fetchAndPublish pages through the configured Sitoo collection (start/num) and
// publishes each non-empty page as one JSON-array envelope. With incremental
// on it reads only the orders not yet published instead (fetchIncremental).
func (s *sitooConsumer) fetchAndPublish(ctx context.Context, connID, tenantID string, cfg *SitooConfig, logger *slog.Logger) error {
	if err := cfg.checkResource(); err != nil {
		return err
	}
	if cfg.Incremental {
		if err := cfg.checkIncremental(); err != nil {
			return err
		}
		return s.fetchIncremental(ctx, connID, tenantID, cfg, logger)
	}
	pageSize := cfg.PageSize
	if pageSize <= 0 {
		pageSize = defaultPageSize
	}
	start, page, total := 0, 0, 0
	for {
		page++
		body, err := s.get(ctx, cfg, cfg.collectionURL(start, pageSize, nil))
		if err != nil {
			return err
		}
		var coll sitooCollection
		if err := json.Unmarshal(body, &coll); err != nil {
			return fmt.Errorf("parse Sitoo collection: %w", err)
		}
		if len(coll.Items) > 0 {
			if err := s.publishItems(ctx, connID, tenantID, cfg.effectiveResource(), coll.Items); err != nil {
				return fmt.Errorf("publish items: %w", err)
			}
			total += len(coll.Items)
		}
		// Last page when we received fewer than a full page, or reached totalcount.
		if len(coll.Items) < pageSize || (coll.TotalCount > 0 && start+len(coll.Items) >= coll.TotalCount) {
			break
		}
		start += len(coll.Items)
	}
	logger.Info("Sitoo fetch complete", "resource", cfg.effectiveResource(), "items", total, "pages", page)
	return nil
}

// get performs an authenticated (HTTP Basic) GET, honouring Sitoo's 429
// time-slot rate limit: on 429 it waits for X-Rate-Limit-Reset / Retry-After
// and retries, up to maxRateRetries.
func (s *sitooConsumer) get(ctx context.Context, cfg *SitooConfig, fullURL string) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
		if err != nil {
			return nil, err
		}
		req.SetBasicAuth(cfg.APIID, cfg.APIPassword)
		req.Header.Set("Accept", "application/json")

		resp, err := s.httpClient.Do(req)
		if err != nil {
			return nil, err
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			_ = resp.Body.Close()
			if attempt >= maxRateRetries {
				return nil, fmt.Errorf("sitoo rate limit: still 429 after %d retries", maxRateRetries)
			}
			wait := rateLimitWait(resp.Header)
			s.logger.Warn("Sitoo 429; backing off", "wait", wait, "attempt", attempt+1)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
			continue
		}

		body, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20)) // 32 MiB cap
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("sitoo %s: %s", resp.Status, strings.TrimSpace(string(body)))
		}
		return body, nil
	}
}

// rateLimitWait reads Sitoo's reset hint (X-Rate-Limit-Reset is epoch seconds;
// Retry-After is delta seconds), clamped to a sane range.
func rateLimitWait(h http.Header) time.Duration {
	if v := h.Get("X-Rate-Limit-Reset"); v != "" {
		if epoch, err := strconv.ParseInt(v, 10, 64); err == nil {
			if d := time.Until(time.Unix(epoch, 0)); d > 0 {
				return clampWait(d)
			}
		}
	}
	if v := h.Get("Retry-After"); v != "" {
		if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
			return clampWait(time.Duration(secs) * time.Second)
		}
	}
	return 5 * time.Second
}

func clampWait(d time.Duration) time.Duration {
	switch {
	case d < time.Second:
		return time.Second
	case d > 10*time.Minute:
		return 10 * time.Minute
	default:
		return d
	}
}

func (s *sitooConsumer) publishItems(ctx context.Context, connID, tenantID, resource string, items []json.RawMessage) error {
	payload, err := json.Marshal(items)
	if err != nil {
		return err
	}
	env := envelope.New()
	env.TenantID = tenantID
	env.IntegrationID = connID
	env.ContentType = "application/json"
	env.Source = "sitoo-consumer"
	env.Payload = payload
	env.PayloadSize = int64(len(payload))
	env.StepHistory = []string{"sitoo-consumer"}
	env.Metadata = map[string]interface{}{"resource": resource, "record_count": len(items)}
	return s.publish(ctx, env)
}

func (c *SitooConfig) effectiveBaseURL() string {
	if c.BaseURL != "" {
		return strings.TrimRight(c.BaseURL, "/")
	}
	return defaultBaseURL
}

// checkBaseURL refuses a base_url the connector must not call: it is tenant
// config and every request carries the Sitoo credential (#616). The default
// (no base_url) always passes. The dial-time check in the HTTP client is the
// enforcement; this gives an early, readable error.
func (c *SitooConfig) checkBaseURL(allowPrivate bool) error {
	if c.BaseURL == "" {
		return nil
	}
	return safeurl.CheckBaseURL(c.BaseURL, allowPrivate)
}

// effectiveResource is the resource path, without any query string the
// configured resource carries.
func (c *SitooConfig) effectiveResource() string {
	r, _, _ := strings.Cut(c.Resource, "?")
	if r = strings.Trim(r, "/"); r != "" {
		return r
	}
	return defaultResource
}

// checkResource rejects a resource the URL builders would mangle: a `#` ends
// the URL there, so everything after it (start, num, the cursor) would be
// dropped from the request, and a query string that doesn't parse would be
// dropped whole.
func (c *SitooConfig) checkResource() error {
	if strings.Contains(c.Resource, "#") {
		return fmt.Errorf("resource %q must not contain '#'", c.Resource)
	}
	// resourceQuery drops a query string that doesn't parse, so refuse it
	// here rather than poll without the filter it was meant to carry.
	if _, raw, ok := strings.Cut(c.Resource, "?"); ok {
		if _, err := url.ParseQuery(raw); err != nil {
			return fmt.Errorf("resource %q has a query string that doesn't parse: %w", c.Resource, err)
		}
	}
	return nil
}

// resourceQuery is the query string the configured resource carries, e.g.
// `orderstate=10` from `orders?orderstate=10`. A fresh copy on every call.
func (c *SitooConfig) resourceQuery() url.Values {
	_, raw, ok := strings.Cut(c.Resource, "?")
	if !ok {
		return url.Values{}
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return url.Values{}
	}
	return q
}

// collectionURL builds a collection page URL: the resource's own query, then
// extra (the incremental cursor and sort), then start/num, as one query string.
func (c *SitooConfig) collectionURL(start, num int, extra url.Values) string {
	q := c.resourceQuery()
	for k, vs := range extra {
		q[k] = vs
	}
	q.Set("start", strconv.Itoa(start))
	q.Set("num", strconv.Itoa(num))
	return fmt.Sprintf("%s/accounts/%d/sites/%d/%s?%s",
		c.effectiveBaseURL(), c.AccountID, c.SiteID, c.effectiveResource(), q.Encode())
}

// --- DB helpers ---

// getSitooConfig loads the connection, resolves any *_secret_id references
// against the secrets vault, and extracts its Sitoo consumer node config.
// lint:tenant-ok — lookup is scoped by (id, tenant_id).
func (s *sitooConsumer) getSitooConfig(ctx context.Context, connectionID, tenantID string) (*SitooConfig, error) {
	if s.db == nil {
		// Configure always wires this, so a nil db means a partially built
		// consumer — an error rather than a segfault in an HTTP handler.
		return nil, errors.New("no database configured")
	}
	var nodesJSON json.RawMessage
	err := s.db.QueryRow(
		`SELECT nodes FROM connections WHERE id = $1 AND tenant_id = $2`,
		connectionID, tenantID,
	).Scan(&nodesJSON)
	if err != nil {
		return nil, fmt.Errorf("connection not found: %w", err)
	}

	var nodes []node
	if err := json.Unmarshal(nodesJSON, &nodes); err != nil {
		return nil, fmt.Errorf("parse nodes: %w", err)
	}
	reader := crypto.NewSQLSecretReader(s.db)
	for _, n := range nodes {
		if n.Type != "consumer" {
			continue
		}
		// Only our own node: another connector's settings are not ours to
		// resolve, and a refusal there must not stop this one.
		var kind struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(n.Config, &kind) != nil || kind.Type != "sitoo" {
			continue
		}
		// Replace api_password_secret_id → api_password (decrypted) before parse.
		resolved, rerr := crypto.ResolveNodeSecrets(ctx, reader, tenantID, n.Config)
		if rerr != nil {
			return nil, fmt.Errorf("resolve secrets: %w", rerr)
		}
		var nc nodeConfig
		if err := json.Unmarshal(resolved, &nc); err != nil {
			continue
		}
		if nc.Type == "sitoo" && nc.Sitoo != nil {
			nc.Sitoo.NodeID = n.ID
			return nc.Sitoo, nil
		}
	}
	return nil, errors.New("no sitoo consumer node found")
}

// getConnectionTenant resolves the owning tenant for a connection id (used by
// the webhook path, where Sitoo posts without a tenant context).
// lint:tenant-ok — resolves a connection's own tenant by PK for routing.
func (s *sitooConsumer) getConnectionTenant(connectionID string) (string, error) {
	var tenantID string
	err := s.db.QueryRow(`SELECT tenant_id FROM connections WHERE id = $1`, connectionID).Scan(&tenantID)
	return tenantID, err
}
