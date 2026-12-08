package managementapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ValueRetail/vrsky/pkg/onenode"
)

const mergedText = "fed through more than one branch"

// branchConn is a pipeline of the given nodes (id: type and config) and
// "source>target" edges.
func branchConn(nodes map[string][2]string, edges ...string) *Connection {
	conn := &Connection{Name: "test"}
	for _, id := range []string{"c1", "c2", "f1", "f2", "conv", "p1", "h1"} {
		n, ok := nodes[id]
		if !ok {
			continue
		}
		conn.Nodes = append(conn.Nodes, edgeNode(id, n[0], n[1]))
	}
	for i, e := range edges {
		st := strings.SplitN(e, ">", 2)
		conn.Edges = append(conn.Edges, &Edge{ID: "e" + string(rune('a'+i)), Source: st[0], Target: st[1]})
	}
	return conn
}

func mergedRefusals(t *testing.T, conn *Connection) []string {
	t.Helper()
	var out []string
	if err := NewValidator().ValidateNodeConfigs(conn); err != nil {
		dag, ok := err.(*DAGValidationError)
		if !ok {
			t.Fatalf("got %T %v, want a *DAGValidationError", err, err)
		}
		for _, e := range dag.Errors {
			if strings.Contains(e, mergedText) {
				out = append(out, e)
			}
		}
	}
	return out
}

// A vendor destination fed through more than one branch is refused at start
// with the reason (#967); generic destinations merge branches and are not.
func TestValidateNodeConfigs_VendorFedThroughOneBranch(t *testing.T) {
	src := [2]string{"consumer", okFileSource}
	filter := [2]string{"filter", `{}`}
	conv := [2]string{"converter", `{}`}
	visma := [2]string{"producer", vendorDest("visma")}
	httpDest := [2]string{"producer", okHTTPDest}
	tests := []struct {
		name  string
		nodes map[string][2]string
		edges []string
		want  []string // refusals, as substrings; empty = none
	}{
		{name: "source straight in", nodes: map[string][2]string{"c1": src, "p1": visma}, edges: []string{"c1>p1"}},
		{name: "converter in front", nodes: map[string][2]string{"c1": src, "conv": conv, "p1": visma},
			edges: []string{"c1>conv", "conv>p1"}},
		{name: "two sources straight in", nodes: map[string][2]string{"c1": src, "c2": src, "p1": visma},
			edges: []string{"c1>p1", "c2>p1"}},
		{name: "two filters into an http node", nodes: map[string][2]string{"c1": src, "f1": filter, "f2": filter, "h1": httpDest},
			edges: []string{"c1>f1", "c1>f2", "f1>h1", "f2>h1"}},
		{name: "source and converter into an http node", nodes: map[string][2]string{"c1": src, "conv": conv, "h1": httpDest},
			edges: []string{"c1>h1", "c1>conv", "conv>h1"}},
		{name: "two filters into the visma node", nodes: map[string][2]string{"c1": src, "f1": filter, "f2": filter, "p1": visma},
			edges: []string{"c1>f1", "c1>f2", "f1>p1", "f2>p1"},
			want:  []string{"the Visma destination node p1 is fed through more than one branch (p1 takes from f1, f2)"}},
		{name: "source and converter into the visma node", nodes: map[string][2]string{"c1": src, "conv": conv, "p1": visma},
			edges: []string{"c1>p1", "c1>conv", "conv>p1"},
			want:  []string{"(p1 takes from c1, conv)"}},
		{name: "two filters into the converter in front", nodes: map[string][2]string{"c1": src, "f1": filter, "f2": filter, "conv": conv, "p1": visma},
			edges: []string{"c1>f1", "c1>f2", "f1>conv", "f2>conv", "conv>p1"},
			want:  []string{"(conv takes from f1, f2)"}},
	}
	for _, kind := range onenode.Kinds() {
		tests = append(tests, struct {
			name  string
			nodes map[string][2]string
			edges []string
			want  []string
		}{name: "two filters into " + kind, nodes: map[string][2]string{"c1": src, "f1": filter, "f2": filter, "p1": {"producer", vendorDest(kind)}},
			edges: []string{"c1>f1", "c1>f2", "f1>p1", "f2>p1"},
			want:  []string{onenode.MergedReason(kind, "p1", []string{"p1"}, map[string][]string{"p1": {"f1", "f2"}})}})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := mergedRefusals(t, branchConn(tc.nodes, tc.edges...))
			if len(got) != len(tc.want) {
				t.Fatalf("refusals %q, want %d (%q)", got, len(tc.want), tc.want)
			}
			for _, w := range tc.want {
				if !strings.Contains(strings.Join(got, "\n"), w) {
					t.Errorf("refusals %q, want one containing %q", got, w)
				}
			}
		})
	}
}

// Save is not refused: a canvas mid-edit may have the old edge and the new
// one into a vendor node while the user rewires it.
func TestValidateDAG_KeepsVendorFanInSaveable(t *testing.T) {
	conn := branchConn(map[string][2]string{
		"c1": {"consumer", okFileSource}, "conv": {"converter", `{}`}, "p1": {"producer", vendorDest("sitoo")},
	}, "c1>p1", "c1>conv", "conv>p1")
	if err := NewValidator().ValidateDAG(conn); err != nil {
		t.Fatalf("save refused: %v", err)
	}
}

// The start answers 400 NodeConfigError with the reason and the connection
// stays stopped.
func TestStartConnection_RefusesVendorFanIn(t *testing.T) {
	repo := newAgentRBACMock()
	h := NewHandler(repo, NewValidator())
	repo.connections["fan-in"] = &Connection{
		ID: "fan-in", TenantID: tenantA, Name: "fan in", Status: "stopped",
		Nodes: []*Node{
			edgeNode("in", "consumer", `{"type":"http"}`),
			edgeNode("conv", "converter", `{}`),
			edgeNode("s1", "producer", `{"type":"sitoo","sitoo":{"account_id":1,"site_id":2}}`),
		},
		Edges: []*Edge{{ID: "e1", Source: "in", Target: "s1"}, {ID: "e2", Source: "in", Target: "conv"}, {ID: "e3", Source: "conv", Target: "s1"}},
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/connections/fan-in/start", nil)
	r = r.WithContext(ContextWithTenantID(context.Background(), tenantA))
	r.SetPathValue("id", "fan-in")
	w := httptest.NewRecorder()
	h.StartConnection(w, r)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", w.Code, w.Body.String())
	}
	var body struct {
		Error   string `json:"error"`
		Details struct {
			Errors []string `json:"errors"`
		} `json:"details"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	if body.Error != "NodeConfigError" {
		t.Errorf("error %q, want NodeConfigError", body.Error)
	}
	if !strings.Contains(strings.Join(body.Details.Errors, "\n"), "the Sitoo destination node s1 is fed through more than one branch (s1 takes from in, conv)") {
		t.Errorf("details.errors %q do not give the reason", body.Details.Errors)
	}
	if got := repo.connections["fan-in"].Status; got != "stopped" {
		t.Errorf("status %q after a refused start, want stopped", got)
	}
}

// Every one-node destination's worker refuses a node fed through more than
// one branch with noderoute.Merged, so what the start refuses is what the
// worker dead-letters. Reads the producers' source; run with -count=1.
func TestOneNodeKindsRefuseFanInInTheProducers(t *testing.T) {
	call := regexp.MustCompile(`noderoute\.Merged\("([a-z0-9_]+)"`)
	refusing := map[string]string{}
	dirs, err := filepath.Glob(filepath.Join("..", "..", "cmd", "*-producer"))
	if err != nil || len(dirs) == 0 {
		t.Fatalf("no producers (%v)", err)
	}
	for _, dir := range dirs {
		files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatalf("read %s: %v", f, err)
			}
			for _, m := range call.FindAllStringSubmatch(string(src), -1) {
				refusing[m[1]] = filepath.Base(dir)
			}
		}
	}
	for _, kind := range onenode.Kinds() {
		if got, want := refusing[kind], nodeConfigRules[nodeKind{"producer", kind}].service; got != want {
			t.Errorf("onenode lists %q but %s does not call noderoute.Merged(%q, ...) (found in %q)", kind, want, kind, got)
		}
	}
	for kind, service := range refusing {
		if !onenode.Only(kind) {
			t.Errorf("%s refuses fan-in into %q but onenode does not list it, so the start would not say so", service, kind)
		}
	}
}
