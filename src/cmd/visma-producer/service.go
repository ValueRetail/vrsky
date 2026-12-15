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

	"github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/httpthrottle"
	"github.com/ValueRetail/vrsky/pkg/noderoute"
	"github.com/ValueRetail/vrsky/pkg/oauthcc"
	"github.com/ValueRetail/vrsky/pkg/onenode"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
	"github.com/ValueRetail/vrsky/pkg/sdk"
	"github.com/ValueRetail/vrsky/pkg/vismaurl"
)

const (
	defaultTokenURL = vismaurl.DefaultTokenURL
	defaultMethod   = http.MethodPost
)

// vismaProducer delivers pipeline envelopes into Visma.net. It is an SDK
// Producer: Configure wires deps, Deliver writes one envelope.
type vismaProducer struct {
	sdk.BaseProducer

	db         *sql.DB
	logger     *slog.Logger
	httpClient *http.Client
	// allowPrivate is the operator's dev switch (ALLOW_PRIVATE_UPSTREAMS): it
	// lets base_url and token_url be http or private, for a mock upstream.
	// Never set by a tenant.
	allowPrivate bool
}

// VismaProducerConfig is the per-node configuration (config.visma).
type VismaProducerConfig struct {
	BaseURL      string `json:"base_url"` // per-service host+version (required)
	TokenURL     string `json:"token_url"`
	Scope        string `json:"scope"` // per-service scope (required)
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"` // from client_secret_secret_id
	CompanyID    string `json:"company_id"`    // ipp-company-id header
	Resource     string `json:"resource"`      // write target, e.g. SalesOrders
	Method       string `json:"method"`        // POST (default) or PUT/PATCH
}

type nodeConfig struct {
	Type  string               `json:"type"`
	Visma *VismaProducerConfig `json:"visma"`
}

type node struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config"`
}

func (p *vismaProducer) Configure(ctx context.Context, res *sdk.Resources) error {
	if res.DB == nil {
		return errors.New("visma-producer requires DATABASE_URL (per-connection config lives in the connections table)")
	}
	p.db = res.DB
	p.logger = res.Logger
	p.allowPrivate = safeurl.AllowPrivateFromEnv()
	if p.httpClient == nil {
		// base_url and token_url are tenant config and both requests carry a
		// credential (#661): refuse private, loopback, link-local and metadata
		// addresses at dial time. The same client makes the token request.
		p.httpClient = safeurl.NewClient(60*time.Second, p.allowPrivate)
	}
	p.logger.Info("visma-producer configured")
	return nil
}

// Deliver writes the envelope payload into Visma.net. Missing producer config
// is not an error; a non-JSON payload is poison; transient HTTP/network and
// token failures are Retriable. An incomplete node and a 401/403 that is not
// throttling are sdk.DeadLetter: the DLQ at once, for a replay once the node is
// fixed (#734, #827). The token is fetched for each delivery (nothing is cached
// across them), so a 401 was given to a fresh token and there is nothing to
// refresh.
//
// A pipeline with two Visma nodes is sdk.DeadLetter as well, and nothing is
// sent to either (#945). So is a Visma node fed through more than one
// branch (#967).
func (p *vismaProducer) Deliver(ctx context.Context, env *envelope.Envelope) error {
	if env.IntegrationID == "" {
		return nil
	}
	cfg, rt, err := p.getConfig(ctx, env.IntegrationID, env.TenantID)
	if err != nil {
		var sev *noderoute.SeveralNodes
		if errors.As(err, &sev) && !sev.Accepts(env) {
			// None of the Visma nodes takes this copy (the source's raw
			// page with a converter in front): acked as with one node, so a
			// replay from the DLQ cannot have the converter convert it again
			// (#945, #965).
			return nil
		}
		if sdk.IsConfigUnavailable(err) || onenode.Refused(err) {
			return err // not acked: retried or dead-lettered
		}
		p.logger.Debug("No Visma producer config", "connection_id", env.IntegrationID, "error", err)
		return nil
	}
	if !rt.Accepts(env) {
		// Not from this node's predecessor: the source's raw page in a
		// pipeline with a converter or filter in front. The copy this
		// node takes follows (#965).
		return nil
	}
	if cfg.BaseURL == "" || cfg.Scope == "" || cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.Resource == "" {
		// No retry gets past it, but the message is fine: the DLQ at once, for
		// a replay once the node is fixed (#734, #827).
		return sdk.DeadLetter(fmt.Errorf("visma producer config incomplete for connection %s (need base_url, scope, client_id, client secret, resource); set them on the node, then retry the message from the DLQ", env.IntegrationID))
	}
	// A refused URL is retried and then dead-lettered with its payload, so the
	// message can be replayed once the tenant fixes the field (#661). Not
	// sdk.Permanent: that acks and drops the message.
	if err := vismaurl.Check(cfg.BaseURL, cfg.TokenURL, p.allowPrivate); err != nil {
		p.logger.Error("Visma URL refused", "connection_id", env.IntegrationID, "error", err)
		return sdk.Retriable(err)
	}
	if !json.Valid(env.Payload) {
		p.logger.Error("dropping: payload is not valid JSON", "envelope_id", env.ID)
		return sdk.Permanent(errors.New("payload is not valid JSON"))
	}
	tok := oauthcc.New(cfg.effectiveTokenURL(), cfg.ClientID, cfg.ClientSecret, cfg.Scope).WithHTTPClient(p.httpClient)
	return p.write(ctx, cfg, tok, env.Payload)
}

func (p *vismaProducer) write(ctx context.Context, cfg *VismaProducerConfig, tok *oauthcc.Client, payload []byte) error {
	access, err := tok.Token(ctx)
	if err != nil {
		return sdk.Retriable(fmt.Errorf("acquire token: %w", err))
	}
	req, err := http.NewRequestWithContext(ctx, cfg.effectiveMethod(), cfg.resourceURL(), bytes.NewReader(payload))
	if err != nil {
		return sdk.Permanent(err)
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if cfg.CompanyID != "" {
		req.Header.Set("ipp-company-id", cfg.CompanyID)
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return sdk.Retriable(fmt.Errorf("visma request: %w", err))
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		p.logger.Info("Delivered to Visma", "resource", cfg.Resource, "status", resp.StatusCode)
		return nil
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode == http.StatusServiceUnavailable:
		return sdk.RateLimited(fmt.Errorf("visma %d: %s", resp.StatusCode, snippet(body)), 5*time.Second)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		if wait, ok := httpthrottle.Credential(resp.StatusCode, resp.Header, body, time.Now()); ok {
			return sdk.RateLimited(fmt.Errorf("visma %d: the target is throttling", resp.StatusCode), wait)
		}
		// The client, its scope or the company is refused: no retry gets past
		// it. The DLQ at once, for a replay once the node is fixed (#734, #827).
		return sdk.DeadLetter(fmt.Errorf("visma auth %d: %s; check the node's client, scope and company, then retry the message from the DLQ", resp.StatusCode, snippet(body)))
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return sdk.Permanent(fmt.Errorf("visma %d: %s", resp.StatusCode, snippet(body)))
	default:
		return sdk.Retriable(fmt.Errorf("visma %d: %s", resp.StatusCode, snippet(body)))
	}
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

func (cfg *VismaProducerConfig) effectiveTokenURL() string {
	if cfg.TokenURL != "" {
		return cfg.TokenURL
	}
	return defaultTokenURL
}

func (cfg *VismaProducerConfig) effectiveMethod() string {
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

func (cfg *VismaProducerConfig) resourceURL() string {
	return strings.TrimRight(cfg.BaseURL, "/") + "/" + strings.TrimLeft(cfg.Resource, "/")
}

// getConfig loads the connection, resolves *_secret_id references, and extracts
// its Visma producer node config.
// lint:tenant-ok — lookup is scoped by (id, tenant_id).
func (p *vismaProducer) getConfig(ctx context.Context, connectionID, tenantID string) (*VismaProducerConfig, noderoute.Route, error) {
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
		if err := json.Unmarshal(n.Config, &nc); err != nil || nc.Type != "visma" || nc.Visma == nil {
			continue
		}
		mine = append(mine, n)
		ids = append(ids, n.ID)
	}
	if len(mine) == 0 {
		return nil, noderoute.Route{}, errors.New("no visma producer node found")
	}
	// One Visma node per pipeline: a second one would get nothing, and a
	// fan-out could write twice on redelivery. The DLQ at once, nothing
	// sent (#945).
	if err := onenode.Several("visma", ids); err != nil {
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
	if err := noderoute.Merged("visma", n.ID, g); err != nil {
		return nil, noderoute.Route{}, sdk.DeadLetter(err)
	}
	resolved, rerr := crypto.ResolveNodeSecrets(ctx, crypto.NewSQLSecretReader(p.db), tenantID, n.Config)
	if rerr != nil {
		return nil, noderoute.Route{}, sdk.ConfigUnavailable(fmt.Errorf("resolve secrets: %w", rerr))
	}
	var nc nodeConfig
	if err := json.Unmarshal(resolved, &nc); err != nil || nc.Visma == nil {
		return nil, noderoute.Route{}, errors.New("no visma producer node found")
	}
	return nc.Visma, g.To(n.ID), nil
}

// ServesConnection reports whether this connection has a Visma destination —
// mirroring Deliver's own "no config -> not ours" semantics — so the SDK can
// ack foreign connections before rehydrating large payloads (sdk.ConnectionScoped).
func (p *vismaProducer) ServesConnection(ctx context.Context, tenantID, connectionID string) bool {
	if connectionID == "" {
		return false
	}
	_, _, err := p.getConfig(ctx, connectionID, tenantID)
	// A failed read answers true so Deliver runs and returns it (#704), and so
	// does a second Visma node or a node fed through two
	// branches, which Deliver dead-letters (#945, #967).
	return err == nil || sdk.IsConfigUnavailable(err) || onenode.Refused(err)
}
