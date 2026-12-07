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

// #778: with concurrent dispatch, at most one offloaded payload is held in
// memory (rehydrated and being delivered) at a time, so the 128 MiB rehydrate
// cap still bounds the worker. Inline payloads, and streamed ones, do not
// wait for that turn.
func TestDispatchEnvelope_OneBufferedPayloadAtATime(t *testing.T) {
	store := newMemStore()
	res := &Resources{Logger: testLogger(), payloadStore: store,
		rehydrateMaxBytes: defaultRehydrateMaxBytes, buffered: make(chan struct{}, 1)}

	var running, peak atomic.Int32
	deliver := func(_ context.Context, env *envelope.Envelope) error {
		n := running.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		time.Sleep(50 * time.Millisecond)
		running.Add(-1)
		return nil
	}

	tests := []struct {
		name     string
		env      func() *envelope.Envelope
		wantPeak int32
	}{
		{"offloaded payloads take turns", func() *envelope.Envelope {
			return offloadedEnv(t, store, bytes.Repeat([]byte("Z"), 4096))
		}, 1},
		{"inline payloads run side by side", func() *envelope.Envelope {
			return mkEnv([]byte("small"))
		}, 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			running.Store(0)
			peak.Store(0)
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
