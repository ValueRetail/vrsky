package sdk

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"golang.org/x/sync/semaphore"

	"github.com/ValueRetail/vrsky/pkg/component"
	"github.com/ValueRetail/vrsky/pkg/objectstore"
	"github.com/ValueRetail/vrsky/pkg/workerauth"
)

// Resources are the wired dependencies the SDK runner hands a connector at
// Configure time. DB is nil when DATABASE_URL is unset; connectors that need
// per-connection config from the management database use it. Health is the
// running health/metrics server (already started) so a connector can flip
// readiness if it wants.
//
// NATS is the live connection (never nil). Most connectors never touch it —
// producers/filters/converters get their subscription from the runner, and a
// simple consumer just calls the injected publish func. It's exposed for
// fleet-style consumers that need the control plane directly: subscribing to
// command subjects (vrsky.commands.*.connection.{start,stop}) or running their
// own durable JetStream subscriptions (e.g. tenant-consumer's cross-tenant
// bridge). Prefer the injected publish func over NATS for emitting data.
type Resources struct {
	Logger *slog.Logger
	DB     *sql.DB
	NATS   *nats.Conn
	Health *healthToggle

	// payloadStore + inlineMaxBytes drive the large-payload claim-check (see
	// payloadstore.go). Unexported so connectors can't reach the store or rewrite
	// the thresholds — offload policy stays owned by the SDK publish/consume path.
	// payloadStore is nil when unconfigured. The threshold alone is readable via
	// InlineMaxBytes(), which a streaming connector needs to branch at the same
	// point the SDK does.
	payloadStore      objectstore.ObjectStore
	inlineMaxBytes    int
	rehydrateMaxBytes int64

	// dispatchBackoff is the redelivery schedule WithDispatchBackoff set, or
	// nil for the messaging default.
	dispatchBackoff []time.Duration

	// dispatchConcurrency is how many messages the dispatch durable handles
	// at once, for different connections (#778): WithDispatchConcurrency,
	// else WORKER_DISPATCH_CONCURRENCY, else defaultDispatchConcurrency.
	dispatchConcurrency int

	// buffered is the memory budget for rehydrated (offloaded, buffered)
	// payloads, in bytes: rehydrateMaxBytes. The cap (128 MiB) is sized for a
	// worker that holds one such payload at a time; concurrent dispatch must
	// not multiply it (#778). nil: no budget (tests that build Resources by
	// hand). See newBufferBudget.
	buffered *semaphore.Weighted
}

// InlineMaxBytes reports the payload size above which the SDK offloads to the
// payload store instead of putting the bytes on the message bus. A streaming
// connector uses it to decide when streaming is worth it: at or below this size
// the plain publish path is simpler and keeps the UI's data-structure preview
// working, above it the payload would be offloaded anyway, so streaming avoids
// ever holding it in memory.
func (r *Resources) InlineMaxBytes() int { return r.inlineMaxBytes }

// healthToggle is the narrow slice of the health server connectors may touch.
type healthToggle struct {
	setReady func(bool)
	addCheck func(name string, fn func(ctx context.Context) error)
}

// SetReady marks the worker ready/not-ready for traffic (Kubernetes readiness).
func (h *healthToggle) SetReady(ready bool) {
	if h != nil && h.setReady != nil {
		h.setReady(ready)
	}
}

// AddReadinessCheck registers an upstream dependency check run on every
// readiness probe (/readyz). The runner already registers NATS (and DB when
// configured); a connector can add its own (e.g. broker reachability).
func (h *healthToggle) AddReadinessCheck(name string, fn func(ctx context.Context) error) {
	if h != nil && h.addCheck != nil {
		h.addCheck(name, fn)
	}
}

type httpRoute struct {
	pattern string
	handler http.Handler
}

// baseKit is the shared embeddable state behind BaseProducer / BaseConsumer /
// BaseFilter / BaseConverter. It satisfies the bulk of component.Component
// (Name/Version/Start/Stop/Health) so connector authors implement only their
// role method(s) + Configure. Each Base* supplies its own Type().
type baseKit struct {
	name    string
	version string
	log     *slog.Logger

	mu     sync.Mutex
	routes []httpRoute

	healthy atomic.Bool
}

// init is called by the runner to seed the shared fields.
func (b *baseKit) init(name string, log *slog.Logger) {
	b.name = name
	if b.version == "" {
		b.version = "1.0.0"
	}
	b.log = log
	b.healthy.Store(true)
}

// Name returns the connector's name (used as the JetStream durable name).
func (b *baseKit) Name() string { return b.name }

// Version returns the connector version (default "1.0.0").
func (b *baseKit) Version() string {
	if b.version == "" {
		return "1.0.0"
	}
	return b.version
}

// Log returns the connector's structured logger (never nil).
func (b *baseKit) Log() *slog.Logger {
	if b.log != nil {
		return b.log
	}
	return slog.Default()
}

// Start / Stop are no-ops by default — the SDK runner owns lifecycle. A
// connector may override them if it has its own resources to open/close.
func (b *baseKit) Start(ctx context.Context) error { return nil }
func (b *baseKit) Stop(ctx context.Context) error  { return nil }

// Health reports liveness. Defaults to healthy; SetUnhealthy flips it.
func (b *baseKit) Health() component.HealthStatus {
	if b.healthy.Load() {
		return component.HealthHealthy
	}
	return component.HealthUnhealthy
}

// SetUnhealthy marks the connector unhealthy (liveness probe will fail).
func (b *baseKit) SetUnhealthy() { b.healthy.Store(false) }

// RegisterHTTPHandler registers an extra HTTP handler the runner will serve on
// the worker's auxiliary HTTP port (WORKER_HTTP_PORT). This is the hook
// file-producer uses to keep its /files management API on the same binary
// without the SDK needing to know about it.
func (b *baseKit) RegisterHTTPHandler(pattern string, h http.Handler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.routes = append(b.routes, httpRoute{pattern: pattern, handler: h})
}

// RegisterInternalHTTPHandler registers an aux-port handler that only the
// management API may call: the editor endpoints (/test-connection/,
// /sample-data/, /schema/) that dial a host from the body and resolve the
// body's tenant's secrets. The request must carry the WORKER_AUX_TOKEN the API
// sends (pkg/workerauth); without one configured, every call is refused (#753).
func (b *baseKit) RegisterInternalHTTPHandler(pattern string, h http.Handler) {
	b.RegisterHTTPHandler(pattern, workerauth.Require(pattern, h, b.Log()))
}

func (b *baseKit) httpRoutes() []httpRoute {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]httpRoute, len(b.routes))
	copy(out, b.routes)
	return out
}
