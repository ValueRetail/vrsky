package managementapi

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	_ "github.com/lib/pq"
	"golang.org/x/crypto/bcrypt"

	vcrypto "github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/testdb"
)

// OIDC sign-in through a workspace's IdP finds accounts by (issuer, subject)
// only. An account that exists under the asserted email but is not linked to
// that subject is refused and left alone; a new account needs a verified
// email. Skipped without VRSKY_TEST_POSTGRES_URL; CI sets it.
func TestOIDCCallbackDB_LinksBySubjectOnly(t *testing.T) {
	db, err := sql.Open("postgres", testdb.Fresh(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	repo := NewPostgresRepository(db)
	h := NewHandler(repo, NewValidator())
	h.SetOIDCEnabled(true)

	const encKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	t.Setenv(vcrypto.KeyEnvVar, encKey)

	newUser := func(email string) *User {
		t.Helper()
		hash, _ := bcrypt.GenerateFromPassword([]byte("a password of some length"), bcrypt.MinCost)
		u := NewUser(email, string(hash), "")
		if err := repo.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		if err := repo.VerifyUserEmail(ctx, u.ID); err != nil {
			t.Fatal(err)
		}
		return u
	}

	// Workspace A belongs to a password user. Workspace B has its own IdP.
	ownerA := newUser("owner-a@example.com")
	tenA, err := repo.CreateTenant(ctx, ownerA.ID, "A", "oidc-a")
	if err != nil {
		t.Fatal(err)
	}
	ownerB := newUser("owner-b@example.org")
	tenB, err := repo.CreateTenant(ctx, ownerB.ID, "B", "oidc-b")
	if err != nil {
		t.Fatal(err)
	}
	idp := newFakeIdP(t) // auth_route_limit_db_test.go
	ct, err := vcrypto.Encrypt("client-secret", encKey)
	if err != nil {
		t.Fatal(err)
	}
	sec, err := repo.CreateSecret(ctx, tenB.ID, "oidc-client-secret", ct)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertOIDCConfig(ctx, &OIDCConfig{
		TenantID: tenB.ID, IssuerURL: idp.URL, ClientID: "vrsky-test",
		ClientSecretID: sec.ID, RedirectURL: "http://localhost/api/v1/auth/oidc/callback",
		Scopes: []string{"openid", "email"}, DefaultRole: "viewer",
	}); err != nil {
		t.Fatal(err)
	}

	// A user linked earlier to B's IdP, and one linked to some other IdP.
	linked := newUser("linked@example.org")
	if err := repo.LinkUserOIDC(ctx, linked.ID, idp.URL, "sub-linked"); err != nil {
		t.Fatal(err)
	}
	elsewhere := newUser("elsewhere@example.com")
	if err := repo.LinkUserOIDC(ctx, elsewhere.ID, "https://idp.other.example", "sub-other"); err != nil {
		t.Fatal(err)
	}
	// An SSO-only account (no password), created through some other IdP.
	ssoOnly := NewUser("sso-only@example.com", "", "SSO Only")
	if err := repo.CreateUser(ctx, ssoOnly); err != nil {
		t.Fatal(err)
	}
	if err := repo.VerifyUserEmail(ctx, ssoOnly.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.LinkUserOIDC(ctx, ssoOnly.ID, "https://idp.x.example", "sub-x"); err != nil {
		t.Fatal(err)
	}

	// Each sign-in comes from its own address, so the refusals here don't
	// add up to the callback's per-address failure limit (#770).
	calls := 0
	callback := func(claims map[string]any) *httptest.ResponseRecorder {
		idp.setNonce("the-nonce")
		idp.setClaims(claims)
		calls++
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?code=good-code&state=the-state", nil)
		req.RemoteAddr = fmt.Sprintf("198.51.100.%d:40000", calls)
		for name, v := range map[string]string{
			oidcStateCookie: "the-state", oidcVerifierCookie: "the-verifier",
			oidcNonceCookie: "the-nonce", oidcSlugCookie: tenB.Slug,
		} {
			req.AddCookie(&http.Cookie{Name: name, Value: v})
		}
		rec := httptest.NewRecorder()
		h.HandleOIDCCallback(rec, req)
		return rec
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	sessions := func(userID string) int {
		return count(`SELECT count(*) FROM sessions WHERE user_id = $1`, userID)
	}
	link := func(userID string) (provider, subject sql.NullString) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT oidc_provider, oidc_subject FROM users WHERE id = $1`,
			userID).Scan(&provider, &subject); err != nil {
			t.Fatal(err)
		}
		return provider, subject
	}
	hasSessionCookie := func(rec *httptest.ResponseRecorder) bool {
		for _, c := range rec.Result().Cookies() {
			if c.Name == sessionCookieName && c.Value != "" {
				return true
			}
		}
		return false
	}

	refusals := []struct {
		name     string
		claims   map[string]any
		existing *User // the account that must stay untouched, if any
		wantCode string
		reason   string
	}{
		{
			name:     "password user of another workspace",
			claims:   map[string]any{"sub": "sub-attacker-1", "email": ownerA.Email, "email_verified": true},
			existing: ownerA, wantCode: "AccountExists",
			reason: "email belongs to an account not linked to this identity",
		},
		{
			name:     "same email in other case",
			claims:   map[string]any{"sub": "sub-attacker-2", "email": strings.ToUpper(ownerA.Email), "email_verified": true},
			existing: ownerA, wantCode: "AccountExists",
			reason: "email belongs to an account not linked to this identity",
		},
		{
			name:     "user linked to another IdP",
			claims:   map[string]any{"sub": "sub-attacker-3", "email": elsewhere.Email, "email_verified": true},
			existing: elsewhere, wantCode: "AccountExists",
			reason: "email belongs to an account not linked to this identity",
		},
		{
			name:     "SSO-only user linked to another IdP",
			claims:   map[string]any{"sub": "sub-attacker-5", "email": ssoOnly.Email, "email_verified": true},
			existing: ssoOnly, wantCode: "AccountExists",
			reason: "email belongs to an account not linked to this identity",
		},
		{
			name:     "SSO-only user, email_verified as a string",
			claims:   map[string]any{"sub": "sub-attacker-6", "email": ssoOnly.Email, "email_verified": "true"},
			existing: ssoOnly, wantCode: "AccountExists",
			reason: "email belongs to an account not linked to this identity",
		},
		{
			name:     "existing user, email not verified either",
			claims:   map[string]any{"sub": "sub-attacker-4", "email": ownerA.Email, "email_verified": false},
			existing: ownerA, wantCode: "AccountExists",
			reason: "email belongs to an account not linked to this identity",
		},
		{
			name:     "new email, email_verified false",
			claims:   map[string]any{"sub": "sub-new-1", "email": "unverified@example.org", "email_verified": false},
			wantCode: "EmailNotVerified", reason: "idp did not verify the email",
		},
		{
			name:     "new email, email_verified missing",
			claims:   map[string]any{"sub": "sub-new-2", "email": "noclaim@example.org"},
			wantCode: "EmailNotVerified", reason: "idp did not verify the email",
		},
		{
			name:     "new email, email_verified the string false",
			claims:   map[string]any{"sub": "sub-new-3", "email": "strfalse@example.org", "email_verified": "false"},
			wantCode: "EmailNotVerified", reason: "idp did not verify the email",
		},
		{
			name:     "new email, email_verified the string TRUE",
			claims:   map[string]any{"sub": "sub-new-4", "email": "strupper@example.org", "email_verified": "TRUE"},
			wantCode: "EmailNotVerified", reason: "idp did not verify the email",
		},
		{
			name:     "new email, email_verified a number",
			claims:   map[string]any{"sub": "sub-new-5", "email": "number@example.org", "email_verified": 1},
			wantCode: "EmailNotVerified", reason: "idp did not verify the email",
		},
	}
	if n := count(`SELECT count(*) FROM users WHERE id = $1 AND COALESCE(password_hash, '') = ''`, ssoOnly.ID); n != 1 {
		t.Fatal("the SSO-only fixture has a password")
	}
	for _, tc := range refusals {
		t.Run("refused/"+tc.name, func(t *testing.T) {
			email := strings.ToLower(tc.claims["email"].(string))
			var beforeProv, beforeSub sql.NullString
			if tc.existing != nil {
				beforeProv, beforeSub = link(tc.existing.ID)
			}
			audits := count(`SELECT count(*) FROM auth_audit_log
				WHERE email = $1 AND event_type = 'oidc_login' AND status = 'denied' AND error_reason = $2`,
				email, tc.reason)

			rec := callback(tc.claims)

			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), tc.wantCode) {
				t.Fatalf("want 403 %s, got %d %s", tc.wantCode, rec.Code, rec.Body.String())
			}
			if hasSessionCookie(rec) {
				t.Error("a session cookie was set")
			}
			if got := count(`SELECT count(*) FROM auth_audit_log
				WHERE email = $1 AND event_type = 'oidc_login' AND status = 'denied' AND error_reason = $2`,
				email, tc.reason); got != audits+1 {
				t.Errorf("denied audit rows: %d, want %d", got, audits+1)
			}
			if n := count(`SELECT count(*) FROM users WHERE oidc_subject = $1`, tc.claims["sub"]); n != 0 {
				t.Errorf("%d users linked to the asserted subject, want 0", n)
			}
			if tc.existing == nil {
				if n := count(`SELECT count(*) FROM users WHERE email = $1`, email); n != 0 {
					t.Errorf("%d users created for %s, want 0", n, email)
				}
				return
			}
			if n := sessions(tc.existing.ID); n != 0 {
				t.Errorf("%d sessions for the existing user, want 0", n)
			}
			if p, s := link(tc.existing.ID); p != beforeProv || s != beforeSub {
				t.Errorf("link changed: (%v, %v) -> (%v, %v)", beforeProv, beforeSub, p, s)
			}
		})
	}

	t.Run("linked user signs in again", func(t *testing.T) {
		// The subject identifies the user; the email claim may lag behind
		// and email_verified may be absent.
		rec := callback(map[string]any{"sub": "sub-linked", "email": "renamed@example.org"})
		if rec.Code != http.StatusFound || !hasSessionCookie(rec) {
			t.Fatalf("want 302 with a session cookie, got %d %s", rec.Code, rec.Body.String())
		}
		if n := sessions(linked.ID); n != 1 {
			t.Errorf("%d sessions for the linked user, want 1", n)
		}
	})

	t.Run("first sign-in creates a user", func(t *testing.T) {
		rec := callback(map[string]any{"sub": "sub-fresh", "email": "Fresh@Example.org", "email_verified": true, "name": "Fresh"})
		if rec.Code != http.StatusFound || !hasSessionCookie(rec) {
			t.Fatalf("want 302 with a session cookie, got %d %s", rec.Code, rec.Body.String())
		}
		u, err := repo.GetUserByOIDCSubject(ctx, idp.URL, "sub-fresh")
		if err != nil || u == nil {
			t.Fatalf("no user linked to the subject: %v", err)
		}
		if u.Email != "fresh@example.org" || !u.EmailVerified || u.Status != UserStatusActive {
			t.Errorf("user = %+v", u)
		}
		if n := sessions(u.ID); n != 1 {
			t.Errorf("%d sessions, want 1", n)
		}
		if n := count(`SELECT count(*) FROM user_tenant_roles WHERE user_id = $1 AND tenant_id <> $2`,
			u.ID, tenB.ID); n != 0 {
			t.Errorf("new user is a member of %d workspaces other than the IdP's", n)
		}
		if n := count(`SELECT count(*) FROM user_tenant_roles WHERE user_id = $1 AND tenant_id = $2`,
			u.ID, tenA.ID); n != 0 {
			t.Errorf("new user was added to workspace A")
		}
	})

	t.Run("first sign-in with email_verified the string true", func(t *testing.T) {
		rec := callback(map[string]any{"sub": "sub-fresh-2", "email": "fresh2@example.org", "email_verified": "true"})
		if rec.Code != http.StatusFound || !hasSessionCookie(rec) {
			t.Fatalf("want 302 with a session cookie, got %d %s", rec.Code, rec.Body.String())
		}
		if u, err := repo.GetUserByOIDCSubject(ctx, idp.URL, "sub-fresh-2"); err != nil || u == nil || u.Email != "fresh2@example.org" {
			t.Fatalf("user = %+v, %v", u, err)
		}
	})
}
