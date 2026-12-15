package managementapi

import (
	"fmt"
	"strings"
)

// validateOneSource refuses a pipeline with more than one source node (#973).
// A source's copy does not say which source it came from, so every node fed
// by a source would take all of them; a source service reads only the first
// node of its kind; and the orchestrator's graph check never let such a
// pipeline start, with an error nobody could act on.
//
// Every source counts, connected or not. An unconnected one is no better: its
// service would still publish, and the nodes fed by the other source would
// take the copies.
//
// Only a start is refused, like validateOneVendorNode: saving stays allowed,
// and a connection already running is left alone until its next start. The
// builder says the same on Deploy (ui/src/utils/validation.ts).
//
// The ids are quoted because that is one of the forms in which the UI swaps a
// node's id for its name when it shows a refusal.
func validateOneSource(nodes []*Node) []string {
	var ids []string
	for _, n := range nodes {
		if n != nil && n.Type == "consumer" {
			ids = append(ids, "'"+n.ID+"'")
		}
	}
	if len(ids) < 2 {
		return nil
	}
	return []string{fmt.Sprintf("the pipeline has %d source nodes (%s); it can have one. Keep one and give each of the others a pipeline of its own",
		len(ids), strings.Join(ids, ", "))}
}
