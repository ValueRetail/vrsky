package managementapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ValueRetail/vrsky/pkg/connectorurl"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
)

// validateConnectorURLs refuses the Brightpearl, Front Systems, SAP S/4HANA,
// Business Central and Salesforce URLs the connector would refuse (#708,
// #753), with the same rule from pkg/connectorurl. It is the early, visible
// error at start; the connectors check again before every call, and their
// dial check is the one that sees where a host name resolves. It returns nil
// for any other type.
//
// The block is read the way the connector decodes it, with keys in any case
// (foldedBlock): "API_BASE_URL" reaches the connector's api_base_url.
func validateConnectorURLs(node *Node, configType string, raw map[string]json.RawMessage) []string {
	switch configType {
	case "brightpearl", "front_systems", "sap_s4hana", "business_central", "bifrost_catalogue", "retailhero_catalogue_report", "nats", "salesforce":
	default:
		return nil
	}
	service := nodeConfigRules[nodeKind{node.Type, configType}].service
	block, dup, ok := foldedBlock(raw, configType)
	if dup != "" {
		return []string{fmt.Sprintf("node %s (%s): %s is set more than once, in keys that differ only in case (served by %s)",
			node.ID, configType, dup, service)}
	}
	if !ok {
		return nil // no settings: the required-field rule reports it, once
	}
	allowPrivate := safeurl.AllowPrivateFromEnv()
	var err error
	switch configType {
	case "brightpearl":
		// The consumer calls the base URL only when it polls
		// (poll_interval_seconds > 0 and a resource). In webhook mode it
		// publishes what Brightpearl posts and never calls it. The producer
		// calls it on every delivery.
		if node.Type == "consumer" && (intField(block, "poll_interval_seconds") <= 0 || rawString(block, "resource") == "") {
			return nil
		}
		err = connectorurl.Brightpearl(rawString(block, "base_url"), rawString(block, "datacenter"),
			rawString(block, "account_code"), allowPrivate)
	case "front_systems":
		// The consumer only calls base_url to register its webhook, which it
		// does when callback_url and events are set; a webhook-only consumer
		// never calls it. The producer calls it on every delivery.
		if node.Type == "consumer" && (rawString(block, "callback_url") == "" || isEmptyJSON(block[jsonFold("events")])) {
			return nil
		}
		err = connectorurl.FrontSystems(rawString(block, "base_url"), allowPrivate)
	case "sap_s4hana":
		err = connectorurl.SAP(connectorurl.SAPConfig{
			Host:       rawString(block, "host"),
			Service:    rawString(block, "service"),
			APIBaseURL: rawString(block, "api_base_url"),
			TokenURL:   rawString(block, "token_url"),
			AuthType:   rawString(block, "auth_type"),
		}, allowPrivate)
	case "business_central":
		bc := connectorurl.BusinessCentralConfig{
			APIBaseURL:  rawString(block, "api_base_url"),
			TokenURL:    rawString(block, "token_url"),
			AADTenantID: rawString(block, "aad_tenant_id"),
			Environment: rawString(block, "environment"),
		}
		// The source trims these before its check (BCConfig.normalise: a GUID
		// pasted from the Azure portal often ends in a space or newline); the
		// destination does not.
		if node.Type == "consumer" {
			for _, f := range []*string{&bc.APIBaseURL, &bc.TokenURL, &bc.AADTenantID, &bc.Environment} {
				*f = strings.TrimSpace(*f)
			}
		}
		err = connectorurl.BusinessCentral(bc, allowPrivate)
	case "bifrost_catalogue":
		err = connectorurl.BifrostCatalogue(rawString(block, "base_url"), allowPrivate)
	case "retailhero_catalogue_report":
		err = connectorurl.RetailheroCatalogueReport(rawString(block, "url"), allowPrivate)
	case "nats":
		var servers []string
		if json.Unmarshal(block[jsonFold("servers")], &servers) != nil {
			return []string{fmt.Sprintf("node %s (nats): nats.servers must be a list of URLs (served by nats-consumer)", node.ID)}
		}
		err = connectorurl.NATS(servers, allowPrivate)
	case "salesforce":
		// Both Salesforce connectors send the tenant's OAuth bearer token to
		// instance_url, and the source's editor endpoints relay what it
		// answers (#753).
		err = connectorurl.Salesforce(rawString(block, "instance_url"), allowPrivate)
	}
	if err == nil {
		return nil
	}
	return []string{fmt.Sprintf("node %s (%s): %s.%s (served by %s)",
		node.ID, configType, configType, err, service)}
}

// foldedBlock returns the configType settings block of raw with every key
// under its jsonFold form, the way encoding/json matches a struct field: a
// connector decodes its block into a struct, so "API_BASE_URL" or
// "Instance_URL" reach the same field as the lower-case key, and so does a
// block named "SALESFORCE". Read it with rawString and intField, or index it
// with jsonFold(name).
//
// dup names a key spelled more than once (or a block named more than once),
// in forms that differ only in case. The connector takes whichever comes last
// in the document, which a map cannot tell, so the caller refuses it. ok is
// false when there is no block, or it is empty or not an object.
func foldedBlock(raw map[string]json.RawMessage, configType string) (block map[string]json.RawMessage, dup string, ok bool) {
	blockRaw, dup := foldedValue(raw, configType)
	if dup != "" {
		return nil, configType, false
	}
	var orig map[string]json.RawMessage
	if isEmptyJSON(blockRaw) || json.Unmarshal(blockRaw, &orig) != nil {
		return nil, "", false
	}
	block = make(map[string]json.RawMessage, len(orig))
	for k, v := range orig {
		f := jsonFold(k)
		if _, seen := block[f]; seen {
			return nil, configType + "." + strings.ToLower(k), false
		}
		block[f] = v
	}
	return block, "", true
}

// foldedValue returns the value of the one key in raw that encoding/json
// would read as name, or the name in dup when more than one key would.
func foldedValue(raw map[string]json.RawMessage, name string) (v json.RawMessage, dup string) {
	want := jsonFold(name)
	n := 0
	for k, val := range raw {
		if jsonFold(k) == want {
			v = val
			n++
		}
	}
	if n > 1 {
		return nil, name
	}
	return v, ""
}

// jsonFold is encoding/json's key folding (foldName in encoding/json's
// fold.go): ASCII letters to upper case and every other rune to the smallest
// rune of its case-folding orbit. Two keys with the same jsonFold decode into
// the same struct field; strings.EqualFold agrees with it.
func jsonFold(s string) string {
	var b bytes.Buffer
	for _, r := range s {
		if r < utf8.RuneSelf {
			if 'a' <= r && r <= 'z' {
				r -= 'a' - 'A'
			}
			b.WriteRune(r)
			continue
		}
		for {
			r2 := unicode.SimpleFold(r)
			if r2 <= r {
				r = r2
				break
			}
			r = r2
		}
		b.WriteRune(r)
	}
	return b.String()
}

// rawString reads a string field of a foldedBlock as the connector gets it,
// without trimming: the SAP connectors refuse " host", so this must not
// accept it. Where a connector trims (the Business Central source), the
// caller trims.
func rawString(block map[string]json.RawMessage, key string) string {
	var s string
	if v, ok := block[jsonFold(key)]; !ok || json.Unmarshal(v, &s) != nil {
		return ""
	}
	return s
}

// intField reads an integer field of a foldedBlock; anything else counts as 0.
func intField(block map[string]json.RawMessage, key string) int {
	var n int
	if v, ok := block[jsonFold(key)]; !ok || json.Unmarshal(v, &n) != nil {
		return 0
	}
	return n
}
