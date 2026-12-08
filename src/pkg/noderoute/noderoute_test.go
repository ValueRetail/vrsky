package noderoute

import (
	"errors"
	"testing"

	"github.com/ValueRetail/vrsky/pkg/envelope"
)

const nodes = `[
	{"id":"src","type":"consumer","config":{}},
	{"id":"conv","type":"converter","config":{}},
	{"id":"filt","type":"filter","config":{}},
	{"id":"dst","type":"producer","config":{}}]`

func env(lastBy string) *envelope.Envelope {
	e := &envelope.Envelope{}
	if lastBy != "" {
		e.Metadata = map[string]interface{}{"_last_processed_by": lastBy}
	}
	return e
}

func TestRouteAccepts(t *testing.T) {
	const viaConverter = `[{"source":"src","target":"conv"},{"source":"conv","target":"dst"}]`
	const viaFilter = `[{"source":"src","target":"filt"},{"source":"filt","target":"dst"}]`
	const direct = `[{"source":"src","target":"dst"}]`
	tests := []struct {
		name   string
		nodes  string
		edges  string
		lastBy string
		want   bool
	}{
		{"converter in front: raw copy", nodes, viaConverter, "", false},
		{"converter in front: converted copy", nodes, viaConverter, "conv", true},
		{"converter in front: another node's copy", nodes, viaConverter, "filt", false},
		{"filter in front: raw copy", nodes, viaFilter, "", false},
		{"filter in front: filtered copy", nodes, viaFilter, "filt", true},
		{"source straight in: raw copy", nodes, direct, "", true},
		{"source straight in: a converter's copy", nodes, direct, "conv", false},
		{"no edges: everything", nodes, `[]`, "conv", true},
		{"edges null: everything", nodes, ``, "", true},
		{"edges unreadable: everything", nodes, `{`, "conv", true},
		{"edge from an unknown node: only its copies", nodes, `[{"source":"x","target":"dst"}]`, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := To("dst", []byte(tc.nodes), []byte(tc.edges))
			if got := r.Accepts(env(tc.lastBy)); got != tc.want {
				t.Errorf("Accepts(_last_processed_by=%q) = %v, want %v", tc.lastBy, got, tc.want)
			}
		})
	}
}

// A non-string _last_processed_by counts as none.
func TestRouteAccepts_NonStringMetadata(t *testing.T) {
	r := To("dst", []byte(nodes), []byte(`[{"source":"src","target":"dst"}]`))
	e := &envelope.Envelope{Metadata: map[string]interface{}{"_last_processed_by": 7}}
	if !r.Accepts(e) {
		t.Error("a copy with a non-string _last_processed_by was refused behind a source")
	}
}

func TestSeveralNodes(t *testing.T) {
	base := errors.New("two nodes")
	behindConv := `[{"source":"src","target":"conv"},{"source":"conv","target":"p1"},{"source":"conv","target":"p2"}]`
	mixed := `[{"source":"src","target":"conv"},{"source":"conv","target":"p1"},{"source":"src","target":"p2"}]`
	tests := []struct {
		name   string
		edges  string
		lastBy string
		want   bool
	}{
		{"both behind a converter: raw copy", behindConv, "", false},
		{"both behind a converter: converted copy", behindConv, "conv", true},
		{"one behind the converter, one on the source: raw copy", mixed, "", true},
		{"one behind the converter, one on the source: converted copy", mixed, "conv", true},
		{"no edges: everything", `[]`, "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sev := &SeveralNodes{Err: base}
			for _, id := range []string{"p1", "p2"} {
				sev.Routes = append(sev.Routes, To(id, []byte(nodes), []byte(tc.edges)))
			}
			if got := sev.Accepts(env(tc.lastBy)); got != tc.want {
				t.Errorf("Accepts(_last_processed_by=%q) = %v, want %v", tc.lastBy, got, tc.want)
			}
			if !errors.Is(sev, base) || sev.Error() != "two nodes" {
				t.Errorf("SeveralNodes does not wrap its error: %v", sev)
			}
		})
	}
}
