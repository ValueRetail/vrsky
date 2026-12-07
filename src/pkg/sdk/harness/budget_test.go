package harness_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/ValueRetail/vrsky/pkg/claimcheck"
	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/messaging"
	"github.com/ValueRetail/vrsky/pkg/objectstore"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// memStore is an in-memory objectstore.ObjectStore holding offloaded payloads.
type memStore struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (m *memStore) List(context.Context, string) ([]objectstore.Object, error) { return nil, nil }
func (m *memStore) Get(_ context.Context, key string) ([]byte, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	if !ok {
		return nil, "", objectstore.ErrNotFound
	}
	return b, "", nil
}
func (m *memStore) Put(_ context.Context, key string, body []byte, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = append([]byte(nil), body...)
	return nil
}
func (m *memStore) GetStream(ctx context.Context, key string) (io.ReadCloser, string, error) {
	b, ct, err := m.Get(ctx, key)
	if err != nil {
		return nil, "", err
	}
	return io.NopCloser(bytes.NewReader(b)), ct, nil
}
func (m *memStore) PutStream(ctx context.Context, key string, body io.Reader, ct string) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	return m.Put(ctx, key, b, ct)
}
func (m *memStore) Stat(_ context.Context, key string) (objectstore.Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	if !ok {
		return objectstore.Object{}, objectstore.ErrNotFound
	}
	return objectstore.Object{Key: key, Size: int64(len(b))}, nil
}
func (m *memStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}
func (m *memStore) Copy(context.Context, string, string) error { return nil }
func (m *memStore) Close() error                               { return nil }

// offloadedEnv stores size bytes for conn and returns the envelope that
// refers to them, as the SDK's own offload would publish it.
func offloadedEnv(t *testing.T, store *memStore, conn, id string, size int) *envelope.Envelope {
	t.Helper()
	body := bytes.Repeat([]byte("x"), size)
	env := newEnv(conn, id)
	env.Payload = nil
	env.PayloadRef = claimcheck.Key(env)
	env.PayloadSize = int64(size)
	env.Checksum = claimcheck.Checksum(body)
	if err := store.Put(context.Background(), env.PayloadRef, body, ""); err != nil {
		t.Fatalf("store: %v", err)
	}
	return env
}

// Review round 2 of #778: buffered offloaded payloads share a byte budget
// (the rehydrate cap), first come, first served. A payload near the cap waits
// for room, and smaller ones queue behind it. If that waiting held dispatch
// slots, a few such messages would take all four and every other
// connection's inline messages would wait for the slow delivery that holds
// the budget: the #778 stall again. Waiting on the budget holds no slot.
//
// The review's example has 1 MiB payloads queued behind B. Whether a small
// one queues behind B or slips in ahead of it depends on which lane reaches
// the budget first, so here C and D are 30 kB and do not fit beside A at all:
// B, C and D all wait for the budget whatever the order, as the small ones
// wait behind B in the review's case.
func TestDispatch_BudgetWaitersDoNotHoldSlots(t *testing.T) {
	// A cap of 100 kB: A's 80 kB leaves no room for B's 60 kB or for C's and
	// D's 30 kB.
	t.Setenv(claimcheck.EnvRehydrateMax, "100000")
	store := &memStore{objects: map[string][]byte{}}
	release := make(chan struct{})
	var once sync.Once
	unstick := func() { once.Do(func() { close(release) }) }
	defer unstick()
	p := &recordingProducer{block: func(env *envelope.Envelope) {
		if env.IntegrationID == "conn-a" {
			select {
			case <-release:
			case <-time.After(stuckFor):
			}
		}
	}}
	h := harness.NewProducerHarness(t, p, harness.Options{Name: "test-dispatch-budget", PayloadStore: store})

	h.Publish(t, offloadedEnv(t, store, "conn-a", "a", 80_000))
	waitUntil(t, 5*time.Second, func() bool { _, ok := p.firstCall("a"); return ok }, "A holds the budget")
	h.Publish(t, offloadedEnv(t, store, "conn-b", "b", 60_000))
	h.Publish(t, offloadedEnv(t, store, "conn-c", "c", 30_000))
	h.Publish(t, offloadedEnv(t, store, "conn-d", "d", 30_000))
	js, err := h.NATS().JetStream()
	if err != nil {
		t.Fatalf("jetstream: %v", err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		ci, err := js.ConsumerInfo(messaging.MainStreamName, "test-dispatch-budget")
		return err == nil && ci.NumPending == 0 && ci.NumAckPending == 4
	}, "B, C and D with the worker")
	time.Sleep(200 * time.Millisecond) // they reach the budget and wait there
	for _, id := range []string{"b", "c", "d"} {
		if _, ok := p.firstCall(id); ok {
			t.Fatalf("%s delivered while A held the budget", id)
		}
	}

	for i, conn := range []string{"conn-e", "conn-f", "conn-g"} {
		id := fmt.Sprintf("inline-%d", i)
		sent := time.Now()
		h.Publish(t, newEnv(conn, id))
		waitUntil(t, stuckFor+5*time.Second, func() bool { _, ok := p.firstCall(id); return ok }, id+" delivered")
		at, _ := p.firstCall(id)
		if lag := at.Sub(sent); lag > otherConnectionBound {
			t.Errorf("%s delivered %v after publish while others waited on the budget, want within %v",
				id, lag.Round(time.Millisecond), otherConnectionBound)
		}
	}

	unstick()
	waitUntil(t, 5*time.Second, func() bool {
		for _, id := range []string{"b", "c", "d"} {
			if p.callCount(id) != 1 {
				return false
			}
		}
		return true
	}, "B, C and D delivered once A let go")
}
