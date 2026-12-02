package workerauth

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const goodToken = "0123456789abcdef0123456789abcdef"

// serve sends one request through Require (reading the token from the env now)
// and reports the answer and whether the wrapped handler ran.
func serve(t *testing.T, header string, set bool) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	called := false
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	req := httptest.NewRequest(http.MethodPost, "/test-connection/", strings.NewReader(`{"host":"db.example.com"}`))
	if set {
		req.Header.Set(Header, header)
	}
	rec := httptest.NewRecorder()
	Require("/test-connection/", inner, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))).ServeHTTP(rec, req)
	return rec, called
}

// The worker side: only a request carrying the configured token reaches the
// handler; with no token configured nothing does.
func TestRequire(t *testing.T) {
	cases := []struct {
		name       string
		configured string
		sent       string
		send       bool
		wantStatus int
		wantCalled bool
		wantMsg    string
	}{
		{"right token", goodToken, goodToken, true, http.StatusOK, true, ""},
		{"no header", goodToken, "", false, http.StatusUnauthorized, false, MsgUnauthorized},
		{"empty header", goodToken, "", true, http.StatusUnauthorized, false, MsgUnauthorized},
		{"wrong token", goodToken, "0123456789abcdef0123456789abcdeX", true, http.StatusUnauthorized, false, MsgUnauthorized},
		{"prefix of the token", goodToken, goodToken[:10], true, http.StatusUnauthorized, false, MsgUnauthorized},
		{"token plus more", goodToken, goodToken + "x", true, http.StatusUnauthorized, false, MsgUnauthorized},
		{"bearer form is not accepted", goodToken, "Bearer " + goodToken, true, http.StatusUnauthorized, false, MsgUnauthorized},
		{"not configured, no header", "", "", false, http.StatusServiceUnavailable, false, MsgNotConfigured},
		{"not configured, empty header", "", "", true, http.StatusServiceUnavailable, false, MsgNotConfigured},
		{"not configured, whitespace only", "   ", "   ", true, http.StatusServiceUnavailable, false, MsgNotConfigured},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvToken, tc.configured)
			rec, called := serve(t, tc.sent, tc.send)
			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if called != tc.wantCalled {
				t.Errorf("handler called = %v, want %v", called, tc.wantCalled)
			}
			if tc.wantMsg != "" {
				var out map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
					t.Fatalf("refusal is not JSON: %q", rec.Body.String())
				}
				if out["ok"] != false || out["error"] != tc.wantMsg {
					t.Errorf("body = %v, want ok:false and %q", out, tc.wantMsg)
				}
				if strings.Contains(rec.Body.String(), goodToken) {
					t.Errorf("the refusal shows the token")
				}
				if rec.Header().Get("Access-Control-Allow-Origin") != "" {
					t.Errorf("the refusal sends CORS headers")
				}
			}
		})
	}
}

// Without a token the worker says so in its log when the route is registered,
// naming the variable and the route.
func TestRequire_LogsWhenNotConfigured(t *testing.T) {
	t.Setenv(EnvToken, "")
	var logs bytes.Buffer
	Require("/sample-data/", http.NotFoundHandler(), slog.New(slog.NewTextHandler(&logs, nil)))
	if !strings.Contains(logs.String(), EnvToken) || !strings.Contains(logs.String(), "/sample-data/") {
		t.Errorf("log = %q, want the variable and the route", logs.String())
	}

	t.Setenv(EnvToken, goodToken)
	logs.Reset()
	Require("/sample-data/", http.NotFoundHandler(), slog.New(slog.NewTextHandler(&logs, nil)))
	if logs.Len() != 0 {
		t.Errorf("logged %q with a token configured", logs.String())
	}
}

// The API side: Set adds the token, and reports false (adding nothing) when
// there is none.
func TestSet(t *testing.T) {
	t.Setenv(EnvToken, goodToken)
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	if !Set(req) || req.Header.Get(Header) != goodToken {
		t.Fatalf("Set with a token: header %q", req.Header.Get(Header))
	}

	t.Setenv(EnvToken, "")
	req = httptest.NewRequest(http.MethodPost, "/x", nil)
	if Set(req) || req.Header.Get(Header) != "" {
		t.Fatalf("Set without a token must report false and set nothing")
	}
}

// editorRoute matches a registration of one of the editor endpoints.
var editorRoute = regexp.MustCompile(`\.(Register\w*HTTPHandler)\(\s*"/(test-connection|sample-data|schema)/"`)

// TestEditorEndpointsAreTokenChecked reads every worker under src/cmd: each
// /test-connection/, /sample-data/ and /schema/ must be registered through
// RegisterInternalHTTPHandler, which puts it behind Require. A new worker
// registering one with plain RegisterHTTPHandler would be reachable by any
// pod in the cluster again (#753). Run with -count=1: it reads repo files.
func TestEditorEndpointsAreTokenChecked(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "cmd", "*", "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no worker sources found (%v)", err)
	}
	found := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range editorRoute.FindAllStringSubmatch(string(b), -1) {
			found++
			if m[1] != "RegisterInternalHTTPHandler" {
				t.Errorf("%s registers /%s/ with %s; use RegisterInternalHTTPHandler so only the management API can call it",
					f, m[2], m[1])
			}
		}
	}
	// 16 workers serve at least one editor endpoint today.
	if found < 16 {
		t.Errorf("found %d editor endpoint registrations, expected at least 16: the pattern no longer matches the code", found)
	}
}
