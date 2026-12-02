package managementapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/workerauth"
)

// Schema discovery for the mapping UI ("Discover fields").
//
// Every source type but one used to POST straight at a worker's auxiliary port
// on localhost — thirteen hardcoded http://localhost:<port> calls in
// ui/src/components/Pipeline/schemaDiscovery.ts. That worked in compose and
// nowhere else, so the whole feature was dead in the deployed builder: the same
// shape as #205, #221 and #224, at the widest scale yet.
//
// Reachability is the smaller half. Those bodies carry credentials — Kafka's
// username/password and client key, RabbitMQ's URL and password, the API
// source's auth_value, SFTP's and SAP's whole config object — and the worker
// ports had no authentication at all. Publishing them through an ingress to
// fix reachability would have put a credential-accepting endpoint on the
// internet, which is exactly why #224 declined to do that for the event
// streams.
//
// So discovery goes through this API instead: authenticated, and with the
// tenant taken from the session rather than from the request. The sample-data
// preview (POST /api/v1/connector-sample/{source}) and the converter's Test
// Transform (POST /api/v1/converter-preview) go the same way since #753, and
// the workers' editor endpoints now answer only a request carrying this API's
// WORKER_AUX_TOKEN (pkg/workerauth), so this API is the only way in.
//
// WHAT THIS STILL DOES NOT FIX. The browser continues to hold and send the
// plaintext credential, because discovery runs while a node is being
// configured, often before the connection is saved — there is no connection ID
// to resolve secrets against. Moving credential resolution server-side means
// keying discovery on a saved connection, which is a change to the builder
// flow, not just to transport. This closes the reachability and authentication
// halves and leaves that one deliberately.

// schemaSource is one source type the builder can discover a schema for.
//
// An ALLOWLIST, for the same reason as workerEventSources in
// worker_events_proxy.go: the upstream address is built from these values and
// never from the request. A caller-supplied target would be an SSRF primitive
// pointed at the cluster network — and this endpoint forwards a request body,
// which makes it a considerably more useful one.
type schemaSource struct {
	service string // service name, per docker-compose and the k8s Service
	port    int    // the worker's WORKER_HTTP_PORT
	path    string // the worker's discovery endpoint
}

// Keyed by the node config's `type`, which is what the builder already has in
// hand. TestSchemaSourcesMatchUI pins this table to the UI's switch.
var schemaSources = map[string]schemaSource{
	"database":         {"db-consumer", 9300, "/schema/"},
	"file":             {"file-consumer", 9200, "/sample-data/"},
	"api":              {"api-consumer", 9800, "/sample-data/"},
	"salesforce":       {"salesforce-consumer", 9250, "/schema/"},
	"kafka":            {"kafka-consumer", 9220, "/sample-data/"},
	"rabbitmq":         {"rabbitmq-consumer", 9230, "/sample-data/"},
	"sap_s4hana":       {"sap-s4hana-consumer", 9290, "/sample-data/"},
	"sftp":             {"sftp-consumer", 9210, "/sample-data/"},
	"cloud_storage":    {"cloud-storage-consumer", 9240, "/sample-data/"},
	"sitoo":            {"sitoo-consumer", 9260, "/sample-data/"},
	"business_central": {"business-central-consumer", 9310, "/sample-data/"},
	"visma":            {"visma-consumer", 9320, "/sample-data/"},
	"brightpearl":      {"brightpearl-consumer", 9280, "/sample-data/"},
	// "tenant" is absent on purpose: it already goes through
	// GET /api/v1/sample-data/source, which reads from this platform's own
	// database rather than a worker.
}

// maxDiscoveryBody bounds what is forwarded. Discovery bodies are connector
// config — a few kilobytes with certificates in the largest case.
const maxDiscoveryBody = 256 << 10

// sampleSources is where the builder's "Fetch sample data" goes, per source
// type (#753). The same workers and endpoints as discovery, except where
// discovery has an endpoint of its own: the database and Salesforce workers
// answer /schema/ with column types and /sample-data/ with rows.
// TestSampleSourcesMatchUI pins it to the UI's calls.
var sampleSources = func() map[string]schemaSource {
	out := make(map[string]schemaSource, len(schemaSources))
	for k, v := range schemaSources {
		out[k] = v
	}
	out["database"] = schemaSource{"db-consumer", 9300, "/sample-data/"}
	out["salesforce"] = schemaSource{"salesforce-consumer", 9250, "/sample-data/"}
	return out
}()

// converterPreview is data-converter's Test Transform endpoint. It takes
// mappings and sample data and calls nothing outside the pod. A var so tests
// can point it at a fake.
var converterPreview = schemaSource{"data-converter", 9600, "/preview/"}

// maxPreviewBody bounds the converter preview: the sample is pasted or
// fetched data, larger than a connector config.
const maxPreviewBody = 1 << 20

// maxSampleAnswer bounds a worker's sample-data answer. The file, SFTP and
// cloud-storage workers return up to 256 KB of a file as a JSON string, so
// the answer can be well past maxDiscoveryBody once escaped.
const maxSampleAnswer = 4 << 20

// DiscoverSchema forwards a schema-discovery request to the worker that owns
// that source type.
//
// POST /api/v1/schema-discovery/{source}
func (h *Handler) DiscoverSchema(w http.ResponseWriter, r *http.Request) {
	forwardEditorCall(w, r, schemaSources, maxDiscoveryBody)
}

// ConnectorSample forwards a sample-data request for a draft source node to
// the worker that owns that source type (#753).
//
// POST /api/v1/connector-sample/{source}
func (h *Handler) ConnectorSample(w http.ResponseWriter, r *http.Request) {
	forwardEditorCall(w, r, sampleSources, maxSampleAnswer)
}

// forwardEditorCall checks a draft source config (size, {secret:} placement,
// URL rules), sets tenant_id from the session, and forwards it with the
// internal token to the worker that table names for the {source} path value.
// answerLimit bounds the worker's answer.
func forwardEditorCall(w http.ResponseWriter, r *http.Request, table map[string]schemaSource, answerLimit int64) {
	ctx := r.Context()

	tenantID, err := GetTenantIDFromContext(ctx)
	if err != nil {
		_ = writeError(w, http.StatusBadRequest, "InvalidTenant", err.Error(), nil)
		return
	}

	sourceType := r.PathValue("source")
	src, ok := table[sourceType]
	if !ok {
		_ = writeError(w, http.StatusNotFound, "UnknownSource",
			"no connector preview is available for that source type", nil)
		return
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, maxDiscoveryBody+1))
	if err != nil {
		_ = writeError(w, http.StatusBadRequest, "BadRequest", "could not read the request body", nil)
		return
	}
	if len(raw) > maxDiscoveryBody {
		_ = writeError(w, http.StatusRequestEntityTooLarge, "BodyTooLarge",
			"discovery config is too large", nil)
		return
	}

	body := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil || body == nil {
			_ = writeError(w, http.StatusBadRequest, "BadRequest", "body must be a JSON object", nil)
			return
		}
	}

	// The worker resolves stored secrets for this tenant in the credential
	// settings only and refuses a {secret:} placeholder anywhere else (#853);
	// refused here first, with the same message, which names the setting.
	if err := crypto.CheckBlockSecrets(sourceType, raw); err != nil {
		_ = writeError(w, http.StatusBadRequest, "InvalidConfig", err.Error(), nil)
		return
	}

	// The URL rules a save would apply (safeurl, connectorurl), before the
	// worker dials anything (#753). The worker checks again at dial time.
	if len(body) > 0 {
		if msg := draftURLError("consumer", sourceType, map[string]json.RawMessage{sourceType: editorURLConfig(sourceType, raw)}); msg != "" {
			_ = writeError(w, http.StatusBadRequest, "InvalidConfig", msg, nil)
			return
		}
	}

	// The tenant comes from the session, never from the caller.
	//
	// Several of these calls already sent tenant_id, and the workers use it to
	// resolve stored secrets. A browser could put any workspace's id there.
	// The overwrite is the point of routing through here.
	dropTenantKeys(body)
	body["tenant_id"] = tenantID

	out, err := json.Marshal(body)
	if err != nil {
		_ = writeError(w, http.StatusInternalServerError, "InternalError", err.Error(), nil)
		return
	}

	// Discovery reaches out to the customer's system — a slow SFTP or a cold
	// SAP gateway is normal — so the budget is generous, but bounded: without
	// one a stuck connector would hold a management-api request open forever.
	proxyToWorker(w, r, src, out, "the "+sourceType+" connector", true, answerLimit, 60*time.Second)
}

// ConverterPreview forwards the converter's Test Transform to data-converter
// (#753). The body is mappings, output settings and sample data; nothing in
// it names a host or a secret, so it is passed on as it is.
//
// POST /api/v1/converter-preview
func (h *Handler) ConverterPreview(w http.ResponseWriter, r *http.Request) {
	if _, err := GetTenantIDFromContext(r.Context()); err != nil {
		_ = writeError(w, http.StatusBadRequest, "InvalidTenant", err.Error(), nil)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxPreviewBody+1))
	if err != nil {
		_ = writeError(w, http.StatusBadRequest, "BadRequest", "could not read the request body", nil)
		return
	}
	if len(raw) > maxPreviewBody {
		_ = writeError(w, http.StatusRequestEntityTooLarge, "BodyTooLarge", "preview sample is too large", nil)
		return
	}
	if !json.Valid(raw) {
		_ = writeError(w, http.StatusBadRequest, "BadRequest", "body must be JSON", nil)
		return
	}
	// data-converter's /preview/ is not behind the token: it dials nothing
	// and resolves no secret, so none is sent.
	proxyToWorker(w, r, converterPreview, raw, "the data converter", false, maxPreviewBody, 30*time.Second)
}

// proxyToWorker POSTs body to src and copies the worker's JSON answer back.
// With token set, the call carries WORKER_AUX_TOKEN and is not made without
// one. A worker's token refusal is answered as 502, not passed through: the
// builder treats a 401 as an expired session. An answer over limit is
// refused with 502 rather than cut short, which would hand the builder
// broken JSON under a 200.
func proxyToWorker(w http.ResponseWriter, r *http.Request, src schemaSource, body []byte,
	name string, token bool, limit int64, timeout time.Duration) {
	upstream := fmt.Sprintf(workerAddrTemplate(), src.service, src.port) + src.path
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstream, bytes.NewReader(body))
	if err != nil {
		_ = writeError(w, http.StatusInternalServerError, "BadUpstream", err.Error(), nil)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if token && !workerauth.Set(req) {
		_ = writeError(w, http.StatusServiceUnavailable, "NotConfigured", msgAPITokenUnset, nil)
		return
	}

	resp, err := (&http.Client{Timeout: timeout, CheckRedirect: refuseRedirect}).Do(req)
	if err != nil {
		_ = writeError(w, http.StatusBadGateway, "ConnectorUnreachable", "could not reach "+name, nil)
		return
	}
	defer resp.Body.Close()

	rb, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		_ = writeError(w, http.StatusBadGateway, "ConnectorUnreachable", "could not read the answer from "+name, nil)
		return
	}
	if int64(len(rb)) > limit {
		_ = writeError(w, http.StatusBadGateway, "AnswerTooLarge",
			fmt.Sprintf("the answer from %s is larger than %d KiB", name, limit>>10), nil)
		return
	}
	if token {
		if msg, refused := workerRefusal(resp.StatusCode, rb); refused {
			_ = writeError(w, http.StatusBadGateway, "ConnectorRefused", msg, nil)
			return
		}
	}

	// The worker's own JSON is passed through unchanged: it carries the {ok,
	// data, fields, columns, error} shape the builder already understands, and
	// re-wrapping it here would mean two places to keep in step.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(rb)
}
