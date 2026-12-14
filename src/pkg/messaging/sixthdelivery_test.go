package messaging

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// #832: the durable's MaxDeliver is one higher than the attempts the
// subscriber counts. The extra delivery comes only when the last attempt
// ended without a DLQ copy, and it only copies the message to the DLQ.
//
// "Killed" here is what a killed or OOM-killed pod looks like to the server:
// the worker's connection closes in the middle of the attempt, so no
// heartbeat, ack or NAK follows. A second subscriber on the same durable,
// with its own connection, stands in for the replica or the restarted pod
// that gets the next delivery.

// copyHookJS calls afterDLQCopy after a DLQ publish that the stream stored,
// and answers the first loseAnswers DLQ publishes with a timeout although the
// stream stored them (the PubAck lost on the way back).
type copyHookJS struct {
	nats.JetStreamContext
	afterDLQCopy func()
	loseAnswers  int32
	dlqPublishes atomic.Int32
}

func (c *copyHookJS) PublishMsg(m *nats.Msg, opts ...nats.PubOpt) (*nats.PubAck, error) {
	if !strings.HasPrefix(m.Subject, "vrsky.dlq.") {
		return c.JetStreamContext.PublishMsg(m, opts...)
	}
	n := c.dlqPublishes.Add(1)
	ack, err := c.JetStreamContext.PublishMsg(m, opts...)
	if err == nil && c.afterDLQCopy != nil {
		c.afterDLQCopy()
	}
	if err == nil && n <= c.loseAnswers {
		return nil, nats.ErrTimeout
	}
	return ack, err
}

func TestSixthDeliveryOnlyDeadLetters(t *testing.T) {
	ms := time.Millisecond
	// Delivery 5's ack wait, and the sixth's, is the last step: 600 ms from
	// the last heartbeat, which runs every 100 ms while a message is held.
	backoff := []time.Duration{50 * ms, 50 * ms, 50 * ms, 600 * ms}
	const tenant, conn = "tenant-a", "conn-a"
	errTargetDown := errors.New("target down")

	tests := []struct {
		name string
		// fail answers attempt n of worker A (from 1); nil acks.
		fail func(n int) error
		// kill closes worker A's connection while its handler holds attempt
		// 5. killAfterCopy closes it right after A's DLQ copy was stored, so
		// its ack never reaches the server. Either way worker B is started
		// once A is dead.
		kill, killAfterCopy bool
		// dlqDown has the DLQ refuse every publish from the start;
		// restoreOnPublish mends it 100 ms after that many publishes (0:
		// never). loseAnswers: the first that many DLQ publishes are stored
		// but answered with a timeout.
		dlqDown          bool
		restoreOnPublish int32
		loseAnswers      int32
		// What must have happened once it has settled.
		wantCalls     int32 // handler runs, A and B together
		wantCopies    int
		wantPublishes int32
		wantLastErr   string // substring of X-Vrsky-Last-Error
		wantMoved     float64
		wantGaveUp    float64
	}{
		{
			name:          "worker killed during the last attempt",
			fail:          func(int) error { return errTargetDown },
			kill:          true,
			wantCalls:     MaxDeliveryAttempts,
			wantCopies:    1,
			wantPublishes: 1,
			wantLastErr:   ErrLastAttemptUnfinished.Error(),
			wantMoved:     1,
		},
		{
			name:             "DLQ refuses on the last attempt, back for the sixth delivery",
			fail:             func(int) error { return errTargetDown },
			dlqDown:          true,
			restoreOnPublish: DLQPublishAttempts,
			wantCalls:        MaxDeliveryAttempts,
			wantCopies:       1,
			wantPublishes:    DLQPublishAttempts + 1,
			wantLastErr:      "target down",
			wantMoved:        1,
		},
		{
			name: "handler panics on the last attempt while the DLQ refuses",
			fail: func(n int) error {
				if n == MaxDeliveryAttempts {
					panic("connector bug")
				}
				return errTargetDown
			},
			dlqDown:          true,
			restoreOnPublish: DLQPublishAttempts,
			wantCalls:        MaxDeliveryAttempts,
			wantCopies:       1,
			wantPublishes:    DLQPublishAttempts + 1,
			wantLastErr:      "handler panicked: connector bug",
			wantMoved:        1,
		},
		{
			// The sixth delivery publishes again with the same Msg-Id, and
			// the DLQ's duplicate window drops it. Worker A counted its copy;
			// worker B cannot know that, so it counts the duplicate too: a
			// double count, chosen over a copy nobody counts.
			name:          "DLQ copy stored on the last attempt, its ack lost",
			fail:          func(int) error { return errTargetDown },
			killAfterCopy: true,
			wantCalls:     MaxDeliveryAttempts,
			wantCopies:    1,
			wantPublishes: 2,
			wantLastErr:   "target down",
			wantMoved:     2,
		},
		{
			// Every try on the fifth delivery is stored but times out, so
			// that delivery counts nothing; the sixth gets a duplicate and
			// must count it, or the copy is in the DLQ uncounted.
			name:          "DLQ copies stored but timed out on the last attempt",
			fail:          func(int) error { return errTargetDown },
			loseAnswers:   DLQPublishAttempts,
			wantCalls:     MaxDeliveryAttempts,
			wantCopies:    1,
			wantPublishes: DLQPublishAttempts + 1,
			wantLastErr:   "target down",
			wantMoved:     1,
		},
		{
			name:          "DLQ refuses on the last attempt and the sixth delivery",
			fail:          func(int) error { return errTargetDown },
			dlqDown:       true,
			wantCalls:     MaxDeliveryAttempts,
			wantCopies:    0,
			wantPublishes: 2 * DLQPublishAttempts,
			wantGaveUp:    1,
		},
		{
			name: "succeeds on attempt 3",
			fail: func(n int) error {
				if n < 3 {
					return errTargetDown
				}
				return nil
			},
			wantCalls: 3,
		},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			durable := "sixth-delivery-" + string(rune('a'+i))
			nc, js, cleanup := startServer(t)
			defer cleanup()
			if err := EnsureStreams(js); err != nil {
				t.Fatalf("EnsureStreams: %v", err)
			}
			url := nc.ConnectedUrl()

			// Every DLQ publish, stored or refused, passes this subject.
			var publishes atomic.Int32
			restored := make(chan struct{})
			dlqSub, err := nc.Subscribe("vrsky.dlq.>", func(*nats.Msg) {
				if n := publishes.Add(1); tt.restoreOnPublish > 0 && n == tt.restoreOnPublish {
					time.AfterFunc(100*ms, func() {
						setDLQMaxMsgSizeIn(t, js, -1)
						close(restored)
					})
				}
			})
			if err != nil {
				t.Fatalf("subscribe dlq: %v", err)
			}
			defer func() { _ = dlqSub.Unsubscribe() }()
			if tt.dlqDown {
				setDLQMaxMsgSizeIn(t, js, 1)
			}
			movedBefore := testutil.ToFloat64(dlqCount.WithLabelValues(conn, durable))
			gaveUpBefore := testutil.ToFloat64(dlqPublishFailedCount.WithLabelValues(conn, durable))

			// Worker A, on its own connection.
			ncA, err := nats.Connect(url)
			if err != nil {
				t.Fatalf("connect A: %v", err)
			}
			defer ncA.Close()
			jsA, err := ncA.JetStream()
			if err != nil {
				t.Fatalf("jetstream A: %v", err)
			}
			dead := make(chan struct{})
			var killOnce sync.Once
			killA := func() { killOnce.Do(func() { ncA.Close(); close(dead) }) }
			hook := &copyHookJS{JetStreamContext: jsA, loseAnswers: tt.loseAnswers}
			if tt.killAfterCopy {
				hook.afterDLQCopy = killA
			}
			release := make(chan struct{})
			var calls atomic.Int32
			opts := SubscriberOpts{DurableName: durable, Backoff: backoff, HeartbeatInterval: 100 * ms}
			subA, err := Subscribe(hook, opts, func(context.Context, *nats.Msg) error {
				n := int(calls.Add(1))
				if tt.kill && n == MaxDeliveryAttempts {
					killA()
					<-release // frozen until the test ends; its ack goes nowhere
					return nil
				}
				return tt.fail(n)
			})
			if err != nil {
				t.Fatalf("Subscribe A: %v", err)
			}
			defer subA.Stop()
			defer close(release) // runs first: Stop waits for the frozen handler

			if err := NewPublisher(js).Publish(context.Background(), tenant, conn, "m-1", []byte("payload")); err != nil {
				t.Fatalf("publish: %v", err)
			}

			if tt.kill || tt.killAfterCopy {
				select {
				case <-dead:
				case <-time.After(10 * time.Second):
					t.Fatalf("worker A never reached the point to kill it (%d calls)", calls.Load())
				}
				// The replica or restarted pod that gets the next delivery.
				ncB, err := nats.Connect(url)
				if err != nil {
					t.Fatalf("connect B: %v", err)
				}
				defer ncB.Close()
				jsB, err := ncB.JetStream()
				if err != nil {
					t.Fatalf("jetstream B: %v", err)
				}
				subB, err := Subscribe(jsB, opts, func(context.Context, *nats.Msg) error {
					calls.Add(1)
					return errors.New("worker B ran the handler")
				})
				if err != nil {
					t.Fatalf("Subscribe B: %v", err)
				}
				defer subB.Stop()
			}

			// Settled: the copy is there, or the attempts are used up. The
			// DLQ tries take 2.5 s per delivery when refused at once.
			settled := func() bool {
				if copies, _ := dlqCopiesIn(t, js, tenant, conn); copies >= max(tt.wantCopies, 1) {
					// Counted too: a copy can be stored before the tries end.
					return testutil.ToFloat64(dlqCount.WithLabelValues(conn, durable))-movedBefore >= tt.wantMoved
				}
				if tt.wantGaveUp > 0 {
					return testutil.ToFloat64(dlqPublishFailedCount.WithLabelValues(conn, durable)) > gaveUpBefore
				}
				return tt.wantCopies == 0 && calls.Load() >= tt.wantCalls
			}
			waitFor(t, settled, 15*time.Second)
			if tt.wantGaveUp > 0 {
				// Given up on, the sixth delivery is left unacked, not NAK'd.
				if ci, err := js.ConsumerInfo(MainStreamName, durable); err != nil {
					t.Errorf("consumer info: %v", err)
				} else if ci.NumAckPending != 1 {
					t.Errorf("right after giving up the durable has %d unacked, want 1", ci.NumAckPending)
				}
			}
			// Long enough for one more ack wait to run out, so a further
			// delivery or copy would show.
			time.Sleep(backoff[len(backoff)-1] + 700*ms)
			if tt.restoreOnPublish > 0 {
				select {
				case <-restored:
				default:
					t.Fatal("the DLQ was never restored")
				}
			}

			if got := calls.Load(); got != tt.wantCalls {
				t.Errorf("the handler ran %d times, want %d", got, tt.wantCalls)
			}
			copies, last := dlqCopiesIn(t, js, tenant, conn)
			if copies != tt.wantCopies {
				t.Errorf("%d copies in the DLQ, want %d", copies, tt.wantCopies)
			}
			if got := publishes.Load(); got != tt.wantPublishes {
				t.Errorf("%d DLQ publishes, want %d", got, tt.wantPublishes)
			}
			if last != nil {
				if got := last.Header.Get("X-Vrsky-Last-Error"); !strings.Contains(got, tt.wantLastErr) {
					t.Errorf("X-Vrsky-Last-Error = %q, want it to contain %q", got, tt.wantLastErr)
				}
				if got := last.Header.Get("X-Vrsky-Delivered"); got != "5" {
					t.Errorf("X-Vrsky-Delivered = %q, want 5: the sixth delivery is not an attempt", got)
				}
				if got := last.Header.Get(nats.MsgIdHdr); got != MainStreamName+"-1" {
					t.Errorf("Nats-Msg-Id = %q, want %s-1", got, MainStreamName)
				}
				if string(last.Data) != "payload" {
					t.Errorf("the DLQ copy holds %q, want the payload", last.Data)
				}
			}
			if got := testutil.ToFloat64(dlqCount.WithLabelValues(conn, durable)) - movedBefore; got != tt.wantMoved {
				t.Errorf("vrsky_dlq_messages_total went up by %v, want %v", got, tt.wantMoved)
			}
			if got := testutil.ToFloat64(dlqPublishFailedCount.WithLabelValues(conn, durable)) - gaveUpBefore; got != tt.wantGaveUp {
				t.Errorf("vrsky_dlq_publish_failed_total went up by %v, want %v", got, tt.wantGaveUp)
			}
			ci, err := js.ConsumerInfo(MainStreamName, durable)
			if err != nil {
				t.Fatalf("consumer info: %v", err)
			}
			if ci.NumAckPending != 0 || ci.NumPending != 0 {
				t.Errorf("the durable still has %d unacked and %d undelivered, want none", ci.NumAckPending, ci.NumPending)
			}
			if ci.Config.MaxDeliver != ConsumerMaxDeliver {
				t.Errorf("MaxDeliver = %d, want %d", ci.Config.MaxDeliver, ConsumerMaxDeliver)
			}
			// Whatever happened, the payload is still in the data stream.
			if _, err := js.GetMsg(MainStreamName, 1); err != nil {
				t.Errorf("the message is gone from %s: %v", MainStreamName, err)
			}
		})
	}
}

// The process that counted a last attempt's copy does not count the
// duplicate of the delivery after it, once; anything it has not counted, it
// does not claim.
func TestCountedIsTakenOnce(t *testing.T) {
	s := &Subscriber{opts: SubscriberOpts{MaxAckPending: 2}}
	if s.takeCounted(7) {
		t.Fatal("seq 7 counted before anything was remembered")
	}
	s.rememberCounted(7)
	if !s.takeCounted(7) {
		t.Fatal("seq 7 not found after rememberCounted")
	}
	if s.takeCounted(7) {
		t.Fatal("seq 7 taken twice")
	}
	// Full: a third entry is not kept, so its duplicate would be counted.
	s.rememberCounted(1)
	s.rememberCounted(2)
	s.rememberCounted(3)
	if s.takeCounted(3) {
		t.Error("an entry past MaxAckPending was kept")
	}
}

// A durable made by the code before #832, with MaxDeliver 5, is raised to 6
// in place by the next Subscribe, keeping its position: nothing it acked, and
// nothing the server already dropped at MaxDeliver, comes back.
func TestMaxDeliverRaisedInPlaceReplaysNothing(t *testing.T) {
	_, js, cleanup := startServer(t)
	defer cleanup()
	if err := EnsureStreams(js); err != nil {
		t.Fatalf("EnsureStreams: %v", err)
	}
	const durable = "max-deliver-raised"
	ms := time.Millisecond
	old := []time.Duration{50 * ms, 50 * ms, 50 * ms, 50 * ms}
	if _, err := js.AddConsumer(MainStreamName, &nats.ConsumerConfig{
		Durable: durable, AckPolicy: nats.AckExplicitPolicy,
		AckWait: old[0], BackOff: old, MaxAckPending: 32,
		MaxDeliver: MaxDeliveryAttempts, FilterSubject: MainSubjectAll,
		InactiveThreshold: ConsumerInactiveThreshold,
	}); err != nil {
		t.Fatalf("AddConsumer: %v", err)
	}
	pub := NewPublisher(js)
	for _, id := range []string{"acked", "dropped"} {
		if err := pub.Publish(context.Background(), "tenant-a", "conn-a", id, []byte(id)); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	// The old code: "acked" is acked, "dropped" is never answered, so the
	// server gives up on it after its fifth delivery.
	legacy, err := js.PullSubscribe(MainSubjectAll, "", nats.Bind(MainStreamName, durable), nats.ManualAck())
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	deliveries := 0
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ := legacy.Fetch(2, nats.MaxWait(200*ms))
		for _, m := range msgs {
			if string(m.Data) == "acked" {
				_ = m.Ack()
			} else {
				deliveries++
			}
		}
		ci, err := js.ConsumerInfo(MainStreamName, durable)
		if err == nil && ci.NumAckPending == 0 && ci.NumPending == 0 && deliveries >= MaxDeliveryAttempts {
			break
		}
	}
	_ = legacy.Unsubscribe()
	if deliveries != MaxDeliveryAttempts {
		t.Fatalf("the old durable delivered the unanswered message %d times, want %d", deliveries, MaxDeliveryAttempts)
	}

	if err := pub.Publish(context.Background(), "tenant-a", "conn-a", "new", []byte("new")); err != nil {
		t.Fatalf("publish: %v", err)
	}
	var mu sync.Mutex
	var got []string
	sub, err := Subscribe(js, SubscriberOpts{DurableName: durable}, func(_ context.Context, m *nats.Msg) error {
		mu.Lock()
		got = append(got, string(m.Data))
		mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	time.Sleep(time.Second)
	sub.Stop()

	ci, err := js.ConsumerInfo(MainStreamName, durable)
	if err != nil {
		t.Fatalf("consumer info: %v", err)
	}
	if ci.Config.MaxDeliver != ConsumerMaxDeliver {
		t.Errorf("MaxDeliver = %d after Subscribe, want %d", ci.Config.MaxDeliver, ConsumerMaxDeliver)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != "new" {
		t.Errorf("after the raise the handler got %q, want only [new]", got)
	}
}

// nats-server refuses a consumer whose BackOff is longer than its MaxDeliver.
// The schedules in use must still fit, and the longest that fits must still
// subscribe.
func TestBackoffFitsMaxDeliver(t *testing.T) {
	if len(DefaultBackoff) > ConsumerMaxDeliver {
		t.Errorf("DefaultBackoff has %d steps, more than MaxDeliver %d", len(DefaultBackoff), ConsumerMaxDeliver)
	}
	_, js, cleanup := startServer(t)
	defer cleanup()
	longest := make([]time.Duration, ConsumerMaxDeliver)
	for i := range longest {
		longest[i] = time.Second
	}
	sub, err := Subscribe(js, SubscriberOpts{DurableName: "longest-backoff", Backoff: longest},
		func(context.Context, *nats.Msg) error { return nil })
	if err != nil {
		t.Fatalf("Subscribe with %d backoff steps: %v", len(longest), err)
	}
	sub.Stop()
}

// The DLQ's duplicate window has to outlast the fifth delivery's ack wait
// (the last backoff step) and a worker coming back, or a copy made on the
// fifth delivery whose ack was lost gets a twin on the sixth (#832). The
// stream must have it, too, after EnsureStreams on a DLQ made with the
// server's default.
func TestDLQDuplicateWindowOutlastsTheLastAckWait(t *testing.T) {
	if last := DefaultBackoff[len(DefaultBackoff)-1]; DLQDuplicateWindow < 4*last {
		t.Errorf("DLQDuplicateWindow %v leaves less than three ack waits (%v) for a worker to come back", DLQDuplicateWindow, last)
	}
	_, js, cleanup := startServer(t)
	defer cleanup()
	if _, err := js.AddStream(&nats.StreamConfig{
		Name: DLQStreamName, Subjects: []string{DLQSubjectAll},
		Retention: nats.LimitsPolicy, Storage: nats.FileStorage, MaxAge: DLQRetention,
	}); err != nil {
		t.Fatalf("AddStream: %v", err)
	}
	if err := EnsureStreams(js); err != nil {
		t.Fatalf("EnsureStreams: %v", err)
	}
	info, err := js.StreamInfo(DLQStreamName)
	if err != nil {
		t.Fatalf("StreamInfo: %v", err)
	}
	if info.Config.Duplicates != DLQDuplicateWindow {
		t.Errorf("VRSKY_DLQ duplicate window = %v, want %v", info.Config.Duplicates, DLQDuplicateWindow)
	}
}

// setDLQMaxMsgSizeIn sets VRSKY_DLQ's MaxMsgSize: 1 refuses every publish,
// -1 is unlimited again. EnsureStreams does not compare the field, so a
// Subscribe in between leaves it alone.
func setDLQMaxMsgSizeIn(t *testing.T, js nats.JetStreamContext, size int32) {
	info, err := js.StreamInfo(DLQStreamName)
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

// dlqCopiesIn counts the messages VRSKY_DLQ holds for a connection, and
// returns the last.
func dlqCopiesIn(t *testing.T, js nats.JetStreamContext, tenant, conn string) (int, *nats.RawStreamMsg) {
	subj := DLQSubject(tenant, conn)
	info, err := js.StreamInfo(DLQStreamName, &nats.StreamInfoRequest{SubjectsFilter: subj})
	if err != nil {
		t.Errorf("DLQ info: %v", err)
		return 0, nil
	}
	n := int(info.State.Subjects[subj])
	if n == 0 {
		return 0, nil
	}
	m, err := js.GetLastMsg(DLQStreamName, subj)
	if err != nil {
		t.Errorf("DLQ last message: %v", err)
	}
	return n, m
}
