package harness_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/messaging"
	"github.com/ValueRetail/vrsky/pkg/sdk"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// Tests for #778: a worker handles different connections' messages side by
// side (WORKER_DISPATCH_CONCURRENCY, 4 by default), one connection's messages
// one at a time and in order, with the ack, retry and DLQ semantics of the
// serial loop it replaces.

// otherConnectionBound is the stated bound: while one connection's delivery
// is stuck, another connection's message is delivered within this of being
// published. What it takes is one poll (150 ms at most) and a free dispatch
// slot; the rest is room for -race and a loaded CI runner. With serial
// dispatch it waits for the stuck delivery, which these tests hold for
// stuckFor.
const (
	otherConnectionBound = time.Second
	stuckFor             = 5 * time.Second
)

// recordingProducer records every Deliver call, per connection, and how many
// ran at once. block, when set, is called first and may hold the delivery;
// fail decides the result.
type recordingProducer struct {
	sdk.BaseProducer
	block func(env *envelope.Envelope)
	fail  func(env *envelope.Envelope) error

	mu        sync.Mutex
	order     map[string][]string    // connection -> envelope IDs, in call order
	calls     map[string]int         // envelope ID -> Deliver calls
	at        map[string][]time.Time // envelope ID -> when each call started
	running   int
	maxAtOnce int
}

func (p *recordingProducer) Configure(context.Context, *sdk.Resources) error { return nil }

func (p *recordingProducer) Deliver(_ context.Context, env *envelope.Envelope) error {
	p.mu.Lock()
	if p.order == nil {
		p.order, p.calls, p.at = map[string][]string{}, map[string]int{}, map[string][]time.Time{}
	}
	p.order[env.IntegrationID] = append(p.order[env.IntegrationID], env.ID)
	p.calls[env.ID]++
	p.at[env.ID] = append(p.at[env.ID], time.Now())
	p.running++
	p.maxAtOnce = max(p.maxAtOnce, p.running)
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.running--
		p.mu.Unlock()
	}()
	if p.block != nil {
		p.block(env)
	}
	if p.fail != nil {
		return p.fail(env)
	}
	return nil
}

func (p *recordingProducer) firstCall(id string) (time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if at := p.at[id]; len(at) > 0 {
		return at[0], true
	}
	return time.Time{}, false
}

func (p *recordingProducer) callCount(id string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[id]
}

func (p *recordingProducer) orderOf(conn string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.order[conn])
}

func (p *recordingProducer) peak() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.maxAtOnce
}

func newEnv(conn, id string) *envelope.Envelope {
	env := envelope.New()
	env.TenantID, env.IntegrationID, env.ID = "tenant-"+conn, conn, id
	env.Payload = []byte(fmt.Sprintf(`{"id":%q}`, id))
	return env
}

// waitUntil polls ok until it holds or max passes.
func waitUntil(t *testing.T, max time.Duration, ok func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(max)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %v", what, max)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// One connection's delivery is stuck (a Salesforce Bulk poll, a slow HTTP
// target): another connection's message is still delivered within
// otherConnectionBound, also when the stuck connection has more messages
// queued behind its stuck one, and also with a tenant of its own on the same
// worker.
func TestDispatch_SlowConnectionDoesNotHoldOthers(t *testing.T) {
	tests := []struct {
		name    string
		backlog int // more messages of the stuck connection, published after it
	}{
		{"one stuck delivery", 0},
		{"stuck delivery with a backlog", 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			release := make(chan struct{})
			var once sync.Once
			unstick := func() { once.Do(func() { close(release) }) }
			defer unstick()
			p := &recordingProducer{block: func(env *envelope.Envelope) {
				if env.IntegrationID == "slow" {
					select {
					case <-release:
					case <-time.After(stuckFor):
					}
				}
			}}
			h := harness.NewProducerHarness(t, p, harness.Options{Name: "test-dispatch-slow"})

			h.Publish(t, newEnv("slow", "slow-0"))
			waitUntil(t, 5*time.Second, func() bool { _, ok := p.firstCall("slow-0"); return ok },
				"stuck delivery started")
			for i := 1; i <= tt.backlog; i++ {
				h.Publish(t, newEnv("slow", fmt.Sprintf("slow-%d", i)))
			}

			sent := time.Now()
			h.Publish(t, newEnv("fast", "fast-0"))
			waitUntil(t, stuckFor+5*time.Second, func() bool { _, ok := p.firstCall("fast-0"); return ok },
				"other connection delivered")
			at, _ := p.firstCall("fast-0")
			if lag := at.Sub(sent); lag > otherConnectionBound {
				t.Errorf("other connection delivered %v after publish while one was stuck, want within %v",
					lag.Round(time.Millisecond), otherConnectionBound)
			}
			// The stuck connection's backlog waited its turn: nothing of it
			// was delivered while slow-0 was held.
			if got := p.orderOf("slow"); len(got) != 1 {
				t.Errorf("stuck connection had %d deliveries while held, want 1: %v", len(got), got)
			}

			unstick()
			waitUntil(t, 5*time.Second, func() bool { return len(p.orderOf("slow")) == tt.backlog+1 },
				"stuck connection's backlog delivered")
		})
	}
}

// Per-connection order is what the serial loop gave and what connectors rely
// on (the Bifrost catalogue imports, the report lanes, Kafka partitions): one
// connection's messages are delivered one at a time in the order they were
// published, while different connections overlap.
func TestDispatch_PerConnectionOrderKept(t *testing.T) {
	const conns, perConn = 4, 15
	p := &recordingProducer{block: func(*envelope.Envelope) {
		time.Sleep(rand.N(15 * time.Millisecond))
	}}
	h := harness.NewProducerHarness(t, p, harness.Options{Name: "test-dispatch-order"})

	want := map[string][]string{}
	for i := 0; i < perConn; i++ {
		for c := 0; c < conns; c++ {
			conn := fmt.Sprintf("conn-%d", c)
			id := fmt.Sprintf("%s-%02d", conn, i)
			want[conn] = append(want[conn], id)
			h.Publish(t, newEnv(conn, id))
		}
	}
	waitUntil(t, 20*time.Second, func() bool {
		for c := range want {
			if len(p.orderOf(c)) < perConn {
				return false
			}
		}
		return true
	}, "all delivered")
	for c, w := range want {
		if got := p.orderOf(c); !slices.Equal(got, w) {
			t.Errorf("%s delivered in order %v, want %v", c, got, w)
		}
	}
	// Without overlap this would only test the serial loop.
	if p.peak() < 2 {
		t.Errorf("at most %d deliveries ran at once, want several connections side by side", p.peak())
	}
	if p.peak() > 4 {
		t.Errorf("%d deliveries ran at once, want at most the default concurrency 4", p.peak())
	}
}

// Ack, retry and DLQ are what they were with serial dispatch: a failing
// message is delivered MaxDeliveryAttempts times and then dead-lettered while
// other connections go on; a message that succeeds is delivered once, also
// when it waited behind a slow delivery of its own connection for longer
// than the ack wait (its heartbeat runs from receipt).
func TestDispatch_AckSemanticsUnchanged(t *testing.T) {
	// 500 ms steps: the ack wait is 500 ms, so a slow delivery of 1.5 s
	// outlasts it three times.
	step := 500 * time.Millisecond
	backoff := []time.Duration{step, step, step, step}

	t.Run("failure redelivers and reaches the DLQ at MaxDeliver", func(t *testing.T) {
		t.Parallel()
		p := &recordingProducer{fail: func(env *envelope.Envelope) error {
			if env.IntegrationID == "broken" {
				return errors.New("target refused")
			}
			return nil
		}}
		h := harness.NewProducerHarness(t, p, harness.Options{Name: "test-dispatch-dlq", Backoff: backoff})
		h.Publish(t, newEnv("broken", "broken-0"))
		for i := 0; i < 5; i++ {
			h.Publish(t, newEnv("healthy", fmt.Sprintf("healthy-%d", i)))
		}
		got := h.ExpectDLQ(t, 15*time.Second)
		if got.ID != "broken-0" {
			t.Errorf("DLQ holds %s, want broken-0", got.ID)
		}
		time.Sleep(2 * step) // nothing comes back after the DLQ copy
		if n := p.callCount("broken-0"); n != messaging.MaxDeliveryAttempts {
			t.Errorf("failing message delivered %d times, want %d", n, messaging.MaxDeliveryAttempts)
		}
		for i := 0; i < 5; i++ {
			if n := p.callCount(fmt.Sprintf("healthy-%d", i)); n != 1 {
				t.Errorf("healthy-%d delivered %d times, want 1", i, n)
			}
		}
		h.ExpectNoDLQ(t, step)
	})

	t.Run("success is delivered once, also after waiting past the ack wait", func(t *testing.T) {
		t.Parallel()
		p := &recordingProducer{block: func(env *envelope.Envelope) {
			if env.IntegrationID == "slow" {
				time.Sleep(3 * step)
			}
		}}
		h := harness.NewProducerHarness(t, p, harness.Options{Name: "test-dispatch-once", Backoff: backoff})
		var ids []string
		for i := 0; i < 3; i++ {
			for _, c := range []string{"slow", "fast"} {
				id := fmt.Sprintf("%s-%d", c, i)
				ids = append(ids, id)
				h.Publish(t, newEnv(c, id))
			}
		}
		// slow-2 waits for slow-0 and slow-1: about 3 s, six ack waits.
		waitUntil(t, 15*time.Second, func() bool { return len(p.orderOf("slow")) >= 3 }, "slow connection done")
		time.Sleep(4 * step) // room for a redelivery that should not come
		for _, id := range ids {
			if n := p.callCount(id); n != 1 {
				t.Errorf("%s delivered %d times, want 1", id, n)
			}
		}
		h.ExpectNoDLQ(t, step)
	})
}

// Serial dispatch is still there for whoever sets 1, and it is serial:
// another connection's message waits for the stuck one.
func TestDispatch_ConcurrencyOneIsSerial(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	unstick := func() { once.Do(func() { close(release) }) }
	defer unstick()
	p := &recordingProducer{block: func(env *envelope.Envelope) {
		if env.IntegrationID == "slow" {
			<-release
		}
	}}
	h := harness.NewProducerHarness(t, p, harness.Options{Name: "test-dispatch-serial", DispatchConcurrency: 1})
	h.Publish(t, newEnv("slow", "slow-0"))
	waitUntil(t, 5*time.Second, func() bool { _, ok := p.firstCall("slow-0"); return ok }, "stuck delivery started")
	h.Publish(t, newEnv("fast", "fast-0"))
	time.Sleep(otherConnectionBound)
	if _, ok := p.firstCall("fast-0"); ok {
		t.Fatal("serial dispatch delivered another connection's message while one was stuck")
	}
	unstick()
	waitUntil(t, 5*time.Second, func() bool { _, ok := p.firstCall("fast-0"); return ok }, "delivered after the stuck one")
}

// Shutting down with deliveries of several connections in flight and more
// waiting: every one of them is finished, none twice, and no goroutine of the
// worker (the dispatch loop, its lanes, the heartbeats) is left once the
// harness has stopped.
func TestDispatch_ShutdownFinishesHeldAndLeaksNothing(t *testing.T) {
	release := make(chan struct{})
	p := &recordingProducer{block: func(*envelope.Envelope) { <-release }}
	h := harness.NewProducerHarness(t, p, harness.Options{Name: "test-dispatch-stop"})
	var ids []string
	for i := 0; i < 3; i++ {
		for c := 0; c < 3; c++ {
			id := fmt.Sprintf("conn-%d-%d", c, i)
			ids = append(ids, id)
			h.Publish(t, newEnv(fmt.Sprintf("conn-%d", c), id))
		}
	}
	waitUntil(t, 5*time.Second, func() bool { return p.peak() == 3 }, "three connections in flight")
	// Every message is with the worker before it stops; one still on the
	// server would rightly be left there.
	js, err := h.NATS().JetStream()
	if err != nil {
		t.Fatalf("jetstream: %v", err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		ci, err := js.ConsumerInfo(messaging.MainStreamName, "test-dispatch-stop")
		return err == nil && ci.NumPending == 0 && ci.NumAckPending == len(ids)
	}, "all messages delivered to the worker")

	stopped := make(chan struct{})
	go func() { defer close(stopped); h.Stop() }()
	time.Sleep(100 * time.Millisecond) // the stop is waiting on the handlers
	close(release)
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("harness did not stop")
	}
	for _, id := range ids {
		if n := p.callCount(id); n != 1 {
			t.Errorf("%s delivered %d times by the stopping worker, want 1", id, n)
		}
	}

	// Counted by what they run rather than against a baseline: the embedded
	// server's teardown and os/signal leave goroutines of their own.
	deadline := time.Now().Add(5 * time.Second)
	for {
		left := workerGoroutines()
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d worker goroutines left after stop:\n%s", len(left), strings.Join(left, "\n\n"))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// workerGoroutines returns the stacks of goroutines running code of the
// messaging or sdk packages (not the harness or this test).
func workerGoroutines() []string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	var out []string
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "vrsky/pkg/messaging.") || strings.Contains(g, "vrsky/pkg/sdk.") {
			out = append(out, g)
		}
	}
	return out
}
