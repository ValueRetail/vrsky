package managementapi

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// Brightpearl, Front Systems, SAP S/4HANA and Business Central send a
// credential to URLs from tenant config. Their connectors refuse a bad one;
// these tests check the management API refuses it too, with the same rule
// (pkg/connectorurl), when the connection is started (#708).

const urlSecret = "hunter2" // in userinfo and queries below; no error may quote it

// nodeCfg builds a node config of the given type with block as its settings.
func nodeCfg(t *testing.T, typ string, block map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"type": typ, typ: block})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// startOn validates a pipeline with cfg as its consumer or its producer.
func startOn(side, cfg string) error {
	if side == "consumer" {
		return NewValidator().ValidateNodeConfigs(pipeline(cfg, okHTTPDest))
	}
	return NewValidator().ValidateNodeConfigs(pipeline(okFileSource, cfg))
}

type connectorURLCase struct {
	name    string
	block   map[string]any
	sides   []string // default: both
	wantErr string   // substring; empty = accepted
}

func runConnectorURLCases(t *testing.T, typ string, tests []connectorURLCase) {
	t.Helper()
	for _, tt := range tests {
		sides := tt.sides
		if len(sides) == 0 {
			sides = []string{"consumer", "producer"}
		}
		for _, side := range sides {
			t.Run(side+"/"+tt.name, func(t *testing.T) {
				err := startOn(side, nodeCfg(t, typ, tt.block))
				switch {
				case tt.wantErr == "" && err != nil:
					t.Fatalf("unexpected error: %v", err)
				case tt.wantErr != "" && err == nil:
					t.Fatalf("expected an error containing %q", tt.wantErr)
				case tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr):
					t.Fatalf("error %q does not contain %q", err, tt.wantErr)
				}
				if err != nil && strings.Contains(err.Error(), urlSecret) {
					t.Fatalf("error %q quotes the secret", err)
				}
			})
		}
	}
}

func TestValidateNodeConfigs_BrightpearlURLs(t *testing.T) {
	// A polling consumer (and every producer) calls the base URL; a
	// webhook-only consumer never does, so it is not checked.
	bp := func(kv ...string) map[string]any {
		m := map[string]any{"app_ref": "acme_vrsky", "staff_token_secret_id": "s1", "resource": "/order-service/order", "poll_interval_seconds": 300}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	runConnectorURLCases(t, "brightpearl", []connectorURLCase{
		{name: "derived from datacenter and account code", block: bp("datacenter", "eu1", "account_code", "acme")},
		{name: "public base_url override", block: bp("base_url", "https://euw1.brightpearlconnect.com/public-api/acme")},

		{name: "base_url over http", block: bp("base_url", "http://euw1.brightpearlconnect.com/public-api/acme"), wantErr: "brightpearl.base_url"},
		{name: "base_url loopback", block: bp("base_url", "https://127.0.0.1/x"), wantErr: "private"},
		{name: "base_url metadata", block: bp("base_url", "https://169.254.169.254/latest"), wantErr: "private"},
		{name: "base_url userinfo", block: bp("base_url", "https://u:"+urlSecret+"@euw1.brightpearlconnect.com/x"), wantErr: "user name"},
		{name: "base_url query", block: bp("base_url", "https://euw1.brightpearlconnect.com/x?k="+urlSecret), wantErr: "query"},
		{name: "datacenter moves the host", block: bp("datacenter", "x@10.0.0.1/", "account_code", "acme"), wantErr: "brightpearl.datacenter"},
		{name: "account_code leaves the path", block: bp("datacenter", "eu1", "account_code", "acme/../admin"), wantErr: "brightpearl.account_code"},
		{name: "neither base_url nor datacenter", block: bp(), wantErr: "brightpearl.datacenter"},
		{name: "datacenter with userinfo and a secret", block: bp("datacenter", "u:"+urlSecret+"@eu1", "account_code", "acme"), wantErr: "brightpearl.datacenter"},
		{name: "datacenter with a query and a secret", block: bp("datacenter", "eu1?k="+urlSecret, "account_code", "acme"), wantErr: "brightpearl.datacenter"},
		{name: "account_code with userinfo and a secret", block: bp("datacenter", "eu1", "account_code", "u:"+urlSecret+"@acme"), wantErr: "brightpearl.account_code"},

		// Webhook mode: the consumer publishes what Brightpearl posts and
		// never calls the base URL (#708 review).
		{name: "webhook-only consumer, nothing set", block: map[string]any{"app_ref": "acme_vrsky", "staff_token_secret_id": "s1"}, sides: []string{"consumer"}},
		{name: "webhook-only consumer, no interval", block: map[string]any{"base_url": "https://127.0.0.1/x", "resource": "/order-service/order"}, sides: []string{"consumer"}},
		{name: "webhook-only consumer, no resource", block: map[string]any{"base_url": "https://127.0.0.1/x", "poll_interval_seconds": 300}, sides: []string{"consumer"}},
		{name: "producer, nothing set", block: map[string]any{"app_ref": "acme_vrsky", "staff_token_secret_id": "s1", "resource": "/order-service/order"}, sides: []string{"producer"}, wantErr: "brightpearl.datacenter"},
	})
}

func TestValidateNodeConfigs_FrontSystemsURLs(t *testing.T) {
	fs := func(base string, callback bool) map[string]any {
		m := map[string]any{"base_url": base, "subscription_key_secret_id": "s1", "api_key_secret_id": "s2"}
		if callback {
			m["callback_url"] = "https://vrsky.example.com/frontsystems/events/abc"
			m["events"] = []string{"SaleCreated"}
		}
		return m
	}
	consumer, producer := []string{"consumer"}, []string{"producer"}
	runConnectorURLCases(t, "front_systems", []connectorURLCase{
		{name: "public apim host", block: fs("https://fs-partner.azure-api.net", true)},

		{name: "registering consumer, http", block: fs("http://fs-partner.azure-api.net", true), sides: consumer, wantErr: "front_systems.base_url"},
		{name: "registering consumer, loopback", block: fs("https://127.0.0.1:8443", true), sides: consumer, wantErr: "private"},
		{name: "registering consumer, empty", block: fs("", true), sides: consumer, wantErr: "front_systems.base_url is required"},
		{name: "registering consumer, userinfo", block: fs("https://u:"+urlSecret+"@fs-partner.azure-api.net", true), sides: consumer, wantErr: "user name"},

		// A webhook-only consumer never calls base_url, so the connector does
		// not check it and neither does the start.
		{name: "webhook-only consumer, loopback", block: fs("https://127.0.0.1:8443", false), sides: consumer},
		{name: "webhook-only consumer, empty", block: fs("", false), sides: consumer},
		{name: "callback but no events", block: map[string]any{"base_url": "https://127.0.0.1", "callback_url": "https://vrsky.example.com/cb", "events": []string{}}, sides: consumer},

		// The producer calls base_url on every delivery.
		{name: "producer, http", block: fs("http://fs-partner.azure-api.net", false), sides: producer, wantErr: "front_systems.base_url"},
		{name: "producer, metadata", block: fs("https://169.254.169.254/", false), sides: producer, wantErr: "private"},
		{name: "producer, empty", block: fs("", false), sides: producer, wantErr: "front_systems.base_url is required"},
		{name: "producer, query", block: fs("https://fs-partner.azure-api.net/?k="+urlSecret, false), sides: producer, wantErr: "query"},
	})
}

func TestValidateNodeConfigs_SAPURLs(t *testing.T) {
	const host = "my347623.s4hana.ondemand.com"
	sap := func(kv ...string) map[string]any {
		m := map[string]any{"service": "API_SALES_ORDER_SRV", "entity_set": "A_SalesOrder", "username": "u", "password_secret_id": "s1"}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	runConnectorURLCases(t, "sap_s4hana", []connectorURLCase{
		{name: "cloud host", block: sap("host", host)},
		{name: "host with a port", block: sap("host", "sap.example.com:44300")},
		{name: "public api_base_url", block: sap("api_base_url", "https://sap.example.com/sap/opu/odata/sap/API_SALES_ORDER_SRV/")},
		{name: "oauth2, token url from the host", block: sap("host", host, "auth_type", "oauth2")},
		{name: "basic auth ignores token_url", block: sap("host", host, "token_url", "http://127.0.0.1/token")},

		{name: "host moves the target", block: sap("host", "x@10.0.0.1/"), wantErr: "sap_s4hana.host"},
		{name: "host with a scheme", block: sap("host", "https://"+host), wantErr: "sap_s4hana.host"},
		{name: "host with leading space", block: sap("host", " "+host), wantErr: "sap_s4hana.host"},
		{name: "host loopback literal", block: sap("host", "127.0.0.1:8080"), wantErr: "private"},
		{name: "no host and no api_base_url", block: sap(), wantErr: "sap_s4hana.host"},
		{name: "api_base_url over http", block: sap("api_base_url", "http://sap.example.com/odata"), wantErr: "sap_s4hana.api_base_url"},
		{name: "api_base_url private", block: sap("api_base_url", "https://10.0.0.5/odata"), wantErr: "private"},
		{name: "api_base_url userinfo", block: sap("api_base_url", "https://u:"+urlSecret+"@sap.example.com/odata"), wantErr: "user name"},
		{name: "oauth2 token_url loopback", block: sap("host", host, "auth_type", "oauth2", "token_url", "https://127.0.0.1/token"), wantErr: "sap_s4hana.token_url"},
		{name: "oauth2 token_url over http", block: sap("host", host, "auth_type", "oauth2", "token_url", "http://auth.example.com/token"), wantErr: "sap_s4hana.token_url"},
		{name: "oauth2 default token url with no host", block: sap("api_base_url", "https://sap.example.com/odata", "auth_type", "oauth2"), wantErr: "sap_s4hana.token_url defaults to the host"},
		{name: "host with userinfo and a secret", block: sap("host", "u:"+urlSecret+"@sap.example.com"), wantErr: "sap_s4hana.host"},
		{name: "host with a query and a secret", block: sap("host", "sap.example.com?k="+urlSecret), wantErr: "sap_s4hana.host"},
		{name: "oauth2 default token url from a host with a secret", block: sap("api_base_url", "https://sap.example.com/odata", "auth_type", "oauth2", "host", "u:"+urlSecret+"@sap.example.com"), wantErr: "sap_s4hana.token_url defaults to the host"},
	})
}

func TestValidateNodeConfigs_BusinessCentralURLs(t *testing.T) {
	bc := func(kv ...string) map[string]any {
		m := map[string]any{"aad_tenant_id": "t1", "company_id": "c1", "client_id": "id", "client_secret_secret_id": "s1", "entity": "items"}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	runConnectorURLCases(t, "business_central", []connectorURLCase{
		{name: "cloud defaults", block: bc()},
		{name: "public overrides", block: bc("api_base_url", "https://bc.example.com:7048/BC/api/v2.0", "token_url", "https://login.example.com/t1/oauth2/v2.0/token")},

		{name: "api_base_url over http", block: bc("api_base_url", "http://bc.example.com/api/v2.0"), wantErr: "business_central.api_base_url"},
		{name: "api_base_url loopback", block: bc("api_base_url", "https://127.0.0.1/api/v2.0"), wantErr: "private"},
		{name: "api_base_url azure wire server", block: bc("api_base_url", "https://168.63.129.16/api/v2.0"), wantErr: "private"},
		{name: "api_base_url userinfo", block: bc("api_base_url", "https://u:"+urlSecret+"@bc.example.com/api/v2.0"), wantErr: "user name"},
		{name: "token_url over http", block: bc("token_url", "http://login.example.com/t/oauth2/v2.0/token"), wantErr: "business_central.token_url"},
		{name: "token_url metadata", block: bc("token_url", "https://169.254.169.254/token"), wantErr: "business_central.token_url"},
		{name: "token_url query", block: bc("token_url", "https://login.example.com/token?k="+urlSecret), wantErr: "query"},

		// The source trims these four before its check (BCConfig.normalise);
		// the destination does not, and refuses a GUID with a newline.
		{name: "pasted tenant id with a newline", block: bc("aad_tenant_id", "guid\n"), sides: []string{"consumer"}},
		{name: "pasted environment with a space", block: bc("environment", "Production "), sides: []string{"consumer"}},
		{name: "pasted tenant id with a newline", block: bc("aad_tenant_id", "guid\n"), sides: []string{"producer"}, wantErr: "business_central.aad_tenant_id"},
	})
}

// An empty settings block is reported once, by the required-field rule, not
// again as a bad URL.
func TestValidateNodeConfigs_ConnectorURLs_EmptyBlockOneError(t *testing.T) {
	for _, typ := range []string{"brightpearl", "front_systems", "sap_s4hana", "business_central"} {
		for _, side := range []string{"consumer", "producer"} {
			t.Run(side+"/"+typ, func(t *testing.T) {
				err := startOn(side, `{"type":"`+typ+`","`+typ+`":{}}`)
				var dve *DAGValidationError
				if !errors.As(err, &dve) {
					t.Fatalf("want a *DAGValidationError, got %v", err)
				}
				if len(dve.Errors) != 1 {
					t.Fatalf("want one error, got %d: %q", len(dve.Errors), dve.Errors)
				}
			})
		}
	}
}

// The error names the node, the field and the service whose logs to read.
func TestValidateNodeConfigs_ConnectorURLs_ErrorShape(t *testing.T) {
	cfg := `{"type":"business_central","business_central":{"api_base_url":"https://10.0.0.5/api/v2.0"}}`
	err := startOn("producer", cfg)
	if err == nil {
		t.Fatal("expected the private api_base_url to be refused")
	}
	want := `node p1 (business_central): business_central.api_base_url "https://10.0.0.5/api/v2.0" points at a private, loopback or link-local address (served by business-central-producer)`
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not contain %q", err, want)
	}
}

// ALLOW_PRIVATE_UPSTREAMS, the operator's dev switch, lets the start through
// for mock upstreams in docker compose, as the connectors do.
func TestValidateNodeConfigs_ConnectorURLs_DevFlag(t *testing.T) {
	configs := map[string]string{
		"brightpearl":      `{"type":"brightpearl","brightpearl":{"base_url":"http://brightpearl-mock:8080/public-api/acme","resource":"/order-service/order","poll_interval_seconds":300}}`,
		"front_systems":    `{"type":"front_systems","front_systems":{"base_url":"http://127.0.0.1:9000","callback_url":"https://vrsky.example.com/cb","events":["SaleCreated"]}}`,
		"sap_s4hana":       `{"type":"sap_s4hana","sap_s4hana":{"api_base_url":"http://mock-sap:8099/sap/opu/odata/sap/API_SALES_ORDER_SRV","auth_type":"oauth2","token_url":"http://mock-sap:8099/token"}}`,
		"business_central": `{"type":"business_central","business_central":{"api_base_url":"http://127.0.0.1:8080/api/v2.0","token_url":"http://127.0.0.1:8080/token"}}`,
	}
	for name, cfg := range configs {
		for _, side := range []string{"consumer", "producer"} {
			t.Run(side+"/"+name, func(t *testing.T) {
				t.Setenv("ALLOW_PRIVATE_UPSTREAMS", "")
				if err := startOn(side, cfg); err == nil {
					t.Fatal("without the dev flag the mock URL should be refused")
				}
				t.Setenv("ALLOW_PRIVATE_UPSTREAMS", "true")
				if err := startOn(side, cfg); err != nil {
					t.Fatalf("the operator's dev flag should allow a mock upstream: %v", err)
				}
			})
		}
	}
}

// The NATS source (#814): the required fields and the same URL rule the
// connector applies (connectorurl.NATS).
func TestNATSConsumerStartChecks(t *testing.T) {
	ok := func(servers any) map[string]any {
		return map[string]any{"servers": servers, "stream": "RH_EVENTS", "durable": "vrsky"}
	}
	runConnectorURLCases(t, "nats", []connectorURLCase{
		{name: "public tls", block: ok([]string{"tls://nats.example.com:4222"}), sides: []string{"consumer"}},
		{name: "loopback", block: ok([]string{"tls://127.0.0.1:4222"}), sides: []string{"consumer"}, wantErr: "private"},
		{name: "userinfo", block: ok([]string{"tls://rh:" + urlSecret + "@nats.example.com"}), sides: []string{"consumer"}, wantErr: "user name"},
		{name: "not a list", block: ok("tls://nats.example.com"), sides: []string{"consumer"}, wantErr: "list of URLs"},
		{name: "no servers", block: map[string]any{"stream": "S", "durable": "d"}, sides: []string{"consumer"}, wantErr: "nats.servers is required"},
		{name: "no stream", block: map[string]any{"servers": []string{"tls://nats.example.com"}, "durable": "d"}, sides: []string{"consumer"}, wantErr: "nats.stream is required"},
		{name: "no durable", block: map[string]any{"servers": []string{"tls://nats.example.com"}, "stream": "S"}, sides: []string{"consumer"}, wantErr: "nats.durable is required"},
	})
	with := func(kv ...any) map[string]any {
		m := ok([]string{"tls://nats.example.com:4222"})
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	runConnectorURLCases(t, "nats", []connectorURLCase{
		{name: "retailhero partner account", sides: []string{"consumer"}, block: with(
			"auth_type", "nkey", "nkey_seed_secret_id", "s1", "api_prefix", "JS.RH.API", "inbox_prefix", "_INBOX_vrsky_t_a", "create_durable", false)},
		{name: "creds", sides: []string{"consumer"}, block: with("auth_type", "creds", "creds_secret_id", "s1")},
		{name: "user and password", sides: []string{"consumer"}, block: with("auth_type", "user_password", "username", "rh", "password_secret_id", "s1")},
		{name: "unknown auth type", sides: []string{"consumer"}, block: with("auth_type", "token"), wantErr: "nats.auth_type must be one of"},
		{name: "nkey without its secret", sides: []string{"consumer"}, block: with("auth_type", "nkey"), wantErr: "nats.nkey_seed_secret_id is required"},
		{name: "creds without its secret", sides: []string{"consumer"}, block: with("auth_type", "creds"), wantErr: "nats.creds_secret_id is required"},
		{name: "user without a name", sides: []string{"consumer"}, block: with("auth_type", "user_password", "password_secret_id", "s1"), wantErr: "nats.username is required"},
		{name: "plaintext seed", sides: []string{"consumer"}, block: with("auth_type", "nkey", "nkey_seed", "SU"+urlSecret), wantErr: "nats.nkey_seed is stored in plaintext"},
		{name: "plaintext password", sides: []string{"consumer"}, block: with("auth_type", "user_password", "username", "rh", "password", urlSecret), wantErr: "nats.password is stored in plaintext"},
		// encoding/json reads a key in any case into the connector's
		// struct, so the check does too (#859 review).
		{name: "plaintext seed as NKEY_SEED", sides: []string{"consumer"}, block: with("Auth_Type", "nkey", "NKEY_SEED", "SU"+urlSecret), wantErr: "nats.nkey_seed is stored in plaintext"},
		{name: "plaintext seed as Nkey_Seed", sides: []string{"consumer"}, block: with("auth_type", "nkey", "nkey_seed_secret_id", "s1", "Nkey_Seed", "SU"+urlSecret), wantErr: "nats.nkey_seed is stored in plaintext"},
		{name: "plaintext seed with a long s", sides: []string{"consumer"}, block: with("auth_type", "nkey", "nkey_seed_secret_id", "s1", "nkey_ſeed", "SU"+urlSecret), wantErr: "nats.nkey_seed is stored in plaintext"},
		{name: "plaintext seed next to an empty one", sides: []string{"consumer"}, block: with("auth_type", "nkey", "nkey_seed_secret_id", "s1", "nkey_seed", "", "NKEY_SEED", "SU"+urlSecret), wantErr: "nats.nkey_seed is stored in plaintext"},
		{name: "plaintext Password", sides: []string{"consumer"}, block: with("auth_type", "user_password", "username", "rh", "password_secret_id", "s1", "Password", urlSecret), wantErr: "nats.password is stored in plaintext"},
		{name: "plaintext Creds", sides: []string{"consumer"}, block: with("auth_type", "creds", "creds_secret_id", "s1", "Creds", "-----BEGIN NATS USER JWT-----"+urlSecret), wantErr: "nats.creds is stored in plaintext"},
		{name: "Auth_Type nkey without a secret", sides: []string{"consumer"}, block: with("Auth_Type", "nkey"), wantErr: "nats.nkey_seed_secret_id is required"},
		{name: "Auth_Type nkey with its secret", sides: []string{"consumer"}, block: with("Auth_Type", "nkey", "nkey_seed_secret_id", "s1")},
		{name: "AUTH_TYPE unknown", sides: []string{"consumer"}, block: with("AUTH_TYPE", "token"), wantErr: "nats.auth_type must be one of"},
		{name: "Auth_Type user_password with Username", sides: []string{"consumer"}, block: with("Auth_Type", "user_password", "Username", "rh", "password_secret_id", "s1")},
		{name: "auth_type spelled twice", sides: []string{"consumer"}, block: with("auth_type", "none", "Auth_Type", "nkey", "nkey_seed_secret_id", "s1"), wantErr: "nats.auth_type is set more than once"},
		{name: "username spelled twice", sides: []string{"consumer"}, block: with("auth_type", "user_password", "username", "rh", "UserName", "", "password_secret_id", "s1"), wantErr: "nats.username is set more than once"},
		// The connector resolves only the exact reference names, so a
		// differently cased one does not count as the stored secret.
		{name: "secret id in capitals", sides: []string{"consumer"}, block: with("auth_type", "nkey", "NKEY_SEED_SECRET_ID", "s1"), wantErr: "nats.nkey_seed_secret_id is required"},
		{name: "api prefix with a wildcard", sides: []string{"consumer"}, block: with("api_prefix", "JS.*.API"), wantErr: "nats.api_prefix must be a subject"},
		{name: "inbox prefix with an empty token", sides: []string{"consumer"}, block: with("inbox_prefix", "_INBOX..x"), wantErr: "nats.inbox_prefix must be a subject"},
		{name: "prefix with a trailing dot", sides: []string{"consumer"}, block: with("api_prefix", "JS.RH.API.")},
		{name: "prefix too long", sides: []string{"consumer"}, block: with("inbox_prefix", strings.Repeat("a", 256)), wantErr: "nats.inbox_prefix must be a subject"},
		{name: "batch and wait in range", sides: []string{"consumer"}, block: with("batch_size", 256, "max_wait_seconds", 30)},
		{name: "batch too big", sides: []string{"consumer"}, block: with("batch_size", 257), wantErr: "nats.batch_size must be a whole number from 1 to 256"},
		{name: "wait too long", sides: []string{"consumer"}, block: with("max_wait_seconds", 31), wantErr: "nats.max_wait_seconds must be a whole number from 1 to 30"},
		{name: "fractional wait", sides: []string{"consumer"}, block: with("max_wait_seconds", 1.5), wantErr: "nats.max_wait_seconds must be a whole number"},
		{name: "wait as text", sides: []string{"consumer"}, block: with("max_wait_seconds", "5"), wantErr: "nats.max_wait_seconds must be a whole number"},
		{name: "negative batch", sides: []string{"consumer"}, block: with("batch_size", -1), wantErr: "nats.batch_size must be a whole number"},
	})
	// There is no NATS destination.
	if err := startOn("producer", nodeCfg(t, "nats", ok([]string{"tls://nats.example.com"}))); err == nil {
		t.Error("a nats destination was accepted")
	}
}

// The Bifrost catalogue destination (#815): the required fields and the same
// URL rule the connector applies (connectorurl.BifrostCatalogue).
func TestBifrostCatalogueStartChecks(t *testing.T) {
	ok := func(base any) map[string]any {
		return map[string]any{"base_url": base, "token_secret_id": "00000000-0000-0000-0000-000000000001"}
	}
	prod := []string{"producer"}
	runConnectorURLCases(t, "bifrost_catalogue", []connectorURLCase{
		{name: "public https", block: ok("https://catalogue.example.com"), sides: prod},
		{name: "http", block: ok("http://catalogue.example.com"), sides: prod, wantErr: "must use https"},
		{name: "private", block: ok("https://10.0.0.5"), sides: prod, wantErr: "private"},
		{name: "metadata", block: ok("https://169.254.169.254"), sides: prod, wantErr: "private"},
		{name: "userinfo", block: ok("https://u:" + urlSecret + "@catalogue.example.com"), sides: prod, wantErr: "user name"},
		{name: "query", block: ok("https://catalogue.example.com/?k=" + urlSecret), sides: prod, wantErr: "query"},
		{name: "no base_url", block: map[string]any{"token_secret_id": "x"}, sides: prod, wantErr: "bifrost_catalogue.base_url is required"},
		{name: "token only inline", block: map[string]any{"base_url": "https://catalogue.example.com", "token": urlSecret}, sides: prod, wantErr: "bifrost_catalogue.token_secret_id is required"},
	})
	if err := startOn("producer", `{"type":"bifrost_catalogue"}`); err == nil || !strings.Contains(err.Error(), "bifrost-catalogue-producer") {
		t.Errorf("a missing block: %v, want an error naming bifrost-catalogue-producer", err)
	}
	// There is no Bifrost catalogue source.
	if err := startOn("consumer", nodeCfg(t, "bifrost_catalogue", ok("https://catalogue.example.com"))); err == nil {
		t.Error("a bifrost_catalogue source was accepted")
	}
	t.Setenv("ALLOW_PRIVATE_UPSTREAMS", "true")
	if err := startOn("producer", nodeCfg(t, "bifrost_catalogue", ok("http://127.0.0.1:8091"))); err != nil {
		t.Errorf("the operator's dev flag should allow a local Bifrost: %v", err)
	}
}

// The Retailhero catalogue report destination (#898): the required fields and
// the URL rule the connector applies (connectorurl.RetailheroCatalogueReport).
func TestRetailheroCatalogueReportStartChecks(t *testing.T) {
	ok := func(u any) map[string]any {
		return map[string]any{"url": u, "token_secret_id": "00000000-0000-0000-0000-000000000001", "store_id": "D1-store-5"}
	}
	const intake = "https://retailhero.example.com/api/v1/pos-publication/catalogue-reports"
	prod := []string{"producer"}
	runConnectorURLCases(t, "retailhero_catalogue_report", []connectorURLCase{
		{name: "public https", block: ok(intake), sides: prod},
		{name: "http", block: ok("http://retailhero.example.com/r"), sides: prod, wantErr: "must use https"},
		{name: "private", block: ok("https://10.0.0.5/r"), sides: prod, wantErr: "private"},
		{name: "metadata", block: ok("https://169.254.169.254/r"), sides: prod, wantErr: "private"},
		{name: "userinfo", block: ok("https://u:" + urlSecret + "@retailhero.example.com/r"), sides: prod, wantErr: "user name"},
		{name: "query", block: ok(intake + "?k=" + urlSecret), sides: prod, wantErr: "query"},
		{name: "no url", block: map[string]any{"token_secret_id": "x", "store_id": "S"}, sides: prod, wantErr: "retailhero_catalogue_report.url is required"},
		{name: "token only inline", block: map[string]any{"url": intake, "token": urlSecret, "store_id": "S"}, sides: prod, wantErr: "retailhero_catalogue_report.token_secret_id is required"},
		{name: "no store", block: map[string]any{"url": intake, "token_secret_id": "x"}, sides: prod, wantErr: "retailhero_catalogue_report.store_id is required"},
	})
	if err := startOn("producer", `{"type":"retailhero_catalogue_report"}`); err == nil || !strings.Contains(err.Error(), "bifrost-catalogue-producer") {
		t.Errorf("a missing block: %v, want an error naming bifrost-catalogue-producer", err)
	}
	if err := startOn("consumer", nodeCfg(t, "retailhero_catalogue_report", ok(intake))); err == nil {
		t.Error("a retailhero_catalogue_report source was accepted")
	}
}

// Salesforce (#753): both connectors send the tenant's OAuth bearer token to
// instance_url, so it must be an https origin on a Salesforce domain.
func TestValidateNodeConfigs_SalesforceURLs(t *testing.T) {
	sf := func(instanceURL string) map[string]any {
		return map[string]any{"instance_url": instanceURL, "oauth_grant_id": "g1", "soql": "SELECT Id FROM Account", "object": "Account"}
	}
	runConnectorURLCases(t, "salesforce", []connectorURLCase{
		{name: "my domain", block: sf("https://acme.my.salesforce.com")},
		{name: "sandbox", block: sf("https://acme--uat.sandbox.my.salesforce.com/")},

		{name: "in-cluster service", block: sf("https://vrsky-management-api.vrsky-platform.svc.cluster.local"), wantErr: "salesforce.instance_url"},
		{name: "in-cluster over http with a query", block: sf("http://postgres.vrsky-platform.svc/x?y="), wantErr: "must use https"},
		{name: "private address", block: sf("https://10.0.0.5"), wantErr: "private"},
		{name: "other public host", block: sf("https://example.com"), wantErr: "must be a Salesforce address"},
		{name: "userinfo moves the host", block: sf("https://acme.my.salesforce.com:" + urlSecret + "@evil.example"), wantErr: "user name"},
		{name: "missing", block: map[string]any{"oauth_grant_id": "g1", "soql": "SELECT Id FROM Account", "object": "Account"}, wantErr: "instance_url is required"},
	})
}

// The connectors decode their settings into structs, and encoding/json
// matches keys in any case, so the URL rules must read "API_BASE_URL" as
// api_base_url. Two spellings of one key are refused: which one the
// connector uses depends on their order in the document.
func TestValidateNodeConfigs_URLKeysInAnyCase(t *testing.T) {
	for _, tc := range []struct {
		name, side, cfg, wantErr string
	}{
		{"sap API_BASE_URL", "consumer", `{"type":"sap_s4hana","sap_s4hana":{"service":"S","entity_set":"E","username":"u","password_secret_id":"s","API_BASE_URL":"https://10.0.0.5/odata"}}`, "private"},
		{"business central Api_Base_Url", "producer", `{"type":"business_central","business_central":{"aad_tenant_id":"t","company_id":"c","client_id":"i","client_secret_secret_id":"s","entity":"items","Api_Base_Url":"https://127.0.0.1/api"}}`, "private"},
		{"salesforce Instance_URL", "consumer", `{"type":"salesforce","salesforce":{"Instance_URL":"https://evil.example","oauth_grant_id":"g","soql":"SELECT Id FROM Account"}}`, "must be a Salesforce address"},
		{"salesforce two spellings", "consumer", `{"type":"salesforce","salesforce":{"instance_url":"https://acme.my.salesforce.com","INSTANCE_URL":"https://evil.example","oauth_grant_id":"g","soql":"SELECT Id FROM Account"}}`, "set more than once"},
		{"sitoo BASE_URL", "consumer", `{"type":"sitoo","sitoo":{"account_id":1,"site_id":2,"api_id":"x","BASE_URL":"https://10.0.0.1/v2"}}`, "private"},
		{"visma Token_URL", "consumer", `{"type":"visma","visma":{"Token_URL":"https://169.254.169.254/token"}}`, "private"},
		{"http URL", "producer", `{"type":"http","http":{"URL":"http://10.0.0.1/hook"}}`, "private"},
		{"api block API", "consumer", `{"type":"api","api":{"base_url":"https://api.example.com","poll_interval":60},"API":{"base_url":"https://10.0.0.1"}}`, "set more than once"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ALLOW_PRIVATE_UPSTREAMS", "")
			err := startOn(tc.side, tc.cfg)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}
