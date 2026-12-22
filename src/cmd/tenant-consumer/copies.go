package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/noderoute"
)

// Which of a shared pipeline's copies a bridge carries, and what of their
// metadata (#984).
//
// Every node of a pipeline publishes on the pipeline's subject, so the bridge
// sees the source's raw copies and every converter's and filter's copies
// alike. It carries the ones the shared pipeline's own destinations take, and
// each starts in the receiving pipeline as a fresh copy from its tenant source.

// sharedRoute is what a bridge takes from one shared pipeline: a copy any of
// the routes takes. With no routes it takes nothing.
type sharedRoute struct {
	routes []noderoute.Route
}

// takes reports whether a copy whose _last_processed_by is lastProcessedBy
// ("" for none) is carried.
func (r sharedRoute) takes(lastProcessedBy string) bool {
	for _, route := range r.routes {
		if route.Takes(lastProcessedBy) {
			return true
		}
	}
	return false
}

// routeOf works out the sharedRoute of a pipeline from its nodes and edges
// columns. A copy is carried when one of the pipeline's destinations takes
// it, by the same routes the destinations use (pkg/noderoute). A pipeline
// with no destination gives what its end nodes put out: a source, converter
// or filter that feeds no other node. An error means the nodes cannot be read.
func routeOf(nodesJSON, edgesJSON []byte) (sharedRoute, error) {
	var nodes []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(nodesJSON, &nodes); err != nil {
		return sharedRoute{}, fmt.Errorf("the pipeline's nodes cannot be read: %w", err)
	}
	g := noderoute.Parse(nodesJSON, edgesJSON)
	var r sharedRoute
	for _, n := range nodes {
		if n.Type == "producer" {
			r.routes = append(r.routes, g.To(n.ID))
		}
	}
	if len(r.routes) > 0 {
		return r, nil
	}

	// Edges that cannot be read count as none, as in noderoute.Parse.
	var edges []noderoute.Edge
	_ = json.Unmarshal(edgesJSON, &edges)
	feeds := make(map[string]bool, len(edges))
	for _, e := range edges {
		if e.Source != "" {
			feeds[e.Source] = true
		}
	}
	var ends []string
	for _, n := range nodes {
		if feeds[n.ID] {
			continue
		}
		switch n.Type {
		case "consumer":
			ends = append(ends, "") // its raw copies
		case "converter", "filter":
			ends = append(ends, n.ID)
		}
	}
	if len(ends) > 0 {
		// After with no ids would take everything; here there is at least one.
		r.routes = append(r.routes, noderoute.After(ends...))
	}
	return r, nil
}

// cachedRoute is one reading of a shared pipeline's route.
type cachedRoute struct {
	route  sharedRoute
	readAt time.Time
}

// pipelineRoute returns what the bridge takes from pipeline. A reading counts
// as long as one of the agreement does, so an edit to the shared pipeline
// counts as soon. An error means the pipeline could not be read; a pipeline
// that is gone, or whose nodes cannot be read, gives nothing.
func (b *bridge) pipelineRoute(pipeline string) (sharedRoute, error) {
	b.routesMu.Lock()
	defer b.routesMu.Unlock()
	if c, ok := b.routes[pipeline]; ok && time.Since(c.readAt) < b.watch.maxAge {
		return c.route, nil
	}
	readAt := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), agreementReadTimeout)
	defer cancel()
	var nodesJSON, edgesJSON []byte
	// Scoped to the source workspace: the agreement names its pipelines only.
	err := b.s.db.QueryRowContext(ctx,
		`SELECT nodes, edges FROM connections WHERE id::text = $1 AND tenant_id = $2`,
		pipeline, b.sourceTenantID).Scan(&nodesJSON, &edgesJSON)
	var route sharedRoute
	switch {
	case errors.Is(err, sql.ErrNoRows):
		b.logger.Warn("The shared pipeline no longer exists; nothing of it is carried", "source_connection_id", pipeline)
	case err != nil:
		return sharedRoute{}, fmt.Errorf("read the shared pipeline: %w", err)
	default:
		if route, err = routeOf(nodesJSON, edgesJSON); err != nil {
			b.logger.Warn("Nothing of the shared pipeline is carried", "source_connection_id", pipeline, "error", err)
		}
	}
	if b.routes == nil {
		b.routes = make(map[string]cachedRoute)
	}
	b.routes[pipeline] = cachedRoute{route: route, readAt: readAt}
	return route, nil
}

// takes reports whether the bridge carries env, a copy from pipeline. While
// the pipeline cannot be read it waits, as for the agreement, and the copy
// stays in flight. It returns an error only when the bridge is stopping.
func (b *bridge) takes(pipeline string, env *envelope.Envelope) (bool, error) {
	last, _ := env.Metadata["_last_processed_by"].(string)
	for {
		route, err := b.pipelineRoute(pipeline)
		if err == nil {
			return route.takes(last), nil
		}
		b.logger.Warn("Could not read the shared pipeline; holding the message", "source_connection_id", pipeline, "error", err)
		if !sleep(b.ctx, agreementRetryWait) {
			return false, context.Cause(b.ctx)
		}
	}
}

// carriedMetadata is the metadata a bridged copy keeps of its source copy:
// only the keys on this list, each only in the form given, and nothing that
// routes it or tells how the source workspace is set up. The table in
// plans/issue-984-bridge-clean-envelope.md lists every key the source side
// sets and why it crosses or not.
//
//   - filename: the base name, for destinations that name files after it.
//   - _converted: only true; says filename's extension is from before a
//     conversion.
//   - record_count: only a number.
func carriedMetadata(src map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	if name, ok := src["filename"].(string); ok {
		name = name[strings.LastIndexAny(name, `/\`)+1:]
		if name != "" && name != "." && name != ".." {
			out["filename"] = name
		}
	}
	if converted, ok := src["_converted"].(bool); ok && converted {
		out["_converted"] = true
	}
	switch n := src["record_count"].(type) {
	case float64, int, int64:
		out["record_count"] = n
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
