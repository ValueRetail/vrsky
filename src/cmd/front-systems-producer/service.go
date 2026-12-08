package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	_ "github.com/lib/pq"

	"github.com/ValueRetail/vrsky/pkg/connectorurl"
	"github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/httpthrottle"
	"github.com/ValueRetail/vrsky/pkg/noderoute"
	"github.com/ValueRetail/vrsky/pkg/onenode"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
	"github.com/ValueRetail/vrsky/pkg/sdk"
)

// Default write target: upsert products by extId. Bulk payload cap is 2 MB in
// Front Systems, so an upstream should batch accordingly.
const (
	defaultResource = "/api/Products/bulk-upsert"
	defaultMethod   = http.MethodPost
)

// frontSystemsProducer delivers pipeline envelopes into Front Systems master
// data. It is an SDK Producer: Configure wires deps, Deliver writes one envelope.
type frontSystemsProducer struct {
	sdk.BaseProducer

	db         *sql.DB
	logger     *slog.Logger
	httpClient *http.Client
	// allowPrivate is the operator's dev switch (ALLOW_PRIVATE_UPSTREAMS): it
	// allows http and private addresses in base_url, for a mock upstream.
	allowPrivate bool
}

// FrontSystemsProducerConfig is the per-node configuration (config.front_systems).
// The two API keys are stored as `*_secret_id` references and resolved at
// delivery time.
type FrontSystemsProducerConfig struct {
	BaseURL         string `json:"base_url"`         // per-partner Azure APIM host (required)
	SubscriptionKey string `json:"subscription_key"` // from subscription_key_secret_id
	APIKey          string `json:"api_key"`          // from api_key_secret_id
	Resource        string `json:"resource"`         // e.g. /api/Products, /api/PriceListV2
	Method          string `json:"method"`           // POST (default) or PUT
}

type nodeConfig struct {
	Type         string                      `json:"type"`
	FrontSystems *FrontSystemsProducerConfig `json:"front_systems"`
}

type node struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config"`
}

// Configure wires dependencies. Called once before Deliver.
func (p *frontSystemsProducer) Configure(ctx context.Context, res *sdk.Resources) error {
	if res.DB == nil {
		return errors.New("front-systems-producer requires DATABASE_URL (per-connection config lives in the connections table)")
	}
	p.db = res.DB
	p.logger = res.Logger
	p.allowPrivate = safeurl.AllowPrivateFromEnv()
	if p.httpClient == nil {
		// base_url is tenant config and every request carries both keys, so
		// the client refuses private, loopback and link-local addresses at
		// dial time and follows no redirects (#677).
		p.httpClient = safeurl.NewClient(60*time.Second, p.allowPrivate)
	}
	p.logger.Info("front-systems-producer configured")
	return nil
}

// Deliver writes the envelope payload into Front Systems. Missing producer
// config is not an error; a non-JSON payload is poison; transient HTTP/network
// failures are Retriable. An incomplete node and a 401/403 that is not
// throttling are sdk.DeadLetter: the DLQ at once, for a replay once the node
// is fixed (#734, #827).
//
// A pipeline with two Front Systems nodes is sdk.DeadLetter as well, and nothing is
// sent to either (#945). So is a Front Systems node fed through more than one
// branch (#967).
func (p *frontSystemsProducer) Deliver(ctx context.Context, env *envelope.Envelope) error {
	if env.IntegrationID == "" {
		return nil
	}
	cfg, rt, err := p.getConfig(ctx, env.IntegrationID, env.TenantID)
	if err != nil {
		var sev *noderoute.SeveralNodes
		if errors.As(err, &sev) && !sev.Accepts(env) {
			// None of the Front Systems nodes takes this copy (the source's raw
			// page with a converter in front): acked as with one node, so a
			// replay from the DLQ cannot have the converter convert it again
			// (#945, #965).
			return nil
		}
		if sdk.IsConfigUnavailable(err) || onenode.Refused(err) {
			return err // not acked: retried or dead-lettered
		}
		p.logger.Debug("No Front Systems producer config", "connection_id", env.IntegrationID, "error", err)
		return nil
	}
	if !rt.Accepts(env) {
		// Not from this node's predecessor: the source's raw page in a
		// pipeline with a converter or filter in front. The copy this
		// node takes follows (#965).
		return nil
	}
	if cfg.BaseURL == "" || cfg.SubscriptionKey == "" || cfg.APIKey == "" {
		// No retry gets past it, but the message is fine: the DLQ at once, for
		// a replay once the node is fixed (#734, #827).
		return sdk.DeadLetter(fmt.Errorf("front systems producer config incomplete for connection %s (need base_url, subscription key, api key); set them on the node, then retry the message from the DLQ", env.IntegrationID))
	}
	if !json.Valid(env.Payload) {
		p.logger.Error("dropping: payload is not valid JSON", "envelope_id", env.ID)
		return sdk.Permanent(errors.New("payload is not valid JSON"))
	}
	return p.write(ctx, cfg, env.Payload)
}

func (p *frontSystemsProducer) write(ctx context.Context, cfg *FrontSystemsProducerConfig, payload []byte) error {
	// A plain error, not Permanent: Permanent acks and drops the message,
	// while this one is retried and then dead-lettered with its payload, so
	// it can be replayed once base_url is fixed. Nothing leaves the pod (#677).
	if err := checkBaseURL(cfg.BaseURL, p.allowPrivate); err != nil {
		return fmt.Errorf("front systems base_url refused: %w", err)
	}
	reqURL := strings.TrimRight(cfg.BaseURL, "/") + cfg.effectiveResource()
	req, err := http.NewRequestWithContext(ctx, cfg.effectiveMethod(), reqURL, bytes.NewReader(payload))
	if err != nil {
		return sdk.Permanent(err)
	}
	req.Header.Set("Ocp-Apim-Subscription-Key", cfg.SubscriptionKey)
	req.Header.Set("x-api-key", cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		if errors.Is(err, safeurl.ErrBlockedAddress) {
			// The tenant sees the returned error in the DLQ (X-Vrsky-Last-Error),
			// so it does not carry the address the host resolved to; the log
			// does. The SDK's context stamps connection_id on the log line.
			p.logger.WarnContext(ctx, "Front Systems base_url host resolves to an address that is not allowed", "error", err)
			return sdk.Retriable(fmt.Errorf("front systems request: target address not allowed: %w", safeurl.ErrBlockedAddress))
		}
		return sdk.Retriable(fmt.Errorf("front systems request: %w", err))
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		p.logger.Info("Delivered to Front Systems", "resource", cfg.effectiveResource(), "status", resp.StatusCode)
		return nil
	case resp.StatusCode == http.StatusTooManyRequests:
		return sdk.RateLimited(fmt.Errorf("front systems 429: %s", snippet(body)), rateLimitWait(resp.Header))
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		// Azure API Management's quota policy answers 403 with Retry-After
		// when the call quota is used up: that passes, so it is retried after
		// the wait (#827).
		if wait, ok := httpthrottle.Credential(resp.StatusCode, resp.Header, body, time.Now()); ok {
			return sdk.RateLimited(fmt.Errorf("front systems %d: the target is throttling", resp.StatusCode), wait)
		}
		// A wrong or revoked key: no retry gets past it. The DLQ at once, for
		// a replay once the node's keys are fixed (#734, #827).
		return sdk.DeadLetter(fmt.Errorf("front systems auth %d: %s; check the node's subscription key and api key, then retry the message from the DLQ", resp.StatusCode, snippet(body)))
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return sdk.Permanent(fmt.Errorf("front systems %d: %s", resp.StatusCode, snippet(body)))
	default:
		return sdk.Retriable(fmt.Errorf("front systems %d: %s", resp.StatusCode, snippet(body)))
	}
}

// checkBaseURL refuses a base_url the producer must not send the keys to
// (#677): not https, with user info, a query or a fragment, or a literal
// private, loopback or link-local address. allowPrivate (the operator's dev
// switch) allows http and private addresses. The dial check in the HTTP
// client is the enforcement for a host name; this is the early, readable
// error. The rule lives in pkg/connectorurl, shared with the management API
// (#708).
func checkBaseURL(raw string, allowPrivate bool) error {
	return connectorurl.FrontSystems(raw, allowPrivate)
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

func rateLimitWait(h http.Header) time.Duration {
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

func (c *FrontSystemsProducerConfig) effectiveResource() string {
	if c.Resource != "" {
		if !strings.HasPrefix(c.Resource, "/") {
			return "/" + c.Resource
		}
		return c.Resource
	}
	return defaultResource
}

func (c *FrontSystemsProducerConfig) effectiveMethod() string {
	if m := strings.ToUpper(strings.TrimSpace(c.Method)); m == http.MethodPut || m == http.MethodPost {
		return m
	}
	return defaultMethod
}

// getConfig loads the connection, resolves *_secret_id references, and extracts
// its Front Systems producer node config.
// lint:tenant-ok — lookup is scoped by (id, tenant_id).
func (p *frontSystemsProducer) getConfig(ctx context.Context, connectionID, tenantID string) (*FrontSystemsProducerConfig, noderoute.Route, error) {
	var nodesJSON json.RawMessage
	var edgesJSON []byte
	if err := p.db.QueryRowContext(ctx,
		`SELECT nodes, edges FROM connections WHERE id = $1 AND tenant_id = $2`,
		connectionID, tenantID,
	).Scan(&nodesJSON, &edgesJSON); err != nil {
		return nil, noderoute.Route{}, sdk.ConfigReadError(err)
	}
	var nodes []node
	if err := json.Unmarshal(nodesJSON, &nodes); err != nil {
		return nil, noderoute.Route{}, fmt.Errorf("parse nodes: %w", err)
	}
	// Find our node before resolving secrets: an unreadable secret on another
	// connector's node is not a reason to hold this message.
	var mine []node
	var ids []string
	for _, n := range nodes {
		if n.Type != "producer" {
			continue
		}
		var nc nodeConfig
		if err := json.Unmarshal(n.Config, &nc); err != nil || nc.Type != "front_systems" || nc.FrontSystems == nil {
			continue
		}
		mine = append(mine, n)
		ids = append(ids, n.ID)
	}
	if len(mine) == 0 {
		return nil, noderoute.Route{}, errors.New("no front_systems producer node found")
	}
	// One Front Systems node per pipeline: a second one would get nothing, and a
	// fan-out could write twice on redelivery. The DLQ at once, nothing
	// sent (#945).
	if err := onenode.Several("front_systems", ids); err != nil {
		sev := &noderoute.SeveralNodes{Err: err}
		for _, m := range mine {
			sev.Routes = append(sev.Routes, noderoute.To(m.ID, nodesJSON, edgesJSON))
		}
		return nil, noderoute.Route{}, sdk.DeadLetter(sev)
	}
	n := mine[0]
	// One branch into the node: fed through two, it would write a record
	// once per branch. The DLQ at once, nothing sent (#967).
	g := noderoute.Parse(nodesJSON, edgesJSON)
	if err := noderoute.Merged("front_systems", n.ID, g); err != nil {
		return nil, noderoute.Route{}, sdk.DeadLetter(err)
	}
	resolved, rerr := crypto.ResolveNodeSecrets(ctx, crypto.NewSQLSecretReader(p.db), tenantID, n.Config)
	if rerr != nil {
		return nil, noderoute.Route{}, sdk.ConfigUnavailable(fmt.Errorf("resolve secrets: %w", rerr))
	}
	var nc nodeConfig
	if err := json.Unmarshal(resolved, &nc); err != nil || nc.FrontSystems == nil {
		return nil, noderoute.Route{}, errors.New("no front_systems producer node found")
	}
	return nc.FrontSystems, g.To(n.ID), nil
}

// ServesConnection reports whether this connection has a Front Systems destination —
// mirroring Deliver's own "no config -> not ours" semantics — so the SDK can
// ack foreign connections before rehydrating large payloads (sdk.ConnectionScoped).
func (p *frontSystemsProducer) ServesConnection(ctx context.Context, tenantID, connectionID string) bool {
	if connectionID == "" {
		return false
	}
	_, _, err := p.getConfig(ctx, connectionID, tenantID)
	// A failed read answers true so Deliver runs and returns it (#704), and so
	// does a second Front Systems node or a node fed through two
	// branches, which Deliver dead-letters (#945, #967).
	return err == nil || sdk.IsConfigUnavailable(err) || onenode.Refused(err)
}
