package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
)

// maxEditorBody bounds an editor request: one node's settings.
const maxEditorBody = 1 << 20

// errNoWorkspace is the answer to a stored-secret reference in a request
// that names no workspace.
var errNoWorkspace = errors.New("the request names no workspace")

// withStoredPassword wraps an editor endpoint (test-connection, sample-data,
// schema) so that it gets a saved node's password (#887): a
// password_secret_id in the body becomes password before next reads it, the
// way it does when the connection runs (crypto's allowlist, #853; the stored
// password wins over one in the body).
//
// The secret is looked up for the body's tenant_id, which the management API
// sets from the session and which is why these routes answer only that API
// (RegisterInternalHTTPHandler). A reference without a tenant, or to a secret
// the tenant does not have, is refused and next never runs, so nothing is
// dialled. db-producer has the same wrapper.
func withStoredPassword(mgmt *sql.DB, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxEditorBody))
		if err != nil || !json.Valid(raw) {
			writeEditorError(w, http.StatusBadRequest, "invalid JSON request body")
			return
		}
		var meta struct {
			TenantID string `json:"tenant_id"`
		}
		_ = json.Unmarshal(raw, &meta) // a tenant_id that is no string is no tenant

		var reader crypto.SecretReader = noWorkspaceReader{}
		if meta.TenantID != "" {
			reader = crypto.NewSQLSecretReader(mgmt)
		}
		resolved, err := crypto.ResolveBlockSecrets(r.Context(), reader, meta.TenantID, "database", raw)
		if err != nil {
			writeEditorError(w, http.StatusOK, "could not read the stored credentials: "+
				safeurl.TenantTextLogged(slog.Default(), "editor request: credentials not read", err))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(resolved))
		r.ContentLength = int64(len(resolved))
		next.ServeHTTP(w, r)
	})
}

// noWorkspaceReader refuses every lookup. A body without a reference never
// asks, so a typed password needs no tenant.
type noWorkspaceReader struct{}

func (noWorkspaceReader) GetCiphertext(context.Context, string, string) (string, error) {
	return "", errNoWorkspace
}

func writeEditorError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"ok": false, "error": msg})
}
