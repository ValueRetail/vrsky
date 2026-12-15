package managementapi

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/noderoute"
	"github.com/ValueRetail/vrsky/pkg/objectstore"
	"github.com/ValueRetail/vrsky/pkg/onenode"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
)

// Node config validation for the graph model (#212).
//
// A pipeline node carries a `type` naming the connector kind ("http", "file",
// "sitoo", …) plus a block of settings keyed by that type. At runtime a standing
// connector service claims the node by matching exactly those two things — for
// example http-producer runs
//
//	if nodeConfig.Type != "http" || nodeConfig.HTTP.URL == "" { continue }
//
// and skips the node otherwise. Silently. A connection whose destination has no
// URL therefore saves, deploys, reports "running", and delivers nothing, with no
// error anywhere. That is the same failure shape as #205, one node at a time.
//
// So the rules below mirror each connector's own claim condition: if the service
// would skip the node, we reject it at create/update, where the user can still
// fix it. They deliberately do NOT try to validate semantics the connector
// itself tolerates (a reachable URL, valid credentials) — those fail loudly at
// runtime with a real error, which is a different and much less costly problem.
//
// Keep this table in step with the two connector dropdowns in
// ui/src/components/Pipeline/PropertyEditor.tsx. TestNodeConfigRulesCoverUI
// fails when they drift.

// nodeKind identifies a rule: the coarse node type plus the connector kind named
// by the node config's `type` field.
type nodeKind struct {
	node   string // "consumer" | "producer"
	config string // node.Config "type"
}

// nodeConfigRule is what one connector requires before it will serve a node.
type nodeConfigRule struct {
	// service is the standing service that runs this node kind, named in error
	// messages so an operator knows which logs to read.
	service string
	// requires are dotted paths within the node config that must be present and
	// non-empty, each with the reason it matters.
	requires []configRequirement
}

type configRequirement struct {
	path   string // e.g. "http.url"
	reason string
}

// blockRequired is the common case: the connector checks that the type's config
// block is present, so an absent block means it never claims the node.
func blockRequired(block string) []configRequirement {
	return []configRequirement{{
		path:   block,
		reason: fmt.Sprintf("the %s settings block is missing, so the connector will not claim this node", block),
	}}
}

// nodeConfigRules maps (node type, config type) to the connector's requirements.
//
// Each entry's `requires` mirrors the claim condition in the named service's
// source. When you change one, change the other.
var nodeConfigRules = map[nodeKind]nodeConfigRule{
	// --- generic sources -----------------------------------------------------
	{"consumer", "file"}: {"file-consumer", []configRequirement{{
		"file.path", "the directory to watch is required (e.g. /data/input)",
	}}},
	{"consumer", "http"}:          {"webhook-consumer", nil}, // listens; no required settings
	{"consumer", "api"}:           {"api-consumer", blockRequired("api")},
	{"consumer", "database"}:      {"db-consumer", blockRequired("database")},
	{"consumer", "cloud_storage"}: {"cloud-storage-consumer", blockRequired("cloud_storage")},
	{"consumer", "sftp"}:          {"sftp-consumer", blockRequired("sftp")},
	{"consumer", "kafka"}:         {"kafka-consumer", blockRequired("kafka")},
	{"consumer", "rabbitmq"}:      {"rabbitmq-consumer", blockRequired("rabbitmq")},
	{"consumer", "salesforce"}:    {"salesforce-consumer", blockRequired("salesforce")},
	{"consumer", "tenant"}: {"tenant-consumer", []configRequirement{{
		"tenant.source_connection_id", "the source connection to mirror is required",
	}}},
	// External JetStream (#814). The server URLs are also checked by
	// validateConnectorURLs (connectorurl.NATS), like the connector does.
	{"consumer", "nats"}: {"nats-consumer", []configRequirement{
		{"nats.servers", "the NATS server URL is required (tls://host:4222)"},
		{"nats.stream", "the JetStream stream to read is required"},
		{"nats.durable", "the durable consumer name is required"},
	}},
	// Published into VRSky: an outside publisher (Bifrost Basket, Bifrost ADR
	// 0002) writes finished envelopes into VRSKY_DATA on
	// vrsky.data.<tenant>.pipeline.<connection id> itself. No service claims
	// the node and nothing is launched at start; data-filter, data-converter
	// and the producers take the messages from there, as they take any
	// consumer's. Hence no service and no settings. TestNodeConfigRulesAreDeployed
	// skips a rule without a service.
	{"consumer", "direct"}: {"", nil},

	// --- generic destinations ------------------------------------------------
	{"producer", "http"}: {"http-producer", []configRequirement{{
		"http.url", "the destination URL is required — without it the producer skips this node and nothing is delivered",
	}}},
	// file.path may be empty: file-producer falls back to its mounted default
	// output dir. Its *format* is checked by validateFileProducerPath (#142).
	{"producer", "file"}: {"file-producer", nil},
	// Remote agents (#266): one gateway service serves both directions. These
	// check presence only; that the agent belongs to this workspace and has
	// the named folder in the right mode is checked at start — early in
	// StartConnection, and authoritatively in the gateway.
	{"consumer", "remote_agent"}: {"remote-agent", []configRequirement{
		{"remote_agent.directory", "choose the folder on the agent to watch"},
	}},
	{"producer", "remote_agent"}: {"remote-agent", []configRequirement{
		{"remote_agent.directory", "choose the folder on the agent to write into"},
	}},
	{"producer", "database"}: {"db-producer", []configRequirement{{
		"database.host", "the target database host is required",
	}}},
	{"producer", "cloud_storage"}: {"cloud-storage-producer", blockRequired("cloud_storage")},
	{"producer", "sftp"}:          {"sftp-producer", blockRequired("sftp")},
	{"producer", "kafka"}:         {"kafka-producer", blockRequired("kafka")},
	{"producer", "rabbitmq"}:      {"rabbitmq-producer", blockRequired("rabbitmq")},
	{"producer", "salesforce"}: {"salesforce-producer", []configRequirement{{
		"salesforce.object", "the Salesforce object to write is required",
	}}},

	// --- retail / ERP, both directions ---------------------------------------
	{"consumer", "sitoo"}:            {"sitoo-consumer", blockRequired("sitoo")},
	{"producer", "sitoo"}:            {"sitoo-producer", blockRequired("sitoo")},
	{"consumer", "front_systems"}:    {"front-systems-consumer", blockRequired("front_systems")},
	{"producer", "front_systems"}:    {"front-systems-producer", blockRequired("front_systems")},
	{"consumer", "business_central"}: {"business-central-consumer", blockRequired("business_central")},
	{"producer", "business_central"}: {"business-central-producer", blockRequired("business_central")},
	{"consumer", "visma"}:            {"visma-consumer", blockRequired("visma")},
	{"producer", "visma"}:            {"visma-producer", blockRequired("visma")},
	{"consumer", "brightpearl"}:      {"brightpearl-consumer", blockRequired("brightpearl")},
	{"producer", "brightpearl"}:      {"brightpearl-producer", blockRequired("brightpearl")},
	{"consumer", "sap_s4hana"}:       {"sap-s4hana-consumer", blockRequired("sap_s4hana")},
	{"producer", "sap_s4hana"}:       {"sap-s4hana-producer", blockRequired("sap_s4hana")},

	// Bifrost catalogue-api, destination only (#815). The token is only ever a
	// stored secret; the connector refuses one inline.
	{"producer", "bifrost_catalogue"}: {"bifrost-catalogue-producer", []configRequirement{
		{"bifrost_catalogue.base_url", "the origin of Bifrost's catalogue-api is required"},
		{"bifrost_catalogue.token_secret_id", "the tenant token must be stored as a secret"},
	}},
	// Bifrost's catalogue reports to Retailhero (#898), served by the same
	// worker. The token is only ever a stored secret.
	{"producer", "retailhero_catalogue_report"}: {"bifrost-catalogue-producer", []configRequirement{
		{"retailhero_catalogue_report.url", "Retailhero's catalogue report intake URL is required"},
		{"retailhero_catalogue_report.token_secret_id", "the Retailhero credential must be stored as a secret"},
		{"retailhero_catalogue_report.store_id", "the Retailhero store id this Bifrost catalogue serves is required"},
	}},
}

// ValidateNodeConfigs checks that every node is configured completely enough
// for a standing connector service to claim it.
//
// This runs when a connection is STARTED, not when it is saved. ValidateDAG
// (topology) runs on both, and a pipeline being built on the canvas is
// legitimately incomplete — nodes exist before their type is chosen. Start is
// the moment the promise is made: from here the connection reports "running",
// so from here it must actually be able to run.
//
// Returns a *DAGValidationError listing every problem, so the user fixes the
// whole pipeline in one pass rather than one node per attempt.
func (v *Validator) ValidateNodeConfigs(conn *Connection) error {
	if conn == nil {
		return &BadRequestError{Message: "connection cannot be nil"}
	}

	var errors []string
	for _, node := range conn.Nodes {
		if node == nil {
			continue
		}
		switch node.Type {
		case "consumer", "producer":
			errors = append(errors, validateEdgeNodeConfig(node)...)
			errors = append(errors, v.validateWebhookClientCA(node)...)
		case "filter", "converter":
			errors = append(errors, validateTransformNodeConfig(node)...)
		}
	}
	errors = append(errors, validateOneSource(conn.Nodes)...)
	errors = append(errors, validateOneVendorNode(conn.Nodes)...)
	errors = append(errors, validateVendorBranches(conn)...)

	if len(errors) > 0 {
		return &DAGValidationError{Errors: errors}
	}
	return nil
}

// validateOneVendorNode refuses a pipeline with two destination nodes of a
// kind whose worker writes to one node only (pkg/onenode, #945). Before, the
// second node got nothing and nobody was told; the worker now dead-letters
// such a pipeline's messages, and this tells the user at start. Not on save:
// a canvas mid-edit may hold both while one is being changed.
func validateOneVendorNode(nodes []*Node) []string {
	byKind := map[string][]string{}
	var kinds []string
	for _, node := range nodes {
		if node == nil || node.Type != "producer" {
			continue
		}
		var raw map[string]json.RawMessage
		if json.Unmarshal(node.Config, &raw) != nil {
			continue
		}
		kind := stringField(raw, "type")
		if !onenode.Only(kind) {
			continue
		}
		if _, seen := byKind[kind]; !seen {
			kinds = append(kinds, kind)
		}
		byKind[kind] = append(byKind[kind], node.ID)
	}
	var errs []string
	for _, kind := range kinds {
		if ids := byKind[kind]; len(ids) > 1 {
			errs = append(errs, onenode.Reason(kind, ids))
		}
	}
	return errs
}

// validateVendorBranches refuses a destination node of a one-node kind that
// is fed through more than one branch: two incoming edges, or a converter or
// filter above it with two (#967). Converters and filters take a copy from
// every incoming edge, so the vendor would get a record once per branch; the
// worker dead-letters such copies, and this tells the user at start. Two
// sources straight into the node are one branch. Not on save, like
// validateOneVendorNode.
func validateVendorBranches(conn *Connection) []string {
	var edges []noderoute.Edge
	for _, e := range conn.Edges {
		if e != nil {
			edges = append(edges, noderoute.Edge{Source: e.Source, Target: e.Target})
		}
	}
	var sources []string
	for _, n := range conn.Nodes {
		if n != nil && n.Type == "consumer" {
			sources = append(sources, n.ID)
		}
	}
	g := noderoute.NewGraph(edges, sources)
	var errs []string
	for _, node := range conn.Nodes {
		if node == nil || node.Type != "producer" {
			continue
		}
		var raw map[string]json.RawMessage
		if json.Unmarshal(node.Config, &raw) != nil {
			continue
		}
		kind := stringField(raw, "type")
		if !onenode.Only(kind) {
			continue
		}
		merges := g.Merges(node.ID)
		if len(merges) == 0 {
			continue
		}
		feeders := make(map[string][]string, len(merges))
		for _, m := range merges {
			feeders[m] = g.Feeders(m)
		}
		errs = append(errs, onenode.MergedReason(kind, node.ID, merges, feeders))
	}
	return errs
}

// validateEdgeNodeConfig checks one consumer/producer node against the rule for
// its connector kind, returning error strings (empty when the node is fine).
//
// Unparseable config is not reported here: the node config is stored as opaque
// JSON and a malformed document is caught upstream when the connection is
// unmarshalled.
func validateEdgeNodeConfig(node *Node) []string {
	var raw map[string]json.RawMessage
	if len(node.Config) == 0 || json.Unmarshal(node.Config, &raw) != nil {
		return []string{fmt.Sprintf("node %s: no configuration — pick a %s type and fill in its settings",
			node.ID, sourceOrDestination(node.Type))}
	}

	configType := stringField(raw, "type")
	if configType == "" {
		return []string{fmt.Sprintf("node %s: no %s type selected (choose one of: %s)",
			node.ID, sourceOrDestination(node.Type), strings.Join(knownConfigTypes(node.Type), ", "))}
	}

	rule, ok := nodeConfigRules[nodeKind{node.Type, configType}]
	if !ok {
		// No standing service claims this kind, so the connection would start
		// and do nothing — the #205 failure, caught at save time.
		return []string{fmt.Sprintf("node %s: %q is not a valid %s type (choose one of: %s)",
			node.ID, configType, sourceOrDestination(node.Type), strings.Join(knownConfigTypes(node.Type), ", "))}
	}

	var errs []string
	for _, req := range rule.requires {
		if !hasNonEmpty(raw, req.path) {
			errs = append(errs, fmt.Sprintf("node %s (%s): %s is required — %s (served by %s)",
				node.ID, configType, req.path, req.reason, rule.service))
		}
	}
	if configType == "remote_agent" {
		errs = append(errs, validateRemoteAgentTarget(node, raw)...)
	}
	if configType == "cloud_storage" && node.Type == "consumer" {
		errs = append(errs, validateCloudStorageConsumer(node, raw)...)
	}
	if configType == "nats" && node.Type == "consumer" {
		errs = append(errs, validateNATSConsumer(node, raw)...)
	}
	if configType == "sitoo" {
		errs = append(errs, validateSitooBaseURL(node, raw)...)
	}
	if configType == "visma" {
		errs = append(errs, validateVismaURLs(node, raw)...)
	}
	errs = append(errs, validateConnectorURLs(node, configType, raw)...)
	if configType == "api" && node.Type == "consumer" {
		errs = append(errs, validateAPIConsumerURLs(node, raw)...)
	}
	if configType == "http" && node.Type == "producer" {
		errs = append(errs, validateHTTPProducerURL(node, raw)...)
		errs = append(errs, validateHTTPProducerBearer(node, raw)...)
	}
	errs = append(errs, validateSecretPlaceholders(node)...)
	return errs
}

// validateSecretPlaceholders refuses a {secret:<uuid>} placeholder anywhere
// but the node type's credential settings (#853). The connector would refuse
// it too; before, it expanded it, and a setting the connector quotes in an
// error ("auth_type %q is not …") gave the secret's value back to anyone who
// may edit the pipeline. crypto keeps the one list of credential settings;
// the message names the setting, never a value. A stray <field>_secret_id is
// not refused: the connectors drop it unresolved.
//
// Runs on save (ValidateDAG) and on start, and on consumer and producer
// nodes only: no other node has its secrets resolved.
func validateSecretPlaceholders(node *Node) []string {
	if node == nil || (node.Type != "consumer" && node.Type != "producer") || !json.Valid(node.Config) {
		return nil
	}
	if err := crypto.CheckNodeSecrets(node.Config); err != nil {
		return []string{fmt.Sprintf("node %s: %v", node.ID, err)}
	}
	return nil
}

// validateAPIConsumerURLs refuses a base_url or endpoint the API consumer would
// not call (#639): not an absolute http(s) URL, or a literal private address.
// It builds each URL the way the consumer does (safeurl.EndpointURL, with the
// "/" endpoint when none is set). http is fine, since public APIs use it; a
// hostname that resolves to a private address is refused by the consumer's
// dial, which this cannot see.
func validateAPIConsumerURLs(node *Node, raw map[string]json.RawMessage) []string {
	var block struct {
		BaseURL   string `json:"base_url"`
		Endpoints []struct {
			Path   string `json:"path"`
			Params string `json:"params"`
		} `json:"endpoints"`
	}
	// Decoded into a struct, as the consumer does, so its keys match in any
	// case; the block's own key is found the same way.
	apiRaw, dup := foldedValue(raw, "api")
	if dup != "" {
		return []string{fmt.Sprintf("node %s (api): api is set more than once, in keys that differ only in case (served by api-consumer)", node.ID)}
	}
	if json.Unmarshal(apiRaw, &block) != nil {
		return nil
	}
	if len(block.Endpoints) == 0 {
		block.Endpoints = append(block.Endpoints, struct {
			Path   string `json:"path"`
			Params string `json:"params"`
		}{Path: "/"})
	}
	allowPrivate := safeurl.AllowPrivateFromEnv()
	var errs []string
	seen := map[string]bool{}
	for _, ep := range block.Endpoints {
		err := safeurl.CheckRequestURL(safeurl.EndpointURL(block.BaseURL, ep.Path, ep.Params), allowPrivate)
		if err == nil || seen[err.Error()] {
			continue
		}
		seen[err.Error()] = true
		errs = append(errs, fmt.Sprintf("node %s (api): %s (served by api-consumer)", node.ID, err))
	}
	return errs
}

// validateHTTPProducerURL refuses an http.url the HTTP producer would not call
// (#660): not an absolute http(s) URL, or a literal private address. Same check
// and same wording as the API consumer; a hostname that resolves to a private
// address is refused by the producer's dial, which this cannot see. A missing
// url is reported by the required-field rule, not here.
func validateHTTPProducerURL(node *Node, raw map[string]json.RawMessage) []string {
	block, dup, _ := foldedBlock(raw, "http")
	if dup != "" {
		return []string{fmt.Sprintf("node %s (http): %s is set more than once, in keys that differ only in case (served by http-producer)", node.ID, dup)}
	}
	u := strings.TrimSpace(rawString(block, "url"))
	if u == "" {
		return nil
	}
	if err := safeurl.CheckRequestURL(u, safeurl.AllowPrivateFromEnv()); err != nil {
		return []string{fmt.Sprintf("node %s (http): %s (served by http-producer)", node.ID, err)}
	}
	return nil
}

// validateHTTPProducerBearer is the start-time form of the producer's own
// refusal (#850): a bearer token written into the node (http.token) instead of
// stored as a secret, and auth_type "bearer" without http.token_secret_id. The
// editor mints http.token into the vault on deploy, so a plaintext token here
// came in some other way. The error names the setting, never its value.
//
// It decodes the node into a struct, as the producer does: encoding/json
// matches keys without regard to case, so "Token" or "Auth_Type" must be
// caught here too.
func validateHTTPProducerBearer(node *Node, _ map[string]json.RawMessage) []string {
	var c struct {
		HTTP struct {
			AuthType      string `json:"auth_type"`
			Token         string `json:"token"`
			TokenSecretID string `json:"token_secret_id"`
		} `json:"http"`
	}
	// A type error (a number where a string belongs) still fills the other
	// fields, so the checks run anyway; the producer reads it the same way.
	_ = json.Unmarshal(node.Config, &c)
	var errs []string
	if strings.TrimSpace(c.HTTP.Token) != "" {
		errs = append(errs, fmt.Sprintf("node %s (http): http.token is written into the node; store the bearer token as a secret (http.token_secret_id) (served by http-producer)", node.ID))
	}
	// auth_type is compared as stored: the producer does not trim it either.
	if c.HTTP.AuthType == "bearer" && strings.TrimSpace(c.HTTP.TokenSecretID) == "" {
		errs = append(errs, fmt.Sprintf("node %s (http): auth_type is bearer but http.token_secret_id is missing; store the bearer token as a secret (served by http-producer)", node.ID))
	}
	return errs
}

// validateSitooBaseURL refuses a base_url the Sitoo connectors would not call
// (#616): not https, userinfo, a query, or a literal private address. It is the
// early, visible error; the connectors enforce it again at dial time, which is
// the check that sees where a hostname resolves. Unset means the default.
func validateSitooBaseURL(node *Node, raw map[string]json.RawMessage) []string {
	block, dup, _ := foldedBlock(raw, "sitoo")
	if dup != "" {
		return []string{fmt.Sprintf("node %s (sitoo): %s is set more than once, in keys that differ only in case (served by %s)", node.ID, dup, nodeConfigRules[nodeKind{node.Type, "sitoo"}].service)}
	}
	baseURL := strings.TrimSpace(rawString(block, "base_url"))
	if baseURL == "" {
		return nil
	}
	if err := safeurl.CheckBaseURL(baseURL, safeurl.AllowPrivateFromEnv()); err != nil {
		return []string{fmt.Sprintf("node %s (sitoo): sitoo.%s (served by %s)", node.ID, err, nodeConfigRules[nodeKind{node.Type, "sitoo"}].service)}
	}
	return nil
}

// validateCloudStorageConsumer refuses the after_action=move settings the
// cloud-storage consumer would refuse at start (#724): without move_prefix, or
// with a move_prefix inside what prefix lists in poll mode (#567). Without
// this the connection would report "running" and ingest nothing. The overlap
// rule is the consumer's own (objectstore.MoveInsideListing). Event mode is
// not refused for an overlap, as in the consumer: a moved object that comes
// back is published once more, not lost (#594).
func validateCloudStorageConsumer(node *Node, raw map[string]json.RawMessage) []string {
	var block struct {
		Mode        string `json:"mode"`
		Prefix      string `json:"prefix"`
		AfterAction string `json:"after_action"`
		MovePrefix  string `json:"move_prefix"`
	}
	if json.Unmarshal(raw["cloud_storage"], &block) != nil || block.AfterAction != "move" {
		return nil
	}
	svc := nodeConfigRules[nodeKind{node.Type, "cloud_storage"}].service
	if block.MovePrefix == "" {
		return []string{fmt.Sprintf("node %s (cloud_storage): cloud_storage.move_prefix is required when after_action is move — the consumer refuses to start without it (served by %s)", node.ID, svc)}
	}
	if block.Mode == "event" {
		return nil
	}
	if err := objectstore.MoveInsideListing(block.Prefix, block.MovePrefix); err != nil {
		return []string{fmt.Sprintf("node %s (cloud_storage): cloud_storage.%v (served by %s)", node.ID, err, svc)}
	}
	return nil
}

// natsCredentialRefs maps each NATS auth_type to the stored secret it needs.
// The connector reads the credential only from that reference.
var natsCredentialRefs = map[string]string{
	"none":          "",
	"user_password": "password_secret_id",
	"creds":         "creds_secret_id",
	"nkey":          "nkey_seed_secret_id",
}

// validateNATSConsumer refuses what the nats-consumer would refuse at start
// before it dials (#814): an unknown auth_type, a credential auth type
// without its stored secret, a credential stored in plaintext, and an
// api_prefix or inbox_prefix that is not a plain subject, and a batch_size
// or max_wait_seconds out of the connector's range. Messages name the field,
// never a value.
//
// The connector reads the block into a struct, and encoding/json matches keys
// without regard to case: "NKEY_SEED" is the seed there and "Auth_Type" the
// auth type, so they are read that way here too (foldedStrings). A plaintext
// credential is refused under any spelling. auth_type or username spelled two
// ways is refused: which spelling the connector reads depends on the order
// the keys reach it, which this check cannot know. The *_secret_id references
// are read by their exact key, the way the editor writes them. crypto
// resolves only the lowercase _secret_id suffix, on a credential name in any
// case ("Password_secret_id"); that spelling fails the required check here,
// which errs on the strict side.
func validateNATSConsumer(node *Node, raw map[string]json.RawMessage) []string {
	var block map[string]json.RawMessage
	if json.Unmarshal(raw["nats"], &block) != nil {
		return nil
	}
	svc := nodeConfigRules[nodeKind{node.Type, "nats"}].service
	var errs []string
	for _, field := range []string{"password", "creds", "nkey_seed"} {
		vals, _ := foldedStrings(block, field)
		// Untrimmed, like the connector's own check: whitespace alone is
		// still a value written into the node.
		if slices.ContainsFunc(vals, func(v string) bool { return v != "" }) {
			errs = append(errs, fmt.Sprintf("node %s (nats): nats.%s is stored in plaintext; store it as a secret (%s_secret_id) (served by %s)", node.ID, field, field, svc))
		}
	}
	for _, field := range []string{"auth_type", "username"} {
		if _, keys := foldedStrings(block, field); keys > 1 {
			errs = append(errs, fmt.Sprintf("node %s (nats): nats.%s is set more than once, in keys that differ only in case (served by %s)", node.ID, field, svc))
		}
	}
	authType := firstFolded(block, "auth_type")
	if authType == "" {
		authType = "none"
	}
	ref, known := natsCredentialRefs[authType]
	switch {
	case !known:
		errs = append(errs, fmt.Sprintf("node %s (nats): nats.auth_type must be one of none, creds, user_password, nkey (served by %s)", node.ID, svc))
	case ref != "" && stringField(block, ref) == "":
		errs = append(errs, fmt.Sprintf("node %s (nats): nats.%s is required for auth_type %s (served by %s)", node.ID, ref, authType, svc))
	}
	if authType == "user_password" && firstFolded(block, "username") == "" {
		errs = append(errs, fmt.Sprintf("node %s (nats): nats.username is required for auth_type user_password (served by %s)", node.ID, svc))
	}
	for _, field := range []string{"api_prefix", "inbox_prefix"} {
		p := strings.TrimSuffix(stringField(block, field), ".")
		if p == "" {
			continue
		}
		bad := len(p) > 255 || strings.ContainsAny(p, " \t\r\n*>")
		for _, tok := range strings.Split(p, ".") {
			bad = bad || tok == ""
		}
		if bad {
			errs = append(errs, fmt.Sprintf("node %s (nats): nats.%s must be a subject without spaces, wildcards or empty tokens, at most 255 characters (served by %s)", node.ID, field, svc))
		}
	}
	// The connector's limits (nats-consumer config.go). Absent or 0 means
	// the default; a fraction would not even parse there.
	for _, lim := range []struct {
		field string
		max   float64
	}{{"batch_size", 256}, {"max_wait_seconds", 30}} {
		v, ok := block[lim.field]
		if !ok || isEmptyJSON(v) {
			continue
		}
		var n float64
		if json.Unmarshal(v, &n) != nil || n != math.Trunc(n) || n < 0 || n > lim.max {
			errs = append(errs, fmt.Sprintf("node %s (nats): nats.%s must be a whole number from 1 to %d (served by %s)", node.ID, lim.field, int(lim.max), svc))
		}
	}
	return errs
}

// validateRemoteAgentTarget: a remote_agent node names either one agent
// (agent_id) or a group (target "group" + group), never neither.
func validateRemoteAgentTarget(node *Node, raw map[string]json.RawMessage) []string {
	var ra map[string]json.RawMessage
	_ = json.Unmarshal(raw["remote_agent"], &ra)
	target := stringField(ra, "target")
	hasAgent, hasGroup := hasNonEmpty(ra, "agent_id"), hasNonEmpty(ra, "group")
	switch {
	case target == "group" && !hasGroup:
		return []string{fmt.Sprintf("node %s (remote_agent): remote_agent.group is required — choose the group of agents (served by remote-agent)", node.ID)}
	case target != "group" && !hasAgent:
		return []string{fmt.Sprintf("node %s (remote_agent): remote_agent.agent_id is required — choose the remote agent, or set target to \"group\" and choose a group (served by remote-agent)", node.ID)}
	}
	return nil
}

// validateTransformNodeConfig checks filter/converter nodes for input-format
// settings that would fail at parse time. XML is the only format with no
// inherent record shape, so pkg/records rejects it without a record path
// (ADR 0003) — every message would error rather than flow.
func validateTransformNodeConfig(node *Node) []string {
	var nc struct {
		InputFormat        string `json:"input_format"`
		InputXmlRecordPath string `json:"input_xml_record_path"`
	}
	if len(node.Config) == 0 || json.Unmarshal(node.Config, &nc) != nil {
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(nc.InputFormat), "xml") {
		return nil
	}
	if strings.TrimSpace(nc.InputXmlRecordPath) == "" {
		return []string{fmt.Sprintf(
			"node %s: XML input requires input_xml_record_path (e.g. \"Orders.Order\") — XML has no inherent record shape, so parsing fails without it",
			node.ID)}
	}
	return nil
}

// sourceOrDestination renders a node type in the UI's vocabulary, so an error
// message matches the label the user actually clicked.
func sourceOrDestination(nodeType string) string {
	if nodeType == "producer" {
		return "destination"
	}
	return "source"
}

// knownConfigTypes lists the connector kinds valid for a node type, sorted so
// error messages are stable.
func knownConfigTypes(nodeType string) []string {
	var out []string
	for k := range nodeConfigRules {
		if k.node == nodeType {
			out = append(out, k.config)
		}
	}
	sort.Strings(out)
	return out
}

// stringField reads a top-level string field from a raw config object.
func stringField(raw map[string]json.RawMessage, key string) string {
	v, ok := raw[key]
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(v, &s) != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

// foldedStrings returns, untrimmed, the string value of every key in raw that
// encoding/json would decode into a struct field tagged name: the key itself
// and any spelling that differs only in case (strings.EqualFold is the rule
// encoding/json applies). keys counts the matching keys, string-valued or not.
func foldedStrings(raw map[string]json.RawMessage, name string) (vals []string, keys int) {
	for k, v := range raw {
		if !strings.EqualFold(k, name) {
			continue
		}
		keys++
		var s string
		if json.Unmarshal(v, &s) == nil {
			vals = append(vals, s)
		}
	}
	return vals, keys
}

// firstFolded is the trimmed string value of a key spelled like name in any
// case, or "" when there is none. With two spellings it returns either; a
// caller that cares refuses that first (foldedStrings).
func firstFolded(raw map[string]json.RawMessage, name string) string {
	vals, _ := foldedStrings(raw, name)
	if len(vals) == 0 {
		return ""
	}
	return strings.TrimSpace(vals[0])
}

// hasNonEmpty reports whether a dotted path within the config resolves to a
// present, non-empty value. A path of one segment ("kafka") tests for the block
// itself; deeper paths ("http.url") test a field inside it.
//
// "Empty" means JSON null, "", {}, or [] — the states a connector treats as
// absent. Numbers and booleans always count as present.
func hasNonEmpty(raw map[string]json.RawMessage, path string) bool {
	segments := strings.Split(path, ".")
	cur := raw
	for i, seg := range segments {
		v, ok := cur[seg]
		if !ok {
			return false
		}
		if i == len(segments)-1 {
			return !isEmptyJSON(v)
		}
		var next map[string]json.RawMessage
		if json.Unmarshal(v, &next) != nil {
			return false // an intermediate segment isn't an object
		}
		cur = next
	}
	return false
}

// isEmptyJSON reports whether a raw value is one of the "not set" shapes.
func isEmptyJSON(v json.RawMessage) bool {
	s := strings.TrimSpace(string(v))
	switch s {
	case "", "null", `""`, "{}", "[]":
		return true
	}
	return false
}
