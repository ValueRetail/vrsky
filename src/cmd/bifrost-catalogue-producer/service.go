package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "github.com/lib/pq"

	"github.com/ValueRetail/vrsky/pkg/connectorurl"
	"github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
	"github.com/ValueRetail/vrsky/pkg/sdk"
)

const (
	modeFull  = "full"
	modeDelta = "delta"

	defaultBatchSize = 1000
	maxBatchSize     = 10000
	// maxBatchBytes splits a batch before its request body gets near
	// catalogue-api's 32 MiB body limit, whatever batch_size says.
	maxBatchBytes = 4 << 20

	// deliveryTimeout bounds one whole import. The runner sends in-progress
	// heartbeats during a long delivery, so this is a ceiling for a stuck
	// Bifrost, not the expected duration.
	deliveryTimeout = 20 * time.Minute
	// abortTimeout bounds the DELETE after a failure.
	abortTimeout = 10 * time.Second
	// requestTimeout bounds one request to Bifrost.
	requestTimeout = 60 * time.Second
)

// catalogueProducer delivers pipeline envelopes to Bifrost's catalogue-api.
type catalogueProducer struct {
	sdk.BaseProducer

	db         *sql.DB
	logger     *slog.Logger
	httpClient *http.Client

	// allowPrivate is the operator's dev switch (ALLOW_PRIVATE_UPSTREAMS): it
	// lets base_url be http or a private address, for a local Bifrost. Off in
	// production; a tenant cannot set it.
	allowPrivate bool

	// lanes keeps each report node's lane (#898): Postgres in production.
	// clock and gapWait are the lane's time and how long a report waits for
	// the one before it; tests set them.
	lanes   laneStore
	clock   func() time.Time
	gapWait time.Duration
}

// CatalogueConfig is the per-node configuration (config.bifrost_catalogue).
// The token is stored as token_secret_id and resolved at delivery time.
type CatalogueConfig struct {
	// BaseURL is the catalogue-api origin, e.g. https://catalogue.example.com.
	BaseURL string `json:"base_url"`
	// Token is the tenant's bearer credential, with permission
	// catalogue.import.
	Token string `json:"token"`
	// TenantID is sent as X-Tenant-Id. Optional: Bifrost takes the tenant
	// from the credential, and rejects a header that disagrees.
	TenantID string `json:"tenant_id"`
	// Mode is "delta" (default: the items are upserted) or "full" (the items
	// are the whole catalogue and replace it).
	Mode string `json:"mode"`
	// BatchSize is the items per request, 1..10000, default 1000.
	BatchSize int `json:"batch_size"`
	// AllowShrinkReason overrides Bifrost's shrink guard for every import of
	// this node, and is recorded there with the reason. Leave it empty: the
	// guard is what stops a failed export from emptying the tills.
	AllowShrinkReason string `json:"allow_shrink_reason"`
}

type node struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config"`
}

// boundNode is a destination node with its place in the pipeline.
type boundNode struct {
	id  string
	cfg *CatalogueConfig
	rt  route
	// plainToken: the node holds the token in the clear (token, not
	// token_secret_id). badBlock: the settings block does not parse.
	plainToken bool
	badBlock   error
}

// Configure wires dependencies. Called once before Deliver.
func (p *catalogueProducer) Configure(ctx context.Context, res *sdk.Resources) error {
	if res.DB == nil {
		return errors.New("bifrost-catalogue-producer requires DATABASE_URL (per-connection config lives in the connections table)")
	}
	p.db = res.DB
	p.logger = res.Logger
	p.allowPrivate = safeurl.AllowPrivateFromEnv()
	if p.allowPrivate {
		p.logger.Warn("ALLOW_PRIVATE_UPSTREAMS is on: private and loopback addresses are reachable. Never set this in production.")
	}
	if p.httpClient == nil {
		// base_url is tenant config and every request carries the tenant's
		// token: the client refuses private, loopback and link-local
		// addresses at dial time and never follows a redirect, which would
		// forward the token.
		p.httpClient = safeurl.NewClient(requestTimeout, p.allowPrivate)
	}
	if p.lanes == nil {
		p.lanes = pgLanes{db: p.db}
	}
	if p.clock == nil {
		p.clock = time.Now
	}
	if p.gapWait <= 0 {
		p.gapWait = defaultGapWait
	}
	// At 0 from the start, so the alert's increase() sees the first 409.
	reportConflicts.WithLabelValues(workerName)
	p.logger.Info("bifrost-catalogue-producer configured")
	return nil
}

// Deliver runs one staged import per Bifrost node of the connection, with the
// envelope's items. A failure leaves nothing behind in Bifrost (the import is
// abandoned) and is returned as the SDK's retry signal, so a redelivery starts
// a new import from the same items.
//
// Redelivery is safe whatever happened to the last attempt, including a crash
// between commit and ack: a full import of the same list replaces the
// catalogue with the same list, a delta upserts the same rows.
//
// A message for a Retailhero catalogue report node (#898) is a Bifrost report
// and goes to Retailhero instead (report.go). The two never share a message: a
// message that reaches both kinds of node is a catalogue delivery, so a report
// can never change whether a catalogue delivery succeeded.
func (p *catalogueProducer) Deliver(ctx context.Context, env *envelope.Envelope) error {
	if env.IntegrationID == "" {
		return nil
	}
	nodes, err := p.getNodes(ctx, env.IntegrationID, env.TenantID)
	if err != nil {
		if sdk.IsConfigUnavailable(err) {
			return err // not acked: retried, then the DLQ
		}
		p.logger.Debug("No Bifrost catalogue producer config", "connection_id", env.IntegrationID, "error", err)
		return nil
	}

	var eligible []boundNode
	for _, n := range nodes.catalogue {
		if n.rt.accepts(env) {
			eligible = append(eligible, n)
		}
	}
	var reports []reportNode
	for _, n := range nodes.reports {
		if n.rt.accepts(env) {
			reports = append(reports, n)
		}
	}
	if len(eligible) == 0 {
		if len(reports) == 0 {
			return nil
		}
		return p.deliverReports(ctx, env, reports)
	}
	if len(reports) > 0 {
		p.logger.Error("a message reaches both a Bifrost catalogue node and a Retailhero report node; it is delivered to the catalogue only. Give the report node its own source.",
			"tenant_id", env.TenantID, "connection_id", env.IntegrationID, "envelope_id", env.ID)
	}
	return p.deliverCatalogue(ctx, env, eligible)
}

// deliverCatalogue runs the import for every eligible catalogue node.
func (p *catalogueProducer) deliverCatalogue(ctx context.Context, env *envelope.Envelope, eligible []boundNode) error {

	// A node with a setting missing is node config, not a bad message: it is
	// retried and kept in the DLQ for a replay once fixed (#734).
	for _, n := range eligible {
		err := n.badBlock
		switch {
		case err != nil:
		case n.plainToken:
			err = errors.New("token is stored in plaintext on the node; store it as a secret (token_secret_id)")
		default:
			err = p.validate(n.cfg)
		}
		if err != nil {
			return sdk.Retriable(fmt.Errorf("bifrost catalogue node %s of connection %s: %w", n.id, env.IntegrationID, err))
		}
	}

	// The sequence is the same for every node: it belongs to the message.
	seq, serr := parseSequence(env.Payload)
	if serr != nil {
		p.logger.Error("dropping: the payload's sequence cannot be used",
			"tenant_id", env.TenantID, "connection_id", env.IntegrationID, "envelope_id", env.ID, "error", serr)
		return sdk.Permanent(serr)
	}

	var failed, permanent []error
	for _, n := range eligible {
		items, perr := parseItems(env.Payload, n.cfg.mode())
		if perr != nil {
			p.logger.Error("dropping: payload is not a list of catalogue items", "envelope_id", env.ID, "node_id", n.id, "error", perr)
			permanent = append(permanent, fmt.Errorf("node %s: %w", n.id, perr))
			continue
		}
		if err := p.runImport(ctx, env, n, items, seq); err != nil {
			if sdk.IsPermanent(err) {
				permanent = append(permanent, fmt.Errorf("node %s: %w", n.id, err))
			} else {
				failed = append(failed, fmt.Errorf("node %s: %w", n.id, err))
			}
		}
	}
	switch {
	case len(failed) > 0:
		// A retry runs the nodes that took it again; that is harmless, each
		// import is idempotent. What retrying cannot fix rides along as text
		// only: a Permanent inside the join would make the SDK drop the
		// message, whatever else failed.
		for _, e := range permanent {
			failed = append(failed, errors.New(e.Error()))
		}
		return sdk.Retriable(errors.Join(failed...))
	case len(permanent) > 0:
		return sdk.Permanent(errors.Join(permanent...))
	}
	return nil
}

// validate checks the node's settings.
func (p *catalogueProducer) validate(c *CatalogueConfig) error {
	if strings.TrimSpace(c.Token) == "" {
		return errors.New("no token")
	}
	// The management API runs the same check when the connection starts.
	if err := connectorurl.BifrostCatalogue(c.BaseURL, p.allowPrivate); err != nil {
		return err
	}
	switch m := strings.ToLower(strings.TrimSpace(c.Mode)); m {
	case "", modeFull, modeDelta:
	default:
		return fmt.Errorf("mode %q is not %q or %q", c.Mode, modeFull, modeDelta)
	}
	if c.BatchSize < 0 || c.BatchSize > maxBatchSize {
		return fmt.Errorf("batch_size %d is outside 1..%d", c.BatchSize, maxBatchSize)
	}
	if c.AllowShrinkReason != "" && strings.TrimSpace(c.AllowShrinkReason) == "" {
		return errors.New("allow_shrink_reason is blank; give a reason or leave it out")
	}
	return nil
}

func (c *CatalogueConfig) mode() string {
	if strings.EqualFold(strings.TrimSpace(c.Mode), modeFull) {
		return modeFull
	}
	return modeDelta
}

func (c *CatalogueConfig) batchSize() int {
	if c.BatchSize <= 0 {
		return defaultBatchSize
	}
	return c.BatchSize
}

// runImport is the staged import for one node: begin, items in batches,
// commit. Any failure after begin abandons the import, so Bifrost never holds
// a half-filled one for longer than it takes the DELETE to arrive (and an
// hour at most if that fails). There is no retry of a single request here: the
// whole import is retried by redelivery, from a fresh begin.
//
// seq, when set, is sent on begin. Bifrost then refuses the commit with 409 if
// the tenant already has an import with that sequence or a higher one. That
// delivery is older than what the tills have, or it is a redelivery of one
// that already landed, so it is dropped: logged and acked, not retried.
func (p *catalogueProducer) runImport(ctx context.Context, env *envelope.Envelope, n boundNode, items []json.RawMessage, seq *uint64) (err error) {
	ctx, cancel := context.WithTimeout(ctx, deliveryTimeout)
	defer cancel()

	c := &bifrostClient{
		http:     p.httpClient,
		logger:   p.logger.With("tenant_id", env.TenantID, "connection_id", env.IntegrationID, "envelope_id", env.ID, "node_id", n.id),
		baseURL:  strings.TrimRight(strings.TrimSpace(n.cfg.BaseURL), "/"),
		token:    n.cfg.Token,
		tenantID: strings.TrimSpace(n.cfg.TenantID),
	}
	mode := n.cfg.mode()

	importID, err := c.begin(ctx, mode, strings.TrimSpace(n.cfg.AllowShrinkReason), seq)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			c.abort(ctx, importID)
		}
	}()

	sent := 0
	batches := splitBatches(items, n.cfg.batchSize(), maxBatchBytes)
	for i, batch := range batches {
		// The key is stable per envelope and position, so a resend of the
		// same batch inside this import is recognised by Bifrost.
		key := fmt.Sprintf("%s-%d", env.ID, i+1)
		sent += len(batch)
		if err = c.addItems(ctx, importID, key, batch, sent); err != nil {
			return fmt.Errorf("batch %d of %d: %w", i+1, len(batches), err)
		}
	}

	rep, err := c.commit(ctx, importID)
	if errors.Is(err, errSuperseded) && seq == nil {
		// A 409 without a sequence is not Bifrost's ordering guard (a proxy,
		// or an API change): refused, like any other 4xx.
		return sdk.Permanent(err)
	}
	if errors.Is(err, errSuperseded) {
		// Bifrost has taken the import out already; nothing to abort. In
		// full mode a newer full list is live, so nothing is lost. In delta
		// mode this delivery's rows are lost if the newer imports did not
		// carry the same articles (the guard is per tenant, not per
		// article), so it is logged as an error to alert on.
		msg := "Bifrost already has this import or a newer one; dropped the delivery"
		attrs := []any{"mode", mode, "import_id", importID, "sequence", *seq, "items", len(items), "reason", err.Error()}
		if mode == modeDelta {
			c.logger.Error(msg+"; its rows reach the tills only if a later import carries them", attrs...)
		} else {
			c.logger.Warn(msg, attrs...)
		}
		return nil
	}
	if err != nil {
		return err
	}
	c.logger.Info("Delivered catalogue to Bifrost", "mode", mode, "import_id", importID, "items", len(items),
		"batches", len(batches), "applied", rep.Applied, "catalogue_size", rep.CatalogueSize, "rejected", rep.Rejected)
	if rep.Rejected > 0 {
		// Bifrost accepts an import with some bad rows and says which. They
		// are not retried: the same rows are refused again.
		shown := rep.Errors
		if len(shown) > 10 {
			shown = shown[:10]
		}
		for _, e := range shown {
			c.logger.Warn("Bifrost rejected a catalogue row", "row", e.Row, "article_no", e.ArticleNo, "reason", c.reason([]byte(e.Error)))
		}
	}
	return nil
}

// parseItems reads the payload as the list of catalogue items to deliver: a
// JSON array of objects, or an object {"items": [...]}. In delta mode a single
// object is one item. In full mode it is refused: the payload is the whole
// catalogue, and a lone object is a source that emits one message per article,
// where every message would replace the catalogue with one article. The items
// are passed on as they are, so prices stay the strings the source wrote.
// An empty list is refused too: nothing is worth an import.
func parseItems(payload []byte, mode string) ([]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil, errors.New("payload is not valid JSON")
	}
	var items []json.RawMessage
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, fmt.Errorf("payload is not a list of items: %w", err)
		}
	case '{':
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return nil, fmt.Errorf("payload is not an item: %w", err)
		}
		if raw, ok := obj["items"]; ok {
			if err := json.Unmarshal(raw, &items); err != nil {
				return nil, errors.New(`"items" is not a list`)
			}
		} else if mode == modeFull {
			return nil, errors.New(`full mode needs the whole catalogue as a list or {"items": [...]}; a single item would replace the catalogue with one article`)
		} else {
			items = []json.RawMessage{trimmed}
		}
	default:
		return nil, errors.New("payload is neither a list nor an object")
	}
	if len(items) == 0 {
		return nil, errors.New("payload holds no items")
	}
	for i, it := range items {
		if t := bytes.TrimSpace(it); len(t) == 0 || t[0] != '{' {
			return nil, fmt.Errorf("item %d is not an object", i+1)
		}
	}
	return items, nil
}

// parseSequence reads the optional "sequence" beside "items" in an object
// payload ({"items": [...], "sequence": ...}). It is either a whole number from
// 1, sent as it is, or an RFC 3339 timestamp, sent as its Unix time in
// milliseconds: the source event's own time, which a converter can copy but
// not convert. Absent or null means the import is sent without one, as before.
// A list payload, or a single-item object in delta mode, has no sequence.
func parseSequence(payload []byte) (*uint64, error) {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, nil
	}
	// Exact keys, as parseItems reads them (a struct would also take
	// "Sequence" or "ITEMS").
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, nil // parseItems reports what is wrong with the payload
	}
	raw := bytes.TrimSpace(obj["sequence"])
	if _, hasItems := obj["items"]; !hasItems || len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	switch raw[0] {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, errors.New(`"sequence" is not a valid string`)
		}
		t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(s))
		if err != nil {
			return nil, errors.New(`"sequence" is a string but not an RFC 3339 timestamp`)
		}
		ms := t.UnixMilli()
		if ms < 1 {
			return nil, errors.New(`"sequence" is a timestamp not after 1970-01-01T00:00:00Z`)
		}
		v := uint64(ms)
		return &v, nil
	default:
		for _, b := range raw {
			if b < '0' || b > '9' {
				return nil, errors.New(`"sequence" is neither a whole number nor an RFC 3339 timestamp`)
			}
		}
		v, err := strconv.ParseUint(string(raw), 10, 64)
		if err != nil {
			return nil, errors.New(`"sequence" is too large for a whole number`)
		}
		if v < 1 {
			return nil, errors.New(`"sequence" must be 1 or more`)
		}
		return &v, nil
	}
}

// splitBatches cuts items into runs of at most size items and, roughly,
// maxBytes of JSON. An item bigger than maxBytes is a batch of its own.
func splitBatches(items []json.RawMessage, size, maxBytes int) [][]json.RawMessage {
	var out [][]json.RawMessage
	var cur []json.RawMessage
	curBytes := 0
	for _, it := range items {
		if len(cur) > 0 && (len(cur) >= size || curBytes+len(it) > maxBytes) {
			out = append(out, cur)
			cur, curBytes = nil, 0
		}
		cur = append(cur, it)
		curBytes += len(it) + 1
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// connNodes are a connection's nodes this worker serves.
type connNodes struct {
	catalogue []boundNode
	reports   []reportNode
}

// getNodes loads the connection and returns its Bifrost catalogue nodes and
// its Retailhero report nodes, with their token resolved. No such node is an
// error that is not ErrConfigUnavailable: the envelope is not for us.
// lint:tenant-ok — lookup is scoped by (id, tenant_id).
func (p *catalogueProducer) getNodes(ctx context.Context, connectionID, tenantID string) (*connNodes, error) {
	var nodesJSON json.RawMessage
	var edgesJSON []byte
	if err := p.db.QueryRowContext(ctx,
		`SELECT nodes, edges FROM connections WHERE id = $1 AND tenant_id = $2`,
		connectionID, tenantID,
	).Scan(&nodesJSON, &edgesJSON); err != nil {
		return nil, sdk.ConfigReadError(err)
	}
	var nodes []node
	if err := json.Unmarshal(nodesJSON, &nodes); err != nil {
		return nil, fmt.Errorf("parse nodes: %w", err)
	}
	reader := crypto.NewSQLSecretReader(p.db)
	out := &connNodes{}
	for _, n := range nodes {
		if n.Type != "producer" {
			continue
		}
		// Find our nodes before resolving secrets: an unreadable secret on
		// another connector's node is not a reason to hold this message.
		var nc struct {
			Type    string          `json:"type"`
			Bifrost json.RawMessage `json:"bifrost_catalogue"`
			Report  json.RawMessage `json:"retailhero_catalogue_report"`
		}
		if err := json.Unmarshal(n.Config, &nc); err != nil {
			continue
		}
		switch nc.Type {
		case "bifrost_catalogue":
			cfg := &CatalogueConfig{}
			bn := boundNode{id: n.ID, cfg: cfg, rt: routeTo(n.ID, nodes, edgesJSON)}
			token, err := readNodeBlock(ctx, reader, tenantID, nc.Bifrost, cfg, &bn.plainToken, &bn.badBlock)
			if err != nil {
				return nil, err
			}
			if token != "" {
				cfg.Token = token
			}
			out.catalogue = append(out.catalogue, bn)
		case reportNodeType:
			cfg := &ReportConfig{}
			rn := reportNode{id: n.ID, cfg: cfg, rt: routeTo(n.ID, nodes, edgesJSON)}
			token, err := readNodeBlock(ctx, reader, tenantID, nc.Report, cfg, &rn.plainToken, &rn.badBlock)
			if err != nil {
				// Held on the report node alone (retried, then the DLQ for a
				// report): a report node's secret must not hold the
				// connection's catalogue deliveries.
				rn.badBlock = err
			}
			if token != "" {
				cfg.Token = token
			}
			out.reports = append(out.reports, rn)
		}
	}
	if len(out.catalogue) == 0 && len(out.reports) == 0 {
		return nil, errors.New("no bifrost catalogue producer node found")
	}
	return out, nil
}

// readNodeBlock decodes a node's settings block into cfg and returns its
// token, resolved from token_secret_id. It sets plain when the block holds a
// token in the clear and bad when the block can't be used; the error is a
// failed secret read (ErrConfigUnavailable), which holds the message.
//
// Only token_secret_id is resolved, by id, and nothing else in the block goes
// near the secrets table. Other settings can come back in an error text
// ("mode %q is not …"), a header (tenant_id) or Bifrost's audit
// (allow_shrink_reason), and secrets are write-only. crypto.ResolveNodeSecrets
// now applies the same rule to every connector (#853); this one keeps its own,
// stricter reading.
func readNodeBlock(ctx context.Context, reader crypto.SecretReader, tenantID string, block json.RawMessage, cfg any, plain *bool, bad *error) (string, error) {
	if len(block) == 0 || string(block) == "null" {
		return "", nil
	}
	*plain = hasPlaintextToken(block)
	secretID, err := readBlock(block, cfg)
	switch {
	case err != nil:
		*bad = err
	case secretID != "":
		token, rerr := resolveToken(ctx, reader, tenantID, secretID)
		if rerr != nil {
			return "", sdk.ConfigUnavailable(fmt.Errorf("resolve token_secret_id: %w", rerr))
		}
		return token, nil
	}
	return "", nil
}

// ServesConnection reports whether this connection has a Bifrost catalogue
// destination, mirroring Deliver's own "no config -> not ours" semantics so
// the SDK can ack foreign connections before rehydrating large payloads
// (sdk.ConnectionScoped).
func (p *catalogueProducer) ServesConnection(ctx context.Context, tenantID, connectionID string) bool {
	if connectionID == "" {
		return false
	}
	_, err := p.getNodes(ctx, connectionID, tenantID)
	// A failed read answers true so Deliver runs and returns it (#704).
	return err == nil || sdk.IsConfigUnavailable(err)
}

// route is where the destination node sits in its pipeline: which node's
// output it takes. Every node of a pipeline publishes on the same subject, so
// with a converter in front of this destination it receives the source's raw
// page as well as the converter's result, and must take only the latter
// (#435). Same rule as the other producers.
type route struct {
	predecessorID  string
	predIsConsumer bool
}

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

// hasPlaintextToken reports a token stored in the clear in the node's block,
// before secrets are resolved. The builder mints it into the secrets vault on
// deploy (token_secret_id); a config written some other way with the value
// inline is refused rather than used.
func hasPlaintextToken(block json.RawMessage) bool {
	var raw map[string]json.RawMessage
	if json.Unmarshal(block, &raw) != nil {
		return false
	}
	var s string
	return json.Unmarshal(raw["token"], &s) == nil && s != ""
}

// readBlock decodes the node's settings block into cfg as it is stored, with
// nothing resolved, and returns token_secret_id. A {secret:<id>} placeholder
// anywhere in the block is refused: only token_secret_id is resolved, so the
// placeholder would otherwise go to Bifrost as written. The error names the
// setting, never its value.
func readBlock(block json.RawMessage, cfg any) (string, error) {
	var generic any
	if err := json.Unmarshal(block, &generic); err != nil {
		return "", fmt.Errorf("settings cannot be read: %w", err)
	}
	if path := placeholderPath(generic, ""); path != "" {
		return "", fmt.Errorf("setting %s holds a {secret:…} placeholder; this connector resolves only token_secret_id", path)
	}
	if err := json.Unmarshal(block, cfg); err != nil {
		return "", fmt.Errorf("settings cannot be read: %w", err)
	}
	var ref struct {
		TokenSecretID *string `json:"token_secret_id"`
	}
	if err := json.Unmarshal(block, &ref); err != nil {
		return "", errors.New("settings cannot be read: token_secret_id must be a string")
	}
	if ref.TokenSecretID == nil {
		return "", nil
	}
	return *ref.TokenSecretID, nil
}

// placeholderPath returns the path of the first string in v (keys in sorted
// order) that holds a {secret: placeholder, or "" when there is none.
func placeholderPath(v any, path string) string {
	switch t := v.(type) {
	case string:
		if strings.Contains(t, "{secret:") {
			if path == "" {
				return "(block)"
			}
			return path
		}
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := k
			if path != "" {
				p = path + "." + k
			}
			if found := placeholderPath(t[k], p); found != "" {
				return found
			}
		}
	case []any:
		for i, e := range t {
			if found := placeholderPath(e, fmt.Sprintf("%s[%d]", path, i)); found != "" {
				return found
			}
		}
	}
	return ""
}

// resolveToken reads the tenant's secret by id (the reader filters by
// tenant) and decrypts it.
func resolveToken(ctx context.Context, reader crypto.SecretReader, tenantID, id string) (string, error) {
	ct, err := reader.GetCiphertext(ctx, tenantID, id)
	if err != nil {
		return "", err
	}
	key, err := crypto.Key()
	if err != nil {
		return "", err
	}
	return crypto.Decrypt(ct, key)
}
