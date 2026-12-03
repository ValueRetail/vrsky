package managementapi

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	vcrypto "github.com/ValueRetail/vrsky/pkg/crypto"
)

// The public auth routes that write a security-log row per failure are
// limited per client address (#770, plans/auth-route-rate-limit.md): any
// number of junk requests writes a bounded number of auth_audit_log rows,
// and genuine use hands its attempt back, so it is never what blocks an
// address. Against the real table; skipped without VRSKY_TEST_POSTGRES_URL.

// limitedEnv is authEventsEnv with the limiter on a fixed clock.
func limitedEnv(t *testing.T) (*authEventsEnv, *time.Time) {
	t.Helper()
	e := newAuthEventsEnv(t)
	now := time.Unix(1_760_000_000, 0)
	e.h.authLimits.now = func() time.Time { return now }
	e.h.SetOIDCEnabled(true) // the SSO routes are under test here
	return e, &now
}

// from is req arriving from client through our two proxies, as in prod.
func from(req *http.Request, client string) *http.Request {
	req.Header.Set("X-Forwarded-For", client+", 10.240.0.4")
	return req
}

// oidcSSOConfig gives the test user's workspace slug an OIDC config whose
// issuer is issuer, with a client secret the handler can decrypt.
func oidcSSOConfig(t *testing.T, e *authEventsEnv, slug, issuer string) {
	t.Helper()
	t.Setenv(vcrypto.KeyEnvVar, strings.Repeat("ab", 32))
	key, err := vcrypto.Key()
	if err != nil {
		t.Fatal(err)
	}
	tenant, err := e.repo.CreateTenant(e.ctx, e.user.ID, "SSO Shop", slug)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := vcrypto.Encrypt("test-client-secret", key)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := e.repo.CreateSecret(e.ctx, tenant.ID, "oidc-client-secret", ct)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.repo.UpsertOIDCConfig(e.ctx, &OIDCConfig{
		TenantID: tenant.ID, IssuerURL: issuer, ClientID: "vrsky-test", ClientSecretID: secret.ID,
		RedirectURL: "https://vrsky.test/api/v1/auth/oidc/callback",
		Scopes:      []string{"openid", "email", "profile"}, DefaultRole: "viewer",
	}); err != nil {
		t.Fatal(err)
	}
}

// rowCount is how many auth_audit_log rows eventType has with status.
func rowCount(t *testing.T, e *authEventsEnv, eventType, status string) int {
	t.Helper()
	var n int
	if err := e.db.QueryRowContext(e.ctx, `SELECT count(*) FROM auth_audit_log
		WHERE event_type = $1 AND status = $2`, eventType, status).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRouteLimitDB_JunkWritesBoundedRows(t *testing.T) {
	const junk = 40
	cases := []struct {
		name      string
		eventType string // of the failure rows
		blockType string // of the block row: refuseLimited's endpoint
		setup     func(t *testing.T, e *authEventsEnv)
		send      func(e *authEventsEnv, client string) int
	}{
		{
			name: "verify-email with an unknown token", eventType: "email_verified", blockType: "verify_email",
			send: func(e *authEventsEnv, client string) int {
				rec := httptest.NewRecorder()
				e.h.VerifyEmail(rec, from(e.request(http.MethodGet, "/api/v1/auth/verify-email?token=junk-token", nil), client))
				return rec.Code
			},
		},
		{
			name: "reset-password with an unknown token", eventType: "password_reset", blockType: "reset_password",
			send: func(e *authEventsEnv, client string) int {
				body, _ := json.Marshal(ResetPasswordRequest{Token: "junk-token", NewPassword: "brand new password 98765"})
				rec := httptest.NewRecorder()
				e.h.ResetPassword(rec, from(e.request(http.MethodPost, "/api/v1/auth/reset-password", body), client))
				return rec.Code
			},
		},
		{
			name: "OIDC callback without a state cookie", eventType: "oidc_login", blockType: "oidc_login",
			send: func(e *authEventsEnv, client string) int {
				rec := httptest.NewRecorder()
				e.h.HandleOIDCCallback(rec, from(e.request(http.MethodGet, "/api/v1/auth/oidc/callback?code=x&state=forged", nil), client))
				return rec.Code
			},
		},
		{
			// The error value is the caller's, as long as the URL allows.
			name: "OIDC callback with a provider error", eventType: "oidc_login", blockType: "oidc_login",
			send: func(e *authEventsEnv, client string) int {
				rec := httptest.NewRecorder()
				target := "/api/v1/auth/oidc/callback?error=" + strings.Repeat("x", 4000)
				e.h.HandleOIDCCallback(rec, from(e.request(http.MethodGet, target, nil), client))
				return rec.Code
			},
		},
		{
			// The caller sets the login cookies itself, and the provider
			// (which a workspace owner chooses) refuses the code at length.
			name: "OIDC callback refused by the provider at length", eventType: "oidc_login", blockType: "oidc_login",
			setup: func(t *testing.T, e *authEventsEnv) {
				oidcSSOConfig(t, e, "sso-shop", newFakeIdP(t).URL)
			},
			send: func(e *authEventsEnv, client string) int {
				req := from(e.request(http.MethodGet, "/api/v1/auth/oidc/callback?code=huge-error&state=s", nil), client)
				for name, value := range map[string]string{oidcStateCookie: "s", oidcVerifierCookie: "v",
					oidcNonceCookie: "n", oidcSlugCookie: "sso-shop"} {
					req.AddCookie(&http.Cookie{Name: name, Value: value})
				}
				rec := httptest.NewRecorder()
				e.h.HandleOIDCCallback(rec, req)
				return rec.Code
			},
		},
		{
			// A configured workspace whose provider cannot be reached: each
			// start tries discovery and writes a row.
			name: "OIDC login start with an unreachable provider", eventType: "oidc_login", blockType: "oidc_login",
			setup: func(t *testing.T, e *authEventsEnv) {
				gone := httptest.NewServer(http.NotFoundHandler())
				gone.Close()
				oidcSSOConfig(t, e, "sso-unreachable", gone.URL)
			},
			send: func(e *authEventsEnv, client string) int {
				req := e.request(http.MethodGet, "/api/v1/auth/oidc/sso-unreachable/login", nil)
				req.SetPathValue("slug", "sso-unreachable")
				rec := httptest.NewRecorder()
				e.h.HandleOIDCLogin(rec, from(req, client))
				return rec.Code
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, now := limitedEnv(t)
			if c.setup != nil {
				c.setup(t, e)
			}
			attacker, other := "198.51.100.7", "198.51.100.8"

			refused := 0
			for i := 0; i < junk; i++ {
				code := c.send(e, attacker)
				if i < defaultLoginMaxFailures && code == http.StatusTooManyRequests {
					t.Fatalf("request %d refused inside the allowance", i+1)
				}
				if code == http.StatusTooManyRequests {
					refused++
				}
			}
			if want := junk - defaultLoginMaxFailures; refused != want {
				t.Errorf("%d of %d junk requests refused, want %d", refused, junk, want)
			}
			// The allowance of failure rows, and one row for the block.
			failed, blocked := rowCount(t, e, c.eventType, "failed"), rowCount(t, e, c.blockType, "blocked")
			if failed != defaultLoginMaxFailures || blocked != 1 {
				t.Fatalf("%d junk requests wrote %d failed and %d blocked rows, want %d and 1: %v",
					junk, failed, blocked, defaultLoginMaxFailures, auditCounts(t, e, c.eventType))
			}

			// A minute later one more attempt is earned: one more failure
			// row, and one more block row when it is spent.
			*now = now.Add(loginAddressRefill)
			for i := 0; i < junk; i++ {
				c.send(e, attacker)
			}
			failed, blocked = rowCount(t, e, c.eventType, "failed"), rowCount(t, e, c.blockType, "blocked")
			if failed != defaultLoginMaxFailures+1 || blocked != 2 {
				t.Fatalf("after one refill: %d failed and %d blocked rows, want %d and 2",
					failed, blocked, defaultLoginMaxFailures+1)
			}

			// Another address is not affected.
			if code := c.send(e, other); code == http.StatusTooManyRequests {
				t.Fatal("another address was refused")
			}

			// No row is bigger than the cap, whatever the caller or its
			// provider sent.
			var longest int
			if err := e.db.QueryRowContext(e.ctx, `SELECT coalesce(max(length(error_reason)), 0)
				FROM auth_audit_log`).Scan(&longest); err != nil {
				t.Fatal(err)
			}
			if longest > auditErrorMax {
				t.Errorf("an error_reason of %d characters is in the log", longest)
			}
		})
	}
}

// A genuine use hands its attempt back: an address one failure short of the
// block can verify, reset and sign in through SSO any number of times, and
// still has its last attempt afterwards.
func TestRouteLimitDB_GenuineUseIsNeverCounted(t *testing.T) {
	const client = "198.51.100.20"

	t.Run("verify-email", func(t *testing.T) {
		e, _ := limitedEnv(t)
		verify := func(token string) int {
			rec := httptest.NewRecorder()
			e.h.VerifyEmail(rec, from(e.request(http.MethodGet, "/api/v1/auth/verify-email?token="+url.QueryEscape(token), nil), client))
			return rec.Code
		}
		for i := 0; i < defaultLoginMaxFailures-1; i++ {
			wantCode(t, verify("junk-token"), http.StatusNotFound, "junk")
		}
		for i := 0; i < 2*defaultLoginMaxFailures; i++ {
			wantCode(t, verify(e.verifyToken(time.Now().Add(time.Hour))), http.StatusFound, fmt.Sprintf("valid link %d", i+1))
		}
		wantCode(t, verify("junk-token"), http.StatusNotFound, "the last attempt")
		wantCode(t, verify("junk-token"), http.StatusTooManyRequests, "past the allowance")
	})

	t.Run("reset-password", func(t *testing.T) {
		e, _ := limitedEnv(t)
		reset := func(body []byte) int {
			rec := httptest.NewRecorder()
			e.h.ResetPassword(rec, from(e.request(http.MethodPost, "/api/v1/auth/reset-password", body), client))
			return rec.Code
		}
		// Unreadable bodies count too (no bcrypt, so the test stays quick).
		for i := 0; i < defaultLoginMaxFailures-1; i++ {
			wantCode(t, reset([]byte("{")), http.StatusBadRequest, "junk")
		}
		for i := 0; i < 3; i++ {
			body, _ := json.Marshal(ResetPasswordRequest{Token: e.resetToken(time.Now().Add(time.Hour)),
				NewPassword: fmt.Sprintf("brand new password %d", i)})
			wantCode(t, reset(body), http.StatusOK, fmt.Sprintf("valid reset %d", i+1))
		}
		wantCode(t, reset([]byte("{")), http.StatusBadRequest, "the last attempt")
		wantCode(t, reset([]byte("{")), http.StatusTooManyRequests, "past the allowance")
	})

	t.Run("OIDC sign-in", func(t *testing.T) {
		e, _ := limitedEnv(t)
		idp := newFakeIdP(t)
		oidcSSOConfig(t, e, "sso-shop", idp.URL)

		callback := func(query string, cookies []*http.Cookie) *httptest.ResponseRecorder {
			req := from(e.request(http.MethodGet, "/api/v1/auth/oidc/callback?"+query, nil), client)
			for _, c := range cookies {
				req.AddCookie(c)
			}
			rec := httptest.NewRecorder()
			e.h.HandleOIDCCallback(rec, req)
			return rec
		}
		signIn := func(n int) {
			t.Helper()
			req := from(e.request(http.MethodGet, "/api/v1/auth/oidc/sso-shop/login", nil), client)
			req.SetPathValue("slug", "sso-shop")
			start := httptest.NewRecorder()
			e.h.HandleOIDCLogin(start, req)
			wantCode(t, start.Code, http.StatusFound, fmt.Sprintf("sign-in %d: start", n))
			to, err := url.Parse(start.Header().Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			idp.setNonce(to.Query().Get("nonce"))
			rec := callback("code=good-code&state="+url.QueryEscape(to.Query().Get("state")), start.Result().Cookies())
			wantCode(t, rec.Code, http.StatusFound, fmt.Sprintf("sign-in %d: callback (%s)", n, rec.Body.String()))
			if rec.Header().Get("Location") != "/" {
				t.Fatalf("sign-in %d landed on %q", n, rec.Header().Get("Location"))
			}
		}

		for i := 0; i < defaultLoginMaxFailures-1; i++ {
			wantCode(t, callback("code=x&state=forged", nil).Code, http.StatusBadRequest, "junk")
		}
		for i := 0; i < 2*defaultLoginMaxFailures; i++ {
			signIn(i + 1)
		}
		if n := rowCount(t, e, "oidc_login", "success"); n != 2*defaultLoginMaxFailures {
			t.Fatalf("%d success rows, want %d", n, 2*defaultLoginMaxFailures)
		}
		wantCode(t, callback("code=x&state=forged", nil).Code, http.StatusBadRequest, "the last attempt")
		wantCode(t, callback("code=x&state=forged", nil).Code, http.StatusTooManyRequests, "past the allowance")
	})
}

// Every failure path of the callback spends an attempt, including the ones
// that write no row and the nonce check after a real token exchange.
func TestRouteLimitDB_EveryCallbackFailureCounts(t *testing.T) {
	const client = "198.51.100.30"
	e, _ := limitedEnv(t)
	idp := newFakeIdP(t)
	oidcSSOConfig(t, e, "sso-shop", idp.URL)

	callback := func(query string, cookies map[string]string) int {
		req := from(e.request(http.MethodGet, "/api/v1/auth/oidc/callback?"+query, nil), client)
		for name, value := range cookies {
			req.AddCookie(&http.Cookie{Name: name, Value: value})
		}
		rec := httptest.NewRecorder()
		e.h.HandleOIDCCallback(rec, req)
		return rec.Code
	}
	all := func(slug string) map[string]string {
		return map[string]string{oidcStateCookie: "s", oidcVerifierCookie: "v", oidcNonceCookie: "n", oidcSlugCookie: slug}
	}
	idp.setNonce("not-the-cookie-nonce")
	failures := []struct {
		name    string
		query   string
		cookies map[string]string
		code    int
	}{
		{"provider error", "error=access_denied", nil, http.StatusUnauthorized},
		{"state mismatch", "code=x&state=s", nil, http.StatusBadRequest},
		{"login cookies missing", "code=x&state=s", map[string]string{oidcStateCookie: "s"}, http.StatusBadRequest},
		{"workspace without SSO", "code=x&state=s", all("no-such-workspace"), http.StatusNotFound},
		{"token exchange refused", "code=bad-code&state=s", all("sso-shop"), http.StatusUnauthorized},
		{"nonce mismatch", "code=good-code&state=s", all("sso-shop"), http.StatusUnauthorized},
	}
	// The failures in turn use up the allowance; then each is refused.
	for i := 0; i < defaultLoginMaxFailures; i++ {
		f := failures[i%len(failures)]
		wantCode(t, callback(f.query, f.cookies), f.code, f.name)
	}
	for _, f := range failures {
		wantCode(t, callback(f.query, f.cookies), http.StatusTooManyRequests, f.name+" past the allowance")
	}
	if n := rowCount(t, e, "oidc_login", "blocked"); n != 1 {
		t.Errorf("%d blocked rows, want 1", n)
	}
}

func wantCode(t *testing.T, got, want int, what string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: answered %d, want %d", what, got, want)
	}
}

// fakeIdP is an OpenID provider good enough for go-oidc: discovery, a JWKS
// with one RSA key, and a token endpoint that accepts the code "good-code"
// and signs an ID token carrying the nonce the test set, plus any claims
// set with setClaims.
type fakeIdP struct {
	*httptest.Server
	key    *rsa.PrivateKey
	mu     sync.Mutex
	nonce  string
	claims map[string]any
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeIdP{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                p.URL,
			"authorization_endpoint":                p.URL + "/authorize",
			"token_endpoint":                        p.URL + "/token",
			"jwks_uri":                              p.URL + "/keys",
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		b64 := base64.RawURLEncoding.EncodeToString
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "test", "alg": "RS256", "use": "sig",
			"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil || r.PostForm.Get("code") != "good-code" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			description := ""
			if r.PostForm.Get("code") == "huge-error" {
				// A provider the caller runs can say as much as it likes.
				description = strings.Repeat("y", 100_000)
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant", "error_description": description})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "test-access-token", "token_type": "Bearer", "expires_in": 3600,
			"id_token": p.idToken(t),
		})
	})
	p.Server = httptest.NewServer(mux)
	t.Cleanup(p.Close)
	return p
}

func (p *fakeIdP) setNonce(n string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nonce = n
}

// setClaims replaces the default sub, email, email_verified and name in
// the ID tokens from now on; a claim left out of the map is left out of the
// token.
func (p *fakeIdP) setClaims(c map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.claims = c
}

func (p *fakeIdP) idToken(t *testing.T) string {
	p.mu.Lock()
	nonce := p.nonce
	identity := p.claims
	p.mu.Unlock()
	if identity == nil {
		identity = map[string]any{
			"sub": "sso-subject-1", "email": "sso.user@example.com",
			"email_verified": true, "name": "SSO User",
		}
	}
	b64 := base64.RawURLEncoding.EncodeToString
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "test", "typ": "JWT"})
	now := time.Now()
	all := map[string]any{
		"iss": p.URL, "aud": "vrsky-test",
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(), "nonce": nonce,
	}
	for k, v := range identity {
		all[k] = v
	}
	claims, _ := json.Marshal(all)
	signing := b64(header) + "." + b64(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Error(err)
		return ""
	}
	return signing + "." + b64(sig)
}
