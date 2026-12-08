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

	"github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/httpthrottle"
	"github.com/ValueRetail/vrsky/pkg/onenode"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
	"github.com/ValueRetail/vrsky/pkg/sdk"
)

const (
	defaultBaseURL  = "https://api.mysitoo.com/v2"
	defaultResource = "warehouseitems" // stock is the common write target
	defaultMethod   = http.MethodPost
)

// sitooProducer delivers pipeline envelopes into Sitoo via its REST API. It is
// an SDK Producer: Configure wires deps, Deliver writes one envelope.
type sitooProducer struct {
	sdk.BaseProducer

	db         *sql.DB
	logger     *slog.Logger
	httpClient *http.Client

	// allowPrivate is the operator's dev switch (ALLOW_PRIVATE_UPSTREAMS): it
	// lets base_url be http or point at a private address, for a mock Sitoo.
	// Off in production; a tenant cannot set it.
	allowPrivate bool
}

// SitooProducerConfig is the per-node configuration (config.sitoo). The API
// password is stored as `api_password_secret_id` and resolved to plaintext at
// delivery time.
type SitooProducerConfig struct {
	AccountID   int64  `json:"account_id"`
	SiteID      int64  `json:"site_id"`
	APIID       string `json:"api_id"`
	APIPassword string `json:"api_password"` // resolved from api_password_secret_id
	BaseURL     string `json:"base_url"`     // optional; default https://api.mysitoo.com/v2
	Resource    string `json:"resource"`     // e.g. warehouseitems, prices, products
	Method      string `json:"method"`       // POST (default) or PUT
}

type nodeConfig struct {
	Type  string               `json:"type"`
	Sitoo *SitooProducerConfig `json:"sitoo"`
}

type node struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config"`
}

// Configure wires dependencies. Called once before Deliver.
func (p *sitooProducer) Configure(ctx context.Context, res *sdk.Resources) error {
	if res.DB == nil {
		return errors.New("sitoo-producer requires DATABASE_URL (per-connection config lives in the connections table)")
	}
	p.db = res.DB
	p.logger = res.Logger
	p.allowPrivate = safeurl.AllowPrivateFromEnv()
	if p.httpClient == nil {
		// base_url is tenant config and every request carries the Sitoo
		// Basic-auth credential, so the client refuses private, loopback and
		// link-local addresses at dial time (#616). Redirects are surfaced, not
		// followed: Go would forward the credential on a same-host one.
		p.httpClient = safeurl.NewClient(60*time.Second, p.allowPrivate)
	}
	p.logger.Info("sitoo-producer configured")
	return nil
}

// Deliver writes the envelope payload into Sitoo. Missing producer config for
// the connection is not an error (the envelope simply isn't for us). A non-JSON
// payload is poison (Permanent); transient HTTP/network failures are Retriable.
// An incomplete node and a 401/403 that is not throttling are sdk.DeadLetter:
// the DLQ at once, for a replay once the node is fixed (#734, #827). So is a
// pipeline with two Sitoo nodes, and nothing is sent to either (#945).
func (p *sitooProducer) Deliver(ctx context.Context, env *envelope.Envelope) error {
	if env.IntegrationID == "" {
		return nil
	}
	cfg, rt, err := p.getSitooConfig(ctx, env.IntegrationID, env.TenantID)
	if err != nil {
		var sev *severalNodes
		if errors.As(err, &sev) && !sev.accepts(env) {
			// None of the Sitoo nodes takes this copy (the source's raw page
			// with a converter in front): acked as with one node, so a replay
			// from the DLQ cannot have the converter convert it again (#945).
			return nil
		}
		if sdk.IsConfigUnavailable(err) || errors.Is(err, onenode.ErrSeveral) {
			return err // not acked: retried or dead-lettered
		}
		p.logger.Debug("No Sitoo producer config", "connection_id", env.IntegrationID, "error", err)
		return nil
	}
	if !rt.accepts(env) {
		// Not from this node's predecessor: the source's raw page in a
		// pipeline with a converter in front. The converted copy follows.
		return nil
	}
	if cfg.AccountID == 0 || cfg.SiteID == 0 || cfg.APIID == "" || cfg.APIPassword == "" {
		// No retry gets past it, but the message is fine: the DLQ at once, for
		// a replay once the node is fixed (#734, #827).
		return sdk.DeadLetter(fmt.Errorf("sitoo producer config incomplete for connection %s (need account_id, site_id, api_id, api password); set them on the node, then retry the message from the DLQ", env.IntegrationID))
	}

	// base_url is tenant config; refuse one the connector must not call. The
	// client's dial-time check is the enforcement, this is the early error.
	// Retriable, as in the other destinations: the message is dead-lettered
	// and can be replayed once the node is fixed (#721).
	if cfg.BaseURL != "" {
		if err := safeurl.CheckBaseURL(cfg.BaseURL, p.allowPrivate); err != nil {
			return sdk.Retriable(fmt.Errorf("sitoo producer base_url refused for connection %s: %w", env.IntegrationID, err))
		}
	}

	// Payload must be valid JSON (an object or array) that Sitoo accepts.
	if !json.Valid(env.Payload) {
		p.logger.Error("dropping: payload is not valid JSON", "envelope_id", env.ID)
		return sdk.Permanent(errors.New("payload is not valid JSON"))
	}

	// An SPI event notification is not a resource, and this endpoint is a
	// collection. Before the consumer dereferenced events, a webhook-fed
	// pipeline delivered {eventid, eventtype, transactionid} here and it was
	// POSTed as though it were a transaction — accepted or rejected by Sitoo on
	// their terms, with nothing on our side saying anything was wrong.
	//
	// The consumer no longer emits these, so reaching here means either
	// sitoo.webhook_raw_event is set on a pipeline whose destination is Sitoo
	// (a misconfiguration this cannot fix by retrying), or an event arrived
	// from somewhere else. Either way, say so.
	if isEventNotification(env.Payload) {
		p.logger.Error("dropping: payload is an SPI event notification, not a resource",
			"envelope_id", env.ID, "connection_id", env.IntegrationID)
		return sdk.Permanent(errors.New(
			"payload is a Sitoo SPI event notification, not a resource — a Sitoo destination expects " +
				"the resource itself. Unset sitoo.webhook_raw_event on the source so events are " +
				"dereferenced before delivery"))
	}

	return p.write(ctx, cfg, env.Payload)
}

// write POSTs/PUTs the payload to the configured Sitoo resource with Basic auth
// and maps the response to the SDK's retry classification.
func (p *sitooProducer) write(ctx context.Context, cfg *SitooProducerConfig, payload []byte) error {
	reqURL := fmt.Sprintf("%s/accounts/%d/sites/%d/%s",
		cfg.effectiveBaseURL(), cfg.AccountID, cfg.SiteID, cfg.effectiveResource())

	req, err := http.NewRequestWithContext(ctx, cfg.effectiveMethod(), reqURL, bytes.NewReader(payload))
	if err != nil {
		return sdk.Permanent(err)
	}
	req.SetBasicAuth(cfg.APIID, cfg.APIPassword)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return sdk.Retriable(fmt.Errorf("sitoo request: %w", err)) // network — retry
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		p.logger.Info("Delivered to Sitoo", "resource", cfg.effectiveResource(), "status", resp.StatusCode)
		return nil
	case resp.StatusCode == http.StatusTooManyRequests:
		return sdk.RateLimited(fmt.Errorf("sitoo 429: %s", snippet(body)), rateLimitWait(resp.Header))
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		// A 401/403 that says the target is throttling passes: retried after
		// the wait it asks for (#827). Sitoo names its own header
		// X-Rate-Limit-Remaining.
		if wait, ok := httpthrottle.Credential(resp.StatusCode, resp.Header, body, time.Now()); ok {
			return sdk.RateLimited(fmt.Errorf("sitoo %d: the target is throttling", resp.StatusCode), wait)
		}
		if strings.TrimSpace(resp.Header.Get("X-Rate-Limit-Remaining")) == "0" {
			return sdk.RateLimited(fmt.Errorf("sitoo %d: the target is throttling", resp.StatusCode), rateLimitWait(resp.Header))
		}
		// Static Basic-auth creds: no retry gets past a 401/403, but the
		// message is fine. The DLQ at once, for a replay once the credential
		// is fixed (#734, #827).
		return sdk.DeadLetter(fmt.Errorf("sitoo auth %d: %s; check the node's api_id and api password, then retry the message from the DLQ", resp.StatusCode, snippet(body)))
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		// Bad request/data — poison; retrying the same payload can't help.
		return sdk.Permanent(fmt.Errorf("sitoo %d: %s", resp.StatusCode, snippet(body)))
	default: // 5xx and anything else → transient
		return sdk.Retriable(fmt.Errorf("sitoo %d: %s", resp.StatusCode, snippet(body)))
	}
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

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

func (c *SitooProducerConfig) effectiveBaseURL() string {
	if c.BaseURL != "" {
		return strings.TrimRight(c.BaseURL, "/")
	}
	return defaultBaseURL
}

func (c *SitooProducerConfig) effectiveResource() string {
	if c.Resource != "" {
		return strings.Trim(c.Resource, "/")
	}
	return defaultResource
}

func (c *SitooProducerConfig) effectiveMethod() string {
	if m := strings.ToUpper(strings.TrimSpace(c.Method)); m == http.MethodPut || m == http.MethodPost {
		return m
	}
	return defaultMethod
}

// getSitooConfig loads the connection, resolves any *_secret_id references, and
// extracts its Sitoo producer node config.
// lint:tenant-ok — lookup is scoped by (id, tenant_id).
func (p *sitooProducer) getSitooConfig(ctx context.Context, connectionID, tenantID string) (*SitooProducerConfig, route, error) {
	var nodesJSON json.RawMessage
	var edgesJSON []byte
	if err := p.db.QueryRowContext(ctx,
		`SELECT nodes, edges FROM connections WHERE id = $1 AND tenant_id = $2`,
		connectionID, tenantID,
	).Scan(&nodesJSON, &edgesJSON); err != nil {
		return nil, route{}, sdk.ConfigReadError(err)
	}
	var nodes []node
	if err := json.Unmarshal(nodesJSON, &nodes); err != nil {
		return nil, route{}, fmt.Errorf("parse nodes: %w", err)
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
		if err := json.Unmarshal(n.Config, &nc); err != nil || nc.Type != "sitoo" || nc.Sitoo == nil {
			continue
		}
		mine = append(mine, n)
		ids = append(ids, n.ID)
	}
	if len(mine) == 0 {
		return nil, route{}, errors.New("no sitoo producer node found")
	}
	// One Sitoo node per pipeline: a second one would get nothing, and a
	// fan-out could write an order twice on redelivery. The DLQ at once,
	// nothing sent (#945).
	if err := onenode.Several("sitoo", ids); err != nil {
		sev := &severalNodes{err: err}
		for _, m := range mine {
			sev.routes = append(sev.routes, routeTo(m.ID, nodes, edgesJSON))
		}
		return nil, route{}, sdk.DeadLetter(sev)
	}
	n := mine[0]
	resolved, rerr := crypto.ResolveNodeSecrets(ctx, crypto.NewSQLSecretReader(p.db), tenantID, n.Config)
	if rerr != nil {
		return nil, route{}, sdk.ConfigUnavailable(fmt.Errorf("resolve secrets: %w", rerr))
	}
	var nc nodeConfig
	if err := json.Unmarshal(resolved, &nc); err != nil || nc.Sitoo == nil {
		return nil, route{}, errors.New("no sitoo producer node found")
	}
	return nc.Sitoo, routeTo(n.ID, nodes, edgesJSON), nil
}

// route is where the destination node sits in its pipeline: which node's
// output it takes. Every node of a pipeline publishes on the same subject, so
// with a converter in front of this destination it receives the source's raw
// page as well as the converter's result, and must take only the latter
// (#435). Same rule as the other producers (kafka, http, db, ...).
type route struct {
	predecessorID  string
	predIsConsumer bool
}

// severalNodes is getConfig's error for a pipeline with more than one
// Sitoo node (#945), with each node's route: Deliver dead-letters only a
// copy one of them would take.
type severalNodes struct {
	err    error // wraps onenode.ErrSeveral
	routes []route
}

func (e *severalNodes) Error() string { return e.err.Error() }
func (e *severalNodes) Unwrap() error { return e.err }

// accepts reports whether any of the nodes takes env.
func (e *severalNodes) accepts(env *envelope.Envelope) bool {
	for _, r := range e.routes {
		if r.accepts(env) {
			return true
		}
	}
	return false
}

// accepts reports whether env comes from this destination's predecessor. A
// node with no incoming edge accepts everything, as before.
func (r route) accepts(env *envelope.Envelope) bool {
	last, _ := env.Metadata["_last_processed_by"].(string)
	if r.predIsConsumer {
		return last == ""
	}
	if r.predecessorID != "" {
		return last == r.predecessorID
	}
	return true
}

// routeTo finds the node feeding nodeID through edgesJSON (connections.edges).
func routeTo(nodeID string, nodes []node, edgesJSON []byte) route {
	var edges []struct {
		Source string `json:"source"`
		Target string `json:"target"`
	}
	if len(edgesJSON) > 0 {
		_ = json.Unmarshal(edgesJSON, &edges)
	}
	for _, e := range edges {
		if e.Target != nodeID {
			continue
		}
		r := route{predecessorID: e.Source}
		for _, m := range nodes {
			if m.ID == e.Source && m.Type == "consumer" {
				r.predIsConsumer = true
			}
		}
		return r
	}
	return route{}
}

// ServesConnection reports whether this connection has a Sitoo destination —
// mirroring Deliver's own "no config -> not ours" semantics — so the SDK can
// ack foreign connections before rehydrating large payloads (sdk.ConnectionScoped).
func (p *sitooProducer) ServesConnection(ctx context.Context, tenantID, connectionID string) bool {
	if connectionID == "" {
		return false
	}
	_, _, err := p.getSitooConfig(ctx, connectionID, tenantID)
	// A failed read answers true so Deliver runs and returns it (#704), and so
	// does a second Sitoo node, which Deliver dead-letters (#945).
	return err == nil || sdk.IsConfigUnavailable(err) || errors.Is(err, onenode.ErrSeveral)
}

// isEventNotification reports whether payload looks like a Sitoo SPI event
// rather than a resource.
//
// Deliberately narrow: a JSON OBJECT carrying an "eventtype" key. A resource
// payload from the poll path is an array, and a single resource object has no
// eventtype — so this cannot swallow real data. Anything it is unsure about is
// left alone and sent.
func isEventNotification(payload []byte) bool {
	trimmed := bytes.TrimSpace(payload)
	// A fast path, not the guard: unmarshalling an array into a map fails
	// below regardless, so a collection is rejected either way.
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return false
	}
	_, ok := obj["eventtype"]
	return ok
}
