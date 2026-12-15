package main

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/ValueRetail/vrsky/pkg/agentproto"
)

// TestOutput_PanicKeepsTheWritesAndWithdrawsTheRest (#836): the output
// handler panics on the second target. The subscriber retries the message
// like an error, so a target that wrote the file before the panic must be
// remembered, or the redelivery offers it the file again. A target that had
// not answered is not remembered, and its delivery is withdrawn: nothing
// waits for it any more, so the agent would write the file once for it and
// once for the redelivery.
func TestOutput_PanicKeepsTheWritesAndWithdrawsTheRest(t *testing.T) {
	cases := []struct {
		name string
		// start starts the pipeline; its last node is the one that panics.
		start func(t *testing.T, e *testEnv, connID string)
		panic string // the node whose turn panics, on the first delivery
		// answer is agent A's ack before the panic, "" for none.
		answer string
		// again is how many deliveries agent A is offered on the redelivery.
		again int
	}{
		{"the first target wrote it before the panic", func(t *testing.T, e *testEnv, c string) { e.startTwoAgentPipeline(t, c, agentA, agentA2) }, "out-" + agentA2, agentproto.AckOK, 0},
		{"the first target's write failed before the panic", func(t *testing.T, e *testEnv, c string) { e.startTwoAgentPipeline(t, c, agentA, agentA2) }, "out-" + agentA2, agentproto.AckFailed, 1},
		{"the first target had not answered", func(t *testing.T, e *testEnv, c string) { e.startTwoAgentPipeline(t, c, agentA, agentA2) }, "out-" + agentA2, "", 1},
		{"the only target panics", func(t *testing.T, e *testEnv, c string) { e.startOutputPipeline(t, c) }, "", "", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newTestEnv(t)
			e.g.outputBackoff = []time.Duration{200 * time.Millisecond, time.Second, time.Second, time.Second}
			const connID = "panicky"
			var panicked atomic.Bool
			release := make(chan struct{})
			e.g.beforeTarget = func(nodeID string) {
				if (c.panic != "" && nodeID != c.panic) || !panicked.CompareAndSwap(false, true) {
					return
				}
				select {
				case <-release:
				case <-time.After(10 * time.Second): // the test failed before it got here
				}
				panic("handler blew up")
			}
			c.start(t, e, connID)
			acks := e.watchAcks(t, outputDurable(connID))
			e.publishTo(t, tenant1, connID, `{"order":1}`)

			if c.answer != "" {
				first := e.pollOne(t, credA)
				e.ackAs(t, credA, first.ID, c.answer)
			} else if c.panic != "" {
				waitFor(t, "A's delivery pending", func() bool { return e.g.pendingCount(agentA) == 1 })
			}
			close(release)
			acks.waitUntil(t, "the NAK after the panic", func(evs []ackEvent) bool { return hasAck(evs, "-NAK", 1) })
			wantRemembered := 0
			if c.answer == agentproto.AckOK {
				wantRemembered = 1
			}
			if n := e.g.written.size(); n != wantRemembered {
				t.Fatalf("%d writes remembered after the panic, want %d", n, wantRemembered)
			}

			// The redelivery enqueues A before the target that panicked, so
			// once that one has its delivery, A's count is final.
			if c.panic != "" {
				d2 := e.pollOne(t, credA2)
				if n := e.g.pendingCount(agentA); n != c.again {
					t.Fatalf("agent A has %d deliveries pending on the redelivery, want %d", n, c.again)
				}
				e.ackAs(t, credA2, d2.ID, agentproto.AckOK)
			}
			if c.again > 0 {
				d := e.pollOne(t, credA)
				e.ackAs(t, credA, d.ID, agentproto.AckOK)
			}
			acks.waitUntil(t, "the ack on the second delivery", func(evs []ackEvent) bool { return hasAck(evs, "+ACK", 2) })
			if ds := e.poll(t, credA, 1).Deliveries; len(ds) != 0 {
				t.Errorf("after the ack, agent A was offered %+v", ds)
			}
			if n := e.g.written.size(); n != 0 {
				t.Errorf("%d writes still remembered after the message was acked, want 0", n)
			}
		})
	}
}
