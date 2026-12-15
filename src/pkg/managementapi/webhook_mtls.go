package managementapi

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/ValueRetail/vrsky/pkg/crypto"
)

// webhookMTLSEnv says whether a webhook caller's client certificate can reach
// the webhook consumer on this deployment (#839). On AKS that takes the mTLS
// edge of #796: DNS for mtls.vrsky.valueretail.no, the edge certificates, the
// CA bundle and the Ingress (docs/operator/webhook-mtls.md). Until those are
// in place a connection with a client CA answers 401 to every request, so
// while the flag is off such a connection is refused on save and on start.
// Compose reaches the consumer's own TLS port and turns it on.
//
// Off unless the value is exactly "true", like OIDC_SSO_ENABLED.
const webhookMTLSEnv = "WEBHOOK_MTLS_ENABLED"

// webhookClientCAUnavailable is the reason given while the flag is off. It
// says to remove the client CA: a signature next to it is still refused.
const webhookClientCAUnavailable = "client certificates for webhooks are not available on the hosted service yet; remove the client CA and use an HMAC signature (http.signature) instead"

// WebhookMTLSFromEnv reads WEBHOOK_MTLS_ENABLED and logs one line saying
// whether webhook client certificates are accepted.
func WebhookMTLSFromEnv(logger *slog.Logger) bool {
	if os.Getenv(webhookMTLSEnv) == "true" {
		logger.Info("webhook client certificates (mTLS) are enabled")
		return true
	}
	logger.Info("webhook client certificates (mTLS) are disabled; a webhook source with a client CA is refused. Set " +
		webhookMTLSEnv + "=true once the edge is rolled out (docs/operator/webhook-mtls.md)")
	return false
}

// SetWebhookMTLS says whether webhook client certificates can be reached
// (main passes WebhookMTLSFromEnv). Off by default.
func (v *Validator) SetWebhookMTLS(on bool) { v.webhookMTLS = on }

// validateWebhookClientCA refuses a Webhook (HTTP) source that requires a
// client certificate while the deployment can't deliver one (#839).
//
// The webhook consumer requires a certificate when the node's resolved
// tls.client_ca is set (extractClientCA). It gets there from the editor's
// tls.client_ca_secret_id, or from a PEM written into tls.client_ca. Both
// count. The keys are matched without regard to case, as encoding/json fills
// the consumer's struct and as crypto resolves a reference. The type is read
// the way the consumer reads it. A destination's tls.client_ca is the server
// CA it trusts and is not looked at.
func (v *Validator) validateWebhookClientCA(node *Node) []string {
	if v.webhookMTLS || node == nil || node.Type != "consumer" {
		return nil
	}
	var cfg struct {
		Type string                     `json:"type"`
		TLS  map[string]json.RawMessage `json:"tls"`
	}
	// A type error elsewhere still fills these, as it does in the consumer.
	_ = json.Unmarshal(node.Config, &cfg)
	if cfg.Type != "http" {
		return nil
	}
	for key, val := range cfg.TLS {
		name := key
		if strings.HasSuffix(key, crypto.SecretIDSuffix) {
			name = strings.TrimSuffix(key, crypto.SecretIDSuffix)
		}
		if !strings.EqualFold(name, "client_ca") {
			continue
		}
		var s string
		if json.Unmarshal(val, &s) == nil && s != "" {
			return []string{fmt.Sprintf("node %s (http): %s", node.ID, webhookClientCAUnavailable)}
		}
	}
	return nil
}
