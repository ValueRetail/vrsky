package messaging

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"runtime/pprof"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// Tests for #778: heartbeats from receipt, and concurrent dispatch.

// multiOpts is a subscriber on every pipeline of the stop tests' tenant, so
// one durable sees several connections.
func multiOpts(durable string, concurrency int) SubscriberOpts {
	return SubscriberOpts{
		DurableName:   durable,
		FilterSubject: "vrsky.data.tenant-stop.>",
		Concurrency:   concurrency,
	}
}

// From the review of #777: a message fetched in the same batch as a slow one
// waits without being handled. With one subscriber on the durable that cost
// only time (no pull request was open, so nothing could be redelivered). With
// two, which is what data-filter and data-converter run and what every
// worker runs for a moment in a rolling update, the waiting message ran out
// its ack wait, went to the other subscriber's open pull request and was
// handled twice, the second time as an extra delivery attempt. Heartbeats now
// run from receipt, so it stays with the subscriber that holds it. With
// concurrent dispatch the subscriber's own next fetch is open too, so the
// waiting message (behind its connection's slow one) needs it as much.
func TestWaitingMessageIsNotHandledTwice(t *testing.T) {
	for _, concurrency := range []int{1, 4} {
		t.Run(fmt.Sprintf("concurrency%d", concurrency), func(t *testing.T) {
			_, js, cleanup := startServer(t)
			defer cleanup()

			durable := fmt.Sprintf("waiting-%d", concurrency)
			opts := stopOpts(durable, durable, 32)
			opts.Concurrency = concurrency
			// The default schedule: a 1 s ack wait, outlasted three times.
			const slow = 3 * time.Second

			var mu sync.Mutex
			seen := map[string][]string{} // body -> "<subscriber>:<NumDelivered>"
			started := make(chan struct{}, 1)
			handler := func(who string) Handler {
				return func(_ context.Context, m *nats.Msg) error {
					md, _ := m.Metadata()
					mu.Lock()
					seen[string(m.Data)] = append(seen[string(m.Data)], fmt.Sprintf("%s:%d", who, md.NumDelivered))
					mu.Unlock()
					if string(m.Data) == "slow" {
						select {
						case started <- struct{}{}:
						default:
						}
						time.Sleep(slow)
					}
					return nil
				}
			}
			// Both in the first subscriber's first batch, on one connection,
			// so "waiting" waits behind "slow" in either loop.
			for _, b := range []string{"slow", "waiting"} {
				if err := publishStop(js, durable, durable+b, b); err != nil {
					t.Fatalf("publish: %v", err)
				}
			}
			a, err := Subscribe(js, opts, handler("A"))
			if err != nil {
				t.Fatalf("Subscribe A: %v", err)
			}
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				a.Stop()
				t.Fatal("slow message never handled")
			}
			b, err := Subscribe(js, opts, handler("B"))
			if err != nil {
				a.Stop()
				t.Fatalf("Subscribe B: %v", err)
			}
			time.Sleep(slow + time.Second)
			timedStop(t, a.Stop)
			timedStop(t, b.Stop)

			mu.Lock()
			defer mu.Unlock()
			for _, body := range []string{"slow", "waiting"} {
				if got := seen[body]; len(got) != 1 || got[0] != "A:1" {
					t.Errorf("%s handled as %v, want once by A on its first delivery [A:1]", body, got)
				}
			}
			if ci := waitSettled(t, js, durable); ci.NumRedelivered != 0 {
				t.Errorf("NumRedelivered=%d, want 0", ci.NumRedelivered)
			}
		})
	}
}

// At most Concurrency handlers run at once, however many connections have
// messages waiting, and each message is handled once.
func TestConcurrencyIsBounded(t *testing.T) {
	_, js, cleanup := startServer(t)
	defer cleanup()

	const concurrency, conns = 3, 8
	var mu sync.Mutex
	running, peak := 0, 0
	calls := map[string]int{}
	release := make(chan struct{})
	sub, err := Subscribe(js, multiOpts("bounded", concurrency), func(_ context.Context, m *nats.Msg) error {
		mu.Lock()
		running++
		peak = max(peak, running)
		calls[string(m.Data)]++
		mu.Unlock()
		<-release
		mu.Lock()
		running--
		mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	for c := 0; c < conns; c++ {
		conn := fmt.Sprintf("conn-%d", c)
		if err := publishStop(js, conn, "bounded-"+conn, conn); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return running == concurrency }, 5*time.Second)
	time.Sleep(300 * time.Millisecond) // two polls: room for a fourth to start
	mu.Lock()
	if peak != concurrency {
		t.Errorf("%d handlers ran at once, want %d", peak, concurrency)
	}
	mu.Unlock()
	close(release)
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(calls) == conns }, 5*time.Second)
	timedStop(t, sub.Stop)
	mu.Lock()
	defer mu.Unlock()
	for body, n := range calls {
		if n != 1 {
			t.Errorf("%s handled %d times, want 1", body, n)
		}
	}
	if peak > concurrency {
		t.Errorf("%d handlers ran at once, want at most %d", peak, concurrency)
	}
}

// Failures on several connections at once keep the retry semantics: each
// failing message is delivered MaxDeliveryAttempts times and dead-lettered
// once. The delayed-NAK bookkeeping is shared by every lane; -race checks it.
func TestConcurrentFailuresKeepRetrySemantics(t *testing.T) {
	_, js, cleanup := startServer(t)
	defer cleanup()

	const conns = 6
	opts := multiOpts("concurrent-fail", 4)
	step := 300 * time.Millisecond
	opts.Backoff = []time.Duration{step, step, step, step}
	var mu sync.Mutex
	calls := map[string]int{}
	sub, err := Subscribe(js, opts, func(_ context.Context, m *nats.Msg) error {
		mu.Lock()
		calls[string(m.Data)]++
		mu.Unlock()
		return errors.New("target refused")
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	for c := 0; c < conns; c++ {
		conn := fmt.Sprintf("conn-%d", c)
		if err := publishStop(js, conn, "fail-"+conn, conn); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	waitFor(t, func() bool { return dlqMsgs(t, js) == conns }, 15*time.Second)
	time.Sleep(2 * step) // nothing comes back after the DLQ copy
	timedStop(t, sub.Stop)
	mu.Lock()
	defer mu.Unlock()
	for c := 0; c < conns; c++ {
		conn := fmt.Sprintf("conn-%d", c)
		if n := calls[conn]; n != MaxDeliveryAttempts {
			t.Errorf("%s delivered %d times, want %d", conn, n, MaxDeliveryAttempts)
		}
	}
	if n := dlqMsgs(t, js); n != conns {
		t.Errorf("DLQ has %d messages, want %d", n, conns)
	}
}

// Halt with handlers of several connections running and more messages
// waiting in their lanes: Stop returns once every one of them is handled and
// acked, none twice, and leaves no goroutine behind (lanes, heartbeats).
func TestConcurrentStopFinishesHeldAndLeavesNoGoroutines(t *testing.T) {
	_, js, cleanup := startServer(t)
	defer cleanup()

	run := func(t *testing.T, round int) {
		durable := "concurrent-stop"
		var mu sync.Mutex
		calls := map[string]int{}
		release := make(chan struct{})
		var once sync.Once
		doRelease := func() { once.Do(func() { close(release) }) }
		defer doRelease()
		inFlight := make(chan struct{}, 16)
		sub, err := Subscribe(js, multiOpts(durable, 4), func(_ context.Context, m *nats.Msg) error {
			mu.Lock()
			calls[string(m.Data)]++
			mu.Unlock()
			inFlight <- struct{}{}
			<-release
			return nil
		})
		if err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
		var bodies []string
		for i := 0; i < 3; i++ {
			for c := 0; c < 3; c++ {
				conn := fmt.Sprintf("conn-%d", c)
				body := fmt.Sprintf("%s-%d-%d", conn, round, i)
				bodies = append(bodies, body)
				if err := publishStop(js, conn, body, body); err != nil {
					t.Fatalf("publish: %v", err)
				}
			}
		}
		// Every message is with the subscriber before it halts; one still
		// on the server would rightly be left there.
		waitFor(t, func() bool {
			ci, err := js.ConsumerInfo(MainStreamName, durable)
			return err == nil && ci.NumPending == 0 && ci.NumAckPending == len(bodies)
		}, 5*time.Second)
		for i := 0; i < 3; i++ {
			select {
			case <-inFlight:
			case <-time.After(5 * time.Second):
				doRelease()
				sub.Stop()
				t.Fatal("three connections never in flight")
			}
		}
		sub.Halt()
		doRelease()
		timedStop(t, sub.Stop)
		mu.Lock()
		for _, b := range bodies {
			if calls[b] != 1 {
				t.Errorf("%s handled %d times, want 1", b, calls[b])
			}
		}
		mu.Unlock()
		waitSettled(t, js, durable)
	}

	// Warm up: get the server's per-consumer goroutines into the baseline.
	run(t, 0)
	waitFor(t, func() bool {
		ci, err := js.ConsumerInfo(MainStreamName, "concurrent-stop")
		return err == nil && ci.NumWaiting == 0
	}, 5*time.Second)
	base := settledGoroutines()
	run(t, 1)
	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > base {
		if time.Now().After(deadline) {
			var buf bytes.Buffer
			_ = pprof.Lookup("goroutine").WriteTo(&buf, 1)
			t.Fatalf("goroutines after Stop: %d, before Subscribe: %d\n%s",
				runtime.NumGoroutine(), base, buf.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Review round 2 of #778: a heartbeat error that may pass (a full reconnect
// buffer) costs that tick only; the heartbeat goes on, since a message can
// wait in its lane for minutes and one that lost its heartbeat would be
// redelivered into this subscriber's own fetch and handled twice. An error
// that will not pass (the message settled, the connection closed) ends it.
func TestHeartbeatOutlivesTransientErrors(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantMore bool // heartbeats after the first error
	}{
		{"reconnect buffer full", nats.ErrReconnectBufExceeded, true},
		{"timeout", nats.ErrTimeout, true},
		{"wrapped transient", fmt.Errorf("publish: %w", errors.New("write: broken pipe")), true},
		{"connection closed", nats.ErrConnectionClosed, false},
		{"connection draining", nats.ErrConnectionDraining, false},
		{"already acked", nats.ErrMsgAlreadyAckd, false},
		{"not bound", nats.ErrMsgNotBound, false},
		{"wrapped terminal", fmt.Errorf("ack: %w", nats.ErrConnectionClosed), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			calls := 0
			s := &Subscriber{opts: SubscriberOpts{HeartbeatInterval: 5 * time.Millisecond}}
			s.progress = func(*nats.Msg) error {
				mu.Lock()
				defer mu.Unlock()
				calls++
				if calls <= 2 {
					return tt.err // the first two ticks fail
				}
				return nil
			}
			stop := s.startHeartbeat(&nats.Msg{})
			time.Sleep(100 * time.Millisecond) // about 20 ticks
			stop()
			mu.Lock()
			defer mu.Unlock()
			if tt.wantMore && calls < 5 {
				t.Errorf("heartbeat sent %d times in 100ms after a %v, want it to keep going", calls, tt.err)
			}
			if !tt.wantMore && calls != 1 {
				t.Errorf("heartbeat sent %d times after a %v, want it to stop after the first", calls, tt.err)
			}
		})
	}
}

// Review round 2 of #778: with MaxAckPending messages held, the concurrent
// loop fetches nothing until one is settled, and the settle wakes it. Six
// messages on one connection, at most four held: all six are handled, in
// order.
func TestConcurrentLoopWakesWhenFull(t *testing.T) {
	_, js, cleanup := startServer(t)
	defer cleanup()

	opts := stopOpts("full-wake", "full-wake", 4)
	opts.Concurrency = 2
	var want []string
	for i := 0; i < 6; i++ {
		body := fmt.Sprintf("m%d", i)
		want = append(want, body)
		if err := publishStop(js, "full-wake", body, body); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	var mu sync.Mutex
	var got []string
	sub, err := Subscribe(js, opts, func(_ context.Context, m *nats.Msg) error {
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		got = append(got, string(m.Data))
		mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n == len(want) || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	timedStop(t, sub.Stop)
	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("handled %v, want %v", got, want)
	}
}

// WaitOutsideSlot gives the caller's slot up for the wait and takes it back,
// and is a plain call outside a concurrent subscriber's handler.
func TestWaitOutsideSlot(t *testing.T) {
	slots := make(chan struct{}, 2)
	slots <- struct{}{} // the caller's slot
	slots <- struct{}{} // another handler's
	ctx := context.WithValue(context.Background(), slotsKey{}, slots)
	var during int
	wantErr := errors.New("budget wait failed")
	err := WaitOutsideSlot(ctx, func() error { during = len(slots); return wantErr })
	if !errors.Is(err, wantErr) {
		t.Errorf("err = %v, want the wait's error", err)
	}
	if during != 1 {
		t.Errorf("%d slots taken during the wait, want 1 (the caller's given up)", during)
	}
	if len(slots) != 2 {
		t.Errorf("%d slots taken after the wait, want 2 (the caller's back)", len(slots))
	}

	ran := false
	if err := WaitOutsideSlot(context.Background(), func() error { ran = true; return nil }); err != nil || !ran {
		t.Errorf("without slots: ran=%v err=%v, want a plain call", ran, err)
	}
}
