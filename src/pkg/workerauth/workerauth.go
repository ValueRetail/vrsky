// Package workerauth lets a worker's editor endpoints answer the management
// API and nothing else (#753).
//
// The connectors serve /test-connection/, /sample-data/ and /schema/ on their
// auxiliary HTTP port for the pipeline builder. Those handlers dial whatever
// host the body names, with the credentials in the body, and several resolve
// stored secrets for the tenant_id in the body. The aux ports are ClusterIP
// only, but every pod in the cluster can reach them, and the management API
// (which checks the session and sets tenant_id from it) is the only caller
// that should. So the API sends a shared token and the worker checks it.
//
// Fail closed: a worker without WORKER_AUX_TOKEN refuses every call, and logs
// that once when the route is registered.
package workerauth

import (
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
)

// EnvToken names the shared token. The management API and every worker that
// serves editor endpoints must have the same value.
const EnvToken = "WORKER_AUX_TOKEN"

// Header carries the token from the management API to the worker.
const Header = "X-Worker-Aux-Token"

// Token returns the configured token, or "" when none is set.
func Token() string {
	return strings.TrimSpace(os.Getenv(EnvToken))
}

// Set adds the configured token to an outbound request to a worker. It
// reports false, and sets nothing, when no token is configured; the caller
// should not send the request then, since the worker would refuse it.
func Set(r *http.Request) bool {
	t := Token()
	if t == "" {
		return false
	}
	r.Header.Set(Header, t)
	return true
}

// Messages a caller may show. Neither names the token's value.
const (
	MsgNotConfigured = "connector editor calls are turned off: " + EnvToken + " is not set on this connector"
	MsgUnauthorized  = "this endpoint answers the management API only"
)

// DevToken is docker-compose.yml's default for WORKER_AUX_TOKEN. It is in
// git, so a deployment that copied the compose file as a starting point has
// a token anyone can read.
const DevToken = "dev-worker-aux-token-change-me"

// WarnIfDevToken logs a warning when WORKER_AUX_TOKEN is DevToken, and
// reports whether it did. The management API calls it at start; a worker
// gets it through Require.
func WarnIfDevToken(logger *slog.Logger) bool {
	if Token() != DevToken {
		return false
	}
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn(EnvToken + " is docker-compose's dev value; generate a real one for any non-local environment (openssl rand -hex 32)")
	return true
}

// devWarned keeps a worker's dev-token warning to one line, however many
// routes it registers.
var devWarned sync.Once

// Require wraps next so it runs only for a request carrying the token from
// WORKER_AUX_TOKEN, read once here. pattern is only used in the log line.
func Require(pattern string, next http.Handler, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	token := Token()
	if token == "" {
		logger.Error(EnvToken+" is not set: refusing every call to this editor endpoint",
			"route", pattern)
	}
	if token == DevToken {
		devWarned.Do(func() { WarnIfDevToken(logger) })
	}
	return requireToken(token, next)
}

func requireToken(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" {
			refuse(w, http.StatusServiceUnavailable, MsgNotConfigured)
			return
		}
		got := r.Header.Get(Header)
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			refuse(w, http.StatusUnauthorized, MsgUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// refuse answers in the {ok,error} shape every editor endpoint uses, so the
// API can relay it like any other failed test.
func refuse(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"ok": false, "error": msg})
}
