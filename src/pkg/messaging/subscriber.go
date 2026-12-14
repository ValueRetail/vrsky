package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/ValueRetail/vrsky/pkg/safeurl"
)

// Handler is the callback shape data-flow workers implement.
// Returning nil acks the message. Returning a non-nil error NAKs it so that it
// comes back after the next step of the backoff schedule (see retryWait);
// after MaxDeliveryAttempts the message moves to the DLQ. An error that asks
// for a longer wait (it, or an error in its tree, has a method
// RetryDelay() time.Duration, as sdk.RateLimited's does) gets that wait. An
// error that asks to be dead-lettered now (IsDeadLetterNow, as sdk.DeadLetter's
// does) is copied to the DLQ on the delivery that returned it.
// A panic is recovered and handled as a returned error, the last delivery
// included (#811). The handler runs at most MaxDeliveryAttempts times for a
// message: a further delivery (ConsumerMaxDeliver) only copies it to the DLQ
// (#832).
type Handler func(ctx context.Context, msg *nats.Msg) error

// SubscriberOpts configures a per-worker subscription on the main stream.
type SubscriberOpts struct {
	// DurableName is the JetStream consumer name. MUST be stable across
	// restarts of the worker — that is how JS knows which messages have
	// already been acked. Convention: the worker's service name
	// ("data-filter", "http-producer", ...).
	DurableName string

	// FilterSubject narrows what this consumer receives. Default is
	// MainSubjectAll ("vrsky.data.>"), which is what every data-flow
	// worker uses today. Override only if you want a subset.
	FilterSubject string

	// MaxAckPending caps the in-flight count per consumer. Higher = more
	// parallelism per worker; lower = tighter back-pressure.
	MaxAckPending int

	// AckWait is how long JS waits for an Ack before redelivering. It is the
	// crash-recovery window, NOT the per-message time budget: from receipt
	// until a message is settled, the subscriber sends periodic InProgress
	// heartbeats that reset this timer (#139, #778), so a handler may
	// legitimately run (and a message wait its turn) far longer than
	// AckWait without triggering a duplicate delivery. Leave it small for fast
	// recovery when a worker actually dies. Raising it is allowed (see the
	// Backoff[0] alignment note in Subscribe) and reconciles an existing
	// durable in place.
	AckWait time.Duration

	// Backoff overrides the default redelivery schedule. Backoff[0] doubles as
	// the consumer's effective AckWait in JetStream (see Subscribe).
	Backoff []time.Duration

	// HeartbeatInterval overrides how often an in-flight message is marked
	// InProgress to reset its AckWait timer (#139). Default: AckWait/2, floored
	// at 250ms. Must be < AckWait or redelivery can fire between heartbeats.
	HeartbeatInterval time.Duration

	// MaxDelayed caps how many messages this subscriber may hold NAK'd with a
	// delay at once, and MaxDelayedPerConnection how many of those may belong
	// to one connection. A message waiting out its retry delay keeps one of
	// the durable's MaxAckPending slots, and producer durables are shared by
	// every connection of a type: without a cap, one tenant's dead target
	// could hold every slot and stall everyone (#794). A failed message over
	// either cap is NAK'd without a delay instead, the behaviour before #794.
	// Defaults: MaxAckPending/4 and half of that (8 and 4 with 32), at least 1.
	MaxDelayed              int
	MaxDelayedPerConnection int

	// Concurrency is how many handlers may run at once (#778). Messages of
	// one connection (tenant and connection, from the subject) still run one
	// at a time, in the order this subscriber received them; only different
	// connections run side by side, so one slow delivery holds up its own
	// connection and not every other one. 0 or 1 is the old serial loop, the
	// default. Capped at MaxAckPending. Handlers must be safe to call from
	// several goroutines at once, for different connections.
	Concurrency int

	// DeliverPolicy sets where a NEWLY CREATED consumer starts. The zero
	// value is JetStream's default, DeliverAll: everything still in the
	// stream, which is the replay a restarted worker relies on. A consumer
	// created for something that joined late — an agent added to a group
	// while its pipeline runs — wants nats.DeliverNewPolicy instead, or it
	// would receive up to MainRetention of history. It is fixed at creation
	// and ignored for an existing consumer.
	DeliverPolicy nats.DeliverPolicy

	// Logger receives structured warnings on NAK/redelivery/DLQ events.
	Logger *slog.Logger
}

// DeleteConsumer removes a durable for good. Callers use it when the owner is
// gone for good too — a revoked agent's per-member consumer — so nothing keeps
// holding messages for it until the inactive threshold. A missing consumer is
// not an error.
func DeleteConsumer(js nats.JetStreamContext, durable string) error {
	err := js.DeleteConsumer(MainStreamName, durable)
	if errors.Is(err, nats.ErrConsumerNotFound) {
		return nil
	}
	return err
}

// Subscriber owns a single durable JetStream consumer on the main stream.
type Subscriber struct {
	pub     *Publisher
	sub     *nats.Subscription
	opts    SubscriberOpts
	handler Handler
	stopCh  chan struct{}
	doneCh  chan struct{}
	halt    sync.Once

	// delayed is touched by every goroutine that settles a message, so
	// delayedMu guards it.
	delayedMu sync.Mutex
	delayed   delayedSet

	// Concurrent dispatch (Concurrency > 1). laneMu guards lanes and held:
	// one lane per connection with messages waiting or running, and how many
	// messages the subscriber holds unsettled. slots bounds the handlers
	// running at once; settled wakes a loop that held all it may; handlers
	// counts the lane goroutines, so Stop returns only once they are gone.
	laneMu   sync.Mutex
	lanes    map[string]*lane
	held     int
	slots    chan struct{}
	settled  chan struct{}
	handlers sync.WaitGroup

	// handlerCtx is the context handlers run under. With Concurrency > 1 it
	// carries the slots, so a handler can wait outside its slot
	// (WaitOutsideSlot).
	handlerCtx context.Context

	// progress sends one heartbeat; m.InProgress unless a test replaces it.
	progress func(*nats.Msg) error

	// lastErrs keeps, by stream sequence, the handler error of a last attempt
	// whose DLQ copy failed, so that the extra delivery that follows can put
	// it in X-Vrsky-Last-Error (#832). Settled from several goroutines, so
	// lastMu guards it. Bounded: see rememberLastError.
	lastMu   sync.Mutex
	lastErrs map[uint64]lastError

	// counted keeps, by stream sequence, the last attempts whose DLQ copy
	// this process stored and counted in vrsky_dlq_messages_total, so that
	// a delivery after one (its ack lost) does not count it again. Only this
	// process knows, so a delivery on another replica counts it a second
	// time. lastMu guards it too. Bounded: see rememberCounted.
	counted map[uint64]time.Time
}

// lastError is a handler error remembered for the delivery after the last
// attempt, and when it was remembered.
type lastError struct {
	err error
	at  time.Time
}

// slotsKey is the context key under which a concurrent subscriber's handler
// finds its dispatch slots.
type slotsKey struct{}

// WaitOutsideSlot runs wait, a wait for something other than the work itself
// (a memory budget, say), without holding the caller's dispatch slot, so
// other connections' messages can use the slot meanwhile. The slot is taken
// back before it returns, waiting for one if need be. Call it only from the
// handler's own goroutine, with the context the handler was given; with a
// serial subscriber, or any other context, it just runs wait. The message
// stays in flight (heartbeated) and keeps its place in its connection's lane
// throughout (#778).
func WaitOutsideSlot(ctx context.Context, wait func() error) error {
	slots, _ := ctx.Value(slotsKey{}).(chan struct{})
	if slots == nil {
		return wait()
	}
	<-slots
	defer func() { slots <- struct{}{} }()
	return wait()
}

// lane is the queue of one connection's messages: received, heartbeated,
// and waiting their turn behind the one its goroutine is handling.
type lane struct {
	queue []heldMsg
}

// heldMsg is a message the subscriber has received and not settled yet.
// Its heartbeat runs from receipt (stopHB stops it), so a message waiting
// behind another is kept in flight just like the one being handled.
type heldMsg struct {
	m      *nats.Msg
	meta   *nats.MsgMetadata
	stopHB func()
}

// pollWait is how long the server holds each pull request open (its
// "expires"). The loop polls in rounds this short so that Halt and Stop wait
// out at most one of them: an idle Stop used to wait out a two-second fetch
// (#494). Shorter costs more requests: an idle subscriber sends one pull
// request per pollWait, and the server answers each with a 408 when it
// expires. A consumer with a short AckWait polls shorter still, see poll.
const pollWait = 150 * time.Millisecond

// fetchWait is how long the client listens for one fetch to end. The fetch
// normally ends on the server's word, long before this: the batch filled, or
// the 408 that says the pull request expired. fetchWait only covers an answer
// that never comes (a broken connection). It is also the margin by which a
// pull request may reach the server late and still be over before the fetch
// is, which is what lets Stop drain without stranding a message.
const fetchWait = 2 * time.Second

// DefaultBackoff is the per-attempt delay schedule used when SubscriberOpts.
// Backoff is empty: a failed delivery n comes back Backoff[n-1] later, both
// when the handler returned an error (a NAK with a delay, see retryWait) and
// when the worker stopped answering (the ack wait ran out). Total time from
// first delivery to DLQ ≈ 156 seconds plus the handler time.
var DefaultBackoff = []time.Duration{
	1 * time.Second,
	5 * time.Second,
	30 * time.Second,
	2 * time.Minute,
}

// Subscribe registers a durable consumer on the main data stream and starts
// dispatching messages to handler.
func Subscribe(js nats.JetStreamContext, opts SubscriberOpts, h Handler) (*Subscriber, error) {
	if opts.DurableName == "" {
		return nil, errors.New("messaging: DurableName is required")
	}
	if opts.FilterSubject == "" {
		opts.FilterSubject = MainSubjectAll
	}
	if opts.MaxAckPending <= 0 {
		opts.MaxAckPending = 32
	}
	if len(opts.Backoff) == 0 {
		opts.Backoff = DefaultBackoff
	}
	// JetStream derives a consumer's effective AckWait from Backoff[0] when a
	// backoff schedule is supplied. If we request a *different* AckWait, the
	// consumer is created storing Backoff[0] — but every later re-subscribe
	// then fails with "configuration requests ack wait to be X, but consumer's
	// value is Y", crash-looping the worker on restart (#99). So AckWait and
	// Backoff[0] must always agree.
	//
	// #139 keeps them aligned while making AckWait *tunable*: a caller that
	// explicitly raises AckWait above the first backoff step gets that value
	// promoted to Backoff[0] (and reconcileAckWait below updates any existing
	// durable in place, so the raise doesn't reintroduce #99). When AckWait is
	// left unset, the default schedule's first step wins — identical to the
	// previous behavior, so existing durables re-bind with no reconcile.
	opts.Backoff = append([]time.Duration(nil), opts.Backoff...) // copy; never mutate DefaultBackoff
	if opts.AckWait > opts.Backoff[0] {
		opts.Backoff[0] = opts.AckWait
		// Keep the schedule non-decreasing so later (shorter) steps don't
		// redeliver sooner than the ack window.
		for i := 1; i < len(opts.Backoff); i++ {
			if opts.Backoff[i] < opts.Backoff[0] {
				opts.Backoff[i] = opts.Backoff[0]
			}
		}
	}
	opts.AckWait = opts.Backoff[0]
	if opts.MaxDelayed <= 0 {
		opts.MaxDelayed = max(1, opts.MaxAckPending/4)
	}
	if opts.MaxDelayedPerConnection <= 0 {
		opts.MaxDelayedPerConnection = max(1, opts.MaxDelayed/2)
	}
	opts.MaxDelayedPerConnection = min(opts.MaxDelayedPerConnection, opts.MaxDelayed)
	opts.Concurrency = min(max(opts.Concurrency, 1), opts.MaxAckPending)
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if err := EnsureStreams(js); err != nil {
		return nil, err
	}
	// The consumer is created (or reconciled) explicitly and the subscription
	// BINDS to it, rather than letting PullSubscribe own it. The difference is
	// what happens on Stop: a subscription that created its own durable deletes
	// it when drained, and a recreated consumer starts from DeliverAll — so
	// every graceful restart replayed everything still in the stream, up to
	// MainRetention. Measured: gone 50ms after Stop; 5 of 5 redelivered where
	// 2 were new. A bound subscription leaves the consumer, and its position,
	// where they are.
	if err := ensureConsumer(js, opts); err != nil {
		return nil, fmt.Errorf("ensure consumer %s: %w", opts.DurableName, err)
	}
	// The streams were just ensured above, so the DLQ copy never probes them
	// first: each try is one publish within DLQPublishTimeout (#811).
	pub := newEnsuredPublisher(js)

	sub, err := js.PullSubscribe(opts.FilterSubject, "",
		nats.Bind(MainStreamName, opts.DurableName),
		nats.ManualAck(),
	)
	if err != nil {
		return nil, fmt.Errorf("PullSubscribe %s: %w", opts.FilterSubject, err)
	}

	s := &Subscriber{
		pub:     pub,
		sub:     sub,
		opts:    opts,
		handler: h,
		stopCh:  make(chan struct{}),
		doneCh:  make(chan struct{}),
	}
	if opts.Concurrency > 1 {
		s.lanes = map[string]*lane{}
		s.slots = make(chan struct{}, opts.Concurrency)
		s.settled = make(chan struct{}, 1)
		s.handlerCtx = context.WithValue(context.Background(), slotsKey{}, s.slots)
		go s.loopConcurrent()
	} else {
		go s.loop()
	}
	return s, nil
}

// consumerConfig is the consumer this subscriber wants, in full.
func consumerConfig(opts SubscriberOpts) *nats.ConsumerConfig {
	return &nats.ConsumerConfig{
		Durable:       opts.DurableName,
		AckPolicy:     nats.AckExplicitPolicy,
		AckWait:       opts.AckWait,
		BackOff:       opts.Backoff,
		MaxAckPending: opts.MaxAckPending,
		MaxDeliver:    ConsumerMaxDeliver,
		FilterSubject: opts.FilterSubject,
		DeliverPolicy: opts.DeliverPolicy,
		// Durables now survive Stop, so nothing deletes one whose owner has
		// gone for good — a tenant-consumer bridge per connection, say, after
		// the connection is deleted. JetStream removes a consumer nobody has
		// bound to for this long. It is deliberately much longer than any
		// restart or outage: a consumer removed this way is recreated at
		// DeliverAll on return, which is the replay this package exists to
		// avoid, so the threshold must only ever fire for the abandoned.
		InactiveThreshold: ConsumerInactiveThreshold,
	}
}

// ConsumerInactiveThreshold is how long an unbound durable lives before
// JetStream reaps it. A week: long past any plausible outage, so a connector
// that comes back keeps its position, while consumers whose owner was deleted
// do not accumulate forever.
const ConsumerInactiveThreshold = 7 * 24 * time.Hour

// ensureConsumer makes the durable match consumerConfig(opts) — created if
// absent, updated in place if it differs. Nothing here ever deletes a
// consumer; deletion is what loses the position.
//
// Two histories meet here. #99: JetStream stores AckWait = BackOff[0], so a
// re-subscribe requesting a different AckWait crash-looped on the mismatch.
// #139: AckWait became tunable, and an existing durable is reconciled to the
// raised value rather than erroring. Both used to be handled around
// PullSubscribe's own config validation; now that the subscription binds
// instead of owning the consumer, there is no client-side validation to trip
// — so EVERY field has to be reconciled here, not just AckWait. The first
// version of this reconciled AckWait alone, which meant a changed
// MaxAckPending or MaxDeliver was silently ignored on every restart, and a
// changed FilterSubject failed the bind outright with the consumer stuck
// until someone deleted it by hand. Deleting on Stop had been masking both.
//
// A durable created by an earlier version of this code (PullSubscribe-owned)
// is just an existing consumer here: it is reconciled and bound to, with its
// position intact.
func ensureConsumer(js nats.JetStreamContext, opts SubscriberOpts) error {
	want := consumerConfig(opts)

	ci, err := js.ConsumerInfo(MainStreamName, opts.DurableName)
	if err != nil {
		if !errors.Is(err, nats.ErrConsumerNotFound) {
			return err
		}
		_, err := js.AddConsumer(MainStreamName, want)
		return err
	}
	have := ci.Config

	// Everything updates in place, keeping the position — the filter
	// included. The first version of this deleted and recreated the consumer
	// on a filter change, reasoning that the old position "refers to messages
	// the new filter may not match". That was wrong: the position is a stream
	// sequence, independent of any filter, and a consumer at sequence N with a
	// new filter simply continues from N delivering only what matches. Since
	// nats-server 2.10 the server updates FilterSubject in place with the
	// position intact. Recreating instead put the consumer at DeliverAll —
	// the same up-to-72h replay #250 exists to prevent — for a routine edit
	// like widening a tenant-consumer bridge from one shared connection to
	// several.
	changed := consumerDrift(have, *want)
	if len(changed) == 0 {
		return nil
	}
	cfg := have
	cfg.FilterSubject = want.FilterSubject
	cfg.AckWait = want.AckWait
	cfg.BackOff = want.BackOff
	cfg.MaxAckPending = want.MaxAckPending
	cfg.MaxDeliver = want.MaxDeliver
	cfg.InactiveThreshold = want.InactiveThreshold
	if _, err := js.UpdateConsumer(MainStreamName, &cfg); err != nil {
		return fmt.Errorf("update consumer: %w", err)
	}
	opts.Logger.Info("reconciled durable consumer config",
		"durable", opts.DurableName, "changed", changed)
	return nil
}

// consumerDrift names the fields on which an existing consumer differs from
// what we want. Named rather than boolean so the log line says what moved.
func consumerDrift(have, want nats.ConsumerConfig) []string {
	var out []string
	if have.FilterSubject != want.FilterSubject {
		out = append(out, "filter_subject")
	}
	if have.AckWait != want.AckWait {
		out = append(out, "ack_wait")
	}
	if !equalDurations(have.BackOff, want.BackOff) {
		out = append(out, "backoff")
	}
	if have.MaxAckPending != want.MaxAckPending {
		out = append(out, "max_ack_pending")
	}
	if have.MaxDeliver != want.MaxDeliver {
		out = append(out, "max_deliver")
	}
	if have.InactiveThreshold != want.InactiveThreshold {
		out = append(out, "inactive_threshold")
	}
	return out
}

func equalDurations(a, b []time.Duration) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Stop signals the dispatch loop to exit and waits for it to finish.
//
// The durable consumer survives this. That sentence was in the previous
// version of this comment too, and it was false: the subscription owned the
// consumer, so draining it deleted the durable and the next start replayed
// the stream. The subscription now binds to a consumer it does not own, and
// draining a bound subscription leaves the consumer alone — see Subscribe.
func (s *Subscriber) Stop() {
	s.Halt()
	<-s.doneCh
	_ = s.sub.Drain()
}

// Halt tells the dispatch loop to fetch nothing more, and returns at once. A
// handler already running finishes, and its message is acked or NAK'd as
// usual; Stop still has to be called to wait for that.
//
// Call it before ending whatever a running handler waits on. Otherwise the
// loop can come round between the handler returning and Stop being reached,
// fetch the NAK'd message again, have it NAK'd again by the same ended
// handler, and so on: each round is a delivery attempt, so a stop that is
// descheduled for a couple of milliseconds dead-letters the message (#444).
//
// Halt does not cut a fetch short. The fetch in progress, at most pollWait
// of it, runs to its end, and whatever it brought is handled, acked or NAK'd
// as usual: those messages were delivered to this subscriber, and only it can
// settle them. Then the loop sends no more pull requests. So Stop takes up
// to one poll on an idle subscriber, and when it drains the subscription the
// server holds no pull request of ours that could still deliver into it
// (#494).
//
// So handlers still run after Halt returns: the messages of that last poll
// are dispatched then, and with Concurrency > 1 also every message received
// earlier and still waiting in its connection's lane (up to MaxAckPending of
// them, behind a slow delivery perhaps). Keep whatever the handlers need alive until Stop has
// returned. A caller that ends the handlers' scope right after Halt has them
// fail, and each such message is NAK'd with a delivery attempt spent (on its
// last attempt, dead-lettered). The remote-agent gateway waits for Stop,
// bounded, before it ends its handlers' scope (#576).
func (s *Subscriber) Halt() {
	s.halt.Do(func() { close(s.stopCh) })
}

func (s *Subscriber) halted() bool {
	select {
	case <-s.stopCh:
		return true
	default:
		return false
	}
}

// loop is the serial dispatch loop (Concurrency 1): fetch a batch, handle it
// one message at a time, fetch again.
func (s *Subscriber) loop() {
	defer close(s.doneCh)
	for !s.halted() {
		msgs, err := s.fetch(s.opts.MaxAckPending)
		// Every message of the batch is heartbeated from here, not only the
		// one being handled: one left waiting past its ack wait would be
		// redelivered to another replica on the same durable (or a pod of a
		// rolling update) and handled twice (#778).
		held := make([]heldMsg, len(msgs))
		for i, m := range msgs {
			held[i] = s.receive(m)
		}
		// Dispatched even if Halt came during the fetch: the server has
		// counted these as delivered to us.
		for _, h := range held {
			s.dispatch(h)
		}
		if err != nil {
			s.fetchFailed(err)
		}
	}
}

// loopConcurrent is the dispatch loop for Concurrency > 1 (#778). It keeps
// fetching while handlers run, up to MaxAckPending messages held, and hands
// each message to its connection's lane: a connection's messages run one at
// a time in the order received, different connections side by side, at most
// Concurrency at once. Halt stops the fetching as in loop; every message
// already received is still handled, and the loop ends once all lanes have
// drained, so Stop returns with no handler or heartbeat left running.
func (s *Subscriber) loopConcurrent() {
	defer close(s.doneCh)
	defer s.handlers.Wait()
	for !s.halted() {
		room := s.opts.MaxAckPending - s.heldCount()
		if room <= 0 {
			// The server would send nothing more anyway: every slot of
			// ours is taken. Wait for one to be settled.
			select {
			case <-s.stopCh:
			case <-s.settled:
			}
			continue
		}
		msgs, err := s.fetch(room)
		// Received even if Halt came during the fetch: the server has
		// counted these as delivered to us.
		for _, m := range msgs {
			s.enqueue(s.receive(m))
		}
		if err != nil {
			s.fetchFailed(err)
		}
	}
}

// fetchFailed logs a fetch that ended in an error and, for a real failure,
// backs off for a moment.
func (s *Subscriber) fetchFailed(err error) {
	// A fetch that ended without the server's word (no batch filled, no
	// 408) may leave its pull request open on the server: the 2 s
	// backstop here, a lost connection below. Those are the only cases,
	// and both are logged as such.
	if errors.Is(err, nats.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
		s.opts.Logger.Info("JetStream fetch ended without the server's answer; its pull request may still be open",
			"durable", s.opts.DurableName, "error", err)
		return
	}
	attrs := []any{"durable", s.opts.DurableName, "error", err}
	if errors.Is(err, nats.ErrFetchDisconnected) {
		attrs = append(attrs, "pull_request_may_be_open", true)
	}
	s.opts.Logger.Warn("JetStream fetch failed", attrs...)
	// The back-off holds no pull request, so a halt may end it.
	t := time.NewTimer(500 * time.Millisecond)
	select {
	case <-s.stopCh:
	case <-t.C:
	}
	t.Stop()
}

// heldCount is how many received messages are not settled yet.
func (s *Subscriber) heldCount() int {
	s.laneMu.Lock()
	defer s.laneMu.Unlock()
	return s.held
}

// laneKey is the key messages are serialised on: tenant and connection,
// from the subject, or the whole subject when it does not parse.
func laneKey(subject string) string {
	tenantID, connID := parseSubject(subject)
	if connID == "" {
		return subject
	}
	return tenantID + "." + connID
}

// enqueue puts a received message at the back of its connection's lane, and
// starts the lane's goroutine if the connection had none.
func (s *Subscriber) enqueue(h heldMsg) {
	key := laneKey(h.m.Subject)
	s.laneMu.Lock()
	defer s.laneMu.Unlock()
	s.held++
	if l, ok := s.lanes[key]; ok {
		l.queue = append(l.queue, h)
		return
	}
	l := &lane{queue: []heldMsg{h}}
	s.lanes[key] = l
	s.handlers.Add(1)
	go s.runLane(key, l)
}

// runLane handles a lane's messages one at a time, each in a dispatch slot,
// and ends when the lane is empty. The lane leaves the map under the same
// lock enqueue appends under, so a message is never added to a lane whose
// goroutine has ended.
func (s *Subscriber) runLane(key string, l *lane) {
	defer s.handlers.Done()
	for {
		s.laneMu.Lock()
		if len(l.queue) == 0 {
			delete(s.lanes, key)
			s.laneMu.Unlock()
			return
		}
		h := l.queue[0]
		l.queue[0] = heldMsg{}
		l.queue = l.queue[1:]
		s.laneMu.Unlock()

		s.slots <- struct{}{}
		s.dispatch(h)
		<-s.slots

		s.laneMu.Lock()
		s.held--
		s.laneMu.Unlock()
		select {
		case s.settled <- struct{}{}:
		default:
		}
	}
}

// fetch sends one pull request for up to batch messages, held by the server
// for one poll, and returns what it brought once the server has ended it: by
// filling the batch, or by the 408 it sends when the request expires. Ending
// on the server's word, not on a client timer, is what makes a halt safe: the
// request is over when the loop sees the halt, so nothing can be delivered
// into a subscription that no one reads any more.
func (s *Subscriber) fetch(batch int) ([]*nats.Msg, error) {
	ctx, cancel := context.WithTimeout(context.Background(), fetchWait)
	defer cancel()
	mb, err := s.sub.FetchBatch(batch, nats.Context(pollContext{
		Context:  ctx,
		deadline: time.Now().Add(s.poll() * 10 / 9),
	}))
	if err != nil {
		return nil, err
	}
	var msgs []*nats.Msg
	for m := range mb.Messages() {
		msgs = append(msgs, m)
	}
	return msgs, mb.Error()
}

// poll is how long the server holds this subscriber's pull requests:
// pollWait, or a quarter of the shortest ack wait when that is shorter. What
// a fetch brings is dispatched once the fetch is over, so the first message
// of a batch waits up to a whole poll without heartbeats. Held longer than
// its ack wait, it would be redelivered into the same fetch and handled
// twice. With a backoff schedule the server's ack wait for delivery n is
// Backoff[n-1], not AckWait (which is Backoff[0]), so the shortest step
// counts. The default schedule starts at a second and only grows, and
// nothing in production sets a shorter one; some tests do.
func (s *Subscriber) poll() time.Duration {
	ackWait := s.opts.AckWait
	for _, b := range s.opts.Backoff {
		ackWait = min(ackWait, b)
	}
	return max(min(pollWait, ackWait/4), 10*time.Millisecond)
}

// pollContext is the context a fetch runs under. nats.go sets a pull
// request's expires to 90% of the time left until the context's deadline and
// listens until the context is done. Here the two differ on purpose: the
// deadline gives the server one poll, and the context stays open until
// fetchWait. With an honest deadline the client would stop listening only a
// tenth of a poll (15 ms) after the server started its timer, and a request
// that took longer than that to reach the server, a pod held back by its CPU
// limit say, would outlive its fetch: a halt then leaves it open, and a
// message delivered into it is never handled. Listening until the server's
// 408 makes the margin fetchWait instead. FetchBatch (not Fetch) is what ends
// on that 408 when nothing came; Fetch ignores it and waits for the context.
type pollContext struct {
	context.Context
	deadline time.Time
}

func (c pollContext) Deadline() (time.Time, bool) { return c.deadline, true }

// heartbeatInterval returns how often to mark an in-flight message InProgress.
// Default is AckWait/2 (floored at 250ms) so the redelivery timer is reset with
// margin even if a tick is slightly late; an explicit HeartbeatInterval wins.
func (s *Subscriber) heartbeatInterval() time.Duration {
	if s.opts.HeartbeatInterval > 0 {
		return s.opts.HeartbeatInterval
	}
	hb := s.opts.AckWait / 2
	if hb < 250*time.Millisecond {
		hb = 250 * time.Millisecond
	}
	return hb
}

// startHeartbeat launches a goroutine that calls m.InProgress() on a ticker,
// resetting the message's AckWait timer until the returned stop func is called.
// The stop func is idempotent (safe to call from both the normal path and a
// deferred panic-safety net).
func (s *Subscriber) startHeartbeat(m *nats.Msg) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(s.heartbeatInterval())
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				// Best-effort. An error that will not go away (the message
				// already settled, the connection closed) ends the heartbeat;
				// any other (a full reconnect buffer, say) costs this tick
				// only. A message can wait minutes in its lane, and one that
				// lost its heartbeat would come back into this subscriber's
				// own fetch and be handled twice (#778).
				if err := s.sendProgress(m); err != nil && heartbeatOver(err) {
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stop)
			<-done
		})
	}
}

func (s *Subscriber) sendProgress(m *nats.Msg) error {
	if s.progress != nil {
		return s.progress(m)
	}
	return m.InProgress()
}

// heartbeatOver reports whether an InProgress error means no later heartbeat
// can succeed either.
func heartbeatOver(err error) bool {
	for _, end := range []error{
		nats.ErrMsgAlreadyAckd, nats.ErrMsgNotBound, nats.ErrMsgNoReply,
		nats.ErrCantAckIfConsumerAckNone, nats.ErrConnectionClosed,
		nats.ErrConnectionDraining, nats.ErrInvalidConnection, nats.ErrBadSubject,
	} {
		if errors.Is(err, end) {
			return true
		}
	}
	return false
}

// receive takes a message the subscriber was just given: it is back from a
// delayed NAK (or never was delayed), and from now until it is settled it is
// kept in flight. Periodic InProgress() calls reset the server-side AckWait
// timer so JetStream never redelivers a message we hold (#139): not while
// the handler runs, which may take far longer than AckWait (a slow producer
// target, a large payload, a bulk API), and not while it waits behind
// another message (#778). On the last delivery the heartbeat keeps running
// while the DLQ copy is retried.
func (s *Subscriber) receive(m *nats.Msg) heldMsg {
	meta, _ := m.Metadata()
	if meta != nil {
		s.delayedMu.Lock()
		s.delayed.remove(meta.Sequence.Stream)
		s.delayedMu.Unlock()
	}
	return heldMsg{m: m, meta: meta, stopHB: s.startHeartbeat(m)}
}

// dispatch runs the handler on a received message and settles it: ack, NAK
// for a retry, or the DLQ.
func (s *Subscriber) dispatch(h heldMsg) {
	startNs := time.Now()
	m, meta, stopHB := h.m, h.meta, h.stopHB
	defer stopHB() // idempotent, no-op after an explicit stop
	if meta != nil && int(meta.NumDelivered) > MaxDeliveryAttempts {
		// The delivery after the last attempt (#832). The durable's
		// MaxDeliver is one higher than MaxDeliveryAttempts, and a fifth
		// delivery that ends in an ack never comes back, so this one only
		// comes after a last attempt whose DLQ copy failed, or whose worker
		// stopped (killed, OOM, a lost connection) before it settled the
		// message. It does not run the handler, and it counts as neither an
		// attempt nor a redelivery: it copies the message to the DLQ and acks.
		s.deadLetter(m, meta, s.takeLastError(meta.Sequence.Stream), stopHB)
		return
	}
	if meta != nil && meta.NumDelivered > 1 {
		redeliveryCount.WithLabelValues(s.opts.DurableName).Inc()
	}
	status, err := s.runHandler(m)
	processingSeconds.WithLabelValues(s.opts.DurableName, status).
		Observe(time.Since(startNs).Seconds())
	if err == nil {
		stopHB() // stop before Ack
		_ = m.Ack()
		return
	}

	// Handler failed (an error or a panic, #811). On the last attempt copy
	// the message to the DLQ: a NAK would bring it back only for the extra
	// delivery above, which does not run the handler. An error that can never
	// pass on a retry (sdk.DeadLetter) goes there on this delivery (#825).
	if meta != nil && (int(meta.NumDelivered) >= MaxDeliveryAttempts || IsDeadLetterNow(err)) {
		s.deadLetter(m, meta, err, stopHB)
		return
	}
	stopHB()
	s.retry(m, meta, err)
}

// runHandler runs the handler and turns a panic into an error, so that a
// panic takes the same path as a returned error: retried on the backoff, and
// dead-lettered on the last delivery (#811). status is the
// vrsky_message_processing_seconds label: ok, error or panic.
func (s *Subscriber) runHandler(m *nats.Msg) (status string, err error) {
	defer func() {
		if r := recover(); r != nil {
			s.opts.Logger.Error("Handler panicked",
				"durable", s.opts.DurableName, "panic", r)
			status, err = "panic", fmt.Errorf("handler panicked: %v", r)
		}
	}()
	ctx := s.handlerCtx
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.handler(ctx, m); err != nil {
		return "error", err
	}
	return "ok", nil
}

// DLQPublishAttempts is how many times the subscriber tries to copy a message
// to the DLQ on its last delivery, dlqRetryWaits how long it waits between
// tries, and DLQPublishTimeout how long one try may take (#811). The loop
// (with Concurrency > 1, the message's connection) is held meanwhile: about
// 8.5 s at worst, 2.5 s when the DLQ refuses at once.
const (
	DLQPublishAttempts = 3
	DLQPublishTimeout  = 2 * time.Second
)

var dlqRetryWaits = [DLQPublishAttempts - 1]time.Duration{500 * time.Millisecond, 2 * time.Second}

// ErrLastAttemptUnfinished is the X-Vrsky-Last-Error of a message
// dead-lettered on the delivery after its last attempt when this subscriber
// does not know how that attempt ended: the worker that had it stopped during
// it, or failed to copy it to the DLQ and was not this one (#832). The
// attempt may have reached the target before the worker stopped.
var ErrLastAttemptUnfinished = errors.New("the last delivery attempt did not finish (the worker stopped, or could not reach the dead-letter queue); it may or may not have reached the target")

// lastErrorTTL bounds how long a remembered last-attempt error is kept. The
// delivery after the last attempt comes one ack wait later (2 min by default)
// if this subscriber is still running; an entry still here long after that
// belongs to a message another replica took, or one that left the durable.
const lastErrorTTL = time.Hour

// rememberLastError keeps err for the delivery that follows a last attempt
// whose DLQ copy failed. The map holds at most MaxAckPending entries, about
// as many messages as can be pending on the durable: past that a message is
// dead-lettered with ErrLastAttemptUnfinished instead.
func (s *Subscriber) rememberLastError(seq uint64, err error) {
	now := time.Now()
	s.lastMu.Lock()
	defer s.lastMu.Unlock()
	if s.lastErrs == nil {
		s.lastErrs = map[uint64]lastError{}
	}
	for k, e := range s.lastErrs {
		if now.Sub(e.at) > lastErrorTTL {
			delete(s.lastErrs, k)
		}
	}
	if len(s.lastErrs) >= s.opts.MaxAckPending {
		return
	}
	s.lastErrs[seq] = lastError{err: err, at: now}
}

// takeLastError returns, and forgets, the error remembered for seq, or
// ErrLastAttemptUnfinished when there is none.
func (s *Subscriber) takeLastError(seq uint64) error {
	s.lastMu.Lock()
	defer s.lastMu.Unlock()
	e, ok := s.lastErrs[seq]
	if !ok {
		return ErrLastAttemptUnfinished
	}
	delete(s.lastErrs, seq)
	return e.err
}

// rememberCounted notes that this process counted the DLQ copy of seq on its
// last attempt. An entry is useful for one DLQ duplicate window: after that
// a later copy is stored, not a duplicate. At most MaxAckPending entries;
// past that a delivery after the last attempt counts its duplicate again,
// which errs towards counting.
func (s *Subscriber) rememberCounted(seq uint64) {
	now := time.Now()
	s.lastMu.Lock()
	defer s.lastMu.Unlock()
	if s.counted == nil {
		s.counted = map[uint64]time.Time{}
	}
	for k, at := range s.counted {
		if now.Sub(at) > DLQDuplicateWindow {
			delete(s.counted, k)
		}
	}
	if len(s.counted) >= s.opts.MaxAckPending {
		return
	}
	s.counted[seq] = now
}

// takeCounted reports, and forgets, whether this process counted the DLQ
// copy of seq on its last attempt.
func (s *Subscriber) takeCounted(seq uint64) bool {
	s.lastMu.Lock()
	defer s.lastMu.Unlock()
	_, ok := s.counted[seq]
	delete(s.counted, seq)
	return ok
}

// deadLetter copies a message to the DLQ stream, with the last error in a
// header, and then acks it. The heartbeat (stopHB stops it) runs until then,
// so the message stays in flight on the server. It is called on the last
// attempt (MaxDeliveryAttempts) after the handler failed, on an earlier one
// for an error that asks for the DLQ now (sdk.DeadLetter, #825), and on the
// delivery after the last attempt, which runs no handler (#832).
//
// A failed copy is retried in place, DLQPublishAttempts times in all. A
// retry, or the copy of the delivery after the last attempt, cannot leave two
// copies: the copy's Msg-Id is <stream>-<sequence>, which the DLQ's duplicate
// window (DLQDuplicateWindow) collapses. When every try fails:
//
//   - before the last attempt the message is retried on the backoff, and the
//     next attempt tries the DLQ again;
//   - on the last attempt it is left unacked, neither NAK'd nor termed, and
//     its handler error is remembered. When its ack wait runs out the server
//     delivers it once more, and that delivery only tries the DLQ again;
//   - on that delivery it is left unacked too, logged at error level with
//     its stream sequence and counted in vrsky_dlq_publish_failed_total. The
//     server makes no delivery past ConsumerMaxDeliver, so it leaves the
//     durable when its ack wait runs out (with the MAX_DELIVERIES advisory)
//     and stays in VRSKY_DATA until that ages it out. A NAK would not keep
//     it, and an ack or a term would claim it was handled.
func (s *Subscriber) deadLetter(m *nats.Msg, meta *nats.MsgMetadata, err error, stopHB func()) {
	tenantID, connID := parseSubject(m.Subject)
	// The attempt, which the tenant and the dashboards read: the delivery
	// after the last attempt still says MaxDeliveryAttempts.
	attempt := min(int(meta.NumDelivered), MaxDeliveryAttempts)
	afterLast := int(meta.NumDelivered) > MaxDeliveryAttempts
	headers := nats.Header{}
	for k, v := range m.Header {
		headers[k] = v
	}
	// The tenant reads this header: transport errors become fixed texts and
	// URLs and addresses are scrubbed (#819). The log keeps the detail.
	headers.Set("X-Vrsky-Last-Error", truncErr(safeurl.TenantText(err)))
	headers.Set("X-Vrsky-Delivered", fmt.Sprintf("%d", attempt))
	headers.Set("X-Vrsky-Worker", s.opts.DurableName)
	msgID := fmt.Sprintf("%s-%d", meta.Stream, meta.Sequence.Stream)

	var (
		pubErr    error
		duplicate bool
	)
	for try := 1; try <= DLQPublishAttempts; try++ {
		ctx, cancel := context.WithTimeout(context.Background(), DLQPublishTimeout)
		duplicate, pubErr = s.pub.publishToDLQ(ctx, tenantID, connID, msgID, m.Data, headers)
		cancel()
		if pubErr == nil || try == DLQPublishAttempts {
			break
		}
		wait := dlqRetryWaits[try-1]
		s.opts.Logger.Warn("Failed to publish to DLQ; retrying",
			"durable", s.opts.DurableName, "tenant_id", tenantID, "connection_id", connID,
			"stream_seq", meta.Sequence.Stream, "dlq_attempt", try, "retry_in", wait,
			"error", pubErr)
		time.Sleep(wait)
	}
	stopHB()
	switch {
	case pubErr == nil:
	case attempt < MaxDeliveryAttempts:
		s.opts.Logger.Warn("Could not copy the message to the DLQ; retrying the delivery",
			"durable", s.opts.DurableName, "tenant_id", tenantID, "connection_id", connID,
			"stream_seq", meta.Sequence.Stream, "delivered", attempt,
			"dlq_attempts", DLQPublishAttempts, "error", pubErr)
		s.retry(m, meta, err)
		return
	case !afterLast:
		s.rememberLastError(meta.Sequence.Stream, err)
		s.opts.Logger.Warn("Could not copy the message to the DLQ; it is left unacked and comes back once more, only to be copied to the DLQ",
			"durable", s.opts.DurableName, "tenant_id", tenantID, "connection_id", connID,
			"stream", meta.Stream, "stream_seq", meta.Sequence.Stream,
			"delivered", attempt, "dlq_attempts", DLQPublishAttempts,
			"last_error", safeurl.Detail(err), "error", pubErr)
		return
	default:
		dlqPublishFailedCount.WithLabelValues(connID, s.opts.DurableName).Inc()
		s.opts.Logger.Error("Could not copy the message to the DLQ; it is left unacked and stays only in "+meta.Stream,
			"durable", s.opts.DurableName, "tenant_id", tenantID, "connection_id", connID,
			"stream", meta.Stream, "stream_seq", meta.Sequence.Stream,
			"delivered", attempt, "after_last_attempt", true, "dlq_attempts", DLQPublishAttempts,
			"last_error", safeurl.Detail(err), "error", pubErr)
		return
	}
	if duplicate && afterLast && s.takeCounted(meta.Sequence.Stream) {
		// The DLQ held this message's copy already, made and counted by this
		// process on the last attempt, whose ack never reached the server
		// (#832). Any other duplicate is counted: the last attempt's copy
		// may have been stored with every answer lost (a timeout), so that
		// attempt counted nothing, or it ran on another replica that this
		// process cannot ask. A rare double count beats a copy that
		// vrsky_dlq_messages_total, and so DLQGrowing, never sees.
		s.opts.Logger.Info("Message already in the DLQ; acked without a second copy",
			"durable", s.opts.DurableName, "tenant_id", tenantID, "connection_id", connID,
			"stream_seq", meta.Sequence.Stream, "delivered", attempt,
			"after_last_attempt", true)
		_ = m.Ack()
		return
	}
	if attempt == MaxDeliveryAttempts && !afterLast {
		s.rememberCounted(meta.Sequence.Stream)
	}
	dlqCount.WithLabelValues(connID, s.opts.DurableName).Inc()
	s.opts.Logger.Warn("Message moved to DLQ",
		"durable", s.opts.DurableName,
		"stream_seq", meta.Sequence.Stream,
		"delivered", attempt,
		"dead_letter_now", attempt < MaxDeliveryAttempts,
		"after_last_attempt", afterLast,
		"already_in_dlq", duplicate,
		"last_error", safeurl.Detail(err))
	_ = m.Ack()
}

// parseSubject pulls the tenant and connection IDs out of a
// "vrsky.data.<tenant>.pipeline.<conn>" subject.
func parseSubject(subj string) (tenantID, connectionID string) {
	parts := splitN(subj, '.', 6)
	if len(parts) < 5 {
		return "", ""
	}
	return parts[2], parts[4]
}

func splitN(s string, sep byte, n int) []string {
	out := make([]string, 0, n)
	start := 0
	for i := 0; i < len(s) && len(out) < n-1; i++ {
		if s[i] == sep {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])
	return out
}

func truncErr(s string) string {
	if len(s) > 512 {
		return s[:512]
	}
	return s
}
