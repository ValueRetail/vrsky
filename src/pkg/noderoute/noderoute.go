// Package noderoute tells a vendor destination which copies of a message are
// its own (#435, #965).
//
// Every node of a pipeline publishes on the same subject, and every producer
// reads all of them. So with a converter or filter in front of a destination,
// the destination receives the source's raw copy as well as the converter's
// result, and must take only the latter. A node's route says which node feeds
// it; Route.Accepts reads the envelope's _last_processed_by against it.
//
// The rule is the one the HTTP, Kafka, database and other fan-out
// destinations apply inline. The Sitoo, Business Central, Visma, Front
// Systems, Brightpearl and SAP S/4HANA destinations share it here, together
// with SeveralNodes for the pipeline onenode refuses (#945).
//
// The package does not import pkg/sdk, like pkg/onenode.
package noderoute

import (
	"encoding/json"

	"github.com/ValueRetail/vrsky/pkg/envelope"
)

// Route is where a destination node sits in its pipeline: which node's output
// it takes. The zero Route (no incoming edge) takes everything.
type Route struct {
	predecessorID  string
	predIsConsumer bool
}

// Accepts reports whether env comes from this node's predecessor. With a
// source (consumer) in front, only a copy no node has processed yet; with
// another node in front, only that node's copies; with no incoming edge,
// everything, as before #435.
func (r Route) Accepts(env *envelope.Envelope) bool {
	last, _ := env.Metadata["_last_processed_by"].(string)
	if r.predIsConsumer {
		return last == ""
	}
	if r.predecessorID != "" {
		return last == r.predecessorID
	}
	return true
}

// To finds the node feeding nodeID. nodesJSON and edgesJSON are the
// connection's nodes and edges columns. Edges that cannot be read count as
// none, so the node takes everything, as before #435.
func To(nodeID string, nodesJSON, edgesJSON []byte) Route {
	var edges []struct {
		Source string `json:"source"`
		Target string `json:"target"`
	}
	if len(edgesJSON) > 0 {
		_ = json.Unmarshal(edgesJSON, &edges)
	}
	var nodes []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if len(nodesJSON) > 0 {
		_ = json.Unmarshal(nodesJSON, &nodes)
	}
	for _, e := range edges {
		if e.Target != nodeID {
			continue
		}
		r := Route{predecessorID: e.Source}
		for _, m := range nodes {
			if m.ID == e.Source && m.Type == "consumer" {
				r.predIsConsumer = true
			}
		}
		return r
	}
	return Route{}
}

// SeveralNodes is a destination's error for a pipeline with more than one
// node of its kind (#945), with each node's route: the destination
// dead-letters only a copy one of them would take, and acks the rest as it
// would with one node. Otherwise a replay of the source's raw copy from the
// DLQ would go through the converter again and be written twice.
type SeveralNodes struct {
	Err    error // onenode.Several's error
	Routes []Route
}

func (e *SeveralNodes) Error() string { return e.Err.Error() }
func (e *SeveralNodes) Unwrap() error { return e.Err }

// Accepts reports whether any of the nodes takes env.
func (e *SeveralNodes) Accepts(env *envelope.Envelope) bool {
	for _, r := range e.Routes {
		if r.Accepts(env) {
			return true
		}
	}
	return false
}
