package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"

	_ "github.com/lib/pq"

	"github.com/ValueRetail/vrsky/pkg/connectorurl"
	"github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/httpthrottle"
	"github.com/ValueRetail/vrsky/pkg/noderoute"
	"github.com/ValueRetail/vrsky/pkg/oauthcc"
	"github.com/ValueRetail/vrsky/pkg/onenode"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
	"github.com/ValueRetail/vrsky/pkg/sdk"
)

const (
	authBasic  = "basic"
	authOAuth2 = "oauth2"
)

// sapProducer delivers pipeline envelopes into SAP S/4HANA via its OData REST
// API — e.g. creating sales orders (deep insert with to_Item) or posting goods
// movements. It is an SDK Producer: Configure wires deps, Deliver writes one
// envelope. Writes require an SAP CSRF token bound to the session cookie the
// fetch sets, so each delivery runs in a session of its own (sessionClient) and logs it
// off at the end (logoff).
type sapProducer struct {
	sdk.BaseProducer

	db     *sql.DB
	logger *slog.Logger
	// httpClient holds the shared transport, timeout and redirect policy. It
	// has no cookie jar: deliveries go through sessionClient (#682).
	httpClient *http.Client
	// allowPrivate is the operator's dev switch (ALLOW_PRIVATE_UPSTREAMS): it
	// allows http and private addresses, for mock-sap.
	allowPrivate bool
}

// SAPProducerConfig is the per-node configuration (config.sap_s4hana).
type SAPProducerConfig struct {
	Host       string `json:"host"`
	APIBaseURL string `json:"api_base_url"`
	Service    string `json:"service"`    // e.g. API_SALES_ORDER_SRV
	EntitySet  string `json:"entity_set"` // write target, e.g. A_SalesOrder
	SAPClient  string `json:"sap_client"` // optional mandt
	Method     string `json:"method"`     // POST (default) or PATCH

	AuthType     string `json:"auth_type"`     // basic (default) | oauth2
	Username     string `json:"username"`      // basic
	Password     string `json:"password"`      // basic: from password_secret_id
	ClientID     string `json:"client_id"`     // oauth2
	ClientSecret string `json:"client_secret"` // oauth2: from client_secret_secret_id
	TokenURL     string `json:"token_url"`     // oauth2 override
	Scope        string `json:"scope"`         // oauth2 optional
}

type nodeConfig struct {
	Type string             `json:"type"`
	SAP  *SAPProducerConfig `json:"sap_s4hana"`
}

type node struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config"`
}

func (p *sapProducer) Configure(ctx context.Context, res *sdk.Resources) error {
	if res.DB == nil {
		return errors.New("sap-s4hana-producer requires DATABASE_URL (per-connection config lives in the connections table)")
	}
	p.db = res.DB
	p.logger = res.Logger
	p.allowPrivate = safeurl.AllowPrivateFromEnv()
	if p.allowPrivate {
		p.logger.Warn("ALLOW_PRIVATE_UPSTREAMS is on: private and loopback addresses are reachable. Never set this in production.")
	}
	if p.httpClient == nil {
		// host, api_base_url and token_url are tenant config and every request
		// carries the tenant's SAP credential, so the client refuses private,
		// loopback and link-local addresses at dial time and follows no
		// redirects (#678). The OAuth2 token call uses this client too.
		// No cookie jar here: a jar on this client would carry one tenant's
		// SAP session to every connection on the same host (#682).
		p.httpClient = safeurl.NewClient(60*time.Second, p.allowPrivate)
	}
	p.logger.Info("sap-s4hana-producer configured")
	return nil
}

// Deliver writes the envelope payload into SAP S/4HANA. Missing producer
// config is not an error; a non-JSON payload is poison; transient HTTP/network
// and token failures, 429 and 503 are retried. An incomplete node and a
// 401/403 that is not throttling, on the CSRF token fetch or on the write, are
// sdk.DeadLetter: the DLQ at once, for a replay once the node is fixed (#734,
// #827). With oauth2 the token is fetched for each delivery (nothing is cached
// across them), so a 401 was given to a fresh token and there is nothing to
// refresh.
//
// A pipeline with two SAP nodes is sdk.DeadLetter as well, and nothing is
// sent to either (#945). So is an SAP node fed through more than one
// branch (#967).
func (p *sapProducer) Deliver(ctx context.Context, env *envelope.Envelope) error {
	if env.IntegrationID == "" {
		return nil
	}
	cfg, rt, err := p.getConfig(ctx, env.IntegrationID, env.TenantID)
	if err != nil {
		var sev *noderoute.SeveralNodes
		if errors.As(err, &sev) && !sev.Accepts(env) {
			// None of the SAP nodes takes this copy (the source's raw
			// page with a converter in front): acked as with one node, so a
			// replay from the DLQ cannot have the converter convert it again
			// (#945, #965).
			return nil
		}
		if sdk.IsConfigUnavailable(err) || onenode.Refused(err) {
			return err // not acked: retried or dead-lettered
		}
		p.logger.Debug("No SAP S/4HANA producer config", "connection_id", env.IntegrationID, "error", err)
		return nil
	}
	if !rt.Accepts(env) {
		// Not from this node's predecessor: the source's raw page in a
		// pipeline with a converter or filter in front. The copy this
		// node takes follows (#965).
		return nil
	}
	if err := cfg.validate(); err != nil {
		// No retry gets past it, but the message is fine: the DLQ at once, for
		// a replay once the node is fixed (#734, #827).
		return sdk.DeadLetter(fmt.Errorf("sap s/4hana producer config incomplete for connection %s: %w; set it on the node, then retry the message from the DLQ", env.IntegrationID, err))
	}
	// A refused address is a plain error, not Permanent: Permanent acks and
	// drops the message, while a plain error is retried and then dead-lettered
	// with its payload, so it can be replayed once the node is fixed (#678).
	if err := cfg.checkURLs(p.allowPrivate); err != nil {
		return fmt.Errorf("sap s/4hana address refused for connection %s: %w", env.IntegrationID, err)
	}
	if !json.Valid(env.Payload) {
		p.logger.Error("dropping: payload is not valid JSON", "envelope_id", env.ID)
		return sdk.Permanent(errors.New("payload is not valid JSON"))
	}
	hc := p.sessionClient()
	// Whatever the outcome, end the SAP session this delivery opened (#736).
	defer p.logoff(ctx, hc, cfg)
	auth := newAuthorizer(cfg, hc)
	return p.write(ctx, hc, cfg, auth, env.Payload)
}

// logoffTimeout bounds the logoff call. It is best-effort cleanup and must
// not hold up the next delivery.
const logoffTimeout = 5 * time.Second

// sapSessionCookiePrefix starts the name of the security session cookie an
// SAP ABAP system sets (SAP_SESSIONID_<SID>_<client>).
const sapSessionCookiePrefix = "SAP_SESSIONID_"

// logoff ends the SAP security session held in hc's jar by calling the ICF
// logoff service on the service's own origin. SAP keeps a session per
// cookie-less login until its idle timeout, and every delivery opens one
// (#682). It does nothing when the jar holds no SAP session cookie. It is
// best-effort: bounded by logoffTimeout, runs even when ctx is already
// cancelled, logs failures at Debug and never touches the delivery's result.
// The request carries the session cookie only, no credential: a credential
// could open a new session instead of ending this one. It goes through the
// delivery's client, so the safeurl dial check and the no-redirect policy
// apply.
func (p *sapProducer) logoff(ctx context.Context, hc *http.Client, cfg *SAPProducerConfig) {
	target, ok := cfg.logoffURL()
	if !ok || !hasSAPSession(hc.Jar, target) {
		return
	}
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), logoffTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(lctx, http.MethodGet, target, nil)
	if err != nil {
		p.logger.Debug("sap s/4hana logoff not sent", "error", err)
		return
	}
	resp, err := hc.Do(req)
	if err != nil {
		p.logger.Debug("sap s/4hana logoff failed", "error", err)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		// A gateway without the ICF logoff service answers 404.
		p.logger.Debug("sap s/4hana logoff refused", "status", resp.StatusCode)
	}
}

func hasSAPSession(jar http.CookieJar, target string) bool {
	u, err := url.Parse(target)
	if err != nil || jar == nil {
		return false
	}
	for _, c := range jar.Cookies(u) {
		if strings.HasPrefix(c.Name, sapSessionCookiePrefix) {
			return true
		}
	}
	return false
}

// sessionClient returns the client for one delivery: the shared transport
// (safeurl dialer, connection pool), timeout and redirect policy, with a
// cookie jar of its own. SAP binds the CSRF token to the session cookie the
// fetch sets, so the fetch and the write must share a jar; nothing else may.
// A jar shared by all deliveries keys cookies by host only, and connection B
// would send connection A's SAP session, which can run B's write as A's SAP
// user (#682). The jar is dropped when the delivery returns.
func (p *sapProducer) sessionClient() *http.Client {
	jar, _ := cookiejar.New(nil) // never fails with nil options
	hc := *p.httpClient
	hc.Jar = jar
	return &hc
}

// write fetches a CSRF token then POSTs/PATCHes the payload. A 403 with
// "x-csrf-token: Required" means the token/session expired — re-fetch once.
// hc is the delivery's session client (sessionClient).
func (p *sapProducer) write(ctx context.Context, hc *http.Client, cfg *SAPProducerConfig, auth authorizer, payload []byte) error {
	token, err := p.fetchCSRF(ctx, hc, cfg, auth)
	if err != nil {
		return p.requestErr("fetch csrf token", err)
	}
	resp, body, err := p.send(ctx, hc, cfg, auth, token, payload)
	if err != nil {
		return p.requestErr("sap s/4hana request", err)
	}
	if resp.StatusCode == http.StatusForbidden && strings.EqualFold(resp.Header.Get("X-CSRF-Token"), "Required") {
		token, err = p.fetchCSRF(ctx, hc, cfg, auth)
		if err != nil {
			return p.requestErr("re-fetch csrf token", err)
		}
		resp, body, err = p.send(ctx, hc, cfg, auth, token, payload)
		if err != nil {
			return p.requestErr("sap s/4hana request", err)
		}
	}

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		p.logger.Info("Delivered to SAP S/4HANA", "service", cfg.Service, "entity_set", cfg.EntitySet, "status", resp.StatusCode)
		return nil
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode == http.StatusServiceUnavailable:
		return sdk.RateLimited(fmt.Errorf("sap s/4hana %d: %s", resp.StatusCode, snippet(body)), 5*time.Second)
	case resp.StatusCode == http.StatusForbidden && strings.EqualFold(resp.Header.Get("X-CSRF-Token"), "Required"):
		// Still asking for a CSRF token after the re-fetch above, though the
		// fetch with the same credential just worked: not the credential. The
		// usual cause is app servers behind a web dispatcher or load balancer
		// without session affinity, where the fetch and the write land on
		// different servers. A retry opens a new session and usually gets
		// through, so it is retried, then the DLQ (review of #827).
		return sdk.Retriable(errors.New("sap s/4hana 403: CSRF token still required after a re-fetch; check session affinity in front of the SAP servers if this keeps happening"))
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return credentialErr("sap s/4hana", resp, body, snippet(body))
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return sdk.Permanent(fmt.Errorf("sap s/4hana %d: %s", resp.StatusCode, snippet(body)))
	default:
		return sdk.Retriable(fmt.Errorf("sap s/4hana %d: %s", resp.StatusCode, snippet(body)))
	}
}

// credentialErr classifies a 401 or 403 from SAP. One that says the target is
// throttling passes, so it is retried after the wait it asks for. Any other is
// the node's user or client, or its authorizations in SAP: no retry gets past
// it, but the message is fine, so it goes to the DLQ at once for a replay once
// the node is fixed (#734, #827). detail ends the error text.
func credentialErr(what string, resp *http.Response, body []byte, detail string) error {
	if wait, ok := httpthrottle.Credential(resp.StatusCode, resp.Header, body, time.Now()); ok {
		return sdk.RateLimited(fmt.Errorf("%s %d: the target is throttling", what, resp.StatusCode), wait)
	}
	return sdk.DeadLetter(fmt.Errorf("%s auth %d: %s; check the node's credential and its authorizations in SAP, then retry the message from the DLQ", what, resp.StatusCode, detail))
}

// requestErr marks a failed request Retriable. An error already marked
// DeadLetter or RateLimited keeps that mark: Retriable does not override it.
// A dial refusal names the address a host name resolved to, which is internal
// detail and would reach the tenant through the message's last error (the DLQ
// view): it is logged in full and returned without the address (#678).
func (p *sapProducer) requestErr(step string, err error) error {
	if errors.Is(err, safeurl.ErrBlockedAddress) {
		if p.logger != nil {
			p.logger.Warn("sap s/4hana target refused at dial", "step", step, "error", err)
		}
		return sdk.Retriable(fmt.Errorf("sap s/4hana: %w", safeurl.ErrBlockedAddress))
	}
	return sdk.Retriable(fmt.Errorf("%s: %w", step, err))
}

// fetchCSRF does a GET with "X-CSRF-Token: Fetch"; the response header carries
// the token and Set-Cookie carries the session cookie (stored in hc's jar,
// which belongs to this delivery).
func (p *sapProducer) fetchCSRF(ctx context.Context, hc *http.Client, cfg *SAPProducerConfig, auth authorizer) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.csrfURL(), nil)
	if err != nil {
		return "", err
	}
	if err := auth.apply(ctx, req); err != nil {
		return "", err
	}
	req.Header.Set("X-CSRF-Token", "Fetch")
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		// A wrong password or client shows up here first. The body of SAP's
		// logon page says nothing useful, so the error carries the status only.
		return "", credentialErr("csrf fetch", resp, body, resp.Status)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("csrf fetch %s", resp.Status)
	}
	token := resp.Header.Get("X-CSRF-Token")
	if token == "" {
		return "", errors.New("no X-CSRF-Token in response")
	}
	return token, nil
}

func (p *sapProducer) send(ctx context.Context, hc *http.Client, cfg *SAPProducerConfig, auth authorizer, token string, payload []byte) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, cfg.effectiveMethod(), cfg.entityURL(), bytes.NewReader(payload))
	if err != nil {
		return nil, nil, err
	}
	if err := auth.apply(ctx, req); err != nil {
		return nil, nil, err
	}
	req.Header.Set("X-CSRF-Token", token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if cfg.effectiveMethod() == http.MethodPatch {
		req.Header.Set("If-Match", "*")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, nil, err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	return resp, body, nil
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

// --- auth (basic or OAuth2 client-credentials) ---

type authorizer interface {
	apply(ctx context.Context, req *http.Request) error
}

type basicAuth struct{ header string }

func (b basicAuth) apply(_ context.Context, req *http.Request) error {
	req.Header.Set("Authorization", b.header)
	return nil
}

type bearerAuth struct{ tok *oauthcc.Client }

func (o bearerAuth) apply(ctx context.Context, req *http.Request) error {
	access, err := o.tok.Token(ctx)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	return nil
}

func newAuthorizer(cfg *SAPProducerConfig, hc *http.Client) authorizer {
	if cfg.effectiveAuthType() == authOAuth2 {
		tok := oauthcc.New(cfg.effectiveTokenURL(), cfg.ClientID, cfg.ClientSecret, cfg.Scope).WithHTTPClient(hc)
		return bearerAuth{tok: tok}
	}
	creds := base64.StdEncoding.EncodeToString([]byte(cfg.Username + ":" + cfg.Password))
	return basicAuth{header: "Basic " + creds}
}

// --- config helpers ---

func (cfg *SAPProducerConfig) effectiveAuthType() string {
	if strings.ToLower(strings.TrimSpace(cfg.AuthType)) == authOAuth2 {
		return authOAuth2
	}
	return authBasic
}

func (cfg *SAPProducerConfig) effectiveMethod() string {
	if m := strings.ToUpper(strings.TrimSpace(cfg.Method)); m == http.MethodPatch || m == http.MethodPost {
		return m
	}
	return http.MethodPost
}

func (cfg *SAPProducerConfig) effectiveTokenURL() string {
	if cfg.TokenURL != "" {
		return cfg.TokenURL
	}
	return fmt.Sprintf("https://%s/sap/bc/sec/oauth2/token", cfg.Host)
}

func (cfg *SAPProducerConfig) serviceRoot() string {
	if cfg.APIBaseURL != "" {
		return strings.TrimRight(cfg.APIBaseURL, "/")
	}
	return fmt.Sprintf("https://%s/sap/opu/odata/sap/%s", cfg.Host, cfg.Service)
}

// logoffURL is SAP's standard ICF logoff service on the origin (scheme and
// host) of the service root, so it can only reach the host the writes go to.
func (cfg *SAPProducerConfig) logoffURL() (string, bool) {
	u, err := url.Parse(cfg.serviceRoot())
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", false
	}
	out := url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/sap/public/bc/icf/logoff"}
	if cfg.SAPClient != "" {
		out.RawQuery = "sap-client=" + url.QueryEscape(cfg.SAPClient)
	}
	return out.String(), true
}

func (cfg *SAPProducerConfig) csrfURL() string {
	u := cfg.serviceRoot() + "/"
	if cfg.SAPClient != "" {
		u += "?sap-client=" + url.QueryEscape(cfg.SAPClient)
	}
	return u
}

func (cfg *SAPProducerConfig) entityURL() string {
	u := cfg.serviceRoot() + "/" + strings.Trim(cfg.EntitySet, "/")
	if cfg.SAPClient != "" {
		u += "?sap-client=" + url.QueryEscape(cfg.SAPClient)
	}
	return u
}

// checkURLs refuses a service root or token URL the connector must not call:
// they come from tenant config and carry the tenant's credential (#678). The
// dial-time check in the HTTP client is the enforcement; this gives an early,
// readable error. allowPrivate is the operator's dev switch. The rule lives
// in pkg/connectorurl, shared with the management API (#708).
func (cfg *SAPProducerConfig) checkURLs(allowPrivate bool) error {
	return connectorurl.SAP(connectorurl.SAPConfig{
		Host: cfg.Host, Service: cfg.Service, APIBaseURL: cfg.APIBaseURL,
		TokenURL: cfg.TokenURL, AuthType: cfg.AuthType,
	}, allowPrivate)
}

func (cfg *SAPProducerConfig) validate() error {
	if cfg.APIBaseURL == "" && (cfg.Host == "" || cfg.Service == "") {
		return errors.New("need host + service (or api_base_url)")
	}
	if cfg.EntitySet == "" {
		return errors.New("need entity_set")
	}
	if cfg.effectiveAuthType() == authOAuth2 {
		if cfg.ClientID == "" || cfg.ClientSecret == "" {
			return errors.New("oauth2 auth needs client_id + client_secret (from client_secret_secret_id)")
		}
	} else if cfg.Username == "" || cfg.Password == "" {
		return errors.New("basic auth needs username + password (from password_secret_id)")
	}
	return nil
}

// --- DB ---

// getConfig loads the connection, resolves *_secret_id references, and extracts
// its SAP S/4HANA producer node config.
// lint:tenant-ok — lookup is scoped by (id, tenant_id).
func (p *sapProducer) getConfig(ctx context.Context, connectionID, tenantID string) (*SAPProducerConfig, noderoute.Route, error) {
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
		if err := json.Unmarshal(n.Config, &nc); err != nil || nc.Type != "sap_s4hana" || nc.SAP == nil {
			continue
		}
		mine = append(mine, n)
		ids = append(ids, n.ID)
	}
	if len(mine) == 0 {
		return nil, noderoute.Route{}, errors.New("no sap_s4hana producer node found")
	}
	// One SAP node per pipeline: a second one would get nothing, and a
	// fan-out could write twice on redelivery. The DLQ at once, nothing
	// sent (#945).
	if err := onenode.Several("sap_s4hana", ids); err != nil {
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
	if err := noderoute.Merged("sap_s4hana", n.ID, g); err != nil {
		return nil, noderoute.Route{}, sdk.DeadLetter(err)
	}
	resolved, rerr := crypto.ResolveNodeSecrets(ctx, crypto.NewSQLSecretReader(p.db), tenantID, n.Config)
	if rerr != nil {
		return nil, noderoute.Route{}, sdk.ConfigUnavailable(fmt.Errorf("resolve secrets: %w", rerr))
	}
	var nc nodeConfig
	if err := json.Unmarshal(resolved, &nc); err != nil || nc.SAP == nil {
		return nil, noderoute.Route{}, errors.New("no sap_s4hana producer node found")
	}
	return nc.SAP, g.To(n.ID), nil
}

// ServesConnection reports whether this connection has a SAP destination —
// mirroring Deliver's own "no config -> not ours" semantics — so the SDK can
// ack foreign connections before rehydrating large payloads (sdk.ConnectionScoped).
func (p *sapProducer) ServesConnection(ctx context.Context, tenantID, connectionID string) bool {
	if connectionID == "" {
		return false
	}
	_, _, err := p.getConfig(ctx, connectionID, tenantID)
	// A failed read answers true so Deliver runs and returns it (#704), and so
	// does a second SAP node or a node fed through two
	// branches, which Deliver dead-letters (#945, #967).
	return err == nil || sdk.IsConfigUnavailable(err) || onenode.Refused(err)
}
