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

const defaultMethod = http.MethodPost

// brightpearlProducer delivers pipeline envelopes into Brightpearl. It is an SDK
// Producer: Configure wires deps, Deliver writes one envelope.
type brightpearlProducer struct {
	sdk.BaseProducer

	db         *sql.DB
	logger     *slog.Logger
	httpClient *http.Client
	// allowPrivate is the operator's dev switch (ALLOW_PRIVATE_UPSTREAMS): it
	// allows http and private addresses in base_url, for a mock upstream.
	allowPrivate bool
}

// BrightpearlProducerConfig is the per-node configuration (config.brightpearl).
type BrightpearlProducerConfig struct {
	Datacenter  string `json:"datacenter"`
	AccountCode string `json:"account_code"`
	BaseURL     string `json:"base_url"`
	AppRef      string `json:"app_ref"`
	StaffToken  string `json:"staff_token"` // from staff_token_secret_id

	Resource string `json:"resource"` // write target, e.g. /order-service/order
	Method   string `json:"method"`   // POST (default), PUT, or PATCH
}

type nodeConfig struct {
	Type        string                     `json:"type"`
	Brightpearl *BrightpearlProducerConfig `json:"brightpearl"`
}

type node struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config"`
}

func (p *brightpearlProducer) Configure(ctx context.Context, res *sdk.Resources) error {
	if res.DB == nil {
		return errors.New("brightpearl-producer requires DATABASE_URL (per-connection config lives in the connections table)")
	}
	p.db = res.DB
	p.logger = res.Logger
	p.allowPrivate = safeurl.AllowPrivateFromEnv()
	if p.httpClient == nil {
		// base_url is tenant config and every request carries the staff
		// token, so the client refuses private, loopback and link-local
		// addresses at dial time and follows no redirects (#667).
		p.httpClient = safeurl.NewClient(60*time.Second, p.allowPrivate)
	}
	p.logger.Info("brightpearl-producer configured")
	return nil
}

// Deliver writes the envelope payload into Brightpearl. Missing producer
// config is not an error; a non-JSON payload is poison; transient HTTP/network
// failures, 429 and 503 (Brightpearl's throttle) are retried. An incomplete
// node and a 401/403 that is not throttling are sdk.DeadLetter: the DLQ at
// once, for a replay once the node is fixed (#734, #827).
//
// A pipeline with two Brightpearl nodes is sdk.DeadLetter as well, and nothing is
// sent to either (#945). So is a Brightpearl node fed through more than one
// branch (#967).
func (p *brightpearlProducer) Deliver(ctx context.Context, env *envelope.Envelope) error {
	if env.IntegrationID == "" {
		return nil
	}
	cfg, rt, err := p.getConfig(ctx, env.IntegrationID, env.TenantID)
	if err != nil {
		var sev *noderoute.SeveralNodes
		if errors.As(err, &sev) && !sev.Accepts(env) {
			// None of the Brightpearl nodes takes this copy (the source's raw
			// page with a converter in front): acked as with one node, so a
			// replay from the DLQ cannot have the converter convert it again
			// (#945, #965).
			return nil
		}
		if sdk.IsConfigUnavailable(err) || onenode.Refused(err) {
			return err // not acked: retried or dead-lettered
		}
		p.logger.Debug("No Brightpearl producer config", "connection_id", env.IntegrationID, "error", err)
		return nil
	}
	if !rt.Accepts(env) {
		// Not from this node's predecessor: the source's raw page in a
		// pipeline with a converter or filter in front. The copy this
		// node takes follows (#965).
		return nil
	}
	if cfg.AppRef == "" || cfg.StaffToken == "" || cfg.baseURL() == "" || cfg.Resource == "" {
		// No retry gets past it, but the message is fine: the DLQ at once, for
		// a replay once the node is fixed (#734, #827).
		return sdk.DeadLetter(fmt.Errorf("brightpearl producer config incomplete for connection %s (need app_ref, staff token, a base URL or datacenter and account_code, resource); set them on the node, then retry the message from the DLQ", env.IntegrationID))
	}
	// Retriable, not Permanent: Permanent acks and drops the message. This
	// way it is redelivered and ends in the DLQ, where it waits until the
	// node's base URL is fixed.
	if err := cfg.checkBaseURL(p.allowPrivate); err != nil {
		return sdk.Retriable(fmt.Errorf("brightpearl base URL refused for connection %s: %w", env.IntegrationID, err))
	}
	if !json.Valid(env.Payload) {
		p.logger.Error("dropping: payload is not valid JSON", "envelope_id", env.ID)
		return sdk.Permanent(errors.New("payload is not valid JSON"))
	}
	return p.write(ctx, cfg, env.Payload)
}

func (p *brightpearlProducer) write(ctx context.Context, cfg *BrightpearlProducerConfig, payload []byte) error {
	req, err := http.NewRequestWithContext(ctx, cfg.effectiveMethod(), cfg.resourceURL(), bytes.NewReader(payload))
	if err != nil {
		return sdk.Permanent(err)
	}
	req.Header.Set("brightpearl-app-ref", cfg.AppRef)
	req.Header.Set("brightpearl-staff-token", cfg.StaffToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		// A dial refused by safeurl (ErrBlockedAddress) is retriable too: a
		// transient DNS answer must not drop the message.
		return sdk.Retriable(fmt.Errorf("brightpearl request: %w", err))
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		p.logger.Info("Delivered to Brightpearl", "resource", cfg.Resource, "status", resp.StatusCode)
		return nil
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode == http.StatusServiceUnavailable:
		return sdk.RateLimited(fmt.Errorf("brightpearl %d: %s", resp.StatusCode, snippet(body)), 5*time.Second)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		if wait, ok := httpthrottle.Credential(resp.StatusCode, resp.Header, body, time.Now()); ok {
			return sdk.RateLimited(fmt.Errorf("brightpearl %d: the target is throttling", resp.StatusCode), wait)
		}
		// The app ref or staff token is refused: no retry gets past it. The
		// DLQ at once, for a replay once the node is fixed (#734, #827).
		return sdk.DeadLetter(fmt.Errorf("brightpearl auth %d: %s; check the node's app_ref and staff token, then retry the message from the DLQ", resp.StatusCode, snippet(body)))
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return sdk.Permanent(fmt.Errorf("brightpearl %d: %s", resp.StatusCode, snippet(body)))
	default:
		return sdk.Retriable(fmt.Errorf("brightpearl %d: %s", resp.StatusCode, snippet(body)))
	}
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

func (cfg *BrightpearlProducerConfig) baseURL() string {
	if cfg.BaseURL != "" {
		return strings.TrimRight(cfg.BaseURL, "/")
	}
	return connectorurl.BrightpearlBaseURL(cfg.Datacenter, cfg.AccountCode)
}

// checkBaseURL refuses a URL the connector must not call (#667): it comes from
// tenant config and every request carries the staff token. The dial check in
// the HTTP client is the enforcement; this gives an early, readable error.
// The rule lives in pkg/connectorurl, shared with the management API (#708).
func (cfg *BrightpearlProducerConfig) checkBaseURL(allowPrivate bool) error {
	return connectorurl.Brightpearl(cfg.BaseURL, cfg.Datacenter, cfg.AccountCode, allowPrivate)
}

func (cfg *BrightpearlProducerConfig) resourceURL() string {
	return cfg.baseURL() + "/" + strings.TrimLeft(cfg.Resource, "/")
}

func (cfg *BrightpearlProducerConfig) effectiveMethod() string {
	switch strings.ToUpper(strings.TrimSpace(cfg.Method)) {
	case http.MethodPut:
		return http.MethodPut
	case http.MethodPatch:
		return http.MethodPatch
	case http.MethodPost:
		return http.MethodPost
	}
	return defaultMethod
}

// getConfig loads the connection, resolves *_secret_id references, and extracts
// its Brightpearl producer node config.
// lint:tenant-ok — lookup is scoped by (id, tenant_id).
func (p *brightpearlProducer) getConfig(ctx context.Context, connectionID, tenantID string) (*BrightpearlProducerConfig, noderoute.Route, error) {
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
		if err := json.Unmarshal(n.Config, &nc); err != nil || nc.Type != "brightpearl" || nc.Brightpearl == nil {
			continue
		}
		mine = append(mine, n)
		ids = append(ids, n.ID)
	}
	if len(mine) == 0 {
		return nil, noderoute.Route{}, errors.New("no brightpearl producer node found")
	}
	// One Brightpearl node per pipeline: a second one would get nothing, and a
	// fan-out could write twice on redelivery. The DLQ at once, nothing
	// sent (#945).
	if err := onenode.Several("brightpearl", ids); err != nil {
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
	if err := noderoute.Merged("brightpearl", n.ID, g); err != nil {
		return nil, noderoute.Route{}, sdk.DeadLetter(err)
	}
	resolved, rerr := crypto.ResolveNodeSecrets(ctx, crypto.NewSQLSecretReader(p.db), tenantID, n.Config)
	if rerr != nil {
		return nil, noderoute.Route{}, sdk.ConfigUnavailable(fmt.Errorf("resolve secrets: %w", rerr))
	}
	var nc nodeConfig
	if err := json.Unmarshal(resolved, &nc); err != nil || nc.Brightpearl == nil {
		return nil, noderoute.Route{}, errors.New("no brightpearl producer node found")
	}
	return nc.Brightpearl, g.To(n.ID), nil
}

// ServesConnection reports whether this connection has a Brightpearl destination —
// mirroring Deliver's own "no config -> not ours" semantics — so the SDK can
// ack foreign connections before rehydrating large payloads (sdk.ConnectionScoped).
func (p *brightpearlProducer) ServesConnection(ctx context.Context, tenantID, connectionID string) bool {
	if connectionID == "" {
		return false
	}
	_, _, err := p.getConfig(ctx, connectionID, tenantID)
	// A failed read answers true so Deliver runs and returns it (#704), and so
	// does a second Brightpearl node or a node fed through two
	// branches, which Deliver dead-letters (#945, #967).
	return err == nil || sdk.IsConfigUnavailable(err) || onenode.Refused(err)
}
