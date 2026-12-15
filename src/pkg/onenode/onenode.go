// Package onenode keeps the vendor destinations to one node of their kind per
// pipeline (#945).
//
// The Sitoo, Front Systems, Visma, Brightpearl, Business Central and SAP
// S/4HANA destinations write to one node. Before #945 each took the first
// producer node of its kind and a second one was never sent anything, in
// silence. They do not fan out like the HTTP destination: these APIs create
// orders and stock moves and are mostly not idempotent, and a fan-out that
// fails on one node is redelivered to all of them unless every worker
// remembers which node took it, which an in-memory set does not across a
// restart or a rolling deploy. So a pipeline with two nodes of one of these
// kinds is refused instead: at start by the management API, in the builder,
// and on delivery by the destination (the message goes to the DLQ untouched).
//
// For the same reason such a node must be fed through one branch (#967): a
// node with two incoming edges, or a converter or filter above it with two,
// would write a record once per branch. Merged and MergedReason say so.
//
// The package does not import pkg/sdk, so the management API can use it
// without the SDK's metrics; a destination wraps Several's error in
// sdk.DeadLetter.
package onenode

import (
	"errors"
	"fmt"
	"strings"
)

// names maps each kind (a producer node's config "type") to how the tenant
// knows it.
var names = map[string]string{
	"brightpearl":      "Brightpearl",
	"business_central": "Business Central",
	"front_systems":    "Front Systems",
	"sap_s4hana":       "SAP S/4HANA",
	"sitoo":            "Sitoo",
	"visma":            "Visma",
}

// ErrSeveral is what Several's error wraps.
var ErrSeveral = errors.New("more than one destination node of this kind")

// ErrMerged is what Merged's error wraps.
var ErrMerged = errors.New("destination node fed through more than one branch")

// Refused reports whether err is a refusal of the pipeline's shape (Several
// or Merged), which the destination dead-letters instead of acking.
func Refused(err error) bool {
	return errors.Is(err, ErrSeveral) || errors.Is(err, ErrMerged)
}

// Only reports whether a producer node of kind is limited to one per pipeline.
func Only(kind string) bool {
	_, ok := names[kind]
	return ok
}

// Kinds returns the kinds limited to one node per pipeline, in no set order.
func Kinds() []string {
	out := make([]string, 0, len(names))
	for k := range names {
		out = append(out, k)
	}
	return out
}

// Reason is the tenant-facing text for a pipeline with the given nodes of
// kind. It names the nodes, nothing from their settings.
func Reason(kind string, nodeIDs []string) string {
	name := names[kind]
	if name == "" {
		name = kind
	}
	return fmt.Sprintf("the pipeline has %d %s destination nodes (%s); it can have one. Keep one and give the others a pipeline each",
		len(nodeIDs), name, strings.Join(nodeIDs, ", "))
}

// Several returns nil for no node or one node of kind, and otherwise an error
// that wraps ErrSeveral and carries Reason. A destination returns it wrapped
// in sdk.DeadLetter and sends nothing.
func Several(kind string, nodeIDs []string) error {
	if len(nodeIDs) < 2 {
		return nil
	}
	return fmt.Errorf("%w: %s; nothing was sent to any of them, retry the message from the DLQ once the pipeline has one node",
		ErrSeveral, Reason(kind, nodeIDs))
}

// MergedReason is the tenant-facing text for a node of kind fed through more
// than one branch. merges are the nodes that take from more than one place
// (the node itself and any converter or filter above it), feeders each one's
// incoming nodes. It names nodes, nothing from their settings.
func MergedReason(kind, nodeID string, merges []string, feeders map[string][]string) string {
	name := names[kind]
	if name == "" {
		name = kind
	}
	parts := make([]string, 0, len(merges))
	for _, m := range merges {
		parts = append(parts, fmt.Sprintf("%s takes from %s", m, strings.Join(feeders[m], ", ")))
	}
	return fmt.Sprintf("the %s destination node %s is fed through more than one branch (%s); it can be fed through one, or it writes a record once per branch. Keep one branch, or give each branch a pipeline of its own",
		name, nodeID, strings.Join(parts, "; "))
}

// Merged returns nil when merges is empty, and otherwise an error that wraps
// ErrMerged and carries MergedReason. A destination returns it wrapped in
// sdk.DeadLetter and sends nothing.
func Merged(kind, nodeID string, merges []string, feeders map[string][]string) error {
	if len(merges) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s; nothing was sent, retry the message from the DLQ once the node is fed through one branch",
		ErrMerged, MergedReason(kind, nodeID, merges, feeders))
}
