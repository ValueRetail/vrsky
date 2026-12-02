package managementapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/ValueRetail/vrsky/pkg/workerauth"
)

// Shared by the builder's editor calls that this API forwards to a worker:
// Test Connection (connection_test_endpoint.go), schema discovery and sample
// data (schema_discovery_proxy.go). The worker endpoints answer only a
// request carrying WORKER_AUX_TOKEN (pkg/workerauth, #753), and this API is
// the one place that checks the session and the tenant before sending it.

// msgAPITokenUnset is what the builder shows when this API has no token to
// send. Fail closed: the call is not made, since the worker would refuse it.
const msgAPITokenUnset = "connector tests and previews are turned off: " +
	workerauth.EnvToken + " is not set on the management API"

// msgTokenMismatch is what the builder shows when a worker refused the token.
const msgTokenMismatch = "the connector refused this API's token: " +
	workerauth.EnvToken + " must be the same on the management API and the connector"

// msgRedirect is what the builder shows when a worker answered a redirect.
const msgRedirect = "the connector answered with a redirect, which this API does not follow"

// refuseRedirect is the CheckRedirect of every client that calls a worker.
// The request carries X-Worker-Aux-Token, and net/http forwards custom
// headers on a redirect, even to another host; a worker has no reason to
// redirect, so the answer is taken as it is (workerRefusal reports it).
func refuseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// workerRefusal reports whether a worker answered with workerauth's refusal
// (401: wrong or missing token; 503: none configured on the worker) or with a
// redirect, and the message to show for it. Any other status is the worker's
// own answer.
func workerRefusal(status int, body []byte) (string, bool) {
	if status >= 300 && status < 400 {
		return msgRedirect, true
	}
	switch status {
	case http.StatusUnauthorized:
		return msgTokenMismatch, true
	case http.StatusServiceUnavailable:
		var out struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &out) == nil && out.Error == workerauth.MsgNotConfigured {
			return out.Error, true
		}
	}
	return "", false
}

// withTenant sets tenant_id in a JSON object body to the session's tenant,
// replacing any value the caller sent. The workers resolve stored secrets for
// that tenant, so it must never come from the request.
func withTenant(body []byte, tenantID string) ([]byte, error) {
	m := map[string]json.RawMessage{}
	if len(strings.TrimSpace(string(body))) > 0 {
		if err := json.Unmarshal(body, &m); err != nil {
			return nil, err
		}
		if m == nil { // the body was JSON null
			m = map[string]json.RawMessage{}
		}
	}
	t, err := json.Marshal(tenantID)
	if err != nil {
		return nil, err
	}
	dropTenantKeys(m)
	m["tenant_id"] = t
	return json.Marshal(m)
}

// dropTenantKeys removes every key that encoding/json would read as
// tenant_id. It matches field names without regard to case, so a
// "Tenant_ID" left next to the session's "tenant_id" could win on the worker
// if the keys came out in another order.
func dropTenantKeys[V any](m map[string]V) {
	for k := range m {
		if strings.EqualFold(k, "tenant_id") {
			delete(m, k)
		}
	}
}

// editorURLConfig turns a sample or discovery body into the shape the
// save-time URL rules read. The API source's body is flat ({base_url, path,
// params}), while validateAPIConsumerURLs reads endpoints[]; without this the
// check would only see base_url. Other types are returned as they are.
func editorURLConfig(sourceType string, raw []byte) json.RawMessage {
	if sourceType != "api" {
		return raw
	}
	var flat struct {
		BaseURL   string          `json:"base_url"`
		Path      string          `json:"path"`
		Params    string          `json:"params"`
		Endpoints json.RawMessage `json:"endpoints"`
	}
	if json.Unmarshal(raw, &flat) != nil || len(flat.Endpoints) > 0 {
		return raw
	}
	out, err := json.Marshal(map[string]any{
		"base_url":  flat.BaseURL,
		"endpoints": []map[string]string{{"path": flat.Path, "params": flat.Params}},
	})
	if err != nil {
		return raw
	}
	return out
}

// draftURLError applies the URL rules a save or start applies (#616, #639,
// #708: pkg/safeurl and pkg/connectorurl) to a draft that is about to be
// tested or sampled, and returns the first problems as one message, or "".
// raw is the node config as the builder holds it: {"type": …, "<type>": {…}}.
func draftURLError(role, configType string, raw map[string]json.RawMessage) string {
	node := &Node{ID: "draft", Type: role}
	var errs []string
	switch {
	case configType == "api" && role == "consumer":
		errs = append(errs, validateAPIConsumerURLs(node, raw)...)
	case configType == "http" && role == "producer":
		errs = append(errs, validateHTTPProducerURL(node, raw)...)
	case configType == "sitoo":
		errs = append(errs, validateSitooBaseURL(node, raw)...)
	case configType == "visma":
		errs = append(errs, validateVismaURLs(node, raw)...)
	}
	errs = append(errs, validateConnectorURLs(node, configType, raw)...)
	if len(errs) == 0 {
		return ""
	}
	// The save-time messages name the node; a draft has none.
	prefix := fmt.Sprintf("node %s (%s): ", node.ID, configType)
	for i, e := range errs {
		errs[i] = strings.TrimPrefix(e, prefix)
	}
	return strings.Join(errs, "; ")
}
