package main

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/ValueRetail/vrsky/pkg/managementapi"
)

// SSO is off unless OIDC_SSO_ENABLED is exactly "true", on the path main
// takes: configureSSO is what setupServer calls. A hard-coded true there
// fails here, and the startup log says which way it is.
func TestConfigureSSO_OffUnlessExactlyTrue(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })

	for _, tc := range []struct {
		name    string
		set     bool
		value   string
		enabled bool
		logged  string
	}{
		{"unset", false, "", false, "single sign-on (OIDC) is disabled"},
		{"empty", true, "", false, "single sign-on (OIDC) is disabled"},
		{"TRUE", true, "TRUE", false, "single sign-on (OIDC) is disabled"},
		{"1", true, "1", false, "single sign-on (OIDC) is disabled"},
		{"true", true, "true", true, "single sign-on (OIDC) is enabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv("OIDC_SSO_ENABLED", tc.value)
			} else {
				t.Setenv("OIDC_SSO_ENABLED", "")
				if err := os.Unsetenv("OIDC_SSO_ENABLED"); err != nil {
					t.Fatal(err)
				}
			}
			var logs bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))

			h := managementapi.NewHandler(nil, managementapi.NewValidator())
			configureSSO(h)

			rec := httptest.NewRecorder()
			h.HandleOIDCStatus(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/status", nil))
			want := `"enabled":false`
			if tc.enabled {
				want = `"enabled":true`
			}
			if !strings.Contains(rec.Body.String(), want) {
				t.Errorf("status = %s, want %s", rec.Body.String(), want)
			}
			if got := strings.Count(logs.String(), "single sign-on (OIDC)"); got != 1 {
				t.Errorf("%d SSO startup lines, want 1: %s", got, logs.String())
			}
			if !strings.Contains(logs.String(), tc.logged) {
				t.Errorf("log = %q, want %q", logs.String(), tc.logged)
			}
		})
	}
}

// setupServer wires SSO through configureSSO and nowhere else, so the test
// above covers what production runs.
func TestSetupServer_SSOOnlyThroughConfigureSSO(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	start := strings.Index(body, "\nfunc setupServer(")
	if start < 0 {
		t.Fatal("setupServer not found in main.go")
	}
	end := strings.Index(body[start+1:], "\nfunc ")
	if end < 0 {
		end = len(body) - start - 1
	}
	setup := body[start : start+1+end]
	if !regexp.MustCompile(`(?m)^\tconfigureSSO\(restHandler\)$`).MatchString(setup) {
		t.Error("setupServer does not call configureSSO(restHandler)")
	}
	if n := strings.Count(body, "SetOIDCEnabled("); n != 1 {
		t.Errorf("main.go calls SetOIDCEnabled %d times, want once (inside configureSSO)", n)
	}
}
