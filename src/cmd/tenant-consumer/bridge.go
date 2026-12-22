package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/ValueRetail/vrsky/pkg/claimcheck"
	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/fieldfilter"
	// lint:connector-ok — the cross-tenant bridge owns its own durable
	// subscriptions on the *source* tenant's stream, which the SDK's single
	// command-driven subscription model does not cover. Importing pkg/messaging
	// directly here is deliberate; see runBridge below.
	"github.com/ValueRetail/vrsky/pkg/messaging"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
)

// bridge carries the shared pipelines' copies into one connection of the
// receiving workspace, under one data-sharing agreement.
type bridge struct {
	s              *tenantConsumer
	connectionID   string // the receiving connection
	tenantID       string // the receiving workspace
	sourceTenantID string
	agreement      *agreement
	watch          *agreementWatch
	carries        map[string]bool // the shared pipelines' subjects
	dlq            *messaging.Publisher
	logger         *slog.Logger

	// routes holds the last reading of each shared pipeline (#984), read
	// again with the agreement; see readShared.
	routesMu sync.Mutex
	routes   map[string]cachedPipeline

	ctx    context.Context
	end    context.CancelCauseFunc // ends the bridge, the agreement's end as the cause
	halted chan struct{}           // closed once no subscription fetches any more
}

// runBridge carries the pipelines the agreement names into the receiving
// connection until ctx ends, or until the agreement ends or changes.
func (s *tenantConsumer) runBridge(ctx context.Context, own *activeConn, connectionID, tenantID string, config *TenantConsumerConfig) {
	logger := s.logger.With(
		"connection_id", connectionID,
		"tenant_id", tenantID,
		"source_tenant_id", config.SourceTenantID,
	)

	agreed, err := s.awaitAgreement(ctx, tenantID, config)
	if err != nil {
		logger.Error("Could not start the bridge", "error", err)
		reason := "the data-sharing agreement could not be read"
		if errors.Is(err, errNoAgreement) {
			reason = errNoAgreement.Error()
		}
		s.endBridge(own, connectionID, tenantID, "error", reason, logger)
		return
	}
	logger = logger.With("agreement_id", agreed.ID)
	pipelines, err := agreed.pipelines(config.SourceConnectionID)
	if err != nil {
		logger.Error("The agreement does not cover what the node reads",
			"source_connection_id", config.SourceConnectionID, "error", err)
		s.endBridge(own, connectionID, tenantID, "error", err.Error(), logger)
		return
	}

	js, err := s.nc.JetStream()
	if err != nil {
		logger.Error("JetStream context", "error", err)
		s.endBridge(own, connectionID, tenantID, "error", "could not subscribe to the source pipeline", logger)
		return
	}

	recheck := s.recheckEvery
	if recheck <= 0 {
		recheck = agreementRecheck
	}
	bctx, end := context.WithCancelCause(ctx)
	defer end(nil)
	b := &bridge{
		s: s, connectionID: connectionID, tenantID: tenantID, sourceTenantID: config.SourceTenantID,
		agreement: agreed,
		// Read again by its id, so that another agreement between the two
		// workspaces neither keeps this bridge running nor ends it.
		watch: &agreementWatch{started: agreed, readAt: agreed.readAt, maxAge: recheck, read: func() (*agreement, error) {
			return s.readAgreement(tenantID, config.SourceTenantID, agreed.ID, config.SourceConnectionID)
		}},
		carries: make(map[string]bool, len(pipelines)),
		dlq:     messaging.NewPublisher(js),
		logger:  logger,
		ctx:     bctx, end: end, halted: make(chan struct{}),
	}
	for _, p := range pipelines {
		b.carries[messaging.DataSubject(config.SourceTenantID, p)] = true
	}

	subs, err := b.subscribe(js, pipelines, config.SourceConnectionID != "")
	if err == nil {
		logger.Info("Bridge active, listening for data", "pipelines", pipelines)
		go b.recheck(recheck)
		for _, p := range pipelines {
			b.replayOrTrigger(p)
		}
		<-bctx.Done()
	}
	for _, sub := range subs {
		sub.Halt()
	}
	close(b.halted)
	for _, sub := range subs {
		sub.Stop()
	}

	if err != nil {
		logger.Error("Failed to subscribe to the source pipelines", "error", err)
		s.endBridge(own, connectionID, tenantID, "error", "could not subscribe to the source pipeline", logger)
		return
	}
	if cause := context.Cause(bctx); isOver(cause) {
		logger.Warn("Bridge ended by its agreement", "reason", cause)
		s.endBridge(own, connectionID, tenantID, "stopped", cause.Error(), logger)
	}
	logger.Info("Bridge stopped")
}

// subscribe reads each pipeline through a durable of its own, filtered to that
// pipeline's subject. It returns the subscriptions made, also with an error.
//
// A bridge whose node names its pipeline uses the durable
// tenant-bridge-<connection>. One that carries every shared pipeline uses
// tenant-bridge-<connection>-<pipeline> for each. If such a bridge also has the
// first durable, from before it had one per pipeline, that one is not read and
// what it holds pending is not delivered; JetStream removes it after
// messaging.ConsumerInactiveThreshold. Until then its ack floor tells what the
// bridge already carried: the durables per pipeline start at the beginning of
// the stream, and handle skips what lies at or below the floor.
func (b *bridge) subscribe(js nats.JetStreamContext, pipelines []string, named bool) ([]*messaging.Subscriber, error) {
	first := "tenant-bridge-" + b.connectionID
	var floor uint64
	if !named {
		switch ci, err := js.ConsumerInfo(messaging.MainStreamName, first); {
		case err == nil:
			floor = ci.AckFloor.Stream
		case !errors.Is(err, nats.ErrConsumerNotFound) && !errors.Is(err, nats.ErrStreamNotFound):
			return nil, fmt.Errorf("read the position of %s: %w", first, err)
		}
	}
	var subs []*messaging.Subscriber
	for _, p := range pipelines {
		durable := first
		if !named {
			durable += "-" + p
		}
		sub, err := messaging.Subscribe(js, messaging.SubscriberOpts{
			DurableName:   durable,
			FilterSubject: messaging.DataSubject(b.sourceTenantID, p),
			Logger:        b.logger,
		}, func(ctx context.Context, msg *nats.Msg) error { return b.handle(ctx, msg, floor) })
		if err != nil {
			return subs, fmt.Errorf("subscribe to pipeline %s: %w", p, err)
		}
		subs = append(subs, sub)
	}
	return subs, nil
}

// recheck reads the agreement on a timer, so that a bridge with no traffic
// ends too.
func (b *bridge) recheck(every time.Duration) {
	for sleep(b.ctx, every) {
		err := b.watch.check()
		if isOver(err) {
			b.end(err)
			return
		}
		if err != nil {
			b.logger.Warn("Could not read the data-sharing agreement; messages wait until it can be read", "error", err)
		}
	}
}

// agreed returns nil once the agreement is known to stand. While it cannot be
// read the caller waits, and the message it holds stays in flight; it is
// neither passed on nor dead-lettered for that. It returns an error when the
// agreement is over or the bridge is stopping.
func (b *bridge) agreed() error {
	for {
		err := b.watch.check()
		if err == nil {
			return nil
		}
		if isOver(err) {
			b.end(err)
		} else {
			b.logger.Warn("Could not read the data-sharing agreement; holding the message", "error", err)
			if sleep(b.ctx, agreementRetryWait) {
				continue
			}
		}
		return err
	}
}

// handle takes one copy from a source pipeline. nil acks it; an error brings
// it back.
func (b *bridge) handle(ctx context.Context, msg *nats.Msg, floor uint64) error {
	// The durable may still hold copies it took under another filter: the node
	// named another pipeline then.
	if !b.carries[msg.Subject] {
		b.logger.Info("Skipping a copy from a pipeline this bridge does not carry")
		return nil
	}
	meta, err := msg.Metadata()
	if err != nil {
		return fmt.Errorf("message metadata: %w", err)
	}
	if meta.Sequence.Stream <= floor {
		return nil // carried before this pipeline had its own durable
	}
	if err := b.agreed(); err != nil {
		// Nothing more is fetched once the bridge has halted, so the copy is
		// NAK'd once and waits in the durable.
		<-b.halted
		return err
	}
	var env envelope.Envelope
	if err := json.Unmarshal(msg.Data, &env); err != nil {
		b.logger.Error("Failed to unmarshal envelope", "error", err)
		return nil
	}
	// Only the copies the shared pipeline's destinations take (#984).
	pipeline := strings.TrimPrefix(msg.Subject, messaging.DataSubject(b.sourceTenantID, ""))
	carry, err := b.takes(pipeline, &env)
	if err != nil {
		<-b.halted
		return err
	}
	if !carry {
		b.logger.Debug("Skipping a copy the shared pipeline's destinations do not take", "source_connection_id", pipeline)
		return nil
	}
	// The wait for the pipeline can take longer than a reading of the
	// agreement is good for.
	if err := b.agreed(); err != nil {
		<-b.halted
		return err
	}
	return b.forward(ctx, &env, fmt.Sprintf("%s-%d", meta.Stream, meta.Sequence.Stream),
		meta.NumDelivered >= messaging.MaxDeliveryAttempts)
}

// endBridge removes a bridge that ended on its own from activeBridges and
// writes the connection's status and reason, unless a newer start owns the
// entry, and with it the status, by now (#408, #456).
func (s *tenantConsumer) endBridge(own *activeConn, connectionID, tenantID, status, reason string, logger *slog.Logger) {
	ended, ok := s.dropActive(connectionID, tenantID, own)
	if !ok {
		logger.Info("A newer start owns the connection; leaving its status alone")
		return
	}
	ended.Write(func() {
		if err := s.writeBridgeEnd(connectionID, tenantID, status, reason); err != nil {
			logger.Error("Could not write why the bridge ended", "status", status, "reason", reason, "error", err)
		}
	})
}

// forward filters one source envelope and publishes it into the receiving
// pipeline. copyID names the source copy in the dead-letter queue's duplicate
// window. Returns nil for what a retry cannot change and the error for what
// it can, so the caller NAKs and the message is redelivered rather than lost.
func (b *bridge) forward(ctx context.Context, env *envelope.Envelope, copyID string, lastAttempt bool) error {
	if env.PayloadRef != "" {
		// One offloaded payload at a time in this worker, whole in memory
		// until it is published.
		b.s.largeMu.Lock()
		defer b.s.largeMu.Unlock()
		reason, err := b.load(env)
		if err != nil && (!lastAttempt || b.ctx.Err() != nil) {
			return err
		}
		if reason != "" {
			return b.refuse(ctx, copyID, reason)
		}
		// The wait and the load can take longer than a reading is good for.
		if err := b.agreed(); err != nil {
			return err
		}
	}

	payload := env.Payload
	if b.agreement.hasFieldRules() {
		filtered, err := fieldfilter.Filter(env.Payload, b.agreement.AllowedFields, b.agreement.DeniedFields)
		if err != nil {
			return b.refuse(ctx, copyID, "not passed on: the data-sharing agreement has field rules, and "+err.Error())
		}
		payload, env.Payload = filtered, nil
	}

	// A new envelope for the receiving pipeline. It starts there as a copy of
	// its tenant source: no _last_processed_by, and of the source copy's
	// metadata only what carriedMetadata keeps (#984).
	newEnv := &envelope.Envelope{
		ID:            uuid.New().String(),
		TenantID:      b.tenantID,
		IntegrationID: b.connectionID,
		Payload:       payload,
		PayloadSize:   int64(len(payload)),
		ContentType:   env.ContentType,
		Source:        "tenant-consumer:" + b.sourceTenantID,
		CurrentStep:   0,
		StepHistory:   []string{"tenant-consumer"},
		Metadata:      carriedMetadata(env.Metadata),
		CreatedAt:     time.Now().UTC(),
	}

	// Publish to the target tenant's pipeline stream via the SDK's injected
	// publish func (the one data-emit path). It also writes the target
	// connection's last_payload (the UI's data-structure preview),
	// tenant-scoped, one write per connection per 30 s.
	if err := b.s.publish(ctx, newEnv); err != nil {
		b.logger.Error("Failed to publish to target tenant via JetStream", "error", err)
		return err
	}

	b.logger.Info("Bridged envelope",
		"source_envelope_id", env.ID,
		"new_envelope_id", newEnv.ID,
		"payload_size", len(payload))
	return nil
}

// maxPayload is the most a bridge loads of one offloaded payload, half the
// platform's default cap: it holds the payload and its filtered copy at once,
// in a worker with a 512 MiB limit that runs every bridge.
const maxPayload = 64 << 20

// payloadCap is the configured cap, at most maxPayload. Zero or less means no
// cap is configured.
func payloadCap(configured int64) int64 {
	if configured <= 0 {
		return maxPayload
	}
	return min(configured, maxPayload)
}

// load reads an offloaded payload (claim-check) into env. On failure it
// returns what to tell the receiving workspace if the copy is given up, and an
// error when a retry can help.
func (b *bridge) load(env *envelope.Envelope) (reason string, err error) {
	if !strings.HasPrefix(env.PayloadRef, "spill/"+b.sourceTenantID+"/") {
		b.logger.Error("Offloaded payload is not the source workspace's", "source_envelope_id", env.ID)
		return "not passed on: its payload is not stored under the source workspace", nil
	}
	if limit := b.s.rehydrateMax; env.PayloadSize > limit {
		return fmt.Sprintf("not passed on: its payload is larger than the %d MiB a bridge can carry", limit>>20), nil
	}
	if err := claimcheck.Rehydrate(b.ctx, b.s.spill, env, b.s.rehydrateMax); err != nil {
		b.logger.Error("Could not load an offloaded payload", "source_envelope_id", env.ID, "error", err)
		return "not passed on: its payload could not be loaded from storage", err
	}
	return "", nil
}

// refusedBy marks a refused copy's entry in the dead-letter queue as processed
// by a node no pipeline has. A retry of the entry puts it back on the
// receiving pipeline, where every node then leaves it alone instead of sending
// an empty message.
const refusedBy = "tenant-bridge-refused"

// refuse dead-letters a copy that may not be passed on. The entry goes to the
// receiving connection's queue, where its workspace sees it, and carries the
// reason and nothing of the copy: not its payload, metadata or id.
func (b *bridge) refuse(ctx context.Context, copyID, reason string) error {
	env := envelope.New()
	env.TenantID = b.tenantID
	env.IntegrationID = b.connectionID
	env.Source = "tenant-consumer:" + b.sourceTenantID
	env.StepHistory = []string{"tenant-consumer"}
	env.Metadata = map[string]interface{}{"_last_processed_by": refusedBy}
	env.LastError = reason
	body, err := envelope.Marshal(env)
	if err != nil {
		return fmt.Errorf("marshal the refused copy's entry: %w", err)
	}
	headers := nats.Header{}
	headers.Set("X-Vrsky-Last-Error", reason)
	headers.Set("X-Vrsky-Delivered", "1")
	headers.Set("X-Vrsky-Worker", "tenant-consumer")
	ctx, cancel := context.WithTimeout(ctx, messaging.DLQPublishTimeout)
	defer cancel()
	if err := b.dlq.PublishToDLQ(ctx, b.tenantID, b.connectionID, copyID+"-"+b.connectionID, body, headers); err != nil {
		return fmt.Errorf("dead-letter a refused copy: %w", err)
	}
	b.logger.Warn("Copy not passed on; the reason is in the receiving connection's dead-letter queue", "reason", reason)
	return nil
}

// replayOrTrigger replays the pipeline's cached payload when the bridge
// carries it, or else asks the pipeline to run again, if it is running. It
// never reads another pipeline's cache.
func (b *bridge) replayOrTrigger(pipelineID string) {
	logger := b.logger.With("source_connection_id", pipelineID)
	if err := b.agreed(); err != nil {
		return
	}
	shared, err := b.awaitShared(pipelineID)
	if err != nil {
		return
	}
	// Scoped to the source tenant, so a connection id from another tenant can
	// never be read.
	var lastPayload []byte
	_ = b.s.db.QueryRow("SELECT last_payload FROM connections WHERE id = $1 AND tenant_id = $2 AND last_payload IS NOT NULL", pipelineID, b.sourceTenantID).Scan(&lastPayload)
	var env *envelope.Envelope
	if lastPayload != nil {
		env = &envelope.Envelope{}
		if err := json.Unmarshal(lastPayload, env); err != nil {
			logger.Error("Cached data is not an envelope", "error", err)
			return
		}
	}
	// The waits above can take longer than a reading of the agreement is
	// good for.
	if err := b.agreed(); err != nil {
		return
	}
	// The cache holds a copy from the pipeline's source. When its
	// destinations take another node's copies instead, it is not replayed
	// (#984).
	if env != nil && shared.route.takes(lastProcessedBy(env)) {
		// Best-effort: this isn't on the JetStream ack path, so log a failure
		// rather than NAK.
		if err := b.forward(b.ctx, env, "replay-"+pipelineID, true); err != nil {
			logger.Error("Failed to replay cached data from source", "error", err)
			return
		}
		logger.Info("Replayed cached data from source")
		return
	}
	// Only a running pipeline is asked to run.
	if !shared.running {
		logger.Info("No cached data to replay, and the source pipeline is not running; not asking it to run")
		return
	}
	logger.Info("No cached data to replay, triggering source pipeline")
	b.s.triggerSourcePipeline(b.sourceTenantID, pipelineID, logger)
}

// triggerSourcePipeline sends a start command to re-run a source pipeline
func (s *tenantConsumer) triggerSourcePipeline(sourceTenantID, sourceConnectionID string, logger *slog.Logger) {
	cmd := struct {
		ConnectionID string `json:"connection_id"`
		TenantID     string `json:"tenant_id"`
	}{
		ConnectionID: sourceConnectionID,
		TenantID:     sourceTenantID,
	}
	data, err := json.Marshal(cmd)
	if err != nil {
		logger.Error("Failed to marshal trigger command", "error", err)
		return
	}
	topic := fmt.Sprintf("vrsky.commands.%s.connection.start", sourceTenantID)
	if err := s.nc.Publish(topic, data); err != nil {
		logger.Error("Failed to trigger source pipeline", "error", err, "topic", topic)
		return
	}
	logger.Info("Triggered source pipeline re-run", "source_connection_id", sourceConnectionID, "topic", topic)
}
