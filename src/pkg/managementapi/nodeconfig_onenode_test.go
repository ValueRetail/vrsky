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

// vendorDest is a destination node of one of the one-node kinds with its
// settings block, enough for the block rule.
func vendorDest(kind string) string {
	return `{"type":"` + kind + `","` + kind + `":{"x":1}}`
}

// The six vendor destinations write to one node per pipeline (#945): a start
// with two of one kind is refused with the reason, other shapes are not.
func TestValidateNodeConfigs_OneVendorNodePerPipeline(t *testing.T) {
	type dest struct{ id, cfg string }
	tests := []struct {
		name  string
		dests []dest
		want  []string // reasons expected, as substrings; empty = none
	}{
		{name: "one sitoo", dests: []dest{{"p1", vendorDest("sitoo")}}},
		{name: "two http", dests: []dest{{"p1", okHTTPDest}, {"p2", okHTTPDest}}},
		{name: "sitoo and http", dests: []dest{{"p1", vendorDest("sitoo")}, {"p2", okHTTPDest}}},
		{name: "sitoo and visma", dests: []dest{{"p1", vendorDest("sitoo")}, {"p2", vendorDest("visma")}}},
		{name: "two sitoo", dests: []dest{{"p1", vendorDest("sitoo")}, {"p2", vendorDest("sitoo")}},
			want: []string{"2 Sitoo destination nodes (p1, p2)"}},
		{name: "three business central next to http", dests: []dest{
			{"a", vendorDest("business_central")}, {"h", okHTTPDest}, {"b", vendorDest("business_central")}, {"c", vendorDest("business_central")}},
			want: []string{"3 Business Central destination nodes (a, b, c)"}},
		{name: "two of two kinds", dests: []dest{
			{"s1", vendorDest("sap_s4hana")}, {"b1", vendorDest("brightpearl")}, {"s2", vendorDest("sap_s4hana")}, {"b2", vendorDest("brightpearl")}},
			want: []string{"2 SAP S/4HANA destination nodes (s1, s2)", "2 Brightpearl destination nodes (b1, b2)"}},
	}
	// Every one-node kind is refused twice over, by its own name.
	for _, kind := range onenode.Kinds() {
		tests = append(tests, struct {
			name  string
			dests []dest
			want  []string
		}{name: "two " + kind, dests: []dest{{"p1", vendorDest(kind)}, {"p2", vendorDest(kind)}},
			want: []string{onenode.Reason(kind, []string{"p1", "p2"})}})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			conn := &Connection{Name: "test", Nodes: []*Node{edgeNode("c1", "consumer", okFileSource)}}
			for _, d := range tc.dests {
				conn.Nodes = append(conn.Nodes, edgeNode(d.id, "producer", d.cfg))
				conn.Edges = append(conn.Edges, &Edge{ID: "e-" + d.id, Source: "c1", Target: d.id})
			}
			var errs []string
			if err := NewValidator().ValidateNodeConfigs(conn); err != nil {
				dag, ok := err.(*DAGValidationError)
				if !ok {
					t.Fatalf("got %T %v, want a *DAGValidationError", err, err)
				}
				errs = dag.Errors
			}
			var refusals []string
			for _, e := range errs {
				if strings.Contains(e, "destination nodes (") {
					refusals = append(refusals, e)
				}
			}
			if len(refusals) != len(tc.want) {
				t.Fatalf("refusals %q, want %d of them (%q)", refusals, len(tc.want), tc.want)
			}
			for _, w := range tc.want {
				if !strings.Contains(strings.Join(refusals, "\n"), w) {
					t.Errorf("refusals %q, want one containing %q", refusals, w)
				}
			}
		})
	}
}

// Save is not refused: a canvas mid-edit may hold two Sitoo nodes while one is
// being changed to something else.
func TestValidateDAG_KeepsTwoVendorNodesSaveable(t *testing.T) {
	conn := &Connection{Name: "test",
		Nodes: []*Node{edgeNode("c1", "consumer", okFileSource), edgeNode("p1", "producer", vendorDest("sitoo")), edgeNode("p2", "producer", vendorDest("sitoo"))},
		Edges: []*Edge{{ID: "e1", Source: "c1", Target: "p1"}, {ID: "e2", Source: "c1", Target: "p2"}},
	}
	if err := NewValidator().ValidateDAG(conn); err != nil {
		t.Fatalf("save refused: %v", err)
	}
}

// The start answers 400 NodeConfigError with the reason in details.errors, and
// the connection stays stopped.
func TestStartConnection_RefusesTwoVendorNodes(t *testing.T) {
	repo := newAgentRBACMock()
	h := NewHandler(repo, NewValidator())
	repo.connections["two-sitoo"] = &Connection{
		ID: "two-sitoo", TenantID: tenantA, Name: "two sitoo", Status: "stopped",
		Nodes: []*Node{
			edgeNode("in", "consumer", `{"type":"http"}`),
			edgeNode("s1", "producer", `{"type":"sitoo","sitoo":{"account_id":1,"site_id":2}}`),
			edgeNode("s2", "producer", `{"type":"sitoo","sitoo":{"account_id":1,"site_id":3}}`),
		},
		Edges: []*Edge{{ID: "e1", Source: "in", Target: "s1"}, {ID: "e2", Source: "in", Target: "s2"}},
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/connections/two-sitoo/start", nil)
	r = r.WithContext(ContextWithTenantID(context.Background(), tenantA))
	r.SetPathValue("id", "two-sitoo")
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
	if !strings.Contains(strings.Join(body.Details.Errors, "\n"), "2 Sitoo destination nodes (s1, s2)") {
		t.Errorf("details.errors %q do not give the reason", body.Details.Errors)
	}
	if got := repo.connections["two-sitoo"].Status; got != "stopped" {
		t.Errorf("status %q after a refused start, want stopped", got)
	}
}

// pkg/onenode's list and the destinations stay in step: each kind on the list
// names a producer whose source refuses a second node with onenode.Several,
// and each producer that does is on the list. A kind on the list whose worker
// fans out would be refused at start for no reason; a worker that refuses
// without being on the list would start and dead-letter every message.
func TestOneNodeKindsMatchTheProducers(t *testing.T) {
	cmdDir := filepath.Join("..", "..", "cmd")
	call := regexp.MustCompile(`onenode\.Several\("([a-z0-9_]+)"`)

	refusing := map[string]string{} // kind -> service
	dirs, err := filepath.Glob(filepath.Join(cmdDir, "*-producer"))
	if err != nil || len(dirs) == 0 {
		t.Fatalf("no producers under %s (%v)", cmdDir, err)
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
		rule, ok := nodeConfigRules[nodeKind{"producer", kind}]
		if !ok {
			t.Errorf("onenode lists %q, which is not a destination type", kind)
			continue
		}
		if got := refusing[kind]; got != rule.service {
			t.Errorf("onenode lists %q but %s does not call onenode.Several(%q, ...) (found in %q)", kind, rule.service, kind, got)
		}
	}
	for kind, service := range refusing {
		if !onenode.Only(kind) {
			t.Errorf("%s refuses a second %q node but onenode does not list it, so the start would not say so", service, kind)
		}
	}
}

// A Sitoo source and a Sitoo destination in one pipeline is fine: the rule is
// about destination nodes.
func TestValidateNodeConfigs_SitooSourceAndSitooDestination(t *testing.T) {
	conn := pipeline(vendorDest("sitoo"), vendorDest("sitoo"))
	if err := NewValidator().ValidateNodeConfigs(conn); err != nil && strings.Contains(err.Error(), "destination nodes (") {
		t.Fatalf("a Sitoo source next to a Sitoo destination was refused: %v", err)
	}
}

// The builder's list (ONE_NODE_OUTPUTS in ui/src/utils/validation.ts) and
// pkg/onenode name the same kinds by the same names, so the builder flags
// exactly what the start refuses. Reads the UI source; run with -count=1.
func TestOneNodeKindsMatchTheBuilder(t *testing.T) {
	path := filepath.Join("..", "..", "..", "ui", "src", "utils", "validation.ts")
	src, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("UI source not available (%v) — drift guard skipped", err)
	}
	block := regexp.MustCompile(`(?s)export const ONE_NODE_OUTPUTS[^=]*=\s*\{(.*?)\n\}`).FindSubmatch(src)
	if block == nil {
		t.Fatal("ONE_NODE_OUTPUTS not found in validation.ts — the markup changed; update this test")
	}
	entries := regexp.MustCompile(`(?m)^\s*([a-z0-9_]+):\s*'([^']+)',?\s*$`).FindAllSubmatch(block[1], -1)
	ui := map[string]string{}
	for _, e := range entries {
		ui[string(e[1])] = string(e[2])
	}
	if len(ui) == 0 {
		t.Fatal("no entries parsed from ONE_NODE_OUTPUTS — the markup changed; update this test")
	}
	for _, kind := range onenode.Kinds() {
		label, ok := ui[kind]
		if !ok {
			t.Errorf("onenode lists %q but the builder's ONE_NODE_OUTPUTS does not", kind)
			continue
		}
		if want := "2 " + label + " destination nodes"; !strings.Contains(onenode.Reason(kind, []string{"a", "b"}), want) {
			t.Errorf("the builder calls %q %q, but onenode's reason %q does not", kind, label, onenode.Reason(kind, []string{"a", "b"}))
		}
	}
	for kind := range ui {
		if !onenode.Only(kind) {
			t.Errorf("the builder flags a second %q output but onenode does not list it", kind)
		}
	}
}
