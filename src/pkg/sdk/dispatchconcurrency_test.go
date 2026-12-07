package sdk

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ValueRetail/vrsky/pkg/envelope"
)

// #778: with concurrent dispatch, the offloaded payloads held in memory at
// once (rehydrated and being delivered) stay within the rehydrate cap, so the
// cap still bounds the worker as it did with one message at a time. Small
// offloaded payloads share the budget; a payload of unknown size takes all
// of it; inline payloads don't use it.
func TestDispatchEnvelope_BufferedPayloadsStayWithinTheCap(t *testing.T) {
	store := newMemStore()
	payload := bytes.Repeat([]byte("Z"), 4096)

	tests := []struct {
		name     string
		capBytes int64
		env      func() *envelope.Envelope
		wantPeak int32
	}{
		{"small offloaded payloads share the budget", defaultRehydrateMaxBytes, func() *envelope.Envelope {
			return offloadedEnv(t, store, payload)
		}, 4},
		{"the cap admits two of them", 10_000, func() *envelope.Envelope {
			return offloadedEnv(t, store, payload)
		}, 2},
		{"unknown size takes the whole budget", defaultRehydrateMaxBytes, func() *envelope.Envelope {
			env := offloadedEnv(t, store, payload)
			env.PayloadSize = 0
			return env
		}, 1},
		{"inline payloads don't use it", 10, func() *envelope.Envelope {
			return mkEnv([]byte("small"))
		}, 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := &Resources{Logger: testLogger(), payloadStore: store,
				rehydrateMaxBytes: tt.capBytes, buffered: newBufferBudget(tt.capBytes)}
			var running, peak atomic.Int32
			deliver := func(_ context.Context, env *envelope.Envelope) error {
				n := running.Add(1)
				for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
				}
				// Hold until as many as the case expects run at once (or a
				// second passes), so the peak does not depend on scheduling.
				deadline := time.Now().Add(time.Second)
				for running.Load() < tt.wantPeak && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				time.Sleep(20 * time.Millisecond)
				running.Add(-1)
				return nil
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := 0; i < 4; i++ {
				env := tt.env()
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					if _, err := dispatchEnvelope(context.Background(), res, env, deliver, nil); err != nil {
						t.Errorf("dispatchEnvelope: %v", err)
					}
				}()
			}
			close(start)
			wg.Wait()
			if got := peak.Load(); got != tt.wantPeak {
				t.Errorf("%d deliveries ran at once, want %d", got, tt.wantPeak)
			}
		})
	}
}

func TestBufferWeight(t *testing.T) {
	tests := []struct {
		size, capBytes, want int64
	}{
		{4096, 1 << 20, 4096},
		{0, 1 << 20, 1 << 20},
		{-1, 1 << 20, 1 << 20},
		{2 << 20, 1 << 20, 1 << 20},
		{4096, 0, 1},
	}
	for _, tt := range tests {
		if got := bufferWeight(tt.size, tt.capBytes); got != tt.want {
			t.Errorf("bufferWeight(%d, %d) = %d, want %d", tt.size, tt.capBytes, got, tt.want)
		}
	}
}

func TestDispatchConcurrencyFromEnv(t *testing.T) {
	tests := []struct {
		value string
		want  int
	}{
		{"", defaultDispatchConcurrency},
		{"1", 1},
		{"8", 8},
		{"0", defaultDispatchConcurrency},
		{"-2", defaultDispatchConcurrency},
		{"four", defaultDispatchConcurrency},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			t.Setenv("WORKER_DISPATCH_CONCURRENCY", tt.value)
			if got := dispatchConcurrencyFromEnv(testLogger()); got != tt.want {
				t.Errorf("WORKER_DISPATCH_CONCURRENCY=%q gives %d, want %d", tt.value, got, tt.want)
			}
		})
	}
}
