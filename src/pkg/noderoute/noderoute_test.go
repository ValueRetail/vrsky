package noderoute

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/onenode"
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

const fanNodes = `[
	{"id":"src","type":"consumer","config":{}},
	{"id":"src2","type":"consumer","config":{}},
	{"id":"conv1","type":"converter","config":{}},
	{"id":"conv2","type":"converter","config":{}},
	{"id":"filt","type":"filter","config":{}},
	{"id":"dst","type":"producer","config":{}}]`

// A node with several incoming edges takes a copy from any of them, whatever
// the order of the edges array (#967). Before, only the first edge counted.
func TestRouteAccepts_FanIn(t *testing.T) {
	const twoConverters = `[{"source":"src","target":"conv1"},{"source":"src","target":"conv2"},
		{"source":"conv1","target":"dst"},{"source":"conv2","target":"dst"}]`
	const sourceThenConverter = `[{"source":"src","target":"dst"},{"source":"src","target":"conv1"},{"source":"conv1","target":"dst"}]`
	const converterThenSource = `[{"source":"src","target":"conv1"},{"source":"conv1","target":"dst"},{"source":"src","target":"dst"}]`
	const twoSources = `[{"source":"src","target":"dst"},{"source":"src2","target":"dst"}]`
	const sameEdgeTwice = `[{"source":"conv1","target":"dst"},{"source":"conv1","target":"dst"}]`
	const emptySourceFirst = `[{"source":"","target":"dst"},{"source":"conv1","target":"dst"}]`
	tests := []struct {
		name   string
		edges  string
		lastBy string
		want   bool
	}{
		{"two converters: the first's copy", twoConverters, "conv1", true},
		{"two converters: the second's copy", twoConverters, "conv2", true},
		{"two converters: raw copy", twoConverters, "", false},
		{"two converters: another node's copy", twoConverters, "filt", false},
		{"source then converter: raw copy", sourceThenConverter, "", true},
		{"source then converter: converted copy", sourceThenConverter, "conv1", true},
		{"source then converter: another converter's copy", sourceThenConverter, "conv2", false},
		{"converter then source: raw copy", converterThenSource, "", true},
		{"converter then source: converted copy", converterThenSource, "conv1", true},
		{"two sources: raw copy", twoSources, "", true},
		{"two sources: a converter's copy", twoSources, "conv1", false},
		{"same edge twice: its copy", sameEdgeTwice, "conv1", true},
		{"same edge twice: raw copy", sameEdgeTwice, "", false},
		{"an edge with no source is ignored: raw copy", emptySourceFirst, "", false},
		{"an edge with no source is ignored: the other edge's copy", emptySourceFirst, "conv1", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := To("dst", []byte(fanNodes), []byte(tc.edges))
			if got := r.Accepts(env(tc.lastBy)); got != tc.want {
				t.Errorf("Accepts(_last_processed_by=%q) = %v, want %v (route %s)", tc.lastBy, got, tc.want, r)
			}
			if got := r.Takes(tc.lastBy); got != tc.want {
				t.Errorf("Takes(%q) = %v, want %v", tc.lastBy, got, tc.want)
			}
		})
	}
}

// Graph.To on a parsed graph gives each node the route To gives it alone.
func TestGraphTo_SameAsTo(t *testing.T) {
	edges := `[{"source":"src","target":"conv1"},{"source":"src","target":"filt"},
		{"source":"conv1","target":"dst"},{"source":"filt","target":"dst"}]`
	g := Parse([]byte(fanNodes), []byte(edges))
	for _, id := range []string{"src", "conv1", "filt", "dst", "nowhere"} {
		if got, want := g.To(id).String(), To(id, []byte(fanNodes), []byte(edges)).String(); got != want {
			t.Errorf("%s: Graph.To = %s, To = %s", id, got, want)
		}
	}
}

func TestRouteString(t *testing.T) {
	tests := []struct {
		r    Route
		want string
	}{
		{Route{}, "*"},
		{Source(), "<source>"},
		{After("b", "a", "b"), "a,b"},
		{To("dst", []byte(fanNodes), []byte(`[{"source":"conv1","target":"dst"},{"source":"src","target":"dst"}]`)), "<source>,conv1"},
	}
	for _, tc := range tests {
		if got := tc.r.String(); got != tc.want {
			t.Errorf("String() = %q, want %q", got, tc.want)
		}
	}
}

// Source and After build the routes a parser would: a node behind a source
// takes the raw copy only, a node behind others takes theirs only.
func TestSourceAndAfter(t *testing.T) {
	if !Source().Accepts(env("")) || Source().Accepts(env("conv1")) {
		t.Error("Source() must take the raw copy and nothing else")
	}
	a := After("conv1", "conv2")
	if !a.Accepts(env("conv1")) || !a.Accepts(env("conv2")) || a.Accepts(env("")) || a.Accepts(env("filt")) {
		t.Errorf("After(conv1, conv2) = %s takes the wrong copies", a)
	}
	if !After().Accepts(env("anything")) {
		t.Error("After() with no node is the zero route and takes everything")
	}
}

// Merges finds the nodes at or above a node that take from more than one
// place: the shapes a vendor destination refuses (#967).
func TestGraphMerges(t *testing.T) {
	tests := []struct {
		name  string
		edges string
		want  []string
	}{
		{"source straight in", `[{"source":"src","target":"dst"}]`, nil},
		{"converter in front", `[{"source":"src","target":"conv1"},{"source":"conv1","target":"dst"}]`, nil},
		{"no edges", `[]`, nil},
		{"two converters into the node", `[{"source":"src","target":"conv1"},{"source":"src","target":"conv2"},
			{"source":"conv1","target":"dst"},{"source":"conv2","target":"dst"}]`, []string{"dst"}},
		{"source and converter into the node", `[{"source":"src","target":"dst"},{"source":"src","target":"conv1"},
			{"source":"conv1","target":"dst"}]`, []string{"dst"}},
		{"two filters into the converter in front", `[{"source":"src","target":"filt"},{"source":"src","target":"conv2"},
			{"source":"filt","target":"conv1"},{"source":"conv2","target":"conv1"},{"source":"conv1","target":"dst"}]`, []string{"conv1"}},
		{"merges at the node and above it", `[{"source":"src","target":"filt"},{"source":"src","target":"conv2"},
			{"source":"filt","target":"conv1"},{"source":"conv2","target":"conv1"},{"source":"conv1","target":"dst"},
			{"source":"src","target":"dst"}]`, []string{"dst", "conv1"}},
		{"two sources straight in are one place", `[{"source":"src","target":"dst"},{"source":"src2","target":"dst"}]`, nil},
		{"two sources into the converter in front", `[{"source":"src","target":"conv1"},{"source":"src2","target":"conv1"},
			{"source":"conv1","target":"dst"}]`, nil},
		{"same edge twice", `[{"source":"conv1","target":"dst"},{"source":"conv1","target":"dst"},{"source":"src","target":"conv1"}]`, nil},
		{"a merge elsewhere in the pipeline", `[{"source":"src","target":"dst"},{"source":"src","target":"conv1"},
			{"source":"conv2","target":"conv1"},{"source":"src","target":"conv2"}]`, nil},
		{"a cycle ends", `[{"source":"src","target":"conv1"},{"source":"conv2","target":"conv1"},
			{"source":"conv1","target":"conv2"},{"source":"conv1","target":"dst"}]`, []string{"conv1"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Parse([]byte(fanNodes), []byte(tc.edges)).Merges("dst")
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Merges(dst) = %v, want %v", got, tc.want)
			}
		})
	}
}

// Merged is the vendor destinations' refusal: nil for one branch, otherwise
// a *SeveralNodes wrapping onenode.ErrMerged that names the merges and
// dead-letters only a copy the node itself would take.
func TestMerged(t *testing.T) {
	one := Parse([]byte(fanNodes), []byte(`[{"source":"src","target":"conv1"},{"source":"conv1","target":"dst"}]`))
	if err := Merged("visma", "dst", one); err != nil {
		t.Fatalf("one branch refused: %v", err)
	}

	two := Parse([]byte(fanNodes), []byte(`[{"source":"src","target":"conv1"},{"source":"src","target":"conv2"},
		{"source":"conv1","target":"dst"},{"source":"conv2","target":"dst"}]`))
	err := Merged("visma", "dst", two)
	var sev *SeveralNodes
	if !errors.As(err, &sev) {
		t.Fatalf("Merged = %v, want a *SeveralNodes", err)
	}
	if !errors.Is(err, onenode.ErrMerged) || !onenode.Refused(err) {
		t.Errorf("Merged's error does not wrap onenode.ErrMerged: %v", err)
	}
	for _, want := range []string{"Visma destination node dst", "dst takes from conv1, conv2"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %q", err, want)
		}
	}
	for lastBy, want := range map[string]bool{"conv1": true, "conv2": true, "": false, "filt": false} {
		if got := sev.Accepts(env(lastBy)); got != want {
			t.Errorf("refusal Accepts(%q) = %v, want %v", lastBy, got, want)
		}
	}
}
