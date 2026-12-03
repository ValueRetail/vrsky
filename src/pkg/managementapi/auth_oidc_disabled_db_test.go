package managementapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	_ "github.com/lib/pq"

	vcrypto "github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/testdb"
)

// With OIDC_SSO_ENABLED unset (the default) every SSO route refuses before
// doing any work, a config can't be created or changed, and an existing one
// can still be read and deleted. Nothing is written: no user, no session, no
// audit row, and no attempt spent from the sign-in limiter. Skipped without
// VRSKY_TEST_POSTGRES_URL; CI sets it.
func TestOIDCDisabledDB_EverySSORouteRefuses(t *testing.T) {
	db, err := sql.Open("postgres", testdb.Fresh(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	repo := NewPostgresRepository(db)
	h := NewHandler(repo, NewValidator()) // SSO off: nothing switched it on

	const encKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	t.Setenv(vcrypto.KeyEnvVar, encKey)
	owner := NewUser("owner@example.org", "x", "")
	if err := repo.CreateUser(ctx, owner); err != nil {
		t.Fatal(err)
	}
	ten, err := repo.CreateTenant(ctx, owner.ID, "SSO", "sso-off")
	if err != nil {
		t.Fatal(err)
	}
	idp := newFakeIdP(t) // auth_route_limit_db_test.go
	ct, err := vcrypto.Encrypt("client-secret", encKey)
	if err != nil {
		t.Fatal(err)
	}
	sec, err := repo.CreateSecret(ctx, ten.ID, "oidc-client-secret", ct)
	if err != nil {
		t.Fatal(err)
	}
	// A config stored while SSO was on, and a token the IdP would accept.
	if err := repo.UpsertOIDCConfig(ctx, &OIDCConfig{
		TenantID: ten.ID, IssuerURL: idp.URL, ClientID: "vrsky-test",
		ClientSecretID: sec.ID, RedirectURL: "http://localhost/api/v1/auth/oidc/callback",
		Scopes: []string{"openid", "email"}, DefaultRole: "viewer",
	}); err != nil {
		t.Fatal(err)
	}
	idp.setNonce("the-nonce")
	idp.setClaims(map[string]any{"sub": "sub-new", "email": "new@example.org", "email_verified": true})

	count := func(q string) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, q).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	users := count(`SELECT count(*) FROM users`)
	sessions := count(`SELECT count(*) FROM sessions`)
	audits := count(`SELECT count(*) FROM auth_audit_log`)

	status := httptest.NewRecorder()
	h.HandleOIDCStatus(status, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/status", nil))
	if status.Code != http.StatusOK || !strings.Contains(status.Body.String(), `"enabled":false`) {
		t.Errorf("status: %d %s, want enabled false", status.Code, status.Body.String())
	}

	withSlug := func(target string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.SetPathValue("slug", ten.Slug)
		return req
	}
	callbackReq := func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?code=good-code&state=the-state", nil)
		for name, v := range map[string]string{
			oidcStateCookie: "the-state", oidcVerifierCookie: "the-verifier",
			oidcNonceCookie: "the-nonce", oidcSlugCookie: ten.Slug,
		} {
			req.AddCookie(&http.Cookie{Name: name, Value: v})
		}
		return req
	}
	upsertReq := func() *http.Request {
		body := `{"issuer_url":"https://idp.example","client_id":"c","client_secret":"s",` +
			`"redirect_url":"https://vrsky.test/api/v1/auth/oidc/callback"}`
		req := httptest.NewRequest(http.MethodPut, "/api/v1/tenants/"+ten.ID+"/oidc", strings.NewReader(body))
		req.SetPathValue("tenant_id", ten.ID)
		return req
	}
	refused := []struct {
		name string
		call func(w http.ResponseWriter)
	}{
		{"availability", func(w http.ResponseWriter) {
			h.HandleOIDCAvailable(w, withSlug("/api/v1/auth/oidc/sso-off/available"))
		}},
		{"login", func(w http.ResponseWriter) {
			h.HandleOIDCLogin(w, withSlug("/api/v1/auth/oidc/sso-off/login"))
		}},
		{"callback", func(w http.ResponseWriter) { h.HandleOIDCCallback(w, callbackReq()) }},
		{"config upsert", func(w http.ResponseWriter) { h.HandleOIDCConfigUpsert(w, upsertReq()) }},
	}
	for _, tc := range refused {
		t.Run("refused/"+tc.name, func(t *testing.T) {
			// More calls from one address than the sign-in limit allows: a
			// refusal spends nothing, so the answer never turns into a 429.
			for i := 0; i < defaultLoginMaxFailures+2; i++ {
				rec := httptest.NewRecorder()
				tc.call(rec)
				body := rec.Body.String()
				if rec.Code != http.StatusForbidden || !strings.Contains(body, "SSODisabled") ||
					!strings.Contains(body, oidcDisabledMessage) {
					t.Fatalf("call %d: want 403 SSODisabled, got %d %s", i+1, rec.Code, body)
				}
				if c := rec.Result().Cookies(); len(c) != 0 {
					t.Fatalf("call %d set cookies: %v", i+1, c)
				}
			}
		})
	}

	if n := count(`SELECT count(*) FROM users`); n != users {
		t.Errorf("users: %d -> %d", users, n)
	}
	if n := count(`SELECT count(*) FROM sessions`); n != sessions {
		t.Errorf("sessions: %d -> %d", sessions, n)
	}
	if n := count(`SELECT count(*) FROM auth_audit_log`); n != audits {
		t.Errorf("auth audit rows: %d -> %d", audits, n)
	}
	if cfg, err := repo.GetOIDCConfigByTenantID(ctx, ten.ID); err != nil || cfg.IssuerURL != idp.URL {
		t.Errorf("config changed by a refused upsert: %+v %v", cfg, err)
	}

	t.Run("config read still works", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/"+ten.ID+"/oidc", nil)
		req.SetPathValue("tenant_id", ten.ID)
		rec := httptest.NewRecorder()
		h.HandleOIDCConfigRead(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), idp.URL) {
			t.Fatalf("read: %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("config delete still works", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/tenants/"+ten.ID+"/oidc", nil)
		req.SetPathValue("tenant_id", ten.ID)
		rec := httptest.NewRecorder()
		h.HandleOIDCConfigDelete(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
		}
		if _, err := repo.GetOIDCConfigByTenantID(ctx, ten.ID); !errors.Is(err, ErrOIDCConfigNotFound) {
			t.Errorf("config still there after delete: %v", err)
		}
	})

	t.Run("switched on, the status says so", func(t *testing.T) {
		h.SetOIDCEnabled(true)
		rec := httptest.NewRecorder()
		h.HandleOIDCStatus(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/status", nil))
		if !strings.Contains(rec.Body.String(), `"enabled":true`) {
			t.Errorf("status: %s, want enabled true", rec.Body.String())
		}
	})
}
