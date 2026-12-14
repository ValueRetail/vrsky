package sdk_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/messaging"
	"github.com/ValueRetail/vrsky/pkg/sdk"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// #811: what happens to a message whose fifth and last attempt fails, when
// copying it to the DLQ fails too, or when the handler panics on it.
//
// nats-server makes no delivery past MaxDeliver: a message NAK'd on its last
// delivery is dropped from the durable's pending set on the next pull
// (getNextMsg, dc > maxdc), and one left unacked when its ack wait runs out
// (checkPending → hasMaxDeliveries). Before #811 the subscriber NAK'd on the
// fifth delivery, MaxDeliver then, so the message was in neither the durable
// nor the DLQ: it sat in VRSKY_DATA, which nothing reads by sequence, until
// it aged out. Since #832 MaxDeliver is one higher: a fifth attempt whose
// copy failed is left unacked and comes back once more, and that sixth
// delivery runs no handler, it only tries the DLQ again.
//
// The DLQ is broken by lowering VRSKY_DLQ's MaxMsgSize, which makes
// JetStream refuse the publish at once. EnsureStreams does not compare that
// field, so the subscriber's own first EnsureStreams (lazily, on its first
// DLQ publish) leaves it alone. The harness's core subscription on vrsky.dlq.>
// sees every publish, refused or not, so it counts the attempts; what reached
// the DLQ is read from the stream.
func TestProducer_LastDeliveryReachesTheDLQ(t *testing.T) {
	ms := time.Millisecond
	// Delivery 5 comes 600 ms after delivery 4, and its ack wait is the last
	// step, 600 ms, which the heartbeat keeps open while the DLQ is retried.
	backoff := []time.Duration{100 * ms, 100 * ms, 100 * ms, 600 * ms}
	tests := []struct {
		name string
		// fail answers delivery n (from 1).
		fail func(n int) error
		// dlqDown breaks the DLQ before the message is published, and
		// restoreAfter mends it that long after refused DLQ publish
		// restoreOn (0: never). The second try comes 500 ms after the
		// first, and the sixth delivery 600 ms after the third try, so
		// 100 ms leaves a wide margin on both sides.
		dlqDown      bool
		restoreAfter time.Duration
		restoreOn    int32
		wantInDLQ    bool
		wantLastErr  string // substring of X-Vrsky-Last-Error
		// wantPublishes is how many DLQ publishes the subscriber makes.
		wantPublishes int
		// wantGaveUp: vrsky_dlq_publish_failed_total went up by one.
		wantGaveUp bool
	}{
		{
			name:          "handler error, DLQ up",
			fail:          func(int) error { return errTarget },
			wantInDLQ:     true,
			wantLastErr:   "target down",
			wantPublishes: 1,
		},
		{
			// Before: no DLQ copy; the panic took the retry path, whose NAK
			// nats-server never answers on the last delivery.
			name:          "handler panics on every delivery",
			fail:          func(int) error { panic("connector bug") },
			wantInDLQ:     true,
			wantLastErr:   "handler panicked: connector bug",
			wantPublishes: 1,
		},
		{
			name: "handler panics on the last delivery only",
			fail: func(n int) error {
				if n == messaging.MaxDeliveryAttempts {
					panic("connector bug on the last try")
				}
				return errTarget
			},
			wantInDLQ:     true,
			wantLastErr:   "handler panicked: connector bug on the last try",
			wantPublishes: 1,
		},
		{
			// Before: one refused publish, a NAK, and the message was gone.
			// Now the publish is retried in place and the second or third
			// try gets through.
			name:          "DLQ refuses, then recovers",
			fail:          func(int) error { return errTarget },
			dlqDown:       true,
			restoreAfter:  100 * ms,
			restoreOn:     1,
			wantInDLQ:     true,
			wantLastErr:   "target down",
			wantPublishes: 2,
		},
		{
			// #832: before, the message was lost here. The sixth delivery
			// copies it, with the error of the fifth attempt.
			name:          "DLQ refuses on the last attempt, back for the sixth delivery",
			fail:          func(int) error { return errTarget },
			dlqDown:       true,
			restoreAfter:  100 * ms,
			restoreOn:     messaging.DLQPublishAttempts,
			wantInDLQ:     true,
			wantLastErr:   "target down",
			wantPublishes: messaging.DLQPublishAttempts + 1,
		},
		{
			name:          "panic and the DLQ refuses on the last attempt only",
			fail:          func(int) error { panic("connector bug") },
			dlqDown:       true,
			restoreAfter:  100 * ms,
			restoreOn:     messaging.DLQPublishAttempts,
			wantInDLQ:     true,
			wantLastErr:   "handler panicked: connector bug",
			wantPublishes: messaging.DLQPublishAttempts + 1,
		},
		{
			// Three tries on the fifth delivery and three on the sixth,
			// then it is given up on, logged and counted once.
			name:          "DLQ refuses throughout",
			fail:          func(int) error { return errTarget },
			dlqDown:       true,
			wantInDLQ:     false,
			wantPublishes: 2 * messaging.DLQPublishAttempts,
			wantGaveUp:    true,
		},
		{
			name:          "panic and the DLQ refuses throughout",
			fail:          func(int) error { panic("connector bug") },
			dlqDown:       true,
			wantInDLQ:     false,
			wantPublishes: 2 * messaging.DLQPublishAttempts,
			wantGaveUp:    true,
		},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			durable := "test-producer-last-delivery-" + string(rune('a'+i))
			var (
				js       nats.JetStreamContext
				restored atomic.Bool
				attempts atomic.Int32
				lastAt   atomic.Int64
			)
			p := &failingProducer{fail: func(string) error {
				n := int(attempts.Add(1))
				if n == messaging.MaxDeliveryAttempts {
					lastAt.Store(time.Now().UnixNano())
				}
				return tt.fail(n)
			}}
			h := harness.NewProducerHarness(t, p, harness.Options{Name: durable, Backoff: backoff})
			var err error
			if js, err = h.NATS().JetStream(); err != nil {
				t.Fatalf("jetstream: %v", err)
			}
			var publishes atomic.Int32
			sub, err := h.NATS().Subscribe("vrsky.dlq.tenant-a.>", func(*nats.Msg) {
				if publishes.Add(1) == tt.restoreOn && tt.dlqDown && tt.restoreAfter > 0 {
					time.AfterFunc(tt.restoreAfter, func() {
						setDLQMaxMsgSize(t, js, -1)
						restored.Store(true)
					})
				}
			})
			if err != nil {
				t.Fatalf("subscribe: %v", err)
			}
			t.Cleanup(func() { _ = sub.Unsubscribe() })
			if tt.dlqDown {
				setDLQMaxMsgSize(t, js, 1)
			}
			gaveUpBefore := dlqPublishFailed(t, durable)

			env := envelope.New()
			env.TenantID, env.IntegrationID = "tenant-a", "conn-a"
			env.Payload = []byte(`{"n":1}`)
			h.Publish(t, env)

			// Five attempts take about a second; the DLQ retries up to a few
			// more on the fifth delivery and again on the sixth. Then give
			// the ack wait time to run out, and the server time to show a
			// seventh delivery if it were ever going to.
			deadline := time.Now().Add(20 * time.Second)
			for attempts.Load() < messaging.MaxDeliveryAttempts && time.Now().Before(deadline) {
				time.Sleep(20 * ms)
			}
			if n := attempts.Load(); n < messaging.MaxDeliveryAttempts {
				t.Fatalf("delivered %d times within 20 s, want %d", n, messaging.MaxDeliveryAttempts)
			}
			settle := time.Unix(0, lastAt.Load()).Add(2*messaging.DLQPublishTimeout + 8*time.Second)
			for time.Now().Before(settle) && !done(tt.wantGaveUp, gaveUpBefore, durable, t, js, tt.wantInDLQ) {
				time.Sleep(50 * ms)
			}
			if tt.wantGaveUp {
				// Given up on, on the sixth delivery, the message is left
				// unacked, not NAK'd: the durable still counts it until its
				// ack wait (600 ms here, from the last heartbeat) runs out.
				// A NAK would have it dropped on the next pull, within a
				// poll.
				if ci, err := js.ConsumerInfo(messaging.MainStreamName, durable); err != nil {
					t.Errorf("consumer info: %v", err)
				} else if ci.NumAckPending != 1 {
					t.Errorf("right after giving up the durable has %d unacked, want 1 (left unacked)", ci.NumAckPending)
				}
			}
			time.Sleep(backoff[len(backoff)-1] + 500*ms)

			// The sixth delivery, when there is one, does not run Deliver.
			if n := attempts.Load(); n != messaging.MaxDeliveryAttempts {
				t.Errorf("Deliver ran %d times, want %d", n, messaging.MaxDeliveryAttempts)
			}
			if tt.restoreAfter > 0 && !restored.Load() {
				t.Fatal("the DLQ was never restored")
			}
			copies, last := dlqCopies(t, js, "tenant-a", "conn-a")
			where := whereIsIt(js, durable)
			t.Logf("DLQ copies: %d, DLQ publishes: %d; %s", copies, publishes.Load(), where)
			if tt.wantInDLQ {
				if copies != 1 {
					t.Fatalf("%d copies in the DLQ, want 1 (%s)", copies, where)
				}
				if got := last.Header.Get("X-Vrsky-Last-Error"); !strings.Contains(got, tt.wantLastErr) {
					t.Errorf("X-Vrsky-Last-Error = %q, want it to contain %q", got, tt.wantLastErr)
				}
				if got, err := envelope.Unmarshal(last.Data); err != nil || got.ID != env.ID {
					t.Errorf("the DLQ copy is not envelope %s (%v)", env.ID, err)
				}
				if got := last.Header.Get("X-Vrsky-Delivered"); got != fmt.Sprint(messaging.MaxDeliveryAttempts) {
					t.Errorf("X-Vrsky-Delivered = %q, want %d", got, messaging.MaxDeliveryAttempts)
				}
			} else if copies != 0 {
				t.Errorf("%d copies in the DLQ, want none (it refused them)", copies)
			}
			if got := int(publishes.Load()); got != tt.wantPublishes {
				t.Errorf("%d DLQ publishes, want %d", got, tt.wantPublishes)
			}
			if got := dlqPublishFailed(t, durable) - gaveUpBefore; got != b2f(tt.wantGaveUp) {
				t.Errorf("vrsky_dlq_publish_failed_total went up by %v, want %v", got, b2f(tt.wantGaveUp))
			}
			// Whatever happened, the payload is still in the data stream at
			// its sequence: that is what an operator recovers it from.
			if _, err := js.GetMsg(messaging.MainStreamName, 1); err != nil {
				t.Errorf("the message is gone from %s: %v", messaging.MainStreamName, err)
			}
		})
	}
}

var errTarget = errorString("target down")

type errorString string

func (e errorString) Error() string { return string(e) }

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// done reports whether the outcome a case waits for has happened.
func done(wantGaveUp bool, before float64, durable string, t *testing.T, js nats.JetStreamContext, wantInDLQ bool) bool {
	if wantGaveUp {
		return dlqPublishFailed(t, durable) > before
	}
	if wantInDLQ {
		n, _ := dlqCopies(t, js, "tenant-a", "conn-a")
		return n > 0
	}
	return false
}

var dlqConfigMu sync.Mutex

// setDLQMaxMsgSize sets VRSKY_DLQ's MaxMsgSize: 1 refuses every publish, -1
// is unlimited again.
func setDLQMaxMsgSize(t *testing.T, js nats.JetStreamContext, size int32) {
	dlqConfigMu.Lock()
	defer dlqConfigMu.Unlock()
	info, err := js.StreamInfo(messaging.DLQStreamName)
	if err != nil {
		t.Errorf("DLQ info: %v", err)
		return
	}
	cfg := info.Config
	cfg.MaxMsgSize = size
	if _, err := js.UpdateStream(&cfg); err != nil {
		t.Errorf("DLQ update: %v", err)
	}
}

// dlqCopies counts the messages VRSKY_DLQ holds for a connection, and
// returns the last.
func dlqCopies(t *testing.T, js nats.JetStreamContext, tenant, conn string) (int, *nats.RawStreamMsg) {
	subj := messaging.DLQSubject(tenant, conn)
	info, err := js.StreamInfo(messaging.DLQStreamName, &nats.StreamInfoRequest{SubjectsFilter: subj})
	if err != nil {
		t.Errorf("DLQ info: %v", err)
		return 0, nil
	}
	n := int(info.State.Subjects[subj])
	if n == 0 {
		return 0, nil
	}
	m, err := js.GetLastMsg(messaging.DLQStreamName, subj)
	if err != nil {
		t.Errorf("DLQ last message: %v", err)
	}
	return n, m
}

// whereIsIt describes the durable's view of the message, for the log.
func whereIsIt(js nats.JetStreamContext, durable string) string {
	ci, err := js.ConsumerInfo(messaging.MainStreamName, durable)
	if err != nil {
		return "consumer info: " + err.Error()
	}
	return fmt.Sprintf("durable: ack floor at stream seq %d, %d unacked, %d redelivered, %d not yet delivered",
		ci.AckFloor.Stream, ci.NumAckPending, ci.NumRedelivered, ci.NumPending)
}

// dlqPublishFailed reads vrsky_dlq_publish_failed_total for one worker.
func dlqPublishFailed(t *testing.T, worker string) float64 {
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Errorf("gather: %v", err)
		return 0
	}
	var sum float64
	for _, mf := range mfs {
		if mf.GetName() != "vrsky_dlq_publish_failed_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "worker" && l.GetValue() == worker {
					sum += m.GetCounter().GetValue()
				}
			}
		}
	}
	return sum
}

// #832, through the SDK runner: a worker killed during the fifth attempt
// (its connection closes; no heartbeat, ack or NAK follows) used to lose the
// message when the ack wait ran out, since nats-server makes no delivery past
// MaxDeliver. With MaxDeliver one higher, the next worker on the durable gets
// a sixth delivery, does not run Deliver, and copies the message to the DLQ,
// once, saying the fifth attempt did not finish.
func TestProducer_KilledOnTheLastAttemptReachesTheDLQ(t *testing.T) {
	ms := time.Millisecond
	backoff := []time.Duration{100 * ms, 100 * ms, 100 * ms, 600 * ms}
	const durable = "test-producer-killed-on-last"
	nc, js, cleanup := harness.StartEmbeddedJetStream(t)
	defer cleanup()
	if err := messaging.EnsureStreams(js); err != nil {
		t.Fatalf("ensure streams: %v", err)
	}
	var copies atomic.Int32
	var firstCopy atomic.Pointer[nats.Msg]
	dlqSub, err := nc.Subscribe("vrsky.dlq.>", func(m *nats.Msg) {
		if copies.Add(1) == 1 {
			firstCopy.Store(m)
		}
	})
	if err != nil {
		t.Fatalf("subscribe dlq: %v", err)
	}
	defer func() { _ = dlqSub.Unsubscribe() }()

	run := func(conn *nats.Conn, p *failingProducer) func() {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- sdk.RunProducer(ctx, durable, p, sdk.WithNATSConn(conn), sdk.WithoutHealthServer(),
				sdk.WithDispatchBackoff(backoff...))
		}()
		return func() {
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Error("a worker did not stop within 10 s")
			}
		}
	}

	// Worker A dies on its fifth attempt.
	ncA, err := nats.Connect(nc.ConnectedUrl())
	if err != nil {
		t.Fatalf("connect A: %v", err)
	}
	defer ncA.Close()
	var attempts atomic.Int32
	dead, release := make(chan struct{}), make(chan struct{})
	stopA := run(ncA, &failingProducer{fail: func(string) error {
		if attempts.Add(1) == messaging.MaxDeliveryAttempts {
			ncA.Close()
			close(dead)
			<-release // frozen; whatever it answers goes nowhere
			return nil
		}
		return errTarget
	}})
	defer stopA()
	defer close(release) // runs before stopA

	time.Sleep(150 * ms) // let the durable register, as the harness does
	env := envelope.New()
	env.TenantID, env.IntegrationID = "tenant-a", "conn-a"
	env.Payload = []byte(`{"n":1}`)
	body, err := envelope.Marshal(env)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := messaging.NewPublisher(js).Publish(context.Background(), env.TenantID, env.IntegrationID, env.ID, body); err != nil {
		t.Fatalf("publish: %v", err)
	}
	select {
	case <-dead:
	case <-time.After(15 * time.Second):
		t.Fatalf("worker A never reached its fifth attempt (%d)", attempts.Load())
	}

	// Worker B: the other replica, or A's pod restarted.
	ncB, err := nats.Connect(nc.ConnectedUrl())
	if err != nil {
		t.Fatalf("connect B: %v", err)
	}
	defer ncB.Close()
	var bCalls atomic.Int32
	stopB := run(ncB, &failingProducer{fail: func(string) error {
		bCalls.Add(1)
		return errTarget
	}})
	defer stopB()

	deadline := time.Now().Add(10 * time.Second)
	for copies.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * ms)
	}
	time.Sleep(backoff[len(backoff)-1] + 700*ms) // room for a second copy
	if n := copies.Load(); n != 1 {
		t.Fatalf("%d DLQ publishes, want 1 (%s)", n, whereIsIt(js, durable))
	}
	if n, _ := dlqCopies(t, js, "tenant-a", "conn-a"); n != 1 {
		t.Errorf("%d copies in the DLQ, want 1", n)
	}
	m := firstCopy.Load()
	if got, err := envelope.Unmarshal(m.Data); err != nil || got.ID != env.ID {
		t.Errorf("the DLQ copy is not envelope %s (%v)", env.ID, err)
	}
	if got := m.Header.Get("X-Vrsky-Delivered"); got != fmt.Sprint(messaging.MaxDeliveryAttempts) {
		t.Errorf("X-Vrsky-Delivered = %q, want %d", got, messaging.MaxDeliveryAttempts)
	}
	if got := m.Header.Get("X-Vrsky-Last-Error"); got != messaging.ErrLastAttemptUnfinished.Error() {
		t.Errorf("X-Vrsky-Last-Error = %q, want %q", got, messaging.ErrLastAttemptUnfinished)
	}
	if got := m.Header.Get("X-Vrsky-Worker"); got != durable {
		t.Errorf("X-Vrsky-Worker = %q, want %s", got, durable)
	}
	if n := bCalls.Load(); n != 0 {
		t.Errorf("worker B ran Deliver %d times on the sixth delivery, want 0", n)
	}
	if n := attempts.Load(); n != messaging.MaxDeliveryAttempts {
		t.Errorf("worker A ran Deliver %d times, want %d", n, messaging.MaxDeliveryAttempts)
	}
	if ci, err := js.ConsumerInfo(messaging.MainStreamName, durable); err != nil {
		t.Errorf("consumer info: %v", err)
	} else if ci.NumAckPending != 0 {
		t.Errorf("the durable still has %d unacked, want 0", ci.NumAckPending)
	}
}
