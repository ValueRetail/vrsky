package main

import "testing"

// A remote agent output with several incoming edges takes a copy from every
// one of them (#967), and a change of its edges changes the session's
// fingerprint, so the gateway picks it up.
func TestParseRemoteNodes_FanIn(t *testing.T) {
	nodes := mustJSON([]any{
		inputNode("in", agentA, "inbox"),
		map[string]any{"id": "f", "type": "filter", "config": map[string]any{}},
		outputNode("out", agentA, "out", "{id}.{extension}"),
	})
	oneEdge := mustJSON([]any{map[string]any{"source": "in", "target": "f"}, map[string]any{"source": "f", "target": "out"}})
	fanIn := mustJSON([]any{map[string]any{"source": "in", "target": "f"}, map[string]any{"source": "f", "target": "out"},
		map[string]any{"source": "in", "target": "out"}})

	ins, outs, err := parseRemoteNodes(nodes, fanIn)
	if err != nil || len(outs) != 1 {
		t.Fatalf("parse = %+v %v", outs, err)
	}
	for last, want := range map[string]bool{"f": true, "": true, "other": false} {
		if got := eligible(outs[0], last); got != want {
			t.Errorf("eligible(%q) = %v, want %v", last, got, want)
		}
	}

	ins1, outs1, err := parseRemoteNodes(nodes, oneEdge)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if fingerprint(ins, outs) == fingerprint(ins1, outs1) {
		t.Error("adding an edge into the output did not change the fingerprint")
	}
}
