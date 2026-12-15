package managementapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A webhook source that requires a client certificate (#839).
const clientCASource = `{"type":"http","tls":{"client_ca_secret_id":"00000000-0000-0000-0000-000000000839"}}`

// copyingRepo hands out copies, as Postgres does. MockRepository returns its
// own pointer, so a handler's refused edit would show up as stored.
type copyingRepo struct{ *MockRepository }

func (r copyingRepo) GetConnection(ctx context.Context, id string) (*Connection, error) {
	c, err := r.MockRepository.GetConnection(ctx, id)
	if err != nil {
		return nil, err
	}
	cp := *c
	return &cp, nil
}

// webhookMTLSHandler is a handler whose validator has the flag set as given,
// with a fake orchestrator so an accepted start completes.
func webhookMTLSHandler(on bool) (*Handler, *MockRepository) {
	repo := NewMockRepository()
	v := NewValidator()
	v.SetWebhookMTLS(on)
	h := NewHandler(copyingRepo{repo}, v)
	h.SetOrchestratorFactory(func(_ *Connection) PipelineOrchestrator { return &fakeOrchestrator{} })
	return h, repo
}

func clientCANodes() ([]*Node, []*Edge) {
	return []*Node{edgeNode("hook", "consumer", clientCASource), edgeNode("out", "producer", okHTTPDest)},
		[]*Edge{{ID: "e1", Source: "hook", Target: "out"}}
}

// errorBody is the shape writeError answers with.
type errorBody struct {
	Error   string `json:"error"`
	Details struct {
		Errors []string `json:"errors"`
	} `json:"details"`
}

// While the flag is off, creating, updating or starting a pipeline whose
// webhook source has a client CA answers 400 with the reason, and nothing is
// stored or started. With the flag on all three go through.
func TestWebhookClientCA_FlagOnSaveAndStart(t *testing.T) {
	tests := []struct {
		name     string
		flag     bool
		path     string // create | update | start
		wantCode int
		wantErr  string // error type in the body; empty = accepted
	}{
		{"create, flag off", false, "create", http.StatusBadRequest, "DAGValidationError"},
		{"update, flag off", false, "update", http.StatusBadRequest, "DAGValidationError"},
		{"start, flag off", false, "start", http.StatusBadRequest, "NodeConfigError"},
		{"create, flag on", true, "create", http.StatusCreated, ""},
		{"update, flag on", true, "update", http.StatusOK, ""},
		{"start, flag on", true, "start", http.StatusOK, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, repo := webhookMTLSHandler(tt.flag)
			nodes, edges := clientCANodes()
			ctx := contextWithTenant(tenantA)
			w := httptest.NewRecorder()

			switch tt.path {
			case "create":
				body, _ := json.Marshal(CreateConnectionRequest{Name: "mtls hook", Nodes: nodes, Edges: edges})
				r := httptest.NewRequest(http.MethodPost, "/api/v1/connections", bytes.NewReader(body)).WithContext(ctx)
				h.CreateConnection(w, r)
			case "update":
				// A stored pipeline with an ordinary webhook source gets the
				// client CA in an update.
				repo.connections["conn-839"] = &Connection{ID: "conn-839", TenantID: tenantA, Name: "hook", Status: "stopped",
					Nodes: []*Node{edgeNode("hook", "consumer", `{"type":"http"}`), edgeNode("out", "producer", okHTTPDest)}, Edges: edges}
				body, _ := json.Marshal(UpdateConnectionRequest{Nodes: nodes, Edges: edges})
				r := httptest.NewRequest(http.MethodPut, "/api/v1/connections/conn-839", bytes.NewReader(body)).WithContext(ctx)
				r.SetPathValue("id", "conn-839")
				h.UpdateConnection(w, r)
			case "start":
				// Saved before the flag existed.
				repo.connections["conn-839"] = &Connection{ID: "conn-839", TenantID: tenantA, Name: "hook", Status: "stopped",
					Nodes: nodes, Edges: edges}
				r := httptest.NewRequest(http.MethodPost, "/api/v1/connections/conn-839/start", nil).WithContext(ctx)
				r.SetPathValue("id", "conn-839")
				h.StartConnection(w, r)
			}

			if w.Code != tt.wantCode {
				t.Fatalf("status %d, want %d: %s", w.Code, tt.wantCode, w.Body.String())
			}
			if tt.wantErr == "" {
				if strings.Contains(w.Body.String(), "client certificates for webhooks") {
					t.Errorf("accepted, but the body gives the reason: %s", w.Body.String())
				}
				return
			}
			var body errorBody
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("body %q: %v", w.Body.String(), err)
			}
			if body.Error != tt.wantErr {
				t.Errorf("error %q, want %q", body.Error, tt.wantErr)
			}
			want := "node hook (http): client certificates for webhooks are not available on the hosted service yet; remove the client CA and use an HMAC signature (http.signature) instead"
			if len(body.Details.Errors) != 1 || body.Details.Errors[0] != want {
				t.Errorf("details.errors %q, want [%q]", body.Details.Errors, want)
			}
			switch tt.path {
			case "create":
				if len(repo.connections) != 0 {
					t.Errorf("a refused create stored %d connections", len(repo.connections))
				}
			case "update":
				if got := string(repo.connections["conn-839"].Nodes[0].Config); got != `{"type":"http"}` {
					t.Errorf("a refused update stored the source as %s", got)
				}
			case "start":
				if got := repo.connections["conn-839"].Status; got != "stopped" {
					t.Errorf("status %q after a refused start, want stopped", got)
				}
			}
		})
	}
}

// Which node configs count as requiring a client certificate: the ones the
// webhook consumer would read a tls.client_ca from, in any key case, and no
// other. Checked on save and on start with the flag off; with it on, none is
// refused.
func TestWebhookClientCA_WhatCounts(t *testing.T) {
	tests := []struct {
		name    string
		source  string
		dest    string
		refused bool
	}{
		{"secret reference", clientCASource, okHTTPDest, true},
		{"PEM in the node", `{"type":"http","tls":{"client_ca":"-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----"}}`, okHTTPDest, true},
		{"keys in another case", `{"type":"http","TLS":{"Client_CA_secret_id":"00000000-0000-0000-0000-000000000839"}}`, okHTTPDest, true},
		{"PEM key in another case", `{"type":"http","tls":{"CLIENT_CA":"x"}}`, okHTTPDest, true},
		{"next to a signature", `{"type":"http","http":{"signature":{"header":"X-Sig","secret_secret_id":"s"}},"tls":{"client_ca_secret_id":"s2"}}`, okHTTPDest, true},
		{"signature only", `{"type":"http","http":{"signature":{"header":"X-Sig","secret_secret_id":"s"}}}`, okHTTPDest, false},
		{"plain webhook", `{"type":"http"}`, okHTTPDest, false},
		{"empty tls", `{"type":"http","tls":{}}`, okHTTPDest, false},
		{"empty reference", `{"type":"http","tls":{"client_ca_secret_id":""}}`, okHTTPDest, false},
		{"null reference", `{"type":"http","tls":{"client_ca_secret_id":null}}`, okHTTPDest, false},
		// The resolver follows only a lowercase _secret_id suffix; anything
		// else is dropped and the consumer never sees a CA.
		{"suffix the resolver ignores", `{"type":"http","tls":{"client_ca_SECRET_ID":"s"}}`, okHTTPDest, false},
		{"another tls key", `{"type":"http","tls":{"cert_secret_id":"s"}}`, okHTTPDest, false},
		{"not a webhook source", `{"type":"file","file":{"path":"/data/in"},"tls":{"client_ca_secret_id":"s"}}`, okHTTPDest, false},
		// A destination's client_ca is the server CA it trusts.
		{"http destination with a server CA", `{"type":"http"}`, `{"type":"http","http":{"url":"https://example.test/hook"},"tls":{"client_ca_secret_id":"s"}}`, false},
	}
	for _, tt := range tests {
		for _, flag := range []bool{false, true} {
			name := tt.name + map[bool]string{false: ", flag off", true: ", flag on"}[flag]
			t.Run(name, func(t *testing.T) {
				v := NewValidator()
				v.SetWebhookMTLS(flag)
				want := tt.refused && !flag
				for check, err := range map[string]error{
					"save":  v.ValidateDAG(pipeline(tt.source, tt.dest)),
					"start": v.ValidateNodeConfigs(pipeline(tt.source, tt.dest)),
				} {
					got := err != nil && strings.Contains(err.Error(), webhookClientCAUnavailable)
					if got != want {
						t.Errorf("%s: refused %v, want %v (err: %v)", check, got, want, err)
					}
				}
			})
		}
	}
}

// The flag is on only for exactly "true", like OIDC_SSO_ENABLED, and a new
// validator starts with it off.
func TestWebhookMTLSFromEnv(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tc := range []struct {
		value string
		want  bool
	}{{"", false}, {"false", false}, {"1", false}, {"TRUE", false}, {"yes", false}, {" true", false}, {"true", true}} {
		t.Setenv(webhookMTLSEnv, tc.value)
		if got := WebhookMTLSFromEnv(logger); got != tc.want {
			t.Errorf("%s=%q: on %v, want %v", webhookMTLSEnv, tc.value, got, tc.want)
		}
	}
	if NewValidator().webhookMTLS {
		t.Error("a new validator accepts webhook client CAs; the default must be off")
	}
}
