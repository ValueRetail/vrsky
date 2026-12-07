package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	_ "github.com/lib/pq"
	"github.com/nats-io/nats.go"

	"github.com/ValueRetail/vrsky/pkg/checkpoint"
	"github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/oauthcc"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
	"github.com/ValueRetail/vrsky/pkg/sdk"
)

const (
	defaultScope       = "https://api.businesscentral.dynamics.com/.default"
	defaultAPIHost     = "https://api.businesscentral.dynamics.com"
	defaultEnvironment = "Production"
	defaultEntity      = "items"

	// BC's own last-modified field on the v2.0 API entities. Overridable
	// because a custom API page may expose a differently named one.
	defaultCursorField = "lastModifiedDateTime"

	// maxCursorSkew is how far ahead of now a record's cursor may be before
	// the consumer logs it at Warn as a likely bad stamp (#591). It is not the
	// watermark ceiling: that is now itself. A record dated after now, by any
	// amount, is published once and remembered but never becomes the
	// watermark, because a watermark in the future hides every record BC
	// stamps before it. Within the skew that is BC's clock running a little
	// ahead of this pod's, which is normal and not worth a Warn.
	//
	// It is also the line past which a stored watermark counts as frozen
	// (stored by the code before #591) and is recovered from.
	maxCursorSkew = 5 * time.Minute

	// frozenRecoveryMargin is how far before the checkpoint's last save a
	// frozen watermark's recovery read starts. It covers the length of the
	// poll that stored the bad watermark (records modified while it paged)
	// and BC's clock running behind this pod's.
	frozenRecoveryMargin = time.Hour

	// aheadWarnSize is the size of the remembered set of future-dated
	// records past which the node logs that its cursor_field is probably a
	// business date rather than a last-modified stamp.
	aheadWarnSize = 1000

	// maxLookbackDays is the largest lookback_days a node accepts (#629). A
	// year covers any posting-date correction a bookkeeper makes; beyond it the
	// remembered window is a full-entity read on every poll, which is what a
	// non-incremental node is for.
	maxLookbackDays = 365

	// windowPruneMin is the size a lookback window may reach before the
	// tracker first drops what has fallen below the floor. After that it
	// prunes when the window has doubled, so a first poll over a large entity
	// holds memory proportional to the window, not to the entity, and pruning
	// stays linear in the records read.
	windowPruneMin = 1024
)

// bcConsumer polls a Business Central OData entity per active connection and
// publishes the results. It is an SDK Consumer: Configure wires deps, Run
// subscribes to command subjects and blocks, Stop cancels pollers.
type bcConsumer struct {
	sdk.BaseConsumer

	db      *sql.DB
	nc      *nats.Conn
	publish sdk.PublishFunc
	logger  *slog.Logger

	// Set when the SDK runs this connector with a payload store (RunStream):
	// pictures larger than inlineMax are streamed into it instead of read
	// into memory.
	publishStream sdk.PublishStreamFunc
	inlineMax     int
	checkpoints   checkpoint.Store
	saveTimeout   time.Duration // per attempt to store a checkpoint; 0 = defaultSaveTimeout

	// now is the clock the watermark ceiling is measured against; nil =
	// time.Now.
	now func() time.Time

	httpClient *http.Client
	// allowPrivate is the operator's dev switch (ALLOW_PRIVATE_UPSTREAMS): it
	// lets api_base_url and token_url be http or private, for a mock
	// upstream. Never set by a tenant.
	allowPrivate bool

	active map[string]*poller
	// stopping holds the poller a stop cancelled, per connection, until it
	// has exited (#769). A cancelled poll still stores its checkpoint, so the
	// next start's poller waits for it before reading that checkpoint.
	// Guarded by mu; nil until the first stop.
	stopping map[string]*poller
	mu       sync.RWMutex
	// starts holds the claim of each start in progress (#397); guarded by mu.
	starts sdk.StartGuard
	// retryPolicy times the retries of a failed start (#725); the zero value
	// is the SDK default. Tests shorten it.
	retryPolicy sdk.RetryPolicy

	// orderChecks is what the order probe found (#769): whether BC honours
	// $orderby on a cursor_field, per tenant, company, entity and field (see
	// orderKey). In memory only, so a restart probes again. Guarded by
	// orderMu.
	orderMu     sync.Mutex
	orderChecks map[string]bool

	startSub, stopSub, resendSub *nats.Subscription
}

// poller is one running connection: how to stop it, and how to ask it for an
// immediate full poll.
type poller struct {
	cancel context.CancelFunc
	resend chan struct{} // capacity 1
	// done is closed once the poller's goroutine has returned, its last
	// checkpoint save included (#769).
	done chan struct{}
}

// exitWaitMargin is added to two save attempts to bound how long a new
// poller waits for the stopped one of the same connection (exitWait). Tests
// lower it.
var exitWaitMargin = 5 * time.Second

// BCConfig is the per-node configuration (config.business_central). client_secret
// is stored as client_secret_secret_id and resolved to plaintext at start.
type BCConfig struct {
	AADTenantID  string `json:"aad_tenant_id"` // Entra tenant (GUID or domain)
	Environment  string `json:"environment"`   // e.g. Production
	CompanyID    string `json:"company_id"`    // BC company GUID
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"` // from client_secret_secret_id
	Entity       string `json:"entity"`        // e.g. items, customers, salesOrders
	Filter       string `json:"filter"`        // optional OData $filter

	// Incremental polling: remember the newest CursorField value published and
	// ask only for what changed since. Off by default — turning it on changes
	// what a running pipeline delivers, which is the connection owner's call.
	Incremental bool   `json:"incremental"`
	CursorField string `json:"cursor_field"`

	// LookbackDays widens the filter of an Edm.Date cursor_field to `ge
	// W - N days` and remembers every record in that window, so a document
	// posted today with an older date is still read (#629). 0 = off. Ignored
	// for a DateTime cursor_field and without incremental.
	LookbackDays int `json:"lookback_days"`

	// PageSize asks Business Central to page the response, via
	// `Prefer: odata.maxpagesize`. Server-driven paging is the only thing that
	// makes BC emit @odata.nextLink — $top caps the result set instead of
	// paging it. Unset leaves BC on its own default, which returns most
	// entities whole.
	PageSize int `json:"page_size"`

	// NodeID keys the watermark. It comes from the connection's node, not from
	// the node's own config, so it is never carried in the stored JSON.
	NodeID string `json:"-"`

	// Optional overrides (default to the BC cloud endpoints; set for on-prem or tests).
	APIBaseURL string `json:"api_base_url"`
	TokenURL   string `json:"token_url"`
	Scope      string `json:"scope"`

	PollIntervalSeconds int `json:"poll_interval_seconds"`

	// Pictures makes the node also publish one message per record picture
	// (the image file), after the records it belongs to. See pictures.go.
	Pictures bool `json:"pictures"`

	// pictureSeen is record id → the picture this node last published for
	// it, so an unchanged picture is not downloaded again and a removed one
	// is reported to the till exactly once (a .no-picture marker). It is
	// persisted in the node's checkpoint state, so a restart or redeploy does
	// not re-send every picture. nil = not loaded yet.
	pictureSeen map[string]seenPicture

	// aheadSeen is record key → the cursor value it carried when it was
	// published, for the records the next poll's filter returns again: the
	// ones dated after now (#591), which do not move the watermark while they
	// are ahead, and, for an Edm.Date cursor read back with `ge`, the ones
	// dated on the watermark day (#602). It is what stops them being sent
	// again every poll. Persisted in the node's checkpoint state. nil = not
	// loaded yet.

	aheadSeen map[string]string
	// stateField is the cursor_field recorded in the checkpoint state with
	// the watermark (#610). Set by each incremental fetch; "" = not
	// incremental, nothing recorded.
	stateField string
	// unsaved is the checkpoint a poll after a cursor_field change could not
	// store, even after a retry (#638). The stored row still names the old
	// field, so the next poll would drop the watermark and read the entity
	// from the start. It is stored again before the next poll reads anything;
	// until that works the poll is skipped. In memory only: a restart loses it.
	unsaved *pendingSave
	// aheadWarned is set once the size Warn for aheadSeen was logged, so it
	// is logged once per process rather than every poll.
	aheadWarned bool
	// lookbackWarned is set once the "lookback_days ignored for a DateTime
	// cursor" Warn was logged, so it is logged once per process.
	lookbackWarned bool
	// unordered is set once BC refused `$orderby` on cursor_field (#733):
	// later polls ask without it. In memory only, so a restart tries again.
	unordered bool

	// resendAll makes the next fetch ignore the incremental watermark and the
	// seen pictures, so everything goes out again — for a till that just
	// joined the pipeline's group. Cleared once that fetch completes.
	resendAll bool
}

type nodeConfig struct {
	Type            string    `json:"type"`
	BusinessCentral *BCConfig `json:"business_central"`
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

func (c *bcConsumer) Configure(ctx context.Context, res *sdk.Resources) error {
	if res.DB == nil {
		return errors.New("business-central-consumer requires DATABASE_URL (per-connection config lives in the connections table)")
	}
	c.db = res.DB
	c.nc = res.NATS
	c.logger = res.Logger
	c.inlineMax = res.InlineMaxBytes()
	if c.checkpoints == nil {
		c.checkpoints = checkpoint.NewPostgresStore(res.DB)
	}
	c.active = make(map[string]*poller)
	c.allowPrivate = safeurl.AllowPrivateFromEnv()
	if c.httpClient == nil {
		// api_base_url and token_url are tenant config and every request
		// carries a credential (#686): refuse private, loopback, link-local
		// and metadata addresses at dial time. The token request, the
		// nextLink pages and the pictures use the same client.
		c.httpClient = safeurl.NewClient(60*time.Second, c.allowPrivate)
	}
	// Aux endpoint for the UI's pre-deploy "show data structure" preview.
	c.RegisterInternalHTTPHandler("/sample-data/", c.handleSampleData())
	res.Health.SetReady(true)
	return nil
}

// RunStream is Run with a way to stream large payloads (pictures) into the
// payload store. The SDK calls it instead of Run when a store is configured.
func (c *bcConsumer) RunStream(ctx context.Context, publish sdk.PublishFunc, publishStream sdk.PublishStreamFunc) error {
	c.publishStream = publishStream
	return c.Run(ctx, publish)
}

func (c *bcConsumer) Run(ctx context.Context, publish sdk.PublishFunc) error {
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
	resendSub, err := c.nc.Subscribe("vrsky.commands.*.connection.resend", c.handleResendCommand)
	if err != nil {
		return fmt.Errorf("subscribe resend commands: %w", err)
	}
	c.resendSub = resendSub

	c.logger.Info("Subscribed to NATS command topics")
	// Bring back what the database says is running: start/stop are NATS commands
	// and are not persisted, so without this a restart silently stopped every
	// pipeline on this service until someone redeployed it.
	sdk.RestoreRunning(ctx, c.db, c.logger, "business_central", c.startConnection)

	<-ctx.Done()
	return nil
}

func (c *bcConsumer) Stop(ctx context.Context) error {
	if c.startSub != nil {
		_ = c.startSub.Unsubscribe()
	}
	if c.stopSub != nil {
		_ = c.stopSub.Unsubscribe()
	}
	if c.resendSub != nil {
		_ = c.resendSub.Unsubscribe()
	}
	c.mu.Lock()
	// Every poller that may still be saving: the active ones, cancelled
	// here, and those an earlier stop command is still waiting on (#795).
	var exiting []*poller
	for _, p := range c.active {
		p.cancel()
		exiting = append(exiting, p)
	}
	for _, p := range c.stopping {
		exiting = append(exiting, p)
	}
	c.active = make(map[string]*poller)
	// A start still in flight must not leave a poller nobody will cancel.
	c.starts.StopAllLocked()
	c.mu.Unlock()
	return waitExited(ctx, exiting)
}

// waitExited waits until every poller's goroutine has returned, its last
// checkpoint save included, or ctx ends. A poller without a done channel
// (not started through startConnection) has nothing to wait for. When ctx
// ends first it returns ctx's error, so the caller sees the wait was cut short.
func waitExited(ctx context.Context, pollers []*poller) error {
	for _, p := range pollers {
		if p.done == nil {
			continue
		}
		select {
		case <-p.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (c *bcConsumer) handleStartCommand(msg *nats.Msg) {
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
func (c *bcConsumer) startConnection(ctx context.Context, connectionID, tenantID string) {
	c.starts.StartRetrying(ctx, sdk.RetryOptions{Mu: &c.mu, DB: c.db, Logger: c.logger, Policy: c.retryPolicy}, tenantID, connectionID,
		func(ctx context.Context) error { return c.tryStart(ctx, connectionID, tenantID) })
}

// tryStart is one start attempt. It returns nil unless the start failed; a
// failure marked sdk.TransientStart is retried, any other is not.
func (c *bcConsumer) tryStart(ctx context.Context, connectionID, tenantID string) error {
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
		logger.Debug("Not a Business Central consumer for this connection", "error", err)
		return sdk.TransientIfDBDown(err)
	}
	if cfg.AADTenantID == "" || cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.CompanyID == "" {
		claim.Refuse(c.db, logger, "business central config incomplete (need aad_tenant_id, company_id, client_id, client_secret_secret_id)", nil)
		return errors.New("business central config incomplete")
	}
	if cfg.PollIntervalSeconds <= 0 {
		claim.Refuse(c.db, logger, "business central consumer needs poll_interval_seconds > 0", nil)
		return errors.New("business central consumer needs poll_interval_seconds > 0")
	}
	if err := cfg.validatePictures(); err != nil {
		claim.Refuse(c.db, logger, "Business Central consumer not started", err)
		return err
	}
	if err := cfg.validateLookback(); err != nil {
		claim.Refuse(c.db, logger, "Business Central consumer not started", err)
		return err
	}
	if err := cfg.checkURLs(c.allowPrivate); err != nil {
		claim.Refuse(c.db, logger, "Business Central consumer not started: address refused", err)
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	p := &poller{cancel: cancel, resend: make(chan struct{}, 1), done: make(chan struct{})}
	// A stop that arrived during the work above has taken the claim back and wins.
	var prev *poller
	if !claim.Activate(func() { c.active[connectionID] = p; prev = c.stopping[connectionID] }) {
		cancel()
		logger.Info("Start abandoned: a stop arrived while it was in progress")
		return nil
	}

	logger.Info("Starting Business Central poller", "entity", cfg.effectiveEntity(), "interval", cfg.PollIntervalSeconds, "pictures", cfg.Pictures)
	go c.pollAfter(ctx, prev, p, connectionID, tenantID, cfg, logger)
	return nil
}

// pollAfter runs the connection's poller once prev, the poller a stop
// cancelled for the same connection (nil if none), has exited (#769). A
// cancelled poll still stores its checkpoint (saveProgress retries on a
// context the stop does not cancel), so a poller that started at once could
// read the old checkpoint, poll, and then have its own overwritten by the
// stopped one. The wait happens here, not in the start command, so the NATS
// goroutine is not held up. It is bounded by exitWait; past it the poller
// starts anyway, which at worst sends some records twice.
//
// A poller stopped while it waits still waits for prev before it counts as
// exited, so a quick stop, start, stop, start cannot skip a predecessor.
func (c *bcConsumer) pollAfter(ctx context.Context, prev, p *poller, connID, tenantID string, cfg *BCConfig, logger *slog.Logger) {
	defer c.pollerExited(connID, p)
	if prev != nil {
		select {
		case <-prev.done:
		default:
			wait := c.exitWait()
			logger.Info("Waiting for the stopped poller of this connection to exit before polling", "max_wait", wait)
			timer := time.NewTimer(wait)
			select {
			case <-prev.done:
			case <-timer.C:
				logger.Warn("The stopped poller of this connection has not exited; polling anyway. "+
					"Its last checkpoint save may land after this poller's, so some records may be sent twice",
					"waited", wait)
			}
			timer.Stop()
		}
	}
	if ctx.Err() != nil {
		return
	}
	c.runPoller(ctx, connID, tenantID, cfg, p.resend)
}

// pollerExited marks p as exited: it leaves the stopping map, if it is still
// the one there, and its done channel closes.
func (c *bcConsumer) pollerExited(connID string, p *poller) {
	c.mu.Lock()
	if c.stopping[connID] == p {
		delete(c.stopping, connID)
	}
	c.mu.Unlock()
	close(p.done)
}

// exitWait bounds the wait for a stopped poller: its save's two attempts and
// a margin for the request the stop cancelled to return.
func (c *bcConsumer) exitWait() time.Duration {
	timeout := c.saveTimeout
	if timeout <= 0 {
		timeout = defaultSaveTimeout
	}
	return 2*timeout + exitWaitMargin
}

// handleResendCommand asks a running poller to send everything again on an
// immediate poll: records regardless of the incremental watermark, pictures
// regardless of what it already sent. A connection this service does not run
// is ignored, as is a tenant mismatch.
func (c *bcConsumer) handleResendCommand(msg *nats.Msg) {
	var cmd commandMessage
	if err := json.Unmarshal(msg.Data, &cmd); err != nil {
		return
	}
	c.mu.RLock()
	p := c.active[cmd.ConnectionID]
	c.mu.RUnlock()
	if p == nil {
		return
	}
	select {
	case p.resend <- struct{}{}:
	default: // one is already queued
	}
}

func (c *bcConsumer) handleStopCommand(msg *nats.Msg) {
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
	if p, ok := c.active[cmd.ConnectionID]; ok {
		p.cancel()
		delete(c.active, cmd.ConnectionID)
		// The next start waits for it to exit (#769).
		if p.done != nil {
			if c.stopping == nil {
				c.stopping = make(map[string]*poller)
			}
			c.stopping[cmd.ConnectionID] = p
		}
	}
	c.mu.Unlock()
}

func (c *bcConsumer) runPoller(ctx context.Context, connID, tenantID string, cfg *BCConfig, resend <-chan struct{}) {
	logger := c.logger.With("connection_id", connID)
	tok := oauthcc.New(cfg.effectiveTokenURL(), cfg.ClientID, cfg.ClientSecret, cfg.effectiveScope()).WithHTTPClient(c.httpClient)

	poll := func() {
		if err := c.fetchAndPublish(ctx, connID, tenantID, cfg, tok, logger); err != nil && ctx.Err() == nil && !errors.Is(err, errPageCap) {
			logger.Error("Business Central fetch failed", "error", safeurl.Detail(err))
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
		case <-resend:
			logger.Info("Resend requested: next poll sends everything")
			cfg.resendAll = true
			poll()
		}
	}
}

// maxPagesPerPoll caps the pages one poll follows (#699). A gateway that keeps
// returning @odata.nextLink would otherwise hold the poll for ever.
const maxPagesPerPoll = 10000

// pageCap is the page cap in force; tests lower it.
var pageCap = maxPagesPerPoll

// errPageCap ends a poll that followed pageCap pages and was still being
// handed a next link. Pages already fetched stay published. Like a link that
// leaves the API, it stops the poll before the watermark is stored.
var errPageCap = errors.New("business central: page cap reached; poll stopped")

// odataPage is the OData v4 collection envelope.
type odataPage struct {
	Value    []json.RawMessage `json:"value"`
	NextLink string            `json:"@odata.nextLink"`
}

// fetchAndPublish GETs the OData entity, follows @odata.nextLink, and publishes
// each page's records as one JSON-array envelope.
func (c *bcConsumer) fetchAndPublish(ctx context.Context, connID, tenantID string, cfg *BCConfig, tok *oauthcc.Client, logger *slog.Logger) error {
	if err := cfg.validatePictures(); err != nil {
		return err
	}
	if err := cfg.validateLookback(); err != nil {
		return err
	}
	cursor, rec := "", recovery{}
	fieldChanged, fieldUnrecorded := false, false
	if cfg.Incremental {
		if u := cfg.unsaved; u != nil {
			if err := c.saveProgress(ctx, tenantID, connID, cfg.NodeID, u.cursor, u.replace, u.count, u.state, u.at, logger); err != nil {
				return fmt.Errorf("store the watermark of the previous poll: %w", err)
			}
			cfg.unsaved = nil
		}
		cp := c.loadCursor(ctx, tenantID, connID, cfg.NodeID, logger)
		field, stored := cfg.effectiveCursorField(), storedCursorField(cp)
		cfg.stateField = field
		// A watermark is a value of one field. After cursor_field changes it
		// is neither a valid literal for the new field (a date against a
		// DateTime: a 400 every poll) nor a meaningful bound (a date from
		// another column, silently). Drop it and what is remembered about it,
		// and read from the start. A row with no recorded field (saved before
		// #610) is taken to match, so an upgrade does not re-read everything;
		// the save below records the field.
		fieldChanged = cp != nil && stored != "" && stored != field
		fieldUnrecorded = cp != nil && stored != field
		if fieldChanged {
			logger.Warn("Business Central cursor_field changed since the watermark was stored; "+
				"dropping the watermark and reading the entity from the start, so every record is sent again once",
				"cursor_field", field, "stored_cursor_field", stored, "watermark", cp.LastProcessedMessageID)
			cfg.aheadSeen = map[string]string{}
		} else if !cfg.resendAll {
			cursor, rec = c.startCursor(cfg, cp, logger)
		}
	}
	if cfg.resendAll {
		cfg.pictureSeen = map[string]seenPicture{}
	} else if cfg.Pictures && cfg.pictureSeen == nil {
		cfg.pictureSeen = c.loadPictureState(ctx, tenantID, connID, cfg.NodeID, logger)
	}

	if cfg.resendAll {
		cfg.aheadSeen = map[string]string{}
	} else if cfg.Incremental && cfg.aheadSeen == nil {
		cfg.aheadSeen = c.loadAheadState(ctx, tenantID, connID, cfg.NodeID, logger)
	}

	from := cursor // the watermark this poll started from, before a lookback widens it
	watermark := cursorTracker{ceiling: c.clock(), lookbackDays: cfg.effectiveLookback()}
	if watermark.lookbackDays > 0 && isDateCursor(cursor) {
		// The stored date is the floor of the watermark, so a window that
		// finds nothing newer cannot move it back, and the filter starts N
		// days before it.
		watermark.seed(cursor)
		cursor = shiftDate(cursor, -watermark.lookbackDays)
	}
	// An incremental poll asks for the feed in cursor order (#733), so one
	// that stops early can store how far it got. See stoppedPoll. It relies
	// on that order only once the probe has confirmed it (orderConfirmed,
	// #769).
	ordered := cfg.Incremental && !cfg.unordered
	confirmed, probed := false, false
	if ordered {
		if honoured, known := c.orderVerdict(tenantID, cfg); known && honoured {
			confirmed = true
		} else if known {
			logger.Info("Business Central was found earlier not to keep $orderby on cursor_field; polling without it",
				"cursor_field", cfg.effectiveCursorField(), "entity", cfg.effectiveEntity())
			cfg.unordered, ordered = true, false
		}
	}
	resending := cfg.resendAll
	next := cfg.pollURL(cursor, ordered)
	page, total := 0, 0
	var pics pictureCounts
	ahead := map[string]string{} // records dated after now this poll carried
	inFeed := map[string]bool{}  // record ids this poll carried, for the sweep
	// stopped is why the poll ended before the last page. The pages before
	// it stay published.
	var stopped error
	for next != "" {
		if page >= pageCap {
			stopped = errPageCap
			break
		}
		page++
		body, err := c.get(ctx, tok, next, cfg.PageSize)
		if err != nil && page == 1 && ordered && isBadRequest(err) {
			// BC refuses $orderby on a field it cannot sort on. If the same
			// request without it works, that was the reason: poll as before.
			plain := cfg.pollURL(cursor, false)
			var perr error
			if body, perr = c.get(ctx, tok, plain, cfg.PageSize); perr == nil {
				logger.Warn("Business Central refused $orderby on cursor_field; polling without it until the "+
					"connector restarts. A poll that stops early (page cap, failed page) then does not advance "+
					"the watermark", "cursor_field", cfg.effectiveCursorField(), "error", err)
				cfg.unordered, ordered, next, err = true, false, plain, nil
			} else {
				err = perr
			}
		}
		if err != nil {
			stopped = err
			break
		}
		var p odataPage
		if err := json.Unmarshal(body, &p); err != nil {
			stopped = fmt.Errorf("parse OData page: %w", err)
			break
		}
		if len(p.Value) > 0 {
			out := p.Value
			if cfg.Incremental {
				out = c.unsent(cfg, p.Value)
			}
			if len(out) > 0 {
				if err := c.publishRecords(ctx, connID, tenantID, cfg.effectiveEntity(), out); err != nil {
					stopped = fmt.Errorf("publish records: %w", err)
					break
				}
			}
			total += len(out)
			if cfg.Pictures {
				n, err := c.publishPictures(ctx, connID, tenantID, cfg, tok, p.Value, inFeed, logger)
				pics.add(n)
				if err != nil {
					stopped = fmt.Errorf("publish pictures: %w", err)
					break
				}
			}
			// Only a page handled in full moves the watermark, so a stopped
			// poll resumes before the page it failed on.
			if cfg.Incremental {
				c.observePage(cfg, &watermark, p.Value, ahead, logger)
			}
		}
		if p.NextLink == "" {
			break
		}
		// Only a poll with another page to read can stop with a resume point,
		// so this is where the order is first needed: confirm it once. Not
		// before the poll has read a cursor value: until then a stop stores
		// no resume point, and a field whose values never parse (a number, a
		// code) never gets one, so it is not probed on every poll.
		if ordered && !confirmed && !probed && watermark.atLast != nil {
			probed = true
			switch c.probeOrder(ctx, tenantID, cfg, tok, &watermark, logger) {
			case orderHonoured:
				confirmed = true
			case orderIgnored:
				cfg.unordered, ordered = true, false
			}
		}
		// The link comes from the server and the next request carries the
		// token: it stays on the configured origin (#686).
		if next, err = cfg.followNext(next, p.NextLink); err != nil {
			stopped = err
			break
		}
	}
	// Records out of cursor order on any page, after the probe or without
	// one: the order cannot be relied on, now or on later polls.
	if ordered && watermark.unordered {
		c.setOrderVerdict(tenantID, cfg, false)
		cfg.unordered, ordered = true, false
		logger.Warn("Business Central returned records out of cursor_field order although the poll asked for "+
			"$orderby; polling without $orderby until the connector restarts. A poll that stops early "+
			"(page cap, failed page) then does not advance the watermark",
			"cursor_field", cfg.effectiveCursorField(), "entity", cfg.effectiveEntity())
	}
	if stopped != nil {
		return c.stoppedPoll(ctx, connID, tenantID, cfg, stopState{
			err: stopped, tracker: &watermark, ahead: ahead, from: from,
			ordered: ordered && confirmed, resending: resending, recovering: rec.active,
			fieldChanged: fieldChanged, fieldUnrecorded: fieldUnrecorded, records: total,
		}, logger)
	}

	// An incremental feed carries only records BC marked as modified, and
	// removing or replacing a picture may not do that. Check the pictures we
	// remember for records this poll did not carry.
	if cfg.Pictures && cfg.Incremental {
		n, err := c.sweepPictures(ctx, connID, tenantID, cfg, tok, inFeed, logger)
		pics.add(n)
		if err != nil {
			return fmt.Errorf("sweep pictures: %w", err)
		}
	}

	// A resend is complete only once everything has gone out; a fetch that
	// fails halfway keeps the flag, so the next poll resends again.
	cfg.resendAll = false

	// Advance only once every page has landed. A fetch that dies halfway
	// resumes from the old watermark — the records it already published arrive
	// twice, which the pipeline is built for, rather than being skipped, which
	// it is not.
	//
	// A recovery read stores where it started when it found nothing to take
	// the watermark from (only future-dated records, say): keeping the stored
	// watermark there would put the frozen one back.
	newCursor, replace := "", false
	switch {
	case rec.resaved(ahead, watermark.ceiling):
		// The bounded window cannot be trusted (see recovery.resaved): store
		// no watermark, so the next poll reads from the start. The remembered
		// set is saved below, so the future-dated records this poll sent are
		// not sent a third time.
		newCursor, replace = "", true
		logger.Warn("Business Central recovery read found a future-dated record below the frozen watermark, so "+
			"the node may have saved again after it froze; the next poll reads the entity from the start",
			"watermark", rec.stored, "resume_from", cursor)
	case cfg.Incremental && watermark.raw != "":
		newCursor = watermark.raw
	case rec.active:
		newCursor, replace = cursor, true
	}
	if fieldChanged && newCursor == "" {
		// Nothing in this fetch gave the new field a watermark: store none,
		// so the old field's value does not stay behind.
		replace = true
	}
	// A date watermark is read back with `ge`, so the records dated on that
	// day come back on every poll, like the future-dated ones. Remember both.
	// With lookback_days the whole window is read again, so the whole window
	// is remembered. It is rebuilt from this poll's feed, so a record that
	// fell below W - N, or was deleted, drops out of what the checkpoint holds.
	ahead = mergeRemembered(watermark.atWatermark, watermark.remembered(), ahead)
	if watermark.lookbackDays > 0 && watermark.raw != "" && !watermark.dateOnly && !cfg.lookbackWarned {
		cfg.lookbackWarned = true
		logger.Warn("lookback_days is set but cursor_field is a DateTime, so it has no effect; "+
			"a last-modified stamp cannot be backdated. Use it with a date field such as postingDate",
			"cursor_field", cfg.effectiveCursorField(), "lookback_days", cfg.LookbackDays)
	}
	aheadChanged := cfg.Incremental && !sameAhead(cfg.aheadSeen, ahead)
	if cfg.Incremental {
		cfg.aheadSeen = ahead
		c.warnAheadSize(cfg, logger)
	}
	if newCursor != "" || replace || cfg.Pictures || aheadChanged || fieldUnrecorded {
		state, at := cfg.checkpointState(), c.clock().UTC()
		if err := c.saveProgress(ctx, tenantID, connID, cfg.NodeID, newCursor, replace, int64(total), state, at, logger); err != nil {
			// The records are published and cursor is the new watermark. Past
			// a cursor_field change the row still names the old field, so a
			// poll that finds it drops the watermark and sends everything
			// again; keep what was to be stored and try again first thing.
			// Anything else only repeats a few records, as before.
			if fieldChanged {
				cfg.unsaved = &pendingSave{cursor: newCursor, replace: replace, count: int64(total), state: state, at: at}
			}
			return fmt.Errorf("save Business Central watermark: %w", err)
		}
	}

	if cfg.Pictures {
		logger.Info("Business Central fetch complete",
			"entity", cfg.effectiveEntity(), "records", total, "pages", page,
			"pictures_sent", pics.sent, "pictures_unchanged", pics.unchanged, "without_picture", pics.none,
			"pictures_removed", pics.removed, "pictures_swept", pics.swept,
			"incremental", cfg.Incremental, "since", cursor)
		return nil
	}
	logger.Info("Business Central fetch complete",
		"entity", cfg.effectiveEntity(), "records", total, "pages", page,
		"incremental", cfg.Incremental, "since", cursor)
	return nil
}

// stopState is what stoppedPoll needs to know about a poll that ended before
// its last page.
type stopState struct {
	err     error // why it stopped
	tracker *cursorTracker
	ahead   map[string]string // future-dated records it read
	// ordered: the poll asked for $orderby, BC accepted it, and the probe
	// confirmed BC keeps it (#769).
	ordered bool
	// resending: a resend poll, which read from the start of the entity.
	resending bool
	// recovering: a read past a frozen watermark (startCursor).
	recovering bool

	fieldChanged, fieldUnrecorded bool
	records                       int    // published
	from                          string // the watermark the poll started from; "" = the start
}

// stoppedPoll ends a poll that stopped before its last page: the page cap, a
// next link off the API, a page that failed. The pages before the stop are
// published. It returns s.err.
//
// An incremental poll asked for the feed in cursor order (#733), so every
// record valued below the last one it read has been read, and it stores the
// watermark cursorTracker.resumeAt gives and the remembered set
// stoppedRemembered gives. The next poll then continues where this one
// stopped instead of reading the same pages again.
//
// It stores nothing, as before #733, when the feed cannot be trusted to be in
// order (BC refused $orderby, or a value went backwards), when nothing was
// read, and for a recovery read past a frozen watermark, whose check for a
// re-saved node (recovery.resaved) needs the end of the feed. A resend that
// stopped with nothing to resume from stays a resend.
func (c *bcConsumer) stoppedPoll(ctx context.Context, connID, tenantID string, cfg *BCConfig, s stopState, logger *slog.Logger) error {
	capped := errors.Is(s.err, errPageCap)
	warnCap := func(resumeFrom string) {
		if !capped {
			return
		}
		if resumeFrom != "" {
			logger.Warn("Business Central poll stopped at the page cap while the API still returns @odata.nextLink. "+
				"The watermark advanced to where the poll stopped, so the next poll continues from there and the "+
				"records past the cap arrive over the next polls. Raise or unset page_size, or narrow filter, "+
				"to read the entity in fewer polls",
				"page_cap", pageCap, "page_size", cfg.PageSize, "entity", cfg.effectiveEntity(), "records", s.records,
				"resume_from", resumeFrom)
			return
		}
		logger.Warn("Business Central poll stopped at the page cap while the API still returns @odata.nextLink. "+
			"The watermark was not advanced, so every later poll re-reads and re-sends the same pages, "+
			"and the records past the cap are never delivered. Raise or unset page_size, or narrow filter",
			"page_cap", pageCap, "page_size", cfg.PageSize, "entity", cfg.effectiveEntity(), "records", s.records)
	}
	t := s.tracker
	if !cfg.Incremental || !s.ordered || s.recovering || t.atLast == nil {
		warnCap("")
		return s.err
	}
	if t.unordered {
		logger.Warn("Business Central returned records out of cursor_field order although the poll asked for "+
			"$orderby; the poll stopped early and its watermark was not advanced",
			"cursor_field", cfg.effectiveCursorField(), "error", s.err)
		warnCap("")
		return s.err
	}
	resumeFrom := t.resumeAt()
	// A date cursor is read back with `ge`, so a poll that never got past the
	// watermark day "resumes" from the date it started on. That is no
	// progress, and the logs must not say otherwise.
	advanced := resumeFrom != "" && laterCursor(resumeFrom, s.from)
	if s.resending && resumeFrom == "" {
		warnCap("")
		return s.err
	}
	replace := s.fieldChanged && resumeFrom == ""
	remembered := t.stoppedRemembered(cfg.aheadSeen, s.ahead)
	aheadChanged := !sameAhead(cfg.aheadSeen, remembered)
	cfg.aheadSeen = remembered
	c.warnAheadSize(cfg, logger)
	if resumeFrom != "" || replace || cfg.Pictures || aheadChanged || s.fieldUnrecorded {
		state, at := cfg.checkpointState(), c.clock().UTC()
		if err := c.saveProgress(ctx, tenantID, connID, cfg.NodeID, resumeFrom, replace, int64(s.records), state, at, logger); err != nil {
			// As after a full poll: past a cursor_field change the stored row
			// still names the old field, so keep what was to be stored.
			if s.fieldChanged {
				cfg.unsaved = &pendingSave{cursor: resumeFrom, replace: replace, count: int64(s.records), state: state, at: at}
			}
			logger.Error("save the Business Central watermark of a poll that stopped early", "error", err)
			warnCap("")
			return s.err
		}
	}
	// The resend read everything up to resumeFrom; the next poll reads the
	// rest from there, so it is no longer a resend.
	if s.resending {
		cfg.resendAll = false
	}
	if !advanced {
		warnCap("")
	} else if capped {
		warnCap(resumeFrom)
	} else {
		logger.Info("Business Central poll stopped early; the next poll continues from where it stopped",
			"entity", cfg.effectiveEntity(), "records", s.records, "resume_from", resumeFrom, "error", s.err)
	}
	return s.err
}

// orderResult is what probeOrder found.
type orderResult int

const (
	orderUnknown  orderResult = iota // the probe could not tell; nothing cached
	orderHonoured                    // BC keeps $orderby on cursor_field
	orderIgnored                     // it does not; poll without $orderby
)

// orderKey is what an order verdict is cached under: the tenant, the company
// (the API root names the Entra tenant and environment), the entity and the
// cursor_field. The tenant keeps a verdict from crossing tenants even when two
// point at the same company.
func orderKey(tenantID string, cfg *BCConfig) string {
	return strings.Join([]string{tenantID, cfg.companyURL(), cfg.effectiveEntity(), cfg.effectiveCursorField()}, "\x00")
}

// orderVerdict is the cached probe result for cfg: honoured, and whether
// there is one.
func (c *bcConsumer) orderVerdict(tenantID string, cfg *BCConfig) (honoured, known bool) {
	c.orderMu.Lock()
	defer c.orderMu.Unlock()
	honoured, known = c.orderChecks[orderKey(tenantID, cfg)]
	return honoured, known
}

// setOrderVerdict caches what was found about the order. A "no" is final for
// the process: a later "yes" (another connection's probe that ran before the
// "no" landed, say) does not undo it.
func (c *bcConsumer) setOrderVerdict(tenantID string, cfg *BCConfig, honoured bool) {
	c.orderMu.Lock()
	defer c.orderMu.Unlock()
	if c.orderChecks == nil {
		c.orderChecks = make(map[string]bool)
	}
	key := orderKey(tenantID, cfg)
	if prev, ok := c.orderChecks[key]; ok && !prev {
		return
	}
	c.orderChecks[key] = honoured
}

// probeOrder checks, once per process for each orderKey, that BC keeps
// $orderby on cursor_field (#769). The poll's own check (cursorTracker
// unordered) sees only the pages it read: a server that ignored the order but
// happened to return those pages ascending would pass it, and a stopped poll
// would then store a watermark past records on pages it never read.
//
// It asks for one record ascending and one descending, under the configured
// filter and without the cursor clause, so the two are the smallest and the
// largest value of the entity. One value at both ends, with the last value
// read on it too, decides nothing, whichever records came back: every record
// may share that value for now, and there is nothing to resume past until they
// do not. Otherwise a server that ignores $orderby answers both with the same
// record (an edit between the two requests can change its value, not the
// record): that is a "no". Otherwise the order holds when orderBrackets says
// so.
//
// A 400 to either request is a "no", as for the ordered first page. Any other
// failure, or an answer without a readable value, leaves nothing cached: this
// poll does not rely on the order and the next one probes again. The cost is
// two requests per key per process, and only on polls with a second page.
func (c *bcConsumer) probeOrder(ctx context.Context, tenantID string, cfg *BCConfig, tok *oauthcc.Client,
	t *cursorTracker, logger *slog.Logger) orderResult {
	field := cfg.effectiveCursorField()
	ignored := func(msg string, args ...any) orderResult {
		c.setOrderVerdict(tenantID, cfg, false)
		logger.Warn("Business Central "+msg+"; polling without $orderby until the connector restarts. "+
			"A poll that stops early (page cap, failed page) then does not advance the watermark",
			append([]any{"cursor_field", field, "entity", cfg.effectiveEntity()}, args...)...)
		return orderIgnored
	}
	if t.unordered {
		return ignored("returned records out of cursor_field order although the poll asked for $orderby")
	}
	var ends [2]time.Time
	var raws, keys [2]string
	for i, dir := range []string{"asc", "desc"} {
		body, err := c.get(ctx, tok, cfg.probeURL(dir), 0)
		if err != nil && isBadRequest(err) {
			return ignored("refused $orderby "+dir+" on cursor_field", "error", err)
		}
		if err != nil {
			if ctx.Err() == nil {
				logger.Warn("Business Central order check failed; this poll does not rely on the order, the next one checks again",
					"cursor_field", field, "error", err)
			}
			return orderUnknown
		}
		v, raw, key, ok := firstCursor(body, field)
		if !ok {
			logger.Warn("Business Central order check got no cursor_field value; this poll does not rely on the order, "+
				"the next one checks again", "cursor_field", field, "order", dir)
			return orderUnknown
		}
		ends[i], raws[i], keys[i] = v, raw, key
	}
	lo, hi := ends[0], ends[1]
	haveLast, lastRead := t.atLast != nil, ""
	if haveLast {
		lastRead = t.last.UTC().Format(time.RFC3339)
	}
	// One value at both ends, and nothing read off it, decides nothing,
	// whichever records came back: a BC that keeps the order but breaks ties
	// by key ascending both ways answers both with the same record when every
	// record holds one value.
	if lo.Equal(hi) && (!haveLast || t.last.Equal(lo)) {
		logger.Info("Business Central order check found one cursor_field value at both ends; this poll does not "+
			"rely on the order, the next one checks again", "cursor_field", field, "value", raws[0])
		return orderUnknown
	}
	if keys[0] == keys[1] {
		return ignored("does not keep $orderby on cursor_field: it answered ascending and descending with "+
			"the same record", "record", keys[0], "first_ascending", raws[0], "first_descending", raws[1])
	}
	if !orderBrackets(lo, hi, t.last, haveLast) {
		return ignored("does not keep $orderby on cursor_field: the first record ascending and the first "+
			"descending do not bracket what the poll read",
			"first_ascending", raws[0], "first_descending", raws[1], "last_read", lastRead)
	}
	c.setOrderVerdict(tenantID, cfg, true)
	logger.Debug("Business Central keeps $orderby on cursor_field", "cursor_field", field,
		"first_ascending", raws[0], "first_descending", raws[1])
	return orderHonoured
}

// orderBrackets reports whether a probe's smallest value lo and largest value
// hi are consistent with an ordered feed: lo strictly below hi, and the last
// value the poll read (when it read one) between them, ends included.
func orderBrackets(lo, hi, last time.Time, haveLast bool) bool {
	if !lo.Before(hi) {
		return false
	}
	return !haveLast || (!last.Before(lo) && !last.After(hi))
}

// firstCursor is the cursor_field value (parsed and raw) and the record key
// (recordKey) of the first record of an OData page.
func firstCursor(body []byte, field string) (time.Time, string, string, bool) {
	var p odataPage
	if err := json.Unmarshal(body, &p); err != nil || len(p.Value) == 0 {
		return time.Time{}, "", "", false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(p.Value[0], &fields); err != nil {
		return time.Time{}, "", "", false
	}
	var s string
	if raw, ok := fields[field]; !ok || json.Unmarshal(raw, &s) != nil {
		return time.Time{}, "", "", false
	}
	v, _, ok := parseCursor(s)
	return v, s, recordKey(p.Value[0], fields), ok
}

// laterCursor reports whether cursor value a is later than b. Any value is
// later than "" (the start of the entity).
func laterCursor(a, b string) bool {
	if b == "" {
		return true
	}
	ta, _, okA := parseCursor(a)
	tb, _, okB := parseCursor(b)
	return okA && okB && ta.After(tb)
}

// cursorTracker keeps the newest cursor-field value seen in a fetch.
//
// The raw string is kept beside the parsed time because that string came from
// Business Central, so it is by construction a literal BC accepts back in a
// $filter. Comparison goes through the parsed time: "…:00.5Z" sorts before
// "…:00Z" as text while being the later instant.
//
// A value later than ceiling (when set) is not a watermark candidate (#591).
// The caller sets the ceiling to now: the next poll asks for records after
// the watermark, and BC stamps what it writes with its own clock, so a
// watermark in the future would hide every record BC writes until the clock
// passes it (forever, for a record stamped 2099). observe reports such
// records instead.
//
// A value can be an Edm.Date ("2026-10-29", no time of day) as well as a
// DateTime (#602). A date has its own ceiling, the day before the ceiling's
// UTC date (dateCeiling), and its watermark is read back with `ge`, so the
// tracker also keeps the records dated on the watermark day (atWatermark).
type cursorTracker struct {
	newest   time.Time
	raw      string
	dateOnly bool      // raw is an Edm.Date
	ceiling  time.Time // zero = no bound

	// atWatermark is record key → cursor value for the records dated on the
	// current date watermark (a DateTime watermark keeps none). The next
	// poll's `ge` filter returns them again.
	atWatermark map[string]string

	// lookbackDays > 0 (#629): the next poll reads back N days before the
	// date watermark, so the tracker keeps every date record on or after
	// newest - N in window (key to cursor value).
	lookbackDays int
	window       map[string]string
	pruneAt      int

	// Position in the feed, for a poll that stops early (#733). The feed is
	// asked for in cursor order, so every record valued below last has been
	// read; records on last may still be on pages not read.
	last         time.Time         // the last cursor value read
	lastDateOnly bool              // last is an Edm.Date
	atLast       map[string]string // records on last (key to value); nil = nothing read
	belowRaw     string            // the watermark candidate (raw) strictly below last
	unordered    bool              // a value came after a larger one
}

// follow moves the feed position on by one record. It runs before observe
// updates raw, so raw is still the candidate below this record's value.
func (t *cursorTracker) follow(key, s string, v time.Time, dateOnly bool) {
	switch {
	case t.atLast == nil:
		t.last, t.atLast = v, map[string]string{key: s}
	case v.Before(t.last):
		t.unordered = true
		return
	case v.After(t.last):
		t.belowRaw, t.last = t.raw, v
		clear(t.atLast)
		t.atLast[key] = s
	default:
		t.atLast[key] = s
	}
	t.lastDateOnly = dateOnly
}

// resumeAt is the watermark a poll that stopped early may store: everything
// up to it has been read. For a DateTime, read back with `gt`, it is the
// largest value strictly below the last one read, since records on the last
// value may be on pages the poll did not get to. For a date, read back with
// `ge`, it is the newest date read, as after a full poll: `ge` reads that day
// again and the records of it already sent are remembered (atWatermark). ""
// = nothing to advance to; the stored watermark stays.
func (t *cursorTracker) resumeAt() string {
	if t.lastDateOnly {
		return t.raw
	}
	return t.belowRaw
}

// stoppedRemembered is the remembered set a stopped poll stores. It is what a
// full poll stores (future-dated records, the watermark day, the lookback
// window), plus the records on the last value read, which the next poll
// reads again, plus what was remembered before for values at or after the
// last one read: the poll did not get back to those, so they are not known
// to be gone.
func (t *cursorTracker) stoppedRemembered(prev, ahead map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range prev {
		if p, _, ok := parseCursor(v); ok && !p.Before(t.last) {
			out[k] = v
		}
	}
	return mergeRemembered(out, t.atWatermark, t.remembered(), t.atLast, ahead)
}

// mergeRemembered merges remembered sets into a new map, later sets winning
// for a key. The caller passes them in the order the feed observed them, so
// the latest observation wins: a record edited while the poll paged is read
// twice, and only its newer cursor value is what the next poll gets back.
// The future-dated records (ahead) go last, since an ordered feed carries
// them after every value up to now.
func mergeRemembered(sets ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range sets {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// seed starts the tracker at a stored date watermark: newest is its floor.
// raw stays empty, so a poll that reads nothing newer stores nothing and the
// stored watermark stays.
func (t *cursorTracker) seed(date string) {
	if parsed, dateOnly, ok := parseCursor(date); ok && dateOnly {
		t.newest, t.dateOnly = parsed, true
		t.atWatermark = map[string]string{}
	}
}

// keep adds a date record to the lookback window if it is on or after
// newest - lookbackDays.
func (t *cursorTracker) keep(key, cursor string, parsed time.Time) {
	if t.lookbackDays <= 0 || !t.dateOnly || parsed.Before(t.floor()) {
		return
	}
	if t.window == nil {
		t.window = map[string]string{}
	}
	t.window[key] = cursor
	if t.pruneAt == 0 {
		t.pruneAt = windowPruneMin
	}
	if len(t.window) >= t.pruneAt {
		t.prune()
		t.pruneAt = max(windowPruneMin, 2*len(t.window))
	}
}

func (t *cursorTracker) floor() time.Time { return t.newest.AddDate(0, 0, -t.lookbackDays) }

// prune drops the window records that fell below the floor of the newest date.
func (t *cursorTracker) prune() {
	floor := t.floor()
	for k, v := range t.window {
		if d, _, ok := parseCursor(v); !ok || d.Before(floor) {
			delete(t.window, k)
		}
	}
}

// remembered is the lookback window as it stands at the end of the poll.
func (t *cursorTracker) remembered() map[string]string {
	if t.lookbackDays <= 0 || !t.dateOnly {
		return nil
	}
	t.prune()
	return t.window
}

// shiftDate moves an Edm.Date literal by n days.
func shiftDate(date string, n int) string {
	d, err := time.Parse(cursorDateLayout, date)
	if err != nil {
		return date
	}
	return d.AddDate(0, 0, n).Format(cursorDateLayout)
}

// aheadRecord is a record whose cursor lies after the tracker's ceiling.
type aheadRecord struct {
	Key    string // the record's id, for dedupe and the log
	Cursor string // the cursor value as Business Central wrote it
}

// cursorDateLayout is the OData v4 Edm.Date literal, which BC writes in
// responses and accepts unquoted in a $filter.
const cursorDateLayout = "2006-01-02"

// parseCursor reads a cursor value: an RFC 3339 DateTime, or an Edm.Date.
func parseCursor(s string) (t time.Time, dateOnly, ok bool) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, false, true
	}
	if t, err := time.Parse(cursorDateLayout, s); err == nil {
		return t, true, true
	}
	return time.Time{}, false, false
}

// isDateCursor reports whether s is an Edm.Date value.
func isDateCursor(s string) bool {
	_, dateOnly, ok := parseCursor(s)
	return ok && dateOnly
}

// dateCeiling is the latest date that may become a date watermark when the
// ceiling for a DateTime is now: the day before now's UTC date.
//
// A date has no time of day and the watermark is read back with `ge`, so
// nothing dated on or after it is lost. What the ceiling protects is a date
// ahead of the day BC itself is on. BC's local date is up to 14 hours ahead
// of or 12 behind UTC; a watermark on today's UTC date could be a day ahead
// of BC's today and hide the records BC stamps with its own date. Yesterday
// (UTC) is never ahead of BC's today in any time zone. The records dated
// after it are still sent, once, and are remembered like any future-dated
// record.
func dateCeiling(now time.Time) time.Time {
	u := now.UTC()
	return time.Date(u.Year(), u.Month(), u.Day()-1, 0, 0, 0, 0, time.UTC)
}

func (t *cursorTracker) observe(records []json.RawMessage, field string) []aheadRecord {
	var ahead []aheadRecord
	for _, rec := range records {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(rec, &fields); err != nil {
			continue
		}
		raw, ok := fields[field]
		if !ok {
			continue
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			continue
		}
		parsed, dateOnly, ok := parseCursor(s)
		if !ok {
			continue
		}
		key := recordKey(rec, fields)
		t.follow(key, s, parsed, dateOnly)
		if !t.ceiling.IsZero() {
			limit := t.ceiling
			if dateOnly {
				limit = dateCeiling(t.ceiling)
			}
			if parsed.After(limit) {
				ahead = append(ahead, aheadRecord{Key: key, Cursor: s})
				continue
			}
		}
		switch {
		case parsed.After(t.newest):
			t.newest, t.raw, t.dateOnly = parsed, s, dateOnly
			t.atWatermark = nil
			if dateOnly {
				t.atWatermark = map[string]string{key: s}
				t.keep(key, s, parsed)
			}
		case dateOnly && t.dateOnly && parsed.Equal(t.newest):
			t.atWatermark[key] = s
			t.keep(key, s, parsed)
		case dateOnly && t.dateOnly && t.lookbackDays > 0:
			t.keep(key, s, parsed)
		}
	}
	return ahead
}

// recordKey identifies a record across polls: its OData id, else its number,
// else a hash of the whole record (so an edit counts as a new record, which
// is right for an entity without an id).
func recordKey(rec json.RawMessage, fields map[string]json.RawMessage) string {
	for _, f := range []string{"id", "number"} {
		var s string
		if raw, ok := fields[f]; ok && json.Unmarshal(raw, &s) == nil && s != "" {
			return s
		}
	}
	sum := sha256.Sum256(rec)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (c *bcConsumer) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// observePage feeds a page the poll has handled to the watermark. A record
// dated after now does not move the watermark. It is published once; because
// the watermark stayed behind it, the filter returns it on every poll until
// the clock catches up, so it is remembered in ahead and unsent leaves it out
// while its cursor value is unchanged, including on the poll where the clock
// finally reaches it and it becomes the watermark. Edited again, its cursor
// changes and it goes out again.
//
// A record a few seconds ahead is BC's clock running ahead of this pod's: it
// is held one poll and passes quietly. Only one dated more than
// maxCursorSkew ahead is logged at Warn, as a likely bad stamp.
func (c *bcConsumer) observePage(cfg *BCConfig, w *cursorTracker, records []json.RawMessage,
	ahead map[string]string, logger *slog.Logger) {
	field := cfg.effectiveCursorField()
	for _, h := range w.observe(records, field) {
		ahead[h.Key] = h.Cursor
		if prev, ok := cfg.aheadSeen[h.Key]; ok && prev == h.Cursor {
			continue
		}
		t, dateOnly, ok := parseCursor(h.Cursor)
		if !ok {
			continue
		}
		// A DateTime is logged when more than maxCursorSkew ahead. A date
		// when it is later than tomorrow's UTC date: today's and tomorrow's
		// are just BC's own date in another time zone.
		warnAfter, layout := w.ceiling.Add(maxCursorSkew), time.RFC3339
		if dateOnly {
			warnAfter, layout = dateCeiling(w.ceiling).AddDate(0, 0, 2), cursorDateLayout
		}
		if !t.After(warnAfter) {
			continue
		}
		logger.Warn("Business Central record is dated in the future; "+
			"published, but the incremental watermark ignores it",
			"record_id", h.Key, "cursor_field", field,
			"cursor_value", h.Cursor, "bound", warnAfter.UTC().Format(layout))
	}
}

// unsent is the page without the records already sent with the cursor value
// they carry now (cfg.aheadSeen): the future-dated ones, the date watermark
// day, the lookback window, and the records on the last value read by a poll
// that stopped early.
func (c *bcConsumer) unsent(cfg *BCConfig, records []json.RawMessage) []json.RawMessage {
	field := cfg.effectiveCursorField()
	if len(cfg.aheadSeen) == 0 {
		return records
	}
	out := make([]json.RawMessage, 0, len(records))
	for _, rec := range records {
		var fields map[string]json.RawMessage
		if json.Unmarshal(rec, &fields) == nil {
			var cur string
			if raw, ok := fields[field]; ok && json.Unmarshal(raw, &cur) == nil {
				if prev, ok := cfg.aheadSeen[recordKey(rec, fields)]; ok && prev == cur {
					continue
				}
			}
		}
		out = append(out, rec)
	}
	return out
}

// warnAheadSize logs once when the remembered set grows past aheadWarnSize.
// For a DateTime cursor that is future-dated records. A last-modified stamp
// is only ever a little ahead, so a large set means cursor_field is a
// business date (a due date): every poll then re-reads all those records, and
// the checkpoint carries each one. For a date cursor it is the records dated
// on the watermark day and later, which every poll reads again.
func (c *bcConsumer) warnAheadSize(cfg *BCConfig, logger *slog.Logger) {
	if len(cfg.aheadSeen) <= aheadWarnSize {
		cfg.aheadWarned = false
		return
	}
	if cfg.aheadWarned {
		return
	}
	cfg.aheadWarned = true
	dateOnly := false
	for _, v := range cfg.aheadSeen { // one field, one type: any value tells
		dateOnly = isDateCursor(v)
		break
	}
	if dateOnly {
		logger.Warn("many Business Central records are dated on or after the date watermark; every poll "+
			"re-reads them and the checkpoint lists each one. A date cursor_field has no time of day, "+
			"so the whole watermark day is read again; a last-modified DateTime field avoids that",
			"cursor_field", cfg.effectiveCursorField(), "records", len(cfg.aheadSeen),
			"lookback_days", cfg.LookbackDays)
		return
	}
	logger.Warn("many Business Central records are dated in the future; every poll re-reads them. "+
		"Is cursor_field a last-modified field?",
		"cursor_field", cfg.effectiveCursorField(), "records", len(cfg.aheadSeen))
}

func sameAhead(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// loadAheadState reads the remembered far-future records back from the
// checkpoint row. Nothing remembered costs one re-send of each, not data.
func (c *bcConsumer) loadAheadState(ctx context.Context, tenantID, connID, nodeID string, logger *slog.Logger) map[string]string {
	seen := map[string]string{}
	if c.checkpoints == nil || nodeID == "" {
		return seen
	}
	cp, err := c.checkpoints.Get(ctx, tenantID, connID, nodeID)
	if err != nil {
		logger.Error("read Business Central cursor state; far-future records may be sent again", "error", err)
		return seen
	}
	if cp == nil || len(cp.State) == 0 {
		return seen
	}
	var st pictureState
	if err := json.Unmarshal(cp.State, &st); err != nil {
		logger.Error("parse Business Central cursor state; far-future records may be sent again", "error", err)
		return seen
	}
	if st.Ahead != nil {
		seen = st.Ahead
	}
	return seen
}

// loadCursor returns the node's checkpoint row (the watermark is its
// LastProcessedMessageID), or nil for a first run. A store that cannot be
// read is logged and treated as a first run: a full re-read is noisy, whereas
// refusing to poll is an outage.
func (c *bcConsumer) loadCursor(ctx context.Context, tenantID, connID, nodeID string, logger *slog.Logger) *checkpoint.Checkpoint {
	if c.checkpoints == nil || nodeID == "" {
		return nil
	}
	cp, err := c.checkpoints.Get(ctx, tenantID, connID, nodeID)
	if err != nil {
		logger.Error("read Business Central watermark; polling from the start", "error", err)
		return nil
	}
	return cp
}

// recovery describes how a fetch gets past a frozen watermark.
type recovery struct {
	// active: the stored watermark was frozen and this fetch reads from
	// somewhere else; the caller then stores an explicit watermark at the
	// end, so the frozen one cannot come back.
	active bool
	// bounded: the read starts shortly before LastProcessedAt rather than
	// from the start of the entity.
	bounded bool
	stored  string    // the frozen watermark as stored
	frozen  time.Time // it, parsed
}

// resaved reports whether a bounded recovery read saw a reason to distrust
// its window. The window rests on the frozen node never having saved after
// the poll that stored the frozen watermark. But the code before #591 did
// save again whenever it read an even later value (2099, then 2100), and
// then LastProcessedAt is that second save; records modified between the
// two saves are older than the window. The read itself shows the evidence:
// it returns every future-dated record, and a value more than maxCursorSkew
// ahead yet below the stored watermark is one the node once froze on, or
// was ahead of a freeze on. Then the caller falls back to a full read.
//
// Not detected: the first far-future record deleted since, or the same
// record moved from 2099 to 2100 (one value only). Over-detected: several
// far-future values already present when the node first froze (a full read
// that was not needed; the safe direction).
func (r recovery) resaved(ahead map[string]string, now time.Time) bool {
	if !r.bounded {
		return false
	}
	for _, v := range ahead {
		t, err := time.Parse(time.RFC3339, v)
		if err == nil && t.After(now.Add(maxCursorSkew)) && t.Before(r.frozen) {
			return true
		}
	}
	return false
}

// startCursor picks the watermark a fetch filters on, from the checkpoint
// row, and says whether this fetch recovers from a frozen one.
//
// Frozen means more than maxCursorSkew ahead of now. Since #591 the consumer
// never stores a watermark later than its own clock, so only the code before
// it (which took any value, 2099 included) leaves one. Such a node has read
// nothing since: every poll asked for records after 2099.
//
// Without pictures, the code before #591 saved the checkpoint only when the
// watermark moved, so its LastProcessedAt is when the frozen watermark was
// stored, and every record stamped before the poll that stored it was read
// by that poll or an earlier one. The recovery read starts
// frozenRecoveryMargin before it: it re-sends that hour and sends what the
// frozen node missed, not the whole entity.
//
// With pictures, every poll saved, so LastProcessedAt is the last poll and
// says nothing about when the node froze; the same is true when it is not
// set. Then the entity is read from the start. That re-sends everything once,
// which is costly, but resuming from "now minus a bound" instead would drop
// whatever was modified between the freeze and that bound, with nothing but a
// log line to show for it.
//
// A node that froze and then read an even later far-future value saved again
// then, so LastProcessedAt is that second save; recovery.resaved catches what
// it can of that case and turns it into a full read.
func (c *bcConsumer) startCursor(cfg *BCConfig, cp *checkpoint.Checkpoint, logger *slog.Logger) (string, recovery) {
	if cp == nil {
		return "", recovery{}
	}
	stored := cp.LastProcessedMessageID
	now := c.clock()
	t, err := time.Parse(time.RFC3339, stored)
	if err != nil || !t.After(now.Add(maxCursorSkew)) {
		return stored, recovery{}
	}
	rec := recovery{active: true, stored: stored, frozen: t}
	if cp.LastProcessedAt.IsZero() || cfg.Pictures || stateHasPictures(cp.State) {
		logger.Warn("stored Business Central watermark is in the future and the checkpoint does not say when "+
			"it was stored; reading the entity from the start, so every record is sent again once",
			"watermark", stored, "last_processed_at", cp.LastProcessedAt, "pictures", cfg.Pictures)
		return "", rec
	}
	from := cp.LastProcessedAt
	if from.After(now) {
		from = now
	}
	cursor := from.Add(-frozenRecoveryMargin).UTC().Format(time.RFC3339)
	logger.Warn("stored Business Central watermark is in the future; re-reading from shortly before it was stored. "+
		"Records modified in that hour are sent again",
		"watermark", stored, "last_processed_at", cp.LastProcessedAt, "resume_from", cursor)
	rec.bounded = true
	return cursor, rec
}

// stateHasPictures reports whether a checkpoint's state was ever saved by a
// node with pictures on: the picture state is written as "pictures", an
// object even when no record had one. (A node without pictures that
// remembers future-dated records writes "pictures":null.)
func stateHasPictures(state json.RawMessage) bool {
	var fields map[string]json.RawMessage
	if len(state) == 0 || json.Unmarshal(state, &fields) != nil {
		return false
	}
	v, ok := fields["pictures"]
	return ok && string(v) != "null"
}

// defaultSaveTimeout bounds one attempt to store a checkpoint.
const defaultSaveTimeout = 5 * time.Second

// pendingSave is a checkpoint that could not be stored; see BCConfig.unsaved.
type pendingSave struct {
	cursor  string
	replace bool
	count   int64
	state   json.RawMessage
	at      time.Time // when the poll finished, kept for a later flush
}

// saveProgress stores the watermark and the node's state in one checkpoint
// row. An empty cursor keeps the stored watermark, unless replace is set:
// then cursor is stored as given, "" included (the next poll reads from the
// start).
//
// A failed attempt is tried once more on a context that outlives ctx, so a
// poll cancelled by a stop right after it published still stores where it
// got to. Each attempt is bounded by saveTimeout, so a store that hangs
// cannot hold up the shutdown for more than two of them. The error of the
// second attempt is returned; the caller decides what a lost save costs.
func (c *bcConsumer) saveProgress(ctx context.Context, tenantID, connID, nodeID, cursor string, replace bool,
	count int64, state json.RawMessage, at time.Time, logger *slog.Logger) error {
	if c.checkpoints == nil || nodeID == "" {
		return nil
	}
	err := c.saveOnce(ctx, tenantID, connID, nodeID, cursor, replace, count, state, at)
	if err == nil {
		return nil
	}
	logger.Warn("save Business Central watermark failed; trying once more",
		"error", err, "poll_cancelled", ctx.Err() != nil)
	return c.saveOnce(context.WithoutCancel(ctx), tenantID, connID, nodeID, cursor, replace, count, state, at)
}

func (c *bcConsumer) saveOnce(ctx context.Context, tenantID, connID, nodeID, cursor string, replace bool,
	count int64, state json.RawMessage, at time.Time) error {
	timeout := c.saveTimeout
	if timeout <= 0 {
		timeout = defaultSaveTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if cursor == "" && !replace {
		// A store that cannot say what is stored must not be answered with an
		// empty watermark: that would erase it.
		cp, err := c.checkpoints.Get(ctx, tenantID, connID, nodeID)
		if err != nil {
			return fmt.Errorf("read the stored watermark: %w", err)
		}
		if cp != nil {
			cursor = cp.LastProcessedMessageID
		}
	}
	return c.checkpoints.Save(ctx, &checkpoint.Checkpoint{
		TenantID:               tenantID,
		ConnectionID:           connID,
		NodeID:                 nodeID,
		LastProcessedMessageID: cursor,
		LastProcessedAt:        at,
		MessageCount:           count,
		State:                  state,
	})
}

func (c *bcConsumer) get(ctx context.Context, tok *oauthcc.Client, fullURL string, pageSize int) ([]byte, error) {
	access, err := tok.Token(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Accept", "application/json")
	if pageSize > 0 {
		// A request, not a command: BC may cap it, and says what it applied in
		// the Preference-Applied response header. Whatever it settles on, a
		// page smaller than the result set is what produces @odata.nextLink.
		req.Header.Set("Prefer", fmt.Sprintf("odata.maxpagesize=%d", pageSize))
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &statusError{code: resp.StatusCode, status: resp.Status, body: strings.TrimSpace(string(body))}
	}
	return body, nil
}

// statusError is an API answer outside 2xx.
type statusError struct {
	code         int
	status, body string
}

func (e *statusError) Error() string { return fmt.Sprintf("business central %s: %s", e.status, e.body) }

// isBadRequest reports whether err is BC answering 400.
func isBadRequest(err error) bool {
	var se *statusError
	return errors.As(err, &se) && se.code == http.StatusBadRequest
}

func (c *bcConsumer) publishRecords(ctx context.Context, connID, tenantID, entity string, records []json.RawMessage) error {
	payload, err := json.Marshal(records)
	if err != nil {
		return err
	}
	env := envelope.New()
	env.TenantID = tenantID
	env.IntegrationID = connID
	env.ContentType = "application/json"
	env.Source = "business-central-consumer"
	env.Payload = payload
	env.PayloadSize = int64(len(payload))
	env.StepHistory = []string{"business-central-consumer"}
	env.Metadata = map[string]interface{}{"entity": entity, "record_count": len(records)}
	return c.publish(ctx, env)
}

// --- config helpers ---

func (cfg *BCConfig) effectiveEntity() string {
	if cfg.Entity != "" {
		return strings.Trim(cfg.Entity, "/")
	}
	return defaultEntity
}

func (cfg *BCConfig) effectiveScope() string {
	if cfg.Scope != "" {
		return cfg.Scope
	}
	return defaultScope
}

func (cfg *BCConfig) effectiveTokenURL() string {
	if cfg.TokenURL != "" {
		return cfg.TokenURL
	}
	return fmt.Sprintf("https://login.microsoftonline.com/%s/oauth2/v2.0/token", cfg.AADTenantID)
}

// normalise strips surrounding whitespace from the fields that end up in a
// URL or a header.
//
// A GUID pasted out of the Azure portal arrives with a trailing space more
// often than not, and the tenant id goes straight into the API path: Entra
// accepted it, Business Central answered `400 RequestDataInvalid`, and
// nothing in that message points at a space you cannot see. The client secret
// is deliberately left alone — it is opaque, and trimming a credential is a
// guess about its contents rather than about its shape.
func (cfg *BCConfig) normalise() {
	for _, f := range []*string{
		&cfg.AADTenantID, &cfg.Environment, &cfg.CompanyID, &cfg.ClientID,
		&cfg.Entity, &cfg.Filter, &cfg.CursorField,
		&cfg.APIBaseURL, &cfg.TokenURL, &cfg.Scope,
	} {
		*f = strings.TrimSpace(*f)
	}
}

func (cfg *BCConfig) effectiveCursorField() string {
	if cfg.CursorField != "" {
		return cfg.CursorField
	}
	return defaultCursorField
}

// effectiveLookback is lookback_days as the poll uses it: 0 without
// incremental, where there is no watermark to look back from.
func (cfg *BCConfig) effectiveLookback() int {
	if !cfg.Incremental || cfg.LookbackDays < 0 {
		return 0
	}
	return cfg.LookbackDays
}

// validateLookback rejects a lookback_days outside 0..maxLookbackDays. It
// runs at start and on every fetch, like validatePictures. The management API
// does not look inside the business_central block, so this is the only check.
func (cfg *BCConfig) validateLookback() error {
	if cfg.LookbackDays < 0 || cfg.LookbackDays > maxLookbackDays {
		return fmt.Errorf("lookback_days must be between 0 and %d (is %d)", maxLookbackDays, cfg.LookbackDays)
	}
	return nil
}

// filterWithCursor composes the configured $filter with the incremental
// watermark. The configured filter is parenthesised so an `or` inside it
// cannot swallow the cursor clause: `a or b and cursor` binds as
// `a or (b and cursor)`, which would re-read everything matching `a`.
//
// `gt` rather than `ge` for a DateTime: the watermark is the newest value
// already published, so `ge` would redeliver it on every poll forever. The
// cost is a record written in the same instant as the watermark but after the
// fetch read it — BC timestamps to the millisecond, so that is a narrow
// window, and it is the standard trade for a timestamp watermark.
//
// A date (Edm.Date, `2026-10-29`, written without quotes in OData v4) has no
// time of day: `gt` would hide every record added later on the watermark day.
// So it is `ge`, and the consumer leaves out the records of that day it has
// already sent (cursorTracker.atWatermark, cfg.aheadSeen).
func (cfg *BCConfig) filterWithCursor(cursor string) string {
	if cursor == "" {
		return cfg.Filter
	}
	op := "gt"
	if isDateCursor(cursor) {
		op = "ge"
	}
	clause := fmt.Sprintf("%s %s %s", cfg.effectiveCursorField(), op, cursor)
	if cfg.Filter == "" {
		return clause
	}
	return fmt.Sprintf("(%s) and %s", cfg.Filter, clause)
}

// companyURL is the API v2.0 root scoped to the company.
func (cfg *BCConfig) companyURL() string {
	return fmt.Sprintf("%s/companies(%s)", strings.TrimRight(cfg.apiRoot(), "/"), cfg.CompanyID)
}

// entityURL builds the first-page API v2.0 URL, scoped to the company. A
// non-empty cursor narrows it to what changed since the last complete fetch.
func (cfg *BCConfig) entityURL(cursor string) string {
	return cfg.pollURL(cursor, false)
}

// pollURL is entityURL, ordered by cursor_field ascending when ordered is set
// (#733). $orderby is its own query option, so a configured filter is not
// touched by it.
func (cfg *BCConfig) pollURL(cursor string, ordered bool) string {
	u := fmt.Sprintf("%s/%s", cfg.companyURL(), cfg.effectiveEntity())
	var q []string
	if filter := cfg.filterWithCursor(cursor); filter != "" {
		q = append(q, "$filter="+url.QueryEscape(filter))
	}
	if ordered {
		q = append(q, "$orderby="+url.QueryEscape(cfg.effectiveCursorField()+" asc"))
	}
	if len(q) > 0 {
		u += "?" + strings.Join(q, "&")
	}
	return u
}

// probeURL asks for the first record of the entity under the configured
// filter, ordered by cursor_field in direction dir (asc or desc). See
// probeOrder.
func (cfg *BCConfig) probeURL(dir string) string {
	u := fmt.Sprintf("%s/%s?", cfg.companyURL(), cfg.effectiveEntity())
	if cfg.Filter != "" {
		u += "$filter=" + url.QueryEscape(cfg.Filter) + "&"
	}
	return u + "$orderby=" + url.QueryEscape(cfg.effectiveCursorField()+" "+dir) + "&$top=1"
}

// --- DB ---

// getConfig loads the connection, resolves *_secret_id references, and extracts
// its Business Central consumer node config.
// lint:tenant-ok — lookup is scoped by (id, tenant_id).
func (c *bcConsumer) getConfig(ctx context.Context, connectionID, tenantID string) (*BCConfig, error) {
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
		if json.Unmarshal(n.Config, &kind) != nil || kind.Type != "business_central" {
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
		if nc.Type == "business_central" && nc.BusinessCentral != nil {
			nc.BusinessCentral.NodeID = n.ID
			nc.BusinessCentral.normalise()
			return nc.BusinessCentral, nil
		}
	}
	return nil, errors.New("no business_central consumer node found")
}
