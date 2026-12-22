package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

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

// sharedPipeline is what a bridge needs to know of one shared pipeline.
type sharedPipeline struct {
	route   sharedRoute // the copies it carries
	running bool        // the pipeline's stored status is running
}

// cachedPipeline is one reading of a shared pipeline.
type cachedPipeline struct {
	sharedPipeline
	readAt time.Time
}

// readShared returns the shared pipeline as last read. A reading counts as
// long as one of the agreement does, so an edit to the shared pipeline counts
// as soon. An error means the pipeline could not be read; a pipeline that is
// gone, or whose nodes cannot be read, carries nothing and is not running.
//
// The lock is not held across the read, so a slow read holds up no handler of
// another pipeline. Two handlers may then read the same pipeline at once; the
// later reading wins, and both are current.
func (b *bridge) readShared(pipeline string) (sharedPipeline, error) {
	b.routesMu.Lock()
	c, ok := b.routes[pipeline]
	b.routesMu.Unlock()
	if ok && time.Since(c.readAt) < b.watch.maxAge {
		return c.sharedPipeline, nil
	}

	readAt := time.Now()
	ctx, cancel := context.WithTimeout(b.ctx, agreementReadTimeout)
	defer cancel()
	var nodesJSON, edgesJSON []byte
	var status sql.NullString
	// Scoped to the source workspace: the agreement names its pipelines only.
	err := b.s.db.QueryRowContext(ctx,
		`SELECT nodes, edges, status FROM connections WHERE id::text = $1 AND tenant_id = $2`,
		pipeline, b.sourceTenantID).Scan(&nodesJSON, &edgesJSON, &status)
	var sp sharedPipeline
	switch {
	case errors.Is(err, sql.ErrNoRows):
		b.logger.Warn("The shared pipeline no longer exists; nothing of it is carried", "source_connection_id", pipeline)
	case err != nil:
		return sharedPipeline{}, fmt.Errorf("read the shared pipeline: %w", err)
	default:
		sp.running = status.String == "running"
		if sp.route, err = routeOf(nodesJSON, edgesJSON); err != nil {
			b.logger.Warn("Nothing of the shared pipeline is carried", "source_connection_id", pipeline, "error", err)
		}
	}

	b.routesMu.Lock()
	defer b.routesMu.Unlock()
	if b.routes == nil {
		b.routes = make(map[string]cachedPipeline)
	}
	b.routes[pipeline] = cachedPipeline{sharedPipeline: sp, readAt: readAt}
	return sp, nil
}

// awaitShared is readShared that waits while the pipeline cannot be read, as
// for the agreement, so the copy in hand stays in flight. It returns an error
// only when the bridge is stopping.
func (b *bridge) awaitShared(pipeline string) (sharedPipeline, error) {
	for {
		sp, err := b.readShared(pipeline)
		if err == nil {
			return sp, nil
		}
		b.logger.Warn("Could not read the shared pipeline; holding the message", "source_connection_id", pipeline, "error", err)
		if !sleep(b.ctx, agreementRetryWait) {
			return sharedPipeline{}, context.Cause(b.ctx)
		}
	}
}

// takes reports whether the bridge carries env, a copy from pipeline. It
// waits as awaitShared does. The caller checks the agreement again after it:
// the wait can outlast a reading of the agreement.
func (b *bridge) takes(pipeline string, env *envelope.Envelope) (bool, error) {
	sp, err := b.awaitShared(pipeline)
	if err != nil {
		return false, err
	}
	return sp.route.takes(lastProcessedBy(env)), nil
}

// lastProcessedBy is env's _last_processed_by, "" for none, read as
// noderoute.Route.Accepts reads it.
func lastProcessedBy(env *envelope.Envelope) string {
	last, _ := env.Metadata["_last_processed_by"].(string)
	return last
}

// carriedMetadata is the metadata a bridged copy keeps of its source copy:
// only the keys on this list, each only in the form given, and nothing that
// routes it or tells how the source workspace is set up. The table in
// plans/issue-984-bridge-clean-envelope.md lists every key the source side
// sets and why it crosses or not.
//
//   - filename: the base name, for destinations that name files after it;
//     see baseName.
//   - _converted: only true; says filename's extension is from before a
//     conversion.
//   - record_count: only a number.
func carriedMetadata(src map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	if name, ok := src["filename"].(string); ok {
		if name = baseName(name); name != "" {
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

// maxFilename is the longest file name a bridged copy keeps, in bytes: what
// common file systems allow.
const maxFilename = 255

// baseName is name without its folders or a drive (C:), control characters
// or invalid UTF-8, cut to maxFilename bytes on a character boundary. "" when
// nothing usable is left.
func baseName(name string) string {
	name = name[strings.LastIndexAny(name, `/\`)+1:]
	if len(name) >= 2 && name[1] == ':' && ('a' <= name[0]|0x20 && name[0]|0x20 <= 'z') {
		name = name[2:]
	}
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(name, ""))
	if len(name) > maxFilename {
		cut := maxFilename
		for cut > 0 && !utf8.RuneStart(name[cut]) {
			cut--
		}
		name = name[:cut]
	}
	if name == "." || name == ".." {
		return ""
	}
	return name
}
