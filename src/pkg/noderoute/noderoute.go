// Package noderoute tells a pipeline node which copies of a message are its
// own (#435, #965, #967).
//
// Every node of a pipeline publishes on the same subject, and every worker
// reads all of it. So with a converter or filter in front of a destination,
// the destination receives the source's raw copy as well as the converter's
// result, and must take only the latter. A converter stamps its node id in
// _last_processed_by; a source leaves it empty. A node's Route lists what it
// takes, one value per incoming edge, and Route.Accepts reads the envelope's
// _last_processed_by against it.
//
// A node with several incoming edges (fan-in) takes a copy from any of them
// (#967). Before, only the first edge in the edges array counted and the
// other branches were acked unsent. The six vendor destinations do not merge
// branches: Graph.Merges finds a merge at or above such a node, and Merged
// refuses it (pkg/onenode).
//
// Every destination, the converter and the filter use this package. It does
// not import pkg/sdk, like pkg/onenode.
package noderoute

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/onenode"
)

// Edge is one connection between two nodes of a pipeline.
type Edge struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

// Graph is a pipeline's edges and which of its nodes are sources, read once
// for several nodes.
type Graph struct {
	edges   []Edge
	sources map[string]bool
}

// NewGraph builds a Graph from edges and the ids of the source (consumer)
// nodes. An edge with no source is ignored.
func NewGraph(edges []Edge, sourceIDs []string) Graph {
	g := Graph{sources: make(map[string]bool, len(sourceIDs))}
	for _, id := range sourceIDs {
		g.sources[id] = true
	}
	for _, e := range edges {
		if e.Source != "" {
			g.edges = append(g.edges, e)
		}
	}
	return g
}

// Parse builds a Graph from a connection's nodes and edges columns. Edges
// that cannot be read count as none, so every node takes everything, as
// before #435.
func Parse(nodesJSON, edgesJSON []byte) Graph {
	var edges []Edge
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
	var sources []string
	for _, n := range nodes {
		if n.Type == "consumer" {
			sources = append(sources, n.ID)
		}
	}
	return NewGraph(edges, sources)
}

// To returns the route of nodeID: one accepted value per distinct place that
// feeds it.
func (g Graph) To(nodeID string) Route {
	var r Route
	for _, e := range g.edges {
		if e.Target != nodeID {
			continue
		}
		v := e.Source
		if g.sources[e.Source] {
			v = ""
		}
		r = r.with(v)
	}
	return r
}

// Merges returns the nodes, nodeID first and then upstream in edge order,
// that take copies from more than one place: a node whose route accepts
// more than one value. Two sources straight into a node are one place (both
// leave _last_processed_by empty). Nil when the node is fed through a single
// branch.
func (g Graph) Merges(nodeID string) []string {
	var out []string
	seen := map[string]bool{}
	queue := []string{nodeID}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] || g.sources[id] {
			continue
		}
		seen[id] = true
		if len(g.To(id).from) > 1 {
			out = append(out, id)
		}
		for _, e := range g.edges {
			if e.Target == id {
				queue = append(queue, e.Source)
			}
		}
	}
	return out
}

// Feeders returns the ids of the nodes with an edge into nodeID, in edge
// order, each once.
func (g Graph) Feeders(nodeID string) []string {
	var out []string
	for _, e := range g.edges {
		if e.Target == nodeID && !contains(out, e.Source) {
			out = append(out, e.Source)
		}
	}
	return out
}

// Route is what a node takes: the _last_processed_by values of its incoming
// edges, "" for a source. The zero Route (no incoming edge) takes everything.
type Route struct {
	from []string
}

// Source is the route of a node fed straight by a source: it takes the
// copies no node has processed yet.
func Source() Route { return Route{from: []string{""}} }

// After is the route of a node fed by the given nodes, none of them a source.
func After(nodeIDs ...string) Route {
	var r Route
	for _, id := range nodeIDs {
		r = r.with(id)
	}
	return r
}

func (r Route) with(v string) Route {
	if contains(r.from, v) {
		return r
	}
	return Route{from: append(append([]string(nil), r.from...), v)}
}

// Accepts reports whether env comes through one of this node's incoming
// edges: from a source, a copy no node has processed yet; from another node,
// that node's copies. With no incoming edge, everything, as before #435.
func (r Route) Accepts(env *envelope.Envelope) bool {
	last, _ := env.Metadata["_last_processed_by"].(string)
	return r.Takes(last)
}

// Takes is Accepts for a _last_processed_by value already read from the
// envelope ("" for none).
func (r Route) Takes(lastProcessedBy string) bool {
	return len(r.from) == 0 || contains(r.from, lastProcessedBy)
}

// String is the route in a stable form, for fingerprints and logs: the
// accepted values sorted and comma-separated, a source as "<source>", and
// "*" for a node that takes everything.
func (r Route) String() string {
	if len(r.from) == 0 {
		return "*"
	}
	parts := make([]string, len(r.from))
	for i, v := range r.from {
		if v == "" {
			v = "<source>"
		}
		parts[i] = v
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// To finds what feeds nodeID. nodesJSON and edgesJSON are the connection's
// nodes and edges columns. For several nodes of one connection, Parse once
// and call Graph.To.
func To(nodeID string, nodesJSON, edgesJSON []byte) Route {
	return Parse(nodesJSON, edgesJSON).To(nodeID)
}

// SeveralNodes is a vendor destination's refusal of its pipeline, with the
// route of each node concerned: more than one node of its kind (#945), or a
// node fed through more than one branch (#967, Merged). The destination
// dead-letters only a copy one of the nodes would take, and acks the rest as
// it would otherwise. A replay of the source's raw copy from the DLQ would go
// through the converter again and be written twice.
type SeveralNodes struct {
	Err    error // onenode.Several's or onenode.Merged's error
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

// Merged returns nil when the vendor destination nodeID, of kind, is fed
// through a single branch, and otherwise a *SeveralNodes carrying the node's
// route and onenode.Merged's error (#967). A destination returns it wrapped
// in sdk.DeadLetter and sends nothing.
func Merged(kind, nodeID string, g Graph) error {
	merges := g.Merges(nodeID)
	if len(merges) == 0 {
		return nil
	}
	feeders := make(map[string][]string, len(merges))
	for _, m := range merges {
		feeders[m] = g.Feeders(m)
	}
	return &SeveralNodes{Err: onenode.Merged(kind, nodeID, merges, feeders), Routes: []Route{g.To(nodeID)}}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
