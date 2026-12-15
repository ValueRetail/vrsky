package managementapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/ValueRetail/vrsky/pkg/managementapi"
	"github.com/ValueRetail/vrsky/pkg/orchestrator"
)

// startRepo holds one connection and records what a start writes. Any other
// repository call panics, so a start that reaches further than expected fails.
type startRepo struct {
	managementapi.Repository
	conn   *managementapi.Connection
	writes []string
}

func (r *startRepo) GetConnection(context.Context, string) (*managementapi.Connection, error) {
	return r.conn, nil
}

func (r *startRepo) GetTenantByID(context.Context, string) (*managementapi.Tenant, error) {
	return &managementapi.Tenant{ID: r.conn.TenantID}, nil
}

func (r *startRepo) BeginConnectionStart(context.Context, string, string) (time.Time, error) {
	r.writes = append(r.writes, "begin")
	return time.Now(), nil
}

func (r *startRepo) MarkConnectionRunning(context.Context, string, string, time.Time) (bool, error) {
	r.writes = append(r.writes, "running")
	return true, nil
}

func (r *startRepo) CreateConnectionEvent(context.Context, *managementapi.ConnectionEvent) error {
	r.writes = append(r.writes, "event")
	return nil
}

func sourceNode(id, config string) *managementapi.Node {
	return &managementapi.Node{ID: id, Type: "consumer", Config: json.RawMessage(config), Enabled: true}
}

const (
	webhookSource = `{"type":"http"}`
	fileSource    = `{"type":"file","file":{"path":"/data/in"}}`
	directSource  = `{"type":"direct"}`
)

// start posts to the start endpoint, with the orchestrator as production has
// it (ORCHESTRATOR_MODE=k8s) or without it as docker-compose does.
func start(t *testing.T, repo *startRepo, withOrchestrator bool) (int, string, []string) {
	t.Helper()
	v := managementapi.NewValidator()
	h := managementapi.NewHandler(repo, v)
	if withOrchestrator {
		h.SetOrchestratorFactory(orchestrator.NewOrchestratorFactory(fake.NewSimpleClientset(), orchestrator.DefaultConfig(), v))
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/connections/c/start", nil)
	r = r.WithContext(managementapi.ContextWithTenantID(context.Background(), repo.conn.TenantID))
	r.SetPathValue("id", "c")
	w := httptest.NewRecorder()
	h.StartConnection(w, r)
	var body struct {
		Error   string `json:"error"`
		Details struct {
			Errors []string `json:"errors"`
		} `json:"details"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	return w.Code, body.Error, body.Details.Errors
}

// A pipeline has one source (#973). A second one is refused at start with one
// reason that names them, whatever the orchestrator would have said; before,
// production answered 500 and docker-compose started it and mixed the sources.
func TestStartConnection_OneSource(t *testing.T) {
	dest := func(id string) *managementapi.Node {
		return &managementapi.Node{ID: id, Type: "producer", Enabled: true,
			Config: json.RawMessage(`{"type":"http","http":{"url":"https://example.com/in"}}`)}
	}
	conv := &managementapi.Node{ID: "conv", Type: "converter", Config: json.RawMessage(`{}`), Enabled: true}
	two := []string{"the pipeline has 2 source nodes ('a', 'b'); it can have one. Keep one and give each of the others a pipeline of its own"}

	tests := []struct {
		name  string
		nodes []*managementapi.Node
		edges []string
		want  []string // the refusal's reasons; nil = it starts
	}{
		{name: "one source", nodes: []*managementapi.Node{sourceNode("a", webhookSource), dest("p")}, edges: []string{"a>p"}},
		{name: "one source, two destinations", nodes: []*managementapi.Node{sourceNode("a", webhookSource), dest("p"), dest("p2")},
			edges: []string{"a>p", "a>p2"}},
		{name: "one direct source", nodes: []*managementapi.Node{sourceNode("a", directSource), dest("p")}, edges: []string{"a>p"}},
		{name: "two sources, a destination each",
			nodes: []*managementapi.Node{sourceNode("a", webhookSource), sourceNode("b", fileSource), dest("p"), dest("p2")},
			edges: []string{"a>p", "b>p2"}, want: two},
		{name: "two sources into one destination",
			nodes: []*managementapi.Node{sourceNode("a", webhookSource), sourceNode("b", fileSource), dest("p")},
			edges: []string{"a>p", "b>p"}, want: two},
		{name: "two sources into one converter",
			nodes: []*managementapi.Node{sourceNode("a", webhookSource), sourceNode("b", fileSource), conv, dest("p")},
			edges: []string{"a>conv", "b>conv", "conv>p"}, want: two},
		{name: "two sources of one kind",
			nodes: []*managementapi.Node{sourceNode("a", fileSource), sourceNode("b", fileSource), dest("p")},
			edges: []string{"a>p", "b>p"}, want: two},
		{name: "a direct source next to another",
			nodes: []*managementapi.Node{sourceNode("a", webhookSource), sourceNode("b", directSource), dest("p"), dest("p2")},
			edges: []string{"a>p", "b>p2"}, want: two},
		// Not "connect it" in one line and "you have one too many" in the next.
		{name: "the second source is not connected",
			nodes: []*managementapi.Node{sourceNode("a", webhookSource), sourceNode("b", fileSource), dest("p")},
			edges: []string{"a>p"}, want: two},
		// The one shape the orchestrator let through. The builder can't draw it.
		{name: "one source feeds the other",
			nodes: []*managementapi.Node{sourceNode("a", webhookSource), dest("p"), sourceNode("b", fileSource)},
			edges: []string{"b>a", "a>p"}, want: two},
		{name: "three sources",
			nodes: []*managementapi.Node{sourceNode("a", webhookSource), sourceNode("b", fileSource), sourceNode("c", directSource), dest("p")},
			edges: []string{"a>p", "b>p", "c>p"},
			want:  []string{"the pipeline has 3 source nodes ('a', 'b', 'c'); it can have one. Keep one and give each of the others a pipeline of its own"}},
	}
	for _, tc := range tests {
		for mode, withOrchestrator := range map[string]bool{"orchestrator on": true, "orchestrator off": false} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				conn := &managementapi.Connection{ID: "c", TenantID: "t", Name: "n", Status: "stopped", Nodes: tc.nodes}
				for _, e := range tc.edges {
					st := strings.SplitN(e, ">", 2)
					conn.Edges = append(conn.Edges, &managementapi.Edge{ID: e, Source: st[0], Target: st[1]})
				}
				repo := &startRepo{conn: conn}
				code, kind, reasons := start(t, repo, withOrchestrator)

				if tc.want == nil {
					if code != http.StatusOK || conn.Status != "running" {
						t.Fatalf("status %d (%s %q), connection %q; want 200 and running", code, kind, reasons, conn.Status)
					}
					return
				}
				if code != http.StatusBadRequest || kind != "NodeConfigError" {
					t.Fatalf("status %d %s, want 400 NodeConfigError", code, kind)
				}
				if !reflect.DeepEqual(reasons, tc.want) {
					t.Errorf("reasons %q, want %q", reasons, tc.want)
				}
				if len(repo.writes) != 0 || conn.Status != "stopped" {
					t.Errorf("a refused start wrote %v and left the connection %q, want nothing written and stopped", repo.writes, conn.Status)
				}
			})
		}
	}
}

// A two-source connection that already runs is left alone: a start answers as
// for any running connection and writes nothing.
func TestStartConnection_RunningWithTwoSourcesIsLeftAlone(t *testing.T) {
	repo := &startRepo{conn: &managementapi.Connection{ID: "c", TenantID: "t", Name: "n", Status: "running",
		Nodes: []*managementapi.Node{sourceNode("a", webhookSource), sourceNode("b", fileSource)}}}
	code, kind, _ := start(t, repo, true)
	if code != http.StatusBadRequest || kind != "InvalidState" {
		t.Errorf("status %d %s, want 400 InvalidState", code, kind)
	}
	if repo.conn.Status != "running" || len(repo.writes) != 0 {
		t.Errorf("connection %q, writes %v; want it still running and nothing written", repo.conn.Status, repo.writes)
	}
}
